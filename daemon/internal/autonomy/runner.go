package autonomy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/mevarx/locus/daemon/internal/policy"
	"github.com/mevarx/locus/daemon/internal/runtime"
	"github.com/mevarx/locus/daemon/internal/store"
)

const (
	defaultTickInterval      = time.Second
	defaultDegradedThreshold = 3
)

type RoutineRunResult struct {
	InputCount int            `json:"input_count"`
	State      map[string]any `json:"state"`
	Summary    string         `json:"summary,omitempty"`
	Findings   []string       `json:"findings,omitempty"`
}

type RunOutcome struct {
	RoutineID             string `json:"routine_id"`
	TriggerType           string `json:"trigger_type"`
	InputCount            int    `json:"input_count"`
	ConsecutiveZeroInputs int    `json:"consecutive_zero_inputs"`
	DiffChanged           bool   `json:"diff_changed"`
	Silent                bool   `json:"silent"`
	EmittedKind           string `json:"emitted_kind,omitempty"`
}

type RoutineExecutor interface {
	Execute(ctx context.Context, r store.Routine, bot *store.Bot, readOnlyOnly bool) (RoutineRunResult, error)
}

// EngineExecutor executes routines through runtime.Engine, enforcing readOnlyOnly for proactive_idle.
type EngineExecutor struct {
	store  *store.Store
	engine *runtime.Engine
}

func NewEngineExecutor(st *store.Store, eng *runtime.Engine) *EngineExecutor {
	return &EngineExecutor{store: st, engine: eng}
}

func (e *EngineExecutor) Execute(ctx context.Context, r store.Routine, bot *store.Bot, readOnlyOnly bool) (RoutineRunResult, error) {
	threadID := "routine:" + r.ID
	prompt := fmt.Sprintf("Execute routine %s (trigger=%s, skill=%s).", r.ID, r.TriggerType, r.SkillID)
	task, err := e.engine.SubmitTask(ctx, runtime.SubmitTaskOpts{
		ThreadID:     threadID,
		BotID:        bot.ID,
		Text:         prompt,
		ReadOnlyOnly: readOnlyOnly,
	})
	if err != nil {
		return RoutineRunResult{}, err
	}

	deadline := time.Now().Add(60 * time.Second)
	for time.Now().Before(deadline) {
		if err := ctx.Err(); err != nil {
			return RoutineRunResult{}, err
		}
		cur, err := e.store.GetTask(ctx, task.ID)
		if err != nil {
			return RoutineRunResult{}, err
		}
		switch cur.Status {
		case store.TaskCompleted:
			msgs, mErr := e.store.ListMessages(ctx, threadID, 20)
			if mErr != nil {
				return RoutineRunResult{}, mErr
			}
			var lastText string
			for i := len(msgs) - 1; i >= 0; i-- {
				if msgs[i].Role == "assistant" && msgs[i].TaskID == task.ID {
					lastText = msgs[i].Content
					break
				}
			}
			return parseRoutineOutput(lastText), nil
		case store.TaskFailed, store.TaskCancelled:
			return RoutineRunResult{}, fmt.Errorf("routine task %s ended with status %s", task.ID, cur.Status)
		}
		time.Sleep(20 * time.Millisecond)
	}
	return RoutineRunResult{}, fmt.Errorf("routine task %s timed out", task.ID)
}

func parseRoutineOutput(text string) RoutineRunResult {
	trimmed := strings.TrimSpace(text)
	if trimmed == "" {
		return RoutineRunResult{InputCount: 0, State: map[string]any{}}
	}
	var parsed RoutineRunResult
	if err := json.Unmarshal([]byte(trimmed), &parsed); err == nil {
		if parsed.State == nil {
			parsed.State = map[string]any{}
		}
		return parsed
	}
	return RoutineRunResult{
		InputCount: 1,
		State:      map[string]any{"text": trimmed},
		Summary:    trimmed,
	}
}

type RunnerConfig struct {
	TickInterval      time.Duration
	DegradedThreshold int
	IdleCheck         func() bool
	Logger            *slog.Logger
}

