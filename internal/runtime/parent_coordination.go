package runtime

import (
	"errors"
	"fmt"
	"io/fs"
	"sort"
	"strconv"
	"strings"
	"time"

	"aegis-agent/internal/events"
	"aegis-agent/internal/session"
)

const (
	parentWaitAll = "wait-all"
	parentWaitAny = "wait-any"
)

type coordinationDeadlockInfo struct {
	Reason          string
	Signature       string
	Deadlocked      bool
	StalledJobs     []string
	StalledChildren []string
}

type RunningChildSummary struct {
	TaskID     string `json:"task_id"`
	SessionID  string `json:"session_id,omitempty"`
	QueueJobID string `json:"queue_job_id,omitempty"`
	AgentName  string `json:"agent_name,omitempty"`
	AgentRole  string `json:"agent_role,omitempty"`
	Status     string `json:"status"`
	Phase      string `json:"phase,omitempty"`
	Model      string `json:"model,omitempty"`
}

func normalizeParentWaitMode(value string) string {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "any", "wait-any", "wait_any":
		return parentWaitAny
	default:
		return parentWaitAll
	}
}

func normalizeAndValidateParentWaitMode(value string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "", "default", "all", "wait-all", "wait_all":
		return parentWaitAll, nil
	case "any", "wait-any", "wait_any":
		return parentWaitAny, nil
	default:
		return "", fmt.Errorf("unsupported wait mode %q (expected one of: wait-all, wait-any, all, any, default)", strings.TrimSpace(value))
	}
}

func addParentChildSession(store *session.Store, parentSessionID, childSessionID, waitMode string) error {
	if strings.TrimSpace(parentSessionID) == "" || strings.TrimSpace(childSessionID) == "" {
		return nil
	}
	previousCoordination, err := store.SnapshotParentCoordination(parentSessionID)
	if err != nil {
		return err
	}
	var wasParked bool
	coordination, _, err := store.MutateParentCoordination(parentSessionID, func(coordination *session.ParentCoordination) error {
		if coordination.ParentSessionID == "" {
			*coordination = newParentCoordination(parentSessionID)
		}
		wasParked = coordination.Parked
		coordination.WaitMode = mergeWaitMode(coordination.WaitMode, waitMode)
		coordination.CompletedChildSessions = removeString(coordination.CompletedChildSessions, childSessionID)
		coordination.FailedChildSessions = removeString(coordination.FailedChildSessions, childSessionID)
		coordination.CancelledChildSessions = removeString(coordination.CancelledChildSessions, childSessionID)
		coordination.WaitingApprovalChildSessions = removeString(coordination.WaitingApprovalChildSessions, childSessionID)
		coordination.UnresolvedChildSessions = appendUnique(coordination.UnresolvedChildSessions, childSessionID)
		coordination.Parked = shouldParkParent(*coordination)
		return nil
	})
	if err != nil {
		return err
	}
	if err := emitParentCoordinationTransition(store, coordination, wasParked, "child_session", childSessionID); err != nil {
		return restoreParentCoordinationAfterTransitionError(store, parentSessionID, previousCoordination, err)
	}
	return nil
}

func addParentQueueJob(store *session.Store, parentSessionID, jobID, waitMode string) error {
	if strings.TrimSpace(parentSessionID) == "" || strings.TrimSpace(jobID) == "" {
		return nil
	}
	previousCoordination, err := store.SnapshotParentCoordination(parentSessionID)
	if err != nil {
		return err
	}
	var wasParked bool
	coordination, _, err := store.MutateParentCoordination(parentSessionID, func(coordination *session.ParentCoordination) error {
		if coordination.ParentSessionID == "" {
			*coordination = newParentCoordination(parentSessionID)
		}
		wasParked = coordination.Parked
		coordination.WaitMode = mergeWaitMode(coordination.WaitMode, waitMode)
		coordination.WaitingApprovalQueueJobs = removeString(coordination.WaitingApprovalQueueJobs, jobID)
		coordination.UnresolvedQueueJobs = appendUnique(coordination.UnresolvedQueueJobs, jobID)
		coordination.Parked = shouldParkParent(*coordination)
		return nil
	})
	if err != nil {
		return err
	}
	if err := emitParentCoordinationTransition(store, coordination, wasParked, "queue_job", jobID); err != nil {
		return restoreParentCoordinationAfterTransitionError(store, parentSessionID, previousCoordination, err)
	}
	return nil
}

