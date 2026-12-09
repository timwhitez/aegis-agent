package session

import (
	"bufio"
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"aegis-agent/internal/events"
	"aegis-agent/internal/fileutil"
	"aegis-agent/internal/procutil"
	"golang.org/x/sys/unix"
)

type Store struct {
	root     string
	dirMode  fs.FileMode
	fileMode fs.FileMode
	mu       sync.Mutex
	// approvalScope is private to a synchronous WithApprovalLock callback.
	approvalScope *approvalScope
	// jsonlValidated tracks the byte offset through which this Store instance
	// has already validated append-only JSONL files. It is guarded by mu.
	jsonlValidated map[string]int64
	// eventIDs caches known event ids for events.jsonl files after validation.
	// It is guarded by mu and invalidated when an events log is rewritten.
	eventIDs map[string]map[string]struct{}

	// Set only by package tests to force deterministic Plan Mode artifact failures.
	beforePlanModeMarkdownWrite func(sessionID string, state PlanModeState) error
	// Instance-only seam for approval receipt durability failures.
	beforeApprovalReceiptCommit func(fileutil.AtomicCommitStage) error
	// Set only by package tests to force deterministic queue claim rename races.
	beforeQueueClaimRename func(from, to string, job QueueJob) error
	// Set only by package tests to force deterministic queue claim lease write failures.
	beforeQueueClaimLeaseWrite func(from, to string, job QueueJob) error
	// Set only by package tests to advance a job immediately before reaper CAS.
	beforeQueueReapCommit func(candidate, updated QueueJob)
	// Set once by package tests to advance canonical facts before a reader CAS.
	// Invoked without Store or claim locks; use a separate Store for writes.
	beforeQueueJobRepairCheck func(expected QueueJob, repaired *QueueJob)
	// Set only by package tests to publish or withhold state.json inside the
	// session-summary read window. Invoked without Store locks after a read
	// found no state.json and before the retry delay; attempt counts from 1.
	beforeSessionSummaryStateRetry func(sessionID string, attempt int)
}

type harnessReminderIndex struct {
	SchemaVersion int                          `json:"schema_version"`
	UpdatedAt     string                       `json:"updated_at,omitempty"`
	Entries       []harnessReminderIndexRecord `json:"entries,omitempty"`
}

type harnessReminderIndexRecord struct {
	Kind      string `json:"kind"`
	Signature string `json:"signature"`
	MessageID string `json:"message_id,omitempty"`
	CreatedAt string `json:"created_at,omitempty"`
}

const QueueRunningStaleAfter = 15 * time.Minute

const queueRunningStaleAfter = QueueRunningStaleAfter
const invalidStoreIDPathSegment = ".invalid-id"
const harnessReminderIndexSchemaVersion = 1
const sessionSummaryStateReadAttempts = 6
const sessionSummaryStateReadRetryDelay = 20 * time.Millisecond

var queueProcessStartedAt = time.Now().UTC().Format(time.RFC3339Nano)
var queueProcessStartID = fmt.Sprintf("%d:%s", os.Getpid(), queueProcessStartedAt)

// ErrQueueJobLeaseLost reports that a running queue job is no longer owned by
// this process, so its lease must not be refreshed or rewritten.
var ErrQueueJobLeaseLost = errors.New("queue job lease lost")

// ErrSessionExists reports that a session id is already in use, so creating it
// again would truncate the existing durable message/event log.
var ErrSessionExists = errors.New("session already exists")
var beforeChmodBestEffort func(path string, mode os.FileMode) error
var beforeOpenNoSymlink func(path string, flags int) error

func NewStore(root string) *Store {
	return NewStoreWithDirMode(root, 0o700)
}

func NewStoreWithDirMode(root string, dirMode fs.FileMode) *Store {
	dirMode = normalizeDirMode(dirMode)
	return &Store{
		root:           root,
		dirMode:        dirMode,
		fileMode:       deriveFileMode(dirMode),
		jsonlValidated: make(map[string]int64),
		eventIDs:       make(map[string]map[string]struct{}),
	}
}

func (s *Store) Root() string {
	return s.root
}

func (s *Store) EnsureRoot() error {
	return s.ensureDir(s.root)
}

func (s *Store) SessionDir(sessionID string) string {
	if validateStoreID("session", sessionID) != nil {
		return filepath.Join(s.root, invalidStoreIDPathSegment)
	}
	return filepath.Join(s.root, sessionID)
}

func (s *Store) sessionPath(sessionID string, parts ...string) (string, error) {
	if err := validateStoreID("session", sessionID); err != nil {
		return "", err
	}
	components := append([]string{s.root, sessionID}, parts...)
	return filepath.Join(components...), nil
}

func (s *Store) withFileLock(lockPath string, fn func() error) error {
	if err := s.ensureDir(filepath.Dir(lockPath)); err != nil {
		return err
	}
	file, err := openNoSymlink(lockPath, unix.O_CREAT|unix.O_RDWR, s.fileMode)
	if err != nil {
		return err
	}
	defer file.Close()
	if err := unix.Flock(int(file.Fd()), unix.LOCK_EX); err != nil {
		return err
	}
	defer func() {
		_ = unix.Flock(int(file.Fd()), unix.LOCK_UN)
	}()
	return fn()
}

// withExistingFileLock acquires a lock only when its parent fact directory
// already exists. Read paths use it so querying an unknown session cannot
// create a partial session tree as a side effect.
func (s *Store) withExistingFileLock(lockPath string, fn func() error) error {
	file, err := openNoSymlink(lockPath, unix.O_CREAT|unix.O_RDWR, s.fileMode)
	if err != nil {
		return err
	}
	defer file.Close()
	if err := unix.Flock(int(file.Fd()), unix.LOCK_EX); err != nil {
		return err
	}
	defer func() {
		_ = unix.Flock(int(file.Fd()), unix.LOCK_UN)
	}()
	return fn()
}

func (s *Store) withPrivateFileLock(lockPath string, fn func() error) error {
	parent := filepath.Dir(filepath.Clean(lockPath))
	if err := rejectSymlinkPathAncestors(parent); err != nil {
		return err
	}
	if err := fileutil.MkdirAllNoSymlink(parent, 0o700); err != nil {
		return err
	}
	if err := rejectSymlinkPathAncestors(parent); err != nil {
		return err
	}
	if err := fileutil.ChmodPathNoSymlink(parent, 0o700); err != nil {
		return err
	}
	file, err := openNoSymlink(lockPath, unix.O_CREAT|unix.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	defer file.Close()
	if err := file.Chmod(0o600); err != nil {
		return err
	}
	if err := unix.Flock(int(file.Fd()), unix.LOCK_EX); err != nil {
		return err
	}
	defer func() {
		_ = unix.Flock(int(file.Fd()), unix.LOCK_UN)
	}()
	return fn()
}

func (s *Store) Create(meta SessionMetadata, state State) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if err := validateSessionMetadata(meta, meta.ID); err != nil {
		return fmt.Errorf("validate session.json: %w", err)
	}
	if strings.TrimSpace(state.UpdatedAt) == "" {
		state.UpdatedAt = time.Now().UTC().Format(time.RFC3339Nano)
	}
	if err := validateState(state); err != nil {
		return fmt.Errorf("validate state.json: %w", err)
	}
	if err := s.EnsureRoot(); err != nil {
		return err
	}
	dir := s.SessionDir(meta.ID)
	claimable, exists, err := inspectPreSessionDirectory(dir)
	if err != nil {
		return err
	}
	if exists && !claimable {
		return fmt.Errorf("create session %s: %w", meta.ID, ErrSessionExists)
	}
	sessionMetaPath := filepath.Join(dir, "session.json")
	for _, path := range []string{
		dir,
		filepath.Join(dir, "control"),
		filepath.Join(dir, "tasks"),
		filepath.Join(dir, "artifacts"),
		filepath.Join(dir, "artifacts", "compactions"),
		filepath.Join(dir, "artifacts", "transcripts"),
		filepath.Join(dir, "checkpoints"),
	} {
		if err := s.ensureDir(path); err != nil {
			return err
		}
	}
	// Keep metadata no-replace as a second invariant inside the reserved dir.
	if err := s.writeJSONFileNoReplace(sessionMetaPath, meta); err != nil {
		if _, statErr := os.Lstat(sessionMetaPath); statErr == nil {
			return fmt.Errorf("create session %s: %w", meta.ID, ErrSessionExists)
		}
		return err
	}
	if err := s.writeJSONFile(filepath.Join(dir, "state.json"), state); err != nil {
		return err
	}
	for _, name := range []string{"messages.jsonl", "events.jsonl", "control/steer.jsonl", "control/background.jsonl"} {
		path := filepath.Join(dir, name)
		if err := s.writeBytesFile(path, nil); err != nil {
			return err
		}
	}
	return s.writeJSONFile(filepath.Join(dir, "todo.json"), []TodoItem{})
}

// inspectPreSessionDirectory permits only the control directory created by a
// cancellation request that arrived after queue claim but before child session
// creation. Every other pre-existing directory is ambiguous durable state and
// must not be adopted by Create.
func inspectPreSessionDirectory(dir string) (claimable, exists bool, err error) {
	info, err := os.Lstat(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return false, false, nil
	}
	if err != nil {
		return false, false, err
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return false, true, nil
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return false, true, err
	}
	if len(entries) != 1 || entries[0].Name() != "control" || !entries[0].IsDir() {
		return false, true, nil
	}
	controlEntries, err := os.ReadDir(filepath.Join(dir, "control"))
	if err != nil {
		return false, true, err
	}
	for _, entry := range controlEntries {
		if entry.IsDir() || entry.Type()&os.ModeSymlink != 0 {
			return false, true, nil
		}
		switch entry.Name() {
		case "cancel.json", "cancel.lock":
		default:
			// Atomic cancel writes briefly expose a no-symlink temp file before
			// the no-replace rename. A worker may begin session creation in that
			// window, so accept only this exact pre-session temp shape.
			if !strings.HasPrefix(entry.Name(), ".cancel.json.") || !strings.HasSuffix(entry.Name(), ".tmp") {
				return false, true, nil
			}
		}
	}
	return true, true, nil
}

func (s *Store) LoadMetadata(sessionID string) (SessionMetadata, error) {
	var meta SessionMetadata
	path, err := s.sessionPath(sessionID, "session.json")
	if err != nil {
		return meta, err
	}
	if err := readJSONFile(path, &meta); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return meta, err
		}
		return meta, fmt.Errorf("load session.json: %w", err)
	}
	if err := validateSessionMetadata(meta, sessionID); err != nil {
		return meta, fmt.Errorf("validate session.json: %w", err)
	}
	return meta, nil
}

func (s *Store) SaveMetadata(sessionID string, meta SessionMetadata) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	path, err := s.sessionPath(sessionID, "session.json")
	if err != nil {
		return err
	}
	if err := validateSessionMetadata(meta, sessionID); err != nil {
		return fmt.Errorf("validate session.json: %w", err)
	}
	return s.writeJSONFile(path, meta)
}

func (s *Store) LoadState(sessionID string) (State, error) {
	var state State
	path, err := s.sessionPath(sessionID, "state.json")
	if err != nil {
		return state, err
	}
	if err := readJSONFile(path, &state); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return state, err
		}
		return state, fmt.Errorf("load state.json: %w", err)
	}
	if err := validateState(state); err != nil {
		return state, fmt.Errorf("validate state.json: %w", err)
	}
	return state, nil
}

func (s *Store) SaveState(sessionID string, state State) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.saveStateLocked(sessionID, state)
}

func (s *Store) saveStateLocked(sessionID string, state State) error {
	path, err := s.sessionPath(sessionID, "state.json")
	if err != nil {
		return err
	}
	state.UpdatedAt = time.Now().UTC().Format(time.RFC3339Nano)
	lockPath, err := s.sessionPath(sessionID, "state.lock")
	if err != nil {
		return err
	}
	if count, ok, err := s.pendingSteerCountLocked(sessionID); err != nil {
		return err
	} else if ok {
		state.PendingSteerCount = count
	}
	if err := validateState(state); err != nil {
		return fmt.Errorf("validate state.json: %w", err)
	}
	return s.withFileLock(lockPath, func() error {
		var current State
		if err := readJSONFile(path, &current); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		if state.RunGeneration != current.RunGeneration {
			return errors.New("session run generation changed; refusing stale state update")
		}
		state.LoadedSkills = mergeLoadedSkills(current.LoadedSkills, state.LoadedSkills)
		if err := validateState(state); err != nil {
			return fmt.Errorf("validate state.json: %w", err)
		}
		return s.writeJSONFile(path, state)
	})
}

func (s *Store) pendingSteerCountLocked(sessionID string) (int, bool, error) {
	path, err := s.sessionPath(sessionID, "control", "steer.jsonl")
	if err != nil {
		return 0, false, err
	}
	lockPath, err := s.sessionPath(sessionID, "control", "steer.lock")
	if err != nil {
		return 0, false, err
	}
	var requests []SteerRequest
	err = s.withFileLock(lockPath, func() error {
		err := readJSONL(path, &requests)
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	})
	if err != nil {
		return 0, false, err
	}
	if requests == nil {
		return 0, false, nil
	}
	if err := validateSteerRequests(requests); err != nil {
		return 0, false, fmt.Errorf("validate steer.jsonl: %w", err)
	}
	return CountOpenSteerRequests(requests), true, nil
}

func mergeLoadedSkills(current, next []string) []string {
	if len(current) == 0 && len(next) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(current)+len(next))
	merged := make([]string, 0, len(current)+len(next))
	for _, value := range current {
		name := strings.TrimSpace(value)
		if name == "" {
			continue
		}
		if _, ok := seen[name]; ok {
			continue
		}
		seen[name] = struct{}{}
		merged = append(merged, name)
	}
	for _, value := range next {
		name := strings.TrimSpace(value)
		if name == "" {
			continue
		}
		if _, ok := seen[name]; ok {
			continue
		}
		seen[name] = struct{}{}
		merged = append(merged, name)
	}
	return merged
}

var ErrSessionNotResumable = errors.New("session is not resumable")

func (s *Store) ClaimSessionRun(sessionID string, allowedStatuses ...string) (State, error) {
	allowed := make(map[string]struct{}, len(allowedStatuses))
	for _, status := range allowedStatuses {
		allowed[status] = struct{}{}
	}
	path, err := s.sessionPath(sessionID, "state.json")
	if err != nil {
		return State{}, err
	}
	lockPath, err := s.sessionPath(sessionID, "control", "run.lock")
	if err != nil {
		return State{}, err
	}
	stateLockPath, err := s.sessionPath(sessionID, "state.lock")
	if err != nil {
		return State{}, err
	}
	var claimed State
	s.mu.Lock()
	defer s.mu.Unlock()
	err = s.withFileLock(lockPath, func() error {
		pendingSteerCount := 0
		if count, ok, err := s.pendingSteerCountLocked(sessionID); err != nil {
			return err
		} else if ok {
			pendingSteerCount = count
		}
		// state.json is also written through saveStateLocked under state.lock
		// (reaper, pause reclaim, ...). run.lock alone only serializes claimers,
		// so the read-check-write must additionally hold state.lock or a
		// concurrent SaveState can clobber the fresh running claim.
		return s.withFileLock(stateLockPath, func() error {
			if err := readJSONFile(path, &claimed); err != nil {
				return err
			}
			if err := validateState(claimed); err != nil {
				return fmt.Errorf("validate state.json: %w", err)
			}
			if _, ok := allowed[claimed.Status]; !ok {
				return ErrSessionNotResumable
			}
			claimed.Status = StatusRunning
			claimed.Phase = "prepare"
			claimed.PendingSteerCount = pendingSteerCount
			claimed.PauseReason = ""
			claimed.ProviderAutoResumeCount = 0
			claimed.UpdatedAt = time.Now().UTC().Format(time.RFC3339Nano)
			claimed.RunGeneration = "run_" + rand.Text()
			if err := validateState(claimed); err != nil {
				return fmt.Errorf("validate state.json: %w", err)
			}
			return s.writeJSONFile(path, claimed)
		})
	})
	if err != nil {
		return State{}, err
	}
	return claimed, nil
}

func (s *Store) RequestSessionCancel(sessionID, parentSessionID, queueJobID, reason string) (CancelRequest, bool, error) {
	if err := validateStoreID("session", sessionID); err != nil {
		return CancelRequest{}, false, err
	}
	if err := validateStoreID("parent session", parentSessionID); err != nil {
		return CancelRequest{}, false, err
	}
	if strings.TrimSpace(queueJobID) != "" {
		if err := validateStoreID("queue job", queueJobID); err != nil {
			return CancelRequest{}, false, err
		}
	}
	if strings.TrimSpace(reason) == "" {
		reason = QueueStopReasonAgentStop
	}
	path, err := s.sessionPath(sessionID, "control", "cancel.json")
	if err != nil {
		return CancelRequest{}, false, err
	}
	lockPath, err := s.sessionPath(sessionID, "control", "cancel.lock")
	if err != nil {
		return CancelRequest{}, false, err
	}
	var request CancelRequest
	created := false
	s.mu.Lock()
	defer s.mu.Unlock()
	err = s.withFileLock(lockPath, func() error {
		var existing CancelRequest
		if readErr := readJSONFile(path, &existing); readErr == nil {
			if err := validateCancelRequest(existing, sessionID); err != nil {
				return fmt.Errorf("validate cancel.json: %w", err)
			}
			if existing.ParentSessionID != parentSessionID {
				return fmt.Errorf("existing cancel request belongs to parent session %s", existing.ParentSessionID)
			}
			request = existing
			return nil
		} else if !errors.Is(readErr, os.ErrNotExist) {
			return readErr
		}
		now := time.Now().UTC().Format(time.RFC3339Nano)
		request = CancelRequest{
			SchemaVersion:   1,
			ID:              newRecordID("cancel"),
			SessionID:       sessionID,
			ParentSessionID: parentSessionID,
			QueueJobID:      strings.TrimSpace(queueJobID),
			Reason:          reason,
			Status:          CancelRequestStatusRequested,
			RequestedAt:     now,
		}
		if err := validateCancelRequest(request, sessionID); err != nil {
			return err
		}
		created = true
		return s.writeJSONFile(path, request)
	})
	return request, created, err
}

func (s *Store) LoadSessionCancel(sessionID string) (CancelRequest, error) {
	var request CancelRequest
	path, err := s.sessionPath(sessionID, "control", "cancel.json")
	if err != nil {
		return request, err
	}
	if err := readJSONFile(path, &request); err != nil {
		return request, err
	}
	if err := validateCancelRequest(request, sessionID); err != nil {
		return request, fmt.Errorf("validate cancel.json: %w", err)
	}
	return request, nil
}

func (s *Store) MarkSessionCancelApplied(sessionID, requestID string) (CancelRequest, error) {
	path, err := s.sessionPath(sessionID, "control", "cancel.json")
	if err != nil {
		return CancelRequest{}, err
	}
	lockPath, err := s.sessionPath(sessionID, "control", "cancel.lock")
	if err != nil {
		return CancelRequest{}, err
	}
	var request CancelRequest
	s.mu.Lock()
	defer s.mu.Unlock()
	err = s.withFileLock(lockPath, func() error {
		if err := readJSONFile(path, &request); err != nil {
			return err
		}
		if request.ID != strings.TrimSpace(requestID) {
			return fmt.Errorf("cancel request id mismatch: got %q, want %q", request.ID, strings.TrimSpace(requestID))
		}
		if request.Status == CancelRequestStatusApplied {
			return nil
		}
		request.Status = CancelRequestStatusApplied
		request.AppliedAt = time.Now().UTC().Format(time.RFC3339Nano)
		if err := validateCancelRequest(request, sessionID); err != nil {
			return err
		}
		return s.writeJSONFile(path, request)
	})
	return request, err
}

func (s *Store) AppendMessage(sessionID string, message Message) error {
	if err := validateMessages([]Message{message}); err != nil {
		return fmt.Errorf("validate messages.jsonl: %w", err)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	path, err := s.sessionPath(sessionID, "messages.jsonl")
	if err != nil {
		return err
	}
	if _, err := appendJSONLRecordsChecked(s, path, []Message{message}, validateMessage, nil); err != nil {
		return fmt.Errorf("load messages %s: validate messages.jsonl: %w", path, err)
	}
	return nil
}

func (s *Store) RemoveLastMessageIfID(sessionID, messageID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	path, err := s.sessionPath(sessionID, "messages.jsonl")
	if err != nil {
		return err
	}
	var messages []Message
	if err := readJSONL(path, &messages); err != nil {
		return err
	}
	if err := validateMessages(messages); err != nil {
		return fmt.Errorf("validate messages.jsonl: %w", err)
	}
	if len(messages) == 0 || messages[len(messages)-1].ID != messageID {
		return fmt.Errorf("cannot roll back message %s: last message changed", messageID)
	}
	return s.writeJSONL(path, messages[:len(messages)-1])
}

func (s *Store) LoadMessages(sessionID string) ([]Message, error) {
	path, err := s.sessionPath(sessionID, "messages.jsonl")
	if err != nil {
		return nil, err
	}
	var out []Message
	err = readJSONL(path, &out)
	if err != nil {
		return nil, err
	}
	if err := validateMessages(out); err != nil {
		return nil, fmt.Errorf("validate messages.jsonl: %w", err)
	}
	return out, nil
}

func (s *Store) LoadMessagesTail(sessionID string, limit int) ([]Message, bool, error) {
	path, err := s.sessionPath(sessionID, "messages.jsonl")
	if err != nil {
		return nil, false, err
	}
	out, hasMore, err := readJSONLTail(path, limit, func(message Message) error {
		return validateMessage(message)
	})
	if err != nil {
		return nil, false, err
	}
	return out, hasMore, nil
}

func (s *Store) LoadMessagesBefore(sessionID, beforeID string, limit int) ([]Message, bool, error) {
	path, err := s.sessionPath(sessionID, "messages.jsonl")
	if err != nil {
		return nil, false, err
	}
	out, hasMore, err := readJSONLBefore(path, beforeID, limit, func(message Message) string {
		return message.ID
	}, func(message Message) error {
		return validateMessage(message)
	})
	if err != nil {
		return nil, false, err
	}
	return out, hasMore, nil
}

func (s *Store) VisitMessages(sessionID string, visit func(Message) error) error {
	path, err := s.sessionPath(sessionID, "messages.jsonl")
	if err != nil {
		return err
	}
	return readJSONLVisit(path, func(message Message) error {
		if err := validateMessage(message); err != nil {
			return err
		}
		return visit(message)
	})
}

func (s *Store) HarnessReminderRecorded(sessionID, kind, signature string) (bool, error) {
	kind = strings.TrimSpace(kind)
	signature = strings.TrimSpace(signature)
	if kind == "" || signature == "" {
		return false, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	index, _, exists, err := s.loadHarnessReminderIndexLocked(sessionID)
	if err != nil {
		return false, err
	}
	if !exists {
		return false, nil
	}
	return harnessReminderIndexHas(index, kind, signature), nil
}

func (s *Store) RecordHarnessReminder(sessionID, kind, signature, messageID string) error {
	kind = strings.TrimSpace(kind)
	signature = strings.TrimSpace(signature)
	if kind == "" || signature == "" {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	index, path, _, err := s.loadHarnessReminderIndexLocked(sessionID)
	if err != nil {
		return err
	}
	now := time.Now().UTC().Format(time.RFC3339Nano)
	if index.SchemaVersion == 0 {
		index.SchemaVersion = harnessReminderIndexSchemaVersion
	}
	if !harnessReminderIndexHas(index, kind, signature) {
		index.Entries = append(index.Entries, harnessReminderIndexRecord{
			Kind:      kind,
			Signature: signature,
			MessageID: strings.TrimSpace(messageID),
			CreatedAt: now,
		})
	}
	index.UpdatedAt = now
	return s.writeJSONFile(path, index)
}

func (s *Store) LoadEvents(sessionID string) ([]events.Event, error) {
	path, err := s.sessionPath(sessionID, "events.jsonl")
	if err != nil {
		return nil, err
	}
	var out []events.Event
	err = readJSONL(path, &out)
	if errors.Is(err, os.ErrNotExist) {
		return []events.Event{}, nil
	}
	if err != nil {
		return nil, err
	}
	if err := validateEvents(sessionID, out); err != nil {
		return nil, fmt.Errorf("validate events.jsonl: %w", err)
	}
	return out, nil
}

// VisitEvents streams the canonical events.jsonl up to a stable append
// boundary. It preserves the same validation and missing-file semantics as
// LoadEvents without materializing the complete event history.
func (s *Store) VisitEvents(sessionID string, visit func(events.Event) error) error {
	return s.visitEvents(sessionID, visit, false)
}

// exactNumbers preserves int64 token counts for the derived ContextReport.
func (s *Store) visitEvents(sessionID string, visit func(events.Event) error, exactNumbers bool) error {
	path, err := s.sessionPath(sessionID, "events.jsonl")
	if err != nil {
		return err
	}
	seen := map[string]struct{}{}
	err = readJSONLVisit(path, func(raw json.RawMessage) error {
		var event events.Event
		decoder := json.NewDecoder(bytes.NewReader(raw))
		if exactNumbers {
			decoder.UseNumber()
		}
		if err := decoder.Decode(&event); err != nil {
			return err
		}
		if err := validateEvent(sessionID, event); err != nil {
			return err
		}
		if _, exists := seen[event.ID]; exists {
			return fmt.Errorf("duplicate event id: %s", event.ID)
		}
		seen[event.ID] = struct{}{}
		return visit(event)
	})
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

func (s *Store) LoadEventsTail(sessionID string, limit int) ([]events.Event, bool, error) {
	path, err := s.sessionPath(sessionID, "events.jsonl")
	if err != nil {
		return nil, false, err
	}
	seen := map[string]struct{}{}
	out, hasMore, err := readJSONLTail(path, limit, func(event events.Event) error {
		if err := validateEvent(sessionID, event); err != nil {
			return err
		}
		if _, exists := seen[event.ID]; exists {
			return fmt.Errorf("duplicate event id: %s", event.ID)
		}
		seen[event.ID] = struct{}{}
		return nil
	})
	if errors.Is(err, os.ErrNotExist) {
		return []events.Event{}, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	return out, hasMore, nil
}

func (s *Store) LoadContract(sessionID string) (SessionContract, error) {
	var contract SessionContract
	path, err := s.sessionPath(sessionID, "contract.json")
	if err != nil {
		return contract, err
	}
	if err := readJSONFile(path, &contract); err != nil {
		return contract, err
	}
	if err := validateSessionContract(contract); err != nil {
		return contract, fmt.Errorf("validate contract.json: %w", err)
	}
	return contract, nil
}

func (s *Store) SaveContract(sessionID string, contract SessionContract) error {
	if err := validateSessionContract(contract); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	path, err := s.sessionPath(sessionID, "contract.json")
	if err != nil {
		return err
	}
	return s.writeJSONFile(path, contract)
}

func (s *Store) AppendContractHistory(sessionID string, contract SessionContract) error {
	if err := validateSessionContract(contract); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	path, err := s.sessionPath(sessionID, "artifacts", "contract-history.jsonl")
	if err != nil {
		return err
	}
	var current []SessionContract
	if err := readJSONL(path, &current); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("load contract history %s: %w", path, err)
	}
	current = append(current, contract)
	if err := validateContractHistory(current); err != nil {
		return fmt.Errorf("validate contract-history.jsonl: %w", err)
	}
	if err := s.appendJSONL(path, contract); err != nil {
		return fmt.Errorf("append contract history %s: %w", path, err)
	}
	return nil
}

type ContractRefreshSnapshot struct {
	Contract           SessionContract
	HasContract        bool
	ArtifactTracker    []RequiredArtifact
	HasArtifactTracker bool
	ContractHistory    []SessionContract
	HasContractHistory bool
}

func (s *Store) SnapshotContractRefresh(sessionID string) (ContractRefreshSnapshot, error) {
	var snapshot ContractRefreshSnapshot
	contractPath, err := s.sessionPath(sessionID, "contract.json")
	if err != nil {
		return snapshot, err
	}
	trackerPath, err := s.sessionPath(sessionID, "artifact-tracker.json")
	if err != nil {
		return snapshot, err
	}
	historyPath, err := s.sessionPath(sessionID, "artifacts", "contract-history.jsonl")
	if err != nil {
		return snapshot, err
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if err := readJSONFile(contractPath, &snapshot.Contract); err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			return snapshot, fmt.Errorf("load contract snapshot %s: %w", contractPath, err)
		}
	} else if err := validateSessionContract(snapshot.Contract); err != nil {
		return snapshot, fmt.Errorf("validate contract snapshot %s: %w", contractPath, err)
	} else {
		snapshot.HasContract = true
	}
	if err := readJSONFile(trackerPath, &snapshot.ArtifactTracker); err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			return snapshot, fmt.Errorf("load artifact tracker snapshot %s: %w", trackerPath, err)
		}
	} else if err := validateRequiredArtifacts(snapshot.ArtifactTracker); err != nil {
		return snapshot, fmt.Errorf("validate artifact tracker snapshot %s: %w", trackerPath, err)
	} else {
		snapshot.HasArtifactTracker = true
	}
	if err := readJSONL(historyPath, &snapshot.ContractHistory); err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			return snapshot, fmt.Errorf("load contract history snapshot %s: %w", historyPath, err)
		}
	} else if err := validateContractHistory(snapshot.ContractHistory); err != nil {
		return snapshot, fmt.Errorf("validate contract history snapshot %s: %w", historyPath, err)
	} else {
		snapshot.HasContractHistory = true
	}
	return snapshot, nil
}

