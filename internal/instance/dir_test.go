package instance

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func open(t *testing.T, root string) *Dir {
	t.Helper()
	d, err := Open(root)
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, d.Close()) })
	return d
}

func touch(t *testing.T, root, name string) {
	t.Helper()
	require.NoError(t, os.WriteFile(filepath.Join(root, name), []byte("x"), 0o600))
}

func names(t *testing.T, root string) []string {
	t.Helper()
	entries, err := os.ReadDir(root)
	require.NoError(t, err)
	out := make([]string, 0, len(entries))
	for _, e := range entries {
		out = append(out, e.Name())
	}
	return out
}

func TestOpenIgnoresLostAndFoundAndKeepsDiskID(t *testing.T) {
	root := t.TempDir()
	require.NoError(t, os.Mkdir(filepath.Join(root, "lost+found"), 0o700))
	d, err := Open(root)
	require.NoError(t, err)
	assert.Equal(t, DiskEmpty, d.View().Kind)
	id := d.DiskID()
	require.NoError(t, d.Close())

	again := open(t, root)
	assert.Equal(t, DiskEmpty, again.View().Kind)
	assert.Equal(t, id, again.DiskID(), "a crash before instance.json must not change the disk ID")
}

func TestOpenLeavesForeignDirectoryUntouched(t *testing.T) {
	for _, name := range []string{"notes.txt", sqliteName, clickhouseName} {
		root := t.TempDir()
		touch(t, root, name)
		d := open(t, root)
		assert.Equal(t, DiskForeign, d.View().Kind)
		assert.Equal(t, []string{name}, names(t, root))
		require.Error(t, d.BeginRestore(b1))
		assert.Equal(t, []string{name}, names(t, root))
	}
}

func TestOpenRefusesASecondProcess(t *testing.T) {
	root := t.TempDir()
	open(t, root)
	_, err := Open(root)
	require.ErrorIs(t, err, ErrInUse)
}

func TestStateSurvivesReopen(t *testing.T) {
	root := t.TempDir()
	d, err := Open(root)
	require.NoError(t, err)
	require.NoError(t, d.NoteEpoch(3))
	require.NoError(t, d.Create("I"))
	assert.EqualValues(t, 3, d.state.LeaseEpoch, "an epoch taken before instance.json existed is recorded with it")
	assert.Equal(t, DiskInstance, d.View().Kind)
	require.NoError(t, d.NoteBackup(b1))
	require.NoError(t, d.NoteBackup(b2))
	require.NoError(t, d.NoteBackup(b2))
	require.NoError(t, d.ForgetBackups(b1))
	require.NoError(t, d.NoteEpoch(7))
	require.NoError(t, d.NoteEpoch(5))
	require.NoError(t, d.Close())

	again := open(t, root)
	v := again.View()
	assert.Equal(t, DiskInstance, v.Kind)
	assert.Equal(t, "I", v.InstanceID)
	assert.Equal(t, d.DiskID(), v.DiskID)
	assert.Equal(t, []string{b2}, v.Known)
	assert.EqualValues(t, 7, again.LeaseEpoch())
}

func TestInitializedDiskWithMissingPartsIsDamaged(t *testing.T) {
	root := t.TempDir()
	d, err := Open(root)
	require.NoError(t, err)
	require.NoError(t, d.Create("I"))
	require.NoError(t, d.MarkInitialized())
	require.NoError(t, d.Close())

	damaged := func(problem string) {
		t.Helper()
		again, openErr := Open(root)
		require.NoError(t, openErr)
		assert.Equal(t, DiskDamaged, again.View().Kind)
		assert.Equal(t, problem, again.View().Problem)
		require.NoError(t, again.Close())
	}
	damaged("wirelog.db is missing")
	require.NoError(t, os.WriteFile(filepath.Join(root, sqliteName), nil, 0o600))
	damaged("clickhouse is missing")
	require.NoError(t, os.Mkdir(filepath.Join(root, clickhouseName), 0o700))
	damaged("wirelog.db is empty")
	touch(t, root, sqliteName)
	damaged("clickhouse is empty")
	touch(t, root, filepath.Join(clickhouseName, "status"))
	assert.Equal(t, DiskInstance, open(t, root).View().Kind)
}

func TestUnreadableStateIsDamaged(t *testing.T) {
	for _, content := range []string{"", "{", `{"format":1}`, `{"format":99,"instance_id":"I","disk_id":"D"}`} {
		root := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(root, stateName), []byte(content), 0o600))
		assert.Equal(t, DiskDamaged, open(t, root).View().Kind, content)
	}
}

func TestRestoreMarkerLifeCycle(t *testing.T) {
	root := t.TempDir()
	d, err := Open(root)
	require.NoError(t, err)
	diskID := d.DiskID()
	require.NoError(t, d.BeginRestore(b1))
	touch(t, root, sqliteName)
	touch(t, root, "operator-note.txt")
	require.NoError(t, d.Create("I", b1))
	require.NoError(t, d.Close())

	// Killed before the marker was removed: the partial restore goes, other
	// files stay, and the disk keeps its ID.
	d, err = Open(root)
	require.NoError(t, err)
	assert.Equal(t, DiskRestoring, d.View().Kind)
	assert.Equal(t, diskID, d.DiskID())
	require.NoError(t, d.BeginRestore(b2))
	assert.ElementsMatch(t, []string{lockName, restoringName, "operator-note.txt"}, names(t, root))

	require.Error(t, d.FinishRestore(), "nothing was restored yet")
	require.NoError(t, d.Create("I", b2))
	require.NoError(t, d.FinishRestore())
	require.NoError(t, d.MarkInitialized())
	require.ErrorIs(t, d.BeginRestore(b2), errServed)
	assert.Contains(t, names(t, root), stateName)
	require.NoError(t, d.Close())
}

func TestMarkerOnADiskThatServedIsNeverWiped(t *testing.T) {
	root := t.TempDir()
	d, err := Open(root)
	require.NoError(t, err)
	require.NoError(t, d.Create("I"))
	require.NoError(t, d.MarkInitialized())
	require.NoError(t, d.Close())
	touch(t, root, sqliteName)
	touch(t, root, restoringName)

	d = open(t, root)
	assert.Equal(t, DiskDamaged, d.View().Kind)
	require.Error(t, d.BeginRestore(b1))
	assert.Contains(t, names(t, root), sqliteName)
}

func TestPrepareTempClearsLeftovers(t *testing.T) {
	root := t.TempDir()
	d := open(t, root)
	require.NoError(t, d.PrepareTemp())
	touch(t, d.TempDir(), "old")
	require.NoError(t, d.PrepareTemp())
	assert.Empty(t, names(t, d.TempDir()))
}
