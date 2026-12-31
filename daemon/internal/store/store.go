package store

import (
	"context"
	"database/sql"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	_ "modernc.org/sqlite"
)

//go:embed migrations/*.sql
var migrationsFS embed.FS

var (
	ErrNotFound        = errors.New("store: not found")
	ErrApprovalClosed  = errors.New("store: approval is not pending")
	ErrApprovalExpired = errors.New("store: approval expired")
)

const DefaultBotID = "bot-default"

type Store struct {
	db     *sql.DB
	isMem  bool
	dbPath string

	subMu  sync.RWMutex
	nextID atomic.Uint64
	subs   map[uint64]chan Event
}

func Open(ctx context.Context, dbPath string) (*Store, error) {
	isMem := dbPath == ":memory:"
	var dsn string
	var absPath string

	if isMem {
		dsn = fmt.Sprintf("file:mem_%s?mode=memory&cache=shared&_pragma=busy_timeout(5000)&_pragma=foreign_keys(ON)", uuid.NewString())
	} else {
		var err error
		absPath, err = filepath.Abs(dbPath)
		if err != nil {
			return nil, fmt.Errorf("resolve db path: %w", err)
		}
		if err := os.MkdirAll(filepath.Dir(absPath), 0o750); err != nil {
			return nil, fmt.Errorf("create db dir: %w", err)
		}
		dsn = fmt.Sprintf("file:%s?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=foreign_keys(ON)&_pragma=synchronous(NORMAL)", absPath)
	}

	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("open sqlite: %w", err)
	}
	// Serialize writes cleanly across goroutines while WAL allows concurrent readers.
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)

	if err := db.PingContext(ctx); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("ping sqlite: %w", err)
	}

	if _, err := db.ExecContext(ctx, "PRAGMA busy_timeout = 5000;"); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("set busy_timeout: %w", err)
	}
	if _, err := db.ExecContext(ctx, "PRAGMA foreign_keys = ON;"); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("set foreign_keys: %w", err)
	}
	if !isMem {
		var mode string
		if err := db.QueryRowContext(ctx, "PRAGMA journal_mode = WAL;").Scan(&mode); err != nil {
			_ = db.Close()
			return nil, fmt.Errorf("set journal_mode=WAL: %w", err)
		}
		if !strings.EqualFold(mode, "wal") {
			_ = db.Close()
			return nil, fmt.Errorf("expected journal_mode=wal, got %q", mode)
		}
	}

	s := &Store{
		db:     db,
		isMem:  isMem,
		dbPath: absPath,
		subs:   make(map[uint64]chan Event),
	}

	if err := s.migrate(ctx); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("migrate: %w", err)
	}
	return s, nil
}

func (s *Store) Close() error {
	s.subMu.Lock()
	for id, ch := range s.subs {
		close(ch)
		delete(s.subs, id)
	}
	s.subMu.Unlock()
	return s.db.Close()
}

func (s *Store) DB() *sql.DB {
	return s.db
}

func (s *Store) JournalMode(ctx context.Context) (string, error) {
	var mode string
	err := s.db.QueryRowContext(ctx, "PRAGMA journal_mode;").Scan(&mode)
	return strings.ToLower(mode), err
}

func (s *Store) Subscribe() (uint64, <-chan Event, func()) {
	id := s.nextID.Add(1)
	ch := make(chan Event, 256)
	s.subMu.Lock()
	s.subs[id] = ch
	s.subMu.Unlock()

	var once sync.Once
	unsub := func() {
		once.Do(func() {
			s.subMu.Lock()
			if c, ok := s.subs[id]; ok {
				delete(s.subs, id)
				close(c)
			}
			s.subMu.Unlock()
		})
	}
	return id, ch, unsub
}

func (s *Store) broadcast(ev Event) {
	s.subMu.RLock()
	defer s.subMu.RUnlock()
	for _, ch := range s.subs {
		select {
		case ch <- ev:
		default:
		}
	}
}

func (s *Store) migrate(ctx context.Context) error {
	if _, err := s.db.ExecContext(ctx, `
		CREATE TABLE IF NOT EXISTS schema_migrations (
			version TEXT PRIMARY KEY,
			applied_at DATETIME DEFAULT CURRENT_TIMESTAMP
		);
	`); err != nil {
		return fmt.Errorf("create schema_migrations: %w", err)
	}

	entries, err := fs.ReadDir(migrationsFS, "migrations")
	if err != nil {
		return fmt.Errorf("read migrations dir: %w", err)
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].Name() < entries[j].Name() })

	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".sql") {
			continue
		}
		version := e.Name()
		var exists int
		err := s.db.QueryRowContext(ctx, "SELECT 1 FROM schema_migrations WHERE version = ?", version).Scan(&exists)
		if err == nil {
			continue
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("check migration %s: %w", version, err)
		}

		body, err := migrationsFS.ReadFile("migrations/" + version)
		if err != nil {
			return fmt.Errorf("read migration %s: %w", version, err)
		}

		tx, err := s.db.BeginTx(ctx, nil)
		if err != nil {
			return fmt.Errorf("begin migration %s: %w", version, err)
		}
		if _, err := tx.ExecContext(ctx, string(body)); err != nil {
			_ = tx.Rollback()
			return fmt.Errorf("exec migration %s: %w", version, err)
		}
		if _, err := tx.ExecContext(ctx, "INSERT INTO schema_migrations (version) VALUES (?)", version); err != nil {
			_ = tx.Rollback()
			return fmt.Errorf("record migration %s: %w", version, err)
		}
		if err := tx.Commit(); err != nil {
			return fmt.Errorf("commit migration %s: %w", version, err)
		}
	}
	return nil
}

func formatTime(t time.Time) string {
	return t.UTC().Format(time.RFC3339Nano)
}

func parseTime(raw any) time.Time {
	switch v := raw.(type) {
	case time.Time:
		return v.UTC()
	case string:
		return parseTimeString(v)
	case []byte:
		return parseTimeString(string(v))
	default:
		return time.Time{}
	}
}

