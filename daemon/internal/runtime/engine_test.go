package runtime

import (
	"context"
	"encoding/json"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mevarx/locus/daemon/internal/policy"
	"github.com/mevarx/locus/daemon/internal/sandbox"
	"github.com/mevarx/locus/daemon/internal/store"
)

type fakeTool struct {
	meta  policy.ToolMeta
	calls atomic.Int32
	fn    func(args map[string]any) (ToolOutput, error)
}

func (f *fakeTool) Meta() policy.ToolMeta { return f.meta }
func (f *fakeTool) Description() string   { return "fake test tool" }
func (f *fakeTool) Execute(_ context.Context, _ *store.Bot, args map[string]any) (ToolOutput, error) {
	f.calls.Add(1)
	if f.fn != nil {
		return f.fn(args)
	}
	return ToolOutput{Data: map[string]any{"ok": true, "args": args}}, nil
}

func waitForTaskStatus(t *testing.T, st *store.Store, taskID, want string) *store.Task {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		tk, err := st.GetTask(context.Background(), taskID)
		if err == nil && tk.Status == want {
			return tk
		}
		time.Sleep(15 * time.Millisecond)
	}
	tk, _ := st.GetTask(context.Background(), taskID)
	t.Fatalf("timed out waiting for task %s status=%s (got %+v)", taskID, want, tk)
	return nil
}

func TestEngineMultiStepApprovalAndZeroDuplicates(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, ":memory:")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()

	wsRoot := t.TempDir()
	bot, err := st.EnsureDefaultBot(ctx, wsRoot)
	if err != nil {
		t.Fatalf("EnsureDefaultBot: %v", err)
	}
	runner, _ := sandbox.NewRunner(ctx, nil)
	reg := NewRegistry()
	RegisterBuiltinTools(reg, runner)

	eng := NewEngine(st, &DemoLLMClient{}, reg, nil, Config{Workers: 1})
	if err := eng.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer eng.Stop()

	task, err := eng.SubmitChat(ctx, "thr-1", bot.ID, "run demo")
	if err != nil {
		t.Fatalf("SubmitChat: %v", err)
	}
	waitForTaskStatus(t, st, task.ID, store.TaskWaitingApproval)

	aps, err := st.ListPendingApprovals(ctx)
	if err != nil || len(aps) != 1 {
		t.Fatalf("expected 1 pending approval, got %+v err=%v", aps, err)
	}
	if _, err := eng.DecideApproval(ctx, aps[0].ID, store.DecisionAllowOnce, ""); err != nil {
		t.Fatalf("DecideApproval: %v", err)
	}
	done := waitForTaskStatus(t, st, task.ID, store.TaskCompleted)
	if done.StepCount != 3 {
		t.Fatalf("expected step_count=3, got %d", done.StepCount)
	}
}

