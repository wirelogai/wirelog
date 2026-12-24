package handler

import (
	"bytes"
	"encoding/json"
	"errors"
	"log"
	"maps"
	"net/http"
	"slices"
	"strings"

	"wirelog/internal/db"
	"wirelog/internal/middleware"
	"wirelog/internal/policy"
	"wirelog/internal/service"
)

// IdentifyRequest is the inbound body for the identify endpoint.
type IdentifyRequest struct {
	UserID          string                  `json:"user_id"`
	DeviceID        string                  `json:"device_id,omitempty"`
	UserProperties  map[string]any          `json:"user_properties,omitempty"`
	UserPropertyOps service.UserPropertyOps `json:"user_property_ops"`
}

// IdentifyHandler handles identity/profile updates.
type IdentifyHandler struct {
	*IngestLimits

	Identity *service.IdentityService
}

// Handle processes identify requests and applies profile operations.
func (h *IdentifyHandler) Handle(w http.ResponseWriter, r *http.Request) {
	in := h.read(w, r)
	if in == nil {
		return
	}
	defer in.release()

	var req IdentifyRequest
	var err error
	in.decode(func() {
		dec := json.NewDecoder(bytes.NewReader(in.body))
		dec.UseNumber()
		err = dec.Decode(&req)
	})
	if err != nil {
		http.Error(w, `{"error":"invalid JSON"}`, http.StatusBadRequest)
		return
	}

	req.UserID = strings.TrimSpace(req.UserID)
	req.DeviceID = strings.TrimSpace(req.DeviceID)
	if req.UserID == "" {
		http.Error(w, `{"error":"missing user_id"}`, http.StatusBadRequest)
		return
	}

	err = validateIdentify(&req, in.policy)
	if err != nil {
		http.Error(w, `{"error":"invalid identify payload"}`, http.StatusBadRequest)
		return
	}
	if !h.allow(w, in, 1) {
		return
	}

	cmd := service.IdentifyCommand{
		ProjectID:       in.project.ID,
		UserID:          req.UserID,
		DeviceID:        req.DeviceID,
		UserProperties:  req.UserProperties,
		UserPropertyOps: req.UserPropertyOps,
		Trusted:         !middleware.FromPublicKey(r),
	}
	err = h.Identity.ApplyIdentify(r.Context(), &cmd)
	if errors.Is(err, service.ErrProjectNotFound) { // deleted since the key was checked
		http.Error(w, `{"error":"invalid API key"}`, http.StatusUnauthorized)
		return
	}
	if errors.Is(err, service.ErrProfileChange) {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	if err != nil {
		h.notStored(in)
		log.Printf("identify failed for project=%s: %v", in.project.ID, db.LogText(err))
		http.Error(w, `{"error":"identify failed"}`, http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	encodeJSON(w, map[string]any{"ok": true})
}

func validateIdentify(req *IdentifyRequest, pol *policy.CompiledPolicy) error {
	ops := &req.UserPropertyOps
	if len(req.UserID) > service.MaxIDBytes || len(req.DeviceID) > service.MaxIDBytes {
		return errTooLong("ID")
	}
	if len(req.UserProperties)+len(ops.Set)+len(ops.SetOnce)+len(ops.Add)+len(ops.Unset) > pol.MaxUserPropsCount {
		return errTooMany("user_properties")
	}
	for _, props := range []map[string]any{req.UserProperties, ops.Set, ops.SetOnce} {
		normalized := service.NormalizeTrackEvent(&service.TrackEvent{UserProperties: props})
		for k, v := range normalized.UserProperties {
			if len(k) > pol.MaxPropertyKeyLen {
				return errTooLong("property key")
			}
			if len(v) > pol.MaxPropertyValueLen {
				return errTooLong("property value")
			}
		}
	}
	for _, key := range slices.AppendSeq(slices.Clone(ops.Unset), maps.Keys(ops.Add)) {
		if len(key) > pol.MaxPropertyKeyLen {
			return errTooLong("property key")
		}
	}
	return nil
}
