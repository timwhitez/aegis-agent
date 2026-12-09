package runtime

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"aegis-agent/internal/config"
	"aegis-agent/internal/session"
	"aegis-agent/internal/tools"
)

// Finding 1 + 3b + 4b/4c: Resuming a slot-yielded child (both direct and queue-backed)
// via Runner.Continue / RunPreparedApproval enforces max_active_children, starts active
// queue lease heartbeats so passive LoadJob readers never stale-kill it, clears
// WaitingApproval*, and settles task-report.json, sub-budget spend, and ParentCoordination.
func TestResumedHumanWaitChildReacquiresSlotHeartbeatAndSettlesParentCoordination(t *testing.T) {
	const submitPlanResp = `{"id":"resp_plan","status":"completed","output":[{"type":"function_call","call_id":"call_plan","name":"submit_plan","arguments":"{\"title\":\"Fix Plan\",\"summary\":\"Safe fix\",\"plan_markdown\":\"# Plan\\n\\n## Summary\\nFix defect.\\n\\n## Implementation Steps\\n1. Patch\\n\\n## Interfaces and Data Model\\nNone\\n\\n## Verification\\n- go test\\n\\n## Risks\\nLow\\n\\n## Assumptions\\nNone\",\"verification\":[\"go test\"]}"}],"usage":{"input_tokens":60,"output_tokens":20}}`

	for _, queueBacked := range []bool{false, true} {
		name := "direct_child"
		if queueBacked {
			name = "queue_child"
		}
		t.Run(name, func(t *testing.T) {
			var activeResumeObserved atomic.Bool
			var runnerRef atomic.Pointer[Runner]
			var queueJobIDRef atomic.Value

			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				bodyBytes, _ := io.ReadAll(r.Body)
				_ = r.Body.Close()
				body := string(bodyBytes)
				w.Header().Set("Content-Type", "application/json")
				if strings.Contains(body, "Implement the approved Plan Mode plan") {
					if rPtr := runnerRef.Load(); rPtr != nil {
						if jid, _ := queueJobIDRef.Load().(string); jid != "" {
							// Passive reader during execution: must see running + progressable lease, never stale-killed!
							if jobSnap, err := rPtr.store.LoadJob(jid); err == nil && jobSnap.Status == session.QueueStatusRunning && session.QueueJobCanProgress(jobSnap) {
								activeResumeObserved.Store(true)
							}
						} else {
							activeResumeObserved.Store(true)
						}
					}
					_, _ = w.Write([]byte(`{"id":"resp_exec","status":"completed","output":[{"type":"function_call","call_id":"call_fin","name":"finish","arguments":"{\"message\":\"approved child completed\"}"}],"usage":{"input_tokens":50,"output_tokens":30}}`))
					return
				}
				_, _ = w.Write([]byte(submitPlanResp))
			}))
			t.Cleanup(server.Close)

			cfg := testRuntimeConfig(t)
			cfg.Runtime.MultiAgent.MaxActiveChildren = 1
			cfg.Runtime.Queue.AutoWorker = false
			p := cfg.Providers["openai-compatible"]
			p.BaseURL = server.URL
			cfg.Providers["openai-compatible"] = p

			runner := NewRunner(cfg)
			runnerRef.Store(runner)
			parentWS := t.TempDir()
			parentID := createParentSession(t, runner.store, parentWS)
			now := time.Now().UTC()
			parentMeta, err := runner.store.LoadMetadata(parentID)
			if err != nil {
				t.Fatalf("load parent meta: %v", err)
			}
			parentMeta.EffectiveBudget = session.NewEffectiveBudget(session.BudgetSourceDelegateSubBudget, 0, 0, 0, 0, now)
			parentMeta.EffectiveBudget.MaxTokens = 2000
			session.RefreshEffectiveBudget(parentMeta.EffectiveBudget, 0)
			if err := runner.store.SaveMetadata(parentID, parentMeta); err != nil {
				t.Fatalf("save parent meta: %v", err)
			}

			var childAID, jobAID string
			if !queueBacked {
				spanRes, err := runner.SpawnAgent(context.Background(), tools.AgentSpawnRequest{
					ParentSessionID: parentID,
					Prompt:          "Draft plan for direct child",
					AgentName:       "planner-direct",
					AgentRole:       "planner",
					IsolationMode:   "off",
					PlanMode:        &session.PlanModeDraft{Enabled: true, Objective: "Direct plan"},
					SubBudget:       &session.ChildSubBudget{MaxTokens: 500},
				})
				if err != nil || spanRes.Status != session.StatusAwaitingInput {
					t.Fatalf("expected direct child awaiting_input, got res=%#v err=%v", spanRes, err)
				}
				childAID = spanRes.SessionID
			} else {
				jobA, err := runner.QueueSubmit(context.Background(), QueueSubmitRequest{
					ParentSessionID: parentID,
					Prompt:          "Draft plan for queue child",
					AgentName:       "planner-queue",
					AgentRole:       "planner",
					IsolationMode:   "off",
					SubBudget:       &session.ChildSubBudget{MaxTokens: 500},
				})
				if err != nil {
					t.Fatalf("queue submit: %v", err)
				}
				jobAID = jobA.ID
				queueJobIDRef.Store(jobAID)
				claimed, ok, err := runner.store.ClaimNextQueuedJobWithLimit(1)
				if err != nil || !ok {
					t.Fatalf("claim job A: ok=%t err=%v", ok, err)
				}
				childAID = session.NewSessionID()
				claimed.SessionID = childAID
				claimed.SessionStatus = session.StatusRunning
				if err := runner.store.SaveJob(claimed); err != nil {
					t.Fatalf("save claimed job A: %v", err)
				}
				childRunner := NewRunner(cfg)
				runRes, err := childRunner.Start(context.Background(), StartRequest{
					SessionID:            childAID,
					Prompt:               claimed.Prompt,
					Provider:             claimed.Provider,
					Model:                claimed.Model,
					Workdir:              claimed.RequestedWorkdir,
					Mode:                 session.ModeExec,
					PlanMode:             &session.PlanModeDraft{Enabled: true, Objective: "Queue plan"},
					PlanInputUnavailable: true,
					ParentSessionID:      parentID,
					AgentName:            claimed.AgentName,
					AgentRole:            claimed.AgentRole,
					QueueJobID:           jobAID,
					EffectiveBudget:      session.CloneEffectiveBudget(claimed.EffectiveBudget),
				})
				if err != nil || runRes.Status != session.StatusAwaitingInput {
					t.Fatalf("expected queue child awaiting_input, got res=%#v err=%v", runRes, err)
				}
			}

			// Verify WaitingApproval* AND unspent sub-budget allocation remain recorded while parked!
			coordParked, err := runner.store.LoadParentCoordination(parentID)
			if err != nil {
				t.Fatalf("load parked parent coordination: %v", err)
			}
			if !queueBacked && !containsStringValue(coordParked.WaitingApprovalChildSessions, childAID) {
				t.Fatalf("expected WaitingApprovalChildSessions to preserve %s, got %#v", childAID, coordParked)
			}
			if queueBacked && !containsStringValue(coordParked.WaitingApprovalQueueJobs, jobAID) {
				t.Fatalf("expected WaitingApprovalQueueJobs to contain %s, got %#v", jobAID, coordParked)
			}
			if coordParked.AllocatedChildTokens <= 0 {
				t.Fatalf("expected unspent sub-budget allocation to stay reserved while awaiting human approval, got %#v", coordParked)
			}

			// Sibling Child B occupies the single active child slot (max_active_children=1).
			acquiredSibling, err := runner.store.AcquireDirectChildSlot(parentID, parentID, "20261209-181000-sibling", 1)
			if err != nil || !acquiredSibling {
				t.Fatalf("expected sibling to acquire yielded slot: acquired=%t err=%v", acquiredSibling, err)
			}

			snapshot, err := runner.store.LoadApprovalSnapshot(childAID)
			if err != nil {
				t.Fatalf("load approval snapshot: %v", err)
			}
			target := snapshot.Target()

			// Attempting to resume Child A via ApprovePlan while sibling holds cap=1 MUST reject cleanly!
			_, busyErr := runner.Continue(context.Background(), ContinueRequest{
				SessionID:         childAID,
				ApprovePlan:       true,
				ApprovalTarget:    &target,
				ApprovalRequestID: "req_busy_1",
				Source:            session.PlanModeSourceCLI,
			})
			if !errors.Is(busyErr, ErrChildSlotCapacity) {
				t.Fatalf("expected ErrChildSlotCapacity when cap=1 is occupied, got %v", busyErr)
			}
			stillParkedState, err := runner.store.LoadState(childAID)
			if err != nil || stillParkedState.Status != session.StatusAwaitingInput || stillParkedState.Phase != "plan_approval" {
				t.Fatalf("capacity rejection must not mutate parked child state, got %#v err=%v", stillParkedState, err)
			}

			// Release sibling slot; now ApprovePlan continuation must succeed and settle everything!
			if err := runner.store.ReleaseDirectChildSlot("20261209-181000-sibling"); err != nil {
				t.Fatalf("release sibling slot: %v", err)
			}
			approvedRes, err := runner.Continue(context.Background(), ContinueRequest{
				SessionID:         childAID,
				ApprovePlan:       true,
				ApprovalTarget:    &target,
				ApprovalRequestID: "req_admit_2",
				Source:            session.PlanModeSourceCLI,
			})
			if err != nil || approvedRes.Status != session.StatusCompleted {
				t.Fatalf("expected approved child completion, got res=%#v err=%v", approvedRes, err)
			}
			if !activeResumeObserved.Load() {
				t.Fatalf("expected active resumed lease/heartbeat observed during execution")
			}

			coordSettled, err := runner.store.LoadParentCoordination(parentID)
			if err != nil {
				t.Fatalf("load settled parent coordination: %v", err)
			}
			if coordSettled.Parked || len(coordSettled.WaitingApprovalChildSessions) != 0 || len(coordSettled.WaitingApprovalQueueJobs) != 0 {
				t.Fatalf("expected parent coordination unparked and waiting_approval cleared, got %#v", coordSettled)
			}
			if coordSettled.AllocatedChildTokens != 0 || coordSettled.ConsumedChildTokens <= 0 {
				t.Fatalf("expected sub-budget allocation released and spend recorded on terminal resume exit, got %#v", coordSettled)
			}
			if queueBacked {
				settledJob, err := runner.store.LoadJob(jobAID)
				if err != nil || settledJob.Status != session.QueueStatusCompleted || settledJob.TaskReport == nil || settledJob.TaskReport.Status != session.TaskReportStatusCompleted {
					t.Fatalf("expected settled completed queue job with task report, got job=%#v err=%v", settledJob, err)
				}
				if !containsStringValue(coordSettled.CompletedQueueJobs, jobAID) {
					t.Fatalf("expected CompletedQueueJobs to contain %s, got %#v", jobAID, coordSettled)
				}
			} else {
				report, err := runner.store.LoadTaskReport(childAID)
				if err != nil || report.Status != session.TaskReportStatusCompleted {
					t.Fatalf("expected completed task-report.json for resumed direct child, got report=%#v err=%v", report, err)
				}
				if !containsStringValue(coordSettled.CompletedChildSessions, childAID) {
					t.Fatalf("expected CompletedChildSessions to contain %s, got %#v", childAID, coordSettled)
				}
			}
		})
	}
}