func parseTimeString(s string) time.Time {
	s = strings.TrimSpace(s)
	layouts := []string{
		time.RFC3339Nano,
		time.RFC3339,
		"2006-01-02 15:04:05.999999999-07:00",
		"2006-01-02 15:04:05",
	}
	for _, layout := range layouts {
		if t, err := time.Parse(layout, s); err == nil {
			return t.UTC()
		}
	}
	return time.Time{}
}

func boolToInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

// --- Bots ---

func (s *Store) EnsureDefaultBot(ctx context.Context, workspaceRoot string) (*Bot, error) {
	bot, err := s.GetBot(ctx, DefaultBotID)
	if err == nil {
		if err := os.MkdirAll(bot.WorkspacePath, 0o750); err != nil {
			return nil, fmt.Errorf("ensure default bot workspace: %w", err)
		}
		return bot, nil
	}
	if !errors.Is(err, ErrNotFound) {
		return nil, err
	}

	ws := filepath.Join(workspaceRoot, DefaultBotID)
	if err := os.MkdirAll(ws, 0o750); err != nil {
		return nil, fmt.Errorf("create default bot workspace: %w", err)
	}
	allowed, _ := json.Marshal([]string{
		"sandbox.exec", "sandbox.exec_net", "workspace.read", "workspace.write",
		"git.clone", "git.push", "github.create_pr",
		"gmail.read", "gmail.send", "gmail.trash",
		"delegate.cli",
		"browser.open", "browser.snapshot", "browser.interact", "browser.collect", "browser.handoff", "browser.replay_skill",
		"web.read", "desktop.*",
		"bot.handoff", "memory.get", "memory.set", "memory.delete",
		"tools.search", "mcp.*",
	})
	rules, _ := json.Marshal([]map[string]any{})
	bot = &Bot{
		ID:               DefaultBotID,
		Name:             "Locus Default",
		SystemPrompt:     loadSoul("locus.md", "You are Locus, a zero-trust autonomous engineering assistant."),
		Model:            "demo",
		AllowedToolsJSON: string(allowed),
		PolicyRulesJSON:  string(rules),
		WorkspacePath:    ws,
	}
	return s.CreateBot(ctx, bot)
}

func (s *Store) CreateBot(ctx context.Context, bot *Bot) (*Bot, error) {
	if bot.ID == "" {
		bot.ID = "bot-" + uuid.NewString()
	}
	if bot.AllowedToolsJSON == "" {
		bot.AllowedToolsJSON = "[]"
	}
	if bot.PolicyRulesJSON == "" {
		bot.PolicyRulesJSON = "[]"
	}
	if bot.WorkspacePath != "" {
		if err := os.MkdirAll(bot.WorkspacePath, 0o750); err != nil {
			return nil, fmt.Errorf("create bot workspace: %w", err)
		}
	}
	now := time.Now().UTC()
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO bots (id, name, system_prompt, model, allowed_tools_json, policy_rules_json, workspace_path, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?)
	`, bot.ID, bot.Name, bot.SystemPrompt, bot.Model, bot.AllowedToolsJSON, bot.PolicyRulesJSON, bot.WorkspacePath, formatTime(now))
	if err != nil {
		return nil, fmt.Errorf("insert bot: %w", err)
	}
	bot.CreatedAt = now
	return bot, nil
}

func (s *Store) GetBot(ctx context.Context, id string) (*Bot, error) {
	var b Bot
	var created any
	err := s.db.QueryRowContext(ctx, `
		SELECT id, name, system_prompt, model, allowed_tools_json, policy_rules_json, workspace_path, created_at
		FROM bots WHERE id = ?
	`, id).Scan(&b.ID, &b.Name, &b.SystemPrompt, &b.Model, &b.AllowedToolsJSON, &b.PolicyRulesJSON, &b.WorkspacePath, &created)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("get bot: %w", err)
	}
	b.CreatedAt = parseTime(created)
	return &b, nil
}

func (s *Store) ListBots(ctx context.Context) ([]Bot, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, name, system_prompt, model, allowed_tools_json, policy_rules_json, workspace_path, created_at
		FROM bots ORDER BY created_at ASC
	`)
	if err != nil {
		return nil, fmt.Errorf("list bots: %w", err)
	}
	defer rows.Close()

	var out []Bot
	for rows.Next() {
		var b Bot
		var created any
		if err := rows.Scan(&b.ID, &b.Name, &b.SystemPrompt, &b.Model, &b.AllowedToolsJSON, &b.PolicyRulesJSON, &b.WorkspacePath, &created); err != nil {
			return nil, fmt.Errorf("scan bot: %w", err)
		}
		b.CreatedAt = parseTime(created)
		out = append(out, b)
	}
	return out, rows.Err()
}

