package desktop

import (
	"context"
	"errors"
	"strings"

	"github.com/mevarx/locus/daemon/internal/policy"
	"github.com/mevarx/locus/daemon/internal/runtime"
	"github.com/mevarx/locus/daemon/internal/store"
)

var errHumanTakeover = errors.New("desktop paused: human takeover active")

// RegisterTools registers Plane 3b desktop GUI tools into runtime.Registry.
// Only called when --enable-desktop is set. All tools set UntrustedSource: true (Invariant 4).
func RegisterTools(reg *runtime.Registry, sup *Supervisor) {
	reg.Register(&screenshotTool{sup: sup})
	reg.Register(&clickTool{sup: sup})
	reg.Register(&typeTool{sup: sup})
	reg.Register(&keyTool{sup: sup})
	reg.Register(&scrollTool{sup: sup})
	reg.Register(&launchTool{sup: sup})
}

func asFloat(v any) float64 {
	switch n := v.(type) {
	case float64:
		return n
	case float32:
		return float64(n)
	case int:
		return float64(n)
	case int64:
		return float64(n)
	default:
		return 0
	}
}

func asInt(v any, def int) int {
	switch n := v.(type) {
	case float64:
		return int(n)
	case int:
		return n
	case int64:
		return int(n)
	default:
		return def
	}
}

// --- desktop.screenshot ---

type screenshotTool struct{ sup *Supervisor }

func (t *screenshotTool) Meta() policy.ToolMeta {
	return policy.ToolMeta{
		Name:            "desktop.screenshot",
		ReadOnly:        true,
		UntrustedSource: true,
		DefaultAction:   policy.DecisionAllow,
	}
}

func (t *screenshotTool) Description() string {
	return "Capture a JPEG screenshot of the desktop display (marks task tainted)."
}

func (t *screenshotTool) InputSchema() any {
	return map[string]any{"type": "object", "properties": map[string]any{}}
}

func (t *screenshotTool) Execute(ctx context.Context, _ *store.Bot, _ map[string]any) (runtime.ToolOutput, error) {
	resp, err := t.sup.Screenshot(ctx)
	if err != nil {
		return runtime.ToolOutput{Untrusted: true}, err
	}
	data := map[string]any{
		"display":        resp.Display,
		"width":          resp.Width,
		"height":         resp.Height,
		"jpeg_base64":    resp.JPEGBase64,
		"human_takeover": t.sup.IsHumanTakeover(),
	}
	if resp.StateID != "" {
		data["state_id"] = resp.StateID
	}
	if resp.DisplayGeometry != nil {
		data["display_geometry"] = resp.DisplayGeometry
	}
	if resp.Cursor != nil {
		data["cursor"] = resp.Cursor
	}
	return runtime.ToolOutput{
		Untrusted: true,
		Data:      data,
	}, nil
}

// --- desktop.click ---

type clickTool struct{ sup *Supervisor }

func (t *clickTool) Meta() policy.ToolMeta {
	return policy.ToolMeta{
		Name:            "desktop.click",
		SideEffect:      true,
		UntrustedSource: true,
		DefaultAction:   policy.DecisionAsk,
	}
}

func (t *clickTool) Description() string {
	return "Move cursor to (x, y) on the desktop display and click."
}

func (t *clickTool) InputSchema() any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"x":        map[string]any{"type": "number", "description": "Normalized 0..1 or pixel X coordinate"},
			"y":        map[string]any{"type": "number", "description": "Normalized 0..1 or pixel Y coordinate"},
			"button":   map[string]any{"type": "integer", "description": "1=left, 2=middle, 3=right"},
			"clicks":   map[string]any{"type": "integer", "description": "Click count (1-3)"},
			"state_id": map[string]any{"type": "string", "description": "Optional state_id from the latest desktop.screenshot to guard against stale actions"},
		},
		"required": []string{"x", "y"},
	}
}

func isDryRun(args map[string]any) bool {
	if args == nil {
		return false
	}
	b, _ := args["dry_run"].(bool)
	return b
}

