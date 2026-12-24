package handler

import (
	"encoding/json"
	"errors"
	"net/http"
	"time"

	"wirelog/internal/middleware"
	"wirelog/internal/service"

	"github.com/go-chi/chi/v5"
)

type projectKeyResponse struct {
	CreatedAt  time.Time  `json:"created_at"`
	LastUsedAt *time.Time `json:"last_used_at,omitempty"`
	ID         string     `json:"id"`
	Name       string     `json:"name"`
	Kind       string     `json:"kind"`
	KeyHint    string     `json:"key_hint"`
	// Key is present only when it was just made.
	Key string `json:"key,omitempty"`
}

func toProjectKeyResponse(k *service.ProjectKey, rawKey string) projectKeyResponse {
	return projectKeyResponse{
		CreatedAt:  k.CreatedAt,
		LastUsedAt: k.LastUsedAt,
		ID:         k.ID,
		Name:       k.Name,
		Kind:       string(k.Kind),
		KeyHint:    k.KeyHint,
		Key:        rawKey,
	}
}

// ListKeys returns a project's additional public and secret keys.
func (h *ProjectHandler) ListKeys(w http.ResponseWriter, r *http.Request) {
	keys, err := h.Projects.ListKeys(r.Context(), middleware.ProjectFromCtx(r.Context()).ID)
	if err != nil {
		http.Error(w, `{"error":"failed to list keys"}`, http.StatusInternalServerError)
		return
	}
	resp := make([]projectKeyResponse, 0, len(keys))
	for i := range keys {
		resp = append(resp, toProjectKeyResponse(&keys[i], ""))
	}
	writeJSON(w, http.StatusOK, resp)
}

// CreateKey mints an additional named key and returns it once.
func (h *ProjectHandler) CreateKey(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Name string `json:"name"`
		Kind string `json:"kind"`
	}
	err := json.NewDecoder(r.Body).Decode(&req)
	if err != nil {
		http.Error(w, `{"error":"invalid JSON"}`, http.StatusBadRequest)
		return
	}
	name, ok := cleanName(req.Name)
	if !ok {
		http.Error(w, `{"error":"name required (max 100 characters)"}`, http.StatusBadRequest)
		return
	}

	projectID := middleware.ProjectFromCtx(r.Context()).ID
	rawKey, key, err := h.Projects.CreateKey(r.Context(), projectID, name, service.ProjectKeyKind(req.Kind))
	switch {
	case errors.Is(err, service.ErrInvalidProjectKeyKind):
		http.Error(w, `{"error":"kind must be public or secret"}`, http.StatusBadRequest)
	case errors.Is(err, service.ErrProjectKeyLimit):
		http.Error(w, `{"error":"project key limit reached"}`, http.StatusForbidden)
	case err != nil:
		http.Error(w, `{"error":"failed to create key"}`, http.StatusInternalServerError)
	default:
		writeJSON(w, http.StatusCreated, toProjectKeyResponse(key, rawKey))
	}
}

// RevokeKey deletes an additional project key; it stops working immediately.
func (h *ProjectHandler) RevokeKey(w http.ResponseWriter, r *http.Request) {
	projectID := middleware.ProjectFromCtx(r.Context()).ID
	err := h.Projects.RevokeKey(r.Context(), projectID, chi.URLParam(r, "keyID"))
	switch {
	case errors.Is(err, service.ErrProjectKeyNotFound):
		http.Error(w, `{"error":"key not found"}`, http.StatusNotFound)
	case err != nil:
		http.Error(w, `{"error":"failed to revoke key"}`, http.StatusInternalServerError)
	default:
		w.WriteHeader(http.StatusNoContent)
	}
}
