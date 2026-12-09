package runtime

import (
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"aegis-agent/internal/session"
)

func buildAndPersistChildTaskReport(
	store *session.Store,
	meta session.SessionMetadata,
	state session.State,
	rawPrompt string,
	rawFinalReply string,
	explicitBlocker *session.TaskBlockerReceipt,
	visiblePaths []string,
) (*session.TaskReport, error) {
	if store == nil || strings.TrimSpace(meta.ParentSessionID) == "" {
		return nil, nil
	}
	if latestMeta, err := store.LoadMetadata(meta.ID); err == nil {
		meta = latestMeta
	}
	taskID := firstNonEmpty(meta.QueueJobID, meta.ID)
	status := canonicalTaskReportStatus(state)
	goalText := resolveChildOriginalGoal(store, meta, rawPrompt)
	checklist := collectChildCriteriaChecklist(store, meta.ID)
	touched := collectChildTouchedWorkspacePaths(store, meta.ID, visiblePaths)
	existing, _ := store.LoadTaskReportOptional(meta.ID)
	if fromTranscript := extractLatestChildFinalReply(store, meta.ID, state); len(fromTranscript) > len(rawFinalReply) {
		rawFinalReply = fromTranscript
	}
	pointer := store.TranscriptPointer(meta.ID)
	finalReply, headExcerpt, tailExcerpt, truncated, origBytes, origTokens, omittedBytes := session.TruncateTaskReportReply(rawFinalReply, pointer)
	if !truncated && existing != nil && existing.ReplyTruncated && rawFinalReply == existing.FinalReply {
		finalReply = existing.FinalReply
		headExcerpt = existing.HeadExcerpt
		tailExcerpt = existing.TailExcerpt
		truncated = true
		origBytes = existing.OriginalReplyBytes
		origTokens = existing.OriginalReplyTokens
		omittedBytes = existing.OmittedReplyBytes
	}
	now := time.Now().UTC().Format(time.RFC3339Nano)

	blocker := session.CloneTaskBlockerReceipt(explicitBlocker)
	if blocker == nil && status != session.TaskReportStatusCompleted {
		blocker = synthesizeChildBlockerReceipt(taskID, meta, state, status, rawFinalReply, pointer, now)
	}
	if blocker != nil {
		if blocker.SchemaVersion == 0 {
			blocker.SchemaVersion = session.BlockerReceiptVersion
		}
		if strings.TrimSpace(blocker.TaskID) == "" {
			blocker.TaskID = taskID
		}
		if strings.TrimSpace(blocker.SessionID) == "" {
			blocker.SessionID = meta.ID
		}
		blocker.ParentSessionID = meta.ParentSessionID
		blocker.QueueJobID = meta.QueueJobID
		blocker.TranscriptPointer = pointer
		if blocker.EffectiveBudget == nil {
			blocker.EffectiveBudget = session.CloneEffectiveBudget(meta.EffectiveBudget)
		}
		if strings.TrimSpace(blocker.CreatedAt) == "" {
			blocker.CreatedAt = now
		}
	}

	report := session.TaskReport{
		SchemaVersion:         session.TaskReportSchemaVersion,
		TaskID:                taskID,
		SessionID:             meta.ID,
		ParentSessionID:       meta.ParentSessionID,
		QueueJobID:            meta.QueueJobID,
		AgentName:             meta.AgentName,
		AgentRole:             meta.AgentRole,
		Provider:              meta.Provider,
		Model:                 meta.Model,
		Status:                status,
		SessionStatus:         state.Status,
		OriginalGoal:          goalText,
		CriteriaChecklist:     checklist,
		TouchedWorkspacePaths: touched,
		Blocker:               blocker,
		FinalReply:            finalReply,
		ReplyTruncated:        truncated,
		OriginalReplyBytes:    origBytes,
		OriginalReplyTokens:   origTokens,
		OmittedReplyBytes:     omittedBytes,
		HeadExcerpt:           headExcerpt,
		TailExcerpt:           tailExcerpt,
		TranscriptPointer:     pointer,
		EffectiveBudget:       session.CloneEffectiveBudget(meta.EffectiveBudget),
		CreatedAt:             now,
		UpdatedAt:             now,
	}
	if existing != nil && strings.TrimSpace(existing.CreatedAt) != "" {
		report.CreatedAt = existing.CreatedAt
	}
	if err := store.SaveTaskReport(meta.ID, report); err != nil {
		return nil, err
	}
	return &report, nil
}

