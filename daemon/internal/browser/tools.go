package browser

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/mevarx/locus/daemon/internal/policy"
	"github.com/mevarx/locus/daemon/internal/runtime"
	"github.com/mevarx/locus/daemon/internal/store"
)

// RegisterTools registers Plane 3 browser tools into runtime.Registry.
// All browser tools set UntrustedSource: true so external DOM text always taints the task (Invariant 4).
func RegisterTools(reg *runtime.Registry, sup *Supervisor, st *store.Store) {
	reg.Register(&openTool{sup: sup})
	reg.Register(&snapshotTool{sup: sup})
	reg.Register(&interactTool{sup: sup})
	reg.Register(&collectTool{sup: sup})
	reg.Register(&handoffTool{sup: sup})
	reg.Register(&replaySkillTool{sup: sup, store: st})
}

// --- browser.snapshot ---

type snapshotTool struct{ sup *Supervisor }

func (t *snapshotTool) Meta() policy.ToolMeta {
	return policy.ToolMeta{
		Name:            "browser.snapshot",
		ReadOnly:        true,
		UntrustedSource: true,
		DefaultAction:   policy.DecisionAllow,
	}
}

func (t *snapshotTool) Description() string {
	return "Return a compact interactive accessibility/DOM snapshot with e0/e1 refs (passwords masked; marks task tainted)."
}

func (t *snapshotTool) Execute(ctx context.Context, _ *store.Bot, _ map[string]any) (runtime.ToolOutput, error) {
	resp, err := t.sup.Snapshot(ctx)
	if err != nil {
		return runtime.ToolOutput{Untrusted: true}, err
	}
	return runtime.ToolOutput{
		Untrusted: true,
		Data: map[string]any{
			"url":       resp.URL,
			"title":     resp.Title,
			"snapshot":  resp.Snapshot,
			"ref_count": resp.RefCount,
		},
	}, nil
}

// --- browser.open ---

type openTool struct{ sup *Supervisor }

func (t *openTool) Meta() policy.ToolMeta {
	return policy.ToolMeta{
		Name:            "browser.open",
		UntrustedSource: true,
		DefaultAction:   policy.DecisionAllow,
	}
}

func (t *openTool) Description() string {
	return "Open a URL in the Camoucat browser worker (marks task tainted)."
}

func (t *openTool) Execute(ctx context.Context, _ *store.Bot, args map[string]any) (runtime.ToolOutput, error) {
	u, _ := args["url"].(string)
	if strings.TrimSpace(u) == "" {
		return runtime.ToolOutput{Untrusted: true}, errors.New("browser.open: missing required 'url'")
	}
	resp, err := t.sup.Open(ctx, strings.TrimSpace(u))
	if err != nil {
		return runtime.ToolOutput{Untrusted: true}, err
	}
	return runtime.ToolOutput{
		Untrusted: true,
		Data: map[string]any{
			"url":           resp.URL,
			"title":         resp.Title,
			"text":          resp.Text,
			"detected_gate": resp.DetectedGate,
		},
	}, nil
}

// --- browser.interact ---

type interactTool struct{ sup *Supervisor }

func (t *interactTool) Meta() policy.ToolMeta {
	return policy.ToolMeta{
		Name:            "browser.interact",
		UntrustedSource: true,
		DefaultAction:   policy.DecisionAllow,
	}
}

func (t *interactTool) Description() string {
	return "Interact with the current page (click, fill, type, scroll, key). Marks task tainted."
}

func (t *interactTool) Execute(ctx context.Context, _ *store.Bot, args map[string]any) (runtime.ToolOutput, error) {
	action, _ := args["action"].(string)
	if strings.TrimSpace(action) == "" {
		return runtime.ToolOutput{Untrusted: true}, errors.New("browser.interact: missing required 'action'")
	}
	elID, _ := args["element_id"].(string)
	val, _ := args["value"].(string)
	p := InteractParams{
		Action:    strings.TrimSpace(action),
		ElementID: strings.TrimSpace(elID),
		Value:     val,
		X:         asFloat(args["x"]),
		Y:         asFloat(args["y"]),
		DX:        asFloat(args["dx"]),
		DY:        asFloat(args["dy"]),
	}
	resp, err := t.sup.Interact(ctx, p)
	if err != nil {
		return runtime.ToolOutput{Untrusted: true}, err
	}
	return runtime.ToolOutput{
		Untrusted: true,
		Data: map[string]any{
			"url":           resp.URL,
			"title":         resp.Title,
			"text":          resp.Text,
			"detected_gate": resp.DetectedGate,
		},
	}, nil
}

// --- browser.collect ---

type collectTool struct{ sup *Supervisor }

func (t *collectTool) Meta() policy.ToolMeta {
	return policy.ToolMeta{
		Name:            "browser.collect",
		UntrustedSource: true,
		DefaultAction:   policy.DecisionAllow,
	}
}

func (t *collectTool) Description() string {
	return "Extract structured DOM data to /workspace/artifacts/*.json instead of LLM context."
}

