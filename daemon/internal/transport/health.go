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
	Store         *store.Store
	SandboxMode   string
	SandboxReason string
	LLMMode       string
	BrowserStatus func() map[string]any
	DesktopStatus func() map[string]any
	MCPStatus     func() map[string]any
	StartTime     time.Time
	WSServer      *WSServer
	WebUI         http.Handler
}

// BuildHealthSnapshot returns a secret-free telemetry snapshot shared by /healthz and daemon.status.
func BuildHealthSnapshot(cfg HealthConfig) map[string]any {
	start := cfg.StartTime
	if start.IsZero() {
		start = time.Now().UTC()
	}
	var ms goruntime.MemStats
	goruntime.ReadMemStats(&ms)
	payload := map[string]any{
		"status":         "ok",
		"protocol":       "locus.v1",
		"uptime_sec":     int64(time.Since(start).Seconds()),
		"goroutines":     goruntime.NumGoroutine(),
		"heap_alloc_mib": float64(ms.HeapAlloc) / (1024 * 1024),
		"memory_cap_mib": memoryCapMiB,
		"sandbox_mode":   cfg.SandboxMode,
	}
	if cfg.SandboxReason != "" {
		payload["sandbox_reason"] = cfg.SandboxReason
	}
	if cfg.LLMMode != "" {
		payload["llm_mode"] = cfg.LLMMode
	}
	if cfg.BrowserStatus != nil {
		payload["browserd"] = cfg.BrowserStatus()
	}
	if cfg.DesktopStatus != nil {
		payload["desktopd"] = cfg.DesktopStatus()
	}
	if cfg.MCPStatus != nil {
		payload["mcp"] = cfg.MCPStatus()
	}
	return payload
}

// NewHealthMux wraps the /v1/ws, /v1/web/ws, /api/web/*, /healthz, /readyz, and embedded Web PWA routes.
// Neither probe exposes any secrets, credentials, or PII.
func NewHealthMux(wsHandler http.Handler, cfg HealthConfig) http.Handler {
	if cfg.StartTime.IsZero() {
		cfg.StartTime = time.Now().UTC()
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
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		if r.Method == http.MethodHead {
			return
		}
		_ = json.NewEncoder(w).Encode(BuildHealthSnapshot(cfg))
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
