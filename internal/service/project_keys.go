package service

import (
	"context"
	"errors"
	"fmt"
	"time"

	"wirelog/internal/db"

	"github.com/google/uuid"
)

// ProjectKeyKind identifies an additional project key as public (pk_) or secret (sk_).
type ProjectKeyKind string

const (
	// ProjectKeyPublic is a track-only key that is safe to embed in client code.
	ProjectKeyPublic ProjectKeyKind = "public"
	// ProjectKeySecret has the same full project access as the default secret key.
	ProjectKeySecret ProjectKeyKind = "secret"
)

// MaxProjectKeys is the active additional key limit per project.
const MaxProjectKeys = 50

var (
	// ErrProjectKeyLimit is returned when a project already has the maximum active additional keys.
	ErrProjectKeyLimit = errors.New("project key limit reached")
	// ErrProjectKeyNotFound is returned when an additional key does not exist.
	ErrProjectKeyNotFound = errors.New("project key not found")
	// ErrInvalidProjectKeyKind is returned for kinds other than public or secret.
	ErrInvalidProjectKeyKind = errors.New("kind must be public or secret")
)

// ProjectKey is an additional named public or secret key for a project.
type ProjectKey struct {
	CreatedAt  time.Time
	LastUsedAt *time.Time
	ID         string
	Name       string
	Kind       ProjectKeyKind
	// KeyHint is the full key for public keys and a display prefix for secret keys.
	KeyHint string
}

// CreateKey mints an additional project key and returns the raw key once.
func (s *ProjectService) CreateKey(ctx context.Context, projectID, name string, kind ProjectKeyKind) (string, *ProjectKey, error) {
	k := &ProjectKey{ID: uuid.NewString(), Name: name, Kind: kind, CreatedAt: nowMillis()}
	var rawKey string
	switch kind {
	case ProjectKeyPublic:
		rawKey = GeneratePublicKey()
		k.KeyHint = rawKey
	case ProjectKeySecret:
		rawKey = GenerateSecretKey()
		k.KeyHint = TokenPrefix(rawKey)
	default:
		return "", nil, ErrInvalidProjectKeyKind
	}

	// One statement, so parallel creations cannot pass the limit together.
	res, err := s.db.ExecContext(ctx, `
		INSERT INTO project_api_keys (id, project_id, kind, name, key_hash, key_hint, created_at)
		SELECT $1, $2, $3, $4, $5, $6, $7
		WHERE (SELECT count(*) FROM project_api_keys WHERE project_id = $2) < $8
	`, k.ID, projectID, string(kind), name, HashToken(rawKey), k.KeyHint, db.Millis(k.CreatedAt), MaxProjectKeys)
	err = requireRow(res, err, ErrProjectKeyLimit)
	if err != nil {
		return "", nil, fmt.Errorf("create project key: %w", err)
	}
	return rawKey, k, nil
}

// ListKeys returns a project's additional keys, newest first.
func (s *ProjectService) ListKeys(ctx context.Context, projectID string) ([]ProjectKey, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, kind, name, key_hint, created_at, last_used_at
		FROM project_api_keys
		WHERE project_id = $1
		ORDER BY created_at DESC, id
	`, projectID)
	if err != nil {
		return nil, fmt.Errorf("list project keys: %w", err)
	}
	defer rows.Close()

	keys := []ProjectKey{}
	for rows.Next() {
		var k ProjectKey
		scanErr := rows.Scan(&k.ID, &k.Kind, &k.Name, &k.KeyHint, db.ScanTime(&k.CreatedAt), db.ScanNullTime(&k.LastUsedAt))
		if scanErr != nil {
			return nil, fmt.Errorf("scan project key: %w", scanErr)
		}
		keys = append(keys, k)
	}
	rowsErr := rows.Err()
	if rowsErr != nil {
		return nil, fmt.Errorf("iterate project keys: %w", rowsErr)
	}
	return keys, nil
}

// RevokeKey deletes an additional key so it is rejected immediately.
func (s *ProjectService) RevokeKey(ctx context.Context, projectID, keyID string) error {
	res, err := s.db.ExecContext(ctx, "DELETE FROM project_api_keys WHERE id = $1 AND project_id = $2", keyID, projectID)
	err = requireRow(res, err, ErrProjectKeyNotFound)
	if err != nil {
		return fmt.Errorf("revoke project key: %w", err)
	}
	return nil
}
