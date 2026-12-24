package service

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"wirelog/internal/dashboard"
	"wirelog/internal/db"

	"github.com/google/uuid"
)

// dashboardVisibility is reported by every dashboard. Personal dashboards no
// longer exist, but released CLIs still send and read the field.
const dashboardVisibility = "project"

// maxDashboardVersions is how many versions of one dashboard are kept, as long as
// all versions of the project's dashboards fit in maxDashboardBytes.
const (
	maxDashboardVersions = 100
	maxDashboards        = 100
	maxDashboardBytes    = 10 << 20
)

var (
	// ErrDashboardNotFound is returned when no dashboard matches a request.
	ErrDashboardNotFound = errors.New("dashboard not found")
	// ErrDashboardInvalid is returned when a sync payload is invalid.
	ErrDashboardInvalid = errors.New("invalid dashboard")
	// ErrDashboardLimit is returned when a project has no room for a dashboard.
	ErrDashboardLimit = errors.New("the project has too many dashboards")
)

// DashboardSummary is list metadata without the stored query document.
type DashboardSummary struct {
	CreatedAt  time.Time `json:"created_at"`
	UpdatedAt  time.Time `json:"updated_at"`
	SyncedAt   time.Time `json:"synced_at"`
	ID         string    `json:"id"`
	ProjectID  string    `json:"project_id"`
	Key        string    `json:"key"`
	Title      string    `json:"title"`
	Visibility string    `json:"visibility"`
	Checksum   string    `json:"checksum"`
	Version    int       `json:"version"`
	Order      int       `json:"order,omitempty"`
}

// DashboardRecord is the current version of a synced dashboard.
type DashboardRecord struct { //nolint:govet // fieldalignment conflicts with embeddedstructfieldcheck
	DashboardSummary

	Config json.RawMessage `json:"config"`
}

// DashboardSyncResult describes whether sync created a new immutable version.
// MetadataChanged is always false; released CLIs read it.
type DashboardSyncResult struct {
	Dashboard       DashboardRecord `json:"dashboard"`
	Changed         bool            `json:"changed"`
	MetadataChanged bool            `json:"metadata_changed"`
}

// SyncDashboardCommand contains the authenticated sync inputs.
type SyncDashboardCommand struct {
	ProjectID  string
	Key        string
	SourceYAML string
	// Visibility is validated for released CLIs; every dashboard belongs to its project.
	Visibility string
}

// DashboardService stores and retrieves project dashboards.
type DashboardService struct {
	db *sql.DB
}

// NewDashboardService creates a dashboard service.
func NewDashboardService(sqlDB *sql.DB) *DashboardService {
	return &DashboardService{db: sqlDB}
}

// Sync validates source YAML and adds a version only when its normalized content changed.
func (s *DashboardService) Sync(ctx context.Context, cmd *SyncDashboardCommand) (*DashboardSyncResult, error) {
	config, canonical, err := parseDashboard(cmd)
	if err != nil {
		return nil, err
	}
	digest := sha256.Sum256(canonical)
	checksum := hex.EncodeToString(digest[:])

	// The transaction holds the write lock from here, so parallel syncs take turns.
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("begin dashboard sync: %w", err)
	}
	defer func() { _ = tx.Rollback() }() //nolint:errcheck // a no-op after commit

	now := nowMillis()
	record, err := scanDashboard(tx.QueryRowContext(ctx, dashboardSelect+`
		WHERE d.project_id = $1 AND d.dashboard_key = $2
	`, cmd.ProjectID, cmd.Key))
	switch {
	case errors.Is(err, sql.ErrNoRows):
		record = &DashboardRecord{DashboardSummary: DashboardSummary{
			ID: uuid.NewString(), ProjectID: cmd.ProjectID, Key: cmd.Key, Visibility: dashboardVisibility, CreatedAt: now,
		}}
	case err != nil:
		return nil, err
	case record.Checksum == checksum:
		return &DashboardSyncResult{Dashboard: *record}, nil
	}

	record.Title = config.Title
	record.Order = config.Order
	record.Version++
	record.UpdatedAt = now
	record.SyncedAt = now
	record.Checksum = checksum
	record.Config = canonical
	err = saveDashboardVersion(ctx, tx, record, cmd.SourceYAML)
	if err != nil {
		return nil, err
	}
	err = boundDashboards(ctx, tx, record)
	if err != nil {
		return nil, err
	}
	err = tx.Commit()
	if err != nil {
		return nil, fmt.Errorf("commit dashboard sync: %w", err)
	}
	return &DashboardSyncResult{Dashboard: *record, Changed: true}, nil
}

