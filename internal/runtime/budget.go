package runtime

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"aegis-agent/internal/config"
	"aegis-agent/internal/provider"
	"aegis-agent/internal/session"
)

type childBudgetDeadlineCause struct {
	reason string
}

func (c childBudgetDeadlineCause) Error() string {
	return c.reason
}

const childBudgetCheckpointFailureReason = "child_budget_active_runtime_checkpoint_failed"

type childBudgetCheckpointCause struct {
	err error
}

type childBudgetRunContextKey struct{}

func (c childBudgetCheckpointCause) Error() string {
	if c.err == nil {
		return childBudgetCheckpointFailureReason
	}
	return c.err.Error()
}

func (c childBudgetCheckpointCause) Unwrap() error {
	return c.err
}

type childBudgetRun struct {
	mu                 sync.Mutex
	engine             *Engine
	meta               session.SessionMetadata
	activeStartedAt    time.Time
	activeTimer        *time.Timer
	heartbeatTimer     *time.Timer
	heartbeatTTL       time.Duration
	active             bool
	accounted          bool
	absoluteTurn       int
	checkpointInterval time.Duration
	activeLeaseOwner   string
	checkpointStop     chan struct{}
	checkpointDone     chan struct{}
	checkpointStopOnce sync.Once
	checkpointCancel   context.CancelCauseFunc
	heartbeatCancel    context.CancelCauseFunc
	checkpointErr      error
}

func newEffectiveChildBudget(cfg *config.Config, source string, startTurn int, createdAt time.Time) *session.EffectiveBudget {
	if cfg == nil {
		return session.NewEffectiveBudget(source, 0, 0, 0, startTurn, createdAt)
	}
	policy := cfg.Runtime.ChildBudget
	maxTurns := policy.MaxTurnsPerAttempt
	if maxTurns <= 0 && policy.MaxTurns > 0 {
		maxTurns = policy.MaxTurns
	}
	maxActiveRuntimeSec := policy.MaxActiveRuntimeSec
	if maxActiveRuntimeSec <= 0 && policy.MaxWallClockSec > 0 {
		maxActiveRuntimeSec = policy.MaxWallClockSec
	}
	budget := session.NewEffectiveBudget(
		source,
		maxTurns,
		maxActiveRuntimeSec,
		policy.MaxElapsedSec,
		startTurn,
		createdAt,
	)
	budget.ActiveRuntimeCheckpointIntervalMS = int64(childBudgetActiveRuntimeCheckpointMS(cfg))
	if policy.MaxTokens > 0 || policy.MaxRequests > 0 || policy.LeaseTTLSec > 0 || policy.HeartbeatTTLMS > 0 {
		origSource := budget.Source
		_ = session.ApplyChildSubBudget(budget, session.ChildSubBudget{
			MaxTokens:      policy.MaxTokens,
			MaxRequests:    policy.MaxRequests,
			LeaseTTLSec:    policy.LeaseTTLSec,
			HeartbeatTTLMS: policy.HeartbeatTTLMS,
		}, startTurn, createdAt)
		if strings.TrimSpace(origSource) != "" {
			budget.Source = origSource
		}
	}
	return budget
}

type parentRemainingBudget struct {
	hasTokenLimit   bool
	remainingTokens int64
	hasRequestLimit bool
	remainingReqs   int
	hasLeaseLimit   bool
	remainingSec    int64
}

