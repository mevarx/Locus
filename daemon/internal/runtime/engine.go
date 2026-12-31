package runtime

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
	"github.com/mevarx/locus/daemon/internal/store"
)

type Config struct {
	Workers int
	Logger  *slog.Logger
}

// DiffProvider returns an optional diff or payload summary (e.g. `git diff --stat`)
// for Layer 2 Auto-Review and Layer 3 approval cards.
type DiffProvider func(ctx context.Context, bot *store.Bot, toolName string, args map[string]any) string

type taskContextKey struct{}

// ContextWithTask attaches the executing task to ctx for tools such as bot.handoff.
func ContextWithTask(ctx context.Context, task *store.Task) context.Context {
	return context.WithValue(ctx, taskContextKey{}, task)
}

// TaskFromContext retrieves the executing task from ctx if present.
func TaskFromContext(ctx context.Context) (*store.Task, bool) {
	t, ok := ctx.Value(taskContextKey{}).(*store.Task)
	return t, ok && t != nil
}

type Engine struct {
	store        *store.Store
	llm          LLMClient
	registry     *Registry
	reviewer     policy.AutoReviewer
	redactor     *policy.Redactor
	diffProvider DiffProvider
	logger       *slog.Logger
	workers      int

	queue  chan string
	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup

	mu            sync.Mutex
	active        map[string]context.CancelFunc
	inQueue       map[string]bool
	readOnlyTasks map[string]bool
	steer         map[string][]string
	approvalMode  string
	started       bool
	stopping      bool
	closeOnce     sync.Once
}

// SteerTask queues a mid-run steering message for an active task (opendive-inspired Said).
// Returns false if the task is not currently active or text is empty.
func (e *Engine) SteerTask(taskID, text string) bool {
	trimmed := strings.TrimSpace(text)
	if taskID == "" || trimmed == "" {
		return false
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if _, ok := e.active[taskID]; !ok {
		return false
	}
	e.steer[taskID] = append(e.steer[taskID], trimmed)
	return true
}

func (e *Engine) drainSteer(taskID string) []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	lines := e.steer[taskID]
	if len(lines) == 0 {
		return nil
	}
	delete(e.steer, taskID)
	return lines
}

func (e *Engine) clearSteer(taskID string) {
	e.mu.Lock()
	delete(e.steer, taskID)
	e.mu.Unlock()
}

func (e *Engine) ApprovalMode() string {
	e.mu.Lock()
	mode := e.approvalMode
	e.mu.Unlock()
	if mode == "" {
		return policy.ApprovalModeRestricted
	}
	return mode
}

func (e *Engine) SetApprovalMode(mode string) (string, error) {
	norm, ok := policy.NormalizeApprovalMode(mode)
	if !ok {
		return "", fmt.Errorf("invalid approval mode %q (want restricted, safe_turbo, or turbo)", mode)
	}
	e.mu.Lock()
	e.approvalMode = norm
	e.mu.Unlock()
	return norm, nil
}

// LLMConfig returns a secret-free snapshot of the active LLM provider configuration.
func (e *Engine) LLMConfig() map[string]any {
	if oc, ok := e.llm.(*OpenAICompatClient); ok {
		return oc.ProviderConfigSnapshot()
	}
	return map[string]any{
		"mode":        "demo",
		"base_url":    "",
		"model":       "demo",
		"has_api_key": false,
	}
}

// SetLLMConfig updates the active OpenAI-compatible provider base URL, model, and optional API key at runtime.
func (e *Engine) SetLLMConfig(baseURL, model, apiKey string) (map[string]any, error) {
	oc, ok := e.llm.(*OpenAICompatClient)
	if !ok {
		return nil, errors.New("live provider switching requires --llm openai mode")
	}
	oc.SetProviderConfig(baseURL, model, apiKey)
	return oc.ProviderConfigSnapshot(), nil
}

func (e *Engine) SetDiffProvider(fn DiffProvider) {
	e.mu.Lock()
	e.diffProvider = fn
	e.mu.Unlock()
}

// SetRedactor attaches an in-memory secret scrubber applied to tool outputs and assistant responses
// before they are persisted to SQLite, emitted as events, or returned to the LLM.
func (e *Engine) SetRedactor(r *policy.Redactor) {
	e.mu.Lock()
	e.redactor = r
	e.mu.Unlock()
}

func (e *Engine) scrub(s string) string {
	e.mu.Lock()
	r := e.redactor
	e.mu.Unlock()
	if r == nil {
		return s
	}
	return r.Scrub(s)
}