func resolveParentChildSession(store *session.Store, parentSessionID, childSessionID, status string) error {
	if strings.TrimSpace(parentSessionID) == "" || strings.TrimSpace(childSessionID) == "" {
		return nil
	}
	if !isTerminalSessionStatus(status) {
		return nil
	}
	previousCoordination, err := store.SnapshotParentCoordination(parentSessionID)
	if err != nil {
		return err
	}
	var wasParked bool
	coordination, _, err := store.MutateParentCoordination(parentSessionID, func(coordination *session.ParentCoordination) error {
		if coordination.ParentSessionID == "" {
			*coordination = newParentCoordination(parentSessionID)
		}
		wasParked = coordination.Parked
		coordination.UnresolvedChildSessions = removeString(coordination.UnresolvedChildSessions, childSessionID)
		coordination.WaitingApprovalChildSessions = removeString(coordination.WaitingApprovalChildSessions, childSessionID)
		coordination.CompletedChildSessions = removeString(coordination.CompletedChildSessions, childSessionID)
		coordination.FailedChildSessions = removeString(coordination.FailedChildSessions, childSessionID)
		coordination.CancelledChildSessions = removeString(coordination.CancelledChildSessions, childSessionID)
		if status == session.StatusFailed {
			coordination.FailedChildSessions = appendUnique(coordination.FailedChildSessions, childSessionID)
		} else if status == session.StatusCancelled {
			coordination.CancelledChildSessions = appendUnique(coordination.CancelledChildSessions, childSessionID)
		} else {
			coordination.CompletedChildSessions = appendUnique(coordination.CompletedChildSessions, childSessionID)
		}
		coordination.Parked = shouldParkParent(*coordination)
		return nil
	})
	if err != nil {
		return err
	}
	if err := emitParentCoordinationTransition(store, coordination, wasParked, "child_session", childSessionID); err != nil {
		return restoreParentCoordinationAfterTransitionError(store, parentSessionID, previousCoordination, err)
	}
	return nil
}

func isTerminalSessionStatus(status string) bool {
	return status == session.StatusCompleted || status == session.StatusCancelled || status == session.StatusFailed
}

func resolveParentQueueJob(store *session.Store, parentSessionID, jobID, status string) error {
	if strings.TrimSpace(parentSessionID) == "" || strings.TrimSpace(jobID) == "" {
		return nil
	}
	previousCoordination, err := store.SnapshotParentCoordination(parentSessionID)
	if err != nil {
		return err
	}
	var wasParked bool
	coordination, _, err := store.MutateParentCoordination(parentSessionID, func(coordination *session.ParentCoordination) error {
		if coordination.ParentSessionID == "" {
			*coordination = newParentCoordination(parentSessionID)
		}
		wasParked = coordination.Parked
		coordination.UnresolvedQueueJobs = removeString(coordination.UnresolvedQueueJobs, jobID)
		coordination.WaitingApprovalQueueJobs = removeString(coordination.WaitingApprovalQueueJobs, jobID)
		coordination.CompletedQueueJobs = removeString(coordination.CompletedQueueJobs, jobID)
		coordination.FailedQueueJobs = removeString(coordination.FailedQueueJobs, jobID)
		coordination.CancelledQueueJobs = removeString(coordination.CancelledQueueJobs, jobID)
		if status == session.QueueStatusFailed {
			coordination.FailedQueueJobs = appendUnique(coordination.FailedQueueJobs, jobID)
		} else if status == session.QueueStatusCancelled {
			coordination.CancelledQueueJobs = appendUnique(coordination.CancelledQueueJobs, jobID)
		} else {
			coordination.CompletedQueueJobs = appendUnique(coordination.CompletedQueueJobs, jobID)
		}
		coordination.Parked = shouldParkParent(*coordination)
		return nil
	})
	if err != nil {
		return err
	}
	if err := emitParentCoordinationTransition(store, coordination, wasParked, "queue_job", jobID); err != nil {
		return restoreParentCoordinationAfterTransitionError(store, parentSessionID, previousCoordination, err)
	}
	return nil
}