func (s *Store) RestoreContractRefreshSnapshot(sessionID string, snapshot ContractRefreshSnapshot) error {
	contractPath, err := s.sessionPath(sessionID, "contract.json")
	if err != nil {
		return err
	}
	trackerPath, err := s.sessionPath(sessionID, "artifact-tracker.json")
	if err != nil {
		return err
	}
	historyPath, err := s.sessionPath(sessionID, "artifacts", "contract-history.jsonl")
	if err != nil {
		return err
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if snapshot.HasContract {
		if err := s.writeJSONFile(contractPath, snapshot.Contract); err != nil {
			return err
		}
	} else if err := fileutil.RemoveFileNoSymlink(contractPath); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if snapshot.HasArtifactTracker {
		if err := s.writeJSONFile(trackerPath, snapshot.ArtifactTracker); err != nil {
			return err
		}
	} else if err := fileutil.RemoveFileNoSymlink(trackerPath); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if snapshot.HasContractHistory {
		if err := s.writeContractHistoryLocked(historyPath, snapshot.ContractHistory); err != nil {
			return err
		}
	} else if err := fileutil.RemoveFileNoSymlink(historyPath); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

func (s *Store) LoadContractHistory(sessionID string) ([]SessionContract, error) {
	path, err := s.sessionPath(sessionID, "artifacts", "contract-history.jsonl")
	if err != nil {
		return nil, err
	}
	var out []SessionContract
	err = readJSONL(path, &out)
	if errors.Is(err, os.ErrNotExist) {
		return []SessionContract{}, nil
	}
	if err != nil {
		return nil, err
	}
	if err := validateContractHistory(out); err != nil {
		return nil, err
	}
	return out, nil
}

func (s *Store) writeContractHistoryLocked(path string, contracts []SessionContract) error {
	if err := validateContractHistory(contracts); err != nil {
		return err
	}
	var data bytes.Buffer
	enc := json.NewEncoder(&data)
	for _, contract := range contracts {
		if err := enc.Encode(contract); err != nil {
			return err
		}
	}
	if err := s.ensureDir(filepath.Dir(path)); err != nil {
		return err
	}
	return fileutil.AtomicWriteFileNoSymlink(path, data.Bytes(), s.fileMode)
}

func (s *Store) LoadArtifactTracker(sessionID string) ([]RequiredArtifact, error) {
	var artifacts []RequiredArtifact
	path, err := s.sessionPath(sessionID, "artifact-tracker.json")
	if err != nil {
		return nil, err
	}
	err = readJSONFile(path, &artifacts)
	if errors.Is(err, os.ErrNotExist) {
		return []RequiredArtifact{}, nil
	}
	if err != nil {
		return nil, err
	}
	if err := validateRequiredArtifacts(artifacts); err != nil {
		return nil, fmt.Errorf("validate artifact-tracker.json: %w", err)
	}
	return artifacts, nil
}

func (s *Store) SaveArtifactTracker(sessionID string, artifacts []RequiredArtifact) error {
	if err := validateRequiredArtifacts(artifacts); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	path, err := s.sessionPath(sessionID, "artifact-tracker.json")
	if err != nil {
		return err
	}
	if err := s.writeJSONFile(path, artifacts); err != nil {
		return fmt.Errorf("save artifact tracker %s: %w", path, err)
	}
	return nil
}

func (s *Store) AppendProviderAttempt(sessionID string, attempt ProviderAttempt) error {
	if err := validateProviderAttempt(attempt); err != nil {
		return fmt.Errorf("validate provider-attempts.jsonl: %w", err)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	path, err := s.sessionPath(sessionID, "provider-attempts.jsonl")
	if err != nil {
		return err
	}
	if _, err := appendJSONLRecordsChecked(s, path, []ProviderAttempt{attempt}, validateProviderAttempt, nil); err != nil {
		return fmt.Errorf("validate provider-attempts.jsonl: %w", err)
	}
	return nil
}

func (s *Store) LoadProviderAttempts(sessionID string) ([]ProviderAttempt, error) {
	path, err := s.sessionPath(sessionID, "provider-attempts.jsonl")
	if err != nil {
		return nil, err
	}
	var out []ProviderAttempt
	err = readJSONL(path, &out)
	if errors.Is(err, os.ErrNotExist) {
		return []ProviderAttempt{}, nil
	}
	if err != nil {
		return nil, err
	}
	if err := validateProviderAttempts(out); err != nil {
		return nil, fmt.Errorf("validate provider-attempts.jsonl: %w", err)
	}
	return out, nil
}

func (s *Store) LoadProviderAttemptsTail(sessionID string, limit int) ([]ProviderAttempt, bool, error) {
	path, err := s.sessionPath(sessionID, "provider-attempts.jsonl")
	if err != nil {
		return nil, false, err
	}
	out, hasMore, err := readJSONLTail(path, limit, func(attempt ProviderAttempt) error {
		return validateProviderAttempt(attempt)
	})
	if errors.Is(err, os.ErrNotExist) {
		return []ProviderAttempt{}, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	return out, hasMore, nil
}

func (s *Store) SaveProviderRawSidecar(sessionID string, sidecar ProviderRawSidecar) error {
	if err := normalizeAndValidateProviderRawSidecar(&sidecar); err != nil {
		return fmt.Errorf("validate provider-raw/%d.json: %w", sidecar.Turn, err)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	path, err := s.sessionPath(sessionID, "provider-raw", fmt.Sprintf("%d.json", sidecar.Turn))
	if err != nil {
		return err
	}
	return s.writeJSONFile(path, sidecar)
}

func (s *Store) LoadProviderRawSidecar(sessionID string, turn int) (ProviderRawSidecar, error) {
	var sidecar ProviderRawSidecar
	if turn <= 0 {
		return sidecar, errors.New("provider raw sidecar turn must be positive")
	}
	path, err := s.sessionPath(sessionID, "provider-raw", fmt.Sprintf("%d.json", turn))
	if err != nil {
		return sidecar, err
	}
	if err := readJSONFile(path, &sidecar); err != nil {
		return sidecar, err
	}
	if err := validateProviderRawSidecar(sidecar, turn); err != nil {
		return ProviderRawSidecar{}, fmt.Errorf("validate provider-raw/%d.json: %w", turn, err)
	}
	return sidecar, nil
}

func (s *Store) ProviderRawSidecarPath(sessionID string, turn int) string {
	return filepath.Join(s.SessionDir(sessionID), "provider-raw", fmt.Sprintf("%d.json", turn))
}

func (s *Store) LoadLongRunCheckpoint(sessionID string) (LongRunCheckpoint, error) {
	var checkpoint LongRunCheckpoint
	path, err := s.sessionPath(sessionID, "checkpoints", "longrun-latest.json")
	if err != nil {
		return checkpoint, err
	}
	err = readJSONFile(path, &checkpoint)
	if err != nil {
		return checkpoint, err
	}
	if err := validateLongRunCheckpoint(sessionID, checkpoint); err != nil {
		return LongRunCheckpoint{}, fmt.Errorf("validate longrun-latest.json: %w", err)
	}
	return checkpoint, nil
}

func (s *Store) SaveLongRunCheckpoint(sessionID string, checkpoint LongRunCheckpoint) error {
	if err := normalizeAndValidateLongRunCheckpoint(sessionID, &checkpoint); err != nil {
		return fmt.Errorf("validate longrun-latest.json: %w", err)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	path, err := s.sessionPath(sessionID, "checkpoints", "longrun-latest.json")
	if err != nil {
		return err
	}
	return s.writeJSONFile(path, checkpoint)
}

func (s *Store) LoadParentCoordination(sessionID string) (ParentCoordination, error) {
	var coordination ParentCoordination
	path, err := s.sessionPath(sessionID, "parent-coordination.json")
	if err != nil {
		return coordination, err
	}
	err = readJSONFile(path, &coordination)
	if err != nil {
		return coordination, err
	}
	if err := normalizeParentCoordinationWaitMode(&coordination); err != nil {
		return ParentCoordination{}, fmt.Errorf("validate parent-coordination.json: %w", err)
	}
	if err := validateParentCoordination(sessionID, coordination); err != nil {
		return ParentCoordination{}, fmt.Errorf("validate parent-coordination.json: %w", err)
	}
	return coordination, nil
}

func (s *Store) SaveParentCoordination(sessionID string, coordination ParentCoordination) error {
	if err := normalizeAndValidateParentCoordination(sessionID, &coordination); err != nil {
		return fmt.Errorf("validate parent-coordination.json: %w", err)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	path, err := s.sessionPath(sessionID, "parent-coordination.json")
	if err != nil {
		return err
	}
	return s.writeJSONFile(path, coordination)
}

func (s *Store) SnapshotParentCoordination(sessionID string) (ParentCoordinationSnapshot, error) {
	var snapshot ParentCoordinationSnapshot
	coordination, err := s.LoadParentCoordination(sessionID)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return snapshot, nil
		}
		return snapshot, err
	}
	if coordination.ChildSubBudgetLedger != nil {
		coordination.ChildSubBudgetLedger = append([]ChildSubBudgetLedgerEntry(nil), coordination.ChildSubBudgetLedger...)
	}
	snapshot.Coordination = coordination
	snapshot.HasCoordination = true
	return snapshot, nil
}

func ChildSubBudgetKey(queueJobID, childSessionID string) string {
	if jid := strings.TrimSpace(queueJobID); jid != "" {
		return "job:" + jid
	}
	if cid := strings.TrimSpace(childSessionID); cid != "" {
		return "child:" + cid
	}
	return ""
}

func RecordChildSubBudgetReservation(coordination *ParentCoordination, key string, maxTokens int64, maxRequests int) {
	if coordination == nil || (maxTokens <= 0 && maxRequests <= 0) {
		return
	}
	if maxTokens > 0 {
		coordination.AllocatedChildTokens += maxTokens
	}
	if maxRequests > 0 {
		coordination.AllocatedChildRequests += maxRequests
	}
	key = strings.TrimSpace(key)
	if key == "" {
		return
	}
	for i := range coordination.ChildSubBudgetLedger {
		if coordination.ChildSubBudgetLedger[i].Key == key {
			coordination.ChildSubBudgetLedger[i].ReservedTokens += maxTokens
			coordination.ChildSubBudgetLedger[i].ReservedRequests += maxRequests
			coordination.ChildSubBudgetLedger[i].Settled = false
			return
		}
	}
	coordination.ChildSubBudgetLedger = append(coordination.ChildSubBudgetLedger, ChildSubBudgetLedgerEntry{
		Key:              key,
		ReservedTokens:   maxTokens,
		ReservedRequests: maxRequests,
	})
}

func RollbackChildSubBudgetReservation(coordination *ParentCoordination, key string) {
	if coordination == nil {
		return
	}
	key = strings.TrimSpace(key)
	if key == "" {
		return
	}
	for i := range coordination.ChildSubBudgetLedger {
		entry := coordination.ChildSubBudgetLedger[i]
		if entry.Key != key {
			continue
		}
		if entry.ReservedTokens > 0 {
			coordination.AllocatedChildTokens -= entry.ReservedTokens
			if coordination.AllocatedChildTokens < 0 {
				coordination.AllocatedChildTokens = 0
			}
		}
		if entry.ReservedRequests > 0 {
			coordination.AllocatedChildRequests -= entry.ReservedRequests
			if coordination.AllocatedChildRequests < 0 {
				coordination.AllocatedChildRequests = 0
			}
		}
		coordination.ChildSubBudgetLedger = append(coordination.ChildSubBudgetLedger[:i], coordination.ChildSubBudgetLedger[i+1:]...)
		return
	}
}

// SettleParentChildSubBudget idempotently reconciles a delegated child's spent
// tokens/requests and reserved sub-budget allocation into ParentCoordination
// and the parent session's EffectiveBudget. When releaseAllocated is false
// (non-terminal pause or human wait), unspent allocation stays reserved; when
// releaseAllocated is true (terminal completion/failure/cancellation/crash),
// remaining unspent allocation is released and the per-child entry is marked
// settled so duplicate terminal settlements are safe no-ops.
func (s *Store) SettleParentChildSubBudget(parentSessionID, queueJobID, childSessionID string, childBudget *EffectiveBudget, releaseAllocated bool) error {
	parentSessionID = strings.TrimSpace(parentSessionID)
	if s == nil || parentSessionID == "" {
		return nil
	}
	key := ChildSubBudgetKey(queueJobID, childSessionID)
	altKey := ""
	if strings.TrimSpace(queueJobID) != "" && strings.TrimSpace(childSessionID) != "" {
		altKey = "child:" + strings.TrimSpace(childSessionID)
	}
	hasBudgetValues := childBudget != nil && (childBudget.MaxTokens > 0 || childBudget.MaxRequests > 0 || childBudget.UsedTokens > 0 || childBudget.TotalUsedTokens > 0 || childBudget.UsedRequests > 0 || childBudget.TotalUsedRequests > 0)
	if !hasBudgetValues {
		if key == "" {
			return nil
		}
		existing, loadErr := s.LoadParentCoordination(parentSessionID)
		if loadErr != nil {
			return nil
		}
		found := false
		for _, item := range existing.ChildSubBudgetLedger {
			if (item.Key == key || (altKey != "" && item.Key == altKey)) && !item.Settled {
				found = true
				break
			}
		}
		if !found {
			return nil
		}
	}

	var totalTokens int64
	var maxTokens int64
	var totalReqs int
	var maxReqs int
	if childBudget != nil {
		maxTokens = childBudget.MaxTokens
		totalTokens = childBudget.TotalUsedTokens
		if childBudget.UsedTokens > totalTokens {
			totalTokens = childBudget.UsedTokens
		}
		if maxTokens > 0 && totalTokens > maxTokens {
			totalTokens = maxTokens
		}
		maxReqs = childBudget.MaxRequests
		totalReqs = childBudget.TotalUsedRequests
		if childBudget.UsedRequests > totalReqs {
			totalReqs = childBudget.UsedRequests
		}
		if maxReqs > 0 && totalReqs > maxReqs {
			totalReqs = maxReqs
		}
	}

	var deltaTokens int64
	var deltaReqs int
	_, _, err := s.MutateParentCoordination(parentSessionID, func(coordination *ParentCoordination) error {
		deltaTokens = 0
		deltaReqs = 0
		if coordination.ParentSessionID == "" {
			coordination.SchemaVersion = 1
			coordination.ParentSessionID = parentSessionID
			coordination.WaitMode = "wait-all"
			coordination.UpdatedAt = time.Now().UTC().Format(time.RFC3339Nano)
		}
		if key == "" {
			if releaseAllocated {
				if maxTokens > 0 {
					coordination.AllocatedChildTokens -= maxTokens
					if coordination.AllocatedChildTokens < 0 {
						coordination.AllocatedChildTokens = 0
					}
				}
				if maxReqs > 0 {
					coordination.AllocatedChildRequests -= maxReqs
					if coordination.AllocatedChildRequests < 0 {
						coordination.AllocatedChildRequests = 0
					}
				}
			}
			deltaTokens = totalTokens
			deltaReqs = totalReqs
			coordination.ConsumedChildTokens += deltaTokens
			coordination.ConsumedChildRequests += deltaReqs
			return nil
		}

		idx := -1
		for i := range coordination.ChildSubBudgetLedger {
			k := coordination.ChildSubBudgetLedger[i].Key
			if k == key || (altKey != "" && k == altKey) {
				idx = i
				break
			}
		}
		if idx < 0 {
			initResTokens := maxTokens
			if initResTokens > coordination.AllocatedChildTokens {
				initResTokens = coordination.AllocatedChildTokens
			}
			if initResTokens < 0 {
				initResTokens = 0
			}
			initResReqs := maxReqs
			if initResReqs > coordination.AllocatedChildRequests {
				initResReqs = coordination.AllocatedChildRequests
			}
			if initResReqs < 0 {
				initResReqs = 0
			}
			coordination.ChildSubBudgetLedger = append(coordination.ChildSubBudgetLedger, ChildSubBudgetLedgerEntry{
				Key:              key,
				ReservedTokens:   initResTokens,
				ReservedRequests: initResReqs,
			})
			idx = len(coordination.ChildSubBudgetLedger) - 1
		}

		entry := &coordination.ChildSubBudgetLedger[idx]
		if entry.Settled {
			return nil
		}
		if totalTokens > entry.ConsumedTokens {
			deltaTokens = totalTokens - entry.ConsumedTokens
		}
		if totalReqs > entry.ConsumedRequests {
			deltaReqs = totalReqs - entry.ConsumedRequests
		}

		fromReserveTokens := deltaTokens
		if fromReserveTokens > entry.ReservedTokens {
			fromReserveTokens = entry.ReservedTokens
		}
		if fromReserveTokens > 0 {
			entry.ReservedTokens -= fromReserveTokens
			coordination.AllocatedChildTokens -= fromReserveTokens
		}
		if releaseAllocated && entry.ReservedTokens > 0 {
			coordination.AllocatedChildTokens -= entry.ReservedTokens
			entry.ReservedTokens = 0
		}
		if coordination.AllocatedChildTokens < 0 {
			coordination.AllocatedChildTokens = 0
		}
		entry.ConsumedTokens += deltaTokens
		coordination.ConsumedChildTokens += deltaTokens

		fromReserveReqs := deltaReqs
		if fromReserveReqs > entry.ReservedRequests {
			fromReserveReqs = entry.ReservedRequests
		}
		if fromReserveReqs > 0 {
			entry.ReservedRequests -= fromReserveReqs
			coordination.AllocatedChildRequests -= fromReserveReqs
		}
		if releaseAllocated && entry.ReservedRequests > 0 {
			coordination.AllocatedChildRequests -= entry.ReservedRequests
			entry.ReservedRequests = 0
		}
		if coordination.AllocatedChildRequests < 0 {
			coordination.AllocatedChildRequests = 0
		}
		entry.ConsumedRequests += deltaReqs
		coordination.ConsumedChildRequests += deltaReqs

		if releaseAllocated {
			entry.Settled = true
		}
		return nil
	})
	if err != nil {
		return err
	}
	if deltaTokens > 0 || deltaReqs > 0 {
		if parentMeta, loadErr := s.LoadMetadata(parentSessionID); loadErr == nil && parentMeta.EffectiveBudget != nil {
			pb := CloneEffectiveBudget(parentMeta.EffectiveBudget)
			AddEffectiveBudgetUsage(pb, deltaTokens, deltaReqs, 0, time.Now().UTC())
			parentMeta.EffectiveBudget = pb
			_ = s.SaveMetadata(parentMeta.ID, parentMeta)
		}
	}
	return nil
}

func (s *Store) RestoreParentCoordination(sessionID string, snapshot ParentCoordinationSnapshot) error {
	if snapshot.HasCoordination {
		return s.SaveParentCoordination(sessionID, snapshot.Coordination)
	}
	path, err := s.sessionPath(sessionID, "parent-coordination.json")
	if err != nil {
		return err
	}
	if err := fileutil.RemoveFileNoSymlink(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

func (s *Store) MutateParentCoordination(sessionID string, mutate func(*ParentCoordination) error) (ParentCoordination, bool, error) {
	path, err := s.sessionPath(sessionID, "parent-coordination.json")
	if err != nil {
		return ParentCoordination{}, false, err
	}
	lockPath, err := s.sessionPath(sessionID, "parent-coordination.lock")
	if err != nil {
		return ParentCoordination{}, false, err
	}
	var coordination ParentCoordination
	s.mu.Lock()
	defer s.mu.Unlock()
	err = s.withFileLock(lockPath, func() error {
		if err := readJSONFile(path, &coordination); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		if strings.TrimSpace(coordination.ParentSessionID) != "" {
			if err := normalizeParentCoordinationWaitMode(&coordination); err != nil {
				return fmt.Errorf("validate parent-coordination.json: %w", err)
			}
			if err := validateParentCoordination(sessionID, coordination); err != nil {
				return fmt.Errorf("validate parent-coordination.json: %w", err)
			}
		}
		if mutate != nil {
			if err := mutate(&coordination); err != nil {
				return err
			}
		}
		if strings.TrimSpace(coordination.ParentSessionID) == "" {
			return nil
		}
		if coordination.SchemaVersion == 0 {
			coordination.SchemaVersion = 1
		}
		coordination.UpdatedAt = time.Now().UTC().Format(time.RFC3339Nano)
		if err := normalizeAndValidateParentCoordination(sessionID, &coordination); err != nil {
			return fmt.Errorf("validate parent-coordination.json: %w", err)
		}
		return s.writeJSONFile(path, coordination)
	})
	if err != nil {
		return ParentCoordination{}, false, err
	}
	if strings.TrimSpace(coordination.ParentSessionID) == "" {
		return coordination, false, nil
	}
	return coordination, true, nil
}

func (s *Store) WriteSessionMarkdown(sessionID string, content string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	path, err := s.sessionPath(sessionID, "session.md")
	if err != nil {
		return err
	}
	return s.writeBytesFile(path, []byte(content))
}

func (s *Store) AppendEvent(sessionID string, event events.Event) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.appendEventLocked(sessionID, event)
}

func (s *Store) appendEventLocked(sessionID string, event events.Event) error {
	if err := validateEvents(sessionID, []events.Event{event}); err != nil {
		return fmt.Errorf("validate events.jsonl: %w", err)
	}
	path, err := s.sessionPath(sessionID, "events.jsonl")
	if err != nil {
		return err
	}
	newIDs := map[string]struct{}{event.ID: {}}
	if known := s.eventIDs[path]; known != nil {
		if _, ok := known[event.ID]; ok {
			return fmt.Errorf("validate events.jsonl: duplicate event id: %s", event.ID)
		}
	}
	scannedIDs := map[string]struct{}{}
	appendedIDs := map[string]struct{}{event.ID: {}}
	if _, err := appendJSONLRecordsChecked(s, path, []events.Event{event}, func(existing events.Event) error {
		if err := validateEvent(sessionID, existing); err != nil {
			return err
		}
		if _, ok := newIDs[existing.ID]; ok {
			return fmt.Errorf("duplicate event id: %s", existing.ID)
		}
		if _, ok := scannedIDs[existing.ID]; ok {
			return fmt.Errorf("duplicate event id: %s", existing.ID)
		}
		scannedIDs[existing.ID] = struct{}{}
		return nil
	}, func(repair jsonlRepair) (events.Event, bool) {
		evt := events.New(sessionID, "store.jsonl.repaired", "store", map[string]any{
			"file":             filepath.Base(repair.Path),
			"reason":           repair.Reason,
			"truncated_bytes":  repair.TruncatedBytes,
			"truncated_offset": repair.TruncatedOffset,
		})
		appendedIDs[evt.ID] = struct{}{}
		return evt, true
	}); err != nil {
		return fmt.Errorf("validate events.jsonl: %w", err)
	}
	s.rememberEventIDs(path, scannedIDs, appendedIDs)
	return nil
}

func (s *Store) AppendEvents(sessionID string, items []events.Event) error {
	if len(items) == 0 {
		return nil
	}
	if err := validateEvents(sessionID, items); err != nil {
		return fmt.Errorf("validate events.jsonl: %w", err)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	path, err := s.sessionPath(sessionID, "events.jsonl")
	if err != nil {
		return err
	}
	newIDs := make(map[string]struct{}, len(items))
	for _, item := range items {
		newIDs[item.ID] = struct{}{}
	}
	if known := s.eventIDs[path]; known != nil {
		for _, item := range items {
			if _, ok := known[item.ID]; ok {
				return fmt.Errorf("validate events.jsonl: duplicate event id: %s", item.ID)
			}
		}
	}
	scannedIDs := map[string]struct{}{}
	appendedIDs := make(map[string]struct{}, len(items)+1)
	for _, item := range items {
		appendedIDs[item.ID] = struct{}{}
	}
	if _, err := appendJSONLRecordsChecked(s, path, items, func(existing events.Event) error {
		if err := validateEvent(sessionID, existing); err != nil {
			return err
		}
		if _, ok := newIDs[existing.ID]; ok {
			return fmt.Errorf("duplicate event id: %s", existing.ID)
		}
		if _, ok := scannedIDs[existing.ID]; ok {
			return fmt.Errorf("duplicate event id: %s", existing.ID)
		}
		scannedIDs[existing.ID] = struct{}{}
		return nil
	}, func(repair jsonlRepair) (events.Event, bool) {
		evt := events.New(sessionID, "store.jsonl.repaired", "store", map[string]any{
			"file":             filepath.Base(repair.Path),
			"reason":           repair.Reason,
			"truncated_bytes":  repair.TruncatedBytes,
			"truncated_offset": repair.TruncatedOffset,
		})
		appendedIDs[evt.ID] = struct{}{}
		return evt, true
	}); err != nil {
		return fmt.Errorf("validate events.jsonl: %w", err)
	}
	s.rememberEventIDs(path, scannedIDs, appendedIDs)
	return nil
}

func (s *Store) RestoreEvents(sessionID string, items []events.Event) error {
	if err := validateEvents(sessionID, items); err != nil {
		return fmt.Errorf("validate events.jsonl: %w", err)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	path, err := s.sessionPath(sessionID, "events.jsonl")
	if err != nil {
		return err
	}
	if err := s.writeEventsJSONL(path, items); err != nil {
		return fmt.Errorf("restore events %s: %w", path, err)
	}
	return nil
}

func (s *Store) LoadTodo(sessionID string) ([]TodoItem, error) {
	var todo []TodoItem
	path, err := s.sessionPath(sessionID, "todo.json")
	if err != nil {
		return nil, err
	}
	err = readJSONFile(path, &todo)
	if errors.Is(err, os.ErrNotExist) {
		return []TodoItem{}, nil
	}
	if err != nil {
		return nil, err
	}
	if err := validateTodo(todo); err != nil {
		return nil, fmt.Errorf("validate todo.json: %w", err)
	}
	return todo, nil
}

func (s *Store) SaveTodo(sessionID string, todo []TodoItem) error {
	if err := validateTodo(todo); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	path, err := s.sessionPath(sessionID, "todo.json")
	if err != nil {
		return err
	}
	return s.writeJSONFile(path, todo)
}

func (s *Store) LoadFeatureList(sessionID string) (FeatureList, error) {
	var featureList FeatureList
	path, err := s.sessionPath(sessionID, "feature_list.json")
	if err != nil {
		return featureList, err
	}
	if err := readJSONFile(path, &featureList); err != nil {
		return featureList, err
	}
	if err := validateFeatureList(featureList); err != nil {
		return featureList, fmt.Errorf("validate feature_list.json: %w", err)
	}
	return featureList, nil
}

func (s *Store) SaveFeatureList(sessionID string, featureList FeatureList) error {
	if err := validateFeatureList(featureList); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	path, err := s.sessionPath(sessionID, "feature_list.json")
	if err != nil {
		return err
	}
	return s.writeJSONFile(path, featureList)
}

// LoadFileChanges returns the durable file-change accounting for a session.
// A missing file is not an error and yields an empty slice.
func (s *Store) LoadFileChanges(sessionID string) ([]FileChange, error) {
	path, err := s.sessionPath(sessionID, "file-changes.json")
	if err != nil {
		return nil, err
	}
	var changes []FileChange
	err = readJSONFile(path, &changes)
	if errors.Is(err, os.ErrNotExist) {
		return []FileChange{}, nil
	}
	if err != nil {
		return nil, err
	}
	if changes == nil {
		changes = []FileChange{}
	}
	return changes, nil
}

// SaveFileChanges persists the full durable file-change accounting for a session.
func (s *Store) SaveFileChanges(sessionID string, changes []FileChange) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.saveFileChangesLocked(sessionID, changes)
}

func (s *Store) saveFileChangesLocked(sessionID string, changes []FileChange) error {
	path, err := s.sessionPath(sessionID, "file-changes.json")
	if err != nil {
		return err
	}
	if changes == nil {
		changes = []FileChange{}
	}
	return s.writeJSONFile(path, changes)
}

// MutateFileChanges applies mutate to the current durable file-change record
// under the store lock and persists the result, returning the updated slice.
func (s *Store) MutateFileChanges(sessionID string, mutate func([]FileChange) ([]FileChange, error)) ([]FileChange, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	path, err := s.sessionPath(sessionID, "file-changes.json")
	if err != nil {
		return nil, err
	}
	var current []FileChange
	err = readJSONFile(path, &current)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	if current == nil {
		current = []FileChange{}
	}
	updated, err := mutate(current)
	if err != nil {
		return nil, err
	}
	if updated == nil {
		updated = []FileChange{}
	}
	if err := s.saveFileChangesLocked(sessionID, updated); err != nil {
		return nil, err
	}
	return updated, nil
}

func (s *Store) AppendSteerRequest(sessionID string, request SteerRequest) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := validateSteerRequest(request); err != nil {
		return fmt.Errorf("validate steer.jsonl: %w", err)
	}
	path, err := s.sessionPath(sessionID, "control", "steer.jsonl")
	if err != nil {
		return err
	}
	lockPath, err := s.sessionPath(sessionID, "control", "steer.lock")
	if err != nil {
		return err
	}
	return s.withFileLock(lockPath, func() error {
		var current []SteerRequest
		err := readJSONL(path, &current)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		current = append(current, request)
		if err := validateSteerRequests(current); err != nil {
			return fmt.Errorf("validate steer.jsonl: %w", err)
		}
		return s.appendJSONL(path, request)
	})
}

func (s *Store) LoadSteerRequests(sessionID string) ([]SteerRequest, error) {
	path, err := s.sessionPath(sessionID, "control", "steer.jsonl")
	if err != nil {
		return nil, err
	}
	var out []SteerRequest
	err = readJSONL(path, &out)
	if errors.Is(err, os.ErrNotExist) {
		return []SteerRequest{}, nil
	}
	if err != nil {
		return nil, err
	}
	if err := validateSteerRequests(out); err != nil {
		return nil, fmt.Errorf("validate steer.jsonl: %w", err)
	}
	return out, nil
}

func (s *Store) UpdateSteerRequests(sessionID string, requests []SteerRequest) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	path, err := s.sessionPath(sessionID, "control", "steer.jsonl")
	if err != nil {
		return err
	}
	lockPath, err := s.sessionPath(sessionID, "control", "steer.lock")
	if err != nil {
		return err
	}
	return s.withFileLock(lockPath, func() error {
		if err := validateSteerRequests(requests); err != nil {
			return fmt.Errorf("validate steer.jsonl: %w", err)
		}
		var current []SteerRequest
		err := readJSONL(path, &current)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		if err := validateSteerRequests(current); err != nil {
			return fmt.Errorf("validate steer.jsonl: %w", err)
		}
		if len(current) > 0 {
			requests = mergeSteerRequests(requests, current)
		}
		if err := validateSteerRequests(requests); err != nil {
			return fmt.Errorf("validate steer.jsonl: %w", err)
		}
		return s.writeJSONL(path, requests)
	})
}

func (s *Store) RestoreOpenSteerRequests(sessionID string, requests []SteerRequest) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	path, err := s.sessionPath(sessionID, "control", "steer.jsonl")
	if err != nil {
		return err
	}
	lockPath, err := s.sessionPath(sessionID, "control", "steer.lock")
	if err != nil {
		return err
	}
	return s.withFileLock(lockPath, func() error {
		var current []SteerRequest
		err := readJSONL(path, &current)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		if err := validateSteerRequests(current); err != nil {
			return fmt.Errorf("validate steer.jsonl: %w", err)
		}
		if err := validateSteerRequests(requests); err != nil {
			return fmt.Errorf("validate steer.jsonl: %w", err)
		}
		requests = restoreOpenSteerRequests(requests, current)
		if err := validateSteerRequests(requests); err != nil {
			return fmt.Errorf("validate steer.jsonl: %w", err)
		}
		return s.writeJSONL(path, requests)
	})
}

func (s *Store) RefreshPendingSteerCount(sessionID string) (State, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	path, err := s.sessionPath(sessionID, "state.json")
	if err != nil {
		return State{}, err
	}
	lockPath, err := s.sessionPath(sessionID, "state.lock")
	if err != nil {
		return State{}, err
	}
	var committed State
	err = s.withExistingFileLock(lockPath, func() error {
		var current State
		if err := readJSONFile(path, &current); err != nil {
			return fmt.Errorf("load state.json: %w", err)
		}
		if err := validateState(current); err != nil {
			return fmt.Errorf("validate state.json: %w", err)
		}
		// This observational update must read the current state under its lock.
		// Rewriting an earlier whole-state snapshot can undo a same-generation
		// pause, failure, or prepared approval transition. Steer file writers
		// release steer.lock before any state update, so this count read cannot
		// wait on a writer that is waiting for state.lock.
		count, _, err := s.pendingSteerCountLocked(sessionID)
		if err != nil {
			return err
		}
		current.PendingSteerCount = count
		current.UpdatedAt = time.Now().UTC().Format(time.RFC3339Nano)
		if err := s.writeJSONFile(path, current); err != nil {
			return err
		}
		committed = current
		return nil
	})
	if err != nil {
		return State{}, err
	}
	return committed, nil
}

func (s *Store) AppendBackgroundNotification(sessionID string, notification BackgroundNotification) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := validateBackgroundNotification(notification); err != nil {
		return fmt.Errorf("validate background.jsonl: %w", err)
	}
	path, err := s.sessionPath(sessionID, "control", "background.jsonl")
	if err != nil {
		return err
	}
	lockPath, err := s.sessionPath(sessionID, "control", "background.lock")
	if err != nil {
		return err
	}
	return s.withFileLock(lockPath, func() error {
		seenQueueJobs := map[string]struct{}{}
		if strings.TrimSpace(notification.QueueJobID) != "" {
			seenQueueJobs[notification.QueueJobID] = struct{}{}
		}
		if err := readJSONLVisit(path, func(existing BackgroundNotification) error {
			if err := validateBackgroundNotification(existing); err != nil {
				return err
			}
			if strings.TrimSpace(existing.QueueJobID) == "" {
				return nil
			}
			if _, exists := seenQueueJobs[existing.QueueJobID]; exists {
				return fmt.Errorf("duplicate background notification queue_job_id: %s", existing.QueueJobID)
			}
			seenQueueJobs[existing.QueueJobID] = struct{}{}
			return nil
		}); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("validate background.jsonl: %w", err)
		}
		return s.appendJSONL(path, notification)
	})
}

func (s *Store) EnsureBackgroundNotification(sessionID string, notification BackgroundNotification) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := validateBackgroundNotification(notification); err != nil {
		return fmt.Errorf("validate background.jsonl: %w", err)
	}
	path, err := s.sessionPath(sessionID, "control", "background.jsonl")
	if err != nil {
		return err
	}
	lockPath, err := s.sessionPath(sessionID, "control", "background.lock")
	if err != nil {
		return err
	}
	return s.withFileLock(lockPath, func() error {
		var existing []BackgroundNotification
		err := readJSONL(path, &existing)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		if err := validateBackgroundNotifications(existing); err != nil {
			return fmt.Errorf("validate background.jsonl: %w", err)
		}
		mergeKey := backgroundNotificationMergeKey(notification)
		if mergeKey != "" && !strings.HasPrefix(mergeKey, "id:") {
			for index, item := range existing {
				if backgroundNotificationMergeKey(item) == mergeKey {
					existing[index] = mergeBackgroundNotification(item, notification)
					if err := validateBackgroundNotifications(existing); err != nil {
						return fmt.Errorf("validate background.jsonl: %w", err)
					}
					return s.writeJSONL(path, existing)
				}
			}
		}
		existing = append(existing, notification)
		if err := validateBackgroundNotifications(existing); err != nil {
			return fmt.Errorf("validate background.jsonl: %w", err)
		}
		return s.appendJSONL(path, notification)
	})
}

func (s *Store) SnapshotBackgroundNotification(sessionID, queueJobID string) (BackgroundNotificationSnapshot, error) {
	snapshot := BackgroundNotificationSnapshot{QueueJobID: strings.TrimSpace(queueJobID)}
	if snapshot.QueueJobID == "" {
		return snapshot, nil
	}
	if err := validateStoreID("queue job", snapshot.QueueJobID); err != nil {
		return snapshot, err
	}
	notifications, err := s.LoadBackgroundNotifications(sessionID)
	if err != nil {
		return snapshot, err
	}
	for _, notification := range notifications {
		if notification.QueueJobID != snapshot.QueueJobID {
			continue
		}
		snapshot.Notification = notification
		snapshot.HasNotification = true
		return snapshot, nil
	}
	return snapshot, nil
}

func (s *Store) RestoreBackgroundNotification(sessionID string, snapshot BackgroundNotificationSnapshot) error {
	queueJobID := strings.TrimSpace(snapshot.QueueJobID)
	if queueJobID == "" {
		return nil
	}
	if err := validateStoreID("queue job", queueJobID); err != nil {
		return err
	}
	if snapshot.HasNotification {
		if err := validateBackgroundNotification(snapshot.Notification); err != nil {
			return fmt.Errorf("validate background.jsonl: %w", err)
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	path, err := s.sessionPath(sessionID, "control", "background.jsonl")
	if err != nil {
		return err
	}
	lockPath, err := s.sessionPath(sessionID, "control", "background.lock")
	if err != nil {
		return err
	}
	return s.withFileLock(lockPath, func() error {
		var current []BackgroundNotification
		err := readJSONL(path, &current)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		if err := validateBackgroundNotifications(current); err != nil {
			return fmt.Errorf("validate background.jsonl: %w", err)
		}
		restored := false
		out := make([]BackgroundNotification, 0, len(current)+1)
		for _, notification := range current {
			if notification.QueueJobID != queueJobID {
				out = append(out, notification)
				continue
			}
			if snapshot.HasNotification && !restored {
				out = append(out, snapshot.Notification)
				restored = true
			}
		}
		if snapshot.HasNotification && !restored {
			out = append(out, snapshot.Notification)
		}
		if len(out) == 0 {
			if err := fileutil.RemoveFileNoSymlink(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
				return err
			}
			return nil
		}
		if err := validateBackgroundNotifications(out); err != nil {
			return fmt.Errorf("validate background.jsonl: %w", err)
		}
		return s.writeJSONL(path, out)
	})
}

func (s *Store) LoadBackgroundNotifications(sessionID string) ([]BackgroundNotification, error) {
	path, err := s.sessionPath(sessionID, "control", "background.jsonl")
	if err != nil {
		return nil, err
	}
	var out []BackgroundNotification
	err = readJSONL(path, &out)
	if errors.Is(err, os.ErrNotExist) {
		return []BackgroundNotification{}, nil
	}
	if err != nil {
		return nil, err
	}
	if err := validateBackgroundNotifications(out); err != nil {
		return nil, fmt.Errorf("validate background.jsonl: %w", err)
	}
	return out, nil
}

func (s *Store) LoadBackgroundNotificationsTail(sessionID string, limit int) ([]BackgroundNotification, bool, error) {
	path, err := s.sessionPath(sessionID, "control", "background.jsonl")
	if err != nil {
		return nil, false, err
	}
	seenQueueJobs := map[string]struct{}{}
	out, hasMore, err := readJSONLTail(path, limit, func(notification BackgroundNotification) error {
		if err := validateBackgroundNotification(notification); err != nil {
			return err
		}
		if strings.TrimSpace(notification.QueueJobID) == "" {
			return nil
		}
		if _, exists := seenQueueJobs[notification.QueueJobID]; exists {
			return fmt.Errorf("duplicate background notification queue_job_id: %s", notification.QueueJobID)
		}
		seenQueueJobs[notification.QueueJobID] = struct{}{}
		return nil
	})
	if errors.Is(err, os.ErrNotExist) {
		return []BackgroundNotification{}, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	return out, hasMore, nil
}

func (s *Store) UpdateBackgroundNotifications(sessionID string, notifications []BackgroundNotification) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	path, err := s.sessionPath(sessionID, "control", "background.jsonl")
	if err != nil {
		return err
	}
	lockPath, err := s.sessionPath(sessionID, "control", "background.lock")
	if err != nil {
		return err
	}
	return s.withFileLock(lockPath, func() error {
		if err := validateBackgroundNotifications(notifications); err != nil {
			return fmt.Errorf("validate background.jsonl: %w", err)
		}
		var current []BackgroundNotification
		err := readJSONL(path, &current)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		if err := validateBackgroundNotifications(current); err != nil {
			return fmt.Errorf("validate background.jsonl: %w", err)
		}
		if len(current) > 0 {
			notifications = mergeBackgroundNotifications(notifications, current)
		}
		if err := validateBackgroundNotifications(notifications); err != nil {
			return fmt.Errorf("validate background.jsonl: %w", err)
		}
		return s.writeJSONL(path, notifications)
	})
}

func (s *Store) RestorePendingBackgroundNotifications(sessionID string, notifications []BackgroundNotification) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	path, err := s.sessionPath(sessionID, "control", "background.jsonl")
	if err != nil {
		return err
	}
	lockPath, err := s.sessionPath(sessionID, "control", "background.lock")
	if err != nil {
		return err
	}
	return s.withFileLock(lockPath, func() error {
		if err := validateBackgroundNotifications(notifications); err != nil {
			return fmt.Errorf("validate background.jsonl: %w", err)
		}
		var current []BackgroundNotification
		err := readJSONL(path, &current)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		if err := validateBackgroundNotifications(current); err != nil {
			return fmt.Errorf("validate background.jsonl: %w", err)
		}
		for i := range notifications {
			notifications[i].DeliveryStatus = BackgroundNotificationPending
		}
		if len(current) > 0 {
			notifications = restorePendingBackgroundNotifications(notifications, current)
		}
		if err := validateBackgroundNotifications(notifications); err != nil {
			return fmt.Errorf("validate background.jsonl: %w", err)
		}
		return s.writeJSONL(path, notifications)
	})
}

func (s *Store) PendingBackgroundNotifications(sessionID string) ([]BackgroundNotification, error) {
	notifications, err := s.LoadBackgroundNotifications(sessionID)
	if err != nil {
		return nil, err
	}
	var out []BackgroundNotification
	for _, notification := range notifications {
		if notification.DeliveryStatus == BackgroundNotificationPending {
			out = append(out, notification)
		}
	}
	return out, nil
}

func (s *Store) PendingSteerRequests(sessionID string) ([]SteerRequest, error) {
	requests, err := s.LoadSteerRequests(sessionID)
	if err != nil {
		return nil, err
	}
	var out []SteerRequest
	for _, req := range requests {
		if req.Status == SteerStatusPending {
			out = append(out, req)
		}
	}
	return out, nil
}

func (s *Store) List(limit int) ([]SessionSummary, error) {
	result, err := s.listAllSessions(false)
	if err != nil {
		return nil, err
	}
	if limit <= 0 {
		limit = 20
	}
	if len(result) > limit {
		result = result[:limit]
	}
	return s.populateSessionSummarySnapshots(result)
}

// ListAvailable returns recent sessions whose state snapshot has been
// published. Session creation writes session.json before state.json, so
// polling aggregations can use this view without turning that bounded publish
// window into a request-wide failure. Malformed or otherwise unreadable state
// snapshots still fail closed.
func (s *Store) ListAvailable(limit int) ([]SessionSummary, error) {
	result, err := s.listAllSessions(true)
	if err != nil {
		return nil, err
	}
	if limit <= 0 {
		limit = 20
	}
	if len(result) > limit {
		result = result[:limit]
	}
	return s.populateSessionSummarySnapshots(result)
}

func (s *Store) ListPage(limit, offset int) ([]SessionSummary, int, error) {
	result, err := s.listAllSessions(false)
	if err != nil {
		return nil, 0, err
	}
	total := len(result)
	if limit <= 0 {
		limit = 20
	}
	if offset < 0 {
		offset = 0
	}
	if offset >= total {
		return []SessionSummary{}, total, nil
	}
	end := offset + limit
	if end > total {
		end = total
	}
	page := result[offset:end]
	page, err = s.populateSessionSummarySnapshots(page)
	if err != nil {
		return nil, 0, err
	}
	return page, total, nil
}

func (s *Store) listAllSessions(skipInitializing bool) ([]SessionSummary, error) {
	entries, err := os.ReadDir(s.root)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return []SessionSummary{}, nil
		}
		return nil, err
	}
	result := []SessionSummary{}
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		meta, err := s.LoadMetadata(entry.Name())
		if err != nil {
			if sessionMetadataFileExists(s.root, entry.Name()) {
				return nil, err
			}
			continue
		}
		state, err := s.loadSessionSummaryState(entry.Name())
		if err != nil {
			if skipInitializing && errors.Is(err, fs.ErrNotExist) {
				continue
			}
			return nil, fmt.Errorf("state.json: %w", err)
		}
		summary := SessionSummary{
			ID:              meta.ID,
			Status:          state.Status,
			Provider:        meta.Provider,
			Model:           meta.Model,
			CreatedAt:       meta.CreatedAt,
			UpdatedAt:       state.UpdatedAt,
			Phase:           state.Phase,
			PauseReason:     state.PauseReason,
			LastError:       state.LastError,
			Workdir:         meta.Workdir,
			ParentSessionID: meta.ParentSessionID,
			RootSessionID:   meta.RootSessionID,
			AgentName:       meta.AgentName,
			AgentRole:       meta.AgentRole,
			ToolProfile:     meta.ToolProfile,
			Depth:           meta.Depth,
			QueueJobID:      meta.QueueJobID,
			EffectiveBudget: CloneEffectiveBudget(meta.EffectiveBudget),

			IncompleteReason: state.IncompleteReason,
		}
		result = append(result, summary)
	}
	sort.Slice(result, func(i, j int) bool {
		return result[i].UpdatedAt > result[j].UpdatedAt
	})
	return result, nil
}

