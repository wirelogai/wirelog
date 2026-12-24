package tests

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"testing"
	"time"

	"wirelog/internal/app"
	"wirelog/internal/backup"
	"wirelog/internal/db"
	"wirelog/internal/service"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fakeBackups stands in for the manager, which needs a bucket.
type fakeBackups struct {
	startErr  error
	recordErr error
	recorded  map[string][]byte
	status    backup.Status
	started   int
}

func (f *fakeBackups) Status() backup.Status { return f.status }

func (f *fakeBackups) Start() error {
	f.started++
	return f.startErr
}

func (f *fakeBackups) RecordErasure(_ context.Context, id string, body []byte) error {
	if f.recordErr != nil {
		return f.recordErr // nothing reached the bucket
	}
	if f.recorded == nil {
		f.recorded = make(map[string][]byte)
	}
	f.recorded["erasures/"+id] = body
	return nil
}

func TestSettingsPage_Backups(t *testing.T) {
	backups := &fakeBackups{status: backup.Status{State: backup.StateDisabled}}
	deps := setupServer(t, func(opts *app.Options) { opts.Backups = backups })
	page := func() string { return send(t, deps, http.MethodGet, "/settings", "", deps.asAdmin).Body.String() }

	assert.Contains(t, page(), "Backups are off")
	assert.NotContains(t, page(), `id="backup-now"`)

	backups.status = backup.Status{State: backup.StatePending, Bucket: "s3.example/logs/wirelog"}
	assert.Contains(t, page(), "No backup has finished yet")
	assert.Contains(t, page(), "s3.example/logs/wirelog")
	assert.Contains(t, page(), `id="backup-now"`)

	backups.status.State = backup.StateOK
	backups.status.LastSuccess = time.Now().Add(-2 * time.Hour)
	backups.status.NextAt = time.Now().Add(4*time.Hour + time.Minute)
	assert.Contains(t, page(), "2h ago")
	assert.Contains(t, page(), "in 4h")
	assert.NotContains(t, page(), "role=\"status\"")

	backups.status.State, backups.status.Error = backup.StateFailing, "the bucket is unreachable"
	assert.Contains(t, page(), "Backups are not working: the bucket is unreachable")
	backups.status.State, backups.status.Error = backup.StateLate, ""
	assert.Contains(t, page(), "older than it should be")
	backups.status.Running = true
	assert.Contains(t, page(), "Backing up")
}

func TestBackupAPI(t *testing.T) {
	backups := &fakeBackups{status: backup.Status{State: backup.StateOK, LastBackup: "20260101T000000Z"}}
	deps := setupServer(t, func(opts *app.Options) { opts.Backups = backups })
	project := createTestProject(t, deps, "Test Project")
	admin := withKey(createAdminKey(t, deps))

	for path, signIn := range map[string]requestOption{"/api/admin/backup": admin, "/api/instance/backup": deps.asAdmin} {
		backups.startErr, backups.started = nil, 0
		status := decodeBody[backup.Status](t, send(t, deps, http.MethodGet, path, "", signIn), http.StatusOK)
		assert.Equal(t, "20260101T000000Z", status.LastBackup)
		assert.Zero(t, backups.started, "reading must not start one")
		requireStatus(t, send(t, deps, http.MethodPost, path, "", signIn), http.StatusAccepted)
		assert.Equal(t, 1, backups.started)

		backups.startErr = backup.ErrNotConnected
		refused := send(t, deps, http.MethodPost, path, "", signIn)
		requireStatus(t, refused, http.StatusConflict)
		assert.Contains(t, refused.Body.String(), "not possible right now")

		for _, method := range []string{http.MethodGet, http.MethodPost} {
			requireStatus(t, send(t, deps, method, path, ""), http.StatusUnauthorized)
			requireStatus(t, send(t, deps, method, path, "", withKey(project.SecretKey)), http.StatusUnauthorized)
		}
		assert.Equal(t, 2, backups.started)
	}

	without := setupDeps(t)
	requireStatus(t, send(t, without, http.MethodPost, "/api/instance/backup", "", without.asAdmin), http.StatusConflict)
}

func TestReadyz_TellsNoSecrets(t *testing.T) {
	backups := &fakeBackups{status: backup.Status{
		State: backup.StateFailing, Error: "s3.example answered 403", Bucket: "s3.example/logs", LastBackup: "20260101T000000Z",
	}}
	deps := setupServer(t, func(opts *app.Options) { opts.Backups = backups })
	rec := send(t, deps, http.MethodGet, "/readyz", "", func(r *http.Request) { r.Header.Set("Accept", "application/json") })
	requireStatus(t, rec, http.StatusOK)
	assert.JSONEq(t, `{"status":"ready","backup":{"state":"failing","running":false}}`, rec.Body.String())
}