// recordParentChildHumanWait persists a child session entering an approval-wait
// or user-question-wait state, immediately releases its active concurrency slot
// on disk so FIFO queued jobs can proceed, and enqueues a watermarked report
// for the parent session's next turn boundary.
func recordParentChildHumanWait(store *session.Store, meta session.SessionMetadata, state session.State, report *session.TaskReport) error {
	parentID := strings.TrimSpace(meta.ParentSessionID)
	if store == nil || parentID == "" || !session.IsHumanWaitState(state) {
		return nil
	}
	yieldedJob, hasYieldedJob, err := store.YieldChildSlotForHumanWait(meta.ID, state)
	if err != nil {
		return err
	}
	watermarkKey := buildChildReportWatermarkKey(meta.QueueJobID, meta.ID, session.QueueStatusBlocked, state.Status, state.Phase, state.Turn)
	var seq int64
	var alreadyDelivered bool
	_, _, err = store.MutateParentCoordination(parentID, func(coordination *session.ParentCoordination) error {
		if coordination.ParentSessionID == "" {
			*coordination = newParentCoordination(parentID)
		}
		if strings.TrimSpace(meta.QueueJobID) != "" {
			if !containsStringValue(coordination.CompletedQueueJobs, meta.QueueJobID) &&
				!containsStringValue(coordination.FailedQueueJobs, meta.QueueJobID) &&
				!containsStringValue(coordination.CancelledQueueJobs, meta.QueueJobID) {
				coordination.UnresolvedQueueJobs = appendUnique(coordination.UnresolvedQueueJobs, meta.QueueJobID)
				coordination.WaitingApprovalQueueJobs = appendUnique(coordination.WaitingApprovalQueueJobs, meta.QueueJobID)
			}
		} else {
			if !containsStringValue(coordination.CompletedChildSessions, meta.ID) &&
				!containsStringValue(coordination.FailedChildSessions, meta.ID) &&
				!containsStringValue(coordination.CancelledChildSessions, meta.ID) {
				coordination.UnresolvedChildSessions = appendUnique(coordination.UnresolvedChildSessions, meta.ID)
				coordination.WaitingApprovalChildSessions = appendUnique(coordination.WaitingApprovalChildSessions, meta.ID)
			}
		}
		coordination.Parked = shouldParkParent(*coordination)
		alreadyDelivered = containsStringValue(coordination.DeliveredReportKeys, watermarkKey)
		if !alreadyDelivered {
			coordination.NextReportSeq++
			seq = coordination.NextReportSeq
		}
		return nil
	})
	if err != nil || alreadyDelivered {
		return err
	}
	var notification session.BackgroundNotification
	if hasYieldedJob {
		notification = session.NewBackgroundNotification(yieldedJob)
	} else if strings.TrimSpace(meta.QueueJobID) != "" {
		if job, loadErr := store.LoadJobCoordinationSnapshot(meta.QueueJobID); loadErr == nil {
			job.Status = session.QueueStatusBlocked
			job.SessionID = meta.ID
			job.SessionStatus = state.Status
			job.StopReason = session.QueueStopReasonHumanWait
			job.TaskReport = session.CloneTaskReport(report)
			notification = session.NewBackgroundNotification(job)
		} else {
			notification = session.NewChildSessionNotification(meta, state, report, nil)
		}
	} else {
		notification = session.NewChildSessionNotification(meta, state, report, nil)
	}
	notification.ReportSeq = seq
	notification.WatermarkKey = watermarkKey
	notification.StatusCategory = session.TaskReportStatusWaitingApproval
	if report != nil {
		notification.TaskReport = session.CloneTaskReport(report)
		if strings.TrimSpace(report.FinalReply) != "" {
			notification.FinalText = report.FinalReply
		}
	}
	return store.EnsureBackgroundNotification(parentID, notification)
}

func buildChildReportWatermarkKey(queueJobID, childSessionID, queueStatus, sessionStatus, phase string, turn int) string {
	if strings.TrimSpace(queueJobID) != "" {
		return fmt.Sprintf("job:%s:%s:%s:%s:%d", strings.TrimSpace(queueJobID), strings.TrimSpace(queueStatus), strings.TrimSpace(sessionStatus), strings.TrimSpace(phase), turn)
	}
	return fmt.Sprintf("child:%s:%s:%s:%d", strings.TrimSpace(childSessionID), strings.TrimSpace(sessionStatus), strings.TrimSpace(phase), turn)
}

