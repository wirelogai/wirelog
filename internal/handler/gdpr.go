package handler

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"mime"
	"net/http"
	"net/url"
	"sync"
	"time"

	"wirelog/internal/db"
	"wirelog/internal/llmformat"
	"wirelog/internal/middleware"
	"wirelog/internal/ratelimit"
	"wirelog/internal/service"

	"github.com/go-chi/chi/v5"
)

const (
	// exportTimeout is for a user with many events. A client that stops reading for
	// exportStall is cut off earlier.
	exportTimeout = 30 * time.Minute
	exportStall   = time.Minute
	// eraseTimeout is for a user with data in many months, behind others that wait.
	eraseTimeout = 10 * time.Minute
	// maxExports is how many run at once, each for another project.
	maxExports = 2
	// userRequestsPerMinute limits a project's erasures and exports together. Every
	// erasure is kept, and repeated after a restore.
	userRequestsPerMinute = 60
)

// GDPRHandler handles GDPR data erasure and export requests.
type GDPRHandler struct {
	Erasures *service.ErasureService
	Limiter  *ratelimit.Limiter
	exports  exportSlots
}

// exportSlots holds the projects that are exporting a user.
type exportSlots struct {
	projects map[string]bool
	mu       sync.Mutex
}

func (s *exportSlots) take(projectID string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.projects == nil {
		s.projects = map[string]bool{}
	}
	if s.projects[projectID] || len(s.projects) >= maxExports {
		return false
	}
	s.projects[projectID] = true
	return true
}

func (s *exportSlots) giveBack(projectID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.projects, projectID)
}

// DeleteUser deletes everything stored about a user of a project.
func (h *GDPRHandler) DeleteUser(w http.ResponseWriter, r *http.Request) {
	proj := middleware.ProjectFromCtx(r.Context())
	userID, ok := h.userID(w, r, proj.ID)
	if !ok {
		return
	}
	extendWrite(w, eraseTimeout)
	// It goes on when the caller hangs up.
	result, err := h.Erasures.Erase(context.WithoutCancel(r.Context()), proj.ID, userID)
	if err != nil {
		log.Printf("gdpr delete failed (project=%s): %q", proj.ID, db.LogText(err)) //nolint:gosec // quoted
		http.Error(w, `{"error":"delete failed"}`, http.StatusInternalServerError)
		return
	}
	switch {
	case result.WaitingForBucket:
		writeJSON(w, http.StatusAccepted, userDataResponse{
			Status: "waiting_for_bucket", Count: result.Removed,
			Message: "Removed from this server. The backup bucket could not record it yet, so restoring a backup now would bring this user back. WireLog keeps trying.",
		})
	case result.Removed == 0:
		writeJSON(w, http.StatusOK, userDataResponse{Status: "nothing_found"})
	default:
		writeJSON(w, http.StatusOK, userDataResponse{Status: "deleted", Count: result.Removed})
	}
}

type userDataResponse struct {
	Status  string `json:"status,omitempty"`
	Message string `json:"message,omitempty"`
	Error   string `json:"error,omitempty"`
	// Count is how many events, devices, and profiles were found.
	Count uint64 `json:"count"`
}

// pathParam returns a path parameter decoded once. The router matches the
// escaped path when there is one, and hands out its parts as they are.
func pathParam(r *http.Request, name string) (string, error) {
	value := chi.URLParam(r, name)
	if r.URL.RawPath == "" {
		return value, nil
	}
	decoded, err := url.PathUnescape(value)
	if err != nil {
		return "", fmt.Errorf("decode %s: %w", name, err)
	}
	return decoded, nil
}

// ExportUser sends everything stored about a user of a project as NDJSON.
func (h *GDPRHandler) ExportUser(w http.ResponseWriter, r *http.Request) {
	proj := middleware.ProjectFromCtx(r.Context())
	userID, ok := h.userID(w, r, proj.ID)
	if !ok {
		return
	}
	if !h.exports.take(proj.ID) {
		w.Header().Set("Retry-After", "30")
		http.Error(w, `{"error":"another export is running; try again when it is done"}`, http.StatusTooManyRequests)
		return
	}
	defer h.exports.giveBack(proj.ID)
	ctx, cancel := context.WithTimeout(r.Context(), exportTimeout)
	defer cancel()

	export := &userExport{w: w, erasures: h.Erasures, projectID: proj.ID, userID: userID}
	err := export.run(ctx)
	switch {
	case err == nil && !export.found:
		writeJSON(w, http.StatusNotFound, userDataResponse{Error: "nothing is stored about this user"})
	case err != nil:
		log.Printf("gdpr export failed (project=%s): %v", proj.ID, db.LogText(err))
		if !export.found {
			http.Error(w, `{"error":"export failed"}`, http.StatusInternalServerError)
			return
		}
		panic(http.ErrAbortHandler) // cut the response off, so a partial file is not taken for a whole one
	}
}

// userID returns the user that a request is about, or false after answering it.
func (h *GDPRHandler) userID(w http.ResponseWriter, r *http.Request, projectID string) (string, bool) {
	userID, err := pathParam(r, "userID")
	if err == nil && userID == "" {
		err = service.ErrNoUserID
	}
	if err != nil {
		writeError(w, http.StatusBadRequest, err)
		return "", false
	}
	wait := h.Limiter.Take(time.Now(), ratelimit.Check{Key: "users:" + projectID, Window: time.Minute, Limit: userRequestsPerMinute})
	if wait > 0 {
		middleware.TooMany(w, wait, "rate limit exceeded")
		return "", false
	}
	return userID, true
}

type userExport struct {
	w                 http.ResponseWriter
	erasures          *service.ErasureService
	projectID, userID string
	// found is whether a row was there, and the response has begun.
	found bool
}

func (e *userExport) run(ctx context.Context) error {
	e.extend()
	kinds, err := e.erasures.UserData(ctx, e.projectID, e.userID)
	if err != nil {
		return err //nolint:wrapcheck // the service adds the operation
	}
	for i := range kinds {
		err = e.send(ctx, &kinds[i])
		if err != nil {
			return err
		}
	}
	return nil
}

func (e *userExport) send(ctx context.Context, data *service.UserData) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	rows, err := data.Query(ctx, e.erasures)
	if err != nil {
		return err //nolint:wrapcheck // the service adds the operation
	}
	defer rows.Close()
	var sendErr error
	err = eachRow(rows, func(row map[string]any) {
		if sendErr != nil {
			return
		}
		sendErr = e.begin(ctx)
		if sendErr == nil {
			row["record"] = data.Record
			llmformat.ClearNonFinite(row)
			e.extend()
			sendErr = json.NewEncoder(e.w).Encode(row)
		}
		if sendErr != nil {
			cancel()
		}
	})
	if sendErr != nil {
		return fmt.Errorf("send export: %w", sendErr)
	}
	return err
}

// begin notes the export and starts the response, once there is something to send.
func (e *userExport) begin(ctx context.Context) error {
	if e.found {
		return nil
	}
	err := e.erasures.RecordExport(ctx, e.projectID, e.userID)
	if err != nil {
		return err //nolint:wrapcheck // the service adds the operation
	}
	e.found = true
	e.w.Header().Set("Content-Type", "application/x-ndjson")
	e.w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": "export_" + e.userID + ".ndjson"}))
	return nil
}

func (e *userExport) extend() { extendWrite(e.w, exportStall) }

// extendWrite replaces the server's write timeout, which is for the whole response.
func extendWrite(w http.ResponseWriter, by time.Duration) {
	_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(by)) //nolint:errcheck // unsupported only by test recorders
}
