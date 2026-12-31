package api

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/dipak0000812/orchestrix/internal/auth"
	"github.com/dipak0000812/orchestrix/internal/job/model"
	"github.com/dipak0000812/orchestrix/internal/job/repository"
	"github.com/dipak0000812/orchestrix/internal/job/service"
	"github.com/dipak0000812/orchestrix/internal/job/state"
	"github.com/dipak0000812/orchestrix/internal/metrics"
)

// Handler holds dependencies for HTTP handlers.
type Handler struct {
	jobService *service.JobService
	metrics    *metrics.Metrics
	demoKey    string
	ready      func(context.Context) error
}

// NewHandler creates a new API handler.
func NewHandler(jobService *service.JobService, m *metrics.Metrics) *Handler {
	return &Handler{
		jobService: jobService,
		metrics:    m,
	}
}

// SetDemoKey configures the public demo API key for documentation and landing page.
func (h *Handler) SetDemoKey(key string) {
	h.demoKey = key
}

func (h *Handler) CreateJob(w http.ResponseWriter, r *http.Request) {
	callerKeyID, ok := auth.CallerKeyID(r.Context())
	if !ok {
		// Defensive: should be unreachable, since auth.Middleware rejects
		// unauthenticated requests before they reach this handler. If this
		// ever fires, it's a wiring bug (a route registered outside the
		// auth middleware), not a runtime condition to recover from.
		log.Printf("CreateJob: no caller key ID on request context (auth middleware not applied?)")
		respondError(w, http.StatusInternalServerError, "internal server error")
		return
	}

	var req CreateJobRequest
	if err := decodeStrict(r.Body, &req); err != nil {
		respondError(w, http.StatusBadRequest, "invalid JSON body")
		return
	}

	if req.Type == "" {
		respondError(w, http.StatusBadRequest, "job type is required")
		return
	}

	if auth.IsDemoKey(r.Context()) && req.Type == "http_webhook" {
		respondError(w, http.StatusForbidden, "demo API key is restricted from creating http_webhook jobs (demo access policy)")
		return
	}

	job, err := h.jobService.CreateJob(r.Context(), &callerKeyID, req.Type, req.Payload, req.DependsOn)
	if errors.Is(err, service.ErrInvalidInput) {
		// These messages are written by the service for the caller.
		respondError(w, http.StatusBadRequest, err.Error())
		return
	}
	if err != nil {
		// Server-side faults stay in the log. A 500 tells the client that
		// retrying can help, which a 400 does not.
		log.Printf("Failed to create job: %v", err)
		respondError(w, http.StatusInternalServerError, "failed to create job")
		return
	}

	h.metrics.JobsCreated.Inc()
	respondJSON(w, http.StatusCreated, toJobResponse(job))
}

// decodeStrict rejects misspelled fields and anything after the JSON object.
func decodeStrict(body io.Reader, v any) error {
	dec := json.NewDecoder(body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return err
	}
	if _, err := dec.Token(); err != io.EOF {
		if err != nil {
			return err
		}
		return errors.New("unexpected data after JSON object")
	}
	return nil
}

// ownJob loads a job for its owner. It writes the error response itself.
func (h *Handler) ownJob(w http.ResponseWriter, r *http.Request, callerKeyID string) (*model.Job, bool) {
	id := r.PathValue("id")
	job, err := h.jobService.GetJob(r.Context(), id)
	if err != nil && !errors.Is(err, service.ErrNotFound) {
		log.Printf("Failed to get job %s: %v", id, err)
		respondError(w, http.StatusInternalServerError, "failed to get job")
		return nil, false
	}
	// The same answer for "does not exist" and "not yours".
	if err != nil || job.OwnerKeyID == nil || *job.OwnerKeyID != callerKeyID {
		respondError(w, http.StatusNotFound, "job not found")
		return nil, false
	}
	return job, true
}

func (h *Handler) GetJob(w http.ResponseWriter, r *http.Request) {
	callerKeyID, ok := auth.CallerKeyID(r.Context())
	if !ok {
		respondError(w, http.StatusInternalServerError, "internal server error")
		return
	}

	job, ok := h.ownJob(w, r, callerKeyID)
	if !ok {
		return
	}
	respondJSON(w, http.StatusOK, toJobResponse(job))
}

