package runtime

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"aegis-agent/internal/config"
	"aegis-agent/internal/provider"
	"aegis-agent/internal/session"
)

func TestApprovalWaitYieldsSlotToFIFOQueueAndCrashRecoveryDeliversOnce(t *testing.T) {
	// MaxActiveChildren = 1: Child A enters Plan Mode approval wait and MUST
	// release its active concurrency slot so queued FIFO Job B can execute.
	// Then simulate abrupt process termination while:
	//   - Child A is parked awaiting approval (slot yielded to Child B),
	//   - Child B is still running on a live worker,
	//   - Child C has completed on disk before reporting its completion,
	//   - Child D was interrupted mid-round (dead worker PID 999999).
	// Verify exact recovery of all states, watermarks, ordered turn-boundary
	// merge (waiting_approval -> failed -> completed -> running), and single
	// delivery across restart without duplicate execution.
	var childACalls, childBCalls, childCCalls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		bodyBytes, _ := io.ReadAll(r.Body)
		_ = r.Body.Close()
		body := string(bodyBytes)
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.Contains(body, "CHILD_A_PLAN"):
			childACalls.Add(1)
			_, _ = w.Write([]byte(`{"id":"resp_a","status":"completed","output":[{"type":"function_call","call_id":"call_plan","name":"submit_plan","arguments":"{\"title\":\"Migration Plan\",\"summary\":\"Safe phased rollout\",\"plan_markdown\":\"# Plan\\n\\n## Summary\\nRoll out safely.\\n\\n## Implementation Steps\\n1. Step one\\n\\n## Interfaces and Data Model\\nNone\\n\\n## Verification\\n- go test\\n\\n## Risks\\nLow\\n\\n## Assumptions\\nNone\",\"verification\":[\"go test\"]}"}],"usage":{"input_tokens":40,"output_tokens":20}}`))
		case strings.Contains(body, "CHILD_B_WORK"):
			childBCalls.Add(1)
			_, _ = w.Write([]byte(`{"id":"resp_b","status":"completed","output":[{"type":"function_call","call_id":"call_fin_b","name":"finish","arguments":"{\"message\":\"child B executed via yielded FIFO slot\"}"}],"usage":{"input_tokens":30,"output_tokens":15}}`))
		default:
			childCCalls.Add(1)
			_, _ = w.Write([]byte(`{"id":"resp_other","status":"completed","output":[{"type":"function_call","call_id":"call_fin","name":"finish","arguments":"{\"message\":\"unexpected re-execution\"}"}],"usage":{"input_tokens":10,"output_tokens":5}}`))
		}
	}))
	t.Cleanup(server.Close)

	cfg := testRuntimeConfig(t)
	cfg.Runtime.MultiAgent.MaxActiveChildren = 1
	cfg.Runtime.Queue.AutoWorker = false
	p := cfg.Providers["openai-compatible"]
	p.BaseURL = server.URL
	cfg.Providers["openai-compatible"] = p

	runner := NewRunner(cfg)
	parentWS := t.TempDir()
	parentID := createParentSession(t, runner.store, parentWS)

	// 1. Submit Child A (Plan Mode enabled -> will park in plan_approval) and Child B (FIFO queued behind cap=1).
	now := time.Now().UTC()
	childAID := "20261209-120000-childa"
	jobA, err := runner.QueueSubmit(context.Background(), QueueSubmitRequest{
		ParentSessionID: parentID,
		Prompt:          "CHILD_A_PLAN: draft migration plan",
		AgentName:       "planner-a",
		AgentRole:       "planner",
		IsolationMode:   "off",
	})
	if err != nil {
		t.Fatalf("submit job A: %v", err)
	}
	jobB, err := runner.QueueSubmit(context.Background(), QueueSubmitRequest{
		ParentSessionID: parentID,
		Prompt:          "CHILD_B_WORK: run FIFO task after slot yield",
		AgentName:       "worker-b",
		AgentRole:       "generator",
		IsolationMode:   "off",
	})
	if err != nil {
		t.Fatalf("submit job B: %v", err)
	}

	// Simulate Child A claimed under cap=1 and entering Plan Mode approval wait,
	// then crashing right after persisting state.json (even before ProcessNextJob finishes)!
	claimedA, ok, err := runner.store.ClaimNextQueuedJobWithLimit(1)
	if err != nil || !ok || claimedA.ID != jobA.ID {
		t.Fatalf("expected FIFO claim of job A: ok=%t err=%v claimed=%#v", ok, err, claimedA)
	}
	// While Child A is actively running (before entering approval wait), cap=1 blocks Job B.
	if _, blockedOK, claimErr := runner.store.ClaimNextQueuedJobWithLimit(1); claimErr != nil || blockedOK {
		t.Fatalf("expected cap=1 to block job B while child A is actively running: ok=%t err=%v", blockedOK, claimErr)
	}
	// Start Child A in Plan Mode: it calls submit_plan and parks in StatusAwaitingInput / plan_approval.
	claimedA.SessionID = childAID
	claimedA.SessionStatus = session.StatusRunning
	if err := runner.store.SaveJob(claimedA); err != nil {
		t.Fatalf("bind job A session: %v", err)
	}
	childARunner := NewRunner(cfg)
	resA, err := childARunner.Start(context.Background(), StartRequest{
		SessionID:       childAID,
		Prompt:          claimedA.Prompt,
		Workdir:         parentWS,
		Mode:            session.ModeRun,
		PlanMode:        &session.PlanModeDraft{Enabled: true, Objective: "Migration Plan"},
		ParentSessionID: parentID,
		AgentName:       claimedA.AgentName,
		AgentRole:       claimedA.AgentRole,
		QueueJobID:      claimedA.ID,
		IsolationMode:   "off",
	})
	if err != nil {
		t.Fatalf("run child A to plan approval: %v", err)
	}
	if resA.Status != session.StatusAwaitingInput || childACalls.Load() != 1 {
		t.Fatalf("expected child A awaiting_input after 1 turn, got status=%s calls=%d", resA.Status, childACalls.Load())
	}

	// 2. Verify Child A yielded its execution slot so FIFO Job B can immediately claim and execute!
	claimedB, ok, err := runner.store.ClaimNextQueuedJobWithLimit(1)
	if err != nil || !ok || claimedB.ID != jobB.ID {
		t.Fatalf("expected yielded approval slot to admit FIFO job B immediately: ok=%t err=%v job=%#v", ok, err, claimedB)
	}
	// Keep Job B in live running state during parent turn-boundary merge to verify `running` tail ordering,
	// and also verify a direct reservation yields on human wait.
	childBID := "20261209-120002-childb"
	childBMeta := session.SessionMetadata{
		SchemaVersion:    1,
		ID:               childBID,
		CreatedAt:        now.Add(2 * time.Second).Format(time.RFC3339Nano),
		Workdir:          parentWS,
		Mode:             session.ModeExec,
		Provider:         "openai-compatible",
		Model:            p.Model,
		ParentSessionID:  parentID,
		RootSessionID:    parentID,
		AgentName:        "worker-b",
		AgentRole:        "generator",
		QueueJobID:       claimedB.ID,
		Depth:            1,
		CompletionPolicy: session.CompletionPolicyAutonomous,
	}
	if err := runner.store.Create(childBMeta, session.State{Status: session.StatusRunning, Phase: "provider_call", UpdatedAt: time.Now().UTC().Format(time.RFC3339Nano)}); err != nil {
		t.Fatalf("create running child B: %v", err)
	}
	claimedB.SessionID = childBID
	claimedB.SessionStatus = session.StatusRunning
	if err := runner.store.SaveJob(claimedB); err != nil {
		t.Fatalf("save running job B: %v", err)
	}

	// 3. Seed Child C: completed on disk BEFORE process crash (unreported completion: no background.jsonl entry yet!).
	childCID := "20261209-120003-childc"
	jobC, err := runner.QueueSubmit(context.Background(), QueueSubmitRequest{
		ParentSessionID: parentID,
		Prompt:          "CHILD_C_DONE: audit config loader",
		AgentName:       "auditor-c",
		AgentRole:       "evaluator",
		IsolationMode:   "off",
	})
	if err != nil {
		t.Fatalf("submit job C: %v", err)
	}
	childCMeta := session.SessionMetadata{
		SchemaVersion:    1,
		ID:               childCID,
		CreatedAt:        now.Add(3 * time.Second).Format(time.RFC3339Nano),
		Workdir:          parentWS,
		Mode:             session.ModeExec,
		Provider:         "openai-compatible",
		Model:            p.Model,
		ParentSessionID:  parentID,
		RootSessionID:    parentID,
		AgentName:        "auditor-c",
		AgentRole:        "evaluator",
		QueueJobID:       jobC.ID,
		Depth:            1,
		CompletionPolicy: session.CompletionPolicyAutonomous,
	}
	if err := runner.store.Create(childCMeta, session.State{
		Status:               session.StatusCompleted,
		Phase:                "turn_decide",
		Turn:                 1,
		LastAssistantExcerpt: "Child C finished audit before crash.",
		UpdatedAt:            now.Add(4 * time.Second).Format(time.RFC3339Nano),
	}); err != nil {
		t.Fatalf("create completed child C: %v", err)
	}
	if err := runner.store.AppendMessage(childCID, session.NewAssistantMessage("Child C finished audit before crash.", "", nil)); err != nil {
		t.Fatalf("append child C message: %v", err)
	}
	// Job C crashed while still in running/ with dead PID 999999 before writing notification!
	jobC.Status = session.QueueStatusRunning
	jobC.SessionID = childCID
	jobC.SessionStatus = session.StatusRunning
	jobC.WorkerPID = 999999
	jobC.ProcessStartID = "999999:crashed"
	jobC.ClaimedBy = "process:999999"
	jobC.ClaimedAt = now.Add(3 * time.Second).Format(time.RFC3339Nano)
	jobC.HeartbeatAt = jobC.ClaimedAt
	if err := runner.store.SaveJob(jobC); err != nil {
		t.Fatalf("save crashed job C: %v", err)
	}
	_ = os.Remove(filepath.Join(runner.store.Root(), "_queue", session.QueueStatusQueued, jobC.ID+".json"))

	// 4. Seed Child D: interrupted mid-round (StatusRunning with dead owner PID 999999) -> must be reported once as failed without re-execution!
	childDID := "20261209-120004-childd"
	jobD, err := runner.QueueSubmit(context.Background(), QueueSubmitRequest{
		ParentSessionID: parentID,
		Prompt:          "CHILD_D_INTERRUPTED: long analysis",
		AgentName:       "worker-d",
		AgentRole:       "generator",
		IsolationMode:   "off",
	})
	if err != nil {
		t.Fatalf("submit job D: %v", err)
	}
	childDMeta := session.SessionMetadata{
		SchemaVersion:    1,
		ID:               childDID,
		CreatedAt:        now.Add(4 * time.Second).Format(time.RFC3339Nano),
		Workdir:          parentWS,
		Mode:             session.ModeExec,
		Provider:         "openai-compatible",
		Model:            p.Model,
		ParentSessionID:  parentID,
		RootSessionID:    parentID,
		AgentName:        "worker-d",
		AgentRole:        "generator",
		QueueJobID:       jobD.ID,
		Depth:            1,
		CompletionPolicy: session.CompletionPolicyAutonomous,
	}
	if err := runner.store.Create(childDMeta, session.State{
		Status:    session.StatusRunning,
		Phase:     "provider_call",
		Turn:      2,
		UpdatedAt: now.Add(5 * time.Second).Format(time.RFC3339Nano),
	}); err != nil {
		t.Fatalf("create interrupted child D: %v", err)
	}
	jobD.Status = session.QueueStatusRunning
	jobD.SessionID = childDID
	jobD.SessionStatus = session.StatusRunning
	jobD.WorkerPID = 999999
	jobD.ProcessStartID = "999999:crashed-d"
	jobD.ClaimedBy = "process:999999"
	jobD.ClaimedAt = now.Add(4 * time.Second).Format(time.RFC3339Nano)
	jobD.HeartbeatAt = jobD.ClaimedAt
	if err := runner.store.SaveJob(jobD); err != nil {
		t.Fatalf("save crashed job D: %v", err)
	}
	_ = os.Remove(filepath.Join(runner.store.Root(), "_queue", session.QueueStatusQueued, jobD.ID+".json"))

	// 5. Simulate restart: open a brand-new Store & Engine on the same local session directory and recover!
	recoveredStore := session.NewStore(runner.store.Root())
	if err := RecoverParentCoordinationAfterCrash(recoveredStore, parentID); err != nil {
		t.Fatalf("RecoverParentCoordinationAfterCrash: %v", err)
	}
	// Neither Child C nor Child D was re-executed!
	if childCCalls.Load() != 0 {
		t.Fatalf("expected 0 provider calls during crash recovery, got %d", childCCalls.Load())
	}
	// Child D must now be failed with structured interrupted_round blocker receipt.
	stateD, err := recoveredStore.LoadState(childDID)
	if err != nil || stateD.Status != session.StatusFailed || stateD.IncompleteReason != "interrupted_round" {
		t.Fatalf("expected child D failed with interrupted_round, got state=%#v err=%v", stateD, err)
	}
	receiptD, err := recoveredStore.LoadBlockerReceipt(childDID)
	if err != nil || receiptD.Code != "interrupted_round" || !receiptD.Abandonment {
		t.Fatalf("expected persisted interrupted_round blocker receipt for child D, got %#v err=%v", receiptD, err)
	}

	// 6. Drain at the parent turn boundary and verify ONE ordered status block:
	//    waiting_approval (Child A) -> failed (Child D) -> completed (Child C) -> running (Child B).
	parentMeta, err := recoveredStore.LoadMetadata(parentID)
	if err != nil {
		t.Fatalf("load parent meta: %v", err)
	}
	recoveredEngine := NewEngine(cfg, recoveredStore, runner.bus, &runControl{})
	drainedCount, err := recoveredEngine.drainBackground(context.Background(), parentMeta, nil)
	if err != nil {
		t.Fatalf("drainBackground after recovery: %v", err)
	}
	if drainedCount != 3 {
		t.Fatalf("expected 3 merged reports (A waiting_approval, D failed, C completed), got %d", drainedCount)
	}

	parentMsgs, err := recoveredStore.LoadMessages(parentID)
	if err != nil || len(parentMsgs) == 0 {
		t.Fatalf("load parent messages: len=%d err=%v", len(parentMsgs), err)
	}
	mergedMsg := parentMsgs[len(parentMsgs)-1]
	startTag := strings.Index(mergedMsg.Text, "<background-agent-results>")
	endTag := strings.Index(mergedMsg.Text, "</background-agent-results>")
	if startTag < 0 || endTag <= startTag {
		t.Fatalf("missing <background-agent-results> block in:\n%s", mergedMsg.Text)
	}
	jsonRaw := strings.TrimSpace(mergedMsg.Text[startTag+len("<background-agent-results>") : endTag])
	var parsed struct {
		DeliveryWatermarkSeq int64                 `json:"delivery_watermark_seq"`
		BackgroundResults    []map[string]any      `json:"background_results"`
		Running              []RunningChildSummary `json:"running"`
	}
	if err := json.Unmarshal([]byte(jsonRaw), &parsed); err != nil {
		t.Fatalf("unmarshal merged background block: %v\njson=%s", err, jsonRaw)
	}
	if len(parsed.BackgroundResults) != 3 {
		t.Fatalf("expected 3 ordered results, got %d", len(parsed.BackgroundResults))
	}
	gotOrder := []string{
		parsed.BackgroundResults[0]["session_id"].(string) + ":" + parsed.BackgroundResults[0]["status_category"].(string),
		parsed.BackgroundResults[1]["session_id"].(string) + ":" + parsed.BackgroundResults[1]["status_category"].(string),
		parsed.BackgroundResults[2]["session_id"].(string) + ":" + parsed.BackgroundResults[2]["status_category"].(string),
	}
	wantOrder := []string{
		childAID + ":waiting_approval",
		childDID + ":failed",
		childCID + ":completed",
	}
	for i := range wantOrder {
		if gotOrder[i] != wantOrder[i] {
			t.Fatalf("ordered turn-boundary block mismatch: got %v want %v", gotOrder, wantOrder)
		}
	}
	if len(parsed.Running) != 1 || parsed.Running[0].SessionID != childBID {
		t.Fatalf("expected running tail summary for child B, got %#v", parsed.Running)
	}

	// 7. Verify persisted watermark prevents duplicate delivery on subsequent restart & turn boundary!
	coordAfter, err := recoveredStore.LoadParentCoordination(parentID)
	if err != nil || coordAfter.DeliveryWatermarkSeq < 3 || len(coordAfter.DeliveredReportKeys) < 3 {
		t.Fatalf("expected persisted delivery watermarks >= 3, got %#v err=%v", coordAfter, err)
	}
	restartedStore2 := session.NewStore(runner.store.Root())
	if err := RecoverParentCoordinationAfterCrash(restartedStore2, parentID); err != nil {
		t.Fatalf("second crash recovery: %v", err)
	}
	restartedEngine2 := NewEngine(cfg, restartedStore2, runner.bus, &runControl{})
	secondDrain, err := restartedEngine2.drainBackground(context.Background(), parentMeta, nil)
	if err != nil || secondDrain != 0 {
		t.Fatalf("expected 0 duplicate deliveries after watermark recovery, got count=%d err=%v", secondDrain, err)
	}
}

