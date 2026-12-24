// Package middleware authenticates requests and limits what they may do.
package middleware

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"

	"wirelog/internal/policy"
	"wirelog/internal/service"

	"github.com/go-chi/chi/v5"
)

type (
	projectKey   struct{}
	publicKeyKey struct{}
)

// Scopes that keys and tokens can carry.
const (
	ScopeTrack      = "track"
	ScopeQuery      = "query"
	ScopeAdmin      = "admin"
	ScopeDashboards = "dashboards"
)

// AllScopes returns every scope, which is what a secret key carries.
func AllScopes() []string {
	return []string{ScopeTrack, ScopeQuery, ScopeAdmin, ScopeDashboards}
}

// ProjectFromCtx returns the project the request may act on, or nil.
func ProjectFromCtx(ctx context.Context) *service.Project {
	p, _ := ctx.Value(projectKey{}).(*service.Project) //nolint:errcheck // absent means nil
	return p
}

// FromPublicKey reports whether a request carried a public key, which every visitor
// of a website can read and use.
func FromPublicKey(r *http.Request) bool { return r.Context().Value(publicKeyKey{}) != nil }

func withProject(r *http.Request, p *service.Project) *http.Request {
	return r.WithContext(context.WithValue(r.Context(), projectKey{}, p))
}

// RequireProject loads the {projectID} in the path, for callers who may act on every project.
func RequireProject(projects *service.ProjectService) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			project, err := projects.GetByID(r.Context(), chi.URLParam(r, "projectID"))
			if errors.Is(err, service.ErrProjectNotFound) {
				http.Error(w, `{"error":"project not found"}`, http.StatusNotFound)
				return
			}
			if err != nil {
				http.Error(w, `{"error":"internal error"}`, http.StatusInternalServerError)
				return
			}
			next.ServeHTTP(w, withProject(r, project))
		})
	}
}

// RequireAdminKey lets through requests carrying the instance admin key (ak_).
func RequireAdminKey(instance *service.InstanceService) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			key := r.Header.Get("X-Api-Key")
			switch {
			case key == "" && r.URL.Query().Get("key") != "":
				http.Error(w, `{"error":"admin keys must be sent via X-API-Key header"}`, http.StatusUnauthorized)
				return
			case key == "":
				http.Error(w, `{"error":"missing API key"}`, http.StatusUnauthorized)
				return
			case !strings.HasPrefix(key, "ak_"):
				http.Error(w, `{"error":"admin key (ak_) required"}`, http.StatusUnauthorized)
				return
			}
			valid, err := instance.AdminKeyValid(r.Context(), key)
			if err != nil {
				http.Error(w, `{"error":"internal error"}`, http.StatusInternalServerError)
				return
			}
			if !valid {
				http.Error(w, `{"error":"invalid admin key"}`, http.StatusUnauthorized)
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}

// APIKeyAuth authenticates requests using public keys, secret keys, or access tokens.
type APIKeyAuth struct {
	Projects    *service.ProjectService
	Tokens      *service.TokenService
	PolicyCache *policy.Cache
}

// Require returns middleware that needs a key carrying the scope.
func (a *APIKeyAuth) Require(scope string) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			key := r.Header.Get("X-Api-Key")
			if key == "" {
				key = r.URL.Query().Get("key")
				if key != "" && !strings.HasPrefix(key, "pk_") {
					http.Error(w, `{"error":"secret keys must be sent via X-API-Key header"}`, http.StatusUnauthorized)
					return
				}
			}
			if key == "" {
				http.Error(w, `{"error":"missing API key"}`, http.StatusUnauthorized)
				return
			}

			project, scopes, err := a.lookup(r.Context(), key)
			if rejected, ok := errors.AsType[*keyError](err); ok {
				http.Error(w, `{"error":"`+rejected.message+`"}`, http.StatusUnauthorized)
				return
			}
			if err != nil {
				http.Error(w, `{"error":"internal error"}`, http.StatusInternalServerError)
				return
			}
			if !slices.Contains(scopes, scope) {
				http.Error(w, `{"error":"insufficient scope"}`, http.StatusForbidden)
				return
			}

			if scope != ScopeTrack {
				pol, polErr := a.PolicyCache.ForProject(r.Context(), project.ID)
				if polErr != nil {
					http.Error(w, `{"error":"internal error"}`, http.StatusInternalServerError)
					return
				}
				if !OriginAllowed(r, r.Header.Get("Origin"), pol.AllowedOrigins) {
					http.Error(w, `{"error":"origin not allowed"}`, http.StatusForbidden)
					return
				}
			}
			if strings.HasPrefix(key, "pk_") {
				r = r.WithContext(context.WithValue(r.Context(), publicKeyKey{}, true))
			}
			next.ServeHTTP(w, withProject(r, project))
		})
	}
}

// keyError says why a key was rejected, in words that are safe to return.
type keyError struct{ message string }

func (e *keyError) Error() string { return e.message }

func (a *APIKeyAuth) lookup(ctx context.Context, key string) (project *service.Project, scopes []string, err error) {
	switch {
	case strings.HasPrefix(key, "pk_"):
		project, err = a.Projects.LookupByPublicKey(ctx, key)
		scopes = []string{ScopeTrack}
	case strings.HasPrefix(key, "sk_"):
		project, err = a.Projects.LookupBySecretKey(ctx, key)
		scopes = AllScopes()
	case strings.HasPrefix(key, "aat_"):
		var token *service.AccessToken
		token, project, err = a.Tokens.Lookup(ctx, key)
		if errors.Is(err, service.ErrTokenNotFound) || errors.Is(err, service.ErrTokenExpired) {
			return nil, nil, &keyError{message: "invalid or expired token"}
		}
		if err == nil {
			scopes = token.Scopes
		}
	default:
		return nil, nil, &keyError{message: "invalid API key format"}
	}
	if errors.Is(err, service.ErrProjectNotFound) {
		return nil, nil, &keyError{message: "invalid API key"}
	}
	if err != nil {
		return nil, nil, err //nolint:wrapcheck // services add the operation
	}
	return project, scopes, nil
}
