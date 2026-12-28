package desktop

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mevarx/locus/daemon/internal/runtime"
)

const mockDesktopWorkerPy = `
import json, os, sys
ptr = {"x": 100, "y": 100}
for line in sys.stdin:
    line = line.strip()
    if not line:
        continue
    req = json.loads(line)
    op = req.get("op", "")
    rid = req.get("id", "")
    if op == "env_keys":
        resp = {"id": rid, "ok": True, "untrusted": False, "keys": sorted(os.environ.keys())}
    elif op == "start":
        resp = {"id": rid, "ok": True, "untrusted": False, "mode": req.get("mode", "virtual"), "display": req.get("display", ":99"), "width": 1280, "height": 720}
    elif op in ("screenshot", "frame"):
        resp = {"id": rid, "ok": True, "untrusted": True, "display": ":99", "jpeg_base64": "ZmFrZQ==", "width": 1280, "height": 720}
    elif op == "pointer":
        resp = {"id": rid, "ok": True, "untrusted": False, "x": ptr["x"], "y": ptr["y"]}
    elif op == "simulate_user_move":
        ptr["x"], ptr["y"] = int(req.get("x", 0)), int(req.get("y", 0))
        resp = {"id": rid, "ok": True, "untrusted": False}
    elif op == "click":
        ptr["x"] = int(float(req.get("x", 0)) * 1280)
        ptr["y"] = int(float(req.get("y", 0)) * 720)
        resp = {"id": rid, "ok": True, "untrusted": False}
    elif op == "inject_secret":
        # Never echo secret back.
        resp = {"id": rid, "ok": True, "untrusted": False, "injected": True}
    elif op == "close":
        resp = {"id": rid, "ok": True, "untrusted": False, "closed": True}
    else:
        resp = {"id": rid, "ok": True, "untrusted": False}
    sys.stdout.write(json.dumps(resp) + "\n")
    sys.stdout.flush()
`

func findTestPython(t *testing.T) string {
	t.Helper()
	for _, name := range []string{"python3", "python"} {
		if p, err := exec.LookPath(name); err == nil {
			return p
		}
	}
	t.Skip("python3/python not available on host")
	return ""
}

func TestDesktopSupervisorIsolationStreamingTaintAndTakeover(t *testing.T) {
	py := findTestPython(t)
	script := filepath.Join(t.TempDir(), "mock_desktopd.py")
	if err := os.WriteFile(script, []byte(mockDesktopWorkerPy), 0o600); err != nil {
		t.Fatalf("write mock worker: %v", err)
	}

	t.Setenv("LLM_API_KEY", "canary-secret-123")
	sup := NewSupervisor(Config{
		PythonPath:     py,
		ScriptPath:     script,
		Mode:           "virtual",
		Display:        ":99",
		StreamInterval: 40 * time.Millisecond,
	})
	defer sup.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// 1. Secret isolation: canary LLM_API_KEY MUST NOT leak to desktopd env.
	keys, err := sup.EnvKeys(ctx)
	if err != nil {
		t.Fatalf("EnvKeys: %v", err)
	}
	for _, k := range keys {
		if k == "LLM_API_KEY" {
			t.Fatalf("secret isolation violated: LLM_API_KEY present in desktopd env (%v)", keys)
		}
	}

	// 2. Zero-FPS idle before streaming starts.
	if sup.FrameCount() != 0 {
		t.Fatalf("expected 0 frames before streaming, got %d", sup.FrameCount())
	}
	_, ch, unsub := sup.SubscribeFrames()
	defer unsub()
	sup.SetStreaming("c1", true)
	select {
	case f := <-ch:
		if f.JPEGBase64 == "" {
			t.Fatalf("expected non-empty frame jpeg_base64")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for streamed desktop frame")
	}
	sup.SetStreaming("c1", false)
	countAfterStop := sup.FrameCount()
	time.Sleep(120 * time.Millisecond)
	if sup.FrameCount() != countAfterStop {
		t.Fatalf("expected 0 FPS after stopping stream (before=%d after=%d)", countAfterStop, sup.FrameCount())
	}

	// 3. Untrusted tainting on desktop tools.
	reg := runtime.NewRegistry()
	RegisterTools(reg, sup)
	shotTool, ok := reg.Get("desktop.screenshot")
	if !ok {
		t.Fatal("desktop.screenshot not registered")
	}
	if !shotTool.Meta().UntrustedSource {
		t.Fatal("desktop.screenshot MUST set UntrustedSource=true")
	}
	out, err := shotTool.Execute(ctx, nil, nil)
	if err != nil {
		t.Fatalf("desktop.screenshot Execute: %v", err)
	}
	if !out.Untrusted {
		t.Fatal("desktop.screenshot output MUST be Untrusted=true")
	}

	// 4. Human takeover pauses mutating agent tools until released.
	clickTool, _ := reg.Get("desktop.click")
	typeTool, _ := reg.Get("desktop.type")
	sup.SetHumanTakeover(true)
	if _, err := clickTool.Execute(ctx, nil, map[string]any{"x": 0.5, "y": 0.5}); err == nil || !strings.Contains(err.Error(), "human takeover") {
		t.Fatalf("expected human takeover block on desktop.click, got %v", err)
	}
	if _, err := typeTool.Execute(ctx, nil, map[string]any{"text": "hi"}); err == nil || !strings.Contains(err.Error(), "human takeover") {
		t.Fatalf("expected human takeover block on desktop.type, got %v", err)
	}
	sup.SetHumanTakeover(false)
	if _, err := clickTool.Execute(ctx, nil, map[string]any{"x": 0.5, "y": 0.5}); err != nil {
		t.Fatalf("expected desktop.click allowed after takeover release, got %v", err)
	}

	// 4b. Dry-run mode previews desktop actions without mutating the screen.
	dryOut, err := clickTool.Execute(ctx, nil, map[string]any{"x": 0.25, "y": 0.75, "dry_run": true})
	if err != nil || dryOut.Data["dry_run"] != true {
		t.Fatalf("expected dry_run click preview, got out=%+v err=%v", dryOut, err)
	}

	// 4c. Mouse-yield: simulate user moving cursor > 3px after agent click.
	if _, err := sup.call(ctx, map[string]any{"op": "simulate_user_move", "x": 900, "y": 500}); err != nil {
		t.Fatalf("simulate_user_move: %v", err)
	}
	if _, err := clickTool.Execute(ctx, nil, map[string]any{"x": 0.4, "y": 0.4}); err == nil || !strings.Contains(err.Error(), "user moved mouse") {
		t.Fatalf("expected mouse-yield pause error, got %v", err)
	}
	// After yielding once (flag cleared), subsequent click proceeds.
	if _, err := clickTool.Execute(ctx, nil, map[string]any{"x": 0.4, "y": 0.4}); err != nil {
		t.Fatalf("expected click after mouse yield to succeed, got %v", err)
	}

	// 5. InjectSecret succeeds without error.
	if err := sup.InjectSecret(ctx, "super-secret-value"); err != nil {
		t.Fatalf("InjectSecret: %v", err)
	}
}