// Runner schedules cron and proactive_idle routines and maintains the Anti-Silence Routine Ledger.
type Runner struct {
	store             *store.Store
	executor          RoutineExecutor
	tickInterval      time.Duration
	degradedThreshold int
	idleCheck         func() bool
	logger            *slog.Logger

	mu      sync.Mutex
	lastRun map[string]time.Time
	running map[string]bool
	ctx     context.Context
	cancel  context.CancelFunc
	wg      sync.WaitGroup
	started bool
	once    sync.Once
}

func NewRunner(st *store.Store, executor RoutineExecutor, cfg RunnerConfig) *Runner {
	tick := cfg.TickInterval
	if tick <= 0 {
		tick = defaultTickInterval
	}
	threshold := cfg.DegradedThreshold
	if threshold <= 0 {
		threshold = defaultDegradedThreshold
	}
	logger := cfg.Logger
	if logger == nil {
		logger = slog.Default()
	}
	r := &Runner{
		store:             st,
		executor:          executor,
		tickInterval:      tick,
		degradedThreshold: threshold,
		logger:            logger,
		lastRun:           make(map[string]time.Time),
		running:           make(map[string]bool),
	}
	if cfg.IdleCheck != nil {
		r.idleCheck = cfg.IdleCheck
	} else {
		r.idleCheck = func() bool {
			tasks, err := st.ListTasks(context.Background(), "", store.TaskRunning)
			if err != nil {
				return false
			}
			return len(tasks) == 0
		}
	}
	return r
}

func (r *Runner) Start(parent context.Context) error {
	r.mu.Lock()
	if r.started {
		r.mu.Unlock()
		return nil
	}
	r.ctx, r.cancel = context.WithCancel(parent)
	r.started = true
	r.mu.Unlock()

	r.wg.Add(1)
	go r.loop()
	return nil
}

func (r *Runner) Stop() {
	r.once.Do(func() {
		r.mu.Lock()
		cancel := r.cancel
		r.mu.Unlock()
		if cancel != nil {
			cancel()
		}
		r.wg.Wait()
	})
}

func (r *Runner) loop() {
	defer r.wg.Done()
	ticker := time.NewTicker(r.tickInterval)
	defer ticker.Stop()

	for {
		select {
		case <-r.ctx.Done():
			return
		case now := <-ticker.C:
			r.tick(r.ctx, now)
		}
	}
}

func (r *Runner) tick(ctx context.Context, now time.Time) {
	routines, err := r.store.ListRoutines(ctx, true)
	if err != nil {
		r.logger.Error("list routines failed", "err", err)
		return
	}
	for _, rt := range routines {
		if rt.TriggerType == "webhook" {
			continue
		}
		if rt.TriggerType == "proactive_idle" && !r.idleCheck() {
			continue
		}
		r.mu.Lock()
		if r.running[rt.ID] {
			r.mu.Unlock()
			continue
		}
		last := r.lastRun[rt.ID]
		r.mu.Unlock()

		due, err := ShouldRun(rt.ScheduleExpr, last, now)
		if err != nil {
			r.logger.Warn("invalid routine schedule", "routine_id", rt.ID, "expr", rt.ScheduleExpr, "err", err)
			continue
		}
		if !due {
			continue
		}

		r.mu.Lock()
		r.lastRun[rt.ID] = now
		r.running[rt.ID] = true
		r.mu.Unlock()

		_, runErr := r.RunRoutineNow(ctx, rt.ID)
		if runErr != nil && !errors.Is(runErr, context.Canceled) {
			r.logger.Error("routine execution failed", "routine_id", rt.ID, "err", runErr)
		}

		r.mu.Lock()
		delete(r.running, rt.ID)
		r.mu.Unlock()
	}
}