// The bucket is away during an erasure, and the disk is lost before the next backup.
func TestErasure_ReachesARestoredBackup(t *testing.T) {
	bucket := &fakeBackups{status: backup.Status{State: backup.StateFailing}, recordErr: errors.New("bucket away")}
	lost := setupServer(t, func(opts *app.Options) { opts.Backups = bucket })
	project := createTestProject(t, lost, "Test Project")
	storeUser(t, lost, project.ID, "erased")

	rec := send(t, lost, http.MethodDelete, "/api/gdpr/users/erased", "", withKey(project.SecretKey))
	answer := decodeBody[map[string]any](t, rec, http.StatusAccepted)
	assert.Equal(t, "waiting_for_bucket", answer["status"])
	assert.Contains(t, answer["message"], "would bring this user back")
	requireUserStored(t, lost, project.ID, "erased", 0, userTables()...)
	require.Empty(t, bucket.recorded)
	waiting := func() any {
		return decodeBody[map[string]any](t, send(t, lost, http.MethodGet, "/api/instance/backup", "", lost.asAdmin), http.StatusOK)["erasures_waiting"]
	}
	settings := func() string { return send(t, lost, http.MethodGet, "/settings", "", lost.asAdmin).Body.String() }
	assert.EqualValues(t, 1, waiting())
	assert.Contains(t, settings(), "1 user erasure is not in the bucket yet")

	// The manager does this once the bucket answers.
	bucket.recordErr = nil
	pending, err := lost.Erasures.PendingBucketErasures(t.Context())
	require.NoError(t, err)
	for id, body := range pending {
		require.NoError(t, bucket.RecordErasure(t.Context(), id, body))
		require.NoError(t, lost.Erasures.MarkErasureStored(t.Context(), id))
	}
	assert.EqualValues(t, 0, waiting())
	assert.NotContains(t, settings(), "not in the bucket yet")

	restored := setupDeps(t)
	storeUser(t, restored, project.ID, "kept")
	restoreUser(t, restored, project.ID, "erased")
	for range 2 { // a restore that is interrupted starts over
		require.NoError(t, service.ReapplyErasures(t.Context(), restored.DB, restored.CH, time.Now(), bucket.recorded))
	}
	requireUserStored(t, restored, project.ID, "erased", 0, userTables()...)
	requireUserStored(t, restored, project.ID, "kept", 1, userTables()...)
	requireStored(t, restored, project.ID, 1, "sessions_agg")
	assert.Equal(t, 1, countRows(t, restored, "gdpr_audit_log", project.ID))
	pending, err = restored.Erasures.PendingBucketErasures(t.Context())
	require.NoError(t, err)
	assert.Empty(t, pending, "the bucket is where it came from")

	// Done for good: later data of the same user stays.
	storeUser(t, restored, project.ID, "erased")
	require.NoError(t, restored.Erasures.RetryPending(t.Context()))
	requireUserStored(t, restored, project.ID, "erased", 1, userTables()...)

	id := uuid.NewString()
	for name, record := range map[string]service.Erasure{
		"empty":         {},
		"no user":       {ID: id, ProjectID: project.ID},
		"no project ID": {ID: id, ProjectID: "x", UserID: "u"},
		"no ID":         {ID: "../" + id, ProjectID: project.ID, UserID: "u"},
	} {
		err = service.ReapplyErasures(t.Context(), restored.DB, restored.CH, time.Now(), map[string][]byte{"erasures/broken": mustJSON(t, record)})
		require.ErrorContains(t, err, `"erasures/broken"`, name)
	}
	assert.Equal(t, 1, countRows(t, restored, "gdpr_audit_log", project.ID), "nothing of them is kept")
}

func TestErasure_RecordedInTheBucketAtOnce(t *testing.T) {
	bucket := &fakeBackups{}
	deps := setupServer(t, func(opts *app.Options) { opts.Backups = bucket })
	project := createTestProject(t, deps, "Test Project")
	storeUser(t, deps, project.ID, "someone")
	rec := send(t, deps, http.MethodDelete, "/api/gdpr/users/someone", "", withKey(project.SecretKey))
	assert.Equal(t, "deleted", decodeBody[map[string]any](t, rec, http.StatusOK)["status"])
	require.Len(t, bucket.recorded, 1)
	var record map[string]string
	for _, body := range bucket.recorded {
		require.NoError(t, json.Unmarshal(body, &record))
	}
	assert.Equal(t, "someone", record["user_id"])
	assert.Equal(t, project.ID, record["project_id"])
	pending, err := deps.Erasures.PendingBucketErasures(t.Context())
	require.NoError(t, err)
	assert.Empty(t, pending)
}

// Hourly sweeps must not rewrite tables that have nothing to delete.
func TestDeletionsLeaveUnaffectedTablesAlone(t *testing.T) {
	deps := setupDeps(t)
	project := createTestProject(t, deps, "Test Project")
	storeUser(t, deps, project.ID, "kept")
	require.NoError(t, service.DeleteOrphanedEvents(t.Context(), deps.DB, deps.CH)) // of earlier tests
	before := countDeletions(t, deps)
	require.NoError(t, service.DeleteExpiredEvents(t.Context(), deps.CH, project.ID, 30))
	require.NoError(t, service.DeleteOrphanedEvents(t.Context(), deps.DB, deps.CH))
	_, err := deps.Erasures.Erase(t.Context(), project.ID, "nobody")
	require.NoError(t, err)
	assert.Equal(t, before, countDeletions(t, deps))
}

func TestMigrate_RefusesANewerSchema(t *testing.T) {
	deps := setupDeps(t)
	ctx := t.Context()
	require.NoError(t, db.Migrate(ctx, deps.DB, deps.CH))

	_, err := deps.DB.ExecContext(ctx, "INSERT INTO _migrations (name, applied_at) VALUES ('999_future.sql', 0)")
	require.NoError(t, err)
	require.ErrorIs(t, db.Migrate(ctx, deps.DB, deps.CH), db.ErrNewerSchema)
	_, err = deps.DB.ExecContext(ctx, "DELETE FROM _migrations WHERE name = '999_future.sql'")
	require.NoError(t, err)

	require.NoError(t, deps.CH.Exec(ctx, "INSERT INTO _migrations (name) VALUES ('999_future.sql')"))
	require.ErrorContains(t, db.Migrate(ctx, deps.DB, deps.CH), "999_future.sql")
	require.NoError(t, deps.CH.Exec(ctx, "DELETE FROM _migrations WHERE name = '999_future.sql'"))
	require.NoError(t, db.Migrate(ctx, deps.DB, deps.CH))
}
