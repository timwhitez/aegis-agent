package runtime

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"aegis-agent/internal/events"
	"aegis-agent/internal/fileutil"
	"aegis-agent/internal/procutil"
	"aegis-agent/internal/session"
	"aegis-agent/internal/tools"
)

var ErrChildSlotCapacity = errors.New("max active children reached")

type DelegateRequest struct {
	ParentSessionID string
	Prompt          string
	AgentName       string
	AgentRole       string
	Provider        string
	Model           string
	WorkerProfile   string
	Workdir         string
	SystemOverride  string
	Background      bool
	WaitMode        string
	ResumeParent    bool
	Mode            string
	IsolationMode   string
	IsolationRoot   string
	SubBudget       *session.ChildSubBudget
	PlanMode        *session.PlanModeDraft
}

type DelegateResult struct {
	SessionID       string                   `json:"session_id,omitempty"`
	QueueJobID      string                   `json:"queue_job_id,omitempty"`
	Status          string                   `json:"status,omitempty"`
	FinalText       string                   `json:"final_text,omitempty"`
	LastError       string                   `json:"last_error,omitempty"`
	Workdir         string                   `json:"workdir,omitempty"`
	VisiblePaths    []string                 `json:"visible_paths,omitempty"`
	AgentRole       string                   `json:"agent_role,omitempty"`
	ToolProfile     string                   `json:"tool_profile,omitempty"`
	TaskReport      *session.TaskReport      `json:"task_report,omitempty"`
	EffectiveBudget *session.EffectiveBudget `json:"effective_budget,omitempty"`
}

type ChildrenResult struct {
	Sessions []session.SessionSummary `json:"sessions"`
	Jobs     []session.QueueJob       `json:"jobs"`
}

func (r *Runner) Delegate(ctx context.Context, req DelegateRequest) (DelegateResult, error) {
	result, err := r.SpawnAgent(ctx, tools.AgentSpawnRequest{
		ParentSessionID: req.ParentSessionID,
		Prompt:          req.Prompt,
		AgentName:       req.AgentName,
		AgentRole:       req.AgentRole,
		Provider:        normalizeProviderOverride(req.Provider),
		Model:           normalizeModelOverride(req.Model),
		WorkerProfile:   strings.TrimSpace(req.WorkerProfile),
		Workdir:         req.Workdir,
		SystemOverride:  req.SystemOverride,
		Background:      req.Background,
		WaitMode:        req.WaitMode,
		ResumeParent:    req.ResumeParent,
		Mode:            req.Mode,
		IsolationMode:   req.IsolationMode,
		IsolationRoot:   req.IsolationRoot,
		SubBudget:       req.SubBudget,
		PlanMode:        req.PlanMode,
	})
	return DelegateResult{
		SessionID:       result.SessionID,
		QueueJobID:      result.QueueJobID,
		Status:          result.Status,
		FinalText:       result.FinalText,
		LastError:       result.LastError,
		Workdir:         result.Workdir,
		VisiblePaths:    append([]string(nil), result.VisiblePaths...),
		AgentRole:       result.AgentRole,
		ToolProfile:     result.ToolProfile,
		TaskReport:      session.CloneTaskReport(result.TaskReport),
		EffectiveBudget: session.CloneEffectiveBudget(result.EffectiveBudget),
	}, err
}

func (r *Runner) SpawnAgent(ctx context.Context, req tools.AgentSpawnRequest) (tools.AgentSpawnResult, error) {
	if strings.TrimSpace(req.ParentSessionID) == "" {
		return tools.AgentSpawnResult{}, errors.New("parent session id is required")
	}
	if strings.TrimSpace(req.Prompt) == "" {
		return tools.AgentSpawnResult{}, errors.New("prompt is required")
	}
	if err := r.rejectParentLinkedActionDuringPendingPlanMode(req.ParentSessionID, "agent_spawn"); err != nil {
		return tools.AgentSpawnResult{}, err
	}
	agentRole, err := normalizeAgentRole(req.AgentRole, req.AgentName)
	if err != nil {
		return tools.AgentSpawnResult{}, err
	}
	req.AgentRole = agentRole
	toolProfile, err := resolveAgentToolProfile(req.AgentRole, "")
	if err != nil {
		return tools.AgentSpawnResult{}, err
	}
	parentMeta, err := r.store.LoadMetadata(req.ParentSessionID)
	if err != nil {
		return tools.AgentSpawnResult{}, err
	}
	if isNestedAgentParent(parentMeta) {
		return tools.AgentSpawnResult{}, errors.New("nested sub-agents are not allowed; only the root master session can create sub-agents")
	}
	workdir, err := resolveRequestedWorkdir(req.Workdir, &parentMeta)
	if err != nil {
		return tools.AgentSpawnResult{}, err
	}
	mode, err := normalizeAndValidateRunMode(req.Mode, session.ModeExec)
	if err != nil {
		return tools.AgentSpawnResult{}, err
	}
	isolationMode, err := normalizeAndValidateIsolationMode(req.IsolationMode, isolationFallbackForAgentRole(req.AgentRole, "auto"))
	if err != nil {
		return tools.AgentSpawnResult{}, err
	}
	waitMode, err := normalizeAndValidateParentWaitMode(req.WaitMode)
	if err != nil {
		return tools.AgentSpawnResult{}, err
	}
	providerOverrideForOpts := req.Provider
	if strings.TrimSpace(req.WorkerProfile) != "" && !strings.EqualFold(strings.TrimSpace(req.WorkerProfile), "default") {
		providerOverrideForOpts = req.WorkerProfile
	}
	providerName, modelName, providerCfg, profileOpts, err := resolveDelegatedProviderAndModel(r.cfg, &parentMeta, req.Provider, req.Model, req.WorkerProfile, req.AgentRole)
	if err != nil {
		return tools.AgentSpawnResult{}, WrapConfigError(err)
	}
	providerOptions, err := resolvedChildProviderOptions(r.cfg, &parentMeta, providerName, modelName, providerCfg, req.AgentRole, providerOverrideForOpts, profileOpts)
	if err != nil {
		return tools.AgentSpawnResult{}, err
	}
	if req.Background {
		job, err := r.QueueSubmit(ctx, QueueSubmitRequest{
			ParentSessionID: req.ParentSessionID,
			Prompt:          req.Prompt,
			AgentName:       req.AgentName,
			AgentRole:       req.AgentRole,
			ToolProfile:     toolProfile,
			Provider:        providerName,
			Model:           modelName,
			WorkerProfile:   req.WorkerProfile,
			ProviderOptions: providerOptions,
			Workdir:         workdir,
			SystemOverride:  req.SystemOverride,
			Mode:            mode,
			WaitMode:        waitMode,
			ResumeParent:    req.ResumeParent,
			IsolationMode:   isolationMode,
			IsolationRoot:   req.IsolationRoot,
			SubBudget:       req.SubBudget,
		})
		if err != nil {
			return tools.AgentSpawnResult{}, err
		}
		return tools.AgentSpawnResult{
			QueueJobID:      job.ID,
			Status:          job.Status,
			Workdir:         job.RequestedWorkdir,
			AgentRole:       job.AgentRole,
			ToolProfile:     job.ToolProfile,
			EffectiveBudget: session.CloneEffectiveBudget(job.EffectiveBudget),
		}, nil
	}
	createdAt := time.Now().UTC()
	childSessionID := session.NewSessionID()
	rootSessionID := strings.TrimSpace(parentMeta.RootSessionID)
	if rootSessionID == "" {
		rootSessionID = parentMeta.ID
	}
	limit := r.cfg.Runtime.MultiAgent.MaxActiveChildren
	acquired, err := r.store.AcquireDirectChildSlot(parentMeta.ID, rootSessionID, childSessionID, limit)
	if err != nil {
		return tools.AgentSpawnResult{}, err
	}
	if !acquired {
		return tools.AgentSpawnResult{}, fmt.Errorf("%w: %d", ErrChildSlotCapacity, limit)
	}
	childBudget, rollbackBudget, err := buildAndReserveChildEffectiveBudget(r.store, r.cfg, &parentMeta, "", childSessionID, req.SubBudget, createdAt)
	if err != nil {
		_ = r.store.ReleaseDirectChildSlot(childSessionID)
		return tools.AgentSpawnResult{}, err
	}
	coordinationSnapshot, coordSnapshotErr := r.store.SnapshotParentCoordination(req.ParentSessionID)
	if coordSnapshotErr != nil {
		_ = rollbackBudget()
		_ = r.store.ReleaseDirectChildSlot(childSessionID)
		return tools.AgentSpawnResult{}, fmt.Errorf("snapshot parent coordination for child session %s: %w", childSessionID, coordSnapshotErr)
	}
	eventsSnapshot, eventsSnapshotErr := r.store.LoadEvents(req.ParentSessionID)
	if eventsSnapshotErr == nil {
		if coordinationErr := addParentChildSession(r.store, req.ParentSessionID, childSessionID, waitMode); coordinationErr != nil {
			_ = r.restoreDirectChildParentFacts(req.ParentSessionID, coordinationSnapshot, eventsSnapshot)
			_ = rollbackBudget()
			_ = r.store.ReleaseDirectChildSlot(childSessionID)
			return tools.AgentSpawnResult{}, fmt.Errorf("persist parent coordination for child session %s: %w", childSessionID, coordinationErr)
		}
	} else {
		// Stage parent-coordination.json even when parent events.jsonl is unreadable so
		// a crash during Start is visible to recovery while preserving post-Start event
		// error reporting.
		if _, _, stageErr := r.store.MutateParentCoordination(req.ParentSessionID, func(coordination *session.ParentCoordination) error {
			if coordination.ParentSessionID == "" {
				*coordination = newParentCoordination(req.ParentSessionID)
			}
			coordination.WaitMode = mergeWaitMode(coordination.WaitMode, waitMode)
			coordination.UnresolvedChildSessions = appendUnique(coordination.UnresolvedChildSessions, childSessionID)
			coordination.Parked = shouldParkParent(*coordination)
			return nil
		}); stageErr != nil {
			_ = rollbackBudget()
			_ = r.store.ReleaseDirectChildSlot(childSessionID)
			return tools.AgentSpawnResult{}, fmt.Errorf("persist parent coordination for child session %s: %w", childSessionID, stageErr)
		}
	}

	childRunner := NewRunner(r.cfg)
	childRunner.SetRunLifecycleHooks(r.lifecycleHooksSnapshot())
	result, err := childRunner.Start(ctx, StartRequest{
		SessionID:               childSessionID,
		Prompt:                  req.Prompt,
		Provider:                providerName,
		Model:                   modelName,
		ProviderOptions:         providerOptions,
		ProviderOptionsResolved: true,
		Workdir:                 workdir,
		Mode:                    mode,
		SystemOverride:          req.SystemOverride,
		PlanMode:                req.PlanMode,
		PlanInputUnavailable:    true,
		ParentSessionID:         req.ParentSessionID,
		AgentName:               req.AgentName,
		AgentRole:               req.AgentRole,
		ToolProfile:             toolProfile,
		IsolationMode:           isolationMode,
		IsolationRoot:           req.IsolationRoot,
		EffectiveBudget:         childBudget,
	})
	if releaseErr := r.store.ReleaseDirectChildSlot(childSessionID); releaseErr != nil {
		err = errors.Join(err, fmt.Errorf("release active child slot for %s: %w", childSessionID, releaseErr))
	}
	out := tools.AgentSpawnResult{
		SessionID:   result.SessionID,
		Status:      result.Status,
		FinalText:   result.FinalText,
		LastError:   result.LastError,
		AgentRole:   req.AgentRole,
		ToolProfile: toolProfile,
	}
	requestedChildWorkdir := workdir
	effectiveIsolationMode := isolationMode
	coordinationStatus := result.Status
	var handoffErr error
	if result.SessionID != "" {
		var loadedChildMeta session.SessionMetadata
		if meta, loadErr := childRunner.store.LoadMetadata(result.SessionID); loadErr == nil {
			loadedChildMeta = meta
			out.Workdir = meta.Workdir
			out.AgentRole = meta.AgentRole
			out.ToolProfile = meta.ToolProfile
			out.EffectiveBudget = session.CloneEffectiveBudget(meta.EffectiveBudget)
			if meta.Isolation != nil && strings.TrimSpace(meta.Isolation.Mode) != "" {
				effectiveIsolationMode = meta.Isolation.Mode
			}
			requestedChildWorkdir = firstNonEmpty(meta.RequestedWorkdir, requestedChildWorkdir)
		} else {
			handoffErr = fmt.Errorf("load child session metadata for delegate handoff %s: %w", result.SessionID, loadErr)
		}
		if handoffErr == nil {
			if messages, loadErr := childRunner.store.LoadMessages(result.SessionID); loadErr == nil {
				effectiveWorkdir := firstNonEmpty(out.Workdir, requestedChildWorkdir)
				out.VisiblePaths = collectVisibleSessionOutputs(effectiveWorkdir, messages)
				var syncErr error
				out.VisiblePaths, syncErr = syncVisibleSessionOutputs(requestedChildWorkdir, effectiveWorkdir, out.VisiblePaths)
				if syncErr != nil {
					handoffErr = fmt.Errorf("sync child visible outputs for delegate handoff %s: %w", result.SessionID, syncErr)
				}
			} else {
				handoffErr = fmt.Errorf("load child session messages.jsonl for delegate handoff %s: %w", result.SessionID, loadErr)
			}
		}
		if handoffErr == nil {
			if childState, stateErr := childRunner.store.LoadState(result.SessionID); stateErr == nil {
				report, reportErr := buildAndPersistChildTaskReport(childRunner.store, loadedChildMeta, childState, req.Prompt, out.FinalText, nil, out.VisiblePaths)
				if reportErr == nil && report != nil {
					out.TaskReport = session.CloneTaskReport(report)
					out.FinalText = report.FinalReply
				}
			}
		}
		if handoffErr != nil {
			coordinationStatus = session.StatusFailed
			out.Status = session.StatusFailed
			out.LastError = handoffErr.Error()
		}
		releaseAllocated := isTerminalSessionStatus(coordinationStatus)
		_ = settleParentChildSubBudgetSpend(r.store, parentMeta.ID, "", result.SessionID, loadedChildMeta.EffectiveBudget, releaseAllocated)
	} else {
		_ = settleParentChildSubBudgetSpend(r.store, parentMeta.ID, "", childSessionID, childBudget, true)
		if eventsSnapshotErr == nil {
			_ = r.restoreDirectChildParentFacts(req.ParentSessionID, coordinationSnapshot, eventsSnapshot)
		} else {
			_ = r.store.RestoreParentCoordination(req.ParentSessionID, coordinationSnapshot)
		}
	}
	if result.SessionID != "" {
		if eventErr := r.appendEvent(req.ParentSessionID, "session.child.spawned", "delegate", map[string]any{
			"session_id":       result.SessionID,
			"status":           out.Status,
			"agent_name":       req.AgentName,
			"agent_role":       out.AgentRole,
			"tool_profile":     out.ToolProfile,
			"provider":         providerName,
			"model":            modelName,
			"provider_options": providerOptions,
			"isolation_mode":   effectiveIsolationMode,
			"wait_mode":        waitMode,
		}); eventErr != nil {
			if eventsSnapshotErr == nil {
				_ = r.restoreDirectChildParentFacts(req.ParentSessionID, coordinationSnapshot, eventsSnapshot)
			} else {
				_ = r.store.RestoreParentCoordination(req.ParentSessionID, coordinationSnapshot)
			}
			return out, errors.Join(err, fmt.Errorf("append session.child.spawned event for child session %s: %w", result.SessionID, eventErr))
		}
		if eventsSnapshotErr != nil {
			_ = r.store.RestoreParentCoordination(req.ParentSessionID, coordinationSnapshot)
			return out, errors.Join(err, fmt.Errorf("snapshot parent events for child session %s: %w", result.SessionID, eventsSnapshotErr))
		}
		if isTerminalSessionStatus(coordinationStatus) {
			if coordinationErr := resolveParentChildSession(r.store, req.ParentSessionID, result.SessionID, coordinationStatus); coordinationErr != nil {
				if restoreErr := r.restoreDirectChildParentFacts(req.ParentSessionID, coordinationSnapshot, eventsSnapshot); restoreErr != nil {
					coordinationErr = fmt.Errorf("resolve parent coordination for child session %s failed with %v; restore parent child facts: %w", result.SessionID, coordinationErr, restoreErr)
				} else {
					coordinationErr = fmt.Errorf("resolve parent coordination for child session %s: %w", result.SessionID, coordinationErr)
				}
				return out, errors.Join(err, coordinationErr)
			}
		}
		_ = writeSessionSummary(r.store, req.ParentSessionID)
		_ = writeLongRunCheckpoint(r.store, req.ParentSessionID)
	}
	return out, err
}

