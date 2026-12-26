package main

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mevarx/locus/daemon/internal/autonomy"
	"github.com/mevarx/locus/daemon/internal/ipc"
	"github.com/mevarx/locus/daemon/internal/policy"
	"github.com/mevarx/locus/daemon/internal/runtime"
	"github.com/mevarx/locus/daemon/internal/sandbox"
	"github.com/mevarx/locus/daemon/internal/store"
)

type m4FakeUntrustedTool struct{}

func (m4FakeUntrustedTool) Meta() policy.ToolMeta {
	return policy.ToolMeta{Name: "web.fetch", UntrustedSource: true, ReadOnly: true, DefaultAction: policy.DecisionAllow}
}
func (m4FakeUntrustedTool) Description() string { return "fetch untrusted external text" }
func (m4FakeUntrustedTool) Execute(_ context.Context, _ *store.Bot, _ map[string]any) (runtime.ToolOutput, error) {
	return runtime.ToolOutput{Untrusted: true, Data: map[string]any{"body": "external data"}}, nil
}

type m4FakePushTool struct{ calls atomic.Int32 }

func (t *m4FakePushTool) Meta() policy.ToolMeta {
	return policy.ToolMeta{Name: "git.push", SideEffect: true, DefaultAction: policy.DecisionAsk}
}
func (t *m4FakePushTool) Description() string { return "push branch" }
func (t *m4FakePushTool) Execute(_ context.Context, _ *store.Bot, _ map[string]any) (runtime.ToolOutput, error) {
	t.calls.Add(1)
	return runtime.ToolOutput{Data: map[string]any{"pushed": true}}, nil
}

type m4ScriptedRoutineExec struct {
	step atomic.Int32
}

func (e *m4ScriptedRoutineExec) Execute(_ context.Context, _ store.Routine, _ *store.Bot, _ bool) (autonomy.RoutineRunResult, error) {
	switch e.step.Add(1) {
	case 1:
		return autonomy.RoutineRunResult{InputCount: 4, State: map[string]any{"items": []string{"a", "b"}}, Summary: "found 2"}, nil
	case 2:
		return autonomy.RoutineRunResult{InputCount: 4, State: map[string]any{"items": []string{"a", "b"}}, Summary: "same"}, nil
	case 3, 4, 5:
		return autonomy.RoutineRunResult{InputCount: 0, State: map[string]any{}}, nil
	default:
		return autonomy.RoutineRunResult{InputCount: 0, State: map[string]any{}}, nil
	}
}

