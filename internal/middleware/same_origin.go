package middleware

import "net/http"

// SameOriginUnsafe rejects requests that another site makes a signed-in browser
// send, unless they only read.
func SameOriginUnsafe(next http.Handler) http.Handler {
	protection := http.NewCrossOriginProtection()
	protection.SetDenyHandler(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, `{"error":"cross-origin session request denied"}`, http.StatusForbidden)
	}))
	return protection.Handler(next)
}