// parseDashboard validates a sync and returns its config with the canonical JSON.
func parseDashboard(cmd *SyncDashboardCommand) (*dashboard.Dashboard, []byte, error) {
	if !dashboard.ValidID(cmd.Key) {
		return nil, nil, fmt.Errorf("%w: invalid dashboard id", ErrDashboardInvalid)
	}
	switch cmd.Visibility {
	case "", "personal", dashboardVisibility:
	default:
		return nil, nil, fmt.Errorf("%w: invalid visibility", ErrDashboardInvalid)
	}
	config, _, err := dashboard.Load(strings.NewReader(cmd.SourceYAML))
	if err != nil {
		return nil, nil, fmt.Errorf("%w: %w", ErrDashboardInvalid, err)
	}
	if config.ID != "" && config.ID != cmd.Key {
		return nil, nil, fmt.Errorf("%w: YAML id does not match request id", ErrDashboardInvalid)
	}
	config.ID = cmd.Key
	err = dashboard.Validate(config)
	if err != nil {
		return nil, nil, fmt.Errorf("%w: %w", ErrDashboardInvalid, err)
	}
	canonical, err := json.Marshal(config)
	if err != nil {
		return nil, nil, fmt.Errorf("marshal dashboard config: %w", err)
	}
	err = dashboard.ValidateSync(config, cmd.SourceYAML, canonical)
	if err != nil {
		return nil, nil, fmt.Errorf("%w: %w", ErrDashboardInvalid, err)
	}
	return config, canonical, nil
}

func saveDashboardVersion(ctx context.Context, tx *sql.Tx, record *DashboardRecord, sourceYAML string) error {
	_, err := tx.ExecContext(ctx, `
		INSERT INTO dashboards (id, project_id, dashboard_key, title, current_version, ordering, created_at, updated_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
		ON CONFLICT (id) DO UPDATE SET
			title = excluded.title, current_version = excluded.current_version,
			ordering = excluded.ordering, updated_at = excluded.updated_at
	`, record.ID, record.ProjectID, record.Key, record.Title, record.Version, record.Order,
		db.Millis(record.CreatedAt), db.Millis(record.UpdatedAt))
	if err != nil {
		return fmt.Errorf("save dashboard: %w", err)
	}
	_, err = tx.ExecContext(ctx, `
		INSERT INTO dashboard_versions (dashboard_id, version, source_yaml, config_json, checksum, synced_at)
		VALUES ($1, $2, $3, $4, $5, $6)
	`, record.ID, record.Version, sourceYAML, string(record.Config), record.Checksum, db.Millis(record.SyncedAt))
	if err != nil {
		return fmt.Errorf("save dashboard version: %w", err)
	}
	_, err = tx.ExecContext(ctx, "DELETE FROM dashboard_versions WHERE dashboard_id = $1 AND version <= $2",
		record.ID, record.Version-maxDashboardVersions)
	if err != nil {
		return fmt.Errorf("prune dashboard versions: %w", err)
	}
	return nil
}

