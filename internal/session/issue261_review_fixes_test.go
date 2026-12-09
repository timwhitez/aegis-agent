package session

import (
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestTaskReportValidationRejectsAbsoluteAndParentEscapingPaths(t *testing.T) {
	store := NewStore(filepath.Join(t.TempDir(), "sessions"))
	now := time.Now().UTC().Format(time.RFC3339Nano)
	sid := "20261209-180000-repval"
	pid := "20261209-180000-parval"

	base := TaskReport{
		SchemaVersion:         TaskReportSchemaVersion,
		TaskID:                sid,
		SessionID:             sid,
		ParentSessionID:       pid,
		Status:                TaskReportStatusCompleted,
		OriginalGoal:          "verify path sanitization",
		TouchedWorkspacePaths: []string{"src/pkg/file.go", "README.md"},
		FinalReply:            "done",
		TranscriptPointer:     store.TranscriptPointer(sid),
		CreatedAt:             now,
		UpdatedAt:             now,
	}
	if err := ValidateTaskReport(&base); err != nil {
		t.Fatalf("expected clean relative task report to validate, got %v", err)
	}

	badPaths := []string{
		"/etc/passwd",
		"/tmp/leak.txt",
		"../outside.txt",
		"sub/../../escape.go",
		"./unnormalized.go",
		"C:\\Windows\\System32\\drivers\\etc\\hosts",
		"\\UNC\\share\\file.txt",
		".",
	}
	for _, bad := range badPaths {
		if cleaned, ok := CleanRelativePath(bad); ok && (strings.HasPrefix(cleaned, "..") || strings.HasPrefix(cleaned, "/") || bad != "./unnormalized.go") {
			t.Fatalf("CleanRelativePath unexpectedly accepted %q -> %q", bad, cleaned)
		}
		withBadTouched := base
		withBadTouched.TouchedWorkspacePaths = []string{"valid/file.go", bad}
		if err := ValidateTaskReport(&withBadTouched); err == nil {
			t.Fatalf("expected ValidateTaskReport to reject touched_workspace_paths entry %q", bad)
		}
		if err := store.SaveTaskReport(sid, withBadTouched); err == nil {
			t.Fatalf("expected SaveTaskReport to reject touched_workspace_paths entry %q", bad)
		}

		withBadPointer := base
		withBadPointer.TranscriptPointer = bad
		if err := ValidateTaskReport(&withBadPointer); err == nil {
			t.Fatalf("expected ValidateTaskReport to reject transcript_pointer %q", bad)
		}

		withBadBlockerPtr := base
		withBadBlockerPtr.Status = TaskReportStatusFailed
		withBadBlockerPtr.Blocker = &TaskBlockerReceipt{
			SchemaVersion:     BlockerReceiptVersion,
			TaskID:            sid,
			SessionID:         sid,
			Code:              "execution_failed",
			Category:          "execution_failed",
			Reason:            "boom",
			TranscriptPointer: bad,
			CreatedAt:         now,
		}
		if err := ValidateTaskReport(&withBadBlockerPtr); err == nil {
			t.Fatalf("expected ValidateTaskReport to reject blocker transcript_pointer %q", bad)
		}
	}
}

func TestSettleParentChildSubBudgetLedgerIdempotentAndStaleJobRecovery(t *testing.T) {
	store := NewStore(filepath.Join(t.TempDir(), "sessions"))
	now := time.Now().UTC()
	parentID := "20261209-180100-parbgt"
	childAID := "20261209-180101-childa"
	jobAID := "job_20261209_180101_a"
	jobBID := "job_20261209_180102_b"

	parentBudget := NewEffectiveBudget(BudgetSourceDelegateSubBudget, 0, 0, 0, 0, now)
	parentBudget.MaxTokens = 2000
	parentBudget.MaxRequests = 20
	RefreshEffectiveBudget(parentBudget, 0)
	parentMeta := SessionMetadata{
		SchemaVersion:    1,
		ID:               parentID,
		CreatedAt:        now.Format(time.RFC3339Nano),
		Workdir:          t.TempDir(),
		Mode:             ModeExec,
		Provider:         "fake",
		Model:            "fake",
		CompletionPolicy: CompletionPolicyAutonomous,
		EffectiveBudget:  parentBudget,
	}
	if err := store.Create(parentMeta, State{Status: StatusRunning, Phase: "turn_decide", UpdatedAt: parentMeta.CreatedAt}); err != nil {
		t.Fatalf("create parent: %v", err)
	}

	// Reserve Child A (500 tokens, 5 reqs) and sibling Child B (400 tokens, 4 reqs).
	_, _, err := store.MutateParentCoordination(parentID, func(c *ParentCoordination) error {
		c.SchemaVersion = 1
		c.ParentSessionID = parentID
		c.WaitMode = "wait-all"
		c.UnresolvedQueueJobs = []string{jobAID, jobBID}
		c.Parked = true
		RecordChildSubBudgetReservation(c, ChildSubBudgetKey(jobAID, ""), 500, 5)
		RecordChildSubBudgetReservation(c, ChildSubBudgetKey(jobBID, ""), 400, 4)
		return nil
	})
	if err != nil {
		t.Fatalf("reserve sub-budgets: %v", err)
	}

	// 1. Non-terminal pause settlement (releaseAllocated=false): Child A spent 120 tokens, 2 reqs.
	childABudget := NewEffectiveBudget(BudgetSourceDelegateSubBudget, 0, 0, 0, 0, now)
	childABudget.MaxTokens = 500
	childABudget.MaxRequests = 5
	AddEffectiveBudgetUsage(childABudget, 120, 2, 1, now)
	if err := store.SettleParentChildSubBudget(parentID, jobAID, childAID, childABudget, false); err != nil {
		t.Fatalf("non-terminal settle: %v", err)
	}
	coord, err := store.LoadParentCoordination(parentID)
	if err != nil {
		t.Fatalf("load coordination: %v", err)
	}
	// Unspent 380 from Child A + 400 from Child B = 780 must stay reserved; 120 consumed.
	if coord.AllocatedChildTokens != 780 || coord.ConsumedChildTokens != 120 || coord.AllocatedChildRequests != 7 || coord.ConsumedChildRequests != 2 {
		t.Fatalf("expected unspent allocation preserved on pause (alloc=780/7 consumed=120/2), got %#v", coord)
	}

	// 2. Child A resumes, spends 80 more tokens (total 200) + 1 req (total 3), then goes stale while running.
	AddEffectiveBudgetUsage(childABudget, 80, 1, 2, now)
	childAMeta := SessionMetadata{
		SchemaVersion:    1,
		ID:               childAID,
		CreatedAt:        now.Format(time.RFC3339Nano),
		Workdir:          t.TempDir(),
		Mode:             ModeExec,
		Provider:         "fake",
		Model:            "fake",
		ParentSessionID:  parentID,
		RootSessionID:    parentID,
		QueueJobID:       jobAID,
		Depth:            1,
		CompletionPolicy: CompletionPolicyAutonomous,
		EffectiveBudget:  childABudget,
	}
	staleAt := now.Add(-2 * queueRunningStaleAfter).Format(time.RFC3339Nano)
	if err := store.Create(childAMeta, State{Status: StatusRunning, Phase: "provider_call", Turn: 2, UpdatedAt: staleAt}); err != nil {
		t.Fatalf("create stale child A: %v", err)
	}
	staleJobA := QueueJob{
		SchemaVersion:   1,
		ID:              jobAID,
		CreatedAt:       staleAt,
		UpdatedAt:       staleAt,
		Status:          QueueStatusRunning,
		ParentSessionID: parentID,
		RootSessionID:   parentID,
		SessionID:       childAID,
		SessionStatus:   StatusRunning,
		Prompt:          "stale child work",
		Mode:            ModeExec,
		Background:      true,
		ClaimedBy:       "worker:dead",
		ClaimedAt:       staleAt,
		HeartbeatAt:     staleAt,
		WorkerPID:       999999,
		ProcessStartID:  "999999:dead",
		EffectiveBudget: CloneEffectiveBudget(childABudget),
	}
	if err := store.SaveJob(staleJobA); err != nil {
		t.Fatalf("save stale job A: %v", err)
	}

	// Passive LoadJob triggers stale-job reconciliation -> ensureTerminalQueueJobParentState -> SettleParentChildSubBudget.
	repairedJob, err := store.LoadJob(jobAID)
	if err != nil || repairedJob.Status != QueueStatusFailed {
		t.Fatalf("expected stale job A repaired to failed, got job=%#v err=%v", repairedJob, err)
	}

	// Hammer concurrent duplicate terminal settlements under -race to prove strict idempotency!
	var wg sync.WaitGroup
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_ = store.SettleParentChildSubBudget(parentID, jobAID, childAID, childABudget, true)
		}()
	}
	wg.Wait()

	coordAfter, err := store.LoadParentCoordination(parentID)
	if err != nil {
		t.Fatalf("load coordination after terminal settle: %v", err)
	}
	// Child A's remaining 300 unspent tokens released; Child B's 400 tokens & 4 reqs untouched; Child A consumed=200/3 exactly once!
	if coordAfter.AllocatedChildTokens != 400 || coordAfter.ConsumedChildTokens != 200 || coordAfter.AllocatedChildRequests != 4 || coordAfter.ConsumedChildRequests != 3 {
		t.Fatalf("expected Child B allocation (400/4) intact and Child A spend (200/3) settled once, got %#v", coordAfter)
	}
	reloadedParent, err := store.LoadMetadata(parentID)
	if err != nil || reloadedParent.EffectiveBudget == nil {
		t.Fatalf("load parent metadata: %v", err)
	}
	if reloadedParent.EffectiveBudget.UsedTokens != 200 || reloadedParent.EffectiveBudget.UsedRequests != 3 {
		t.Fatalf("expected parent UsedTokens=200 UsedRequests=3, got %#v", reloadedParent.EffectiveBudget)
	}
}
