package views

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestLoadTemplates(t *testing.T) {
	tmpl := loadTemplates()
	require.NotNil(t, tmpl)
	assert.NotNil(t, tmpl.Lookup("login.html"))
	assert.NotNil(t, tmpl.Lookup("dashboard.html"))
	assert.NotNil(t, tmpl.Lookup("project.html"))
	assert.NotNil(t, tmpl.Lookup("settings.html"))
	assert.NotNil(t, tmpl.Lookup("404.html"))
}

func TestTimeAgo(t *testing.T) {
	now := time.Now()
	assert.Equal(t, "just now", timeAgo(now))
	assert.Equal(t, "5m ago", timeAgo(now.Add(-5*time.Minute)))
	assert.Equal(t, "2h ago", timeAgo(now.Add(-2*time.Hour)))
	assert.Equal(t, "3d ago", timeAgo(now.Add(-3*24*time.Hour)))
}