func (e *Engine) isReadOnlyTask(taskID string) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.readOnlyTasks[taskID]
}

func (e *Engine) clearReadOnlyTask(taskID string) {
	e.mu.Lock()
	delete(e.readOnlyTasks, taskID)
	e.mu.Unlock()
}

func NewEngine(st *store.Store, llm LLMClient, reg *Registry, reviewer policy.AutoReviewer, cfg Config) *Engine {
	workers := cfg.Workers
	if workers <= 0 {
		workers = 2
	}
	logger := cfg.Logger
	if logger == nil {
		logger = slog.Default()
	}
	return &Engine{
		store:         st,
		llm:           llm,
		registry:      reg,
		reviewer:      reviewer,
		logger:        logger,
		workers:       workers,
		queue:         make(chan string, 128),
		active:        make(map[string]context.CancelFunc),
		inQueue:       make(map[string]bool),
		readOnlyTasks: make(map[string]bool),
		steer:         make(map[string][]string),
		approvalMode:  policy.ApprovalModeRestricted,
	}
}

func (e *Engine) Start(parent context.Context) error {
	e.mu.Lock()
	if e.started {
		e.mu.Unlock()
		return nil
	}
	e.ctx, e.cancel = context.WithCancel(parent)
	e.started = true
	e.mu.Unlock()

	for i := 0; i < e.workers; i++ {
		e.wg.Add(1)
		go e.workerLoop()
	}
	return e.RecoverOnStartup(e.ctx)
}

func (e *Engine) Stop() {
	e.closeOnce.Do(func() {
		e.mu.Lock()
		e.stopping = true
		cancel := e.cancel
		for _, c := range e.active {
			c()
		}
		e.mu.Unlock()
		if cancel != nil {
			cancel()
		}
		e.wg.Wait()
	})
}

// RecoverOnStartup re-enqueues interrupted queued/running tasks while leaving
// waiting_approval and waiting_takeover tasks parked at their exact checkpoints.
func (e *Engine) RecoverOnStartup(ctx context.Context) error {
	tasks, err := e.store.ListTasks(ctx, "", store.TaskQueued, store.TaskRunning)
	if err != nil {
		return fmt.Errorf("recover tasks: %w", err)
	}
	for _, t := range tasks {
		if t.Status == store.TaskRunning {
			if err := e.store.UpdateTaskStatus(ctx, t.ID, store.TaskQueued); err != nil {
				return err
			}
			t.Status = store.TaskQueued
			e.emitTaskState(ctx, &t, "")
		}
		e.enqueue(t.ID)
	}
	return nil
}

type SubmitTaskOpts struct {
	ThreadID     string
	BotID        string
	Text         string
	InheritTaint bool
	ReadOnlyOnly bool
	SkipUserMsg  bool
}

func (e *Engine) SubmitChat(ctx context.Context, threadID, botID, text string) (*store.Task, error) {
	return e.SubmitTask(ctx, SubmitTaskOpts{
		ThreadID: threadID,
		BotID:    botID,
		Text:     text,
	})
}

func (e *Engine) SubmitTask(ctx context.Context, opts SubmitTaskOpts) (*store.Task, error) {
	threadID := strings.TrimSpace(opts.ThreadID)
	if threadID == "" {
		threadID = "default"
	}
	botID := strings.TrimSpace(opts.BotID)
	if botID == "" {
		botID = store.DefaultBotID
	}
	if !opts.SkipUserMsg && strings.TrimSpace(opts.Text) == "" {
		return nil, errors.New("chat text is required")
	}
	if _, err := e.store.GetBot(ctx, botID); err != nil {
		return nil, fmt.Errorf("bot %q: %w", botID, err)
	}
	if !opts.SkipUserMsg {
		if _, err := e.store.InsertMessage(ctx, &store.Message{
			ThreadID: threadID,
			BotID:    botID,
			Role:     "user",
			Content:  opts.Text,
		}); err != nil {
			return nil, err
		}
	}
	task, err := e.store.CreateTask(ctx, &store.Task{
		BotID:      botID,
		ThreadID:   threadID,
		Status:     store.TaskQueued,
		Tainted:    opts.InheritTaint,
		MaxSteps:   25,
		MaxCostUSD: 1.0,
	})
	if err != nil {
		return nil, err
	}
	if opts.ReadOnlyOnly {
		e.mu.Lock()
		e.readOnlyTasks[task.ID] = true
		e.mu.Unlock()
	}
	e.emitTaskState(ctx, task, "")
	e.enqueue(task.ID)
	return task, nil
}