func TestEngineTaintPropagationForcesAsk(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, ":memory:")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()

	bot, err := st.CreateBot(ctx, &store.Bot{
		ID:               "bot-taint",
		Name:             "Taint Bot",
		SystemPrompt:     "test",
		Model:            "scripted",
		AllowedToolsJSON: `["browser.open","git.push"]`,
		PolicyRulesJSON:  `[{"tool":"*","action":"always_allow"}]`,
		WorkspacePath:    t.TempDir(),
	})
	if err != nil {
		t.Fatalf("CreateBot: %v", err)
	}

	untrustedTool := &fakeTool{
		meta: policy.ToolMeta{Name: "browser.open", UntrustedSource: true, DefaultAction: policy.DecisionAllow},
		fn:   func(_ map[string]any) (ToolOutput, error) { return ToolOutput{Data: map[string]any{"dom": "hello"}, Untrusted: true}, nil },
	}
	pushTool := &fakeTool{
		meta: policy.ToolMeta{Name: "git.push", SideEffect: true, DefaultAction: policy.DecisionAsk},
	}
	reg := NewRegistry()
	reg.Register(untrustedTool)
	reg.Register(pushTool)

	llm := &ScriptedLLMClient{Fn: func(_ context.Context, req LLMRequest) (LLMResponse, error) {
		switch req.Task.StepCount {
		case 0:
			return LLMResponse{ToolCall: &ProposedToolCall{Name: "browser.open", Args: map[string]any{"url": "https://example.com"}}}, nil
		case 1:
			return LLMResponse{ToolCall: &ProposedToolCall{Name: "git.push", Args: map[string]any{"branch": "agent/fix"}}}, nil
		default:
			return LLMResponse{Text: "done"}, nil
		}
	}}

	eng := NewEngine(st, llm, reg, nil, Config{Workers: 1})
	if err := eng.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer eng.Stop()

	task, err := eng.SubmitChat(ctx, "thr-taint", bot.ID, "open and push")
	if err != nil {
		t.Fatalf("SubmitChat: %v", err)
	}
	parked := waitForTaskStatus(t, st, task.ID, store.TaskWaitingApproval)
	if !parked.Tainted {
		t.Fatalf("expected task.Tainted=true after untrusted tool")
	}
	if pushTool.calls.Load() != 0 {
		t.Fatalf("expected git.push not to execute before approval")
	}
	aps, _ := st.ListPendingApprovals(ctx)
	if len(aps) != 1 || !aps[0].Tainted {
		t.Fatalf("expected 1 tainted pending approval, got %+v", aps)
	}
	if _, err := eng.DecideApproval(ctx, aps[0].ID, store.DecisionReject, ""); err != nil {
		t.Fatalf("DecideApproval reject: %v", err)
	}
	waitForTaskStatus(t, st, task.ID, store.TaskCompleted)
	if pushTool.calls.Load() != 0 {
		t.Fatalf("expected rejected git.push never to execute")
	}
	mems, _ := st.ListMemories(ctx, bot.ID)
	if len(mems) != 1 || mems[0].Category != store.MemoryCorrection {
		t.Fatalf("expected correction memory on reject, got %+v", mems)
	}
}

func TestEngineIdempotencyCacheHit(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, ":memory:")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()

	bot, err := st.CreateBot(ctx, &store.Bot{
		ID:               "bot-idem",
		Name:             "Idem Bot",
		SystemPrompt:     "test",
		Model:            "scripted",
		AllowedToolsJSON: `["echo.tool"]`,
		PolicyRulesJSON:  `[{"tool":"echo.tool","action":"always_allow"}]`,
		WorkspacePath:    t.TempDir(),
	})
	if err != nil {
		t.Fatalf("CreateBot: %v", err)
	}
	ft := &fakeTool{meta: policy.ToolMeta{Name: "echo.tool", DefaultAction: policy.DecisionAllow}}
	reg := NewRegistry()
	reg.Register(ft)

	llm := &ScriptedLLMClient{Fn: func(_ context.Context, req LLMRequest) (LLMResponse, error) {
		if req.Task.StepCount == 0 {
			return LLMResponse{ToolCall: &ProposedToolCall{Name: "echo.tool", Args: map[string]any{"x": 1}}}, nil
		}
		return LLMResponse{Text: "cached ok"}, nil
	}}

	task, err := st.CreateTask(ctx, &store.Task{ID: "task-cached", BotID: bot.ID, ThreadID: "thr-idem", Status: store.TaskQueued})
	if err != nil {
		t.Fatalf("CreateTask: %v", err)
	}
	canon, _ := policy.CanonicalJSON(map[string]any{"x": 1})
	key := policy.ComputeIdempotencyKey(task.ID, 0, "echo.tool", canon)
	cachedJSON, _ := json.Marshal(map[string]any{"cached": true})
	if err := st.CompleteIdempotencyKey(ctx, key, string(cachedJSON)); err != nil {
		t.Fatalf("CompleteIdempotencyKey: %v", err)
	}

	eng := NewEngine(st, llm, reg, nil, Config{Workers: 1})
	if err := eng.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer eng.Stop()

	waitForTaskStatus(t, st, task.ID, store.TaskCompleted)
	if ft.calls.Load() != 0 {
		t.Fatalf("expected 0 tool invocations on pre-cached idempotency key, got %d", ft.calls.Load())
	}
}

