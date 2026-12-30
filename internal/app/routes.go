package app

import (
	"crypto/sha256"
	"encoding/hex"
	"io"
	"io/fs"
	"log"
	"net/http"
	"path"
	"strings"
	"sync"
	"time"

	"wirelog/internal/auth"
	"wirelog/internal/handler"
	"wirelog/internal/middleware"
	"wirelog/internal/policy"
	"wirelog/internal/ratelimit"
	"wirelog/internal/service"
	"wirelog/public"

	"github.com/go-chi/chi/v5"
	chimw "github.com/go-chi/chi/v5/middleware"
)

const (
	maxAPIBodyBytes = 1 << 20
)

func (a *App) routes(opts *Options, admin *auth.Admin, addressKey []byte, limiter *ratelimit.Limiter) http.Handler {
	r := chi.NewRouter()
	clients := middleware.NewClients(opts.Config.TrustedProxies, opts.Config.TrustPrivatePeers)
	r.Use(clients.Resolve)
	r.Use(chimw.GetHead)
	r.Use(safeRequestLogger)
	r.Use(chimw.Recoverer)
	r.Use(securityHeaders)
	r.Use(cors(a.Policies))

	r.Get("/healthz", func(w http.ResponseWriter, _ *http.Request) { writeText(w, "ok") })
	r.Get("/readyz", a.ready(opts.Backups, opts.IngestReady))

	keyAuth := &middleware.APIKeyAuth{Projects: a.Projects, Tokens: a.Tokens, PolicyCache: a.Policies}
	callerLimits := &middleware.RateLimitMiddleware{Limiter: limiter, PolicyCache: a.Policies}
	projectLimits := handler.NewIngestLimits(a.Policies, limiter)
	track := &handler.TrackHandler{
		IngestLimits: projectLimits, Buffer: a.Buffer, AddressKey: addressKey, CloudflareLocation: opts.Config.CloudflareLocation,
	}
	identify := &handler.IdentifyHandler{IngestLimits: projectLimits, Identity: a.Identity}
	answers := handler.NewAnswers()
	lowMemory := opts.Config.ClickHouseMemoryMB > 0 && opts.Config.ClickHouseMemoryMB < 1024
	a.queries = &handler.QueryHandler{CH: a.QueryCH, Usage: a.Usage, PolicyCache: a.Policies, Limiter: limiter, Answers: answers, LowMemory: lowMemory}
	dashboards := &handler.DashboardHandler{Dashboards: service.NewDashboardService(a.DB), Limiter: limiter, Answers: answers}
	gdpr := &handler.GDPRHandler{Erasures: a.Erasures, Limiter: limiter}
	projects := &handler.ProjectHandler{Projects: a.Projects, Usage: a.Usage, CH: a.CH, Gate: a.gate}
	tokens := &handler.TokenHandler{Tokens: a.Tokens}

	// Called with a project key or access token.
	r.Group(func(r chi.Router) {
		r.Use(middleware.RequireReady(opts.IngestReady), keyAuth.Require(middleware.ScopeTrack), callerLimits.Middleware)
		r.Post("/track", track.Handle)
		r.Post("/identify", identify.Handle)
	})
	r.With(keyAuth.Require(middleware.ScopeQuery)).Post("/query", a.queries.Handle)
	r.With(keyAuth.Require(middleware.ScopeDashboards)).Put("/api/dashboard-sync/{dashboardKey}", dashboards.Sync)
	r.With(keyAuth.Require(middleware.ScopeDashboards)).Delete("/api/dashboard-sync/{dashboardKey}", dashboards.Delete)
	r.With(keyAuth.Require(middleware.ScopeAdmin)).Delete("/api/gdpr/users/{userID}", gdpr.DeleteUser)
	r.With(keyAuth.Require(middleware.ScopeAdmin)).Get("/api/gdpr/users/{userID}/export", gdpr.ExportUser)

	projectRoutes := func(r chi.Router) {
		r.Get("/", projects.List)
		r.Post("/", projects.Create)
		r.With(middleware.RequireProject(a.Projects)).Get("/{projectID}", projects.Get)
		r.With(middleware.RequireProject(a.Projects)).Delete("/{projectID}", projects.Delete)
		r.With(middleware.RequireProject(a.Projects)).Get("/{projectID}/usage", projects.GetUsage)
		r.With(middleware.RequireProject(a.Projects)).Post("/{projectID}/rotate-secret-key", projects.RotateSecretKey)
		r.With(middleware.RequireProject(a.Projects)).Post("/{projectID}/rotate-public-key", projects.RotatePublicKey)
	}

	instance := &handler.InstanceHandler{Instance: a.Instance, Erasures: a.Erasures, Backups: opts.Backups}

	policies := &handler.PolicyHandler{Policies: a.Policies}

	// Called with the instance admin key.
	r.Route("/api/admin", func(r chi.Router) {
		r.Use(middleware.RequireAdminKey(a.Instance), chimw.RequestSize(maxAPIBodyBytes))
		r.Route("/projects", func(r chi.Router) {
			projectRoutes(r)
			r.With(middleware.RequireProject(a.Projects)).Get("/{projectID}/policy", policies.Get)
			r.With(middleware.RequireProject(a.Projects)).Put("/{projectID}/policy", policies.Put)
		})
		r.Get("/policy", policies.Get)
		r.Put("/policy", policies.Put)
		r.Get("/backup", instance.GetBackup)
		r.Post("/backup", instance.StartBackup)
	})

	// Called by the web UI.
	r.Group(func(r chi.Router) {
		r.Use(middleware.RequireAdmin(admin), middleware.SameOriginUnsafe, chimw.RequestSize(maxAPIBodyBytes))
		r.Post("/api/instance/admin-key", instance.RotateAdminKey)
		r.Put("/api/instance/public-url", instance.SetPublicURL)
		r.Get("/api/instance/backup", instance.GetBackup)
		r.Post("/api/instance/backup", instance.StartBackup)
		r.Route("/api/projects", func(r chi.Router) {
			projectRoutes(r)
			r.Group(func(r chi.Router) {
				r.Use(middleware.RequireProject(a.Projects))
				r.Post("/{projectID}/query", a.queries.Handle)
				r.Get("/{projectID}/dashboards", dashboards.List)
				r.Get("/{projectID}/dashboards/{dashboardID}", dashboards.Get)
				r.Get("/{projectID}/keys", projects.ListKeys)
				r.Post("/{projectID}/keys", projects.CreateKey)
				r.Delete("/{projectID}/keys/{keyID}", projects.RevokeKey)
				r.Get("/{projectID}/tokens", tokens.List)
				r.Post("/{projectID}/tokens", tokens.Create)
				r.Delete("/{projectID}/tokens/{tokenID}", tokens.Revoke)
			})
		})
	})

	// Pages.
	login := &handler.LoginHandler{Admin: admin, Limiter: ratelimit.New()}
	pages := &handler.PageHandler{CH: a.CH, Projects: a.Projects, PolicyCache: a.Policies, Instance: instance, Admin: admin, Clients: clients}
	r.Get("/", http.RedirectHandler("/dashboard", http.StatusSeeOther).ServeHTTP)
	r.Get("/login", login.Page)
	r.With(middleware.SameOriginUnsafe).Post("/login", login.SignIn)
	r.With(middleware.SameOriginUnsafe).Post("/logout", login.SignOut)
	r.Group(func(r chi.Router) {
		r.Use(middleware.RequireAdmin(admin))
		r.Get("/dashboard", pages.ProjectList)
		r.Get("/settings", pages.Settings)
		r.Get("/project/{projectID}", pages.ProjectDetail)
		r.Get("/project/{projectID}/{view}", pages.ProjectDetail)
	})
	assets := staticAssets(http.FileServerFS(public.Files))
	r.Handle("/public/*", http.StripPrefix("/public", assets))
	r.Method(http.MethodGet, scriptPath, assets)
	r.NotFound(pages.NotFound)
	return r
}

