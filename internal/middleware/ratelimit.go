package middleware

import (
	"math"
	"net/http"
	"strconv"
	"time"

	"wirelog/internal/policy"
	"wirelog/internal/ratelimit"
)

// RateLimitMiddleware enforces ingest availability, blocklists, and per-IP request limits.
type RateLimitMiddleware struct {
	Limiter     *ratelimit.Limiter
	PolicyCache *policy.Cache
}

// Middleware returns the rate limiting HTTP middleware handler.
func (rl *RateLimitMiddleware) Middleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		proj := ProjectFromCtx(r.Context())
		if proj == nil {
			http.Error(w, `{"error":"no project"}`, http.StatusUnauthorized)
			return
		}

		pol, err := rl.PolicyCache.ForProject(r.Context(), proj.ID)
		if err != nil {
			http.Error(w, `{"error":"internal error"}`, http.StatusInternalServerError)
			return
		}

		if !pol.IngestEnabled {
			http.Error(w, `{"error":"ingestion disabled"}`, http.StatusServiceUnavailable)
			return
		}

		ip := ClientIP(r)
		if pol.IsIPBlocked(ip) || pol.IsUABlocked(r.UserAgent()) {
			http.Error(w, `{"error":"blocked"}`, http.StatusForbidden)
			return
		}

		wait := rl.Limiter.Take(time.Now(), ratelimit.Check{
			Scope: proj.ID, Key: ClientNetwork(r), Window: time.Minute, Limit: pol.IPRatePerMinute,
		})
		if wait > 0 {
			TooMany(w, wait, "rate limit exceeded")
			return
		}

		next.ServeHTTP(w, r)
	})
}

// TooMany answers a request that a limit refused, with how long to wait.
func TooMany(w http.ResponseWriter, wait time.Duration, message string) {
	w.Header().Set("Retry-After", strconv.Itoa(int(math.Ceil(wait.Seconds()))))
	http.Error(w, `{"error":"`+message+`"}`, http.StatusTooManyRequests)
}
