package session

import "encoding/json"

const (
	StatusRunning       = "running"
	StatusAwaitingInput = "awaiting_input"
	StatusPaused        = "paused"
	StatusCompleted     = "completed"
	StatusCancelled     = "cancelled"
	StatusFailed        = "failed"

	ModeRun  = "run"
	ModeExec = "exec"
	ModeInit = "init"

	CompletionPolicyInteractive = "interactive"
	CompletionPolicyAutonomous  = "autonomous"

	SteerStatusPending  = "pending"
	SteerStatusAccepted = "accepted"
	SteerStatusDeferred = "deferred"
	SteerStatusRejected = "rejected"

	QueueStatusQueued    = "queued"
	QueueStatusRunning   = "running"
	QueueStatusBlocked   = "blocked"
	QueueStatusCompleted = "completed"
	QueueStatusCancelled = "cancelled"
	QueueStatusFailed    = "failed"

	QueueStopReasonParentStop = "parent_stop"
	QueueStopReasonAgentStop  = "agent_stop"
	QueueStopReasonCancelled  = "cancelled"
	QueueStopReasonHumanWait  = "awaiting_human_input"
	QueueStopReasonSubBudget  = "child_sub_budget_exhausted"

	BackgroundNotificationPending  = "pending"
	BackgroundNotificationAccepted = "accepted"

	BackgroundSourceQueue                = "queue"
	BackgroundSourceChildSession         = "child_session"
	BackgroundSourceCoordinationDeadlock = "coordination_deadlock"

	ToolProfileDefault          = "default"
	ToolProfileExplorerReadOnly = "explorer-readonly-v1"
)

type IsolationInfo struct {
	Mode          string `json:"mode"`
	RequestedMode string `json:"requested_mode,omitempty"`
	ParentWorkdir string `json:"parent_workdir,omitempty"`
	Workdir       string `json:"workdir,omitempty"`
	RootDir       string `json:"root_dir,omitempty"`
	GitRepoRoot   string `json:"git_repo_root,omitempty"`
}

type ProviderRetryPolicy struct {
	MaxAttempts    int  `json:"max_attempts,omitempty"`
	BaseDelayMS    int  `json:"base_delay_ms,omitempty"`
	Retry429       bool `json:"retry_429,omitempty"`
	Retry5xx       bool `json:"retry_5xx,omitempty"`
	RetryTransport bool `json:"retry_transport,omitempty"`
}

type ProviderTimeoutPolicy struct {
	TimeoutSec          int `json:"timeout_sec,omitempty"`
	RequestTimeoutSec   int `json:"request_timeout_sec,omitempty"`
	StreamIdleTimeoutMS int `json:"stream_idle_timeout_ms,omitempty"`
}

type ProviderOptions struct {
	APIProvider         string                 `json:"api_provider,omitempty"`
	BaseURL             string                 `json:"base_url,omitempty"`
	ContextWindowTokens int                    `json:"context_window_tokens,omitempty"`
	Temperature         *float64               `json:"temperature,omitempty"`
	TopP                *float64               `json:"top_p,omitempty"`
	MaxOutputTokens     int                    `json:"max_output_tokens,omitempty"`
	ReasoningEffort     string                 `json:"reasoning_effort,omitempty"`
	ReasoningSummary    string                 `json:"reasoning_summary,omitempty"`
	TextVerbosity       string                 `json:"text_verbosity,omitempty"`
	ThinkingBudget      *int                   `json:"thinking_budget,omitempty"`
	ThinkingMode        string                 `json:"thinking_mode,omitempty"`
	ThinkingDisplay     string                 `json:"thinking_display,omitempty"`
	IncludeThoughts     *bool                  `json:"include_thoughts,omitempty"`
	OutputConfigEffort  string                 `json:"output_config_effort,omitempty"`
	PromptCache         *bool                  `json:"prompt_cache,omitempty"`
	Store               *bool                  `json:"store,omitempty"`
	SendMetadata        *bool                  `json:"send_metadata,omitempty"`
	RawSidecar          *bool                  `json:"raw_sidecar,omitempty"`
	RetryPolicy         *ProviderRetryPolicy   `json:"retry_policy,omitempty"`
	TimeoutPolicy       *ProviderTimeoutPolicy `json:"timeout_policy,omitempty"`
}

