// Package auth signs the administrator's browser session.
package auth

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"log"
	"net/http"
	"strconv"
	"strings"
	"time"

	"golang.org/x/crypto/argon2"
)

const (
	// CookieName is the session cookie's name.
	CookieName = "wl_session"
	// KnownCookieName is the name of the cookie that remembers an earlier sign-in.
	KnownCookieName = "wl_known"
)

const (
	// sessionLifetime is how long a sign-in lasts.
	sessionLifetime = 14 * 24 * time.Hour
	// knownLifetime is how long a browser counts as having signed in before.
	knownLifetime = 365 * 24 * time.Hour
)

// Sessions remembers the sessions that were ended before they expired.
type Sessions interface {
	EndSession(ctx context.Context, id string, expires time.Time) error
	SessionEnded(ctx context.Context, id string) (bool, error)
}

// Admin checks the administrator's password and issues sessions. Session
// signatures depend on both the stored session key and the password, so changing
// the password ends every session without storing anything derived from it.
type Admin struct {
	sessions   Sessions
	signingKey []byte
	password   [sha256.Size]byte
}

// NewAdmin creates the administrator's credentials. The signing key takes time and
// memory to derive: backups hold the session key, and whoever reads one and has a
// cookie can try passwords.
func NewAdmin(sessionKey []byte, password string, sessions Sessions) *Admin {
	const passes, threads = 3, 4
	return &Admin{
		password:   sha256.Sum256([]byte(password)),
		signingKey: argon2.IDKey([]byte(password), sessionKey, passes, argonMemoryKB, threads, sha256.Size),
		sessions:   sessions,
	}
}

// PasswordValid compares in constant time.
func (a *Admin) PasswordValid(password string) bool {
	got := sha256.Sum256([]byte(password))
	return subtle.ConstantTimeCompare(got[:], a.password[:]) == 1
}

// StartSession sets a session cookie, and one that lets this browser past the
// limit that strangers can use up. Set secure when the browser used HTTPS.
func (a *Admin) StartSession(w http.ResponseWriter, secure bool) {
	a.setSigned(w, CookieName, sessionLifetime, secure)
	a.setSigned(w, KnownCookieName, knownLifetime, secure)
}

// EndSession ends the request's session for good, also for copies of its cookie.
// After an error the browser keeps the cookie, so that it can try again.
func (a *Admin) EndSession(w http.ResponseWriter, r *http.Request, secure bool) error {
	id, expires, ok := a.verify(r, CookieName)
	if ok {
		err := a.sessions.EndSession(r.Context(), id, expires)
		if err != nil {
			return err //nolint:wrapcheck // the store adds the operation
		}
	}
	setCookie(w, CookieName, "", -1, secure)
	return nil
}

// SignedIn reports whether the request carries a session that is still valid.
func (a *Admin) SignedIn(r *http.Request) bool {
	id, _, ok := a.verify(r, CookieName)
	if !ok {
		return false
	}
	ended, err := a.sessions.SessionEnded(r.Context(), id)
	if err != nil {
		log.Printf("check session: %v", err)
		return false
	}
	return !ended
}

// SignedInBefore returns an ID for a browser that has signed in with this password,
// and an empty one for others.
func (a *Admin) SignedInBefore(r *http.Request) string {
	id, _, _ := a.verify(r, KnownCookieName)
	return id
}

func (a *Admin) setSigned(w http.ResponseWriter, name string, lifetime time.Duration, secure bool) {
	payload := rand.Text() + "." + strconv.FormatInt(time.Now().Add(lifetime).Unix(), 10)
	setCookie(w, name, payload+"."+a.signature(name, payload), int(lifetime.Seconds()), secure)
}

// verify returns what a cookie of ours says, unless it was forged or has expired.
// Another application on the same host can set one of the same name, which the
// browser may send first.
func (a *Admin) verify(r *http.Request, name string) (id string, expires time.Time, ok bool) {
	for _, cookie := range r.CookiesNamed(name) {
		id, expires, ok = a.read(name, cookie.Value)
		if ok {
			return id, expires, true
		}
	}
	return "", time.Time{}, false
}

func (a *Admin) read(name, value string) (id string, expires time.Time, ok bool) {
	dot := strings.LastIndex(value, ".")
	if dot < 0 || !hmac.Equal([]byte(value[dot+1:]), []byte(a.signature(name, value[:dot]))) {
		return "", time.Time{}, false
	}
	id, seconds, _ := strings.Cut(value[:dot], ".")
	unix, err := strconv.ParseInt(seconds, 10, 64)
	expires = time.Unix(unix, 0)
	return id, expires, err == nil && time.Now().Before(expires)
}

func (a *Admin) signature(name, payload string) string {
	return hex.EncodeToString(sign(a.signingKey, name+":"+payload))
}

func sign(key []byte, message string) []byte {
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(message))
	return mac.Sum(nil)
}

func setCookie(w http.ResponseWriter, name, value string, maxAge int, secure bool) {
	http.SetCookie(w, &http.Cookie{ //nolint:gosec // Secure depends on how the browser connected
		Name:     name,
		Value:    value,
		Path:     "/",
		MaxAge:   maxAge,
		HttpOnly: true,
		Secure:   secure,
		SameSite: http.SameSiteLaxMode,
	})
}
