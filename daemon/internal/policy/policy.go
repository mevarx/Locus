package policy

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/mevarx/locus/daemon/internal/store"
)

type Decision string

const (
	DecisionAllow  Decision = "allow"
	DecisionAsk    Decision = "ask"
	DecisionBlock  Decision = "block"
	DecisionCached Decision = "cached"
)

const (
	// ApprovalModeRestricted forces manual approval (ASK) on side-effect and tainted actions (default).
	ApprovalModeRestricted = "restricted"
	// ApprovalModeSafeTurbo auto-approves untainted side-effect tools while keeping taint escalation (ASK) and hard blocks.
	ApprovalModeSafeTurbo = "safe_turbo"
	// ApprovalModeTurbo auto-approves both untainted and tainted side-effect tools while keeping explicit block rules and hard blocks.
	ApprovalModeTurbo = "turbo"
)

// NormalizeApprovalMode returns a valid approval mode string, defaulting to ApprovalModeRestricted.
func NormalizeApprovalMode(mode string) (string, bool) {
	switch strings.ToLower(strings.TrimSpace(mode)) {
	case "", ApprovalModeRestricted:
		return ApprovalModeRestricted, true
	case ApprovalModeSafeTurbo, "safe-turbo", "safe turbo":
		return ApprovalModeSafeTurbo, true
	case ApprovalModeTurbo:
		return ApprovalModeTurbo, true
	default:
		return ApprovalModeRestricted, false
	}
}

type ToolMeta struct {
	Name            string
	SideEffect      bool
	UntrustedSource bool
	ReadOnly        bool
	DefaultAction   Decision
}

type PolicyRule struct {
	Tool       string `json:"tool"`
	Action     string `json:"action"` // allow_once, always_allow, ask, block
	ArgPattern string `json:"arg_pattern,omitempty"`
}

type ReviewRequest struct {
	UserGoal         string         `json:"user_goal"`
	CustomRules      string         `json:"custom_rules"`
	ProposedToolCall string         `json:"proposed_tool_call"`
	Args             map[string]any `json:"args"`
	DiffOrPayload    string         `json:"diff_or_payload,omitempty"`
	Tainted          bool           `json:"tainted"`
}

type ReviewResult struct {
	Verdict string `json:"verdict"` // PASS | WARN | BLOCK
	Note    string `json:"note"`
}

// AutoReviewer defines Layer 2 (tool-less LLM review).
type AutoReviewer interface {
	Review(ctx context.Context, req ReviewRequest) (ReviewResult, error)
}

type EvaluationInput struct {
	Task             *store.Task
	Bot              *store.Bot
	Tool             ToolMeta
	Args             map[string]any
	CanonicalArgs    string
	CachedResult     *store.IdempotencyRecord
	HasApprovedGrant bool
	ReadOnlyOnly     bool
	ApprovalMode     string // restricted (default) | safe_turbo | turbo
}

type EvaluationResult struct {
	Decision         Decision
	Reason           string
	TaintEscalated   bool
	NeedsAutoReview  bool
	CachedResultJSON string
}

// IsSideEffectTool determines whether invoking meta with args causes an external side effect.
func IsSideEffectTool(meta ToolMeta, args map[string]any) bool {
	if meta.SideEffect {
		return true
	}
	switch meta.Name {
	case "git.push", "github.create_pr", "gmail.send", "gmail.trash", "sandbox.exec_net":
		return true
	case "sandbox.exec":
		if args != nil {
			if netEnabled, ok := args["allow_network"].(bool); ok && netEnabled {
				return true
			}
		}
	}
	return false
}