// ListRunningSessionIDs returns the ids of every session whose durable state is
// running. Callers that only need running candidates (the web queue reaper)
// must not go through ListPage: that builds full summaries for the whole page
// and expands each session's goal/planmode snapshot, which is pure overhead
// here and grows with session history.
func (s *Store) ListRunningSessionIDs() ([]string, error) {
	entries, err := os.ReadDir(s.root)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return []string{}, nil
		}
		return nil, err
	}
	result := []string{}
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		if !sessionMetadataFileExists(s.root, entry.Name()) {
			continue
		}
		state, err := s.loadSessionSummaryState(entry.Name())
		if err != nil {
			return nil, fmt.Errorf("state.json: %w", err)
		}
		if state.Status != StatusRunning {
			continue
		}
		result = append(result, entry.Name())
	}
	return result, nil
}

func (s *Store) populateSessionSummarySnapshots(items []SessionSummary) ([]SessionSummary, error) {
	for i := range items {
		if err := s.populateGoalSummary(&items[i]); err != nil {
			return nil, err
		}
		if err := s.populatePlanModeSummary(&items[i]); err != nil {
			return nil, err
		}
		if strings.TrimSpace(items[i].ParentSessionID) != "" {
			if report, err := s.LoadTaskReportOptional(items[i].ID); err == nil && report != nil {
				items[i].TaskReport = report
			}
		}
	}
	return items, nil
}

func (s *Store) ListChildren(parentSessionID string, limit int) ([]SessionSummary, error) {
	if limit == 0 {
		limit = 100
	}
	all := limit < 0
	entries, err := os.ReadDir(s.root)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return []SessionSummary{}, nil
		}
		return nil, err
	}
	result := []SessionSummary{}
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		meta, err := s.LoadMetadata(entry.Name())
		if err != nil {
			if sessionMetadataFileExists(s.root, entry.Name()) {
				return nil, err
			}
			continue
		}
		if meta.ParentSessionID != parentSessionID {
			continue
		}
		state, err := s.loadSessionSummaryState(entry.Name())
		if err != nil {
			return nil, fmt.Errorf("state.json: %w", err)
		}
		summary := SessionSummary{
			ID:              meta.ID,
			Status:          state.Status,
			Provider:        meta.Provider,
			Model:           meta.Model,
			CreatedAt:       meta.CreatedAt,
			UpdatedAt:       state.UpdatedAt,
			Phase:           state.Phase,
			PauseReason:     state.PauseReason,
			LastError:       state.LastError,
			Workdir:         meta.Workdir,
			ParentSessionID: meta.ParentSessionID,
			RootSessionID:   meta.RootSessionID,
			AgentName:       meta.AgentName,
			AgentRole:       meta.AgentRole,
			ToolProfile:     meta.ToolProfile,
			Depth:           meta.Depth,
			QueueJobID:      meta.QueueJobID,
			EffectiveBudget: CloneEffectiveBudget(meta.EffectiveBudget),

			IncompleteReason: state.IncompleteReason,
		}
		result = append(result, summary)
	}
	sort.Slice(result, func(i, j int) bool {
		if result[i].CreatedAt == result[j].CreatedAt {
			return result[i].ID < result[j].ID
		}
		return result[i].CreatedAt < result[j].CreatedAt
	})
	if !all && len(result) > limit {
		result = result[:limit]
	}
	return s.populateSessionSummarySnapshots(result)
}

func sessionMetadataFileExists(root, sessionID string) bool {
	if validateStoreID("session", sessionID) != nil {
		return false
	}
	info, err := os.Lstat(filepath.Join(root, sessionID, "session.json"))
	return err == nil && info != nil
}

// loadSessionSummaryState tolerates the bounded session.json/state.json write
// window during session creation. Listing a parent while a child is being
// created must not turn the whole parent detail into a transient 404; a
// persistently missing or malformed state still returns an error after the
// stability window so durable corruption remains visible.
func (s *Store) loadSessionSummaryState(sessionID string) (State, error) {
	var lastErr error
	for attempt := 0; attempt < sessionSummaryStateReadAttempts; attempt++ {
		state, err := s.LoadState(sessionID)
		if err == nil || !errors.Is(err, fs.ErrNotExist) {
			return state, err
		}
		lastErr = err
		if attempt+1 < sessionSummaryStateReadAttempts {
			if s.beforeSessionSummaryStateRetry != nil {
				s.beforeSessionSummaryStateRetry(sessionID, attempt+1)
			}
			time.Sleep(sessionSummaryStateReadRetryDelay)
		}
	}
	return State{}, lastErr
}

func (s *Store) populateGoalSummary(summary *SessionSummary) error {
	if summary == nil || strings.TrimSpace(summary.ID) == "" {
		return nil
	}
	goal, err := s.LoadGoal(summary.ID)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("goal.json: %w", err)
	}
	if goal.GoalID == "" {
		return nil
	}
	summary.GoalStatus = goal.Status
	summary.GoalMode = goal.Mode
	summary.GoalObjective = goal.Objective
	return nil
}

func (s *Store) populatePlanModeSummary(summary *SessionSummary) error {
	if summary == nil || strings.TrimSpace(summary.ID) == "" {
		return nil
	}
	planMode, err := s.LoadPlanMode(summary.ID)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("planmode.json: %w", err)
	}
	if planMode.PlanModeID == "" {
		return nil
	}
	summary.PlanModeStatus = planMode.Status
	summary.PlanModeVersion = planMode.PlanVersion
	summary.PlanModeSummary = planMode.Summary
	return nil
}

func (s *Store) NextTaskID(sessionID string) (string, error) {
	tasks, err := s.ListTasks(sessionID)
	if err != nil {
		return "", err
	}
	return nextTaskID(tasks), nil
}

func (s *Store) SaveTask(sessionID string, task Task) error {
	lockPath, err := s.taskboardLockPath(sessionID)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := validateTask(task); err != nil {
		return err
	}
	// The read-modify-write must complete inside the same durable taskboard lock
	// MutateTasks uses, otherwise a concurrent process' edit is silently
	// overwritten by whichever writer finishes last.
	return s.withFileLock(lockPath, func() error {
		tasks, err := s.readTasks(sessionID)
		if err != nil {
			return err
		}
		replaced := false
		for i := range tasks {
			if tasks[i].ID == task.ID {
				tasks[i] = task
				replaced = true
				break
			}
		}
		if !replaced {
			tasks = append(tasks, task)
		}
		return s.saveTasksLocked(sessionID, normalizeTaskGraph(tasks))
	})
}

func (s *Store) GetTask(sessionID, taskID string) (Task, error) {
	var task Task
	if err := validateStoreID("task", taskID); err != nil {
		return task, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	lockPath, exists, err := s.taskboardReadLockPath(sessionID)
	if err != nil {
		return task, err
	}
	if !exists {
		return task, os.ErrNotExist
	}
	err = s.withExistingFileLock(lockPath, func() error {
		path, err := s.sessionPath(sessionID, "tasks", taskID+".json")
		if err != nil {
			return err
		}
		if err := readJSONFile(path, &task); err != nil {
			return err
		}
		if task.ID != taskID {
			return fmt.Errorf("validate task: task id mismatch: requested %q, file contains %q", taskID, task.ID)
		}
		if err := validateTask(task); err != nil {
			return fmt.Errorf("validate task: %w", err)
		}
		return nil
	})
	return task, err
}

func (s *Store) ListTasks(sessionID string) ([]Task, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	lockPath, exists, err := s.taskboardReadLockPath(sessionID)
	if err != nil {
		return nil, err
	}
	if !exists {
		return []Task{}, nil
	}
	var tasks []Task
	err = s.withExistingFileLock(lockPath, func() error {
		var err error
		tasks, err = s.readTasks(sessionID)
		return err
	})
	return tasks, err
}

func (s *Store) SaveTasks(sessionID string, tasks []Task) error {
	lockPath, err := s.taskboardLockPath(sessionID)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	// Same durable lock as MutateTasks: tasks/ is a multi-process fact source, so
	// a full-snapshot overwrite must not interleave with another process'
	// read-modify-write.
	return s.withFileLock(lockPath, func() error {
		return s.saveTasksLocked(sessionID, tasks)
	})
}

func (s *Store) taskboardLockPath(sessionID string) (string, error) {
	return s.sessionPath(sessionID, "tasks", "taskboard.lock")
}

func (s *Store) taskboardReadLockPath(sessionID string) (string, bool, error) {
	dir, err := s.sessionPath(sessionID, "tasks")
	if err != nil {
		return "", false, err
	}
	info, err := os.Lstat(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return "", false, fmt.Errorf("tasks path is not a directory: %s", dir)
	}
	return filepath.Join(dir, "taskboard.lock"), true, nil
}

func (s *Store) MutateTasks(sessionID string, mutate func([]Task) ([]Task, error)) error {
	if mutate == nil {
		return nil
	}
	lockPath, err := s.taskboardLockPath(sessionID)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.withFileLock(lockPath, func() error {
		tasks, err := s.listTasksLocked(sessionID)
		if err != nil {
			return err
		}
		tasks, err = mutate(tasks)
		if err != nil {
			return err
		}
		tasks = normalizeTaskGraph(tasks)
		if err := validateTaskGraph(tasks); err != nil {
			return err
		}
		return s.saveTasksLocked(sessionID, tasks)
	})
}

func (s *Store) listTasksLocked(sessionID string) ([]Task, error) {
	return s.readTasks(sessionID)
}

func (s *Store) readTasks(sessionID string) ([]Task, error) {
	dir, err := s.sessionPath(sessionID, "tasks")
	if err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return []Task{}, nil
		}
		return nil, err
	}
	var tasks []Task
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}
		var task Task
		if err := readJSONFile(filepath.Join(dir, entry.Name()), &task); err != nil {
			return nil, fmt.Errorf("tasks/%s: %w", entry.Name(), err)
		}
		if err := validateTask(task); err != nil {
			return nil, fmt.Errorf("tasks/%s: validate task: %w", entry.Name(), err)
		}
		tasks = append(tasks, task)
	}
	sort.Slice(tasks, func(i, j int) bool {
		return tasks[i].ID < tasks[j].ID
	})
	if err := validateTaskGraph(tasks); err != nil {
		return nil, fmt.Errorf("validate task graph: %w", err)
	}
	return tasks, nil
}

func (s *Store) saveTasksLocked(sessionID string, tasks []Task) error {
	if err := validateTaskGraph(tasks); err != nil {
		return err
	}
	dir, err := s.sessionPath(sessionID, "tasks")
	if err != nil {
		return err
	}
	if err := s.ensureDir(dir); err != nil {
		return err
	}
	desired := make(map[string]struct{}, len(tasks))
	for _, task := range tasks {
		if err := validateStoreID("task", task.ID); err != nil {
			return err
		}
		desired[task.ID] = struct{}{}
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			return err
		}
		entries = nil
	}
	// Each task file is written atomically, but the batch is not. A failure in
	// the middle of the delete/write sequence would leave a half-applied graph
	// (for example A.blocks -> B without B.blocked_by -> A) which makes every
	// later readTasks fail on "task graph inconsistent". Snapshot the current
	// files first so a partial batch can be rolled back to the previous
	// consistent graph.
	snapshot, err := snapshotTaskFiles(dir, entries)
	if err != nil {
		return err
	}
	restore := func(cause error) error {
		if restoreErr := restoreTaskFiles(s, dir, snapshot); restoreErr != nil {
			return fmt.Errorf("%w; restore task graph: %v", cause, restoreErr)
		}
		return cause
	}
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}
		taskID := strings.TrimSuffix(entry.Name(), ".json")
		if _, ok := desired[taskID]; ok {
			continue
		}
		if err := fileutil.RemoveFileNoSymlink(filepath.Join(dir, entry.Name())); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return restore(err)
		}
	}
	for _, task := range tasks {
		path := filepath.Join(dir, task.ID+".json")
		if err := s.writeJSONFile(path, task); err != nil {
			return restore(err)
		}
	}
	return nil
}

// snapshotTaskFiles captures the current bytes of every task file so a failed
// batch save can restore the previous graph.
func snapshotTaskFiles(dir string, entries []os.DirEntry) (map[string][]byte, error) {
	snapshot := make(map[string][]byte, len(entries))
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}
		data, _, err := fileutil.ReadRegularFileNoSymlink(filepath.Join(dir, entry.Name()))
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				continue
			}
			return nil, err
		}
		snapshot[entry.Name()] = data
	}
	return snapshot, nil
}

// restoreTaskFiles rewrites the snapshotted task files and removes task files
// that did not exist when the snapshot was taken.
func restoreTaskFiles(s *Store, dir string, snapshot map[string][]byte) error {
	for name, data := range snapshot {
		if err := s.writeBytesFile(filepath.Join(dir, name), data); err != nil {
			return err
		}
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}
		if _, ok := snapshot[entry.Name()]; ok {
			continue
		}
		if err := fileutil.RemoveFileNoSymlink(filepath.Join(dir, entry.Name())); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}
	return nil
}

func (s *Store) EnqueueJob(job QueueJob) error {
	if strings.TrimSpace(job.Status) == "" {
		job.Status = QueueStatusQueued
	}
	return s.SaveJob(job)
}

func (s *Store) SaveJob(job QueueJob) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.ensureQueueDirs(); err != nil {
		return err
	}
	// Queue directories are a multi-process fact source, so the write plus the
	// stale-copy cleanup in saveJobLocked must be serialized against other
	// processes claiming, settling or refreshing the same job.
	lockPath := filepath.Join(s.queueRoot(), "claim.lock")
	return s.withFileLock(lockPath, func() error {
		return s.saveJobLocked(job)
	})
}

func (s *Store) DeleteJob(jobID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.deleteJobLocked(jobID)
}

func (s *Store) StopQueuedJob(jobID, parentSessionID, lastError string) (QueueJob, error) {
	return s.StopQueuedJobWithReason(jobID, parentSessionID, lastError, QueueStopReasonAgentStop)
}

// StopBudgetPausedJob explicitly settles a blocked queue job whose linked
// child is durably paused by the optional child budget. The child session keeps
// its paused state and original pause reason; only the queue/parent
// coordination fact becomes terminal so the parent can finish or hand off.
func (s *Store) StopBudgetPausedJob(jobID, parentSessionID, lastError string) (QueueJob, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.ensureQueueDirs(); err != nil {
		return QueueJob{}, err
	}
	if err := validateStoreID("queue job", jobID); err != nil {
		return QueueJob{}, err
	}
	parentSessionID = strings.TrimSpace(parentSessionID)
	if parentSessionID != "" {
		if err := validateStoreID("queue job parent session", parentSessionID); err != nil {
			return QueueJob{}, err
		}
	}

	blockedPath := s.queueJobPath(QueueStatusBlocked, jobID)
	var job QueueJob
	if err := readJSONFile(blockedPath, &job); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			copies, loadErr := s.loadQueueJobCopiesStable(jobID)
			if loadErr != nil {
				return QueueJob{}, loadErr
			}
			if len(copies) == 0 {
				return QueueJob{}, os.ErrNotExist
			}
			current := canonicalQueueJobCopy(copies).job
			if parentSessionID != "" && strings.TrimSpace(current.ParentSessionID) != parentSessionID {
				return QueueJob{}, fmt.Errorf("queue job %s is not linked to parent session %s", current.ID, parentSessionID)
			}
			return QueueJob{}, fmt.Errorf("queue job %s is %s and is not a budget-paused blocked job", current.ID, current.Status)
		}
		return QueueJob{}, err
	}
	if job.ID != jobID {
		return QueueJob{}, fmt.Errorf("queue job %s id mismatch in blocked file: %s", jobID, job.ID)
	}
	if err := validateQueueJob(job); err != nil {
		return QueueJob{}, fmt.Errorf("queue job %s: %w", jobID, err)
	}
	if err := validateQueueJobStatusDirectory(job, QueueStatusBlocked); err != nil {
		return QueueJob{}, fmt.Errorf("queue job %s: %w", jobID, err)
	}
	if parentSessionID != "" && strings.TrimSpace(job.ParentSessionID) != parentSessionID {
		return QueueJob{}, fmt.Errorf("queue job %s is not linked to parent session %s", job.ID, parentSessionID)
	}
	childSessionID := strings.TrimSpace(job.SessionID)
	if childSessionID == "" {
		return QueueJob{}, fmt.Errorf("queue job %s has no linked child session and cannot be settled as budget-paused", job.ID)
	}
	state, err := s.LoadState(childSessionID)
	if err != nil {
		return QueueJob{}, fmt.Errorf("load child session %s for queue job %s: %w", childSessionID, job.ID, err)
	}
	if state.Status != StatusPaused || !IsChildBudgetPauseReason(state.PauseReason) {
		return QueueJob{}, fmt.Errorf("queue job %s child session %s is %s with pause reason %q; only budget-paused blocked jobs can be explicitly settled", job.ID, childSessionID, state.Status, state.PauseReason)
	}

	job = clearReapedQueueLease(job)
	job.Status = QueueStatusCancelled
	job.SessionStatus = state.Status
	job.StopReason = QueueStopReasonAgentStop
	job.LastError = strings.TrimSpace(lastError)
	if job.LastError == "" {
		job.LastError = "stopped by parent after child budget pause: " + state.PauseReason
	}
	if err := s.saveJobLocked(job); err != nil {
		return QueueJob{}, err
	}
	return job, nil
}

func (s *Store) StopQueuedJobWithReason(jobID, parentSessionID, lastError, stopReason string) (QueueJob, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.ensureQueueDirs(); err != nil {
		return QueueJob{}, err
	}
	if err := validateStoreID("queue job", jobID); err != nil {
		return QueueJob{}, err
	}
	parentSessionID = strings.TrimSpace(parentSessionID)
	if parentSessionID != "" {
		if err := validateStoreID("queue job parent session", parentSessionID); err != nil {
			return QueueJob{}, err
		}
	}
	queuedPath := s.queueJobPath(QueueStatusQueued, jobID)
	cancelledPath := s.queueJobPath(QueueStatusCancelled, jobID)
	var job QueueJob
	if err := readJSONFile(queuedPath, &job); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			copies, loadErr := s.loadQueueJobCopiesStable(jobID)
			if loadErr != nil {
				return QueueJob{}, loadErr
			}
			if len(copies) == 0 {
				return QueueJob{}, os.ErrNotExist
			}
			current := canonicalQueueJobCopy(copies).job
			if parentSessionID != "" && strings.TrimSpace(current.ParentSessionID) != parentSessionID {
				return QueueJob{}, fmt.Errorf("queue job %s is not linked to parent session %s", current.ID, parentSessionID)
			}
			return QueueJob{}, fmt.Errorf("queue job %s is %s and cannot be safely stopped", current.ID, current.Status)
		}
		return QueueJob{}, err
	}
	if job.ID != jobID {
		return QueueJob{}, fmt.Errorf("queue job %s id mismatch in queued file: %s", jobID, job.ID)
	}
	if err := validateQueueJob(job); err != nil {
		return QueueJob{}, fmt.Errorf("queue job %s: %w", jobID, err)
	}
	if err := validateQueueJobStatusDirectory(job, QueueStatusQueued); err != nil {
		return QueueJob{}, fmt.Errorf("queue job %s: %w", jobID, err)
	}
	if parentSessionID != "" && strings.TrimSpace(job.ParentSessionID) != parentSessionID {
		return QueueJob{}, fmt.Errorf("queue job %s is not linked to parent session %s", job.ID, parentSessionID)
	}
	previous := job
	now := time.Now().UTC().Format(time.RFC3339Nano)
	job.Status = QueueStatusCancelled
	job.UpdatedAt = now
	job.StopReason = strings.TrimSpace(stopReason)
	job.LastError = strings.TrimSpace(lastError)
	if job.LastError == "" {
		job.LastError = "stopped before worker claim"
	}
	if err := validateQueueJob(job); err != nil {
		return QueueJob{}, err
	}
	if err := fileutil.RenamePathNoSymlink(queuedPath, cancelledPath); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			copies, loadErr := s.loadQueueJobCopiesStable(jobID)
			if loadErr != nil {
				return QueueJob{}, loadErr
			}
			if len(copies) == 0 {
				return QueueJob{}, os.ErrNotExist
			}
			current := canonicalQueueJobCopy(copies).job
			return QueueJob{}, fmt.Errorf("queue job %s is %s and cannot be safely stopped", current.ID, current.Status)
		}
		return QueueJob{}, err
	}
	if err := s.writeJSONFile(cancelledPath, job); err != nil {
		if rollbackErr := fileutil.RenamePathNoSymlink(cancelledPath, queuedPath); rollbackErr != nil {
			return QueueJob{}, fmt.Errorf("%w; rollback stopped job: %v", err, rollbackErr)
		}
		if restoreErr := s.writeJSONFile(queuedPath, previous); restoreErr != nil {
			return QueueJob{}, fmt.Errorf("%w; restore queued job: %v", err, restoreErr)
		}
		return QueueJob{}, err
	}
	for _, status := range queueStatuses() {
		path := s.queueJobPath(status, job.ID)
		if path == cancelledPath {
			continue
		}
		_ = fileutil.RemoveFileNoSymlink(path)
	}
	return job, nil
}

func (s *Store) BlockQueuedJobForParentStop(jobID, parentSessionID string) (QueueJob, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.ensureQueueDirs(); err != nil {
		return QueueJob{}, err
	}
	if err := validateStoreID("queue job", jobID); err != nil {
		return QueueJob{}, err
	}
	parentSessionID = strings.TrimSpace(parentSessionID)
	if parentSessionID != "" {
		if err := validateStoreID("queue job parent session", parentSessionID); err != nil {
			return QueueJob{}, err
		}
	}
	queuedPath := s.queueJobPath(QueueStatusQueued, jobID)
	blockedPath := s.queueJobPath(QueueStatusBlocked, jobID)
	var job QueueJob
	if err := readJSONFile(queuedPath, &job); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			copies, loadErr := s.loadQueueJobCopiesStable(jobID)
			if loadErr != nil {
				return QueueJob{}, loadErr
			}
			if len(copies) == 0 {
				return QueueJob{}, os.ErrNotExist
			}
			current := canonicalQueueJobCopy(copies).job
			if parentSessionID != "" && strings.TrimSpace(current.ParentSessionID) != parentSessionID {
				return QueueJob{}, fmt.Errorf("queue job %s is not linked to parent session %s", current.ID, parentSessionID)
			}
			return QueueJob{}, fmt.Errorf("queue job %s is %s and cannot be blocked before worker claim", current.ID, current.Status)
		}
		return QueueJob{}, err
	}
	if job.ID != jobID {
		return QueueJob{}, fmt.Errorf("queue job %s id mismatch in queued file: %s", jobID, job.ID)
	}
	if err := validateQueueJob(job); err != nil {
		return QueueJob{}, fmt.Errorf("queue job %s: %w", jobID, err)
	}
	if err := validateQueueJobStatusDirectory(job, QueueStatusQueued); err != nil {
		return QueueJob{}, fmt.Errorf("queue job %s: %w", jobID, err)
	}
	if parentSessionID != "" && strings.TrimSpace(job.ParentSessionID) != parentSessionID {
		return QueueJob{}, fmt.Errorf("queue job %s is not linked to parent session %s", job.ID, parentSessionID)
	}
	previous := job
	now := time.Now().UTC().Format(time.RFC3339Nano)
	job.Status = QueueStatusBlocked
	job.UpdatedAt = now
	job.StopReason = QueueStopReasonParentStop
	job.LastError = "child job paused by parent stop before worker claim"
	if err := validateQueueJob(job); err != nil {
		return QueueJob{}, err
	}
	if err := fileutil.RenamePathNoSymlink(queuedPath, blockedPath); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			copies, loadErr := s.loadQueueJobCopiesStable(jobID)
			if loadErr != nil {
				return QueueJob{}, loadErr
			}
			if len(copies) == 0 {
				return QueueJob{}, os.ErrNotExist
			}
			current := canonicalQueueJobCopy(copies).job
			return QueueJob{}, fmt.Errorf("queue job %s is %s and cannot be blocked before worker claim", current.ID, current.Status)
		}
		return QueueJob{}, err
	}
	if err := s.writeJSONFile(blockedPath, job); err != nil {
		if rollbackErr := fileutil.RenamePathNoSymlink(blockedPath, queuedPath); rollbackErr != nil {
			return QueueJob{}, fmt.Errorf("%w; rollback blocked job: %v", err, rollbackErr)
		}
		if restoreErr := s.writeJSONFile(queuedPath, previous); restoreErr != nil {
			return QueueJob{}, fmt.Errorf("%w; restore queued job: %v", err, restoreErr)
		}
		return QueueJob{}, err
	}
	for _, status := range queueStatuses() {
		path := s.queueJobPath(status, job.ID)
		if path == blockedPath {
			continue
		}
		_ = fileutil.RemoveFileNoSymlink(path)
	}
	return job, nil
}

