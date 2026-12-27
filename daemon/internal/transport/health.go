package transport

import (
	"context"
	"encoding/json"
	"net/http"
	goruntime "runtime"
	"time"

	"github.com/mevarx/locus/daemon/internal/store"
)

const memoryCapMiB = 1536

// HealthConfig configures lightweight, secret-free /healthz and /readyz probes plus optional Web UI mounting.
type HealthConfig struct {
	Store       *store.Store
	SandboxMode string
	StartTime   time.Time
	WSServer    *WSServer
	WebUI       http.Handler
}

// NewHealthMux wraps the /v1/ws, /v1/web/ws, /api/web/*, /healthz, /readyz, and embedded Web PWA routes.
// Neither probe exposes any secrets, credentials, or PII.
func NewHealthMux(wsHandler http.Handler, cfg HealthConfig) http.Handler {
	start := cfg.StartTime
	if start.IsZero() {
		start = time.Now().UTC()
	}
	mux := http.NewServeMux()
	if cfg.WSServer != nil {
		cfg.WSServer.RegisterRoutes(mux)
	} else if wsHandler != nil {
		mux.Handle("/v1/ws", wsHandler)
	}
	if cfg.WebUI != nil {
		mux.Handle("/", cfg.WebUI)
	}

	mux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		var ms goruntime.MemStats
		goruntime.ReadMemStats(&ms)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		if r.Method == http.MethodHead {
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"status":         "ok",
			"protocol":       "locus.v1",
			"uptime_sec":     int64(time.Since(start).Seconds()),
			"goroutines":     goruntime.NumGoroutine(),
			"heap_alloc_mib": float64(ms.HeapAlloc) / (1024 * 1024),
			"memory_cap_mib": memoryCapMiB,
			"sandbox_mode":   cfg.SandboxMode,
		})
	})

	mux.HandleFunc("/readyz", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if cfg.Store != nil {
			ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
			defer cancel()
			if _, err := cfg.Store.ListBots(ctx); err != nil {
				w.WriteHeader(http.StatusServiceUnavailable)
				if r.Method != http.MethodHead {
					_ = json.NewEncoder(w).Encode(map[string]any{
						"status": "not_ready",
						"error":  "store check failed",
					})
				}
				return
			}
		}
		w.WriteHeader(http.StatusOK)
		if r.Method == http.MethodHead {
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"status": "ready",
		})
	})

	return mux
}