func notificationWatermarkKey(n session.BackgroundNotification) string {
	if strings.TrimSpace(n.WatermarkKey) != "" {
		return strings.TrimSpace(n.WatermarkKey)
	}
	if n.Source == session.BackgroundSourceCoordinationDeadlock {
		return "deadlock:" + strings.TrimSpace(n.ID)
	}
	if strings.TrimSpace(n.QueueJobID) != "" {
		return fmt.Sprintf("job:%s:%s:%s:%s", strings.TrimSpace(n.QueueJobID), strings.TrimSpace(n.Status), strings.TrimSpace(n.SessionStatus), strings.TrimSpace(n.StopReason))
	}
	return fmt.Sprintf("child:%s:%s:%s", strings.TrimSpace(n.SessionID), strings.TrimSpace(n.Status), strings.TrimSpace(n.SessionStatus))
}

func notificationTurnBoundaryCategory(n session.BackgroundNotification) string {
	if cat := strings.TrimSpace(n.StatusCategory); cat != "" {
		if cat == session.TaskReportStatusWaitingInput {
			return session.TaskReportStatusWaitingApproval
		}
		return cat
	}
	if n.TaskReport != nil {
		switch n.TaskReport.Status {
		case session.TaskReportStatusWaitingApproval, session.TaskReportStatusWaitingInput:
			return session.TaskReportStatusWaitingApproval
		case session.TaskReportStatusBlocked:
			return session.TaskReportStatusBlocked
		case session.TaskReportStatusFailed, session.TaskReportStatusCancelled:
			return session.TaskReportStatusFailed
		case session.TaskReportStatusCompleted:
			return session.TaskReportStatusCompleted
		}
	}
	switch n.Status {
	case session.QueueStatusBlocked:
		if n.StopReason == session.QueueStopReasonHumanWait {
			return session.TaskReportStatusWaitingApproval
		}
		return session.TaskReportStatusBlocked
	case session.QueueStatusFailed, session.QueueStatusCancelled, "coordination_deadlock":
		return session.TaskReportStatusFailed
	case session.QueueStatusCompleted:
		return session.TaskReportStatusCompleted
	default:
		return session.TaskReportStatusBlocked
	}
}

func turnBoundaryCategoryRank(category string) int {
	switch category {
	case session.TaskReportStatusWaitingApproval, session.TaskReportStatusWaitingInput:
		return 0
	case session.TaskReportStatusBlocked:
		return 1
	case session.TaskReportStatusFailed, session.TaskReportStatusCancelled:
		return 2
	case session.TaskReportStatusCompleted:
		return 3
	default:
		return 4
	}
}

// OrderTurnBoundaryNotifications orders buffered child reports for a parent
// turn boundary: waiting_approval/blocked -> failed -> completed.
func OrderTurnBoundaryNotifications(pending []session.BackgroundNotification) []session.BackgroundNotification {
	out := make([]session.BackgroundNotification, len(pending))
	copy(out, pending)
	sort.SliceStable(out, func(i, j int) bool {
		ri := turnBoundaryCategoryRank(notificationTurnBoundaryCategory(out[i]))
		rj := turnBoundaryCategoryRank(notificationTurnBoundaryCategory(out[j]))
		if ri != rj {
			return ri < rj
		}
		if out[i].ReportSeq != out[j].ReportSeq && out[i].ReportSeq > 0 && out[j].ReportSeq > 0 {
			return out[i].ReportSeq < out[j].ReportSeq
		}
		if out[i].CreatedAt != out[j].CreatedAt {
			return out[i].CreatedAt < out[j].CreatedAt
		}
		return firstNonEmpty(out[i].QueueJobID, out[i].SessionID, out[i].ID) < firstNonEmpty(out[j].QueueJobID, out[j].SessionID, out[j].ID)
	})
	return out
}

// RecoverParentCoordinationAfterCrash inspects persisted local session and queue
// files for parentSessionID after an abrupt restart/termination:
//  1. Yielded human-wait children release any lingering active slot and queue
//     one waiting_approval status report if above the delivery watermark.
//  2. Unreported completed/failed/cancelled children recover their <task-report>
//     and queue single-delivery notifications without duplicate execution.
//  3. Interrupted rounds left in StatusRunning with a dead owner are marked
//     failed once with a structured blocker receipt without silent re-execution.
func RecoverParentCoordinationAfterCrash(store *session.Store, parentSessionID string) error {
	return reconcileParentChildCrashAndWatermarksWithOptions(store, parentSessionID, true, false)
}

