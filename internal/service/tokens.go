package service

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"wirelog/internal/db"

	"github.com/google/uuid"
)

// AccessToken is a scoped, optionally expiring key for one project.
type AccessToken struct {
	CreatedAt   time.Time
	ExpiresAt   *time.Time
	LastUsedAt  *time.Time
	ID          string
	ProjectID   string
	Name        string
	TokenPrefix string
	Scopes      []string
}

// TokenService stores access tokens.
type TokenService struct {
	db *sql.DB
}

// NewTokenService creates a token service.
func NewTokenService(sqlDB *sql.DB) *TokenService {
	return &TokenService{db: sqlDB}
}

var (
	// ErrTokenExpired is returned when a token has passed its expiration time.
	ErrTokenExpired = errors.New("token expired")
	// ErrTokenNotFound is returned when a token does not exist or was revoked.
	ErrTokenNotFound = errors.New("token not found")
)

// Create mints a token for a project and returns the raw token once.
func (s *TokenService) Create(ctx context.Context, projectID, name string, scopes []string, expiresAt *time.Time) (string, *AccessToken, error) {
	rawToken := GenerateAccessToken()
	token := &AccessToken{
		ID:          uuid.NewString(),
		ProjectID:   projectID,
		Name:        name,
		TokenPrefix: TokenPrefix(rawToken),
		Scopes:      scopes,
		CreatedAt:   nowMillis(),
		ExpiresAt:   expiresAt,
	}
	scopesJSON, err := json.Marshal(scopes)
	if err != nil {
		return "", nil, fmt.Errorf("encode token scopes: %w", err)
	}
	_, err = s.db.ExecContext(ctx, `
		INSERT INTO access_tokens (id, project_id, name, token_hash, token_prefix, scopes, created_at, expires_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
	`, token.ID, projectID, name, HashToken(rawToken), token.TokenPrefix, string(scopesJSON),
		db.Millis(token.CreatedAt), db.NullMillis(expiresAt))
	if err != nil {
		return "", nil, fmt.Errorf("create token: %w", err)
	}
	return rawToken, token, nil
}

const tokenColumns = "t.id, t.project_id, t.name, t.token_prefix, t.scopes, t.created_at, t.expires_at, t.last_used_at" //nolint:gosec // column names

func scanToken(row rowScanner, t *AccessToken) error {
	var scopes string
	err := row.Scan(&t.ID, &t.ProjectID, &t.Name, &t.TokenPrefix, &scopes,
		db.ScanTime(&t.CreatedAt), db.ScanNullTime(&t.ExpiresAt), db.ScanNullTime(&t.LastUsedAt))
	if err != nil {
		return err //nolint:wrapcheck // callers add the operation
	}
	err = json.Unmarshal([]byte(scopes), &t.Scopes)
	if err != nil {
		return fmt.Errorf("decode token scopes: %w", err)
	}
	return nil
}

// Lookup validates a raw token and returns it with its project.
func (s *TokenService) Lookup(ctx context.Context, rawToken string) (*AccessToken, *Project, error) {
	var token AccessToken
	err := scanToken(s.db.QueryRowContext(ctx,
		"SELECT "+tokenColumns+" FROM access_tokens t WHERE t.token_hash = $1", HashToken(rawToken)), &token)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil, ErrTokenNotFound
	}
	if err != nil {
		return nil, nil, fmt.Errorf("lookup token: %w", err)
	}
	if token.ExpiresAt != nil && !time.Now().Before(*token.ExpiresAt) {
		return nil, nil, ErrTokenExpired
	}

	var project Project
	err = scanProject(s.db.QueryRowContext(ctx,
		"SELECT "+projectColumns+" FROM projects p WHERE p.id = $1", token.ProjectID), &project)
	if errors.Is(err, sql.ErrNoRows) { // deleted since the token was read
		return nil, nil, ErrTokenNotFound
	}
	if err != nil {
		return nil, nil, fmt.Errorf("lookup project for token: %w", err)
	}
	touchLastUsed(ctx, s.db, "access_tokens", token.ID, token.LastUsedAt)
	return &token, &project, nil
}

// ListByProject returns a project's tokens, newest first.
func (s *TokenService) ListByProject(ctx context.Context, projectID string) ([]AccessToken, error) {
	rows, err := s.db.QueryContext(ctx, "SELECT "+tokenColumns+`
		FROM access_tokens t WHERE t.project_id = $1 ORDER BY t.created_at DESC, t.id
	`, projectID)
	if err != nil {
		return nil, fmt.Errorf("list tokens: %w", err)
	}
	defer rows.Close()

	tokens := []AccessToken{}
	for rows.Next() {
		var t AccessToken
		scanErr := scanToken(rows, &t)
		if scanErr != nil {
			return nil, fmt.Errorf("scan token: %w", scanErr)
		}
		tokens = append(tokens, t)
	}
	rowsErr := rows.Err()
	if rowsErr != nil {
		return nil, fmt.Errorf("iterate tokens: %w", rowsErr)
	}
	return tokens, nil
}

// Revoke deletes a token so it is rejected immediately.
func (s *TokenService) Revoke(ctx context.Context, projectID, tokenID string) error {
	res, err := s.db.ExecContext(ctx, "DELETE FROM access_tokens WHERE id = $1 AND project_id = $2", tokenID, projectID)
	err = requireRow(res, err, ErrTokenNotFound)
	if err != nil {
		return fmt.Errorf("revoke token: %w", err)
	}
	return nil
}