func parentCoordinationSnapshotHasResolvedChild(snapshot session.ParentCoordinationSnapshot, childSessionID string) bool {
	if !snapshot.HasCoordination || strings.TrimSpace(childSessionID) == "" {
		return false
	}
	coordination := snapshot.Coordination
	return containsStringValue(coordination.CompletedChildSessions, childSessionID) ||
		containsStringValue(coordination.FailedChildSessions, childSessionID) ||
		containsStringValue(coordination.CancelledChildSessions, childSessionID)
}

func containsStringValue(items []string, target string) bool {
	for _, item := range items {
		if item == target {
			return true
		}
	}
	return false
}

func (r *Runner) restoreDirectChildParentFacts(parentSessionID string, coordinationSnapshot session.ParentCoordinationSnapshot, eventsSnapshot []events.Event) error {
	var restoreErrs []error
	if err := r.store.RestoreParentCoordination(parentSessionID, coordinationSnapshot); err != nil {
		restoreErrs = append(restoreErrs, fmt.Errorf("restore parent coordination: %w", err))
	}
	if err := r.store.RestoreEvents(parentSessionID, eventsSnapshot); err != nil {
		restoreErrs = append(restoreErrs, fmt.Errorf("restore parent events: %w", err))
	}
	return errors.Join(restoreErrs...)
}

func (r *Runner) AgentStatus(_ context.Context, req tools.AgentStatusRequest) (tools.AgentStatusResult, error) {
	parentSessionID := strings.TrimSpace(req.ParentSessionID)
	if parentSessionID == "" {
		return tools.AgentStatusResult{}, errors.New("parent session id is required")
	}
	parentMeta, err := r.store.LoadMetadata(parentSessionID)
	if err != nil {
		return tools.AgentStatusResult{}, err
	}
	parentSessionID = parentMeta.ID
	if strings.TrimSpace(req.QueueJobID) != "" {
		job, err := r.store.LoadJob(req.QueueJobID)
		if err != nil {
			return tools.AgentStatusResult{}, err
		}
		if strings.TrimSpace(job.ParentSessionID) != parentSessionID {
			return tools.AgentStatusResult{}, fmt.Errorf("queue job %s is not linked to parent session %s", job.ID, parentSessionID)
		}
		report := session.CloneTaskReport(job.TaskReport)
		if report == nil && strings.TrimSpace(job.SessionID) != "" {
			report, _ = r.store.LoadTaskReportOptional(job.SessionID)
		}
		finalText := job.FinalText
		if report != nil && strings.TrimSpace(report.FinalReply) != "" {
			finalText = report.FinalReply
		}
		return tools.AgentStatusResult{
			QueueJobID:      job.ID,
			Status:          job.Status,
			SessionID:       job.SessionID,
			SessionStatus:   job.SessionStatus,
			FinalText:       finalText,
			StopReason:      job.StopReason,
			LastError:       job.LastError,
			Workdir:         firstNonEmpty(job.EffectiveWorkdir, job.RequestedWorkdir),
			AgentName:       job.AgentName,
			AgentRole:       job.AgentRole,
			ToolProfile:     job.ToolProfile,
			TaskReport:      report,
			EffectiveBudget: session.CloneEffectiveBudget(job.EffectiveBudget),
		}, nil
	}
	sessionID := strings.TrimSpace(req.SessionID)
	if sessionID == "" {
		return tools.AgentStatusResult{}, errors.New("session_id or queue_job_id is required")
	}
	meta, err := r.store.LoadMetadata(sessionID)
	if err != nil {
		return tools.AgentStatusResult{}, err
	}
	if strings.TrimSpace(meta.ParentSessionID) != parentSessionID {
		return tools.AgentStatusResult{}, fmt.Errorf("child session %s is not linked to parent session %s", meta.ID, parentSessionID)
	}
	state, err := r.store.LoadState(sessionID)
	if err != nil {
		return tools.AgentStatusResult{}, err
	}
	report, _ := r.store.LoadTaskReportOptional(meta.ID)
	finalText := state.LastAssistantExcerpt
	if report != nil && strings.TrimSpace(report.FinalReply) != "" {
		finalText = report.FinalReply
	}
	return tools.AgentStatusResult{
		SessionID:       meta.ID,
		Status:          state.Status,
		SessionStatus:   state.Status,
		FinalText:       finalText,
		StopReason:      state.PauseReason,
		LastError:       state.LastError,
		Workdir:         meta.Workdir,
		AgentName:       meta.AgentName,
		AgentRole:       meta.AgentRole,
		ToolProfile:     meta.ToolProfile,
		TaskReport:      report,
		EffectiveBudget: session.CloneEffectiveBudget(meta.EffectiveBudget),
	}, nil
}

func (r *Runner) StopAgent(ctx context.Context, req tools.AgentStopRequest) (tools.AgentStopResult, error) {
	parentSessionID := strings.TrimSpace(req.ParentSessionID)
	if parentSessionID == "" {
		return tools.AgentStopResult{}, errors.New("parent session id is required")
	}
	parentMeta, err := r.store.LoadMetadata(parentSessionID)
	if err != nil {
		return tools.AgentStopResult{}, err
	}
	childSessionID, job, err := r.resolveStopTarget(parentMeta.ID, req)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) && job.Status == session.QueueStatusRunning && strings.TrimSpace(job.SessionID) != "" {
			request, created, requestErr := r.store.RequestSessionCancel(job.SessionID, parentMeta.ID, job.ID, agentCancelRequestedReason)
			if requestErr != nil {
				return tools.AgentStopResult{}, requestErr
			}
			if created {
				if eventErr := r.appendEvent(parentMeta.ID, "session.child.cancel_requested", "delegate", map[string]any{
					"request_id": request.ID,
					"session_id": job.SessionID,
					"job_id":     job.ID,
				}); eventErr != nil {
					return tools.AgentStopResult{}, eventErr
				}
			}
			return tools.AgentStopResult{
				SessionID:  job.SessionID,
				QueueJobID: job.ID,
				Status:     session.CancelRequestStatusRequested,
				Accepted:   true,
				Behavior:   "cancel_requested_before_session_create",
			}, nil
		}
		return tools.AgentStopResult{}, err
	}
	if childSessionID == "" {
		if job.Status == session.QueueStatusCancelled {
			return tools.AgentStopResult{QueueJobID: job.ID, Status: job.Status, Accepted: true, Behavior: "already_cancelled", LastError: job.LastError}, nil
		}
		if job.Status != session.QueueStatusQueued {
			return tools.AgentStopResult{}, fmt.Errorf("queue job %s is %s and has no cancellable child session", job.ID, job.Status)
		}
		cancelled, err := r.store.StopQueuedJob(job.ID, parentMeta.ID, "cancelled by parent agent before worker claim")
		if err != nil {
			return tools.AgentStopResult{}, err
		}
		if err := r.finalizeCancelledJob(parentMeta.ID, job, cancelled); err != nil {
			return tools.AgentStopResult{}, err
		}
		return tools.AgentStopResult{QueueJobID: cancelled.ID, Status: cancelled.Status, Accepted: true, Behavior: "cancelled_queued_job", LastError: cancelled.LastError}, nil
	}

	state, err := r.store.LoadState(childSessionID)
	if err != nil {
		return tools.AgentStopResult{}, err
	}
	if state.Status == session.StatusCancelled {
		return tools.AgentStopResult{SessionID: childSessionID, QueueJobID: job.ID, Status: state.Status, Accepted: true, Behavior: "already_cancelled"}, nil
	}
	if job.Status == session.QueueStatusCancelled && state.Status == session.StatusPaused && session.IsChildBudgetPauseReason(state.PauseReason) {
		return tools.AgentStopResult{SessionID: childSessionID, QueueJobID: job.ID, Status: job.Status, Accepted: true, Behavior: "already_settled_budget_paused_job", LastError: job.LastError}, nil
	}
	if state.Status == session.StatusCompleted || state.Status == session.StatusFailed {
		return tools.AgentStopResult{}, fmt.Errorf("child session %s is already terminal: %s", childSessionID, state.Status)
	}
	if state.Status == session.StatusPaused && session.IsChildBudgetPauseReason(state.PauseReason) && job.ID != "" && job.Status == session.QueueStatusBlocked {
		cancelled, err := r.store.StopBudgetPausedJob(job.ID, parentMeta.ID, "cancelled by parent after child budget pause: "+state.PauseReason)
		if err != nil {
			return tools.AgentStopResult{}, err
		}
		if err := r.finalizeCancelledJob(parentMeta.ID, job, cancelled); err != nil {
			return tools.AgentStopResult{}, err
		}
		return tools.AgentStopResult{SessionID: childSessionID, QueueJobID: cancelled.ID, Status: cancelled.Status, Accepted: true, Behavior: "settled_budget_paused_job", LastError: cancelled.LastError}, nil
	}

	request, created, err := r.store.RequestSessionCancel(childSessionID, parentMeta.ID, job.ID, agentCancelRequestedReason)
	if err != nil {
		return tools.AgentStopResult{}, err
	}
	if created {
		if err := r.appendEvent(childSessionID, "session.cancel_requested", "control", map[string]any{
			"request_id":        request.ID,
			"parent_session_id": parentMeta.ID,
			"queue_job_id":      job.ID,
		}); err != nil {
			return tools.AgentStopResult{}, err
		}
		if err := r.appendEvent(parentMeta.ID, "session.child.cancel_requested", "delegate", map[string]any{
			"request_id": request.ID,
			"session_id": childSessionID,
			"job_id":     job.ID,
		}); err != nil {
			return tools.AgentStopResult{}, err
		}
	}
	interrupted := interruptRegisteredChild(r.store, childSessionID)
	if state.Status != session.StatusRunning && !interrupted {
		if err := r.cancelInactiveChild(parentMeta.ID, childSessionID, job, request); err != nil {
			return tools.AgentStopResult{}, err
		}
		return tools.AgentStopResult{SessionID: childSessionID, QueueJobID: job.ID, Status: session.StatusCancelled, Accepted: true, Behavior: "cancelled_inactive_child"}, nil
	}

	deadline := time.Now().Add(time.Duration(r.cfg.Runtime.MultiAgent.CancelGraceSec) * time.Second)
	for time.Now().Before(deadline) {
		current, loadErr := r.store.LoadState(childSessionID)
		if loadErr == nil && current.Status == session.StatusCancelled {
			return tools.AgentStopResult{SessionID: childSessionID, QueueJobID: job.ID, Status: current.Status, Accepted: true, Behavior: "cancelled_running_child"}, nil
		}
		select {
		case <-ctx.Done():
			return tools.AgentStopResult{}, ctx.Err()
		case <-time.After(25 * time.Millisecond):
		}
	}
	behavior := "cancel_requested_durable"
	if interrupted {
		behavior = "cancel_requested_active_handle"
	}
	return tools.AgentStopResult{SessionID: childSessionID, QueueJobID: job.ID, Status: session.CancelRequestStatusRequested, Accepted: true, Behavior: behavior}, nil
}