func computeParentRemainingBudget(
	parentMeta *session.SessionMetadata,
	goal *session.SessionGoal,
	coord *session.ParentCoordination,
	now time.Time,
) parentRemainingBudget {
	var out parentRemainingBudget
	if parentMeta == nil {
		return out
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	var coordAllocatedTokens, coordConsumedTokens int64
	var coordAllocatedReqs, coordConsumedReqs int
	if coord != nil {
		coordAllocatedTokens = coord.AllocatedChildTokens
		coordConsumedTokens = coord.ConsumedChildTokens
		coordAllocatedReqs = coord.AllocatedChildRequests
		coordConsumedReqs = coord.ConsumedChildRequests
	}
	if pb := parentMeta.EffectiveBudget; pb != nil {
		if pb.MaxTokens > 0 {
			usedTokens := pb.UsedTokens
			if coordConsumedTokens > usedTokens {
				usedTokens = coordConsumedTokens
			}
			rem := pb.MaxTokens - usedTokens - coordAllocatedTokens
			out.hasTokenLimit = true
			out.remainingTokens = rem
		}
		if pb.MaxRequests > 0 {
			usedReqs := pb.UsedRequests
			if coordConsumedReqs > usedReqs {
				usedReqs = coordConsumedReqs
			}
			rem := pb.MaxRequests - usedReqs - coordAllocatedReqs
			out.hasRequestLimit = true
			out.remainingReqs = rem
		}
		if deadline, ok := session.EffectiveBudgetLeaseDeadline(pb); ok {
			remSec := int64(deadline.Sub(now) / time.Second)
			out.hasLeaseLimit = true
			out.remainingSec = remSec
		} else if deadline, ok := session.EffectiveBudgetDeadline(pb); ok {
			remSec := int64(deadline.Sub(now) / time.Second)
			out.hasLeaseLimit = true
			out.remainingSec = remSec
		} else if pb.MaxActiveRuntimeMS > 0 {
			remSec := (pb.MaxActiveRuntimeMS - pb.UsedActiveRuntimeMS) / 1000
			out.hasLeaseLimit = true
			out.remainingSec = remSec
		}
	}
	if goal != nil {
		if goal.TokenBudget != nil && *goal.TokenBudget > 0 {
			goalRem := *goal.TokenBudget - goal.TokensUsed - coordAllocatedTokens - coordConsumedTokens
			if !out.hasTokenLimit || goalRem < out.remainingTokens {
				out.hasTokenLimit = true
				out.remainingTokens = goalRem
			}
		}
		if goal.TimeBudgetSeconds != nil && *goal.TimeBudgetSeconds > 0 {
			timeRem := *goal.TimeBudgetSeconds - goal.TimeUsedSeconds
			if !out.hasLeaseLimit || timeRem < out.remainingSec {
				out.hasLeaseLimit = true
				out.remainingSec = timeRem
			}
		}
	}
	return out
}

func inspectParentRemainingBudget(store *session.Store, parentMeta *session.SessionMetadata, now time.Time) (parentRemainingBudget, error) {
	if parentMeta == nil {
		return parentRemainingBudget{}, nil
	}
	var coordPtr *session.ParentCoordination
	var goalPtr *session.SessionGoal
	if store != nil {
		if coord, err := store.LoadParentCoordination(parentMeta.ID); err == nil {
			coordPtr = &coord
		}
		if goal, err := loadGoalOptional(store, parentMeta.ID); err == nil {
			goalPtr = goal
		}
	}
	return computeParentRemainingBudget(parentMeta, goalPtr, coordPtr, now), nil
}

func validateAndApplyChildSubBudget(
	cfg *config.Config,
	parentMeta *session.SessionMetadata,
	parentRem parentRemainingBudget,
	requested *session.ChildSubBudget,
	createdAt time.Time,
) (*session.EffectiveBudget, error) {
	if createdAt.IsZero() {
		createdAt = time.Now().UTC()
	}
	if requested != nil {
		if requested.MaxTokens < 0 || requested.MaxRequests < 0 || requested.LeaseTTLSec < 0 || requested.HeartbeatTTLMS < 0 || requested.MaxTurns < 0 {
			return nil, errors.New("child sub-budget limits must be non-negative")
		}
	}
	budget := newEffectiveChildBudget(cfg, session.BudgetSourceRuntimeChild, 0, createdAt)
	var effectiveSub session.ChildSubBudget
	if requested != nil {
		effectiveSub = *requested
	}
	hasExplicitSubBudget := requested != nil && (requested.MaxTokens > 0 || requested.MaxRequests > 0 || requested.LeaseTTLSec > 0 || requested.HeartbeatTTLMS > 0 || requested.MaxTurns > 0)
	parentHasSubBudget := parentMeta != nil && parentMeta.EffectiveBudget != nil && (parentMeta.EffectiveBudget.MaxTokens > 0 || parentMeta.EffectiveBudget.MaxRequests > 0 || parentMeta.EffectiveBudget.MaxLeaseTTLMS > 0)

	if hasExplicitSubBudget || parentHasSubBudget {
		if parentRem.hasTokenLimit {
			if effectiveSub.MaxTokens > 0 {
				if effectiveSub.MaxTokens >= parentRem.remainingTokens {
					return nil, fmt.Errorf("child sub-budget max_tokens (%d) must be a strict subset (< %d) of remaining parent token budget", effectiveSub.MaxTokens, parentRem.remainingTokens)
				}
			} else if parentHasSubBudget && parentMeta.EffectiveBudget.MaxTokens > 0 {
				if parentRem.remainingTokens <= 1 {
					return nil, fmt.Errorf("remaining parent token budget (%d) cannot allocate a strict child sub-budget", parentRem.remainingTokens)
				}
				effectiveSub.MaxTokens = parentRem.remainingTokens - 1
			}
		}
		if parentRem.hasRequestLimit {
			if effectiveSub.MaxRequests > 0 {
				if effectiveSub.MaxRequests >= parentRem.remainingReqs {
					return nil, fmt.Errorf("child sub-budget max_requests (%d) must be a strict subset (< %d) of remaining parent request budget", effectiveSub.MaxRequests, parentRem.remainingReqs)
				}
			} else if parentHasSubBudget && parentMeta.EffectiveBudget.MaxRequests > 0 {
				if parentRem.remainingReqs <= 1 {
					return nil, fmt.Errorf("remaining parent request budget (%d) cannot allocate a strict child sub-budget", parentRem.remainingReqs)
				}
				effectiveSub.MaxRequests = parentRem.remainingReqs - 1
			}
		}
		if parentRem.hasLeaseLimit && effectiveSub.LeaseTTLSec > 0 {
			if int64(effectiveSub.LeaseTTLSec) >= parentRem.remainingSec {
				return nil, fmt.Errorf("child sub-budget lease_ttl_sec (%d) must be a strict subset (< %ds) of remaining parent lease/time budget", effectiveSub.LeaseTTLSec, parentRem.remainingSec)
			}
		}
	}
	if effectiveSub != (session.ChildSubBudget{}) {
		if err := session.ApplyChildSubBudget(budget, effectiveSub, 0, createdAt); err != nil {
			return nil, err
		}
	}
	return budget, nil
}

func buildValidatedChildEffectiveBudget(
	store *session.Store,
	cfg *config.Config,
	parentMeta *session.SessionMetadata,
	requested *session.ChildSubBudget,
	createdAt time.Time,
) (*session.EffectiveBudget, error) {
	parentRem, err := inspectParentRemainingBudget(store, parentMeta, createdAt)
	if err != nil {
		return nil, err
	}
	return validateAndApplyChildSubBudget(cfg, parentMeta, parentRem, requested, createdAt)
}

// buildAndReserveChildEffectiveBudget validates < parentRem and atomically
// reserves AllocatedChildTokens / AllocatedChildRequests inside a single locked
// MutateParentCoordination transaction so concurrent child spawns/submissions
// cannot over-allocate a parent's remaining token or request budget.
func buildAndReserveChildEffectiveBudget(
	store *session.Store,
	cfg *config.Config,
	parentMeta *session.SessionMetadata,
	queueJobID string,
	childSessionID string,
	requested *session.ChildSubBudget,
	createdAt time.Time,
) (*session.EffectiveBudget, func() error, error) {
	noopRollback := func() error { return nil }
	if createdAt.IsZero() {
		createdAt = time.Now().UTC()
	}
	if store == nil || parentMeta == nil || strings.TrimSpace(parentMeta.ID) == "" {
		budget, err := buildValidatedChildEffectiveBudget(store, cfg, parentMeta, requested, createdAt)
		return budget, noopRollback, err
	}
	parentID := strings.TrimSpace(parentMeta.ID)
	key := session.ChildSubBudgetKey(queueJobID, childSessionID)

	// Fast path when neither parent limits nor child sub-budget caps require a
	// token/request reservation write in parent-coordination.json.
	prelimBudget, prelimErr := buildValidatedChildEffectiveBudget(store, cfg, parentMeta, requested, createdAt)
	if prelimErr == nil && prelimBudget != nil && prelimBudget.MaxTokens <= 0 && prelimBudget.MaxRequests <= 0 {
		goal, _ := loadGoalOptional(store, parentID)
		hasParentCap := (parentMeta.EffectiveBudget != nil && (parentMeta.EffectiveBudget.MaxTokens > 0 || parentMeta.EffectiveBudget.MaxRequests > 0 || parentMeta.EffectiveBudget.MaxLeaseTTLMS > 0)) ||
			(goal != nil && ((goal.TokenBudget != nil && *goal.TokenBudget > 0) || (goal.TimeBudgetSeconds != nil && *goal.TimeBudgetSeconds > 0)))
		if !hasParentCap {
			return prelimBudget, noopRollback, nil
		}
	}

	var built *session.EffectiveBudget
	var reserved bool
	_, _, err := store.MutateParentCoordination(parentID, func(coordination *session.ParentCoordination) error {
		built = nil
		reserved = false
		latestParent := *parentMeta
		if loaded, loadErr := store.LoadMetadata(parentID); loadErr == nil {
			latestParent = loaded
		}
		goal, _ := loadGoalOptional(store, parentID)
		parentRem := computeParentRemainingBudget(&latestParent, goal, coordination, createdAt)
		candidate, validateErr := validateAndApplyChildSubBudget(cfg, &latestParent, parentRem, requested, createdAt)
		if validateErr != nil {
			return validateErr
		}
		built = candidate
		if candidate.MaxTokens > 0 || candidate.MaxRequests > 0 {
			if coordination.ParentSessionID == "" {
				*coordination = newParentCoordination(parentID)
			}
			session.RecordChildSubBudgetReservation(coordination, key, candidate.MaxTokens, candidate.MaxRequests)
			reserved = true
		}
		return nil
	})
	if err != nil {
		return nil, noopRollback, err
	}
	if !reserved || key == "" {
		return built, noopRollback, nil
	}
	rollback := func() error {
		_, _, rbErr := store.MutateParentCoordination(parentID, func(coordination *session.ParentCoordination) error {
			if coordination.ParentSessionID == "" {
				return nil
			}
			session.RollbackChildSubBudgetReservation(coordination, key)
			return nil
		})
		return rbErr
	}
	return built, rollback, nil
}

func settleParentChildSubBudgetSpend(store *session.Store, parentSessionID, queueJobID, childSessionID string, childBudget *session.EffectiveBudget, releaseAllocated bool) error {
	if store == nil {
		return nil
	}
	return store.SettleParentChildSubBudget(parentSessionID, queueJobID, childSessionID, childBudget, releaseAllocated)
}

func childBudgetActiveRuntimeCheckpointMS(cfg *config.Config) int {
	value := config.DefaultChildBudgetActiveRuntimeCheckpointMS
	if cfg != nil && cfg.Runtime.ChildBudget.ActiveRuntimeCheckpointMS > 0 {
		value = cfg.Runtime.ChildBudget.ActiveRuntimeCheckpointMS
	}
	if value < config.MinChildBudgetActiveRuntimeCheckpointMS {
		return config.MinChildBudgetActiveRuntimeCheckpointMS
	}
	if value > config.MaxChildBudgetActiveRuntimeCheckpointMS {
		return config.MaxChildBudgetActiveRuntimeCheckpointMS
	}
	return value
}

func ensureChildEffectiveBudget(cfg *config.Config, meta *session.SessionMetadata, state session.State, source string) bool {
	if meta == nil || strings.TrimSpace(meta.ParentSessionID) == "" || meta.EffectiveBudget != nil {
		return false
	}
	createdAt, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(meta.CreatedAt))
	if err != nil {
		createdAt = time.Now().UTC()
	}
	startTurn := state.Turn
	if session.IsChildBudgetPauseReason(state.PauseReason) {
		startTurn = 0
	}
	meta.EffectiveBudget = newEffectiveChildBudget(cfg, source, startTurn, createdAt)
	if session.IsChildBudgetPauseReason(state.PauseReason) {
		switch state.PauseReason {
		case session.ChildBudgetTurnsExceededReason:
			session.RefreshEffectiveBudget(meta.EffectiveBudget, state.Turn)
		case session.ChildBudgetActiveRuntimeExceededReason, session.ChildBudgetLegacyWallClockExceededReason:
			if meta.EffectiveBudget.MaxActiveRuntimeMS > 0 {
				meta.EffectiveBudget.UsedActiveRuntimeMS = meta.EffectiveBudget.MaxActiveRuntimeMS
				meta.EffectiveBudget.TotalActiveRuntimeMS = meta.EffectiveBudget.MaxActiveRuntimeMS
			}
			session.RefreshEffectiveBudget(meta.EffectiveBudget, state.Turn)
		}
		meta.EffectiveBudget.Status = session.BudgetStatusExhausted
		meta.EffectiveBudget.LastReason = state.PauseReason
	}
	return true
}

