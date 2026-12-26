package store

import (
	"context"
	"encoding/json"
	"path/filepath"
	"testing"
	"time"
)

func TestStoreWALSchemaAndForeignKeys(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "locus.db")
	s, err := Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer s.Close()

	mode, err := s.JournalMode(ctx)
	if err != nil {
		t.Fatalf("JournalMode: %v", err)
	}
	if mode != "wal" {
		t.Fatalf("expected wal journal_mode, got %q", mode)
	}

	requiredTables := []string{
		"bots", "tasks", "task_steps", "approvals", "idempotency_keys",
		"events", "paired_devices", "routines", "skills", "memories", "messages",
	}
	for _, tbl := range requiredTables {
		var name string
		err := s.DB().QueryRowContext(ctx, `SELECT name FROM sqlite_master WHERE type='table' AND name=?`, tbl).Scan(&name)
		if err != nil || name != tbl {
			t.Fatalf("missing required table %q: %v", tbl, err)
		}
	}

	// Foreign key enforcement must reject orphan task.
	_, err = s.CreateTask(ctx, &Task{BotID: "missing-bot", ThreadID: "t1"})
	if err == nil {
		t.Fatalf("expected foreign key violation for missing bot_id")
	}

	// Ensure CHECK constraint on approvals.review_verdict accepts NULL/PASS/WARN/BLOCK and rejects invalid values.
	bot, err := s.EnsureDefaultBot(ctx, t.TempDir())
	if err != nil {
		t.Fatalf("EnsureDefaultBot: %v", err)
	}
	task, err := s.CreateTask(ctx, &Task{BotID: bot.ID, ThreadID: "t1"})
	if err != nil {
		t.Fatalf("CreateTask: %v", err)
	}
	bad := "INVALID"
	if _, err := s.CreateApproval(ctx, &Approval{
		TaskID:        task.ID,
		StepIndex:     0,
		ToolName:      "sandbox.exec",
		ArgsJSON:      `{}`,
		ReviewVerdict: &bad,
	}); err == nil {
		t.Fatalf("expected CHECK constraint error for review_verdict=INVALID")
	}
	for i, v := range []*string{nil, strPtr("PASS"), strPtr("WARN"), strPtr("BLOCK")} {
		if _, err := s.CreateApproval(ctx, &Approval{
			TaskID:        task.ID,
			StepIndex:     i + 1,
			ToolName:      "sandbox.exec",
			ArgsJSON:      `{}`,
			ReviewVerdict: v,
		}); err != nil {
			t.Fatalf("expected verdict %v to succeed: %v", v, err)
		}
	}
}

func TestEventsMonotonicSeqAndPubSub(t *testing.T) {
	ctx := context.Background()
	s, err := Open(ctx, ":memory:")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer s.Close()

	_, ch, unsub := s.Subscribe()
	defer unsub()

	ev1, err := s.AppendEvent(ctx, "task.state", "thr-1", map[string]any{"n": 1})
	if err != nil {
		t.Fatalf("AppendEvent 1: %v", err)
	}
	ev2, err := s.AppendEvent(ctx, "task.state", "thr-1", map[string]any{"n": 2})
	if err != nil {
		t.Fatalf("AppendEvent 2: %v", err)
	}
	if ev2.Seq <= ev1.Seq {
		t.Fatalf("expected strictly increasing seq: %d -> %d", ev1.Seq, ev2.Seq)
	}

	got1 := <-ch
	got2 := <-ch
	if got1.Seq != ev1.Seq || got2.Seq != ev2.Seq {
		t.Fatalf("pubsub mismatch: got (%d,%d), want (%d,%d)", got1.Seq, got2.Seq, ev1.Seq, ev2.Seq)
	}

	missed, err := s.ListEventsSince(ctx, ev1.Seq, 10)
	if err != nil {
		t.Fatalf("ListEventsSince: %v", err)
	}
	if len(missed) != 1 || missed[0].Seq != ev2.Seq {
		t.Fatalf("unexpected missed events: %+v", missed)
	}
}

