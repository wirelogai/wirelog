package views

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

func TestTimeAgo(t *testing.T) {
	now := time.Now()
	assert.Equal(t, "just now", timeAgo(now))
	assert.Equal(t, "5m ago", timeAgo(now.Add(-5*time.Minute)))
	assert.Equal(t, "2h ago", timeAgo(now.Add(-2*time.Hour)))
	assert.Equal(t, "3d ago", timeAgo(now.Add(-3*24*time.Hour)))
}
