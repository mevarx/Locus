package main

import (
	"context"
	"encoding/json"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	pulse "github.com/mevarx/Pulse"
	"github.com/mevarx/Pulse/term"
	"github.com/mevarx/locus/daemon/internal/store"
	"github.com/mevarx/locus/daemon/internal/tui"
)

func execCmdWithTimeout(t *testing.T, cmd pulse.Cmd, timeout time.Duration) pulse.Msg {
	t.Helper()
	if cmd == nil {
		t.Fatalf("execCmdWithTimeout called with nil pulse.Cmd")
	}
	ch := make(chan pulse.Msg, 1)
	go func() {
		ch <- cmd()
	}()
	select {
	case msg := <-ch:
		return msg
	case <-time.After(timeout):
		t.Fatalf("timed out waiting for TUI cmd after %s", timeout)
		return nil
	}
}

func pumpTUIUntil(t *testing.T, m *tui.Model, nextCmd pulse.Cmd, timeout time.Duration, pred func(tui.Model) bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	cmd := nextCmd
	ctx := pulse.FrameContext{Width: 100, Height: 30}
	for !pred(*m) {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for TUI condition; state:\n%s", m.PlainView())
		}
		if cmd == nil {
			time.Sleep(15 * time.Millisecond)
			continue
		}
		rem := time.Until(deadline)
		msg := execCmdWithTimeout(t, cmd, rem)
		updated, newCmd := m.Update(msg, ctx)
		*m = updated.(tui.Model)
		cmd = newCmd
	}
	// If we still have a live read loop command queued, keep it only via caller reconnect.
}

