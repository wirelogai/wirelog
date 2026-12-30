package handler

import (
	"errors"
	"net/http"

	"wirelog/internal/buffer"
	"wirelog/internal/middleware"
	"wirelog/internal/policy"
	"wirelog/internal/service"
)

// TrackHandler handles event ingestion requests.
type TrackHandler struct {
	*IngestLimits

	Buffer *buffer.FlushBuffer[service.EnrichedEvent]
	// AddressKey is what hashed addresses depend on.
	AddressKey []byte
	// CloudflareLocation believes Cloudflare's headers about where a visitor is.
	CloudflareLocation bool
}

// Handle ingests one or more tracking events into the event pipeline.
func (h *TrackHandler) Handle(w http.ResponseWriter, r *http.Request) {
	in := h.read(w, r)
	if in == nil {
		return
	}
	defer in.release()
	var accepted []service.EnrichedEvent
	ok := false
	in.decode(func() { accepted, ok = h.events(w, r, in) })
	in.release()
	if !ok {
		return
	}
	err := h.Buffer.Push(accepted...)
	if err != nil {
		h.notStored(in)
		if errors.Is(err, buffer.ErrTooLarge) { // trying again would not help
			http.Error(w, `{"error":"payload too large"}`, http.StatusRequestEntityTooLarge)
			return
		}
		busy(w)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	encodeJSON(w, map[string]any{
		"accepted": len(accepted),
	})
}

// events returns what a request holds, or false after answering it.
func (h *TrackHandler) events(w http.ResponseWriter, r *http.Request, in *ingestRequest) ([]service.EnrichedEvent, bool) {
	events, err := service.ReadTrackRequest(in.body, in.policy.MaxBatchSize)
	switch {
	case errors.Is(err, service.ErrTooManyEvents):
		http.Error(w, `{"error":"batch too large"}`, http.StatusBadRequest)
		return nil, false
	case err != nil:
		http.Error(w, `{"error":"invalid JSON"}`, http.StatusBadRequest)
		return nil, false
	case len(events) == 0:
		http.Error(w, `{"error":"no events provided"}`, http.StatusBadRequest)
		return nil, false
	}
	ip := service.AnonymizeIP(middleware.ClientIP(r), in.policy.IPAnonymization, in.project.ID, h.AddressKey)
	ua := r.UserAgent()
	enrichmentMeta := &service.EnrichmentContext{
		Trusted:      !middleware.FromPublicKey(r),
		TrustedProxy: middleware.ViaTrustedProxy(r),
	}
	if h.CloudflareLocation {
		enrichmentMeta.CloudflareGeo = service.ParseCloudflareGeoHeaders(r.Header.Get)
	}

	accepted := make([]service.EnrichedEvent, 0, len(events))
	for i := range events {
		normalized := service.NormalizeTrackEvent(&events[i])

		vErr := validateEvent(&normalized, in.policy)
		if vErr != nil {
			continue
		}
		enriched := service.EnrichEvent(&normalized, ip, ua, enrichmentMeta)
		enriched.ProjectID = in.project.ID
		accepted = append(accepted, enriched)
	}
	// Events that are left out use up nothing but the request's bytes, and one event.
	return accepted, h.allow(w, in, len(accepted))
}

func validateEvent(e *service.NormalizedTrackEvent, pol *policy.CompiledPolicy) error {
	if e.EventType == "" {
		return errMissing("event_type")
	}
	if len(e.EventType) > pol.MaxEventTypeLen {
		return errTooLong("event_type")
	}
	for _, id := range []string{e.UserID, e.DeviceID, e.SessionID, e.InsertID} {
		if len(id) > service.MaxIDBytes {
			return errTooLong("ID")
		}
	}
	if len(e.EventProperties) > pol.MaxPropertiesCount {
		return errTooMany("event_properties")
	}
	if len(e.UserProperties) > pol.MaxUserPropsCount {
		return errTooMany("user_properties")
	}
	for k, v := range e.EventProperties {
		if len(k) > pol.MaxPropertyKeyLen {
			return errTooLong("property key")
		}
		if len(v) > pol.MaxPropertyValueLen {
			return errTooLong("property value")
		}
	}
	for k, v := range e.UserProperties {
		if len(k) > pol.MaxPropertyKeyLen {
			return errTooLong("property key")
		}
		if len(v) > pol.MaxPropertyValueLen {
			return errTooLong("property value")
		}
	}
	return nil
}

type validationError struct {
	field   string
	message string
}

func (e *validationError) Error() string {
	return e.field + ": " + e.message
}

func errMissing(field string) error {
	return &validationError{field: field, message: "required"}
}

func errTooLong(field string) error {
	return &validationError{field: field, message: "too long"}
}

func errTooMany(field string) error {
	return &validationError{field: field, message: "too many"}
}
