package policy

import (
	"testing"

	"github.com/mevarx/locus/daemon/internal/store"
)

func TestCanonicalJSONAndIdempotencyKey(t *testing.T) {
	c1, err := CanonicalJSON(`{ "b": 2, "a": 1 }`)
	if err != nil {
		t.Fatalf("CanonicalJSON c1: %v", err)
	}
	c2, err := CanonicalJSON(map[string]any{"a": 1, "b": 2})
	if err != nil {
		t.Fatalf("CanonicalJSON c2: %v", err)
	}
	if c1 != c2 {
		t.Fatalf("expected identical canonical JSON: %q vs %q", c1, c2)
	}
	k1 := ComputeIdempotencyKey("t1", 0, "sandbox.exec", c1)
	k2 := ComputeIdempotencyKey("t1", 0, "sandbox.exec", c2)
	if k1 != k2 || len(k1) != 64 {
		t.Fatalf("expected identical sha256 hex keys, got %q and %q", k1, k2)
	}
	k3 := ComputeIdempotencyKey("t1", 1, "sandbox.exec", c2)
	if k1 == k3 {
		t.Fatalf("expected different step_index to change idempotency key")
	}
}

func TestEvaluatePrecedenceAndTaintEscalation(t *testing.T) {
	baseBot := &store.Bot{
		ID:               "b1",
		AllowedToolsJSON: `["sandbox.*","git.push","workspace.read"]`,
		PolicyRulesJSON:  `[{"tool":"*","action":"always_allow"},{"tool":"sandbox.exec_net","action":"always_allow"}]`,
	}
	baseTask := &store.Task{
		ID:         "t1",
		StepCount:  0,
		MaxSteps:   5,
		CostUSD:    0.1,
		MaxCostUSD: 1.0,
		Tainted:    false,
	}

	// 1. Idempotency cache hit short-circuits even over budgets/policy.
	cachedBody := `{"stdout":"cached"}`
	res := Evaluate(EvaluationInput{
		Task: &store.Task{StepCount: 99, MaxSteps: 5, CostUSD: 10, MaxCostUSD: 1},
		Bot:  &store.Bot{AllowedToolsJSON: `[]`},
		Tool: ToolMeta{Name: "sandbox.exec"},
		CachedResult: &store.IdempotencyRecord{
			Key:        "k",
			Status:     store.IdempotencyDone,
			ResultJSON: &cachedBody,
		},
	})
	if res.Decision != DecisionCached || res.CachedResultJSON != cachedBody {
		t.Fatalf("expected cached decision, got %+v", res)
	}

	// 2. Budget exhaustion blocks.
	res = Evaluate(EvaluationInput{
		Task: &store.Task{StepCount: 5, MaxSteps: 5, CostUSD: 0.1, MaxCostUSD: 1},
		Bot:  baseBot,
		Tool: ToolMeta{Name: "workspace.read", DefaultAction: DecisionAllow},
	})
	if res.Decision != DecisionBlock {
		t.Fatalf("expected block on step budget exhaustion, got %+v", res)
	}

	// 3. Disallowed tool blocks.
	res = Evaluate(EvaluationInput{
		Task: baseTask,
		Bot:  baseBot,
		Tool: ToolMeta{Name: "gmail.send"},
	})
	if res.Decision != DecisionBlock {
		t.Fatalf("expected block for disallowed tool, got %+v", res)
	}

	// 4. Protected branch push hard-blocks even with always_allow *.
	res = Evaluate(EvaluationInput{
		Task: baseTask,
		Bot:  baseBot,
		Tool: ToolMeta{Name: "git.push", SideEffect: true},
		Args: map[string]any{"branch": "main"},
	})
	if res.Decision != DecisionBlock {
		t.Fatalf("expected hard-block for push to main, got %+v", res)
	}

	// 5. Untainted task allows sandbox.exec_net when always_allow rule matches.
	res = Evaluate(EvaluationInput{
		Task: baseTask,
		Bot:  baseBot,
		Tool: ToolMeta{Name: "sandbox.exec_net", SideEffect: true},
	})
	if res.Decision != DecisionAllow {
		t.Fatalf("expected allow when untainted and always_allow, got %+v", res)
	}

	// 6. TAINT_ESCALATION: tainted task MUST force ASK even with exact + wildcard always_allow rules.
	taintedTask := *baseTask
	taintedTask.Tainted = true
	for _, tc := range []struct {
		meta ToolMeta
		args map[string]any
	}{
		{ToolMeta{Name: "sandbox.exec_net", SideEffect: true}, nil},
		{ToolMeta{Name: "sandbox.exec", DefaultAction: DecisionAllow}, map[string]any{"command": "curl example.com", "allow_network": true}},
		{ToolMeta{Name: "git.push", SideEffect: true}, map[string]any{"branch": "agent/feat"}},
	} {
		res = Evaluate(EvaluationInput{
			Task: &taintedTask,
			Bot:  baseBot,
			Tool: tc.meta,
			Args: tc.args,
		})
		if res.Decision != DecisionAsk || !res.TaintEscalated || !res.NeedsAutoReview {
			t.Fatalf("expected forced ASK taint escalation for %s, got %+v", tc.meta.Name, res)
		}
	}

	// 7. Exact-step human approval grant allows tainted side-effect execution.
	res = Evaluate(EvaluationInput{
		Task:             &taintedTask,
		Bot:              baseBot,
		Tool:             ToolMeta{Name: "sandbox.exec_net", SideEffect: true},
		HasApprovedGrant: true,
	})
	if res.Decision != DecisionAllow {
		t.Fatalf("expected allow with HasApprovedGrant, got %+v", res)
	}

	// 8. Non-side-effect sandbox.exec without allow_network stays allowed even when tainted.
	res = Evaluate(EvaluationInput{
		Task: &taintedTask,
		Bot:  baseBot,
		Tool: ToolMeta{Name: "sandbox.exec", DefaultAction: DecisionAllow},
		Args: map[string]any{"command": "echo hi"},
	})
	if res.Decision != DecisionAllow {
		t.Fatalf("expected local non-network sandbox.exec to stay allowed, got %+v", res)
	}
}