const (
	BudgetPolicyVersion           = 1
	BudgetSourceRuntimeChild      = "runtime.child_budget"
	BudgetSourceDelegateSubBudget = "delegate.sub_budget"
	BudgetSourceLegacyResume      = "legacy_resume_runtime_config"
	BudgetTurnScopePerAttempt     = "per_attempt"
	BudgetTimeScopeActiveRuntime  = "active_runtime"
	BudgetStatusDisabled          = "disabled"
	BudgetStatusActive            = "active"
	BudgetStatusExhausted         = "exhausted"
	BudgetStatusCancelled         = "cancelled"
	CancelRequestStatusRequested  = "requested"
	CancelRequestStatusApplied    = "applied"
	CancelRequestStatusSuperseded = "superseded"
)

// EffectiveBudget is the durable child budget snapshot shared by session.json
// and queue jobs. Limits are snapshotted when child work is created; Settings
// changes do not silently reinterpret existing work.
type EffectiveBudget struct {
	SchemaVersion                     int    `json:"schema_version"`
	PolicyVersion                     int    `json:"policy_version"`
	Source                            string `json:"source"`
	TurnScope                         string `json:"turn_scope"`
	TimeScope                         string `json:"time_scope"`
	MaxTurnsPerAttempt                int    `json:"max_turns_per_attempt,omitempty"`
	MaxActiveRuntimeMS                int64  `json:"max_active_runtime_ms,omitempty"`
	AbsoluteDeadlineAt                string `json:"absolute_deadline_at,omitempty"`
	MaxTokens                         int64  `json:"max_tokens,omitempty"`
	MaxRequests                       int    `json:"max_requests,omitempty"`
	MaxLeaseTTLMS                     int64  `json:"max_lease_ttl_ms,omitempty"`
	LeaseExpiresAt                    string `json:"lease_expires_at,omitempty"`
	HeartbeatTTLMS                    int64  `json:"heartbeat_ttl_ms,omitempty"`
	HeartbeatAt                       string `json:"heartbeat_at,omitempty"`
	Attempt                           int    `json:"attempt"`
	AttemptStartTurn                  int    `json:"attempt_start_turn"`
	AttemptStartedAt                  string `json:"attempt_started_at,omitempty"`
	UsedTurns                         int    `json:"used_turns"`
	UsedActiveRuntimeMS               int64  `json:"used_active_runtime_ms"`
	UsedTokens                        int64  `json:"used_tokens,omitempty"`
	UsedRequests                      int    `json:"used_requests,omitempty"`
	TotalUsedTurns                    int    `json:"total_used_turns"`
	TotalActiveRuntimeMS              int64  `json:"total_active_runtime_ms"`
	TotalUsedTokens                   int64  `json:"total_used_tokens,omitempty"`
	TotalUsedRequests                 int    `json:"total_used_requests,omitempty"`
	RemainingTurns                    *int   `json:"remaining_turns,omitempty"`
	RemainingActiveRuntime            *int64 `json:"remaining_active_runtime_ms,omitempty"`
	RemainingTokens                   *int64 `json:"remaining_tokens,omitempty"`
	RemainingRequests                 *int   `json:"remaining_requests,omitempty"`
	OverrunTurns                      int    `json:"overrun_turns,omitempty"`
	OverrunActiveRuntimeMS            int64  `json:"overrun_active_runtime_ms,omitempty"`
	OverrunTokens                     int64  `json:"overrun_tokens,omitempty"`
	OverrunRequests                   int    `json:"overrun_requests,omitempty"`
	ActiveRuntimeCheckpointIntervalMS int64  `json:"active_runtime_checkpoint_interval_ms,omitempty"`
	ActiveRuntimeCheckpointAt         string `json:"active_runtime_checkpoint_at,omitempty"`
	ActiveRuntimeLeaseOpen            bool   `json:"active_runtime_lease_open,omitempty"`
	ActiveRuntimeLeaseOwner           string `json:"active_runtime_lease_owner,omitempty"`
	ActiveRuntimeLastRecoveryMS       int64  `json:"active_runtime_last_recovery_ms,omitempty"`
	ActiveRuntimeLastRecoveryAt       string `json:"active_runtime_last_recovery_at,omitempty"`
	Status                            string `json:"status"`
	LastReason                        string `json:"last_reason,omitempty"`
	UpdatedAt                         string `json:"updated_at"`
}