func writeText(w http.ResponseWriter, text string) {
	_, _ = w.Write([]byte(text)) //nolint:errcheck // the caller hung up; nothing to do
}

// staticAssets lets other sites load the browser client. Paths are those in public/. Files in the binary have
// no modification time, so browsers check for changes with a per-file tag computed
// on first request rather than reading every embedded asset at start-up.
func staticAssets(next http.Handler) http.Handler {
	var (
		mu    sync.RWMutex
		etags = make(map[string]string)
	)
	etagFor := func(name string) string {
		if !fs.ValidPath(name) {
			return ""
		}
		mu.RLock()
		tag, ok := etags[name]
		mu.RUnlock()
		if ok {
			return tag
		}
		f, err := public.Files.Open(name)
		if err != nil {
			return ""
		}
		defer func() { _ = f.Close() }()
		info, err := f.Stat()
		if err != nil || info.IsDir() {
			return ""
		}
		hash := sha256.New()
		_, err = io.Copy(hash, f)
		if err != nil {
			return ""
		}
		tag = `"` + hex.EncodeToString(hash.Sum(nil)[:8]) + `"`
		mu.Lock()
		etags[name] = tag
		mu.Unlock()
		return tag
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		name := strings.TrimPrefix(path.Clean(r.URL.Path), "/")
		tag := etagFor(name)
		if tag != "" {
			w.Header().Set("ETag", tag)
		}
		w.Header().Set("Cache-Control", "public, max-age=60")
		w.Header().Set("Access-Control-Allow-Origin", "*")
		next.ServeHTTP(w, r)
	})
}

func securityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("Referrer-Policy", "strict-origin-when-cross-origin")
		w.Header().Set("Content-Security-Policy", "object-src 'none'; base-uri 'none'; frame-ancestors 'none'")
		if middleware.IsHTTPS(r) {
			w.Header().Set("Strict-Transport-Security", "max-age=63072000")
		}
		next.ServeHTTP(w, r)
	})
}

// cors lets any site send events, and only allowed origins use the rest of the API.
func cors(policies *policy.Cache) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			ingest := takesEvents(r.URL.Path)
			restricted := r.URL.Path == "/query" || strings.HasPrefix(r.URL.Path, "/api/")
			if !ingest && !restricted {
				next.ServeHTTP(w, r)
				return
			}

			// Caches treat only the Authorization header as a sign of a private answer.
			w.Header().Set("Cache-Control", "private, no-store")
			w.Header().Set("Access-Control-Expose-Headers", "Retry-After")
			origin := r.Header.Get("Origin")
			switch {
			case ingest:
				w.Header().Set("Access-Control-Allow-Origin", "*")
			case origin != "":
				w.Header().Add("Vary", "Origin")
				global, err := policies.Global(r.Context())
				if err != nil {
					http.Error(w, `{"error":"internal error"}`, http.StatusInternalServerError)
					return
				}
				if !middleware.OriginAllowed(r, origin, global.AllowedOrigins) {
					http.Error(w, `{"error":"origin not allowed"}`, http.StatusForbidden)
					return
				}
				w.Header().Set("Access-Control-Allow-Origin", origin)
			}
			w.Header().Set("Access-Control-Allow-Headers", "Content-Type, X-API-Key")
			// Or a browser on another site can't tell how long to wait.
			w.Header().Set("Access-Control-Expose-Headers", "Retry-After")
			if r.Method == http.MethodOptions {
				w.Header().Set("Access-Control-Allow-Methods", "POST, PUT, GET, OPTIONS, DELETE")
				if ingest {
					// The answer never changes, and browsers otherwise ask again every few seconds.
					w.Header().Set("Access-Control-Max-Age", "86400")
				}
				w.WriteHeader(http.StatusNoContent)
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}

// scriptPath is where sites load the browser client from. /public/wirelog.js works too.
const scriptPath = "/wirelog.js"

const erasurePath = "/api/gdpr/users/"

// quietFormatter leaves out the requests that come all the time, unless they fail.
type quietFormatter struct{ chimw.LogFormatter }

type quietEntry struct{ chimw.LogEntry }

// NewLogEntry implements chimw.LogFormatter.
func (f quietFormatter) NewLogEntry(r *http.Request) chimw.LogEntry {
	entry := f.LogFormatter.NewLogEntry(r)
	switch r.URL.Path {
	case "/track", "/identify", "/readyz", "/healthz":
		return quietEntry{entry}
	default:
		return entry
	}
}

// Write implements chimw.LogEntry.
func (e quietEntry) Write(status, bytes int, header http.Header, elapsed time.Duration, extra any) {
	if status >= http.StatusBadRequest {
		e.LogEntry.Write(status, bytes, header, elapsed, extra)
	}
}

// maxLoggedText bounds what a caller can add to the log with one request.
const maxLoggedText = 300

// safeRequestLogger logs requests without their query, which can hold keys, or
// the user an erasure is about.
func safeRequestLogger(next http.Handler) http.Handler {
	logger := chimw.RequestLogger(quietFormatter{&chimw.DefaultLogFormatter{Logger: log.Default(), NoColor: true}})(next)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		logged := r.Clone(r.Context())
		logged.RequestURI = loggedText(loggedPath(r))
		logged.Host = loggedText(r.Host)
		logger.ServeHTTP(w, logged)
	})
}

func loggedText(text string) string {
	if len(text) > maxLoggedText {
		return text[:maxLoggedText] + "..."
	}
	return text
}

func loggedPath(r *http.Request) string {
	escaped := r.URL.EscapedPath()
	if rest, ok := strings.CutPrefix(escaped, erasurePath); ok {
		if strings.HasSuffix(rest, "/export") {
			return erasurePath + "[redacted]/export"
		}
		return erasurePath + "[redacted]"
	}
	return escaped
}
