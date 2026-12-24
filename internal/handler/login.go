package handler

import (
	"log"
	"net/http"
	"strings"
	"time"

	"wirelog/internal/auth"
	"wirelog/internal/middleware"
	"wirelog/internal/ratelimit"
	"wirelog/internal/views"
)

const (
	// For each address, or each browser that has signed in before.
	loginsPerMinuteEach = 10
	loginsPerHourEach   = 100
	// The instance-wide limit slows guessing spread over many addresses.
	loginsPerMinute   = 100
	maxLoginFormBytes = 8 << 10
)

// LoginHandler signs the administrator in and out.
type LoginHandler struct {
	Admin *auth.Admin
	// Limiter is separate from ingestion's, so tracking traffic cannot fill it.
	Limiter *ratelimit.Limiter
}

// Page shows the sign-in form.
func (h *LoginHandler) Page(w http.ResponseWriter, r *http.Request) {
	if h.Admin.SignedIn(r) {
		http.Redirect(w, r, homePath, http.StatusSeeOther)
		return
	}
	renderLogin(w, http.StatusOK, "")
}

// SignIn checks the password and starts a session.
func (h *LoginHandler) SignIn(w http.ResponseWriter, r *http.Request) {
	ip := middleware.ClientNetwork(r)
	if !h.allowed(ip, h.Admin.SignedInBefore(r)) {
		log.Printf("sign-in throttled for %s", ip) //nolint:gosec // ip is a parsed address
		w.Header().Set("Retry-After", "60")
		renderLogin(w, http.StatusTooManyRequests, "Too many attempts. Try again in a minute.")
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxLoginFormBytes)
	if !h.Admin.PasswordValid(r.PostFormValue("password")) {
		log.Printf("sign-in failed from %s", ip) //nolint:gosec // ip is a parsed address
		renderLogin(w, http.StatusUnauthorized, "Incorrect password.")
		return
	}
	h.Admin.StartSession(w, usedHTTPS(r))
	http.Redirect(w, r, homePath, http.StatusSeeOther)
}

// SignOut ends the session on the server and in this browser.
func (h *LoginHandler) SignOut(w http.ResponseWriter, r *http.Request) {
	err := h.Admin.EndSession(w, r, usedHTTPS(r))
	if err != nil {
		log.Printf("sign out: %v", err)
		http.Error(w, "Signing out failed. Try again.", http.StatusInternalServerError)
		return
	}
	http.Redirect(w, r, "/login", http.StatusSeeOther)
}

// allowed counts an attempt unless it is over a limit. Many callers together can
// use up the instance-wide limit, but not lock the administrator out of a browser
// that has signed in before: it is counted by its cookie alone, which nobody else
// has, and not by an address that others may share.
func (h *LoginHandler) allowed(ip, knownBrowser string) bool {
	each := func(scope, key string) []ratelimit.Check {
		return []ratelimit.Check{
			{Scope: scope, Key: key, Window: time.Minute, Limit: loginsPerMinuteEach},
			{Scope: scope, Key: key, Window: time.Hour, Limit: loginsPerHourEach},
		}
	}
	if knownBrowser != "" {
		return h.Limiter.Allow(time.Now(), each("browser", knownBrowser)...)
	}
	return h.Limiter.Allow(time.Now(), append(each("ip", ip), ratelimit.Check{Key: "all", Window: time.Minute, Limit: loginsPerMinute})...)
}

// usedHTTPS also believes the browser, which names the page it sends a form from:
// a proxy in front of the server may use HTTPS without being a trusted one.
func usedHTTPS(r *http.Request) bool {
	return middleware.IsHTTPS(r) || strings.HasPrefix(r.Header.Get("Origin"), "https://")
}

func renderLogin(w http.ResponseWriter, status int, problem string) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	views.Render(w, "login", map[string]any{"Error": problem})
}