// SubmitHandoff dispatches a task from one bot to another while propagating taint state.
func (e *Engine) SubmitHandoff(ctx context.Context, fromBotID, toBotID, threadID, prompt string, inheritTaint bool) (*store.Task, error) {
	toBotID = strings.TrimSpace(toBotID)
	if toBotID == "" {
		return nil, errors.New("bot.handoff: target bot_id is required")
	}
	if _, err := e.store.GetBot(ctx, toBotID); err != nil {
		return nil, fmt.Errorf("target bot %q: %w", toBotID, err)
	}
	threadID = strings.TrimSpace(threadID)
	if threadID == "" {
		threadID = "default"
	}
	if strings.TrimSpace(prompt) == "" {
		return nil, errors.New("bot.handoff: prompt is required")
	}
	if _, err := e.store.InsertMessage(ctx, &store.Message{
		ThreadID: threadID,
		BotID:    toBotID,
		Role:     "system",
		Content:  fmt.Sprintf("[handoff from %s -> %s] %s", fromBotID, toBotID, prompt),
	}); err != nil {
		return nil, err
	}
	child, err := e.SubmitTask(ctx, SubmitTaskOpts{
		ThreadID:     threadID,
		BotID:        toBotID,
		Text:         prompt,
		InheritTaint: inheritTaint,
		SkipUserMsg:  true,
	})
	if err != nil {
		return nil, err
	}
	_, _ = e.store.AppendEvent(ctx, "bot.handoff", threadID, map[string]any{
		"from_bot_id":   fromBotID,
		"to_bot_id":     toBotID,
		"thread_id":     threadID,
		"child_task_id": child.ID,
		"tainted":       child.Tainted,
	})
	return child, nil
}

func (e *Engine) DecideApproval(ctx context.Context, approvalID, decision, editedArgsJSON string) (*store.Approval, error) {
	if editedArgsJSON != "" {
		canon, err := policy.CanonicalJSON(editedArgsJSON)
		if err != nil {
			return nil, fmt.Errorf("invalid edited_args json: %w", err)
		}
		editedArgsJSON = canon
	}
	ap, err := e.store.DecideApproval(ctx, approvalID, decision, editedArgsJSON)
	if err != nil {
		return nil, err
	}
	task, err := e.store.GetTask(ctx, ap.TaskID)
	if err != nil {
		return nil, err
	}
	if task.Status == store.TaskWaitingApproval {
		if err := e.store.UpdateTaskStatus(ctx, task.ID, store.TaskQueued); err != nil {
			return nil, err
		}
		task.Status = store.TaskQueued
		e.emitTaskState(ctx, task, "")
		e.enqueue(task.ID)
	}
	return ap, nil
}

func (e *Engine) CancelTask(ctx context.Context, taskID string) error {
	task, err := e.store.GetTask(ctx, taskID)
	if err != nil {
		return err
	}
	e.mu.Lock()
	if cancel, ok := e.active[taskID]; ok {
		cancel()
	}
	delete(e.readOnlyTasks, taskID)
	e.mu.Unlock()

	if err := e.store.UpdateTaskStatus(ctx, taskID, store.TaskCancelled); err != nil {
		return err
	}
	task.Status = store.TaskCancelled
	e.emitTaskState(ctx, task, "")
	return nil
}

// ResumeTakeover unparks a task in waiting_takeover so it continues from its exact step_count.
func (e *Engine) ResumeTakeover(ctx context.Context, taskID string) error {
	task, err := e.store.GetTask(ctx, taskID)
	if err != nil {
		return err
	}
	if task.Status != store.TaskWaitingTakeover {
		return fmt.Errorf("task %s is not in waiting_takeover (status=%s)", taskID, task.Status)
	}
	if err := e.store.UpdateTaskStatus(ctx, task.ID, store.TaskQueued); err != nil {
		return err
	}
	task.Status = store.TaskQueued
	e.emitTaskState(ctx, task, "")
	e.enqueue(task.ID)
	return nil
}

func (e *Engine) enqueue(taskID string) {
	e.mu.Lock()
	if e.stopping || e.inQueue[taskID] {
		e.mu.Unlock()
		return
	}
	e.inQueue[taskID] = true
	e.mu.Unlock()

	go func() {
		select {
		case e.queue <- taskID:
		case <-e.ctx.Done():
			e.mu.Lock()
			delete(e.inQueue, taskID)
			e.mu.Unlock()
		}
	}()
}

