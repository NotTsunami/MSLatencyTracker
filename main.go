// MSLatencyTracker pings MapleStory channel servers on an interval and serves
// the latest, average, and historical latency over a REST API.
package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"

	"mslatencytracker/db"
	"mslatencytracker/handlers"
	"mslatencytracker/pinger"
	"mslatencytracker/store"
)

func main() {
	if err := run(); err != nil {
		log.Fatal(err)
	}
}

// run wires everything up and blocks until shutdown. Returning an error (rather
// than calling log.Fatal deep inside) lets every deferred Close run first, and
// main still exits non-zero.
func run() error {
	port := getenv("PORT", "8080")
	databasePath := getenv("DATABASE_PATH", "data/mslatency.db")

	pingInterval := time.Duration(getenvInt("PING_INTERVAL_MS", 300000)) * time.Millisecond
	pingTimeout := time.Duration(getenvInt("PING_TIMEOUT_S", 5)) * time.Second
	retention := time.Duration(getenvInt("HISTORY_RETENTION_HOURS", 24)) * time.Hour
	cleanupInterval := time.Duration(getenvInt("CLEANUP_INTERVAL_MIN", 60)) * time.Minute

	database, err := db.Open(databasePath)
	if err != nil {
		return fmt.Errorf("open database %s: %w", databasePath, err)
	}
	defer database.Close()

	if err := db.Migrate(database); err != nil {
		return fmt.Errorf("migrate: %w", err)
	}

	s := store.New(database)

	mux := http.NewServeMux()

	// Health check: confirms the database is usable. Tied to the request
	// context so a wedged database fails the check instead of hanging it.
	mux.HandleFunc("GET /health", func(w http.ResponseWriter, r *http.Request) {
		if err := database.PingContext(r.Context()); err != nil {
			handlers.WriteJSON(w, http.StatusServiceUnavailable, map[string]string{"status": "unhealthy"})
			return
		}
		handlers.WriteJSON(w, http.StatusOK, map[string]string{"status": "ok"})
	})

	handlers.New(s).Register(mux, "/api/v1")

	// ctx is cancelled on SIGINT/SIGTERM; the background workers stop with it.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	pinger.Start(ctx, s, pingInterval, pingTimeout)
	startCleanup(ctx, database, retention, cleanupInterval)

	server := &http.Server{
		Addr:    ":" + port,
		Handler: logRequests(cors(mux)),
		// The API is public; cap how long a connection can stall so slow
		// clients can't pin connections open indefinitely.
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       2 * time.Minute,
	}

	serverErr := make(chan error, 1)
	go func() {
		log.Printf("MSLatencyTracker listening on port %s", port)
		if err := server.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			serverErr <- err
		}
	}()

	var runErr error
	select {
	case <-ctx.Done():
		log.Println("Shutting down...")
	case err := <-serverErr:
		runErr = fmt.Errorf("server: %w", err)
	}

	// Give in-flight requests a grace period to complete.
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := server.Shutdown(shutdownCtx); err != nil {
		log.Printf("Shutdown error: %v", err)
	}
	return runErr
}

// startCleanup runs the expired-row deletion job now and then on a timer
// until ctx is cancelled. Running it at startup matters: if the process
// restarts more often than the interval, a ticker-only job would never fire
// and the table would grow without bound.
func startCleanup(ctx context.Context, database *sql.DB, retention, interval time.Duration) {
	cleanup := func() {
		runCtx, cancel := context.WithTimeout(ctx, time.Minute)
		defer cancel()
		n, err := db.CleanupOldRows(runCtx, database, retention)
		if err != nil {
			log.Printf("Cleanup failed: %v", err)
			return
		}
		if n > 0 {
			log.Printf("Cleanup: deleted %d expired rows.", n)
		}
	}

	go func() {
		cleanup()
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				cleanup()
			}
		}
	}()
}

// cors allows requests from any origin and short-circuits the browser's
// OPTIONS preflight with a 204.
func cors(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Access-Control-Allow-Origin", "*")
		h.Set("Access-Control-Allow-Methods", "GET, OPTIONS")
		h.Set("Access-Control-Allow-Headers", "*")

		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// statusRecorder captures the status code a handler writes, for the log.
type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (r *statusRecorder) WriteHeader(code int) {
	r.status = code
	r.ResponseWriter.WriteHeader(code)
}

// logRequests writes one access-log line per request, except successful
// health checks, which Docker makes every 30s. In production the only
// path to this service is the cloudflared tunnel, so the real client address
// is Cloudflare's CF-Connecting-IP header; in local dev it is absent and the
// socket address is used instead.
func logRequests(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		rec := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
		next.ServeHTTP(rec, r)
		if r.URL.Path == "/health" && rec.status == http.StatusOK {
			return
		}

		client := r.Header.Get("CF-Connecting-IP")
		if client == "" {
			client = r.RemoteAddr
		}
		log.Printf("%d %s %s %s %s", rec.status, r.Method, r.URL.Path, time.Since(start), client)
	})
}

// getenv returns the value of an env var, or a fallback if it is unset/empty.
func getenv(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

// getenvInt is like getenv but parses the value as a positive integer,
// falling back on a missing, invalid, or non-positive value. Every caller
// builds a ticker or timeout duration, where zero or negative would panic.
func getenvInt(key string, fallback int) int {
	if v := os.Getenv(key); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			return n
		}
		log.Printf("Ignoring %s=%q: not a positive integer; using default %d", key, v, fallback)
	}
	return fallback
}