func TestIdempotencyAcquireAndComplete(t *testing.T) {
	ctx := context.Background()
	s, err := Open(ctx, ":memory:")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer s.Close()

	existing, acquired, err := s.AcquireIdempotencyKey(ctx, "k1")
	if err != nil || !acquired || existing != nil {
		t.Fatalf("expected first acquire true, got existing=%v acquired=%v err=%v", existing, acquired, err)
	}
	existing, acquired, err = s.AcquireIdempotencyKey(ctx, "k1")
	if err != nil || acquired || existing == nil || existing.Status != IdempotencyInFlight {
		t.Fatalf("expected second acquire false/in_flight, got existing=%+v acquired=%v err=%v", existing, acquired, err)
	}
	if err := s.CompleteIdempotencyKey(ctx, "k1", `{"ok":true}`); err != nil {
		t.Fatalf("CompleteIdempotencyKey: %v", err)
	}
	existing, acquired, err = s.AcquireIdempotencyKey(ctx, "k1")
	if err != nil || acquired || existing == nil || existing.Status != IdempotencyDone || *existing.ResultJSON != `{"ok":true}` {
		t.Fatalf("expected done cache hit, got existing=%+v acquired=%v err=%v", existing, acquired, err)
	}
}

func TestDecideApprovalTransactionsAndCorrections(t *testing.T) {
	ctx := context.Background()
	s, err := Open(ctx, ":memory:")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer s.Close()

	bot, err := s.EnsureDefaultBot(ctx, t.TempDir())
	if err != nil {
		t.Fatalf("EnsureDefaultBot: %v", err)
	}
	task, err := s.CreateTask(ctx, &Task{BotID: bot.ID, ThreadID: "t1"})
	if err != nil {
		t.Fatalf("CreateTask: %v", err)
	}

	// 1. Reject inserts a correction memory.
	ap1, err := s.CreateApproval(ctx, &Approval{
		TaskID:    task.ID,
		StepIndex: 0,
		ToolName:  "git.push",
		ArgsJSON:  `{"branch":"agent/fix"}`,
		ExpiresAt: time.Now().UTC().Add(time.Hour),
	})
	if err != nil {
		t.Fatalf("CreateApproval 1: %v", err)
	}
	if _, err := s.DecideApproval(ctx, ap1.ID, DecisionReject, ""); err != nil {
		t.Fatalf("DecideApproval reject: %v", err)
	}
	mems, err := s.ListMemories(ctx, bot.ID)
	if err != nil || len(mems) != 1 || mems[0].Category != MemoryCorrection {
		t.Fatalf("expected 1 correction memory after reject, got %+v err=%v", mems, err)
	}

	// 2. always_allow updates bot policy_rules_json, and edited_args inserts a correction memory.
	ap2, err := s.CreateApproval(ctx, &Approval{
		TaskID:    task.ID,
		StepIndex: 1,
		ToolName:  "sandbox.exec",
		ArgsJSON:  `{"command":"echo 1","allow_network":true}`,
		ExpiresAt: time.Now().UTC().Add(time.Hour),
	})
	if err != nil {
		t.Fatalf("CreateApproval 2: %v", err)
	}
	if _, err := s.DecideApproval(ctx, ap2.ID, DecisionAlwaysAllow, `{"command":"echo 2"}`); err != nil {
		t.Fatalf("DecideApproval always_allow: %v", err)
	}
	reloadedBot, err := s.GetBot(ctx, bot.ID)
	if err != nil {
		t.Fatalf("GetBot: %v", err)
	}
	var rules []ruleEntry
	if err := json.Unmarshal([]byte(reloadedBot.PolicyRulesJSON), &rules); err != nil {
		t.Fatalf("unmarshal rules: %v", err)
	}
	if len(rules) != 1 || rules[0].Tool != "sandbox.exec" || rules[0].Action != DecisionAlwaysAllow {
		t.Fatalf("unexpected bot policy rules: %+v", rules)
	}
	mems, err = s.ListMemories(ctx, bot.ID)
	if err != nil || len(mems) != 2 {
		t.Fatalf("expected 2 correction memories after edited_args, got %+v err=%v", mems, err)
	}
}

