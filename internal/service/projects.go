package service

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"sync"
	"time"

	"wirelog/internal/db"

	"github.com/google/uuid"
)

// Project is one isolated set of events, keys, and dashboards.
type Project struct {
	CreatedAt time.Time
	ID        string
	Name      string
	PublicKey string
	// SecretKeyPrefix identifies the default secret key without revealing it.
	SecretKeyPrefix string
}

// ProjectService stores projects and their keys.
type ProjectService struct {
	db *sql.DB
	// deleting holds the projects whose data is being deleted. Writers of events
	// hold writes for reading, so nothing is stored after its project is gone.
	deleting map[string]int
	writes   sync.RWMutex
}

// NewProjectService creates a project service.
func NewProjectService(sqlDB *sql.DB) *ProjectService {
	return &ProjectService{db: sqlDB, deleting: map[string]int{}}
}

// ErrProjectNotFound is returned when a project does not exist.
var ErrProjectNotFound = errors.New("project not found")

const projectColumns = "p.id, p.name, p.public_key, p.secret_key_prefix, p.created_at"

type rowScanner interface {
	Scan(dest ...any) error
}

func scanProject(row rowScanner, p *Project, extra ...any) error {
	dest := append([]any{&p.ID, &p.Name, &p.PublicKey, &p.SecretKeyPrefix, db.ScanTime(&p.CreatedAt)}, extra...)
	return row.Scan(dest...) //nolint:wrapcheck // callers add the operation
}

// Create makes a project and returns it with its default secret key, which is
// not stored and cannot be read again.
func (s *ProjectService) Create(ctx context.Context, name string) (project *Project, secretKey string, err error) {
	secretKey = GenerateSecretKey()
	p := &Project{
		ID:              uuid.NewString(),
		Name:            name,
		PublicKey:       GeneratePublicKey(),
		SecretKeyPrefix: TokenPrefix(secretKey),
		CreatedAt:       nowMillis(),
	}
	_, err = s.db.ExecContext(ctx, `
		INSERT INTO projects (id, name, public_key, secret_key_hash, secret_key_prefix, created_at)
		VALUES ($1, $2, $3, $4, $5, $6)
	`, p.ID, p.Name, p.PublicKey, HashToken(secretKey), p.SecretKeyPrefix, db.Millis(p.CreatedAt))
	if err != nil {
		return nil, "", fmt.Errorf("create project: %w", err)
	}
	return p, secretKey, nil
}

// GetByID returns a project, or ErrProjectNotFound.
func (s *ProjectService) GetByID(ctx context.Context, projectID string) (*Project, error) {
	var p Project
	err := scanProject(s.db.QueryRowContext(ctx, "SELECT "+projectColumns+" FROM projects p WHERE p.id = $1", projectID), &p)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrProjectNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("get project: %w", err)
	}
	return &p, nil
}

// List returns every project, newest first.
func (s *ProjectService) List(ctx context.Context) ([]Project, error) {
	rows, err := s.db.QueryContext(ctx, "SELECT "+projectColumns+" FROM projects p ORDER BY p.created_at DESC, p.id")
	if err != nil {
		return nil, fmt.Errorf("list projects: %w", err)
	}
	defer rows.Close()

	projects := []Project{}
	for rows.Next() {
		var p Project
		scanErr := scanProject(rows, &p)
		if scanErr != nil {
			return nil, fmt.Errorf("scan project: %w", scanErr)
		}
		projects = append(projects, p)
	}
	rowsErr := rows.Err()
	if rowsErr != nil {
		return nil, fmt.Errorf("iterate projects: %w", rowsErr)
	}
	return projects, nil
}

// LookupByPublicKey finds a project by its default or an additional public key.
func (s *ProjectService) LookupByPublicKey(ctx context.Context, publicKey string) (*Project, error) {
	return s.lookupByKey(ctx, "p.public_key = $1", publicKey, ProjectKeyPublic, HashToken(publicKey))
}

// LookupBySecretKey finds a project by its default or an additional secret key.
func (s *ProjectService) LookupBySecretKey(ctx context.Context, secretKey string) (*Project, error) {
	hash := HashToken(secretKey)
	return s.lookupByKey(ctx, "p.secret_key_hash = $1", hash, ProjectKeySecret, hash)
}

// RotateSecretKey replaces the default secret key and returns the new one once.
func (s *ProjectService) RotateSecretKey(ctx context.Context, projectID string) (string, error) {
	secretKey := GenerateSecretKey()
	res, err := s.db.ExecContext(ctx, `
		UPDATE projects SET secret_key_hash = $1, secret_key_prefix = $2 WHERE id = $3
	`, HashToken(secretKey), TokenPrefix(secretKey), projectID)
	err = requireRow(res, err, ErrProjectNotFound)
	if err != nil {
		return "", fmt.Errorf("rotate secret key: %w", err)
	}
	return secretKey, nil
}

