// Package views provides HTML template rendering for the web UI.
package views

import (
	"embed"
	"fmt"
	"html/template"
	"io"
	"log"
	"sync"
	"time"
)

//go:embed templates/*
var templateFS embed.FS

//nolint:gochecknoglobals // parsed templates are loaded lazily on first render
var (
	templatesOnce sync.Once
	templates     *template.Template
)

//nolint:gochecknoglobals // template functions registered once on first render
var funcMap = template.FuncMap{
	"timeAgo":   timeAgo,
	"timeUntil": timeUntil,
}

func loadTemplates() *template.Template {
	templatesOnce.Do(func() {
		var err error
		templates, err = template.New("").Funcs(funcMap).ParseFS(templateFS, "templates/*.html")
		if err != nil {
			log.Fatalf("Failed to parse templates: %v", err)
		}
	})
	return templates
}

// Render executes the named template and writes the output to w.
func Render(w io.Writer, name string, data any) {
	err := loadTemplates().ExecuteTemplate(w, name+".html", data)
	if err != nil {
		log.Printf("Template error (%s): %v", name, err)
	}
}

const (
	secondsPerMinute = 60
	secondsPerHour   = 3600
	secondsPerDay    = 86400
)

// timeAgo formats a timestamp as relative time (e.g., "2m ago", "3h ago").
func timeAgo(t time.Time) string {
	d := time.Since(t)
	secs := int(d.Seconds())

	switch {
	case secs < secondsPerMinute:
		return "just now"
	case secs < secondsPerHour:
		m := secs / secondsPerMinute
		return fmt.Sprintf("%dm ago", m)
	case secs < secondsPerDay:
		h := secs / secondsPerHour
		return fmt.Sprintf("%dh ago", h)
	default:
		days := secs / secondsPerDay
		return fmt.Sprintf("%dd ago", days)
	}
}

// timeUntil formats a coming moment as relative time, such as "in 4h".
func timeUntil(t time.Time) string {
	secs := int(time.Until(t).Seconds())
	switch {
	case secs < secondsPerMinute:
		return "in a moment"
	case secs < secondsPerHour:
		return fmt.Sprintf("in %dm", secs/secondsPerMinute)
	default:
		return fmt.Sprintf("in %dh", (secs+secondsPerHour/2)/secondsPerHour)
	}
}