func (e *Engine) workerLoop() {
	defer e.wg.Done()
	for {
		select {
		case <-e.ctx.Done():
			return
		case taskID := <-e.queue:
			e.mu.Lock()
			delete(e.inQueue, taskID)
			taskCtx, taskCancel := context.WithCancel(e.ctx)
			e.active[taskID] = taskCancel
			e.mu.Unlock()

			if err := e.runTask(taskCtx, taskID); err != nil && !errors.Is(err, context.Canceled) {
				e.logger.Error("task execution failed", "task_id", taskID, "err", err)
			}

			taskCancel()
			e.mu.Lock()
			delete(e.active, taskID)
			delete(e.steer, taskID)
			e.mu.Unlock()
		}
	}
}

func (e *Engine) runTask(ctx context.Context, taskID string) error {
	task, err := e.store.GetTask(ctx, taskID)
	if err != nil {
		return err
	}
	if task.Status == store.TaskCancelled || task.Status == store.TaskCompleted || task.Status == store.TaskFailed {
		return nil
	}
	if task.Status == store.TaskWaitingApproval || task.Status == store.TaskWaitingTakeover {
		return nil
	}
	if err := e.store.UpdateTaskStatus(ctx, taskID, store.TaskRunning); err != nil {
		return err
	}
	task.Status = store.TaskRunning
	e.emitTaskState(ctx, task, "")

	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		task, err = e.store.GetTask(ctx, taskID)
		if err != nil {
			return err
		}
		if task.Status == store.TaskCancelled {
			return nil
		}
		bot, err := e.store.GetBot(ctx, task.BotID)
		if err != nil {
			return e.failTask(ctx, task, err.Error())
		}
		steps, err := e.store.ListTaskSteps(ctx, taskID)
		if err != nil {
			return e.failTask(ctx, task, err.Error())
		}

		stepIndex := task.StepCount
		var llmStep, callStep, resStep *store.TaskStep
		for i := range steps {
			if steps[i].StepIndex != stepIndex {
				continue
			}
			switch steps[i].Kind {
			case store.StepLLM:
				llmStep = &steps[i]
			case store.StepToolCall:
				callStep = &steps[i]
			case store.StepToolResult:
				resStep = &steps[i]
			}
		}

		// Recovery case 1: tool_result already committed before crash.
		if resStep != nil {
			next := stepIndex + 1
			if err := e.store.UpdateTaskProgress(ctx, task.ID, next, task.TokensUsed, task.CostUSD); err != nil {
				return err
			}
			task.StepCount = next
			e.emitTaskState(ctx, task, "")
			continue
		}

		// Recovery case 2: tool_call exists without tool_result — DO NOT re-call LLM!
		if callStep != nil {
			var tc ProposedToolCall
			if err := json.Unmarshal([]byte(callStep.PayloadJSON), &tc); err != nil {
				return e.failTask(ctx, task, fmt.Sprintf("corrupt tool_call step %d: %v", stepIndex, err))
			}
			ap, err := e.store.GetApprovalForStep(ctx, task.ID, stepIndex)
			if err == nil {
				switch ap.Status {
				case store.ApprovalPending:
					if task.Status != store.TaskWaitingApproval {
						if uErr := e.store.UpdateTaskStatus(ctx, task.ID, store.TaskWaitingApproval); uErr != nil {
							return uErr
						}
						task.Status = store.TaskWaitingApproval
						e.emitTaskState(ctx, task, "")
					}
					return nil
				case store.ApprovalRejected, store.ApprovalExpired:
					resultJSON, _ := json.Marshal(map[string]any{
						"rejected": true,
						"decision": ap.Status,
						"tool":     tc.Name,
					})
					if err := e.commitToolResultAndAdvance(ctx, task, stepIndex, string(resultJSON)); err != nil {
						return err
					}
					continue
				case store.ApprovalApproved:
					effectiveArgs := tc.Args
					if ap.EditedArgsJSON != nil && strings.TrimSpace(*ap.EditedArgsJSON) != "" {
						edited := map[string]any{}
						if err := json.Unmarshal([]byte(*ap.EditedArgsJSON), &edited); err != nil {
							return e.failTask(ctx, task, fmt.Sprintf("invalid edited args: %v", err))
						}
						effectiveArgs = edited
					}
					done, err := e.evaluateAndExecuteTool(ctx, task, bot, stepIndex, tc.Name, effectiveArgs, true)
					if err != nil {
						return e.failTask(ctx, task, err.Error())
					}
					if !done {
						return nil
					}
					continue
				}
			} else if !errors.Is(err, store.ErrNotFound) {
				return e.failTask(ctx, task, err.Error())
			}

			// No approval record yet: re-evaluate through policy + idempotency key (may cache-hit or create ASK).
			done, err := e.evaluateAndExecuteTool(ctx, task, bot, stepIndex, tc.Name, tc.Args, false)
			if err != nil {
				return e.failTask(ctx, task, err.Error())
			}
			if !done {
				return nil
			}
			continue
		}

		// Recovery case 3: LLM step already committed without a tool_call (final response) or incomplete.
		if llmStep != nil {
			var resp LLMResponse
			if err := json.Unmarshal([]byte(llmStep.PayloadJSON), &resp); err != nil {
				return e.failTask(ctx, task, fmt.Sprintf("corrupt llm step %d: %v", stepIndex, err))
			}
			if resp.ToolCall == nil {
				return e.completeTaskWithText(ctx, task, stepIndex, resp.Text)
			}
			callJSON, err := json.Marshal(resp.ToolCall)
			if err != nil {
				return e.failTask(ctx, task, err.Error())
			}
			if err := e.recordStepAndEmit(ctx, task, stepIndex, store.StepToolCall, string(callJSON)); err != nil {
				return err
			}
			done, err := e.evaluateAndExecuteTool(ctx, task, bot, stepIndex, resp.ToolCall.Name, resp.ToolCall.Args, false)
			if err != nil {
				return e.failTask(ctx, task, err.Error())
			}
			if !done {
				return nil
			}
			continue
		}

		// Fresh step: check budgets before calling LLM.
		if task.StepCount >= task.MaxSteps {
			return e.failTask(ctx, task, fmt.Sprintf("step budget exceeded (%d/%d)", task.StepCount, task.MaxSteps))
		}
		if task.CostUSD >= task.MaxCostUSD {
			return e.failTask(ctx, task, fmt.Sprintf("cost budget exceeded ($%.4f/$%.4f)", task.CostUSD, task.MaxCostUSD))
		}

		// Drain any mid-run steering messages submitted by the user while this task was running.
		if steerLines := e.drainSteer(task.ID); len(steerLines) > 0 {
			steerText := e.scrub("[mid-run steer] " + strings.Join(steerLines, "\n"))
			_, _ = e.store.InsertMessage(ctx, &store.Message{
				ThreadID: task.ThreadID,
				BotID:    task.BotID,
				TaskID:   task.ID,
				Role:     "user",
				Content:  steerText,
			})
			_, _ = e.store.AppendEvent(ctx, "task.steered", task.ThreadID, map[string]any{
				"task_id": task.ID,
				"text":    steerText,
			})
		}

		msgs, err := e.store.ListMessages(ctx, task.ThreadID, 100)
		if err != nil {
			return e.failTask(ctx, task, err.Error())
		}
		var mems []store.Memory
		if gMems, mErr := e.store.ListMemories(ctx, "global"); mErr == nil {
			mems = append(mems, gMems...)
		}
		if bot.ID != "global" {
			if bMems, mErr := e.store.ListMemories(ctx, bot.ID); mErr == nil {
				mems = append(mems, bMems...)
			}
		}
		resp, err := e.llm.Complete(ctx, LLMRequest{
			Bot:      bot,
			Task:     task,
			Messages: msgs,
			Steps:    steps,
			Tools:    e.registry.DescriptorsForTask(revealedToolsFromSteps(steps)),
			Memories: mems,
		})
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return e.failTask(ctx, task, fmt.Sprintf("llm error: %v", err))
		}

		task.TokensUsed += resp.TokensUsed
		task.CostUSD += resp.CostUSD
		if err := e.store.UpdateTaskProgress(ctx, task.ID, stepIndex, task.TokensUsed, task.CostUSD); err != nil {
			return err
		}

		llmPayload, _ := json.Marshal(resp)
		if err := e.recordStepAndEmit(ctx, task, stepIndex, store.StepLLM, string(llmPayload)); err != nil {
			return err
		}

		if resp.ToolCall == nil {
			return e.completeTaskWithText(ctx, task, stepIndex, resp.Text)
		}

		resp.ToolCall.Args = e.repairToolCallArgs(resp.ToolCall.Name, resp.ToolCall.Args)
		callPayload, _ := json.Marshal(resp.ToolCall)
		if err := e.recordStepAndEmit(ctx, task, stepIndex, store.StepToolCall, string(callPayload)); err != nil {
			return err
		}

		done, err := e.evaluateAndExecuteTool(ctx, task, bot, stepIndex, resp.ToolCall.Name, resp.ToolCall.Args, false)
		if err != nil {
			return e.failTask(ctx, task, err.Error())
		}
		if !done {
			return nil
		}
	}
}

