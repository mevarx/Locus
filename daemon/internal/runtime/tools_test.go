package runtime

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mevarx/locus/daemon/internal/policy"
	"github.com/mevarx/locus/daemon/internal/store"
)

func TestWorkspaceReadLinesEditAndList(t *testing.T) {
	ws := t.TempDir()
	bot := &store.Bot{ID: "bot-test", WorkspacePath: ws}

	if err := os.WriteFile(filepath.Join(ws, "notes.txt"), []byte("line1\nline2\nline3\nline4\n"), 0o640); err != nil {
		t.Fatal(err)
	}

	// 1. Line-range read.
	readTool := &workspaceReadTool{}
	out, err := readTool.Execute(context.Background(), bot, map[string]any{
		"path":       "notes.txt",
		"start_line": 2,
		"end_line":   3,
	})
	if err != nil {
		t.Fatalf("workspace.read lines: %v", err)
	}
	if out.Data["content"] != "line2\nline3" {
		t.Fatalf("got content %q, want %q", out.Data["content"], "line2\nline3")
	}

	// 2. Surgical edit.
	editTool := &workspaceEditTool{}
	editOut, err := editTool.Execute(context.Background(), bot, map[string]any{
		"path":     "notes.txt",
		"old_text": "line2",
		"new_text": "line2-updated",
	})
	if err != nil {
		t.Fatalf("workspace.edit: %v", err)
	}
	if editOut.Data["replacements"] != 1 {
		t.Fatalf("got replacements %v, want 1", editOut.Data["replacements"])
	}
	raw, _ := os.ReadFile(filepath.Join(ws, "notes.txt"))
	if !strings.Contains(string(raw), "line2-updated") {
		t.Fatalf("edit did not persist: %q", string(raw))
	}

	// 3. Directory list (read-only).
	listTool := &workspaceListTool{}
	if !listTool.Meta().ReadOnly {
		t.Fatalf("workspace.list must be ReadOnly")
	}
	listOut, err := listTool.Execute(context.Background(), bot, map[string]any{})
	if err != nil {
		t.Fatalf("workspace.list: %v", err)
	}
	entries, ok := listOut.Data["entries"].([]map[string]any)
	if !ok || len(entries) != 1 || entries[0]["name"] != "notes.txt" {
		t.Fatalf("unexpected list entries: %+v", listOut.Data["entries"])
	}

	// 4. Path traversal blocked.
	if _, err := listTool.Execute(context.Background(), bot, map[string]any{"path": "../"}); err == nil {
		t.Fatalf("expected path escape error")
	}
}

func TestEngineRedactsSecretsInToolOutputAndReply(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "redact.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	bot, err := st.EnsureDefaultBot(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	secretVal := "sk-locus-top-secret-998877"
	if err := os.WriteFile(filepath.Join(bot.WorkspacePath, "leak.txt"), []byte("token="+secretVal), 0o640); err != nil {
		t.Fatal(err)
	}

	reg := NewRegistry()
	reg.Register(&workspaceReadTool{})

	callNum := 0
	llm := &ScriptedLLMClient{
		Fn: func(_ context.Context, _ LLMRequest) (LLMResponse, error) {
			callNum++
			if callNum == 1 {
				return LLMResponse{
					ToolCall: &ProposedToolCall{
						Name: "workspace.read",
						Args: map[string]any{"path": "leak.txt"},
					},
				}, nil
			}
			return LLMResponse{Text: "Found value: " + secretVal}, nil
		},
	}

	eng := NewEngine(st, llm, reg, policy.DeterministicAutoReviewer{}, Config{Workers: 1})
	redactor := policy.NewRedactor(8)
	redactor.Add(secretVal)
	eng.SetRedactor(redactor)
	if err := eng.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer eng.Stop()

	task, err := eng.SubmitChat(ctx, "thread-redact", bot.ID, "read leak.txt")
	if err != nil {
		t.Fatal(err)
	}
	waitTaskDone(t, st, task.ID)

	steps, err := st.ListTaskSteps(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range steps {
		if s.Kind == store.StepToolResult && strings.Contains(s.PayloadJSON, secretVal) {
			t.Fatalf("raw secret leaked into task_steps: %s", s.PayloadJSON)
		}
	}
	msgs, err := st.ListMessages(ctx, "thread-redact", 10)
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range msgs {
		if strings.Contains(m.Content, secretVal) {
			t.Fatalf("raw secret leaked into messages: %s", m.Content)
		}
	}
}

func waitTaskDone(t *testing.T, st *store.Store, taskID string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		tk, err := st.GetTask(context.Background(), taskID)
		if err != nil {
			t.Fatal(err)
		}
		if tk.Status == store.TaskCompleted || tk.Status == store.TaskFailed || tk.Status == store.TaskCancelled {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for task %s", taskID)
}
