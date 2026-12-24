package instance

import (
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSpace(t *testing.T) {
	const gb = 1 << 30
	for name, tt := range map[string]struct {
		err         error
		free, total uint64
		full        bool
	}{
		"roomy":                    {free: 50 * gb, total: 100 * gb},
		"just enough":              {free: gb, total: 100 * gb},
		"nearly full":              {free: gb - 1, total: 100 * gb, full: true},
		"small disk with room":     {free: gb / 4, total: 2 * gb},
		"small disk, nearly full":  {free: gb / 10, total: 2 * gb, full: true},
		"unknown space is no stop": {err: errors.New("statfs")},
	} {
		t.Run(name, func(t *testing.T) {
			s := NewSpace("/data")
			s.read = func(string) (uint64, uint64, error) { return tt.free, tt.total, tt.err }
			err := s.Check()
			if tt.full {
				require.ErrorIs(t, err, errDiskFull)
			} else {
				require.NoError(t, err)
			}
		})
	}
}

func TestSpaceLooksRarelyAndRecovers(t *testing.T) {
	s := NewSpace("/data")
	looked, free := 0, uint64(0)
	s.read = func(string) (uint64, uint64, error) { looked++; return free, 100, nil }
	require.Error(t, s.Check())
	free = 100
	require.Error(t, s.Check(), "the answer is kept for a moment")
	assert.Equal(t, 1, looked)
	s.checked = time.Now().Add(-spaceEvery)
	require.NoError(t, s.Check())
}

func TestDiskSpace(t *testing.T) {
	free, total, err := diskSpace(t.TempDir())
	require.NoError(t, err)
	assert.Positive(t, free)
	assert.GreaterOrEqual(t, total, free)
	_, _, err = diskSpace("/does/not/exist")
	require.Error(t, err)
}
