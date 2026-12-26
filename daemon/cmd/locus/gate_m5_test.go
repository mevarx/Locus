package main

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mevarx/locus/daemon/internal/browser"
	"github.com/mevarx/locus/daemon/internal/policy"
	"github.com/mevarx/locus/daemon/internal/runtime"
	"github.com/mevarx/locus/daemon/internal/store"
	"github.com/mevarx/locus/daemon/internal/transport"
)

func TestMilestone5Gate(t *testing.T) {
	pairStart := time.Now()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	tmp := t.TempDir()
	dbPath := filepath.Join(tmp, "locus.db")
	idPath := filepath.Join(tmp, "vm_identity.json")
	wsRoot := filepath.Join(tmp, "workspaces")

	// Mock UnifiedPush / ntfy receiver asserting zero-payload wakeups.
	var wakeCount atomic.Int32
	var lastWakeBody atomic.Value
	notifySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		lastWakeBody.Store(string(b))
		wakeCount.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer notifySrv.Close()

	// Local HTML test page for live Camoucat frame streaming.
	pageSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		_, _ = w.Write([]byte(`<html><head><title>M5 Gate</title></head><body><h1>Locus E2EE Live</h1></body></html>`))
	}))
	defer pageSrv.Close()

	st, err := store.Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()
	bot, err := st.EnsureDefaultBot(ctx, wsRoot)
	if err != nil {
		t.Fatal(err)
	}
	// Force always_allow: * to prove tainted git.push STILL forces ASK over E2EE!
	if err := st.UpdateBotPolicyRules(ctx, bot.ID, `[{"tool":"*","action":"always_allow"}]`); err != nil {
		t.Fatal(err)
	}

	vmID, err := transport.LoadOrCreateVMIdentity(idPath)
	if err != nil {
		t.Fatalf("LoadOrCreateVMIdentity: %v", err)
	}

	sup := browser.NewSupervisor(browser.Config{StreamInterval: 200 * time.Millisecond})
	defer sup.Close()

	reg := runtime.NewRegistry()
	browser.RegisterTools(reg, sup, st)
	pushTool := &m4FakePushTool{}
	reg.Register(pushTool)

	llm := &runtime.ScriptedLLMClient{Fn: func(_ context.Context, req runtime.LLMRequest) (runtime.LLMResponse, error) {
		switch req.Task.StepCount {
		case 0:
			return runtime.LLMResponse{ToolCall: &runtime.ProposedToolCall{
				Name: "browser.open",
				Args: map[string]any{"url": pageSrv.URL},
			}}, nil
		case 1:
			return runtime.LLMResponse{ToolCall: &runtime.ProposedToolCall{
				Name: "git.push",
				Args: map[string]any{"branch": "agent/m5-e2ee"},
			}}, nil
		default:
			return runtime.LLMResponse{Text: "M5 completed after E2EE approval."}, nil
		}
	}}

	eng := runtime.NewEngine(st, llm, reg, policy.DeterministicAutoReviewer{}, runtime.Config{Workers: 1})
	if err := eng.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer eng.Stop()

	notifier := transport.NewNotifier(st, notifySrv.URL, nil)
	notifier.Start(ctx)
	defer notifier.Stop()

	wsSrv := transport.NewWSServer(vmID, st, eng, nil)
	wsSrv.SetBrowser(sup)
	httpSrv := httptest.NewServer(wsSrv.Handler())
	defer httpSrv.Close()
	wsURL := "ws" + strings.TrimPrefix(httpSrv.URL, "http") + "/v1/ws"

	// 1. Issue single-use pairing QR payload; confirm raw token is NEVER persisted in SQLite.
	qr, err := transport.CreatePairToken(ctx, st, vmID, wsURL)
	if err != nil {
		t.Fatalf("CreatePairToken: %v", err)
	}
	var rawTokCount int
	_ = st.DB().QueryRowContext(ctx, `SELECT COUNT(*) FROM pair_tokens WHERE token_hash LIKE ?`, "%"+qr.PairToken+"%").Scan(&rawTokCount)
	if rawTokCount != 0 {
		t.Fatalf("raw pair_token leaked into pair_tokens table")
	}

	// 2. Fresh device pairs via Noise_IK handshake in < 60s.
	cliPub, cliPriv, _ := ed25519.GenerateKey(rand.Reader)
	cliID, _ := transport.IdentityFromEd25519(cliPriv, cliPub)
	c1, err := transport.DialWS(ctx, wsURL, qr.VMPubkey, cliID, "Test Android", qr.PairToken)
	if err != nil {
		t.Fatalf("DialWS pair: %v", err)
	}
	if time.Since(pairStart) > 60*time.Second {
		t.Fatalf("pairing exceeded 60s gate")
	}
	deviceID := c1.DeviceID()
	if deviceID == "" {
		t.Fatalf("expected non-empty device_id")
	}

	// 3. Replaying burned pair_token from a second device MUST fail.
	cli2Pub, cli2Priv, _ := ed25519.GenerateKey(rand.Reader)
	cli2ID, _ := transport.IdentityFromEd25519(cli2Priv, cli2Pub)
	if _, err := transport.DialWS(ctx, wsURL, qr.VMPubkey, cli2ID, "Replay Phone", qr.PairToken); err == nil {
		t.Fatalf("expected replayed pair_token to be rejected")
	}

	// 4. Send initial sync and chat.send triggering tainted browser -> git.push ASK.
	if err := c1.Send(ctx, "sync.request", map[string]any{"last_seen_seq": 0, "thread_id": "m5-thr"}); err != nil {
		t.Fatal(err)
	}
	catchup1, err := c1.ReadEnvelope(ctx)
	if err != nil || catchup1.Kind != "sync.catchup" {
		t.Fatalf("expected sync.catchup, got %+v err=%v", catchup1, err)
	}
	lastSeen := catchup1.Seq

	if err := c1.Send(ctx, "chat.send", map[string]any{
		"thread_id": "m5-thr",
		"bot_id":    bot.ID,
		"text":      "sensitive prompt must not hit webhook",
	}); err != nil {
		t.Fatal(err)
	}

	// 5. Simulate airplane mode immediately by disconnecting c1.
	_ = c1.Close()

	// Wait for task to open browser, become tainted, pause in waiting_approval, and trigger zero-payload wake.
	deadline := time.Now().Add(20 * time.Second)
	var approvalID string
	for time.Now().Before(deadline) {
		aps, _ := st.ListPendingApprovals(ctx)
		if len(aps) == 1 && aps[0].ToolName == "git.push" && aps[0].Tainted {
			approvalID = aps[0].ID
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if approvalID == "" {
		t.Fatalf("timed out waiting for tainted git.push approval while disconnected")
	}
	if pushTool.calls.Load() != 0 {
		t.Fatalf("tainted git.push executed before approval")
	}
	// Verify zero-payload webhook fired without leaking prompt/args.
	wakeDeadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(wakeDeadline) && wakeCount.Load() == 0 {
		time.Sleep(15 * time.Millisecond)
	}
	if wakeCount.Load() == 0 {
		t.Fatalf("expected UnifiedPush/ntfy zero-payload wake webhook")
	}
	wBody, _ := lastWakeBody.Load().(string)
	if strings.Contains(wBody, "sensitive prompt") || strings.Contains(wBody, "git.push") {
		t.Fatalf("webhook leaked sensitive payload: %q", wBody)
	}

	// 6. Reconnect after airplane mode with saved key (NO pair_token) and catch up from last_seen_seq.
	c2, err := transport.DialWS(ctx, wsURL, qr.VMPubkey, cliID, "Test Android", "")
	if err != nil {
		t.Fatalf("DialWS reconnect: %v", err)
	}
	defer c2.Close()

	if err := c2.Send(ctx, "sync.request", map[string]any{"last_seen_seq": lastSeen, "thread_id": "m5-thr"}); err != nil {
		t.Fatal(err)
	}
	catchup2, err := c2.ReadEnvelope(ctx)
	if err != nil || catchup2.Kind != "sync.catchup" {
		t.Fatalf("expected sync.catchup on reconnect, got %+v err=%v", catchup2, err)
	}
	if !strings.Contains(string(catchup2.Payload), approvalID) {
		t.Fatalf("expected missed approval %s in reconnect sync.catchup: %s", approvalID, string(catchup2.Payload))
	}

	// 7. Approve tainted git.push over encrypted WS.
	if err := c2.Send(ctx, "approval.decide", map[string]any{
		"approval_id": approvalID,
		"decision":    store.DecisionAllowOnce,
	}); err != nil {
		t.Fatal(err)
	}
	doneDeadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(doneDeadline) && pushTool.calls.Load() == 0 {
		time.Sleep(25 * time.Millisecond)
	}
	if pushTool.calls.Load() != 1 {
		t.Fatalf("expected approved git.push to execute exactly once, got %d", pushTool.calls.Load())
	}

	// 8. Live Camoucat JPEG frame streaming over E2EE WS, then disable (0 FPS).
	if err := c2.Send(ctx, "browser.stream", map[string]any{"enabled": true}); err != nil {
		t.Fatal(err)
	}
	frameFound := false
	readDeadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(readDeadline) {
		rCtx, rCancel := context.WithTimeout(ctx, 5*time.Second)
		env, err := c2.ReadEnvelope(rCtx)
		rCancel()
		if err != nil {
			t.Fatalf("ReadEnvelope waiting for browser.frame: %v", err)
		}
		if env.Kind == "browser.frame" {
			var f browser.Frame
			if err := json.Unmarshal(env.Payload, &f); err != nil {
				t.Fatalf("decode browser.frame: %v", err)
			}
			if jpg, err := base64.StdEncoding.DecodeString(f.JPEGBase64); err != nil || len(jpg) < 100 {
				t.Fatalf("invalid JPEG frame over E2EE WS: err=%v len=%d", err, len(jpg))
			}
			frameFound = true
			break
		}
	}
	if !frameFound {
		t.Fatalf("did not receive encrypted browser.frame")
	}
	if err := c2.Send(ctx, "browser.stream", map[string]any{"enabled": false}); err != nil {
		t.Fatal(err)
	}
	stopDeadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(stopDeadline) {
		rCtx, rCancel := context.WithTimeout(ctx, 5*time.Second)
		env, err := c2.ReadEnvelope(rCtx)
		rCancel()
		if err != nil {
			t.Fatalf("ReadEnvelope waiting for browser.stream.ok: %v", err)
		}
		if env.Kind == "browser.stream.ok" {
			break
		}
	}
	stoppedCount := sup.FrameCount()
	time.Sleep(450 * time.Millisecond)
	if sup.FrameCount() != stoppedCount {
		t.Fatalf("expected 0 FPS after disabling streaming over WS: before=%d after=%d", stoppedCount, sup.FrameCount())
	}

	// 9. RevokeDevice terminates active WS immediately and blocks reconnect.
	if err := wsSrv.RevokeDevice(ctx, deviceID); err != nil {
		t.Fatalf("RevokeDevice: %v", err)
	}
	rCtx, rCancel := context.WithTimeout(ctx, 2*time.Second)
	_, err = c2.ReadEnvelope(rCtx)
	rCancel()
	if err == nil {
		t.Fatalf("expected active WS to terminate after RevokeDevice")
	}
	if _, err := transport.DialWS(ctx, wsURL, qr.VMPubkey, cliID, "Revoked Phone", ""); err == nil {
		t.Fatalf("expected revoked device reconnect to fail")
	}
}