func TestPairedDevicesRevoke(t *testing.T) {
	ctx := context.Background()
	s, err := Open(ctx, ":memory:")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer s.Close()

	dev, err := s.AddPairedDevice(ctx, &PairedDevice{
		Name:          "Pixel 9",
		Ed25519Pubkey: "base64-pubkey-example",
	})
	if err != nil {
		t.Fatalf("AddPairedDevice: %v", err)
	}
	if err := s.RevokePairedDevice(ctx, dev.DeviceID); err != nil {
		t.Fatalf("RevokePairedDevice: %v", err)
	}
	devs, err := s.ListPairedDevices(ctx)
	if err != nil || len(devs) != 1 || devs[0].RevokedAt == nil {
		t.Fatalf("expected revoked device, got %+v err=%v", devs, err)
	}
}

func TestSkillsCRUD(t *testing.T) {
	ctx := context.Background()
	s, err := Open(ctx, ":memory:")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer s.Close()

	sk, err := s.SaveSkill(ctx, &Skill{
		Name:         "login_flow",
		Source:       "recorded",
		StepsJSON:    `[{"op":"open","url":"https://example.com"}]`,
		MarkdownSpec: "# login_flow\n1. open https://example.com\n",
	})
	if err != nil {
		t.Fatalf("SaveSkill: %v", err)
	}

	gotByID, err := s.GetSkill(ctx, sk.ID)
	if err != nil || gotByID.Name != "login_flow" {
		t.Fatalf("GetSkill by id failed: %+v err=%v", gotByID, err)
	}
	gotByName, err := s.GetSkill(ctx, "login_flow")
	if err != nil || gotByName.ID != sk.ID {
		t.Fatalf("GetSkill by name failed: %+v err=%v", gotByName, err)
	}

	sk.MarkdownSpec = "# login_flow v2\n"
	if _, err := s.SaveSkill(ctx, sk); err != nil {
		t.Fatalf("SaveSkill update: %v", err)
	}
	list, err := s.ListSkills(ctx)
	if err != nil || len(list) != 1 || list[0].MarkdownSpec != "# login_flow v2\n" {
		t.Fatalf("ListSkills mismatch: %+v err=%v", list, err)
	}

	if err := s.DeleteSkill(ctx, sk.ID); err != nil {
		t.Fatalf("DeleteSkill: %v", err)
	}
	if _, err := s.GetSkill(ctx, sk.ID); err != ErrNotFound {
		t.Fatalf("expected ErrNotFound after delete, got %v", err)
	}
}