type ChildSubBudget struct {
	MaxTokens      int64 `json:"max_tokens,omitempty" yaml:"max_tokens,omitempty"`
	MaxRequests    int   `json:"max_requests,omitempty" yaml:"max_requests,omitempty"`
	LeaseTTLSec    int   `json:"lease_ttl_sec,omitempty" yaml:"lease_ttl_sec,omitempty"`
	HeartbeatTTLMS int64 `json:"heartbeat_ttl_ms,omitempty" yaml:"heartbeat_ttl_ms,omitempty"`
	MaxTurns       int   `json:"max_turns,omitempty" yaml:"max_turns,omitempty"`
}

type BudgetExtension struct {
	AddTurns              int    `json:"add_turns,omitempty"`
	AddActiveRuntimeSec   int    `json:"add_active_runtime_sec,omitempty"`
	ExtendDeadlineSec     int    `json:"extend_deadline_sec,omitempty"`
	ClearTurnLimit        bool   `json:"clear_turn_limit,omitempty"`
	ClearActiveRuntime    bool   `json:"clear_active_runtime_limit,omitempty"`
	ClearAbsoluteDeadline bool   `json:"clear_absolute_deadline,omitempty"`
	Reason                string `json:"reason,omitempty"`
}

type CancelRequest struct {
	SchemaVersion   int    `json:"schema_version"`
	ID              string `json:"id"`
	SessionID       string `json:"session_id"`
	ParentSessionID string `json:"parent_session_id"`
	QueueJobID      string `json:"queue_job_id,omitempty"`
	Reason          string `json:"reason"`
	Status          string `json:"status"`
	RequestedAt     string `json:"requested_at"`
	AppliedAt       string `json:"applied_at,omitempty"`
}

type ChildRunReservation struct {
	SchemaVersion   int    `json:"schema_version"`
	SessionID       string `json:"session_id"`
	ParentSessionID string `json:"parent_session_id"`
	RootSessionID   string `json:"root_session_id"`
	WorkerPID       int    `json:"worker_pid"`
	ProcessStartID  string `json:"process_start_id"`
	ProcessIdentity string `json:"process_identity,omitempty"`
	CreatedAt       string `json:"created_at"`
}

type SessionMetadata struct {
	SchemaVersion    int              `json:"schema_version"`
	ID               string           `json:"id"`
	CreatedAt        string           `json:"created_at"`
	Workdir          string           `json:"workdir"`
	RequestedWorkdir string           `json:"requested_workdir,omitempty"`
	Mode             string           `json:"mode"`
	Provider         string           `json:"provider"`
	Model            string           `json:"model"`
	CompletionPolicy string           `json:"completion_policy"`
	ParentSessionID  string           `json:"parent_session_id,omitempty"`
	RootSessionID    string           `json:"root_session_id,omitempty"`
	AgentName        string           `json:"agent_name,omitempty"`
	AgentRole        string           `json:"agent_role,omitempty"`
	ToolProfile      string           `json:"tool_profile,omitempty"`
	QueueJobID       string           `json:"queue_job_id,omitempty"`
	Depth            int              `json:"depth,omitempty"`
	Isolation        *IsolationInfo   `json:"isolation,omitempty"`
	ProviderOptions  ProviderOptions  `json:"provider_options,omitempty"`
	EffectiveBudget  *EffectiveBudget `json:"effective_budget,omitempty"`
}

type ArtifactSnapshot struct {
	Exists bool   `json:"exists"`
	Size   int64  `json:"size,omitempty"`
	MTime  string `json:"mtime,omitempty"`
	Hash   string `json:"hash,omitempty"`
}

