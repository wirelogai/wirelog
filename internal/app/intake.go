package app

import "net/http"

// PublicOnly passes on what visitors' browsers need, and hides the rest: sign-in,
// pages, queries and the API. A proxy can send it a whole path or hostname
// without a list of what to let through.
func PublicOnly(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var allowed bool
		switch path := r.URL.Path; path {
		default:
			allowed = takesEvents(path) && (r.Method == http.MethodPost || r.Method == http.MethodOptions)
		case scriptPath, "/public" + scriptPath, "/healthz":
			allowed = r.Method == http.MethodGet || r.Method == http.MethodHead
		}
		if !allowed {
			http.NotFound(w, r)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func takesEvents(path string) bool { return path == "/track" || path == "/identify" }