func (s *Store) RequeueParentStoppedJob(jobID, parentSessionID, restartPrompt string) (QueueJob, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.ensureQueueDirs(); err != nil {
		return QueueJob{}, err
	}
	if err := validateStoreID("queue job", jobID); err != nil {
		return QueueJob{}, err
	}
	parentSessionID = strings.TrimSpace(parentSessionID)
	if parentSessionID != "" {
		if err := validateStoreID("queue job parent session", parentSessionID); err != nil {
			return QueueJob{}, err
		}
	}
	blockedPath := s.queueJobPath(QueueStatusBlocked, jobID)
	queuedPath := s.queueJobPath(QueueStatusQueued, jobID)
	var job QueueJob
	if err := readJSONFile(blockedPath, &job); err != nil {
		return QueueJob{}, err
	}
	if job.ID != jobID {
		return QueueJob{}, fmt.Errorf("queue job %s id mismatch in blocked file: %s", jobID, job.ID)
	}
	if err := validateQueueJob(job); err != nil {
		return QueueJob{}, fmt.Errorf("queue job %s: %w", jobID, err)
	}
	if err := validateQueueJobStatusDirectory(job, QueueStatusBlocked); err != nil {
		return QueueJob{}, fmt.Errorf("queue job %s: %w", jobID, err)
	}
	if parentSessionID != "" && strings.TrimSpace(job.ParentSessionID) != parentSessionID {
		return QueueJob{}, fmt.Errorf("queue job %s is not linked to parent session %s", job.ID, parentSessionID)
	}
	if job.StopReason != QueueStopReasonParentStop || strings.TrimSpace(job.SessionID) != "" {
		return QueueJob{}, fmt.Errorf("queue job %s is not a parent-stopped pre-claim job", job.ID)
	}
	previous := job
	now := time.Now().UTC().Format(time.RFC3339Nano)
	job.Status = QueueStatusQueued
	job.UpdatedAt = now
	if strings.TrimSpace(restartPrompt) != "" {
		job.Prompt = strings.TrimSpace(job.Prompt) + "\n\nParent restart prompt:\n" + strings.TrimSpace(restartPrompt)
	}
	job.StopReason = ""
	job.LastError = ""
	job.SessionStatus = ""
	if err := validateQueueJob(job); err != nil {
		return QueueJob{}, err
	}
	if err := fileutil.RenamePathNoSymlink(blockedPath, queuedPath); err != nil {
		return QueueJob{}, err
	}
	if err := s.writeJSONFile(queuedPath, job); err != nil {
		if rollbackErr := fileutil.RenamePathNoSymlink(queuedPath, blockedPath); rollbackErr != nil {
			return QueueJob{}, fmt.Errorf("%w; rollback requeued job: %v", err, rollbackErr)
		}
		if restoreErr := s.writeJSONFile(blockedPath, previous); restoreErr != nil {
			return QueueJob{}, fmt.Errorf("%w; restore blocked job: %v", err, restoreErr)
		}
		return QueueJob{}, err
	}
	for _, status := range queueStatuses() {
		path := s.queueJobPath(status, job.ID)
		if path == queuedPath {
			continue
		}
		_ = fileutil.RemoveFileNoSymlink(path)
	}
	return job, nil
}

func (s *Store) saveJobLocked(job QueueJob) error {
	if strings.TrimSpace(job.Status) == "" {
		job.Status = QueueStatusQueued
	}
	now := time.Now().UTC().Format(time.RFC3339Nano)
	if job.SchemaVersion == 0 {
		job.SchemaVersion = 1
	}
	if job.CreatedAt == "" {
		job.CreatedAt = now
	}
	job.UpdatedAt = now
	if err := validateQueueJob(job); err != nil {
		return err
	}
	if err := s.ensureQueueDirs(); err != nil {
		return err
	}
	target := s.queueJobPath(job.Status, job.ID)
	if err := s.writeJSONFile(target, job); err != nil {
		return err
	}
	for _, status := range queueStatuses() {
		path := s.queueJobPath(status, job.ID)
		if path == target {
			continue
		}
		_ = fileutil.RemoveFileNoSymlink(path)
	}
	return nil
}

func (s *Store) LoadJob(jobID string) (QueueJob, error) {
	var job QueueJob
	if err := validateStoreID("queue job", jobID); err != nil {
		return job, err
	}
	copies, err := s.loadQueueJobCopiesStable(jobID)
	if err != nil {
		return QueueJob{}, err
	}
	if len(copies) == 0 {
		return QueueJob{}, os.ErrNotExist
	}
	canonical := canonicalQueueJobCopy(copies)
	_ = s.removeDuplicateQueueJobCopies(copies, canonical.path)
	job = canonical.job
	if repaired, changed, err := s.reconcileQueueJobSession(job); err != nil {
		return QueueJob{}, err
	} else if changed {
		job = repaired
	}
	return job, nil
}

// LoadJobCoordinationSnapshot reads the canonical queue fact while holding the
// same durable claim lock as ClaimNextQueuedJob. The returned snapshot does not
// reconcile the linked child session or rewrite queue files; it is intended for
// parent coordination checks that must not observe the queued -> running rename
// before the claimed lease snapshot has been written.
func (s *Store) LoadJobCoordinationSnapshot(jobID string) (QueueJob, error) {
	if err := validateStoreID("queue job", jobID); err != nil {
		return QueueJob{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	lockPath := filepath.Join(s.queueRoot(), "claim.lock")
	var job QueueJob
	err := s.withFileLock(lockPath, func() error {
		var err error
		job, err = s.loadQueueJobForCoordinationLocked(jobID)
		return err
	})
	return job, err
}

func (s *Store) ListJobs(limit int) ([]QueueJob, error) {
	return s.listJobs(limit, "", queueJobReconcileFull)
}

func (s *Store) ListJobsSnapshot(limit int) ([]QueueJob, error) {
	return s.listJobs(limit, "", queueJobReconcileNone)
}

func (s *Store) ListJobsStatusSnapshot(limit int) ([]QueueJob, error) {
	return s.listJobs(limit, "", queueJobReconcileStatus)
}

func (s *Store) ListJobsPage(limit, offset int) ([]QueueJob, int, error) {
	items, err := s.listJobs(-1, "", queueJobReconcileFull)
	if err != nil {
		return nil, 0, err
	}
	return pageQueueJobs(items, limit, offset), len(items), nil
}

func (s *Store) ListJobsPageSnapshot(limit, offset int) ([]QueueJob, int, error) {
	items, err := s.listJobs(-1, "", queueJobReconcileNone)
	if err != nil {
		return nil, 0, err
	}
	return pageQueueJobs(items, limit, offset), len(items), nil
}

func pageQueueJobs(items []QueueJob, limit, offset int) []QueueJob {
	total := len(items)
	if limit <= 0 {
		limit = 20
	}
	if offset < 0 {
		offset = 0
	}
	if offset >= total {
		return []QueueJob{}
	}
	end := offset + limit
	if end > total {
		end = total
	}
	return items[offset:end]
}

func (s *Store) ListJobsByParent(parentSessionID string, limit int) ([]QueueJob, error) {
	return s.listJobs(limit, parentSessionID, queueJobReconcileFull)
}

func (s *Store) ListJobsByParentSnapshot(parentSessionID string, limit int) ([]QueueJob, error) {
	return s.listJobs(limit, parentSessionID, queueJobReconcileNone)
}

func (s *Store) ListJobsByParentStatusSnapshot(parentSessionID string, limit int) ([]QueueJob, error) {
	return s.listJobs(limit, parentSessionID, queueJobReconcileStatus)
}

type queueJobReconcileMode int

const (
	queueJobReconcileNone queueJobReconcileMode = iota
	queueJobReconcileStatus
	queueJobReconcileFull
)

func (s *Store) listJobs(limit int, parentSessionID string, reconcile queueJobReconcileMode) ([]QueueJob, error) {
	if limit == 0 {
		limit = 100
	}
	all := limit < 0
	copies, err := s.listQueueJobCopiesStable()
	if err != nil {
		return nil, err
	}
	byID := make(map[string][]queueJobCopy)
	for _, copy := range copies {
		byID[copy.job.ID] = append(byID[copy.job.ID], copy)
	}
	var metaIndex *queueSessionMetadataIndex
	if reconcile == queueJobReconcileStatus {
		index, err := s.buildQueueSessionMetadataIndex()
		if err != nil {
			return nil, err
		}
		metaIndex = &index
	}
	out := make([]QueueJob, 0, len(byID))
	for _, group := range byID {
		canonical := canonicalQueueJobCopy(group)
		_ = s.removeDuplicateQueueJobCopies(group, canonical.path)
		job := canonical.job
		if parentSessionID != "" && job.ParentSessionID != parentSessionID {
			continue
		}
		switch reconcile {
		case queueJobReconcileFull:
			if repaired, changed, err := s.reconcileQueueJobSession(job); err != nil {
				return nil, err
			} else if changed {
				job = repaired
			}
		case queueJobReconcileStatus:
			repaired, err := s.reconcileQueueJobSessionStatusSnapshot(job, metaIndex)
			if err != nil {
				return nil, err
			}
			job = repaired
		}
		out = append(out, job)
	}
	sort.Slice(out, func(i, j int) bool {
		if parentSessionID != "" {
			if out[i].CreatedAt == out[j].CreatedAt {
				return out[i].ID < out[j].ID
			}
			return out[i].CreatedAt < out[j].CreatedAt
		}
		if out[i].UpdatedAt == out[j].UpdatedAt {
			return out[i].CreatedAt > out[j].CreatedAt
		}
		return out[i].UpdatedAt > out[j].UpdatedAt
	})
	if !all && len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

type queueJobCopy struct {
	status string
	path   string
	job    QueueJob
}

func (s *Store) loadQueueJobCopiesStable(jobID string) ([]queueJobCopy, error) {
	var lastErr error
	for attempt := 0; attempt < 4; attempt++ {
		copies, err := s.loadQueueJobCopies(jobID)
		if err == nil || !isQueueStatusDirectoryMismatch(err) {
			return copies, err
		}
		lastErr = err
		time.Sleep(5 * time.Millisecond)
	}
	return nil, lastErr
}

func (s *Store) listQueueJobCopiesStable() ([]queueJobCopy, error) {
	var lastErr error
	for attempt := 0; attempt < 4; attempt++ {
		copies, err := s.listQueueJobCopies()
		if err == nil || !isQueueStatusDirectoryMismatch(err) {
			return copies, err
		}
		lastErr = err
		time.Sleep(5 * time.Millisecond)
	}
	return nil, lastErr
}

func isQueueStatusDirectoryMismatch(err error) bool {
	return err != nil && strings.Contains(err.Error(), "does not match queue directory")
}

func (s *Store) loadQueueJobCopies(jobID string) ([]queueJobCopy, error) {
	var copies []queueJobCopy
	for _, status := range queueStatuses() {
		path := s.queueJobPath(status, jobID)
		var job QueueJob
		err := readJSONFile(path, &job)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if job.ID != jobID {
			continue
		}
		if err := validateQueueJob(job); err != nil {
			return nil, fmt.Errorf("queue job %s: %w", filepath.Base(path), err)
		}
		if err := validateQueueJobStatusDirectory(job, status); err != nil {
			return nil, fmt.Errorf("queue job %s: %w", filepath.Base(path), err)
		}
		copies = append(copies, queueJobCopy{status: status, path: path, job: job})
	}
	return copies, nil
}

func (s *Store) listQueueJobCopies() ([]queueJobCopy, error) {
	var out []queueJobCopy
	for _, status := range queueStatuses() {
		dir := s.queueStatusDir(status)
		entries, err := os.ReadDir(dir)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			return nil, err
		}
		for _, entry := range entries {
			if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".json") {
				continue
			}
			if _, ok := queueJobIDFromFilename(entry.Name()); !ok {
				continue
			}
			var job QueueJob
			path := filepath.Join(dir, entry.Name())
			if err := readJSONFile(path, &job); err != nil {
				if errors.Is(err, os.ErrNotExist) {
					continue
				}
				return nil, fmt.Errorf("queue job %s: %w", entry.Name(), err)
			}
			jobID := strings.TrimSuffix(entry.Name(), ".json")
			if job.ID != jobID {
				continue
			}
			if err := validateQueueJob(job); err != nil {
				return nil, fmt.Errorf("queue job %s: %w", entry.Name(), err)
			}
			if err := validateQueueJobStatusDirectory(job, status); err != nil {
				return nil, fmt.Errorf("queue job %s: %w", entry.Name(), err)
			}
			out = append(out, queueJobCopy{status: status, path: path, job: job})
		}
	}
	return out, nil
}

func canonicalQueueJobCopy(copies []queueJobCopy) queueJobCopy {
	if len(copies) == 0 {
		return queueJobCopy{}
	}
	best := copies[0]
	for _, candidate := range copies[1:] {
		if compareQueueJobCopies(candidate, best) > 0 {
			best = candidate
		}
	}
	return best
}

func compareQueueJobCopies(a, b queueJobCopy) int {
	if rankA, rankB := queueStatusPrecedence(a.job.Status), queueStatusPrecedence(b.job.Status); rankA != rankB {
		if rankA > rankB {
			return 1
		}
		return -1
	}
	if timeA, timeB := queueJobFactTime(a.job), queueJobFactTime(b.job); !timeA.Equal(timeB) {
		if timeA.After(timeB) {
			return 1
		}
		return -1
	}
	if orderA, orderB := queueStatusOrder(a.status), queueStatusOrder(b.status); orderA != orderB {
		if orderA > orderB {
			return 1
		}
		return -1
	}
	if a.path > b.path {
		return 1
	}
	if a.path < b.path {
		return -1
	}
	return 0
}

func queueStatusPrecedence(status string) int {
	switch status {
	case QueueStatusCompleted, QueueStatusCancelled, QueueStatusFailed:
		return 4
	case QueueStatusBlocked:
		return 3
	case QueueStatusRunning:
		return 2
	case QueueStatusQueued:
		return 1
	default:
		return 0
	}
}

func queueStatusOrder(status string) int {
	for index, allowed := range queueStatuses() {
		if allowed == status {
			return index
		}
	}
	return -1
}

func queueJobFactTime(job QueueJob) time.Time {
	for _, value := range []string{job.UpdatedAt, job.HeartbeatAt, job.ClaimedAt, job.CreatedAt} {
		if parsed, err := time.Parse(time.RFC3339Nano, value); err == nil {
			return parsed
		}
	}
	return time.Time{}
}

func queueJobIDFromFilename(name string) (string, bool) {
	if !strings.HasSuffix(name, ".json") {
		return "", false
	}
	jobID := strings.TrimSuffix(name, ".json")
	if err := validateStoreID("queue job", jobID); err != nil {
		return "", false
	}
	return jobID, true
}

func (s *Store) removeDuplicateQueueJobCopies(copies []queueJobCopy, keepPath string) error {
	for _, copy := range copies {
		if copy.path == keepPath {
			continue
		}
		if err := fileutil.RemoveFileNoSymlink(copy.path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return nil
}

func (s *Store) DeleteSessionTree(sessionID string) error {
	if _, err := s.LoadMetadata(sessionID); err != nil {
		return err
	}

	summaries, err := s.listAllSessions(false)
	if err != nil {
		return err
	}
	targets := map[string]struct{}{sessionID: {}}
	changed := true
	for changed {
		changed = false
		for _, item := range summaries {
			if _, ok := targets[item.ID]; ok {
				continue
			}
			if _, ok := targets[item.ParentSessionID]; ok {
				targets[item.ID] = struct{}{}
				changed = true
				continue
			}
			if _, ok := targets[item.RootSessionID]; ok {
				targets[item.ID] = struct{}{}
				changed = true
			}
		}
	}
	jobs, err := s.listJobs(0, "", queueJobReconcileNone)
	if err != nil {
		return err
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	for id := range targets {
		path, err := s.sessionPath(id)
		if err != nil {
			return err
		}
		if err := fileutil.RemoveDirAllNoSymlink(path); err != nil {
			return err
		}
	}
	for _, job := range jobs {
		if _, ok := targets[job.ParentSessionID]; ok {
			if err := s.deleteJobLocked(job.ID); err != nil {
				return err
			}
			continue
		}
		if _, ok := targets[job.SessionID]; ok {
			if err := s.deleteJobLocked(job.ID); err != nil {
				return err
			}
			continue
		}
		if _, ok := targets[job.RootSessionID]; ok {
			if err := s.deleteJobLocked(job.ID); err != nil {
				return err
			}
		}
	}
	return nil
}

func (s *Store) ClearHistory() error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if err := s.EnsureRoot(); err != nil {
		return err
	}
	entries, err := os.ReadDir(s.root)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	for _, entry := range entries {
		path := filepath.Join(s.root, entry.Name())
		if entry.Type().IsRegular() {
			if err := fileutil.RemoveFileNoSymlink(path); err != nil {
				return err
			}
			continue
		}
		if err := fileutil.RemoveDirAllNoSymlink(path); err != nil {
			return err
		}
	}
	return s.EnsureRoot()
}

func (s *Store) deleteJobLocked(jobID string) error {
	if err := validateStoreID("queue job", jobID); err != nil {
		return err
	}
	var coordinationErr error
	if job, err := s.loadQueueJobForCoordinationLocked(jobID); err == nil {
		if err := s.removeDeletedJobFromParentCoordinationLocked(job); err != nil {
			coordinationErr = err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		// Malformed queue files are still deletable for recovery. If we cannot
		// trust their parent metadata, fall back to raw file cleanup below.
	}
	for _, status := range queueStatuses() {
		path := s.queueJobPath(status, jobID)
		if err := fileutil.RemoveFileNoSymlink(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return coordinationErr
}

func (s *Store) loadQueueJobForCoordinationLocked(jobID string) (QueueJob, error) {
	copies, err := s.loadQueueJobCopiesStable(jobID)
	if err != nil {
		return QueueJob{}, err
	}
	if len(copies) == 0 {
		return QueueJob{}, os.ErrNotExist
	}
	return canonicalQueueJobCopy(copies).job, nil
}

func (s *Store) removeDeletedJobFromParentCoordinationLocked(job QueueJob) error {
	parentSessionID := strings.TrimSpace(job.ParentSessionID)
	jobID := strings.TrimSpace(job.ID)
	if parentSessionID == "" || jobID == "" {
		return nil
	}
	path, err := s.sessionPath(parentSessionID, "parent-coordination.json")
	if err != nil {
		return err
	}
	lockPath, err := s.sessionPath(parentSessionID, "parent-coordination.lock")
	if err != nil {
		return err
	}
	if _, err := os.Lstat(path); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	return s.withFileLock(lockPath, func() error {
		var coordination ParentCoordination
		if err := readJSONFile(path, &coordination); err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return nil
			}
			return err
		}
		if strings.TrimSpace(coordination.ParentSessionID) == "" {
			return nil
		}
		if err := normalizeParentCoordinationWaitMode(&coordination); err != nil {
			return fmt.Errorf("validate parent-coordination.json: %w", err)
		}
		if err := validateParentCoordination(parentSessionID, coordination); err != nil {
			return fmt.Errorf("validate parent-coordination.json: %w", err)
		}
		coordination.UnresolvedQueueJobs = removeStringValue(coordination.UnresolvedQueueJobs, jobID)
		coordination.WaitingApprovalQueueJobs = removeStringValue(coordination.WaitingApprovalQueueJobs, jobID)
		coordination.CompletedQueueJobs = removeStringValue(coordination.CompletedQueueJobs, jobID)
		coordination.FailedQueueJobs = removeStringValue(coordination.FailedQueueJobs, jobID)
		coordination.CancelledQueueJobs = removeStringValue(coordination.CancelledQueueJobs, jobID)
		coordination.Parked = shouldParkParentCoordination(coordination)
		coordination.UpdatedAt = time.Now().UTC().Format(time.RFC3339Nano)
		if err := normalizeAndValidateParentCoordination(parentSessionID, &coordination); err != nil {
			return fmt.Errorf("validate parent-coordination.json: %w", err)
		}
		return s.writeJSONFile(path, coordination)
	})
}

func (s *Store) ClaimNextQueuedJob() (QueueJob, bool, error) {
	return s.ClaimNextQueuedJobWithLimit(0)
}

func (s *Store) ClaimNextQueuedJobWithLimit(maxActiveChildren int) (QueueJob, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.ensureQueueDirs(); err != nil {
		return QueueJob{}, false, err
	}
	var claimed QueueJob
	var ok bool
	lockPath := filepath.Join(s.queueRoot(), "claim.lock")
	err := s.withFileLock(lockPath, func() error {
		var claimErr error
		claimed, ok, claimErr = s.claimNextQueuedJobLocked(maxActiveChildren)
		return claimErr
	})
	return claimed, ok, err
}

func (s *Store) claimNextQueuedJobLocked(maxActiveChildren int) (QueueJob, bool, error) {
	dir := s.queueStatusDir(QueueStatusQueued)
	entries, err := os.ReadDir(dir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return QueueJob{}, false, nil
		}
		return QueueJob{}, false, err
	}
	type candidate struct {
		name string
		job  QueueJob
	}
	var candidates []candidate
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}
		if _, ok := queueJobIDFromFilename(entry.Name()); !ok {
			continue
		}
		var job QueueJob
		if err := readJSONFile(filepath.Join(dir, entry.Name()), &job); err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			return QueueJob{}, false, fmt.Errorf("queue job %s: %w", entry.Name(), err)
		}
		jobID := strings.TrimSuffix(entry.Name(), ".json")
		if job.ID != jobID {
			continue
		}
		if err := validateQueueJob(job); err != nil {
			return QueueJob{}, false, fmt.Errorf("queue job %s: %w", entry.Name(), err)
		}
		if err := validateQueueJobStatusDirectory(job, QueueStatusQueued); err != nil {
			return QueueJob{}, false, fmt.Errorf("queue job %s: %w", entry.Name(), err)
		}
		candidates = append(candidates, candidate{name: entry.Name(), job: job})
	}
	sort.Slice(candidates, func(i, j int) bool {
		if candidates[i].job.CreatedAt == candidates[j].job.CreatedAt {
			return candidates[i].name < candidates[j].name
		}
		return candidates[i].job.CreatedAt < candidates[j].job.CreatedAt
	})
	activeByRoot, err := s.activeRunningQueueJobsByRootLocked()
	if err != nil {
		return QueueJob{}, false, err
	}
	directByRoot, err := s.activeDirectChildReservationsByRootLocked()
	if err != nil {
		return QueueJob{}, false, err
	}
	for _, candidate := range candidates {
		rootID := strings.TrimSpace(candidate.job.RootSessionID)
		if rootID == "" {
			rootID = strings.TrimSpace(candidate.job.ParentSessionID)
		}
		if maxActiveChildren > 0 && activeByRoot[rootID]+directByRoot[rootID] >= maxActiveChildren {
			continue
		}
		from := filepath.Join(dir, candidate.name)
		to := filepath.Join(s.queueStatusDir(QueueStatusRunning), candidate.name)
		if s.beforeQueueClaimRename != nil {
			if err := s.beforeQueueClaimRename(from, to, candidate.job); err != nil {
				return QueueJob{}, false, err
			}
		}
		if err := fileutil.RenamePathNoSymlink(from, to); err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			return QueueJob{}, false, err
		}
		job := candidate.job
		now := time.Now().UTC().Format(time.RFC3339Nano)
		job.Status = QueueStatusRunning
		job.UpdatedAt = now
		applyQueueLease(&job, now)
		if s.beforeQueueClaimLeaseWrite != nil {
			if err := s.beforeQueueClaimLeaseWrite(from, to, job); err != nil {
				if rollbackErr := s.rollbackFailedQueueClaim(to, candidate.job); rollbackErr != nil {
					return QueueJob{}, false, fmt.Errorf("%w; rollback failed: %v", err, rollbackErr)
				}
				return QueueJob{}, false, err
			}
		}
		if err := s.writeJSONFile(to, job); err != nil {
			if rollbackErr := s.rollbackFailedQueueClaim(to, candidate.job); rollbackErr != nil {
				return QueueJob{}, false, fmt.Errorf("%w; rollback failed: %v", err, rollbackErr)
			}
			return QueueJob{}, false, err
		}
		activeByRoot[rootID]++
		return job, true, nil
	}
	return QueueJob{}, false, nil
}

func (s *Store) activeRunningQueueJobsByRootLocked() (map[string]int, error) {
	counts := map[string]int{}
	now := time.Now().UTC()
	dir := s.queueStatusDir(QueueStatusRunning)
	entries, err := os.ReadDir(dir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return counts, nil
		}
		return nil, err
	}
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}
		var job QueueJob
		if err := readJSONFile(filepath.Join(dir, entry.Name()), &job); err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			return nil, err
		}
		if job.Status != QueueStatusRunning {
			continue
		}
		if linkedID := strings.TrimSpace(job.SessionID); linkedID != "" {
			if state, stateErr := s.LoadState(linkedID); stateErr == nil && IsHumanWaitState(state) && !queueResumeClaimIsPendingChildStart(job, state, now) {
				// A child parked awaiting human approval or user input has yielded
				// its active execution slot even if a crash occurred before the
				// worker moved running/<job>.json into blocked/.
				continue
			}
		}
		rootID := strings.TrimSpace(job.RootSessionID)
		if rootID == "" {
			rootID = strings.TrimSpace(job.ParentSessionID)
		}
		counts[rootID]++
	}
	return counts, nil
}

func (s *Store) rollbackFailedQueueClaim(runningPath string, queuedJob QueueJob) error {
	queuedJob.Status = QueueStatusQueued
	queuedJob.ClaimedBy = ""
	queuedJob.ClaimedAt = ""
	queuedJob.HeartbeatAt = ""
	queuedJob.WorkerPID = 0
	queuedJob.ProcessStartID = ""
	queuedJob.SessionID = ""
	queuedJob.SessionStatus = ""
	queuedJob.EffectiveWorkdir = ""
	queuedJob.VisiblePaths = nil
	queuedJob.FinalText = ""
	queuedJob.LastError = ""
	if err := validateQueueJob(queuedJob); err != nil {
		return fmt.Errorf("validate queued rollback job: %w", err)
	}
	queuedPath := s.queueJobPath(QueueStatusQueued, queuedJob.ID)
	if err := s.writeJSONFile(queuedPath, queuedJob); err != nil {
		return fmt.Errorf("restore queued job: %w", err)
	}
	if err := fileutil.RemoveFileNoSymlink(runningPath); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("remove running claim: %w", err)
	}
	return nil
}

func (s *Store) RefreshQueueJobHeartbeat(jobID string) (QueueJob, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := validateStoreID("queue job", jobID); err != nil {
		return QueueJob{}, err
	}
	if err := s.ensureQueueDirs(); err != nil {
		return QueueJob{}, err
	}
	lockPath := filepath.Join(s.queueRoot(), "claim.lock")
	var job QueueJob
	// The read-modify-write runs under the durable queue lock so a concurrent
	// process cannot settle (and delete) running/<job>.json between the read and
	// the write; otherwise the write would recreate a ghost running copy.
	err := s.withFileLock(lockPath, func() error {
		var err error
		job, err = s.refreshQueueJobHeartbeatLocked(jobID)
		return err
	})
	if err != nil {
		return QueueJob{}, err
	}
	return job, nil
}

func (s *Store) WriteArtifact(sessionID, relativePath string, payload any) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	artifactPath, err := validateStoreRelativePath("artifact", relativePath)
	if err != nil {
		return "", err
	}
	path, err := s.sessionPath(sessionID, "artifacts", artifactPath)
	if err != nil {
		return "", err
	}
	if err := s.writeJSONFile(path, payload); err != nil {
		return "", err
	}
	return path, nil
}

// WriteArtifactNoReplace persists immutable artifact evidence. Unlike
// WriteArtifact, it fails when the target already exists so a later run cannot
// silently rewrite a path referenced by an earlier durable event.
func (s *Store) WriteArtifactNoReplace(sessionID, relativePath string, payload any) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	artifactPath, err := validateStoreRelativePath("artifact", relativePath)
	if err != nil {
		return "", err
	}
	path, err := s.sessionPath(sessionID, "artifacts", artifactPath)
	if err != nil {
		return "", err
	}
	data, err := json.MarshalIndent(payload, "", "  ")
	if err != nil {
		return "", err
	}
	data = append(data, '\n')
	if err := s.writeBytesFileNoReplace(path, data); err != nil {
		return "", err
	}
	return path, nil
}

func (s *Store) ReadArtifact(sessionID, relativePath string, target any) error {
	artifactPath, err := validateStoreRelativePath("artifact", relativePath)
	if err != nil {
		return err
	}
	path, err := s.sessionPath(sessionID, "artifacts", artifactPath)
	if err != nil {
		return err
	}
	return readJSONFile(path, target)
}