func (e *Engine) beginChildBudgetRun(ctx context.Context, meta session.SessionMetadata, state session.State) (context.Context, context.CancelFunc, *childBudgetRun, error) {
	budget := session.CloneEffectiveBudget(meta.EffectiveBudget)
	if strings.TrimSpace(meta.ParentSessionID) == "" || !session.EffectiveBudgetEnabled(budget) {
		return ctx, func() {}, nil, nil
	}
	now := timeNow().UTC()
	checkpointMS := budget.ActiveRuntimeCheckpointIntervalMS
	if checkpointMS <= 0 {
		checkpointMS = int64(childBudgetActiveRuntimeCheckpointMS(e.cfg))
	}
	previousBudget := session.CloneEffectiveBudget(budget)
	previousCheckpointAt := budget.ActiveRuntimeCheckpointAt
	previousLeaseOwner := budget.ActiveRuntimeLeaseOwner
	recoveryChargeMS := int64(0)
	if budget.MaxActiveRuntimeMS > 0 && budget.ActiveRuntimeLeaseOpen {
		recoveryChargeMS = checkpointMS
		session.AddEffectiveBudgetRuntime(budget, time.Duration(recoveryChargeMS)*time.Millisecond, state.Turn)
		budget.ActiveRuntimeLastRecoveryMS = recoveryChargeMS
		budget.ActiveRuntimeLastRecoveryAt = now.Format(time.RFC3339Nano)
	}
	budget.ActiveRuntimeLeaseOpen = false
	budget.ActiveRuntimeLeaseOwner = ""
	budget.ActiveRuntimeCheckpointIntervalMS = checkpointMS
	activeLeaseOwner := ""
	checkpointInterval := time.Duration(0)
	if budget.MaxActiveRuntimeMS > 0 {
		activeLeaseOwner = fmt.Sprintf("%s:%d", meta.ID, now.UnixNano())
		checkpointInterval = time.Duration(checkpointMS) * time.Millisecond
		budget.ActiveRuntimeCheckpointAt = now.Format(time.RFC3339Nano)
		budget.ActiveRuntimeLeaseOpen = true
		budget.ActiveRuntimeLeaseOwner = activeLeaseOwner
	}
	heartbeatTTL := time.Duration(0)
	if budget.HeartbeatTTLMS > 0 {
		heartbeatTTL = time.Duration(budget.HeartbeatTTLMS) * time.Millisecond
		if !session.EffectiveBudgetHeartbeatExpired(budget, now) {
			budget.HeartbeatAt = now.Format(time.RFC3339Nano)
		}
		hbInterval := heartbeatTTL / 3
		if hbInterval < 25*time.Millisecond {
			hbInterval = 25 * time.Millisecond
		}
		if checkpointInterval <= 0 || hbInterval < checkpointInterval {
			checkpointInterval = hbInterval
		}
	}
	session.RefreshEffectiveBudget(budget, state.Turn)
	if err := persistEffectiveBudget(e.store, meta, budget); err != nil {
		return ctx, func() {}, nil, fmt.Errorf("start child active-runtime lease: %w", err)
	}
	if recoveryChargeMS > 0 {
		if err := e.appendEvent(meta.ID, "session.child_budget.active_runtime_recovered", "prepare", map[string]any{
			"recovery_charge_ms":          recoveryChargeMS,
			"checkpoint_interval_ms":      checkpointMS,
			"previous_checkpoint_at":      previousCheckpointAt,
			"previous_active_lease_owner": previousLeaseOwner,
		}); err != nil {
			if rollbackErr := persistEffectiveBudget(e.store, meta, previousBudget); rollbackErr != nil {
				return ctx, func() {}, nil, fmt.Errorf("record active-runtime recovery event failed with %v; restore effective budget: %w", err, rollbackErr)
			}
			return ctx, func() {}, nil, fmt.Errorf("record active-runtime recovery event: %w", err)
		}
	}
	run := &childBudgetRun{
		engine:             e,
		meta:               meta,
		activeStartedAt:    now,
		active:             true,
		absoluteTurn:       state.Turn,
		checkpointInterval: checkpointInterval,
		heartbeatTTL:       heartbeatTTL,
		activeLeaseOwner:   activeLeaseOwner,
	}
	session.RefreshEffectiveBudget(budget, state.Turn)
	runCtx := ctx
	deadlineCancel := func() {}
	if absolute, ok := session.EffectiveBudgetDeadline(budget); ok {
		runCtx, deadlineCancel = context.WithDeadlineCause(runCtx, absolute, childBudgetDeadlineCause{reason: session.ChildBudgetAbsoluteDeadlineExceededReason})
	}
	leaseCancel := func() {}
	if leaseDeadline, ok := session.EffectiveBudgetLeaseDeadline(budget); ok {
		runCtx, leaseCancel = context.WithDeadlineCause(runCtx, leaseDeadline, childBudgetDeadlineCause{reason: session.ChildBudgetLeaseExpiredReason})
	}
	var activeCancel context.CancelCauseFunc
	if budget.RemainingActiveRuntime != nil {
		runCtx, activeCancel = context.WithCancelCause(runCtx)
		remaining := time.Duration(*budget.RemainingActiveRuntime) * time.Millisecond
		run.activeTimer = time.AfterFunc(remaining, func() {
			activeCancel(childBudgetDeadlineCause{reason: session.ChildBudgetActiveRuntimeExceededReason})
		})
	}
	if heartbeatTTL > 0 {
		runCtx, run.heartbeatCancel = context.WithCancelCause(runCtx)
		run.heartbeatTimer = time.AfterFunc(heartbeatTTL, func() {
			run.heartbeatCancel(childBudgetDeadlineCause{reason: session.ChildBudgetHeartbeatExpiredReason})
		})
	}
	if checkpointInterval > 0 {
		runCtx, run.checkpointCancel = context.WithCancelCause(runCtx)
	}
	runCtx = context.WithValue(runCtx, childBudgetRunContextKey{}, run)
	stop := context.AfterFunc(runCtx, func() {
		var cause childBudgetDeadlineCause
		if errors.As(context.Cause(runCtx), &cause) {
			e.control.requestPauseWithReason(cause.reason)
		}
	})
	run.startCheckpointLoop(runCtx)
	return runCtx, func() {
		stop()
		run.stopCheckpointLoop()
		run.mu.Lock()
		if run.activeTimer != nil {
			run.activeTimer.Stop()
		}
		if run.heartbeatTimer != nil {
			run.heartbeatTimer.Stop()
		}
		run.mu.Unlock()
		if activeCancel != nil {
			activeCancel(context.Canceled)
		}
		if run.heartbeatCancel != nil {
			run.heartbeatCancel(context.Canceled)
		}
		if run.checkpointCancel != nil {
			run.checkpointCancel(context.Canceled)
		}
		leaseCancel()
		deadlineCancel()
	}, run, nil
}