func (s *Store) UpdateBotPolicyRules(ctx context.Context, botID, rulesJSON string) error {
	res, err := s.db.ExecContext(ctx, `UPDATE bots SET policy_rules_json = ? WHERE id = ?`, rulesJSON, botID)
	if err != nil {
		return fmt.Errorf("update bot policy rules: %w", err)
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

// --- Tasks ---

func (s *Store) CreateTask(ctx context.Context, task *Task) (*Task, error) {
	if task.ID == "" {
		task.ID = "task-" + uuid.NewString()
	}
	if task.Status == "" {
		task.Status = TaskQueued
	}
	if task.MaxSteps <= 0 {
		task.MaxSteps = 25
	}
	if task.MaxCostUSD <= 0 {
		task.MaxCostUSD = 1.0
	}
	now := time.Now().UTC()
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO tasks (id, bot_id, thread_id, status, tainted, step_count, max_steps, tokens_used, cost_usd, max_cost_usd, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`, task.ID, task.BotID, task.ThreadID, task.Status, boolToInt(task.Tainted), task.StepCount, task.MaxSteps, task.TokensUsed, task.CostUSD, task.MaxCostUSD, formatTime(now), formatTime(now))
	if err != nil {
		return nil, fmt.Errorf("insert task: %w", err)
	}
	task.CreatedAt = now
	task.UpdatedAt = now
	return task, nil
}

func (s *Store) GetTask(ctx context.Context, id string) (*Task, error) {
	var t Task
	var tainted int
	var created, updated any
	err := s.db.QueryRowContext(ctx, `
		SELECT id, bot_id, thread_id, status, tainted, step_count, max_steps, tokens_used, cost_usd, max_cost_usd, created_at, updated_at
		FROM tasks WHERE id = ?
	`, id).Scan(&t.ID, &t.BotID, &t.ThreadID, &t.Status, &tainted, &t.StepCount, &t.MaxSteps, &t.TokensUsed, &t.CostUSD, &t.MaxCostUSD, &created, &updated)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("get task: %w", err)
	}
	t.Tainted = tainted != 0
	t.CreatedAt = parseTime(created)
	t.UpdatedAt = parseTime(updated)
	return &t, nil
}

func (s *Store) ListTasks(ctx context.Context, threadID string, statuses ...string) ([]Task, error) {
	var where []string
	var args []any
	if threadID != "" {
		where = append(where, "thread_id = ?")
		args = append(args, threadID)
	}
	if len(statuses) > 0 {
		ph := make([]string, len(statuses))
		for i, st := range statuses {
			ph[i] = "?"
			args = append(args, st)
		}
		where = append(where, "status IN ("+strings.Join(ph, ",")+")")
	}
	q := `SELECT id, bot_id, thread_id, status, tainted, step_count, max_steps, tokens_used, cost_usd, max_cost_usd, created_at, updated_at FROM tasks`
	if len(where) > 0 {
		q += " WHERE " + strings.Join(where, " AND ")
	}
	q += " ORDER BY created_at ASC"

	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("list tasks: %w", err)
	}
	defer rows.Close()

	var out []Task
	for rows.Next() {
		var t Task
		var tainted int
		var created, updated any
		if err := rows.Scan(&t.ID, &t.BotID, &t.ThreadID, &t.Status, &tainted, &t.StepCount, &t.MaxSteps, &t.TokensUsed, &t.CostUSD, &t.MaxCostUSD, &created, &updated); err != nil {
			return nil, fmt.Errorf("scan task: %w", err)
		}
		t.Tainted = tainted != 0
		t.CreatedAt = parseTime(created)
		t.UpdatedAt = parseTime(updated)
		out = append(out, t)
	}
	return out, rows.Err()
}

func (s *Store) UpdateTaskStatus(ctx context.Context, taskID, status string) error {
	res, err := s.db.ExecContext(ctx, `UPDATE tasks SET status = ?, updated_at = ? WHERE id = ?`, status, formatTime(time.Now()), taskID)
	if err != nil {
		return fmt.Errorf("update task status: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *Store) UpdateTaskProgress(ctx context.Context, taskID string, stepCount, tokensUsed int, costUSD float64) error {
	res, err := s.db.ExecContext(ctx, `
		UPDATE tasks SET step_count = ?, tokens_used = ?, cost_usd = ?, updated_at = ? WHERE id = ?
	`, stepCount, tokensUsed, costUSD, formatTime(time.Now()), taskID)
	if err != nil {
		return fmt.Errorf("update task progress: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *Store) MarkTaskTainted(ctx context.Context, taskID string) error {
	res, err := s.db.ExecContext(ctx, `UPDATE tasks SET tainted = 1, updated_at = ? WHERE id = ?`, formatTime(time.Now()), taskID)
	if err != nil {
		return fmt.Errorf("mark task tainted: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// --- Task Steps ---

func (s *Store) RecordStep(ctx context.Context, step TaskStep) error {
	if step.ID == "" {
		step.ID = "step-" + uuid.NewString()
	}
	now := time.Now().UTC()
	_, err := s.db.ExecContext(ctx, `
		INSERT OR IGNORE INTO task_steps (id, task_id, step_index, kind, payload_json, created_at)
		VALUES (?, ?, ?, ?, ?, ?)
	`, step.ID, step.TaskID, step.StepIndex, step.Kind, step.PayloadJSON, formatTime(now))
	if err != nil {
		return fmt.Errorf("record step: %w", err)
	}
	return nil
}

func (s *Store) ListTaskSteps(ctx context.Context, taskID string) ([]TaskStep, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, task_id, step_index, kind, payload_json, created_at
		FROM task_steps WHERE task_id = ?
		ORDER BY step_index ASC, CASE kind WHEN 'llm' THEN 0 WHEN 'tool_call' THEN 1 ELSE 2 END ASC
	`, taskID)
	if err != nil {
		return nil, fmt.Errorf("list task steps: %w", err)
	}
	defer rows.Close()

	var out []TaskStep
	for rows.Next() {
		var st TaskStep
		var created any
		if err := rows.Scan(&st.ID, &st.TaskID, &st.StepIndex, &st.Kind, &st.PayloadJSON, &created); err != nil {
			return nil, fmt.Errorf("scan task step: %w", err)
		}
		st.CreatedAt = parseTime(created)
		out = append(out, st)
	}
	return out, rows.Err()
}

// --- Approvals ---

func (s *Store) CreateApproval(ctx context.Context, ap *Approval) (*Approval, error) {
	if ap.ID == "" {
		ap.ID = "appr-" + uuid.NewString()
	}
	if ap.Status == "" {
		ap.Status = ApprovalPending
	}
	if ap.ExpiresAt.IsZero() {
		ap.ExpiresAt = time.Now().UTC().Add(24 * time.Hour)
	}
	now := time.Now().UTC()
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO approvals (id, task_id, step_index, tool_name, args_json, tainted, review_verdict, review_note, status, decision, edited_args_json, expires_at, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`, ap.ID, ap.TaskID, ap.StepIndex, ap.ToolName, ap.ArgsJSON, boolToInt(ap.Tainted), ap.ReviewVerdict, ap.ReviewNote, ap.Status, ap.Decision, ap.EditedArgsJSON, formatTime(ap.ExpiresAt), formatTime(now))
	if err != nil {
		return nil, fmt.Errorf("create approval: %w", err)
	}
	ap.CreatedAt = now
	return ap, nil
}

func scanApproval(sc interface{ Scan(...any) error }) (*Approval, error) {
	var ap Approval
	var tainted int
	var verdict, note, decision, edited sql.NullString
	var expires, created any
	if err := sc.Scan(&ap.ID, &ap.TaskID, &ap.StepIndex, &ap.ToolName, &ap.ArgsJSON, &tainted, &verdict, &note, &ap.Status, &decision, &edited, &expires, &created); err != nil {
		return nil, err
	}
	ap.Tainted = tainted != 0
	if verdict.Valid {
		v := verdict.String
		ap.ReviewVerdict = &v
	}
	if note.Valid {
		v := note.String
		ap.ReviewNote = &v
	}
	if decision.Valid {
		v := decision.String
		ap.Decision = &v
	}
	if edited.Valid {
		v := edited.String
		ap.EditedArgsJSON = &v
	}
	ap.ExpiresAt = parseTime(expires)
	ap.CreatedAt = parseTime(created)
	return &ap, nil
}

const approvalSelectCols = `id, task_id, step_index, tool_name, args_json, tainted, review_verdict, review_note, status, decision, edited_args_json, expires_at, created_at`

func (s *Store) GetApproval(ctx context.Context, id string) (*Approval, error) {
	ap, err := scanApproval(s.db.QueryRowContext(ctx, `SELECT `+approvalSelectCols+` FROM approvals WHERE id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("get approval: %w", err)
	}
	return ap, nil
}

func (s *Store) GetApprovalForStep(ctx context.Context, taskID string, stepIndex int) (*Approval, error) {
	ap, err := scanApproval(s.db.QueryRowContext(ctx, `
		SELECT `+approvalSelectCols+` FROM approvals WHERE task_id = ? AND step_index = ? ORDER BY created_at DESC LIMIT 1
	`, taskID, stepIndex))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("get approval for step: %w", err)
	}
	return ap, nil
}

func (s *Store) ListPendingApprovals(ctx context.Context) ([]Approval, error) {
	return s.ListApprovals(ctx, ApprovalPending)
}

func (s *Store) ListApprovals(ctx context.Context, status string) ([]Approval, error) {
	q := `SELECT ` + approvalSelectCols + ` FROM approvals`
	var args []any
	if status != "" {
		q += ` WHERE status = ?`
		args = append(args, status)
	}
	q += ` ORDER BY created_at ASC`

	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("list approvals: %w", err)
	}
	defer rows.Close()

	var out []Approval
	for rows.Next() {
		ap, err := scanApproval(rows)
		if err != nil {
			return nil, fmt.Errorf("scan approval: %w", err)
		}
		out = append(out, *ap)
	}
	return out, rows.Err()
}