func TestBounded4kTaskReportTruncationPreservesRawChildTranscript(t *testing.T) {
	// 40,000-byte (~10,000-token) child reply with distinct head and tail markers.
	headPrefix := "HEAD_ANCHOR_" + strings.Repeat("H", 3500)
	middleBody := strings.Repeat("MIDDLE_VERBOSE_LOG_", 1800)
	tailSuffix := strings.Repeat("T", 3500) + "_TAIL_ANCHOR"
	verboseReply := headPrefix + middleBody + tailSuffix

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		_ = r.Body.Close()
		w.Header().Set("Content-Type", "application/json")
		argsJSON, _ := json.Marshal(map[string]string{"message": verboseReply})
		resp := map[string]any{
			"id":     "resp_verbose",
			"status": "completed",
			"output": []map[string]any{{
				"type":      "function_call",
				"call_id":   "call_finish_verbose",
				"name":      "finish",
				"arguments": string(argsJSON),
			}},
			"usage": map[string]int{"input_tokens": 100, "output_tokens": 10000},
		}
		_ = json.NewEncoder(w).Encode(resp)
	}))
	t.Cleanup(server.Close)

	cfg := testRuntimeConfig(t)
	p := cfg.Providers["openai-compatible"]
	p.BaseURL = server.URL
	cfg.Providers["openai-compatible"] = p

	runner := NewRunner(cfg)
	workdir := t.TempDir()
	parentID := createParentSession(t, runner.store, workdir)

	res, err := runner.Delegate(context.Background(), DelegateRequest{
		ParentSessionID: parentID,
		Prompt:          "Generate complete audit output",
		AgentName:       "verbose-worker",
		AgentRole:       "generator",
		IsolationMode:   "off",
	})
	if err != nil {
		t.Fatalf("delegate: %v", err)
	}
	if res.TaskReport == nil {
		t.Fatalf("expected structured TaskReport on DelegateResult, got nil")
	}
	report, err := runner.store.LoadTaskReport(res.SessionID)
	if err != nil {
		t.Fatalf("load persisted task-report.json: %v", err)
	}
	if !report.ReplyTruncated {
		t.Fatalf("expected 40KB reply to be truncated by 4k token cap")
	}
	if len(report.FinalReply) > session.TaskReportMaxReplyBytes {
		t.Fatalf("expected final_reply <= %d bytes (4,000 tokens), got %d", session.TaskReportMaxReplyBytes, len(report.FinalReply))
	}
	if len(report.HeadExcerpt) != session.TaskReportExcerptBytes || len(report.TailExcerpt) != session.TaskReportExcerptBytes {
		t.Fatalf("expected 3200B (~800 tok) head & tail excerpts, got head=%d tail=%d", len(report.HeadExcerpt), len(report.TailExcerpt))
	}
	if !strings.HasPrefix(report.FinalReply, "HEAD_ANCHOR_") || !strings.HasSuffix(report.FinalReply, "_TAIL_ANCHOR") {
		t.Fatalf("expected head and tail anchors preserved in bounded reply")
	}
	wantPointer := "sessions/" + res.SessionID + "/messages.jsonl"
	if report.TranscriptPointer != wantPointer || !strings.Contains(report.FinalReply, wantPointer) {
		t.Fatalf("expected read-only transcript pointer %q in report, got %q", wantPointer, report.TranscriptPointer)
	}

	// Verify raw child transcript on disk is 100% untouched and retains full 40KB+ payload!
	transcriptPath, err := runner.store.TranscriptFilePath(res.SessionID)
	if err != nil {
		t.Fatalf("transcript file path: %v", err)
	}
	rawBytes, err := os.ReadFile(transcriptPath)
	if err != nil {
		t.Fatalf("read raw transcript: %v", err)
	}
	if !strings.Contains(string(rawBytes), verboseReply) {
		t.Fatalf("raw child transcript messages.jsonl was truncated or overwritten! len=%d", len(rawBytes))
	}
}