// RotatePublicKey replaces the default public key and returns the new one.
func (s *ProjectService) RotatePublicKey(ctx context.Context, projectID string) (string, error) {
	publicKey := GeneratePublicKey()
	res, err := s.db.ExecContext(ctx, "UPDATE projects SET public_key = $1 WHERE id = $2", publicKey, projectID)
	err = requireRow(res, err, ErrProjectNotFound)
	if err != nil {
		return "", fmt.Errorf("rotate public key: %w", err)
	}
	return publicKey, nil
}

// HoldWrites returns which projects exist, and keeps their deletion from
// starting until release. Data of the others must not be stored.
func (s *ProjectService) HoldWrites(ctx context.Context, projectIDs []string) (live map[string]bool, release func(), err error) {
	s.writes.RLock()
	live = make(map[string]bool, len(projectIDs))
	for _, id := range projectIDs {
		if _, known := live[id]; known {
			continue
		}
		_, err = s.GetByID(ctx, id)
		if err != nil && !errors.Is(err, ErrProjectNotFound) {
			s.writes.RUnlock()
			return nil, nil, err
		}
		live[id] = err == nil && s.deleting[id] == 0
	}
	return live, s.writes.RUnlock, nil
}

// PauseWrites waits for writes that are under way, and keeps others from starting
// until resume.
func (s *ProjectService) PauseWrites() (resume func()) {
	s.writes.Lock()
	return s.writes.Unlock
}

// DeleteWithEvents runs deleteEvents and then Delete. Events that arrive in the
// meantime, or afterwards from requests under way, are dropped.
func (s *ProjectService) DeleteWithEvents(ctx context.Context, projectID string, deleteEvents func(context.Context) error) error {
	s.countDeletion(projectID, 1) // waits for writes that are under way
	defer s.countDeletion(projectID, -1)
	err := deleteEvents(ctx)
	if err != nil {
		return err
	}
	return s.Delete(ctx, projectID)
}

// Delete removes a project with its keys, tokens, policy, and dashboards.
func (s *ProjectService) Delete(ctx context.Context, projectID string) error {
	res, err := s.db.ExecContext(ctx, "DELETE FROM projects WHERE id = $1", projectID)
	err = requireRow(res, err, ErrProjectNotFound)
	if err != nil {
		return fmt.Errorf("delete project: %w", err)
	}
	return nil
}

func (s *ProjectService) countDeletion(projectID string, change int) {
	s.writes.Lock()
	defer s.writes.Unlock()
	s.deleting[projectID] += change
	if s.deleting[projectID] == 0 {
		delete(s.deleting, projectID)
	}
}

func (s *ProjectService) lookupByKey(ctx context.Context, defaultMatch, defaultValue string, kind ProjectKeyKind, keyHash string) (*Project, error) {
	var p Project
	var keyID *string
	var lastUsedAt *time.Time
	err := scanProject(s.db.QueryRowContext(ctx, `
		SELECT `+projectColumns+`, NULL, NULL
		FROM projects p WHERE `+defaultMatch+`
		UNION ALL
		SELECT `+projectColumns+`, k.id, k.last_used_at
		FROM project_api_keys k JOIN projects p ON p.id = k.project_id
		WHERE k.key_hash = $2 AND k.kind = $3
		LIMIT 1
	`, defaultValue, keyHash, string(kind)), &p, &keyID, db.ScanNullTime(&lastUsedAt))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrProjectNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("lookup project by key: %w", err)
	}
	if keyID != nil {
		touchLastUsed(ctx, s.db, "project_api_keys", *keyID, lastUsedAt)
	}
	return &p, nil
}

// lastUsedInterval throttles last_used_at writes on the ingest hot path.
const lastUsedInterval = 10 * time.Minute

// touchLastUsed records key or token use, at most once per lastUsedInterval.
func touchLastUsed(ctx context.Context, sqlDB *sql.DB, table, id string, lastUsedAt *time.Time) {
	now := time.Now()
	if lastUsedAt != nil && now.Sub(*lastUsedAt) <= lastUsedInterval {
		return
	}
	// Repeat the cutoff in SQL so concurrent requests at the boundary write once.
	//nolint:gosec // table is a constant in every caller
	_, err := sqlDB.ExecContext(ctx, `
		UPDATE `+table+` SET last_used_at = $1
		WHERE id = $2 AND (last_used_at IS NULL OR last_used_at < $3)
	`, db.Millis(now), id, db.Millis(now.Add(-lastUsedInterval)))
	if err != nil {
		log.Printf("update %s last_used_at: %v", table, err)
	}
}

// requireRow turns a write that matched no row into notFound.
func requireRow(res sql.Result, err, notFound error) error {
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("rows affected: %w", err)
	}
	if n == 0 {
		return notFound //nolint:wrapcheck // callers add the operation
	}
	return nil
}

// nowMillis is the current time at the precision the database keeps.
func nowMillis() time.Time { return time.Now().UTC().Truncate(time.Millisecond) }
