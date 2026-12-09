package session

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	TaskReportSchemaVersion  = 1
	BlockerReceiptVersion    = 1
	TaskReportMaxReplyTokens = 4000
	TaskReportBytesPerToken  = 4
	TaskReportMaxReplyBytes  = TaskReportMaxReplyTokens * TaskReportBytesPerToken
	TaskReportExcerptTokens  = 800
	TaskReportExcerptBytes   = TaskReportExcerptTokens * TaskReportBytesPerToken
	TaskReportGoalMaxBytes   = 2048

	TaskReportStatusCompleted       = "completed"
	TaskReportStatusFailed          = "failed"
	TaskReportStatusCancelled       = "cancelled"
	TaskReportStatusWaitingApproval = "waiting_approval"
	TaskReportStatusWaitingInput    = "waiting_input"
	TaskReportStatusBlocked         = "blocked"
	TaskReportStatusRunning         = "running"
)

type TaskReportCriterion struct {
	ID       string `json:"id,omitempty"`
	Text     string `json:"text"`
	Status   string `json:"status"`
	Required bool   `json:"required,omitempty"`
}

type TaskBlockerReceipt struct {
	SchemaVersion     int              `json:"schema_version"`
	TaskID            string           `json:"task_id"`
	SessionID         string           `json:"session_id"`
	ParentSessionID   string           `json:"parent_session_id,omitempty"`
	QueueJobID        string           `json:"queue_job_id,omitempty"`
	Code              string           `json:"code"`
	Category          string           `json:"category"`
	Reason            string           `json:"reason"`
	ResumeCondition   string           `json:"resume_condition,omitempty"`
	Details           []string         `json:"details,omitempty"`
	Abandonment       bool             `json:"abandonment,omitempty"`
	EffectiveBudget   *EffectiveBudget `json:"effective_budget,omitempty"`
	TranscriptPointer string           `json:"transcript_pointer,omitempty"`
	CreatedAt         string           `json:"created_at"`
}

type TaskReport struct {
	SchemaVersion         int                   `json:"schema_version"`
	TaskID                string                `json:"task_id"`
	SessionID             string                `json:"session_id"`
	ParentSessionID       string                `json:"parent_session_id,omitempty"`
	QueueJobID            string                `json:"queue_job_id,omitempty"`
	AgentName             string                `json:"agent_name,omitempty"`
	AgentRole             string                `json:"agent_role,omitempty"`
	Provider              string                `json:"provider,omitempty"`
	Model                 string                `json:"model,omitempty"`
	Status                string                `json:"status"`
	SessionStatus         string                `json:"session_status,omitempty"`
	OriginalGoal          string                `json:"original_goal"`
	CriteriaChecklist     []TaskReportCriterion `json:"criteria_checklist,omitempty"`
	TouchedWorkspacePaths []string              `json:"touched_workspace_paths,omitempty"`
	Blocker               *TaskBlockerReceipt   `json:"blocker,omitempty"`
	FinalReply            string                `json:"final_reply"`
	ReplyTruncated        bool                  `json:"reply_truncated,omitempty"`
	OriginalReplyBytes    int                   `json:"original_reply_bytes,omitempty"`
	OriginalReplyTokens   int                   `json:"original_reply_tokens,omitempty"`
	OmittedReplyBytes     int                   `json:"omitted_reply_bytes,omitempty"`
	HeadExcerpt           string                `json:"head_excerpt,omitempty"`
	TailExcerpt           string                `json:"tail_excerpt,omitempty"`
	TranscriptPointer     string                `json:"transcript_pointer"`
	EffectiveBudget       *EffectiveBudget      `json:"effective_budget,omitempty"`
	CreatedAt             string                `json:"created_at"`
	UpdatedAt             string                `json:"updated_at"`
}

func EstimateTokensFromBytes(byteCount int) int {
	if byteCount <= 0 {
		return 0
	}
	return (byteCount + TaskReportBytesPerToken - 1) / TaskReportBytesPerToken
}