func (r *Runner) resolveStopTarget(parentSessionID string, req tools.AgentStopRequest) (string, session.QueueJob, error) {
	sessionID := strings.TrimSpace(req.SessionID)
	jobID := strings.TrimSpace(req.QueueJobID)
	if sessionID == "" && jobID == "" {
		return "", session.QueueJob{}, errors.New("session_id or queue_job_id is required")
	}
	var job session.QueueJob
	if jobID != "" {
		loaded, err := r.store.LoadJob(jobID)
		if err != nil {
			return "", job, err
		}
		if strings.TrimSpace(loaded.ParentSessionID) != parentSessionID {
			return "", job, fmt.Errorf("queue job %s is not linked to parent session %s", loaded.ID, parentSessionID)
		}
		job = loaded
		if sessionID == "" {
			sessionID = strings.TrimSpace(job.SessionID)
		}
	}
	if sessionID == "" {
		return "", job, nil
	}
	meta, err := r.store.LoadMetadata(sessionID)
	if err != nil {
		return "", job, err
	}
	if strings.TrimSpace(meta.ParentSessionID) != parentSessionID {
		return "", job, fmt.Errorf("child session %s is not linked to parent session %s", meta.ID, parentSessionID)
	}
	if strings.TrimSpace(meta.QueueJobID) != "" {
		if job.ID == "" {
			loaded, err := r.store.LoadJob(meta.QueueJobID)
			if err != nil {
				return "", job, err
			}
			job = loaded
		}
		if job.ID != meta.QueueJobID {
			return "", job, fmt.Errorf("child session %s queue_job_id mismatch: got %q, want %q", meta.ID, meta.QueueJobID, job.ID)
		}
	}
	if job.ID != "" && strings.TrimSpace(job.SessionID) != "" && strings.TrimSpace(job.SessionID) != meta.ID {
		return "", job, fmt.Errorf("queue job %s session_id mismatch: got %q, want %q", job.ID, job.SessionID, meta.ID)
	}
	return meta.ID, job, nil
}

func (r *Runner) finalizeCancelledJob(parentSessionID string, previous, cancelled session.QueueJob) error {
	coordinationSnapshot, err := r.store.SnapshotParentCoordination(parentSessionID)
	if err != nil {
		return err
	}
	notificationSnapshot, err := r.store.SnapshotBackgroundNotification(parentSessionID, cancelled.ID)
	if err != nil {
		return err
	}
	if err := resolveParentQueueJob(r.store, parentSessionID, cancelled.ID, cancelled.Status); err != nil {
		_ = r.store.SaveJob(previous)
		return err
	}
	if err := r.store.EnsureBackgroundNotification(parentSessionID, session.NewBackgroundNotification(cancelled)); err != nil {
		_ = r.store.RestoreParentCoordination(parentSessionID, coordinationSnapshot)
		_ = r.store.SaveJob(previous)
		return err
	}
	if err := r.appendEvent(parentSessionID, "queue.job.cancelled", "delegate", map[string]any{
		"job_id":           cancelled.ID,
		"session_id":       cancelled.SessionID,
		"previous_status":  previous.Status,
		"status":           cancelled.Status,
		"agent_role":       cancelled.AgentRole,
		"tool_profile":     cancelled.ToolProfile,
		"provider":         cancelled.Provider,
		"model":            cancelled.Model,
		"provider_options": cancelled.ProviderOptions,
		"isolation_mode":   cancelled.IsolationMode,
		"stop_reason":      cancelled.StopReason,
		"last_error":       cancelled.LastError,
		"effective_budget": effectiveBudgetEventData(cancelled.EffectiveBudget),
	}); err != nil {
		_ = r.store.RestoreParentCoordination(parentSessionID, coordinationSnapshot)
		_ = r.store.RestoreBackgroundNotification(parentSessionID, notificationSnapshot)
		_ = r.store.SaveJob(previous)
		return err
	}
	budgetToSettle := cancelled.EffectiveBudget
	if strings.TrimSpace(cancelled.SessionID) != "" {
		if childMeta, loadErr := r.store.LoadMetadata(cancelled.SessionID); loadErr == nil && childMeta.EffectiveBudget != nil {
			budgetToSettle = childMeta.EffectiveBudget
		}
	}
	_ = settleParentChildSubBudgetSpend(r.store, parentSessionID, cancelled.ID, cancelled.SessionID, budgetToSettle, true)
	_ = writeSessionSummary(r.store, parentSessionID)
	_ = writeLongRunCheckpoint(r.store, parentSessionID)
	return nil
}

func (r *Runner) cancelInactiveChild(parentSessionID, childSessionID string, job session.QueueJob, request session.CancelRequest) error {
	state, err := r.store.LoadState(childSessionID)
	if err != nil {
		return err
	}
	state.Status = session.StatusCancelled
	state.Phase = "cancelled"
	state.PauseReason = ""
	state.LastError = ""
	state.IncompleteReason = ""
	if err := r.store.SaveState(childSessionID, state); err != nil {
		return err
	}
	meta, err := r.store.LoadMetadata(childSessionID)
	if err != nil {
		return err
	}
	var effectiveBudget *session.EffectiveBudget
	if meta.EffectiveBudget != nil {
		budget := session.CloneEffectiveBudget(meta.EffectiveBudget)
		budget.Status = session.BudgetStatusCancelled
		budget.LastReason = agentCancelRequestedReason
		session.RefreshEffectiveBudget(budget, state.Turn)
		if err := persistEffectiveBudget(r.store, meta, budget); err != nil {
			return err
		}
		effectiveBudget = budget
	}
	if _, err := r.store.MarkSessionCancelApplied(childSessionID, request.ID); err != nil {
		return err
	}
	if err := r.appendEvent(childSessionID, "session.cancelled", "cancelled", map[string]any{
		"reason":            agentCancelRequestedReason,
		"request_id":        request.ID,
		"parent_session_id": parentSessionID,
		"queue_job_id":      job.ID,
		"effective_budget":  effectiveBudgetEventData(effectiveBudget),
	}); err != nil {
		return err
	}
	report, _ := buildAndPersistChildTaskReport(r.store, meta, state, job.Prompt, "", nil, job.VisiblePaths)
	if job.ID != "" {
		previous := job
		job.Status = session.QueueStatusCancelled
		job.SessionStatus = session.StatusCancelled
		job.StopReason = session.QueueStopReasonAgentStop
		job.LastError = "cancelled by parent agent"
		if effectiveBudget != nil {
			job.EffectiveBudget = session.CloneEffectiveBudget(effectiveBudget)
		}
		if report != nil {
			job.TaskReport = session.CloneTaskReport(report)
		}
		job.ClaimedBy = ""
		job.ClaimedAt = ""
		job.HeartbeatAt = ""
		job.WorkerPID = 0
		job.ProcessStartID = ""
		if err := r.store.SaveJob(job); err != nil {
			return err
		}
		if err := r.finalizeCancelledJob(parentSessionID, previous, job); err != nil {
			return err
		}
	} else {
		_ = settleParentChildSubBudgetSpend(r.store, parentSessionID, "", childSessionID, effectiveBudget, true)
		if err := resolveParentChildSession(r.store, parentSessionID, childSessionID, session.StatusCancelled); err != nil {
			return err
		}
	}
	if err := r.appendEvent(parentSessionID, "session.child.cancelled", "delegate", map[string]any{
		"session_id":       childSessionID,
		"job_id":           job.ID,
		"request_id":       request.ID,
		"effective_budget": effectiveBudgetEventData(effectiveBudget),
	}); err != nil {
		return err
	}
	_ = writeSessionSummary(r.store, childSessionID)
	_ = writeLongRunCheckpoint(r.store, childSessionID)
	_ = writeSessionSummary(r.store, parentSessionID)
	_ = writeLongRunCheckpoint(r.store, parentSessionID)
	return nil
}

