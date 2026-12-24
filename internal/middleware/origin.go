package middleware

import (
	"net/http"
	"net/url"
	"slices"
	"strings"
)

func normalizeOrigin(origin string) string {
	u, err := url.Parse(origin)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return ""
	}
	return strings.ToLower(u.Scheme) + "://" + strings.ToLower(u.Host)
}

// sameOrigin compares hosts only, as http.CrossOriginProtection does: behind a
// proxy that ends TLS, the server cannot always tell which scheme was used.
func sameOrigin(r *http.Request, origin string) bool {
	u, err := url.Parse(origin)
	return err == nil && u.Host != "" && strings.EqualFold(u.Host, r.Host)
}

// OriginAllowed checks whether the given origin is permitted by the allowed origins list.
func OriginAllowed(r *http.Request, origin string, allowedOrigins []string) bool {
	if origin == "" {
		return true
	}
	// "*" also stands for the origin "null", which a page opened from a file has.
	if sameOrigin(r, origin) || slices.Contains(allowedOrigins, "*") {
		return true
	}
	normalized := normalizeOrigin(origin)
	if normalized == "" {
		return false
	}
	for _, candidate := range allowedOrigins {
		if normalizeOrigin(candidate) == normalized {
			return true
		}
	}
	return false
}
