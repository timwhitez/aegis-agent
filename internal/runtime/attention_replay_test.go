package runtime

import (
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"aegis-agent/internal/session"
)

func TestDefaultAttentionRateGridHas45CanonicalPoints(t *testing.T) {
	grid := DefaultAttentionRateGrid()
	if len(grid) != 45 {
		t.Fatalf("expected 45 grid points (3x3x5), got %d", len(grid))
	}
	exampleACount := 0
	for _, pt := range grid {
		if pt.IsExampleA() {
			exampleACount++
		}
	}
	if exampleACount != 1 {
		t.Fatalf("expected exactly one Example A (300, 30, 5s) point, got %d", exampleACount)
	}
}

func TestAttentionReplayComputesOVis4FileHashDedupMuAndSessionSwitches(t *testing.T) {
	// Fixed 1-char = 1-token counter makes closed-form arithmetic exact.
	charCounter := func(s string) int { return len(s) }

	// Control arm: 2 independent user-facing sessions with interleaved human follow-ups
	// (producing session-return switches) and 5 touched files on task 1 + duplicate file on task 2.
	ctrlDir := filepath.Join(t.TempDir(), "ctrl_sessions")
	ctrlStore := session.NewStore(ctrlDir)
	baseTime := time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)

	ws1 := t.TempDir()
	sharedContent := strings.Repeat("S", 100)
	for idx, content := range []string{
		sharedContent,
		strings.Repeat("B", 60),
		strings.Repeat("C", 40),
		strings.Repeat("D", 50),
		strings.Repeat("E", 999), // 5th file must be excluded by 4-file quota!
	} {
		name := filepath.Join(ws1, "f"+string(rune('1'+idx))+".txt")
		if err := os.WriteFile(name, []byte(content), 0o600); err != nil {
			t.Fatalf("write ws1 file: %v", err)
		}
	}

	ws2 := t.TempDir()
	// Identical SHA-256 content as ws1/f1.txt -> must be hash-deduplicated (0 tokens billed)!
	if err := os.WriteFile(filepath.Join(ws2, "shared.txt"), []byte(sharedContent), 0o600); err != nil {
		t.Fatalf("write ws2 shared: %v", err)
	}
	if err := os.WriteFile(filepath.Join(ws2, "unique2.txt"), []byte(strings.Repeat("U", 80)), 0o600); err != nil {
		t.Fatalf("write ws2 unique: %v", err)
	}

	s1 := "20261209-100000-ctrl01"
	s2 := "20261209-100001-ctrl02"
	for _, item := range []struct {
		id      string
		workdir string
		created time.Time
	}{
		{s1, ws1, baseTime},
		{s2, ws2, baseTime.Add(time.Second)},
	} {
		meta := session.SessionMetadata{
			SchemaVersion:    1,
			ID:               item.id,
			CreatedAt:        item.created.Format(time.RFC3339Nano),
			Workdir:          item.workdir,
			Mode:             session.ModeRun,
			Provider:         "fake",
			Model:            "fake",
			CompletionPolicy: session.CompletionPolicyInteractive,
		}
		state := session.State{Status: session.StatusCompleted, Phase: "turn_decide", UpdatedAt: item.created.Add(10 * time.Minute).Format(time.RFC3339Nano)}
		if err := ctrlStore.Create(meta, state); err != nil {
			t.Fatalf("create %s: %v", item.id, err)
		}
	}

	appendMsgAt := func(store *session.Store, sid, role, text string, at time.Time, meta map[string]any) {
		m := session.NewMessage(role, text)
		m.CreatedAt = at.Format(time.RFC3339Nano)
		m.Meta = meta
		if err := store.AppendMessage(sid, m); err != nil {
			t.Fatalf("append msg: %v", err)
		}
	}

	// Interleaved timeline across s1 and s2:
	// t+0s: s1 initial prompt (300 chars -> excluded from mu_i)
	// t+10s: s2 initial prompt (300 chars -> first visit to s2, not a return switch)
	// t+20s: s1 assistant reply (600 chars) + human follow-up (60 chars) -> return #1 to s1!
	// t+30s: s2 assistant reply (300 chars) + human follow-up (30 chars) -> return #2 to s2!
	// t+40s: s1 internal harness reminder (ignored!) + final assistant reply (250 chars) -> return #3 to s1!
	appendMsgAt(ctrlStore, s1, "user", strings.Repeat("P", 300), baseTime.Add(0*time.Second), nil)
	appendMsgAt(ctrlStore, s2, "user", strings.Repeat("P", 300), baseTime.Add(10*time.Second), nil)
	appendMsgAt(ctrlStore, s1, "assistant", strings.Repeat("A", 600), baseTime.Add(20*time.Second), nil)
	appendMsgAt(ctrlStore, s1, "user", strings.Repeat("F", 60), baseTime.Add(21*time.Second), nil)
	appendMsgAt(ctrlStore, s2, "assistant", strings.Repeat("A", 300), baseTime.Add(30*time.Second), nil)
	appendMsgAt(ctrlStore, s2, "user", strings.Repeat("F", 30), baseTime.Add(31*time.Second), nil)
	appendMsgAt(ctrlStore, s1, "user", "Harness reminder: internal", baseTime.Add(39*time.Second), map[string]any{"source": "harness_reminder"})
	appendMsgAt(ctrlStore, s1, "assistant", strings.Repeat("Z", 250), baseTime.Add(40*time.Second), nil)

	if err := ctrlStore.SaveFileChanges(s1, []session.FileChange{
		{Path: "f1.txt", Writes: 1},
		{Path: "f2.txt", Writes: 1},
		{Path: "f3.txt", Writes: 1},
		{Path: "f4.txt", Writes: 1},
		{Path: "f5.txt", Writes: 1},
	}); err != nil {
		t.Fatalf("save s1 file changes: %v", err)
	}
	if err := ctrlStore.SaveFileChanges(s2, []session.FileChange{
		{Path: "shared.txt", Writes: 1},
		{Path: "unique2.txt", Writes: 1},
	}); err != nil {
		t.Fatalf("save s2 file changes: %v", err)
	}

	ctrlReport, err := ReplayAttentionDirectory(ctrlDir, AttentionReplayOptions{TokenCounter: charCounter})
	if err != nil {
		t.Fatalf("replay control: %v", err)
	}
	// Expected O_vis:
	// s1 messages = 600 + 250 = 850; s1 first 4 files = 100 + 60 + 40 + 50 = 250 (f5.txt skipped by 4-file quota!) -> 1100
	// s2 messages = 300; s2 files = shared.txt (0, hash-deduped!) + unique2.txt (80) = 80 -> 380
	// Total O_vis = 1480, Total mu = 60 + 30 = 90, n_sw = 3 return switches, W = 2.
	if ctrlReport.TotalFirstExposureTokens != 1480 {
		t.Fatalf("expected O_vis=1480, got %d (tasks=%#v)", ctrlReport.TotalFirstExposureTokens, ctrlReport.Tasks)
	}
	if ctrlReport.TotalBilledFiles != 5 || ctrlReport.TotalDeduplicatedFiles != 1 {
		t.Fatalf("expected 5 billed files and 1 deduplicated file, got billed=%d dedup=%d", ctrlReport.TotalBilledFiles, ctrlReport.TotalDeduplicatedFiles)
	}
	if ctrlReport.TotalFollowUpUserTokens != 90 {
		t.Fatalf("expected mu=90, got %d", ctrlReport.TotalFollowUpUserTokens)
	}
	if ctrlReport.SessionSwitches != 3 {
		t.Fatalf("expected n_sw=3 session-return switches, got %d", ctrlReport.SessionSwitches)
	}
	// Check Example A math: A_read = 1480/300, A_write = 90/30 = 3.0, A_recap = 3*(5/60) = 0.25
	wantCtrlA := (1480.0 / 300.0) + 3.0 + 0.25
	if math.Abs(ctrlReport.ExampleA.TotalMinutes-wantCtrlA) > 1e-9 {
		t.Fatalf("Example A total minutes mismatch: got %.9f want %.9f", ctrlReport.ExampleA.TotalMinutes, wantCtrlA)
	}
	wantCtrlE := 2.0 / wantCtrlA
	if math.Abs(ctrlReport.ExampleA.EfficiencyE-wantCtrlE) > 1e-9 {
		t.Fatalf("Example A efficiency E mismatch: got %.9f want %.9f", ctrlReport.ExampleA.EfficiencyE, wantCtrlE)
	}

	// Candidate coordinator arm: 1 persistent coordinator root session + 2 delegated child sessions.
	// Verbose child transcripts stay inside child sessions; coordinator presents concise consolidated report,
	// 0 human follow-ups, 0 session switches!
	candDir := filepath.Join(t.TempDir(), "cand_sessions")
	candStore := session.NewStore(candDir)
	coordID := "20261209-110000-coord0"
	candWS := t.TempDir()
	if err := os.WriteFile(filepath.Join(candWS, "deliverable.txt"), []byte(strings.Repeat("D", 120)), 0o600); err != nil {
		t.Fatalf("write cand deliverable: %v", err)
	}
	coordMeta := session.SessionMetadata{
		SchemaVersion:    1,
		ID:               coordID,
		CreatedAt:        baseTime.Format(time.RFC3339Nano),
		Workdir:          candWS,
		Mode:             session.ModeRun,
		Provider:         "fake",
		Model:            "m4",
		CompletionPolicy: session.CompletionPolicyInteractive,
	}
	if err := candStore.Create(coordMeta, session.State{Status: session.StatusCompleted, Phase: "turn_decide", UpdatedAt: baseTime.Add(5 * time.Minute).Format(time.RFC3339Nano)}); err != nil {
		t.Fatalf("create coord: %v", err)
	}
	appendMsgAt(candStore, coordID, "user", strings.Repeat("P", 600), baseTime, nil)
	appendMsgAt(candStore, coordID, "user", "<background-agent-results>{\"background_results\":[]}</background-agent-results>", baseTime.Add(20*time.Second), map[string]any{"source": "background_results"})
	appendMsgAt(candStore, coordID, "assistant", strings.Repeat("R", 480), baseTime.Add(30*time.Second), nil)

	// Child session with verbose internal exploration and coordinator agent_prompt steer (source="agent")
	childID := "20261209-110005-child1"
	childMeta := session.SessionMetadata{
		SchemaVersion:    1,
		ID:               childID,
		CreatedAt:        baseTime.Add(5 * time.Second).Format(time.RFC3339Nano),
		Workdir:          candWS,
		Mode:             session.ModeExec,
		Provider:         "fake",
		Model:            "flash",
		ParentSessionID:  coordID,
		RootSessionID:    coordID,
		Depth:            1,
		CompletionPolicy: session.CompletionPolicyAutonomous,
	}
	if err := candStore.Create(childMeta, session.State{Status: session.StatusCompleted, Phase: "turn_decide", UpdatedAt: baseTime.Add(25 * time.Minute).Format(time.RFC3339Nano)}); err != nil {
		t.Fatalf("create child: %v", err)
	}
	appendMsgAt(candStore, childID, "user", "delegated slice", baseTime.Add(5*time.Second), nil)
	appendMsgAt(candStore, childID, "assistant", strings.Repeat("V", 9000), baseTime.Add(10*time.Second), nil)
	appendMsgAt(candStore, childID, "user", "converge now", baseTime.Add(12*time.Second), map[string]any{"source": "agent"})
	if err := candStore.SaveFileChanges(childID, []session.FileChange{{Path: "deliverable.txt", Writes: 1}}); err != nil {
		t.Fatalf("save child file changes: %v", err)
	}

	acceptedTrue := true
	candReport, err := ReplayAttentionDirectory(candDir, AttentionReplayOptions{
		TokenCounter: charCounter,
		TaskOverrides: map[string]AttentionTaskOverride{
			coordID: {Accepted: &acceptedTrue, Weight: 2.0},
		},
	})
	if err != nil {
		t.Fatalf("replay candidate: %v", err)
	}
	if candReport.SessionSwitches != 0 || candReport.TotalFollowUpUserTokens != 0 {
		t.Fatalf("expected 0 switches and 0 human follow-up tokens in coordinator arm, got sw=%d mu=%d", candReport.SessionSwitches, candReport.TotalFollowUpUserTokens)
	}
	if candReport.TotalFirstExposureTokens != 600 {
		t.Fatalf("expected O_vis=600 (480 report + 120 deliverable, excluding 9000 internal child tokens), got %d", candReport.TotalFirstExposureTokens)
	}
	if math.Abs(candReport.ExampleA.OnTaskShareGamma-1.0) > 1e-9 {
		t.Fatalf("expected gamma=1.0 for 0 switches, got %.6f", candReport.ExampleA.OnTaskShareGamma)
	}

	cmp, err := CompareAttentionGrid(ctrlReport, candReport)
	if err != nil {
		t.Fatalf("compare grid: %v", err)
	}
	if len(cmp.Points) != 45 || !cmp.DirectionallyRobust || !(cmp.MaxAttentionRatio < 1.0) {
		t.Fatalf("expected directionally robust saving (<1.0) across all 45 points, got robust=%t min=%.4f max=%.4f", cmp.DirectionallyRobust, cmp.MinAttentionRatio, cmp.MaxAttentionRatio)
	}
}
