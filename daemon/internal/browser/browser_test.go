package browser

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mevarx/locus/daemon/internal/store"
)

func TestSupervisorSecretIsolationMutexStreamingAndSecretForm(t *testing.T) {
	ctx := context.Background()
	t.Setenv("LLM_API_KEY", "browser-unit-canary-secret")
	t.Setenv("GITHUB_TOKEN", "ghp_browser_unit_canary")

	// Start a lightweight local HTTP server so even with real browserd it loads cleanly,
	// or use browserd/main.py directly.
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		_, _ = w.Write([]byte(`<html><head><title>Unit</title></head><body>
			<input id="pw" type="password" />
			<button id="go" onclick="document.title = document.getElementById('pw').value ? 'HAS_PW' : 'EMPTY'">Go</button>
			<div class="row">A</div><div class="row">B</div>
		</body></html>`))
	}))
	defer ts.Close()

	sup := NewSupervisor(Config{StreamInterval: 150 * time.Millisecond})
	defer sup.Close()

	// 1. Secret isolation: host secrets must NOT appear in browserd env keys.
	keys, err := sup.EnvKeys(ctx)
	if err != nil {
		t.Fatalf("EnvKeys: %v", err)
	}
	for _, k := range keys {
		if k == "LLM_API_KEY" || k == "GITHUB_TOKEN" {
			t.Fatalf("SECRET_ISOLATION violated: %s present in browserd env", k)
		}
	}

	// 2. Single-slot mutex: concurrent pings must never spawn > 1 worker.
	var wg sync.WaitGroup
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := sup.Ping(ctx); err != nil {
				t.Errorf("concurrent Ping failed: %v", err)
			}
		}()
	}
	wg.Wait()
	if max := sup.MaxConcurrentWorkers(); max != 1 {
		t.Fatalf("expected MaxConcurrentWorkers=1, got %d", max)
	}

	// 3. 0 FPS before streaming enabled.
	if fc := sup.FrameCount(); fc != 0 {
		t.Fatalf("expected 0 frames before streaming enabled, got %d", fc)
	}

	if _, err := sup.Open(ctx, ts.URL); err != nil {
		t.Fatalf("Open: %v", err)
	}

	// 4. Streaming delivers JPEG frames when enabled and stops cleanly (0 FPS) when disabled.
	_, ch, unsub := sup.SubscribeFrames()
	defer unsub()
	sup.SetStreaming("c1", true, "task-1")
	select {
	case f := <-ch:
		if f.JPEGBase64 == "" || f.Width != 1280 || f.Height != 720 {
			t.Fatalf("invalid frame received: width=%d height=%d b64len=%d", f.Width, f.Height, len(f.JPEGBase64))
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for streamed JPEG frame")
	}
	sup.SetStreaming("c1", false, "")
	stoppedCount := sup.FrameCount()
	time.Sleep(400 * time.Millisecond)
	if after := sup.FrameCount(); after != stoppedCount {
		t.Fatalf("expected 0 FPS after streaming disabled: before=%d after=%d", stoppedCount, after)
	}

	// 5. Masked secret form + recorder must never persist secret value.
	st, err := store.Open(ctx, ":memory:")
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	if err := sup.Recorder().Start("secret_flow"); err != nil {
		t.Fatalf("Recorder.Start: %v", err)
	}
	form := sup.RegisterSecretForm("task-1", "Password", "#pw", "", nil)
	const secretVal = "never-log-this-pw-888"
	if err := sup.SubmitSecret(ctx, form.FormID, secretVal); err != nil {
		t.Fatalf("SubmitSecret: %v", err)
	}
	// Consuming form a second time must fail.
	if err := sup.SubmitSecret(ctx, form.FormID, "x"); err == nil {
		t.Fatalf("expected error on reusing consumed secret form")
	}
	resp, err := sup.Interact(ctx, InteractParams{Action: "click", ElementID: "#go"})
	if err != nil || resp.Title != "HAS_PW" {
		t.Fatalf("expected injected secret to set title=HAS_PW, got %+v err=%v", resp, err)
	}
	sk, err := sup.Recorder().StopAndSave(ctx, st)
	if err != nil {
		t.Fatalf("StopAndSave: %v", err)
	}
	if strings.Contains(sk.StepsJSON, secretVal) || strings.Contains(sk.MarkdownSpec, secretVal) {
		t.Fatalf("NO_RAW_SECRET_LOGS violated: secret leaked into recorded skill")
	}
	if !strings.Contains(sk.StepsJSON, "secret_placeholder") {
		t.Fatalf("expected secret_placeholder in recorded steps, got %s", sk.StepsJSON)
	}

	// 6. Artifact collect & traversal rejection.
	ws := t.TempDir()
	if _, err := resolveArtifactPath(ws, "../escape.json"); err == nil {
		t.Fatalf("expected path traversal rejection")
	}
	if _, err := resolveArtifactPath(ws, "/etc/passwd"); err == nil {
		t.Fatalf("expected absolute outside-artifacts rejection")
	}
	if _, err := resolveArtifactPath(ws, "notes.txt"); err == nil {
		t.Fatalf("expected non-.json rejection")
	}
	absOut, err := resolveArtifactPath(ws, "/workspace/artifacts/rows.json")
	if err != nil {
		t.Fatalf("resolveArtifactPath: %v", err)
	}
	cResp, err := sup.Collect(ctx, map[string]any{"item_selector": ".row"}, absOut)
	if err != nil || cResp.Count != 2 {
		t.Fatalf("Collect failed: resp=%+v err=%v", cResp, err)
	}
	raw, err := os.ReadFile(filepath.Join(ws, "artifacts", "rows.json"))
	if err != nil {
		t.Fatalf("read artifact file: %v", err)
	}
	var parsed map[string]any
	if err := json.Unmarshal(raw, &parsed); err != nil {
		t.Fatalf("invalid artifact json: %v", err)
	}
}
