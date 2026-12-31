package handler

import (
	"errors"
	"io"
	"net/http"
	"os"
	"slices"
	"time"

	"wirelog/internal/middleware"
	"wirelog/internal/policy"
	"wirelog/internal/ratelimit"
	"wirelog/internal/service"
)

const (
	// maxReading is how many bodies are decoded at once. That takes a processor and
	// up to 40 times their size in memory.
	maxReading = 4
)

// IngestLimits is what /track and /identify check before they store anything.
type IngestLimits struct {
	PolicyCache *policy.Cache
	Limiter     *ratelimit.Limiter
	reading     chan struct{}
	bodies      *bodies
}

// NewIngestLimits creates the limits that /track and /identify share.
func NewIngestLimits(policies *policy.Cache, limiter *ratelimit.Limiter) *IngestLimits {
	return &IngestLimits{PolicyCache: policies, Limiter: limiter, reading: make(chan struct{}, maxReading), bodies: newBodies()}
}

// ingestRequest is a request whose body was read within the limits.
type ingestRequest struct {
	arrived, countedAt time.Time
	project            *service.Project
	policy             *policy.CompiledPolicy
	limits             *IngestLimits
	// setDeadline says until when the body may arrive.
	setDeadline func(time.Time)
	// network is the sender's when the key is public, and otherwise empty.
	network string
	events  []ratelimit.Check
	body    []byte
	// The rest belongs to bodies: how much is held, whether the body has a deadline of
	// its own, and whether it was cut off.
	held         int64
	hurried, cut bool
	// public says that the key is.
	public bool
}

var errBusy = errors.New("too many requests are being read")

// countedBody counts what is held of a body.
type countedBody struct {
	io.Reader

	in *ingestRequest
}

func (c countedBody) Read(p []byte) (int, error) {
	n, err := c.Reader.Read(p)
	if !c.in.limits.bodies.take(c.in, int64(n)) {
		return n, errBusy
	}
	return n, err //nolint:wrapcheck // io.EOF has to stay as it is
}

// release says that the body is no longer needed.
func (r *ingestRequest) release() {
	r.limits.bodies.release(r)
	r.body = nil
}

// decode runs f while few others do.
func (r *ingestRequest) decode(f func()) {
	r.limits.reading <- struct{}{}
	defer func() { <-r.limits.reading }()
	f()
}

// read returns nil after answering a request that cannot go on. Release what it
// returns.
func (l *IngestLimits) read(w http.ResponseWriter, r *http.Request) *ingestRequest {
	project := middleware.ProjectFromCtx(r.Context())
	if project == nil {
		http.Error(w, `{"error":"no project"}`, http.StatusUnauthorized)
		return nil
	}
	pol, err := l.PolicyCache.ForProject(r.Context(), project.ID)
	if err != nil {
		http.Error(w, `{"error":"internal error"}`, http.StatusInternalServerError)
		return nil
	}
	if r.ContentLength > int64(pol.MaxRequestBytes) {
		http.Error(w, `{"error":"payload too large"}`, http.StatusRequestEntityTooLarge)
		return nil
	}
	in := &ingestRequest{project: project, policy: pol, limits: l, arrived: time.Now()}
	conn := http.NewResponseController(w)
	in.setDeadline = func(t time.Time) {
		_ = conn.SetReadDeadline(t) //nolint:errcheck // without it, the server's own deadline stays
	}
	if middleware.FromPublicKey(r) {
		in.network, in.public = middleware.ClientNetwork(r), true
	}
	l.bodies.receiving(in)
	in.body, err = readBody(countedBody{r.Body, in}, r.ContentLength, pol.MaxRequestBytes, in.network == "")
	l.bodies.received(in, err == nil && len(in.body) <= pol.MaxRequestBytes)
	switch {
	case errors.Is(err, errBusy), errors.Is(err, os.ErrDeadlineExceeded):
		w.Header().Set("Connection", "close") // the rest of the body may still come
		busy(w)
	case err != nil:
		http.Error(w, `{"error":"failed to read body"}`, http.StatusBadRequest)
	case len(in.body) > pol.MaxRequestBytes:
		http.Error(w, `{"error":"payload too large"}`, http.StatusRequestEntityTooLarge)
	default:
		return in
	}
	in.release()
	return nil
}