func (s *Store) WriteTranscript(sessionID, name string, messages []Message) (string, error) {
	if err := validateMessages(messages); err != nil {
		return "", fmt.Errorf("validate transcript messages: %w", err)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	transcriptPath, err := validateStoreRelativePath("transcript", name)
	if err != nil {
		return "", err
	}
	path, err := s.sessionPath(sessionID, "artifacts", "transcripts", transcriptPath)
	if err != nil {
		return "", err
	}
	if err := s.writeJSONL(path, messages); err != nil {
		return "", err
	}
	return path, nil
}

// WriteTranscriptNoReplace writes an immutable transcript snapshot. A name
// collision is an error and leaves the existing evidence byte-for-byte intact.
func (s *Store) WriteTranscriptNoReplace(sessionID, name string, messages []Message) (string, error) {
	if err := validateMessages(messages); err != nil {
		return "", fmt.Errorf("validate transcript messages: %w", err)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	transcriptPath, err := validateStoreRelativePath("transcript", name)
	if err != nil {
		return "", err
	}
	path, err := s.sessionPath(sessionID, "artifacts", "transcripts", transcriptPath)
	if err != nil {
		return "", err
	}
	var data bytes.Buffer
	encoder := json.NewEncoder(&data)
	for _, message := range messages {
		if err := encoder.Encode(message); err != nil {
			return "", err
		}
	}
	if err := s.writeBytesFileNoReplace(path, data.Bytes()); err != nil {
		return "", err
	}
	delete(s.jsonlValidated, path)
	return path, nil
}

func NewSessionID() string {
	now := time.Now().UTC().Format("20060102-150405")
	buf := make([]byte, 3)
	if _, err := rand.Read(buf); err != nil {
		return now + "-fallback"
	}
	return now + "-" + hex.EncodeToString(buf)
}

func NewQueueJobID() string {
	return newRecordID("job")
}

func applyQueueLease(job *QueueJob, now string) {
	if job.ClaimedBy == "" {
		job.ClaimedBy = "process:" + queueProcessStartID
	}
	if job.ClaimedAt == "" {
		job.ClaimedAt = now
	}
	job.HeartbeatAt = now
	if job.WorkerPID == 0 {
		job.WorkerPID = os.Getpid()
	}
	if job.ProcessStartID == "" {
		job.ProcessStartID = queueProcessStartID
	}
}

func NewMessage(role, text string) Message {
	return Message{
		ID:        newRecordID("msg"),
		Role:      role,
		Text:      text,
		CreatedAt: time.Now().UTC().Format(time.RFC3339Nano),
	}
}

func NewAssistantMessage(text, thinking string, toolCalls []ToolCall) Message {
	return Message{
		ID:        newRecordID("msg"),
		Role:      "assistant",
		Text:      text,
		Thinking:  thinking,
		ToolCalls: toolCalls,
		CreatedAt: time.Now().UTC().Format(time.RFC3339Nano),
	}
}

func NewToolMessage(results []ToolResult) Message {
	return Message{
		ID:          newRecordID("msg"),
		Role:        "tool",
		ToolResults: results,
		CreatedAt:   time.Now().UTC().Format(time.RFC3339Nano),
	}
}

func NewSteerRequest(text string, interrupt bool) SteerRequest {
	return NewSteerRequestWithSource("cli", text, interrupt)
}

func NewSteerRequestWithSource(source, text string, interrupt bool) SteerRequest {
	if strings.TrimSpace(source) == "" {
		source = "cli"
	}
	return SteerRequest{
		ID:        newRecordID("steer"),
		CreatedAt: time.Now().UTC().Format(time.RFC3339Nano),
		Source:    source,
		Text:      text,
		Interrupt: interrupt,
		Status:    SteerStatusPending,
	}
}

func backgroundStatusCategoryForQueueJob(job QueueJob) string {
	switch job.Status {
	case QueueStatusCompleted:
		return TaskReportStatusCompleted
	case QueueStatusFailed, QueueStatusCancelled:
		return TaskReportStatusFailed
	case QueueStatusBlocked:
		if job.StopReason == QueueStopReasonHumanWait || (job.TaskReport != nil && (job.TaskReport.Status == TaskReportStatusWaitingApproval || job.TaskReport.Status == TaskReportStatusWaitingInput)) {
			return TaskReportStatusWaitingApproval
		}
		return TaskReportStatusBlocked
	default:
		return job.Status
	}
}

func NewBackgroundNotification(job QueueJob) BackgroundNotification {
	finalText := job.FinalText
	if job.TaskReport != nil && strings.TrimSpace(job.TaskReport.FinalReply) != "" {
		finalText = job.TaskReport.FinalReply
	}
	notification := BackgroundNotification{
		ID:               newRecordID("bg"),
		CreatedAt:        time.Now().UTC().Format(time.RFC3339Nano),
		Source:           BackgroundSourceQueue,
		QueueJobID:       job.ID,
		SessionID:        job.SessionID,
		AgentName:        job.AgentName,
		AgentRole:        job.AgentRole,
		ToolProfile:      job.ToolProfile,
		Provider:         job.Provider,
		Model:            job.Model,
		ProviderOptions:  job.ProviderOptions,
		IsolationMode:    job.IsolationMode,
		Status:           job.Status,
		SessionStatus:    job.SessionStatus,
		RequestedWorkdir: job.RequestedWorkdir,
		EffectiveWorkdir: job.EffectiveWorkdir,
		VisiblePaths:     append([]string(nil), job.VisiblePaths...),
		FinalText:        finalText,
		StopReason:       job.StopReason,
		LastError:        job.LastError,
		ResumeParent:     job.ResumeParent,
		DeliveryStatus:   BackgroundNotificationPending,
		StatusCategory:   backgroundStatusCategoryForQueueJob(job),
		TaskReport:       CloneTaskReport(job.TaskReport),
		EffectiveBudget:  CloneEffectiveBudget(job.EffectiveBudget),
	}
	if job.Status == QueueStatusBlocked && job.EffectiveBudget != nil && job.EffectiveBudget.Status == BudgetStatusExhausted {
		notification.AvailableActions = []string{"extend_resume", "cancel_settle", "inspect"}
	}
	return notification
}

func NewChildSessionNotification(meta SessionMetadata, state State, report *TaskReport, visiblePaths []string) BackgroundNotification {
	status := QueueStatusBlocked
	statusCategory := TaskReportStatusBlocked
	stopReason := ""
	switch state.Status {
	case StatusCompleted:
		status = QueueStatusCompleted
		statusCategory = TaskReportStatusCompleted
	case StatusFailed:
		status = QueueStatusFailed
		statusCategory = TaskReportStatusFailed
	case StatusCancelled:
		status = QueueStatusCancelled
		statusCategory = TaskReportStatusFailed
		stopReason = QueueStopReasonAgentStop
	default:
		if IsHumanWaitState(state) {
			statusCategory = TaskReportStatusWaitingApproval
			stopReason = QueueStopReasonHumanWait
		}
	}
	finalText := state.LastAssistantExcerpt
	if report != nil && strings.TrimSpace(report.FinalReply) != "" {
		finalText = report.FinalReply
	}
	return BackgroundNotification{
		ID:               newRecordID("bg"),
		CreatedAt:        time.Now().UTC().Format(time.RFC3339Nano),
		Source:           BackgroundSourceChildSession,
		QueueJobID:       meta.QueueJobID,
		SessionID:        meta.ID,
		AgentName:        meta.AgentName,
		AgentRole:        meta.AgentRole,
		ToolProfile:      meta.ToolProfile,
		Provider:         meta.Provider,
		Model:            meta.Model,
		ProviderOptions:  meta.ProviderOptions,
		Status:           status,
		SessionStatus:    state.Status,
		RequestedWorkdir: firstNonEmpty(meta.RequestedWorkdir, meta.Workdir),
		EffectiveWorkdir: meta.Workdir,
		VisiblePaths:     append([]string(nil), visiblePaths...),
		FinalText:        finalText,
		StopReason:       stopReason,
		LastError:        state.LastError,
		DeliveryStatus:   BackgroundNotificationPending,
		StatusCategory:   statusCategory,
		TaskReport:       CloneTaskReport(report),
		EffectiveBudget:  CloneEffectiveBudget(meta.EffectiveBudget),
	}
}

// NewCoordinationDeadlockNotification builds a pending background notification
// that wakes a parked parent when its outstanding child work can no longer make
// progress on its own. It carries no queue job id (it is a runtime liveness
// signal, not a job result); the guidance text lands in the parent context via
// the normal background drain so the model can decide how to proceed.
func NewCoordinationDeadlockNotification(parentSessionID, reason string) BackgroundNotification {
	return BackgroundNotification{
		ID:             newRecordID("bg"),
		CreatedAt:      time.Now().UTC().Format(time.RFC3339Nano),
		Source:         BackgroundSourceCoordinationDeadlock,
		SessionID:      parentSessionID,
		Status:         "coordination_deadlock",
		FinalText:      reason + ". No background child work can advance on its own. Decide how to proceed: re-prompt running or resumable child work to converge with agent_prompt, stop queued or budget-paused blocked work that is no longer needed with agent_stop, or continue the remaining audit yourself in this session.",
		DeliveryStatus: BackgroundNotificationPending,
	}
}

func (s *Store) writeJSONFile(path string, payload any) error {
	data, err := json.MarshalIndent(payload, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	return s.writeBytesFile(path, data)
}

func (s *Store) writeJSONFileNoReplace(path string, payload any) error {
	data, err := json.MarshalIndent(payload, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	return s.writeBytesFileNoReplace(path, data)
}

func (s *Store) loadHarnessReminderIndexLocked(sessionID string) (harnessReminderIndex, string, bool, error) {
	path, err := s.sessionPath(sessionID, "control", "harness_reminders.json")
	if err != nil {
		return harnessReminderIndex{}, "", false, err
	}
	var index harnessReminderIndex
	if err := readJSONFile(path, &index); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return harnessReminderIndex{SchemaVersion: harnessReminderIndexSchemaVersion}, path, false, nil
		}
		return harnessReminderIndex{}, path, false, fmt.Errorf("load harness reminder index: %w", err)
	}
	if err := validateHarnessReminderIndex(index); err != nil {
		return harnessReminderIndex{}, path, true, err
	}
	return index, path, true, nil
}

func validateHarnessReminderIndex(index harnessReminderIndex) error {
	if index.SchemaVersion != harnessReminderIndexSchemaVersion {
		return fmt.Errorf("validate harness reminder index: unsupported schema_version %d", index.SchemaVersion)
	}
	seen := make(map[string]struct{}, len(index.Entries))
	for i, entry := range index.Entries {
		kind := strings.TrimSpace(entry.Kind)
		signature := strings.TrimSpace(entry.Signature)
		if kind == "" {
			return fmt.Errorf("validate harness reminder index: entries[%d].kind is required", i)
		}
		if signature == "" {
			return fmt.Errorf("validate harness reminder index: entries[%d].signature is required", i)
		}
		key := harnessReminderIndexKey(kind, signature)
		if _, ok := seen[key]; ok {
			return fmt.Errorf("validate harness reminder index: duplicate entry for kind %q signature %q", kind, signature)
		}
		seen[key] = struct{}{}
		if entry.CreatedAt != "" {
			if _, err := time.Parse(time.RFC3339Nano, entry.CreatedAt); err != nil {
				return fmt.Errorf("validate harness reminder index: entries[%d].created_at must be RFC3339Nano: %w", i, err)
			}
		}
	}
	if index.UpdatedAt != "" {
		if _, err := time.Parse(time.RFC3339Nano, index.UpdatedAt); err != nil {
			return fmt.Errorf("validate harness reminder index: updated_at must be RFC3339Nano: %w", err)
		}
	}
	return nil
}

func harnessReminderIndexHas(index harnessReminderIndex, kind, signature string) bool {
	key := harnessReminderIndexKey(kind, signature)
	for _, entry := range index.Entries {
		if harnessReminderIndexKey(entry.Kind, entry.Signature) == key {
			return true
		}
	}
	return false
}

func harnessReminderIndexKey(kind, signature string) string {
	return strings.TrimSpace(kind) + "\x00" + strings.TrimSpace(signature)
}

func (s *Store) writeBytesFile(path string, data []byte) error {
	if err := s.ensureDir(filepath.Dir(path)); err != nil {
		return err
	}
	return fileutil.AtomicWriteFileNoSymlink(path, data, s.fileMode)
}

func (s *Store) writeBytesFileNoReplace(path string, data []byte) error {
	parent := filepath.Dir(path)
	if err := s.ensureDir(parent); err != nil {
		return err
	}
	base := filepath.Base(path)
	temp, err := fileutil.CreateTempNoSymlink(parent, "."+base+".*.tmp")
	if err != nil {
		return err
	}
	tempPath := temp.Name()
	renamed := false
	defer func() {
		_ = temp.Close()
		if !renamed {
			_ = fileutil.RemoveFileNoSymlink(tempPath)
		}
	}()
	if _, err := temp.Write(data); err != nil {
		return err
	}
	if err := temp.Chmod(s.fileMode); err != nil {
		return err
	}
	if err := temp.Sync(); err != nil {
		return err
	}
	if err := temp.Close(); err != nil {
		return err
	}
	if err := fileutil.RenamePathNoSymlink(tempPath, path); err != nil {
		return err
	}
	renamed = true
	return fileutil.ChmodPathNoSymlink(path, s.fileMode)
}

func readJSONFile(path string, target any) error {
	if err := rejectSymlinkPathAncestors(path); err != nil {
		return err
	}
	data, _, err := fileutil.ReadRegularFileNoSymlink(path)
	if err != nil {
		return err
	}
	return json.Unmarshal(data, target)
}

func (s *Store) appendJSONL(path string, payload any) error {
	if err := s.ensureDir(filepath.Dir(path)); err != nil {
		return err
	}
	file, err := openAppendNoSymlink(path, s.fileMode)
	if err != nil {
		return err
	}
	defer file.Close()
	chmodOpenFileBestEffort(file, path, s.fileMode)
	enc := json.NewEncoder(file)
	return enc.Encode(payload)
}

func (s *Store) writeJSONL(path string, payload any) error {
	if err := s.ensureDir(filepath.Dir(path)); err != nil {
		return err
	}
	var data bytes.Buffer
	enc := json.NewEncoder(&data)
	switch items := payload.(type) {
	case []Message:
		for _, item := range items {
			if err := enc.Encode(item); err != nil {
				return err
			}
		}
	case []SteerRequest:
		for _, item := range items {
			if err := enc.Encode(item); err != nil {
				return err
			}
		}
	case []BackgroundNotification:
		for _, item := range items {
			if err := enc.Encode(item); err != nil {
				return err
			}
		}
	default:
		return fmt.Errorf("unsupported jsonl payload %T", payload)
	}
	if err := fileutil.AtomicWriteFileNoSymlink(path, data.Bytes(), s.fileMode); err != nil {
		return err
	}
	delete(s.jsonlValidated, path)
	return nil
}

func (s *Store) writeEventsJSONL(path string, payload []events.Event) error {
	if err := s.ensureDir(filepath.Dir(path)); err != nil {
		return err
	}
	var data bytes.Buffer
	enc := json.NewEncoder(&data)
	for _, item := range payload {
		if err := enc.Encode(item); err != nil {
			return err
		}
	}
	if err := fileutil.AtomicWriteFileNoSymlink(path, data.Bytes(), s.fileMode); err != nil {
		return err
	}
	delete(s.jsonlValidated, path)
	delete(s.eventIDs, path)
	return nil
}

func (s *Store) rememberEventIDs(path string, groups ...map[string]struct{}) {
	if s.eventIDs == nil {
		s.eventIDs = make(map[string]map[string]struct{})
	}
	known := s.eventIDs[path]
	if known == nil {
		known = map[string]struct{}{}
		s.eventIDs[path] = known
	}
	for _, group := range groups {
		for id := range group {
			known[id] = struct{}{}
		}
	}
}

type jsonlRepair struct {
	Path            string
	Reason          string
	TruncatedOffset int64
	TruncatedBytes  int64
}

type trailingPartialJSONLError struct {
	path        string
	lineStart   int64
	lineEnd     int64
	lastGoodEnd int64
	err         error
}

func (e *trailingPartialJSONLError) Error() string {
	return fmt.Sprintf("trailing partial JSONL record in %s at byte %d: %v", e.path, e.lineStart, e.err)
}

func (e *trailingPartialJSONLError) Unwrap() error {
	return e.err
}

func appendJSONLRecordsChecked[T any](s *Store, path string, payload []T, validateExisting func(T) error, repairRecord func(jsonlRepair) (T, bool)) (*jsonlRepair, error) {
	if len(payload) == 0 {
		return nil, nil
	}
	if err := s.ensureDir(filepath.Dir(path)); err != nil {
		return nil, err
	}
	file, err := openReadWriteAppendNoSymlink(path, s.fileMode)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	chmodOpenFileBestEffort(file, path, s.fileMode)
	if err := lockFileExclusive(file); err != nil {
		return nil, err
	}
	defer unlockFileBestEffort(file)

	repair, err := prepareJSONLAppend(s, file, path, validateExisting)
	if err != nil {
		return nil, err
	}
	records := payload
	if repair != nil && repairRecord != nil {
		if item, ok := repairRecord(*repair); ok {
			if validateExisting != nil {
				if err := validateExisting(item); err != nil {
					return repair, err
				}
			}
			records = make([]T, 0, len(payload)+1)
			records = append(records, item)
			records = append(records, payload...)
		}
	}
	data, err := encodeJSONLRecords(records)
	if err != nil {
		return repair, err
	}
	n, err := file.Write(data)
	if err != nil {
		delete(s.jsonlValidated, path)
		return repair, err
	}
	if n != len(data) {
		delete(s.jsonlValidated, path)
		return repair, io.ErrShortWrite
	}
	if end, err := file.Seek(0, io.SeekEnd); err == nil {
		s.jsonlValidated[path] = end
	}
	return repair, nil
}

func encodeJSONLRecords[T any](records []T) ([]byte, error) {
	var data bytes.Buffer
	enc := json.NewEncoder(&data)
	for _, item := range records {
		if err := enc.Encode(item); err != nil {
			return nil, err
		}
	}
	return data.Bytes(), nil
}

func prepareJSONLAppend[T any](s *Store, file *os.File, path string, validate func(T) error) (*jsonlRepair, error) {
	if s.jsonlValidated == nil {
		s.jsonlValidated = make(map[string]int64)
	}
	start := s.jsonlValidated[path]
	const attempts = 4
	for attempt := 0; attempt < attempts; attempt++ {
		end, err := validateJSONLRangeForAppend(file, path, start, validate)
		if err == nil {
			s.jsonlValidated[path] = end
			return nil, nil
		}
		var partial *trailingPartialJSONLError
		if !errors.As(err, &partial) {
			delete(s.jsonlValidated, path)
			return nil, err
		}
		if attempt < attempts-1 {
			time.Sleep(25 * time.Millisecond)
			continue
		}
		if err := file.Truncate(partial.lastGoodEnd); err != nil {
			delete(s.jsonlValidated, path)
			return nil, err
		}
		if _, err := file.Seek(0, io.SeekEnd); err != nil {
			delete(s.jsonlValidated, path)
			return nil, err
		}
		repair := &jsonlRepair{
			Path:            path,
			Reason:          "trailing partial JSONL record",
			TruncatedOffset: partial.lastGoodEnd,
			TruncatedBytes:  partial.lineEnd - partial.lastGoodEnd,
		}
		s.jsonlValidated[path] = partial.lastGoodEnd
		return repair, nil
	}
	return nil, errors.New("unreachable JSONL append preparation state")
}

func validateJSONLRangeForAppend[T any](file *os.File, path string, start int64, validate func(T) error) (int64, error) {
	info, err := file.Stat()
	if err != nil {
		return 0, err
	}
	size := info.Size()
	if size == 0 {
		return 0, nil
	}
	if start < 0 || start > size || !jsonlOffsetAtRecordBoundary(file, start) {
		start = 0
	}
	reader := bufio.NewReader(io.NewSectionReader(file, start, size-start))
	offset := start
	lastGoodEnd := start
	for {
		line, readErr := reader.ReadBytes('\n')
		if len(line) == 0 && errors.Is(readErr, io.EOF) {
			return lastGoodEnd, nil
		}
		if len(line) > int(fileutil.MaxRegularFileReadBytes) {
			return 0, fmt.Errorf("session JSONL record exceeds maximum readable size: %s (> %d bytes)", path, fileutil.MaxRegularFileReadBytes)
		}
		lineStart := offset
		lineEnd := offset + int64(len(line))
		trimmed := bytes.TrimSpace(line)
		if len(trimmed) > 0 {
			var item T
			if err := json.Unmarshal(trimmed, &item); err != nil {
				if errors.Is(readErr, io.EOF) && isUnexpectedEndJSONError(err) {
					return 0, &trailingPartialJSONLError{
						path:        path,
						lineStart:   lineStart,
						lineEnd:     lineEnd,
						lastGoodEnd: lastGoodEnd,
						err:         err,
					}
				}
				return 0, err
			}
			if validate != nil {
				if err := validate(item); err != nil {
					return 0, err
				}
			}
		}
		if errors.Is(readErr, io.EOF) {
			if _, err := file.Write([]byte{'\n'}); err != nil {
				return 0, err
			}
			return size + 1, nil
		}
		if readErr != nil {
			return 0, readErr
		}
		offset = lineEnd
		lastGoodEnd = lineEnd
	}
}

func jsonlOffsetAtRecordBoundary(file *os.File, offset int64) bool {
	if offset == 0 {
		return true
	}
	var previous [1]byte
	if _, err := file.ReadAt(previous[:], offset-1); err != nil {
		return false
	}
	return previous[0] == '\n'
}

func isUnexpectedEndJSONError(err error) bool {
	return strings.Contains(err.Error(), "unexpected end of JSON input")
}

func openAppendNoSymlink(path string, mode fs.FileMode) (*os.File, error) {
	return openNoSymlink(path, unix.O_APPEND|unix.O_CREAT|unix.O_WRONLY, mode)
}

func openReadWriteAppendNoSymlink(path string, mode fs.FileMode) (*os.File, error) {
	return openNoSymlink(path, unix.O_APPEND|unix.O_CREAT|unix.O_RDWR, mode)
}

func openNoSymlink(path string, flags int, mode fs.FileMode) (*os.File, error) {
	if beforeOpenNoSymlink != nil {
		if err := beforeOpenNoSymlink(path, flags); err != nil {
			return nil, err
		}
	}
	return fileutil.OpenFileNoSymlink(path, flags, os.FileMode(mode))
}

func lockFileExclusive(file *os.File) error {
	return unix.Flock(int(file.Fd()), unix.LOCK_EX)
}

func lockFileShared(file *os.File) error {
	return unix.Flock(int(file.Fd()), unix.LOCK_SH)
}

func unlockFileBestEffort(file *os.File) {
	_ = unix.Flock(int(file.Fd()), unix.LOCK_UN)
}

const queueJobReconcileAttempts = 8

var errQueueJobRepairConflict = errors.New("queue job changed during reconciliation")

func (s *Store) reconcileQueueJobSession(job QueueJob) (QueueJob, bool, error) {
	changed := false
	for attempt := 0; attempt < queueJobReconcileAttempts; attempt++ {
		current, attemptChanged, err := s.reconcileQueueJobSessionOnce(job)
		changed = changed || attemptChanged
		job = current
		if !errors.Is(err, errQueueJobRepairConflict) {
			return job, changed, err
		}
		// The old attempt has performed no conflict followups. Reconcile the
		// new canonical fact before exposing a successful full-reader result.
	}
	return job, changed, fmt.Errorf("queue job %s reconciliation conflicted after %d attempts; retry the read: %w", job.ID, queueJobReconcileAttempts, errQueueJobRepairConflict)
}

func (s *Store) reconcileQueueJobSessionOnce(job QueueJob) (QueueJob, bool, error) {
	current, matches, err := s.updateQueueJobRepairIfCurrent(job, nil)
	if err != nil {
		return job, false, err
	}
	if !matches {
		return current, true, errQueueJobRepairConflict
	}
	expected := job
	originalStatus := job.Status
	now := time.Now().UTC()
	meta, state, ok, err := s.findSessionForQueueJob(job)
	if err != nil {
		return job, false, err
	}
	if !ok {
		if job.Status != QueueStatusRunning {
			if isTerminalQueueStatus(job.Status) {
				if err := s.ensureTerminalQueueJobParentState(job); err != nil {
					return job, false, fmt.Errorf("persist parent coordination for queue job %s: %w", job.ID, err)
				}
			}
			return job, false, nil
		}
		if !queueJobIsStale(job, now) {
			return job, false, nil
		}
		job.Status = QueueStatusFailed
		job.SessionStatus = StatusFailed
		job.LastError = "queue job stale: running job has no linked session and heartbeat is stale"
		committed, matches, err := s.updateQueueJobRepairIfCurrent(expected, &job)
		if err != nil {
			return job, false, fmt.Errorf("persist stale queue job repair %s: %w", job.ID, err)
		}
		if !matches {
			return committed, true, errQueueJobRepairConflict
		}
		job = committed
		if isTerminalQueueStatus(job.Status) {
			if err := s.ensureTerminalQueueJobParentState(job); err != nil {
				return job, false, fmt.Errorf("persist parent coordination for queue job %s: %w", job.ID, err)
			}
		} else if job.Status != originalStatus {
			if err := s.reconcileParentQueueJobStatus(job); err != nil {
				return job, false, fmt.Errorf("persist parent coordination for queue job %s: %w", job.ID, err)
			}
		}
		return job, true, nil
	}
	if queueResumeClaimIsPendingChildStart(job, state, now) {
		return job, false, nil
	}
	if QueueJobLeaseWasReclaimed(job) && state.Status == StatusRunning {
		marker := job.LastError
		stateForSync := state
		stateForSync.LastError = marker
		changed := syncRunningQueueJobSession(&job, meta, stateForSync)
		job.Status = QueueStatusBlocked
		job.LastError = marker
		if changed {
			committed, matches, err := s.updateQueueJobRepairIfCurrent(expected, &job)
			if err != nil {
				return job, false, fmt.Errorf("persist reaped queue job snapshot %s: %w", job.ID, err)
			}
			if !matches {
				return committed, true, errQueueJobRepairConflict
			}
			job = committed
		}
		if err := s.ensureBlockedQueueJobParentState(job); err != nil {
			return job, false, fmt.Errorf("persist parent coordination for reaped queue job %s: %w", job.ID, err)
		}
		return job, changed, nil
	}
	if job.Status == QueueStatusRunning && state.Status == StatusRunning && queueJobHasRecentLease(job, now) {
		syncLeasedQueueJobSession(&job, meta, state)
		return job, false, nil
	}
	if job.Status == QueueStatusRunning && state.Status == StatusRunning && queueJobIsStale(job, now) {
		job.Status = QueueStatusFailed
		if strings.TrimSpace(job.LastError) == "" {
			job.LastError = "queue job stale: linked running session heartbeat is stale"
		}
		var stateChanged bool
		state, stateChanged = reconcileStateFromTerminalQueueJob(state, job)
		if stateChanged {
			if err := s.SaveState(meta.ID, state); err != nil {
				return job, false, fmt.Errorf("persist linked session state for queue job %s: %w", job.ID, err)
			}
		}
	}
	state, stateChanged := reconcileStateFromTerminalQueueJob(state, job)
	if stateChanged {
		if err := s.SaveState(meta.ID, state); err != nil {
			return job, false, fmt.Errorf("persist linked session state for queue job %s: %w", job.ID, err)
		}
	}
	if job.Status == QueueStatusCancelled && job.StopReason == QueueStopReasonAgentStop && state.Status == StatusPaused && IsChildBudgetPauseReason(state.PauseReason) {
		if err := s.ensureTerminalQueueJobParentState(job); err != nil {
			return job, false, fmt.Errorf("persist parent coordination for settled budget queue job %s: %w", job.ID, err)
		}
		return job, false, nil
	}
	failedWithQueueError := job.Status == QueueStatusFailed && strings.TrimSpace(job.LastError) != ""
	queueError := job.LastError
	changed := syncRunningQueueJobSession(&job, meta, state)
	if report, reportErr := s.LoadTaskReportOptional(meta.ID); reportErr == nil && report != nil {
		if !reflect.DeepEqual(job.TaskReport, report) {
			job.TaskReport = CloneTaskReport(report)
			changed = true
		}
		if strings.TrimSpace(report.FinalReply) != "" && job.FinalText != report.FinalReply {
			job.FinalText = report.FinalReply
			changed = true
		}
	}
	if failedWithQueueError {
		if job.Status != QueueStatusFailed {
			job.Status = QueueStatusFailed
			changed = true
		}
		if job.LastError != queueError {
			job.LastError = queueError
			changed = true
		}
		committed, matches, err := s.updateQueueJobRepairIfCurrent(expected, &job)
		if err != nil {
			return job, false, fmt.Errorf("persist queue job repair %s: %w", job.ID, err)
		}
		if !matches {
			return committed, true, errQueueJobRepairConflict
		}
		job = committed
		if err := s.ensureTerminalQueueJobParentState(job); err != nil {
			return job, false, fmt.Errorf("persist parent coordination for queue job %s: %w", job.ID, err)
		}
		return job, changed, nil
	}
	switch state.Status {
	case StatusCompleted, StatusCancelled, StatusFailed:
		if state.Status == StatusFailed {
			if job.Status != QueueStatusFailed {
				job.Status = QueueStatusFailed
				changed = true
			}
		} else if state.Status == StatusCancelled {
			if job.Status != QueueStatusCancelled {
				job.Status = QueueStatusCancelled
				changed = true
			}
		} else if job.Status != QueueStatusCompleted {
			job.Status = QueueStatusCompleted
			changed = true
		}
		if strings.TrimSpace(job.StopReason) != "" {
			job.StopReason = ""
			changed = true
		}
	case StatusRunning:
		if job.Status != QueueStatusRunning {
			job.Status = QueueStatusRunning
			changed = true
		}
		if strings.TrimSpace(job.StopReason) != "" {
			job.StopReason = ""
			changed = true
		}
	case StatusPaused, StatusAwaitingInput:
		if job.Status != QueueStatusBlocked {
			job.Status = QueueStatusBlocked
			changed = true
		}
		if IsHumanWaitState(state) {
			if job.StopReason != QueueStopReasonHumanWait {
				job.StopReason = QueueStopReasonHumanWait
				changed = true
			}
			if job.ClaimedBy != "" || job.ClaimedAt != "" || job.HeartbeatAt != "" || job.WorkerPID != 0 || job.ProcessStartID != "" {
				job.ClaimedBy = ""
				job.ClaimedAt = ""
				job.HeartbeatAt = ""
				job.WorkerPID = 0
				job.ProcessStartID = ""
				changed = true
			}
		} else if state.Status == StatusPaused && state.PauseReason == "manual_stop" && job.StopReason != QueueStopReasonParentStop {
			job.StopReason = QueueStopReasonParentStop
			changed = true
		}
		if strings.TrimSpace(job.LastError) == "" {
			job.LastError = "child session is resumable: " + state.Status
			changed = true
		}
	default:
		if job.Status != QueueStatusBlocked {
			job.Status = QueueStatusBlocked
			changed = true
		}
		if strings.TrimSpace(job.LastError) == "" {
			job.LastError = "child session is resumable: " + state.Status
			changed = true
		}
	}
	if shouldRepairQueueVisiblePaths(job, state, originalStatus) {
		visiblePathsChanged, err := s.repairQueueVisiblePaths(&job, meta)
		if err != nil {
			return job, false, err
		}
		changed = visiblePathsChanged || changed
	}
	if !changed {
		if isTerminalQueueStatus(job.Status) {
			if err := s.ensureTerminalQueueJobParentState(job); err != nil {
				return job, false, fmt.Errorf("persist parent coordination for queue job %s: %w", job.ID, err)
			}
		} else if job.Status == QueueStatusBlocked {
			if err := s.ensureBlockedQueueJobParentState(job); err != nil {
				return job, false, fmt.Errorf("persist parent coordination for queue job %s: %w", job.ID, err)
			}
		}
		return job, false, nil
	}
	committed, matches, err := s.updateQueueJobRepairIfCurrent(expected, &job)
	if err != nil {
		return job, false, fmt.Errorf("persist queue job repair %s: %w", job.ID, err)
	}
	if !matches {
		return committed, true, errQueueJobRepairConflict
	}
	job = committed
	if isTerminalQueueStatus(job.Status) {
		if err := s.ensureTerminalQueueJobParentState(job); err != nil {
			return job, false, fmt.Errorf("persist parent coordination for queue job %s: %w", job.ID, err)
		}
	} else if job.Status == QueueStatusBlocked {
		if err := s.ensureBlockedQueueJobParentState(job); err != nil {
			return job, false, fmt.Errorf("persist parent coordination for queue job %s: %w", job.ID, err)
		}
	} else if job.Status != originalStatus {
		if err := s.reconcileParentQueueJobStatus(job); err != nil {
			return job, false, fmt.Errorf("persist parent coordination for queue job %s: %w", job.ID, err)
		}
	}
	return job, true, nil
}

func (s *Store) ReconcileSessionQueueJob(sessionID string) (QueueJob, bool, error) {
	meta, err := s.LoadMetadata(sessionID)
	if err != nil {
		return QueueJob{}, false, err
	}
	if strings.TrimSpace(meta.QueueJobID) == "" {
		return QueueJob{}, false, nil
	}
	job, err := s.LoadJob(meta.QueueJobID)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return QueueJob{}, false, nil
		}
		return QueueJob{}, false, err
	}
	return job, true, nil
}

func isTerminalQueueStatus(status string) bool {
	return status == QueueStatusCompleted || status == QueueStatusCancelled || status == QueueStatusFailed
}

func reconcileStateFromTerminalQueueJob(state State, job QueueJob) (State, bool) {
	switch job.Status {
	case QueueStatusCancelled:
		if job.StopReason == QueueStopReasonAgentStop && state.Status == StatusPaused && IsChildBudgetPauseReason(state.PauseReason) {
			// Settling a budget-paused job closes queue/coordination only. Preserve
			// the child pause so the original budget evidence remains inspectable.
			return state, false
		}
		if state.Status == StatusCompleted || state.Status == StatusCancelled || state.Status == StatusFailed {
			return state, false
		}
		state.Status = StatusCancelled
		state.Phase = "cancelled"
		state.PauseReason = ""
		state.LastError = ""
		return state, true
	case QueueStatusFailed:
		if state.Status == StatusCompleted || state.Status == StatusCancelled || state.Status == StatusFailed {
			return state, false
		}
		state.Status = StatusFailed
		if strings.TrimSpace(state.LastError) == "" {
			state.LastError = job.LastError
		}
		if strings.TrimSpace(state.Phase) == "" {
			state.Phase = "failed"
		}
		return state, true
	case QueueStatusCompleted:
		if state.Status == StatusCompleted || state.Status == StatusCancelled || state.Status == StatusFailed {
			return state, false
		}
		state.Status = StatusCompleted
		if strings.TrimSpace(state.LastAssistantExcerpt) == "" {
			state.LastAssistantExcerpt = job.FinalText
		}
		return state, true
	default:
		return state, false
	}
}

func (s *Store) reconcileParentQueueJobStatus(job QueueJob) error {
	if strings.TrimSpace(job.ParentSessionID) == "" || strings.TrimSpace(job.ID) == "" {
		return nil
	}
	_, _, err := s.MutateParentCoordination(job.ParentSessionID, func(coordination *ParentCoordination) error {
		if coordination.ParentSessionID == "" {
			return nil
		}
		coordination.UnresolvedQueueJobs = removeStringValue(coordination.UnresolvedQueueJobs, job.ID)
		coordination.WaitingApprovalQueueJobs = removeStringValue(coordination.WaitingApprovalQueueJobs, job.ID)
		coordination.CompletedQueueJobs = removeStringValue(coordination.CompletedQueueJobs, job.ID)
		coordination.FailedQueueJobs = removeStringValue(coordination.FailedQueueJobs, job.ID)
		coordination.CancelledQueueJobs = removeStringValue(coordination.CancelledQueueJobs, job.ID)
		switch job.Status {
		case QueueStatusCompleted:
			coordination.CompletedQueueJobs = appendUniqueString(coordination.CompletedQueueJobs, job.ID)
		case QueueStatusCancelled:
			coordination.CancelledQueueJobs = appendUniqueString(coordination.CancelledQueueJobs, job.ID)
		case QueueStatusFailed:
			coordination.FailedQueueJobs = appendUniqueString(coordination.FailedQueueJobs, job.ID)
		default:
			coordination.UnresolvedQueueJobs = appendUniqueString(coordination.UnresolvedQueueJobs, job.ID)
			if job.Status == QueueStatusBlocked && job.StopReason == QueueStopReasonHumanWait {
				coordination.WaitingApprovalQueueJobs = appendUniqueString(coordination.WaitingApprovalQueueJobs, job.ID)
			}
		}
		coordination.Parked = shouldParkParentCoordination(*coordination)
		return nil
	})
	return err
}

func shouldParkParentCoordination(coordination ParentCoordination) bool {
	if len(coordination.UnresolvedChildSessions) == 0 && len(coordination.UnresolvedQueueJobs) == 0 {
		return false
	}
	if normalizeParentWaitMode(coordination.WaitMode) == "wait-any" &&
		(len(coordination.CompletedChildSessions) > 0 || len(coordination.CompletedQueueJobs) > 0) {
		return false
	}
	return true
}

func normalizeParentWaitMode(value string) string {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "any", "wait-any", "wait_any":
		return "wait-any"
	default:
		return "wait-all"
	}
}

func appendUniqueString(items []string, value string) []string {
	value = strings.TrimSpace(value)
	if value == "" {
		return items
	}
	for _, item := range items {
		if item == value {
			return items
		}
	}
	return append(items, value)
}

func removeStringValue(items []string, value string) []string {
	if len(items) == 0 {
		return items
	}
	out := items[:0]
	for _, item := range items {
		if item != value {
			out = append(out, item)
		}
	}
	return out
}

func syncRunningQueueJobSession(job *QueueJob, meta SessionMetadata, state State) bool {
	changed := false
	if job.SessionID != meta.ID {
		job.SessionID = meta.ID
		changed = true
	}
	if job.SessionStatus != state.Status {
		job.SessionStatus = state.Status
		changed = true
	}
	preserveReportReply := job.TaskReport != nil && strings.TrimSpace(job.TaskReport.FinalReply) != "" && job.FinalText == job.TaskReport.FinalReply
	if !preserveReportReply && job.FinalText != state.LastAssistantExcerpt {
		job.FinalText = state.LastAssistantExcerpt
		changed = true
	}
	if job.LastError != state.LastError {
		job.LastError = state.LastError
		changed = true
	}
	if job.EffectiveWorkdir != meta.Workdir {
		job.EffectiveWorkdir = meta.Workdir
		changed = true
	}
	return changed
}

func shouldRepairQueueVisiblePaths(job QueueJob, state State, originalStatus string) bool {
	if state.Status != StatusCompleted {
		return false
	}
	return originalStatus != QueueStatusCompleted || (len(job.VisiblePaths) == 0 && strings.TrimSpace(job.EffectiveWorkdir) == "")
}

func (s *Store) repairQueueVisiblePaths(job *QueueJob, meta SessionMetadata) (bool, error) {
	visiblePaths, err := s.collectQueueVisiblePathsFromSession(meta.ID, meta.Workdir)
	if err != nil {
		return false, fmt.Errorf("linked session %s messages.jsonl: %w", meta.ID, err)
	}
	visiblePaths = syncQueueVisiblePaths(job.RequestedWorkdir, meta.Workdir, visiblePaths)
	if equalStringSlices(job.VisiblePaths, visiblePaths) {
		return false, nil
	}
	job.VisiblePaths = visiblePaths
	return true, nil
}