func (t *clickTool) Execute(ctx context.Context, _ *store.Bot, args map[string]any) (runtime.ToolOutput, error) {
	if t.sup.IsHumanTakeover() {
		return runtime.ToolOutput{Untrusted: true}, errHumanTakeover
	}
	x, y := asFloat(args["x"]), asFloat(args["y"])
	btn, clicks := asInt(args["button"], 1), asInt(args["clicks"], 1)
	stateID, _ := args["state_id"].(string)
	if isDryRun(args) {
		return runtime.ToolOutput{
			Untrusted: true,
			Data:      map[string]any{"dry_run": true, "action": "click", "x": x, "y": y, "button": btn, "clicks": clicks},
		}, nil
	}
	resp, err := t.sup.ClickWithState(ctx, x, y, btn, clicks, stateID)
	if err != nil {
		return desktopErrOutput(resp, err)
	}
	return runtime.ToolOutput{Untrusted: true, Data: map[string]any{"ok": true}}, nil
}

func desktopErrOutput(resp WorkerResponse, err error) (runtime.ToolOutput, error) {
	if resp.ErrorCode != "" {
		return runtime.ToolOutput{
			Untrusted: true,
			Data:      map[string]any{"error_code": resp.ErrorCode},
		}, err
	}
	return runtime.ToolOutput{Untrusted: true}, err
}

// --- desktop.type ---

type typeTool struct{ sup *Supervisor }

func (t *typeTool) Meta() policy.ToolMeta {
	return policy.ToolMeta{
		Name:            "desktop.type",
		SideEffect:      true,
		UntrustedSource: true,
		DefaultAction:   policy.DecisionAsk,
	}
}

func (t *typeTool) Description() string {
	return "Type text into the currently focused desktop window."
}

func (t *typeTool) InputSchema() any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"text":     map[string]any{"type": "string"},
			"state_id": map[string]any{"type": "string", "description": "Optional state_id from the latest desktop.screenshot to guard against stale actions"},
		},
		"required": []string{"text"},
	}
}

func (t *typeTool) Execute(ctx context.Context, _ *store.Bot, args map[string]any) (runtime.ToolOutput, error) {
	if t.sup.IsHumanTakeover() {
		return runtime.ToolOutput{Untrusted: true}, errHumanTakeover
	}
	text, _ := args["text"].(string)
	if text == "" {
		return runtime.ToolOutput{Untrusted: true}, errors.New("desktop.type: missing required 'text'")
	}
	stateID, _ := args["state_id"].(string)
	if isDryRun(args) {
		return runtime.ToolOutput{
			Untrusted: true,
			Data:      map[string]any{"dry_run": true, "action": "type", "length": len(text)},
		}, nil
	}
	if resp, err := t.sup.TypeWithState(ctx, text, stateID); err != nil {
		return desktopErrOutput(resp, err)
	}
	return runtime.ToolOutput{Untrusted: true, Data: map[string]any{"ok": true}}, nil
}

// --- desktop.key ---

type keyTool struct{ sup *Supervisor }

func (t *keyTool) Meta() policy.ToolMeta {
	return policy.ToolMeta{
		Name:            "desktop.key",
		SideEffect:      true,
		UntrustedSource: true,
		DefaultAction:   policy.DecisionAsk,
	}
}

func (t *keyTool) Description() string {
	return "Send a keyboard shortcut or key name (e.g. Return, ctrl+s, Alt+Tab)."
}

func (t *keyTool) InputSchema() any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"combo":    map[string]any{"type": "string"},
			"state_id": map[string]any{"type": "string", "description": "Optional state_id from the latest desktop.screenshot to guard against stale actions"},
		},
		"required": []string{"combo"},
	}
}