func EstimateTokensFromText(text string) int {
	return EstimateTokensFromBytes(len(text))
}

func TruncateTaskReportReply(rawReply, transcriptPointer string) (finalReply, headExcerpt, tailExcerpt string, truncated bool, originalBytes, originalTokens, omittedBytes int) {
	cleaned := strings.ToValidUTF8(rawReply, "\uFFFD")
	originalBytes = len(cleaned)
	originalTokens = EstimateTokensFromBytes(originalBytes)
	if originalBytes <= TaskReportMaxReplyBytes {
		return cleaned, "", "", false, originalBytes, originalTokens, 0
	}
	headLimit := TaskReportExcerptBytes
	tailLimit := TaskReportExcerptBytes
	if headLimit+tailLimit >= originalBytes {
		headLimit = originalBytes / 2
		tailLimit = originalBytes - headLimit
	}
	headExcerpt = prefixUTF8AtBoundary(cleaned, headLimit)
	tailExcerpt = suffixUTF8AtBoundary(cleaned, tailLimit)
	omittedBytes = originalBytes - len(headExcerpt) - len(tailExcerpt)
	omittedTokens := EstimateTokensFromBytes(omittedBytes)
	pointer := strings.TrimSpace(transcriptPointer)
	if pointer == "" {
		pointer = "messages.jsonl"
	}
	marker := fmt.Sprintf("\n[... %d bytes (~%d tokens) omitted by 4,000-token <task-report> cap; read-only raw transcript: %s ...]\n", omittedBytes, omittedTokens, pointer)
	for len(headExcerpt)+len(marker)+len(tailExcerpt) > TaskReportMaxReplyBytes && (len(headExcerpt) > 0 || len(tailExcerpt) > 0) {
		if len(tailExcerpt) > len(headExcerpt) {
			tailExcerpt = suffixUTF8AtBoundary(tailExcerpt, len(tailExcerpt)-1)
		} else {
			headExcerpt = prefixUTF8AtBoundary(headExcerpt, len(headExcerpt)-1)
		}
		omittedBytes = originalBytes - len(headExcerpt) - len(tailExcerpt)
		omittedTokens = EstimateTokensFromBytes(omittedBytes)
		marker = fmt.Sprintf("\n[... %d bytes (~%d tokens) omitted by 4,000-token <task-report> cap; read-only raw transcript: %s ...]\n", omittedBytes, omittedTokens, pointer)
	}
	finalReply = headExcerpt + marker + tailExcerpt
	if len(finalReply) > TaskReportMaxReplyBytes {
		finalReply = prefixUTF8AtBoundary(finalReply, TaskReportMaxReplyBytes)
	}
	return finalReply, headExcerpt, tailExcerpt, true, originalBytes, originalTokens, omittedBytes
}

func BoundedTaskReportGoal(rawGoal string) string {
	cleaned := strings.TrimSpace(strings.ToValidUTF8(rawGoal, "\uFFFD"))
	if len(cleaned) <= TaskReportGoalMaxBytes {
		return cleaned
	}
	return prefixUTF8AtBoundary(cleaned, TaskReportGoalMaxBytes-3) + "..."
}

func FormatTaskReportBlock(report TaskReport) string {
	payload, err := json.MarshalIndent(report, "", "  ")
	if err != nil {
		return fmt.Sprintf("<task-report task_id=%q status=%q />", report.TaskID, report.Status)
	}
	return fmt.Sprintf("<task-report task_id=%q session_id=%q status=%q>\n%s\n</task-report>", report.TaskID, report.SessionID, report.Status, string(payload))
}

func CloneTaskBlockerReceipt(input *TaskBlockerReceipt) *TaskBlockerReceipt {
	if input == nil {
		return nil
	}
	clone := *input
	if input.Details != nil {
		clone.Details = append([]string(nil), input.Details...)
	}
	clone.EffectiveBudget = CloneEffectiveBudget(input.EffectiveBudget)
	return &clone
}