func busy(w http.ResponseWriter) {
	w.Header().Set("Retry-After", "5")
	http.Error(w, `{"error":"not accepting events right now"}`, http.StatusServiceUnavailable)
}

// readBody reads at most limit+1 bytes (the extra byte detects oversized bodies),
// pre-sizing the slice from Content-Length to avoid repeated slice-doubling copies.
// Untrusted (public-key) callers are capped to smallBody on initial allocation so a
// spoofed Content-Length cannot pre-allocate memory before bytes arrive.
func readBody(r io.Reader, contentLength int64, limit int, trusted bool) ([]byte, error) {
	lr := io.LimitReader(r, int64(limit)+1)
	if contentLength <= 0 {
		return io.ReadAll(lr) //nolint:wrapcheck // caller inspects io/deadline errors directly
	}
	maxInitial := smallBody
	if trusted {
		maxInitial = limit + 1
	}
	initial := int(min(contentLength+1, int64(maxInitial)))
	buf := make([]byte, 0, initial)
	for {
		if len(buf) == cap(buf) {
			nextCap := min(cap(buf)*2, limit+1)
			if nextCap == cap(buf) {
				return buf, nil
			}
			grown := make([]byte, len(buf), nextCap)
			copy(grown, buf)
			buf = grown
		}
		n, err := lr.Read(buf[len(buf):cap(buf)])
		buf = buf[:len(buf)+n]
		if err != nil {
			if errors.Is(err, io.EOF) {
				return buf, nil
			}
			return buf, err //nolint:wrapcheck // caller inspects io/deadline errors directly
		}
	}
}

// allow counts a request against its project's limits, and answers when it is over one.
// Everyone can have the public key, so together its senders get half of each limit. The
// rest is left for what the project's own servers send.
func (l *IngestLimits) allow(w http.ResponseWriter, req *ingestRequest, events int) bool {
	pol := req.policy
	req.countedAt = time.Now()
	req.events = shared(req, "proj:"+req.project.ID,
		ratelimit.Check{Window: time.Minute, Limit: pol.EventsPerMinute, Weight: events},
		ratelimit.Check{Window: time.Hour, Limit: pol.EventsPerHour, Weight: events},
		ratelimit.Check{Window: 24 * time.Hour, Limit: pol.EventsPerDay, Weight: events})
	bytes := shared(req, "bytes:"+req.project.ID,
		ratelimit.Check{Window: 24 * time.Hour, Limit: pol.BytesPerDay, Weight: len(req.body)})
	wait := l.Limiter.Take(req.countedAt, slices.Concat(req.events, bytes)...)
	if wait > 0 {
		middleware.TooMany(w, wait, "rate limit exceeded")
	}
	return wait == 0
}

// shared returns the limits under a key, and with a public key also its senders' half
// of each. An odd limit is rounded up for them, so that a limit of one still lets one in.
func shared(req *ingestRequest, key string, limits ...ratelimit.Check) []ratelimit.Check {
	checks := make([]ratelimit.Check, 0, 2*len(limits))
	for _, c := range limits {
		c.Key = key
		checks = append(checks, c)
		if req.public {
			c.Key, c.Limit = "public:"+key, c.Limit-c.Limit/2
			checks = append(checks, c)
		}
	}
	return checks
}

// notStored gives back the events of an allowed request that failed, because the
// client sends them again. Its bytes stay counted: they were received.
func (l *IngestLimits) notStored(req *ingestRequest) {
	l.Limiter.Refund(req.countedAt, req.events...)
}
