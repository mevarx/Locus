package policy

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
)

const reviewerSystemPrompt = `You are Locus Layer-2 Security Auto-Reviewer.
You have NO tools. Analyze the proposed tool call against the user goal, custom rules, taint state, and diff/payload.
Respond ONLY with strict JSON in the exact format:
{"verdict":"PASS|WARN|BLOCK","note":"<1-2 concise sentences>"}
Guidelines:
- BLOCK pushes to main/master, permanent deletions, credential exfiltration, or destructive commands unrelated to the goal.
- WARN when the task is tainted or performs external side effects (push, PR, email send/trash, network shell, write MCP tools) that a human should inspect.
- PASS only for clearly scoped, low-risk actions matching the user goal.`

// CompleteFunc performs a tool-less LLM text completion for Layer 2 review.
type CompleteFunc func(ctx context.Context, systemPrompt, userPrompt string) (string, error)

// LLMAutoReviewer implements Layer 2 Auto-Review via a tool-less LLM call.
type LLMAutoReviewer struct {
	Complete CompleteFunc
}

func (r *LLMAutoReviewer) Review(ctx context.Context, req ReviewRequest) (ReviewResult, error) {
	if r == nil || r.Complete == nil {
		return DeterministicAutoReviewer{}.Review(ctx, req)
	}
	payload, err := json.Marshal(req)
	if err != nil {
		return ReviewResult{Verdict: "WARN", Note: "Failed to serialize review request; manual approval required."}, nil
	}
	raw, err := r.Complete(ctx, reviewerSystemPrompt, string(payload))
	if err != nil {
		return ReviewResult{Verdict: "WARN", Note: fmt.Sprintf("Auto-reviewer unavailable (%v); manual review required.", truncateNote(err.Error(), 120))}, nil
	}
	res, ok := parseReviewJSON(raw)
	if !ok {
		return ReviewResult{Verdict: "WARN", Note: "Auto-reviewer returned invalid JSON; manual inspection required."}, nil
	}
	return res, nil
}

func parseReviewJSON(raw string) (ReviewResult, bool) {
	s := strings.TrimSpace(raw)
	s = strings.TrimPrefix(s, "```json")
	s = strings.TrimPrefix(s, "```JSON")
	s = strings.TrimPrefix(s, "```")
	s = strings.TrimSuffix(s, "```")
	s = strings.TrimSpace(s)

	var res ReviewResult
	if err := json.Unmarshal([]byte(s), &res); err != nil {
		return ReviewResult{}, false
	}
	res.Verdict = strings.ToUpper(strings.TrimSpace(res.Verdict))
	if res.Verdict != "PASS" && res.Verdict != "WARN" && res.Verdict != "BLOCK" {
		return ReviewResult{}, false
	}
	res.Note = truncateNote(strings.TrimSpace(res.Note), 320)
	if res.Note == "" {
		res.Note = fmt.Sprintf("Auto-reviewer verdict: %s.", res.Verdict)
	}
	return res, true
}

// DeterministicAutoReviewer provides an offline, stateless Layer 2 reviewer
// used in demo mode or when no LLM API key is configured.
type DeterministicAutoReviewer struct{}

func (DeterministicAutoReviewer) Review(_ context.Context, req ReviewRequest) (ReviewResult, error) {
	tool := strings.TrimSpace(req.ProposedToolCall)

	// Hard BLOCK checks.
	if tool == "git.push" && isProtectedBranchPush(req.Args) {
		return ReviewResult{
			Verdict: "BLOCK",
			Note:    "Push targets protected branch (main/master); only agent/* branches are allowed.",
		}, nil
	}
	if cmd, _ := req.Args["command"].(string); strings.Contains(cmd, "rm -rf /") {
		return ReviewResult{
			Verdict: "BLOCK",
			Note:    "Command contains destructive root deletion pattern (rm -rf /).",
		}, nil
	}
	if tool == "gmail.delete" || (strings.HasPrefix(tool, "mcp.") && strings.Contains(tool, "gmail") && strings.Contains(tool, "delete") && !strings.Contains(tool, "draft")) {
		return ReviewResult{
			Verdict: "BLOCK",
			Note:    "Permanent email deletion is forbidden; move messages to Trash instead (gmail.modify / trash).",
		}, nil
	}

	diffSuffix := ""
	if d := strings.TrimSpace(req.DiffOrPayload); d != "" && d != "{}" {
		firstLine := strings.ReplaceAll(truncateNote(d, 160), "\n", " | ")
		diffSuffix = " Diff/payload: " + firstLine
	}

	if req.Tainted {
		return ReviewResult{
			Verdict: "WARN",
			Note:    truncateNote(fmt.Sprintf("Task is tainted by untrusted data; verify %s carefully before approving.%s", tool, diffSuffix), 320),
		}, nil
	}

	switch {
	case tool == "git.push" || tool == "github.create_pr":
		return ReviewResult{
			Verdict: "WARN",
			Note:    truncateNote(fmt.Sprintf("External GitHub write (%s); verify target branch and changes.%s", tool, diffSuffix), 320),
		}, nil
	case tool == "gmail.send" || tool == "gmail.trash":
		return ReviewResult{
			Verdict: "WARN",
			Note:    truncateNote(fmt.Sprintf("External Gmail modification (%s); confirm recipients or message IDs.%s", tool, diffSuffix), 320),
		}, nil
	case tool == "sandbox.exec_net" || (tool == "sandbox.exec" && IsSideEffectTool(ToolMeta{Name: tool}, req.Args)):
		return ReviewResult{
			Verdict: "WARN",
			Note:    truncateNote(fmt.Sprintf("Network-enabled sandbox command (%s); review command before running.", tool), 320),
		}, nil
	case strings.HasPrefix(tool, "mcp."):
		return ReviewResult{
			Verdict: "WARN",
			Note:    truncateNote(fmt.Sprintf("External MCP write tool (%s); inspect arguments before approving.%s", tool, diffSuffix), 320),
		}, nil
	case tool == "delegate.cli":
		return ReviewResult{
			Verdict: "WARN",
			Note:    truncateNote(fmt.Sprintf("Outer-loop CLI delegation (%s); confirm CLI command and workspace scope.", tool), 320),
		}, nil
	default:
		return ReviewResult{
			Verdict: "PASS",
			Note:    truncateNote(fmt.Sprintf("Scoped action %s matches approval gate with no red flags detected.", tool), 320),
		}, nil
	}
}

func truncateNote(s string, maxLen int) string {
	if len(s) <= maxLen {
		return s
	}
	return s[:maxLen-3] + "..."
}
