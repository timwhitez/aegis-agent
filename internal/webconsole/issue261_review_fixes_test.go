package webconsole

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"aegis-agent/internal/session"
)

func TestWebConsoleChildResumeEndpointsEnforceMaxActiveChildrenAndSettle(t *testing.T) {
	provider := newFinishServer()
	defer provider.Close()

	cfg := testConfig(t, provider.URL)
	cfg.Runtime.MultiAgent.MaxActiveChildren = 1
	svc, err := New(cfg, Options{WorkerCount: 0})
	if err != nil {
		t.Fatalf("new webconsole service: %v", err)
	}
	defer svc.Close()
	ts := httptest.NewServer(svc)
	defer ts.Close()

	now := time.Now().UTC().Format(time.RFC3339Nano)
	parentMeta := testSessionMetadata(t, "wc_parent_cap")
	parentMeta.Mode = session.ModeRun
	parentMeta.RootSessionID = parentMeta.ID
	if err := svc.store.Create(parentMeta, session.State{Status: session.StatusAwaitingInput, Phase: "turn_decide", UpdatedAt: now}); err != nil {
		t.Fatalf("create parent: %v", err)
	}

	// Seed queue-backed Child A parked in Plan Mode approval wait (slot yielded).
	childAMeta := testSessionMetadata(t, "wc_child_approve")
	childAMeta.Mode = session.ModeExec
	childAMeta.ParentSessionID = parentMeta.ID
	childAMeta.RootSessionID = parentMeta.ID
	childAMeta.QueueJobID = "job_wc_child_approve"
	childAMeta.Depth = 1
	childAMeta.CompletionPolicy = session.CompletionPolicyAutonomous
	if err := svc.store.Create(childAMeta, session.State{Status: session.StatusAwaitingInput, Phase: "plan_approval", UpdatedAt: now}); err != nil {
		t.Fatalf("create child A: %v", err)
	}
	if _, err := svc.store.CreatePlanMode(childAMeta.ID, session.PlanModeDraft{Enabled: true, Objective: "Web child plan"}); err != nil {
		t.Fatalf("create plan mode A: %v", err)
	}
	if _, err := svc.store.SubmitPlanMode(childAMeta.ID, session.PlanModeSubmitInput{
		Title:        "Web Child Plan",
		Summary:      "Ready for review",
		Verification: []string{"go test"},
		PlanMarkdown: "# Plan\nExecute safely.",
		Source:       session.PlanModeSourceTool,
	}); err != nil {
		t.Fatalf("submit plan A: %v", err)
	}
	jobA := session.QueueJob{
		SchemaVersion:    1,
		ID:               childAMeta.QueueJobID,
		CreatedAt:        now,
		UpdatedAt:        now,
		Status:           session.QueueStatusBlocked,
		ParentSessionID:  parentMeta.ID,
		RootSessionID:    parentMeta.ID,
		SessionID:        childAMeta.ID,
		SessionStatus:    session.StatusAwaitingInput,
		StopReason:       session.QueueStopReasonHumanWait,
		Prompt:           "Web child plan task",
		Mode:             session.ModeExec,
		Provider:         childAMeta.Provider,
		Model:            childAMeta.Model,
		RequestedWorkdir: childAMeta.Workdir,
		Background:       true,
	}
	if err := svc.store.SaveJob(jobA); err != nil {
		t.Fatalf("save blocked job A: %v", err)
	}
	_, _, _ = svc.store.MutateParentCoordination(parentMeta.ID, func(c *session.ParentCoordination) error {
		c.SchemaVersion = 1
		c.ParentSessionID = parentMeta.ID
		c.WaitMode = "wait-all"
		c.UnresolvedQueueJobs = []string{jobA.ID}
		c.WaitingApprovalQueueJobs = []string{jobA.ID}
		c.Parked = true
		return nil
	})

	// Seed direct Child Q parked in Plan Mode user-input wait (slot yielded).
	childQMeta := testSessionMetadata(t, "wc_child_input")
	childQMeta.Mode = session.ModeExec
	childQMeta.ParentSessionID = parentMeta.ID
	childQMeta.RootSessionID = parentMeta.ID
	childQMeta.Depth = 1
	childQMeta.CompletionPolicy = session.CompletionPolicyAutonomous
	if err := svc.store.Create(childQMeta, session.State{Status: session.StatusAwaitingInput, Phase: "plan_input", UpdatedAt: now}); err != nil {
		t.Fatalf("create child Q: %v", err)
	}
	if _, err := svc.store.CreatePlanMode(childQMeta.ID, session.PlanModeDraft{Enabled: true, Objective: "Clarify child Q"}); err != nil {
		t.Fatalf("create plan mode Q: %v", err)
	}
	pendingReq := session.PlanModeInputRequest{
		RequestID:  "pmq_wc_child_1",
		ToolCallID: "call_wc_q1",
		Status:     "pending",
		CreatedAt:  now,
		Questions: []session.PlanModeInputQuestion{{
			ID:       "q1",
			Header:   "Scope",
			Question: "Which scope?",
			Options: []session.PlanModeInputOption{
				{Label: "Narrow", Description: "Small"},
				{Label: "Wide", Description: "Large"},
			},
		}},
	}
	if _, err := svc.store.SetPlanModePendingRequest(childQMeta.ID, pendingReq, session.PlanModeSourceTool); err != nil {
		t.Fatalf("set pending request Q: %v", err)
	}

	// Occupy the single active child slot (MaxActiveChildren = 1) with a live sibling.
	acquired, err := svc.store.AcquireDirectChildSlot(parentMeta.ID, parentMeta.ID, "wc_live_sibling", 1)
	if err != nil || !acquired {
		t.Fatalf("occupy sibling slot: acquired=%t err=%v", acquired, err)
	}

	doPost := func(path string, payload any) (int, string) {
		raw, _ := json.Marshal(payload)
		req, err := http.NewRequest(http.MethodPost, ts.URL+path, strings.NewReader(string(raw)))
		if err != nil {
			t.Fatalf("new request: %v", err)
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Aegis-Agent-Web", "1")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("do request %s: %v", path, err)
		}
		defer resp.Body.Close()
		bodyBytes, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(bodyBytes)
	}

	// All 4 WebConsole resume endpoints MUST synchronously reject with 409 Conflict while cap=1 is full!
	approvePayload := reviewedApprovalPayload(t, svc.store, childAMeta.ID, false)
	approvePayload.ApprovalRequestID = "wc_busy_approve_1"
	if code, body := doPost("/api/sessions/"+childAMeta.ID+"/planmode/approve", approvePayload); code != http.StatusConflict || !strings.Contains(body, "max active children reached") {
		t.Fatalf("expected 409 max active children on planmode/approve, got %d body=%s", code, body)
	}
	if code, body := doPost("/api/sessions/"+childAMeta.ID+"/planmode/revise", map[string]any{"message": "revise"}); code != http.StatusConflict || !strings.Contains(body, "max active children reached") {
		t.Fatalf("expected 409 max active children on planmode/revise, got %d body=%s", code, body)
	}
	if code, body := doPost("/api/sessions/"+childAMeta.ID+"/continue", map[string]any{"message": "continue"}); code != http.StatusConflict || !strings.Contains(body, "max active children reached") {
		t.Fatalf("expected 409 max active children on continue, got %d body=%s", code, body)
	}
	if code, body := doPost("/api/sessions/"+childQMeta.ID+"/planmode/input", map[string]any{
		"request_id": pendingReq.RequestID,
		"answers":    []map[string]any{{"question_id": "q1", "label": "Narrow", "value": "Narrow"}},
	}); code != http.StatusConflict || !strings.Contains(body, "max active children reached") {
		t.Fatalf("expected 409 max active children on planmode/input, got %d body=%s", code, body)
	}

	// Release sibling slot; approving Child A via WebConsole must now return 202 and settle job + ParentCoordination!
	if err := svc.store.ReleaseDirectChildSlot("wc_live_sibling"); err != nil {
		t.Fatalf("release sibling slot: %v", err)
	}
	approvePayload.ApprovalRequestID = "wc_admit_approve_2"
	if code, body := doPost("/api/sessions/"+childAMeta.ID+"/planmode/approve", approvePayload); code != http.StatusAccepted {
		t.Fatalf("expected 202 Accepted on planmode/approve after slot release, got %d body=%s", code, body)
	}
	waitFor(t, 5*time.Second, func() bool {
		job, jErr := svc.store.LoadJob(jobA.ID)
		coord, cErr := svc.store.LoadParentCoordination(parentMeta.ID)
		return jErr == nil && cErr == nil &&
			job.Status == session.QueueStatusCompleted &&
			job.TaskReport != nil &&
			job.TaskReport.Status == session.TaskReportStatusCompleted &&
			!coord.Parked &&
			len(coord.WaitingApprovalQueueJobs) == 0
	}, func() string {
		job, _ := svc.store.LoadJob(jobA.ID)
		coord, _ := svc.store.LoadParentCoordination(parentMeta.ID)
		raw, _ := json.Marshal(map[string]any{"job": job, "coord": coord})
		return string(raw)
	})
}