func resolveArtifactPath(workspacePath, outFile string) (string, error) {
	outFile = strings.TrimSpace(outFile)
	if outFile == "" {
		return "", errors.New("browser.collect: missing required 'out_file'")
	}
	if !strings.HasSuffix(strings.ToLower(outFile), ".json") {
		return "", errors.New("browser.collect: out_file must end with .json")
	}

	absWS, err := filepath.Abs(workspacePath)
	if err != nil {
		return "", err
	}
	artRoot := filepath.Join(absWS, "artifacts")

	var rel string
	switch {
	case strings.HasPrefix(outFile, "/workspace/artifacts/"):
		rel = strings.TrimPrefix(outFile, "/workspace/artifacts/")
	case strings.HasPrefix(outFile, "artifacts/"):
		rel = strings.TrimPrefix(outFile, "artifacts/")
	case !filepath.IsAbs(outFile):
		rel = outFile
	default:
		return "", fmt.Errorf("browser.collect: out_file %q must reside under /workspace/artifacts/*.json", outFile)
	}

	absTarget := filepath.Clean(filepath.Join(artRoot, rel))
	if absTarget == artRoot || !strings.HasPrefix(absTarget, artRoot+string(filepath.Separator)) {
		return "", fmt.Errorf("browser.collect: out_file %q escapes artifacts directory", outFile)
	}
	return absTarget, nil
}

func (t *collectTool) Execute(ctx context.Context, bot *store.Bot, args map[string]any) (runtime.ToolOutput, error) {
	outFile, _ := args["out_file"].(string)
	absOut, err := resolveArtifactPath(bot.WorkspacePath, outFile)
	if err != nil {
		return runtime.ToolOutput{Untrusted: true}, err
	}
	schema, _ := args["schema"].(map[string]any)
	if schema == nil {
		schema = map[string]any{}
	}
	resp, err := t.sup.Collect(ctx, schema, absOut)
	if err != nil {
		return runtime.ToolOutput{Untrusted: true}, err
	}
	return runtime.ToolOutput{
		Untrusted: true,
		Data: map[string]any{
			"url":      resp.URL,
			"out_file": absOut,
			"count":    resp.Count,
		},
	}, nil
}

// --- browser.handoff ---

type handoffTool struct{ sup *Supervisor }

func (t *handoffTool) Meta() policy.ToolMeta {
	return policy.ToolMeta{
		Name:            "browser.handoff",
		UntrustedSource: true,
		DefaultAction:   policy.DecisionAllow,
	}
}

func (t *handoffTool) Description() string {
	return "Pause task in waiting_takeover for live human browser control and optional masked secret.form entry."
}

func (t *handoffTool) Execute(ctx context.Context, _ *store.Bot, args map[string]any) (runtime.ToolOutput, error) {
	reason, _ := args["reason"].(string)
	if strings.TrimSpace(reason) == "" {
		reason = "manual_review"
	}
	resp, err := t.sup.Handoff(ctx, reason)
	if err != nil {
		return runtime.ToolOutput{Untrusted: true}, err
	}

	out := runtime.ToolOutput{
		Untrusted:       true,
		RequestTakeover: true,
		TakeoverReason:  reason,
		TakeoverURL:     resp.URL,
		Data: map[string]any{
			"handoff":       true,
			"reason":        reason,
			"url":           resp.URL,
			"title":         resp.Title,
			"detected_gate": resp.DetectedGate,
		},
	}

	if secretSel, _ := args["secret_selector"].(string); strings.TrimSpace(secretSel) != "" {
		label, _ := args["secret_label"].(string)
		if strings.TrimSpace(label) == "" {
			label = "Password / Secret"
		}
		vaultKey, _ := args["vault_key"].(string)
		taskID, _ := args["task_id"].(string)
		form := t.sup.RegisterSecretForm(taskID, label, strings.TrimSpace(secretSel), strings.TrimSpace(vaultKey), []SecretField{
			{Name: "secret", Label: label, Selector: strings.TrimSpace(secretSel), Masked: true},
		})
		out.SecretFormID = form.FormID
		out.SecretFormLabel = form.Label
		out.SecretFormFields = []map[string]any{
			{"name": "secret", "label": label, "masked": true},
		}
		out.Data["secret_form_id"] = form.FormID
	}
	return out, nil
}

// --- browser.replay_skill ---

type replaySkillTool struct {
	sup   *Supervisor
	store *store.Store
}

func (t *replaySkillTool) Meta() policy.ToolMeta {
	return policy.ToolMeta{
		Name:            "browser.replay_skill",
		UntrustedSource: true,
		DefaultAction:   policy.DecisionAllow,
	}
}

func (t *replaySkillTool) Description() string {
	return "Replay a recorded SKILL.md browser workflow stored in SQLite."
}

func (t *replaySkillTool) Execute(ctx context.Context, _ *store.Bot, args map[string]any) (runtime.ToolOutput, error) {
	skillRef, _ := args["skill"].(string)
	if strings.TrimSpace(skillRef) == "" {
		skillRef, _ = args["skill_id"].(string)
	}
	if strings.TrimSpace(skillRef) == "" {
		skillRef, _ = args["name"].(string)
	}
	if strings.TrimSpace(skillRef) == "" {
		return runtime.ToolOutput{Untrusted: true}, errors.New("browser.replay_skill: missing required 'skill' id or name")
	}
	res, err := t.sup.ReplaySkill(ctx, t.store, strings.TrimSpace(skillRef))
	if err != nil {
		return runtime.ToolOutput{Untrusted: true}, err
	}
	return runtime.ToolOutput{
		Untrusted: true,
		Data: map[string]any{
			"skill_id":       res.SkillID,
			"name":           res.Name,
			"steps_executed": res.StepsExecuted,
			"final_url":      res.FinalURL,
			"final_title":    res.FinalTitle,
		},
	}, nil
}

func asFloat(v any) float64 {
	switch n := v.(type) {
	case float64:
		return n
	case int:
		return float64(n)
	case int64:
		return float64(n)
	default:
		return 0
	}
}