type ruleEntry struct {
	Tool       string `json:"tool"`
	Action     string `json:"action"`
	ArgPattern string `json:"arg_pattern,omitempty"`
}

func (s *Store) DecideApproval(ctx context.Context, approvalID, decision, editedArgsJSON string) (*Approval, error) {
	if decision != DecisionAllowOnce && decision != DecisionAlwaysAllow && decision != DecisionReject {
		return nil, fmt.Errorf("invalid approval decision %q", decision)
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("begin decide approval tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	ap, err := scanApproval(tx.QueryRowContext(ctx, `SELECT `+approvalSelectCols+` FROM approvals WHERE id = ?`, approvalID))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("load approval: %w", err)
	}
	if ap.Status != ApprovalPending {
		return nil, ErrApprovalClosed
	}

	now := time.Now().UTC()
	if !ap.ExpiresAt.IsZero() && now.After(ap.ExpiresAt) {
		if _, err := tx.ExecContext(ctx, `UPDATE approvals SET status = ? WHERE id = ?`, ApprovalExpired, approvalID); err != nil {
			return nil, fmt.Errorf("expire approval: %w", err)
		}
		if err := tx.Commit(); err != nil {
			return nil, err
		}
		return nil, ErrApprovalExpired
	}

	newStatus := ApprovalApproved
	if decision == DecisionReject {
		newStatus = ApprovalRejected
	}
	var editedArg any
	if editedArgsJSON != "" {
		editedArg = editedArgsJSON
	}

	if _, err := tx.ExecContext(ctx, `
		UPDATE approvals SET status = ?, decision = ?, edited_args_json = ? WHERE id = ?
	`, newStatus, decision, editedArg, approvalID); err != nil {
		return nil, fmt.Errorf("update approval: %w", err)
	}

	var botID string
	var rulesJSON string
	if err := tx.QueryRowContext(ctx, `
		SELECT t.bot_id, b.policy_rules_json
		FROM tasks t JOIN bots b ON b.id = t.bot_id
		WHERE t.id = ?
	`, ap.TaskID).Scan(&botID, &rulesJSON); err != nil {
		return nil, fmt.Errorf("load task bot: %w", err)
	}

	if decision == DecisionAlwaysAllow {
		var rules []ruleEntry
		if strings.TrimSpace(rulesJSON) != "" {
			if err := json.Unmarshal([]byte(rulesJSON), &rules); err != nil {
				return nil, fmt.Errorf("parse bot policy_rules_json: %w", err)
			}
		}
		found := false
		for i := range rules {
			if rules[i].Tool == ap.ToolName && rules[i].ArgPattern == "" {
				rules[i].Action = DecisionAlwaysAllow
				found = true
				break
			}
		}
		if !found {
			rules = append(rules, ruleEntry{Tool: ap.ToolName, Action: DecisionAlwaysAllow})
		}
		updated, err := json.Marshal(rules)
		if err != nil {
			return nil, fmt.Errorf("marshal bot policy_rules_json: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `UPDATE bots SET policy_rules_json = ? WHERE id = ?`, string(updated), botID); err != nil {
			return nil, fmt.Errorf("update bot policy rules: %w", err)
		}
	}

	if decision == DecisionReject || editedArgsJSON != "" {
		memVal, _ := json.Marshal(map[string]any{
			"approval_id": ap.ID,
			"tool_name":   ap.ToolName,
			"decision":    decision,
			"orig_args":   ap.ArgsJSON,
			"edited_args": editedArgsJSON,
		})
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO memories (id, scope, category, key, value, source_task_id, updated_at)
			VALUES (?, ?, ?, ?, ?, ?, ?)
		`, "mem-"+uuid.NewString(), botID, MemoryCorrection, "approval:"+ap.ToolName, string(memVal), ap.TaskID, formatTime(now)); err != nil {
			return nil, fmt.Errorf("insert correction memory: %w", err)
		}
	}

	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("commit decide approval tx: %w", err)
	}

	ap.Status = newStatus
	ap.Decision = &decision
	if editedArgsJSON != "" {
		v := editedArgsJSON
		ap.EditedArgsJSON = &v
	}
	return ap, nil
}

// --- Idempotency Keys ---

func (s *Store) GetIdempotencyKey(ctx context.Context, key string) (*IdempotencyRecord, error) {
	var rec IdempotencyRecord
	var res sql.NullString
	var created any
	err := s.db.QueryRowContext(ctx, `
		SELECT key, status, result_json, created_at FROM idempotency_keys WHERE key = ?
	`, key).Scan(&rec.Key, &rec.Status, &res, &created)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("get idempotency key: %w", err)
	}
	if res.Valid {
		v := res.String
		rec.ResultJSON = &v
	}
	rec.CreatedAt = parseTime(created)
	return &rec, nil
}

// AcquireIdempotencyKey atomically claims key for execution.
// Returns (nil, true, nil) when caller acquired execution ownership.
// Returns (existing, false, nil) when key is already 'done' or 'in_flight'.
func (s *Store) AcquireIdempotencyKey(ctx context.Context, key string) (*IdempotencyRecord, bool, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, false, fmt.Errorf("begin acquire idempotency tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var rec IdempotencyRecord
	var res sql.NullString
	var created any
	err = tx.QueryRowContext(ctx, `
		SELECT key, status, result_json, created_at FROM idempotency_keys WHERE key = ?
	`, key).Scan(&rec.Key, &rec.Status, &res, &created)
	if err == nil {
		if res.Valid {
			v := res.String
			rec.ResultJSON = &v
		}
		rec.CreatedAt = parseTime(created)
		if rec.Status == IdempotencyDone || rec.Status == IdempotencyInFlight {
			return &rec, false, nil
		}
		// Failed keys may be retried when explicitly re-acquired.
		if _, err := tx.ExecContext(ctx, `UPDATE idempotency_keys SET status = ?, result_json = NULL, created_at = ? WHERE key = ?`, IdempotencyInFlight, formatTime(time.Now()), key); err != nil {
			return nil, false, fmt.Errorf("re-acquire idempotency key: %w", err)
		}
		if err := tx.Commit(); err != nil {
			return nil, false, err
		}
		return nil, true, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return nil, false, fmt.Errorf("query idempotency key: %w", err)
	}

	if _, err := tx.ExecContext(ctx, `
		INSERT INTO idempotency_keys (key, status, created_at) VALUES (?, ?, ?)
	`, key, IdempotencyInFlight, formatTime(time.Now())); err != nil {
		return nil, false, fmt.Errorf("insert idempotency key: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return nil, false, err
	}
	return nil, true, nil
}

func (s *Store) CompleteIdempotencyKey(ctx context.Context, key, resultJSON string) error {
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO idempotency_keys (key, status, result_json, created_at)
		VALUES (?, ?, ?, ?)
		ON CONFLICT(key) DO UPDATE SET status = excluded.status, result_json = excluded.result_json
	`, key, IdempotencyDone, resultJSON, formatTime(time.Now()))
	if err != nil {
		return fmt.Errorf("complete idempotency key: %w", err)
	}
	return nil
}

func (s *Store) FailIdempotencyKey(ctx context.Context, key, errJSON string) error {
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO idempotency_keys (key, status, result_json, created_at)
		VALUES (?, ?, ?, ?)
		ON CONFLICT(key) DO UPDATE SET status = excluded.status, result_json = excluded.result_json
	`, key, IdempotencyFailed, errJSON, formatTime(time.Now()))
	if err != nil {
		return fmt.Errorf("fail idempotency key: %w", err)
	}
	return nil
}

// --- Events ---

func (s *Store) AppendEvent(ctx context.Context, kind, threadID string, payload any) (Event, error) {
	var raw string
	switch v := payload.(type) {
	case string:
		raw = v
	case json.RawMessage:
		raw = string(v)
	default:
		b, err := json.Marshal(payload)
		if err != nil {
			return Event{}, fmt.Errorf("marshal event payload: %w", err)
		}
		raw = string(b)
	}

	now := time.Now().UTC()
	var threadArg any
	if threadID != "" {
		threadArg = threadID
	}
	res, err := s.db.ExecContext(ctx, `
		INSERT INTO events (kind, thread_id, payload_json, created_at) VALUES (?, ?, ?, ?)
	`, kind, threadArg, raw, formatTime(now))
	if err != nil {
		return Event{}, fmt.Errorf("insert event: %w", err)
	}
	seq, err := res.LastInsertId()
	if err != nil {
		return Event{}, fmt.Errorf("event last insert id: %w", err)
	}

	ev := Event{
		Seq:         seq,
		Kind:        kind,
		ThreadID:    threadID,
		PayloadJSON: raw,
		CreatedAt:   now,
	}
	s.broadcast(ev)
	return ev, nil
}

func (s *Store) ListEventsSince(ctx context.Context, lastSeenSeq int64, limit int) ([]Event, error) {
	if limit <= 0 || limit > 1000 {
		limit = 500
	}
	rows, err := s.db.QueryContext(ctx, `
		SELECT seq, kind, thread_id, payload_json, created_at
		FROM events WHERE seq > ?
		ORDER BY seq ASC LIMIT ?
	`, lastSeenSeq, limit)
	if err != nil {
		return nil, fmt.Errorf("list events since: %w", err)
	}
	defer rows.Close()

	var out []Event
	for rows.Next() {
		var ev Event
		var thread sql.NullString
		var created any
		if err := rows.Scan(&ev.Seq, &ev.Kind, &thread, &ev.PayloadJSON, &created); err != nil {
			return nil, fmt.Errorf("scan event: %w", err)
		}
		if thread.Valid {
			ev.ThreadID = thread.String
		}
		ev.CreatedAt = parseTime(created)
		out = append(out, ev)
	}
	return out, rows.Err()
}

// --- Messages ---

func (s *Store) InsertMessage(ctx context.Context, msg *Message) (*Message, error) {
	if msg.ID == "" {
		msg.ID = "msg-" + uuid.NewString()
	}
	now := time.Now().UTC()
	var botArg, taskArg any
	if msg.BotID != "" {
		botArg = msg.BotID
	}
	if msg.TaskID != "" {
		taskArg = msg.TaskID
	}
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO messages (id, thread_id, bot_id, task_id, role, content, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?)
	`, msg.ID, msg.ThreadID, botArg, taskArg, msg.Role, msg.Content, formatTime(now))
	if err != nil {
		return nil, fmt.Errorf("insert message: %w", err)
	}
	msg.CreatedAt = now
	return msg, nil
}

func (s *Store) ListMessages(ctx context.Context, threadID string, limit int) ([]Message, error) {
	if limit <= 0 || limit > 500 {
		limit = 200
	}
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, thread_id, bot_id, task_id, role, content, created_at
		FROM messages WHERE thread_id = ?
		ORDER BY created_at ASC, rowid ASC LIMIT ?
	`, threadID, limit)
	if err != nil {
		return nil, fmt.Errorf("list messages: %w", err)
	}
	defer rows.Close()

	var out []Message
	for rows.Next() {
		var m Message
		var botID, taskID sql.NullString
		var created any
		if err := rows.Scan(&m.ID, &m.ThreadID, &botID, &taskID, &m.Role, &m.Content, &created); err != nil {
			return nil, fmt.Errorf("scan message: %w", err)
		}
		if botID.Valid {
			m.BotID = botID.String
		}
		if taskID.Valid {
			m.TaskID = taskID.String
		}
		m.CreatedAt = parseTime(created)
		out = append(out, m)
	}
	return out, rows.Err()
}

// --- Paired Devices ---

func (s *Store) AddPairedDevice(ctx context.Context, dev *PairedDevice) (*PairedDevice, error) {
	if dev.DeviceID == "" {
		dev.DeviceID = "dev-" + uuid.NewString()
	}
	now := time.Now().UTC()
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO paired_devices (device_id, name, ed25519_pubkey, created_at)
		VALUES (?, ?, ?, ?)
	`, dev.DeviceID, dev.Name, dev.Ed25519Pubkey, formatTime(now))
	if err != nil {
		return nil, fmt.Errorf("add paired device: %w", err)
	}
	dev.CreatedAt = now
	return dev, nil
}

