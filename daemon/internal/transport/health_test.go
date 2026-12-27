package transport

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/mevarx/locus/daemon/internal/store"
)

func TestHealthAndReadyProbes(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "health.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()

	h := NewHealthMux(nil, HealthConfig{
		Store:       st,
		SandboxMode: "bwrap",
		StartTime:   time.Now().Add(-5 * time.Second),
	})

	// /healthz returns 200 with protocol & memory ceiling info.
	req := httptest.NewRequest(http.MethodGet, "/healthz", nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("healthz status = %d, want 200", rec.Code)
	}
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode healthz: %v", err)
	}
	if body["status"] != "ok" || body["protocol"] != "locus.v1" {
		t.Fatalf("unexpected healthz payload: %+v", body)
	}

	// /readyz returns 200 when store is healthy.
	req2 := httptest.NewRequest(http.MethodGet, "/readyz", nil)
	rec2 := httptest.NewRecorder()
	h.ServeHTTP(rec2, req2)
	if rec2.Code != http.StatusOK {
		t.Fatalf("readyz status = %d, want 200", rec2.Code)
	}

	// BuildHealthSnapshot matches /healthz and exposes zero secrets.
	snap := BuildHealthSnapshot(HealthConfig{
		Store:       st,
		SandboxMode: "restricted",
		LLMMode:     "demo",
		StartTime:   time.Now().Add(-3 * time.Second),
	})
	if snap["protocol"] != "locus.v1" || snap["sandbox_mode"] != "restricted" || snap["llm_mode"] != "demo" {
		t.Fatalf("unexpected BuildHealthSnapshot: %+v", snap)
	}
	if _, leaked := snap["api_key"]; leaked {
		t.Fatalf("unexpected secret key in snapshot")
	}
}