// Evaluate executes the Layer 1 deterministic governance pipeline strictly in order.
func Evaluate(in EvaluationInput) EvaluationResult {
	// 1. Idempotency cache hit (Invariant 5).
	if in.CachedResult != nil && in.CachedResult.Status == store.IdempotencyDone {
		cached := "{}"
		if in.CachedResult.ResultJSON != nil {
			cached = *in.CachedResult.ResultJSON
		}
		return EvaluationResult{
			Decision:         DecisionCached,
			Reason:           "idempotency cache hit",
			CachedResultJSON: cached,
		}
	}

	// 2. Budgets.
	if in.Task != nil {
		if in.Task.StepCount >= in.Task.MaxSteps {
			return EvaluationResult{
				Decision: DecisionBlock,
				Reason:   fmt.Sprintf("step budget exceeded (%d/%d)", in.Task.StepCount, in.Task.MaxSteps),
			}
		}
		if in.Task.CostUSD >= in.Task.MaxCostUSD {
			return EvaluationResult{
				Decision: DecisionBlock,
				Reason:   fmt.Sprintf("cost budget exceeded ($%.4f/$%.4f)", in.Task.CostUSD, in.Task.MaxCostUSD),
			}
		}
	}

	// 3. Allowed tools list on bot.
	if in.Bot == nil || !isToolAllowed(in.Bot.AllowedToolsJSON, in.Tool.Name) {
		return EvaluationResult{
			Decision: DecisionBlock,
			Reason:   fmt.Sprintf("tool %q is not in bot allowed_tools_json", in.Tool.Name),
		}
	}

	// 4. Explicit block rules and hard-blocks (main/master push prohibition).
	rules := parseRules(in.Bot.PolicyRulesJSON)
	for _, r := range rules {
		if matchRule(r, in.Tool.Name, in.CanonicalArgs) && r.Action == "block" {
			return EvaluationResult{
				Decision: DecisionBlock,
				Reason:   fmt.Sprintf("blocked by policy rule for %q", r.Tool),
			}
		}
	}
	if in.Tool.Name == "git.push" && isProtectedBranchPush(in.Args) {
		return EvaluationResult{
			Decision: DecisionBlock,
			Reason:   "hard-block: git.push to main/master is forbidden; use agent/*",
		}
	}

	// 4b. Hard proactive_idle restriction: ONLY read_only tools are permitted (cannot be overridden).
	if in.ReadOnlyOnly && !in.Tool.ReadOnly {
		return EvaluationResult{
			Decision: DecisionBlock,
			Reason:   fmt.Sprintf("proactive_idle mode restricts execution to read_only tools; %q is not read_only", in.Tool.Name),
		}
	}

	// 5. Exact-step human approval grant.
	if in.HasApprovedGrant {
		return EvaluationResult{
			Decision: DecisionAllow,
			Reason:   "approved by human gate for this exact step",
		}
	}

	sideEffect := IsSideEffectTool(in.Tool, in.Args)
	mode, ok := NormalizeApprovalMode(in.ApprovalMode)
	if !ok {
		mode = ApprovalModeRestricted
	}

	// 6. TAINT_ESCALATION (Invariant 4): overrides always_allow / allow_once rules unconditionally
	// in restricted and safe_turbo modes. Only explicit turbo mode bypasses taint escalation.
	if in.Task != nil && in.Task.Tainted && sideEffect && mode != ApprovalModeTurbo {
		return EvaluationResult{
			Decision:        DecisionAsk,
			Reason:          "tainted task attempting side-effect tool (forced ASK)",
			TaintEscalated:  true,
			NeedsAutoReview: true,
		}
	}

	// 7. Policy rules (last matching rule wins for non-block actions; ask takes precedence if matched).
	var matchedAllow *PolicyRule
	for i := range rules {
		r := &rules[i]
		if !matchRule(*r, in.Tool.Name, in.CanonicalArgs) {
			continue
		}
		switch r.Action {
		case "ask":
			if mode == ApprovalModeTurbo {
				continue
			}
			return EvaluationResult{
				Decision:        DecisionAsk,
				Reason:          fmt.Sprintf("policy rule requires approval for %q", r.Tool),
				NeedsAutoReview: true,
			}
		case "always_allow", "allow_once":
			matchedAllow = r
		}
	}
	if matchedAllow != nil {
		return EvaluationResult{
			Decision: DecisionAllow,
			Reason:   fmt.Sprintf("allowed by policy rule %q (%s)", matchedAllow.Tool, matchedAllow.Action),
		}
	}

	// 8. Default action (fail closed to ASK in restricted mode; auto-allow in safe_turbo/turbo).
	if mode == ApprovalModeTurbo {
		return EvaluationResult{
			Decision: DecisionAllow,
			Reason:   fmt.Sprintf("auto-approved by turbo mode for %q", in.Tool.Name),
		}
	}
	if mode == ApprovalModeSafeTurbo {
		if risk, risky := ClassifyDesktopRisk(in.Tool.Name, in.Args); risky {
			return EvaluationResult{
				Decision:        DecisionAsk,
				Reason:          fmt.Sprintf("safe_turbo desktop risk gate (%s) requires approval", risk),
				NeedsAutoReview: true,
			}
		}
		return EvaluationResult{
			Decision: DecisionAllow,
			Reason:   fmt.Sprintf("auto-approved by safe_turbo mode for %q", in.Tool.Name),
		}
	}
	if sideEffect {
		return EvaluationResult{
			Decision:        DecisionAsk,
			Reason:          fmt.Sprintf("side-effect tool %q requires approval", in.Tool.Name),
			NeedsAutoReview: true,
		}
	}
	if in.Tool.DefaultAction == DecisionAllow || in.Tool.DefaultAction == DecisionBlock || in.Tool.DefaultAction == DecisionAsk {
		return EvaluationResult{
			Decision:        in.Tool.DefaultAction,
			Reason:          fmt.Sprintf("default tool policy (%s)", in.Tool.DefaultAction),
			NeedsAutoReview: in.Tool.DefaultAction == DecisionAsk,
		}
	}
	return EvaluationResult{
		Decision:        DecisionAsk,
		Reason:          "fail-closed default requires approval",
		NeedsAutoReview: true,
	}
}

func isToolAllowed(allowedJSON, toolName string) bool {
	var allowed []string
	if err := json.Unmarshal([]byte(allowedJSON), &allowed); err != nil {
		return false
	}
	for _, pattern := range allowed {
		if matchPattern(pattern, toolName) {
			return true
		}
	}
	return false
}

func parseRules(rulesJSON string) []PolicyRule {
	if strings.TrimSpace(rulesJSON) == "" {
		return nil
	}
	var rules []PolicyRule
	if err := json.Unmarshal([]byte(rulesJSON), &rules); err != nil {
		return nil
	}
	return rules
}

func matchRule(rule PolicyRule, toolName, canonicalArgs string) bool {
	if !matchPattern(rule.Tool, toolName) {
		return false
	}
	if rule.ArgPattern != "" && !strings.Contains(canonicalArgs, rule.ArgPattern) {
		return false
	}
	return true
}

func matchPattern(pattern, toolName string) bool {
	if pattern == "*" || pattern == toolName {
		return true
	}
	if strings.HasSuffix(pattern, ".*") {
		prefix := strings.TrimSuffix(pattern, "*")
		return strings.HasPrefix(toolName, prefix)
	}
	return false
}

func isProtectedBranchPush(args map[string]any) bool {
	if args == nil {
		return false
	}
	for _, k := range []string{"branch", "ref", "target"} {
		v, ok := args[k].(string)
		if !ok {
			continue
		}
		branch := strings.TrimSpace(strings.ToLower(v))
		branch = strings.TrimPrefix(branch, "refs/heads/")
		if branch == "main" || branch == "master" {
			return true
		}
	}
	return false
}