// boundDashboards removes the oldest earlier versions until the project's
// dashboards fit, and fails if the current versions alone do not.
func boundDashboards(ctx context.Context, tx *sql.Tx, saved *DashboardRecord) error {
	var count, size int
	err := tx.QueryRowContext(ctx, `
		SELECT count(*), sum(octet_length(v.source_yaml) + octet_length(v.config_json))
		FROM dashboards d
		JOIN dashboard_versions v ON v.dashboard_id = d.id AND v.version = d.current_version
		WHERE d.project_id = $1
	`, saved.ProjectID).Scan(&count, &size)
	if err != nil {
		return fmt.Errorf("measure dashboards: %w", err)
	}
	if saved.Version == 1 && count > maxDashboards {
		return fmt.Errorf("%w: the maximum is %d. Delete one with wl dashboard delete", ErrDashboardLimit, maxDashboards)
	}
	if size > maxDashboardBytes {
		return fmt.Errorf("%w: together they may use 10 MB. Delete one with wl dashboard delete", ErrDashboardLimit)
	}
	_, err = tx.ExecContext(ctx, `
		DELETE FROM dashboard_versions WHERE (dashboard_id, version) IN (
			SELECT id, version FROM (
				SELECT d.id, v.version, sum(octet_length(v.source_yaml) + octet_length(v.config_json)) OVER (
					ORDER BY v.version = d.current_version DESC, v.synced_at DESC, d.id, v.version DESC
					ROWS UNBOUNDED PRECEDING
				) AS total
				FROM dashboards d
				JOIN dashboard_versions v ON v.dashboard_id = d.id
				WHERE d.project_id = $1
			) WHERE total > $2
		)
	`, saved.ProjectID, maxDashboardBytes)
	if err != nil {
		return fmt.Errorf("prune dashboard versions: %w", err)
	}
	return nil
}

// Delete removes a project's dashboard and all its versions.
func (s *DashboardService) Delete(ctx context.Context, projectID, key string) error {
	result, err := s.db.ExecContext(ctx, "DELETE FROM dashboards WHERE project_id = $1 AND dashboard_key = $2", projectID, key)
	if err != nil {
		return fmt.Errorf("delete dashboard: %w", err)
	}
	deleted, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("delete dashboard: %w", err)
	}
	if deleted == 0 {
		return ErrDashboardNotFound
	}
	return nil
}

// List returns a project's dashboards in display order.
func (s *DashboardService) List(ctx context.Context, projectID string) ([]DashboardSummary, error) {
	rows, err := s.db.QueryContext(ctx, dashboardFields+", ''"+dashboardFrom+`
		WHERE d.project_id = $1 ORDER BY d.ordering, lower(d.title), d.dashboard_key
	`, projectID)
	if err != nil {
		return nil, fmt.Errorf("list dashboards: %w", err)
	}
	defer rows.Close()

	summaries := []DashboardSummary{}
	for rows.Next() {
		record, scanErr := scanDashboard(rows)
		if scanErr != nil {
			return nil, scanErr
		}
		summaries = append(summaries, record.DashboardSummary)
	}
	rowsErr := rows.Err()
	if rowsErr != nil {
		return nil, fmt.Errorf("iterate dashboards: %w", rowsErr)
	}
	return summaries, nil
}

// Get returns one of a project's dashboards.
func (s *DashboardService) Get(ctx context.Context, projectID, dashboardID string) (*DashboardRecord, error) {
	record, err := scanDashboard(s.db.QueryRowContext(ctx, dashboardSelect+`
		WHERE d.id = $1 AND d.project_id = $2
	`, dashboardID, projectID))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrDashboardNotFound
	}
	return record, err
}

const (
	dashboardFields = `
		SELECT d.id, d.project_id, d.dashboard_key, d.title, d.current_version, d.ordering,
		       d.created_at, d.updated_at, v.synced_at, v.checksum`
	dashboardFrom = `
		FROM dashboards d
		JOIN dashboard_versions v ON v.dashboard_id = d.id AND v.version = d.current_version
	`
	dashboardSelect = dashboardFields + ", v.config_json" + dashboardFrom
)

func scanDashboard(row rowScanner) (*DashboardRecord, error) {
	record := DashboardRecord{DashboardSummary: DashboardSummary{Visibility: dashboardVisibility}}
	var config string
	err := row.Scan(
		&record.ID, &record.ProjectID, &record.Key, &record.Title, &record.Version, &record.Order,
		db.ScanTime(&record.CreatedAt), db.ScanTime(&record.UpdatedAt), db.ScanTime(&record.SyncedAt),
		&record.Checksum, &config,
	)
	if err != nil {
		return nil, fmt.Errorf("scan dashboard: %w", err)
	}
	record.Config = json.RawMessage(config)
	return &record, nil
}