func TestRunawayChildSubBudgetAndLeaseExpiryPreserveParentBudget(t *testing.T) {
	t.Run("strict_subset_validation_and_token_sub_budget_cap", func(t *testing.T) {
		var calls atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.ReadAll(r.Body)
			_ = r.Body.Close()
			n := calls.Add(1)
			w.Header().Set("Content-Type", "application/json")
			// Runaway child emits 900 tokens per turn and never calls finish.
			resp := map[string]any{
				"id":     "resp_runaway",
				"status": "completed",
				"output": []map[string]any{{
					"type":      "function_call",
					"call_id":   "call_loop_" + string(rune('0'+n)),
					"name":      "todo_read",
					"arguments": "{}",
				}},
				"usage": map[string]int{"input_tokens": 600, "output_tokens": 300},
			}
			_ = json.NewEncoder(w).Encode(resp)
		}))
		t.Cleanup(server.Close)

		cfg := testRuntimeConfig(t)
		p := cfg.Providers["openai-compatible"]
		p.BaseURL = server.URL
		cfg.Providers["openai-compatible"] = p
		runner := NewRunner(cfg)
		workdir := t.TempDir()
		parentID := createParentSession(t, runner.store, workdir)

		// Give parent an EffectiveBudget of 10,000 tokens and 10 requests.
		parentMeta, err := runner.store.LoadMetadata(parentID)
		if err != nil {
			t.Fatalf("load parent: %v", err)
		}
		now := time.Now().UTC()
		parentBudget := session.NewEffectiveBudget("parent.budget", 0, 0, 0, 0, now)
		if err := session.ApplyChildSubBudget(parentBudget, session.ChildSubBudget{MaxTokens: 10000, MaxRequests: 10, LeaseTTLSec: 120}, 0, now); err != nil {
			t.Fatalf("init parent budget: %v", err)
		}
		parentMeta.EffectiveBudget = parentBudget
		if err := runner.store.SaveMetadata(parentID, parentMeta); err != nil {
			t.Fatalf("save parent budget: %v", err)
		}

		// Requesting >= remaining parent budget must be rejected before creating a child!
		if _, err := runner.Delegate(context.Background(), DelegateRequest{
			ParentSessionID: parentID,
			Prompt:          "exceeds parent token cap",
			IsolationMode:   "off",
			SubBudget:       &session.ChildSubBudget{MaxTokens: 10000},
		}); err == nil || !strings.Contains(err.Error(), "strict subset") {
			t.Fatalf("expected non-strict token sub-budget rejection, got %v", err)
		}

		// Delegate runaway child capped at 1,500 tokens (strict subset of 10,000).
		res, err := runner.Delegate(context.Background(), DelegateRequest{
			ParentSessionID: parentID,
			Prompt:          "runaway token loop",
			IsolationMode:   "off",
			SubBudget:       &session.ChildSubBudget{MaxTokens: 1500, MaxRequests: 5},
		})
		if err != nil {
			t.Fatalf("delegate runaway child: %v", err)
		}
		if res.Status != session.StatusFailed {
			t.Fatalf("expected runaway child to terminate cleanly with failed status, got %s", res.Status)
		}
		if calls.Load() != 2 {
			t.Fatalf("expected child stopped right on turn 2 (1800 > 1500), got %d provider calls", calls.Load())
		}
		blocker, err := runner.store.LoadBlockerReceipt(res.SessionID)
		if err != nil || blocker.Code != session.ChildBudgetTokensExceededReason || !blocker.Abandonment {
			t.Fatalf("expected persisted token sub-budget blocker receipt, got %#v err=%v", blocker, err)
		}
		// Verify parent retained >= 8,500 remaining tokens (overrun isolated to child!).
		parentAfter, err := runner.store.LoadMetadata(parentID)
		if err != nil {
			t.Fatalf("reload parent: %v", err)
		}
		if parentAfter.EffectiveBudget == nil || parentAfter.EffectiveBudget.RemainingTokens == nil || *parentAfter.EffectiveBudget.RemainingTokens != 8500 {
			t.Fatalf("expected parent to preserve 8,500 remaining tokens, got %#v", parentAfter.EffectiveBudget)
		}
	})

	t.Run("heartbeat_lease_expiry_terminates_stalled_child", func(t *testing.T) {
		cfg := testRuntimeConfig(t)
		engine, meta, state, registry, hookManager, catalog := newTestEngineWithConfig(t, cfg, session.ModeExec)
		parentID := createParentSession(t, engine.store, meta.Workdir)
		meta.ParentSessionID = parentID
		meta.RootSessionID = parentID
		meta.Depth = 1
		now := time.Now().UTC()
		budget := session.NewEffectiveBudget(session.BudgetSourceDelegateSubBudget, 0, 0, 0, 0, now)
		if err := session.ApplyChildSubBudget(budget, session.ChildSubBudget{HeartbeatTTLMS: 90, MaxTokens: 5000}, 0, now); err != nil {
			t.Fatalf("apply heartbeat sub-budget: %v", err)
		}
		meta.EffectiveBudget = budget
		if err := engine.store.SaveMetadata(meta.ID, meta); err != nil {
			t.Fatalf("save child meta: %v", err)
		}
		if err := engine.store.AppendMessage(meta.ID, session.NewMessage("user", "stalled task")); err != nil {
			t.Fatalf("append prompt: %v", err)
		}
		// Freeze heartbeat renewal and block provider turn until heartbeat lease expires!
		engine.suppressChildBudgetHeartbeat = true
		fake := provider.NewFake(func(callCtx context.Context, _ provider.TurnRequest) (provider.TurnResult, error) {
			<-callCtx.Done()
			return provider.TurnResult{}, callCtx.Err()
		})
		res, err := engine.Run(context.Background(), meta, state, "", fake, catalog, registry, hookManager)
		if err != nil {
			t.Fatalf("expected clean heartbeat expiry termination, got err=%v", err)
		}
		if res.Status != session.StatusFailed {
			t.Fatalf("expected failed status on heartbeat expiry, got %s", res.Status)
		}
		blocker, err := engine.store.LoadBlockerReceipt(meta.ID)
		if err != nil || blocker.Code != session.ChildBudgetHeartbeatExpiredReason || !blocker.Abandonment {
			t.Fatalf("expected heartbeat expiry blocker receipt, got %#v err=%v", blocker, err)
		}
	})
}

