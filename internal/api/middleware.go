package api

import (
	"net/http"
	"strconv"
	"strings"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/dipak0000812/orchestrix/internal/auth"
)

// MaxBodySizeMiddleware wraps every request body in http.MaxBytesReader,
// so a caller can't force the server to buffer an unbounded amount of
// data by sending an oversized request body. Applied globally (rather
// than only inside CreateJob, the one handler that currently reads a
// body) so any future handler that reads a request body is covered
// automatically, without needing to remember to add this per-handler.
//
// When the limit is exceeded, the eventual json.Decode call in the
// handler fails with an opaque "http: request body too large" error,
// which handlers already turn into a generic 400 response rather than
// echoing the raw error back to the caller.
func MaxBodySizeMiddleware(maxBytes int64) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			r.Body = http.MaxBytesReader(w, r.Body, maxBytes)
			next.ServeHTTP(w, r)
		})
	}
}

// AdminOnly refuses the public demo key.
func AdminOnly(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if auth.IsDemoKey(r.Context()) {
			respondError(w, http.StatusForbidden, "the demo key cannot access this endpoint")
			return
		}
		next.ServeHTTP(w, r)
	})
}

type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (r *statusRecorder) WriteHeader(status int) {
	r.status = status
	r.ResponseWriter.WriteHeader(status)
}

var countedMethods = map[string]bool{"GET": true, "POST": true, "DELETE": true, "HEAD": true}

// CountRequests counts every response, including rejected ones. Labels come
// from the route table, so callers cannot create new time series.
func CountRequests(routes *http.ServeMux, requests *prometheus.CounterVec) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			method := r.Method
			if !countedMethods[method] {
				method = "OTHER"
			}
			endpoint := "unmatched"
			if _, pattern := routes.Handler(r); pattern != "" {
				_, endpoint, _ = strings.Cut(pattern, " ")
			}
			rec := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
			next.ServeHTTP(rec, r)
			requests.WithLabelValues(method, endpoint, strconv.Itoa(rec.status)).Inc()
		})
	}
}