func reconcileParentChildCrashAndWatermarks(store *session.Store, parentSessionID string, failDeadRunningRounds bool) error {
	return reconcileParentChildCrashAndWatermarksWithOptions(store, parentSessionID, failDeadRunningRounds, true)
}

func reconcileParentChildCrashAndWatermarksWithOptions(store *session.Store, parentSessionID string, failDeadRunningRounds bool, requireCoordinationFile bool) error {
	parentSessionID = strings.TrimSpace(parentSessionID)
	if store == nil || parentSessionID == "" {
		return nil
	}
	coordination, coordErr := store.LoadParentCoordination(parentSessionID)
	if coordErr != nil {
		if errors.Is(coordErr, fs.ErrNotExist) {
			if requireCoordinationFile || !failDeadRunningRounds {
				// Fast path: single-session turns with no parent-coordination.json
				// have never delegated child sessions or queue jobs.
				return nil
			}
		} else {
			return coordErr
		}
	} else {
		_ = reconcileCommittedBackgroundDrainForStore(store, parentSessionID)
		if refreshed, refreshErr := store.LoadParentCoordination(parentSessionID); refreshErr == nil {
			coordination = refreshed
		}
		if !failDeadRunningRounds && len(coordination.UnresolvedChildSessions) == 0 && len(coordination.UnresolvedQueueJobs) == 0 {
			return nil
		}
	}
	if _, err := store.LoadMetadata(parentSessionID); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return err
	}
	children, err := store.ListChildren(parentSessionID, -1)
	if err != nil {
		return err
	}
	if len(children) == 0 {
		return nil
	}
	existingNotifications, err := store.LoadBackgroundNotifications(parentSessionID)
	if err != nil {
		return err
	}
	hasNotifForKey := map[string]bool{}
	for _, item := range existingNotifications {
		hasNotifForKey[notificationWatermarkKey(item)] = true
		if strings.TrimSpace(item.QueueJobID) != "" {
			hasNotifForKey["job_any:"+item.QueueJobID+":"+item.Status] = true
		}
		if strings.TrimSpace(item.SessionID) != "" {
			hasNotifForKey["child_any:"+item.SessionID+":"+item.SessionStatus] = true
		}
	}
	deliveredKeys := map[string]bool{}
	for _, k := range coordination.DeliveredReportKeys {
		deliveredKeys[k] = true
	}

	for _, summary := range children {
		childMeta, err := store.LoadMetadata(summary.ID)
		if err != nil {
			continue
		}
		childState, err := store.LoadState(summary.ID)
		if err != nil {
			continue
		}
		if childState.Status == session.StatusRunning && failDeadRunningRounds && !childHasLiveExecutionOwner(store, childMeta, childState) {
			childState.Status = session.StatusFailed
			childState.Phase = "interrupt"
			childState.IncompleteReason = "interrupted_round"
			childState.PauseReason = ""
			childState.LastError = "child execution round interrupted by process termination; reported once as failed without silent re-execution"
			if err := store.SaveState(childMeta.ID, childState); err != nil {
				return err
			}
			_ = store.AppendEvent(childMeta.ID, events.New(childMeta.ID, "session.failed", "interrupt", map[string]any{
				"reason": "interrupted_round",
				"error":  childState.LastError,
			}))
			_ = store.ReleaseDirectChildSlot(childMeta.ID)
			if strings.TrimSpace(childMeta.QueueJobID) != "" {
				if job, loadErr := store.LoadJobCoordinationSnapshot(childMeta.QueueJobID); loadErr == nil {
					job.Status = session.QueueStatusFailed
					job.SessionID = childMeta.ID
					job.SessionStatus = session.StatusFailed
					job.LastError = childState.LastError
					clearQueueLeaseFields(&job)
					_ = store.SaveJob(job)
				}
			}
		}

		if session.IsHumanWaitState(childState) {
			_ = settleParentChildSubBudgetSpend(store, parentSessionID, childMeta.QueueJobID, childMeta.ID, childMeta.EffectiveBudget, false)
			report, _ := store.LoadTaskReportOptional(childMeta.ID)
			if report == nil {
				report, _ = buildAndPersistChildTaskReport(store, childMeta, childState, "", extractLatestChildFinalReply(store, childMeta.ID, childState), nil, nil)
			}
			if err := recordParentChildHumanWait(store, childMeta, childState, report); err != nil {
				return err
			}
			continue
		}

		if childState.Status == session.StatusPaused {
			_ = settleParentChildSubBudgetSpend(store, parentSessionID, childMeta.QueueJobID, childMeta.ID, childMeta.EffectiveBudget, false)
		}

		if isTerminalSessionStatus(childState.Status) {
			_ = settleParentChildSubBudgetSpend(store, parentSessionID, childMeta.QueueJobID, childMeta.ID, childMeta.EffectiveBudget, true)
			report, _ := store.LoadTaskReportOptional(childMeta.ID)
			if report == nil {
				report, _ = buildAndPersistChildTaskReport(store, childMeta, childState, "", extractLatestChildFinalReply(store, childMeta.ID, childState), nil, nil)
			}
			if strings.TrimSpace(childMeta.QueueJobID) != "" {
				job, loadErr := store.LoadJob(childMeta.QueueJobID)
				if loadErr == nil {
					_ = resolveParentQueueJob(store, parentSessionID, job.ID, job.Status)
					wkey := buildChildReportWatermarkKey(job.ID, childMeta.ID, job.Status, childState.Status, childState.Phase, childState.Turn)
					if !deliveredKeys[wkey] && !hasNotifForKey[wkey] && !hasNotifForKey["job_any:"+job.ID+":"+job.Status] {
						n := session.NewBackgroundNotification(job)
						n.WatermarkKey = wkey
						if report != nil {
							n.TaskReport = session.CloneTaskReport(report)
							if strings.TrimSpace(report.FinalReply) != "" {
								n.FinalText = report.FinalReply
							}
						}
						_ = store.EnsureBackgroundNotification(parentSessionID, n)
					}
				}
			} else {
				_ = resolveParentChildSession(store, parentSessionID, childMeta.ID, childState.Status)
				// Direct synchronous spawns that already returned a tool result inside
				// an active parent turn only need background notification recovery if
				// they were tracked in ParentCoordination and unreported on disk.
				wkey := buildChildReportWatermarkKey("", childMeta.ID, "", childState.Status, childState.Phase, childState.Turn)
				wasTrackedUnresolved := containsStringValue(coordination.UnresolvedChildSessions, childMeta.ID)
				if wasTrackedUnresolved && !deliveredKeys[wkey] && !hasNotifForKey[wkey] && !hasNotifForKey["child_any:"+childMeta.ID+":"+childState.Status] {
					n := session.NewChildSessionNotification(childMeta, childState, report, nil)
					n.WatermarkKey = wkey
					_ = store.EnsureBackgroundNotification(parentSessionID, n)
				}
			}
		}
	}
	return nil
}