func (r *Runner) PromptAgent(ctx context.Context, req tools.AgentPromptRequest) (tools.AgentPromptResult, error) {
	parentSessionID := strings.TrimSpace(req.ParentSessionID)
	if parentSessionID == "" {
		return tools.AgentPromptResult{}, errors.New("parent session id is required")
	}
	parentMeta, err := r.store.LoadMetadata(parentSessionID)
	if err != nil {
		return tools.AgentPromptResult{}, err
	}
	message := strings.TrimSpace(req.Message)
	if message == "" {
		return tools.AgentPromptResult{}, errors.New("message is required")
	}
	if strings.TrimSpace(req.QueueJobID) != "" && strings.TrimSpace(req.SessionID) == "" {
		job, err := r.store.LoadJob(strings.TrimSpace(req.QueueJobID))
		if err != nil {
			return tools.AgentPromptResult{}, err
		}
		if strings.TrimSpace(job.ParentSessionID) != parentMeta.ID {
			return tools.AgentPromptResult{}, fmt.Errorf("queue job %s is not linked to parent session %s", job.ID, parentMeta.ID)
		}
		if isParentStoppedPreClaimJob(job) {
			requeued, err := r.store.RequeueParentStoppedJob(job.ID, parentMeta.ID, message)
			if err != nil {
				return tools.AgentPromptResult{}, err
			}
			if err := r.appendEvent(parentMeta.ID, "queue.job.requeued", "delegate", map[string]any{
				"job_id":           requeued.ID,
				"status":           requeued.Status,
				"agent_role":       requeued.AgentRole,
				"tool_profile":     requeued.ToolProfile,
				"provider":         requeued.Provider,
				"model":            requeued.Model,
				"provider_options": requeued.ProviderOptions,
				"isolation_mode":   requeued.IsolationMode,
				"resume_from":      session.QueueStopReasonParentStop,
			}); err != nil {
				return tools.AgentPromptResult{}, err
			}
			_ = writeSessionSummary(r.store, parentMeta.ID)
			_ = writeLongRunCheckpoint(r.store, parentMeta.ID)
			return tools.AgentPromptResult{QueueJobID: requeued.ID, Accepted: true, Behavior: "requeued_parent_stopped_job"}, nil
		}
	}
	childSessionID, queueJobID, err := r.resolvePromptTarget(parentMeta.ID, req)
	if err != nil {
		return tools.AgentPromptResult{}, err
	}
	state, err := r.store.LoadState(childSessionID)
	if err != nil {
		return tools.AgentPromptResult{}, err
	}
	if state.Status != session.StatusRunning {
		behavior := ""
		var effectiveBudget *session.EffectiveBudget
		budgetResumeAuthorized := false
		if state.Status == session.StatusPaused && session.IsChildBudgetPauseReason(state.PauseReason) {
			if strings.TrimSpace(queueJobID) != "" {
				linkedJob, loadErr := r.store.LoadJob(queueJobID)
				if loadErr != nil {
					return tools.AgentPromptResult{}, loadErr
				}
				if linkedJob.Status != session.QueueStatusBlocked {
					return tools.AgentPromptResult{}, fmt.Errorf("queue job %s is %s and cannot resume its budget-paused child", linkedJob.ID, linkedJob.Status)
				}
			}
			if req.BudgetExtension == nil {
				childMeta, loadErr := r.store.LoadMetadata(childSessionID)
				if loadErr != nil {
					return tools.AgentPromptResult{}, loadErr
				}
				effectiveBudget = session.CloneEffectiveBudget(childMeta.EffectiveBudget)
				if effectiveBudget == nil || effectiveBudget.Status != session.BudgetStatusActive || session.EffectiveBudgetExceededReason(effectiveBudget, state.Turn, time.Now().UTC()) != "" {
					return tools.AgentPromptResult{}, fmt.Errorf("child session %s is paused by %s; provide budget_extension that adds or clears the exhausted dimension before resuming", childSessionID, state.PauseReason)
				}
				behavior = "continued_previously_extended_child"
			} else {
				behavior = "continued_budget_extended_child"
			}
			budgetResumeAuthorized = true
		} else {
			if req.BudgetExtension != nil {
				return tools.AgentPromptResult{}, errors.New("budget_extension is only valid for a child paused by child budget exhaustion")
			}
			var ok bool
			behavior, ok = childPromptContinueBehavior(r.store, childSessionID, queueJobID, state)
			if !ok {
				return tools.AgentPromptResult{}, fmt.Errorf("child session %s is %s and is not a resumable child state for agent_prompt", childSessionID, state.Status)
			}
		}
		previousJob, directSlotReserved, err := r.acquirePromptedChildRunSlot(parentMeta, childSessionID, queueJobID)
		if err != nil {
			return tools.AgentPromptResult{}, err
		}
		stopHeartbeat := func() error { return nil }
		runCtx := ctx
		if previousJob.ID != "" {
			runCtx, stopHeartbeat = r.startQueueJobHeartbeat(ctx, previousJob.ID, parentMeta.ID)
		}
		if state.Status == session.StatusPaused && session.IsChildBudgetPauseReason(state.PauseReason) && req.BudgetExtension != nil {
			effectiveBudget, err = r.extendChildBudget(parentMeta.ID, childSessionID, queueJobID, state, *req.BudgetExtension)
			if err != nil {
				return tools.AgentPromptResult{}, r.rollbackPromptedChildRunSlot(err, stopHeartbeat, childSessionID, previousJob, directSlotReserved)
			}
		}
		var directCoordinationSnapshot session.ParentCoordinationSnapshot
		var directParentEventsSnapshot []events.Event
		directCoordinationReopened := previousJob.ID == ""
		if directCoordinationReopened {
			directCoordinationSnapshot, err = r.store.SnapshotParentCoordination(parentMeta.ID)
			if err == nil {
				directParentEventsSnapshot, err = r.store.LoadEvents(parentMeta.ID)
			}
			if err == nil {
				err = addParentChildSession(r.store, parentMeta.ID, childSessionID, parentWaitAll)
			}
			if err != nil {
				return tools.AgentPromptResult{}, r.rollbackPromptedChildRunSlot(err, stopHeartbeat, childSessionID, previousJob, directSlotReserved)
			}
		}
		childRunner := NewRunner(r.cfg)
		childRunner.SetRunLifecycleHooks(r.lifecycleHooksSnapshot())
		result, continueErr := childRunner.Continue(runCtx, ContinueRequest{
			SessionID:              childSessionID,
			Message:                message,
			PlanInputUnavailable:   true,
			Source:                 "agent",
			BudgetExtensionApplied: budgetResumeAuthorized,
			childSlotPreAcquired:   true,
		})
		heartbeatErr := stopHeartbeat()
		continueErr = errors.Join(continueErr, heartbeatErr)
		if previousJob.ID != "" && (heartbeatErr != nil || errors.Is(continueErr, session.ErrQueueJobLeaseLost)) {
			// A newer owner is responsible for the durable queue result.
			return tools.AgentPromptResult{}, continueErr
		}
		var settleErr error
		if directSlotReserved {
			settleErr = r.store.ReleaseDirectChildSlot(childSessionID)
		}
		if previousJob.ID != "" {
			if result.SessionID != "" && result.Status != "" {
				if reconcileErr := r.reconcilePromptedChildJob(parentMeta.ID, previousJob, result); reconcileErr != nil {
					settleErr = errors.Join(settleErr, reconcileErr)
				}
			} else {
				if continueErr == nil {
					continueErr = errors.New("child continue returned without a durable session result")
				}
				settleErr = errors.Join(settleErr, r.releasePromptedChildRunSlot(childSessionID, previousJob, false))
			}
		} else if result.SessionID != "" && result.Status != "" {
			if childMeta, mErr := r.store.LoadMetadata(result.SessionID); mErr == nil {
				var visiblePaths []string
				if msgs, msgErr := r.store.LoadMessages(result.SessionID); msgErr == nil {
					effWD := firstNonEmpty(childMeta.Workdir, childMeta.RequestedWorkdir)
					reqWD := firstNonEmpty(childMeta.RequestedWorkdir, parentMeta.Workdir)
					visiblePaths = collectVisibleSessionOutputs(effWD, msgs)
					if reqWD != "" && effWD != "" {
						if synced, sErr := syncVisibleSessionOutputs(reqWD, effWD, visiblePaths); sErr == nil {
							visiblePaths = synced
						}
					}
				}
				if cState, sErr := r.store.LoadState(result.SessionID); sErr == nil {
					_, _ = buildAndPersistChildTaskReport(r.store, childMeta, cState, "", result.FinalText, nil, visiblePaths)
				}
				_ = settleParentChildSubBudgetSpend(r.store, parentMeta.ID, "", result.SessionID, childMeta.EffectiveBudget, isTerminalSessionStatus(result.Status))
			}
			if reconcileErr := resolveParentChildSession(r.store, parentMeta.ID, result.SessionID, result.Status); reconcileErr != nil {
				settleErr = errors.Join(settleErr, reconcileErr)
			}
		} else if continueErr == nil {
			continueErr = errors.New("child continue returned without a durable session result")
		}
		if directCoordinationReopened && (result.SessionID == "" || result.Status == "") {
			if restoreErr := r.store.RestoreParentCoordination(parentMeta.ID, directCoordinationSnapshot); restoreErr != nil {
				settleErr = errors.Join(settleErr, fmt.Errorf("restore parent coordination after failed direct child resume: %w", restoreErr))
			}
			if restoreErr := r.store.RestoreEvents(parentMeta.ID, directParentEventsSnapshot); restoreErr != nil {
				settleErr = errors.Join(settleErr, fmt.Errorf("restore parent events after failed direct child resume: %w", restoreErr))
			}
		}
		if continueErr = errors.Join(continueErr, settleErr); continueErr != nil {
			return tools.AgentPromptResult{}, continueErr
		}
		if childMeta, loadErr := r.store.LoadMetadata(childSessionID); loadErr == nil {
			effectiveBudget = session.CloneEffectiveBudget(childMeta.EffectiveBudget)
		}
		if err := r.appendEvent(parentMeta.ID, "session.child.prompted", "delegate", map[string]any{
			"session_id":   childSessionID,
			"queue_job_id": queueJobID,
			"behavior":     behavior,
			"status":       result.Status,
		}); err != nil {
			return tools.AgentPromptResult{}, err
		}
		_ = writeSessionSummary(r.store, parentMeta.ID)
		_ = writeLongRunCheckpoint(r.store, parentMeta.ID)
		return tools.AgentPromptResult{
			SessionID:       childSessionID,
			QueueJobID:      queueJobID,
			Accepted:        true,
			Behavior:        behavior,
			EffectiveBudget: effectiveBudget,
		}, nil
	}
	if req.BudgetExtension != nil {
		return tools.AgentPromptResult{}, errors.New("budget_extension cannot mutate a running child; wait for a budget pause or cancel the child")
	}
	interrupt := false
	if req.Interrupt != nil {
		interrupt = *req.Interrupt
	}
	result, err := r.Steer(ctx, SteerRequest{
		SessionID: childSessionID,
		Message:   message,
		Interrupt: interrupt,
		Source:    "agent",
	})
	if err != nil {
		return tools.AgentPromptResult{}, err
	}
	if err := r.appendEvent(parentMeta.ID, "session.child.prompted", "delegate", map[string]any{
		"session_id":   childSessionID,
		"queue_job_id": queueJobID,
		"interrupt":    interrupt,
	}); err != nil {
		return tools.AgentPromptResult{}, err
	}
	_ = writeSessionSummary(r.store, parentMeta.ID)
	_ = writeLongRunCheckpoint(r.store, parentMeta.ID)
	return tools.AgentPromptResult{
		SessionID:  childSessionID,
		QueueJobID: queueJobID,
		Accepted:   result.Accepted,
		Behavior:   result.Behavior,
		EffectiveBudget: func() *session.EffectiveBudget {
			meta, loadErr := r.store.LoadMetadata(childSessionID)
			if loadErr != nil {
				return nil
			}
			return session.CloneEffectiveBudget(meta.EffectiveBudget)
		}(),
	}, nil
}

func isParentStoppedPreClaimJob(job session.QueueJob) bool {
	return job.Status == session.QueueStatusBlocked &&
		job.StopReason == session.QueueStopReasonParentStop &&
		strings.TrimSpace(job.SessionID) == ""
}

func childPromptContinueBehavior(store *session.Store, childSessionID, queueJobID string, state session.State) (string, bool) {
	switch state.Status {
	case session.StatusPaused, session.StatusAwaitingInput, session.StatusFailed:
	default:
		return "", false
	}
	if state.Status == session.StatusPaused && session.IsChildBudgetPauseReason(state.PauseReason) {
		return "", false
	}
	if strings.TrimSpace(queueJobID) != "" {
		job, err := store.LoadJob(queueJobID)
		if err != nil {
			return "", false
		}
		if strings.TrimSpace(job.SessionID) != childSessionID {
			return "", false
		}
		if job.StopReason == session.QueueStopReasonParentStop {
			return "continued_parent_stopped_child", true
		}
		if job.Status == session.QueueStatusBlocked {
			return "continued_blocked_child", true
		}
		return "", false
	}
	switch state.Status {
	case session.StatusAwaitingInput:
		return "continued_awaiting_input_child", true
	case session.StatusFailed:
		return "continued_failed_child", true
	case session.StatusPaused:
		if state.PauseReason == agentCancelRequestedReason {
			return "", false
		}
		if state.PauseReason == "manual_stop" {
			return "continued_parent_stopped_child", true
		}
		return "continued_paused_child", true
	}
	return "", false
}

func (r *Runner) extendChildBudget(parentSessionID, childSessionID, queueJobID string, state session.State, extension session.BudgetExtension) (*session.EffectiveBudget, error) {
	meta, err := r.store.LoadMetadata(childSessionID)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(meta.ParentSessionID) != parentSessionID {
		return nil, fmt.Errorf("child session %s is not linked to parent session %s", childSessionID, parentSessionID)
	}
	if ensureChildEffectiveBudget(r.cfg, &meta, state, session.BudgetSourceLegacyResume) {
		if err := r.store.SaveMetadata(meta.ID, meta); err != nil {
			return nil, err
		}
	}
	previous := session.CloneEffectiveBudget(meta.EffectiveBudget)
	next, err := session.ExtendEffectiveBudget(previous, extension, state.Turn, time.Now().UTC())
	if err != nil {
		return nil, err
	}
	childEvents, err := r.store.LoadEvents(childSessionID)
	if err != nil {
		return nil, err
	}
	parentEvents, err := r.store.LoadEvents(parentSessionID)
	if err != nil {
		return nil, err
	}
	if err := persistEffectiveBudget(r.store, meta, next); err != nil {
		return nil, err
	}
	rollback := func(cause error) error {
		var rollbackErrs []error
		if err := persistEffectiveBudget(r.store, meta, previous); err != nil {
			rollbackErrs = append(rollbackErrs, fmt.Errorf("restore effective budget: %w", err))
		}
		if err := r.store.RestoreEvents(childSessionID, childEvents); err != nil {
			rollbackErrs = append(rollbackErrs, fmt.Errorf("restore child events: %w", err))
		}
		if err := r.store.RestoreEvents(parentSessionID, parentEvents); err != nil {
			rollbackErrs = append(rollbackErrs, fmt.Errorf("restore parent events: %w", err))
		}
		return errors.Join(append([]error{cause}, rollbackErrs...)...)
	}
	childData := map[string]any{
		"parent_session_id": parentSessionID,
		"queue_job_id":      queueJobID,
		"previous_budget":   effectiveBudgetEventData(previous),
		"effective_budget":  effectiveBudgetEventData(next),
		"extension":         extension,
		"reason":            strings.TrimSpace(extension.Reason),
	}
	if err := r.appendEvent(childSessionID, "session.child_budget.extended", "control", childData); err != nil {
		return nil, rollback(err)
	}
	if err := r.appendEvent(parentSessionID, "session.child.budget_extended", "delegate", map[string]any{
		"session_id":       childSessionID,
		"queue_job_id":     queueJobID,
		"effective_budget": effectiveBudgetEventData(next),
		"extension":        extension,
	}); err != nil {
		return nil, rollback(err)
	}
	return next, nil
}