func (r *childBudgetRun) startCheckpointLoop(ctx context.Context) {
	if r == nil || r.checkpointInterval <= 0 {
		return
	}
	r.checkpointStop = make(chan struct{})
	r.checkpointDone = make(chan struct{})
	go func() {
		defer close(r.checkpointDone)
		ticker := time.NewTicker(r.checkpointInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-r.checkpointStop:
				return
			case <-ticker.C:
				if err := r.checkpointActiveRuntime(); err != nil {
					return
				}
			}
		}
	}()
}

func (r *childBudgetRun) stopCheckpointLoop() {
	if r == nil || r.checkpointStop == nil {
		return
	}
	r.checkpointStopOnce.Do(func() { close(r.checkpointStop) })
	<-r.checkpointDone
}

func (r *childBudgetRun) setAbsoluteTurn(turn int) {
	if r == nil {
		return
	}
	r.mu.Lock()
	if turn > r.absoluteTurn {
		r.absoluteTurn = turn
	}
	r.mu.Unlock()
}

func (r *childBudgetRun) checkpointActiveRuntime() error {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	if r.accounted || !r.active {
		r.mu.Unlock()
		return nil
	}
	if r.engine != nil && r.engine.suppressChildBudgetHeartbeat && r.heartbeatTTL > 0 && r.meta.EffectiveBudget.MaxActiveRuntimeMS <= 0 {
		r.mu.Unlock()
		return nil
	}
	_, err := r.persistActiveRuntimeLocked(r.absoluteTurn, "", false)
	if err != nil {
		err = fmt.Errorf("persist child active-runtime checkpoint: %w", err)
		r.checkpointErr = err
	}
	cancel := r.checkpointCancel
	checkpointAt := r.activeStartedAt.UTC().Format(time.RFC3339Nano)
	r.mu.Unlock()
	if err != nil {
		r.engine.control.requestPauseWithReason(childBudgetCheckpointFailureReason)
		if cancel != nil {
			cancel(childBudgetCheckpointCause{err: err})
		}
		_ = r.engine.appendEvent(r.meta.ID, "session.child_budget.active_runtime_checkpoint_failed", "interrupt", map[string]any{
			"reason":                 childBudgetCheckpointFailureReason,
			"error":                  err.Error(),
			"checkpoint_interval_ms": r.checkpointInterval.Milliseconds(),
			"last_checkpoint_at":     checkpointAt,
		})
	}
	return err
}