func (e *Engine) repairToolCallArgs(toolName string, args map[string]any) map[string]any {
	if len(args) == 0 {
		return args
	}
	tool, ok := e.registry.Get(toolName)
	if !ok {
		return args
	}
	sp, ok := tool.(SchemaProvider)
	if !ok {
		return args
	}
	fixed, paths := RepairToolArgs(args, sp.InputSchema())
	if len(paths) > 0 {
		if e.logger != nil {
			e.logger.Debug("repaired json-string tool args", "tool", toolName, "paths", paths)
		}
		return fixed
	}
	return args
}

// evaluateAndExecuteTool returns (true, nil) when the step completed and the loop should continue,
// or (false, nil) when the task is parked waiting for approval.
func (e *Engine) evaluateAndExecuteTool(
	ctx context.Context,
	task *store.Task,
	bot *store.Bot,
	stepIndex int,
	toolName string,
	args map[string]any,
	hasApprovedGrant bool,
) (bool, error) {
	if args == nil {
		args = map[string]any{}
	}
	args = e.repairToolCallArgs(toolName, args)
	canonArgs, err := policy.CanonicalJSON(args)
	if err != nil {
		return false, fmt.Errorf("canonicalize args: %w", err)
	}
	idemKey := policy.ComputeIdempotencyKey(task.ID, stepIndex, toolName, canonArgs)

	var cached *store.IdempotencyRecord
	if rec, err := e.store.GetIdempotencyKey(ctx, idemKey); err == nil {
		cached = rec
	} else if !errors.Is(err, store.ErrNotFound) {
		return false, err
	}

	tool, exists := e.registry.Get(toolName)
	var meta policy.ToolMeta
	if exists {
		meta = tool.Meta()
	} else {
		meta = policy.ToolMeta{Name: toolName, DefaultAction: policy.DecisionBlock}
	}

	eval := policy.Evaluate(policy.EvaluationInput{
		Task:             task,
		Bot:              bot,
		Tool:             meta,
		Args:             args,
		CanonicalArgs:    canonArgs,
		CachedResult:     cached,
		HasApprovedGrant: hasApprovedGrant,
		ReadOnlyOnly:     e.isReadOnlyTask(task.ID),
		ApprovalMode:     e.ApprovalMode(),
	})

	switch eval.Decision {
	case policy.DecisionCached:
		if err := e.commitToolResultAndAdvance(ctx, task, stepIndex, eval.CachedResultJSON); err != nil {
			return false, err
		}
		return true, nil

	case policy.DecisionBlock:
		resJSON, _ := json.Marshal(map[string]any{
			"blocked": true,
			"tool":    toolName,
			"reason":  eval.Reason,
		})
		if err := e.commitToolResultAndAdvance(ctx, task, stepIndex, string(resJSON)); err != nil {
			return false, err
		}
		return true, nil

	case policy.DecisionAsk:
		var diffStat string
		e.mu.Lock()
		dp := e.diffProvider
		e.mu.Unlock()
		if dp != nil {
			diffStat = strings.TrimSpace(dp(ctx, bot, toolName, args))
		}
		diffOrPayload := diffStat
		if diffOrPayload == "" {
			diffOrPayload = canonArgs
		}
		userGoal := task.ThreadID
		if msgs, mErr := e.store.ListMessages(ctx, task.ThreadID, 50); mErr == nil {
			for i := len(msgs) - 1; i >= 0; i-- {
				if msgs[i].Role == "user" && strings.TrimSpace(msgs[i].Content) != "" {
					userGoal = msgs[i].Content
					break
				}
			}
		}

		var verdict, note *string
		if eval.NeedsAutoReview && e.reviewer != nil {
			rev, revErr := e.reviewer.Review(ctx, policy.ReviewRequest{
				UserGoal:         userGoal,
				CustomRules:      bot.PolicyRulesJSON,
				ProposedToolCall: toolName,
				Args:             args,
				DiffOrPayload:    diffOrPayload,
				Tainted:          task.Tainted,
			})
			if revErr == nil && (rev.Verdict == "PASS" || rev.Verdict == "WARN" || rev.Verdict == "BLOCK") {
				v := rev.Verdict
				n := rev.Note
				verdict = &v
				note = &n
			}
		}
		ap, err := e.store.CreateApproval(ctx, &store.Approval{
			TaskID:        task.ID,
			StepIndex:     stepIndex,
			ToolName:      toolName,
			ArgsJSON:      canonArgs,
			Tainted:       task.Tainted,
			ReviewVerdict: verdict,
			ReviewNote:    note,
			Status:        store.ApprovalPending,
			ExpiresAt:     time.Now().UTC().Add(24 * time.Hour),
		})
		if err != nil {
			return false, err
		}
		if err := e.store.UpdateTaskStatus(ctx, task.ID, store.TaskWaitingApproval); err != nil {
			return false, err
		}
		task.Status = store.TaskWaitingApproval
		evPayload := map[string]any{
			"approval_id":    ap.ID,
			"task_id":        task.ID,
			"bot_id":         task.BotID,
			"thread_id":      task.ThreadID,
			"step_index":     stepIndex,
			"tool_name":      ap.ToolName,
			"args":           args,
			"tainted":        ap.Tainted,
			"review_verdict": ap.ReviewVerdict,
			"review_note":    ap.ReviewNote,
			"reason":         eval.Reason,
			"expires_at":     ap.ExpiresAt.UTC().Format(time.RFC3339Nano),
		}
		if diffStat != "" {
			evPayload["diff_stat"] = diffStat
		}
		_, _ = e.store.AppendEvent(ctx, "approval.request", task.ThreadID, evPayload)
		e.emitTaskState(ctx, task, "")
		return false, nil

	case policy.DecisionAllow:
		if !exists {
			resJSON, _ := json.Marshal(map[string]any{"error": fmt.Sprintf("unknown tool %q", toolName)})
			if err := e.commitToolResultAndAdvance(ctx, task, stepIndex, string(resJSON)); err != nil {
				return false, err
			}
			return true, nil
		}

		existing, acquired, err := e.store.AcquireIdempotencyKey(ctx, idemKey)
		if err != nil {
			return false, err
		}
		if !acquired {
			if existing != nil && existing.Status == store.IdempotencyDone {
				resJSON := "{}"
				if existing.ResultJSON != nil {
					resJSON = *existing.ResultJSON
				}
				if err := e.commitToolResultAndAdvance(ctx, task, stepIndex, resJSON); err != nil {
					return false, err
				}
				return true, nil
			}
			return false, fmt.Errorf("idempotency key %s is already in_flight; refusing duplicate execution", idemKey)
		}

		out, execErr := tool.Execute(ContextWithTask(ctx, task), bot, args)
		if meta.UntrustedSource || out.Untrusted {
			if err := e.store.MarkTaskTainted(ctx, task.ID); err != nil {
				return false, err
			}
			task.Tainted = true
			if out.Data != nil {
				if clean, ok := policy.SanitizeUntrustedData(out.Data, 16000).(map[string]any); ok {
					out.Data = clean
				}
			}
		}

		if execErr != nil {
			errPayload := map[string]any{
				"error":     execErr.Error(),
				"tool":      toolName,
				"untrusted": meta.UntrustedSource || out.Untrusted,
			}
			if out.Data != nil {
				errPayload["data"] = out.Data
			}
			b, _ := json.Marshal(errPayload)
			scrubbedErr := e.scrub(string(b))
			_ = e.store.FailIdempotencyKey(ctx, idemKey, scrubbedErr)
			if err := e.commitToolResultAndAdvance(ctx, task, stepIndex, scrubbedErr); err != nil {
				return false, err
			}
			return true, nil
		}

		resultPayload := map[string]any{
			"tool":      toolName,
			"data":      out.Data,
			"untrusted": meta.UntrustedSource || out.Untrusted,
		}
		resBytes, _ := json.Marshal(resultPayload)
		resJSON := e.scrub(string(resBytes))
		if err := e.store.CompleteIdempotencyKey(ctx, idemKey, resJSON); err != nil {
			return false, err
		}
		if err := e.commitToolResultAndAdvance(ctx, task, stepIndex, resJSON); err != nil {
			return false, err
		}
		if out.RequestTakeover {
			if err := e.store.UpdateTaskStatus(ctx, task.ID, store.TaskWaitingTakeover); err != nil {
				return false, err
			}
			task.Status = store.TaskWaitingTakeover
			_, _ = e.store.AppendEvent(ctx, "takeover.request", task.ThreadID, map[string]any{
				"task_id":   task.ID,
				"bot_id":    task.BotID,
				"thread_id": task.ThreadID,
				"reason":    out.TakeoverReason,
				"url":       out.TakeoverURL,
			})
			if out.SecretFormID != "" {
				// Metadata ONLY — zero secret values ever enter events or SQLite.
				_, _ = e.store.AppendEvent(ctx, "secret.form", task.ThreadID, map[string]any{
					"form_id": out.SecretFormID,
					"task_id": task.ID,
					"label":   out.SecretFormLabel,
					"fields":  out.SecretFormFields,
				})
			}
			e.emitTaskState(ctx, task, "")
			return false, nil
		}
		return true, nil
	}

	return false, fmt.Errorf("unhandled policy decision %q", eval.Decision)
}

