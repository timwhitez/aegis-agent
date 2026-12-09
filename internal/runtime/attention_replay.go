package runtime

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"os"
	"sort"
	"strings"
	"time"

	"aegis-agent/internal/fileutil"
	"aegis-agent/internal/session"
	"aegis-agent/internal/tools"
)

const (
	DefaultAttentionFileInspectionQuota = 4
	ExampleAReadingTokensPerMin         = 300.0
	ExampleAWritingTokensPerMin         = 30.0
	ExampleASwitchSeconds               = 5.0
)

var (
	DefaultAttentionReadingRatesTokPerMin = []float64{200, 300, 500}
	DefaultAttentionWritingRatesTokPerMin = []float64{20, 30, 60}
	DefaultAttentionSwitchCostsSec        = []float64{0, 5, 15, 30, 60}
)

type AttentionRatePoint struct {
	ReadingTokensPerMin float64 `json:"nu_r_tokens_per_min"`
	WritingTokensPerMin float64 `json:"nu_w_tokens_per_min"`
	SwitchSeconds       float64 `json:"r_bar_seconds"`
}

func (p AttentionRatePoint) IsExampleA() bool {
	return p.ReadingTokensPerMin == ExampleAReadingTokensPerMin &&
		p.WritingTokensPerMin == ExampleAWritingTokensPerMin &&
		p.SwitchSeconds == ExampleASwitchSeconds
}

func DefaultAttentionRateGrid() []AttentionRatePoint {
	points := make([]AttentionRatePoint, 0, len(DefaultAttentionReadingRatesTokPerMin)*len(DefaultAttentionWritingRatesTokPerMin)*len(DefaultAttentionSwitchCostsSec))
	for _, nuR := range DefaultAttentionReadingRatesTokPerMin {
		for _, nuW := range DefaultAttentionWritingRatesTokPerMin {
			for _, rSec := range DefaultAttentionSwitchCostsSec {
				points = append(points, AttentionRatePoint{
					ReadingTokensPerMin: nuR,
					WritingTokensPerMin: nuW,
					SwitchSeconds:       rSec,
				})
			}
		}
	}
	return points
}

type AttentionTaskOverride struct {
	Accepted       *bool
	Weight         float64
	InspectedFiles []string
}

type AttentionReplayOptions struct {
	LambdaWordsPerToken    float64
	PhiReadFraction        float64
	FileInspectionQuota    int
	CountAllSessionChanges bool
	RecapVisibleTokens     int
	TaskOverrides          map[string]AttentionTaskOverride
	TokenCounter           func(string) int
}

type AttentionTaskBreakdown struct {
	SessionID            string   `json:"session_id"`
	Accepted             bool     `json:"accepted"`
	Weight               float64  `json:"weight"`
	FirstExposureTokens  int      `json:"o_vis_tokens"`
	MessageVisibleTokens int      `json:"message_visible_tokens"`
	FileVisibleTokens    int      `json:"file_visible_tokens"`
	InitialPromptTokens  int      `json:"initial_prompt_tokens"`
	FollowUpUserTokens   int      `json:"mu_i_tokens"`
	InterventionCount    int      `json:"intervention_count"`
	BilledFiles          []string `json:"billed_files,omitempty"`
	DeduplicatedFiles    []string `json:"deduplicated_files,omitempty"`
}

type AttentionGridEvaluation struct {
	Rate             AttentionRatePoint `json:"rate"`
	ReadMinutes      float64            `json:"a_read_minutes"`
	WriteMinutes     float64            `json:"a_write_minutes"`
	OnTaskMinutes    float64            `json:"a_task_minutes"`
	RecapMinutes     float64            `json:"a_recap_minutes"`
	TotalMinutes     float64            `json:"a_total_minutes"`
	AcceptedWork     float64            `json:"w_accepted"`
	OnTaskShareGamma float64            `json:"gamma_on_task_share"`
	OnTaskReturnY    float64            `json:"y_on_task_return"`
	EfficiencyE      float64            `json:"e_work_per_min"`
	EfficiencyHourly float64            `json:"e_hr_work_per_hour"`
}