type ArtifactStatus struct {
	Present             bool     `json:"present"`
	TouchedBySession    bool     `json:"touched_by_session"`
	ChangedFromBaseline bool     `json:"changed_from_baseline"`
	LastWriteTurn       int      `json:"last_write_turn,omitempty"`
	LastWriterTool      string   `json:"last_writer_tool,omitempty"`
	ValidationStatus    string   `json:"validation_status,omitempty"`
	ValidationIssues    []string `json:"validation_issues,omitempty"`
	UpdatedAt           string   `json:"updated_at,omitempty"`
}

type RequiredArtifact struct {
	Path             string           `json:"path"`
	DisplayPath      string           `json:"display_path,omitempty"`
	Required         bool             `json:"required"`
	Baseline         ArtifactSnapshot `json:"baseline"`
	Status           ArtifactStatus   `json:"status"`
	ContentValidator string           `json:"content_validator,omitempty"`
}

type SessionContract struct {
	SchemaVersion             int                `json:"schema_version"`
	ContractID                string             `json:"contract_id"`
	Source                    string             `json:"source"`
	SourceMessageID           string             `json:"source_message_id,omitempty"`
	SourceMessageHash         string             `json:"source_message_hash,omitempty"`
	TrustSource               string             `json:"trust_source"`
	Profile                   string             `json:"profile"`
	AgentRole                 string             `json:"agent_role,omitempty"`
	RequiredArtifacts         []RequiredArtifact `json:"required_artifacts,omitempty"`
	AllowedTools              []string           `json:"allowed_tools,omitempty"`
	RequiredSkills            []string           `json:"required_skills,omitempty"`
	MaxTurns                  int                `json:"max_turns,omitempty"`
	CompletionGates           []string           `json:"completion_gates,omitempty"`
	ExactTargetAnchors        []string           `json:"exact_target_anchors,omitempty"`
	ExactTemplateRequirements []string           `json:"exact_template_requirements,omitempty"`
	LiteralAnchors            []string           `json:"literal_anchors,omitempty"`
	SupportingDocsFreshness   string             `json:"supporting_docs_freshness,omitempty"`
	TaskboardRequirement      string             `json:"taskboard_requirement,omitempty"`
	ChildQueueRequirement     string             `json:"child_queue_requirement,omitempty"`
	CreatedAt                 string             `json:"created_at"`
	UpdatedAt                 string             `json:"updated_at"`
}

type ProviderAttempt struct {
	Turn                     int    `json:"turn,omitempty"`
	Attempt                  int    `json:"attempt,omitempty"`
	Provider                 string `json:"provider"`
	Model                    string `json:"model"`
	RequestTimeoutSec        int    `json:"request_timeout_sec,omitempty"`
	StreamIdleTimeoutMS      int    `json:"stream_idle_timeout_ms,omitempty"`
	Outcome                  string `json:"outcome"`
	Retryable                bool   `json:"retryable,omitempty"`
	StatusCode               int    `json:"status_code,omitempty"`
	ErrorClass               string `json:"error_class,omitempty"`
	TimeoutKind              string `json:"timeout_kind,omitempty"`
	ResponseCommitted        bool   `json:"response_committed,omitempty"`
	BackoffMS                int64  `json:"backoff_ms,omitempty"`
	ProviderResponseID       string `json:"provider_response_id,omitempty"`
	CacheCreationInputTokens int    `json:"cache_creation_input_tokens,omitempty"`
	CacheReadInputTokens     int    `json:"cache_read_input_tokens,omitempty"`
	Error                    string `json:"error,omitempty"`
	CreatedAt                string `json:"created_at"`
}

type ProviderRawSidecar struct {
	SchemaVersion      int            `json:"schema_version"`
	Provider           string         `json:"provider"`
	Model              string         `json:"model"`
	Turn               int            `json:"turn"`
	Timestamp          string         `json:"timestamp"`
	ProviderResponseID string         `json:"provider_response_id,omitempty"`
	StopReason         string         `json:"stop_reason,omitempty"`
	SelectedRawItems   map[string]any `json:"selected_raw_items,omitempty"`
}