func syncLeasedQueueJobSession(job *QueueJob, meta SessionMetadata, state State) {
	if job.SessionID != meta.ID {
		job.SessionID = meta.ID
	}
	if job.SessionStatus != state.Status {
		job.SessionStatus = state.Status
	}
	if job.FinalText != state.LastAssistantExcerpt {
		job.FinalText = state.LastAssistantExcerpt
	}
	if job.LastError != state.LastError {
		job.LastError = state.LastError
	}
	if job.EffectiveWorkdir != meta.Workdir {
		job.EffectiveWorkdir = meta.Workdir
	}
}

func queueJobIsStale(job QueueJob, now time.Time) bool {
	reference := firstNonEmpty(job.HeartbeatAt, job.ClaimedAt, job.UpdatedAt)
	if reference == "" {
		return false
	}
	parsed, err := time.Parse(time.RFC3339Nano, reference)
	if err != nil {
		return false
	}
	return now.Sub(parsed) > queueRunningStaleAfter
}

func queueJobHasRecentLease(job QueueJob, now time.Time) bool {
	reference := firstNonEmpty(job.HeartbeatAt, job.ClaimedAt)
	if reference == "" {
		return false
	}
	parsed, err := time.Parse(time.RFC3339Nano, reference)
	if err != nil {
		return false
	}
	return now.Sub(parsed) <= queueRunningStaleAfter
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return value
		}
	}
	return ""
}

func equalStringSlices(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func (s *Store) findSessionForQueueJob(job QueueJob) (SessionMetadata, State, bool, error) {
	jobID := strings.TrimSpace(job.ID)
	if linkedSessionID := strings.TrimSpace(job.SessionID); linkedSessionID != "" {
		meta, err := s.LoadMetadata(linkedSessionID)
		if err != nil {
			if !errors.Is(err, os.ErrNotExist) && !errors.Is(err, fs.ErrNotExist) {
				return SessionMetadata{}, State{}, false, fmt.Errorf("linked session %s session.json: %w", linkedSessionID, err)
			}
		} else if strings.TrimSpace(meta.QueueJobID) != "" && meta.QueueJobID != jobID {
			return SessionMetadata{}, State{}, false, fmt.Errorf("linked session %s session.json queue_job_id mismatch: got %q, want %q", linkedSessionID, meta.QueueJobID, jobID)
		} else if meta.QueueJobID == jobID {
			state, err := s.LoadState(meta.ID)
			if err != nil {
				if queueJobLinkedStateCreationInProgress(job, err) {
					return SessionMetadata{}, State{}, false, nil
				}
				return SessionMetadata{}, State{}, false, fmt.Errorf("linked session %s state.json: %w", meta.ID, err)
			}
			return meta, state, true, nil
		}
	}
	entries, err := os.ReadDir(s.root)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return SessionMetadata{}, State{}, false, nil
		}
		return SessionMetadata{}, State{}, false, err
	}
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		sessionID := entry.Name()
		meta, err := s.LoadMetadata(sessionID)
		if err != nil || meta.QueueJobID != jobID {
			continue
		}
		state, err := s.LoadState(sessionID)
		if err != nil {
			if queueJobLinkedStateCreationInProgress(job, err) {
				return SessionMetadata{}, State{}, false, nil
			}
			return SessionMetadata{}, State{}, false, fmt.Errorf("linked session %s state.json: %w", sessionID, err)
		}
		return meta, state, true, nil
	}
	return SessionMetadata{}, State{}, false, nil
}

func queueJobLinkedStateCreationInProgress(job QueueJob, err error) bool {
	if !errors.Is(err, os.ErrNotExist) && !errors.Is(err, fs.ErrNotExist) {
		return false
	}
	if job.Status != QueueStatusRunning {
		return false
	}
	now := time.Now().UTC()
	return queueJobHasRecentLease(job, now) && queueJobOwnerAlive(job)
}

type queueSessionMetadataIndex struct {
	bySessionID  map[string]SessionMetadata
	byQueueJobID map[string]SessionMetadata
}

func (s *Store) buildQueueSessionMetadataIndex() (queueSessionMetadataIndex, error) {
	index := queueSessionMetadataIndex{
		bySessionID:  map[string]SessionMetadata{},
		byQueueJobID: map[string]SessionMetadata{},
	}
	entries, err := os.ReadDir(s.root)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return index, nil
		}
		return index, err
	}
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		meta, err := s.LoadMetadata(entry.Name())
		if err != nil {
			continue
		}
		index.bySessionID[meta.ID] = meta
		if strings.TrimSpace(meta.QueueJobID) != "" {
			if _, exists := index.byQueueJobID[meta.QueueJobID]; !exists {
				index.byQueueJobID[meta.QueueJobID] = meta
			}
		}
	}
	return index, nil
}

func (index queueSessionMetadataIndex) sessionForQueueJob(job QueueJob) (SessionMetadata, bool) {
	jobID := strings.TrimSpace(job.ID)
	if linkedSessionID := strings.TrimSpace(job.SessionID); linkedSessionID != "" {
		if meta, ok := index.bySessionID[linkedSessionID]; ok && meta.QueueJobID == jobID {
			return meta, true
		}
	}
	meta, ok := index.byQueueJobID[jobID]
	return meta, ok
}

func (s *Store) reconcileQueueJobSessionStatusSnapshot(job QueueJob, metaIndex *queueSessionMetadataIndex) (QueueJob, error) {
	if metaIndex == nil {
		return job, nil
	}
	now := time.Now().UTC()
	meta, ok := metaIndex.sessionForQueueJob(job)
	if !ok {
		if job.Status == QueueStatusRunning && queueJobIsStale(job, now) {
			job.Status = QueueStatusFailed
			job.SessionStatus = StatusFailed
			if strings.TrimSpace(job.LastError) == "" {
				job.LastError = "queue job stale: running job has no linked session and heartbeat is stale"
			}
		}
		return job, nil
	}
	state, err := s.LoadState(meta.ID)
	if err != nil {
		return job, nil
	}
	if queueResumeClaimIsPendingChildStart(job, state, now) {
		return job, nil
	}
	if QueueJobLeaseWasReclaimed(job) && state.Status == StatusRunning {
		marker := job.LastError
		stateForSync := state
		stateForSync.LastError = marker
		syncRunningQueueJobSession(&job, meta, stateForSync)
		job.Status = QueueStatusBlocked
		job.LastError = marker
		return job, nil
	}
	if job.Status == QueueStatusCancelled && job.StopReason == QueueStopReasonAgentStop && state.Status == StatusPaused && IsChildBudgetPauseReason(state.PauseReason) {
		return job, nil
	}
	if job.Status == QueueStatusRunning && state.Status == StatusRunning {
		syncLeasedQueueJobSession(&job, meta, state)
		if queueJobIsStale(job, now) {
			job.Status = QueueStatusFailed
			job.SessionStatus = StatusFailed
			if strings.TrimSpace(job.LastError) == "" {
				job.LastError = "queue job stale: linked running session heartbeat is stale"
			}
		}
		return job, nil
	}
	failedWithQueueError := job.Status == QueueStatusFailed && strings.TrimSpace(job.LastError) != ""
	queueError := job.LastError
	syncRunningQueueJobSession(&job, meta, state)
	if failedWithQueueError {
		job.Status = QueueStatusFailed
		job.LastError = queueError
		return job, nil
	}
	switch state.Status {
	case StatusCompleted:
		job.Status = QueueStatusCompleted
		job.StopReason = ""
	case StatusCancelled:
		job.Status = QueueStatusCancelled
		job.StopReason = QueueStopReasonAgentStop
	case StatusFailed:
		job.Status = QueueStatusFailed
		job.StopReason = ""
	case StatusRunning:
		job.Status = QueueStatusRunning
		job.StopReason = ""
	case StatusPaused, StatusAwaitingInput:
		job.Status = QueueStatusBlocked
		if state.Status == StatusPaused && state.PauseReason == "manual_stop" {
			job.StopReason = QueueStopReasonParentStop
		}
		if strings.TrimSpace(job.LastError) == "" {
			job.LastError = "child session is resumable: " + state.Status
		}
	default:
		job.Status = QueueStatusBlocked
		if strings.TrimSpace(job.LastError) == "" {
			job.LastError = "child session is resumable: " + state.Status
		}
	}
	return job, nil
}

func (s *Store) ensureBackgroundNotification(job QueueJob) error {
	return s.EnsureBackgroundNotification(job.ParentSessionID, NewBackgroundNotification(job))
}

func (s *Store) ensureBlockedQueueJobParentState(job QueueJob) error {
	if strings.TrimSpace(job.ParentSessionID) == "" || job.Status != QueueStatusBlocked {
		return nil
	}
	coordinationSnapshot, err := s.SnapshotParentCoordination(job.ParentSessionID)
	if err != nil {
		return err
	}
	if err := s.reconcileParentQueueJobStatus(job); err != nil {
		return err
	}
	notificationSnapshot, err := s.SnapshotBackgroundNotification(job.ParentSessionID, job.ID)
	if err != nil {
		if restoreErr := s.RestoreParentCoordination(job.ParentSessionID, coordinationSnapshot); restoreErr != nil {
			return fmt.Errorf("snapshot background notification failed with %v; restore parent coordination: %w", err, restoreErr)
		}
		return err
	}
	if err := s.ensureBackgroundNotification(job); err != nil {
		if restoreErr := s.RestoreParentCoordination(job.ParentSessionID, coordinationSnapshot); restoreErr != nil {
			return fmt.Errorf("ensure background notification failed with %v; restore parent coordination: %w", err, restoreErr)
		}
		return err
	}
	if err := s.ensureQueueLifecycleEvent(job, "queue.job.notified"); err != nil {
		if restoreErr := s.RestoreParentCoordination(job.ParentSessionID, coordinationSnapshot); restoreErr != nil {
			return fmt.Errorf("ensure queue notified event failed with %v; restore parent coordination: %w", err, restoreErr)
		}
		if restoreErr := s.RestoreBackgroundNotification(job.ParentSessionID, notificationSnapshot); restoreErr != nil {
			return fmt.Errorf("ensure queue notified event failed with %v; restore background notification: %w", err, restoreErr)
		}
		return err
	}
	if err := s.ensureQueueLifecycleEvent(job, "queue.job.blocked"); err != nil {
		if restoreErr := s.RestoreParentCoordination(job.ParentSessionID, coordinationSnapshot); restoreErr != nil {
			return fmt.Errorf("ensure queue blocked event failed with %v; restore parent coordination: %w", err, restoreErr)
		}
		if restoreErr := s.RestoreBackgroundNotification(job.ParentSessionID, notificationSnapshot); restoreErr != nil {
			return fmt.Errorf("ensure queue blocked event failed with %v; restore background notification: %w", err, restoreErr)
		}
		return err
	}
	return nil
}

func (s *Store) ensureTerminalQueueJobParentState(job QueueJob) error {
	if strings.TrimSpace(job.ParentSessionID) == "" || !isTerminalQueueStatus(job.Status) {
		return nil
	}
	coordinationSnapshot, err := s.SnapshotParentCoordination(job.ParentSessionID)
	if err != nil {
		return err
	}
	if err := s.reconcileParentQueueJobStatus(job); err != nil {
		return err
	}
	notificationSnapshot, err := s.SnapshotBackgroundNotification(job.ParentSessionID, job.ID)
	if err != nil {
		if restoreErr := s.RestoreParentCoordination(job.ParentSessionID, coordinationSnapshot); restoreErr != nil {
			return fmt.Errorf("snapshot background notification failed with %v; restore parent coordination: %w", err, restoreErr)
		}
		return err
	}
	if err := s.ensureBackgroundNotification(job); err != nil {
		if restoreErr := s.RestoreParentCoordination(job.ParentSessionID, coordinationSnapshot); restoreErr != nil {
			return fmt.Errorf("ensure background notification failed with %v; restore parent coordination: %w", err, restoreErr)
		}
		return err
	}
	if err := s.ensureQueueLifecycleEvent(job, "queue.job.notified"); err != nil {
		if restoreErr := s.RestoreParentCoordination(job.ParentSessionID, coordinationSnapshot); restoreErr != nil {
			return fmt.Errorf("ensure queue notified event failed with %v; restore parent coordination: %w", err, restoreErr)
		}
		if restoreErr := s.RestoreBackgroundNotification(job.ParentSessionID, notificationSnapshot); restoreErr != nil {
			return fmt.Errorf("ensure queue notified event failed with %v; restore background notification: %w", err, restoreErr)
		}
		return err
	}
	if job.Status == QueueStatusFailed {
		if err := s.ensureQueueLifecycleEvent(job, "queue.job.failed"); err != nil {
			if restoreErr := s.RestoreParentCoordination(job.ParentSessionID, coordinationSnapshot); restoreErr != nil {
				return fmt.Errorf("ensure queue failed event failed with %v; restore parent coordination: %w", err, restoreErr)
			}
			if restoreErr := s.RestoreBackgroundNotification(job.ParentSessionID, notificationSnapshot); restoreErr != nil {
				return fmt.Errorf("ensure queue failed event failed with %v; restore background notification: %w", err, restoreErr)
			}
			return err
		}
		s.settleTerminalQueueJobSubBudgetBestEffort(job)
		return nil
	}
	eventType := "queue.job.completed"
	if job.Status == QueueStatusCancelled {
		eventType = "queue.job.cancelled"
	}
	if err := s.ensureQueueLifecycleEvent(job, eventType); err != nil {
		if restoreErr := s.RestoreParentCoordination(job.ParentSessionID, coordinationSnapshot); restoreErr != nil {
			return fmt.Errorf("ensure queue terminal event failed with %v; restore parent coordination: %w", err, restoreErr)
		}
		if restoreErr := s.RestoreBackgroundNotification(job.ParentSessionID, notificationSnapshot); restoreErr != nil {
			return fmt.Errorf("ensure queue terminal event failed with %v; restore background notification: %w", err, restoreErr)
		}
		return err
	}
	s.settleTerminalQueueJobSubBudgetBestEffort(job)
	return nil
}

func (s *Store) settleTerminalQueueJobSubBudgetBestEffort(job QueueJob) {
	budget := job.EffectiveBudget
	if strings.TrimSpace(job.SessionID) != "" {
		if childMeta, err := s.LoadMetadata(job.SessionID); err == nil && childMeta.EffectiveBudget != nil {
			budget = childMeta.EffectiveBudget
		}
	}
	_ = s.SettleParentChildSubBudget(job.ParentSessionID, job.ID, job.SessionID, budget, true)
}

func (s *Store) ensureQueueLifecycleEvent(job QueueJob, eventType string) error {
	eventsList, err := s.LoadEvents(job.ParentSessionID)
	if err != nil {
		return err
	}
	for _, evt := range eventsList {
		if evt.Type != eventType {
			continue
		}
		jobID, _ := evt.Data["job_id"].(string)
		if jobID == job.ID {
			return nil
		}
	}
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
		data["effective_budget"] = CloneEffectiveBudget(job.EffectiveBudget)
	}
	return s.AppendEvent(job.ParentSessionID, events.New(job.ParentSessionID, eventType, "queue", data))
}

func collectQueueVisiblePaths(effectiveWorkdir string, messages []Message) []string {
	collector := newQueueVisiblePathCollector(effectiveWorkdir)
	if collector == nil {
		return nil
	}
	for _, msg := range messages {
		collector.addMessage(msg)
	}
	return collector.paths()
}

