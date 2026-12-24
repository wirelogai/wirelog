//go:build runtimetest

package main

// Routes for scripts/e2e-container.sh. They fill ClickHouse faster than the API
// allows, and read it directly, so that two instances can be compared exactly. The image that people run does not contain this file.

import (
	"context"
	"crypto/subtle"
	"errors"
	"fmt"
	"log"
	"net/http"
	"strconv"
	"strings"

	"wirelog/internal/app"
	"wirelog/internal/db"
	"wirelog/internal/gate"
	"wirelog/internal/secret"
)

const testProject = "00000000-0000-0000-0000-000000000001"

type testAPI struct {
	app  *app.App
	gate *gate.Gate
}

func withTestAPI(ctx context.Context, wirelog *app.App, writes *gate.Gate) http.Handler {
	a := &testAPI{app: wirelog, gate: writes}
	err := a.insertProject(ctx, testProject)
	if err != nil {
		log.Fatalf("test project: %v", err)
	}
	password, err := secret.Env("WIRELOG_ADMIN_PASSWORD")
	if err != nil {
		log.Fatalf("test password: %v", err)
	}
	mux := http.NewServeMux()
	mux.Handle("/", wirelog)
	for pattern, handle := range map[string]func(*http.Request) (any, error){
		"POST /test/generate": a.generate,
		"GET /test/query":     a.query,
	} {
		mux.HandleFunc(pattern, signedIn(password, handle))
	}
	return mux
}

func signedIn(password string, handle func(*http.Request) (any, error)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		given := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		if subtle.ConstantTimeCompare([]byte(given), []byte(password)) != 1 {
			writeJSON(w, http.StatusUnauthorized, reply{Error: "unauthorized"})
			return
		}
		out, err := handle(r)
		switch {
		case err != nil:
			writeJSON(w, http.StatusInternalServerError, reply{Error: err.Error()})
		case out != nil:
			writeJSON(w, http.StatusOK, out)
		default:
			writeJSON(w, http.StatusOK, reply{})
		}
	}
}

// generate inserts synthetic rows with realistic width, spread over days.
func (a *testAPI) generate(r *http.Request) (any, error) {
	project := r.FormValue("project")
	if project == "" {
		project = testProject
	}
	leave, err := a.gate.Insert(r.Context())
	if err != nil {
		return nil, fmt.Errorf("generate: %w", err)
	}
	defer leave()
	sqlText := fmt.Sprintf(`
		INSERT INTO events (project_id, insert_id, event_type, event_properties, event_properties_num,
			user_id, device_id, session_id, user_properties, _ip, _ua, _browser, _os, _library, _ingest_origin,
			_url, _path, _path_clean, _hostname, _title, _geo_source, _geo_country, _geo_city, time)
		SELECT {project:UUID}, toString(generateUUIDv4(number)),
			['page_view','click','signup','purchase','api_call'][1 + rand(1) %% 5],
			map('plan', ['free','pro','team'][1 + rand(2) %% 3], 'ref', hex(rand64(3)), 'referrer', 'https://example.com/' || toString(rand(4) %% 500)),
			map('duration', rand(5) / 1000.0),
			'user-' || toString(rand(6) %% 50000), 'device-' || toString(rand(6) %% 60000), 'session-' || toString(intDiv(number + %[1]d, 12)),
			map('email_domain', 'example.com'), IPv4NumToString(rand(7)),
			'Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36 Chrome/' || toString(100 + rand(8) %% 40), 'Chrome', 'Linux', 'js', 'client',
			'https://example.com/p/' || toString(rand(9) %% 5000), '/p/' || toString(rand(9) %% 5000), '/p/:id', 'example.com',
			'Page ' || toString(rand(9) %% 5000), 'header', ['US','DE','JP'][1 + rand(10) %% 3], 'City ' || toString(rand(11) %% 300),
			now64(3) - toIntervalSecond(rand(12) %% ({days:UInt32} * 86400))
		FROM numbers({rows:UInt64})`, intParam(r, "offset", 0))
	return nil, a.app.CH.Exec(r.Context(), sqlText, //nolint:wrapcheck // shown as is
		db.Param("project", project),
		db.Param("days", intParam(r, "days", 1)),
		db.Param("rows", intParam(r, "rows", 1000)))
}

func (a *testAPI) insertProject(ctx context.Context, id string) error {
	_, err := a.app.DB.ExecContext(ctx, `
		INSERT INTO projects (id, name, public_key, secret_key_hash, secret_key_prefix, created_at)
		VALUES ($1, 'test', 'pk_' || $1, $1, '', 0) ON CONFLICT DO NOTHING`, id)
	if err != nil {
		return fmt.Errorf("insert project: %w", err)
	}
	return nil
}

// query runs one string-valued query with full rights.
func (a *testAPI) query(r *http.Request) (any, error) {
	return a.rows(r.Context(), r.FormValue("sql"))
}

func (a *testAPI) rows(ctx context.Context, text string) (out []string, err error) {
	rows, err := a.app.CH.Query(ctx, text)
	if err != nil {
		return nil, fmt.Errorf("query: %w", err)
	}
	defer func() { err = errors.Join(err, rows.Close()) }()
	for rows.Next() {
		var s string
		err = rows.Scan(&s)
		if err != nil {
			return nil, fmt.Errorf("read row: %w", err)
		}
		out = append(out, s)
	}
	err = rows.Err()
	if err != nil {
		return nil, fmt.Errorf("query: %w", err)
	}
	return out, nil
}

func intParam(r *http.Request, name string, fallback int) int {
	n, err := strconv.Atoi(r.FormValue(name))
	if err != nil || n < 0 {
		return fallback
	}
	return n
}