type LongRunCheckpoint struct {
	SchemaVersion            int                `json:"schema_version"`
	SessionID                string             `json:"session_id"`
	RootSessionID            string             `json:"root_session_id,omitempty"`
	ContractSnapshot         *SessionContract   `json:"contract_snapshot,omitempty"`
	GoalSnapshot             *SessionGoal       `json:"goal_snapshot,omitempty"`
	PlanModeSnapshot         *PlanModeState     `json:"plan_mode_snapshot,omitempty"`
	TodoSummary              []TodoItem         `json:"todo_summary,omitempty"`
	TaskSummary              map[string]int     `json:"task_summary,omitempty"`
	RequiredArtifactStatus   []RequiredArtifact `json:"required_artifact_status,omitempty"`
	LatestCompactionArtifact string             `json:"latest_compaction_artifact,omitempty"`
	Provider                 string             `json:"provider"`
	Model                    string             `json:"model"`
	EffectiveProviderOptions ProviderOptions    `json:"effective_provider_options,omitempty"`
	Workdir                  string             `json:"workdir"`
	RequestedWorkdir         string             `json:"requested_workdir,omitempty"`
	Isolation                *IsolationInfo     `json:"isolation,omitempty"`
	ParentWaitState          string             `json:"parent_wait_state,omitempty"`
	UnresolvedChildSessions  []string           `json:"unresolved_child_sessions,omitempty"`
	UnresolvedQueueJobs      []string           `json:"unresolved_queue_jobs,omitempty"`
	BackgroundNotifications  int                `json:"background_notifications,omitempty"`
	RecentOwner              *ProcessOwnerClue  `json:"recent_owner,omitempty"`
	ResumeHints              []string           `json:"resume_hints,omitempty"`
	SourceEventCount         int                `json:"source_event_count,omitempty"`
	SourceMessageCount       int                `json:"source_message_count,omitempty"`
	CreatedAt                string             `json:"created_at"`
}

type ProcessOwnerClue struct {
	Source         string `json:"source,omitempty"`
	HandleState    string `json:"handle_state,omitempty"`
	EventType      string `json:"event_type,omitempty"`
	ProcessStartID string `json:"process_start_id,omitempty"`
	PID            int    `json:"pid,omitempty"`
	StartedAt      string `json:"started_at,omitempty"`
	ReleasedAt     string `json:"released_at,omitempty"`
	LastEventAt    string `json:"last_event_at,omitempty"`
}

type ParentCoordination struct {
	SchemaVersion                int                         `json:"schema_version"`
	ParentSessionID              string                      `json:"parent_session_id"`
	WaitMode                     string                      `json:"wait_mode"`
	UnresolvedChildSessions      []string                    `json:"unresolved_child_sessions,omitempty"`
	UnresolvedQueueJobs          []string                    `json:"unresolved_queue_jobs,omitempty"`
	WaitingApprovalChildSessions []string                    `json:"waiting_approval_child_sessions,omitempty"`
	WaitingApprovalQueueJobs     []string                    `json:"waiting_approval_queue_jobs,omitempty"`
	CompletedChildSessions       []string                    `json:"completed_child_sessions,omitempty"`
	CompletedQueueJobs           []string                    `json:"completed_queue_jobs,omitempty"`
	FailedChildSessions          []string                    `json:"failed_child_sessions,omitempty"`
	FailedQueueJobs              []string                    `json:"failed_queue_jobs,omitempty"`
	CancelledChildSessions       []string                    `json:"cancelled_child_sessions,omitempty"`
	CancelledQueueJobs           []string                    `json:"cancelled_queue_jobs,omitempty"`
	DeliveryWatermarkSeq         int64                       `json:"delivery_watermark_seq,omitempty"`
	NextReportSeq                int64                       `json:"next_report_seq,omitempty"`
	LastDeliveredAt              string                      `json:"last_delivered_at,omitempty"`
	DeliveredReportKeys          []string                    `json:"delivered_report_keys,omitempty"`
	ChildSubBudgetLedger         []ChildSubBudgetLedgerEntry `json:"child_sub_budget_ledger,omitempty"`
	AllocatedChildTokens         int64                       `json:"allocated_child_tokens,omitempty"`
	ConsumedChildTokens          int64                       `json:"consumed_child_tokens,omitempty"`
	AllocatedChildRequests       int                         `json:"allocated_child_requests,omitempty"`
	ConsumedChildRequests        int                         `json:"consumed_child_requests,omitempty"`
	Parked                       bool                        `json:"parked,omitempty"`
	UpdatedAt                    string                      `json:"updated_at"`
}