func (s *Store) ListPairedDevices(ctx context.Context) ([]PairedDevice, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT device_id, name, ed25519_pubkey, created_at, revoked_at
		FROM paired_devices ORDER BY created_at ASC
	`)
	if err != nil {
		return nil, fmt.Errorf("list paired devices: %w", err)
	}
	defer rows.Close()

	var out []PairedDevice
	for rows.Next() {
		var d PairedDevice
		var created any
		var revoked sql.NullString
		if err := rows.Scan(&d.DeviceID, &d.Name, &d.Ed25519Pubkey, &created, &revoked); err != nil {
			return nil, fmt.Errorf("scan paired device: %w", err)
		}
		d.CreatedAt = parseTime(created)
		if revoked.Valid {
			t := parseTimeString(revoked.String)
			d.RevokedAt = &t
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

func (s *Store) RevokePairedDevice(ctx context.Context, deviceID string) error {
	res, err := s.db.ExecContext(ctx, `UPDATE paired_devices SET revoked_at = ? WHERE device_id = ?`, formatTime(time.Now()), deviceID)
	if err != nil {
		return fmt.Errorf("revoke paired device: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *Store) GetPairedDevice(ctx context.Context, deviceID string) (*PairedDevice, error) {
	var d PairedDevice
	var created any
	var revoked sql.NullString
	err := s.db.QueryRowContext(ctx, `
		SELECT device_id, name, ed25519_pubkey, created_at, revoked_at
		FROM paired_devices WHERE device_id = ?
	`, deviceID).Scan(&d.DeviceID, &d.Name, &d.Ed25519Pubkey, &created, &revoked)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("get paired device: %w", err)
	}
	d.CreatedAt = parseTime(created)
	if revoked.Valid {
		t := parseTimeString(revoked.String)
		d.RevokedAt = &t
	}
	return &d, nil
}

func (s *Store) GetPairedDeviceByPubkey(ctx context.Context, pubkey string) (*PairedDevice, error) {
	var d PairedDevice
	var created any
	var revoked sql.NullString
	err := s.db.QueryRowContext(ctx, `
		SELECT device_id, name, ed25519_pubkey, created_at, revoked_at
		FROM paired_devices WHERE ed25519_pubkey = ?
	`, pubkey).Scan(&d.DeviceID, &d.Name, &d.Ed25519Pubkey, &created, &revoked)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("get paired device by pubkey: %w", err)
	}
	d.CreatedAt = parseTime(created)
	if revoked.Valid {
		t := parseTimeString(revoked.String)
		d.RevokedAt = &t
	}
	return &d, nil
}

// CreatePairToken stores only the SHA-256 hash of a single-use pairing token (Invariant 7).
func (s *Store) CreatePairToken(ctx context.Context, tokenHash string, expiresAt time.Time) error {
	now := time.Now().UTC()
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO pair_tokens (token_hash, expires_at, created_at) VALUES (?, ?, ?)
	`, tokenHash, formatTime(expiresAt.UTC()), formatTime(now))
	if err != nil {
		return fmt.Errorf("insert pair token: %w", err)
	}
	return nil
}