func (r *Runner) acquirePromptedChildRunSlot(parent session.SessionMetadata, childSessionID, queueJobID string) (session.QueueJob, bool, error) {
	limit := r.cfg.Runtime.MultiAgent.MaxActiveChildren
	if strings.TrimSpace(queueJobID) != "" {
		previous, acquired, err := r.store.AcquireQueueChildResumeSlot(parent.ID, queueJobID, childSessionID, limit)
		if err != nil {
			return session.QueueJob{}, false, fmt.Errorf("acquire queue child resume slot for %s: %w", queueJobID, err)
		}
		if !acquired {
			return session.QueueJob{}, false, fmt.Errorf("%w: %d", ErrChildSlotCapacity, limit)
		}
		return previous, false, nil
	}
	child, err := r.store.LoadMetadata(childSessionID)
	if err != nil {
		return session.QueueJob{}, false, err
	}
	if strings.TrimSpace(child.ParentSessionID) != parent.ID {
		return session.QueueJob{}, false, fmt.Errorf("child session %s is not linked to parent session %s", childSessionID, parent.ID)
	}
	rootSessionID := strings.TrimSpace(child.RootSessionID)
	if rootSessionID == "" {
		rootSessionID = strings.TrimSpace(parent.RootSessionID)
	}
	if rootSessionID == "" {
		rootSessionID = parent.ID
	}
	acquired, err := r.store.AcquireDirectChildSlot(parent.ID, rootSessionID, childSessionID, limit)
	if err != nil {
		return session.QueueJob{}, false, err
	}
	if !acquired {
		return session.QueueJob{}, false, fmt.Errorf("%w: %d", ErrChildSlotCapacity, limit)
	}
	return session.QueueJob{}, true, nil
}

// Stop the heartbeat before deciding whether rollback still belongs to us.
func (r *Runner) rollbackPromptedChildRunSlot(cause error, stopHeartbeat func() error, childSessionID string, previousJob session.QueueJob, directSlotReserved bool) error {
	leaseErr := stopHeartbeat()
	if previousJob.ID != "" && (leaseErr != nil || errors.Is(cause, session.ErrQueueJobLeaseLost)) {
		return errors.Join(cause, leaseErr)
	}
	return errors.Join(cause, leaseErr, r.releasePromptedChildRunSlot(childSessionID, previousJob, directSlotReserved))
}

func (r *Runner) releasePromptedChildRunSlot(childSessionID string, previousJob session.QueueJob, directSlotReserved bool) error {
	if previousJob.ID != "" {
		_, err := r.store.UpdateQueueJobAfterExecution(previousJob.ID, session.QueueExecutionRollback, func(job *session.QueueJob) {
			*job = previousJob
		})
		if errors.Is(err, session.ErrQueueJobLeaseLost) {
			return errors.Join(err, r.recordQueueJobLeaseFailure(previousJob.ParentSessionID, previousJob.ID, err, 1))
		}
		return err
	}
	if directSlotReserved {
		return r.store.ReleaseDirectChildSlot(childSessionID)
	}
	return nil
}

func (r *Runner) reconcilePromptedChildJob(parentSessionID string, previous session.QueueJob, result RunResult) error {
	meta, metaErr := r.store.LoadMetadata(result.SessionID)
	childState, stateErr := r.store.LoadState(result.SessionID)
	visiblePaths := uniqueRelativePaths(previous.VisiblePaths)
	if metaErr == nil {
		if messages, msgErr := r.store.LoadMessages(result.SessionID); msgErr == nil {
			effWD := firstNonEmpty(meta.Workdir, previous.EffectiveWorkdir, previous.RequestedWorkdir)
			reqWD := firstNonEmpty(meta.RequestedWorkdir, previous.RequestedWorkdir)
			collected := collectVisibleSessionOutputs(effWD, messages)
			if reqWD != "" && effWD != "" {
				if synced, syncErr := syncVisibleSessionOutputs(reqWD, effWD, collected); syncErr == nil {
					collected = synced
				}
			}
			if len(collected) > 0 {
				visiblePaths = uniqueRelativePaths(append(visiblePaths, collected...))
			}
		}
	}
	var report *session.TaskReport
	if metaErr == nil && stateErr == nil {
		report, _ = buildAndPersistChildTaskReport(r.store, meta, childState, previous.Prompt, result.FinalText, nil, visiblePaths)
	}
	humanWait := stateErr == nil && session.IsHumanWaitState(childState)
	job, err := r.store.UpdateQueueJobAfterExecution(previous.ID, session.QueueExecutionSettlement, func(current *session.QueueJob) {
		job := current
		job.SessionID = result.SessionID
		job.SessionStatus = result.Status
		job.FinalText = result.FinalText
		job.LastError = result.LastError
		job.ClaimedBy = ""
		job.ClaimedAt = ""
		job.HeartbeatAt = ""
		job.WorkerPID = 0
		job.ProcessStartID = ""
		switch result.Status {
		case session.StatusCompleted:
			job.Status = session.QueueStatusCompleted
			job.StopReason = ""
		case session.StatusCancelled:
			job.Status = session.QueueStatusCancelled
			job.StopReason = session.QueueStopReasonAgentStop
		case session.StatusFailed:
			job.Status = session.QueueStatusFailed
			job.StopReason = ""
		default:
			job.Status = session.QueueStatusBlocked
			if humanWait {
				job.StopReason = session.QueueStopReasonHumanWait
			} else {
				job.StopReason = ""
			}
			if strings.TrimSpace(job.LastError) == "" {
				job.LastError = "child session is resumable: " + result.Status
			}
		}
		if metaErr == nil {
			job.EffectiveWorkdir = meta.Workdir
			job.EffectiveBudget = session.CloneEffectiveBudget(meta.EffectiveBudget)
		}
		if len(visiblePaths) > 0 {
			job.VisiblePaths = visiblePaths
		}
		if report != nil {
			job.TaskReport = session.CloneTaskReport(report)
			job.FinalText = report.FinalReply
		}
	})
	if err != nil {
		if errors.Is(err, session.ErrQueueJobLeaseLost) {
			return errors.Join(err, r.recordQueueJobLeaseFailure(parentSessionID, previous.ID, err, 1))
		}
		return err
	}
	if parentSessionID != "" {
		_ = settleParentChildSubBudgetSpend(r.store, parentSessionID, job.ID, job.SessionID, job.EffectiveBudget, isTerminalQueueStatus(job.Status))
	}
	if isTerminalQueueStatus(job.Status) {
		if err := resolveParentQueueJob(r.store, parentSessionID, job.ID, job.Status); err != nil {
			return err
		}
	}
	if err := r.store.EnsureBackgroundNotification(parentSessionID, session.NewBackgroundNotification(job)); err != nil {
		return err
	}
	eventType := "queue.job.blocked"
	switch job.Status {
	case session.QueueStatusCompleted:
		eventType = "queue.job.completed"
	case session.QueueStatusCancelled:
		eventType = "queue.job.cancelled"
	case session.QueueStatusFailed:
		eventType = "queue.job.failed"
	}
	if _, err := r.appendQueueJobEventOnce(parentSessionID, eventType, job); err != nil {
		return err
	}
	_ = writeSessionSummary(r.store, parentSessionID)
	_ = writeLongRunCheckpoint(r.store, parentSessionID)
	return nil
}

func (r *Runner) resolvePromptTarget(parentSessionID string, req tools.AgentPromptRequest) (string, string, error) {
	if strings.TrimSpace(req.SessionID) != "" {
		meta, err := r.store.LoadMetadata(strings.TrimSpace(req.SessionID))
		if err != nil {
			return "", "", err
		}
		if strings.TrimSpace(meta.ParentSessionID) != parentSessionID {
			return "", "", fmt.Errorf("child session %s is not linked to parent session %s", meta.ID, parentSessionID)
		}
		return meta.ID, strings.TrimSpace(meta.QueueJobID), nil
	}
	jobID := strings.TrimSpace(req.QueueJobID)
	if jobID == "" {
		return "", "", errors.New("session_id or queue_job_id is required")
	}
	job, err := r.store.LoadJob(jobID)
	if err != nil {
		return "", "", err
	}
	if strings.TrimSpace(job.ParentSessionID) != parentSessionID {
		return "", "", fmt.Errorf("queue job %s is not linked to parent session %s", job.ID, parentSessionID)
	}
	if strings.TrimSpace(job.SessionID) != "" {
		meta, err := r.store.LoadMetadata(strings.TrimSpace(job.SessionID))
		if err != nil {
			return "", "", err
		}
		if strings.TrimSpace(meta.ParentSessionID) != parentSessionID {
			return "", "", fmt.Errorf("child session %s is not linked to parent session %s", meta.ID, parentSessionID)
		}
		if strings.TrimSpace(meta.QueueJobID) != "" && strings.TrimSpace(meta.QueueJobID) != job.ID {
			return "", "", fmt.Errorf("child session %s queue_job_id mismatch: got %q, want %q", meta.ID, meta.QueueJobID, job.ID)
		}
		return meta.ID, job.ID, nil
	}
	children, err := r.store.ListChildren(parentSessionID, -1)
	if err != nil {
		return "", "", err
	}
	for _, child := range children {
		if strings.TrimSpace(child.QueueJobID) == job.ID {
			return child.ID, job.ID, nil
		}
	}
	return "", "", fmt.Errorf("queue job %s has no linked running child session yet; use agent_status/agent_list and retry after the worker starts it", job.ID)
}

func (r *Runner) AgentList(_ context.Context, parentSessionID string) (tools.AgentListResult, error) {
	if _, err := r.store.LoadMetadata(parentSessionID); err != nil {
		return tools.AgentListResult{}, err
	}
	sessions, err := r.store.ListChildren(parentSessionID, -1)
	if err != nil {
		return tools.AgentListResult{}, err
	}
	jobs, err := r.store.ListJobsByParent(parentSessionID, -1)
	if err != nil {
		return tools.AgentListResult{}, err
	}
	return tools.AgentListResult{Sessions: sessions, Jobs: jobs}, nil
}

type QueueSubmitRequest struct {
	ParentSessionID string
	Prompt          string
	AgentName       string
	AgentRole       string
	ToolProfile     string
	Provider        string
	Model           string
	WorkerProfile   string
	ProviderOptions session.ProviderOptions
	Workdir         string
	SystemOverride  string
	Mode            string
	WaitMode        string
	ResumeParent    bool
	IsolationMode   string
	IsolationRoot   string
	SubBudget       *session.ChildSubBudget
}