func TestMemoriesFourCategoryCRUD(t *testing.T) {
	ctx := context.Background()
	s, err := Open(ctx, ":memory:")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer s.Close()

	// Reject invalid category.
	if _, err := s.UpsertMemory(ctx, &Memory{Scope: "global", Category: "bogus", Key: "k", Value: "v"}); err == nil {
		t.Fatalf("expected error for invalid memory category")
	}

	cats := []string{MemoryPreference, MemoryFact, MemoryPlaybook, MemoryCorrection}
	var ids []string
	for _, cat := range cats {
		m, err := s.UpsertMemory(ctx, &Memory{
			Scope:    "global",
			Category: cat,
			Key:      "key-" + cat,
			Value:    "val-1",
		})
		if err != nil {
			t.Fatalf("UpsertMemory %s: %v", cat, err)
		}
		ids = append(ids, m.ID)
	}

	// Upsert updates existing row in place instead of duplicating.
	updated, err := s.UpsertMemory(ctx, &Memory{
		Scope:    "global",
		Category: MemoryFact,
		Key:      "key-" + MemoryFact,
		Value:    "val-2",
	})
	if err != nil || updated.ID != ids[1] || updated.Value != "val-2" {
		t.Fatalf("expected in-place upsert, got %+v err=%v", updated, err)
	}

	// Filter by category.
	facts, err := s.ListMemoriesFiltered(ctx, "global", MemoryFact)
	if err != nil || len(facts) != 1 || facts[0].Value != "val-2" {
		t.Fatalf("unexpected filtered facts: %+v err=%v", facts, err)
	}

	// UpdateMemory & DeleteMemory.
	mod, err := s.UpdateMemory(ctx, ids[0], "pref-updated")
	if err != nil || mod.Value != "pref-updated" {
		t.Fatalf("UpdateMemory: %+v err=%v", mod, err)
	}
	if err := s.DeleteMemory(ctx, ids[3]); err != nil {
		t.Fatalf("DeleteMemory: %v", err)
	}
	rem, err := s.ListMemories(ctx, "global")
	if err != nil || len(rem) != 3 {
		t.Fatalf("expected 3 memories remaining, got %+v err=%v", rem, err)
	}
}

func TestRoutinesCRUDAndLedger(t *testing.T) {
	ctx := context.Background()
	s, err := Open(ctx, ":memory:")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer s.Close()
	bot, err := s.EnsureDefaultBot(ctx, t.TempDir())
	if err != nil {
		t.Fatalf("EnsureDefaultBot: %v", err)
	}

	if _, err := s.CreateRoutine(ctx, &Routine{BotID: bot.ID, TriggerType: "invalid", ScheduleExpr: "@hourly", Enabled: true}); err == nil {
		t.Fatalf("expected invalid trigger_type error")
	}

	r1, err := s.CreateRoutine(ctx, &Routine{
		BotID:        bot.ID,
		TriggerType:  "cron",
		ScheduleExpr: "@hourly",
		Enabled:      true,
	})
	if err != nil {
		t.Fatalf("CreateRoutine r1: %v", err)
	}
	r2, err := s.CreateRoutine(ctx, &Routine{
		BotID:        bot.ID,
		TriggerType:  "proactive_idle",
		ScheduleExpr: "@daily",
		Enabled:      false,
	})
	if err != nil {
		t.Fatalf("CreateRoutine r2: %v", err)
	}

	enabled, err := s.ListRoutines(ctx, true)
	if err != nil || len(enabled) != 1 || enabled[0].ID != r1.ID {
		t.Fatalf("expected 1 enabled routine, got %+v err=%v", enabled, err)
	}
	all, err := s.ListRoutines(ctx, false)
	if err != nil || len(all) != 2 {
		t.Fatalf("expected 2 total routines, got %+v err=%v", all, err)
	}

	if err := s.UpdateRoutineLedger(ctx, r1.ID, `{"k":"v"}`, 0, 2); err != nil {
		t.Fatalf("UpdateRoutineLedger: %v", err)
	}
	got, err := s.GetRoutine(ctx, r1.ID)
	if err != nil || got.StateJSON != `{"k":"v"}` || got.LastInputCount != 0 || got.ConsecutiveZeroInputs != 2 {
		t.Fatalf("unexpected ledger state: %+v err=%v", got, err)
	}

	if err := s.SetRoutineEnabled(ctx, r2.ID, true); err != nil {
		t.Fatalf("SetRoutineEnabled: %v", err)
	}
	if err := s.DeleteRoutine(ctx, r1.ID); err != nil {
		t.Fatalf("DeleteRoutine: %v", err)
	}
	if _, err := s.GetRoutine(ctx, r1.ID); err != ErrNotFound {
		t.Fatalf("expected ErrNotFound after delete, got %v", err)
	}
}

func strPtr(s string) *string { return &s }