type AttentionReplayReport struct {
	TaskCount                int                       `json:"task_count"`
	AcceptedWork             float64                   `json:"w_accepted"`
	TotalFirstExposureTokens int                       `json:"total_o_vis_tokens"`
	TotalFollowUpUserTokens  int                       `json:"total_mu_tokens"`
	RecapVisibleTokens       int                       `json:"o_rec_tokens"`
	SessionSwitches          int                       `json:"n_sw_session_switches"`
	TotalSessionTransitions  int                       `json:"total_session_transitions"`
	TotalBilledFiles         int                       `json:"total_billed_files"`
	TotalDeduplicatedFiles   int                       `json:"total_deduplicated_files"`
	Tasks                    []AttentionTaskBreakdown  `json:"tasks"`
	ExampleA                 AttentionGridEvaluation   `json:"example_a"`
	Grid                     []AttentionGridEvaluation `json:"grid"`
}

type AttentionPointComparison struct {
	Rate           AttentionRatePoint `json:"rate"`
	ControlA       float64            `json:"control_a_minutes"`
	CandidateA     float64            `json:"candidate_a_minutes"`
	AttentionRatio float64            `json:"attention_ratio_cand_over_ctrl"`
	ControlE       float64            `json:"control_e"`
	CandidateE     float64            `json:"candidate_e"`
	GainRatioGAtt  float64            `json:"gain_ratio_g_att"`
	GainPercent    float64            `json:"gain_percent"`
}

type AttentionGridComparison struct {
	Points              []AttentionPointComparison `json:"points"`
	ExampleARatio       float64                    `json:"example_a_attention_ratio"`
	MinAttentionRatio   float64                    `json:"min_attention_ratio"`
	MaxAttentionRatio   float64                    `json:"max_attention_ratio"`
	DirectionallyRobust bool                       `json:"directionally_robust"`
}

type humanBoundaryEvent struct {
	sessionID string
	at        time.Time
	seq       int
}

func ReplayAttentionDirectory(sessionsDir string, opts AttentionReplayOptions) (AttentionReplayReport, error) {
	cleaned := strings.TrimSpace(sessionsDir)
	if cleaned == "" {
		return AttentionReplayReport{}, errors.New("sessions directory is required")
	}
	return ReplayAttentionStore(session.NewStore(cleaned), opts)
}

