package handler

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"wirelog/internal/db"
	"wirelog/internal/gate"
	"wirelog/internal/middleware"
	"wirelog/internal/service"

	chdriver "github.com/ClickHouse/clickhouse-go/v2/lib/driver"
)

// ProjectHandler manages projects. The admin API and the web UI share it.
type ProjectHandler struct {
	Projects *service.ProjectService
	Usage    *service.UsageService
	CH       chdriver.Conn
	Gate     *gate.Gate
}

type projectResponse struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	PublicKey string `json:"public_key"`
	// SecretKey is present only when it was just made.
	SecretKey string `json:"secret_key,omitempty"`
	CreatedAt string `json:"created_at"`
}

func toProjectResponse(p *service.Project, secretKey string) projectResponse {
	return projectResponse{
		ID:        p.ID,
		Name:      p.Name,
		PublicKey: p.PublicKey,
		SecretKey: secretKey,
		CreatedAt: p.CreatedAt.UTC().Format(time.RFC3339),
	}
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	encodeJSON(w, v)
}

// writeError answers with a message meant for the caller.
func writeError(w http.ResponseWriter, status int, err error) {
	writeJSON(w, status, map[string]string{"error": err.Error()})
}

// List returns every project.
func (h *ProjectHandler) List(w http.ResponseWriter, r *http.Request) {
	projects, err := h.Projects.List(r.Context())
	if err != nil {
		http.Error(w, `{"error":"failed to list projects"}`, http.StatusInternalServerError)
		return
	}
	resp := make([]projectResponse, 0, len(projects))
	for i := range projects {
		resp = append(resp, toProjectResponse(&projects[i], ""))
	}
	writeJSON(w, http.StatusOK, resp)
}

// Create makes a project and returns its secret key once.
func (h *ProjectHandler) Create(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Name string `json:"name"`
	}
	err := json.NewDecoder(r.Body).Decode(&req)
	name, ok := cleanName(req.Name)
	if err != nil || !ok {
		http.Error(w, `{"error":"name required (max 100 characters)"}`, http.StatusBadRequest)
		return
	}
	project, secretKey, err := h.Projects.Create(r.Context(), name)
	if err != nil {
		log.Printf("create project: %v", err)
		http.Error(w, `{"error":"failed to create project"}`, http.StatusInternalServerError)
		return
	}
	writeJSON(w, http.StatusCreated, toProjectResponse(project, secretKey))
}

// Get returns one project.
func (h *ProjectHandler) Get(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, toProjectResponse(middleware.ProjectFromCtx(r.Context()), ""))
}

// RotateSecretKey replaces a project's default secret key and returns the new one once.
func (h *ProjectHandler) RotateSecretKey(w http.ResponseWriter, r *http.Request) {
	project := middleware.ProjectFromCtx(r.Context())
	secretKey, err := h.Projects.RotateSecretKey(r.Context(), project.ID)
	if err != nil {
		log.Printf("rotate secret key: %v", err)
		http.Error(w, `{"error":"failed to rotate secret key"}`, http.StatusInternalServerError)
		return
	}
	writeJSON(w, http.StatusOK, toProjectResponse(project, secretKey))
}

// RotatePublicKey replaces a project's default public key.
func (h *ProjectHandler) RotatePublicKey(w http.ResponseWriter, r *http.Request) {
	project := *middleware.ProjectFromCtx(r.Context())
	var err error
	project.PublicKey, err = h.Projects.RotatePublicKey(r.Context(), project.ID)
	if err != nil {
		log.Printf("rotate public key: %v", err)
		http.Error(w, `{"error":"failed to rotate public key"}`, http.StatusInternalServerError)
		return
	}
	writeJSON(w, http.StatusOK, toProjectResponse(&project, ""))
}

// Delete removes a project and all its data.
func (h *ProjectHandler) Delete(w http.ResponseWriter, r *http.Request) {
	project := middleware.ProjectFromCtx(r.Context())
	if !confirmDeleteProject(w, r, project.Name) {
		return
	}
	extendWrite(w, eraseTimeout)
	// A caller who hangs up would otherwise leave half of the project behind.
	ctx := context.WithoutCancel(r.Context())
	// A backup sees the project with all of its events, or neither.
	leave, err := h.Gate.Delete(ctx)
	if err == nil {
		defer leave()
		err = h.Projects.DeleteWithEvents(ctx, project.ID, func(ctx context.Context) error {
			return service.DeleteProjectEvents(ctx, h.CH, project.ID)
		})
	}
	if errors.Is(err, service.ErrProjectNotFound) {
		http.Error(w, `{"error":"project not found"}`, http.StatusNotFound)
		return
	}
	if err != nil {
		log.Printf("delete project (project=%s): %v", project.ID, db.LogText(err))
		http.Error(w, `{"error":"failed to delete project"}`, http.StatusInternalServerError)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// GetUsage returns a project's daily usage.
// Query params: ?from=YYYY-MM-DD&to=YYYY-MM-DD (defaults to the current month).
func (h *ProjectHandler) GetUsage(w http.ResponseWriter, r *http.Request) {
	now := time.Now().UTC()
	from, to := r.URL.Query().Get("from"), r.URL.Query().Get("to")
	if from == "" {
		from = now.Format("2006-01") + "-01"
	}
	if to == "" {
		to = now.Format(time.DateOnly)
	}
	_, err := time.Parse(time.DateOnly, from)
	if err != nil {
		http.Error(w, `{"error":"invalid from date, use YYYY-MM-DD"}`, http.StatusBadRequest)
		return
	}
	_, err = time.Parse(time.DateOnly, to)
	if err != nil {
		http.Error(w, `{"error":"invalid to date, use YYYY-MM-DD"}`, http.StatusBadRequest)
		return
	}
	usage, err := h.Usage.List(r.Context(), middleware.ProjectFromCtx(r.Context()).ID, from, to)
	if err != nil {
		http.Error(w, `{"error":"failed to query usage"}`, http.StatusInternalServerError)
		return
	}
	writeJSON(w, http.StatusOK, usage)
}

const maxNameLen = 100

// cleanName trims a project, key, or token name and reports whether it is usable.
func cleanName(name string) (string, bool) {
	name = strings.TrimSpace(name)
	return name, name != "" && utf8.RuneCountInString(name) <= maxNameLen
}

func confirmDeleteProject(w http.ResponseWriter, r *http.Request, name string) bool {
	if !strings.Contains(strings.ToLower(r.Header.Get("Content-Type")), "application/json") {
		http.Error(w, `{"error":"content-type application/json required"}`, http.StatusBadRequest)
		return false
	}
	var req struct {
		ProjectName        string `json:"project_name"`
		ProjectNameConfirm string `json:"project_name_confirm"`
	}
	err := json.NewDecoder(r.Body).Decode(&req)
	if err != nil {
		http.Error(w, `{"error":"invalid JSON"}`, http.StatusBadRequest)
		return false
	}
	if req.ProjectName == "" || req.ProjectNameConfirm == "" {
		http.Error(w, `{"error":"project name confirmation required"}`, http.StatusBadRequest)
		return false
	}
	if req.ProjectName != name || req.ProjectNameConfirm != name {
		http.Error(w, `{"error":"project name does not match"}`, http.StatusBadRequest)
		return false
	}
	return true
}
