package main

import (
	"context"
	cryptorand "crypto/rand"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"

	"github.com/oklog/ulid/v2"
	"github.com/prometheus/client_golang/prometheus/promhttp"

	"github.com/dipak0000812/orchestrix/internal/api"
	"github.com/dipak0000812/orchestrix/internal/auth"
	"github.com/dipak0000812/orchestrix/internal/config"
	"github.com/dipak0000812/orchestrix/internal/executor"
	"github.com/dipak0000812/orchestrix/internal/job/dependency"
	"github.com/dipak0000812/orchestrix/internal/job/model"
	"github.com/dipak0000812/orchestrix/internal/job/repository"
	"github.com/dipak0000812/orchestrix/internal/job/service"
	"github.com/dipak0000812/orchestrix/internal/job/state"
	"github.com/dipak0000812/orchestrix/internal/metrics"
	"github.com/dipak0000812/orchestrix/internal/scheduler"
	"github.com/dipak0000812/orchestrix/internal/worker"
)

const (
	maxRequestBodyBytes = 1 << 20 // 1 MiB
	knownDevPassword    = "orchestrix_dev_password"
	demoKeyName         = "demo-reviewer"
)

func main() {
	log.Println("Starting Orchestrix...")

	cfg, err := config.Load(getEnv("CONFIG_PATH", "configs/base.yaml"))
	if err != nil {
		log.Fatalf("Failed to load configuration: %v", err)
	}

	databaseURL := os.Getenv("DATABASE_URL")
	var dbConfig repository.DBConfig

	if databaseURL != "" {
		dbConfig = repository.DBConfig{
			DatabaseURL:     databaseURL,
			MaxConnections:  20,
			MinConnections:  2,
			MaxConnLifetime: 30 * time.Minute,
			MaxConnIdleTime: 5 * time.Minute,
		}
	} else {
		dbHost := getEnv("DB_HOST", "localhost")
		dbPassword := os.Getenv("DB_PASSWORD")
		if dbPassword == "" {
			log.Fatal("DB_PASSWORD or DATABASE_URL environment variable is required")
		}
		dbSSLMode := getEnv("DB_SSLMODE", "disable")
		warnIfInsecureDBConfig(dbHost, dbSSLMode, dbPassword)

		dbConfig = repository.DBConfig{
			Host:            dbHost,
			Port:            getEnvInt("DB_PORT", 5434),
			User:            getEnv("DB_USER", "orchestrix"),
			Password:        dbPassword,
			Database:        getEnv("DB_NAME", "orchestrix_dev"),
			SSLMode:         dbSSLMode,
			MaxConnections:  20,
			MinConnections:  2,
			MaxConnLifetime: 30 * time.Minute,
			MaxConnIdleTime: 5 * time.Minute,
		}
	}

	pool, err := repository.NewConnectionPool(context.Background(), dbConfig)
	if err != nil {
		log.Fatalf("Failed to connect to database: %v", err)
	}
	defer repository.ClosePool(pool)
	log.Println("Connected to database")

	repo := repository.NewPostgresJobRepository(pool)
	stateMachine := state.NewStateMachine()
	idGen := service.NewULIDGenerator()
	retryConfig := service.DefaultRetryConfig()
	resolver := dependency.NewResolver(repo)
	jobService := service.NewJobService(repo, stateMachine, idGen, retryConfig, resolver)

	keyRepo := auth.NewKeyRepository(pool)
	// The public demo key is opt-in.
	demoKey := os.Getenv("DEMO_API_KEY")
	if err := bootstrapAPIKey(context.Background(), keyRepo, demoKey); err != nil {
		log.Fatalf("Failed to bootstrap API key: %v", err)
	}

	executors := executor.NewExecutorRegistry()
	executors.Register("demo_job", executor.NewDemoExecutor(1*time.Second))
	executors.Register("http_webhook", executor.NewSSRFSafeWebhookExecutor(10*time.Second))
	executors.Register("compute_checksum", executor.NewChecksumExecutor())
	jobService.SetJobTypes(executors.Types())
	log.Println("Registered executors: demo_job, http_webhook, compute_checksum")

	// The queue holds no more than the workers can start next. Everything else
	// stays in the database, where it is durable and any instance can claim it.
	const numWorkers = 5
	jobChannel := make(chan *model.Job, numWorkers)
	m := metrics.NewMetrics()

	sched := scheduler.NewScheduler(
		repo,
		1*time.Second,
		50,
		jobChannel,
	)
	sched.EnableAdaptivePolling()
	sched.SetMaintenance(5*time.Second, func(ctx context.Context) {
		changed, err := jobService.Maintain(ctx)
		if err != nil {
			log.Printf("Maintenance failed: %v", err)
		} else if changed != "" {
			log.Printf("Maintenance: %s", changed)
		}
	})

	workers := worker.NewWorkerPool(
		numWorkers,
		jobChannel,
		executors,
		jobService,
		m,
		10*time.Second,
	)
	workers.SetIdleNotifier(sched.Wake)
	workers.Start()
	sched.Start()

	proxyHops := getEnvInt("TRUSTED_PROXY_HOPS", 0)
	rateLimiter := api.NewRateLimiter(120, 30) // per API key, or per IP on public routes
	rateLimiter.SetTrustedProxyHops(proxyHops)
	defer rateLimiter.Stop()
	authFailures := api.NewRateLimiter(12, 10) // failed logins per IP
	defer authFailures.Stop()

	handler := api.NewHandler(jobService, m)
	handler.SetDemoKey(demoKey)
	handler.SetReadinessCheck(pool.Ping)

	router := http.NewServeMux()
	router.HandleFunc("GET /", handler.Root)
	router.HandleFunc("POST /api/v1/jobs", handler.CreateJob)
	router.HandleFunc("GET /api/v1/jobs/{id}", handler.GetJob)
	router.HandleFunc("GET /api/v1/jobs", handler.ListJobs)
	router.HandleFunc("DELETE /api/v1/jobs/{id}", handler.CancelJob)
	router.HandleFunc("GET /health", handler.Ready)
	router.HandleFunc("GET /healthz", handler.Health)
	// Queue depth is read when scraped, so it costs nothing otherwise.
	exporter := promhttp.Handler()
	router.Handle("GET /metrics", api.AdminOnly(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if n, err := jobService.QueuedCount(r.Context()); err == nil {
			m.QueueDepth.Set(float64(n))
		}
		exporter.ServeHTTP(w, r)
	})))

	exemptFromAuth := map[string]bool{
		"/":        true,
		"/health":  true,
		"/healthz": true,
	}

	exemptFromRateLimit := map[string]bool{
		"/health":  true,
		"/healthz": true,
	}

	rateLimited := rateLimiter.Middleware(exemptFromRateLimit)(router)
	authed := auth.Middleware(keyRepo, exemptFromAuth, auth.WithFailureLimit(func(r *http.Request) bool {
		return authFailures.Allow(api.ClientIP(r, proxyHops))
	}))(rateLimited)
	counted := api.CountRequests(router, m.HTTPRequests)(authed)
	bodyLimited := api.MaxBodySizeMiddleware(maxRequestBodyBytes)(counted)

	port := cfg.Server.Port
	if envPort := os.Getenv("PORT"); envPort != "" {
		if p, err := strconv.Atoi(envPort); err == nil && p > 0 {
			port = p
		}
	}
	server := &http.Server{
		Addr:    ":" + strconv.Itoa(port),
		Handler: bodyLimited,
		// Without these a silent or very slow client keeps its connection forever.
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       15 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       60 * time.Second,
	}

	go func() {
		log.Printf("HTTP server listening on %s", server.Addr)
		if err := server.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Fatalf("HTTP server error: %v", err)
		}
	}()

	sigChan := make(chan os.Signal, 1)
	signal.Notify(sigChan, os.Interrupt, syscall.SIGTERM)
	<-sigChan

	log.Println("Shutting down gracefully...")

	ctx, cancel := context.WithTimeout(context.Background(), cfg.Shutdown.Timeout.Std())
	defer cancel()

	if err := server.Shutdown(ctx); err != nil {
		log.Printf("Server shutdown error: %v", err)
	}

	// Stop claiming first, let running jobs finish, then hand back whatever
	// was claimed but never started.
	sched.Stop()
	workers.Stop()
	sched.ReleaseQueued()

	log.Println("Shutdown complete")
}