func (e *Engine) accountChildSubBudgetTurn(meta *session.SessionMetadata, turn int, snapshot RequestBudgetSnapshot, result provider.TurnResult) (*session.EffectiveBudget, string, error) {
	if meta == nil || strings.TrimSpace(meta.ParentSessionID) == "" || meta.EffectiveBudget == nil {
		return nil, "", nil
	}
	if meta.EffectiveBudget.MaxTokens <= 0 && meta.EffectiveBudget.MaxRequests <= 0 && meta.EffectiveBudget.HeartbeatTTLMS <= 0 {
		return meta.EffectiveBudget, "", nil
	}
	latestMeta, err := e.store.LoadMetadata(meta.ID)
	if err != nil {
		return nil, "", err
	}
	budget := session.CloneEffectiveBudget(latestMeta.EffectiveBudget)
	if budget == nil {
		return nil, "", nil
	}
	turnTokens, known := result.Usage.TokenTotal()
	if !known || turnTokens <= 0 {
		estOut := session.EstimateTokensFromText(result.Text) + session.EstimateTokensFromText(result.Thinking)
		turnTokens = int64(snapshot.EstimatedInputTokens + estOut)
	}
	now := timeNow().UTC()
	if e.suppressChildBudgetHeartbeat {
		savedHB := budget.HeartbeatAt
		session.AddEffectiveBudgetUsage(budget, turnTokens, 1, turn, time.Time{})
		budget.HeartbeatAt = savedHB
	} else {
		session.AddEffectiveBudgetUsage(budget, turnTokens, 1, turn, now)
	}
	if err := persistEffectiveBudget(e.store, latestMeta, budget); err != nil {
		return nil, "", err
	}
	meta.EffectiveBudget = session.CloneEffectiveBudget(budget)
	return budget, session.EffectiveBudgetExceededReason(budget, turn, now), nil
}

