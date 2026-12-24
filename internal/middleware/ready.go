package middleware

import "net/http"

// RequireReady answers 503 while ready returns an error, before the request is
// read or authenticated. A nil ready lets everything through.
func RequireReady(ready func() error) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		if ready == nil {
			return next
		}
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			err := ready()
			if err != nil {
				w.Header().Set("Retry-After", "60")
				http.Error(w, `{"error":"not accepting events right now"}`, http.StatusServiceUnavailable)
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}