func ReplayAttentionStore(store *session.Store, opts AttentionReplayOptions) (AttentionReplayReport, error) {
	if store == nil {
		return AttentionReplayReport{}, errors.New("session store is required")
	}
	lambda := opts.LambdaWordsPerToken
	if lambda <= 0 {
		lambda = 1.0
	}
	phi := opts.PhiReadFraction
	if phi <= 0 {
		phi = 1.0
	}
	if phi > 1.0 {
		phi = 1.0
	}
	quota := opts.FileInspectionQuota
	if quota <= 0 {
		quota = DefaultAttentionFileInspectionQuota
	}
	countTokens := opts.TokenCounter
	if countTokens == nil {
		countTokens = session.EstimateTokensFromText
	}

	summaries, err := store.List(-1)
	if err != nil {
		return AttentionReplayReport{}, err
	}
	sort.Slice(summaries, func(i, j int) bool {
		if summaries[i].CreatedAt == summaries[j].CreatedAt {
			return summaries[i].ID < summaries[j].ID
		}
		return summaries[i].CreatedAt < summaries[j].CreatedAt
	})

	childrenByRoot := map[string][]session.SessionSummary{}
	var rootSummaries []session.SessionSummary
	for _, item := range summaries {
		if strings.TrimSpace(item.ParentSessionID) == "" {
			rootSummaries = append(rootSummaries, item)
			continue
		}
		rootID := firstNonEmpty(item.RootSessionID, item.ParentSessionID)
		childrenByRoot[rootID] = append(childrenByRoot[rootID], item)
	}

	seenFileHashes := map[string]struct{}{}
	var boundaryEvents []humanBoundaryEvent
	eventSeq := 0
	tasks := make([]AttentionTaskBreakdown, 0, len(rootSummaries))
	var totalOVis, totalMu, totalBilledFiles, totalDedupFiles int
	var totalAcceptedWork float64

	for _, root := range rootSummaries {
		meta, err := store.LoadMetadata(root.ID)
		if err != nil {
			return AttentionReplayReport{}, err
		}
		state, err := store.LoadState(root.ID)
		if err != nil {
			return AttentionReplayReport{}, err
		}
		messages, err := store.LoadMessages(root.ID)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return AttentionReplayReport{}, err
		}

		var msgVisTokens, initialPromptTokens, followUpTokens, interventions int
		seenHumanPrompts := 0
		lastAssistantText := ""

		for _, msg := range messages {
			eventSeq++
			msgTime := parseAttentionTime(msg.CreatedAt, meta.CreatedAt, eventSeq)
			switch msg.Role {
			case "user":
				if isInternalUserMessage(msg) {
					continue
				}
				boundaryEvents = append(boundaryEvents, humanBoundaryEvent{
					sessionID: root.ID,
					at:        msgTime,
					seq:       eventSeq,
				})
				toks := countTokens(msg.Text)
				seenHumanPrompts++
				if seenHumanPrompts == 1 {
					initialPromptTokens = toks
				} else {
					followUpTokens += toks
					interventions++
				}
			case "assistant":
				text := strings.TrimSpace(msg.Text)
				if text == "" {
					lastAssistantText = ""
					continue
				}
				lastAssistantText = text
				msgVisTokens += countTokens(text)
				boundaryEvents = append(boundaryEvents, humanBoundaryEvent{
					sessionID: root.ID,
					at:        msgTime,
					seq:       eventSeq,
				})
			case "tool":
				for _, res := range msg.ToolResults {
					if res.Name == "finish" && !res.IsError {
						display := strings.TrimSpace(res.DisplayOutput)
						if display != "" && display != lastAssistantText {
							msgVisTokens += countTokens(display)
							boundaryEvents = append(boundaryEvents, humanBoundaryEvent{
								sessionID: root.ID,
								at:        msgTime,
								seq:       eventSeq,
							})
						}
					}
				}
			}
		}

		for _, child := range childrenByRoot[root.ID] {
			childMsgs, loadErr := store.LoadMessages(child.ID)
			if loadErr != nil {
				continue
			}
			childPromptIdx := 0
			for _, msg := range childMsgs {
				if msg.Role != "user" || isInternalUserMessage(msg) {
					continue
				}
				childPromptIdx++
				if childPromptIdx == 1 {
					continue
				}
				source, _ := msg.Meta["source"].(string)
				if source == "agent" {
					continue
				}
				eventSeq++
				msgTime := parseAttentionTime(msg.CreatedAt, child.CreatedAt, eventSeq)
				boundaryEvents = append(boundaryEvents, humanBoundaryEvent{
					sessionID: child.ID,
					at:        msgTime,
					seq:       eventSeq,
				})
				followUpTokens += countTokens(msg.Text)
				interventions++
			}
		}

		override, hasOverride := opts.TaskOverrides[root.ID]
		candidateFiles := collectTaskCandidateFiles(store, meta, childrenByRoot[root.ID], override)
		inspectedCount := 0
		var fileVisTokens int
		var billedFiles, dedupFiles []string
		for _, candidate := range candidateFiles {
			if inspectedCount >= quota {
				break
			}
			content, hash, ok := readAndHashDeliverableFile(candidate.workdir, candidate.relPath)
			if !ok {
				continue
			}
			inspectedCount++
			if _, seen := seenFileHashes[hash]; seen {
				dedupFiles = append(dedupFiles, candidate.relPath)
				totalDedupFiles++
				continue
			}
			seenFileHashes[hash] = struct{}{}
			fileVisTokens += countTokens(string(content))
			billedFiles = append(billedFiles, candidate.relPath)
			totalBilledFiles++
		}

		accepted := state.Status == session.StatusCompleted
		if hasOverride && override.Accepted != nil {
			accepted = *override.Accepted
		}
		weight := 1.0
		if hasOverride && override.Weight > 0 {
			weight = override.Weight
		}
		if accepted {
			totalAcceptedWork += weight
		}

		oVis := msgVisTokens + fileVisTokens
		totalOVis += oVis
		totalMu += followUpTokens
		tasks = append(tasks, AttentionTaskBreakdown{
			SessionID:            root.ID,
			Accepted:             accepted,
			Weight:               weight,
			FirstExposureTokens:  oVis,
			MessageVisibleTokens: msgVisTokens,
			FileVisibleTokens:    fileVisTokens,
			InitialPromptTokens:  initialPromptTokens,
			FollowUpUserTokens:   followUpTokens,
			InterventionCount:    interventions,
			BilledFiles:          billedFiles,
			DeduplicatedFiles:    dedupFiles,
		})
	}

	returnSwitches, rawTransitions := countSessionSwitches(boundaryEvents)
	nSw := returnSwitches
	if opts.CountAllSessionChanges {
		nSw = rawTransitions
	}
	oRec := opts.RecapVisibleTokens
	if oRec < 0 {
		oRec = 0
	}

	gridPoints := DefaultAttentionRateGrid()
	evaluations := make([]AttentionGridEvaluation, 0, len(gridPoints))
	var exampleA AttentionGridEvaluation
	for _, pt := range gridPoints {
		eval := evaluateAttentionPoint(pt, lambda, phi, totalOVis, totalMu, oRec, nSw, totalAcceptedWork)
		evaluations = append(evaluations, eval)
		if pt.IsExampleA() {
			exampleA = eval
		}
	}

	return AttentionReplayReport{
		TaskCount:                len(tasks),
		AcceptedWork:             totalAcceptedWork,
		TotalFirstExposureTokens: totalOVis,
		TotalFollowUpUserTokens:  totalMu,
		RecapVisibleTokens:       oRec,
		SessionSwitches:          nSw,
		TotalSessionTransitions:  rawTransitions,
		TotalBilledFiles:         totalBilledFiles,
		TotalDeduplicatedFiles:   totalDedupFiles,
		Tasks:                    tasks,
		ExampleA:                 exampleA,
		Grid:                     evaluations,
	}, nil
}