func childBudgetReasonFromContext(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	var cause childBudgetDeadlineCause
	if errors.As(context.Cause(ctx), &cause) {
		return cause.reason
	}
	return ""
}

func childBudgetCheckpointErrorFromContext(ctx context.Context) error {
	if ctx == nil {
		return nil
	}
	var cause childBudgetCheckpointCause
	if errors.As(context.Cause(ctx), &cause) {
		if cause.err != nil {
			return cause.err
		}
		return errors.New(childBudgetCheckpointFailureReason)
	}
	return nil
}

func (r *childBudgetRun) checkpointFailure() error {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.checkpointErr
}

func isContextCancellation(ctx context.Context, err error) bool {
	if err == nil {
		return false
	}
	if ctx != nil && ctx.Err() != nil {
		return true
	}
	if errors.Is(err, context.Canceled) {
		return true
	}
	return false
}

func (r *childBudgetRun) finish(absoluteTurn int, exhaustedReason string) (*session.EffectiveBudget, error) {
	return r.settle(absoluteTurn, exhaustedReason, true)
}

func (r *childBudgetRun) settleBeforeTerminal(absoluteTurn int, exhaustedReason string) (*session.EffectiveBudget, error) {
	return r.settle(absoluteTurn, exhaustedReason, false)
}

