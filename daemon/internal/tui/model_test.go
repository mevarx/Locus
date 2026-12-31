package tui

import (
	"encoding/json"
	"strings"
	"testing"

	pulse "github.com/mevarx/Pulse"
	"github.com/mevarx/Pulse/term"
	"github.com/mevarx/locus/daemon/internal/ipc"
)

func testCtx() pulse.FrameContext {
	return pulse.FrameContext{
		Theme:  locusTheme(),
		Width:  100,
		Height: 30,
	}
}

func TestTUIModelCatchupApprovalAndDisconnect(t *testing.T) {
	m := NewModel("/tmp/fake.sock", "thr-1", "bot-default")
	ctx := testCtx()

	catchupPayload, _ := json.Marshal(map[string]any{
		"last_seen_seq": 12,
		"events": []map[string]any{
			{"seq": 12, "kind": "task.state", "payload": map[string]any{"status": "waiting_approval", "tainted": true}},
		},
		"pending_approvals": []map[string]any{
			{"id": "appr-1", "task_id": "task-1", "step_index": 1, "tool_name": "sandbox.exec", "args_json": `{"allow_network":true}`, "tainted": true},
		},
		"messages": []map[string]any{
			{"id": "m1", "thread_id": "thr-1", "role": "user", "content": "hello"},
		},
	})
	updated, _ := m.Update(EnvelopeMsg{Env: ipc.Envelope{Seq: 12, Kind: "sync.catchup", Payload: catchupPayload}}, ctx)
	m = updated.(Model)
	if m.LastSeenSeq != 12 || len(m.Approvals) != 1 || !m.Approvals[0].Tainted {
		t.Fatalf("unexpected state after catchup: %+v", m)
	}
	view := m.PlainView()
	if !strings.Contains(view, "[TAINTED]") || !strings.Contains(view, "Approvals (1)") {
		t.Fatalf("expected tainted activity and approval count in view, got:\n%s", view)
	}

	// Switch to Approvals tab via Tab.
	updated, _ = m.Update(pulse.KeyMsg{KeyEvent: term.KeyEvent{Key: term.KeyTab}}, ctx)
	m = updated.(Model)
	if m.ActiveTab != TabApprovals {
		t.Fatalf("expected TabApprovals after Tab")
	}
	if !strings.Contains(m.PlainView(), "appr-1") {
		t.Fatalf("expected appr-1 in approvals view")
	}

	// Disconnect clears connection status while retaining pending approval state.
	updated, _ = m.Update(DisconnectedMsg{}, ctx)
	m = updated.(Model)
	if m.Connected || len(m.Approvals) != 1 {
		t.Fatalf("expected disconnected while retaining last known approvals")
	}
	if !strings.Contains(m.PlainView(), "DISCONNECTED") {
		t.Fatalf("expected DISCONNECTED in view")
	}

	// approval.decided removes approval from queue.
	decidedPayload, _ := json.Marshal(map[string]any{"approval_id": "appr-1"})
	updated, _ = m.Update(EnvelopeMsg{Env: ipc.Envelope{Seq: 13, Kind: "approval.decided", Payload: decidedPayload}}, ctx)
	m = updated.(Model)
	if len(m.Approvals) != 0 {
		t.Fatalf("expected 0 approvals after approval.decided, got %+v", m.Approvals)
	}

	// Switch back to chat tab and type input.
	updated, _ = m.Update(pulse.KeyMsg{KeyEvent: term.KeyEvent{Key: term.KeyTab}}, ctx)
	m = updated.(Model)
	for _, r := range "hi" {
		updated, _ = m.Update(pulse.KeyMsg{KeyEvent: term.KeyEvent{Key: term.KeyRune, Rune: r}}, ctx)
		m = updated.(Model)
	}
	if m.Input != "hi" {
		t.Fatalf("expected input 'hi', got %q", m.Input)
	}
}
