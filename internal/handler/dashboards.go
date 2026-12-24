package handler

import (
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"strings"
	"time"

	"wirelog/internal/middleware"
	"wirelog/internal/ratelimit"
	"wirelog/internal/service"

	"github.com/go-chi/chi/v5"
)

const maxDashboardSyncBytes = 1 << 20
const dashboardSyncsPerMinute = 60

// DashboardHandler serves dashboard sync and authenticated project reads.
type DashboardHandler struct {
	Dashboards *service.DashboardService
	Limiter    *ratelimit.Limiter
	Answers    *Answers
}

// Sync stores a dashboard version in the API key's authenticated project.
func (h *DashboardHandler) Sync(w http.ResponseWriter, r *http.Request) {
	project := middleware.ProjectFromCtx(r.Context())
	if !h.allow(w, project.ID) {
		return
	}
	if !strings.HasPrefix(strings.ToLower(r.Header.Get("Content-Type")), "application/json") {
		http.Error(w, `{"error":"content type must be application/json"}`, http.StatusUnsupportedMediaType)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxDashboardSyncBytes)
	var req struct {
		SourceYAML string `json:"source_yaml"`
		Visibility string `json:"visibility,omitempty"`
	}
	decoder := json.NewDecoder(r.Body)
	decoder.DisallowUnknownFields()
	err := decoder.Decode(&req)
	if err != nil {
		if _, tooLarge := errors.AsType[*http.MaxBytesError](err); tooLarge {
			http.Error(w, `{"error":"dashboard sync payload too large"}`, http.StatusRequestEntityTooLarge)
			return
		}
		http.Error(w, `{"error":"invalid dashboard sync payload"}`, http.StatusBadRequest)
		return
	}
	if decoder.Decode(&struct{}{}) != io.EOF {
		http.Error(w, `{"error":"invalid dashboard sync payload"}`, http.StatusBadRequest)
		return
	}
	key, err := pathParam(r, "dashboardKey")
	if err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	// The answer repeats the dashboard. Room for it comes first: once the dashboard
	// is stored, the caller has to hear so.
	release, err := h.Answers.hold("dashboard-sync:"+project.ID, maxDashboardSyncBytes)
	if err != nil {
		writeQueryFailure(w, project.ID, err)
		return
	}
	defer release()
	result, err := h.Dashboards.Sync(r.Context(), &service.SyncDashboardCommand{
		ProjectID:  project.ID,
		Key:        key,
		SourceYAML: req.SourceYAML,
		Visibility: req.Visibility,
	})
	if err != nil {
		writeDashboardError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, result)
}

// Delete removes a dashboard and its versions from the API key's project.
func (h *DashboardHandler) Delete(w http.ResponseWriter, r *http.Request) {
	project := middleware.ProjectFromCtx(r.Context())
	if !h.allow(w, project.ID) {
		return
	}
	key, err := pathParam(r, "dashboardKey")
	if err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	err = h.Dashboards.Delete(r.Context(), project.ID, key)
	if err != nil {
		writeDashboardError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// List returns the project's dashboards.
func (h *DashboardHandler) List(w http.ResponseWriter, r *http.Request) {
	dashboards, err := h.Dashboards.List(r.Context(), middleware.ProjectFromCtx(r.Context()).ID)
	if err != nil {
		http.Error(w, `{"error":"failed to list dashboards"}`, http.StatusInternalServerError)
		return
	}
	writeJSON(w, http.StatusOK, dashboards)
}

// Get returns one of the project's dashboards.
func (h *DashboardHandler) Get(w http.ResponseWriter, r *http.Request) {
	projectID := middleware.ProjectFromCtx(r.Context()).ID
	record, err := h.Dashboards.Get(r.Context(), projectID, chi.URLParam(r, "dashboardID"))
	if errors.Is(err, service.ErrDashboardNotFound) {
		http.Error(w, `{"error":"dashboard not found"}`, http.StatusNotFound)
		return
	}
	if err != nil {
		http.Error(w, `{"error":"failed to get dashboard"}`, http.StatusInternalServerError)
		return
	}
	contentType, body, err := encodeAnswer(record)
	if err != nil {
		writeQueryFailure(w, projectID, err)
		return
	}
	release, err := h.Answers.hold(queryCaller(r, projectID), len(body))
	if err != nil {
		writeQueryFailure(w, projectID, err)
		return
	}
	defer release()
	w.Header().Set("Content-Type", contentType)
	writeBytes(w, body)
}

func (h *DashboardHandler) allow(w http.ResponseWriter, projectID string) bool {
	wait := h.Limiter.Take(time.Now(), ratelimit.Check{
		Key: "dashboard-sync:" + projectID, Window: time.Minute, Limit: dashboardSyncsPerMinute,
	})
	if wait > 0 {
		middleware.TooMany(w, wait, "dashboard sync rate limit exceeded")
	}
	return wait == 0
}

func writeDashboardError(w http.ResponseWriter, err error) {
	if errors.Is(err, service.ErrDashboardInvalid) {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	if errors.Is(err, service.ErrDashboardLimit) {
		writeError(w, http.StatusForbidden, err)
		return
	}
	if errors.Is(err, service.ErrDashboardNotFound) {
		writeError(w, http.StatusNotFound, err)
		return
	}
	log.Printf("dashboard change: %v", err)
	http.Error(w, `{"error":"dashboard change failed"}`, http.StatusInternalServerError)
}
