package tests

import (
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	dsl "wirelog/internal/query"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// documentedQueries returns every query in the docs, the docs site, the skills
// and the examples, with placeholders such as <signup_event> filled in.
func documentedQueries(t *testing.T) []string {
	t.Helper()
	placeholder := regexp.MustCompile(`<[a-zA-Z_ ]+>`)
	quoted := regexp.MustCompile(`"q": ?"((?:[^"\\]|\\.)*)"|(?:query|q): ?['"](.*)['"],?$|query\(\s*['"\x60](.*?)['"\x60]\s*[,)]|wl query (?:'([^']*)'|"([^"]*)")`)
	number := regexp.MustCompile(`^\d+\. `)
	var found []string
	add := func(text string) {
		text = number.ReplaceAllString(strings.Trim(strings.TrimSpace(text), "`"), "")
		if strings.HasPrefix(text, "|") && strings.Contains(text, "<") {
			return // a stage's syntax, not a query
		}
		if strings.Contains(text, "{{") || strings.Contains(text, "...") || strings.Contains(text, " // ") {
			return
		}
		text = placeholder.ReplaceAllStringFunc(text, func(name string) string {
			for part, event := range map[string]string{"signup": "signup", "activat": "activate", "purchase": "purchase", "exclude": "click"} {
				if strings.Contains(name, part) {
					return event
				}
			}
			return "page_view"
		})
		parsed, err := dsl.Parse(text)
		require.NotErrorIs(t, err, dsl.ErrStageNotUsed, "%s", text)
		if err != nil {
			return
		}
		_, bare := parsed.Source.(*dsl.EventSource)
		if bare && len(parsed.Stages) == 0 {
			return // any single word parses
		}
		found = append(found, text)
	}
	for _, root := range []string{"../docs", "../docs-site/src", "../skills", "../examples", "../clients", "../tools/cli/README.md"} {
		require.NoError(t, filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() {
				if d.Name() == "node_modules" || d.Name() == "dist" {
					return filepath.SkipDir
				}
				return nil
			}
			if ext := filepath.Ext(path); ext != ".md" && ext != ".mdx" {
				return nil
			}
			text, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			for line := range strings.Lines(string(text)) {
				line = strings.TrimSpace(line)
				add(line)
				for _, match := range quoted.FindAllStringSubmatch(line, -1) {
					for _, group := range match[1:] {
						add(strings.ReplaceAll(group, `\"`, `"`))
					}
				}
			}
			return nil
		}))
	}
	slices.Sort(found)
	return slices.Compact(found)
}

// storeDocumentedData fills a project with the events that the documented
// queries name.
func storeDocumentedData(t *testing.T, deps *testDeps, projectID string, now time.Time) {
	t.Helper()
	insertEvents(t, deps, projectID, slices.Concat(buildAdvancedDataset(now), buildCoverageDataset(now)))
	insertDeviceUserMaps(t, deps, projectID, []deviceUserMapping{{DeviceID: "dev-anon", UserID: "user-delta"}})
	insertUserProfiles(t, deps, projectID, []userProfileSpec{
		{UserID: "user-alpha", Email: "alice@example.com", EmailDomain: "example.com", UserProperties: map[string]string{"plan": "pro"}},
		{UserID: "user-01", Email: "bo@example.com", EmailDomain: "example.com", UserProperties: map[string]string{"plan": "free"}},
		{UserID: "user-delta", Email: "di@example.org", EmailDomain: "example.org", UserProperties: map[string]string{"plan": "pro"}},
	})
}

// Every query in the documentation must run.
func TestDocumentedQueries(t *testing.T) {
	deps := setupDeps(t)
	project := createTestProject(t, deps, "documented")
	setPolicy(t, deps, project.ID, `{"queries_per_minute": 10000, "queries_per_hour": 100000}`)
	storeDocumentedData(t, deps, project.ID, time.Now().UTC())
	queries := documentedQueries(t)
	require.Greater(t, len(queries), 150, "the examples were not found")
	for _, q := range queries {
		for _, format := range []string{"llm", "json", "csv"} {
			rec := query(t, deps, project.SecretKey, q, format)
			assert.Equal(t, http.StatusOK, rec.Code, "%s\n%s", q, rec.Body.String())
		}
	}
}