type ChildSubBudgetLedgerEntry struct {
	Key              string `json:"key"`
	ReservedTokens   int64  `json:"reserved_tokens,omitempty"`
	ConsumedTokens   int64  `json:"consumed_tokens,omitempty"`
	ReservedRequests int    `json:"reserved_requests,omitempty"`
	ConsumedRequests int    `json:"consumed_requests,omitempty"`
	Settled          bool   `json:"settled,omitempty"`
}

type ParentCoordinationSnapshot struct {
	Coordination    ParentCoordination
	HasCoordination bool
}

type State struct {
	Status                       string   `json:"status"`
	Phase                        string   `json:"phase"`
	Turn                         int      `json:"turn"`
	UpdatedAt                    string   `json:"updated_at"`
	RunGeneration                string   `json:"run_generation,omitempty"`
	CurrentTask                  string   `json:"current_task,omitempty"`
	LastError                    string   `json:"last_error,omitempty"`
	IncompleteReason             string   `json:"incomplete_reason,omitempty"`
	IdleReason                   string   `json:"idle_reason,omitempty"`
	LastAssistantExcerpt         string   `json:"last_assistant_excerpt,omitempty"`
	PauseReason                  string   `json:"pause_reason,omitempty"`
	PendingSteerCount            int      `json:"pending_steer_count,omitempty"`
	LoadedSkills                 []string `json:"loaded_skills,omitempty"`
	RalphLoopCount               int      `json:"ralph_loop_count,omitempty"`
	ProviderAutoResumeCount      int      `json:"provider_auto_resume_count,omitempty"`
	ProviderMaxTokensResumeCount int      `json:"provider_max_tokens_resume_count,omitempty"`
	LastCompactionInputChars     int      `json:"last_compaction_input_chars,omitempty"`
}

type ToolCall struct {
	ID             string          `json:"id"`
	Name           string          `json:"name"`
	Arguments      json.RawMessage `json:"arguments"`
	ProviderCallID string          `json:"provider_call_id,omitempty"`
}

type ToolResult struct {
	ToolCallID    string         `json:"tool_call_id"`
	Name          string         `json:"name"`
	LLMOutput     string         `json:"llm_output"`
	DisplayOutput string         `json:"display_output"`
	IsError       bool           `json:"is_error"`
	Final         bool           `json:"final,omitempty"`
	Metadata      map[string]any `json:"metadata,omitempty"`
}

// FileChange is a durable, workspace-relative accounting of how a session
// mutated a file via write_file, edit_file, or shell output redirects. It is
// the source of truth for the Web console file-change panel and must only
// reflect operations that actually succeeded.
type FileChange struct {
	Path         string `json:"path"`
	Writes       int    `json:"writes"`
	Edits        int    `json:"edits"`
	LinesAdded   int    `json:"lines_added"`
	LinesRemoved int    `json:"lines_removed"`
}

type ProviderContentBlock struct {
	Provider         string          `json:"provider,omitempty"`
	ProviderProfile  string          `json:"provider_profile,omitempty"`
	APIProvider      string          `json:"api_provider,omitempty"`
	Type             string          `json:"type"`
	Text             string          `json:"text,omitempty"`
	Thinking         string          `json:"thinking,omitempty"`
	Summary          []string        `json:"summary,omitempty"`
	Signature        string          `json:"signature,omitempty"`
	Data             string          `json:"data,omitempty"`
	ID               string          `json:"id,omitempty"`
	Sequence         int             `json:"sequence,omitempty"`
	Model            string          `json:"model,omitempty"`
	Name             string          `json:"name,omitempty"`
	Input            json.RawMessage `json:"input,omitempty"`
	Args             json.RawMessage `json:"args,omitempty"`
	Thought          *bool           `json:"thought,omitempty"`
	ThoughtSignature string          `json:"thought_signature,omitempty"`
}