// ConsumePairToken atomically validates and burns a single-use pairing token hash.
func (s *Store) ConsumePairToken(ctx context.Context, tokenHash string) (bool, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, fmt.Errorf("begin consume pair token tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var expires any
	var used sql.NullString
	err = tx.QueryRowContext(ctx, `
		SELECT expires_at, used_at FROM pair_tokens WHERE token_hash = ?
	`, tokenHash).Scan(&expires, &used)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("query pair token: %w", err)
	}
	if used.Valid {
		return false, nil
	}
	exp := parseTime(expires)
	now := time.Now().UTC()
	if now.After(exp) {
		return false, nil
	}
	res, err := tx.ExecContext(ctx, `
		UPDATE pair_tokens SET used_at = ? WHERE token_hash = ? AND used_at IS NULL
	`, formatTime(now), tokenHash)
	if err != nil {
		return false, fmt.Errorf("burn pair token: %w", err)
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return false, nil
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	return true, nil
}

// --- Memories ---

func isValidMemoryCategory(cat string) bool {
	switch cat {
	case MemoryPreference, MemoryFact, MemoryPlaybook, MemoryCorrection:
		return true
	default:
		return false
	}
}

func (s *Store) InsertMemory(ctx context.Context, m *Memory) (*Memory, error) {
	if !isValidMemoryCategory(m.Category) {
		return nil, fmt.Errorf("invalid memory category %q (want preference, fact, playbook, or correction)", m.Category)
	}
	if strings.TrimSpace(m.Scope) == "" || strings.TrimSpace(m.Key) == "" {
		return nil, errors.New("memory scope and key are required")
	}
	if m.ID == "" {
		m.ID = "mem-" + uuid.NewString()
	}
	now := time.Now().UTC()
	var sourceArg any
	if m.SourceTaskID != "" {
		sourceArg = m.SourceTaskID
	}
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO memories (id, scope, category, key, value, source_task_id, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?)
	`, m.ID, m.Scope, m.Category, m.Key, m.Value, sourceArg, formatTime(now))
	if err != nil {
		return nil, fmt.Errorf("insert memory: %w", err)
	}
	m.UpdatedAt = now
	return m, nil
}

func (s *Store) UpsertMemory(ctx context.Context, m *Memory) (*Memory, error) {
	if !isValidMemoryCategory(m.Category) {
		return nil, fmt.Errorf("invalid memory category %q (want preference, fact, playbook, or correction)", m.Category)
	}
	if strings.TrimSpace(m.Scope) == "" || strings.TrimSpace(m.Key) == "" {
		return nil, errors.New("memory scope and key are required")
	}
	var existingID string
	err := s.db.QueryRowContext(ctx, `
		SELECT id FROM memories WHERE scope = ? AND category = ? AND key = ? LIMIT 1
	`, m.Scope, m.Category, m.Key).Scan(&existingID)
	if err == nil {
		now := time.Now().UTC()
		var sourceArg any
		if m.SourceTaskID != "" {
			sourceArg = m.SourceTaskID
		}
		if _, err := s.db.ExecContext(ctx, `
			UPDATE memories SET value = ?, source_task_id = COALESCE(?, source_task_id), updated_at = ? WHERE id = ?
		`, m.Value, sourceArg, formatTime(now), existingID); err != nil {
			return nil, fmt.Errorf("update existing memory: %w", err)
		}
		m.ID = existingID
		m.UpdatedAt = now
		return m, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("lookup memory for upsert: %w", err)
	}
	return s.InsertMemory(ctx, m)
}

func (s *Store) GetMemory(ctx context.Context, id string) (*Memory, error) {
	var m Memory
	var source sql.NullString
	var updated any
	err := s.db.QueryRowContext(ctx, `
		SELECT id, scope, category, key, value, source_task_id, updated_at FROM memories WHERE id = ?
	`, id).Scan(&m.ID, &m.Scope, &m.Category, &m.Key, &m.Value, &source, &updated)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("get memory: %w", err)
	}
	if source.Valid {
		m.SourceTaskID = source.String
	}
	m.UpdatedAt = parseTime(updated)
	return &m, nil
}

func (s *Store) ListMemories(ctx context.Context, scope string) ([]Memory, error) {
	return s.ListMemoriesFiltered(ctx, scope, "")
}

func (s *Store) ListMemoriesFiltered(ctx context.Context, scope, category string) ([]Memory, error) {
	var where []string
	var args []any
	if scope != "" {
		where = append(where, "scope = ?")
		args = append(args, scope)
	}
	if category != "" {
		if !isValidMemoryCategory(category) {
			return nil, fmt.Errorf("invalid memory category %q", category)
		}
		where = append(where, "category = ?")
		args = append(args, category)
	}
	q := `SELECT id, scope, category, key, value, source_task_id, updated_at FROM memories`
	if len(where) > 0 {
		q += " WHERE " + strings.Join(where, " AND ")
	}
	q += ` ORDER BY updated_at ASC`

	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("list memories: %w", err)
	}
	defer rows.Close()

	var out []Memory
	for rows.Next() {
		var m Memory
		var source sql.NullString
		var updated any
		if err := rows.Scan(&m.ID, &m.Scope, &m.Category, &m.Key, &m.Value, &source, &updated); err != nil {
			return nil, fmt.Errorf("scan memory: %w", err)
		}
		if source.Valid {
			m.SourceTaskID = source.String
		}
		m.UpdatedAt = parseTime(updated)
		out = append(out, m)
	}
	return out, rows.Err()
}

func (s *Store) UpdateMemory(ctx context.Context, id, value string) (*Memory, error) {
	now := time.Now().UTC()
	res, err := s.db.ExecContext(ctx, `UPDATE memories SET value = ?, updated_at = ? WHERE id = ?`, value, formatTime(now), id)
	if err != nil {
		return nil, fmt.Errorf("update memory: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return nil, ErrNotFound
	}
	return s.GetMemory(ctx, id)
}

func (s *Store) DeleteMemory(ctx context.Context, id string) error {
	res, err := s.db.ExecContext(ctx, `DELETE FROM memories WHERE id = ?`, id)
	if err != nil {
		return fmt.Errorf("delete memory: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// --- Routines ---

func (s *Store) CreateRoutine(ctx context.Context, r *Routine) (*Routine, error) {
	if r.TriggerType != "cron" && r.TriggerType != "webhook" && r.TriggerType != "proactive_idle" {
		return nil, fmt.Errorf("invalid routine trigger_type %q (want cron, webhook, or proactive_idle)", r.TriggerType)
	}
	if strings.TrimSpace(r.BotID) == "" || strings.TrimSpace(r.ScheduleExpr) == "" {
		return nil, errors.New("routine bot_id and schedule_expr are required")
	}
	if r.ID == "" {
		r.ID = "rout-" + uuid.NewString()
	}
	if strings.TrimSpace(r.StateJSON) == "" {
		r.StateJSON = "{}"
	}
	if r.LastInputCount == 0 && r.ConsecutiveZeroInputs == 0 {
		r.LastInputCount = -1
	}
	var skillArg any
	if r.SkillID != "" {
		skillArg = r.SkillID
	}
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO routines (id, bot_id, trigger_type, schedule_expr, skill_id, state_json, last_input_count, consecutive_zero_inputs, enabled)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
	`, r.ID, r.BotID, r.TriggerType, r.ScheduleExpr, skillArg, r.StateJSON, r.LastInputCount, r.ConsecutiveZeroInputs, boolToInt(r.Enabled))
	if err != nil {
		return nil, fmt.Errorf("insert routine: %w", err)
	}
	return r, nil
}