func (h *Handler) ListJobs(w http.ResponseWriter, r *http.Request) {
	callerKeyID, ok := auth.CallerKeyID(r.Context())
	if !ok {
		respondError(w, http.StatusInternalServerError, "internal server error")
		return
	}

	stateParam := r.URL.Query().Get("state")
	limitParam := r.URL.Query().Get("limit")

	limit := 10
	if limitParam != "" {
		if parsed, err := strconv.Atoi(limitParam); err == nil && parsed > 0 {
			limit = parsed
		}
	}

	jobState := state.PENDING
	if stateParam != "" {
		jobState = state.State(stateParam)
		if !jobState.IsValid() {
			respondError(w, http.StatusBadRequest, "invalid state parameter")
			return
		}
	}

	jobs, err := h.jobService.ListJobsByStateAndOwner(r.Context(), jobState, callerKeyID, limit)
	if err != nil {
		log.Printf("Failed to list jobs: %v", err)
		respondError(w, http.StatusInternalServerError, "failed to list jobs")
		return
	}

	jobResponses := make([]JobResponse, len(jobs))
	for i, job := range jobs {
		jobResponses[i] = toJobResponse(job)
	}

	respondJSON(w, http.StatusOK, ListJobsResponse{
		Jobs:  jobResponses,
		Total: len(jobResponses),
	})
}

func (h *Handler) CancelJob(w http.ResponseWriter, r *http.Request) {
	callerKeyID, ok := auth.CallerKeyID(r.Context())
	if !ok {
		respondError(w, http.StatusInternalServerError, "internal server error")
		return
	}

	job, ok := h.ownJob(w, r, callerKeyID)
	if !ok {
		return
	}

	err := h.jobService.CancelJob(r.Context(), job.ID)
	switch {
	case errors.Is(err, service.ErrNotCancellable), errors.Is(err, repository.ErrStateConflict):
		respondError(w, http.StatusConflict, "job can no longer be cancelled")
		return
	case err != nil:
		log.Printf("Failed to cancel job %s: %v", job.ID, err)
		respondError(w, http.StatusInternalServerError, "failed to cancel job")
		return
	}

	h.metrics.JobsCancelled.Inc()
	w.WriteHeader(http.StatusNoContent)
}

func (h *Handler) Root(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" {
		respondError(w, http.StatusNotFound, "route not found")
		return
	}

	demoKey := h.demoKey
	if demoKey == "" {
		demoKey = "YOUR_API_KEY"
	}

	if strings.Contains(r.Header.Get("Accept"), "text/html") {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(renderLandingHTML(demoKey)))
		return
	}

	respondJSON(w, http.StatusOK, map[string]interface{}{
		"service":     "Orchestrix",
		"version":     "1.0",
		"status":      "healthy",
		"description": "PostgreSQL-backed asynchronous job orchestration service in Go",
		"docs":        "https://github.com/dipak0000812/Orchestrix",
		"auth": map[string]string{
			"type":     "Bearer <api-key>",
			"demo_key": demoKey,
			"note":     "Use demo key in 'Authorization: Bearer <key>' header. Demo keys are restricted from creating http_webhook jobs.",
		},
		"endpoints": map[string]string{
			"root":       "GET /",
			"health":     "GET /healthz",
			"metrics":    "GET /metrics",
			"create_job": "POST /api/v1/jobs",
			"get_job":    "GET /api/v1/jobs/{id}",
			"list_jobs":  "GET /api/v1/jobs?state=SUCCEEDED",
		},
	})
}

// SetReadinessCheck sets what /health verifies before reporting healthy.
func (h *Handler) SetReadinessCheck(check func(context.Context) error) {
	h.ready = check
}

// Ready reports whether the server can do useful work.
func (h *Handler) Ready(w http.ResponseWriter, r *http.Request) {
	if h.ready != nil {
		ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
		defer cancel()
		if err := h.ready(ctx); err != nil {
			log.Printf("Readiness check failed: %v", err)
			respondJSON(w, http.StatusServiceUnavailable, HealthResponse{
				Status:    "unavailable",
				Timestamp: time.Now().Format(time.RFC3339),
			})
			return
		}
	}
	h.Health(w, r)
}

// Health reports only that the process is alive.
func (h *Handler) Health(w http.ResponseWriter, r *http.Request) {
	respondJSON(w, http.StatusOK, HealthResponse{
		Status:    "healthy",
		Timestamp: time.Now().Format(time.RFC3339),
	})
}

func respondJSON(w http.ResponseWriter, status int, data interface{}) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(data); err != nil {
		// Headers are already written at this point, so the response body
		// may be partially sent; there's nothing left to do but log it.
		log.Printf("respondJSON: failed to encode response: %v", err)
	}
}

func respondError(w http.ResponseWriter, status int, message string) {
	respondJSON(w, status, ErrorResponse{Error: message})
}
