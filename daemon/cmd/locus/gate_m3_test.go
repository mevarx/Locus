package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mevarx/locus/daemon/internal/browser"
	"github.com/mevarx/locus/daemon/internal/ipc"
	"github.com/mevarx/locus/daemon/internal/policy"
	"github.com/mevarx/locus/daemon/internal/runtime"
	"github.com/mevarx/locus/daemon/internal/store"
)

func waitNextKind(t *testing.T, c *ipc.Client, wantKind string, timeout time.Duration) ipc.Envelope {
	t.Helper()
	type res struct {
		env ipc.Envelope
		err error
	}
	ch := make(chan res, 1)
	go func() {
		for {
			env, err := c.NextEnvelope()
			if err != nil {
				ch <- res{err: err}
				return
			}
			if env.Kind == wantKind {
				ch <- res{env: env}
				return
			}
		}
	}()
	select {
	case r := <-ch:
		if r.err != nil {
			t.Fatalf("error waiting for %s: %v", wantKind, r.err)
		}
		return r.env
	case <-time.After(timeout):
		t.Fatalf("timed out waiting for envelope kind=%s", wantKind)
		return ipc.Envelope{}
	}
}

func TestMilestone3Gate(t *testing.T) {
	const hostCanary = "m3-host-secret-canary"
	const formSecret = "m3-masked-pass-999"
	t.Setenv("LLM_API_KEY", hostCanary)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// 1. Local JS test site with /login (password + simulated CAPTCHA) and /dashboard.
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		switch r.URL.Path {
		case "/login":
			_, _ = w.Write([]byte(`<!doctype html>
<html><head><title>Login</title></head>
<body style="margin:0;padding:0;width:1280px;height:720px;">
  <input id="user" type="text" style="position:fixed;left:100px;top:100px;width:240px;height:40px;" />
  <input id="pass" type="password" style="position:fixed;left:100px;top:170px;width:240px;height:40px;" />
  <button id="captcha" data-captcha="1" style="position:fixed;left:100px;top:240px;width:240px;height:50px;"
    onclick="window.captchaSolved=true;this.innerText='SOLVED';">Verify CAPTCHA</button>
  <button id="submit" style="position:fixed;left:100px;top:320px;width:240px;height:50px;"
    onclick="if(document.getElementById('user').value==='alice' && document.getElementById('pass').value==='` + formSecret + `' && window.captchaSolved){location.href='/dashboard';}else{document.title='AUTH_FAIL';}">Login</button>
</body></html>`))
		case "/dashboard":
			_, _ = w.Write([]byte(`<!doctype html>
<html><head><title>Dashboard</title></head>
<body style="margin:0;padding:0;width:1280px;height:720px;">
  <ul>
    <li class="item">Item A</li>
    <li class="item">Item B</li>
  </ul>
  <button id="ping" style="position:fixed;left:100px;top:200px;width:200px;height:50px;"
    onclick="document.getElementById('status').innerText='PINGED';document.title='PINGED';">Ping</button>
  <div id="status">IDLE</div>
</body></html>`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer ts.Close()

	tmp := t.TempDir()
	dbPath := filepath.Join(tmp, "locus.db")
	sockPath := filepath.Join(tmp, "locusd.sock")
	wsRoot := filepath.Join(tmp, "workspaces")

	st, err := store.Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()
	bot, err := st.EnsureDefaultBot(ctx, wsRoot)
	if err != nil {
		t.Fatalf("EnsureDefaultBot: %v", err)
	}

	sup := browser.NewSupervisor(browser.Config{StreamInterval: 200 * time.Millisecond})
	defer sup.Close()

	// Assert 0 FPS before streaming is enabled.
	if fc := sup.FrameCount(); fc != 0 {
		t.Fatalf("expected 0 frames before streaming enabled, got %d", fc)
	}

	reg := runtime.NewRegistry()
	browser.RegisterTools(reg, sup, st)

	// Scripted workflow:
	// step 0: browser.open /login (taints task!)
	// step 1: browser.handoff with secret_selector="#pass" (parks in waiting_takeover + secret.form)
	// step 2: browser.collect on /dashboard -> /workspace/artifacts/dashboard.json
	// step 3: final summary
	llm := &runtime.ScriptedLLMClient{Fn: func(_ context.Context, req runtime.LLMRequest) (runtime.LLMResponse, error) {
		switch req.Task.StepCount {
		case 0:
			return runtime.LLMResponse{ToolCall: &runtime.ProposedToolCall{
				Name: "browser.open",
				Args: map[string]any{"url": ts.URL + "/login"},
			}}, nil
		case 1:
			return runtime.LLMResponse{ToolCall: &runtime.ProposedToolCall{
				Name: "browser.handoff",
				Args: map[string]any{
					"reason":          "login+captcha",
					"secret_selector": "#pass",
					"secret_label":    "Portal Password",
					"task_id":         req.Task.ID,
				},
			}}, nil
		case 2:
			return runtime.LLMResponse{ToolCall: &runtime.ProposedToolCall{
				Name: "browser.collect",
				Args: map[string]any{
					"out_file": "/workspace/artifacts/dashboard.json",
					"schema":   map[string]any{"item_selector": "li.item"},
				},
			}}, nil
		default:
			return runtime.LLMResponse{Text: "Collected dashboard items after takeover."}, nil
		}
	}}

	eng := runtime.NewEngine(st, llm, reg, policy.DeterministicAutoReviewer{}, runtime.Config{Workers: 1})
	if err := eng.Start(ctx); err != nil {
		t.Fatalf("eng.Start: %v", err)
	}
	defer eng.Stop()

	srv := ipc.NewServer(sockPath, st, eng, nil)
	srv.SetBrowser(sup)
	if err := srv.Listen(); err != nil {
		t.Fatalf("srv.Listen: %v", err)
	}
	go func() { _ = srv.Serve(ctx) }()
	defer srv.Close()

	// Connect client & subscribe to events.
	client, err := ipc.Dial(sockPath, 3*time.Second)
	if err != nil {
		t.Fatalf("ipc.Dial: %v", err)
	}
	defer client.Close()
	if err := client.Send("sync.request", map[string]any{"last_seen_seq": 0, "thread_id": "m3-gate"}); err != nil {
		t.Fatalf("sync.request: %v", err)
	}
	waitNextKind(t, client, "sync.catchup", 3*time.Second)

	// Start task via chat.send.
	if err := client.Send("chat.send", map[string]any{
		"thread_id": "m3-gate",
		"bot_id":    bot.ID,
		"text":      "sign in and collect dashboard",
	}); err != nil {
		t.Fatalf("chat.send: %v", err)
	}
	acceptedEnv := waitNextKind(t, client, "chat.accepted", 3*time.Second)
	var accepted struct {
		TaskID string `json:"task_id"`
	}
	_ = json.Unmarshal(acceptedEnv.Payload, &accepted)

	// Wait for secret.form emitted right as task parks in waiting_takeover.
	sfEnv := waitNextKind(t, client, "secret.form", 25*time.Second)
	var sf struct {
		FormID string `json:"form_id"`
	}
	if err := json.Unmarshal(sfEnv.Payload, &sf); err != nil || sf.FormID == "" {
		t.Fatalf("invalid secret.form payload: %s", string(sfEnv.Payload))
	}

	// Verify task is tainted and parked in waiting_takeover.
	tk, err := st.GetTask(ctx, accepted.TaskID)
	if err != nil || !tk.Tainted || tk.Status != store.TaskWaitingTakeover {
		t.Fatalf("expected tainted waiting_takeover task, got %+v err=%v", tk, err)
	}

	// Enable streaming -> verify valid JPEG frame (1280x720) -> disable -> verify 0 FPS.
	if err := client.Send("browser.stream", map[string]any{"enabled": true, "task_id": tk.ID}); err != nil {
		t.Fatalf("browser.stream enable: %v", err)
	}
	frameEnv := waitNextKind(t, client, "browser.frame", 10*time.Second)
	var frame browser.Frame
	if err := json.Unmarshal(frameEnv.Payload, &frame); err != nil {
		t.Fatalf("decode browser.frame: %v", err)
	}
	if frame.Width != 1280 || frame.Height != 720 {
		t.Fatalf("unexpected frame size: %dx%d", frame.Width, frame.Height)
	}
	if rawJPG, err := base64.StdEncoding.DecodeString(frame.JPEGBase64); err != nil || len(rawJPG) < 100 {
		t.Fatalf("invalid JPEG frame data: err=%v len=%d", err, len(rawJPG))
	}

	if err := client.Send("browser.stream", map[string]any{"enabled": false}); err != nil {
		t.Fatalf("browser.stream disable: %v", err)
	}
	waitNextKind(t, client, "browser.stream.ok", 5*time.Second)
	countAfterStop := sup.FrameCount()
	time.Sleep(450 * time.Millisecond)
	if after := sup.FrameCount(); after != countAfterStop {
		t.Fatalf("expected 0 FPS after streaming off: before=%d after=%d", countAfterStop, after)
	}

	// Remote takeover input: tap #user (center 220,120), type "alice", tap #captcha (220,265).
	sendInput := func(p map[string]any) {
		t.Helper()
		if err := client.Send("browser.input", p); err != nil {
			t.Fatalf("browser.input %v: %v", p, err)
		}
		waitNextKind(t, client, "browser.input.ok", 10*time.Second)
	}
	sendInput(map[string]any{"type": "tap", "x": 220.0 / 1280.0, "y": 120.0 / 720.0})
	sendInput(map[string]any{"type": "type", "text": "alice"})
	sendInput(map[string]any{"type": "tap", "x": 220.0 / 1280.0, "y": 265.0 / 720.0})

	// Submit masked secret directly into browserd #pass.
	if err := client.Send("secret.submit", map[string]any{"form_id": sf.FormID, "value": formSecret}); err != nil {
		t.Fatalf("secret.submit: %v", err)
	}
	waitNextKind(t, client, "secret.accepted", 10*time.Second)

	// Tap #submit (center 220,345) -> JS navigates to /dashboard; wait for navigation to commit.
	sendInput(map[string]any{"type": "tap", "x": 220.0 / 1280.0, "y": 345.0 / 720.0})
	navDeadline := time.Now().Add(8 * time.Second)
	reachedDashboard := false
	for time.Now().Before(navDeadline) {
		if h, err := sup.Handoff(ctx, "check"); err == nil && (strings.HasSuffix(h.URL, "/dashboard") || h.Title == "Dashboard") {
			reachedDashboard = true
			break
		}
		time.Sleep(150 * time.Millisecond)
	}
	if !reachedDashboard {
		if h, hErr := sup.Handoff(ctx, "debug"); hErr == nil {
			t.Logf("DEBUG after submit tap: url=%q title=%q gate=%q", h.URL, h.Title, h.DetectedGate)
		}
		t.Fatalf("did not navigate to /dashboard after submitting login form")
	}

	// Resume task from waiting_takeover checkpoint.
	if err := client.Send("takeover.resume", map[string]any{"task_id": tk.ID}); err != nil {
		t.Fatalf("takeover.resume: %v", err)
	}
	waitNextKind(t, client, "takeover.resumed", 5*time.Second)

	// Wait for task completion and verify collected artifact JSON.
	done := waitForStatusM2(t, st, tk.ID, store.TaskCompleted)
	if done.StepCount != 4 {
		t.Fatalf("expected step_count=4, got %d", done.StepCount)
	}
	artPath := filepath.Join(wsRoot, store.DefaultBotID, "artifacts", "dashboard.json")
	artBytes, err := os.ReadFile(artPath)
	if err != nil {
		t.Fatalf("read dashboard.json artifact: %v", err)
	}
	var art struct {
		Count int              `json:"count"`
		Items []map[string]any `json:"items"`
	}
	if err := json.Unmarshal(artBytes, &art); err != nil || art.Count != 2 {
		t.Fatalf("expected 2 collected items, got %s (err=%v)", string(artBytes), err)
	}

	// Teach-a-Task: record opening /dashboard and clicking #ping, save SKILL.md, navigate away, replay!
	if err := client.Send("browser.record", map[string]any{"action": "start", "skill_name": "ping_dashboard"}); err != nil {
		t.Fatalf("browser.record start: %v", err)
	}
	waitNextKind(t, client, "browser.record.ok", 5*time.Second)
	if _, err := sup.Open(ctx, ts.URL+"/dashboard"); err != nil {
		t.Fatalf("Open dashboard for recording: %v", err)
	}
	if _, err := sup.Interact(ctx, browser.InteractParams{Action: "click", ElementID: "#ping"}); err != nil {
		t.Fatalf("Interact #ping for recording: %v", err)
	}
	if err := client.Send("browser.record", map[string]any{"action": "stop"}); err != nil {
		t.Fatalf("browser.record stop: %v", err)
	}
	recEnv := waitNextKind(t, client, "browser.record.ok", 5*time.Second)
	if !strings.Contains(string(recEnv.Payload), "ping_dashboard") {
		t.Fatalf("expected saved skill name in record.ok, got %s", string(recEnv.Payload))
	}

	sk, err := st.GetSkill(ctx, "ping_dashboard")
	if err != nil || sk.Source != "recorded" || !strings.Contains(sk.MarkdownSpec, "# ping_dashboard") {
		t.Fatalf("unexpected saved skill: %+v err=%v", sk, err)
	}

	// Navigate away to /login, then replay recorded skill.
	if _, err := sup.Open(ctx, ts.URL+"/login"); err != nil {
		t.Fatalf("Open /login before replay: %v", err)
	}
	replayTool, _ := reg.Get("browser.replay_skill")
	replayOut, err := replayTool.Execute(ctx, bot, map[string]any{"skill": "ping_dashboard"})
	if err != nil {
		t.Fatalf("browser.replay_skill: %v", err)
	}
	if replayOut.Data["final_title"] != "PINGED" || !strings.HasSuffix(replayOut.Data["final_url"].(string), "/dashboard") {
		t.Fatalf("unexpected replay result: %+v", replayOut.Data)
	}

	// Final Invariant assertions:
	// 1. Single-slot mutex: max 1 browserd worker.
	if max := sup.MaxConcurrentWorkers(); max != 1 {
		t.Fatalf("expected MaxConcurrentWorkers=1, got %d", max)
	}
	// 2. Host env secret isolation.
	keys, err := sup.EnvKeys(ctx)
	if err != nil {
		t.Fatalf("EnvKeys: %v", err)
	}
	for _, k := range keys {
		if k == "LLM_API_KEY" {
			t.Fatalf("SECRET_ISOLATION violated: LLM_API_KEY present in browserd env")
		}
	}
	// 3. ZERO raw secret leakage in SQLite tables or workspace.
	for _, needle := range []string{formSecret, hostCanary} {
		for _, q := range []string{
			`SELECT COUNT(*) FROM messages WHERE content LIKE ?`,
			`SELECT COUNT(*) FROM task_steps WHERE payload_json LIKE ?`,
			`SELECT COUNT(*) FROM events WHERE payload_json LIKE ?`,
			`SELECT COUNT(*) FROM skills WHERE steps_json LIKE ? OR markdown_spec LIKE ?`,
			`SELECT COUNT(*) FROM approvals WHERE args_json LIKE ? OR IFNULL(review_note,'') LIKE ?`,
		} {
			var cnt int
			var qErr error
			if strings.Count(q, "?") == 2 {
				qErr = st.DB().QueryRowContext(ctx, q, "%"+needle+"%", "%"+needle+"%").Scan(&cnt)
			} else {
				qErr = st.DB().QueryRowContext(ctx, q, "%"+needle+"%").Scan(&cnt)
			}
			if qErr != nil {
				t.Fatalf("leak query failed: %v", qErr)
			}
			if cnt != 0 {
				t.Fatalf("NO_RAW_SECRET_LOGS violated: %q found %d times in %q", needle, cnt, q)
			}
		}
	}
	// 4. Tainted task MUST force ASK on side-effect git.push even with always_allow: *.
	if err := st.UpdateBotPolicyRules(ctx, bot.ID, `[{"tool":"*","action":"always_allow"}]`); err != nil {
		t.Fatal(err)
	}
	botReloaded, _ := st.GetBot(ctx, bot.ID)
	eval := policy.Evaluate(policy.EvaluationInput{
		Task: done,
		Bot:  botReloaded,
		Tool: policy.ToolMeta{Name: "git.push", SideEffect: true},
		Args: map[string]any{"branch": "agent/from-browser"},
	})
	if eval.Decision != policy.DecisionAsk || !eval.TaintEscalated {
		t.Fatalf("expected tainted task to force ASK on git.push, got %+v", eval)
	}
}