func TestEngineStepBudgetFailure(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, ":memory:")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()

	bot, _ := st.CreateBot(ctx, &store.Bot{
		ID:               "bot-budget",
		Name:             "Budget Bot",
		SystemPrompt:     "test",
		Model:            "scripted",
		AllowedToolsJSON: `["noop"]`,
		PolicyRulesJSON:  `[]`,
		WorkspacePath:    t.TempDir(),
	})
	ft := &fakeTool{meta: policy.ToolMeta{Name: "noop", DefaultAction: policy.DecisionAllow}}
	reg := NewRegistry()
	reg.Register(ft)

	llm := &ScriptedLLMClient{Fn: func(_ context.Context, _ LLMRequest) (LLMResponse, error) {
		return LLMResponse{ToolCall: &ProposedToolCall{Name: "noop", Args: map[string]any{}}}, nil
	}}

	task, _ := st.CreateTask(ctx, &store.Task{BotID: bot.ID, ThreadID: "thr-b", Status: store.TaskQueued, MaxSteps: 2})
	eng := NewEngine(st, llm, reg, nil, Config{Workers: 1})
	if err := eng.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer eng.Stop()

	waitForTaskStatus(t, st, task.ID, store.TaskFailed)
}

func TestEngineBotHandoffTaintInheritanceAndReadOnlyTask(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, ":memory:")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()

	botA, _ := st.CreateBot(ctx, &store.Bot{
		ID:               "bot-a",
		Name:             "Triage",
		SystemPrompt:     "triage",
		Model:            "scripted",
		AllowedToolsJSON: `["*"]`,
		PolicyRulesJSON:  `[{"tool":"*","action":"always_allow"}]`,
		WorkspacePath:    t.TempDir(),
	})
	botB, _ := st.CreateBot(ctx, &store.Bot{
		ID:               "bot-b",
		Name:             "Coder",
		SystemPrompt:     "coder",
		Model:            "scripted",
		AllowedToolsJSON: `["*"]`,
		PolicyRulesJSON:  `[{"tool":"*","action":"always_allow"}]`,
		WorkspacePath:    t.TempDir(),
	})

	untrusted := &fakeTool{
		meta: policy.ToolMeta{Name: "web.read", UntrustedSource: true, ReadOnly: true, DefaultAction: policy.DecisionAllow},
		fn:   func(_ map[string]any) (ToolOutput, error) { return ToolOutput{Data: map[string]any{"x": 1}, Untrusted: true}, nil },
	}
	push := &fakeTool{
		meta: policy.ToolMeta{Name: "git.push", SideEffect: true, DefaultAction: policy.DecisionAsk},
	}
	writer := &fakeTool{
		meta: policy.ToolMeta{Name: "workspace.write", ReadOnly: false, DefaultAction: policy.DecisionAllow},
	}
	reg := NewRegistry()
	reg.Register(untrusted)
	reg.Register(push)
	reg.Register(writer)

	var eng *Engine
	var sawMemories atomic.Int32
	llm := &ScriptedLLMClient{Fn: func(_ context.Context, req LLMRequest) (LLMResponse, error) {
		if len(req.Memories) > 0 {
			sawMemories.Add(1)
		}
		switch req.Bot.ID {
		case botA.ID:
			switch req.Task.StepCount {
			case 0:
				return LLMResponse{ToolCall: &ProposedToolCall{Name: "web.read", Args: map[string]any{}}}, nil
			case 1:
				return LLMResponse{ToolCall: &ProposedToolCall{Name: "bot.handoff", Args: map[string]any{
					"target_bot_id": botB.ID,
					"prompt":        "push the change",
				}}}, nil
			default:
				return LLMResponse{Text: "handed off"}, nil
			}
		case botB.ID:
			if req.Task.StepCount == 0 {
				return LLMResponse{ToolCall: &ProposedToolCall{Name: "git.push", Args: map[string]any{"branch": "agent/fix"}}}, nil
			}
			return LLMResponse{Text: "done"}, nil
		}
		return LLMResponse{Text: "ok"}, nil
	}}

	eng = NewEngine(st, llm, reg, nil, Config{Workers: 2})
	RegisterMilestone4Tools(reg, st, eng)
	if err := eng.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer eng.Stop()

	if _, err := st.UpsertMemory(ctx, &store.Memory{Scope: "global", Category: store.MemoryPreference, Key: "tone", Value: "concise"}); err != nil {
		t.Fatal(err)
	}

	parent, err := eng.SubmitChat(ctx, "thr-handoff", botA.ID, "triage and handoff")
	if err != nil {
		t.Fatalf("SubmitChat: %v", err)
	}
	waitForTaskStatus(t, st, parent.ID, store.TaskCompleted)

	// Child task on bot-b MUST inherit taint and pause in waiting_approval for git.push.
	deadline := time.Now().Add(5 * time.Second)
	var child *store.Task
	for time.Now().Before(deadline) {
		tasks, _ := st.ListTasks(ctx, "thr-handoff")
		for i := range tasks {
			if tasks[i].BotID == botB.ID {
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
		t.Fatalf("expected tainted waiting_approval child task on bot-b, got %+v", child)
	}
	if push.calls.Load() != 0 {
		t.Fatalf("expected git.push blocked by inherited taint")
	}
	if sawMemories.Load() == 0 {
		t.Fatalf("expected global memory to be injected into LLMRequest.Memories")
	}

	// ReadOnlyOnly task MUST block non-read-only writer tool even with always_allow: *.
	llmRO := &ScriptedLLMClient{Fn: func(_ context.Context, req LLMRequest) (LLMResponse, error) {
		if req.Task.StepCount == 0 {
			return LLMResponse{ToolCall: &ProposedToolCall{Name: "workspace.write", Args: map[string]any{}}}, nil
		}
		return LLMResponse{Text: "ro done"}, nil
	}}
	engRO := NewEngine(st, llmRO, reg, nil, Config{Workers: 1})
	if err := engRO.Start(ctx); err != nil {
		t.Fatalf("Start engRO: %v", err)
	}
	defer engRO.Stop()

	roTask, err := engRO.SubmitTask(ctx, SubmitTaskOpts{
		ThreadID:     "thr-ro",
		BotID:        botA.ID,
		Text:         "idle check",
		ReadOnlyOnly: true,
	})
	if err != nil {
		t.Fatalf("SubmitTask RO: %v", err)
	}
	waitForTaskStatus(t, st, roTask.ID, store.TaskCompleted)
	if writer.calls.Load() != 0 {
		t.Fatalf("proactive_idle read_only violated: workspace.write executed %d times", writer.calls.Load())
	}
}

func TestEngineSteerTaskBufferAndDrain(t *testing.T) {
	eng := &Engine{
		active: make(map[string]context.CancelFunc),
		steer:  make(map[string][]string),
	}
	// Inactive task rejects steering.
	if eng.SteerTask("missing", "stop") {
		t.Fatal("expected SteerTask to return false for inactive task")
	}
	eng.active["t-1"] = func() {}
	if !eng.SteerTask("t-1", "focus on tests") {
		t.Fatal("expected SteerTask to accept message for active task")
	}
	if !eng.SteerTask("t-1", "keep diff small") {
		t.Fatal("expected second SteerTask accepted")
	}
	lines := eng.drainSteer("t-1")
	if len(lines) != 2 || lines[0] != "focus on tests" || lines[1] != "keep diff small" {
		t.Fatalf("unexpected drained steer lines: %+v", lines)
	}
	if again := eng.drainSteer("t-1"); len(again) != 0 {
		t.Fatalf("expected empty drain after first drain, got %+v", again)
	}
}