func CompareAttentionGrid(control, candidate AttentionReplayReport) (AttentionGridComparison, error) {
	if len(control.Grid) == 0 || len(control.Grid) != len(candidate.Grid) {
		return AttentionGridComparison{}, fmt.Errorf("incompatible attention grids: control=%d candidate=%d", len(control.Grid), len(candidate.Grid))
	}
	points := make([]AttentionPointComparison, 0, len(control.Grid))
	minRatio := math.Inf(1)
	maxRatio := math.Inf(-1)
	exampleARatio := 0.0
	robust := true

	for i := range control.Grid {
		ctrl := control.Grid[i]
		cand := candidate.Grid[i]
		if ctrl.Rate != cand.Rate {
			return AttentionGridComparison{}, fmt.Errorf("grid rate mismatch at index %d: %#v vs %#v", i, ctrl.Rate, cand.Rate)
		}
		attRatio := 0.0
		if ctrl.TotalMinutes > 0 {
			attRatio = cand.TotalMinutes / ctrl.TotalMinutes
		}
		gAtt := 0.0
		gainPct := 0.0
		if ctrl.EfficiencyE > 0 {
			gAtt = cand.EfficiencyE / ctrl.EfficiencyE
			gainPct = (gAtt - 1.0) * 100.0
		}
		if attRatio < minRatio {
			minRatio = attRatio
		}
		if attRatio > maxRatio {
			maxRatio = attRatio
		}
		if !(attRatio < 1.0) {
			robust = false
		}
		if ctrl.Rate.IsExampleA() {
			exampleARatio = attRatio
		}
		points = append(points, AttentionPointComparison{
			Rate:           ctrl.Rate,
			ControlA:       ctrl.TotalMinutes,
			CandidateA:     cand.TotalMinutes,
			AttentionRatio: attRatio,
			ControlE:       ctrl.EfficiencyE,
			CandidateE:     cand.EfficiencyE,
			GainRatioGAtt:  gAtt,
			GainPercent:    gainPct,
		})
	}
	if math.IsInf(minRatio, 1) {
		minRatio = 0
	}
	if math.IsInf(maxRatio, -1) {
		maxRatio = 0
	}
	return AttentionGridComparison{
		Points:              points,
		ExampleARatio:       exampleARatio,
		MinAttentionRatio:   minRatio,
		MaxAttentionRatio:   maxRatio,
		DirectionallyRobust: robust,
	}, nil
}

