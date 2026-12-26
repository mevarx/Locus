package autonomy

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mevarx/locus/daemon/internal/store"
)

type funcExecutor struct {
	fn func(ctx context.Context, r store.Routine, bot *store.Bot, readOnlyOnly bool) (RoutineRunResult, error)
}

func (f funcExecutor) Execute(ctx context.Context, r store.Routine, bot *store.Bot, readOnlyOnly bool) (RoutineRunResult, error) {
	return f.fn(ctx, r, bot, readOnlyOnly)
}

func TestCronScheduleValidationAndMatching(t *testing.T) {
	for _, valid := range []string{"@every 50ms", "@hourly", "@daily", "*/15 * * * *", "0 9-17 * * 1,3,5"} {
		if err := ValidateSchedule(valid); err != nil {
			t.Fatalf("expected %q valid, got %v", valid, err)
		}
	}
	for _, invalid := range []string{"", "@every 1ms", "@every bad", "* * * *", "99 * * * *"} {
		if err := ValidateSchedule(invalid); err == nil {
			t.Fatalf("expected %q invalid", invalid)
		}
	}

	now := time.Date(2026, 12, 26, 10, 30, 30, 0, time.UTC)
	if due, err := ShouldRun("*/15 * * * *", time.Time{}, now); err != nil || !due {
		t.Fatalf("expected */15 to match minute 30, got due=%v err=%v", due, err)
	}
	if due, err := ShouldRun("*/15 * * * *", now.Add(-10*time.Second), now); err != nil || due {
		t.Fatalf("expected same-minute rerun suppressed, got due=%v err=%v", due, err)
	}
	if due, err := ShouldRun("@every 40ms", now.Add(-50*time.Millisecond), now); err != nil || !due {
		t.Fatalf("expected @every 40ms due after 50ms, got due=%v err=%v", due, err)
	}
	if due, err := ShouldRun("@every 40ms", now.Add(-10*time.Millisecond), now); err != nil || due {
		t.Fatalf("expected @every 40ms not due after 10ms, got due=%v err=%v", due, err)
	}
}

func TestAntiSilenceLedgerAndDegradedAlert(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, ":memory:")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()
	bot, err := st.EnsureDefaultBot(ctx, t.TempDir())
	if err != nil {
		t.Fatalf("EnsureDefaultBot: %v", err)
	}

	rt, err := st.CreateRoutine(ctx, &store.Routine{
		BotID:        bot.ID,
		TriggerType:  "cron",
		ScheduleExpr: "@hourly",
		Enabled:      true,
	})
	if err != nil {
		t.Fatalf("CreateRoutine: %v", err)
	}

	var step atomic.Int32
	exec := funcExecutor{fn: func(_ context.Context, _ store.Routine, _ *store.Bot, _ bool) (RoutineRunResult, error) {
		switch step.Add(1) {
		case 1:
			return RoutineRunResult{InputCount: 3, State: map[string]any{"b": 2, "a": 1}, Summary: "initial"}, nil
		case 2:
			// Same canonical state despite key order -> MUST stay silent.
			return RoutineRunResult{InputCount: 3, State: map[string]any{"a": 1, "b": 2}, Summary: "same"}, nil
		case 3, 4, 5:
			// Three consecutive zero-input runs -> run 5 MUST emit routine.degraded.
			return RoutineRunResult{InputCount: 0, State: map[string]any{}}, nil
		default:
			// Non-zero input resets counter.
			return RoutineRunResult{InputCount: 2, State: map[string]any{"a": 2}, Summary: "recovered"}, nil
		}
	}}
	runner := NewRunner(st, exec, RunnerConfig{DegradedThreshold: 3})

	// Run 1: new diff -> emits routine.update.
	o1, err := runner.RunRoutineNow(ctx, rt.ID)
	if err != nil || o1.Silent || o1.EmittedKind != "routine.update" {
		t.Fatalf("run 1 unexpected outcome: %+v err=%v", o1, err)
	}
	// Run 2: empty diff (input_count > 0) -> strictly silent.
	o2, err := runner.RunRoutineNow(ctx, rt.ID)
	if err != nil || !o2.Silent || o2.EmittedKind != "" {
		t.Fatalf("run 2 expected silent on empty diff, got %+v err=%v", o2, err)
	}
	// Runs 3 & 4: zero inputs (< 3) -> silent.
	o3, _ := runner.RunRoutineNow(ctx, rt.ID)
	o4, _ := runner.RunRoutineNow(ctx, rt.ID)
	if !o3.Silent || o3.ConsecutiveZeroInputs != 1 || !o4.Silent || o4.ConsecutiveZeroInputs != 2 {
		t.Fatalf("runs 3/4 unexpected: o3=%+v o4=%+v", o3, o4)
	}
	// Run 5: third consecutive zero-input -> fires routine.degraded!
	o5, err := runner.RunRoutineNow(ctx, rt.ID)
	if err != nil || o5.Silent || o5.EmittedKind != "routine.degraded" || o5.ConsecutiveZeroInputs != 3 {
		t.Fatalf("run 5 expected routine.degraded, got %+v err=%v", o5, err)
	}
	// Run 6: recovers and resets counter.
	o6, err := runner.RunRoutineNow(ctx, rt.ID)
	if err != nil || o6.ConsecutiveZeroInputs != 0 || o6.EmittedKind != "routine.update" {
		t.Fatalf("run 6 expected recovery reset, got %+v err=%v", o6, err)
	}

	evs, _ := st.ListEventsSince(ctx, 0, 100)
	if len(evs) != 3 {
		t.Fatalf("expected exactly 3 events (update, degraded, update), got %d: %+v", len(evs), evs)
	}
}

func TestProactiveIdleAndBackgroundScheduler(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	st, err := store.Open(ctx, ":memory:")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()
	bot, _ := st.EnsureDefaultBot(ctx, t.TempDir())
	rt, _ := st.CreateRoutine(ctx, &store.Routine{
		BotID:        bot.ID,
		TriggerType:  "proactive_idle",
		ScheduleExpr: "@every 30ms",
		Enabled:      true,
	})

	var sawRO atomic.Bool
	var runs atomic.Int32
	exec := funcExecutor{fn: func(_ context.Context, _ store.Routine, _ *store.Bot, readOnlyOnly bool) (RoutineRunResult, error) {
		sawRO.Store(readOnlyOnly)
		if runs.Add(1) == 1 {
			return RoutineRunResult{InputCount: 1, State: map[string]any{"seen": 1}, Summary: "idle finding"}, nil
		}
		return RoutineRunResult{InputCount: 1, State: map[string]any{"seen": 1}, Summary: "same"}, nil
	}}

	runner := NewRunner(st, exec, RunnerConfig{
		TickInterval: 20 * time.Millisecond,
		IdleCheck:    func() bool { return true },
	})
	if err := runner.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer runner.Stop()

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if runs.Load() >= 2 {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if runs.Load() < 2 {
		t.Fatalf("expected background scheduler to run routine >=2 times, got %d", runs.Load())
	}
	if !sawRO.Load() {
		t.Fatalf("expected proactive_idle routine to pass readOnlyOnly=true")
	}

	evs, _ := st.ListEventsSince(ctx, 0, 100)
	if len(evs) != 1 || evs[0].Kind != "briefings" || evs[0].ThreadID != "routine:"+rt.ID {
		t.Fatalf("expected exactly 1 briefings event (subsequent empty diff silent), got %+v", evs)
	}
}