func childHasLiveExecutionOwner(store *session.Store, childMeta session.SessionMetadata, childState session.State) bool {
	if hasActiveChildHandle(store, childMeta.ID) {
		return true
	}
	if alive, err := ApprovalPreparationOwnerAlive(store, childMeta.ID); err != nil || alive {
		return true
	}
	if strings.TrimSpace(childMeta.QueueJobID) != "" {
		if job, err := store.LoadJobCoordinationSnapshot(childMeta.QueueJobID); err == nil {
			if job.Status == session.QueueStatusRunning && session.QueueJobCanProgress(job) {
				return true
			}
		}
		return false
	}
	if store.HasLiveDirectChildReservation(childMeta.ID) {
		return true
	}
	return childHasLiveRecordedOwnerEvent(store, childMeta.ID, childState)
}

func childHasLiveRecordedOwnerEvent(store *session.Store, childSessionID string, state session.State) bool {
	eventsList, err := store.LoadEvents(childSessionID)
	if err != nil || len(eventsList) == 0 {
		return false
	}
	stateUpdatedAt, hasStateTime := parseOwnerTimestamp(state.UpdatedAt)
	for i := len(eventsList) - 1; i >= 0; i-- {
		evt := eventsList[i]
		switch evt.Type {
		case "webconsole.handle.released", RunOwnerReleasedEventType:
			if hasStateTime {
				if releasedAt, ok := ownerReleaseTimestamp(evt); ok && releasedAt.Before(stateUpdatedAt) {
					return false
				}
			}
			return false
		case "webconsole.handle.acquired", RunOwnerAcquiredEventType:
			pid := intFromEventData(evt.Data, "pid")
			if pid <= 0 {
				if rawID, _ := evt.Data["process_start_id"].(string); rawID != "" {
					pidText, _, _ := strings.Cut(strings.TrimSpace(rawID), ":")
					if parsed, convErr := strconv.Atoi(strings.TrimSpace(pidText)); convErr == nil {
						pid = parsed
					}
				}
			}
			return pid > 0 && session.ProcessOwnerAlive(pid, "")
		}
	}
	return false
}

