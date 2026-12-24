package gate

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const soon = 50 * time.Millisecond

func blocked(t *testing.T, enter func(context.Context) (func(), error)) bool {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), soon)
	defer cancel()
	leave, err := enter(ctx)
	if err != nil {
		require.ErrorIs(t, err, context.DeadlineExceeded)
		return true
	}
	leave()
	return false
}

func TestSlowDeletionDelaysTheBackupButNotInserts(t *testing.T) {
	g := New()
	deleted, err := g.Delete(t.Context())
	require.NoError(t, err)

	held := make(chan func())
	go func() {
		release, holdErr := g.Hold(t.Context())
		assert.NoError(t, holdErr)
		held <- release
	}()
	assert.Eventually(t, func() bool { return blocked(t, g.Delete) }, time.Second, time.Millisecond, "new deletions wait for the backup")
	assert.False(t, blocked(t, g.Insert), "inserts continue while the backup waits for a deletion")

	deleted()
	release := <-held
	assert.True(t, blocked(t, g.Insert))
	assert.True(t, blocked(t, g.Delete))
	release()
	assert.False(t, blocked(t, g.Insert))
	assert.False(t, blocked(t, g.Delete))
}

func TestGivingUpLeavesTheGateOpen(t *testing.T) {
	g := New()
	stored, err := g.Insert(t.Context())
	require.NoError(t, err)
	assert.True(t, blocked(t, g.Hold))
	assert.False(t, blocked(t, g.Insert))
	assert.False(t, blocked(t, g.Delete))
	stored()
	assert.False(t, blocked(t, g.Hold))
}

// New inserts wait behind a backup that waits for a running one.
func TestAnInsertThatHangsEndsTheBackupInsteadOfHoldingUpTheOthers(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		g := New()
		stored, err := g.Insert(t.Context())
		require.NoError(t, err)
		defer stored()
		_, err = g.Hold(t.Context())
		require.ErrorIs(t, err, context.DeadlineExceeded)
		assert.False(t, blocked(t, g.Insert))
		assert.False(t, blocked(t, g.Delete))
	})
}