type Message struct {
	ID                    string                 `json:"id"`
	Role                  string                 `json:"role"`
	Text                  string                 `json:"text,omitempty"`
	Thinking              string                 `json:"thinking,omitempty"`
	ProviderContentBlocks []ProviderContentBlock `json:"provider_content_blocks,omitempty"`
	ToolCalls             []ToolCall             `json:"tool_calls,omitempty"`
	ToolResults           []ToolResult           `json:"tool_results,omitempty"`
	Meta                  map[string]any         `json:"meta,omitempty"`
	CreatedAt             string                 `json:"created_at"`
}

type TodoItem struct {
	Content   string `json:"content" yaml:"content"`
	Status    string `json:"status" yaml:"status"`
	Priority  string `json:"priority,omitempty" yaml:"priority,omitempty"`
	UpdatedAt string `json:"updated_at" yaml:"updated_at"`
}

type Task struct {
	ID          string   `json:"id" yaml:"id"`
	Subject     string   `json:"subject" yaml:"subject"`
	Description string   `json:"description,omitempty" yaml:"description,omitempty"`
	Status      string   `json:"status" yaml:"status"`
	Priority    string   `json:"priority,omitempty" yaml:"priority,omitempty"`
	Owner       string   `json:"owner,omitempty" yaml:"owner,omitempty"`
	BlockedBy   []string `json:"blocked_by,omitempty" yaml:"blocked_by,omitempty"`
	Blocks      []string `json:"blocks,omitempty" yaml:"blocks,omitempty"`
	Labels      []string `json:"labels,omitempty" yaml:"labels,omitempty"`
	Notes       []string `json:"notes,omitempty" yaml:"notes,omitempty"`
	CreatedAt   string   `json:"created_at" yaml:"created_at"`
	UpdatedAt   string   `json:"updated_at" yaml:"updated_at"`
}

type SteerRequest struct {
	ID        string `json:"id"`
	CreatedAt string `json:"created_at"`
	Source    string `json:"source"`
	Text      string `json:"text"`
	Interrupt bool   `json:"interrupt"`
	Status    string `json:"status"`
}

type BackgroundNotification struct {
	ID               string           `json:"id"`
	CreatedAt        string           `json:"created_at"`
	Source           string           `json:"source"`
	QueueJobID       string           `json:"queue_job_id,omitempty"`
	SessionID        string           `json:"session_id,omitempty"`
	AgentName        string           `json:"agent_name,omitempty"`
	AgentRole        string           `json:"agent_role,omitempty"`
	ToolProfile      string           `json:"tool_profile,omitempty"`
	Provider         string           `json:"provider,omitempty"`
	Model            string           `json:"model,omitempty"`
	ProviderOptions  ProviderOptions  `json:"provider_options,omitempty"`
	IsolationMode    string           `json:"isolation_mode,omitempty"`
	Status           string           `json:"status"`
	SessionStatus    string           `json:"session_status,omitempty"`
	RequestedWorkdir string           `json:"requested_workdir,omitempty"`
	EffectiveWorkdir string           `json:"effective_workdir,omitempty"`
	VisiblePaths     []string         `json:"visible_paths,omitempty"`
	FinalText        string           `json:"final_text,omitempty"`
	StopReason       string           `json:"stop_reason,omitempty"`
	LastError        string           `json:"last_error,omitempty"`
	ResumeParent     bool             `json:"resume_parent,omitempty"`
	DeliveryStatus   string           `json:"delivery_status"`
	ReportSeq        int64            `json:"report_seq,omitempty"`
	WatermarkKey     string           `json:"watermark_key,omitempty"`
	StatusCategory   string           `json:"status_category,omitempty"`
	TaskReport       *TaskReport      `json:"task_report,omitempty"`
	EffectiveBudget  *EffectiveBudget `json:"effective_budget,omitempty"`
	AvailableActions []string         `json:"available_actions,omitempty"`
}

type BackgroundNotificationSnapshot struct {
	QueueJobID      string
	Notification    BackgroundNotification
	HasNotification bool
}