func (r *childBudgetRun) settle(absoluteTurn int, exhaustedReason string, includeCheckpointFailure bool) (*session.EffectiveBudget, error) {
	if r == nil {
		return nil, nil
	}
	r.stopCheckpointLoop()
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.accounted {
		meta, err := r.engine.store.LoadMetadata(r.meta.ID)
		if err != nil {
			return nil, err
		}
		if includeCheckpointFailure {
			return session.CloneEffectiveBudget(meta.EffectiveBudget), r.checkpointErr
		}
		return session.CloneEffectiveBudget(meta.EffectiveBudget), nil
	}
	budget, err := r.persistActiveRuntimeLocked(absoluteTurn, exhaustedReason, true)
	if err != nil {
		if includeCheckpointFailure {
			return nil, errors.Join(r.checkpointErr, err)
		}
		return nil, err
	}
	if r.activeTimer != nil {
		r.activeTimer.Stop()
	}
	if r.heartbeatTimer != nil {
		r.heartbeatTimer.Stop()
	}
	r.accounted = true
	if includeCheckpointFailure {
		return session.CloneEffectiveBudget(budget), r.checkpointErr
	}
	return session.CloneEffectiveBudget(budget), nil
}

func childBudgetRunFromContext(ctx context.Context) *childBudgetRun {
	if ctx == nil {
		return nil
	}
	run, _ := ctx.Value(childBudgetRunContextKey{}).(*childBudgetRun)
	return run
}

func settleChildBudgetBeforeTerminal(ctx context.Context, absoluteTurn int) error {
	run := childBudgetRunFromContext(ctx)
	if run == nil {
		return nil
	}
	if _, err := run.settleBeforeTerminal(absoluteTurn, ""); err != nil {
		return err
	}
	return run.checkpointFailure()
}

func settleChildBudgetPersistenceBeforeFailure(ctx context.Context, absoluteTurn int) error {
	run := childBudgetRunFromContext(ctx)
	if run == nil {
		return nil
	}
	_, err := run.settleBeforeTerminal(absoluteTurn, "")
	return err
}

func (r *childBudgetRun) pauseActive(absoluteTurn int) (*session.EffectiveBudget, error) {
	if r == nil {
		return nil, nil
	}
	r.stopCheckpointLoop()
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.accounted || !r.active {
		meta, err := r.engine.store.LoadMetadata(r.meta.ID)
		if err != nil {
			return nil, err
		}
		return session.CloneEffectiveBudget(meta.EffectiveBudget), nil
	}
	budget, err := r.persistActiveRuntimeLocked(absoluteTurn, "", true)
	if err != nil {
		return nil, errors.Join(r.checkpointErr, err)
	}
	if r.activeTimer != nil {
		r.activeTimer.Stop()
	}
	if r.heartbeatTimer != nil {
		r.heartbeatTimer.Stop()
	}
	r.accounted = true
	return session.CloneEffectiveBudget(budget), r.checkpointErr
}