func collectRunningChildSummaries(store *session.Store, parentSessionID string, coordSnapshot session.ParentCoordinationSnapshot) []RunningChildSummary {
	if store == nil || strings.TrimSpace(parentSessionID) == "" || !coordSnapshot.HasCoordination {
		return nil
	}
	coord := coordSnapshot.Coordination
	if len(coord.UnresolvedQueueJobs) == 0 && len(coord.UnresolvedChildSessions) == 0 {
		return nil
	}
	var running []RunningChildSummary
	seenSessions := map[string]bool{}
	for _, jobID := range coord.UnresolvedQueueJobs {
		job, err := store.LoadJobCoordinationSnapshot(jobID)
		if err != nil || job.Status != session.QueueStatusRunning {
			continue
		}
		if strings.TrimSpace(job.SessionID) != "" {
			if state, stateErr := store.LoadState(job.SessionID); stateErr == nil && session.IsHumanWaitState(state) {
				continue
			}
			seenSessions[job.SessionID] = true
		}
		running = append(running, RunningChildSummary{
			TaskID:     job.ID,
			SessionID:  job.SessionID,
			QueueJobID: job.ID,
			AgentName:  job.AgentName,
			AgentRole:  job.AgentRole,
			Status:     session.TaskReportStatusRunning,
			Model:      job.Model,
		})
	}
	for _, childID := range coord.UnresolvedChildSessions {
		if seenSessions[childID] {
			continue
		}
		state, stateErr := store.LoadState(childID)
		if stateErr != nil || state.Status != session.StatusRunning {
			continue
		}
		meta, metaErr := store.LoadMetadata(childID)
		if metaErr != nil {
			continue
		}
		running = append(running, RunningChildSummary{
			TaskID:     firstNonEmpty(meta.QueueJobID, meta.ID),
			SessionID:  meta.ID,
			QueueJobID: meta.QueueJobID,
			AgentName:  meta.AgentName,
			AgentRole:  meta.AgentRole,
			Status:     session.TaskReportStatusRunning,
			Phase:      state.Phase,
			Model:      meta.Model,
		})
	}
	return running
}

func newParentCoordination(parentSessionID string) session.ParentCoordination {
	return session.ParentCoordination{
		SchemaVersion:   1,
		ParentSessionID: parentSessionID,
		WaitMode:        parentWaitAll,
		UpdatedAt:       time.Now().UTC().Format(time.RFC3339Nano),
	}
}

func mergeWaitMode(existing, next string) string {
	existing = normalizeParentWaitMode(existing)
	next = normalizeParentWaitMode(next)
	if existing == parentWaitAny || next == parentWaitAny {
		return parentWaitAny
	}
	return parentWaitAll
}

func shouldParkParent(coordination session.ParentCoordination) bool {
	if len(coordination.UnresolvedChildSessions) == 0 && len(coordination.UnresolvedQueueJobs) == 0 {
		return false
	}
	if normalizeParentWaitMode(coordination.WaitMode) == parentWaitAny &&
		(len(coordination.CompletedChildSessions) > 0 || len(coordination.CompletedQueueJobs) > 0) {
		return false
	}
	return true
}

func emitParentCoordinationTransition(store *session.Store, coordination session.ParentCoordination, wasParked bool, itemKind, itemID string) error {
	eventType := ""
	switch {
	case !wasParked && coordination.Parked:
		eventType = "parent.coordination.parked"
	case wasParked && !coordination.Parked:
		eventType = "parent.coordination.resumed"
	default:
		return nil
	}
	if err := store.AppendEvent(coordination.ParentSessionID, events.New(coordination.ParentSessionID, eventType, "parent_coordination", map[string]any{
		"wait_mode":                 coordination.WaitMode,
		"item_kind":                 itemKind,
		"item_id":                   itemID,
		"unresolved_child_sessions": append([]string(nil), coordination.UnresolvedChildSessions...),
		"unresolved_queue_jobs":     append([]string(nil), coordination.UnresolvedQueueJobs...),
	})); err != nil {
		return fmt.Errorf("append %s event: %w", eventType, err)
	}
	return nil
}