func (r *Runner) TriggerWebhook(ctx context.Context, routineID string) (RunOutcome, error) {
	rt, err := r.store.GetRoutine(ctx, routineID)
	if err != nil {
		return RunOutcome{}, err
	}
	if !rt.Enabled {
		return RunOutcome{}, fmt.Errorf("routine %s is disabled", routineID)
	}
	if rt.TriggerType != "webhook" {
		return RunOutcome{}, fmt.Errorf("routine %s is not a webhook routine (trigger=%s)", routineID, rt.TriggerType)
	}
	return r.RunRoutineNow(ctx, routineID)
}

// RunRoutineNow executes a routine once and applies the Anti-Silence Routine Ledger rules:
//   - input_count == 0 for N >= degradedThreshold consecutive runs -> emit `routine.degraded`
//   - input_count == 0 for N < degradedThreshold -> stay silent
//   - input_count > 0 with empty state diff -> stay strictly silent
//   - input_count > 0 with non-empty state diff -> emit `briefings` (proactive_idle) or `routine.update`
func (r *Runner) RunRoutineNow(ctx context.Context, routineID string) (RunOutcome, error) {
	rt, err := r.store.GetRoutine(ctx, routineID)
	if err != nil {
		return RunOutcome{}, err
	}
	bot, err := r.store.GetBot(ctx, rt.BotID)
	if err != nil {
		return RunOutcome{}, err
	}
	if r.executor == nil {
		return RunOutcome{}, errors.New("autonomy: routine executor is nil")
	}

	readOnlyOnly := rt.TriggerType == "proactive_idle"
	res, err := r.executor.Execute(ctx, *rt, bot, readOnlyOnly)
	if err != nil {
		return RunOutcome{}, err
	}

	prevCanon, err := policy.CanonicalJSON(rt.StateJSON)
	if err != nil {
		prevCanon = "{}"
	}
	newStateObj := res.State
	if newStateObj == nil {
		newStateObj = map[string]any{}
	}
	newCanon, err := policy.CanonicalJSON(newStateObj)
	if err != nil {
		return RunOutcome{}, fmt.Errorf("canonicalize routine state: %w", err)
	}

	outcome := RunOutcome{
		RoutineID:   rt.ID,
		TriggerType: rt.TriggerType,
		InputCount:  res.InputCount,
	}

	if res.InputCount == 0 {
		nextZero := rt.ConsecutiveZeroInputs + 1
		outcome.ConsecutiveZeroInputs = nextZero
		if err := r.store.UpdateRoutineLedger(ctx, rt.ID, prevCanon, 0, nextZero); err != nil {
			return RunOutcome{}, err
		}
		if nextZero >= r.degradedThreshold {
			outcome.Silent = false
			outcome.EmittedKind = "routine.degraded"
			_, _ = r.store.AppendEvent(ctx, "routine.degraded", "routine:"+rt.ID, map[string]any{
				"routine_id":              rt.ID,
				"bot_id":                  rt.BotID,
				"consecutive_zero_inputs": nextZero,
				"reason":                  fmt.Sprintf("routine returned 0 inputs for %d consecutive runs", nextZero),
			})
		} else {
			outcome.Silent = true
		}
		return outcome, nil
	}

	// input_count > 0 resets consecutive zero counter.
	outcome.ConsecutiveZeroInputs = 0
	if err := r.store.UpdateRoutineLedger(ctx, rt.ID, newCanon, res.InputCount, 0); err != nil {
		return RunOutcome{}, err
	}
	if newCanon == prevCanon {
		// Anti-silence: empty diff with input_count > 0 emits nothing.
		outcome.DiffChanged = false
		outcome.Silent = true
		return outcome, nil
	}

	outcome.DiffChanged = true
	outcome.Silent = false
	kind := "routine.update"
	if rt.TriggerType == "proactive_idle" {
		kind = "briefings"
	}
	outcome.EmittedKind = kind
	_, _ = r.store.AppendEvent(ctx, kind, "routine:"+rt.ID, map[string]any{
		"routine_id":  rt.ID,
		"bot_id":      rt.BotID,
		"trigger":     rt.TriggerType,
		"input_count": res.InputCount,
		"summary":     res.Summary,
		"findings":    res.Findings,
		"state":       newStateObj,
	})
	return outcome, nil
}