// Finding 2: Delegated Plan Mode children calling request_user_input without an
// interactive PlanInputHandler immediately park in awaiting_input (plan_input),
// yield their concurrency slot, and resume cleanly with PlanInputAnswers.
func TestDelegatedPlanModeChildRequestUserInputParksWithoutBlockingInMemory(t *testing.T) {
	var turnCount atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		_ = r.Body.Close()
		w.Header().Set("Content-Type", "application/json")
		switch turnCount.Add(1) {
		case 1:
			_, _ = w.Write([]byte(`{"id":"resp_q1","status":"completed","output":[{"type":"function_call","call_id":"call_ask_1","name":"request_user_input","arguments":"{\"questions\":[{\"id\":\"target_env\",\"header\":\"Env\",\"question\":\"Which environment?\",\"options\":[{\"label\":\"Staging\",\"description\":\"Safe staging\"},{\"label\":\"Prod\",\"description\":\"Production\"}]}]}"}],"usage":{"input_tokens":25,"output_tokens":15}}`))
		case 2:
			_, _ = w.Write([]byte(`{"id":"resp_sub_q","status":"completed","output":[{"type":"function_call","call_id":"call_sub_q","name":"submit_plan","arguments":"{\"title\":\"Staging Plan\",\"summary\":\"Deploy to staging\",\"plan_markdown\":\"# Plan\\n\\n## Summary\\nDeploy to staging.\\n\\n## Implementation Steps\\n1. Deploy\\n\\n## Interfaces and Data Model\\nNone\\n\\n## Verification\\n- smoke test\\n\\n## Risks\\nLow\\n\\n## Assumptions\\nStaging\",\"verification\":[\"smoke test\"]}"}],"usage":{"input_tokens":30,"output_tokens":20}}`))
		default:
			_, _ = w.Write([]byte(`{"id":"resp_done","status":"completed","output":[{"type":"function_call","call_id":"call_fin_q","name":"finish","arguments":"{\"message\":\"answered staging and completed\"}"}],"usage":{"input_tokens":30,"output_tokens":10}}`))
		}
	}))
	t.Cleanup(server.Close)

	cfg := testRuntimeConfig(t)
	cfg.Runtime.MultiAgent.MaxActiveChildren = 1
	p := cfg.Providers["openai-compatible"]
	p.BaseURL = server.URL
	cfg.Providers["openai-compatible"] = p

	runner := NewRunner(cfg)
	parentWS := t.TempDir()
	parentID := createParentSession(t, runner.store, parentWS)

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	res, err := runner.SpawnAgent(ctx, tools.AgentSpawnRequest{
		ParentSessionID: parentID,
		Prompt:          "Clarify target env then finish",
		AgentName:       "clarifier",
		AgentRole:       "planner",
		IsolationMode:   "off",
		PlanMode:        &session.PlanModeDraft{Enabled: true, Objective: "Clarify env"},
	})
	if err != nil || res.Status != session.StatusAwaitingInput {
		t.Fatalf("expected delegated child to park in awaiting_input without blocking, got res=%#v err=%v", res, err)
	}
	planState, err := runner.store.LoadPlanMode(res.SessionID)
	if err != nil || planState.PendingRequest == nil {
		t.Fatalf("expected pending plan input request, got plan=%#v err=%v", planState, err)
	}
	// Slot must be yielded on disk so a sibling can acquire under cap=1!
	sibOK, err := runner.store.AcquireDirectChildSlot(parentID, parentID, "20261209-181500-sib", 1)
	if err != nil || !sibOK {
		t.Fatalf("expected slot yielded on request_user_input: ok=%t err=%v", sibOK, err)
	}
	_ = runner.store.ReleaseDirectChildSlot("20261209-181500-sib")

	// Supply the answer via Runner.Continue -> planner submits plan and parks in plan_approval.
	contRes, err := runner.Continue(ctx, ContinueRequest{
		SessionID:          res.SessionID,
		PlanInputRequestID: planState.PendingRequest.RequestID,
		PlanInputAnswers: []session.PlanModeInputAnswer{{
			QuestionID: "target_env",
			Label:      "Staging",
			Value:      "Staging",
		}},
		Source: session.PlanModeSourceCLI,
	})
	if err != nil || contRes.Status != session.StatusAwaitingInput {
		t.Fatalf("expected planner child to submit plan and park awaiting approval, got res=%#v err=%v", contRes, err)
	}
	snap, err := runner.store.LoadApprovalSnapshot(res.SessionID)
	if err != nil {
		t.Fatalf("load approval snapshot: %v", err)
	}
	target := snap.Target()
	finalRes, err := runner.Continue(ctx, ContinueRequest{
		SessionID:         res.SessionID,
		ApprovePlan:       true,
		ApprovalTarget:    &target,
		ApprovalRequestID: "req_clarifier_approve_1",
		Source:            session.PlanModeSourceCLI,
	})
	if err != nil || finalRes.Status != session.StatusCompleted {
		t.Fatalf("expected approved planner child completion, got res=%#v err=%v", finalRes, err)
	}
}