func (e *Engine) completeTaskWithText(ctx context.Context, task *store.Task, stepIndex int, text string) error {
	text = e.scrub(text)
	if _, err := e.store.InsertMessage(ctx, &store.Message{
		ThreadID: task.ThreadID,
		BotID:    task.BotID,
		TaskID:   task.ID,
		Role:     "assistant",
		Content:  text,
	}); err != nil {
		return err
	}
	_, _ = e.store.AppendEvent(ctx, "chat.chunk", task.ThreadID, map[string]any{
		"thread_id": task.ThreadID,
		"bot_id":    task.BotID,
		"task_id":   task.ID,
		"text":      text,
		"done":      true,
	})
	next := stepIndex + 1
	if err := e.store.UpdateTaskProgress(ctx, task.ID, next, task.TokensUsed, task.CostUSD); err != nil {
		return err
	}
	if err := e.store.UpdateTaskStatus(ctx, task.ID, store.TaskCompleted); err != nil {
		return err
	}
	task.StepCount = next
	task.Status = store.TaskCompleted
	e.emitTaskState(ctx, task, "")
	return nil
}

func (e *Engine) commitToolResultAndAdvance(ctx context.Context, task *store.Task, stepIndex int, resultJSON string) error {
	if err := e.recordStepAndEmit(ctx, task, stepIndex, store.StepToolResult, resultJSON); err != nil {
		return err
	}
	next := stepIndex + 1
	if err := e.store.UpdateTaskProgress(ctx, task.ID, next, task.TokensUsed, task.CostUSD); err != nil {
		return err
	}
	task.StepCount = next
	e.emitTaskState(ctx, task, "")
	return nil
}