func (t *keyTool) Execute(ctx context.Context, _ *store.Bot, args map[string]any) (runtime.ToolOutput, error) {
	if t.sup.IsHumanTakeover() {
		return runtime.ToolOutput{Untrusted: true}, errHumanTakeover
	}
	combo, _ := args["combo"].(string)
	if strings.TrimSpace(combo) == "" {
		return runtime.ToolOutput{Untrusted: true}, errors.New("desktop.key: missing required 'combo'")
	}
	stateID, _ := args["state_id"].(string)
	if isDryRun(args) {
		return runtime.ToolOutput{
			Untrusted: true,
			Data:      map[string]any{"dry_run": true, "action": "key", "combo": strings.TrimSpace(combo)},
		}, nil
	}
	if resp, err := t.sup.KeyWithState(ctx, strings.TrimSpace(combo), stateID); err != nil {
		return desktopErrOutput(resp, err)
	}
	return runtime.ToolOutput{Untrusted: true, Data: map[string]any{"ok": true}}, nil
}

// --- desktop.scroll ---

type scrollTool struct{ sup *Supervisor }

func (t *scrollTool) Meta() policy.ToolMeta {
	return policy.ToolMeta{
		Name:            "desktop.scroll",
		SideEffect:      true,
		UntrustedSource: true,
		DefaultAction:   policy.DecisionAsk,
	}
}

func (t *scrollTool) Description() string {
	return "Scroll horizontally (dx) or vertically (dy) at the current cursor position."
}

func (t *scrollTool) InputSchema() any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"dx":       map[string]any{"type": "number"},
			"dy":       map[string]any{"type": "number"},
			"state_id": map[string]any{"type": "string", "description": "Optional state_id from the latest desktop.screenshot to guard against stale actions"},
		},
	}
}

func (t *scrollTool) Execute(ctx context.Context, _ *store.Bot, args map[string]any) (runtime.ToolOutput, error) {
	if t.sup.IsHumanTakeover() {
		return runtime.ToolOutput{Untrusted: true}, errHumanTakeover
	}
	stateID, _ := args["state_id"].(string)
	if resp, err := t.sup.ScrollWithState(ctx, asFloat(args["dx"]), asFloat(args["dy"]), stateID); err != nil {
		return desktopErrOutput(resp, err)
	}
	return runtime.ToolOutput{Untrusted: true, Data: map[string]any{"ok": true}}, nil
}

// --- desktop.launch ---

type launchTool struct{ sup *Supervisor }

func (t *launchTool) Meta() policy.ToolMeta {
	return policy.ToolMeta{
		Name:            "desktop.launch",
		SideEffect:      true,
		UntrustedSource: true,
		DefaultAction:   policy.DecisionAsk,
	}
}

func (t *launchTool) Description() string {
	return "Launch an allowlisted GUI application on the desktop display."
}

func (t *launchTool) InputSchema() any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"app":  map[string]any{"type": "string"},
			"args": map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
		},
		"required": []string{"app"},
	}
}

func (t *launchTool) Execute(ctx context.Context, _ *store.Bot, args map[string]any) (runtime.ToolOutput, error) {
	if t.sup.IsHumanTakeover() {
		return runtime.ToolOutput{Untrusted: true}, errHumanTakeover
	}
	app, _ := args["app"].(string)
	if strings.TrimSpace(app) == "" {
		return runtime.ToolOutput{Untrusted: true}, errors.New("desktop.launch: missing required 'app'")
	}
	var appArgs []string
	if raw, ok := args["args"].([]any); ok {
		for _, item := range raw {
			if s, ok := item.(string); ok {
				appArgs = append(appArgs, s)
			}
		}
	}
	if isDryRun(args) {
		return runtime.ToolOutput{
			Untrusted: true,
			Data:      map[string]any{"dry_run": true, "action": "launch", "app": strings.TrimSpace(app), "args": appArgs},
		}, nil
	}
	resp, err := t.sup.Launch(ctx, strings.TrimSpace(app), appArgs)
	if err != nil {
		return runtime.ToolOutput{Untrusted: true}, err
	}
	return runtime.ToolOutput{Untrusted: true, Data: map[string]any{"ok": true, "display": resp.Display}}, nil
}
