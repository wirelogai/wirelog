package handler

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"time"

	"wirelog/internal/auth"
	"wirelog/internal/db"
	"wirelog/internal/middleware"
	"wirelog/internal/policy"
	"wirelog/internal/service"
	"wirelog/internal/views"

	chdriver "github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"github.com/go-chi/chi/v5"
)

const (
	homePath              = "/dashboard"
	projectViewDashboards = "dashboards"
	projectViewSetup      = "setup"
	eventCheckTimeout     = 2 * time.Second
	// restoreHint is how long Instance settings shows what to check after a restore.
	restoreHint = 30 * 24 * time.Hour
)

// PageHandler serves the web UI's pages.
type PageHandler struct {
	CH          chdriver.Conn
	Projects    *service.ProjectService
	PolicyCache *policy.Cache
	Instance    *InstanceHandler
	Admin       *auth.Admin
	Clients     *middleware.Clients
}

// page is what every signed-in page's sidebar needs, plus the page's own data.
type page struct {
	Projects []service.Project
	Project  *service.Project
	// BaseURL is how the browser reached this server; server-side examples use it.
	BaseURL string
	// PublicURL is where visitors' browsers send events; it may differ from BaseURL.
	PublicURL        string
	ProjectView      string
	ProjectViewTitle string
	AdminKey         service.AdminKey
	RestoredAt       time.Time
	UntrustedProxy   string
	Backup           backupState
	RetentionDays    int
	OnSettings       bool
	PublicURLSet     bool
	PublicURLNearby  bool
}

// ProjectList renders every project.
func (h *PageHandler) ProjectList(w http.ResponseWriter, r *http.Request) {
	h.render(w, r, "dashboard", &page{})
}

// Settings renders what belongs to the whole instance.
func (h *PageHandler) Settings(w http.ResponseWriter, r *http.Request) {
	key, err := h.Instance.Instance.AdminKey(r.Context())
	if err != nil {
		h.fail(w, err)
		return
	}
	restored, err := h.Instance.Instance.RestoredAt(r.Context())
	if err != nil {
		h.fail(w, err)
		return
	}
	if time.Since(restored) > restoreHint {
		restored = time.Time{}
	}
	state, err := h.Instance.backup(r.Context())
	if err != nil {
		h.fail(w, err)
		return
	}
	h.render(w, r, "settings", &page{OnSettings: true, AdminKey: key, RestoredAt: restored, Backup: state, UntrustedProxy: h.Clients.UntrustedProxy()})
}

// ProjectDetail renders one view of a project's workspace.
func (h *PageHandler) ProjectDetail(w http.ResponseWriter, r *http.Request) {
	view := chi.URLParam(r, "view")
	title, ok := projectViewTitle(view)
	if !ok {
		h.renderNotFound(w, r, "Page not found", "That project workspace does not exist.")
		return
	}
	project, err := h.Projects.GetByID(r.Context(), chi.URLParam(r, "projectID"))
	if errors.Is(err, service.ErrProjectNotFound) {
		h.renderNotFound(w, r, "Project not found", "We couldn't find that project.")
		return
	}
	if err != nil {
		h.fail(w, err)
		return
	}
	if view == "" {
		http.Redirect(w, r, "/project/"+project.ID+"/"+h.startView(r.Context(), project.ID), http.StatusSeeOther) //nolint:gosec // the ID comes from the database
		return
	}
	pol, err := h.PolicyCache.ForProject(r.Context(), project.ID)
	if err != nil {
		h.fail(w, err)
		return
	}
	publicURL, err := h.Instance.Instance.PublicURL(r.Context())
	if err != nil {
		h.fail(w, err)
		return
	}
	set := publicURL != ""
	if !set {
		publicURL = baseURL(r)
	}
	h.render(w, r, "project", &page{
		Project: project, ProjectView: view, ProjectViewTitle: title, RetentionDays: pol.RetentionDays,
		PublicURL: publicURL, PublicURLSet: set, PublicURLNearby: service.OnlyReachableNearby(publicURL),
	})
}

func projectViewTitle(view string) (string, bool) {
	switch view {
	case "", projectViewDashboards:
		return "Dashboards", true
	case "explore":
		return "Explore", true
	case projectViewSetup:
		return "Setup", true
	case "settings":
		return "Settings", true
	default:
		return "", false
	}
}

// NotFound renders a branded 404 page with recovery links.
func (h *PageHandler) NotFound(w http.ResponseWriter, r *http.Request) {
	h.renderNotFound(w, r, "Page not found", "The page you requested does not exist or may have moved.")
}

func (h *PageHandler) render(w http.ResponseWriter, r *http.Request, name string, p *page) {
	projects, err := h.Projects.List(r.Context())
	if err != nil {
		h.fail(w, err)
		return
	}
	p.Projects = projects
	p.BaseURL = baseURL(r)
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	views.Render(w, name, p)
}

func baseURL(r *http.Request) string {
	if middleware.IsHTTPS(r) {
		return "https://" + r.Host
	}
	return "http://" + r.Host
}

func (*PageHandler) fail(w http.ResponseWriter, err error) {
	log.Printf("page: %v", err)
	http.Error(w, "Internal error", http.StatusInternalServerError)
}

// startView sends a project without events to Setup, and others to Dashboards.
func (h *PageHandler) startView(ctx context.Context, projectID string) string {
	hasEvents, err := h.projectHasEvents(ctx, projectID)
	if err != nil {
		log.Printf("project page: %v", err)
	} else if !hasEvents {
		return projectViewSetup
	}
	return projectViewDashboards
}

func (h *PageHandler) projectHasEvents(ctx context.Context, projectID string) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, eventCheckTimeout)
	defer cancel()
	var found uint64
	err := h.CH.QueryRow(ctx,
		"SELECT count() FROM (SELECT 1 FROM events PREWHERE project_id = {projectID:UUID} LIMIT 1)",
		db.Param("projectID", projectID)).Scan(&found)
	if err != nil {
		return false, fmt.Errorf("check project events: %w", err)
	}
	return found > 0, nil
}

func (h *PageHandler) renderNotFound(w http.ResponseWriter, r *http.Request, title, message string) {
	primaryHref := "/login"
	primaryLabel := "Go to login"
	if h.Admin.SignedIn(r) {
		primaryHref = homePath
		primaryLabel = "Go to projects"
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(http.StatusNotFound)
	views.Render(w, "404", map[string]any{
		"Title":        title,
		"Message":      message,
		"Path":         r.URL.Path,
		"PrimaryHref":  primaryHref,
		"PrimaryLabel": primaryLabel,
	})
}