func TestEvaluateProactiveIdleReadOnlyRestriction(t *testing.T) {
	bot := &store.Bot{
		ID:               "bot-proactive",
		AllowedToolsJSON: `["*"]`,
		PolicyRulesJSON:  `[{"tool":"*","action":"always_allow"}]`,
	}
	task := &store.Task{ID: "t-idle", StepCount: 0, MaxSteps: 10, CostUSD: 0, MaxCostUSD: 1}

	// read_only tool is allowed.
	res := Evaluate(EvaluationInput{
		Task:         task,
		Bot:          bot,
		Tool:         ToolMeta{Name: "workspace.read", ReadOnly: true, DefaultAction: DecisionAllow},
		ReadOnlyOnly: true,
	})
	if res.Decision != DecisionAllow {
		t.Fatalf("expected read_only tool allowed in proactive_idle, got %+v", res)
	}

	// Non-read-only tools MUST be blocked even with always_allow: * and HasApprovedGrant: true.
	for _, meta := range []ToolMeta{
		{Name: "sandbox.exec", ReadOnly: false, DefaultAction: DecisionAllow},
		{Name: "workspace.write", ReadOnly: false, DefaultAction: DecisionAllow},
		{Name: "git.push", ReadOnly: false, SideEffect: true},
	} {
		res = Evaluate(EvaluationInput{
			Task:             task,
			Bot:              bot,
			Tool:             meta,
			ReadOnlyOnly:     true,
			HasApprovedGrant: true,
		})
		if res.Decision != DecisionBlock {
			t.Fatalf("expected %s blocked in proactive_idle read_only mode, got %+v", meta.Name, res)
		}
	}
}

func TestApprovalModesRestrictedSafeTurboAndTurbo(t *testing.T) {
	bot := &store.Bot{
		ID:               "b-modes",
		AllowedToolsJSON: `["*"]`,
		PolicyRulesJSON:  `[{"tool":"git.push","action":"ask"}]`,
	}
	untainted := &store.Task{ID: "t-clean", MaxSteps: 10, MaxCostUSD: 1, Tainted: false}
	tainted := &store.Task{ID: "t-taint", MaxSteps: 10, MaxCostUSD: 1, Tainted: true}
	sideEffect := ToolMeta{Name: "sandbox.exec", SideEffect: true}

	// Restricted: asks on untainted and tainted side-effect tools.
	if res := Evaluate(EvaluationInput{Task: untainted, Bot: bot, Tool: sideEffect, ApprovalMode: ApprovalModeRestricted}); res.Decision != DecisionAsk {
		t.Fatalf("restricted untainted expected ASK, got %+v", res)
	}
	if res := Evaluate(EvaluationInput{Task: tainted, Bot: bot, Tool: sideEffect, ApprovalMode: ApprovalModeRestricted}); res.Decision != DecisionAsk || !res.TaintEscalated {
		t.Fatalf("restricted tainted expected taint-escalated ASK, got %+v", res)
	}

	// Safe Turbo: auto-allows untainted side effects, still asks when tainted or on explicit ask rule.
	if res := Evaluate(EvaluationInput{Task: untainted, Bot: bot, Tool: sideEffect, ApprovalMode: ApprovalModeSafeTurbo}); res.Decision != DecisionAllow {
		t.Fatalf("safe_turbo untainted expected ALLOW, got %+v", res)
	}
	if res := Evaluate(EvaluationInput{Task: tainted, Bot: bot, Tool: sideEffect, ApprovalMode: ApprovalModeSafeTurbo}); res.Decision != DecisionAsk || !res.TaintEscalated {
		t.Fatalf("safe_turbo tainted expected taint-escalated ASK, got %+v", res)
	}
	if res := Evaluate(EvaluationInput{Task: untainted, Bot: bot, Tool: ToolMeta{Name: "git.push", SideEffect: true}, Args: map[string]any{"branch": "agent/x"}, ApprovalMode: ApprovalModeSafeTurbo}); res.Decision != DecisionAsk {
		t.Fatalf("safe_turbo explicit ask rule expected ASK, got %+v", res)
	}

	// Turbo: auto-allows untainted and tainted side effects, still hard-blocks main/master push.
	if res := Evaluate(EvaluationInput{Task: tainted, Bot: bot, Tool: sideEffect, ApprovalMode: ApprovalModeTurbo}); res.Decision != DecisionAllow {
		t.Fatalf("turbo tainted expected ALLOW, got %+v", res)
	}
	if res := Evaluate(EvaluationInput{Task: untainted, Bot: bot, Tool: ToolMeta{Name: "git.push", SideEffect: true}, Args: map[string]any{"branch": "agent/x"}, ApprovalMode: ApprovalModeTurbo}); res.Decision != DecisionAllow {
		t.Fatalf("turbo non-protected git.push expected ALLOW, got %+v", res)
	}
	if res := Evaluate(EvaluationInput{Task: untainted, Bot: bot, Tool: ToolMeta{Name: "git.push", SideEffect: true}, Args: map[string]any{"branch": "main"}, ApprovalMode: ApprovalModeTurbo}); res.Decision != DecisionBlock {
		t.Fatalf("turbo push to main MUST stay BLOCK, got %+v", res)
	}
}