func getEnv(key, defaultValue string) string {
	if value := os.Getenv(key); value != "" {
		return value
	}
	return defaultValue
}

func getEnvInt(key string, defaultValue int) int {
	if value := os.Getenv(key); value != "" {
		if parsed, err := strconv.Atoi(value); err == nil {
			return parsed
		}
	}
	return defaultValue
}

func warnIfInsecureDBConfig(host, sslMode, password string) {
	isLocal := host == "localhost" || host == "127.0.0.1" || host == "::1"

	if !isLocal && sslMode == "disable" {
		log.Printf("WARNING: connecting to database host %q with DB_SSLMODE=disable -- unencrypted connection", host)
	}
	if !isLocal && password == knownDevPassword {
		log.Printf("WARNING: DB_PASSWORD matches default development password against host %q", host)
	}
}

func bootstrapAPIKey(ctx context.Context, keyRepo *auth.KeyRepository, demoKey string) error {
	// 1. Register admin key if ADMIN_API_KEY is supplied
	if adminKey := os.Getenv("ADMIN_API_KEY"); adminKey != "" {
		if _, err := keyRepo.LookupByHash(ctx, auth.HashKey(adminKey)); errors.Is(err, auth.ErrKeyNotFound) {
			id := ulid.MustNew(ulid.Timestamp(time.Now()), ulid.Monotonic(cryptorand.Reader, 0)).String()
			if err := keyRepo.Create(ctx, id, auth.HashKey(adminKey), "admin-bootstrap (from ADMIN_API_KEY)"); err != nil {
				return err
			}
			log.Println("Registered API key from ADMIN_API_KEY environment variable")
		}
	} else {
		// A generated key could only be handed over through the logs, so ask
		// for one instead.
		count, err := keyRepo.Count(ctx)
		if err != nil {
			return fmt.Errorf("failed to check existing api keys: %w", err)
		}
		if count == 0 {
			log.Println("No API keys exist. Set ADMIN_API_KEY and restart to create one.")
		}
	}

	// 2. The demo key exists only while DEMO_API_KEY is set.
	if demoKey == "" {
		revoked, err := keyRepo.RevokeByName(ctx, demoKeyName)
		if err != nil {
			return err
		}
		if revoked > 0 {
			log.Println("Revoked the public demo key because DEMO_API_KEY is not set")
		}
		return nil
	}
	id := ulid.MustNew(ulid.Timestamp(time.Now()), ulid.Monotonic(cryptorand.Reader, 0)).String()
	if err := keyRepo.EnsureDemoKey(ctx, id, auth.HashKey(demoKey), demoKeyName); err != nil {
		return err
	}
	log.Println("Public demo key is enabled")
	return nil
}