func evaluateAttentionPoint(
	pt AttentionRatePoint,
	lambda float64,
	phi float64,
	totalOVis int,
	totalMu int,
	oRec int,
	nSw int,
	acceptedWork float64,
) AttentionGridEvaluation {
	aRead := phi * (lambda * float64(totalOVis)) / pt.ReadingTokensPerMin
	aWrite := (lambda * float64(totalMu)) / pt.WritingTokensPerMin
	aTask := aRead + aWrite
	rBarMinutes := pt.SwitchSeconds / 60.0
	aRecap := phi*(lambda*float64(oRec))/pt.ReadingTokensPerMin + float64(nSw)*rBarMinutes
	aTotal := aTask + aRecap

	gamma := 0.0
	if aTotal > 0 {
		gamma = 1.0 - (aRecap / aTotal)
	}
	y := 0.0
	if aTask > 0 {
		y = acceptedWork / aTask
	}
	e := 0.0
	if aTotal > 0 {
		e = acceptedWork / aTotal
	}
	return AttentionGridEvaluation{
		Rate:             pt,
		ReadMinutes:      aRead,
		WriteMinutes:     aWrite,
		OnTaskMinutes:    aTask,
		RecapMinutes:     aRecap,
		TotalMinutes:     aTotal,
		AcceptedWork:     acceptedWork,
		OnTaskShareGamma: gamma,
		OnTaskReturnY:    y,
		EfficiencyE:      e,
		EfficiencyHourly: 60.0 * e,
	}
}

type taskFileCandidate struct {
	workdir string
	relPath string
}

func collectTaskCandidateFiles(
	store *session.Store,
	rootMeta session.SessionMetadata,
	children []session.SessionSummary,
	override AttentionTaskOverride,
) []taskFileCandidate {
	type candidateEntry struct {
		relPath  string
		workdirs []string
	}
	rootWorkdir := strings.TrimSpace(firstNonEmpty(rootMeta.Workdir, rootMeta.RequestedWorkdir))
	seenIdx := map[string]int{}
	var entries []candidateEntry
	appendWorkdir := func(list []string, dir string) []string {
		dir = strings.TrimSpace(dir)
		if dir == "" {
			return list
		}
		for _, existing := range list {
			if existing == dir {
				return list
			}
		}
		return append(list, dir)
	}
	add := func(rel string, candidateWorkdirs ...string) {
		cleaned, ok := session.CleanRelativePath(rel)
		if !ok {
			return
		}
		idx, exists := seenIdx[cleaned]
		if !exists {
			var dirs []string
			dirs = appendWorkdir(dirs, rootWorkdir)
			for _, dir := range candidateWorkdirs {
				dirs = appendWorkdir(dirs, dir)
			}
			seenIdx[cleaned] = len(entries)
			entries = append(entries, candidateEntry{relPath: cleaned, workdirs: dirs})
			return
		}
		for _, dir := range candidateWorkdirs {
			entries[idx].workdirs = appendWorkdir(entries[idx].workdirs, dir)
		}
	}
	for _, rel := range override.InspectedFiles {
		add(rel, rootWorkdir)
	}
	if changes, err := store.LoadFileChanges(rootMeta.ID); err == nil {
		for _, ch := range changes {
			add(ch.Path, rootWorkdir)
		}
	}
	if artifacts, err := store.LoadArtifactTracker(rootMeta.ID); err == nil {
		for _, art := range artifacts {
			if art.Status.Present && art.Status.TouchedBySession {
				add(firstNonEmpty(art.DisplayPath, art.Path), rootWorkdir)
			}
		}
	}
	for _, child := range children {
		if report, err := store.LoadTaskReportOptional(child.ID); err == nil && report != nil {
			for _, rel := range report.TouchedWorkspacePaths {
				add(rel, child.Workdir)
			}
		}
		if changes, err := store.LoadFileChanges(child.ID); err == nil {
			for _, ch := range changes {
				add(ch.Path, child.Workdir)
			}
		}
	}
	out := make([]taskFileCandidate, 0, len(entries))
	for _, entry := range entries {
		chosenWorkdir := firstNonEmpty(entry.workdirs...)
		for _, dir := range entry.workdirs {
			if isReadableDeliverableFile(dir, entry.relPath) {
				chosenWorkdir = dir
				break
			}
		}
		out = append(out, taskFileCandidate{workdir: chosenWorkdir, relPath: entry.relPath})
	}
	return out
}