func (r *Runner) QueueSubmit(_ context.Context, req QueueSubmitRequest) (session.QueueJob, error) {
	if strings.TrimSpace(req.Prompt) == "" {
		return session.QueueJob{}, errors.New("prompt is required")
	}
	if err := r.rejectParentLinkedActionDuringPendingPlanMode(req.ParentSessionID, "queue submission"); err != nil {
		return session.QueueJob{}, err
	}
	agentRole, err := normalizeAgentRole(req.AgentRole, req.AgentName)
	if err != nil {
		return session.QueueJob{}, err
	}
	req.AgentRole = agentRole
	toolProfile, err := resolveAgentToolProfile(req.AgentRole, req.ToolProfile)
	if err != nil {
		return session.QueueJob{}, err
	}
	req.ToolProfile = toolProfile
	mode, err := normalizeAndValidateRunMode(req.Mode, session.ModeExec)
	if err != nil {
		return session.QueueJob{}, err
	}
	waitMode, err := normalizeAndValidateParentWaitMode(req.WaitMode)
	if err != nil {
		return session.QueueJob{}, err
	}
	isolationMode, err := normalizeAndValidateIsolationMode(req.IsolationMode, isolationFallbackForAgentRole(req.AgentRole, "auto"))
	if err != nil {
		return session.QueueJob{}, err
	}
	rootSessionID := req.ParentSessionID
	var parentMeta *session.SessionMetadata
	if req.ParentSessionID != "" {
		loadedParentMeta, err := r.store.LoadMetadata(req.ParentSessionID)
		if err != nil {
			return session.QueueJob{}, err
		}
		if isNestedAgentParent(loadedParentMeta) {
			return session.QueueJob{}, errors.New("nested sub-agents are not allowed; only the root master session can create sub-agents")
		}
		parentMeta = &loadedParentMeta
		if parentMeta.RootSessionID != "" {
			rootSessionID = parentMeta.RootSessionID
		} else {
			rootSessionID = parentMeta.ID
		}
	}
	workdir, err := resolveRequestedWorkdir(req.Workdir, parentMeta)
	if err != nil {
		return session.QueueJob{}, err
	}
	providerOverrideForOpts := req.Provider
	if strings.TrimSpace(req.WorkerProfile) != "" && !strings.EqualFold(strings.TrimSpace(req.WorkerProfile), "default") {
		providerOverrideForOpts = req.WorkerProfile
	}
	providerName, modelName, providerCfg, profileOpts, err := resolveDelegatedProviderAndModel(r.cfg, parentMeta, req.Provider, req.Model, req.WorkerProfile, req.AgentRole)
	if err != nil {
		return session.QueueJob{}, WrapConfigError(err)
	}
	requestedOpts := mergeProviderOptions(profileOpts, req.ProviderOptions)
	providerOptions, err := resolvedChildProviderOptions(r.cfg, parentMeta, providerName, modelName, providerCfg, req.AgentRole, providerOverrideForOpts, requestedOpts)
	if err != nil {
		return session.QueueJob{}, err
	}
	createdAt := time.Now().UTC()
	jobID := session.NewQueueJobID()
	effectiveBudget, rollbackBudget, err := buildAndReserveChildEffectiveBudget(r.store, r.cfg, parentMeta, jobID, "", req.SubBudget, createdAt)
	if err != nil {
		return session.QueueJob{}, err
	}
	job := session.QueueJob{
		SchemaVersion:    1,
		ID:               jobID,
		CreatedAt:        createdAt.Format(time.RFC3339Nano),
		UpdatedAt:        createdAt.Format(time.RFC3339Nano),
		Status:           session.QueueStatusQueued,
		ParentSessionID:  req.ParentSessionID,
		RootSessionID:    rootSessionID,
		AgentName:        req.AgentName,
		AgentRole:        req.AgentRole,
		ToolProfile:      req.ToolProfile,
		Prompt:           req.Prompt,
		Mode:             mode,
		Provider:         providerName,
		Model:            modelName,
		ProviderOptions:  providerOptions,
		RequestedWorkdir: workdir,
		SystemOverride:   req.SystemOverride,
		Background:       true,
		WaitMode:         waitMode,
		ResumeParent:     req.ResumeParent,
		IsolationMode:    isolationMode,
		IsolationRoot:    req.IsolationRoot,
		EffectiveBudget:  effectiveBudget,
	}
	if err := r.store.EnqueueJob(job); err != nil {
		_ = rollbackBudget()
		return session.QueueJob{}, err
	}
	if job.ParentSessionID != "" {
		previousCoordination, err := r.store.SnapshotParentCoordination(job.ParentSessionID)
		if err != nil {
			_ = rollbackBudget()
			if deleteErr := r.store.DeleteJob(job.ID); deleteErr != nil {
				return session.QueueJob{}, fmt.Errorf("snapshot parent coordination for queue job %s failed with %v; delete queued job after failed parent coordination snapshot: %w", job.ID, err, deleteErr)
			}
			return session.QueueJob{}, err
		}
		if err := addParentQueueJob(r.store, job.ParentSessionID, job.ID, job.WaitMode); err != nil {
			_ = rollbackBudget()
			if deleteErr := r.store.DeleteJob(job.ID); deleteErr != nil {
				return session.QueueJob{}, fmt.Errorf("persist parent coordination for queue job %s failed with %v; delete queued job after failed parent coordination: %w", job.ID, err, deleteErr)
			}
			return session.QueueJob{}, err
		}
		if err := retryQueuePersistence("append session.child.queued event for job "+job.ID, func() error {
			return r.appendEvent(job.ParentSessionID, "session.child.queued", "delegate", map[string]any{
				"job_id":           job.ID,
				"agent_name":       job.AgentName,
				"agent_role":       job.AgentRole,
				"tool_profile":     job.ToolProfile,
				"provider":         job.Provider,
				"model":            job.Model,
				"provider_options": job.ProviderOptions,
				"isolation_mode":   job.IsolationMode,
				"wait_mode":        job.WaitMode,
				"resume_parent":    job.ResumeParent,
			})
		}); err != nil {
			if restoreErr := r.store.RestoreParentCoordination(job.ParentSessionID, previousCoordination); restoreErr != nil {
				_ = rollbackBudget()
				return session.QueueJob{}, fmt.Errorf("append session.child.queued event for queue job %s failed with %v; restore parent coordination after failed child queued event: %w", job.ID, err, restoreErr)
			}
			_ = rollbackBudget()
			if deleteErr := r.store.DeleteJob(job.ID); deleteErr != nil {
				return session.QueueJob{}, fmt.Errorf("append session.child.queued event for queue job %s failed with %v; delete queued job after failed child queued event: %w", job.ID, err, deleteErr)
			}
			return session.QueueJob{}, err
		}
		_ = writeSessionSummary(r.store, job.ParentSessionID)
		_ = writeLongRunCheckpoint(r.store, job.ParentSessionID)
	}
	return job, nil
}

func isNestedAgentParent(meta session.SessionMetadata) bool {
	return meta.Depth > 0 || strings.TrimSpace(meta.ParentSessionID) != ""
}

func (r *Runner) QueueShow(jobID string) (session.QueueJob, error) {
	return r.store.LoadJob(jobID)
}

func (r *Runner) QueueList(limit int) ([]session.QueueJob, error) {
	return r.store.ListJobs(limit)
}

func (r *Runner) ProcessNextJob(ctx context.Context) (session.QueueJob, bool, error) {
	job, ok, err := r.store.ClaimNextQueuedJobWithLimit(r.cfg.Runtime.MultiAgent.MaxActiveChildren)
	if err != nil || !ok {
		return job, ok, err
	}
	if job.ParentSessionID != "" {
		if err := retryQueuePersistence("append queue.job.claimed event for job "+job.ID, func() error {
			return r.appendEvent(job.ParentSessionID, "queue.job.claimed", "queue", map[string]any{
				"job_id":           job.ID,
				"claimed_by":       job.ClaimedBy,
				"process_start_id": job.ProcessStartID,
				"worker_pid":       job.WorkerPID,
				"agent_role":       job.AgentRole,
				"tool_profile":     job.ToolProfile,
				"provider":         job.Provider,
				"model":            job.Model,
				"provider_options": job.ProviderOptions,
				"isolation_mode":   job.IsolationMode,
			})
		}); err != nil {
			restored := clearQueueClaim(job)
			if restoreErr := r.store.SaveJob(restored); restoreErr != nil {
				return job, ok, fmt.Errorf("append queue.job.claimed event for queue job %s failed with %v; restore queued job after failed queue claim: %w", job.ID, err, restoreErr)
			}
			return restored, ok, err
		}
	}
	childRunner := NewRunner(r.cfg)
	childRunner.SetRunLifecycleHooks(r.lifecycleHooksSnapshot())
	runCtx, stopHeartbeat := r.startQueueJobHeartbeat(ctx, job.ID, job.ParentSessionID)
	childSessionID := session.NewSessionID()
	job.SessionID = childSessionID
	job.SessionStatus = session.StatusRunning
	if err := r.store.SaveJob(job); err != nil {
		return job, true, errors.Join(err, stopHeartbeat())
	}
	result, runErr := childRunner.Start(runCtx, StartRequest{
		SessionID:               childSessionID,
		Prompt:                  job.Prompt,
		Provider:                job.Provider,
		Model:                   job.Model,
		ProviderOptions:         job.ProviderOptions,
		ProviderOptionsResolved: job.ProviderOptions != (session.ProviderOptions{}),
		Workdir:                 job.RequestedWorkdir,
		Mode:                    job.Mode,
		SystemOverride:          job.SystemOverride,
		PlanInputUnavailable:    true,
		ParentSessionID:         job.ParentSessionID,
		AgentName:               job.AgentName,
		AgentRole:               job.AgentRole,
		ToolProfile:             job.ToolProfile,
		QueueJobID:              job.ID,
		IsolationMode:           job.IsolationMode,
		IsolationRoot:           job.IsolationRoot,
		EffectiveBudget:         session.CloneEffectiveBudget(job.EffectiveBudget),
	})
	leaseErr := stopHeartbeat()
	heartbeatJob, active, heartbeatErr := r.store.RefreshQueueJobLease(job.ID)
	switch {
	case heartbeatErr == nil && active:
		copyQueueLeaseFields(&job, heartbeatJob)
	case errors.Is(heartbeatErr, session.ErrQueueJobLeaseLost):
		leaseFailure := fmt.Errorf("queue job %s lost its durable lease before worker handoff: %w", job.ID, heartbeatErr)
		leaseErr = errors.Join(leaseErr, leaseFailure, r.recordQueueJobLeaseFailure(job.ParentSessionID, job.ID, leaseFailure, 1))
	case heartbeatErr == nil:
		// The child has already published a normal durable settlement.
	default:
		// Transient queue I/O failure on the final refresh: keep the last known
		// lease fields. The worker clears the lease a few lines below, so a stale
		// heartbeat timestamp cannot make this job look self-progressing.
	}
	if leaseErr != nil {
		// The durable running claim is no longer provably ours, so another owner
		// (reaper or a second worker) is responsible for settling this job.
		// Rewriting the snapshot here would clobber that owner's state; the lease
		// failure is already recorded as a durable parent event.
		return job, true, leaseErr
	}
	job.SessionID = result.SessionID
	job.SessionStatus = result.Status
	job.FinalText = result.FinalText
	job.LastError = result.LastError
	queueReconcileErr := runErr != nil && result.SessionID != "" && result.Status != "" && isLinkedQueueJobReconcileError(runErr)
	var handoffErr error
	if result.SessionID != "" {
		var loadedChildMeta session.SessionMetadata
		if meta, err := childRunner.store.LoadMetadata(result.SessionID); err == nil {
			loadedChildMeta = meta
			job.EffectiveWorkdir = meta.Workdir
			job.EffectiveBudget = session.CloneEffectiveBudget(meta.EffectiveBudget)
			job.ToolProfile = meta.ToolProfile
			if meta.Isolation != nil && strings.TrimSpace(meta.Isolation.Mode) != "" {
				job.IsolationMode = meta.Isolation.Mode
			}
		} else {
			handoffErr = fmt.Errorf("load child session metadata for queue job %s: %w", job.ID, err)
		}
		if handoffErr == nil {
			if messages, err := childRunner.store.LoadMessages(result.SessionID); err == nil {
				job.VisiblePaths = collectVisibleSessionOutputs(job.EffectiveWorkdir, messages)
				var syncErr error
				job.VisiblePaths, syncErr = syncVisibleSessionOutputs(job.RequestedWorkdir, job.EffectiveWorkdir, job.VisiblePaths)
				if syncErr != nil {
					handoffErr = fmt.Errorf("sync child visible outputs for queue job %s: %w", job.ID, syncErr)
				}
			} else {
				handoffErr = fmt.Errorf("load child session messages.jsonl for queue job %s: %w", job.ID, err)
			}
		}
		if handoffErr == nil {
			if childState, stateErr := childRunner.store.LoadState(result.SessionID); stateErr == nil {
				report, reportErr := buildAndPersistChildTaskReport(childRunner.store, loadedChildMeta, childState, job.Prompt, job.FinalText, nil, job.VisiblePaths)
				if reportErr == nil && report != nil {
					job.TaskReport = session.CloneTaskReport(report)
					job.FinalText = report.FinalReply
				}
			}
		}
	}
	if handoffErr != nil {
		job.Status = session.QueueStatusFailed
		job.LastError = handoffErr.Error()
	} else if (runErr != nil && !queueReconcileErr) || result.Status == session.StatusFailed {
		job.Status = session.QueueStatusFailed
		if job.LastError == "" && runErr != nil {
			job.LastError = runErr.Error()
		}
	} else if result.Status == session.StatusCompleted {
		job.Status = session.QueueStatusCompleted
	} else if result.Status == session.StatusCancelled {
		job.Status = session.QueueStatusCancelled
		job.StopReason = session.QueueStopReasonAgentStop
		if job.LastError == "" {
			job.LastError = "cancelled by parent agent"
		}
	} else {
		job.Status = session.QueueStatusBlocked
		if job.LastError == "" {
			job.LastError = "child session is resumable: " + result.Status
		}
	}
	clearQueueLeaseFields(&job)
	writeMode := session.QueueExecutionSettlement
	if handoffErr != nil {
		writeMode = session.QueueExecutionFailedHandoff
	}
	if err := retryQueuePersistence("persist queue job "+job.ID, func() error {
		committed, err := r.store.UpdateQueueJobAfterExecution(job.ID, writeMode, func(current *session.QueueJob) { *current = job })
		if err == nil {
			job = committed
		}
		return err
	}); err != nil {
		if errors.Is(err, session.ErrQueueJobLeaseLost) {
			return job, true, errors.Join(err, r.recordQueueJobLeaseFailure(job.ParentSessionID, job.ID, err, 1))
		}
		return job, true, err
	}
	if job.ParentSessionID != "" {
		_ = settleParentChildSubBudgetSpend(r.store, job.ParentSessionID, job.ID, job.SessionID, job.EffectiveBudget, isTerminalQueueStatus(job.Status))
		var terminalCoordinationSnapshot session.ParentCoordinationSnapshot
		var restoreTerminalCoordination bool
		if isTerminalQueueStatus(job.Status) {
			var snapshotErr error
			terminalCoordinationSnapshot, snapshotErr = r.store.SnapshotParentCoordination(job.ParentSessionID)
			if snapshotErr != nil {
				return job, true, snapshotErr
			}
			restoreTerminalCoordination = true
			if err := resolveParentQueueJob(r.store, job.ParentSessionID, job.ID, job.Status); err != nil {
				return job, true, err
			}
		}
		notification := session.NewBackgroundNotification(job)
		notificationSnapshot, snapshotErr := r.store.SnapshotBackgroundNotification(job.ParentSessionID, job.ID)
		if snapshotErr != nil {
			if restoreTerminalCoordination {
				if restoreErr := r.store.RestoreParentCoordination(job.ParentSessionID, terminalCoordinationSnapshot); restoreErr != nil {
					return job, true, fmt.Errorf("snapshot background notification for job %s failed with %v; restore parent coordination: %w", job.ID, snapshotErr, restoreErr)
				}
			}
			return job, true, snapshotErr
		}
		if err := retryQueuePersistence("append background notification for job "+job.ID, func() error {
			return r.store.EnsureBackgroundNotification(job.ParentSessionID, notification)
		}); err != nil {
			if restoreTerminalCoordination {
				if restoreErr := r.store.RestoreParentCoordination(job.ParentSessionID, terminalCoordinationSnapshot); restoreErr != nil {
					return job, true, fmt.Errorf("append background notification for job %s failed with %v; restore parent coordination: %w", job.ID, err, restoreErr)
				}
			}
			return job, true, err
		}
		if err := retryQueuePersistence("append queue notified event for job "+job.ID, func() error {
			_, err := r.appendQueueJobEventOnce(job.ParentSessionID, "queue.job.notified", job)
			return err
		}); err != nil {
			if restoreTerminalCoordination {
				if restoreErr := r.store.RestoreParentCoordination(job.ParentSessionID, terminalCoordinationSnapshot); restoreErr != nil {
					return job, true, fmt.Errorf("append queue notified event for job %s failed with %v; restore parent coordination after failed queue notified event: %w", job.ID, err, restoreErr)
				}
			}
			if restoreErr := r.store.RestoreBackgroundNotification(job.ParentSessionID, notificationSnapshot); restoreErr != nil {
				return job, true, fmt.Errorf("append queue notified event for job %s failed with %v; restore background notification after failed queue notified event: %w", job.ID, err, restoreErr)
			}
			return job, true, err
		}
		eventType := "queue.job.blocked"
		if job.Status == session.QueueStatusCompleted {
			eventType = "queue.job.completed"
		}
		if job.Status == session.QueueStatusCancelled {
			eventType = "queue.job.cancelled"
		}
		if job.Status == session.QueueStatusFailed {
			eventType = "queue.job.failed"
		}
		if err := retryQueuePersistence("append queue lifecycle event "+eventType+" for job "+job.ID, func() error {
			exists, err := r.queueJobEventExists(job.ParentSessionID, eventType, job.ID)
			if err != nil {
				return err
			}
			if exists {
				return nil
			}
			if r.beforeQueueLifecycleEvent != nil {
				r.beforeQueueLifecycleEvent(job, eventType)
			}
			return r.appendQueueJobEvent(job.ParentSessionID, eventType, job)
		}); err != nil {
			if restoreTerminalCoordination {
				if restoreErr := r.store.RestoreParentCoordination(job.ParentSessionID, terminalCoordinationSnapshot); restoreErr != nil {
					return job, true, fmt.Errorf("append queue lifecycle event %s for job %s failed with %v; restore parent coordination after failed queue lifecycle event: %w", eventType, job.ID, err, restoreErr)
				}
			}
			if restoreErr := r.store.RestoreBackgroundNotification(job.ParentSessionID, notificationSnapshot); restoreErr != nil {
				return job, true, fmt.Errorf("append queue lifecycle event %s for job %s failed with %v; restore background notification after failed queue lifecycle event: %w", eventType, job.ID, err, restoreErr)
			}
			return job, true, err
		}
		_ = writeSessionSummary(r.store, job.ParentSessionID)
		_ = writeLongRunCheckpoint(r.store, job.ParentSessionID)
	}
	// Failed jobs are part of normal queue lifecycle. Persist the failure on the
	// job record and let the worker keep polling unless queue I/O itself failed.
	return job, true, nil
}