func CloneTaskReport(input *TaskReport) *TaskReport {
	if input == nil {
		return nil
	}
	clone := *input
	if input.CriteriaChecklist != nil {
		clone.CriteriaChecklist = append([]TaskReportCriterion(nil), input.CriteriaChecklist...)
	}
	if input.TouchedWorkspacePaths != nil {
		clone.TouchedWorkspacePaths = append([]string(nil), input.TouchedWorkspacePaths...)
	}
	clone.Blocker = CloneTaskBlockerReceipt(input.Blocker)
	clone.EffectiveBudget = CloneEffectiveBudget(input.EffectiveBudget)
	return &clone
}

func ValidateTaskBlockerReceipt(receipt *TaskBlockerReceipt) error {
	if receipt == nil {
		return nil
	}
	if receipt.SchemaVersion <= 0 {
		return errors.New("blocker receipt schema_version must be positive")
	}
	if strings.TrimSpace(receipt.TaskID) == "" {
		return errors.New("blocker receipt task_id is required")
	}
	if strings.TrimSpace(receipt.SessionID) != "" {
		if err := validateStoreID("blocker receipt session", receipt.SessionID); err != nil {
			return err
		}
	}
	if strings.TrimSpace(receipt.Code) == "" {
		return errors.New("blocker receipt code is required")
	}
	if strings.TrimSpace(receipt.Reason) == "" {
		return errors.New("blocker receipt reason is required")
	}
	if strings.TrimSpace(receipt.TranscriptPointer) != "" {
		if cleaned, ok := CleanRelativePath(receipt.TranscriptPointer); !ok || cleaned != receipt.TranscriptPointer {
			return fmt.Errorf("blocker receipt transcript_pointer %q must be a clean relative path", receipt.TranscriptPointer)
		}
	}
	if _, err := time.Parse(time.RFC3339Nano, receipt.CreatedAt); err != nil {
		return fmt.Errorf("blocker receipt created_at must be RFC3339Nano: %w", err)
	}
	if err := ValidateEffectiveBudget(receipt.EffectiveBudget); err != nil {
		return err
	}
	return nil
}

// CleanRelativePath normalizes raw into a forward-slash relative path and
// rejects blank, ".", absolute, volume-prefixed, and ".."-escaping paths.
func CleanRelativePath(raw string) (string, bool) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || strings.HasPrefix(trimmed, "/") || strings.HasPrefix(trimmed, "\\") || filepath.IsAbs(trimmed) || filepath.VolumeName(trimmed) != "" {
		return "", false
	}
	if len(trimmed) >= 2 && ((trimmed[0] >= 'a' && trimmed[0] <= 'z') || (trimmed[0] >= 'A' && trimmed[0] <= 'Z')) && trimmed[1] == ':' {
		return "", false
	}
	cleaned := path.Clean(strings.ReplaceAll(trimmed, "\\", "/"))
	if cleaned == "" || cleaned == "." || cleaned == ".." || strings.HasPrefix(cleaned, "../") || strings.HasPrefix(cleaned, "/") {
		return "", false
	}
	return cleaned, true
}

