package auth

import (
	"context"
	"errors"
	"log"
	"net/http"
	"strings"
)

type contextKey string

// callerKeyIDContextKey stores the authenticated caller's API key ID on
// the request context, set by Middleware and read by handlers that need
// to scope data to the caller (job ownership checks).
const (
	callerKeyIDContextKey   contextKey = "auth.caller_key_id"
	callerKeyNameContextKey contextKey = "auth.caller_key_name"
)

// Middleware enforces bearer API-key authentication on every request
// except the given exempt paths (typically just "/health", since
// orchestration/load-balancer liveness probes can't supply a credential).
// On success it stores the authenticated key's ID on the request context
// for downstream handlers to use for ownership scoping.
func Middleware(keyRepo *KeyRepository, exemptPaths map[string]bool, opts ...Option) func(http.Handler) http.Handler {
	var cfg options
	for _, opt := range opts {
		opt(&cfg)
	}
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if exemptPaths[r.URL.Path] {
				next.ServeHTTP(w, r)
				return
			}

			// fail answers 401, or 429 once this caller has failed too often.
			// Only failures are throttled, so bad requests from a shared
			// address can never lock out someone holding a good key.
			fail := func(message string) {
				if cfg.allowFailure != nil && !cfg.allowFailure(r) {
					w.Header().Set("Retry-After", "5")
					respondError(w, http.StatusTooManyRequests, "too many failed authentication attempts")
					return
				}
				respondUnauthorized(w, message)
			}

			const prefix = "Bearer "
			authHeader := r.Header.Get("Authorization")
			plaintext := strings.TrimPrefix(authHeader, prefix)
			if !strings.HasPrefix(authHeader, prefix) || plaintext == "" {
				fail("missing or malformed Authorization header (expected: Bearer <api-key>)")
				return
			}

			rec, err := keyRepo.LookupByHash(r.Context(), HashKey(plaintext))
			if errors.Is(err, ErrKeyNotFound) {
				fail("invalid or revoked API key")
				return
			}
			if err != nil {
				log.Printf("API key lookup failed: %v", err)
				respondError(w, http.StatusServiceUnavailable, "authentication is temporarily unavailable")
				return
			}

			ctx := context.WithValue(r.Context(), callerKeyIDContextKey, rec.ID)
			ctx = context.WithValue(ctx, callerKeyNameContextKey, rec.Name)
			next.ServeHTTP(w, r.WithContext(ctx))
		})
	}
}

// CallerKeyID returns the authenticated caller's API key ID from a
// request context populated by Middleware. Returns ("", false) if called
// on a context that didn't go through Middleware (a programming error in
// any handler that requires auth, not a runtime condition to recover
// from gracefully).
func CallerKeyID(ctx context.Context) (string, bool) {
	v, ok := ctx.Value(callerKeyIDContextKey).(string)
	return v, ok
}

// CallerKeyName returns the name associated with the authenticated caller's API key.
func CallerKeyName(ctx context.Context) (string, bool) {
	v, ok := ctx.Value(callerKeyNameContextKey).(string)
	return v, ok
}

// IsDemoKey checks if the caller is using an API key flagged as a demo key.
func IsDemoKey(ctx context.Context) bool {
	name, ok := CallerKeyName(ctx)
	return ok && strings.HasPrefix(name, "demo")
}

func respondUnauthorized(w http.ResponseWriter, message string) {
	respondError(w, http.StatusUnauthorized, message)
}

func respondError(w http.ResponseWriter, status int, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write([]byte(`{"error":"` + message + `"}`))
}

type options struct {
	allowFailure func(*http.Request) bool
}

// Option configures Middleware.
type Option func(*options)

// WithFailureLimit answers 429 instead of 401 once allow returns false.
func WithFailureLimit(allow func(*http.Request) bool) Option {
	return func(o *options) { o.allowFailure = allow }
}