type SessionSummary struct {
	ID              string           `json:"id"`
	Status          string           `json:"status"`
	Provider        string           `json:"provider"`
	Model           string           `json:"model"`
	CreatedAt       string           `json:"created_at"`
	UpdatedAt       string           `json:"updated_at"`
	Phase           string           `json:"phase"`
	PauseReason     string           `json:"pause_reason,omitempty"`
	LastError       string           `json:"last_error,omitempty"`
	Workdir         string           `json:"workdir"`
	ParentSessionID string           `json:"parent_session_id,omitempty"`
	RootSessionID   string           `json:"root_session_id,omitempty"`
	AgentName       string           `json:"agent_name,omitempty"`
	AgentRole       string           `json:"agent_role,omitempty"`
	ToolProfile     string           `json:"tool_profile,omitempty"`
	Depth           int              `json:"depth,omitempty"`
	QueueJobID      string           `json:"queue_job_id,omitempty"`
	EffectiveBudget *EffectiveBudget `json:"effective_budget,omitempty"`
	TaskReport      *TaskReport      `json:"task_report,omitempty"`
	GoalStatus      string           `json:"goal_status,omitempty"`
	GoalMode        string           `json:"goal_mode,omitempty"`
	GoalObjective   string           `json:"goal_objective,omitempty"`
	PlanModeStatus  string           `json:"plan_mode_status,omitempty"`
	PlanModeVersion int              `json:"plan_mode_version,omitempty"`
	PlanModeSummary string           `json:"plan_mode_summary,omitempty"`

	// Used for local failure attribution. Keep private state off listing APIs.
	IncompleteReason string `json:"-"`
}

type TaskBoard struct {
	Todo     []TodoItem        `json:"todo"`
	Tasks    []Task            `json:"tasks"`
	Counters map[string]int    `json:"counters"`
	Groups   map[string][]Task `json:"groups,omitempty"`
}

type Feature struct {
	ID          string   `json:"id"`
	Description string   `json:"description"`
	Steps       []string `json:"steps"`
	Status      string   `json:"status"`
	Passes      int      `json:"passes"`
	CreatedAt   string   `json:"created_at"`
	UpdatedAt   string   `json:"updated_at"`
}

type FeatureList struct {
	Features []Feature `json:"features"`
}

type QueueJob struct {
	SchemaVersion    int              `json:"schema_version"`
	ID               string           `json:"id"`
	CreatedAt        string           `json:"created_at"`
	UpdatedAt        string           `json:"updated_at"`
	Status           string           `json:"status"`
	ClaimedBy        string           `json:"claimed_by,omitempty"`
	ClaimedAt        string           `json:"claimed_at,omitempty"`
	HeartbeatAt      string           `json:"heartbeat_at,omitempty"`
	WorkerPID        int              `json:"worker_pid,omitempty"`
	ProcessStartID   string           `json:"process_start_id,omitempty"`
	ParentSessionID  string           `json:"parent_session_id,omitempty"`
	RootSessionID    string           `json:"root_session_id,omitempty"`
	AgentName        string           `json:"agent_name,omitempty"`
	AgentRole        string           `json:"agent_role,omitempty"`
	ToolProfile      string           `json:"tool_profile,omitempty"`
	Prompt           string           `json:"prompt"`
	Mode             string           `json:"mode"`
	Provider         string           `json:"provider,omitempty"`
	Model            string           `json:"model,omitempty"`
	ProviderOptions  ProviderOptions  `json:"provider_options,omitempty"`
	RequestedWorkdir string           `json:"requested_workdir,omitempty"`
	EffectiveWorkdir string           `json:"effective_workdir,omitempty"`
	VisiblePaths     []string         `json:"visible_paths,omitempty"`
	SessionID        string           `json:"session_id,omitempty"`
	SessionStatus    string           `json:"session_status,omitempty"`
	SystemOverride   string           `json:"system_override,omitempty"`
	Background       bool             `json:"background"`
	WaitMode         string           `json:"wait_mode,omitempty"`
	ResumeParent     bool             `json:"resume_parent,omitempty"`
	IsolationMode    string           `json:"isolation_mode,omitempty"`
	IsolationRoot    string           `json:"isolation_root,omitempty"`
	StopReason       string           `json:"stop_reason,omitempty"`
	LastError        string           `json:"last_error,omitempty"`
	FinalText        string           `json:"final_text,omitempty"`
	TaskReport       *TaskReport      `json:"task_report,omitempty"`
	EffectiveBudget  *EffectiveBudget `json:"effective_budget,omitempty"`
}