func isReadableDeliverableFile(workdir, relPath string) bool {
	if strings.TrimSpace(workdir) == "" {
		return false
	}
	resolved, err := tools.ResolveWorkspacePath(workdir, relPath)
	if err != nil {
		return false
	}
	_, _, err = fileutil.ReadRegularFileNoSymlink(resolved)
	return err == nil
}

func readAndHashDeliverableFile(workdir, relPath string) ([]byte, string, bool) {
	if strings.TrimSpace(workdir) == "" {
		return nil, "", false
	}
	resolved, err := tools.ResolveWorkspacePath(workdir, relPath)
	if err != nil {
		return nil, "", false
	}
	data, _, err := fileutil.ReadRegularFileNoSymlink(resolved)
	if err != nil {
		return nil, "", false
	}
	sum := sha256.Sum256(data)
	return data, hex.EncodeToString(sum[:]), true
}

func isInternalUserMessage(msg session.Message) bool {
	if msg.Meta != nil {
		source, _ := msg.Meta["source"].(string)
		switch source {
		case "harness_reminder", "background_results", "compaction_summary":
			return true
		}
	}
	trimmed := strings.TrimSpace(msg.Text)
	return strings.Contains(trimmed, "<background-agent-results>") && strings.Contains(trimmed, "</background-agent-results>")
}

func parseAttentionTime(primary, fallback string, seq int) time.Time {
	if t, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(primary)); err == nil {
		return t
	}
	if t, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(fallback)); err == nil {
		return t.Add(time.Duration(seq) * time.Microsecond)
	}
	return time.Unix(0, int64(seq)*int64(time.Microsecond)).UTC()
}

func countSessionSwitches(events []humanBoundaryEvent) (returnSwitches int, rawTransitions int) {
	if len(events) <= 1 {
		return 0, 0
	}
	sorted := append([]humanBoundaryEvent(nil), events...)
	sort.SliceStable(sorted, func(i, j int) bool {
		if sorted[i].at.Equal(sorted[j].at) {
			return sorted[i].seq < sorted[j].seq
		}
		return sorted[i].at.Before(sorted[j].at)
	})
	visited := map[string]bool{}
	current := ""
	for _, evt := range sorted {
		if evt.sessionID == "" {
			continue
		}
		if current == "" {
			current = evt.sessionID
			visited[current] = true
			continue
		}
		if evt.sessionID == current {
			continue
		}
		rawTransitions++
		if visited[evt.sessionID] {
			returnSwitches++
		}
		visited[evt.sessionID] = true
		current = evt.sessionID
	}
	return returnSwitches, rawTransitions
}