func TestExplicitWorkerModelProfileRoutingAndRejectsUnconfiguredModels(t *testing.T) {
	var observedModel atomic.Value
	workerServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		bodyBytes, _ := io.ReadAll(r.Body)
		_ = r.Body.Close()
		var payload map[string]any
		_ = json.Unmarshal(bodyBytes, &payload)
		if m, ok := payload["model"].(string); ok {
			observedModel.Store(m)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"resp_worker","status":"completed","output":[{"type":"function_call","call_id":"call_done","name":"finish","arguments":"{\"message\":\"worker profile ok\"}"}],"usage":{"input_tokens":12,"output_tokens":8}}`))
	}))
	t.Cleanup(workerServer.Close)

	cfgDir := t.TempDir()
	sessDir := filepath.Join(cfgDir, "sessions")
	cfgPath := filepath.Join(cfgDir, "config.yaml")
	cfgYAML := strings.Join([]string{
		"schema_version: 1",
		"default_provider: frontier",
		"providers:",
		"  frontier:",
		"    api_provider: openai-compatible",
		"    api_key_env: TEST_WORKER_KEY",
		"    base_url: " + workerServer.URL,
		"    model: m4-coordinator-high",
		"  flash_worker:",
		"    api_provider: openai-compatible",
		"    api_key_env: TEST_WORKER_KEY",
		"    base_url: " + workerServer.URL,
		"    model: m3.1-flash-worker",
		"session:",
		"  dir: " + sessDir,
		"  dir_mode: \"0700\"",
		"runtime:",
		"  multi_agent:",
		"    enabled: true",
		"    worker_profiles:",
		"      fast_audit:",
		"        provider: flash_worker",
		"        model: m3.1-flash-worker",
		"        reasoning_effort: high",
	}, "\n") + "\n"
	if err := os.WriteFile(cfgPath, []byte(cfgYAML), 0o600); err != nil {
		t.Fatalf("write config.yaml: %v", err)
	}
	t.Setenv("TEST_WORKER_KEY", "dummy-local-key")

	loadedCfg, _, err := config.LoadWithReport(cfgPath, cfgDir)
	if err != nil {
		t.Fatalf("LoadWithReport: %v", err)
	}
	runner := NewRunner(loadedCfg)
	parentID := "20261209-130000-parent"
	parentMeta := session.SessionMetadata{
		SchemaVersion:    1,
		ID:               parentID,
		CreatedAt:        time.Now().UTC().Format(time.RFC3339Nano),
		Workdir:          cfgDir,
		Mode:             session.ModeRun,
		Provider:         "frontier",
		Model:            "m4-coordinator-high",
		CompletionPolicy: session.CompletionPolicyInteractive,
	}
	if err := runner.store.Create(parentMeta, session.State{Status: session.StatusAwaitingInput, Phase: "turn_decide", UpdatedAt: parentMeta.CreatedAt}); err != nil {
		t.Fatalf("create parent: %v", err)
	}

	// 1. Unknown worker profile must fail closed (no silent fallback).
	if _, err := runner.Delegate(context.Background(), DelegateRequest{
		ParentSessionID: parentID,
		Prompt:          "task",
		WorkerProfile:   "nonexistent_profile",
		IsolationMode:   "off",
	}); err == nil || !strings.Contains(err.Error(), "unknown worker model profile") {
		t.Fatalf("expected unknown worker profile error, got %v", err)
	}

	// 2. Undeclared builtin provider (e.g. anthropic not in config.yaml) must fail closed!
	if _, err := runner.Delegate(context.Background(), DelegateRequest{
		ParentSessionID: parentID,
		Prompt:          "task",
		WorkerProfile:   "anthropic",
		IsolationMode:   "off",
	}); err == nil || !strings.Contains(err.Error(), "not configured in loaded config") {
		t.Fatalf("expected undeclared builtin worker profile rejection, got %v", err)
	}

	// 3. Mismatched model under declared provider profile must fail closed!
	if _, err := runner.Delegate(context.Background(), DelegateRequest{
		ParentSessionID: parentID,
		Prompt:          "task",
		WorkerProfile:   "flash_worker/unconfigured-model-v9",
		IsolationMode:   "off",
	}); err == nil || !strings.Contains(err.Error(), "not configured for profile") {
		t.Fatalf("expected unconfigured model rejection, got %v", err)
	}

	// 4. Configured named worker profile binds asymmetric worker model cleanly.
	res, err := runner.Delegate(context.Background(), DelegateRequest{
		ParentSessionID: parentID,
		Prompt:          "run fast worker slice",
		WorkerProfile:   "fast_audit",
		IsolationMode:   "off",
	})
	if err != nil {
		t.Fatalf("delegate with configured worker_profile: %v", err)
	}
	childMeta, err := runner.store.LoadMetadata(res.SessionID)
	if err != nil {
		t.Fatalf("load child meta: %v", err)
	}
	if childMeta.Provider != "flash_worker" || childMeta.Model != "m3.1-flash-worker" || childMeta.ProviderOptions.ReasoningEffort != "high" {
		t.Fatalf("unexpected child worker profile metadata: provider=%s model=%s opts=%#v", childMeta.Provider, childMeta.Model, childMeta.ProviderOptions)
	}
	if got, _ := observedModel.Load().(string); got != "m3.1-flash-worker" {
		t.Fatalf("expected wire request model m3.1-flash-worker, got %q", got)
	}
}
