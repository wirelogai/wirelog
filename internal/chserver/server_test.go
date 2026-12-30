package chserver

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestMallocConfScalesWithMemoryLimit(t *testing.T) {
	t.Parallel()
	assert.Equal(t, "dirty_decay_ms:0,muzzy_decay_ms:0,percpu_arena:disabled,narenas:2,tcache_max:4096", mallocConf(512))
	assert.Equal(t, "dirty_decay_ms:0,muzzy_decay_ms:0,percpu_arena:disabled,narenas:2,tcache_max:4096", mallocConf(1024))
	assert.Equal(t, "dirty_decay_ms:0,muzzy_decay_ms:0,percpu_arena:disabled,narenas:4,tcache_max:4096", mallocConf(2048))
}
