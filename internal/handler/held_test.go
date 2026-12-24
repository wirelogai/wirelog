package handler

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestHeldBytes(t *testing.T) {
	held := newHeldBytes(10, 6)
	assert.True(t, held.take("a", 6))
	assert.False(t, held.take("a", 1), "a has its part")
	assert.True(t, held.take("b", 4), "b is not a")
	assert.False(t, held.take("c", 1), "nothing is left")
	held.giveBack("a", 6)
	assert.True(t, held.take("c", 6))
	held.giveBack("b", 4)
	held.giveBack("c", 6)
	held.giveBack("c", 0) // a request that is released twice
	assert.Empty(t, held.owners)
	assert.Zero(t, held.total)
}
