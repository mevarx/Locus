package runtime

import (
	"context"
	"errors"
	"strings"

	"github.com/mevarx/locus/daemon/internal/policy"
	"github.com/mevarx/locus/daemon/internal/store"
)

// RegisterMilestone4Tools registers multi-bot handoff (`bot.handoff`) and
// 4-category memory tools (`memory.get`, `memory.set`, `memory.delete`).
func RegisterMilestone4Tools(reg *Registry, st *store.Store, eng *Engine) {
	reg.Register(&botHandoffTool{engine: eng})
	reg.Register(&memoryGetTool{store: st})
	reg.Register(&memorySetTool{store: st})
	reg.Register(&memoryDeleteTool{store: st})
}

// --- bot.handoff ---

type botHandoffTool struct {
	engine *Engine
}

func (t *botHandoffTool) Meta() policy.ToolMeta {
	return policy.ToolMeta{
		Name:          "bot.handoff",
		SideEffect:    false,
		ReadOnly:      false,
		DefaultAction: policy.DecisionAllow,
	}
}

func (t *botHandoffTool) Description() string {
	return "Hand off a subtask to another bot on the multi-bot bus (inherits caller taint state)."
}

func (t *botHandoffTool) Execute(ctx context.Context, bot *store.Bot, args map[string]any) (ToolOutput, error) {
	targetBotID, _ := args["target_bot_id"].(string)
	if strings.TrimSpace(targetBotID) == "" {
		targetBotID, _ = args["bot_id"].(string)
	}
	prompt, _ := args["prompt"].(string)
	if strings.TrimSpace(prompt) == "" {
		prompt, _ = args["message"].(string)
	}
	threadID, _ := args["thread_id"].(string)

	inheritTaint := false
	fromBotID := bot.ID
	if caller, ok := TaskFromContext(ctx); ok {
		inheritTaint = caller.Tainted
		if threadID == "" {
			threadID = caller.ThreadID
		}
		if caller.BotID != "" {
			fromBotID = caller.BotID
		}
	}
	child, err := t.engine.SubmitHandoff(ctx, fromBotID, targetBotID, threadID, prompt, inheritTaint)
	if err != nil {
		return ToolOutput{}, err
	}
	return ToolOutput{
		Untrusted: inheritTaint,
		Data: map[string]any{
			"child_task_id":   child.ID,
			"target_bot_id":   child.BotID,
			"thread_id":       child.ThreadID,
			"inherited_taint": child.Tainted,
		},
	}, nil
}

// --- memory.get ---

type memoryGetTool struct {
	store *store.Store
}

func (t *memoryGetTool) Meta() policy.ToolMeta {
	return policy.ToolMeta{
		Name:          "memory.get",
		ReadOnly:      true,
		DefaultAction: policy.DecisionAllow,
	}
}

func (t *memoryGetTool) Description() string {
	return "Query memories across preference, fact, playbook, and correction categories."
}

func (t *memoryGetTool) Execute(ctx context.Context, bot *store.Bot, args map[string]any) (ToolOutput, error) {
	scope, _ := args["scope"].(string)
	category, _ := args["category"].(string)
	scope = strings.TrimSpace(scope)
	category = strings.TrimSpace(category)

	var mems []store.Memory
	if scope == "" {
		g, err := t.store.ListMemoriesFiltered(ctx, "global", category)
		if err != nil {
			return ToolOutput{}, err
		}
		b, err := t.store.ListMemoriesFiltered(ctx, bot.ID, category)
		if err != nil {
			return ToolOutput{}, err
		}
		mems = append(g, b...)
	} else {
		var err error
		mems, err = t.store.ListMemoriesFiltered(ctx, scope, category)
		if err != nil {
			return ToolOutput{}, err
		}
	}
	return ToolOutput{Data: map[string]any{"memories": mems, "count": len(mems)}}, nil
}

// --- memory.set ---

type memorySetTool struct {
	store *store.Store
}

func (t *memorySetTool) Meta() policy.ToolMeta {
	return policy.ToolMeta{
		Name:          "memory.set",
		ReadOnly:      false,
		DefaultAction: policy.DecisionAllow,
	}
}

func (t *memorySetTool) Description() string {
	return "Upsert a memory entry (category: preference, fact, playbook, or correction)."
}

func (t *memorySetTool) Execute(ctx context.Context, bot *store.Bot, args map[string]any) (ToolOutput, error) {
	category, _ := args["category"].(string)
	key, _ := args["key"].(string)
	value, _ := args["value"].(string)
	scope, _ := args["scope"].(string)
	if strings.TrimSpace(scope) == "" {
		scope = bot.ID
	}
	var srcTaskID string
	if caller, ok := TaskFromContext(ctx); ok {
		srcTaskID = caller.ID
	}
	m, err := t.store.UpsertMemory(ctx, &store.Memory{
		Scope:        strings.TrimSpace(scope),
		Category:     strings.TrimSpace(category),
		Key:          strings.TrimSpace(key),
		Value:        value,
		SourceTaskID: srcTaskID,
	})
	if err != nil {
		return ToolOutput{}, err
	}
	return ToolOutput{Data: map[string]any{"memory": m}}, nil
}

// --- memory.delete ---

type memoryDeleteTool struct {
	store *store.Store
}

func (t *memoryDeleteTool) Meta() policy.ToolMeta {
	return policy.ToolMeta{
		Name:          "memory.delete",
		ReadOnly:      false,
		DefaultAction: policy.DecisionAllow,
	}
}

func (t *memoryDeleteTool) Description() string {
	return "Delete a memory entry by ID."
}

func (t *memoryDeleteTool) Execute(ctx context.Context, _ *store.Bot, args map[string]any) (ToolOutput, error) {
	id, _ := args["id"].(string)
	if strings.TrimSpace(id) == "" {
		return ToolOutput{}, errors.New("memory.delete: missing required 'id'")
	}
	if err := t.store.DeleteMemory(ctx, strings.TrimSpace(id)); err != nil {
		return ToolOutput{}, err
	}
	return ToolOutput{Data: map[string]any{"deleted": true, "id": strings.TrimSpace(id)}}, nil
}