func canonicalTaskReportStatus(state session.State) string {
	switch state.Status {
	case session.StatusCompleted:
		return session.TaskReportStatusCompleted
	case session.StatusFailed:
		return session.TaskReportStatusFailed
	case session.StatusCancelled:
		return session.TaskReportStatusCancelled
	case session.StatusAwaitingInput:
		if cat := session.HumanWaitCategory(state); cat != "" {
			return cat
		}
		return session.TaskReportStatusBlocked
	default:
		return session.TaskReportStatusBlocked
	}
}

func resolveChildOriginalGoal(store *session.Store, meta session.SessionMetadata, rawPrompt string) string {
	if strings.TrimSpace(rawPrompt) != "" {
		return session.BoundedTaskReportGoal(rawPrompt)
	}
	if goal, err := loadGoalOptional(store, meta.ID); err == nil && goal != nil && strings.TrimSpace(goal.Objective) != "" {
		return session.BoundedTaskReportGoal(goal.Objective)
	}
	if strings.TrimSpace(meta.QueueJobID) != "" {
		if job, err := store.LoadJobCoordinationSnapshot(meta.QueueJobID); err == nil && strings.TrimSpace(job.Prompt) != "" {
			return session.BoundedTaskReportGoal(job.Prompt)
		}
	}
	if messages, err := store.LoadMessages(meta.ID); err == nil {
		for _, msg := range messages {
			if msg.Role != "user" || strings.TrimSpace(msg.Text) == "" {
				continue
			}
			source, _ := msg.Meta["source"].(string)
			if source == "harness_reminder" || source == "background_results" || source == "compaction_summary" {
				continue
			}
			return session.BoundedTaskReportGoal(msg.Text)
		}
	}
	return ""
}

func collectChildCriteriaChecklist(store *session.Store, sessionID string) []session.TaskReportCriterion {
	var out []session.TaskReportCriterion
	if goal, err := loadGoalOptional(store, sessionID); err == nil && goal != nil {
		for _, criterion := range goal.SuccessCriteria {
			if strings.TrimSpace(criterion.Text) == "" {
				continue
			}
			out = append(out, session.TaskReportCriterion{
				ID:       criterion.ID,
				Text:     criterion.Text,
				Status:   firstNonEmpty(criterion.Status, "pending"),
				Required: criterion.Required,
			})
		}
	}
	if artifacts, err := store.LoadArtifactTracker(sessionID); err == nil {
		for _, artifact := range artifacts {
			label := firstNonEmpty(artifact.DisplayPath, artifact.Path)
			if strings.TrimSpace(label) == "" {
				continue
			}
			status := "pending"
			if artifact.Status.Present && artifact.Status.TouchedBySession && artifact.Status.ValidationStatus != "invalid" {
				status = "completed"
			}
			out = append(out, session.TaskReportCriterion{
				ID:       "artifact:" + filepath.ToSlash(label),
				Text:     "Deliverable artifact " + filepath.ToSlash(label),
				Status:   status,
				Required: artifact.Required,
			})
		}
	}
	if todo, err := store.LoadTodo(sessionID); err == nil {
		for idx, item := range todo {
			if strings.TrimSpace(item.Content) == "" {
				continue
			}
			out = append(out, session.TaskReportCriterion{
				ID:     fmt.Sprintf("todo_%d", idx+1),
				Text:   item.Content,
				Status: firstNonEmpty(item.Status, "pending"),
			})
		}
	}
	if tasks, err := store.ListTasks(sessionID); err == nil {
		for _, task := range tasks {
			if strings.TrimSpace(task.Subject) == "" {
				continue
			}
			out = append(out, session.TaskReportCriterion{
				ID:     task.ID,
				Text:   task.Subject,
				Status: firstNonEmpty(task.Status, "pending"),
			})
		}
	}
	return out
}