func scanRoutine(sc interface{ Scan(...any) error }) (*Routine, error) {
	var r Routine
	var skillID sql.NullString
	var enabled int
	if err := sc.Scan(&r.ID, &r.BotID, &r.TriggerType, &r.ScheduleExpr, &skillID, &r.StateJSON, &r.LastInputCount, &r.ConsecutiveZeroInputs, &enabled); err != nil {
		return nil, err
	}
	if skillID.Valid {
		r.SkillID = skillID.String
	}
	r.Enabled = enabled != 0
	return &r, nil
}

func (s *Store) GetRoutine(ctx context.Context, id string) (*Routine, error) {
	r, err := scanRoutine(s.db.QueryRowContext(ctx, `
		SELECT id, bot_id, trigger_type, schedule_expr, skill_id, state_json, last_input_count, consecutive_zero_inputs, enabled
		FROM routines WHERE id = ?
	`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("get routine: %w", err)
	}
	return r, nil
}

func (s *Store) ListRoutines(ctx context.Context, enabledOnly bool) ([]Routine, error) {
	q := `SELECT id, bot_id, trigger_type, schedule_expr, skill_id, state_json, last_input_count, consecutive_zero_inputs, enabled FROM routines`
	if enabledOnly {
		q += ` WHERE enabled = 1`
	}
	q += ` ORDER BY id ASC`

	rows, err := s.db.QueryContext(ctx, q)
	if err != nil {
		return nil, fmt.Errorf("list routines: %w", err)
	}
	defer rows.Close()

	var out []Routine
	for rows.Next() {
		r, err := scanRoutine(rows)
		if err != nil {
			return nil, fmt.Errorf("scan routine: %w", err)
		}
		out = append(out, *r)
	}
	return out, rows.Err()
}

func (s *Store) UpdateRoutineLedger(ctx context.Context, id, stateJSON string, lastInputCount, consecutiveZeroInputs int) error {
	if strings.TrimSpace(stateJSON) == "" {
		stateJSON = "{}"
	}
	res, err := s.db.ExecContext(ctx, `
		UPDATE routines SET state_json = ?, last_input_count = ?, consecutive_zero_inputs = ? WHERE id = ?
	`, stateJSON, lastInputCount, consecutiveZeroInputs, id)
	if err != nil {
		return fmt.Errorf("update routine ledger: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *Store) SetRoutineEnabled(ctx context.Context, id string, enabled bool) error {
	res, err := s.db.ExecContext(ctx, `UPDATE routines SET enabled = ? WHERE id = ?`, boolToInt(enabled), id)
	if err != nil {
		return fmt.Errorf("set routine enabled: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *Store) DeleteRoutine(ctx context.Context, id string) error {
	res, err := s.db.ExecContext(ctx, `DELETE FROM routines WHERE id = ?`, id)
	if err != nil {
		return fmt.Errorf("delete routine: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// --- Skills ---

func (s *Store) SaveSkill(ctx context.Context, sk *Skill) (*Skill, error) {
	if sk.ID == "" {
		sk.ID = "skill-" + uuid.NewString()
	}
	if sk.Source == "" {
		sk.Source = "recorded"
	}
	if sk.StepsJSON == "" {
		sk.StepsJSON = "[]"
	}
	now := time.Now().UTC()
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO skills (id, name, source, steps_json, markdown_spec, updated_at)
		VALUES (?, ?, ?, ?, ?, ?)
		ON CONFLICT(id) DO UPDATE SET
			name = excluded.name,
			source = excluded.source,
			steps_json = excluded.steps_json,
			markdown_spec = excluded.markdown_spec,
			updated_at = excluded.updated_at
	`, sk.ID, sk.Name, sk.Source, sk.StepsJSON, sk.MarkdownSpec, formatTime(now))
	if err != nil {
		return nil, fmt.Errorf("save skill: %w", err)
	}
	sk.UpdatedAt = now
	return sk, nil
}

func (s *Store) GetSkill(ctx context.Context, idOrName string) (*Skill, error) {
	var sk Skill
	var updated any
	err := s.db.QueryRowContext(ctx, `
		SELECT id, name, source, steps_json, markdown_spec, updated_at
		FROM skills WHERE id = ? OR name = ?
		ORDER BY updated_at DESC LIMIT 1
	`, idOrName, idOrName).Scan(&sk.ID, &sk.Name, &sk.Source, &sk.StepsJSON, &sk.MarkdownSpec, &updated)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("get skill: %w", err)
	}
	sk.UpdatedAt = parseTime(updated)
	return &sk, nil
}

func (s *Store) ListSkills(ctx context.Context) ([]Skill, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, name, source, steps_json, markdown_spec, updated_at
		FROM skills ORDER BY updated_at DESC
	`)
	if err != nil {
		return nil, fmt.Errorf("list skills: %w", err)
	}
	defer rows.Close()

	var out []Skill
	for rows.Next() {
		var sk Skill
		var updated any
		if err := rows.Scan(&sk.ID, &sk.Name, &sk.Source, &sk.StepsJSON, &sk.MarkdownSpec, &updated); err != nil {
			return nil, fmt.Errorf("scan skill: %w", err)
		}
		sk.UpdatedAt = parseTime(updated)
		out = append(out, sk)
	}
	return out, rows.Err()
}

func (s *Store) DeleteSkill(ctx context.Context, id string) error {
	res, err := s.db.ExecContext(ctx, `DELETE FROM skills WHERE id = ?`, id)
	if err != nil {
		return fmt.Errorf("delete skill: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}