func ValidateTaskReport(report *TaskReport) error {
	if report == nil {
		return nil
	}
	if report.SchemaVersion <= 0 {
		return errors.New("task report schema_version must be positive")
	}
	if strings.TrimSpace(report.TaskID) == "" {
		return errors.New("task report task_id is required")
	}
	if err := validateStoreID("task report session", report.SessionID); err != nil {
		return err
	}
	if strings.TrimSpace(report.ParentSessionID) != "" {
		if err := validateStoreID("task report parent session", report.ParentSessionID); err != nil {
			return err
		}
	}
	if strings.TrimSpace(report.QueueJobID) != "" {
		if err := validateStoreID("task report queue job", report.QueueJobID); err != nil {
			return err
		}
	}
	switch report.Status {
	case TaskReportStatusCompleted,
		TaskReportStatusFailed,
		TaskReportStatusCancelled,
		TaskReportStatusWaitingApproval,
		TaskReportStatusWaitingInput,
		TaskReportStatusBlocked,
		TaskReportStatusRunning:
	default:
		return fmt.Errorf("invalid task report status %q", report.Status)
	}
	if len(report.FinalReply) > TaskReportMaxReplyBytes {
		return fmt.Errorf("task report final_reply (%d bytes) exceeds 4,000-token cap (%d bytes)", len(report.FinalReply), TaskReportMaxReplyBytes)
	}
	if strings.TrimSpace(report.TranscriptPointer) == "" {
		return errors.New("task report transcript_pointer is required")
	}
	if cleaned, ok := CleanRelativePath(report.TranscriptPointer); !ok || cleaned != report.TranscriptPointer {
		return fmt.Errorf("task report transcript_pointer %q must be a clean relative path", report.TranscriptPointer)
	}
	for _, touched := range report.TouchedWorkspacePaths {
		if cleaned, ok := CleanRelativePath(touched); !ok || cleaned != touched {
			return fmt.Errorf("task report touched_workspace_paths entry %q must be a clean workspace-relative path", touched)
		}
	}
	if _, err := time.Parse(time.RFC3339Nano, report.CreatedAt); err != nil {
		return fmt.Errorf("task report created_at must be RFC3339Nano: %w", err)
	}
	if _, err := time.Parse(time.RFC3339Nano, report.UpdatedAt); err != nil {
		return fmt.Errorf("task report updated_at must be RFC3339Nano: %w", err)
	}
	if err := ValidateTaskBlockerReceipt(report.Blocker); err != nil {
		return err
	}
	if err := ValidateEffectiveBudget(report.EffectiveBudget); err != nil {
		return err
	}
	return nil
}

// IsHumanWaitState reports whether a session is parked waiting on human approval
// (e.g. Plan Mode approval) or a human question/decision (Plan Mode input or
// model await_input). Active execution concurrency slots are yielded in this state.
func IsHumanWaitState(state State) bool {
	if state.Status != StatusAwaitingInput {
		return false
	}
	switch strings.TrimSpace(state.Phase) {
	case "plan_approval", "plan_input", "model_wait":
		return true
	}
	idle := strings.TrimSpace(state.IdleReason)
	return idle == "approval_content_changed" || strings.HasPrefix(idle, "model_requested_")
}

// HumanWaitCategory classifies a human-wait state for turn-boundary ordering.
func HumanWaitCategory(state State) string {
	if !IsHumanWaitState(state) {
		return ""
	}
	if state.Phase == "plan_approval" || state.IdleReason == "approval_content_changed" {
		return TaskReportStatusWaitingApproval
	}
	return TaskReportStatusWaitingInput
}

// TranscriptPointer returns a portable, read-only session-store relative path
// to the child session's persisted raw transcript (never containing host home/root).
func (s *Store) TranscriptPointer(sessionID string) string {
	return filepath.ToSlash(filepath.Join("sessions", strings.TrimSpace(sessionID), "messages.jsonl"))
}

// TranscriptFilePath resolves the local filesystem path to a session's raw messages.jsonl.
func (s *Store) TranscriptFilePath(sessionID string) (string, error) {
	return s.sessionPath(sessionID, "messages.jsonl")
}

