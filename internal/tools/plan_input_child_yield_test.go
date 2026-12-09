package tools

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"aegis-agent/internal/config"
	"aegis-agent/internal/session"
)

func TestRequestUserInputChildOnlyYieldsSlotWhenParkingWithoutResponder(t *testing.T) {
	cfg := config.Default()
	sessDir := filepath.Join(t.TempDir(), "sessions")
	cfg.Session.Dir = sessDir
	store := session.NewStore(sessDir)
	now := time.Now().UTC().Format(time.RFC3339Nano)
	parentID := "20261209-180500-parent"
	rawQuestion := json.RawMessage(`{"questions":[{"id":"scope_choice","header":"Scope","question":"Which scope?","options":[{"label":"Narrow (Recommended)","description":"Keep the implementation focused."},{"label":"Broad","description":"More work."}]}]}`)

	registry, err := NewRegistry(cfg, nil, store, nil)
	if err != nil {
		t.Fatalf("new registry: %v", err)
	}

	// Case 1: Child session WITH live synchronous PlanInputResponder MUST NOT yield its slot on disk.
	childSyncID := "20261209-180501-childsync"
	childSyncMeta := session.SessionMetadata{
		SchemaVersion:    1,
		ID:               childSyncID,
		CreatedAt:        now,
		Workdir:          t.TempDir(),
		Mode:             session.ModeExec,
		Provider:         "fake",
		Model:            "fake",
		ParentSessionID:  parentID,
		RootSessionID:    parentID,
		Depth:            1,
		CompletionPolicy: session.CompletionPolicyAutonomous,
	}
	if err := store.Create(childSyncMeta, session.State{Status: session.StatusRunning, Phase: "tool_execute", UpdatedAt: now}); err != nil {
		t.Fatalf("create sync child: %v", err)
	}
	if _, err := store.CreatePlanMode(childSyncID, session.PlanModeDraft{Enabled: true, Objective: "Plan sync child"}); err != nil {
		t.Fatalf("create plan mode: %v", err)
	}
	acquired, err := store.AcquireDirectChildSlot(parentID, parentID, childSyncID, 1)
	if err != nil || !acquired {
		t.Fatalf("acquire direct slot: acquired=%t err=%v", acquired, err)
	}
	responder := &recordingPlanInputResponder{}
	res1, err := registry.Execute(context.Background(), "request_user_input", ExecContext{
		SessionID:          childSyncID,
		ToolCallID:         "call_sync_q1",
		Workdir:            childSyncMeta.Workdir,
		Store:              store,
		Config:             cfg,
		PlanInputResponder: responder,
	}, rawQuestion)
	if err != nil || res1.IsError {
		t.Fatalf("sync request_user_input failed: res=%#v err=%v", res1, err)
	}
	if responder.calls != 1 {
		t.Fatalf("expected responder called once, got %d", responder.calls)
	}
	if !store.HasLiveDirectChildReservation(childSyncID) {
		t.Fatalf("expected direct child reservation to remain live when synchronous responder handled input in-memory")
	}
	_ = store.ReleaseDirectChildSlot(childSyncID)

	// Case 2: Child session WITHOUT PlanInputResponder (nil) MUST yield its slot on disk and park cleanly.
	childParkID := "20261209-180502-childpark"
	childParkMeta := childSyncMeta
	childParkMeta.ID = childParkID
	childParkMeta.Workdir = t.TempDir()
	if err := store.Create(childParkMeta, session.State{Status: session.StatusRunning, Phase: "tool_execute", UpdatedAt: now}); err != nil {
		t.Fatalf("create park child: %v", err)
	}
	if _, err := store.CreatePlanMode(childParkID, session.PlanModeDraft{Enabled: true, Objective: "Plan park child"}); err != nil {
		t.Fatalf("create park plan mode: %v", err)
	}
	acquired, err = store.AcquireDirectChildSlot(parentID, parentID, childParkID, 1)
	if err != nil || !acquired {
		t.Fatalf("acquire park direct slot: acquired=%t err=%v", acquired, err)
	}
	res2, err := registry.Execute(context.Background(), "request_user_input", ExecContext{
		SessionID:          childParkID,
		ToolCallID:         "call_park_q1",
		Workdir:            childParkMeta.Workdir,
		Store:              store,
		Config:             cfg,
		PlanInputResponder: nil,
	}, rawQuestion)
	if err != nil || res2.IsError {
		t.Fatalf("park request_user_input failed: res=%#v err=%v", res2, err)
	}
	if pending, _ := res2.Metadata["plan_input_pending"].(bool); !pending {
		t.Fatalf("expected plan_input_pending=true, got %#v", res2.Metadata)
	}
	resPath := filepath.Join(sessDir, "_queue", "active_children", childParkID+".json")
	if _, statErr := os.Stat(resPath); !os.IsNotExist(statErr) {
		t.Fatalf("expected parked child reservation yielded and removed from disk, got err=%v", statErr)
	}
}