func startDaemon(t *testing.T, binPath, dbPath, sockPath, wsRoot, canary string) *exec.Cmd {
	t.Helper()
	cmd := exec.Command(binPath, "serve",
		"--db", dbPath,
		"--socket", sockPath,
		"--workspace-root", wsRoot,
		"--llm", "demo",
	)
	cmd.Env = append(os.Environ(), "LLM_API_KEY="+canary)
	if err := cmd.Start(); err != nil {
		t.Fatalf("start locusd: %v", err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		conn, err := net.DialTimeout("unix", sockPath, 200*time.Millisecond)
		if err == nil {
			_ = conn.Close()
			return cmd
		}
		time.Sleep(25 * time.Millisecond)
	}
	_ = cmd.Process.Kill()
	t.Fatalf("locusd did not accept connections on %s in time", sockPath)
	return nil
}

func TestMilestone1Gate(t *testing.T) {
	const canary = "canary-top-secret-999"
	tmp := t.TempDir()
	binPath := filepath.Join(tmp, "locus")
	dbPath := filepath.Join(tmp, "locus.db")
	sockPath := filepath.Join(tmp, "locusd.sock")
	wsRoot := filepath.Join(tmp, "workspaces")

	// 1. Build real static locus binary.
	build := exec.Command("go", "build", "-o", binPath, ".")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("go build locus failed: %v\n%s", err, string(out))
	}

	// 2. Validate all JSON Schema files under ../../protocol/schemas/*.schema.json.
	schemaPaths, err := filepath.Glob(filepath.Join("..", "..", "..", "protocol", "schemas", "*.schema.json"))
	if err != nil || len(schemaPaths) < 6 {
		t.Fatalf("expected >=6 schema files, got %v err=%v", schemaPaths, err)
	}
	for _, sp := range schemaPaths {
		raw, err := os.ReadFile(sp)
		if err != nil {
			t.Fatalf("read schema %s: %v", sp, err)
		}
		var doc map[string]any
		if err := json.Unmarshal(raw, &doc); err != nil {
			t.Fatalf("invalid json schema %s: %v", sp, err)
		}
		for _, reqKey := range []string{"$schema", "$id", "title", "type"} {
			if _, ok := doc[reqKey]; !ok {
				t.Fatalf("schema %s missing required key %q", sp, reqKey)
			}
		}
	}

	// 3. Run `locus doctor`.
	docOut, err := exec.Command(binPath, "doctor",
		"--db", filepath.Join(tmp, "doctor.db"),
		"--socket", filepath.Join(tmp, "doctor.sock"),
	).CombinedOutput()
	if err != nil {
		t.Fatalf("locus doctor failed: %v\n%s", err, string(docOut))
	}
	docStr := string(docOut)
	if !strings.Contains(docStr, "[OK] bwrap") || !strings.Contains(docStr, "[OK] secret_isolation") {
		t.Fatalf("unexpected doctor output:\n%s", docStr)
	}

	// 4. Launch real `locus serve` OS process with canary secret.
	daemon1 := startDaemon(t, binPath, dbPath, sockPath, wsRoot, canary)

	// 5. Connect tui.Model, send sync.request, type message + Enter.
	fctx := pulse.FrameContext{Width: 100, Height: 30}
	m := tui.NewModel(sockPath, "gate-thread", store.DefaultBotID)
	connMsg := execCmdWithTimeout(t, m.ConnectCmd(), 3*time.Second)
	updated, readCmd := m.Update(connMsg, fctx)
	m = updated.(tui.Model)
	if !m.Connected {
		t.Fatalf("expected TUI connected, view:\n%s", m.PlainView())
	}

	for _, r := range "run gate" {
		updated, _ = m.Update(pulse.KeyMsg{KeyEvent: term.KeyEvent{Key: term.KeyRune, Rune: r}}, fctx)
		m = updated.(tui.Model)
	}
	updated, sendCmd := m.Update(pulse.KeyMsg{KeyEvent: term.KeyEvent{Key: term.KeyEnter}}, fctx)
	m = updated.(tui.Model)
	if sendCmd != nil {
		if msg := execCmdWithTimeout(t, sendCmd, 3*time.Second); msg != nil {
			updated, _ = m.Update(msg, fctx)
			m = updated.(tui.Model)
		}
	}

	// 6. Wait until approval.request AND waiting_approval arrive.
	pumpTUIUntil(t, &m, readCmd, 10*time.Second, func(cur tui.Model) bool {
		if len(cur.Approvals) != 1 {
			return false
		}
		for _, act := range cur.Activities {
			if strings.Contains(act, "task.state [waiting_approval]") {
				return true
			}
		}
		return false
	})

	logPath := filepath.Join(wsRoot, store.DefaultBotID, "executions.log")
	logBytes, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatalf("read executions.log before kill -9: %v", err)
	}
	if strings.TrimSpace(string(logBytes)) != "STEP0_EXEC" {
		t.Fatalf("expected exactly STEP0_EXEC before approval, got %q", string(logBytes))
	}
	if strings.Contains(string(logBytes), canary) {
		t.Fatalf("SECRET_ISOLATION violated: canary leaked into executions.log")
	}
	seqBeforeKill := m.LastSeenSeq
	if m.Client() != nil {
		_ = m.Client().Close()
	}

	// 7. Send SIGKILL (kill -9) to locusd and await exit!
	if err := daemon1.Process.Signal(syscall.SIGKILL); err != nil {
		t.Fatalf("SIGKILL locusd: %v", err)
	}
	_, _ = daemon1.Process.Wait()

	// 8. Start a fresh locus serve process with identical flags.
	daemon2 := startDaemon(t, binPath, dbPath, sockPath, wsRoot, canary)
	defer func() {
		_ = daemon2.Process.Signal(syscall.SIGTERM)
		_, _ = daemon2.Process.Wait()
	}()

	// 9. Reconnect tui.Model (sync.request with last_seen_seq), switch to Approvals tab, press 'a'.
	updated, _ = m.Update(tui.DisconnectedMsg{}, fctx)
	m = updated.(tui.Model)
	connMsg2 := execCmdWithTimeout(t, m.ConnectCmd(), 3*time.Second)
	updated, readCmd2 := m.Update(connMsg2, fctx)
	m = updated.(tui.Model)
	if !m.Connected {
		t.Fatalf("expected TUI reconnected after restart, view:\n%s", m.PlainView())
	}

	// Read sync.catchup so pending approvals are repopulated from restarted daemon.
	catchupMsg := execCmdWithTimeout(t, readCmd2, 3*time.Second)
	updated, readCmd2 = m.Update(catchupMsg, fctx)
	m = updated.(tui.Model)
	if len(m.Approvals) != 1 {
		t.Fatalf("expected 1 pending approval after restart sync.catchup, got %+v", m.Approvals)
	}

	updated, _ = m.Update(pulse.KeyMsg{KeyEvent: term.KeyEvent{Key: term.KeyTab}}, fctx)
	m = updated.(tui.Model)
	if m.ActiveTab != tui.TabApprovals {
		t.Fatalf("expected TabApprovals")
	}
	updated, approveCmd := m.Update(pulse.KeyMsg{KeyEvent: term.KeyEvent{Key: term.KeyRune, Rune: 'a'}}, fctx)
	m = updated.(tui.Model)
	if approveCmd == nil {
		t.Fatalf("expected approve command on key 'a'")
	}
	if msg := execCmdWithTimeout(t, approveCmd, 3*time.Second); msg != nil {
		updated, _ = m.Update(msg, fctx)
		m = updated.(tui.Model)
	}

	// 10. Wait for task.state [completed].
	pumpTUIUntil(t, &m, readCmd2, 10*time.Second, func(cur tui.Model) bool {
		for _, act := range cur.Activities {
			if strings.Contains(act, "task.state [completed]") {
				return true
			}
		}
		return false
	})
	if m.Client() != nil {
		_ = m.Client().Close()
	}

	// Stop daemon2 cleanly before inspecting final DB state.
	_ = daemon2.Process.Signal(syscall.SIGTERM)
	_, _ = daemon2.Process.Wait()

	// Verify executions.log has EXACTLY 1 STEP0_EXEC and 1 STEP1_EXEC.
	finalLog, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatalf("read final executions.log: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(string(finalLog)), "\n")
	if len(lines) != 2 || lines[0] != "STEP0_EXEC" || lines[1] != "STEP1_EXEC" {
		t.Fatalf("expected EXACTLY [STEP0_EXEC, STEP1_EXEC] (zero duplicates), got %q", string(finalLog))
	}

	// Inspect SQLite state directly.
	ctx := context.Background()
	st, err := store.Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("reopen store: %v", err)
	}
	defer st.Close()

	tasks, err := st.ListTasks(ctx, "gate-thread")
	if err != nil || len(tasks) != 1 {
		t.Fatalf("expected 1 task, got %+v err=%v", tasks, err)
	}
	if tasks[0].Status != store.TaskCompleted || tasks[0].StepCount != 3 {
		t.Fatalf("expected completed task step_count=3, got %+v", tasks[0])
	}

	steps, err := st.ListTaskSteps(ctx, tasks[0].ID)
	if err != nil || len(steps) != 7 {
		t.Fatalf("expected 7 task_steps rows (0:llm/call/res, 1:llm/call/res, 2:llm), got %d err=%v", len(steps), err)
	}

	var idemCount, idemDone int
	if err := st.DB().QueryRowContext(ctx, `SELECT COUNT(*), SUM(CASE WHEN status='done' THEN 1 ELSE 0 END) FROM idempotency_keys`).Scan(&idemCount, &idemDone); err != nil {
		t.Fatalf("query idempotency_keys: %v", err)
	}
	if idemCount != 2 || idemDone != 2 {
		t.Fatalf("expected 2 done idempotency keys, got total=%d done=%d", idemCount, idemDone)
	}

	aps, err := st.ListApprovals(ctx, "")
	if err != nil || len(aps) != 1 || aps[0].Status != store.ApprovalApproved {
		t.Fatalf("expected 1 approved approval row, got %+v err=%v", aps, err)
	}

	// Verify strictly increasing events.seq across restart.
	events, err := st.ListEventsSince(ctx, 0, 500)
	if err != nil || len(events) == 0 {
		t.Fatalf("expected events, got %d err=%v", len(events), err)
	}
	for i := 1; i < len(events); i++ {
		if events[i].Seq <= events[i-1].Seq {
			t.Fatalf("non-monotonic event seq: %d -> %d", events[i-1].Seq, events[i].Seq)
		}
	}
	if events[len(events)-1].Seq <= seqBeforeKill {
		t.Fatalf("expected new events after restart beyond seq %d, max=%d", seqBeforeKill, events[len(events)-1].Seq)
	}

	// Verify ZERO canary secret leakage across SQLite and workspace.
	for _, query := range []string{
		`SELECT COUNT(*) FROM messages WHERE content LIKE ?`,
		`SELECT COUNT(*) FROM task_steps WHERE payload_json LIKE ?`,
		`SELECT COUNT(*) FROM events WHERE payload_json LIKE ?`,
	} {
		var cnt int
		if err := st.DB().QueryRowContext(ctx, query, "%"+canary+"%").Scan(&cnt); err != nil {
			t.Fatalf("canary scan query %q failed: %v", query, err)
		}
		if cnt != 0 {
			t.Fatalf("SECRET_ISOLATION violated: canary found %d times for %q", cnt, query)
		}
	}
	if err := filepath.WalkDir(wsRoot, func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		b, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		if strings.Contains(string(b), canary) {
			t.Fatalf("SECRET_ISOLATION violated: canary found in workspace file %s", path)
		}
		return nil
	}); err != nil {
		t.Fatalf("walk workspace: %v", err)
	}
}