// queueJobHeartbeatFailureThreshold bounds how many consecutive transient
// heartbeat write failures are tolerated before the durable lease is treated as
// lost. Transient queue I/O errors are expected to recover within a few ticks;
// beyond that the worker can no longer prove it still owns the job.
const queueJobHeartbeatFailureThreshold = 3

// startQueueJobHeartbeat keeps the durable queue lease fresh while a child run
// executes. The returned context is cancelled once the lease can no longer be
// proven to belong to this process, so the child stops cooperatively instead of
// executing without a durable claim while the reaper treats the job as orphaned.
// The returned stop function reports the lease failure, if any, so the caller
// can converge the job as an execution failure instead of silently claiming a
// result under a lost lease.
func (r *Runner) startQueueJobHeartbeat(ctx context.Context, jobID, parentSessionID string) (context.Context, func() error) {
	runCtx, cancelRun := context.WithCancel(ctx)
	heartbeatCtx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	interval := r.queueJobHeartbeatInterval()
	var leaseErr error
	go func() {
		defer close(done)
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		consecutiveFailures := 0
		for {
			select {
			case <-heartbeatCtx.Done():
				return
			default:
			}
			_, active, err := r.store.RefreshQueueJobLease(jobID)
			switch {
			case err == nil && active:
				consecutiveFailures = 0
			case err == nil:
				// Normal settlement leaves no running lease to renew.
				return
			case errors.Is(err, session.ErrQueueJobLeaseLost):
				leaseErr = fmt.Errorf("queue job %s lost its durable lease during execution: %w", jobID, err)
				cancelRun()
				leaseErr = errors.Join(leaseErr, r.recordQueueJobLeaseFailure(parentSessionID, jobID, leaseErr, consecutiveFailures))
				return
			default:
				consecutiveFailures++
				if consecutiveFailures >= queueJobHeartbeatFailureThreshold {
					leaseErr = fmt.Errorf("queue job %s heartbeat failed %d consecutive times: %w", jobID, consecutiveFailures, err)
					cancelRun()
					leaseErr = errors.Join(leaseErr, r.recordQueueJobLeaseFailure(parentSessionID, jobID, leaseErr, consecutiveFailures))
					return
				}
			}
			select {
			case <-heartbeatCtx.Done():
				return
			case <-ticker.C:
			}
		}
	}()
	return runCtx, func() error {
		cancel()
		<-done
		cancelRun()
		return leaseErr
	}
}

// recordQueueJobLeaseFailure persists the lease failure into the parent session
// event log so the fact survives the process, instead of leaving it only in the
// worker's memory.
func (r *Runner) recordQueueJobLeaseFailure(parentSessionID, jobID string, leaseErr error, consecutiveFailures int) error {
	if strings.TrimSpace(parentSessionID) == "" {
		return nil
	}
	return retryQueuePersistence("append queue.job.lease_lost event for job "+jobID, func() error {
		return r.appendEvent(parentSessionID, "queue.job.lease_lost", "queue", map[string]any{
			"job_id":               jobID,
			"last_error":           leaseErr.Error(),
			"consecutive_failures": consecutiveFailures,
		})
	})
}

func isTerminalQueueStatus(status string) bool {
	return status == session.QueueStatusCompleted || status == session.QueueStatusCancelled || status == session.QueueStatusFailed
}

func (r *Runner) appendQueueJobEventOnce(parentSessionID, eventType string, job session.QueueJob) (bool, error) {
	exists, err := r.queueJobEventExists(parentSessionID, eventType, job.ID)
	if err != nil {
		return false, err
	}
	if exists {
		return false, nil
	}
	return true, r.appendQueueJobEvent(parentSessionID, eventType, job)
}

func (r *Runner) queueJobEventExists(parentSessionID, eventType, jobID string) (bool, error) {
	eventsList, err := r.store.LoadEvents(parentSessionID)
	if err != nil {
		return false, err
	}
	for _, evt := range eventsList {
		if evt.Type != eventType {
			continue
		}
		eventJobID, _ := evt.Data["job_id"].(string)
		if eventJobID == jobID {
			return true, nil
		}
	}
	return false, nil
}

func (r *Runner) appendQueueJobEvent(parentSessionID, eventType string, job session.QueueJob) error {
	data := map[string]any{
		"job_id":           job.ID,
		"session_id":       job.SessionID,
		"status":           job.Status,
		"agent_role":       job.AgentRole,
		"tool_profile":     job.ToolProfile,
		"provider":         job.Provider,
		"model":            job.Model,
		"provider_options": job.ProviderOptions,
		"isolation_mode":   job.IsolationMode,
		"stop_reason":      job.StopReason,
		"last_error":       job.LastError,
	}
	if job.EffectiveBudget != nil {
		data["effective_budget"] = effectiveBudgetEventData(job.EffectiveBudget)
	}
	return r.appendEvent(parentSessionID, eventType, "queue", data)
}

func (r *Runner) queueJobHeartbeatInterval() time.Duration {
	interval := time.Duration(r.cfg.Runtime.Queue.PollIntervalMS) * time.Millisecond
	if interval <= 0 {
		interval = time.Second
	}
	if interval < 50*time.Millisecond {
		return 50 * time.Millisecond
	}
	if interval > 5*time.Second {
		return 5 * time.Second
	}
	return interval
}

func copyQueueLeaseFields(target *session.QueueJob, source session.QueueJob) {
	target.ClaimedBy = source.ClaimedBy
	target.ClaimedAt = source.ClaimedAt
	target.HeartbeatAt = source.HeartbeatAt
	target.WorkerPID = source.WorkerPID
	target.ProcessStartID = source.ProcessStartID
}

func clearQueueLeaseFields(job *session.QueueJob) {
	if job == nil {
		return
	}
	job.ClaimedBy = ""
	job.ClaimedAt = ""
	job.HeartbeatAt = ""
	job.WorkerPID = 0
	job.ProcessStartID = ""
}

func clearQueueClaim(job session.QueueJob) session.QueueJob {
	job.Status = session.QueueStatusQueued
	clearQueueLeaseFields(&job)
	job.SessionID = ""
	job.SessionStatus = ""
	job.EffectiveWorkdir = ""
	job.VisiblePaths = nil
	job.LastError = ""
	job.FinalText = ""
	return job
}

func retryQueuePersistence(label string, fn func() error) error {
	var lastErr error
	for attempt := 1; attempt <= 4; attempt++ {
		if err := fn(); err == nil {
			return nil
		} else {
			lastErr = err
		}
		time.Sleep(time.Duration(attempt*25) * time.Millisecond)
	}
	return fmt.Errorf("%s: %w", label, lastErr)
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return value
		}
	}
	return ""
}

func collectVisibleSessionOutputs(workdir string, messages []session.Message) []string {
	base, ok := resolvedExistingDir(workdir)
	if !ok {
		return nil
	}
	paths := make([]string, 0, 4)
	for _, msg := range messages {
		if msg.Role != "tool" {
			continue
		}
		for _, result := range msg.ToolResults {
			if result.IsError || (result.Name != "write_file" && result.Name != "edit_file") {
				continue
			}
			path, _ := result.Metadata["path"].(string)
			target, ok := resolvedExistingPath(path)
			if !ok {
				continue
			}
			rel, ok := relativePathWithin(base, target)
			if !ok {
				continue
			}
			rel = filepath.ToSlash(rel)
			if !isProjectMemoryPath(rel) {
				valid, _ := result.Metadata["review_artifact_valid"].(bool)
				if !valid && !looksFinalArtifactPath(rel) && !looksFinalArtifactPath(target) {
					continue
				}
			}
			paths = append(paths, rel)
		}
	}
	return uniqueRelativePaths(paths)
}

func syncVisibleSessionOutputs(requestedWorkdir, effectiveWorkdir string, visiblePaths []string) ([]string, error) {
	visiblePaths = uniqueRelativePaths(visiblePaths)
	if len(visiblePaths) == 0 {
		return nil, nil
	}
	requestedRoot, ok := resolvedExistingDir(requestedWorkdir)
	if !ok {
		return nil, fmt.Errorf("requested workdir is not an existing directory: %s", requestedWorkdir)
	}
	effectiveRoot, ok := resolvedExistingDir(effectiveWorkdir)
	if !ok {
		return nil, fmt.Errorf("effective workdir is not an existing directory: %s", effectiveWorkdir)
	}
	if requestedRoot == effectiveRoot {
		return visiblePaths, nil
	}
	out := make([]string, 0, len(visiblePaths))
	for _, rel := range visiblePaths {
		if err := tools.CheckWorkspaceWriteInputAllowed(requestedRoot, rel); err != nil {
			return out, fmt.Errorf("visible output %s is not allowed in requested workdir: %w", rel, err)
		}
		src, err := tools.ResolveWorkspacePath(effectiveRoot, rel)
		if err != nil {
			return out, fmt.Errorf("resolve visible output source %s: %w", rel, err)
		}
		dst, err := tools.ResolveWorkspacePath(requestedRoot, rel)
		if err != nil {
			return out, fmt.Errorf("resolve visible output destination %s: %w", rel, err)
		}
		if err := tools.CheckWorkspaceWriteAllowed(requestedRoot, dst); err != nil {
			return out, fmt.Errorf("visible output %s is not allowed in requested workdir: %w", rel, err)
		}
		data, _, err := fileutil.ReadRegularFileNoSymlink(src)
		if err != nil {
			return out, fmt.Errorf("read visible output %s from child workdir: %w", rel, err)
		}
		if err := fileutil.AtomicWriteFileNoSymlink(dst, data, 0o600); err != nil {
			return out, fmt.Errorf("write visible output %s to requested workdir: %w", rel, err)
		}
		out = append(out, rel)
	}
	return uniqueRelativePaths(out), nil
}