func restoreParentCoordinationAfterTransitionError(store *session.Store, parentSessionID string, snapshot session.ParentCoordinationSnapshot, err error) error {
	if restoreErr := store.RestoreParentCoordination(parentSessionID, snapshot); restoreErr != nil {
		return fmt.Errorf("%v; restore parent coordination after transition event failure: %w", err, restoreErr)
	}
	return err
}

func appendUnique(items []string, item string) []string {
	item = strings.TrimSpace(item)
	if item == "" {
		return items
	}
	for _, existing := range items {
		if existing == item {
			return items
		}
	}
	return append(items, item)
}

func removeString(items []string, item string) []string {
	var out []string
	for _, existing := range items {
		if existing != item {
			out = append(out, existing)
		}
	}
	return out
}

//lint:ignore U1000 coordinationDeadlockReason is exercised by in-package liveness tests.
func coordinationDeadlockReason(store *session.Store, parentSessionID string) (string, bool, error) {
	info, err := coordinationDeadlockState(store, parentSessionID)
	if err != nil {
		return "", false, err
	}
	return info.Reason, info.Deadlocked, nil
}

func coordinationDeadlockState(store *session.Store, parentSessionID string) (coordinationDeadlockInfo, error) {
	coordination, err := store.LoadParentCoordination(parentSessionID)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return coordinationDeadlockInfo{}, nil
		}
		return coordinationDeadlockInfo{}, err
	}
	if coordination.ParentSessionID == "" || !coordination.Parked {
		return coordinationDeadlockInfo{}, nil
	}
	if len(coordination.UnresolvedChildSessions) == 0 && len(coordination.UnresolvedQueueJobs) == 0 {
		return coordinationDeadlockInfo{}, nil
	}
	stalledJobs := make([]string, 0, len(coordination.UnresolvedQueueJobs))
	for _, jobID := range coordination.UnresolvedQueueJobs {
		job, err := store.LoadJobCoordinationSnapshot(jobID)
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				stalledJobs = append(stalledJobs, jobID)
				continue
			}
			return coordinationDeadlockInfo{}, nil
		}
		if session.QueueJobCanProgress(job) {
			return coordinationDeadlockInfo{}, nil
		}
		stalledJobs = append(stalledJobs, jobID)
	}
	stalledChildren := make([]string, 0, len(coordination.UnresolvedChildSessions))
	for _, childID := range coordination.UnresolvedChildSessions {
		state, err := store.LoadState(childID)
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				stalledChildren = append(stalledChildren, childID)
				continue
			}
			return coordinationDeadlockInfo{}, nil
		}
		if state.Status == session.StatusRunning {
			return coordinationDeadlockInfo{}, nil
		}
		stalledChildren = append(stalledChildren, childID)
	}
	stalledJobs = normalizedReminderItems(stalledJobs)
	stalledChildren = normalizedReminderItems(stalledChildren)
	reason := fmt.Sprintf("parent coordination deadlock: no unresolved child work can progress (stalled jobs: %s; stalled child sessions: %s)",
		joinCoordinationItems(stalledJobs), joinCoordinationItems(stalledChildren))
	return coordinationDeadlockInfo{
		Reason:          reason,
		Signature:       harnessReminderSemanticSignature("background_wait_needs_intervention", stalledChildren, stalledJobs),
		Deadlocked:      true,
		StalledJobs:     stalledJobs,
		StalledChildren: stalledChildren,
	}, nil
}

func parentCoordinationUnresolvedCanProgress(store *session.Store, coordination session.ParentCoordination) (bool, error) {
	for _, jobID := range coordination.UnresolvedQueueJobs {
		job, err := store.LoadJobCoordinationSnapshot(jobID)
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				continue
			}
			return true, nil
		}
		if session.QueueJobCanProgress(job) {
			return true, nil
		}
	}
	for _, childID := range coordination.UnresolvedChildSessions {
		state, err := store.LoadState(childID)
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				continue
			}
			return true, nil
		}
		if state.Status == session.StatusRunning {
			return true, nil
		}
	}
	return false, nil
}

func joinCoordinationItems(items []string) string {
	if len(items) == 0 {
		return "none"
	}
	return strings.Join(items, ", ")
}