func (r *childBudgetRun) persistActiveRuntimeLocked(absoluteTurn int, exhaustedReason string, closeLease bool) (*session.EffectiveBudget, error) {
	meta, err := r.engine.store.LoadMetadata(r.meta.ID)
	if err != nil {
		return nil, err
	}
	budget := session.CloneEffectiveBudget(meta.EffectiveBudget)
	if budget == nil {
		return nil, errors.New("child effective budget disappeared during active run")
	}
	now := timeNow().UTC()
	if r.active {
		session.AddEffectiveBudgetRuntime(budget, now.Sub(r.activeStartedAt), absoluteTurn)
	}
	if r.checkpointInterval > 0 && budget.MaxActiveRuntimeMS > 0 {
		budget.ActiveRuntimeCheckpointIntervalMS = r.checkpointInterval.Milliseconds()
		budget.ActiveRuntimeCheckpointAt = now.Format(time.RFC3339Nano)
		budget.ActiveRuntimeLeaseOpen = !closeLease
		if closeLease {
			budget.ActiveRuntimeLeaseOwner = ""
		} else {
			budget.ActiveRuntimeLeaseOwner = r.activeLeaseOwner
		}
	}
	if r.heartbeatTTL > 0 && (r.engine == nil || !r.engine.suppressChildBudgetHeartbeat) {
		budget.HeartbeatAt = now.Format(time.RFC3339Nano)
		if !closeLease && r.heartbeatTimer != nil {
			r.heartbeatTimer.Reset(r.heartbeatTTL)
		}
	}
	if strings.TrimSpace(exhaustedReason) != "" {
		budget.Status = session.BudgetStatusExhausted
		budget.LastReason = exhaustedReason
	}
	if err := persistEffectiveBudget(r.engine.store, meta, budget); err != nil {
		return nil, err
	}
	r.activeStartedAt = now
	if closeLease {
		r.active = false
	}
	return budget, nil
}

func persistEffectiveBudget(store *session.Store, meta session.SessionMetadata, budget *session.EffectiveBudget) error {
	previous := session.CloneEffectiveBudget(meta.EffectiveBudget)
	meta.EffectiveBudget = session.CloneEffectiveBudget(budget)
	if err := store.SaveMetadata(meta.ID, meta); err != nil {
		return err
	}
	if strings.TrimSpace(meta.QueueJobID) == "" {
		return nil
	}
	if err := store.UpdateQueueJobEffectiveBudget(meta.QueueJobID, budget); err != nil {
		rollback := meta
		rollback.EffectiveBudget = previous
		return errors.Join(err, store.SaveMetadata(meta.ID, rollback))
	}
	return nil
}

func effectiveBudgetEventData(budget *session.EffectiveBudget) map[string]any {
	if budget == nil {
		return map[string]any{}
	}
	data := map[string]any{
		"policy_version":                        budget.PolicyVersion,
		"policy_source":                         budget.Source,
		"turn_scope":                            budget.TurnScope,
		"time_scope":                            budget.TimeScope,
		"max_turns_per_attempt":                 budget.MaxTurnsPerAttempt,
		"max_active_runtime_ms":                 budget.MaxActiveRuntimeMS,
		"absolute_deadline_at":                  budget.AbsoluteDeadlineAt,
		"max_tokens":                            budget.MaxTokens,
		"max_requests":                          budget.MaxRequests,
		"max_lease_ttl_ms":                      budget.MaxLeaseTTLMS,
		"lease_expires_at":                      budget.LeaseExpiresAt,
		"heartbeat_ttl_ms":                      budget.HeartbeatTTLMS,
		"heartbeat_at":                          budget.HeartbeatAt,
		"attempt":                               budget.Attempt,
		"attempt_start_turn":                    budget.AttemptStartTurn,
		"used_turns":                            budget.UsedTurns,
		"used_active_runtime_ms":                budget.UsedActiveRuntimeMS,
		"used_tokens":                           budget.UsedTokens,
		"used_requests":                         budget.UsedRequests,
		"total_used_turns":                      budget.TotalUsedTurns,
		"total_active_runtime_ms":               budget.TotalActiveRuntimeMS,
		"total_used_tokens":                     budget.TotalUsedTokens,
		"total_used_requests":                   budget.TotalUsedRequests,
		"overrun_turns":                         budget.OverrunTurns,
		"overrun_active_runtime_ms":             budget.OverrunActiveRuntimeMS,
		"overrun_tokens":                        budget.OverrunTokens,
		"overrun_requests":                      budget.OverrunRequests,
		"active_runtime_checkpoint_interval_ms": budget.ActiveRuntimeCheckpointIntervalMS,
		"active_runtime_checkpoint_at":          budget.ActiveRuntimeCheckpointAt,
		"active_runtime_lease_open":             budget.ActiveRuntimeLeaseOpen,
		"active_runtime_lease_owner":            budget.ActiveRuntimeLeaseOwner,
		"active_runtime_last_recovery_ms":       budget.ActiveRuntimeLastRecoveryMS,
		"active_runtime_last_recovery_at":       budget.ActiveRuntimeLastRecoveryAt,
		"budget_status":                         budget.Status,
		"last_reason":                           budget.LastReason,
		"updated_at":                            budget.UpdatedAt,
	}
	if budget.RemainingTurns != nil {
		data["remaining_turns"] = *budget.RemainingTurns
	}
	if budget.RemainingActiveRuntime != nil {
		data["remaining_active_runtime_ms"] = *budget.RemainingActiveRuntime
	}
	if budget.RemainingTokens != nil {
		data["remaining_tokens"] = *budget.RemainingTokens
	}
	if budget.RemainingRequests != nil {
		data["remaining_requests"] = *budget.RemainingRequests
	}
	return data
}