func collectChildTouchedWorkspacePaths(store *session.Store, sessionID string, visiblePaths []string) []string {
	var paths []string
	if changes, err := store.LoadFileChanges(sessionID); err == nil {
		for _, change := range changes {
			if cleaned, ok := session.CleanRelativePath(change.Path); ok {
				paths = append(paths, cleaned)
			}
		}
	}
	for _, visible := range visiblePaths {
		if cleaned, ok := session.CleanRelativePath(visible); ok {
			paths = append(paths, cleaned)
		}
	}
	return uniqueRelativePaths(paths)
}

func synthesizeChildBlockerReceipt(
	taskID string,
	meta session.SessionMetadata,
	state session.State,
	reportStatus string,
	rawReply string,
	pointer string,
	now string,
) *session.TaskBlockerReceipt {
	reasonCode := firstNonEmpty(state.IncompleteReason, state.PauseReason, state.IdleReason)
	if session.IsChildSubBudgetTerminalReason(reasonCode) {
		return buildSubBudgetBlockerReceipt(taskID, meta, reasonCode, pointer, now)
	}
	if session.IsChildBudgetPauseReason(reasonCode) {
		return &session.TaskBlockerReceipt{
			SchemaVersion:     session.BlockerReceiptVersion,
			TaskID:            taskID,
			SessionID:         meta.ID,
			ParentSessionID:   meta.ParentSessionID,
			QueueJobID:        meta.QueueJobID,
			Code:              reasonCode,
			Category:          "child_budget_paused",
			Reason:            fmt.Sprintf("Child session paused on %s.", reasonCode),
			ResumeCondition:   "Extend child budget via agent_prompt.budget_extension or settle via agent_stop.",
			EffectiveBudget:   session.CloneEffectiveBudget(meta.EffectiveBudget),
			TranscriptPointer: pointer,
			CreatedAt:         now,
		}
	}
	switch reportStatus {
	case session.TaskReportStatusWaitingApproval:
		return &session.TaskBlockerReceipt{
			SchemaVersion:     session.BlockerReceiptVersion,
			TaskID:            taskID,
			SessionID:         meta.ID,
			ParentSessionID:   meta.ParentSessionID,
			QueueJobID:        meta.QueueJobID,
			Code:              "plan_approval_pending",
			Category:          session.TaskReportStatusWaitingApproval,
			Reason:            firstNonEmpty(rawReply, state.LastAssistantExcerpt, "Child session is awaiting Plan Mode approval."),
			ResumeCondition:   "Approve, revise, or cancel the child Plan Mode submission.",
			EffectiveBudget:   session.CloneEffectiveBudget(meta.EffectiveBudget),
			TranscriptPointer: pointer,
			CreatedAt:         now,
		}
	case session.TaskReportStatusWaitingInput:
		return &session.TaskBlockerReceipt{
			SchemaVersion:     session.BlockerReceiptVersion,
			TaskID:            taskID,
			SessionID:         meta.ID,
			ParentSessionID:   meta.ParentSessionID,
			QueueJobID:        meta.QueueJobID,
			Code:              firstNonEmpty(reasonCode, "user_input_pending"),
			Category:          session.TaskReportStatusWaitingInput,
			Reason:            firstNonEmpty(rawReply, state.LastAssistantExcerpt, "Child session is awaiting user input."),
			ResumeCondition:   "Supply the requested user answer or redirect via agent_prompt.",
			EffectiveBudget:   session.CloneEffectiveBudget(meta.EffectiveBudget),
			TranscriptPointer: pointer,
			CreatedAt:         now,
		}
	case session.TaskReportStatusCancelled:
		return &session.TaskBlockerReceipt{
			SchemaVersion:     session.BlockerReceiptVersion,
			TaskID:            taskID,
			SessionID:         meta.ID,
			ParentSessionID:   meta.ParentSessionID,
			QueueJobID:        meta.QueueJobID,
			Code:              "cancelled",
			Category:          "cancelled",
			Reason:            firstNonEmpty(state.LastError, rawReply, "Child task was cancelled."),
			Abandonment:       true,
			EffectiveBudget:   session.CloneEffectiveBudget(meta.EffectiveBudget),
			TranscriptPointer: pointer,
			CreatedAt:         now,
		}
	case session.TaskReportStatusFailed:
		code := firstNonEmpty(reasonCode, "execution_failed")
		cat := "execution_failed"
		if code == "interrupted_round" {
			cat = "crash_recovery"
		}
		return &session.TaskBlockerReceipt{
			SchemaVersion:     session.BlockerReceiptVersion,
			TaskID:            taskID,
			SessionID:         meta.ID,
			ParentSessionID:   meta.ParentSessionID,
			QueueJobID:        meta.QueueJobID,
			Code:              code,
			Category:          cat,
			Reason:            firstNonEmpty(state.LastError, rawReply, "Child execution failed."),
			Abandonment:       true,
			EffectiveBudget:   session.CloneEffectiveBudget(meta.EffectiveBudget),
			TranscriptPointer: pointer,
			CreatedAt:         now,
		}
	default:
		return &session.TaskBlockerReceipt{
			SchemaVersion:     session.BlockerReceiptVersion,
			TaskID:            taskID,
			SessionID:         meta.ID,
			ParentSessionID:   meta.ParentSessionID,
			QueueJobID:        meta.QueueJobID,
			Code:              firstNonEmpty(reasonCode, "blocked"),
			Category:          session.TaskReportStatusBlocked,
			Reason:            firstNonEmpty(state.LastError, rawReply, state.LastAssistantExcerpt, "Child session is blocked."),
			ResumeCondition:   "Continue or redirect the child session via agent_prompt or stop via agent_stop.",
			EffectiveBudget:   session.CloneEffectiveBudget(meta.EffectiveBudget),
			TranscriptPointer: pointer,
			CreatedAt:         now,
		}
	}
}

