package store

import "time"

const (
	TaskQueued          = "queued"
	TaskRunning         = "running"
	TaskWaitingApproval = "waiting_approval"
	TaskWaitingTakeover = "waiting_takeover"
	TaskCompleted       = "completed"
	TaskFailed          = "failed"
	TaskCancelled       = "cancelled"
)

const (
	StepLLM        = "llm"
	StepToolCall   = "tool_call"
	StepToolResult = "tool_result"
)

const (
	ApprovalPending  = "pending"
	ApprovalApproved = "approved"
	ApprovalRejected = "rejected"
	ApprovalExpired  = "expired"
)

const (
	DecisionAllowOnce   = "allow_once"
	DecisionAlwaysAllow = "always_allow"
	DecisionReject      = "reject"
)

const (
	IdempotencyInFlight = "in_flight"
	IdempotencyDone     = "done"
	IdempotencyFailed   = "failed"
)

const (
	MemoryPreference = "preference"
	MemoryFact       = "fact"
	MemoryPlaybook   = "playbook"
	MemoryCorrection = "correction"
)

type Bot struct {
	ID               string    `json:"id"`
	Name             string    `json:"name"`
	SystemPrompt     string    `json:"system_prompt"`
	Model            string    `json:"model"`
	AllowedToolsJSON string    `json:"allowed_tools_json"`
	PolicyRulesJSON  string    `json:"policy_rules_json"`
	WorkspacePath    string    `json:"workspace_path"`
	CreatedAt        time.Time `json:"created_at"`
}

type Task struct {
	ID         string    `json:"id"`
	BotID      string    `json:"bot_id"`
	ThreadID   string    `json:"thread_id"`
	Status     string    `json:"status"`
	Tainted    bool      `json:"tainted"`
	StepCount  int       `json:"step_count"`
	MaxSteps   int       `json:"max_steps"`
	TokensUsed int       `json:"tokens_used"`
	CostUSD    float64   `json:"cost_usd"`
	MaxCostUSD float64   `json:"max_cost_usd"`
	CreatedAt  time.Time `json:"created_at"`
	UpdatedAt  time.Time `json:"updated_at"`
}

type TaskStep struct {
	ID          string    `json:"id"`
	TaskID      string    `json:"task_id"`
	StepIndex   int       `json:"step_index"`
	Kind        string    `json:"kind"`
	PayloadJSON string    `json:"payload_json"`
	CreatedAt   time.Time `json:"created_at"`
}

type Approval struct {
	ID             string    `json:"id"`
	TaskID         string    `json:"task_id"`
	StepIndex      int       `json:"step_index"`
	ToolName       string    `json:"tool_name"`
	ArgsJSON       string    `json:"args_json"`
	Tainted        bool      `json:"tainted"`
	ReviewVerdict  *string   `json:"review_verdict,omitempty"`
	ReviewNote     *string   `json:"review_note,omitempty"`
	Status         string    `json:"status"`
	Decision       *string   `json:"decision,omitempty"`
	EditedArgsJSON *string   `json:"edited_args_json,omitempty"`
	ExpiresAt      time.Time `json:"expires_at"`
	CreatedAt      time.Time `json:"created_at"`
}

type IdempotencyRecord struct {
	Key        string    `json:"key"`
	Status     string    `json:"status"`
	ResultJSON *string   `json:"result_json,omitempty"`
	CreatedAt  time.Time `json:"created_at"`
}

type Event struct {
	Seq         int64     `json:"seq"`
	Kind        string    `json:"kind"`
	ThreadID    string    `json:"thread_id,omitempty"`
	PayloadJSON string    `json:"payload_json"`
	CreatedAt   time.Time `json:"created_at"`
}

type PairedDevice struct {
	DeviceID      string     `json:"device_id"`
	Name          string     `json:"name"`
	Ed25519Pubkey string     `json:"ed25519_pubkey"`
	CreatedAt     time.Time  `json:"created_at"`
	RevokedAt     *time.Time `json:"revoked_at,omitempty"`
}

type Routine struct {
	ID                    string `json:"id"`
	BotID                 string `json:"bot_id"`
	TriggerType           string `json:"trigger_type"`
	ScheduleExpr          string `json:"schedule_expr"`
	SkillID               string `json:"skill_id,omitempty"`
	StateJSON             string `json:"state_json"`
	LastInputCount        int    `json:"last_input_count"`
	ConsecutiveZeroInputs int    `json:"consecutive_zero_inputs"`
	Enabled               bool   `json:"enabled"`
}

type Skill struct {
	ID           string    `json:"id"`
	Name         string    `json:"name"`
	Source       string    `json:"source"`
	StepsJSON    string    `json:"steps_json"`
	MarkdownSpec string    `json:"markdown_spec"`
	UpdatedAt    time.Time `json:"updated_at"`
}

type Memory struct {
	ID           string    `json:"id"`
	Scope        string    `json:"scope"`
	Category     string    `json:"category"`
	Key          string    `json:"key"`
	Value        string    `json:"value"`
	SourceTaskID string    `json:"source_task_id,omitempty"`
	UpdatedAt    time.Time `json:"updated_at"`
}

type Message struct {
	ID        string    `json:"id"`
	ThreadID  string    `json:"thread_id"`
	BotID     string    `json:"bot_id,omitempty"`
	TaskID    string    `json:"task_id,omitempty"`
	Role      string    `json:"role"`
	Content   string    `json:"content"`
	CreatedAt time.Time `json:"created_at"`
}
