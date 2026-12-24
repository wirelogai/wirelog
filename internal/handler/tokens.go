package handler

import (
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"time"

	"wirelog/internal/middleware"
	"wirelog/internal/service"

	"github.com/go-chi/chi/v5"
)

// TokenHandler manages a project's access tokens.
type TokenHandler struct {
	Tokens *service.TokenService
}

type tokenResponse struct {
	ExpiresAt   *time.Time `json:"expires_at,omitempty"`
	LastUsedAt  *time.Time `json:"last_used_at,omitempty"`
	CreatedAt   time.Time  `json:"created_at"`
	ID          string     `json:"id"`
	Name        string     `json:"name"`
	TokenPrefix string     `json:"token_prefix"`
	// Token is present only when it was just made.
	Token  string   `json:"token,omitempty"`
	Scopes []string `json:"scopes"`
}

func toTokenResponse(t *service.AccessToken, rawToken string) tokenResponse {
	return tokenResponse{
		ExpiresAt:   t.ExpiresAt,
		LastUsedAt:  t.LastUsedAt,
		CreatedAt:   t.CreatedAt,
		ID:          t.ID,
		Name:        t.Name,
		TokenPrefix: t.TokenPrefix,
		Token:       rawToken,
		Scopes:      t.Scopes,
	}
}

// Create mints a scoped access token and returns it once.
func (h *TokenHandler) Create(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Name      string   `json:"name"`
		ExpiresIn string   `json:"expires_in"`
		Scopes    []string `json:"scopes"`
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

	var expiresAt *time.Time
	if req.ExpiresIn != "" {
		d, parseErr := time.ParseDuration(req.ExpiresIn)
		if parseErr != nil || d <= 0 {
			http.Error(w, `{"error":"invalid expires_in"}`, http.StatusBadRequest)
			return
		}
		t := time.Now().Add(d).UTC().Truncate(time.Millisecond)
		expiresAt = &t
	}

	if len(req.Scopes) == 0 {
		http.Error(w, `{"error":"scopes required"}`, http.StatusBadRequest)
		return
	}
	for _, scope := range req.Scopes {
		if !slices.Contains(middleware.AllScopes(), scope) {
			http.Error(w, `{"error":"invalid token scope"}`, http.StatusBadRequest)
			return
		}
	}

	rawToken, token, err := h.Tokens.Create(r.Context(), middleware.ProjectFromCtx(r.Context()).ID, name, req.Scopes, expiresAt)
	if err != nil {
		http.Error(w, `{"error":"failed to create token"}`, http.StatusInternalServerError)
		return
	}
	writeJSON(w, http.StatusCreated, toTokenResponse(token, rawToken))
}

// List returns a project's access tokens.
func (h *TokenHandler) List(w http.ResponseWriter, r *http.Request) {
	tokens, err := h.Tokens.ListByProject(r.Context(), middleware.ProjectFromCtx(r.Context()).ID)
	if err != nil {
		http.Error(w, `{"error":"failed to list tokens"}`, http.StatusInternalServerError)
		return
	}
	resp := make([]tokenResponse, 0, len(tokens))
	for i := range tokens {
		resp = append(resp, toTokenResponse(&tokens[i], ""))
	}
	writeJSON(w, http.StatusOK, resp)
}

// Revoke deletes an access token; it stops working immediately.
func (h *TokenHandler) Revoke(w http.ResponseWriter, r *http.Request) {
	err := h.Tokens.Revoke(r.Context(), middleware.ProjectFromCtx(r.Context()).ID, chi.URLParam(r, "tokenID"))
	switch {
	case errors.Is(err, service.ErrTokenNotFound):
		http.Error(w, `{"error":"token not found"}`, http.StatusNotFound)
	case err != nil:
		http.Error(w, `{"error":"failed to revoke token"}`, http.StatusInternalServerError)
	default:
		w.WriteHeader(http.StatusNoContent)
	}
}