// Finding 3a + 3b + 3c: Production drainBackground recovers dead-owner StatusRunning
// children as interrupted_round without touching live siblings, SpawnAgent registers
// ParentCoordination before Start, and drainBackground is crash-idempotent after AppendMessage.
func TestProductionDrainBackgroundCrashRecoveryPreStartRegistrationAndIdempotency(t *testing.T) {
	var sawPreStartUnresolved atomic.Bool
	var runnerRef atomic.Pointer[Runner]
	var parentIDRef atomic.Value

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		_ = r.Body.Close()
		if rPtr := runnerRef.Load(); rPtr != nil {
			if pid, _ := parentIDRef.Load().(string); pid != "" {
				if coord, err := rPtr.store.LoadParentCoordination(pid); err == nil && len(coord.UnresolvedChildSessions) == 1 {
					sawPreStartUnresolved.Store(true)
				}
			}
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"resp_pre","status":"completed","output":[{"type":"function_call","call_id":"call_fin_pre","name":"finish","arguments":"{\"message\":\"pre-start verified\"}"}],"usage":{"input_tokens":15,"output_tokens":5}}`))
	}))
	t.Cleanup(server.Close)

	cfg := testRuntimeConfig(t)
	cfg.Runtime.Queue.AutoWorker = false
	p := cfg.Providers["openai-compatible"]
	p.BaseURL = server.URL
	cfg.Providers["openai-compatible"] = p

	runner := NewRunner(cfg)
	runnerRef.Store(runner)
	parentWS := t.TempDir()
	parentID := createParentSession(t, runner.store, parentWS)
	parentIDRef.Store(parentID)

	// 1. Verify 3b: addParentChildSession runs BEFORE childRunner.Start!
	spanRes, err := runner.SpawnAgent(context.Background(), tools.AgentSpawnRequest{
		ParentSessionID: parentID,
		Prompt:          "check pre-start parent coordination",
		AgentName:       "probe",
		AgentRole:       "explorer",
		IsolationMode:   "off",
	})
	if err != nil || spanRes.Status != session.StatusCompleted || !sawPreStartUnresolved.Load() {
		t.Fatalf("expected pre-Start UnresolvedChildSessions registration, saw=%t res=%#v err=%v", sawPreStartUnresolved.Load(), spanRes, err)
	}

	// 2. Verify 3a: Seed a dead-owner StatusRunning child AND a live-owner StatusRunning sibling.
	now := time.Now().UTC()
	deadJob, err := runner.QueueSubmit(context.Background(), QueueSubmitRequest{
		ParentSessionID: parentID,
		Prompt:          "dead round",
		AgentName:       "dead-worker",
		AgentRole:       "generator",
		IsolationMode:   "off",
		SubBudget:       &session.ChildSubBudget{MaxTokens: 300},
	})
	if err != nil {
		t.Fatalf("submit deadJob: %v", err)
	}
	_, err = runner.QueueSubmit(context.Background(), QueueSubmitRequest{
		ParentSessionID: parentID,
		Prompt:          "live round",
		AgentName:       "live-worker",
		AgentRole:       "generator",
		IsolationMode:   "off",
		SubBudget:       &session.ChildSubBudget{MaxTokens: 250},
	})
	if err != nil {
		t.Fatalf("submit liveJob: %v", err)
	}

	claimedLive, ok, err := runner.store.ClaimNextQueuedJobWithLimit(4)
	if err != nil || !ok {
		t.Fatalf("claim first job: ok=%t err=%v", ok, err)
	}
	claimedSecond, ok, err := runner.store.ClaimNextQueuedJobWithLimit(4)
	if err != nil || !ok {
		t.Fatalf("claim second job: ok=%t err=%v", ok, err)
	}
	if claimedLive.ID == deadJob.ID {
		claimedLive, claimedSecond = claimedSecond, claimedLive
	}

	deadChildID := "20261209-182001-deadch"
	liveChildID := "20261209-182002-livech"
	for _, item := range []struct {
		id  string
		job *session.QueueJob
		pid int
		sid string
	}{
		{deadChildID, &claimedSecond, 999999, "999999:crashed"},
		{liveChildID, &claimedLive, claimedLive.WorkerPID, claimedLive.ProcessStartID},
	} {
		cMeta := session.SessionMetadata{
			SchemaVersion:    1,
			ID:               item.id,
			CreatedAt:        now.Format(time.RFC3339Nano),
			Workdir:          parentWS,
			Mode:             session.ModeExec,
			Provider:         "openai-compatible",
			Model:            p.Model,
			ParentSessionID:  parentID,
			RootSessionID:    parentID,
			QueueJobID:       item.job.ID,
			Depth:            1,
			CompletionPolicy: session.CompletionPolicyAutonomous,
			EffectiveBudget:  session.CloneEffectiveBudget(item.job.EffectiveBudget),
		}
		if err := runner.store.Create(cMeta, session.State{Status: session.StatusRunning, Phase: "provider_call", Turn: 1, UpdatedAt: now.Format(time.RFC3339Nano)}); err != nil {
			t.Fatalf("create %s: %v", item.id, err)
		}
		item.job.SessionID = item.id
		item.job.SessionStatus = session.StatusRunning
		item.job.WorkerPID = item.pid
		item.job.ProcessStartID = item.sid
		if err := runner.store.SaveJob(*item.job); err != nil {
			t.Fatalf("save job %s: %v", item.job.ID, err)
		}
	}

	// DO NOT call RecoverParentCoordinationAfterCrash manually — test production Engine.drainBackground!
	parentMeta, err := runner.store.LoadMetadata(parentID)
	if err != nil {
		t.Fatalf("load parent meta: %v", err)
	}
	ready, err := runner.engine.backgroundNotificationReady(parentID)
	if err != nil || !ready {
		t.Fatalf("expected production backgroundNotificationReady to recover dead running round: ready=%t err=%v", ready, err)
	}
	drained, err := runner.engine.drainBackground(context.Background(), parentMeta, nil)
	if err != nil || drained != 1 {
		t.Fatalf("expected 1 recovered interrupted_round report drained, got count=%d err=%v", drained, err)
	}
	deadState, err := runner.store.LoadState(deadChildID)
	if err != nil || deadState.Status != session.StatusFailed || deadState.IncompleteReason != "interrupted_round" {
		t.Fatalf("expected dead child marked interrupted_round, got %#v err=%v", deadState, err)
	}
	if receipt, rErr := runner.store.LoadBlockerReceipt(deadChildID); rErr != nil || receipt.Code != "interrupted_round" {
		t.Fatalf("expected interrupted_round blocker-receipt.json, got %#v err=%v", receipt, rErr)
	}
	liveState, err := runner.store.LoadState(liveChildID)
	if err != nil || liveState.Status != session.StatusRunning {
		t.Fatalf("expected live sibling untouched in StatusRunning, got %#v err=%v", liveState, err)
	}
	coordAfter3a, err := runner.store.LoadParentCoordination(parentID)
	if err != nil || coordAfter3a.AllocatedChildTokens != 250 {
		t.Fatalf("expected dead child 300-token reserve settled and live child 250-token reserve preserved, got %#v err=%v", coordAfter3a, err)
	}

	// 3. Verify 3c: Simulate crash right after AppendMessage in drainBackground
	// (revert notifications to pending and wipe DeliveredReportKeys / DeliveryWatermarkSeq while keeping appended message)!
	notifs, err := runner.store.LoadBackgroundNotifications(parentID)
	if err != nil || len(notifs) == 0 {
		t.Fatalf("load notifications: len=%d err=%v", len(notifs), err)
	}
	for i := range notifs {
		notifs[i].DeliveryStatus = session.BackgroundNotificationPending
	}
	if err := runner.store.UpdateBackgroundNotifications(parentID, notifs); err != nil {
		t.Fatalf("revert notifications to pending: %v", err)
	}
	_, _, err = runner.store.MutateParentCoordination(parentID, func(c *session.ParentCoordination) error {
		c.DeliveryWatermarkSeq = 0
		c.DeliveredReportKeys = nil
		return nil
	})
	if err != nil {
		t.Fatalf("reset watermarks: %v", err)
	}
	msgsBefore, err := runner.store.LoadMessages(parentID)
	if err != nil {
		t.Fatalf("load messages before restart: %v", err)
	}

	restartedStore := session.NewStore(runner.store.Root())
	restartedEngine := NewEngine(cfg, restartedStore, runner.bus, &runControl{})
	drainedAfterCrash, err := restartedEngine.drainBackground(context.Background(), parentMeta, nil)
	if err != nil || drainedAfterCrash != 0 {
		t.Fatalf("expected 0 duplicate drains after crash-after-AppendMessage recovery, got count=%d err=%v", drainedAfterCrash, err)
	}
	msgsAfter, err := restartedStore.LoadMessages(parentID)
	if err != nil || len(msgsAfter) != len(msgsBefore) {
		t.Fatalf("expected zero duplicate <background-agent-results> messages (before=%d after=%d), err=%v", len(msgsBefore), len(msgsAfter), err)
	}
	notifsAfter, _ := restartedStore.LoadBackgroundNotifications(parentID)
	for _, n := range notifsAfter {
		if n.DeliveryStatus != session.BackgroundNotificationAccepted {
			t.Fatalf("expected notification rolled forward to accepted, got %#v", n)
		}
	}
	coordRolledForward, err := restartedStore.LoadParentCoordination(parentID)
	if err != nil || coordRolledForward.DeliveryWatermarkSeq < 1 || len(coordRolledForward.DeliveredReportKeys) == 0 {
		t.Fatalf("expected watermarks rolled forward from durable message metadata, got %#v err=%v", coordRolledForward, err)
	}
}

// Finding 4a + 4c: Atomic sub-budget reservation under concurrent lock prevents
// over-allocation, and StopAgent / PromptAgent terminal paths settle idempotently.
func TestConcurrentSubBudgetReservationUnderLockAndStopSettlement(t *testing.T) {
	cfg := testRuntimeConfig(t)
	cfg.Runtime.Queue.AutoWorker = false
	runner := NewRunner(cfg)
	parentWS := t.TempDir()
	parentID := createParentSession(t, runner.store, parentWS)
	now := time.Now().UTC()
	parentMeta, err := runner.store.LoadMetadata(parentID)
	if err != nil {
		t.Fatalf("load parent meta: %v", err)
	}
	parentMeta.EffectiveBudget = session.NewEffectiveBudget(session.BudgetSourceDelegateSubBudget, 0, 0, 0, 0, now)
	parentMeta.EffectiveBudget.MaxTokens = 1000
	parentMeta.EffectiveBudget.MaxRequests = 10
	session.RefreshEffectiveBudget(parentMeta.EffectiveBudget, 0)
	if err := runner.store.SaveMetadata(parentID, parentMeta); err != nil {
		t.Fatalf("save parent meta: %v", err)
	}

	// 8 concurrent QueueSubmit calls each asking for 600 tokens (< 1000 individually, 1200 for two):
	// atomic reservation under MutateParentCoordination MUST admit exactly 1!
	var wg sync.WaitGroup
	var mu sync.Mutex
	var admitted []session.QueueJob
	var rejected int
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			job, submitErr := runner.QueueSubmit(context.Background(), QueueSubmitRequest{
				ParentSessionID: parentID,
				Prompt:          "concurrent sub-budget task",
				AgentRole:       "explorer",
				IsolationMode:   "off",
				SubBudget:       &session.ChildSubBudget{MaxTokens: 600, MaxRequests: 6},
			})
			mu.Lock()
			defer mu.Unlock()
			if submitErr == nil {
				admitted = append(admitted, job)
			} else {
				rejected++
			}
		}()
	}
	wg.Wait()
	if len(admitted) != 1 || rejected != 7 {
		t.Fatalf("expected exactly 1 admitted and 7 rejected concurrent reservations, got admitted=%d rejected=%d", len(admitted), rejected)
	}
	coord, err := runner.store.LoadParentCoordination(parentID)
	if err != nil || coord.AllocatedChildTokens != 600 || coord.AllocatedChildRequests != 6 {
		t.Fatalf("expected exact 600/6 reservation, got %#v err=%v", coord, err)
	}

	// Cancelling the queued job via StopAgent must release the 600/6 reservation idempotently
	// so a subsequent 600-token child submission succeeds!
	stopRes, err := runner.StopAgent(context.Background(), tools.AgentStopRequest{
		ParentSessionID: parentID,
		QueueJobID:      admitted[0].ID,
	})
	if err != nil || !stopRes.Accepted {
		t.Fatalf("StopAgent queued job: res=%#v err=%v", stopRes, err)
	}
	coordAfterStop, err := runner.store.LoadParentCoordination(parentID)
	if err != nil || coordAfterStop.AllocatedChildTokens != 0 || coordAfterStop.AllocatedChildRequests != 0 {
		t.Fatalf("expected StopAgent to release reserved sub-budget, got %#v err=%v", coordAfterStop, err)
	}
	nextJob, err := runner.QueueSubmit(context.Background(), QueueSubmitRequest{
		ParentSessionID: parentID,
		Prompt:          "post-cancel sub-budget task",
		AgentRole:       "explorer",
		IsolationMode:   "off",
		SubBudget:       &session.ChildSubBudget{MaxTokens: 600, MaxRequests: 6},
	})
	if err != nil || nextJob.ID == "" {
		t.Fatalf("expected full parent capacity available after StopAgent release, got job=%#v err=%v", nextJob, err)
	}
}

// Finding 5: resolveDelegatedProviderAndModel rejects ProviderSourceBuiltin whenever
// !cfg.AllowBuiltinConfig(), whether HasLoadedConfigFile() is false or true (including
// QueueSubmit with explicitProv == "" when config omitted default_provider).
func TestResolveDelegatedProviderRejectsUnconfiguredBuiltinWithoutAllowFlag(t *testing.T) {
	root := t.TempDir()
	t.Setenv("HOME", filepath.Join(root, "empty-home"))
	t.Setenv("AEGIS_AGENT_CONFIG", "")
	t.Setenv("AEGIS_AGENT_TRUST_WORKSPACE_CONFIG", "")
	t.Setenv("TEST_CUSTOM_KEY", "dummy-key")

	// 1. No config file loaded (HasLoadedConfigFile() == false) and !AllowBuiltinConfig():
	noFileCfg, _, err := config.LoadWithReport("", filepath.Join(root, "ws"))
	if err != nil {
		t.Fatalf("LoadWithReport empty: %v", err)
	}
	noFileCfg.Session.Dir = filepath.Join(root, "sessions_nofile")
	if noFileCfg.HasLoadedConfigFile() || noFileCfg.AllowBuiltinConfig() {
		t.Fatalf("expected HasLoadedConfigFile=false and AllowBuiltinConfig=false")
	}
	runnerNoFile := NewRunner(noFileCfg)
	if _, err := runnerNoFile.QueueSubmit(context.Background(), QueueSubmitRequest{Prompt: "test builtin rejection"}); err == nil || !strings.Contains(err.Error(), "not configured in loaded config") {
		t.Fatalf("expected builtin rejection when no config file loaded and !AllowBuiltinConfig, got %v", err)
	}
	// Explicitly authorizing builtin config admits it:
	noFileCfg.SetAllowBuiltinConfig(true)
	if job, err := runnerNoFile.QueueSubmit(context.Background(), QueueSubmitRequest{Prompt: "test builtin allowed"}); err != nil || job.Provider != "openai" {
		t.Fatalf("expected builtin allowed after SetAllowBuiltinConfig(true), got job=%#v err=%v", job, err)
	}

	// 2. Loaded config file that OMITS default_provider (so DefaultProvider falls back to builtin "openai"):
	cfgPath := filepath.Join(root, "partial.yaml")
	cfgYAML := strings.Join([]string{
		"schema_version: 1",
		"providers:",
		"  custom_worker:",
		"    api_provider: openai-compatible",
		"    api_key_env: TEST_CUSTOM_KEY",
		"    base_url: http://127.0.0.1:65530/v1",
		"    model: custom-v1",
		"session:",
		"  dir: " + filepath.Join(root, "sessions_partial"),
	}, "\n") + "\n"
	if err := os.WriteFile(cfgPath, []byte(cfgYAML), 0o600); err != nil {
		t.Fatalf("write partial.yaml: %v", err)
	}
	partialCfg, _, err := config.LoadWithReport(cfgPath, root)
	if err != nil {
		t.Fatalf("LoadWithReport partial: %v", err)
	}
	runnerPartial := NewRunner(partialCfg)
	// QueueSubmit with explicitProv == "" and parentMeta == nil must reject unconfigured builtin default_provider!
	if _, err := runnerPartial.QueueSubmit(context.Background(), QueueSubmitRequest{Prompt: "omitted default_provider"}); err == nil || !strings.Contains(err.Error(), "not configured in loaded config") {
		t.Fatalf("expected rejection of implicit builtin default_provider on QueueSubmit, got %v", err)
	}
	// Explicit configured provider succeeds:
	if job, err := runnerPartial.QueueSubmit(context.Background(), QueueSubmitRequest{Prompt: "configured provider", Provider: "custom_worker"}); err != nil || job.Provider != "custom_worker" {
		t.Fatalf("expected configured provider custom_worker accepted, got job=%#v err=%v", job, err)
	}
}

// Finding 6 + 7: Sanitize touched_workspace_paths (excluding absolute & .. paths)
// and deduplicate synced isolated-workdir deliverables by relative path in collectTaskCandidateFiles.
func TestTouchedWorkspacePathsSanitizationAndIsolatedDeliverableDeduplication(t *testing.T) {
	sessDir := filepath.Join(t.TempDir(), "sessions")
	store := session.NewStore(sessDir)
	rootWS := t.TempDir()
	childWS := t.TempDir()
	now := time.Now().UTC()
	rootID := "20261209-183000-root01"
	childID := "20261209-183001-child1"

	rootMeta := session.SessionMetadata{
		SchemaVersion:    1,
		ID:               rootID,
		CreatedAt:        now.Format(time.RFC3339Nano),
		Workdir:          rootWS,
		RequestedWorkdir: rootWS,
		Mode:             session.ModeRun,
		Provider:         "fake",
		Model:            "fake",
		CompletionPolicy: session.CompletionPolicyInteractive,
	}
	if err := store.Create(rootMeta, session.State{Status: session.StatusCompleted, Phase: "turn_decide", UpdatedAt: now.Add(time.Minute).Format(time.RFC3339Nano)}); err != nil {
		t.Fatalf("create root: %v", err)
	}
	childMeta := session.SessionMetadata{
		SchemaVersion:    1,
		ID:               childID,
		CreatedAt:        now.Add(time.Second).Format(time.RFC3339Nano),
		Workdir:          childWS,
		RequestedWorkdir: rootWS,
		Mode:             session.ModeExec,
		Provider:         "fake",
		Model:            "fake",
		ParentSessionID:  rootID,
		RootSessionID:    rootID,
		Depth:            1,
		CompletionPolicy: session.CompletionPolicyAutonomous,
	}
	childState := session.State{Status: session.StatusCompleted, Phase: "turn_decide", UpdatedAt: now.Add(30 * time.Second).Format(time.RFC3339Nano)}
	if err := store.Create(childMeta, childState); err != nil {
		t.Fatalf("create child: %v", err)
	}

	// Seed 4 synced deliverables (present in BOTH rootWS and isolated childWS) + 1 unsynced file only in childWS,
	// plus dirty absolute and ..-escaping entries in file-changes.json!
	syncedNames := []string{"out/a.md", "out/b.md", "out/c.md", "out/d.md"}
	for _, rel := range syncedNames {
		for _, ws := range []string{rootWS, childWS} {
			full := filepath.Join(ws, filepath.FromSlash(rel))
			if err := os.MkdirAll(filepath.Dir(full), 0o700); err != nil {
				t.Fatalf("mkdir: %v", err)
			}
			if err := os.WriteFile(full, []byte("content-of-"+rel+"-"+strings.Repeat("X", 40)), 0o600); err != nil {
				t.Fatalf("write %s: %v", full, err)
			}
		}
	}
	if err := os.WriteFile(filepath.Join(childWS, "unsynced_only.txt"), []byte("child-only-fallback"), 0o600); err != nil {
		t.Fatalf("write unsynced_only: %v", err)
	}
	if err := store.SaveFileChanges(childID, []session.FileChange{
		{Path: "/etc/passwd", Writes: 1},
		{Path: "../outside_secret.txt", Writes: 1},
		{Path: "out/./a.md", Writes: 1},
		{Path: "out/b.md", Writes: 1},
		{Path: "out/c.md", Writes: 1},
		{Path: "out/d.md", Writes: 1},
		{Path: "unsynced_only.txt", Writes: 1},
	}); err != nil {
		t.Fatalf("save child file changes: %v", err)
	}

	report, err := buildAndPersistChildTaskReport(store, childMeta, childState, "produce 4 docs", "done", nil, append([]string{"/tmp/abs.md", "../../escape.md"}, syncedNames...))
	if err != nil || report == nil {
		t.Fatalf("buildAndPersistChildTaskReport: report=%#v err=%v", report, err)
	}
	wantTouched := []string{"out/a.md", "out/b.md", "out/c.md", "out/d.md", "unsynced_only.txt"}
	if !reflect.DeepEqual(report.TouchedWorkspacePaths, wantTouched) {
		t.Fatalf("expected sanitized TouchedWorkspacePaths %v, got %v", wantTouched, report.TouchedWorkspacePaths)
	}

	children, err := store.ListChildren(rootID, -1)
	if err != nil {
		t.Fatalf("ListChildren: %v", err)
	}
	candidates := collectTaskCandidateFiles(store, rootMeta, children, AttentionTaskOverride{})
	if len(candidates) != 5 {
		t.Fatalf("expected 5 deduplicated candidate files by relative path, got %d: %#v", len(candidates), candidates)
	}
	for i := 0; i < 4; i++ {
		if candidates[i].workdir != rootWS {
			t.Fatalf("expected synced deliverable %s to prefer rootWorkdir %s, got %s", candidates[i].relPath, rootWS, candidates[i].workdir)
		}
	}
	if candidates[4].relPath != "unsynced_only.txt" || candidates[4].workdir != childWS {
		t.Fatalf("expected unsynced deliverable to fall back to childWorkdir %s, got %#v", childWS, candidates[4])
	}

	replay, err := ReplayAttentionDirectory(sessDir, AttentionReplayOptions{
		TokenCounter: func(s string) int { return len(s) },
	})
	if err != nil {
		t.Fatalf("ReplayAttentionDirectory: %v", err)
	}
	// All 4 distinct deliverables (out/a.md..out/d.md) must fit in the 4-file inspection quota
	// with 0 false intra-task duplicate counts!
	if replay.TotalBilledFiles != 4 || replay.TotalDeduplicatedFiles != 0 {
		t.Fatalf("expected 4 billed files and 0 intra-task duplicates, got billed=%d dedup=%d tasks=%#v", replay.TotalBilledFiles, replay.TotalDeduplicatedFiles, replay.Tasks)
	}
}
