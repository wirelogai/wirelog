package handler

import (
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"

	"wirelog/internal/middleware"
	"wirelog/internal/policy"
)

// PolicyHandler shows and replaces the instance-wide policy, or a project's when
// the path names one.
type PolicyHandler struct {
	Policies *policy.Cache
}

type policyResponse struct {
	// Policy holds only the fields that are set at this level.
	Policy json.RawMessage `json:"policy"`
	// Effective holds every field, with the inherited ones filled in.
	Effective policy.Policy `json:"effective"`
}

// Get returns a policy as it is set and as it takes effect.
func (h *PolicyHandler) Get(w http.ResponseWriter, r *http.Request) {
	projectID := ""
	if project := middleware.ProjectFromCtx(r.Context()); project != nil {
		projectID = project.ID
	}
	stored, err := h.Policies.Stored(r.Context(), projectID)
	if err != nil {
		h.fail(w, err)
		return
	}
	effective, err := h.Policies.ForProject(r.Context(), projectID)
	if err != nil {
		h.fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, policyResponse{Policy: stored, Effective: effective.Policy})
}

// Put replaces a policy with the fields in the body. {} inherits everything.
func (h *PolicyHandler) Put(w http.ResponseWriter, r *http.Request) {
	projectID := ""
	if project := middleware.ProjectFromCtx(r.Context()); project != nil {
		projectID = project.ID
	}
	body, err := io.ReadAll(r.Body) // the route limits its size
	if err != nil {
		http.Error(w, `{"error":"failed to read body"}`, http.StatusBadRequest)
		return
	}
	err = h.Policies.Store(r.Context(), projectID, body)
	if errors.Is(err, policy.ErrInvalid) {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	if err != nil {
		h.fail(w, err)
		return
	}
	h.Get(w, r)
}

func (*PolicyHandler) fail(w http.ResponseWriter, err error) {
	log.Printf("policy: %v", err)
	http.Error(w, `{"error":"internal error"}`, http.StatusInternalServerError)
}
