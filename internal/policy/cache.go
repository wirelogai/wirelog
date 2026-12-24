package policy

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"slices"
	"sync"
	"time"
)

// DefaultTTL is how long a server goes on with a policy that something else changed.
const DefaultTTL = time.Minute

// Cache serves resolved policies, reading them again once they are older than its TTL.
type Cache struct {
	loadedAt time.Time
	global   *CompiledPolicy
	projects map[string]*CompiledPolicy
	db       *sql.DB
	ttl      time.Duration
	mu       sync.RWMutex
}

// NewCache creates a policy cache.
func NewCache(sqlDB *sql.DB, ttl time.Duration) *Cache {
	return &Cache{db: sqlDB, ttl: ttl}
}

// ForProject returns the policy that applies to a project.
func (c *Cache) ForProject(ctx context.Context, projectID string) (*CompiledPolicy, error) {
	global, projects, err := c.load(ctx)
	if err != nil {
		return nil, err
	}
	if cp, ok := projects[projectID]; ok {
		return cp, nil
	}
	return global, nil
}

// Global returns the policy that applies when no project is known.
func (c *Cache) Global(ctx context.Context) (*CompiledPolicy, error) {
	global, _, err := c.load(ctx)
	return global, err
}

// Stored returns the fields that are set for a project, or for the whole
// instance when projectID is empty.
func (c *Cache) Stored(ctx context.Context, projectID string) (json.RawMessage, error) {
	var stored string
	err := c.db.QueryRowContext(ctx, "SELECT policy FROM policies WHERE COALESCE(project_id, '') = $1", projectID).Scan(&stored)
	if errors.Is(err, sql.ErrNoRows) {
		return json.RawMessage("{}"), nil
	}
	if err != nil {
		return nil, fmt.Errorf("read policy: %w", err)
	}
	if !json.Valid([]byte(stored)) {
		return json.RawMessage("{}"), nil // reload ignores it as well
	}
	return json.RawMessage(stored), nil
}

// Store checks and replaces the policy of a project, or of the whole instance
// when projectID is empty. It takes effect at once.
func (c *Cache) Store(ctx context.Context, projectID string, raw []byte) error {
	stored, err := Parse(raw)
	if err != nil {
		return err
	}
	// Holding the lock keeps a concurrent reload from caching the old policy.
	c.mu.Lock()
	defer c.mu.Unlock()
	_, err = c.db.ExecContext(ctx, `
		INSERT INTO policies (project_id, policy, updated_at) VALUES (NULLIF($1, ''), $2, $3)
		ON CONFLICT (COALESCE(project_id, '')) DO UPDATE SET policy = excluded.policy, updated_at = excluded.updated_at
	`, projectID, string(stored), time.Now().UnixMilli())
	if err != nil {
		return fmt.Errorf("store policy: %w", err)
	}
	c.global = nil
	return nil
}

func (c *Cache) load(ctx context.Context) (*CompiledPolicy, map[string]*CompiledPolicy, error) {
	c.mu.RLock()
	fresh := c.fresh()
	global, projects := c.global, c.projects
	c.mu.RUnlock()
	if fresh {
		return global, projects, nil
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.fresh() {
		err := c.reload(ctx)
		if err != nil {
			return nil, nil, err
		}
	}
	return c.global, c.projects, nil
}

func (c *Cache) fresh() bool { return c.global != nil && time.Since(c.loadedAt) < c.ttl }

func (c *Cache) reload(ctx context.Context) error {
	// The instance-wide row sorts first, so project rows can overlay it.
	rows, err := c.db.QueryContext(ctx, `
		SELECT COALESCE(project_id, '') AS scope, policy FROM policies ORDER BY scope
	`)
	if err != nil {
		return fmt.Errorf("query policies: %w", err)
	}
	defer rows.Close()

	global := DefaultPolicy()
	projects := make(map[string]*CompiledPolicy)
	for rows.Next() {
		var projectID, stored string
		scanErr := rows.Scan(&projectID, &stored)
		if scanErr != nil {
			return fmt.Errorf("scan policy: %w", scanErr)
		}
		// Unmarshal changes only the fields present in the stored object, but it
		// writes lists in place, so they must not be shared.
		resolved := *global
		resolved.BlockedCIDRs = slices.Clone(global.BlockedCIDRs)
		resolved.AllowedOrigins = slices.Clone(global.AllowedOrigins)
		resolved.BlockedUAs = slices.Clone(global.BlockedUAs)
		jsonErr := json.Unmarshal([]byte(stored), &resolved)
		if jsonErr != nil {
			log.Printf("ignoring invalid policy (project=%q): %v", projectID, jsonErr)
			continue
		}
		if projectID == "" {
			global = &resolved
		} else {
			projects[projectID] = Compile(&resolved)
		}
	}
	rowsErr := rows.Err()
	if rowsErr != nil {
		return fmt.Errorf("iterate policies: %w", rowsErr)
	}

	c.global = Compile(global)
	c.projects = projects
	c.loadedAt = time.Now()
	return nil
}