func resolvedExistingDir(path string) (string, bool) {
	cleaned := strings.TrimSpace(path)
	if cleaned == "" {
		return "", false
	}
	abs, err := procutil.Abs(cleaned)
	if err != nil {
		return "", false
	}
	resolved, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return "", false
	}
	info, err := os.Stat(resolved)
	if err != nil || !info.IsDir() {
		return "", false
	}
	return resolved, true
}

func resolvedExistingPath(path string) (string, bool) {
	cleaned := strings.TrimSpace(path)
	if cleaned == "" {
		return "", false
	}
	abs, err := procutil.Abs(cleaned)
	if err != nil {
		return "", false
	}
	resolved, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return "", false
	}
	if _, err := os.Stat(resolved); err != nil {
		return "", false
	}
	return resolved, true
}

func relativePathWithin(base, target string) (string, bool) {
	rel, err := filepath.Rel(base, target)
	if err != nil || rel == "." {
		return "", false
	}
	if strings.HasPrefix(rel, ".."+string(filepath.Separator)) || rel == ".." {
		return "", false
	}
	return filepath.Clean(rel), true
}

func uniqueRelativePaths(paths []string) []string {
	if len(paths) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(paths))
	out := make([]string, 0, len(paths))
	for _, path := range paths {
		cleaned, ok := session.CleanRelativePath(path)
		if !ok {
			continue
		}
		if _, exists := seen[cleaned]; exists {
			continue
		}
		seen[cleaned] = struct{}{}
		out = append(out, cleaned)
	}
	return out
}

// ChildResumeLease holds an active child concurrency slot (direct reservation
// or resumed queue job lease) and pre-resume parent coordination snapshot when
// a slot-yielded or paused child session is continued via human approval/input
// or direct Runner.Continue.
type ChildResumeLease struct {
	mu                         sync.Mutex
	runner                     *Runner
	parentSessionID            string
	childSessionID             string
	queueJobID                 string
	previousJob                session.QueueJob
	directSlotReserved         bool
	coordSnapshot              session.ParentCoordinationSnapshot
	coordMutated               bool
	directParentEventsSnapshot []events.Event
	hasParentEventsSnapshot    bool
	closed                     bool
}

func (l *ChildResumeLease) isClosed() bool {
	if l == nil {
		return true
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.closed
}

// Rollback releases a pre-run child resume slot and restores pre-resume parent
// coordination facts when continuation aborts before execution starts.
func (l *ChildResumeLease) Rollback() error {
	if l == nil {
		return nil
	}
	l.mu.Lock()
	if l.closed {
		l.mu.Unlock()
		return nil
	}
	l.closed = true
	l.mu.Unlock()

	var errs []error
	if err := l.runner.releasePromptedChildRunSlot(l.childSessionID, l.previousJob, l.directSlotReserved); err != nil {
		errs = append(errs, err)
	}
	if l.coordMutated {
		if err := l.runner.store.RestoreParentCoordination(l.parentSessionID, l.coordSnapshot); err != nil {
			errs = append(errs, err)
		}
		if l.hasParentEventsSnapshot {
			if err := l.runner.store.RestoreEvents(l.parentSessionID, l.directParentEventsSnapshot); err != nil {
				errs = append(errs, err)
			}
		}
	}
	return errors.Join(errs...)
}

// AcquireChildResumeSlot validates and reserves a child concurrency slot for
// resuming a child session via human approval/input or Web/CLI continuation.
// For root sessions (ParentSessionID == ""), it returns (nil, nil).
func (r *Runner) AcquireChildResumeSlot(sessionID string) (*ChildResumeLease, error) {
	meta, err := r.store.LoadMetadata(sessionID)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(meta.ParentSessionID) == "" {
		return nil, nil
	}
	state, err := r.store.LoadState(sessionID)
	if err != nil {
		return nil, err
	}
	if state.Status == session.StatusPaused && session.IsChildBudgetPauseReason(state.PauseReason) {
		return nil, fmt.Errorf("child session %s is paused by %s; only its parent can resume it with an explicit budget extension", meta.ID, state.PauseReason)
	}
	if err := ValidateContinueTargetWithStore(r.store, meta, state); err != nil {
		return nil, err
	}
	return r.acquireChildResumeSlotForMeta(meta)
}

func (r *Runner) acquireChildResumeSlotForMeta(meta session.SessionMetadata) (*ChildResumeLease, error) {
	parentID := strings.TrimSpace(meta.ParentSessionID)
	if parentID == "" {
		return nil, nil
	}
	rootID := strings.TrimSpace(meta.RootSessionID)
	if rootID == "" {
		if parentMeta, err := r.store.LoadMetadata(parentID); err == nil {
			rootID = firstNonEmpty(strings.TrimSpace(parentMeta.RootSessionID), parentMeta.ID)
		}
	}
	if rootID == "" {
		rootID = parentID
	}
	limit := r.cfg.Runtime.MultiAgent.MaxActiveChildren
	queueJobID := strings.TrimSpace(meta.QueueJobID)
	if queueJobID != "" {
		previous, acquired, err := r.store.AcquireQueueChildResumeSlot(parentID, queueJobID, meta.ID, limit)
		if err != nil {
			return nil, fmt.Errorf("acquire queue child resume slot for %s: %w", queueJobID, err)
		}
		if !acquired {
			return nil, fmt.Errorf("%w: %d", ErrChildSlotCapacity, limit)
		}
		coordSnapshot, snapErr := r.store.SnapshotParentCoordination(parentID)
		coordMutated := false
		if snapErr == nil && coordSnapshot.HasCoordination && containsStringValue(coordSnapshot.Coordination.WaitingApprovalQueueJobs, queueJobID) {
			if _, _, mutErr := r.store.MutateParentCoordination(parentID, func(coordination *session.ParentCoordination) error {
				coordination.WaitingApprovalQueueJobs = removeString(coordination.WaitingApprovalQueueJobs, queueJobID)
				coordination.UnresolvedQueueJobs = appendUnique(coordination.UnresolvedQueueJobs, queueJobID)
				coordination.Parked = shouldParkParent(*coordination)
				return nil
			}); mutErr != nil {
				_ = r.releasePromptedChildRunSlot(meta.ID, previous, false)
				return nil, mutErr
			}
			coordMutated = true
		}
		return &ChildResumeLease{
			runner:          r,
			parentSessionID: parentID,
			childSessionID:  meta.ID,
			queueJobID:      queueJobID,
			previousJob:     previous,
			coordSnapshot:   coordSnapshot,
			coordMutated:    coordMutated,
		}, nil
	}

	acquired, err := r.store.AcquireDirectChildSlot(parentID, rootID, meta.ID, limit)
	if err != nil {
		return nil, err
	}
	if !acquired {
		return nil, fmt.Errorf("%w: %d", ErrChildSlotCapacity, limit)
	}
	coordSnapshot, snapErr := r.store.SnapshotParentCoordination(parentID)
	if snapErr != nil {
		_ = r.store.ReleaseDirectChildSlot(meta.ID)
		return nil, snapErr
	}
	parentEvents, evErr := r.store.LoadEvents(parentID)
	hasEvents := evErr == nil
	if hasEvents {
		if err := addParentChildSession(r.store, parentID, meta.ID, parentWaitAll); err != nil {
			_ = r.store.ReleaseDirectChildSlot(meta.ID)
			return nil, err
		}
	} else {
		if _, _, mutErr := r.store.MutateParentCoordination(parentID, func(coordination *session.ParentCoordination) error {
			if coordination.ParentSessionID == "" {
				*coordination = newParentCoordination(parentID)
			}
			coordination.CompletedChildSessions = removeString(coordination.CompletedChildSessions, meta.ID)
			coordination.FailedChildSessions = removeString(coordination.FailedChildSessions, meta.ID)
			coordination.CancelledChildSessions = removeString(coordination.CancelledChildSessions, meta.ID)
			coordination.WaitingApprovalChildSessions = removeString(coordination.WaitingApprovalChildSessions, meta.ID)
			coordination.UnresolvedChildSessions = appendUnique(coordination.UnresolvedChildSessions, meta.ID)
			coordination.Parked = shouldParkParent(*coordination)
			return nil
		}); mutErr != nil {
			_ = r.store.ReleaseDirectChildSlot(meta.ID)
			return nil, mutErr
		}
	}
	return &ChildResumeLease{
		runner:                     r,
		parentSessionID:            parentID,
		childSessionID:             meta.ID,
		directSlotReserved:         true,
		coordSnapshot:              coordSnapshot,
		coordMutated:               true,
		directParentEventsSnapshot: parentEvents,
		hasParentEventsSnapshot:    hasEvents,
	}, nil
}

func (r *Runner) settleChildResumeLease(l *ChildResumeLease, fallbackMeta session.SessionMetadata, result RunResult, runErr error, heartbeatErr error) error {
	if l == nil {
		return nil
	}
	l.mu.Lock()
	if l.closed {
		l.mu.Unlock()
		return nil
	}
	l.closed = true
	l.mu.Unlock()

	var settleErr error
	if l.directSlotReserved {
		if relErr := r.store.ReleaseDirectChildSlot(l.childSessionID); relErr != nil {
			settleErr = errors.Join(settleErr, relErr)
		}
	}
	if l.queueJobID != "" && (heartbeatErr != nil || errors.Is(runErr, session.ErrQueueJobLeaseLost)) {
		return errors.Join(settleErr, heartbeatErr)
	}

	childMeta := fallbackMeta
	if loadedMeta, mErr := r.store.LoadMetadata(l.childSessionID); mErr == nil {
		childMeta = loadedMeta
	}
	childState, stateErr := r.store.LoadState(l.childSessionID)
	if stateErr != nil {
		childState = session.State{Status: firstNonEmpty(result.Status, session.StatusFailed), LastError: result.LastError}
	}
	if result.SessionID == "" {
		result.SessionID = l.childSessionID
	}
	if result.Status == "" {
		result.Status = childState.Status
	}

	if l.queueJobID != "" {
		if recErr := r.reconcilePromptedChildJob(l.parentSessionID, l.previousJob, result); recErr != nil {
			settleErr = errors.Join(settleErr, recErr)
		}
		return settleErr
	}

	var visiblePaths []string
	if messages, msgErr := r.store.LoadMessages(l.childSessionID); msgErr == nil {
		effWD := firstNonEmpty(childMeta.Workdir, childMeta.RequestedWorkdir)
		reqWD := childMeta.RequestedWorkdir
		if reqWD == "" {
			if pMeta, pErr := r.store.LoadMetadata(l.parentSessionID); pErr == nil {
				reqWD = firstNonEmpty(pMeta.Workdir, pMeta.RequestedWorkdir)
			}
		}
		visiblePaths = collectVisibleSessionOutputs(effWD, messages)
		if reqWD != "" && effWD != "" {
			if synced, syncErr := syncVisibleSessionOutputs(reqWD, effWD, visiblePaths); syncErr == nil {
				visiblePaths = synced
			}
		}
	}
	report, _ := buildAndPersistChildTaskReport(r.store, childMeta, childState, "", result.FinalText, nil, visiblePaths)
	isTerminal := isTerminalSessionStatus(childState.Status)
	_ = settleParentChildSubBudgetSpend(r.store, l.parentSessionID, "", l.childSessionID, childMeta.EffectiveBudget, isTerminal)
	if isTerminal {
		if recErr := resolveParentChildSession(r.store, l.parentSessionID, l.childSessionID, childState.Status); recErr != nil {
			settleErr = errors.Join(settleErr, recErr)
		}
		n := session.NewChildSessionNotification(childMeta, childState, report, visiblePaths)
		n.WatermarkKey = buildChildReportWatermarkKey("", l.childSessionID, "", childState.Status, childState.Phase, childState.Turn)
		_ = r.store.EnsureBackgroundNotification(l.parentSessionID, n)
		_ = writeSessionSummary(r.store, l.parentSessionID)
		_ = writeLongRunCheckpoint(r.store, l.parentSessionID)
	}
	return settleErr
}