func buildSubBudgetBlockerReceipt(
	taskID string,
	meta session.SessionMetadata,
	reason string,
	pointer string,
	now string,
) *session.TaskBlockerReceipt {
	var details []string
	budget := session.CloneEffectiveBudget(meta.EffectiveBudget)
	if budget != nil {
		if budget.MaxTokens > 0 {
			details = append(details, fmt.Sprintf("tokens=%d/%d", budget.UsedTokens, budget.MaxTokens))
		}
		if budget.MaxRequests > 0 {
			details = append(details, fmt.Sprintf("requests=%d/%d", budget.UsedRequests, budget.MaxRequests))
		}
		if strings.TrimSpace(budget.LeaseExpiresAt) != "" {
			details = append(details, "lease_expires_at="+budget.LeaseExpiresAt)
		}
		if strings.TrimSpace(budget.HeartbeatAt) != "" && budget.HeartbeatTTLMS > 0 {
			details = append(details, fmt.Sprintf("heartbeat_at=%s (ttl_ms=%d)", budget.HeartbeatAt, budget.HeartbeatTTLMS))
		}
	}
	summary := fmt.Sprintf("Child terminated cleanly after reaching per-child sub-budget/lease cap (%s); parent remaining budget preserved.", reason)
	return &session.TaskBlockerReceipt{
		SchemaVersion:     session.BlockerReceiptVersion,
		TaskID:            taskID,
		SessionID:         meta.ID,
		ParentSessionID:   meta.ParentSessionID,
		QueueJobID:        meta.QueueJobID,
		Code:              reason,
		Category:          "sub_budget_exhausted",
		Reason:            summary,
		Details:           details,
		Abandonment:       true,
		EffectiveBudget:   budget,
		TranscriptPointer: pointer,
		CreatedAt:         now,
	}
}

func extractLatestChildFinalReply(store *session.Store, sessionID string, state session.State) string {
	if store != nil {
		if messages, err := store.LoadMessages(sessionID); err == nil {
			for i := len(messages) - 1; i >= 0; i-- {
				msg := messages[i]
				if msg.Role == "tool" {
					for j := len(msg.ToolResults) - 1; j >= 0; j-- {
						res := msg.ToolResults[j]
						if res.Name == "finish" && !res.IsError && strings.TrimSpace(res.DisplayOutput) != "" {
							return res.DisplayOutput
						}
					}
				}
				if msg.Role == "assistant" && strings.TrimSpace(msg.Text) != "" {
					return msg.Text
				}
			}
		}
	}
	return firstNonEmpty(state.LastAssistantExcerpt, state.LastError)
}