func (s *Store) SaveTaskReport(sessionID string, report TaskReport) error {
	if report.SchemaVersion == 0 {
		report.SchemaVersion = TaskReportSchemaVersion
	}
	if strings.TrimSpace(report.SessionID) == "" {
		report.SessionID = sessionID
	}
	if strings.TrimSpace(report.TaskID) == "" {
		if strings.TrimSpace(report.QueueJobID) != "" {
			report.TaskID = report.QueueJobID
		} else {
			report.TaskID = sessionID
		}
	}
	if strings.TrimSpace(report.TranscriptPointer) == "" {
		report.TranscriptPointer = s.TranscriptPointer(sessionID)
	}
	now := time.Now().UTC().Format(time.RFC3339Nano)
	if strings.TrimSpace(report.CreatedAt) == "" {
		report.CreatedAt = now
	}
	report.UpdatedAt = now
	if err := ValidateTaskReport(&report); err != nil {
		return fmt.Errorf("validate task-report.json: %w", err)
	}
	path, err := s.sessionPath(sessionID, "task-report.json")
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if report.Blocker != nil {
		blockerPath, blockerErr := s.sessionPath(sessionID, "blocker-receipt.json")
		if blockerErr != nil {
			return blockerErr
		}
		if err := s.writeJSONFile(blockerPath, *report.Blocker); err != nil {
			return err
		}
	}
	return s.writeJSONFile(path, report)
}

func (s *Store) LoadTaskReport(sessionID string) (TaskReport, error) {
	path, err := s.sessionPath(sessionID, "task-report.json")
	if err != nil {
		return TaskReport{}, err
	}
	var report TaskReport
	if err := readJSONFile(path, &report); err != nil {
		return TaskReport{}, err
	}
	if err := ValidateTaskReport(&report); err != nil {
		return TaskReport{}, fmt.Errorf("validate task-report.json: %w", err)
	}
	return report, nil
}

func (s *Store) LoadTaskReportOptional(sessionID string) (*TaskReport, error) {
	report, err := s.LoadTaskReport(sessionID)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	return &report, nil
}

func (s *Store) SaveBlockerReceipt(sessionID string, receipt TaskBlockerReceipt) error {
	if receipt.SchemaVersion == 0 {
		receipt.SchemaVersion = BlockerReceiptVersion
	}
	if strings.TrimSpace(receipt.SessionID) == "" {
		receipt.SessionID = sessionID
	}
	if strings.TrimSpace(receipt.TaskID) == "" {
		if strings.TrimSpace(receipt.QueueJobID) != "" {
			receipt.TaskID = receipt.QueueJobID
		} else {
			receipt.TaskID = sessionID
		}
	}
	if strings.TrimSpace(receipt.TranscriptPointer) == "" {
		receipt.TranscriptPointer = s.TranscriptPointer(sessionID)
	}
	if strings.TrimSpace(receipt.CreatedAt) == "" {
		receipt.CreatedAt = time.Now().UTC().Format(time.RFC3339Nano)
	}
	if err := ValidateTaskBlockerReceipt(&receipt); err != nil {
		return fmt.Errorf("validate blocker-receipt.json: %w", err)
	}
	path, err := s.sessionPath(sessionID, "blocker-receipt.json")
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.writeJSONFile(path, receipt)
}

func (s *Store) LoadBlockerReceipt(sessionID string) (TaskBlockerReceipt, error) {
	path, err := s.sessionPath(sessionID, "blocker-receipt.json")
	if err != nil {
		return TaskBlockerReceipt{}, err
	}
	var receipt TaskBlockerReceipt
	if err := readJSONFile(path, &receipt); err != nil {
		return TaskBlockerReceipt{}, err
	}
	if err := ValidateTaskBlockerReceipt(&receipt); err != nil {
		return TaskBlockerReceipt{}, fmt.Errorf("validate blocker-receipt.json: %w", err)
	}
	return receipt, nil
}

func prefixUTF8AtBoundary(input string, maxBytes int) string {
	if maxBytes <= 0 || input == "" {
		return ""
	}
	if len(input) <= maxBytes {
		return input
	}
	cut := maxBytes
	for cut > 0 && !utf8.RuneStart(input[cut]) {
		cut--
	}
	return input[:cut]
}

func suffixUTF8AtBoundary(input string, maxBytes int) string {
	if maxBytes <= 0 || input == "" {
		return ""
	}
	if len(input) <= maxBytes {
		return input
	}
	start := len(input) - maxBytes
	for start < len(input) && !utf8.RuneStart(input[start]) {
		start++
	}
	return input[start:]
}