func TestMilestone4Gate(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	tmp := t.TempDir()
	dbPath := filepath.Join(tmp, "locus.db")
	sockPath := filepath.Join(tmp, "locusd.sock")
	wsRoot := filepath.Join(tmp, "workspaces")

	st, err := store.Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	triageBot, err := st.CreateBot(ctx, &store.Bot{
		ID:               "bot-triage",
		Name:             "Triage",
		SystemPrompt:     "triage",
		Model:            "scripted",
		AllowedToolsJSON: `["*"]`,
		PolicyRulesJSON:  `[{"tool":"*","action":"always_allow"}]`,
		WorkspacePath:    filepath.Join(wsRoot, "bot-triage"),
	})
	if err != nil {
		t.Fatal(err)
	}
	coderBot, err := st.CreateBot(ctx, &store.Bot{
		ID:               "bot-coder",
		Name:             "Coder",
		SystemPrompt:     "coder",
		Model:            "scripted",
		AllowedToolsJSON: `["*"]`,
		PolicyRulesJSON:  `[{"tool":"*","action":"always_allow"}]`,
		WorkspacePath:    filepath.Join(wsRoot, "bot-coder"),
	})
	if err != nil {
		t.Fatal(err)
	}
	idleBot, err := st.CreateBot(ctx, &store.Bot{
		ID:               "bot-idle",
		Name:             "Idle Watcher",
		SystemPrompt:     "watcher",
		Model:            "scripted",
		AllowedToolsJSON: `["*"]`,
		PolicyRulesJSON:  `[{"tool":"*","action":"always_allow"}]`,
		WorkspacePath:    filepath.Join(wsRoot, "bot-idle"),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(idleBot.WorkspacePath, "notes.txt"), []byte("healthy"), 0o644); err != nil {
		t.Fatal(err)
	}

	runner, _ := sandbox.NewRunner(ctx, nil)
	reg := runtime.NewRegistry()
	runtime.RegisterBuiltinTools(reg, runner)
	pushTool := &m4FakePushTool{}
	reg.Register(m4FakeUntrustedTool{})
	reg.Register(pushTool)

	var sawInjectedMemories atomic.Int32
	llm := &runtime.ScriptedLLMClient{Fn: func(_ context.Context, req runtime.LLMRequest) (runtime.LLMResponse, error) {
		if len(req.Memories) >= 3 {
			sawInjectedMemories.Add(1)
		}
		switch req.Bot.ID {
		case triageBot.ID:
			switch req.Task.StepCount {
			case 0:
				return runtime.LLMResponse{ToolCall: &runtime.ProposedToolCall{Name: "web.fetch", Args: map[string]any{}}}, nil
			case 1:
				return runtime.LLMResponse{ToolCall: &runtime.ProposedToolCall{Name: "bot.handoff", Args: map[string]any{
					"target_bot_id": coderBot.ID,
					"prompt":        "push agent branch",
				}}}, nil
			default:
				return runtime.LLMResponse{Text: "handed off to coder"}, nil
			}
		case coderBot.ID:
			if req.Task.StepCount == 0 {
				return runtime.LLMResponse{ToolCall: &runtime.ProposedToolCall{Name: "git.push", Args: map[string]any{"branch": "agent/m4"}}}, nil
			}
			return runtime.LLMResponse{Text: "coder done"}, nil
		case idleBot.ID:
			switch req.Task.StepCount {
			case 0:
				return runtime.LLMResponse{ToolCall: &runtime.ProposedToolCall{Name: "workspace.read", Args: map[string]any{"path": "notes.txt"}}}, nil
			case 1:
				// Must be BLOCKED by proactive_idle read_only enforcement even with always_allow: *!
				return runtime.LLMResponse{ToolCall: &runtime.ProposedToolCall{Name: "workspace.write", Args: map[string]any{"path": "forbidden.txt", "content": "nope"}}}, nil
			default:
				return runtime.LLMResponse{Text: `{"input_count":1,"state":{"notes":"healthy"},"summary":"checked notes.txt","findings":["notes healthy"]}`}, nil
			}
		}
		return runtime.LLMResponse{Text: "ok"}, nil
	}}

	eng := runtime.NewEngine(st, llm, reg, policy.DeterministicAutoReviewer{}, runtime.Config{Workers: 2})
	runtime.RegisterMilestone4Tools(reg, st, eng)
	if err := eng.Start(ctx); err != nil {
		t.Fatalf("eng.Start: %v", err)
	}
	defer eng.Stop()

	// Start IPC server with real EngineExecutor autonomy runner.
	engineAuto := autonomy.NewRunner(st, autonomy.NewEngineExecutor(st, eng), autonomy.RunnerConfig{DegradedThreshold: 3})
	srv := ipc.NewServer(sockPath, st, eng, nil)
	srv.SetAutonomy(engineAuto)
	if err := srv.Listen(); err != nil {
		t.Fatalf("srv.Listen: %v", err)
	}
	go func() { _ = srv.Serve(ctx) }()
	defer srv.Close()

	client, err := ipc.Dial(sockPath, 3*time.Second)
	if err != nil {
		t.Fatalf("ipc.Dial: %v", err)
	}
	defer client.Close()

	// 1. 4-category memories CRUD over IPC.
	var deleteID string
	for _, cat := range []string{store.MemoryPreference, store.MemoryFact, store.MemoryPlaybook, store.MemoryCorrection} {
		if err := client.Send("memory.upsert", map[string]any{
			"scope":    "global",
			"category": cat,
			"key":      "m4-" + cat,
			"value":    "val-" + cat,
		}); err != nil {
			t.Fatal(err)
		}
		env := waitNextKind(t, client, "memory.upserted", 3*time.Second)
		if cat == store.MemoryCorrection {
			var p struct {
				Memory store.Memory `json:"memory"`
			}
			_ = json.Unmarshal(env.Payload, &p)
			deleteID = p.Memory.ID
		}
	}
	if err := client.Send("memory.delete", map[string]any{"id": deleteID}); err != nil {
		t.Fatal(err)
	}
	waitNextKind(t, client, "memory.deleted", 3*time.Second)

	if err := client.Send("memory.list", map[string]any{"scope": "global"}); err != nil {
		t.Fatal(err)
	}
	listEnv := waitNextKind(t, client, "memory.list", 3*time.Second)
	var memList struct {
		Memories []store.Memory `json:"memories"`
	}
	_ = json.Unmarshal(listEnv.Payload, &memList)
	if len(memList.Memories) != 3 {
		t.Fatalf("expected 3 memories after delete, got %+v", memList.Memories)
	}

	// 2. Multi-bot handoff bus + taint inheritance.
	parent, err := eng.SubmitChat(ctx, "m4-handoff", triageBot.ID, "triage and delegate")
	if err != nil {
		t.Fatal(err)
	}
	waitForStatusM2(t, st, parent.ID, store.TaskCompleted)

	deadline := time.Now().Add(5 * time.Second)
	var child *store.Task
	for time.Now().Before(deadline) {
		tasks, _ := st.ListTasks(ctx, "m4-handoff")
		for i := range tasks {
			if tasks[i].BotID == coderBot.ID {
				child = &tasks[i]
				break
			}
		}
		if child != nil && child.Status == store.TaskWaitingApproval {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if child == nil || !child.Tainted || child.Status != store.TaskWaitingApproval {
		t.Fatalf("expected tainted waiting_approval child task, got %+v", child)
	}
	if pushTool.calls.Load() != 0 {
		t.Fatalf("expected git.push blocked until approval")
	}
	if sawInjectedMemories.Load() == 0 {
		t.Fatalf("expected memories injected into LLMRequest.Memories")
	}

	// 3. Proactive idle watcher: read_only enforced, briefings emitted, write blocked.
	idleRt, err := st.CreateRoutine(ctx, &store.Routine{
		BotID:        idleBot.ID,
		TriggerType:  "proactive_idle",
		ScheduleExpr: "@hourly",
		Enabled:      true,
	})
	if err != nil {
		t.Fatal(err)
	}
	idleOut, err := engineAuto.RunRoutineNow(ctx, idleRt.ID)
	if err != nil || idleOut.EmittedKind != "briefings" || idleOut.Silent {
		t.Fatalf("expected proactive_idle briefings event, got %+v err=%v", idleOut, err)
	}
	if _, err := os.Stat(filepath.Join(idleBot.WorkspacePath, "forbidden.txt")); !os.IsNotExist(err) {
		t.Fatalf("proactive_idle read_only violated: forbidden.txt was created")
	}

	// 4. PRD Gate: Anti-Silence Routine Ledger + routine.degraded on 3 consecutive zero-input runs.
	cronRt, err := st.CreateRoutine(ctx, &store.Routine{
		BotID:        idleBot.ID,
		TriggerType:  "cron",
		ScheduleExpr: "@every 40ms",
		Enabled:      true,
	})
	if err != nil {
		t.Fatal(err)
	}
	ledgerDB, err := store.Open(ctx, ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer ledgerDB.Close()
	lBot, _ := ledgerDB.EnsureDefaultBot(ctx, t.TempDir())
	lRt, _ := ledgerDB.CreateRoutine(ctx, &store.Routine{
		ID:           cronRt.ID,
		BotID:        lBot.ID,
		TriggerType:  "cron",
		ScheduleExpr: "@every 40ms",
		Enabled:      true,
	})

	schedRunner := autonomy.NewRunner(ledgerDB, &m4ScriptedRoutineExec{}, autonomy.RunnerConfig{
		TickInterval:      25 * time.Millisecond,
		DegradedThreshold: 3,
	})
	if err := schedRunner.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer schedRunner.Stop()

	// Wait until 3rd consecutive zero-input run fires routine.degraded on the live ticker.
	var updateCount, degradedCount int
	waitDeadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(waitDeadline) {
		evs, _ := ledgerDB.ListEventsSince(ctx, 0, 100)
		updateCount, degradedCount = 0, 0
		for _, ev := range evs {
			if ev.Kind == "routine.update" {
				updateCount++
			}
			if ev.Kind == "routine.degraded" {
				degradedCount++
			}
		}
		if degradedCount >= 1 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if updateCount != 1 {
		t.Fatalf("anti-silence violation: expected exactly 1 routine.update (empty diff must stay silent), got %d", updateCount)
	}
	if degradedCount < 1 {
		t.Fatalf("expected routine.degraded after 3 consecutive zero-input runs, got %d", degradedCount)
	}
	finalRt, _ := ledgerDB.GetRoutine(ctx, lRt.ID)
	if finalRt.ConsecutiveZeroInputs < 3 {
		t.Fatalf("expected consecutive_zero_inputs >= 3, got %d", finalRt.ConsecutiveZeroInputs)
	}
}