func (e *Engine) recordStepAndEmit(ctx context.Context, task *store.Task, stepIndex int, kind, payloadJSON string) error {
	if err := e.store.RecordStep(ctx, store.TaskStep{
		TaskID:      task.ID,
		StepIndex:   stepIndex,
		Kind:        kind,
		PayloadJSON: payloadJSON,
	}); err != nil {
		return err
	}
	var payloadObj any
	if err := json.Unmarshal([]byte(payloadJSON), &payloadObj); err != nil {
		payloadObj = map[string]any{"raw": payloadJSON}
	}
	_, _ = e.store.AppendEvent(ctx, "step.event", task.ThreadID, map[string]any{
		"task_id":    task.ID,
		"thread_id":  task.ThreadID,
		"step_index": stepIndex,
		"kind":       kind,
		"payload":    payloadObj,
	})
	return nil
}

func (e *Engine) failTask(ctx context.Context, task *store.Task, reason string) error {
	_ = e.store.UpdateTaskStatus(ctx, task.ID, store.TaskFailed)
	task.Status = store.TaskFailed
	e.clearReadOnlyTask(task.ID)
	e.emitTaskState(ctx, task, reason)
	return errors.New(reason)
}

func (e *Engine) emitTaskState(ctx context.Context, task *store.Task, errMsg string) {
	payload := map[string]any{
		"task_id":     task.ID,
		"bot_id":      task.BotID,
		"thread_id":   task.ThreadID,
		"status":      task.Status,
		"tainted":     task.Tainted,
		"step_count":  task.StepCount,
		"max_steps":   task.MaxSteps,
		"tokens_used": task.TokensUsed,
		"cost_usd":    task.CostUSD,
	}
	if errMsg != "" {
		payload["error"] = errMsg
	}
	_, _ = e.store.AppendEvent(ctx, "task.state", task.ThreadID, payload)
}