func (s *Store) collectQueueVisiblePathsFromSession(sessionID, effectiveWorkdir string) ([]string, error) {
	collector := newQueueVisiblePathCollector(effectiveWorkdir)
	if collector == nil {
		return nil, nil
	}
	if err := s.VisitMessages(sessionID, func(msg Message) error {
		collector.addMessage(msg)
		return nil
	}); err != nil {
		if errors.Is(err, os.ErrNotExist) || errors.Is(err, fs.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	return collector.paths(), nil
}

type queueVisiblePathCollector struct {
	base string
	seen map[string]struct{}
	out  []string
}

func newQueueVisiblePathCollector(effectiveWorkdir string) *queueVisiblePathCollector {
	base := strings.TrimSpace(effectiveWorkdir)
	if base == "" {
		return nil
	}
	return &queueVisiblePathCollector{
		base: filepath.Clean(base),
		seen: map[string]struct{}{},
	}
}

func (collector *queueVisiblePathCollector) addMessage(msg Message) {
	if collector == nil {
		return
	}
	if msg.Role != "tool" {
		return
	}
	for _, result := range msg.ToolResults {
		if result.IsError || (result.Name != "write_file" && result.Name != "edit_file") {
			continue
		}
		path, _ := result.Metadata["path"].(string)
		if strings.TrimSpace(path) == "" {
			continue
		}
		rel, ok := relativePathWithinRoot(collector.base, path)
		if !ok {
			continue
		}
		rel = filepath.ToSlash(rel)
		if _, exists := collector.seen[rel]; exists {
			continue
		}
		collector.seen[rel] = struct{}{}
		collector.out = append(collector.out, rel)
	}
}

func (collector *queueVisiblePathCollector) paths() []string {
	if collector == nil {
		return nil
	}
	return collector.out
}

func syncQueueVisiblePaths(requestedWorkdir, effectiveWorkdir string, visiblePaths []string) []string {
	if strings.TrimSpace(requestedWorkdir) == "" || strings.TrimSpace(effectiveWorkdir) == "" || len(visiblePaths) == 0 {
		return visiblePaths
	}
	requestedRoot, ok := resolveQueueExistingDir(requestedWorkdir)
	if !ok {
		return nil
	}
	effectiveRoot, ok := resolveQueueExistingDir(effectiveWorkdir)
	if !ok {
		return nil
	}
	if requestedRoot == effectiveRoot {
		return visiblePaths
	}
	var out []string
	for _, rel := range visiblePaths {
		src, ok := resolveQueueVisiblePath(effectiveRoot, rel)
		if !ok {
			continue
		}
		dst, ok := resolveQueueVisibleWritePath(requestedRoot, rel)
		if !ok {
			continue
		}
		data, _, err := fileutil.ReadRegularFileNoSymlink(src)
		if err != nil {
			continue
		}
		if err := fileutil.AtomicWriteFileNoSymlink(dst, data, 0o600); err != nil {
			continue
		}
		out = append(out, rel)
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func resolveQueueVisibleWritePath(root, rel string) (string, bool) {
	relPath := filepath.Clean(filepath.FromSlash(rel))
	if relPath == "." || relPath == ".." || filepath.IsAbs(relPath) || strings.HasPrefix(relPath, ".."+string(os.PathSeparator)) {
		return "", false
	}
	target := filepath.Join(root, relPath)
	if info, err := os.Lstat(target); err == nil {
		if info.Mode()&os.ModeSymlink != 0 {
			return "", false
		}
	} else if !os.IsNotExist(err) {
		return "", false
	}
	resolved, err := resolveQueuePathWithExistingParent(target)
	if err != nil || !pathWithinRoot(root, resolved) {
		return "", false
	}
	return resolved, true
}

func resolveQueueExistingDir(path string) (string, bool) {
	abs, err := procutil.Abs(filepath.Clean(strings.TrimSpace(path)))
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

func resolveQueueVisiblePath(root, rel string) (string, bool) {
	relPath := filepath.Clean(filepath.FromSlash(rel))
	if relPath == "." || relPath == ".." || filepath.IsAbs(relPath) || strings.HasPrefix(relPath, ".."+string(os.PathSeparator)) {
		return "", false
	}
	target := filepath.Join(root, relPath)
	resolved, err := resolveQueuePathWithExistingParent(target)
	if err != nil || !pathWithinRoot(root, resolved) {
		return "", false
	}
	return resolved, true
}

func resolveQueuePathWithExistingParent(path string) (string, error) {
	var suffix []string
	current := filepath.Clean(path)
	for {
		if _, err := os.Lstat(current); err == nil {
			resolved, err := filepath.EvalSymlinks(current)
			if err != nil {
				return "", err
			}
			for i := len(suffix) - 1; i >= 0; i-- {
				resolved = filepath.Join(resolved, suffix[i])
			}
			return resolved, nil
		} else if !os.IsNotExist(err) {
			return "", err
		}
		parent := filepath.Dir(current)
		if parent == current {
			return "", errors.New("unable to resolve path")
		}
		suffix = append(suffix, filepath.Base(current))
		current = parent
	}
}

func pathWithinRoot(root, target string) bool {
	rel, err := filepath.Rel(root, target)
	if err != nil {
		return false
	}
	return rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(os.PathSeparator)))
}

func relativePathWithinRoot(root, target string) (string, bool) {
	root = filepath.Clean(root)
	target = filepath.Clean(target)
	rel, err := filepath.Rel(root, target)
	if err != nil {
		return "", false
	}
	if rel == "." || rel == "" || rel == ".." || filepath.IsAbs(rel) || strings.HasPrefix(rel, ".."+string(os.PathSeparator)) {
		return "", false
	}
	return rel, true
}

func readJSONL[T any](path string, out *[]T) error {
	return readJSONLVisit(path, func(item T) error {
		*out = append(*out, item)
		return nil
	})
}

func readJSONLTail[T any](path string, limit int, validate func(T) error) ([]T, bool, error) {
	if limit <= 0 {
		var out []T
		err := readJSONLVisit(path, func(item T) error {
			if validate != nil {
				if err := validate(item); err != nil {
					return err
				}
			}
			out = append(out, item)
			return nil
		})
		return out, false, err
	}
	lines, hasMore, err := readJSONLTailLines(path, limit)
	if err != nil {
		return nil, false, err
	}
	out := make([]T, 0, len(lines))
	for _, line := range lines {
		var item T
		if err := json.Unmarshal(line, &item); err != nil {
			return nil, false, err
		}
		if validate != nil {
			if err := validate(item); err != nil {
				return nil, false, err
			}
		}
		out = append(out, item)
	}
	return out, hasMore, nil
}

func readJSONLTailLines(path string, limit int) ([][]byte, bool, error) {
	if limit <= 0 {
		return nil, false, nil
	}
	if err := rejectSymlinkPathAncestors(path); err != nil {
		return nil, false, err
	}
	file, err := openNoSymlink(path, unix.O_RDONLY, 0)
	if err != nil {
		return nil, false, err
	}
	defer file.Close()
	if err := lockFileShared(file); err != nil {
		return nil, false, err
	}
	defer unlockFileBestEffort(file)
	info, err := file.Stat()
	if err != nil {
		return nil, false, err
	}
	size := info.Size()
	if size == 0 {
		return [][]byte{}, false, nil
	}
	const chunkSize int64 = 64 * 1024
	var suffix []byte
	offset := size
	nonEmptyLines := 0
	for offset > 0 && nonEmptyLines <= limit {
		readSize := chunkSize
		if offset < readSize {
			readSize = offset
		}
		offset -= readSize
		chunk := make([]byte, int(readSize))
		n, err := file.ReadAt(chunk, offset)
		if err != nil && !errors.Is(err, io.EOF) {
			return nil, false, err
		}
		chunk = chunk[:n]
		next := make([]byte, 0, len(chunk)+len(suffix))
		next = append(next, chunk...)
		next = append(next, suffix...)
		suffix = next
		nonEmptyLines = countNonEmptyJSONLLines(suffix)
	}
	dropFirst := false
	if offset > 0 {
		var previous [1]byte
		if _, err := file.ReadAt(previous[:], offset-1); err != nil && !errors.Is(err, io.EOF) {
			return nil, false, err
		}
		dropFirst = previous[0] != '\n'
	}
	lines := splitNonEmptyJSONLLines(suffix, dropFirst)
	hasMore := offset > 0 || len(lines) > limit
	if len(lines) > limit {
		lines = lines[len(lines)-limit:]
	}
	for _, line := range lines {
		if len(line) > int(fileutil.MaxRegularFileReadBytes) {
			return nil, false, fmt.Errorf("session JSONL record exceeds maximum readable size: %s (> %d bytes)", path, fileutil.MaxRegularFileReadBytes)
		}
		if !utf8.Valid(line) {
			return nil, false, fmt.Errorf("session JSONL record is not valid UTF-8: %s", path)
		}
	}
	return lines, hasMore, nil
}

func countNonEmptyJSONLLines(data []byte) int {
	count := 0
	for _, line := range bytes.Split(data, []byte{'\n'}) {
		if len(bytes.TrimSpace(line)) > 0 {
			count++
		}
	}
	return count
}

func splitNonEmptyJSONLLines(data []byte, dropFirst bool) [][]byte {
	parts := bytes.Split(data, []byte{'\n'})
	if dropFirst && len(parts) > 0 {
		parts = parts[1:]
	}
	lines := make([][]byte, 0, len(parts))
	for _, part := range parts {
		line := bytes.TrimSpace(part)
		if len(line) == 0 {
			continue
		}
		lines = append(lines, append([]byte(nil), line...))
	}
	return lines
}

func readJSONLBefore[T any](path, beforeID string, limit int, idOf func(T) string, validate func(T) error) ([]T, bool, error) {
	if strings.TrimSpace(beforeID) == "" {
		return readJSONLTail(path, limit, validate)
	}
	if limit <= 0 {
		limit = 1
	}
	window := make([]T, 0, limit)
	seenBefore := false
	countBefore := 0
	err := readJSONLVisit(path, func(item T) error {
		if validate != nil {
			if err := validate(item); err != nil {
				return err
			}
		}
		if seenBefore {
			return nil
		}
		if idOf != nil && idOf(item) == beforeID {
			seenBefore = true
			return nil
		}
		countBefore++
		if len(window) < limit {
			window = append(window, item)
			return nil
		}
		copy(window, window[1:])
		window[len(window)-1] = item
		return nil
	})
	if err != nil {
		return nil, false, err
	}
	if !seenBefore {
		return []T{}, false, nil
	}
	return window, countBefore > limit, nil
}

func readJSONLVisit[T any](path string, visit func(T) error) error {
	if err := rejectSymlinkPathAncestors(path); err != nil {
		return err
	}
	file, err := openNoSymlink(path, unix.O_RDONLY, 0)
	if err != nil {
		return err
	}
	defer file.Close()
	if err := lockFileShared(file); err != nil {
		return err
	}
	locked := true
	defer func() {
		if locked {
			unlockFileBestEffort(file)
		}
	}()
	info, err := file.Stat()
	if err != nil {
		return err
	}
	// Capture a complete append boundary under the shared lock, then release
	// it before invoking visitor callbacks. The fixed section excludes later
	// appends without making a callback that writes to the same store deadlock.
	unlockFileBestEffort(file)
	locked = false
	scanner := bufio.NewScanner(io.NewSectionReader(file, 0, info.Size()))
	scanner.Buffer(make([]byte, 64*1024), int(fileutil.MaxRegularFileReadBytes))
	for scanner.Scan() {
		line := scanner.Bytes()
		if len(bytes.TrimSpace(line)) == 0 {
			continue
		}
		if !utf8.Valid(line) {
			return fmt.Errorf("session JSONL record is not valid UTF-8: %s", path)
		}
		var item T
		if err := json.Unmarshal(line, &item); err != nil {
			return err
		}
		if visit != nil {
			if err := visit(item); err != nil {
				return err
			}
		}
	}
	if err := scanner.Err(); err != nil {
		if strings.Contains(err.Error(), "token too long") {
			return fmt.Errorf("session JSONL record exceeds maximum readable size: %s (> %d bytes)", path, fileutil.MaxRegularFileReadBytes)
		}
		return err
	}
	return nil
}

func validateSessionMetadata(meta SessionMetadata, expectedID string) error {
	if err := validateStoreID("session", meta.ID); err != nil {
		return err
	}
	if strings.TrimSpace(expectedID) != "" {
		if err := validateStoreID("session", expectedID); err != nil {
			return err
		}
		if meta.ID != expectedID {
			return fmt.Errorf("session metadata id %q does not match session directory %q", meta.ID, expectedID)
		}
	}
	if strings.TrimSpace(meta.CreatedAt) == "" {
		return errors.New("session created_at is required")
	}
	if _, err := time.Parse(time.RFC3339Nano, meta.CreatedAt); err != nil {
		return fmt.Errorf("session created_at must be RFC3339Nano: %w", err)
	}
	if strings.TrimSpace(meta.Workdir) == "" {
		return errors.New("session workdir is required")
	}
	switch meta.Mode {
	case ModeRun, ModeExec, ModeInit:
	default:
		if strings.TrimSpace(meta.Mode) == "" {
			return errors.New("session mode is required")
		}
		return fmt.Errorf("invalid session mode %q", meta.Mode)
	}
	if strings.TrimSpace(meta.Provider) == "" {
		return errors.New("session provider is required")
	}
	if strings.TrimSpace(meta.Model) == "" {
		return errors.New("session model is required")
	}
	switch meta.CompletionPolicy {
	case CompletionPolicyInteractive, CompletionPolicyAutonomous:
	default:
		if strings.TrimSpace(meta.CompletionPolicy) == "" {
			return errors.New("session completion_policy is required")
		}
		return fmt.Errorf("invalid session completion_policy %q", meta.CompletionPolicy)
	}
	if meta.Depth < 0 {
		return errors.New("session depth must be non-negative")
	}
	parentSessionID := strings.TrimSpace(meta.ParentSessionID)
	rootSessionID := strings.TrimSpace(meta.RootSessionID)
	if parentSessionID != "" {
		if err := validateStoreID("parent session", meta.ParentSessionID); err != nil {
			return err
		}
	}
	if rootSessionID != "" {
		if err := validateStoreID("root session", meta.RootSessionID); err != nil {
			return err
		}
	}
	if parentSessionID == "" {
		if rootSessionID != "" && rootSessionID != meta.ID {
			return fmt.Errorf("root session root_session_id %q must match session id %q", meta.RootSessionID, meta.ID)
		}
		if meta.Depth != 0 {
			return errors.New("root session depth must be zero")
		}
	} else {
		if rootSessionID == "" {
			return errors.New("child session root_session_id is required")
		}
		if meta.Depth <= 0 {
			return errors.New("child session depth must be positive")
		}
	}
	if strings.TrimSpace(meta.QueueJobID) != "" {
		if err := validateStoreID("queue job", meta.QueueJobID); err != nil {
			return err
		}
	}
	if err := validateAgentRole("session", meta.AgentRole); err != nil {
		return err
	}
	if err := validateToolProfile("session", meta.ToolProfile); err != nil {
		return err
	}
	if err := validateProviderOptions(meta.ProviderOptions); err != nil {
		return err
	}
	if err := ValidateEffectiveBudget(meta.EffectiveBudget); err != nil {
		return fmt.Errorf("validate effective_budget: %w", err)
	}
	return nil
}

func validateState(state State) error {
	switch state.Status {
	case StatusRunning, StatusAwaitingInput, StatusPaused, StatusCompleted, StatusCancelled, StatusFailed:
	default:
		if strings.TrimSpace(state.Status) == "" {
			return errors.New("state status is required")
		}
		return fmt.Errorf("invalid state status %q", state.Status)
	}
	if state.Turn < 0 {
		return errors.New("turn must be non-negative")
	}
	if state.PendingSteerCount < 0 {
		return errors.New("pending_steer_count must be non-negative")
	}
	if state.RalphLoopCount < 0 {
		return errors.New("ralph_loop_count must be non-negative")
	}
	if state.ProviderAutoResumeCount < 0 {
		return errors.New("provider_auto_resume_count must be non-negative")
	}
	if state.ProviderMaxTokensResumeCount < 0 {
		return errors.New("provider_max_tokens_resume_count must be non-negative")
	}
	if strings.TrimSpace(state.UpdatedAt) == "" {
		return errors.New("state updated_at is required")
	}
	if _, err := time.Parse(time.RFC3339Nano, state.UpdatedAt); err != nil {
		return fmt.Errorf("state updated_at must be RFC3339Nano: %w", err)
	}
	if state.LastCompactionInputChars < 0 {
		return errors.New("last_compaction_input_chars must be non-negative")
	}
	if err := validateStringList("loaded_skills", state.LoadedSkills); err != nil {
		return err
	}
	return nil
}

func validateProviderOptions(options ProviderOptions) error {
	if options.Temperature != nil && *options.Temperature < 0 {
		return errors.New("provider_options.temperature must be non-negative")
	}
	if options.TopP != nil && *options.TopP < 0 {
		return errors.New("provider_options.top_p must be non-negative")
	}
	if options.MaxOutputTokens < 0 {
		return errors.New("provider_options.max_output_tokens must be non-negative")
	}
	if options.ContextWindowTokens < 0 {
		return errors.New("provider_options.context_window_tokens must be non-negative")
	}
	if options.ThinkingBudget != nil && *options.ThinkingBudget < -1 {
		return errors.New("provider_options.thinking_budget must be -1 or non-negative")
	}
	if options.RetryPolicy != nil {
		if options.RetryPolicy.MaxAttempts < 0 {
			return errors.New("provider_options.retry_policy.max_attempts must be non-negative")
		}
		if options.RetryPolicy.BaseDelayMS < 0 {
			return errors.New("provider_options.retry_policy.base_delay_ms must be non-negative")
		}
	}
	if options.TimeoutPolicy != nil {
		if options.TimeoutPolicy.TimeoutSec < 0 {
			return errors.New("provider_options.timeout_policy.timeout_sec must be non-negative")
		}
		if options.TimeoutPolicy.RequestTimeoutSec < 0 {
			return errors.New("provider_options.timeout_policy.request_timeout_sec must be non-negative")
		}
		if options.TimeoutPolicy.StreamIdleTimeoutMS < 0 {
			return errors.New("provider_options.timeout_policy.stream_idle_timeout_ms must be non-negative")
		}
	}
	return nil
}

func validateStringList(kind string, values []string) error {
	for i, value := range values {
		if strings.TrimSpace(value) == "" {
			return fmt.Errorf("%s contains blank value at index %d", kind, i)
		}
	}
	return nil
}

func validateTodo(todo []TodoItem) error {
	for i, item := range todo {
		if strings.TrimSpace(item.Content) == "" {
			return fmt.Errorf("todo item %d content is required", i+1)
		}
		switch item.Status {
		case "pending", "in_progress", "completed", "cancelled":
		default:
			if strings.TrimSpace(item.Status) == "" {
				return fmt.Errorf("todo item %d status is required", i+1)
			}
			return fmt.Errorf("invalid todo status %q", item.Status)
		}
		switch item.Priority {
		case "", "high", "medium", "low":
		default:
			return fmt.Errorf("invalid todo priority %q", item.Priority)
		}
		if strings.TrimSpace(item.UpdatedAt) == "" {
			return fmt.Errorf("todo item %d updated_at is required", i+1)
		}
		if _, err := time.Parse(time.RFC3339Nano, item.UpdatedAt); err != nil {
			return fmt.Errorf("todo item %d updated_at must be RFC3339Nano: %w", i+1, err)
		}
	}
	return nil
}

func validateFeatureList(featureList FeatureList) error {
	if len(featureList.Features) == 0 {
		return errors.New("at least one feature is required")
	}
	seenIDs := map[string]struct{}{}
	for i, feature := range featureList.Features {
		position := i + 1
		id := strings.TrimSpace(feature.ID)
		if id == "" {
			return fmt.Errorf("feature %d id is required", position)
		}
		if id != feature.ID {
			return fmt.Errorf("invalid feature id %q: leading or trailing whitespace is not allowed", feature.ID)
		}
		if _, exists := seenIDs[feature.ID]; exists {
			return fmt.Errorf("duplicate feature id: %s", feature.ID)
		}
		seenIDs[feature.ID] = struct{}{}
		if strings.TrimSpace(feature.Description) == "" {
			return fmt.Errorf("feature %d description is required", position)
		}
		for stepIndex, step := range feature.Steps {
			if strings.TrimSpace(step) == "" {
				return fmt.Errorf("feature %d step %d is required", position, stepIndex+1)
			}
		}
		switch feature.Status {
		case "pending", "in_progress", "completed":
		default:
			if strings.TrimSpace(feature.Status) == "" {
				return fmt.Errorf("feature %d status is required", position)
			}
			return fmt.Errorf("invalid feature status %q", feature.Status)
		}
		if feature.Passes < 0 {
			return fmt.Errorf("feature %d passes must be non-negative", position)
		}
	}
	return nil
}

func validateSessionContract(contract SessionContract) error {
	if contract.ContractID == "" {
		return errors.New("contract id is required")
	}
	if strings.TrimSpace(contract.ContractID) != contract.ContractID {
		return fmt.Errorf("invalid contract id %q: leading or trailing whitespace is not allowed", contract.ContractID)
	}
	if strings.TrimSpace(contract.Source) == "" {
		return errors.New("contract source is required")
	}
	if strings.TrimSpace(contract.TrustSource) == "" {
		return errors.New("contract trust_source is required")
	}
	if strings.TrimSpace(contract.Profile) == "" {
		return errors.New("contract profile is required")
	}
	if strings.TrimSpace(contract.CreatedAt) == "" {
		return errors.New("contract created_at is required")
	}
	if _, err := time.Parse(time.RFC3339Nano, contract.CreatedAt); err != nil {
		return fmt.Errorf("contract created_at must be RFC3339Nano: %w", err)
	}
	if strings.TrimSpace(contract.UpdatedAt) == "" {
		return errors.New("contract updated_at is required")
	}
	if _, err := time.Parse(time.RFC3339Nano, contract.UpdatedAt); err != nil {
		return fmt.Errorf("contract updated_at must be RFC3339Nano: %w", err)
	}
	if err := validateRequiredArtifacts(contract.RequiredArtifacts); err != nil {
		return err
	}
	return nil
}

func validateContractHistory(contracts []SessionContract) error {
	for i, contract := range contracts {
		if err := validateSessionContract(contract); err != nil {
			return fmt.Errorf("validate contract history entry %d: %w", i+1, err)
		}
	}
	return nil
}

func validateSteerRequests(requests []SteerRequest) error {
	seen := map[string]struct{}{}
	for i, request := range requests {
		if err := validateSteerRequest(request); err != nil {
			return fmt.Errorf("steer request %d: %w", i+1, err)
		}
		if _, exists := seen[request.ID]; exists {
			return fmt.Errorf("duplicate steer request id: %s", request.ID)
		}
		seen[request.ID] = struct{}{}
	}
	return nil
}

func validateSteerRequest(request SteerRequest) error {
	if err := validateStoreID("steer request", request.ID); err != nil {
		return err
	}
	if strings.TrimSpace(request.CreatedAt) == "" {
		return errors.New("steer request created_at is required")
	}
	if _, err := time.Parse(time.RFC3339Nano, request.CreatedAt); err != nil {
		return fmt.Errorf("steer request created_at must be RFC3339Nano: %w", err)
	}
	switch request.Source {
	case "cli", "web", "agent":
	default:
		if strings.TrimSpace(request.Source) == "" {
			return errors.New("steer request source is required")
		}
		return fmt.Errorf("invalid steer request source %q", request.Source)
	}
	if strings.TrimSpace(request.Text) == "" {
		return errors.New("steer request text is required")
	}
	switch request.Status {
	case SteerStatusPending, SteerStatusAccepted, SteerStatusDeferred, SteerStatusRejected:
	default:
		if strings.TrimSpace(request.Status) == "" {
			return errors.New("steer request status is required")
		}
		return fmt.Errorf("invalid steer request status %q", request.Status)
	}
	return nil
}

func validateBackgroundNotifications(notifications []BackgroundNotification) error {
	seenQueueJobs := map[string]struct{}{}
	seenChildSessions := map[string]struct{}{}
	for i, notification := range notifications {
		if err := validateBackgroundNotification(notification); err != nil {
			return fmt.Errorf("background notification %d: %w", i+1, err)
		}
		if strings.TrimSpace(notification.QueueJobID) == "" {
			if notification.Source == BackgroundSourceChildSession && strings.TrimSpace(notification.SessionID) != "" {
				if _, exists := seenChildSessions[notification.SessionID]; exists {
					return fmt.Errorf("duplicate background notification child session_id: %s", notification.SessionID)
				}
				seenChildSessions[notification.SessionID] = struct{}{}
			}
			continue
		}
		if _, exists := seenQueueJobs[notification.QueueJobID]; exists {
			return fmt.Errorf("duplicate background notification queue_job_id: %s", notification.QueueJobID)
		}
		seenQueueJobs[notification.QueueJobID] = struct{}{}
	}
	return nil
}

func validateBackgroundNotification(notification BackgroundNotification) error {
	if err := validateStoreID("background notification", notification.ID); err != nil {
		return err
	}
	if strings.TrimSpace(notification.CreatedAt) == "" {
		return errors.New("background notification created_at is required")
	}
	if _, err := time.Parse(time.RFC3339Nano, notification.CreatedAt); err != nil {
		return fmt.Errorf("background notification created_at must be RFC3339Nano: %w", err)
	}
	switch notification.Source {
	case BackgroundSourceQueue, BackgroundSourceChildSession:
	case BackgroundSourceCoordinationDeadlock:
		// Coordination-deadlock notifications are runtime liveness signals, not
		// queue job results: they carry no queue_job_id and a sentinel status.
		// They only require an identifiable parent session and pending delivery.
		if strings.TrimSpace(notification.SessionID) != "" {
			if err := validateStoreID("background notification session", notification.SessionID); err != nil {
				return err
			}
		}
		if notification.Status != "coordination_deadlock" {
			return fmt.Errorf("coordination deadlock notification status must be coordination_deadlock, got %q", notification.Status)
		}
		switch notification.DeliveryStatus {
		case BackgroundNotificationPending, BackgroundNotificationAccepted:
		default:
			return fmt.Errorf("invalid background notification delivery_status %q", notification.DeliveryStatus)
		}
		return nil
	default:
		if strings.TrimSpace(notification.Source) == "" {
			return errors.New("background notification source is required")
		}
		return fmt.Errorf("invalid background notification source %q", notification.Source)
	}
	if notification.Source == BackgroundSourceQueue {
		if strings.TrimSpace(notification.QueueJobID) == "" {
			return errors.New("background notification queue_job_id is required")
		}
		if err := validateStoreID("queue job", notification.QueueJobID); err != nil {
			return err
		}
	} else if strings.TrimSpace(notification.QueueJobID) != "" {
		if err := validateStoreID("queue job", notification.QueueJobID); err != nil {
			return err
		}
	} else if strings.TrimSpace(notification.SessionID) == "" {
		return errors.New("child_session background notification session_id is required")
	}
	if strings.TrimSpace(notification.SessionID) != "" {
		if err := validateStoreID("background notification session", notification.SessionID); err != nil {
			return err
		}
	}
	if err := validateAgentRole("background notification", notification.AgentRole); err != nil {
		return err
	}
	if err := validateToolProfile("background notification", notification.ToolProfile); err != nil {
		return err
	}
	if err := validateProviderOptions(notification.ProviderOptions); err != nil {
		return err
	}
	if strings.TrimSpace(notification.IsolationMode) != "" {
		switch notification.IsolationMode {
		case "off", "auto", "copy", "git":
		default:
			return fmt.Errorf("invalid background notification isolation_mode %q", notification.IsolationMode)
		}
	}
	if strings.TrimSpace(notification.Status) == "" {
		return errors.New("background notification status is required")
	}
	if !isQueueStatus(notification.Status) {
		return fmt.Errorf("invalid background notification status %q", notification.Status)
	}
	if !isBackgroundResultQueueStatus(notification.Status) {
		return fmt.Errorf("background notification status must be blocked, completed, cancelled, or failed, got %q", notification.Status)
	}
	if strings.TrimSpace(notification.SessionStatus) != "" {
		switch notification.SessionStatus {
		case StatusRunning, StatusAwaitingInput, StatusPaused, StatusCompleted, StatusCancelled, StatusFailed:
		default:
			return fmt.Errorf("invalid background notification session_status %q", notification.SessionStatus)
		}
	}
	if err := validateBackgroundNotificationResultStatus(notification); err != nil {
		return err
	}
	if strings.TrimSpace(notification.StopReason) != "" {
		switch notification.StopReason {
		case QueueStopReasonParentStop, QueueStopReasonAgentStop, QueueStopReasonCancelled, QueueStopReasonHumanWait, QueueStopReasonSubBudget:
		default:
			return fmt.Errorf("invalid background notification stop_reason %q", notification.StopReason)
		}
	}
	if err := ValidateTaskReport(notification.TaskReport); err != nil {
		return fmt.Errorf("validate background notification task_report: %w", err)
	}
	switch notification.DeliveryStatus {
	case BackgroundNotificationPending, BackgroundNotificationAccepted:
	default:
		if strings.TrimSpace(notification.DeliveryStatus) == "" {
			return errors.New("background notification delivery_status is required")
		}
		return fmt.Errorf("invalid background notification delivery_status %q", notification.DeliveryStatus)
	}
	if err := validateStringList("background notification visible_paths", notification.VisiblePaths); err != nil {
		return err
	}
	if err := validateStringList("background notification available_actions", notification.AvailableActions); err != nil {
		return err
	}
	for _, visiblePath := range notification.VisiblePaths {
		if _, err := validateStoreRelativePath("background notification visible_paths", visiblePath); err != nil {
			return err
		}
	}
	return nil
}

func validateBackgroundNotificationResultStatus(notification BackgroundNotification) error {
	sessionStatus := strings.TrimSpace(notification.SessionStatus)
	if sessionStatus == "" {
		return nil
	}
	switch notification.Status {
	case QueueStatusCompleted:
		if sessionStatus != StatusCompleted {
			return fmt.Errorf("completed background notification session_status must be completed, got %q", notification.SessionStatus)
		}
	case QueueStatusCancelled:
		if sessionStatus != StatusCancelled && !(notification.StopReason == QueueStopReasonAgentStop && sessionStatus == StatusPaused) {
			return fmt.Errorf("cancelled background notification session_status must be cancelled or a budget-paused settlement, got %q", notification.SessionStatus)
		}
	case QueueStatusFailed:
		if strings.TrimSpace(notification.LastError) == "" && sessionStatus != StatusFailed {
			return fmt.Errorf("failed background notification session_status must be failed unless last_error is set, got %q", notification.SessionStatus)
		}
	case QueueStatusBlocked:
		switch sessionStatus {
		case StatusAwaitingInput, StatusPaused:
		case StatusRunning:
			if queueLeaseReclaimedError(notification.LastError) {
				return nil
			}
			fallthrough
		default:
			return fmt.Errorf("blocked background notification session_status must be awaiting_input or paused, got %q", notification.SessionStatus)
		}
	}
	return nil
}

func validateQueueJob(job QueueJob) error {
	if err := validateStoreID("queue job", job.ID); err != nil {
		return err
	}
	if strings.TrimSpace(job.Status) == "" {
		return errors.New("queue job status is required")
	}
	if !isQueueStatus(job.Status) {
		return fmt.Errorf("invalid queue job status %q", job.Status)
	}
	if strings.TrimSpace(job.CreatedAt) == "" {
		return errors.New("queue job created_at is required")
	}
	if _, err := time.Parse(time.RFC3339Nano, job.CreatedAt); err != nil {
		return fmt.Errorf("queue job created_at must be RFC3339Nano: %w", err)
	}
	if strings.TrimSpace(job.UpdatedAt) == "" {
		return errors.New("queue job updated_at is required")
	}
	if _, err := time.Parse(time.RFC3339Nano, job.UpdatedAt); err != nil {
		return fmt.Errorf("queue job updated_at must be RFC3339Nano: %w", err)
	}
	if strings.TrimSpace(job.ClaimedAt) != "" {
		if _, err := time.Parse(time.RFC3339Nano, job.ClaimedAt); err != nil {
			return fmt.Errorf("queue job claimed_at must be RFC3339Nano: %w", err)
		}
	}
	if strings.TrimSpace(job.HeartbeatAt) != "" {
		if _, err := time.Parse(time.RFC3339Nano, job.HeartbeatAt); err != nil {
			return fmt.Errorf("queue job heartbeat_at must be RFC3339Nano: %w", err)
		}
	}
	if strings.TrimSpace(job.Prompt) == "" {
		return errors.New("queue job prompt is required")
	}
	switch job.Mode {
	case ModeRun, ModeExec, ModeInit:
	default:
		if strings.TrimSpace(job.Mode) == "" {
			return errors.New("queue job mode is required")
		}
		return fmt.Errorf("invalid queue job mode %q", job.Mode)
	}
	parentSessionID := strings.TrimSpace(job.ParentSessionID)
	rootSessionID := strings.TrimSpace(job.RootSessionID)
	if parentSessionID != "" {
		if err := validateStoreID("queue job parent session", job.ParentSessionID); err != nil {
			return err
		}
	}
	if rootSessionID != "" {
		if err := validateStoreID("queue job root session", job.RootSessionID); err != nil {
			return err
		}
	}
	if parentSessionID == "" {
		if rootSessionID != "" {
			return errors.New("queue job root_session_id requires parent_session_id")
		}
	} else if rootSessionID == "" {
		return errors.New("queue job root_session_id is required for parent-linked jobs")
	}
	if strings.TrimSpace(job.SessionID) != "" {
		if err := validateStoreID("queue job session", job.SessionID); err != nil {
			return err
		}
	}
	if strings.TrimSpace(job.SessionStatus) != "" {
		switch job.SessionStatus {
		case StatusRunning, StatusAwaitingInput, StatusPaused, StatusCompleted, StatusCancelled, StatusFailed:
		default:
			return fmt.Errorf("invalid queue job session_status %q", job.SessionStatus)
		}
	}
	if err := validateQueueJobResultStatus(job); err != nil {
		return err
	}
	if err := validateAgentRole("queue job", job.AgentRole); err != nil {
		return err
	}
	if err := validateToolProfile("queue job", job.ToolProfile); err != nil {
		return err
	}
	if err := validateProviderOptions(job.ProviderOptions); err != nil {
		return err
	}
	if job.WorkerPID < 0 {
		return errors.New("queue job worker_pid must be non-negative")
	}
	if strings.TrimSpace(job.WaitMode) != "" {
		switch job.WaitMode {
		case "wait-all", "wait-any":
		default:
			return fmt.Errorf("invalid queue job wait_mode %q", job.WaitMode)
		}
	}
	if strings.TrimSpace(job.StopReason) != "" {
		switch job.StopReason {
		case QueueStopReasonParentStop, QueueStopReasonAgentStop, QueueStopReasonCancelled, QueueStopReasonHumanWait, QueueStopReasonSubBudget:
		default:
			return fmt.Errorf("invalid queue job stop_reason %q", job.StopReason)
		}
	}
	if err := ValidateTaskReport(job.TaskReport); err != nil {
		return fmt.Errorf("validate queue job task_report: %w", err)
	}
	if strings.TrimSpace(job.IsolationMode) != "" {
		switch job.IsolationMode {
		case "off", "auto", "copy", "git":
		default:
			return fmt.Errorf("invalid queue job isolation_mode %q", job.IsolationMode)
		}
	}
	if err := validateStringList("queue job visible_paths", job.VisiblePaths); err != nil {
		return err
	}
	if err := ValidateEffectiveBudget(job.EffectiveBudget); err != nil {
		return fmt.Errorf("validate queue job effective_budget: %w", err)
	}
	for _, visiblePath := range job.VisiblePaths {
		if _, err := validateStoreRelativePath("queue job visible_paths", visiblePath); err != nil {
			return err
		}
	}
	return nil
}

func validateQueueJobResultStatus(job QueueJob) error {
	sessionStatus := strings.TrimSpace(job.SessionStatus)
	if strings.TrimSpace(job.SessionID) == "" || sessionStatus == "" {
		return nil
	}
	switch job.Status {
	case QueueStatusCompleted:
		if sessionStatus != StatusCompleted {
			return fmt.Errorf("completed queue job session_status must be completed, got %q", job.SessionStatus)
		}
	case QueueStatusFailed:
		if strings.TrimSpace(job.LastError) == "" && sessionStatus != StatusFailed {
			return fmt.Errorf("failed queue job session_status must be failed unless last_error is set, got %q", job.SessionStatus)
		}
	case QueueStatusCancelled:
		if sessionStatus != StatusCancelled && !(job.StopReason == QueueStopReasonAgentStop && sessionStatus == StatusPaused) {
			return fmt.Errorf("cancelled queue job session_status must be cancelled or a budget-paused settlement, got %q", job.SessionStatus)
		}
	case QueueStatusBlocked:
		switch sessionStatus {
		case StatusAwaitingInput, StatusPaused:
		case StatusRunning:
			if QueueJobLeaseWasReclaimed(job) {
				return nil
			}
			fallthrough
		default:
			return fmt.Errorf("blocked queue job session_status must be awaiting_input or paused, got %q", job.SessionStatus)
		}
	}
	return nil
}

func validateQueueJobStatusDirectory(job QueueJob, directoryStatus string) error {
	if job.Status != directoryStatus {
		return fmt.Errorf("queue job status %s does not match queue directory %s", job.Status, directoryStatus)
	}
	return nil
}

func validateAgentRole(kind, role string) error {
	if strings.TrimSpace(role) == "" {
		return nil
	}
	switch role {
	case "planner", "generator", "evaluator", "explorer":
		return nil
	default:
		return fmt.Errorf("invalid %s agent_role %q", kind, role)
	}
}

func validateToolProfile(kind, profile string) error {
	if strings.TrimSpace(profile) == "" {
		return nil
	}
	switch profile {
	case ToolProfileDefault, ToolProfileExplorerReadOnly:
		return nil
	default:
		return fmt.Errorf("invalid %s tool_profile %q", kind, profile)
	}
}

// ValidateQueueJobSnapshot validates a queue job loaded from durable storage
// without reconciling linked sessions or mutating queue files.
func ValidateQueueJobSnapshot(job QueueJob) error {
	return validateQueueJob(job)
}

// ValidateQueueJobSnapshotInStatus validates a queue job loaded from a specific
// queue status directory without reconciling linked sessions or mutating files.
func ValidateQueueJobSnapshotInStatus(job QueueJob, directoryStatus string) error {
	if err := validateQueueJob(job); err != nil {
		return err
	}
	return validateQueueJobStatusDirectory(job, directoryStatus)
}

func normalizeAndValidateParentCoordination(sessionID string, coordination *ParentCoordination) error {
	if coordination == nil {
		return errors.New("parent coordination is required")
	}
	if coordination.SchemaVersion == 0 {
		coordination.SchemaVersion = 1
	}
	if strings.TrimSpace(coordination.UpdatedAt) == "" {
		coordination.UpdatedAt = time.Now().UTC().Format(time.RFC3339Nano)
	}
	if err := normalizeParentCoordinationWaitMode(coordination); err != nil {
		return err
	}
	return validateParentCoordination(sessionID, *coordination)
}

func normalizeParentCoordinationWaitMode(coordination *ParentCoordination) error {
	switch strings.ToLower(strings.TrimSpace(coordination.WaitMode)) {
	case "", "default", "all", "wait-all", "wait_all":
		coordination.WaitMode = "wait-all"
	case "any", "wait-any", "wait_any":
		coordination.WaitMode = "wait-any"
	default:
		return fmt.Errorf("invalid parent coordination wait_mode %q", coordination.WaitMode)
	}
	return nil
}

func validateParentCoordination(sessionID string, coordination ParentCoordination) error {
	if strings.TrimSpace(coordination.ParentSessionID) == "" {
		return errors.New("parent coordination parent_session_id is required")
	}
	if coordination.ParentSessionID != sessionID {
		return fmt.Errorf("parent coordination parent_session_id %q does not match session %q", coordination.ParentSessionID, sessionID)
	}
	if err := validateStoreID("parent coordination parent session", coordination.ParentSessionID); err != nil {
		return err
	}
	switch coordination.WaitMode {
	case "wait-all", "wait-any":
	default:
		if strings.TrimSpace(coordination.WaitMode) == "" {
			return errors.New("parent coordination wait_mode is required")
		}
		return fmt.Errorf("invalid parent coordination wait_mode %q", coordination.WaitMode)
	}
	if strings.TrimSpace(coordination.UpdatedAt) == "" {
		return errors.New("parent coordination updated_at is required")
	}
	if _, err := time.Parse(time.RFC3339Nano, coordination.UpdatedAt); err != nil {
		return fmt.Errorf("parent coordination updated_at must be RFC3339Nano: %w", err)
	}
	seenChildSessions := map[string]string{}
	if err := validateParentCoordinationIDList("child session", "unresolved_child_sessions", coordination.UnresolvedChildSessions, seenChildSessions); err != nil {
		return err
	}
	if err := validateParentCoordinationIDList("child session", "completed_child_sessions", coordination.CompletedChildSessions, seenChildSessions); err != nil {
		return err
	}
	if err := validateParentCoordinationIDList("child session", "failed_child_sessions", coordination.FailedChildSessions, seenChildSessions); err != nil {
		return err
	}
	if err := validateParentCoordinationIDList("child session", "cancelled_child_sessions", coordination.CancelledChildSessions, seenChildSessions); err != nil {
		return err
	}
	seenQueueJobs := map[string]string{}
	if err := validateParentCoordinationIDList("queue job", "unresolved_queue_jobs", coordination.UnresolvedQueueJobs, seenQueueJobs); err != nil {
		return err
	}
	if err := validateParentCoordinationIDList("queue job", "completed_queue_jobs", coordination.CompletedQueueJobs, seenQueueJobs); err != nil {
		return err
	}
	if err := validateParentCoordinationIDList("queue job", "failed_queue_jobs", coordination.FailedQueueJobs, seenQueueJobs); err != nil {
		return err
	}
	if err := validateParentCoordinationIDList("queue job", "cancelled_queue_jobs", coordination.CancelledQueueJobs, seenQueueJobs); err != nil {
		return err
	}
	seenWaitingChildren := map[string]string{}
	if err := validateParentCoordinationIDList("child session", "waiting_approval_child_sessions", coordination.WaitingApprovalChildSessions, seenWaitingChildren); err != nil {
		return err
	}
	seenWaitingJobs := map[string]string{}
	if err := validateParentCoordinationIDList("queue job", "waiting_approval_queue_jobs", coordination.WaitingApprovalQueueJobs, seenWaitingJobs); err != nil {
		return err
	}
	if coordination.DeliveryWatermarkSeq < 0 || coordination.NextReportSeq < 0 || coordination.AllocatedChildTokens < 0 || coordination.ConsumedChildTokens < 0 || coordination.AllocatedChildRequests < 0 || coordination.ConsumedChildRequests < 0 {
		return errors.New("parent coordination watermark and sub-budget counters must be non-negative")
	}
	seenLedgerKeys := make(map[string]struct{}, len(coordination.ChildSubBudgetLedger))
	for _, entry := range coordination.ChildSubBudgetLedger {
		if strings.TrimSpace(entry.Key) == "" {
			return errors.New("parent coordination child_sub_budget_ledger key is required")
		}
		if entry.ReservedTokens < 0 || entry.ConsumedTokens < 0 || entry.ReservedRequests < 0 || entry.ConsumedRequests < 0 {
			return errors.New("parent coordination child_sub_budget_ledger counters must be non-negative")
		}
		if _, dup := seenLedgerKeys[entry.Key]; dup {
			return fmt.Errorf("duplicate parent coordination child_sub_budget_ledger key %q", entry.Key)
		}
		seenLedgerKeys[entry.Key] = struct{}{}
	}
	if strings.TrimSpace(coordination.LastDeliveredAt) != "" {
		if _, err := time.Parse(time.RFC3339Nano, coordination.LastDeliveredAt); err != nil {
			return fmt.Errorf("parent coordination last_delivered_at must be RFC3339Nano: %w", err)
		}
	}
	return nil
}

func validateCancelRequest(request CancelRequest, sessionID string) error {
	if request.SchemaVersion <= 0 {
		return errors.New("cancel request schema_version must be positive")
	}
	if strings.TrimSpace(request.ID) == "" {
		return errors.New("cancel request id is required")
	}
	if request.SessionID != sessionID {
		return fmt.Errorf("cancel request session_id %q does not match session %q", request.SessionID, sessionID)
	}
	if err := validateStoreID("cancel request session", request.SessionID); err != nil {
		return err
	}
	if err := validateStoreID("cancel request parent session", request.ParentSessionID); err != nil {
		return err
	}
	if strings.TrimSpace(request.QueueJobID) != "" {
		if err := validateStoreID("cancel request queue job", request.QueueJobID); err != nil {
			return err
		}
	}
	if strings.TrimSpace(request.Reason) == "" {
		return errors.New("cancel request reason is required")
	}
	switch request.Status {
	case CancelRequestStatusRequested, CancelRequestStatusApplied, CancelRequestStatusSuperseded:
	default:
		return fmt.Errorf("invalid cancel request status %q", request.Status)
	}
	if _, err := time.Parse(time.RFC3339Nano, request.RequestedAt); err != nil {
		return fmt.Errorf("cancel request requested_at must be RFC3339Nano: %w", err)
	}
	if strings.TrimSpace(request.AppliedAt) != "" {
		if _, err := time.Parse(time.RFC3339Nano, request.AppliedAt); err != nil {
			return fmt.Errorf("cancel request applied_at must be RFC3339Nano: %w", err)
		}
	}
	return nil
}

func validateParentCoordinationIDList(kind, field string, values []string, seen map[string]string) error {
	for i, value := range values {
		if strings.TrimSpace(value) == "" {
			return fmt.Errorf("parent coordination %s contains blank %s id at index %d", field, kind, i)
		}
		if err := validateStoreID("parent coordination "+kind, value); err != nil {
			return err
		}
		if previousField, exists := seen[value]; exists {
			if previousField == field {
				return fmt.Errorf("duplicate parent coordination %s id: %s", kind, value)
			}
			if kind == "queue job" {
				return fmt.Errorf("queue job %q appears in multiple parent coordination queue sets: %s and %s", value, previousField, field)
			}
			return fmt.Errorf("child session %q appears in multiple parent coordination child session sets: %s and %s", value, previousField, field)
		}
		seen[value] = field
	}
	return nil
}

func validateProviderAttempts(attempts []ProviderAttempt) error {
	for i, attempt := range attempts {
		if err := validateProviderAttempt(attempt); err != nil {
			return fmt.Errorf("provider attempt %d: %w", i+1, err)
		}
	}
	return nil
}

func validateProviderAttempt(attempt ProviderAttempt) error {
	if attempt.Turn < 0 {
		return errors.New("provider attempt turn must be non-negative")
	}
	if attempt.Attempt < 0 {
		return errors.New("provider attempt attempt must be non-negative")
	}
	if strings.TrimSpace(attempt.Provider) == "" {
		return errors.New("provider attempt provider is required")
	}
	if strings.TrimSpace(attempt.Model) == "" {
		return errors.New("provider attempt model is required")
	}
	switch attempt.Outcome {
	case "retry", "auto_resume", "max_tokens_resume", "failure", "success":
	default:
		if strings.TrimSpace(attempt.Outcome) == "" {
			return errors.New("provider attempt outcome is required")
		}
		return fmt.Errorf("invalid provider attempt outcome %q", attempt.Outcome)
	}
	if attempt.RequestTimeoutSec < 0 {
		return errors.New("provider attempt request_timeout_sec must be non-negative")
	}
	if attempt.StreamIdleTimeoutMS < 0 {
		return errors.New("provider attempt stream_idle_timeout_ms must be non-negative")
	}
	if attempt.StatusCode < 0 {
		return errors.New("provider attempt status_code must be non-negative")
	}
	if attempt.BackoffMS < 0 {
		return errors.New("provider attempt backoff_ms must be non-negative")
	}
	if attempt.CacheCreationInputTokens < 0 {
		return errors.New("provider attempt cache_creation_input_tokens must be non-negative")
	}
	if attempt.CacheReadInputTokens < 0 {
		return errors.New("provider attempt cache_read_input_tokens must be non-negative")
	}
	if strings.TrimSpace(attempt.CreatedAt) == "" {
		return errors.New("provider attempt created_at is required")
	}
	if _, err := time.Parse(time.RFC3339Nano, attempt.CreatedAt); err != nil {
		return fmt.Errorf("provider attempt created_at must be RFC3339Nano: %w", err)
	}
	return nil
}

func normalizeAndValidateProviderRawSidecar(sidecar *ProviderRawSidecar) error {
	if sidecar == nil {
		return errors.New("provider raw sidecar is required")
	}
	if sidecar.SchemaVersion == 0 {
		sidecar.SchemaVersion = 1
	}
	if strings.TrimSpace(sidecar.Timestamp) == "" {
		sidecar.Timestamp = time.Now().UTC().Format(time.RFC3339Nano)
	}
	return validateProviderRawSidecar(*sidecar, sidecar.Turn)
}

func validateProviderRawSidecar(sidecar ProviderRawSidecar, expectedTurn int) error {
	if sidecar.SchemaVersion != 1 {
		return fmt.Errorf("unsupported provider raw sidecar schema_version %d", sidecar.SchemaVersion)
	}
	if sidecar.Turn <= 0 {
		return errors.New("provider raw sidecar turn must be positive")
	}
	if expectedTurn > 0 && sidecar.Turn != expectedTurn {
		return fmt.Errorf("provider raw sidecar turn %d does not match requested turn %d", sidecar.Turn, expectedTurn)
	}
	if strings.TrimSpace(sidecar.Provider) == "" {
		return errors.New("provider raw sidecar provider is required")
	}
	if strings.TrimSpace(sidecar.Model) == "" {
		return errors.New("provider raw sidecar model is required")
	}
	if strings.TrimSpace(sidecar.Timestamp) == "" {
		return errors.New("provider raw sidecar timestamp is required")
	}
	if _, err := time.Parse(time.RFC3339Nano, sidecar.Timestamp); err != nil {
		return fmt.Errorf("provider raw sidecar timestamp must be RFC3339Nano: %w", err)
	}
	switch sidecar.StopReason {
	case "", "tool_use", "done_candidate", "completed", "max_tokens", "blocked", "cancelled", "error":
	default:
		return fmt.Errorf("invalid provider raw sidecar stop_reason %q", sidecar.StopReason)
	}
	return nil
}

func validateMessages(messages []Message) error {
	for i, message := range messages {
		if err := validateMessage(message); err != nil {
			return fmt.Errorf("message %d: %w", i+1, err)
		}
	}
	return nil
}

func validateMessage(message Message) error {
	if err := validateStoreID("message", message.ID); err != nil {
		return err
	}
	switch message.Role {
	case "user", "assistant", "tool", "system":
	default:
		if strings.TrimSpace(message.Role) == "" {
			return errors.New("message role is required")
		}
		return fmt.Errorf("invalid message role %q", message.Role)
	}
	if strings.TrimSpace(message.CreatedAt) == "" {
		return errors.New("message created_at is required")
	}
	if _, err := time.Parse(time.RFC3339Nano, message.CreatedAt); err != nil {
		return fmt.Errorf("message created_at must be RFC3339Nano: %w", err)
	}
	switch message.Role {
	case "user", "system":
		if strings.TrimSpace(message.Text) == "" {
			return fmt.Errorf("%s message text is required", message.Role)
		}
		if len(message.ToolCalls) > 0 {
			return fmt.Errorf("%s message cannot contain tool_calls", message.Role)
		}
		if len(message.ToolResults) > 0 {
			return fmt.Errorf("%s message cannot contain tool_results", message.Role)
		}
	case "assistant":
		if strings.TrimSpace(message.Text) == "" && strings.TrimSpace(message.Thinking) == "" && len(message.ToolCalls) == 0 && len(message.ProviderContentBlocks) == 0 {
			return errors.New("assistant message must contain text, thinking, tool_calls, or provider_content_blocks")
		}
		if len(message.ToolResults) > 0 {
			return errors.New("assistant message cannot contain tool_results")
		}
	case "tool":
		if len(message.ToolResults) == 0 {
			return errors.New("tool message must contain tool_results")
		}
		if strings.TrimSpace(message.Text) != "" || strings.TrimSpace(message.Thinking) != "" || len(message.ToolCalls) > 0 || len(message.ProviderContentBlocks) > 0 {
			return errors.New("tool message can only contain tool_results")
		}
	}
	if err := validateToolCalls(message.ToolCalls); err != nil {
		return err
	}
	if err := validateToolResults(message.ToolResults); err != nil {
		return err
	}
	if err := validateProviderContentBlocks(message.ProviderContentBlocks); err != nil {
		return err
	}
	return nil
}

func validateToolCalls(calls []ToolCall) error {
	seen := map[string]struct{}{}
	for i, call := range calls {
		position := i + 1
		if err := validateStoreID("tool_call", call.ID); err != nil {
			return fmt.Errorf("tool_call %d: %w", position, err)
		}
		if _, exists := seen[call.ID]; exists {
			return fmt.Errorf("duplicate tool_call id: %s", call.ID)
		}
		seen[call.ID] = struct{}{}
		if strings.TrimSpace(call.Name) == "" {
			return fmt.Errorf("tool_call %d name is required", position)
		}
		if len(bytes.TrimSpace(call.Arguments)) == 0 {
			return fmt.Errorf("tool_call %d arguments are required", position)
		}
		var object map[string]json.RawMessage
		if err := json.Unmarshal(call.Arguments, &object); err != nil {
			return fmt.Errorf("tool_call %d arguments must be valid JSON object: %w", position, err)
		}
		if object == nil {
			return fmt.Errorf("tool_call %d arguments must be valid JSON object", position)
		}
		if strings.TrimSpace(call.ProviderCallID) != "" {
			if err := validateStoreID("tool_call provider_call", call.ProviderCallID); err != nil {
				return fmt.Errorf("tool_call %d: %w", position, err)
			}
		}
	}
	return nil
}

func validateToolResults(results []ToolResult) error {
	for i, result := range results {
		position := i + 1
		if strings.TrimSpace(result.ToolCallID) != "" {
			if err := validateStoreID("tool_result tool_call", result.ToolCallID); err != nil {
				return fmt.Errorf("tool_result %d: %w", position, err)
			}
		}
		if strings.TrimSpace(result.Name) == "" {
			return fmt.Errorf("tool_result %d name is required", position)
		}
	}
	return nil
}

func validateProviderContentBlocks(blocks []ProviderContentBlock) error {
	for i, block := range blocks {
		position := i + 1
		provider := strings.TrimSpace(block.Provider)
		if provider == "" {
			return fmt.Errorf("provider_content_block %d provider is required", position)
		}
		if provider != block.Provider {
			return fmt.Errorf("provider_content_block %d invalid provider %q", position, block.Provider)
		}
		switch provider {
		case "openai", "anthropic", "google":
		default:
			return fmt.Errorf("provider_content_block %d invalid provider %q", position, block.Provider)
		}
		if strings.TrimSpace(block.Type) == "" {
			return fmt.Errorf("provider_content_block %d type is required", position)
		}
		if block.Sequence < 0 {
			return fmt.Errorf("provider_content_block %d sequence must be non-negative", position)
		}
		for _, summary := range block.Summary {
			if strings.TrimSpace(summary) == "" {
				return fmt.Errorf("provider_content_block %d summary contains blank value", position)
			}
		}
		if len(bytes.TrimSpace(block.Input)) > 0 {
			if err := validateJSONObject(block.Input); err != nil {
				return fmt.Errorf("provider_content_block %d input must be valid JSON object: %w", position, err)
			}
		}
		if len(bytes.TrimSpace(block.Args)) > 0 {
			if err := validateJSONObject(block.Args); err != nil {
				return fmt.Errorf("provider_content_block %d args must be valid JSON object: %w", position, err)
			}
		}
	}
	return nil
}

func validateJSONObject(raw json.RawMessage) error {
	var object map[string]json.RawMessage
	if err := json.Unmarshal(bytes.TrimSpace(raw), &object); err != nil {
		return err
	}
	if object == nil {
		return errors.New("value is not a JSON object")
	}
	return nil
}

func validateEvents(sessionID string, items []events.Event) error {
	seen := map[string]struct{}{}
	for i, item := range items {
		if err := validateEvent(sessionID, item); err != nil {
			return fmt.Errorf("event %d: %w", i+1, err)
		}
		if _, exists := seen[item.ID]; exists {
			return fmt.Errorf("duplicate event id: %s", item.ID)
		}
		seen[item.ID] = struct{}{}
	}
	return nil
}

func validateEvent(sessionID string, item events.Event) error {
	if err := validateStoreID("event", item.ID); err != nil {
		return err
	}
	if err := validateStoreID("event session", item.SessionID); err != nil {
		return err
	}
	if item.SessionID != sessionID {
		return fmt.Errorf("event session_id %q does not match session %q", item.SessionID, sessionID)
	}
	if strings.TrimSpace(item.Type) == "" {
		return errors.New("event type is required")
	}
	if strings.TrimSpace(item.Time) == "" {
		return errors.New("event time is required")
	}
	if _, err := time.Parse(time.RFC3339Nano, item.Time); err != nil {
		return fmt.Errorf("event time must be RFC3339Nano: %w", err)
	}
	if strings.TrimSpace(item.Phase) == "" {
		return errors.New("event phase is required")
	}
	return nil
}

func normalizeAndValidateLongRunCheckpoint(sessionID string, checkpoint *LongRunCheckpoint) error {
	if checkpoint == nil {
		return errors.New("long-run checkpoint is required")
	}
	if checkpoint.SchemaVersion == 0 {
		checkpoint.SchemaVersion = 1
	}
	if strings.TrimSpace(checkpoint.CreatedAt) == "" {
		checkpoint.CreatedAt = time.Now().UTC().Format(time.RFC3339Nano)
	}
	return validateLongRunCheckpoint(sessionID, *checkpoint)
}

func validateLongRunCheckpoint(sessionID string, checkpoint LongRunCheckpoint) error {
	if err := validateStoreID("long-run checkpoint session", checkpoint.SessionID); err != nil {
		return err
	}
	if checkpoint.SessionID != sessionID {
		return fmt.Errorf("long-run checkpoint session_id %q does not match session %q", checkpoint.SessionID, sessionID)
	}
	if strings.TrimSpace(checkpoint.RootSessionID) != "" {
		if err := validateStoreID("long-run checkpoint root session", checkpoint.RootSessionID); err != nil {
			return err
		}
	}
	if strings.TrimSpace(checkpoint.Provider) == "" {
		return errors.New("long-run checkpoint provider is required")
	}
	if strings.TrimSpace(checkpoint.Model) == "" {
		return errors.New("long-run checkpoint model is required")
	}
	if err := validateProviderOptions(checkpoint.EffectiveProviderOptions); err != nil {
		return err
	}
	if strings.TrimSpace(checkpoint.Workdir) == "" {
		return errors.New("long-run checkpoint workdir is required")
	}
	if strings.TrimSpace(checkpoint.ParentWaitState) != "" {
		switch checkpoint.ParentWaitState {
		case "waiting", "parked", "ready":
		default:
			return fmt.Errorf("invalid long-run checkpoint parent_wait_state %q", checkpoint.ParentWaitState)
		}
	}
	if err := validateStringList("long-run checkpoint resume_hints", checkpoint.ResumeHints); err != nil {
		return err
	}
	if err := validateStringList("long-run checkpoint task_summary keys", mapKeys(checkpoint.TaskSummary)); err != nil {
		return err
	}
	for key, value := range checkpoint.TaskSummary {
		if value < 0 {
			return fmt.Errorf("long-run checkpoint task_summary %q must be non-negative", key)
		}
	}
	if err := validateRequiredArtifacts(checkpoint.RequiredArtifactStatus); err != nil {
		return err
	}
	seenChildSessions := map[string]string{}
	if err := validateParentCoordinationIDList("child session", "unresolved_child_sessions", checkpoint.UnresolvedChildSessions, seenChildSessions); err != nil {
		return err
	}
	seenQueueJobs := map[string]string{}
	if err := validateParentCoordinationIDList("queue job", "unresolved_queue_jobs", checkpoint.UnresolvedQueueJobs, seenQueueJobs); err != nil {
		return err
	}
	if checkpoint.BackgroundNotifications < 0 {
		return errors.New("long-run checkpoint background_notifications must be non-negative")
	}
	if checkpoint.SourceEventCount < 0 {
		return errors.New("long-run checkpoint source_event_count must be non-negative")
	}
	if checkpoint.SourceMessageCount < 0 {
		return errors.New("long-run checkpoint source_message_count must be non-negative")
	}
	if strings.TrimSpace(checkpoint.CreatedAt) == "" {
		return errors.New("long-run checkpoint created_at is required")
	}
	if _, err := time.Parse(time.RFC3339Nano, checkpoint.CreatedAt); err != nil {
		return fmt.Errorf("long-run checkpoint created_at must be RFC3339Nano: %w", err)
	}
	if checkpoint.ContractSnapshot != nil {
		if err := validateSessionContract(*checkpoint.ContractSnapshot); err != nil {
			return fmt.Errorf("contract_snapshot: %w", err)
		}
	}
	if checkpoint.GoalSnapshot != nil {
		if err := ValidateGoal(*checkpoint.GoalSnapshot); err != nil {
			return fmt.Errorf("goal_snapshot: %w", err)
		}
	}
	if checkpoint.PlanModeSnapshot != nil {
		if err := ValidatePlanMode(*checkpoint.PlanModeSnapshot); err != nil {
			return fmt.Errorf("plan_mode_snapshot: %w", err)
		}
	}
	if err := validateTodo(checkpoint.TodoSummary); err != nil {
		return fmt.Errorf("todo_summary: %w", err)
	}
	if checkpoint.RecentOwner != nil {
		if checkpoint.RecentOwner.PID < 0 {
			return errors.New("long-run checkpoint recent_owner pid must be non-negative")
		}
		if err := validateProcessOwnerClue(*checkpoint.RecentOwner); err != nil {
			return fmt.Errorf("long-run checkpoint recent_owner: %w", err)
		}
	}
	return nil
}

func validateProcessOwnerClue(owner ProcessOwnerClue) error {
	for _, field := range []struct {
		name  string
		value string
	}{
		{name: "started_at", value: owner.StartedAt},
		{name: "released_at", value: owner.ReleasedAt},
		{name: "last_event_at", value: owner.LastEventAt},
	} {
		if strings.TrimSpace(field.value) == "" {
			continue
		}
		if _, err := time.Parse(time.RFC3339Nano, field.value); err != nil {
			return fmt.Errorf("%s must be RFC3339Nano: %w", field.name, err)
		}
	}
	return nil
}

func mapKeys(values map[string]int) []string {
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	return keys
}

func validateRequiredArtifacts(artifacts []RequiredArtifact) error {
	seen := map[string]struct{}{}
	for i, artifact := range artifacts {
		position := i + 1
		path := strings.TrimSpace(artifact.Path)
		if path == "" {
			return fmt.Errorf("required artifact %d path is required", position)
		}
		if path != artifact.Path {
			return fmt.Errorf("invalid required artifact %d path %q: leading or trailing whitespace is not allowed", position, artifact.Path)
		}
		if !filepath.IsAbs(path) {
			return fmt.Errorf("invalid required artifact %d path %q: absolute path is required", position, artifact.Path)
		}
		cleaned := filepath.Clean(path)
		if cleaned != path {
			return fmt.Errorf("invalid required artifact %d path %q: path must be clean", position, artifact.Path)
		}
		if _, exists := seen[cleaned]; exists {
			return fmt.Errorf("duplicate required artifact path: %s", cleaned)
		}
		seen[cleaned] = struct{}{}
		if strings.TrimSpace(artifact.Baseline.MTime) != "" {
			if _, err := time.Parse(time.RFC3339Nano, artifact.Baseline.MTime); err != nil {
				return fmt.Errorf("required artifact %d baseline.mtime must be RFC3339Nano: %w", position, err)
			}
		}
		if strings.TrimSpace(artifact.Status.UpdatedAt) != "" {
			if _, err := time.Parse(time.RFC3339Nano, artifact.Status.UpdatedAt); err != nil {
				return fmt.Errorf("required artifact %d status.updated_at must be RFC3339Nano: %w", position, err)
			}
		}
	}
	return nil
}

func validateStoreID(kind, id string) error {
	if strings.TrimSpace(id) == "" {
		return fmt.Errorf("%s id is required", kind)
	}
	if strings.TrimSpace(id) != id {
		return fmt.Errorf("invalid %s id %q: leading or trailing whitespace is not allowed", kind, id)
	}
	lower := strings.ToLower(id)
	if id == "." || id == ".." || filepath.IsAbs(id) || strings.ContainsAny(id, `/\`) || strings.Contains(lower, "%2f") || strings.Contains(lower, "%5c") {
		return fmt.Errorf("invalid %s id %q: path separators and traversal are not allowed", kind, id)
	}
	return nil
}

func validateStoreRelativePath(kind, value string) (string, error) {
	if strings.TrimSpace(value) == "" {
		return "", fmt.Errorf("%s path is required", kind)
	}
	if strings.TrimSpace(value) != value {
		return "", fmt.Errorf("invalid %s path %q: leading or trailing whitespace is not allowed", kind, value)
	}
	normalized := strings.ReplaceAll(value, "\\", "/")
	if path.IsAbs(normalized) || filepath.IsAbs(value) {
		return "", fmt.Errorf("invalid %s path %q: absolute paths are not allowed", kind, value)
	}
	for _, part := range strings.Split(normalized, "/") {
		if part == "" || part == "." || part == ".." {
			return "", fmt.Errorf("invalid %s path %q: empty, current, and parent path segments are not allowed", kind, value)
		}
	}
	return filepath.FromSlash(path.Clean(normalized)), nil
}

func mergeSteerRequests(updated, current []SteerRequest) []SteerRequest {
	byID := make(map[string]SteerRequest, len(updated))
	for _, request := range updated {
		byID[request.ID] = request
	}
	seen := make(map[string]struct{}, len(current))
	merged := make([]SteerRequest, 0, len(current)+len(updated))
	for _, request := range current {
		if replacement, ok := byID[request.ID]; ok {
			merged = append(merged, replacement)
		} else {
			merged = append(merged, request)
		}
		seen[request.ID] = struct{}{}
	}
	for _, request := range updated {
		if _, ok := seen[request.ID]; ok {
			continue
		}
		merged = append(merged, request)
	}
	return merged
}

func CountOpenSteerRequests(requests []SteerRequest) int {
	pending := 0
	for _, request := range requests {
		if request.Status == SteerStatusPending || request.Status == SteerStatusDeferred {
			pending++
		}
	}
	return pending
}

func restoreOpenSteerRequests(rollback, current []SteerRequest) []SteerRequest {
	byID := make(map[string]SteerRequest, len(rollback))
	for _, request := range rollback {
		if request.ID == "" {
			continue
		}
		request.Status = normalizeOpenSteerStatus(request.Status)
		byID[request.ID] = request
	}
	seen := make(map[string]struct{}, len(current))
	merged := make([]SteerRequest, 0, len(current)+len(rollback))
	for _, request := range current {
		if replacement, ok := byID[request.ID]; ok {
			if request.Status == SteerStatusAccepted && steerRequestFactsEqual(replacement, request) {
				request.Status = replacement.Status
			}
			merged = append(merged, request)
			seen[request.ID] = struct{}{}
			continue
		}
		merged = append(merged, request)
		if request.ID != "" {
			seen[request.ID] = struct{}{}
		}
	}
	for _, request := range rollback {
		if request.ID == "" {
			continue
		}
		if _, ok := seen[request.ID]; ok {
			continue
		}
		request.Status = normalizeOpenSteerStatus(request.Status)
		merged = append(merged, request)
	}
	return merged
}

func normalizeOpenSteerStatus(status string) string {
	if status == SteerStatusDeferred {
		return SteerStatusDeferred
	}
	return SteerStatusPending
}

func steerRequestFactsEqual(a, b SteerRequest) bool {
	return a.ID == b.ID &&
		a.CreatedAt == b.CreatedAt &&
		a.Source == b.Source &&
		a.Text == b.Text &&
		a.Interrupt == b.Interrupt
}

func mergeBackgroundNotifications(updated, current []BackgroundNotification) []BackgroundNotification {
	byKey := make(map[string]BackgroundNotification, len(updated))
	for _, notification := range updated {
		key := backgroundNotificationMergeKey(notification)
		if key == "" {
			continue
		}
		byKey[key] = notification
	}
	seen := make(map[string]struct{}, len(current))
	merged := make([]BackgroundNotification, 0, len(current)+len(updated))
	for _, notification := range current {
		key := backgroundNotificationMergeKey(notification)
		if replacement, ok := byKey[key]; key != "" && ok {
			merged = append(merged, mergeBackgroundNotificationUpdate(replacement, notification))
			seen[key] = struct{}{}
			continue
		}
		merged = append(merged, notification)
		if key != "" {
			seen[key] = struct{}{}
		}
	}
	for _, notification := range updated {
		key := backgroundNotificationMergeKey(notification)
		if key != "" {
			if _, ok := seen[key]; ok {
				continue
			}
			seen[key] = struct{}{}
		}
		merged = append(merged, notification)
	}
	return merged
}

func restorePendingBackgroundNotifications(rollback, current []BackgroundNotification) []BackgroundNotification {
	byKey := make(map[string]BackgroundNotification, len(rollback))
	for _, notification := range rollback {
		key := backgroundNotificationMergeKey(notification)
		if key == "" {
			continue
		}
		notification.DeliveryStatus = BackgroundNotificationPending
		byKey[key] = notification
	}
	seen := make(map[string]struct{}, len(current))
	merged := make([]BackgroundNotification, 0, len(current)+len(rollback))
	for _, notification := range current {
		key := backgroundNotificationMergeKey(notification)
		if replacement, ok := byKey[key]; key != "" && ok && notification.DeliveryStatus == BackgroundNotificationAccepted {
			if backgroundNotificationFactsEqual(replacement, notification) {
				notification.DeliveryStatus = BackgroundNotificationPending
			}
			merged = append(merged, notification)
			seen[key] = struct{}{}
			continue
		}
		merged = append(merged, notification)
		if key != "" {
			seen[key] = struct{}{}
		}
	}
	for _, notification := range rollback {
		key := backgroundNotificationMergeKey(notification)
		if key != "" {
			if _, ok := seen[key]; ok {
				continue
			}
			seen[key] = struct{}{}
		}
		notification.DeliveryStatus = BackgroundNotificationPending
		merged = append(merged, notification)
	}
	return merged
}

func mergeBackgroundNotificationUpdate(updated, current BackgroundNotification) BackgroundNotification {
	if !backgroundNotificationFactsEqual(updated, current) {
		return current
	}
	merged := current
	if backgroundNotificationDeliveryRank(updated.DeliveryStatus) > backgroundNotificationDeliveryRank(current.DeliveryStatus) {
		merged.DeliveryStatus = updated.DeliveryStatus
	}
	return merged
}

func backgroundNotificationFactsEqual(a, b BackgroundNotification) bool {
	return a.QueueJobID == b.QueueJobID &&
		a.SessionID == b.SessionID &&
		a.AgentName == b.AgentName &&
		a.AgentRole == b.AgentRole &&
		a.ToolProfile == b.ToolProfile &&
		a.Provider == b.Provider &&
		a.Model == b.Model &&
		reflect.DeepEqual(a.ProviderOptions, b.ProviderOptions) &&
		a.IsolationMode == b.IsolationMode &&
		a.Status == b.Status &&
		a.SessionStatus == b.SessionStatus &&
		a.RequestedWorkdir == b.RequestedWorkdir &&
		a.EffectiveWorkdir == b.EffectiveWorkdir &&
		equalStringSlices(a.VisiblePaths, b.VisiblePaths) &&
		a.FinalText == b.FinalText &&
		a.StopReason == b.StopReason &&
		a.LastError == b.LastError &&
		a.ResumeParent == b.ResumeParent &&
		a.StatusCategory == b.StatusCategory &&
		reflect.DeepEqual(a.TaskReport, b.TaskReport) &&
		reflect.DeepEqual(a.EffectiveBudget, b.EffectiveBudget) &&
		equalStringSlices(a.AvailableActions, b.AvailableActions)
}

func backgroundNotificationDeliveryRank(status string) int {
	switch status {
	case BackgroundNotificationAccepted:
		return 2
	case BackgroundNotificationPending:
		return 1
	default:
		return 0
	}
}

func mergeBackgroundNotification(existing, next BackgroundNotification) BackgroundNotification {
	factsChanged := backgroundNotificationFactsChanged(existing, next)
	if !factsChanged {
		return existing
	}
	merged := existing
	if strings.TrimSpace(next.ID) != "" {
		merged.ID = next.ID
	}
	if strings.TrimSpace(next.CreatedAt) != "" {
		merged.CreatedAt = next.CreatedAt
	}
	if strings.TrimSpace(next.Source) != "" {
		merged.Source = next.Source
	}
	if strings.TrimSpace(next.QueueJobID) != "" {
		merged.QueueJobID = next.QueueJobID
	}
	if strings.TrimSpace(next.SessionID) != "" {
		merged.SessionID = next.SessionID
	}
	if strings.TrimSpace(next.AgentName) != "" {
		merged.AgentName = next.AgentName
	}
	if strings.TrimSpace(next.AgentRole) != "" {
		merged.AgentRole = next.AgentRole
	}
	if strings.TrimSpace(next.ToolProfile) != "" {
		merged.ToolProfile = next.ToolProfile
	}
	if strings.TrimSpace(next.Provider) != "" {
		merged.Provider = next.Provider
	}
	if strings.TrimSpace(next.Model) != "" {
		merged.Model = next.Model
	}
	merged.ProviderOptions = next.ProviderOptions
	if strings.TrimSpace(next.IsolationMode) != "" {
		merged.IsolationMode = next.IsolationMode
	}
	if strings.TrimSpace(next.Status) != "" {
		merged.Status = next.Status
	}
	if strings.TrimSpace(next.SessionStatus) != "" {
		merged.SessionStatus = next.SessionStatus
	}
	if strings.TrimSpace(next.RequestedWorkdir) != "" {
		merged.RequestedWorkdir = next.RequestedWorkdir
	}
	if strings.TrimSpace(next.EffectiveWorkdir) != "" {
		merged.EffectiveWorkdir = next.EffectiveWorkdir
	}
	if next.VisiblePaths != nil {
		merged.VisiblePaths = append([]string(nil), next.VisiblePaths...)
	}
	if strings.TrimSpace(next.FinalText) != "" {
		merged.FinalText = next.FinalText
	}
	if strings.TrimSpace(next.StopReason) != "" {
		merged.StopReason = next.StopReason
	}
	if strings.TrimSpace(next.LastError) != "" {
		merged.LastError = next.LastError
	} else if shouldClearBackgroundNotificationError(existing, next) {
		merged.LastError = ""
	}
	merged.ResumeParent = next.ResumeParent
	if next.ReportSeq > 0 {
		merged.ReportSeq = next.ReportSeq
	}
	if strings.TrimSpace(next.WatermarkKey) != "" {
		merged.WatermarkKey = next.WatermarkKey
	}
	if strings.TrimSpace(next.StatusCategory) != "" {
		merged.StatusCategory = next.StatusCategory
	}
	if next.TaskReport != nil {
		merged.TaskReport = CloneTaskReport(next.TaskReport)
	}
	merged.EffectiveBudget = CloneEffectiveBudget(next.EffectiveBudget)
	merged.AvailableActions = append([]string(nil), next.AvailableActions...)
	if strings.TrimSpace(next.DeliveryStatus) != "" {
		merged.DeliveryStatus = next.DeliveryStatus
	}
	return merged
}

func shouldClearBackgroundNotificationError(existing, next BackgroundNotification) bool {
	if strings.TrimSpace(existing.LastError) == "" {
		return false
	}
	if strings.TrimSpace(next.Status) == QueueStatusCompleted {
		return true
	}
	return false
}

func backgroundNotificationFactsChanged(existing, next BackgroundNotification) bool {
	if strings.TrimSpace(next.QueueJobID) != "" && existing.QueueJobID != next.QueueJobID {
		return true
	}
	if strings.TrimSpace(next.SessionID) != "" && existing.SessionID != next.SessionID {
		return true
	}
	if strings.TrimSpace(next.AgentName) != "" && existing.AgentName != next.AgentName {
		return true
	}
	if strings.TrimSpace(next.AgentRole) != "" && existing.AgentRole != next.AgentRole {
		return true
	}
	if strings.TrimSpace(next.ToolProfile) != "" && existing.ToolProfile != next.ToolProfile {
		return true
	}
	if strings.TrimSpace(next.Provider) != "" && existing.Provider != next.Provider {
		return true
	}
	if strings.TrimSpace(next.Model) != "" && existing.Model != next.Model {
		return true
	}
	if !reflect.DeepEqual(existing.ProviderOptions, next.ProviderOptions) {
		return true
	}
	if strings.TrimSpace(next.IsolationMode) != "" && existing.IsolationMode != next.IsolationMode {
		return true
	}
	if strings.TrimSpace(next.Status) != "" && existing.Status != next.Status {
		return true
	}
	if strings.TrimSpace(next.SessionStatus) != "" && existing.SessionStatus != next.SessionStatus {
		return true
	}
	if strings.TrimSpace(next.RequestedWorkdir) != "" && existing.RequestedWorkdir != next.RequestedWorkdir {
		return true
	}
	if strings.TrimSpace(next.EffectiveWorkdir) != "" && existing.EffectiveWorkdir != next.EffectiveWorkdir {
		return true
	}
	if next.VisiblePaths != nil && !equalStringSlices(existing.VisiblePaths, next.VisiblePaths) {
		return true
	}
	if strings.TrimSpace(next.FinalText) != "" && existing.FinalText != next.FinalText {
		return true
	}
	if strings.TrimSpace(next.StopReason) != "" && existing.StopReason != next.StopReason {
		return true
	}
	if strings.TrimSpace(next.LastError) != "" && existing.LastError != next.LastError {
		return true
	}
	if shouldClearBackgroundNotificationError(existing, next) {
		return true
	}
	if existing.ResumeParent != next.ResumeParent {
		return true
	}
	if strings.TrimSpace(next.StatusCategory) != "" && existing.StatusCategory != next.StatusCategory {
		return true
	}
	if next.TaskReport != nil && !reflect.DeepEqual(existing.TaskReport, next.TaskReport) {
		return true
	}
	if !reflect.DeepEqual(existing.EffectiveBudget, next.EffectiveBudget) {
		return true
	}
	if !equalStringSlices(existing.AvailableActions, next.AvailableActions) {
		return true
	}
	return false
}

func backgroundNotificationMergeKey(notification BackgroundNotification) string {
	if strings.TrimSpace(notification.QueueJobID) != "" {
		return "queue:" + notification.QueueJobID
	}
	if notification.Source == BackgroundSourceChildSession && strings.TrimSpace(notification.SessionID) != "" {
		return "child:" + notification.SessionID
	}
	if strings.TrimSpace(notification.ID) != "" {
		return "id:" + notification.ID
	}
	return ""
}

func newRecordID(prefix string) string {
	buf := make([]byte, 16)
	if _, err := rand.Read(buf); err != nil {
		return prefix + "-fallback"
	}
	return prefix + "_" + hex.EncodeToString(buf)
}

func (s *Store) queueRoot() string {
	return filepath.Join(s.root, "_queue")
}

func (s *Store) queueStatusDir(status string) string {
	return filepath.Join(s.queueRoot(), status)
}

func (s *Store) queueJobPath(status, jobID string) string {
	return filepath.Join(s.queueStatusDir(status), jobID+".json")
}

func (s *Store) ensureQueueDirs() error {
	if err := s.EnsureRoot(); err != nil {
		return err
	}
	for _, status := range queueStatuses() {
		if err := s.ensureDir(s.queueStatusDir(status)); err != nil {
			return err
		}
	}
	if err := s.ensureDir(s.directChildReservationDir()); err != nil {
		return err
	}
	return nil
}

func queueStatuses() []string {
	return []string{
		QueueStatusQueued,
		QueueStatusRunning,
		QueueStatusBlocked,
		QueueStatusCompleted,
		QueueStatusCancelled,
		QueueStatusFailed,
	}
}

func isQueueStatus(status string) bool {
	for _, allowed := range queueStatuses() {
		if status == allowed {
			return true
		}
	}
	return false
}

func isBackgroundResultQueueStatus(status string) bool {
	switch status {
	case QueueStatusBlocked, QueueStatusCompleted, QueueStatusCancelled, QueueStatusFailed:
		return true
	default:
		return false
	}
}

func normalizeDirMode(mode fs.FileMode) fs.FileMode {
	mode &= 0o777
	if mode == 0 {
		return 0o700
	}
	return mode
}

func deriveFileMode(dirMode fs.FileMode) fs.FileMode {
	mode := dirMode & 0o666
	if mode == 0 {
		return 0o600
	}
	return mode
}

// ensureDir creates path and every store level above it with the store's
// directory mode, refusing symlinked components. Every component of path is
// lstat-checked first; each target prefix of path is therefore covered. A
// level that lstat already shows as a real directory whose mode bits equal
// s.dirMode is left alone: MkdirAllNoSymlink would be a no-op and chmod would
// rewrite identical bits, while on hosts with an Endpoint Security client each
// skipped no-symlink open and fchmod is a millisecond-scale authorization
// round trip on every store operation. Nothing is created or re-moded through
// a skipped level, and the file operation that follows ensureDir opens its
// target no-symlink itself. Missing or drifted levels (wrong mode, setuid,
// setgid or sticky bits) get the full create, re-check and chmod as before.
func (s *Store) ensureDir(path string) error {
	path = filepath.Clean(path)
	if err := rejectSymlinkPathAncestors(path); err != nil {
		return err
	}
	for _, target := range modeTargets(s.root, path) {
		if s.dirPrepared(target) {
			continue
		}
		if err := rejectSymlinkPathAncestors(target); err != nil {
			return err
		}
		if err := fileutil.MkdirAllNoSymlink(target, os.FileMode(s.dirMode)); err != nil {
			return err
		}
		if err := rejectSymlinkPathAncestors(target); err != nil {
			return err
		}
		chmodBestEffort(target, s.dirMode)
	}
	return nil
}

// dirPrepared reports whether path is already a real directory (not a
// symlink) whose permission and special mode bits are exactly s.dirMode.
func (s *Store) dirPrepared(path string) bool {
	info, err := os.Lstat(path)
	return err == nil && info.Mode().Type() == fs.ModeDir && modeBitsEqual(info.Mode(), s.dirMode)
}

func modeBitsEqual(mode, want fs.FileMode) bool {
	const bits = fs.ModePerm | fs.ModeSetuid | fs.ModeSetgid | fs.ModeSticky
	return mode&bits == want&bits
}

// chmodOpenFileBestEffort is chmodBestEffort for a file this store just
// opened no-symlink: when the open descriptor already carries exactly mode,
// the path-based chmod (another no-symlink open plus fchmod) is skipped.
func chmodOpenFileBestEffort(file *os.File, path string, mode fs.FileMode) {
	if info, err := file.Stat(); err == nil && modeBitsEqual(info.Mode(), mode) {
		return
	}
	chmodBestEffort(path, mode)
}

func rejectSymlinkPathAncestors(path string) error {
	abs, err := procutil.Abs(filepath.Clean(path))
	if err != nil {
		return err
	}
	volume := filepath.VolumeName(abs)
	rest := strings.TrimPrefix(abs, volume)
	separator := string(os.PathSeparator)
	current := volume
	if strings.HasPrefix(rest, separator) {
		current += separator
		rest = strings.TrimPrefix(rest, separator)
	}
	if current == "" {
		current = "."
	}
	for _, part := range strings.Split(rest, separator) {
		if part == "" {
			continue
		}
		if current == separator || strings.HasSuffix(current, separator) {
			current += part
		} else {
			current = filepath.Join(current, part)
		}
		info, err := os.Lstat(current)
		if err != nil {
			if os.IsNotExist(err) {
				return nil
			}
			return err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("refusing to use symlinked session path: %s", current)
		}
	}
	return nil
}

func modeTargets(root, path string) []string {
	root = filepath.Clean(root)
	path = filepath.Clean(path)
	if rel, err := filepath.Rel(root, path); err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(os.PathSeparator)) {
		targets := []string{root}
		if rel == "." {
			return targets
		}
		current := root
		for _, part := range strings.Split(rel, string(os.PathSeparator)) {
			if part == "" || part == "." {
				continue
			}
			current = filepath.Join(current, part)
			targets = append(targets, current)
		}
		return targets
	}
	return []string{path}
}

func chmodBestEffort(path string, mode fs.FileMode) {
	if beforeChmodBestEffort != nil {
		if err := beforeChmodBestEffort(path, os.FileMode(mode)); err != nil {
			return
		}
	}
	_ = fileutil.ChmodPathNoSymlink(path, os.FileMode(mode))
}
