package webconsole

import (
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"mime"
	"net"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"aegis-agent/internal/config"
	"aegis-agent/internal/events"
	"aegis-agent/internal/extensions"
	"aegis-agent/internal/filechanges"
	"aegis-agent/internal/fileutil"
	"aegis-agent/internal/procutil"
	"aegis-agent/internal/provider"
	"aegis-agent/internal/runtime"
	"aegis-agent/internal/session"
	"aegis-agent/internal/skills"
	"aegis-agent/internal/tools"

	"github.com/gorilla/websocket"
	"golang.org/x/crypto/bcrypt"
)

var (
	webconsoleProcessOwner = newProcessOwner()
	webconsoleProcessAlive = hostProcessAlive
	// uiContentTypes pins MIME types for the shipped frontend so module
	// scripts never depend on host mime.types tables (browsers refuse ES
	// modules that are not served with a JavaScript MIME type).
	uiContentTypes = map[string]string{
		".css":  "text/css; charset=utf-8",
		".html": "text/html; charset=utf-8",
		".js":   "text/javascript; charset=utf-8",
		".json": "application/json",
		".md":   "text/markdown; charset=utf-8",
		".mjs":  "text/javascript; charset=utf-8",
		".svg":  "image/svg+xml",
	}
)

const (
	maskedAPIKey                    = "••••••••••••••••"
	settingsThinkingStandardBudget  = 1024
	settingsThinkingMaxBudget       = 32000
	settingsThinkingMaxOutputTokens = 32768
	settingsProbeTimeout            = 90 * time.Second
	maxWorkerCount                  = 8
	webMutationHeader               = "X-Aegis-Agent-Web"
	maxSkillUploadBytes             = 50 << 20
	maxSkillZipFiles                = 2048
	maxSkillZipEntryBytes           = 10 << 20
	maxSkillZipTotalBytes           = 100 << 20
	skillZipDirectoryMode           = 0o700
	maxWebJSONBodyBytes             = 4 << 20
	maxWebSocketMessageBytes        = 64 << 10
	maxWorkspaceUploadBytes         = 50 << 20
	maxWorkspaceUploadRequestBytes  = maxWorkspaceUploadBytes + (1 << 20)
	workspaceFilePreviewDefaultSize = 256 << 10
	continueHandleSettleWait        = 2 * time.Second
	continueHandleSettlePoll        = 10 * time.Millisecond
	workspaceFilePreviewMaxSize     = 1 << 20
	sessionStartObservationTimeout  = 15 * time.Second
	stopFallbackSteerMessage        = runtime.StopWithoutFinishSteerMessage
)

var (
	errWebServiceClosing       = errors.New("web service is closing")
	errSessionAlreadyActive    = errors.New("session is already active in this web console")
	errHistoryMutation         = errors.New("session history is being deleted or cleared; retry when that finishes")
	errActiveSessionTree       = errors.New("cannot delete an active session tree")
	errActiveHistory           = errors.New("cannot clear history while sessions are active in this web console")
	errJSONMutationContentType = errors.New("JSON API mutation requires Content-Type: application/json")
	errWorkspaceDeleteDenied   = errors.New("workspace directory contains restricted paths")

	// beforeReserveSkillBackupCleanup is set only by package tests to force a
	// deterministic filesystem replacement between reservation and cleanup.
	beforeReserveSkillBackupCleanup func(backupPath string) error
	// beforeSkillUploadStagingRootCreate is set only by package tests to force
	// a deterministic filesystem replacement before upload staging begins.
	beforeSkillUploadStagingRootCreate func(globalDest string) error
	// beforeSkillUploadTempProcess is set only by package tests to force a
	// deterministic filesystem replacement before the uploaded temp file is processed.
	beforeSkillUploadTempProcess func(tmpPath string) error
	// beforeWebHistoryBackupRootCreate is set only by package tests to force a
	// deterministic filesystem replacement before history backup creation.
	beforeWebHistoryBackupRootCreate func(parent string) error
	// afterWebHistoryPrepareMoveFailure is set only by package tests to
	// simulate a concurrent process reoccupying an original history path
	// between a prepare-phase move failure and the deferred rollback.
	afterWebHistoryPrepareMoveFailure func()
)

type processOwner struct {
	pid            int
	processStartID string
	startedAt      string
}

// newProcessOwner reuses the runtime process identity so Web console handle
// events and runtime run-owner events describe this process with one
// process_start_id.
func newProcessOwner() processOwner {
	owner := runtime.CurrentProcessOwner()
	return processOwner{
		pid:            owner.PID,
		processStartID: owner.ProcessStartID,
		startedAt:      owner.StartedAt,
	}
}

type Options struct {
	WorkerCount int
	ConfigPath  string
}

type Service struct {
	cfg           *config.Config
	configPath    string
	store         *session.Store
	uiFS          fs.FS
	workers       *workerPool
	basicAuth     *basicAuthenticator
	hostAllowlist webHostAllowlist
	publicOrigins webPublicOrigins
	wsUpgrader    websocket.Upgrader

	// beforeAppendAuditEvent is set only by package tests to force deterministic
	// audit persistence failures between preflight and append.
	beforeAppendAuditEvent func(eventType string, data map[string]any) error
	// setProcessEnv/unsetProcessEnv are set only by package tests to force
	// deterministic process environment persistence failures.
	setProcessEnv   func(string, string) error
	unsetProcessEnv func(string) error

	// beforeAppendGoalMutation is set only by package tests to force deterministic
	// goal mutation persistence failures after earlier side facts have been recorded.
	beforeAppendGoalMutation func(sessionID string, goal session.SessionGoal, eventType string) error
	// Set only by tests to interleave a semantic update before authoritative admission.
	beforeApprovalPrepare   func(sessionID string)
	beforeApprovalPreflight func(sessionID string)
	// beforeQueueReaperPass is set only by package tests after historyMu is held,
	// allowing clear-history/reaper ordering to be exercised deterministically.
	beforeQueueReaperPass func()

	auditMu sync.Mutex
	// historyMu serializes destructive history mutation with local queue
	// submission and the startup/periodic reaper. Queue state may move between
	// running, queued, and blocked during reconciliation; all are unsettled and
	// must remain visible to the clear-history preflight.
	historyMu sync.Mutex

	mu      sync.RWMutex
	handles map[string]*launchHandle
	closed  bool

	// titles caches derived session titles (first user prompt) by session id.
	titles *sessionTitleCache

	pendingStartSeq int
	pendingStarts   map[int]context.CancelFunc

	// Guarded by mu. launching counts, per session, launches between their
	// first check and their handle; historyDeleting and historyClearing mark
	// what a delete or clear is removing. Each side refuses the other with 409
	// instead of waiting, so a launch never queues behind a slow delete.
	launching       map[string]int
	historyDeleting map[string]struct{}
	historyClearing bool

	launchWG sync.WaitGroup

	reaperCancel context.CancelFunc
	reaperDone   chan struct{}
}

// basicAuthenticator is deliberately an HTTP-adapter concern. It gates the
// complete WebConsole surface, including static assets, REST endpoints, and
// WebSocket upgrades, without becoming a second source of runtime state.
type basicAuthenticator struct {
	usernameDigest [sha256.Size]byte
	passwordHash   []byte
}

type launchHandle struct {
	sessionID      string
	runner         *runtime.Runner
	cancel         context.CancelFunc
	startedAt      string
	processStartID string
	pid            int
	lifecycleOwned bool
}

type workerPool struct {
	cfg            *config.Config
	lifecycleHooks runtime.RunLifecycleHooks

	mu      sync.RWMutex
	nextID  int
	desired int
	workers map[int]*workerHandle
}

type workerHandle struct {
	id     int
	runner *runtime.Runner
	cancel context.CancelFunc
	done   chan struct{}

	mu     sync.RWMutex
	status WorkerStatus
}

type ProviderMeta struct {
	Name    string `json:"name"`
	Model   string `json:"model"`
	BaseURL string `json:"base_url"`
	Source  string `json:"source,omitempty"`
}

type MetaResponse struct {
	SessionRoot              string         `json:"session_root"`
	WorkspaceRoot            string         `json:"workspace_root"`
	WorkspaceSwitchSupported bool           `json:"workspace_switch_supported"`
	DefaultMode              string         `json:"default_mode"`
	QueuePollMS              int            `json:"queue_poll_ms"`
	WorkerCount              int            `json:"worker_count"`
	Capabilities             []string       `json:"capabilities"`
	DefaultVendor            string         `json:"default_provider"`
	Providers                []ProviderMeta `json:"providers"`
}

type OverviewResponse struct {
	SessionCounters map[string]int           `json:"session_counters"`
	QueueCounters   map[string]int           `json:"queue_counters"`
	RecentSessions  []session.SessionSummary `json:"recent_sessions"`
	RecentJobs      []session.QueueJob       `json:"recent_jobs"`
	Workers         WorkerPoolSnapshot       `json:"workers"`
	RecentFailures  []FailureSummary         `json:"recent_failures"`
	Feed            []TimelineEntry          `json:"feed"`
}

type HistoryResponse struct {
	Items      []session.SessionSummary `json:"items"`
	Total      int                      `json:"total"`
	Page       int                      `json:"page"`
	PageSize   int                      `json:"page_size"`
	TotalPages int                      `json:"total_pages"`
}

type FailureSummary struct {
	Kind      string `json:"kind"`
	ID        string `json:"id"`
	Status    string `json:"status"`
	Message   string `json:"message"`
	UpdatedAt string `json:"updated_at"`
}

type SessionDetailResponse struct {
	Metadata                session.SessionMetadata          `json:"metadata"`
	State                   session.State                    `json:"state"`
	Goal                    *session.SessionGoal             `json:"goal,omitempty"`
	GoalFacts               *GoalFactsResponse               `json:"goal_facts,omitempty"`
	PlanMode                *session.PlanModeState           `json:"plan_mode,omitempty"`
	Contract                *session.SessionContract         `json:"contract,omitempty"`
	RequiredArtifacts       []session.RequiredArtifact       `json:"required_artifacts,omitempty"`
	ProviderAttempts        []session.ProviderAttempt        `json:"provider_attempts,omitempty"`
	LongRunCheckpoint       *session.LongRunCheckpoint       `json:"longrun_checkpoint,omitempty"`
	ParentCoordination      *session.ParentCoordination      `json:"parent_coordination,omitempty"`
	TaskReport              *session.TaskReport              `json:"task_report,omitempty"`
	TaskBoard               session.TaskBoard                `json:"task_board"`
	Children                ChildrenResponse                 `json:"children"`
	BackgroundNotifications []session.BackgroundNotification `json:"background_notifications"`
	SteerRequests           []session.SteerRequest           `json:"steer_requests"`
	FileChanges             []FileChangeSummary              `json:"file_changes,omitempty"`
	Messages                []session.Message                `json:"messages"`
	HasMoreMessages         bool                             `json:"has_more_messages"`
	Events                  []events.Event                   `json:"events"`
	Timeline                []TimelineEntry                  `json:"timeline"`
	ActiveHandle            bool                             `json:"active_handle"`
	ActiveHandleOwner       ActiveHandleOwner                `json:"active_handle_owner"`
}

// FileChangeSummary aliases the durable session file-change record so the Web
// API serves exactly what the runtime persisted.
type FileChangeSummary = session.FileChange

type FileChangesResponse struct {
	FileChanges []FileChangeSummary `json:"file_changes"`
}

type GoalFactsResponse struct {
	Coverage                  session.MissionPlanCoverage  `json:"coverage"`
	LatestHistory             *session.GoalHistoryEntry    `json:"latest_history,omitempty"`
	History                   []session.GoalHistoryEntry   `json:"history,omitempty"`
	Progress                  []session.GoalProgressRecord `json:"progress,omitempty"`
	LinkedChildSessionIDs     []string                     `json:"linked_child_session_ids,omitempty"`
	LinkedQueueJobIDs         []string                     `json:"linked_queue_job_ids,omitempty"`
	UnresolvedChildSessionIDs []string                     `json:"unresolved_child_session_ids,omitempty"`
	UnresolvedQueueJobIDs     []string                     `json:"unresolved_queue_job_ids,omitempty"`
	EvaluatorEvidenceCount    int                          `json:"evaluator_evidence_count"`
	LatestBlocker             string                       `json:"latest_blocker,omitempty"`
}

type ActiveHandleOwner struct {
	State                 string `json:"state"`
	OwnedByCurrentProcess bool   `json:"owned_by_current_process"`
	EventType             string `json:"-"`
	ProcessStartID        string `json:"process_start_id,omitempty"`
	PID                   int    `json:"pid,omitempty"`
	StartedAt             string `json:"started_at,omitempty"`
	ReleasedAt            string `json:"released_at,omitempty"`
	LastEventAt           string `json:"last_event_at,omitempty"`
	Action                string `json:"action,omitempty"`
}

type ChildrenResponse struct {
	Sessions []session.SessionSummary `json:"sessions"`
	Jobs     []session.QueueJob       `json:"jobs"`
}

type TimelineEntry struct {
	Time      string         `json:"time"`
	Kind      string         `json:"kind"`
	MessageID string         `json:"message_id,omitempty"`
	EventID   string         `json:"event_id,omitempty"`
	Role      string         `json:"role,omitempty"`
	Text      string         `json:"text,omitempty"`
	EventType string         `json:"event_type,omitempty"`
	Phase     string         `json:"phase,omitempty"`
	Data      map[string]any `json:"data,omitempty"`
}

type LaunchResponse struct {
	SessionID string `json:"session_id"`
	Status    string `json:"status"`
}

type WorkerPoolSnapshot struct {
	DesiredCount int            `json:"desired_count"`
	ActiveCount  int            `json:"active_count"`
	MaxCount     int            `json:"max_count"`
	PollInterval int            `json:"poll_interval_ms"`
	Workers      []WorkerStatus `json:"workers"`
}

type WorkerStatus struct {
	ID            int    `json:"id"`
	State         string `json:"state"`
	LastJobID     string `json:"last_job_id,omitempty"`
	LastJobStatus string `json:"last_job_status,omitempty"`
	LastError     string `json:"last_error,omitempty"`
	UpdatedAt     string `json:"updated_at"`
}

func New(cfg *config.Config, opts Options) (*Service, error) {
	uiFS, err := uiAssetFS()
	if err != nil {
		return nil, err
	}
	serviceCfg, err := config.Clone(cfg)
	if err != nil {
		return nil, err
	}
	basicAuth, err := newBasicAuthenticator(serviceCfg.Web.BasicAuth)
	if err != nil {
		return nil, err
	}
	hostAllowlist, err := parseWebHostAllowlist(serviceCfg.Web.AllowedHosts)
	if err != nil {
		return nil, newWebSettingsValidationError("%s", err)
	}
	publicOrigins, err := parseWebPublicOrigins(serviceCfg.Web.PublicOrigins)
	if err != nil {
		return nil, newWebSettingsValidationError("%s", err)
	}
	store := runtime.NewStoreView(serviceCfg).Store()
	svc := &Service{
		cfg:             serviceCfg,
		configPath:      opts.ConfigPath,
		store:           store,
		uiFS:            uiFS,
		basicAuth:       basicAuth,
		hostAllowlist:   hostAllowlist,
		publicOrigins:   publicOrigins,
		handles:         map[string]*launchHandle{},
		pendingStarts:   map[int]context.CancelFunc{},
		launching:       map[string]int{},
		historyDeleting: map[string]struct{}{},
		setProcessEnv:   os.Setenv,
		unsetProcessEnv: os.Unsetenv,
		titles:          newSessionTitleCache(sessionTitleCacheMaxEntries),
	}
	svc.wsUpgrader = websocket.Upgrader{CheckOrigin: svc.websocketOriginAllowed}
	svc.workers = newWorkerPool(serviceCfg, opts.WorkerCount, svc.runLifecycleHooks())
	svc.startQueueReaper()
	return svc, nil
}

// websocketOriginAllowed applies the same same-origin policy as unsafe REST
// mutations to the WebSocket handshake. The Host header itself was already
// validated before ServeHTTP routed the request here.
func (s *Service) websocketOriginAllowed(r *http.Request) bool {
	origin := strings.TrimSpace(r.Header.Get("Origin"))
	if origin == "" {
		return true
	}
	originURL, err := url.Parse(origin)
	return err == nil && s.sameOriginRequest(originURL, r)
}

// requestHostAllowed is the DNS-rebinding boundary for every entry point of
// the console (static UI, REST API and WebSocket handshakes, all methods).
// Loopback-style Hosts (localhost, *.localhost, IPv4/IPv6 literals) are
// trusted because a browser cannot be made to send them for an attacker
// origin; anything else must be explicitly configured in web.allowed_hosts.
// A request's own Host value never extends this set.
func (s *Service) requestHostAllowed(r *http.Request) bool {
	if r == nil {
		return false
	}
	return webConsoleHostAllowed(r.Host) || s.hostAllowlist.matches(r.Host)
}

func newBasicAuthenticator(cfg config.WebBasicAuthConfig) (*basicAuthenticator, error) {
	username := strings.TrimSpace(cfg.Username)
	passwordHash := strings.TrimSpace(cfg.PasswordHash)
	if username == "" && passwordHash == "" {
		return nil, nil
	}
	if username == "" || passwordHash == "" {
		return nil, errors.New("web.basic_auth requires both username and password_hash")
	}
	if _, err := bcrypt.Cost([]byte(passwordHash)); err != nil {
		return nil, fmt.Errorf("web.basic_auth.password_hash must be a valid bcrypt hash: %w", err)
	}
	return &basicAuthenticator{
		usernameDigest: sha256.Sum256([]byte(username)),
		passwordHash:   []byte(passwordHash),
	}, nil
}

func (a *basicAuthenticator) authorizes(r *http.Request) bool {
	username, password, provided := r.BasicAuth()
	providedDigest := sha256.Sum256([]byte(username))
	usernameMatches := subtle.ConstantTimeCompare(providedDigest[:], a.usernameDigest[:])
	passwordMatches := bcrypt.CompareHashAndPassword(a.passwordHash, []byte(password)) == nil
	return provided && usernameMatches == 1 && passwordMatches
}

func (s *Service) requireBasicAuth(w http.ResponseWriter, r *http.Request) bool {
	if s.basicAuth == nil || s.basicAuth.authorizes(r) {
		return true
	}
	w.Header().Set("WWW-Authenticate", `Basic realm="aegis-agent", charset="UTF-8"`)
	w.Header().Set("Cache-Control", "no-store")
	http.Error(w, "authentication required", http.StatusUnauthorized)
	return false
}

func (s *Service) Close() {
	s.stopQueueReaper()
	s.workers.Close()
	s.mu.Lock()
	handles := make([]*launchHandle, 0, len(s.handles))
	for _, handle := range s.handles {
		handles = append(handles, handle)
	}
	pendingCancels := make([]context.CancelFunc, 0, len(s.pendingStarts))
	for _, cancel := range s.pendingStarts {
		pendingCancels = append(pendingCancels, cancel)
	}
	s.closed = true
	s.handles = map[string]*launchHandle{}
	s.pendingStarts = map[int]context.CancelFunc{}
	s.mu.Unlock()
	for _, cancel := range pendingCancels {
		cancel()
	}
	for _, handle := range handles {
		handle.cancel()
		_ = s.recordLaunchHandleEvent(handle, "webconsole.handle.released", map[string]any{"reason": "service_close"})
	}
	s.launchWG.Wait()
}

func (s *Service) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	// Host validation precedes authentication and routing so no data, static
	// asset, API payload or WebSocket upgrade is reachable with an untrusted
	// Host, including read-only methods.
	if !s.requestHostAllowed(r) {
		writeError(w, http.StatusForbidden, errors.New("untrusted Host header rejected; allowed Hosts are localhost, IP literals, and web.allowed_hosts entries"))
		return
	}
	if !s.requireBasicAuth(w, r) {
		return
	}
	if strings.HasPrefix(r.URL.Path, "/api/") || r.URL.Path == "/ws" || r.URL.Path == "/api/ws" {
		s.serveAPI(w, r)
		return
	}
	s.serveUI(w, r)
}

func (s *Service) serveAPI(w http.ResponseWriter, r *http.Request) {
	if err := s.guardUnsafeAPIRequest(r); err != nil {
		writeError(w, http.StatusForbidden, err)
		return
	}
	if isUnsafeMethod(r.Method) && jsonBodyPolicyForRequest(r.Method, r.URL.Path) != webJSONBodyNone && r.Body != nil && r.Body != http.NoBody {
		r.Body = http.MaxBytesReader(w, r.Body, maxWebJSONBodyBytes)
	}
	switch {
	case r.Method == http.MethodGet && r.URL.Path == "/api/meta":
		meta, err := s.meta()
		if err != nil {
			writeError(w, http.StatusInternalServerError, err)
			return
		}
		writeJSON(w, http.StatusOK, meta)
	case r.Method == http.MethodGet && r.URL.Path == "/api/overview":
		resp, err := s.overview()
		if err != nil {
			writeError(w, http.StatusInternalServerError, err)
			return
		}
		writeJSON(w, http.StatusOK, overviewResponseView{
			OverviewResponse: resp,
			RecentSessions:   s.sessionSummaryViews(resp.RecentSessions),
		})
	case r.Method == http.MethodGet && r.URL.Path == "/api/history":
		s.handleHistory(w, r)
	case r.Method == http.MethodGet && r.URL.Path == "/api/sessions":
		s.handleListSessions(w, r)
	case r.Method == http.MethodPost && r.URL.Path == "/api/sessions/clear":
		s.handleClearSessions(w, r)
	case r.Method == http.MethodPost && r.URL.Path == "/api/sessions/start":
		s.handleStartSession(w, r)
	case strings.HasPrefix(r.URL.Path, "/api/sessions/"):
		s.handleSessionRoute(w, r)
	case r.Method == http.MethodGet && r.URL.Path == "/api/queue/jobs":
		s.handleListJobs(w, r)
	case strings.HasPrefix(r.URL.Path, "/api/queue/jobs/"):
		s.handleShowJob(w, r)
	case r.Method == http.MethodPost && r.URL.Path == "/api/queue/jobs":
		s.handleCreateJob(w, r)
	case r.Method == http.MethodGet && r.URL.Path == "/api/workers":
		writeJSON(w, http.StatusOK, s.workers.Snapshot())
	case r.Method == http.MethodPost && r.URL.Path == "/api/workers":
		s.handleScaleWorkers(w, r)
	case r.URL.Path == "/api/ws" || r.URL.Path == "/ws":
		s.handleWebSocket(w, r)
	case r.Method == http.MethodGet && r.URL.Path == "/api/config":
		s.handleGetConfig(w, r)
	case r.Method == http.MethodPost && r.URL.Path == "/api/config":
		s.handleUpdateConfig(w, r)
	case r.Method == http.MethodPost && r.URL.Path == "/api/config/test":
		s.handleTestConfig(w, r)
	case r.Method == http.MethodGet && r.URL.Path == "/api/files":
		s.handleListFiles(w, r)
	case r.Method == http.MethodPost && r.URL.Path == "/api/files/mkdir":
		s.handleCreateWorkspaceDirectory(w, r)
	case r.Method == http.MethodPost && r.URL.Path == "/api/files/upload":
		s.handleUploadWorkspaceFile(w, r)
	case r.Method == http.MethodPatch && r.URL.Path == "/api/files/rename":
		s.handleRenameWorkspaceFile(w, r)
	case r.Method == http.MethodPost && r.URL.Path == "/api/files/delete":
		s.handleDeleteWorkspacePaths(w, r)
	case r.Method == http.MethodDelete && r.URL.Path == "/api/files":
		s.handleDeleteWorkspacePath(w, r)
	case r.Method == http.MethodGet && r.URL.Path == "/api/file/read":
		s.handleReadFile(w, r)
	case r.Method == http.MethodGet && r.URL.Path == "/api/file/download":
		s.handleDownloadWorkspaceFile(w, r)
	case r.Method == http.MethodGet && r.URL.Path == "/api/skills":
		s.handleListSkills(w, r)
	case r.Method == http.MethodPost && r.URL.Path == "/api/skills/upload":
		s.handleUploadSkill(w, r)
	case strings.HasPrefix(r.URL.Path, "/api/skills/") && strings.HasSuffix(r.URL.Path, "/install"):
		if rejectEncodedPathSegmentSeparator(w, r, "/api/skills/", "skill") {
			return
		}
		s.handleInstallSkill(w, r)
	case strings.HasPrefix(r.URL.Path, "/api/skills/") && strings.HasSuffix(r.URL.Path, "/uninstall"):
		if rejectEncodedPathSegmentSeparator(w, r, "/api/skills/", "skill") {
			return
		}
		s.handleUninstallSkill(w, r)
	default:
		writeError(w, http.StatusNotFound, errors.New("route not found"))
	}
}

const uiAssetPrefix = "/ui/"

// retiredUIPrefixes are routes of removed frontends. They answer 404 instead
// of the SPA shell so stale bookmarks and cached pages fail visibly.
var retiredUIPrefixes = []string{"/legacy", "/v2-assets", "/shared-assets"}

// serveUI serves the embedded frontend: static files only below /ui/ (missing
// files are 404, never the shell) and ui/index.html for every other GET/HEAD
// path so History API routes such as /s/{id} can be opened and reloaded.
func (s *Service) serveUI(w http.ResponseWriter, r *http.Request) {
	path := r.URL.Path
	for _, prefix := range retiredUIPrefixes {
		if path == prefix || strings.HasPrefix(path, prefix+"/") {
			http.NotFound(w, r)
			return
		}
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		writeError(w, http.StatusMethodNotAllowed, errors.New("method not allowed"))
		return
	}
	if path == strings.TrimSuffix(uiAssetPrefix, "/") || strings.HasPrefix(path, uiAssetPrefix) {
		name := strings.TrimPrefix(path, uiAssetPrefix)
		if name == "" || !fs.ValidPath(name) {
			http.NotFound(w, r)
			return
		}
		info, err := fs.Stat(s.uiFS, name)
		if err != nil || info.IsDir() {
			http.NotFound(w, r)
			return
		}
		serveEmbeddedFileRequest(w, r, s.uiFS, name)
		return
	}
	serveEmbeddedFileRequest(w, r, s.uiFS, "index.html")
}

func (s *Service) configSnapshot() (*config.Config, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return config.Clone(s.cfg)
}

func (s *Service) meta() (MetaResponse, error) {
	cfg, err := s.configSnapshot()
	if err != nil {
		return MetaResponse{}, err
	}
	providers := make([]ProviderMeta, 0, len(cfg.Providers))
	for name, provider := range cfg.Providers {
		providers = append(providers, ProviderMeta{
			Name:    name,
			Model:   provider.Model,
			BaseURL: provider.BaseURL,
			Source:  cfg.ProviderSource(name),
		})
	}
	sort.Slice(providers, func(i, j int) bool { return providers[i].Name < providers[j].Name })
	workspaceRoot, err := currentServerWorkspaceRoot()
	if err != nil {
		return MetaResponse{}, err
	}
	return MetaResponse{
		SessionRoot:              s.store.Root(),
		WorkspaceRoot:            workspaceRoot,
		WorkspaceSwitchSupported: false,
		DefaultMode:              cfg.Runtime.Isolation.DefaultMode,
		QueuePollMS:              cfg.Runtime.Queue.PollIntervalMS,
		WorkerCount:              s.workers.Snapshot().DesiredCount,
		Capabilities:             []string{"start", "steer", "continue", "interrupt", "stop", "queue", "children", "tasks", "goals", "missions", "plan_mode"},
		DefaultVendor:            cfg.DefaultProvider,
		Providers:                providers,
	}, nil
}

func (s *Service) overview() (OverviewResponse, error) {
	sessions, err := s.store.ListAvailable(50)
	if err != nil {
		return OverviewResponse{}, err
	}
	jobs, err := s.store.ListJobsStatusSnapshot(50)
	if err != nil {
		return OverviewResponse{}, err
	}
	resp := OverviewResponse{
		SessionCounters: map[string]int{},
		QueueCounters:   map[string]int{},
		RecentSessions:  []session.SessionSummary{},
		RecentJobs:      []session.QueueJob{},
		Workers:         s.workers.Snapshot(),
		RecentFailures:  []FailureSummary{},
		Feed:            []TimelineEntry{},
	}
	if sessions != nil {
		resp.RecentSessions = sessions
	}
	if jobs != nil {
		resp.RecentJobs = jobs
	}
	for _, item := range sessions {
		resp.SessionCounters[item.Status]++
	}
	for _, job := range jobs {
		resp.QueueCounters[job.Status]++
	}
	for _, item := range sessions {
		if item.Status == session.StatusFailed {
			resp.RecentFailures = append(resp.RecentFailures, FailureSummary{
				Kind:      "session",
				ID:        item.ID,
				Status:    item.Status,
				Message:   firstNonEmpty(item.LastError, item.Phase),
				UpdatedAt: item.UpdatedAt,
			})
		}
	}
	for _, job := range jobs {
		if job.Status == session.QueueStatusFailed {
			resp.RecentFailures = append(resp.RecentFailures, FailureSummary{
				Kind:      "queue_job",
				ID:        job.ID,
				Status:    job.Status,
				Message:   firstNonEmpty(job.LastError, job.FinalText),
				UpdatedAt: job.UpdatedAt,
			})
		}
	}
	sort.Slice(resp.RecentFailures, func(i, j int) bool { return resp.RecentFailures[i].UpdatedAt > resp.RecentFailures[j].UpdatedAt })
	if len(resp.RecentFailures) > 8 {
		resp.RecentFailures = resp.RecentFailures[:8]
	}
	for _, item := range sessions {
		resp.Feed = append(resp.Feed, TimelineEntry{
			Time:      item.UpdatedAt,
			Kind:      "session_summary",
			Text:      item.ID,
			EventType: item.Status,
			Data: map[string]any{
				"provider": item.Provider,
				"model":    item.Model,
				"phase":    item.Phase,
			},
		})
	}
	for _, job := range jobs {
		resp.Feed = append(resp.Feed, TimelineEntry{
			Time:      job.UpdatedAt,
			Kind:      "queue_job",
			Text:      job.ID,
			EventType: job.Status,
			Data: map[string]any{
				"agent_name": job.AgentName,
				"agent_role": job.AgentRole,
				"session_id": job.SessionID,
			},
		})
	}
	sort.Slice(resp.Feed, func(i, j int) bool { return resp.Feed[i].Time > resp.Feed[j].Time })
	if len(resp.Feed) > 16 {
		resp.Feed = resp.Feed[:16]
	}
	return webSafeOverviewResponse(resp), nil
}

func (s *Service) handleListSessions(w http.ResponseWriter, r *http.Request) {
	limit := queryBoundedInt(r, "limit", 50, 1, 200)
	items, err := s.store.List(limit)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	if items == nil {
		items = []session.SessionSummary{}
	}
	writeJSON(w, http.StatusOK, s.sessionSummaryViews(webSafeSessionSummaries(items)))
}

func (s *Service) handleHistory(w http.ResponseWriter, r *http.Request) {
	pageSize := queryBoundedInt(r, "page_size", 10, 1, 200)
	page := queryInt(r, "page", 1)
	if page <= 0 {
		page = 1
	}
	offset := paginationOffset(page, pageSize)
	items, total, err := s.store.ListPage(pageSize, offset)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	totalPages := 0
	if total > 0 {
		totalPages = (total + pageSize - 1) / pageSize
	}
	resp := webSafeHistoryResponse(HistoryResponse{
		Items:      items,
		Total:      total,
		Page:       page,
		PageSize:   pageSize,
		TotalPages: totalPages,
	})
	writeJSON(w, http.StatusOK, historyResponseView{
		HistoryResponse: resp,
		Items:           s.sessionSummaryViews(resp.Items),
	})
}

func paginationOffset(page, pageSize int) int {
	if page <= 1 || pageSize <= 0 {
		return 0
	}
	maxInt := int(^uint(0) >> 1)
	maxPage := maxInt/pageSize + 1
	if page > maxPage {
		return maxInt
	}
	return (page - 1) * pageSize
}

const (
	// sessionTitleMaxRunes caps the derived title; longer prompts end in "…".
	sessionTitleMaxRunes = 120
	// sessionTitleScanMaxBytes bounds the messages.jsonl prefix scanned for the
	// first operator prompt, so list endpoints never read whole transcripts.
	sessionTitleScanMaxBytes = 256 << 10
	// sessionTitleCacheMaxEntries bounds the in-memory title cache.
	sessionTitleCacheMaxEntries = 4096
)

// sessionTitleCache remembers non-empty derived titles by session id. Only
// settled titles are cached (see scanSessionTitle): the runtime may still roll
// back the operator message while it is the transcript's last record
// (Store.RemoveLastMessageIfID after a failed user.message event), but a
// message followed by another record can no longer be removed, so a settled
// title never changes. Misses are not cached because the message may not be
// published yet.
type sessionTitleCache struct {
	mu      sync.Mutex
	max     int
	entries map[string]string
	order   []string
}

func newSessionTitleCache(max int) *sessionTitleCache {
	if max <= 0 {
		max = sessionTitleCacheMaxEntries
	}
	return &sessionTitleCache{max: max, entries: map[string]string{}}
}

func (c *sessionTitleCache) get(id string) (string, bool) {
	if c == nil {
		return "", false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	title, ok := c.entries[id]
	return title, ok
}

func (c *sessionTitleCache) put(id, title string) {
	if c == nil || id == "" || title == "" {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, ok := c.entries[id]; ok {
		c.entries[id] = title
		return
	}
	for len(c.entries) >= c.max && len(c.order) > 0 {
		delete(c.entries, c.order[0])
		c.order = c.order[1:]
	}
	c.entries[id] = title
	c.order = append(c.order, id)
}

func (c *sessionTitleCache) size() int {
	if c == nil {
		return 0
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.entries)
}

// sessionSummaryViews decorates summaries with derived titles. It always
// returns a non-nil slice so empty lists encode as [].
func (s *Service) sessionSummaryViews(items []session.SessionSummary) []SessionSummaryView {
	out := make([]SessionSummaryView, 0, len(items))
	for _, item := range items {
		out = append(out, SessionSummaryView{SessionSummary: item, Title: s.sessionTitle(item.ID)})
	}
	return out
}

// sessionTitle returns the session's first operator prompt (whitespace
// collapsed, capped at sessionTitleMaxRunes) or "" when it is not available.
// It is a best-effort display fact: missing, partial or unreadable message
// files yield "" instead of failing the list request.
func (s *Service) sessionTitle(sessionID string) string {
	if s == nil || s.store == nil || strings.TrimSpace(sessionID) == "" {
		return ""
	}
	if title, ok := s.titles.get(sessionID); ok {
		return title
	}
	title, settled := scanSessionTitle(filepath.Join(s.store.SessionDir(sessionID), "messages.jsonl"), sessionTitleScanMaxBytes)
	if settled {
		s.titles.put(sessionID, title)
	}
	return title
}

// sessionTitleProbe decodes only the message fields the title needs.
type sessionTitleProbe struct {
	Role string         `json:"role"`
	Text string         `json:"text"`
	Meta map[string]any `json:"meta"`
}

// readSessionTitle scans at most maxBytes from the start of messages.jsonl and
// returns the normalized text of the first operator-authored user message.
// Harness-injected user messages (steer, harness reminders, background
// results, compaction summaries, plan approvals) carry meta.source or
// meta.kind and are skipped. A record cut by the scan window is ignored.
func readSessionTitle(path string, maxBytes int64) string {
	title, _ := scanSessionTitle(path, maxBytes)
	return title
}

// scanSessionTitle is readSessionTitle that also reports whether the title is
// settled: a complete (newline-terminated, decodable) record follows the
// title's message inside the scan window. Message rollback only removes the
// last record, so only a settled title is safe to cache.
func scanSessionTitle(path string, maxBytes int64) (string, bool) {
	if maxBytes <= 0 {
		return "", false
	}
	data, info, err := fileutil.ReadRegularFileRangeNoSymlink(path, 0, maxBytes)
	if err != nil || info == nil {
		return "", false
	}
	windowCut := info.Size() > int64(len(data))
	title := ""
	for len(data) > 0 {
		line, rest, found := bytes.Cut(data, []byte{'\n'})
		data = rest
		if !found && windowCut {
			break
		}
		line = bytes.TrimSpace(line)
		if len(line) == 0 {
			continue
		}
		var probe sessionTitleProbe
		if err := json.Unmarshal(line, &probe); err != nil {
			continue
		}
		if title != "" {
			return title, found
		}
		if probe.Role != "user" || sessionTitleMetaString(probe.Meta, "source") != "" || sessionTitleMetaString(probe.Meta, "kind") != "" {
			continue
		}
		if normalized := normalizeSessionTitle(probe.Text); normalized != "" {
			title = normalized
		}
	}
	return title, false
}

func sessionTitleMetaString(meta map[string]any, key string) string {
	value, ok := meta[key]
	if !ok || value == nil {
		return ""
	}
	if text, ok := value.(string); ok {
		return strings.TrimSpace(text)
	}
	return fmt.Sprint(value)
}

func normalizeSessionTitle(text string) string {
	title := strings.Join(strings.Fields(text), " ")
	if utf8.RuneCountInString(title) <= sessionTitleMaxRunes {
		return title
	}
	runes := []rune(title)
	return strings.TrimSpace(string(runes[:sessionTitleMaxRunes-1])) + "…"
}

func (s *Service) handleSessionRoute(w http.ResponseWriter, r *http.Request) {
	if rejectEncodedPathSegmentSeparator(w, r, "/api/sessions/", "session") {
		return
	}
	rest := strings.TrimPrefix(r.URL.Path, "/api/sessions/")
	parts := strings.Split(strings.Trim(rest, "/"), "/")
	if len(parts) == 0 || parts[0] == "" {
		writeError(w, http.StatusNotFound, errors.New("session route not found"))
		return
	}
	sessionID := parts[0]
	// Approval receipts remain readable before current metadata/goal checks.
	if len(parts) == 3 && parts[1] == "approval-receipts" {
		if r.Method != http.MethodGet {
			writeError(w, http.StatusMethodNotAllowed, errors.New("method not allowed"))
			return
		}
		s.handleApprovalReceipt(w, r, sessionID, parts[2])
		return
	}
	if r.Method == http.MethodPost && len(parts) == 3 && parts[1] == "planmode" && parts[2] == "approve" {
		s.handlePlanModeApprove(w, r, sessionID)
		return
	}
	if r.Method == http.MethodPost && len(parts) == 4 && parts[1] == "mission" && parts[2] == "plan" && parts[3] == "approve" {
		s.handleMissionPlanApprove(w, r, sessionID)
		return
	}
	if len(parts) == 1 {
		switch r.Method {
		case http.MethodGet:
			resp, err := s.sessionDetail(sessionID, queryBoundedInt(r, "limit", 40, 1, 200))
			if err != nil {
				err = s.sanitizeSessionNotExist(sessionID, err)
				writeError(w, sessionStoreStatus(err), err)
				return
			}
			writeJSON(w, http.StatusOK, resp)
		case http.MethodDelete:
			s.handleDeleteSession(w, r, sessionID)
		default:
			writeError(w, http.StatusMethodNotAllowed, errors.New("method not allowed"))
		}
		return
	}
	if !s.requireSession(w, sessionID) {
		return
	}
	if len(parts) != 2 {
		if len(parts) == 3 && parts[1] == "planmode" {
			switch parts[2] {
			case "approve":
				if r.Method != http.MethodPost {
					writeError(w, http.StatusMethodNotAllowed, errors.New("method not allowed"))
					return
				}
				s.handlePlanModeApprove(w, r, sessionID)
			case "revise":
				if r.Method != http.MethodPost {
					writeError(w, http.StatusMethodNotAllowed, errors.New("method not allowed"))
					return
				}
				s.handlePlanModeRevise(w, r, sessionID)
			case "cancel":
				if r.Method != http.MethodPost {
					writeError(w, http.StatusMethodNotAllowed, errors.New("method not allowed"))
					return
				}
				s.handlePlanModeCancel(w, r, sessionID)
			case "input":
				if r.Method != http.MethodPost {
					writeError(w, http.StatusMethodNotAllowed, errors.New("method not allowed"))
					return
				}
				s.handlePlanModeInput(w, r, sessionID)
			default:
				writeError(w, http.StatusNotFound, errors.New("session route not found"))
			}
			return
		}
		if len(parts) == 3 && parts[1] == "goal" {
			switch parts[2] {
			case "complete":
				if r.Method != http.MethodPost {
					writeError(w, http.StatusMethodNotAllowed, errors.New("method not allowed"))
					return
				}
				s.handleGoalStatus(w, r, sessionID, session.GoalStatusComplete, "goal.completed")
			case "pause":
				if r.Method != http.MethodPost {
					writeError(w, http.StatusMethodNotAllowed, errors.New("method not allowed"))
					return
				}
				s.handleGoalStatus(w, r, sessionID, session.GoalStatusPaused, "goal.paused")
			case "resume":
				if r.Method != http.MethodPost {
					writeError(w, http.StatusMethodNotAllowed, errors.New("method not allowed"))
					return
				}
				s.handleGoalStatus(w, r, sessionID, session.GoalStatusActive, "goal.resumed")
			default:
				writeError(w, http.StatusNotFound, errors.New("session route not found"))
			}
			return
		}
		if len(parts) == 3 && parts[1] == "mission" {
			switch parts[2] {
			case "plan":
				if r.Method != http.MethodPatch {
					writeError(w, http.StatusMethodNotAllowed, errors.New("method not allowed"))
					return
				}
				s.handleMissionPlanPatch(w, r, sessionID)
			case "validation":
				if r.Method != http.MethodPatch {
					writeError(w, http.StatusMethodNotAllowed, errors.New("method not allowed"))
					return
				}
				s.handleMissionValidationPatch(w, r, sessionID)
			default:
				writeError(w, http.StatusNotFound, errors.New("session route not found"))
			}
			return
		}
		if len(parts) == 4 && parts[1] == "mission" && parts[2] == "plan" && parts[3] == "approve" {
			if r.Method != http.MethodPost {
				writeError(w, http.StatusMethodNotAllowed, errors.New("method not allowed"))
				return
			}
			s.handleMissionPlanApprove(w, r, sessionID)
			return
		}
		writeError(w, http.StatusNotFound, errors.New("session route not found"))
		return
	}
	switch parts[1] {
	case "context":
		if r.Method != http.MethodGet {
			writeError(w, http.StatusMethodNotAllowed, errors.New("method not allowed"))
			return
		}
		report, err := s.store.ContextReport(sessionID)
		if err != nil {
			writeError(w, sessionStoreStatus(err), err)
			return
		}
		writeJSON(w, http.StatusOK, webSafeContextReport(report))
	case "planmode":
		if r.Method != http.MethodGet {
			writeError(w, http.StatusMethodNotAllowed, errors.New("method not allowed"))
			return
		}
		s.handlePlanModeGet(w, sessionID)
	case "goal":
		switch r.Method {
		case http.MethodGet:
			s.handleGoalGet(w, sessionID)
		case http.MethodPost:
			s.handleGoalCreate(w, r, sessionID)
		case http.MethodPatch:
			s.handleGoalPatch(w, r, sessionID)
		case http.MethodDelete:
			s.handleGoalClear(w, r, sessionID)
		default:
			writeError(w, http.StatusMethodNotAllowed, errors.New("method not allowed"))
		}
	case "continue":
		if r.Method != http.MethodPost {
			writeError(w, http.StatusMethodNotAllowed, errors.New("method not allowed"))
			return
		}
		s.handleContinueSession(w, r, sessionID)
	case "steer":
		if r.Method != http.MethodPost {
			writeError(w, http.StatusMethodNotAllowed, errors.New("method not allowed"))
			return
		}
		s.handleSteerSession(w, r, sessionID)
	case "interrupt":
		if r.Method != http.MethodPost {
			writeError(w, http.StatusMethodNotAllowed, errors.New("method not allowed"))
			return
		}
		s.handleInterruptSession(w, r, sessionID)
	case "stop":
		if r.Method != http.MethodPost {
			writeError(w, http.StatusMethodNotAllowed, errors.New("method not allowed"))
			return
		}
		s.handleStopSession(w, r, sessionID)
	case "children":
		if r.Method != http.MethodGet {
			writeError(w, http.StatusMethodNotAllowed, errors.New("method not allowed"))
			return
		}
		s.handleChildren(w, sessionID, queryBoundedInt(r, "limit", 50, 1, 200))
	case "messages":
		if r.Method != http.MethodGet {
			writeError(w, http.StatusMethodNotAllowed, errors.New("method not allowed"))
			return
		}
		s.handleSessionMessages(w, sessionID, r)
	case "file-changes":
		if r.Method != http.MethodGet {
			writeError(w, http.StatusMethodNotAllowed, errors.New("method not allowed"))
			return
		}
		s.handleSessionFileChanges(w, sessionID)
	case "tasks":
		if r.Method != http.MethodGet {
			writeError(w, http.StatusMethodNotAllowed, errors.New("method not allowed"))
			return
		}
		s.handleTaskBoard(w, sessionID)
	default:
		writeError(w, http.StatusNotFound, errors.New("session route not found"))
	}
}

func rejectEncodedPathSegmentSeparator(w http.ResponseWriter, r *http.Request, prefix, kind string) bool {
	if encodedID, ok := firstEscapedPathSegment(r, prefix); ok && encodedPathSegmentHasSeparator(encodedID) {
		writeError(w, http.StatusBadRequest, fmt.Errorf("invalid %s id %q: path separators and traversal are not allowed", kind, encodedID))
		return true
	}
	return false
}

func firstEscapedPathSegment(r *http.Request, prefix string) (string, bool) {
	if r == nil || r.URL == nil {
		return "", false
	}
	escapedPath := r.URL.EscapedPath()
	if !strings.HasPrefix(escapedPath, prefix) {
		return firstEscapedPathSegmentByDecodedPrefix(escapedPath, prefix)
	}
	rest := strings.TrimPrefix(escapedPath, prefix)
	if i := strings.IndexByte(rest, '/'); i >= 0 {
		return rest[:i], true
	}
	return rest, true
}

func firstEscapedPathSegmentByDecodedPrefix(escapedPath, prefix string) (string, bool) {
	prefixParts := strings.Split(strings.Trim(prefix, "/"), "/")
	if len(prefixParts) == 0 || prefixParts[0] == "" {
		return "", false
	}
	escapedParts := strings.Split(strings.TrimPrefix(escapedPath, "/"), "/")
	if len(escapedParts) <= len(prefixParts) {
		return "", false
	}
	for i, expected := range prefixParts {
		decoded, err := url.PathUnescape(escapedParts[i])
		if err != nil || decoded != expected {
			return "", false
		}
	}
	return escapedParts[len(prefixParts)], true
}

func encodedPathSegmentHasSeparator(segment string) bool {
	lower := strings.ToLower(segment)
	return strings.Contains(lower, "%2f") || strings.Contains(lower, "%5c")
}

func (s *Service) handleDeleteSession(w http.ResponseWriter, r *http.Request, sessionID string) {
	if !decodeOptionalEmptyJSONRequest(w, r) {
		return
	}
	s.historyMu.Lock()
	defer s.historyMu.Unlock()
	if _, err := s.store.LoadMetadata(sessionID); err != nil {
		err = s.sanitizeSessionNotExist(sessionID, err)
		writeError(w, sessionStoreStatus(err), err)
		return
	}
	hasActiveHandle, err := s.hasActiveTreeHandle(sessionID)
	if err != nil {
		writeError(w, sessionStoreStatus(err), err)
		return
	}
	if hasActiveHandle {
		writeError(w, http.StatusConflict, errActiveSessionTree)
		return
	}
	forceReconcile := r.URL.Query().Get("force") == "true"
	if err := s.reconcileStaleRunningSessionTree(sessionID, "delete_session", forceReconcile); err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	if err := s.ensureSessionTreeNotLive(sessionID); err != nil {
		writeError(w, http.StatusConflict, err)
		return
	}
	items, _, err := s.store.ListPage(1000000, 0)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	finishRemoval, err := s.beginSessionTreeRemoval(sessionTreeTargetIDs(sessionID, items))
	if err != nil {
		writeError(w, http.StatusConflict, err)
		return
	}
	defer finishRemoval()
	if err := s.ensureAuditLogWritable(); err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	if err := s.appendAuditEvent("web.session.delete", map[string]any{
		"session_id": sessionID,
	}); err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	if err := s.store.DeleteSessionTree(sessionID); err != nil {
		writeError(w, sessionStoreStatus(err), err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"session_id": sessionID, "deleted": true})
}

func (s *Service) requireSession(w http.ResponseWriter, sessionID string) bool {
	if _, err := s.store.LoadMetadata(sessionID); err != nil {
		err = s.sanitizeSessionNotExist(sessionID, err)
		writeError(w, sessionStoreStatus(err), err)
		return false
	}
	return true
}

func (s *Service) sanitizeSessionNotExist(sessionID string, err error) error {
	if err == nil || !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if _, statErr := os.Stat(s.store.SessionDir(sessionID)); errors.Is(statErr, fs.ErrNotExist) {
		return fmt.Errorf("%w: %w", newWebError(
			"SESSION_NOT_FOUND",
			"session not found",
			"the requested session does not exist",
			"refresh the session list and choose an existing session",
		), fs.ErrNotExist)
	}
	return err
}

func sessionStoreStatus(err error) int {
	if errors.Is(err, fs.ErrNotExist) {
		return http.StatusNotFound
	}
	if isStoreIDClientError(err) {
		return http.StatusBadRequest
	}
	return http.StatusInternalServerError
}

func (s *Service) handleClearSessions(w http.ResponseWriter, r *http.Request) {
	if !decodeOptionalEmptyJSONRequest(w, r) {
		return
	}
	s.historyMu.Lock()
	defer s.historyMu.Unlock()
	if s.hasAnyActiveHandle() {
		writeError(w, http.StatusConflict, errActiveHistory)
		return
	}
	hasUnsettledJobs, err := s.hasUnsettledQueueJobs("")
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	if hasUnsettledJobs {
		writeError(w, http.StatusConflict, errors.New("cannot clear history while queue jobs are still unsettled"))
		return
	}
	hasRunningSessions, err := s.hasRunningSessions("")
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	if hasRunningSessions {
		writeError(w, http.StatusConflict, errors.New("cannot clear history while sessions are still running"))
		return
	}
	if err := s.ensureAuditLogWritable(); err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	finishClear, err := s.beginHistoryClear()
	if err != nil {
		writeError(w, http.StatusConflict, err)
		return
	}
	defer finishClear()
	clearTx, err := s.prepareClearHistoryTransaction()
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	if err := s.appendAuditEvent("web.sessions.clear", nil); err != nil {
		if rollbackErr := clearTx.Rollback(); rollbackErr != nil {
			writeError(w, http.StatusInternalServerError, fmt.Errorf("restore session history after audit error %v: %w", err, rollbackErr))
			return
		}
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	if err := clearTx.Finalize(); err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"cleared": true})
}

type webHistoryMove struct {
	originalPath string
	backupPath   string
	restored     bool
}

type webHistoryMutationTransaction struct {
	root       string
	backupRoot string
	moves      []webHistoryMove
}

func newWebHistoryMutationTransaction(root, prefix string) (*webHistoryMutationTransaction, error) {
	root = filepath.Clean(strings.TrimSpace(root))
	if root == "" || root == "." || filepath.Dir(root) == root {
		return nil, fmt.Errorf("invalid session root: %s", root)
	}
	parent := filepath.Dir(root)
	if err := rejectAuditSymlinkAncestors(parent); err != nil {
		return nil, err
	}
	if beforeWebHistoryBackupRootCreate != nil {
		if err := beforeWebHistoryBackupRootCreate(parent); err != nil {
			return nil, err
		}
	}
	backupRoot, err := fileutil.MkdirTempNoSymlink(parent, "."+filepath.Base(root)+"."+prefix+"-*")
	if err != nil {
		return nil, err
	}
	if !pathWithinRoot(parent, backupRoot) || filepath.Dir(backupRoot) != parent {
		_ = fileutil.RemoveDirAllNoSymlink(backupRoot)
		return nil, fmt.Errorf("invalid history backup path: %s", backupRoot)
	}
	return &webHistoryMutationTransaction{root: root, backupRoot: backupRoot}, nil
}

func (tx *webHistoryMutationTransaction) MovePath(path string) error {
	if tx == nil {
		return errors.New("history mutation transaction is nil")
	}
	path = filepath.Clean(path)
	if !pathWithinRoot(tx.root, path) || filepath.Clean(path) == tx.root {
		return fmt.Errorf("history path escapes session root: %s", path)
	}
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("refusing to move symlinked history path: %s", path)
	}
	if !info.IsDir() && !info.Mode().IsRegular() {
		return fmt.Errorf("refusing to move unsupported history path: %s", path)
	}
	rel, err := filepath.Rel(tx.root, path)
	if err != nil {
		return err
	}
	if rel == "." || rel == "" || strings.HasPrefix(rel, ".."+string(os.PathSeparator)) || filepath.IsAbs(rel) {
		return fmt.Errorf("invalid history relative path: %s", rel)
	}
	backupPath := filepath.Join(tx.backupRoot, rel)
	if !pathWithinRoot(tx.backupRoot, backupPath) {
		return fmt.Errorf("history backup path escapes backup root: %s", backupPath)
	}
	if err := fileutil.MkdirAllNoSymlink(filepath.Dir(backupPath), 0o700); err != nil {
		return err
	}
	if err := fileutil.RenamePathNoSymlink(path, backupPath); err != nil {
		return err
	}
	tx.moves = append(tx.moves, webHistoryMove{originalPath: path, backupPath: backupPath})
	return nil
}

func (tx *webHistoryMutationTransaction) Finalize() error {
	if tx == nil || tx.backupRoot == "" {
		return nil
	}
	if err := fileutil.RemoveDirAllNoSymlink(tx.backupRoot); err != nil {
		return err
	}
	tx.moves = nil
	tx.backupRoot = ""
	return nil
}

// Rollback restores every moved entry. A restore failure must never delete the
// backup root: entries that have not been restored back may exist nowhere else.
// Unrestored entries stay recorded so a retry skips already-restored targets
// instead of treating them as fresh conflicts. Only a transaction whose entries
// are all confirmed restored may remove the backup root.
func (tx *webHistoryMutationTransaction) Rollback() error {
	if tx == nil {
		return nil
	}
	var errs []error
	unrestored := 0
	for i := len(tx.moves) - 1; i >= 0; i-- {
		move := &tx.moves[i]
		if move.restored {
			continue
		}
		if err := fileutil.MkdirAllNoSymlink(filepath.Dir(move.originalPath), 0o700); err != nil {
			errs = append(errs, fmt.Errorf("restore history entry %s: %w", move.originalPath, err))
			unrestored++
			continue
		}
		if err := fileutil.RenamePathNoSymlink(move.backupPath, move.originalPath); err != nil {
			errs = append(errs, fmt.Errorf("restore history entry %s from backup %s: %w", move.originalPath, move.backupPath, err))
			unrestored++
			continue
		}
		move.restored = true
	}
	if unrestored > 0 {
		errs = append(errs, fmt.Errorf("%d history entries not restored; backup retained at %s; retry the rollback or recover entries manually before removing the backup", unrestored, tx.backupRoot))
		return errors.Join(errs...)
	}
	if tx.backupRoot != "" {
		if err := fileutil.RemoveDirAllNoSymlink(tx.backupRoot); err != nil {
			return fmt.Errorf("remove restored history backup %s: %w", tx.backupRoot, err)
		}
	}
	tx.moves = nil
	tx.backupRoot = ""
	return nil
}

func (s *Service) prepareClearHistoryTransaction() (_ *webHistoryMutationTransaction, err error) {
	if err = s.store.EnsureRoot(); err != nil {
		return nil, err
	}
	tx, txErr := newWebHistoryMutationTransaction(s.store.Root(), "clear")
	if txErr != nil {
		return nil, txErr
	}
	committed := false
	defer func() {
		if !committed {
			// A restore failure here must surface: silently dropping it would
			// report the clear as retriable while moved entries sit in the
			// retained backup with no operator pointer to it.
			if rollbackErr := tx.Rollback(); rollbackErr != nil {
				err = errors.Join(err, rollbackErr)
			}
		}
	}()
	entries, entriesErr := os.ReadDir(s.store.Root())
	if entriesErr != nil {
		if os.IsNotExist(entriesErr) {
			committed = true
			return tx, nil
		}
		return nil, entriesErr
	}
	for _, entry := range entries {
		if moveErr := tx.MovePath(filepath.Join(s.store.Root(), entry.Name())); moveErr != nil {
			if afterWebHistoryPrepareMoveFailure != nil {
				afterWebHistoryPrepareMoveFailure()
			}
			return nil, moveErr
		}
	}
	committed = true
	return tx, nil
}

func (s *Service) sessionDetail(sessionID string, limit int) (SessionDetailResponse, error) {
	meta, err := s.store.LoadMetadata(sessionID)
	if err != nil {
		return SessionDetailResponse{}, err
	}
	if strings.TrimSpace(meta.QueueJobID) != "" {
		if _, err := s.store.LoadJob(meta.QueueJobID); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return SessionDetailResponse{}, err
		}
	}
	state, err := s.store.LoadState(sessionID)
	if err != nil {
		return SessionDetailResponse{}, err
	}
	todo, err := s.store.LoadTodo(sessionID)
	if err != nil {
		return SessionDetailResponse{}, err
	}
	tasks, err := s.store.ListTasks(sessionID)
	if err != nil {
		return SessionDetailResponse{}, err
	}
	children, err := s.children(sessionID, 50)
	if err != nil {
		return SessionDetailResponse{}, err
	}
	messages, hasMoreMessages, err := s.store.LoadMessagesTail(sessionID, limit)
	if err != nil {
		return SessionDetailResponse{}, err
	}
	eventsList, _, err := s.store.LoadEventsTail(sessionID, limit)
	if err != nil {
		return SessionDetailResponse{}, err
	}
	background, _, err := s.store.LoadBackgroundNotificationsTail(sessionID, limit)
	if err != nil {
		return SessionDetailResponse{}, err
	}
	steers, err := s.store.LoadSteerRequests(sessionID)
	if err != nil {
		return SessionDetailResponse{}, err
	}
	var contractPtr *session.SessionContract
	if contract, err := s.store.LoadContract(sessionID); err == nil && contract.ContractID != "" {
		contractPtr = &contract
	} else if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return SessionDetailResponse{}, fmt.Errorf("load contract.json: %w", err)
	}
	requiredArtifacts, err := s.store.LoadArtifactTracker(sessionID)
	if err != nil {
		return SessionDetailResponse{}, fmt.Errorf("load artifact-tracker.json: %w", err)
	}
	providerAttempts, _, err := s.store.LoadProviderAttemptsTail(sessionID, limit)
	if err != nil {
		return SessionDetailResponse{}, fmt.Errorf("load provider-attempts.jsonl: %w", err)
	}
	var checkpointPtr *session.LongRunCheckpoint
	if checkpoint, err := s.store.LoadLongRunCheckpoint(sessionID); err == nil && checkpoint.SessionID != "" {
		checkpointPtr = &checkpoint
	} else if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return SessionDetailResponse{}, fmt.Errorf("load longrun-latest.json: %w", err)
	}
	var parentCoordinationPtr *session.ParentCoordination
	if coordination, err := s.store.LoadParentCoordination(sessionID); err == nil && coordination.ParentSessionID != "" {
		parentCoordinationPtr = &coordination
	} else if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return SessionDetailResponse{}, fmt.Errorf("load parent-coordination.json: %w", err)
	}
	taskReportPtr, err := s.store.LoadTaskReportOptional(sessionID)
	if err != nil {
		return SessionDetailResponse{}, fmt.Errorf("load task-report.json: %w", err)
	}
	approval, err := s.store.LoadApprovalSnapshot(sessionID)
	if err != nil {
		return SessionDetailResponse{}, err
	}
	goalPtr := approval.Goal
	var goalFacts *GoalFactsResponse
	if goalPtr != nil {
		goalFacts, err = s.goalFacts(sessionID, *goalPtr, children, background)
		if err != nil {
			return SessionDetailResponse{}, err
		}
	}
	var planModePtr *session.PlanModeState
	if approval.PlanMode.PlanModeID != "" {
		approval.PlanMode.ApprovalRevision = approval.Revision
		planModePtr = &approval.PlanMode
	}
	ownerEvents, _, err := s.store.LoadEventsTail(sessionID, 1000)
	if err != nil {
		return SessionDetailResponse{}, err
	}
	fileChanges, err := s.sessionFileChanges(sessionID, meta.Workdir)
	if err != nil {
		return SessionDetailResponse{}, err
	}
	background = tailBackground(dedupeBackgroundNotifications(background), limit)
	steers = tailSteers(steers, limit)
	if messages == nil {
		messages = []session.Message{}
	}
	if eventsList == nil {
		eventsList = []events.Event{}
	}
	if background == nil {
		background = []session.BackgroundNotification{}
	}
	if steers == nil {
		steers = []session.SteerRequest{}
	}
	timeline := buildTimeline(messages, eventsList)
	if timeline == nil {
		timeline = []TimelineEntry{}
	}
	activeOwner := s.activeHandleOwner(sessionID, state.Status, ownerEvents)
	return webSafeSessionDetailResponse(SessionDetailResponse{
		Metadata:                meta,
		State:                   state,
		Goal:                    goalPtr,
		GoalFacts:               goalFacts,
		PlanMode:                planModePtr,
		Contract:                contractPtr,
		RequiredArtifacts:       requiredArtifacts,
		ProviderAttempts:        providerAttempts,
		LongRunCheckpoint:       checkpointPtr,
		ParentCoordination:      parentCoordinationPtr,
		TaskReport:              taskReportPtr,
		TaskBoard:               session.BuildTaskBoard(todo, tasks),
		Children:                children,
		BackgroundNotifications: background,
		SteerRequests:           steers,
		FileChanges:             fileChanges,
		Messages:                messages,
		HasMoreMessages:         hasMoreMessages,
		Events:                  eventsList,
		Timeline:                timeline,
		ActiveHandle:            activeOwner.OwnedByCurrentProcess,
		ActiveHandleOwner:       activeOwner,
	}), nil
}

func (s *Service) handleSessionFileChanges(w http.ResponseWriter, sessionID string) {
	meta, err := s.store.LoadMetadata(sessionID)
	if err != nil {
		writeError(w, sessionStoreStatus(err), err)
		return
	}
	fileChanges, err := s.sessionFileChanges(sessionID, meta.Workdir)
	if err != nil {
		writeError(w, sessionStoreStatus(err), err)
		return
	}
	if fileChanges == nil {
		fileChanges = []FileChangeSummary{}
	}
	writeJSON(w, http.StatusOK, FileChangesResponse{FileChanges: fileChanges})
}

func (s *Service) handleChildren(w http.ResponseWriter, sessionID string, limit int) {
	resp, err := s.children(sessionID, limit)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	resp.Sessions = webSafeSessionSummaries(resp.Sessions)
	resp.Jobs = webSafeQueueJobs(resp.Jobs)
	writeJSON(w, http.StatusOK, resp)
}

func (s *Service) children(sessionID string, limit int) (ChildrenResponse, error) {
	items, err := s.store.ListChildren(sessionID, limit)
	if err != nil {
		return ChildrenResponse{}, err
	}
	jobs, err := s.store.ListJobsByParentStatusSnapshot(sessionID, limit)
	if err != nil {
		return ChildrenResponse{}, err
	}
	if items == nil {
		items = []session.SessionSummary{}
	}
	if jobs == nil {
		jobs = []session.QueueJob{}
	}
	return ChildrenResponse{Sessions: items, Jobs: jobs}, nil
}

func (s *Service) handleTaskBoard(w http.ResponseWriter, sessionID string) {
	todo, err := s.store.LoadTodo(sessionID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	tasks, err := s.store.ListTasks(sessionID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, session.BuildTaskBoard(todo, tasks))
}

func (s *Service) handleGoalGet(w http.ResponseWriter, sessionID string) {
	goal, err := s.store.LoadGoal(sessionID)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			writeJSON(w, http.StatusOK, nil)
			return
		}
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, goal)
}

func (s *goalMutationService) handleGoalCreate(w http.ResponseWriter, r *http.Request, sessionID string) {
	var req GoalDraftRequest
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	req.Enabled = true
	draft, err := goalDraftFromWebRequest(&req, session.GoalSourceWeb)
	if err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	previousTasks, err := s.store.ListTasks(sessionID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	previousHistory, err := s.store.LoadGoalHistory(sessionID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	previousPlanMode, err := s.store.SnapshotPlanMode(sessionID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	previousPlanModeHistory, err := s.store.LoadPlanModeHistory(sessionID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	goal, err := s.store.CreateGoal(sessionID, *draft)
	if err != nil {
		status := http.StatusInternalServerError
		if strings.Contains(err.Error(), "already has a current goal") {
			status = http.StatusConflict
		} else if isGoalClientError(err) {
			status = http.StatusBadRequest
		}
		writeError(w, status, err)
		return
	}
	planModeChanged := false
	var previousEvents []events.Event
	previousEventsLoaded := false
	if planMode, created, err := s.store.EnsurePlanModeForGoal(sessionID, goal, session.PlanModeSourceWeb); err != nil {
		if restoreErr := s.restoreGoalCreateAfterPlanModeError(sessionID, previousPlanMode, previousPlanModeHistory, previousTasks, previousHistory, err); restoreErr != nil {
			writeError(w, http.StatusInternalServerError, restoreErr)
			return
		}
		writeError(w, http.StatusInternalServerError, err)
		return
	} else {
		planModeChanged = webPlanModeChanged(previousPlanMode, planMode, created)
		if eventType := webLinkedPlanModeEventType(previousPlanMode, planMode, created); eventType != "" {
			previousEvents, err = s.store.LoadEvents(sessionID)
			if err != nil {
				if restoreErr := s.restoreGoalCreateAfterPlanModeError(sessionID, previousPlanMode, previousPlanModeHistory, previousTasks, previousHistory, err); restoreErr != nil {
					writeError(w, http.StatusInternalServerError, restoreErr)
					return
				}
				writeError(w, http.StatusInternalServerError, fmt.Errorf("load events before %s event: %w", eventType, err))
				return
			}
			previousEventsLoaded = true
		}
		if err := s.appendLinkedPlanModeEvent(sessionID, previousPlanMode, planMode, created); err != nil {
			if restoreErr := s.restoreGoalCreateAfterPlanModeError(sessionID, previousPlanMode, previousPlanModeHistory, previousTasks, previousHistory, err); restoreErr != nil {
				writeError(w, http.StatusInternalServerError, restoreErr)
				return
			}
			writeError(w, http.StatusInternalServerError, err)
			return
		}
	}
	if err := s.store.AppendEvent(sessionID, events.New(sessionID, "goal.created", "goal", webGoalEventData(goal))); err != nil {
		if planModeChanged {
			if restoreErr := s.store.RestorePlanModeSnapshot(sessionID, previousPlanMode); restoreErr != nil {
				writeError(w, http.StatusInternalServerError, fmt.Errorf("restore plan mode after goal create event error %v: %w", err, restoreErr))
				return
			}
			if restoreErr := s.store.RestorePlanModeHistory(sessionID, previousPlanModeHistory); restoreErr != nil {
				writeError(w, http.StatusInternalServerError, fmt.Errorf("restore plan mode history after goal create event error %v: %w", err, restoreErr))
				return
			}
			if restoreErr := s.restoreEventsAfterMutationError(sessionID, previousEvents, previousEventsLoaded, err, "goal create event"); restoreErr != nil {
				writeError(w, http.StatusInternalServerError, restoreErr)
				return
			}
		}
		if restoreErr := s.store.SaveTasks(sessionID, previousTasks); restoreErr != nil {
			writeError(w, http.StatusInternalServerError, fmt.Errorf("restore tasks after goal create event error %v: %w", err, restoreErr))
			return
		}
		if _, clearErr := s.store.ClearGoal(sessionID); clearErr != nil {
			writeError(w, http.StatusInternalServerError, fmt.Errorf("restore goal after goal create event error %v: %w", err, clearErr))
			return
		}
		if restoreErr := s.store.RestoreGoalHistory(sessionID, previousHistory); restoreErr != nil {
			writeError(w, http.StatusInternalServerError, fmt.Errorf("restore goal history after goal create event error %v: %w", err, restoreErr))
			return
		}
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusCreated, goal)
}

func (s *goalMutationService) handleGoalPatch(w http.ResponseWriter, r *http.Request, sessionID string) {
	var req GoalPatchRequest
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	if !goalPatchRequestHasFields(req) {
		writeError(w, http.StatusBadRequest, errors.New("goal patch requires at least one field"))
		return
	}
	current, err := s.store.LoadGoal(sessionID)
	if err != nil {
		writeError(w, goalStoreStatus(err), err)
		return
	}
	previousHistory, err := s.store.LoadGoalHistory(sessionID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	var mission *session.MissionPlan
	if req.Mission != nil {
		wasApproved := current.Mission != nil && session.NormalizeMissionPlanStatus(current.Mission.PlanStatus) == session.MissionPlanStatusApproved
		missionCopy := *req.Mission
		if err := rejectMissionPlanApprovalByPatch(missionCopy.PlanStatus); err != nil {
			writeError(w, http.StatusBadRequest, err)
			return
		}
		missionCopy.PlanStatus = session.NormalizeMissionPlanStatus(missionCopy.PlanStatus)
		if wasApproved && missionCopy.PlanStatus != session.MissionPlanStatusNeedsApproval {
			missionCopy.PlanStatus = session.MissionPlanStatusNeedsApproval
		}
		if missionCopy.PlanStatus != session.MissionPlanStatusApproved {
			missionCopy.ApprovedAt = ""
		}
		mission = &missionCopy
	}
	goal, err := s.store.PatchGoal(sessionID, session.GoalPatchInput{
		SuccessCriteria: optionalGoalCriteria(req.SuccessCriteria),
		ValidationPlan:  optionalGoalValidations(req.ValidationPlan),
		Control:         req.Control,
		Mission:         mission,
	})
	if err != nil {
		writeError(w, goalStoreStatus(err), err)
		return
	}
	createdTasks := []session.Task{}
	var previousTasks []session.Task
	tasksSnapshotLoaded := false
	if goal.Mission != nil && goal.Mission.CreateTasksFromPlan {
		previousTasks, err = s.store.ListTasks(sessionID)
		if err != nil {
			if restoreErr := s.store.SaveGoal(sessionID, current); restoreErr != nil {
				writeError(w, http.StatusInternalServerError, fmt.Errorf("restore goal after task snapshot error %v: %w", err, restoreErr))
				return
			}
			writeError(w, http.StatusInternalServerError, err)
			return
		}
		tasksSnapshotLoaded = true
		syncedGoal, tasks, _, err := s.store.SyncMissionPlanTasks(sessionID)
		if err != nil {
			if restoreErr := s.restoreGoalPatchAfterTaskSyncError(sessionID, current, previousTasks, tasksSnapshotLoaded, err); restoreErr != nil {
				writeError(w, http.StatusInternalServerError, restoreErr)
				return
			}
			writeError(w, http.StatusInternalServerError, err)
			return
		}
		goal = syncedGoal
		createdTasks = tasks
	}
	previousPlanMode, err := s.store.SnapshotPlanMode(sessionID)
	if err != nil {
		if tasksSnapshotLoaded {
			if restoreErr := s.store.SaveTasks(sessionID, previousTasks); restoreErr != nil {
				writeError(w, http.StatusInternalServerError, fmt.Errorf("restore tasks after plan mode snapshot error %v: %w", err, restoreErr))
				return
			}
		}
		if restoreErr := s.store.SaveGoal(sessionID, current); restoreErr != nil {
			writeError(w, http.StatusInternalServerError, fmt.Errorf("restore goal after plan mode snapshot error %v: %w", err, restoreErr))
			return
		}
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	previousPlanModeHistory, err := s.store.LoadPlanModeHistory(sessionID)
	if err != nil {
		if tasksSnapshotLoaded {
			if restoreErr := s.store.SaveTasks(sessionID, previousTasks); restoreErr != nil {
				writeError(w, http.StatusInternalServerError, fmt.Errorf("restore tasks after plan mode history snapshot error %v: %w", err, restoreErr))
				return
			}
		}
		if restoreErr := s.store.SaveGoal(sessionID, current); restoreErr != nil {
			writeError(w, http.StatusInternalServerError, fmt.Errorf("restore goal after plan mode history snapshot error %v: %w", err, restoreErr))
			return
		}
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	planModeChanged := false
	var previousEvents []events.Event
	previousEventsLoaded := false
	if session.GoalRequiresPlanApproval(goal) {
		planMode, created, err := s.store.EnsurePlanModeForGoal(sessionID, goal, session.PlanModeSourceWeb)
		if err != nil {
			if restoreErr := s.restoreGoalPatchAfterPlanModeError(sessionID, current, previousPlanMode, previousPlanModeHistory, previousTasks, tasksSnapshotLoaded, err); restoreErr != nil {
				writeError(w, http.StatusInternalServerError, restoreErr)
				return
			}
			writeError(w, http.StatusInternalServerError, err)
			return
		}
		planModeChanged = webPlanModeChanged(previousPlanMode, planMode, created)
		if eventType := webLinkedPlanModeEventType(previousPlanMode, planMode, created); eventType != "" {
			previousEvents, err = s.store.LoadEvents(sessionID)
			if err != nil {
				if restoreErr := s.restoreGoalPatchAfterPlanModeError(sessionID, current, previousPlanMode, previousPlanModeHistory, previousTasks, tasksSnapshotLoaded, err); restoreErr != nil {
					writeError(w, http.StatusInternalServerError, restoreErr)
					return
				}
				writeError(w, http.StatusInternalServerError, fmt.Errorf("load events before %s event: %w", eventType, err))
				return
			}
			previousEventsLoaded = true
		}
		if err := s.appendLinkedPlanModeEvent(sessionID, previousPlanMode, planMode, created); err != nil {
			if restoreErr := s.restoreGoalPatchAfterPlanModeError(sessionID, current, previousPlanMode, previousPlanModeHistory, previousTasks, tasksSnapshotLoaded, err); restoreErr != nil {
				writeError(w, http.StatusInternalServerError, restoreErr)
				return
			}
			if restoreErr := s.restoreGoalHistoryAfterMutationError(sessionID, previousHistory, err, "linked plan mode event"); restoreErr != nil {
				writeError(w, http.StatusInternalServerError, restoreErr)
				return
			}
			writeError(w, http.StatusInternalServerError, err)
			return
		}
	}
	if err := s.appendGoalMutation(sessionID, goal, "goal.updated", map[string]any{
		"created_task_ids": webTaskIDs(createdTasks),
	}); err != nil {
		if planModeChanged {
			if restoreErr := s.store.RestorePlanModeSnapshot(sessionID, previousPlanMode); restoreErr != nil {
				writeError(w, http.StatusInternalServerError, fmt.Errorf("restore plan mode after patch mutation error %v: %w", err, restoreErr))
				return
			}
			if restoreErr := s.store.RestorePlanModeHistory(sessionID, previousPlanModeHistory); restoreErr != nil {
				writeError(w, http.StatusInternalServerError, fmt.Errorf("restore plan mode history after patch mutation error %v: %w", err, restoreErr))
				return
			}
			if restoreErr := s.restoreEventsAfterMutationError(sessionID, previousEvents, previousEventsLoaded, err, "patch mutation"); restoreErr != nil {
				writeError(w, http.StatusInternalServerError, restoreErr)
				return
			}
		}
		if tasksSnapshotLoaded {
			if restoreErr := s.store.SaveTasks(sessionID, previousTasks); restoreErr != nil {
				writeError(w, http.StatusInternalServerError, fmt.Errorf("restore tasks after patch mutation error %v: %w", err, restoreErr))
				return
			}
		}
		if restoreErr := s.store.SaveGoal(sessionID, current); restoreErr != nil {
			writeError(w, http.StatusInternalServerError, fmt.Errorf("restore goal after patch mutation error %v: %w", err, restoreErr))
			return
		}
		if restoreErr := s.restoreGoalHistoryAfterMutationError(sessionID, previousHistory, err, "patch mutation"); restoreErr != nil {
			writeError(w, http.StatusInternalServerError, restoreErr)
			return
		}
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, goal)
}

func (s *goalMutationService) handleGoalClear(w http.ResponseWriter, r *http.Request, sessionID string) {
	if !decodeOptionalEmptyJSONRequest(w, r) {
		return
	}
	goal, err := s.store.LoadGoal(sessionID)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	var previousHistory []session.GoalHistoryEntry
	if err == nil {
		previousHistory, err = s.store.LoadGoalHistory(sessionID)
		if err != nil {
			writeError(w, http.StatusInternalServerError, err)
			return
		}
	}
	cleared, err := s.store.ClearGoal(sessionID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	if cleared {
		if err := s.store.AppendGoalHistory(sessionID, session.GoalHistoryEntry{
			GoalID: goal.GoalID,
			Type:   "goal.cleared",
			Source: session.GoalSourceWeb,
			Status: session.GoalStatusCleared,
			Data: map[string]any{
				"previous_status": goal.Status,
			},
		}); err != nil {
			if restoreErr := s.store.SaveGoal(sessionID, goal); restoreErr != nil {
				writeError(w, http.StatusInternalServerError, fmt.Errorf("restore goal after clear history error %v: %w", err, restoreErr))
				return
			}
			writeError(w, http.StatusInternalServerError, err)
			return
		}
		if err := s.store.AppendEvent(sessionID, events.New(sessionID, "goal.cleared", "goal", map[string]any{
			"goal_id":         goal.GoalID,
			"previous_status": goal.Status,
		})); err != nil {
			if restoreErr := s.store.SaveGoal(sessionID, goal); restoreErr != nil {
				writeError(w, http.StatusInternalServerError, fmt.Errorf("restore goal after clear event error %v: %w", err, restoreErr))
				return
			}
			if restoreErr := s.store.RestoreGoalHistory(sessionID, previousHistory); restoreErr != nil {
				writeError(w, http.StatusInternalServerError, fmt.Errorf("restore goal history after clear event error %v: %w", err, restoreErr))
				return
			}
			writeError(w, http.StatusInternalServerError, err)
			return
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"session_id": sessionID, "cleared": cleared})
}

func (s *goalMutationService) handleGoalStatus(w http.ResponseWriter, r *http.Request, sessionID, status, eventType string) {
	if !decodeOptionalEmptyJSONRequest(w, r) {
		return
	}
	previous, err := s.store.LoadGoal(sessionID)
	if err != nil {
		writeError(w, goalStoreStatus(err), err)
		return
	}
	previousHistory, err := s.store.LoadGoalHistory(sessionID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	goal, err := s.store.SetGoalStatus(sessionID, status, session.GoalSourceWeb)
	if err != nil {
		writeError(w, goalStoreStatus(err), err)
		return
	}
	if err := s.appendGoalMutation(sessionID, goal, eventType, nil); err != nil {
		if restoreErr := s.store.SaveGoal(sessionID, previous); restoreErr != nil {
			writeError(w, http.StatusInternalServerError, fmt.Errorf("restore goal after status mutation error %v: %w", err, restoreErr))
			return
		}
		if restoreErr := s.restoreGoalHistoryAfterMutationError(sessionID, previousHistory, err, "status mutation"); restoreErr != nil {
			writeError(w, http.StatusInternalServerError, restoreErr)
			return
		}
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, goal)
}

func (s *goalMutationService) handleMissionPlanPatch(w http.ResponseWriter, r *http.Request, sessionID string) {
	var req MissionPlanPatchRequest
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	if !missionPlanPatchRequestHasFields(req) {
		writeError(w, http.StatusBadRequest, errors.New("mission plan patch requires at least one field"))
		return
	}
	current, err := s.store.LoadGoal(sessionID)
	if err != nil {
		writeError(w, goalStoreStatus(err), err)
		return
	}
	previousHistory, err := s.store.LoadGoalHistory(sessionID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	mission := ensureMissionPlan(current.Mission)
	approvalScopedPatch := missionPlanPatchTouchesApprovalScopedContent(req)
	if req.Requirements != nil {
		mission.Requirements = append([]session.MissionRequirement(nil), req.Requirements...)
	}
	if req.Features != nil {
		mission.Features = append([]session.MissionFeature(nil), req.Features...)
	}
	if req.Milestones != nil {
		mission.Milestones = append([]session.MissionMilestone(nil), req.Milestones...)
	}
	if req.ValidationContract != nil {
		mission.ValidationContract = append([]session.GoalValidation(nil), req.ValidationContract...)
	}
	if req.RolePlan != nil {
		mission.RolePlan = s.resolveMissionRolePlan(sessionID, req.RolePlan)
	}
	if req.SharedArtifacts != nil {
		mission.SharedArtifacts = append([]string(nil), req.SharedArtifacts...)
	}
	if req.KnowledgeArtifacts != nil {
		mission.KnowledgeArtifacts = append([]string(nil), req.KnowledgeArtifacts...)
	}
	if strings.TrimSpace(req.PlanStatus) != "" {
		status, err := normalizeMissionPlanPatchStatus(req.PlanStatus)
		if err != nil {
			writeError(w, http.StatusBadRequest, err)
			return
		}
		mission.PlanStatus = status
		mission.ApprovedAt = ""
	} else if approvalScopedPatch && session.NormalizeMissionPlanStatus(mission.PlanStatus) == session.MissionPlanStatusApproved {
		mission.PlanStatus = session.MissionPlanStatusNeedsApproval
		mission.ApprovedAt = ""
	}
	if req.CreateTasksFromPlan != nil {
		mission.CreateTasksFromPlan = *req.CreateTasksFromPlan
	}
	var previousTasks []session.Task
	tasksSnapshotLoaded := false
	if mission.CreateTasksFromPlan {
		previousTasks, err = s.store.ListTasks(sessionID)
		if err != nil {
			writeError(w, http.StatusInternalServerError, err)
			return
		}
		tasksSnapshotLoaded = true
	}
	previousPlanMode, err := s.store.SnapshotPlanMode(sessionID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	previousPlanModeHistory, err := s.store.LoadPlanModeHistory(sessionID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	goal, err := s.store.PatchGoal(sessionID, session.GoalPatchInput{Mission: mission})
	if err != nil {
		writeError(w, goalStoreStatus(err), err)
		return
	}
	createdTasks := []session.Task{}
	if mission.CreateTasksFromPlan {
		syncedGoal, tasks, _, err := s.store.SyncMissionPlanTasks(sessionID)
		if err != nil {
			if restoreErr := s.restoreGoalPatchAfterTaskSyncError(sessionID, current, previousTasks, tasksSnapshotLoaded, err); restoreErr != nil {
				writeError(w, http.StatusInternalServerError, restoreErr)
				return
			}
			writeError(w, http.StatusInternalServerError, err)
			return
		}
		goal = syncedGoal
		createdTasks = tasks
		mission = ensureMissionPlan(goal.Mission)
	}
	planModeCreated := false
	planModeChanged := false
	var previousEvents []events.Event
	previousEventsLoaded := false
	if session.GoalRequiresPlanApproval(goal) {
		planMode, created, err := s.store.EnsurePlanModeForGoal(sessionID, goal, session.PlanModeSourceWeb)
		if err != nil {
			if restoreErr := s.restoreGoalPatchAfterPlanModeError(sessionID, current, previousPlanMode, previousPlanModeHistory, previousTasks, tasksSnapshotLoaded, err); restoreErr != nil {
				writeError(w, http.StatusInternalServerError, restoreErr)
				return
			}
			writeError(w, http.StatusInternalServerError, err)
			return
		}
		planModeCreated = created
		planModeChanged = webPlanModeChanged(previousPlanMode, planMode, created)
		if eventType := webLinkedPlanModeEventType(previousPlanMode, planMode, created); eventType != "" {
			previousEvents, err = s.store.LoadEvents(sessionID)
			if err != nil {
				if restoreErr := s.restoreGoalPatchAfterPlanModeError(sessionID, current, previousPlanMode, previousPlanModeHistory, previousTasks, tasksSnapshotLoaded, err); restoreErr != nil {
					writeError(w, http.StatusInternalServerError, restoreErr)
					return
				}
				writeError(w, http.StatusInternalServerError, fmt.Errorf("load events before %s event: %w", eventType, err))
				return
			}
			previousEventsLoaded = true
		}
		if err := s.appendLinkedPlanModeEvent(sessionID, previousPlanMode, planMode, created); err != nil {
			if restoreErr := s.restoreGoalPatchAfterPlanModeError(sessionID, current, previousPlanMode, previousPlanModeHistory, previousTasks, tasksSnapshotLoaded, err); restoreErr != nil {
				writeError(w, http.StatusInternalServerError, restoreErr)
				return
			}
			if restoreErr := s.restoreGoalHistoryAfterMutationError(sessionID, previousHistory, err, "linked plan mode event"); restoreErr != nil {
				writeError(w, http.StatusInternalServerError, restoreErr)
				return
			}
			writeError(w, http.StatusInternalServerError, err)
			return
		}
	}
	if err := s.appendGoalMutation(sessionID, goal, "mission.plan.updated", map[string]any{
		"plan_status":       mission.PlanStatus,
		"created_task_ids":  webTaskIDs(createdTasks),
		"plan_mode_created": planModeCreated,
	}); err != nil {
		if planModeChanged {
			if restoreErr := s.store.RestorePlanModeSnapshot(sessionID, previousPlanMode); restoreErr != nil {
				writeError(w, http.StatusInternalServerError, fmt.Errorf("restore plan mode after mission plan mutation error %v: %w", err, restoreErr))
				return
			}
			if restoreErr := s.store.RestorePlanModeHistory(sessionID, previousPlanModeHistory); restoreErr != nil {
				writeError(w, http.StatusInternalServerError, fmt.Errorf("restore plan mode history after mission plan mutation error %v: %w", err, restoreErr))
				return
			}
			if restoreErr := s.restoreEventsAfterMutationError(sessionID, previousEvents, previousEventsLoaded, err, "mission plan mutation"); restoreErr != nil {
				writeError(w, http.StatusInternalServerError, restoreErr)
				return
			}
		}
		if tasksSnapshotLoaded {
			if restoreErr := s.store.SaveTasks(sessionID, previousTasks); restoreErr != nil {
				writeError(w, http.StatusInternalServerError, fmt.Errorf("restore tasks after mission plan mutation error %v: %w", err, restoreErr))
				return
			}
		}
		if restoreErr := s.store.SaveGoal(sessionID, current); restoreErr != nil {
			writeError(w, http.StatusInternalServerError, fmt.Errorf("restore goal after mission plan mutation error %v: %w", err, restoreErr))
			return
		}
		if restoreErr := s.restoreGoalHistoryAfterMutationError(sessionID, previousHistory, err, "mission plan mutation"); restoreErr != nil {
			writeError(w, http.StatusInternalServerError, restoreErr)
			return
		}
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, goal)
}

func (s *goalMutationService) handleMissionPlanApprove(w http.ResponseWriter, r *http.Request, sessionID string, req MissionPlanApproveRequest) {
	goal, err := s.store.LoadGoal(sessionID)
	if err != nil {
		writeError(w, goalStoreStatus(err), err)
		return
	}
	if req.PlanModeID != "" || req.ExpectedRevision != "" || req.PlanVersion != 0 {
		snapshot, err := s.store.LoadApprovalSnapshot(sessionID)
		if err == nil {
			err = session.ValidateApprovalTarget(snapshot, req.ApprovalTarget)
		}
		if err == nil && (!snapshot.PlanMode.Enabled || snapshot.PlanMode.LinkedGoalID != goal.GoalID) {
			err = session.ErrApprovalConflict
		}
		if err != nil {
			writeError(w, planModeActionStatus(err), err)
			return
		}
	}
	previousGoal := goal
	goal.Mode = session.GoalModeMission
	mission := ensureMissionPlan(goal.Mission)
	if err := ensureWebMissionCoverage(goal, req.OverrideCoverage); err != nil {
		writeError(w, http.StatusConflict, err)
		return
	}
	if planMode, err := s.store.LoadPlanMode(sessionID); err == nil && planMode.Enabled && planMode.LinkedGoalID == goal.GoalID {
		switch planMode.Status {
		case session.PlanModeStatusAwaitingApproval, session.PlanModeStatusApproved:
			// The root adapter dispatches execution before entering this locked fact-repair path.
			writeError(w, http.StatusConflict, session.ErrApprovalConflict)
			return
		case session.PlanModeStatusPlanning, session.PlanModeStatusAwaitingUserInput:
			writeError(w, http.StatusConflict, errors.New("linked Plan Mode is not awaiting approval; submit the plan before approving the mission plan"))
			return
		case session.PlanModeStatusExecuting:
			snapshot, err := s.store.LoadApprovalSnapshot(sessionID)
			if err != nil {
				writeError(w, planModeActionStatus(err), err)
				return
			}
			if planMode.ApprovedVersion <= 0 || planMode.ApprovedVersion != planMode.PlanVersion || (planMode.ApprovedRevision != "" && planMode.ApprovedRevision != snapshot.Revision) {
				writeError(w, http.StatusConflict, session.ErrApprovalConflict)
				return
			}
			approvedAt := mission.ApprovedAt
			if approvedAt == "" {
				approvedAt = nowString()
			}
			goal, err = s.approveMissionPlanWithEvent(sessionID, session.MissionPlanApprovalInput{
				Source:           session.GoalSourceWeb,
				ApprovedAt:       approvedAt,
				CoverageOverride: req.OverrideCoverage,
				PlanModeID:       planMode.PlanModeID,
				ApprovedVersion:  planMode.ApprovedVersion,
				ApprovedRevision: planMode.ApprovedRevision,
			}, map[string]any{
				"approved_at":       approvedAt,
				"plan_mode_id":      planMode.PlanModeID,
				"approved_version":  planMode.ApprovedVersion,
				"approved_revision": planMode.ApprovedRevision,
				"coverage_override": req.OverrideCoverage,
			})
			if err != nil {
				writeError(w, missionPlanApprovalStatus(err), err)
				return
			}
			writeJSON(w, http.StatusOK, goal)
			return
		}
	} else if err != nil && !errors.Is(err, fs.ErrNotExist) {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	if session.GoalRequiresPlanApproval(goal) {
		previousHistory, err := s.store.LoadGoalHistory(sessionID)
		if err != nil {
			writeError(w, http.StatusInternalServerError, err)
			return
		}
		previousPlanMode, err := s.store.SnapshotPlanMode(sessionID)
		if err != nil {
			writeError(w, http.StatusInternalServerError, err)
			return
		}
		previousPlanModeHistory, err := s.store.LoadPlanModeHistory(sessionID)
		if err != nil {
			writeError(w, http.StatusInternalServerError, err)
			return
		}
		planMode, created, err := s.store.EnsurePlanModeForGoal(sessionID, goal, session.PlanModeSourceWeb)
		if err != nil {
			writeError(w, http.StatusInternalServerError, err)
			return
		}
		if err := s.appendLinkedPlanModeEvent(sessionID, previousPlanMode, planMode, created); err != nil {
			if restoreErr := s.store.RestorePlanModeSnapshot(sessionID, previousPlanMode); restoreErr != nil {
				writeError(w, http.StatusInternalServerError, fmt.Errorf("restore plan mode after linked plan mode event error %v: %w", err, restoreErr))
				return
			}
			if restoreErr := s.store.RestorePlanModeHistory(sessionID, previousPlanModeHistory); restoreErr != nil {
				writeError(w, http.StatusInternalServerError, fmt.Errorf("restore plan mode history after linked plan mode event error %v: %w", err, restoreErr))
				return
			}
			if restoreErr := s.store.SaveGoal(sessionID, previousGoal); restoreErr != nil {
				writeError(w, http.StatusInternalServerError, fmt.Errorf("restore goal after linked plan mode event error %v: %w", err, restoreErr))
				return
			}
			if restoreErr := s.store.RestoreGoalHistory(sessionID, previousHistory); restoreErr != nil {
				writeError(w, http.StatusInternalServerError, fmt.Errorf("restore goal history after linked plan mode event error %v: %w", err, restoreErr))
				return
			}
			writeError(w, http.StatusInternalServerError, err)
			return
		}
		writeError(w, http.StatusConflict, errors.New("linked Plan Mode is not awaiting approval; submit the plan before approving the mission plan"))
		return
	}
	approvedAt := nowString()
	goal, err = s.approveMissionPlanWithEvent(sessionID, session.MissionPlanApprovalInput{
		Source:           session.GoalSourceWeb,
		ApprovedAt:       approvedAt,
		CoverageOverride: req.OverrideCoverage,
	}, map[string]any{
		"approved_at":       approvedAt,
		"coverage_override": req.OverrideCoverage,
	})
	if err != nil {
		writeError(w, missionPlanApprovalStatus(err), err)
		return
	}
	writeJSON(w, http.StatusOK, goal)
}

func (s *goalMutationService) handleMissionValidationPatch(w http.ResponseWriter, r *http.Request, sessionID string) {
	var req struct {
		ValidationPlan     []session.GoalValidation `json:"validation_plan,omitempty"`
		ValidationContract []session.GoalValidation `json:"validation_contract,omitempty"`
	}
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	if req.ValidationPlan == nil && req.ValidationContract == nil {
		writeError(w, http.StatusBadRequest, errors.New("mission validation patch requires at least one field"))
		return
	}
	goal, err := s.store.LoadGoal(sessionID)
	if err != nil {
		writeError(w, goalStoreStatus(err), err)
		return
	}
	previous := goal
	previousHistory, err := s.store.LoadGoalHistory(sessionID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	if req.ValidationPlan != nil {
		goal.ValidationPlan = append([]session.GoalValidation(nil), req.ValidationPlan...)
	}
	if req.ValidationContract != nil {
		goal.Mode = session.GoalModeMission
		mission := ensureMissionPlan(goal.Mission)
		mission.ValidationContract = append([]session.GoalValidation(nil), req.ValidationContract...)
		if session.NormalizeMissionPlanStatus(mission.PlanStatus) == session.MissionPlanStatusApproved {
			mission.PlanStatus = session.MissionPlanStatusNeedsApproval
			mission.ApprovedAt = ""
		}
		goal.Mission = mission
	}
	if err := s.store.SaveGoal(sessionID, goal); err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	previousPlanMode, err := s.store.SnapshotPlanMode(sessionID)
	if err != nil {
		if restoreErr := s.store.SaveGoal(sessionID, previous); restoreErr != nil {
			writeError(w, http.StatusInternalServerError, fmt.Errorf("restore goal after plan mode snapshot error %v: %w", err, restoreErr))
			return
		}
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	previousPlanModeHistory, err := s.store.LoadPlanModeHistory(sessionID)
	if err != nil {
		if restoreErr := s.store.SaveGoal(sessionID, previous); restoreErr != nil {
			writeError(w, http.StatusInternalServerError, fmt.Errorf("restore goal after plan mode history snapshot error %v: %w", err, restoreErr))
			return
		}
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	planModeCreated := false
	planModeChanged := false
	var previousEvents []events.Event
	previousEventsLoaded := false
	if req.ValidationContract != nil && session.GoalRequiresPlanApproval(goal) {
		planMode, created, err := s.store.EnsurePlanModeForGoal(sessionID, goal, session.PlanModeSourceWeb)
		if err != nil {
			if restoreErr := s.restoreGoalPatchAfterPlanModeError(sessionID, previous, previousPlanMode, previousPlanModeHistory, nil, false, err); restoreErr != nil {
				writeError(w, http.StatusInternalServerError, restoreErr)
				return
			}
			writeError(w, http.StatusInternalServerError, err)
			return
		}
		planModeCreated = created
		planModeChanged = webPlanModeChanged(previousPlanMode, planMode, created)
		if eventType := webLinkedPlanModeEventType(previousPlanMode, planMode, created); eventType != "" {
			previousEvents, err = s.store.LoadEvents(sessionID)
			if err != nil {
				if restoreErr := s.restoreGoalPatchAfterPlanModeError(sessionID, previous, previousPlanMode, previousPlanModeHistory, nil, false, err); restoreErr != nil {
					writeError(w, http.StatusInternalServerError, restoreErr)
					return
				}
				writeError(w, http.StatusInternalServerError, fmt.Errorf("load events before %s event: %w", eventType, err))
				return
			}
			previousEventsLoaded = true
		}
		if err := s.appendLinkedPlanModeEvent(sessionID, previousPlanMode, planMode, created); err != nil {
			if restoreErr := s.restoreGoalPatchAfterPlanModeError(sessionID, previous, previousPlanMode, previousPlanModeHistory, nil, false, err); restoreErr != nil {
				writeError(w, http.StatusInternalServerError, restoreErr)
				return
			}
			writeError(w, http.StatusInternalServerError, err)
			return
		}
	}
	if err := s.appendGoalMutation(sessionID, goal, "mission.validation.updated", map[string]any{
		"plan_mode_created": planModeCreated,
	}); err != nil {
		if planModeChanged {
			if restoreErr := s.store.RestorePlanModeSnapshot(sessionID, previousPlanMode); restoreErr != nil {
				writeError(w, http.StatusInternalServerError, fmt.Errorf("restore plan mode after validation mutation error %v: %w", err, restoreErr))
				return
			}
			if restoreErr := s.store.RestorePlanModeHistory(sessionID, previousPlanModeHistory); restoreErr != nil {
				writeError(w, http.StatusInternalServerError, fmt.Errorf("restore plan mode history after validation mutation error %v: %w", err, restoreErr))
				return
			}
			if restoreErr := s.restoreEventsAfterMutationError(sessionID, previousEvents, previousEventsLoaded, err, "validation mutation"); restoreErr != nil {
				writeError(w, http.StatusInternalServerError, restoreErr)
				return
			}
		}
		if restoreErr := s.store.SaveGoal(sessionID, previous); restoreErr != nil {
			writeError(w, http.StatusInternalServerError, fmt.Errorf("restore goal after validation mutation error %v: %w", err, restoreErr))
			return
		}
		if restoreErr := s.restoreGoalHistoryAfterMutationError(sessionID, previousHistory, err, "validation mutation"); restoreErr != nil {
			writeError(w, http.StatusInternalServerError, restoreErr)
			return
		}
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, goal)
}

func (s *Service) handleSessionMessages(w http.ResponseWriter, sessionID string, r *http.Request) {
	limit := queryBoundedInt(r, "limit", 40, 1, 200)
	beforeID := strings.TrimSpace(r.URL.Query().Get("before_id"))

	var page []session.Message
	hasMore := false
	var err error

	if beforeID == "" {
		page, hasMore, err = s.store.LoadMessagesTail(sessionID, limit)
	} else {
		page, hasMore, err = s.store.LoadMessagesBefore(sessionID, beforeID, limit)
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}

	if page == nil {
		page = []session.Message{}
	}

	writeJSON(w, http.StatusOK, webSafeMessagesResponse(MessagesResponse{
		Messages: page,
		HasMore:  hasMore,
	}))
}

func (s *Service) handleStartSession(w http.ResponseWriter, r *http.Request) {
	var req StartSessionRequest
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	if strings.TrimSpace(req.Prompt) == "" {
		writeError(w, http.StatusBadRequest, errors.New("prompt is required"))
		return
	}
	if err := s.validateProviderOverride(req.Provider); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	goalDraft, err := goalDraftFromWebStartRequest(req.Goal, req.Prompt)
	if err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	planModeDraft, err := planModeDraftFromWebRequest(req.PlanMode, req.Prompt)
	if err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	resp, err := s.startSession(runtime.StartRequest{
		Prompt:         req.Prompt,
		AgentName:      req.AgentName,
		AgentRole:      req.AgentRole,
		Provider:       req.Provider,
		Model:          req.Model,
		Workdir:        req.Workdir,
		Mode:           req.Mode,
		SystemOverride: req.SystemOverride,
		Goal:           goalDraft,
		PlanMode:       planModeDraft,
		IsolationMode:  req.IsolationMode,
		IsolationRoot:  req.IsolationRoot,
	})
	if err != nil {
		status := http.StatusInternalServerError
		switch {
		case errors.Is(err, errHistoryMutation):
			status = http.StatusConflict
		case isClientStartError(err):
			status = http.StatusBadRequest
		}
		writeError(w, status, err)
		return
	}
	writeJSON(w, http.StatusAccepted, resp)
}

func isClientStartError(err error) bool {
	if err == nil {
		return false
	}
	var configErr *runtime.ConfigError
	if errors.As(err, &configErr) {
		return true
	}
	message := err.Error()
	return strings.Contains(message, "unsupported agent role") ||
		strings.Contains(message, "unsupported run mode") ||
		strings.Contains(message, "unsupported isolation mode") ||
		isClientIsolationError(message) ||
		strings.Contains(message, "unknown provider")
}

func isClientIsolationError(message string) bool {
	return strings.Contains(message, "isolation target must not be inside source workdir") ||
		strings.Contains(message, "isolation target escapes root") ||
		strings.Contains(message, "isolation root must not be inside source workdir") ||
		strings.Contains(message, "git isolation requested")
}

func (s *Service) validateProviderOverride(providerName string) error {
	cfg, err := s.configSnapshot()
	if err != nil {
		return err
	}
	return validateProviderOverrideInConfig(cfg, providerName)
}

func validateProviderOverrideInConfig(cfg *config.Config, providerName string) error {
	providerName = strings.TrimSpace(providerName)
	if providerName == "" || strings.EqualFold(providerName, "default") {
		return nil
	}
	if _, err := cfg.ProviderConfig(providerName); err != nil {
		return newWebError(
			errorCodeUnknownProvider,
			"unknown provider",
			err.Error(),
			"choose one of the configured providers",
		)
	}
	return nil
}

func (s *Service) startSession(req runtime.StartRequest) (LaunchResponse, error) {
	cfg, err := s.configSnapshot()
	if err != nil {
		return LaunchResponse{}, err
	}
	runner := runtime.NewRunner(cfg)
	runner.SetRunLifecycleHooks(s.runLifecycleHooks())
	sub := runner.Bus().Subscribe(32)
	runCtx, cancel := context.WithCancel(context.Background())
	pendingStartID, err := s.registerPendingStart(cancel)
	if err != nil {
		cancel()
		return LaunchResponse{}, err
	}
	outcomeCh := make(chan launchOutcome, 1)
	s.trackLaunch(func() {
		result, err := runner.Start(runCtx, req)
		outcomeCh <- launchOutcome{result: result, err: err}
	})

	sessionID, early, err := waitForSessionID(sub, outcomeCh)
	if err != nil {
		s.removePendingStart(pendingStartID)
		cancel()
		return LaunchResponse{}, err
	}
	handle := newLaunchHandle(sessionID, runner, cancel)
	if err := s.promotePendingStart(pendingStartID, handle); err != nil {
		cancel()
		return LaunchResponse{}, err
	}
	if early != nil {
		s.trackLaunch(func() {
			s.finishHandle(handle, *early)
		})
	} else {
		s.trackLaunch(func() {
			s.finishHandle(handle, <-outcomeCh)
		})
	}
	return LaunchResponse{SessionID: sessionID, Status: "accepted"}, nil
}

func (s *Service) handleContinueSession(w http.ResponseWriter, r *http.Request, sessionID string) {
	var req ContinueSessionRequest
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	release, err := s.reserveLaunch(sessionID)
	if err != nil {
		writeError(w, http.StatusConflict, err)
		return
	}
	defer release()
	state, err := s.store.LoadState(sessionID)
	if err != nil {
		status := http.StatusInternalServerError
		if errors.Is(err, fs.ErrNotExist) {
			status = http.StatusNotFound
		}
		writeError(w, status, err)
		return
	}
	meta, err := s.store.LoadMetadata(sessionID)
	if err != nil {
		status := http.StatusInternalServerError
		if errors.Is(err, fs.ErrNotExist) {
			status = http.StatusNotFound
		}
		writeError(w, status, err)
		return
	}
	if err := runtime.ValidateContinueTargetWithStore(s.store, meta, state); err != nil {
		writeError(w, http.StatusConflict, webContinueError(err))
		return
	}
	if s.hasActiveHandle(sessionID) {
		if !s.waitForSettlingActiveHandle(r.Context(), sessionID, state.UpdatedAt) {
			writeError(w, http.StatusConflict, errors.New("session is already active in this web console"))
			return
		}
		state, err = s.store.LoadState(sessionID)
		if err != nil {
			writeError(w, http.StatusInternalServerError, err)
			return
		}
		if err := runtime.ValidateContinueTargetWithStore(s.store, meta, state); err != nil {
			writeError(w, http.StatusConflict, webContinueError(err))
			return
		}
	}
	cfg, err := s.configSnapshot()
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	if err := validateProviderOverrideInConfig(cfg, req.Provider); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	planModeDraft, err := planModeDraftFromWebRequest(req.PlanMode, req.Message)
	if err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	if err := runtime.ValidateContinueRequest(state, runtime.ContinueRequest{
		Message:  req.Message,
		PlanMode: planModeDraft,
	}); err != nil {
		writeError(w, http.StatusBadRequest, newWebError(
			"INVALID_REQUEST",
			err.Error(),
			"completed sessions have no pending work to resume without a follow-up message",
			"Provide a non-empty message or start Plan Mode before continuing a completed session.",
		))
		return
	}
	runner := runtime.NewRunner(cfg)
	runner.SetRunLifecycleHooks(s.runLifecycleHooks())
	var childLease *runtime.ChildResumeLease
	if strings.TrimSpace(meta.ParentSessionID) != "" {
		var slotErr error
		childLease, slotErr = runner.AcquireChildResumeSlot(sessionID)
		if slotErr != nil {
			writeError(w, http.StatusConflict, webContinueError(slotErr))
			return
		}
	}
	runCtx, cancel := context.WithCancel(context.Background())
	handle := newLaunchHandle(sessionID, runner, cancel)
	if err := s.addHandle(handle); err != nil {
		cancel()
		if childLease != nil {
			_ = childLease.Rollback()
		}
		status := http.StatusServiceUnavailable
		if errors.Is(err, errSessionAlreadyActive) {
			status = http.StatusConflict
		}
		writeError(w, status, err)
		return
	}
	s.trackLaunch(func() {
		result, err := runner.Continue(runCtx, runtime.ContinueRequest{
			SessionID:        sessionID,
			Message:          req.Message,
			Provider:         req.Provider,
			Model:            req.Model,
			SystemOverride:   req.SystemOverride,
			PlanMode:         planModeDraft,
			Source:           session.PlanModeSourceWeb,
			ChildResumeLease: childLease,
		})
		s.finishHandle(handle, launchOutcome{result: result, err: err})
	})
	writeJSON(w, http.StatusAccepted, LaunchResponse{SessionID: sessionID, Status: "accepted"})
}

func (s *Service) trackLaunch(fn func()) {
	s.launchWG.Add(1)
	go func() {
		defer s.launchWG.Done()
		fn()
	}()
}

func (s *Service) handlePlanModeGet(w http.ResponseWriter, sessionID string) {
	approval, err := s.store.LoadApprovalSnapshot(sessionID)
	if err != nil {
		writeError(w, planModeActionStatus(err), err)
		return
	}
	if approval.PlanMode.PlanModeID == "" {
		writeJSON(w, http.StatusOK, session.PlanModeState{
			Enabled: false,
			Status:  "off",
		})
		return
	}
	approval.PlanMode.ApprovalRevision = approval.Revision
	linkedGoal := approval.Goal
	if approval.PlanMode.LinkedGoalID == "" {
		linkedGoal = nil
	}
	writeJSON(w, http.StatusOK, struct {
		session.PlanModeState
		LinkedGoal *session.SessionGoal         `json:"linked_goal,omitempty"`
		Coverage   *session.MissionPlanCoverage `json:"mission_plan_coverage,omitempty"`
	}{approval.PlanMode, linkedGoal, approval.Coverage})
}

func (s *Service) handlePlanModeApprove(w http.ResponseWriter, r *http.Request, sessionID string) {
	req, ok := decodeOptionalPlanModeApproveRequest(w, r)
	if !ok {
		return
	}
	s.respondApproval(w, r, runtime.ContinueRequest{
		SessionID:            sessionID,
		ApprovePlan:          true,
		ApprovalTarget:       &req.ApprovalTarget,
		ApprovalRequestID:    req.ApprovalRequestID,
		Message:              req.Message,
		Provider:             req.Provider,
		Model:                req.Model,
		ProviderOptions:      req.ProviderOptions,
		SystemOverride:       req.SystemOverride,
		OverrideGoalCoverage: req.OverrideCoverage,
		Source:               session.PlanModeSourceWeb,
	})
}

func (s *Service) handlePlanModeRevise(w http.ResponseWriter, r *http.Request, sessionID string) {
	var req PlanModeReviseRequest
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	if strings.TrimSpace(req.Message) == "" {
		writeError(w, http.StatusBadRequest, errors.New("revision message is required"))
		return
	}
	if err := s.ensurePlanModeRevisionPreflight(sessionID); err != nil {
		writeError(w, planModeActionStatus(err), err)
		return
	}
	if err := s.launchPlanModeContinue(r.Context(), sessionID, runtime.ContinueRequest{
		SessionID: sessionID,
		Message:   strings.TrimSpace(req.Message),
		Source:    session.PlanModeSourceWeb,
	}); err != nil {
		writeError(w, planModeActionStatus(err), err)
		return
	}
	writeJSON(w, http.StatusAccepted, LaunchResponse{SessionID: sessionID, Status: "accepted"})
}

func (s *Service) handlePlanModeCancel(w http.ResponseWriter, r *http.Request, sessionID string) {
	if !decodeOptionalEmptyJSONRequest(w, r) {
		return
	}
	if handle, ok := s.handleForSession(sessionID); ok {
		planMode, err := s.store.LoadPlanMode(sessionID)
		if err != nil {
			writeError(w, planModeActionStatus(err), err)
			return
		}
		if planMode.PendingRequest == nil {
			writeError(w, http.StatusConflict, errors.New("session is already active in this web console"))
			return
		}
		if !handle.runner.CancelActivePlanInput(sessionID, planMode.PendingRequest.RequestID) {
			writeError(w, http.StatusConflict, errors.New("plan input request is not waiting in this web console"))
			return
		}
		writeJSON(w, http.StatusAccepted, LaunchResponse{SessionID: sessionID, Status: "accepted"})
		return
	}
	cfg, err := s.configSnapshot()
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	runner := runtime.NewRunner(cfg)
	result, err := runner.Continue(context.Background(), runtime.ContinueRequest{
		SessionID:  sessionID,
		CancelPlan: true,
		Source:     session.PlanModeSourceWeb,
	})
	if err != nil {
		writeError(w, planModeActionStatus(err), err)
		return
	}
	writeJSON(w, http.StatusOK, result)
}

func (s *Service) handlePlanModeInput(w http.ResponseWriter, r *http.Request, sessionID string) {
	var req PlanModeInputRequest
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	if len(req.Answers) == 0 {
		writeError(w, http.StatusBadRequest, errors.New("answers are required"))
		return
	}
	if strings.TrimSpace(req.RequestID) == "" {
		writeError(w, http.StatusBadRequest, errors.New("request_id is required"))
		return
	}
	planMode, err := s.store.LoadPlanMode(sessionID)
	if err != nil {
		writeError(w, planModeActionStatus(err), err)
		return
	}
	if planMode.PendingRequest == nil {
		writeError(w, http.StatusConflict, errors.New("plan mode has no pending input request"))
		return
	}
	pendingRequest := *planMode.PendingRequest
	if pendingRequest.RequestID != req.RequestID {
		writeError(w, http.StatusConflict, fmt.Errorf("plan input request mismatch: %s", req.RequestID))
		return
	}
	if err := session.ValidatePlanModeAnswers(pendingRequest, req.Answers); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	if handle, ok := s.handleForSession(sessionID); ok {
		delivered, err := s.waitForActivePlanInput(r.Context(), handle, pendingRequest, req.Answers)
		if err != nil {
			writeError(w, planModeActionStatus(err), err)
			return
		}
		if delivered {
			writeJSON(w, http.StatusAccepted, LaunchResponse{SessionID: sessionID, Status: "accepted"})
			return
		}
	}
	if err := s.launchPlanModeContinue(r.Context(), sessionID, runtime.ContinueRequest{
		SessionID:          sessionID,
		PlanInputRequestID: req.RequestID,
		PlanInputAnswers:   req.Answers,
		Source:             session.PlanModeSourceWeb,
	}); err != nil {
		writeError(w, planModeActionStatus(err), err)
		return
	}
	writeJSON(w, http.StatusAccepted, LaunchResponse{SessionID: sessionID, Status: "accepted"})
}

// A durable request can become visible before its live runner registers the waiter.
// Pin the original generation; only a released handle permits recovery via continue.
func (s *Service) waitForActivePlanInput(ctx context.Context, handle *launchHandle, request session.PlanModeInputRequest, answers []session.PlanModeInputAnswer) (bool, error) {
	timer := time.NewTimer(continueHandleSettleWait)
	defer timer.Stop()
	ticker := time.NewTicker(continueHandleSettlePoll)
	defer ticker.Stop()
	for {
		if ctx.Err() != nil {
			return false, errSessionAlreadyActive
		}
		s.mu.RLock()
		current, exists := s.handles[handle.sessionID]
		if current != handle {
			s.mu.RUnlock()
			if !exists {
				return false, nil
			}
			return false, errSessionAlreadyActive
		}
		delivered := handle.runner.AnswerActivePlanInput(handle.sessionID, request.RequestID, answers)
		s.mu.RUnlock()
		if delivered {
			return true, nil
		}
		state, err := s.store.LoadState(handle.sessionID)
		if err != nil {
			return false, err
		}
		if state.Status != session.StatusAwaitingInput || state.Phase != "plan_input" || !handleStartedNoLaterThanState(handle.startedAt, state.UpdatedAt) {
			return false, errSessionAlreadyActive
		}
		select {
		case <-ctx.Done():
			return false, errSessionAlreadyActive
		case <-timer.C:
			return false, errSessionAlreadyActive
		case <-ticker.C:
		}
	}
}

func (s *Service) launchPlanModeContinue(ctx context.Context, sessionID string, req runtime.ContinueRequest) error {
	if req.ApprovePlan {
		return errors.New("approval operations require the receipt-aware launcher")
	}
	release, err := s.reserveLaunch(sessionID)
	if err != nil {
		return err
	}
	defer release()
	meta, err := s.store.LoadMetadata(sessionID)
	if err != nil {
		return err
	}
	state, err := s.store.LoadState(sessionID)
	if err != nil {
		return err
	}
	if err := runtime.ValidateContinueTargetWithStore(s.store, meta, state); err != nil {
		return webContinueError(err)
	}
	if s.hasActiveHandle(sessionID) {
		if !s.waitForSettlingActiveHandle(ctx, sessionID, state.UpdatedAt) {
			return errSessionAlreadyActive
		}
		state, err = s.store.LoadState(sessionID)
		if err != nil {
			return err
		}
		if err := runtime.ValidateContinueTargetWithStore(s.store, meta, state); err != nil {
			return webContinueError(err)
		}
	}
	cfg, err := s.configSnapshot()
	if err != nil {
		return err
	}
	if ctx.Err() != nil {
		return errSessionAlreadyActive
	}
	runner := runtime.NewRunner(cfg)
	runner.SetRunLifecycleHooks(s.runLifecycleHooks())
	var childLease *runtime.ChildResumeLease
	if !req.CancelPlan && strings.TrimSpace(meta.ParentSessionID) != "" {
		var slotErr error
		childLease, slotErr = runner.AcquireChildResumeSlot(sessionID)
		if slotErr != nil {
			return slotErr
		}
	}
	runCtx, cancel := context.WithCancel(context.Background())
	handle := newLaunchHandle(sessionID, runner, cancel)
	if err := s.addHandle(handle); err != nil {
		cancel()
		if childLease != nil {
			_ = childLease.Rollback()
		}
		return err
	}
	req.ChildResumeLease = childLease
	s.trackLaunch(func() {
		result, err := runner.Continue(runCtx, req)
		s.finishHandle(handle, launchOutcome{result: result, err: err})
	})
	return nil
}

func webContinueError(err error) error {
	var notResumable *runtime.SessionNotResumableError
	if errors.As(err, &notResumable) {
		return newWebError(errorCodeSessionNotResumable, "session is not resumable", notResumable.Detail, notResumable.Action)
	}
	return err
}

func (s *Service) ensurePlanModeRevisionPreflight(sessionID string) error {
	planMode, err := s.store.LoadPlanMode(sessionID)
	if err != nil {
		return err
	}
	switch planMode.Status {
	case session.PlanModeStatusAwaitingApproval, session.PlanModeStatusRejected, session.PlanModeStatusApproved:
		return nil
	default:
		return fmt.Errorf("plan mode cannot be revised from status: %s", planMode.Status)
	}
}

func planModeActionStatus(err error) int {
	if err == nil {
		return http.StatusOK
	}
	if errors.Is(err, fs.ErrNotExist) {
		return http.StatusNotFound
	}
	if errors.Is(err, errSessionAlreadyActive) || errors.Is(err, errHistoryMutation) || errors.Is(err, session.ErrApprovalConflict) {
		return http.StatusConflict
	}
	if errors.Is(err, session.ErrMissingApprovalTarget) {
		return http.StatusBadRequest
	}
	if errors.Is(err, session.ErrMissingApprovalRequestID) {
		return http.StatusBadRequest
	}
	if errors.Is(err, session.ErrApprovalReceiptUnverifiable) || errors.Is(err, session.ErrApprovalReceiptCapacity) || errors.Is(err, runtime.ErrChildSlotCapacity) {
		return http.StatusConflict
	}
	if isStoreIDClientError(err) || strings.Contains(err.Error(), "invalid approval request id") {
		return http.StatusBadRequest
	}
	var webErr webError
	if errors.As(err, &webErr) {
		return http.StatusConflict
	}
	message := err.Error()
	if strings.Contains(message, "not resumable") ||
		strings.Contains(message, "not awaiting") ||
		strings.Contains(message, "cannot be revised") ||
		strings.Contains(message, "no pending") ||
		strings.Contains(message, "coverage blocks approval") {
		return http.StatusConflict
	}
	return http.StatusInternalServerError
}

func (s *Service) handleSteerSession(w http.ResponseWriter, r *http.Request, sessionID string) {
	var req SteerSessionRequest
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	cfg, err := s.configSnapshot()
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	runner := runtime.NewRunner(cfg)
	result, err := runner.Steer(r.Context(), runtime.SteerRequest{
		SessionID: sessionID,
		Message:   req.Message,
		Interrupt: req.Interrupt,
		Source:    "web",
	})
	if err != nil {
		writeError(w, steerActionStatus(err), err)
		return
	}
	writeJSON(w, http.StatusAccepted, result)
}

func steerActionStatus(err error) int {
	if err == nil {
		return http.StatusOK
	}
	var sizeErr runtime.SteerValidationError
	if errors.As(err, &sizeErr) {
		return http.StatusBadRequest
	}
	message := err.Error()
	if strings.Contains(message, "steer message is required") {
		return http.StatusBadRequest
	}
	if strings.Contains(message, "not running") {
		return http.StatusConflict
	}
	if errors.Is(err, fs.ErrNotExist) {
		return http.StatusNotFound
	}
	return http.StatusInternalServerError
}

func (s *Service) handleInterruptSession(w http.ResponseWriter, r *http.Request, sessionID string) {
	if !decodeOptionalEmptyJSONRequest(w, r) {
		return
	}
	forceReconcile := r.URL.Query().Get("force") == "true"
	handle, ok := s.handleForSession(sessionID)
	if !ok {
		reconciled, err := s.reconcileStaleRunningSessionWithOptions(sessionID, "manual_interrupt", forceReconcile)
		if err != nil {
			writeError(w, sessionStoreStatus(err), err)
			return
		}
		if reconciled {
			writeJSON(w, http.StatusAccepted, map[string]any{"session_id": sessionID, "status": "interrupted", "reconciled": true})
			return
		}
		steerState, err := s.queueCrossProcessInterruptSteer(r.Context(), sessionID, runtime.InterruptWithoutFinishSteerMessage)
		if err != nil {
			writeError(w, steerActionStatus(err), err)
			return
		}
		if steerState != "" {
			writeJSON(w, http.StatusAccepted, map[string]any{
				"session_id":    sessionID,
				"status":        "interrupt_requested",
				"cross_process": true,
				"steer":         steerState,
			})
			return
		}
		writeError(w, http.StatusConflict, newWebError(
			errorCodeActiveHandleNotOwned,
			"session is not actively owned by this web console; use steer with interrupt instead",
			"this server process does not own an in-memory cancel handle for the session",
			"send POST /api/sessions/{id}/steer with interrupt=true, pass ?force=true if the run owner is missing, or run 'aegis-agent sessions reconcile' after the run stalls",
		))
		return
	}
	if err := handle.runner.InterruptWithReason(sessionID, "manual_interrupt"); err != nil {
		writeError(w, http.StatusConflict, err)
		return
	}
	writeJSON(w, http.StatusAccepted, map[string]any{"session_id": sessionID, "status": "interrupt_requested"})
}

func (s *Service) handleStopSession(w http.ResponseWriter, r *http.Request, sessionID string) {
	if !decodeOptionalEmptyJSONRequest(w, r) {
		return
	}
	forceReconcile := r.URL.Query().Get("force") == "true"
	handle, ok := s.handleForSession(sessionID)
	if !ok {
		descendantStops, err := s.stopDescendantSessionsAndJobsWithOptions(sessionID, forceReconcile)
		if err != nil {
			writeError(w, http.StatusConflict, err)
			return
		}
		reconciled, err := s.reconcileStaleRunningSessionWithOptions(sessionID, "manual_stop", forceReconcile)
		if err != nil {
			writeError(w, sessionStoreStatus(err), err)
			return
		}
		if reconciled {
			writeJSON(w, http.StatusAccepted, map[string]any{"session_id": sessionID, "status": "stopped", "reconciled": true, "descendant_stops": descendantStops})
			return
		}
		cleaned, err := s.rejectStopFallbackSteersForPausedStop(sessionID, "manual_stop")
		if err != nil {
			writeError(w, sessionStoreStatus(err), err)
			return
		}
		if cleaned {
			writeJSON(w, http.StatusAccepted, map[string]any{"session_id": sessionID, "status": "stopped", "reconciled": true, "cleared_pending_stop_steers": true, "descendant_stops": descendantStops})
			return
		}
		steerState, err := s.queueCrossProcessInterruptSteer(r.Context(), sessionID, stopFallbackSteerMessage)
		if err != nil {
			writeError(w, steerActionStatus(err), err)
			return
		}
		if steerState != "" {
			writeJSON(w, http.StatusAccepted, map[string]any{
				"session_id":       sessionID,
				"status":           "stop_requested",
				"cross_process":    true,
				"steer":            steerState,
				"descendant_stops": descendantStops,
			})
			return
		}
		if descendantStops > 0 {
			writeJSON(w, http.StatusAccepted, map[string]any{"session_id": sessionID, "status": "stop_requested", "descendant_stops": descendantStops})
			return
		}
		writeError(w, http.StatusConflict, newWebError(
			errorCodeActiveHandleNotOwned,
			"session is not actively owned by this web console; it may already be settled",
			"this server process does not own an in-memory cancel handle for the session",
			"refresh the session; if it is still running without a live owner, pass ?force=true or run 'aegis-agent sessions reconcile'",
		))
		return
	}
	if err := handle.runner.InterruptWithReason(sessionID, "manual_stop"); err != nil {
		writeError(w, http.StatusConflict, err)
		return
	}
	descendantStops, err := s.stopDescendantSessionsAndJobs(sessionID)
	if err != nil {
		writeError(w, http.StatusConflict, err)
		return
	}
	writeJSON(w, http.StatusAccepted, map[string]any{"session_id": sessionID, "status": "stop_requested", "descendant_stops": descendantStops})
}

// crossProcessLiveRunOwner returns the durable owner clue for a session this
// process does not hold in memory, and whether that clue proves a live owner
// process other than this one. A dead owner stays on the reconcile path, and an
// unknown or settled owner keeps the existing not-owned response.
func (s *Service) crossProcessLiveRunOwner(sessionID string, state session.State) (ActiveHandleOwner, bool, error) {
	if state.Status != session.StatusRunning {
		return ActiveHandleOwner{}, false, nil
	}
	eventsList, err := s.store.LoadEvents(sessionID)
	if err != nil {
		return ActiveHandleOwner{}, false, err
	}
	owner := latestActiveOwnerFromEvents(eventsList)
	if !ownerEventTypeIsAcquire(owner.EventType) {
		return owner, false, nil
	}
	if ownerIsCurrentProcess(owner) || ownerProcessKnownDead(owner) {
		return owner, false, nil
	}
	return owner, true, nil
}

// queueCrossProcessInterruptSteer appends a durable interrupt steer request for
// a run whose recorded owner process is alive but is not this process. The
// owning process consumes the request through its own steer watcher, so nothing
// is pre-empted and no session state is written here. It returns "" when the
// session has no live external owner, "queued" for a new request, and
// "already_queued" when an equivalent request is still open.
func (s *Service) queueCrossProcessInterruptSteer(ctx context.Context, sessionID, message string) (string, error) {
	state, err := s.store.LoadState(sessionID)
	if err != nil {
		return "", err
	}
	if _, live, err := s.crossProcessLiveRunOwner(sessionID, state); err != nil {
		return "", err
	} else if !live {
		return "", nil
	}
	requests, err := s.store.LoadSteerRequests(sessionID)
	if err != nil {
		return "", err
	}
	for i := range requests {
		if requests[i].Status != session.SteerStatusPending && requests[i].Status != session.SteerStatusDeferred {
			continue
		}
		if requests[i].Interrupt && strings.TrimSpace(requests[i].Text) == message {
			return "already_queued", nil
		}
	}
	cfg, err := s.configSnapshot()
	if err != nil {
		return "", err
	}
	runner := runtime.NewRunner(cfg)
	if _, err := runner.Steer(ctx, runtime.SteerRequest{
		SessionID: sessionID,
		Message:   message,
		Interrupt: true,
		Source:    "web",
	}); err != nil {
		return "", err
	}
	return "queued", nil
}

func (s *Service) handleListJobs(w http.ResponseWriter, r *http.Request) {
	limit := queryBoundedInt(r, "limit", 50, 1, 200)
	jobs, err := s.store.ListJobsStatusSnapshot(limit)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	if jobs == nil {
		jobs = []session.QueueJob{}
	}
	writeJSON(w, http.StatusOK, webSafeQueueJobs(jobs))
}

func (s *Service) handleShowJob(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, errors.New("method not allowed"))
		return
	}
	jobID := strings.TrimPrefix(r.URL.Path, "/api/queue/jobs/")
	if strings.TrimSpace(jobID) == "" {
		writeError(w, http.StatusNotFound, errors.New("job route not found"))
		return
	}
	job, err := s.store.LoadJob(jobID)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			writeError(w, http.StatusNotFound, newWebError(
				"QUEUE_JOB_NOT_FOUND",
				"queue job not found",
				"the requested queue job does not exist",
				"refresh the queue job list and choose an existing job",
			))
			return
		}
		status := http.StatusInternalServerError
		if isStoreIDClientError(err) {
			status = http.StatusBadRequest
		}
		writeError(w, status, err)
		return
	}
	writeJSON(w, http.StatusOK, webSafeQueueJob(job))
}

func (s *Service) handleCreateJob(w http.ResponseWriter, r *http.Request) {
	var req QueueJobRequest
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	if strings.TrimSpace(req.Prompt) == "" {
		writeError(w, http.StatusBadRequest, errors.New("prompt is required"))
		return
	}
	s.historyMu.Lock()
	defer s.historyMu.Unlock()
	cfg, err := s.configSnapshot()
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	if err := validateProviderOverrideInConfig(cfg, req.Provider); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	runner := runtime.NewRunner(cfg)
	job, err := runner.QueueSubmit(r.Context(), runtime.QueueSubmitRequest{
		ParentSessionID: req.ParentSessionID,
		Prompt:          req.Prompt,
		AgentName:       req.AgentName,
		AgentRole:       req.AgentRole,
		Provider:        req.Provider,
		Model:           req.Model,
		Workdir:         req.Workdir,
		SystemOverride:  req.SystemOverride,
		Mode:            req.Mode,
		WaitMode:        req.WaitMode,
		IsolationMode:   req.IsolationMode,
		IsolationRoot:   req.IsolationRoot,
	})
	if err != nil {
		writeError(w, queueJobActionStatus(err), err)
		return
	}
	writeJSON(w, http.StatusAccepted, job)
}

func queueJobActionStatus(err error) int {
	if err == nil {
		return http.StatusAccepted
	}
	if errors.Is(err, fs.ErrNotExist) {
		return http.StatusNotFound
	}
	var configErr *runtime.ConfigError
	if errors.As(err, &configErr) {
		return http.StatusBadRequest
	}
	message := err.Error()
	if strings.Contains(message, "prompt is required") ||
		strings.Contains(message, "session id is required") ||
		strings.Contains(message, "invalid session id") ||
		strings.Contains(message, "unsupported agent role") ||
		strings.Contains(message, "unsupported run mode") ||
		strings.Contains(message, "unsupported wait mode") ||
		strings.Contains(message, "unsupported isolation mode") ||
		strings.Contains(message, "unknown provider") ||
		isClientIsolationError(message) {
		return http.StatusBadRequest
	}
	if strings.Contains(message, "plan mode is pending") ||
		strings.Contains(message, "not available before approve or cancel") {
		return http.StatusConflict
	}
	return http.StatusInternalServerError
}

func (s *Service) handleScaleWorkers(w http.ResponseWriter, r *http.Request) {
	var req struct {
		DesiredCount *int `json:"desired_count"`
	}
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	if req.DesiredCount == nil {
		writeError(w, http.StatusBadRequest, errors.New("desired_count is required"))
		return
	}
	desiredCount := *req.DesiredCount
	if desiredCount < 0 {
		writeError(w, http.StatusBadRequest, errors.New("desired_count must be >= 0"))
		return
	}
	if desiredCount > maxWorkerCount {
		writeError(w, http.StatusBadRequest, fmt.Errorf("desired_count must be <= %d", maxWorkerCount))
		return
	}
	s.workers.Scale(desiredCount)
	writeJSON(w, http.StatusAccepted, s.workers.Snapshot())
}

func (s *Service) addHandle(handle *launchHandle) error {
	if handle.startedAt == "" {
		handle.startedAt = nowString()
	}
	if handle.processStartID == "" {
		handle.processStartID = webconsoleProcessOwner.processStartID
	}
	if handle.pid == 0 {
		handle.pid = webconsoleProcessOwner.pid
	}
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return errWebServiceClosing
	}
	if _, exists := s.handles[handle.sessionID]; exists {
		s.mu.Unlock()
		return errSessionAlreadyActive
	}
	if err := s.recordLaunchHandleEvent(handle, "webconsole.handle.acquired", nil); err != nil {
		s.mu.Unlock()
		return fmt.Errorf("append webconsole.handle.acquired: %w", err)
	}
	s.handles[handle.sessionID] = handle
	s.mu.Unlock()
	return nil
}

// reserveLaunch marks sessionID as launching until release is called, from
// before a launch validates the session until its handle exists, so a delete
// or clear refuses the session meanwhile. While a delete or clear is already
// removing the session it fails with errHistoryMutation instead of waiting.
func (s *Service) reserveLaunch(sessionID string) (release func(), err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, deleting := s.historyDeleting[sessionID]; deleting || s.historyClearing {
		return nil, errHistoryMutation
	}
	s.launching[sessionID]++
	return func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.launching[sessionID] <= 1 {
			delete(s.launching, sessionID)
		} else {
			s.launching[sessionID]--
		}
	}, nil
}

// beginSessionTreeRemoval marks targets as being deleted until finish is
// called. It fails if any target holds a live handle or a launch reservation.
// Deletes and clears are serialized by historyMu, so marks never overlap.
func (s *Service) beginSessionTreeRemoval(targets map[string]struct{}) (finish func(), err error) {
	s.pruneInactiveHandles()
	s.mu.Lock()
	defer s.mu.Unlock()
	for id := range targets {
		if _, live := s.handles[id]; live || s.launching[id] > 0 {
			return nil, errActiveSessionTree
		}
	}
	for id := range targets {
		s.historyDeleting[id] = struct{}{}
	}
	return func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		for id := range targets {
			delete(s.historyDeleting, id)
		}
	}, nil
}

// beginHistoryClear marks the whole history as being cleared until finish is
// called. It fails while any handle, pending start or launch reservation exists.
func (s *Service) beginHistoryClear() (finish func(), err error) {
	s.pruneInactiveHandles()
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.handles) > 0 || len(s.pendingStarts) > 0 || len(s.launching) > 0 {
		return nil, errActiveHistory
	}
	s.historyClearing = true
	return func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.historyClearing = false
	}, nil
}

func (s *Service) registerPendingStart(cancel context.CancelFunc) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return 0, errors.New("web service is closing")
	}
	if s.historyClearing {
		return 0, errHistoryMutation
	}
	s.pendingStartSeq++
	id := s.pendingStartSeq
	s.pendingStarts[id] = cancel
	return id, nil
}

func (s *Service) removePendingStart(id int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.pendingStarts, id)
}

func (s *Service) promotePendingStart(id int, handle *launchHandle) error {
	if handle.startedAt == "" {
		handle.startedAt = nowString()
	}
	if handle.processStartID == "" {
		handle.processStartID = webconsoleProcessOwner.processStartID
	}
	if handle.pid == 0 {
		handle.pid = webconsoleProcessOwner.pid
	}
	s.mu.Lock()
	if s.closed {
		delete(s.pendingStarts, id)
		s.mu.Unlock()
		return errWebServiceClosing
	}
	if _, exists := s.handles[handle.sessionID]; exists {
		delete(s.pendingStarts, id)
		s.mu.Unlock()
		return errSessionAlreadyActive
	}
	delete(s.pendingStarts, id)
	if err := s.recordLaunchHandleEvent(handle, "webconsole.handle.acquired", nil); err != nil {
		s.mu.Unlock()
		return fmt.Errorf("append webconsole.handle.acquired: %w", err)
	}
	s.handles[handle.sessionID] = handle
	s.mu.Unlock()
	return nil
}

func (s *Service) finishHandle(handle *launchHandle, outcome launchOutcome) {
	handle.cancel()
	data := map[string]any{}
	if outcome.result.SessionID != "" {
		data["result_session_id"] = outcome.result.SessionID
	}
	if outcome.err != nil {
		data["error"] = outcome.err.Error()
	}
	_ = s.recordLaunchHandleEvent(handle, "webconsole.handle.released", data)
	s.mu.Lock()
	defer s.mu.Unlock()
	if current, ok := s.handles[handle.sessionID]; ok && current == handle {
		delete(s.handles, handle.sessionID)
	}
}

func (s *Service) finishHandleForSession(sessionID string, runner *runtime.Runner, outcome launchOutcome) {
	s.mu.RLock()
	handle, ok := s.handles[sessionID]
	s.mu.RUnlock()
	if !ok || handle.runner != runner {
		return
	}
	s.finishHandle(handle, outcome)
}

func newLaunchHandle(sessionID string, runner *runtime.Runner, cancel context.CancelFunc) *launchHandle {
	return &launchHandle{
		sessionID:      sessionID,
		runner:         runner,
		cancel:         cancel,
		startedAt:      nowString(),
		processStartID: webconsoleProcessOwner.processStartID,
		pid:            webconsoleProcessOwner.pid,
	}
}

func (s *Service) runLifecycleHooks() runtime.RunLifecycleHooks {
	return runtime.RunLifecycleHooks{
		OnSessionActive: func(meta session.SessionMetadata, runner *runtime.Runner) error {
			if !webConsoleShouldTrackChildSession(meta) {
				return nil
			}
			s.mu.RLock()
			existing, ok := s.handles[meta.ID]
			s.mu.RUnlock()
			if ok && existing != nil && existing.runner == runner {
				return nil
			}
			handle := newLaunchHandle(meta.ID, runner, func() {
				_ = runner.InterruptWithReason(meta.ID, "manual_stop")
			})
			handle.lifecycleOwned = true
			return s.addHandle(handle)
		},
		OnSessionInactive: func(meta session.SessionMetadata, runner *runtime.Runner, result runtime.RunResult, err error) {
			if !webConsoleShouldTrackChildSession(meta) {
				return
			}
			s.mu.RLock()
			existing, ok := s.handles[meta.ID]
			s.mu.RUnlock()
			if ok && existing != nil && existing.runner == runner && !existing.lifecycleOwned {
				return
			}
			s.finishHandleForSession(meta.ID, runner, launchOutcome{result: result, err: err})
		},
	}
}

func webConsoleShouldTrackChildSession(meta session.SessionMetadata) bool {
	return strings.TrimSpace(meta.ParentSessionID) != "" || strings.TrimSpace(meta.QueueJobID) != "" || meta.Depth > 0
}

func (s *Service) recordLaunchHandleEvent(handle *launchHandle, eventType string, extra map[string]any) error {
	data := map[string]any{
		"source":           "webconsole",
		"process_start_id": handle.processStartID,
		"pid":              handle.pid,
		"started_at":       handle.startedAt,
	}
	if eventType == "webconsole.handle.released" {
		data["released_at"] = nowString()
	}
	for key, value := range extra {
		data[key] = value
	}
	return s.store.AppendEvent(handle.sessionID, events.New(handle.sessionID, eventType, "webconsole", data))
}

func (s *Service) handleWebSocket(w http.ResponseWriter, r *http.Request) {
	conn, err := s.wsUpgrader.Upgrade(w, r, nil)
	if err != nil {
		return
	}
	defer conn.Close()

	// gorilla's default read limit is 0 (unlimited) and ReadMessage buffers a whole
	// message in memory, so cap inbound frames: this channel is relay-only and its
	// control payloads are tiny. No read deadline here on purpose — the browser
	// client never sends on this socket and the server runs no ping/pong keepalive,
	// so a deadline would tear down healthy idle relays.
	conn.SetReadLimit(maxWebSocketMessageBytes)

	send := func(msg map[string]any) {
		_ = conn.WriteJSON(msg)
	}

	for {
		_, message, err := conn.ReadMessage()
		if err != nil {
			break
		}
		var data struct {
			Type      string `json:"type"`
			Message   string `json:"message"`
			SessionID string `json:"sessionId"`
		}
		if err := json.Unmarshal(message, &data); err != nil {
			send(map[string]any{
				"type": "error",
				"payload": map[string]any{
					"content": "invalid websocket payload",
				},
			})
			continue
		}

		switch data.Type {
		case "chat":
			sendWebSocketControlDeprecated(send, data.SessionID, "chat")
		case "reset_session":
			// Client-local reset only; WebSocket is no longer a session control path.
		case "stop":
			sendWebSocketControlDeprecated(send, data.SessionID, "stop")
		default:
			send(map[string]any{
				"type": "error",
				"payload": map[string]any{
					"code":    errorCodeWebSocketControlDeprecated,
					"content": "websocket messages are relay-only; use the REST API for session control",
					"action":  "call /api/sessions/start, /api/sessions/{id}/continue, /api/sessions/{id}/steer, /api/sessions/{id}/interrupt, or /api/sessions/{id}/stop",
				},
			})
		}
	}
}

func sendWebSocketControlDeprecated(send func(map[string]any), sessionID, messageType string) {
	payload := map[string]any{
		"code":    errorCodeWebSocketControlDeprecated,
		"content": "websocket session control is deprecated; use the REST API for start, continue, steer, interrupt, and stop",
		"action":  "use POST /api/sessions/start, /api/sessions/{id}/continue, /api/sessions/{id}/steer, /api/sessions/{id}/interrupt, or /api/sessions/{id}/stop",
		"type":    messageType,
	}
	if sessionID != "" {
		payload["sessionId"] = sessionID
	}
	send(map[string]any{
		"type":    "error",
		"payload": payload,
	})
}

func (s *Service) handleListFiles(w http.ResponseWriter, r *http.Request) {
	root, err := currentServerWorkspaceRoot()
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	browseRoot, err := currentServerBrowseRoot()
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	policy := newWebFileBrowserReadPolicy(root, browseRoot)
	target := root
	requestedPath := strings.TrimSpace(r.URL.Query().Get("path"))
	if requestedPath != "" && requestedPath != "." {
		target, err = resolveWorkspaceBrowserPath(root, browseRoot, requestedPath)
		if err != nil {
			writeError(w, http.StatusForbidden, errors.New("access denied"))
			return
		}
	}
	if policy.targetDenied(target) {
		writeError(w, http.StatusForbidden, errors.New("access denied"))
		return
	}
	info, err := os.Stat(target)
	if err != nil {
		writeError(w, workspaceBrowserStatStatus(err), err)
		return
	}
	if !info.IsDir() {
		writeError(w, http.StatusBadRequest, errors.New("path is not a directory"))
		return
	}
	tree, err := s.listDirectory(root, browseRoot, target, policy)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, tree)
}

func (s *Service) handleReadFile(w http.ResponseWriter, r *http.Request) {
	path := r.URL.Query().Get("path")
	if path == "" {
		writeError(w, http.StatusBadRequest, errors.New("path is required"))
		return
	}
	paged, offset, limit, err := parseWorkspaceFileReadPage(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	root, err := currentServerWorkspaceRoot()
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	browseRoot, err := currentServerBrowseRoot()
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	policy := newWebFileBrowserReadPolicy(root, browseRoot)
	fullPath, err := resolveWorkspaceBrowserPath(root, browseRoot, path)
	if err != nil {
		writeError(w, http.StatusForbidden, errors.New("access denied"))
		return
	}
	if policy.targetDenied(fullPath) {
		writeError(w, http.StatusForbidden, errors.New("access denied"))
		return
	}
	info, err := os.Stat(fullPath)
	if err != nil {
		writeError(w, workspaceBrowserStatStatus(err), err)
		return
	}
	if !info.Mode().IsRegular() {
		writeError(w, http.StatusBadRequest, errors.New("path is not a regular file"))
		return
	}
	if paged {
		content, info, err := fileutil.ReadRegularFileRangeNoSymlink(fullPath, offset, limit+utf8.UTFMax-1)
		if err != nil {
			writeError(w, workspaceBrowserStatStatus(err), err)
			return
		}
		if offset > 0 && len(content) > 0 && !utf8.RuneStart(content[0]) {
			writeError(w, http.StatusBadRequest, errors.New("preview offset must be at a UTF-8 character boundary"))
			return
		}
		content, err = workspaceTextPage(content, limit)
		if err != nil {
			writeError(w, http.StatusUnsupportedMediaType, err)
			return
		}
		offset = min(offset, info.Size())
		nextOffset := offset + int64(len(content))
		response := workspaceFilePageResponse{
			Content:    string(content),
			Offset:     offset,
			Limit:      limit,
			Size:       info.Size(),
			Truncated:  nextOffset < info.Size(),
			NextOffset: nextOffset,
			EOF:        nextOffset >= info.Size(),
		}
		writeJSON(w, http.StatusOK, response)
		return
	}
	content, _, err := fileutil.ReadRegularFileNoSymlink(fullPath)
	if err != nil {
		writeError(w, workspaceBrowserStatStatus(err), err)
		return
	}
	if !utf8.Valid(content) || bytes.IndexByte(content, 0) >= 0 {
		writeError(w, http.StatusUnsupportedMediaType, errWorkspaceUnsupportedText)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"content": string(content)})
}

func (s *Service) handleDownloadWorkspaceFile(w http.ResponseWriter, r *http.Request) {
	path := strings.TrimSpace(r.URL.Query().Get("path"))
	if path == "" {
		writeError(w, http.StatusBadRequest, errors.New("path is required"))
		return
	}
	root, browseRoot, policy, err := workspaceBrowserContext()
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	fullPath, err := resolveWorkspaceBrowserPath(root, browseRoot, path)
	if err != nil {
		writeError(w, http.StatusForbidden, errors.New("access denied"))
		return
	}
	if policy.targetDenied(fullPath) {
		writeError(w, http.StatusForbidden, errors.New("access denied"))
		return
	}
	info, err := os.Stat(fullPath)
	if err != nil {
		writeError(w, workspaceBrowserStatStatus(err), err)
		return
	}
	if !info.Mode().IsRegular() {
		writeError(w, http.StatusBadRequest, errors.New("path is not a regular file"))
		return
	}
	file, err := fileutil.OpenFileNoSymlink(fullPath, os.O_RDONLY, 0)
	if err != nil {
		writeError(w, workspaceBrowserStatStatus(err), err)
		return
	}
	defer file.Close()
	fileInfo, err := file.Stat()
	if err != nil {
		writeError(w, workspaceBrowserStatStatus(err), err)
		return
	}
	if !fileInfo.Mode().IsRegular() {
		writeError(w, http.StatusBadRequest, errors.New("path is not a regular file"))
		return
	}
	filename := filepath.Base(filepath.FromSlash(strings.ReplaceAll(path, "\\", "/")))
	if filename == "." || filename == string(filepath.Separator) || strings.TrimSpace(filename) == "" {
		filename = "download"
	}
	w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": filename}))
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	http.ServeContent(w, r, filename, fileInfo.ModTime(), file)
}

type workspaceMkdirRequest struct {
	Path string `json:"path"`
	Name string `json:"name"`
}

type workspaceDeleteRequest struct {
	Paths []string `json:"paths"`
}

type workspaceRenameRequest struct {
	Path string `json:"path"`
	Name string `json:"name"`
}

func (s *Service) handleUploadWorkspaceFile(w http.ResponseWriter, r *http.Request) {
	if r.Body == nil || r.Body == http.NoBody {
		writeError(w, http.StatusBadRequest, errors.New("workspace upload request body is required"))
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxWorkspaceUploadRequestBytes)
	if err := r.ParseMultipartForm(8 << 20); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	if r.MultipartForm != nil {
		defer r.MultipartForm.RemoveAll()
	}
	file, header, err := r.FormFile("file")
	if err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	defer file.Close()
	name := strings.TrimSpace(header.Filename)
	if err := validateWorkspaceFileName(name); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}

	root, browseRoot, policy, err := workspaceBrowserContext()
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	parentRel := normalizeWorkspaceBrowserRel(r.FormValue("path"))
	parentLexical, err := workspaceBrowserLexicalPath(root, browseRoot, parentRel)
	if err != nil {
		writeError(w, http.StatusForbidden, errors.New("access denied"))
		return
	}
	parentResolved, err := resolveWorkspaceBrowserPath(root, browseRoot, parentRel)
	if err != nil {
		writeError(w, http.StatusForbidden, errors.New("access denied"))
		return
	}
	if !pathWithinRoot(root, parentLexical) || !pathWithinRoot(root, parentResolved) {
		writeError(w, http.StatusForbidden, errors.New("workspace mutations are limited to the workspace root"))
		return
	}
	if policy.targetDenied(parentLexical) || policy.targetDenied(parentResolved) {
		writeError(w, http.StatusForbidden, errors.New("access denied"))
		return
	}
	info, err := os.Stat(parentLexical)
	if err != nil {
		writeError(w, workspaceBrowserStatStatus(err), err)
		return
	}
	if !info.IsDir() {
		writeError(w, http.StatusBadRequest, errors.New("path is not a directory"))
		return
	}

	targetRel := workspaceBrowserJoinRel(parentRel, name)
	targetLexical := filepath.Join(parentLexical, name)
	if filepath.Dir(targetLexical) != filepath.Clean(parentLexical) {
		writeError(w, http.StatusBadRequest, errors.New("file name must not contain path separators"))
		return
	}
	targetResolved, err := resolveWorkspaceBrowserPath(root, browseRoot, targetRel)
	if err != nil {
		writeError(w, http.StatusForbidden, errors.New("access denied"))
		return
	}
	if !pathWithinRoot(root, targetLexical) || !pathWithinRoot(root, targetResolved) {
		writeError(w, http.StatusForbidden, errors.New("workspace mutations are limited to the workspace root"))
		return
	}
	if policy.targetDenied(targetLexical) || policy.targetDenied(targetResolved) {
		writeError(w, http.StatusForbidden, errors.New("access denied"))
		return
	}
	if _, err := os.Lstat(targetLexical); err == nil {
		writeError(w, http.StatusConflict, errors.New("path already exists"))
		return
	} else if !os.IsNotExist(err) {
		writeError(w, workspaceBrowserStatStatus(err), err)
		return
	}
	if err := s.ensureAuditLogWritable(); err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}

	tmpFile, err := fileutil.CreateTempNoSymlink(parentLexical, ".workspace-upload-*")
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	tmpPath := tmpFile.Name()
	tmpExists := true
	defer func() {
		_ = tmpFile.Close()
		if tmpExists {
			_ = fileutil.RemoveFileNoSymlink(tmpPath)
		}
	}()
	written, err := io.Copy(tmpFile, io.LimitReader(file, maxWorkspaceUploadBytes+1))
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	if written > maxWorkspaceUploadBytes {
		writeError(w, http.StatusRequestEntityTooLarge, fmt.Errorf("workspace upload exceeds %d bytes", maxWorkspaceUploadBytes))
		return
	}
	if err := tmpFile.Sync(); err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	if err := tmpFile.Close(); err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	if err := fileutil.RenamePathNoSymlink(tmpPath, targetLexical); err != nil {
		writeError(w, workspaceMutationStatus(err), err)
		return
	}
	tmpExists = false
	if err := s.appendAuditEvent("web.workspace.upload", map[string]any{
		"path": targetRel,
		"size": written,
	}); err != nil {
		if rollbackErr := fileutil.RenamePathNoSymlink(targetLexical, tmpPath); rollbackErr != nil {
			writeError(w, http.StatusInternalServerError, fmt.Errorf("restore workspace upload after audit error %v: %w", err, rollbackErr))
			return
		}
		tmpExists = true
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{
		"created": true,
		"path":    targetRel,
		"type":    "file",
		"size":    written,
	})
}

func (s *Service) handleRenameWorkspaceFile(w http.ResponseWriter, r *http.Request) {
	var req workspaceRenameRequest
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	name := strings.TrimSpace(req.Name)
	if err := validateWorkspaceFileName(name); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	path := strings.TrimSpace(req.Path)
	if path == "" || path == "." {
		writeError(w, http.StatusBadRequest, errors.New("path is required"))
		return
	}

	root, browseRoot, policy, err := workspaceBrowserContext()
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	sourceLexical, err := workspaceBrowserLexicalPath(root, browseRoot, path)
	if err != nil {
		writeError(w, http.StatusForbidden, errors.New("access denied"))
		return
	}
	sourceResolved, err := resolveWorkspaceBrowserPath(root, browseRoot, path)
	if err != nil {
		writeError(w, http.StatusForbidden, errors.New("access denied"))
		return
	}
	if filepath.Clean(sourceLexical) == filepath.Clean(root) || !pathWithinRoot(root, sourceLexical) || !pathWithinRoot(root, sourceResolved) {
		writeError(w, http.StatusForbidden, errors.New("workspace mutations are limited to the workspace root"))
		return
	}
	if policy.targetDenied(sourceLexical) || policy.targetDenied(sourceResolved) {
		writeError(w, http.StatusForbidden, errors.New("access denied"))
		return
	}
	info, err := os.Lstat(sourceLexical)
	if err != nil {
		writeError(w, workspaceBrowserStatStatus(err), err)
		return
	}
	if info.Mode()&os.ModeSymlink != 0 {
		writeError(w, http.StatusBadRequest, errors.New("refusing to rename symlink path"))
		return
	}
	if !info.Mode().IsRegular() {
		writeError(w, http.StatusBadRequest, errors.New("path is not a regular file"))
		return
	}

	parentLexical := filepath.Dir(sourceLexical)
	if filepath.Base(sourceLexical) == name {
		writeError(w, http.StatusBadRequest, errors.New("new file name must differ from the current name"))
		return
	}
	targetLexical := filepath.Join(parentLexical, name)
	if filepath.Dir(targetLexical) != filepath.Clean(parentLexical) {
		writeError(w, http.StatusBadRequest, errors.New("file name must not contain path separators"))
		return
	}
	targetRel, err := filepath.Rel(root, targetLexical)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	targetRel = filepath.ToSlash(filepath.Clean(targetRel))
	targetResolved, err := resolveWorkspaceBrowserPath(root, browseRoot, targetRel)
	if err != nil {
		writeError(w, http.StatusForbidden, errors.New("access denied"))
		return
	}
	if !pathWithinRoot(root, targetLexical) || !pathWithinRoot(root, targetResolved) {
		writeError(w, http.StatusForbidden, errors.New("workspace mutations are limited to the workspace root"))
		return
	}
	if policy.targetDenied(targetLexical) || policy.targetDenied(targetResolved) {
		writeError(w, http.StatusForbidden, errors.New("access denied"))
		return
	}
	if _, err := os.Lstat(targetLexical); err == nil {
		writeError(w, http.StatusConflict, errors.New("path already exists"))
		return
	} else if !os.IsNotExist(err) {
		writeError(w, workspaceBrowserStatStatus(err), err)
		return
	}
	if err := s.ensureAuditLogWritable(); err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	if err := fileutil.RenamePathNoSymlink(sourceLexical, targetLexical); err != nil {
		writeError(w, workspaceMutationStatus(err), err)
		return
	}
	sourceRel, err := filepath.Rel(root, sourceLexical)
	if err != nil {
		if rollbackErr := fileutil.RenamePathNoSymlink(targetLexical, sourceLexical); rollbackErr != nil {
			writeError(w, http.StatusInternalServerError, errors.Join(err, rollbackErr))
			return
		}
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	sourceRel = filepath.ToSlash(filepath.Clean(sourceRel))
	if err := s.appendAuditEvent("web.workspace.rename", map[string]any{
		"from": sourceRel,
		"to":   targetRel,
	}); err != nil {
		if rollbackErr := fileutil.RenamePathNoSymlink(targetLexical, sourceLexical); rollbackErr != nil {
			writeError(w, http.StatusInternalServerError, fmt.Errorf("restore workspace rename after audit error %v: %w", err, rollbackErr))
			return
		}
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"renamed": true,
		"from":    sourceRel,
		"path":    targetRel,
		"type":    "file",
	})
}

func (s *Service) handleCreateWorkspaceDirectory(w http.ResponseWriter, r *http.Request) {
	var req workspaceMkdirRequest
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	name := strings.TrimSpace(req.Name)
	if err := validateWorkspaceDirectoryName(name); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	root, browseRoot, policy, err := workspaceBrowserContext()
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	parentRel := normalizeWorkspaceBrowserRel(req.Path)
	parentLexical, err := workspaceBrowserLexicalPath(root, browseRoot, parentRel)
	if err != nil {
		writeError(w, http.StatusForbidden, errors.New("access denied"))
		return
	}
	parentResolved, err := resolveWorkspaceBrowserPath(root, browseRoot, parentRel)
	if err != nil {
		writeError(w, http.StatusForbidden, errors.New("access denied"))
		return
	}
	if !pathWithinRoot(root, parentLexical) || !pathWithinRoot(root, parentResolved) {
		writeError(w, http.StatusForbidden, errors.New("workspace mutations are limited to the workspace root"))
		return
	}
	if policy.targetDenied(parentLexical) || policy.targetDenied(parentResolved) {
		writeError(w, http.StatusForbidden, errors.New("access denied"))
		return
	}
	info, err := os.Stat(parentLexical)
	if err != nil {
		writeError(w, workspaceBrowserStatStatus(err), err)
		return
	}
	if !info.IsDir() {
		writeError(w, http.StatusBadRequest, errors.New("path is not a directory"))
		return
	}
	targetRel := workspaceBrowserJoinRel(parentRel, name)
	targetLexical := filepath.Join(parentLexical, name)
	if filepath.Dir(targetLexical) != filepath.Clean(parentLexical) {
		writeError(w, http.StatusBadRequest, errors.New("folder name must not contain path separators"))
		return
	}
	targetResolved, err := resolveWorkspaceBrowserPath(root, browseRoot, targetRel)
	if err != nil {
		writeError(w, http.StatusForbidden, errors.New("access denied"))
		return
	}
	if !pathWithinRoot(root, targetLexical) || !pathWithinRoot(root, targetResolved) {
		writeError(w, http.StatusForbidden, errors.New("workspace mutations are limited to the workspace root"))
		return
	}
	if policy.targetDenied(targetLexical) || policy.targetDenied(targetResolved) {
		writeError(w, http.StatusForbidden, errors.New("access denied"))
		return
	}
	if _, err := os.Lstat(targetLexical); err == nil {
		writeError(w, http.StatusConflict, errors.New("path already exists"))
		return
	} else if !os.IsNotExist(err) {
		writeError(w, workspaceBrowserStatStatus(err), err)
		return
	}
	if err := s.ensureAuditLogWritable(); err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	if err := fileutil.MkdirAllNoSymlink(targetLexical, 0o755); err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	if err := s.appendAuditEvent("web.workspace.mkdir", map[string]any{
		"path": targetRel,
	}); err != nil {
		if rollbackErr := fileutil.RemoveDirAllNoSymlink(targetLexical); rollbackErr != nil {
			writeError(w, http.StatusInternalServerError, fmt.Errorf("remove created workspace folder after audit error %v: %w", err, rollbackErr))
			return
		}
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{
		"created": true,
		"path":    targetRel,
		"type":    "directory",
	})
}

func (s *Service) handleDeleteWorkspacePath(w http.ResponseWriter, r *http.Request) {
	path := strings.TrimSpace(r.URL.Query().Get("path"))
	root, browseRoot, policy, err := workspaceBrowserContext()
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	target, status, err := resolveWorkspaceDeleteTarget(root, browseRoot, policy, path)
	if err != nil {
		writeError(w, status, err)
		return
	}
	if err := s.ensureAuditLogWritable(); err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	tx, err := prepareWorkspaceDeleteTransaction(target.lexicalPath, target.kind)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	if err := s.appendAuditEvent("web.workspace.delete", map[string]any{
		"path": target.rel,
		"type": target.kind,
	}); err != nil {
		if rollbackErr := tx.Rollback(); rollbackErr != nil {
			writeError(w, http.StatusInternalServerError, fmt.Errorf("restore workspace delete after audit error %v: %w", err, rollbackErr))
			return
		}
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	if err := tx.Finalize(); err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"deleted": true,
		"path":    target.rel,
		"type":    target.kind,
	})
}

func (s *Service) handleDeleteWorkspacePaths(w http.ResponseWriter, r *http.Request) {
	var req workspaceDeleteRequest
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	root, browseRoot, policy, err := workspaceBrowserContext()
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	targets, status, err := resolveWorkspaceDeleteTargets(root, browseRoot, policy, req.Paths)
	if err != nil {
		writeError(w, status, err)
		return
	}
	if err := s.ensureAuditLogWritable(); err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	txs := make([]*workspaceDeleteTransaction, 0, len(targets))
	for _, target := range targets {
		tx, err := prepareWorkspaceDeleteTransaction(target.lexicalPath, target.kind)
		if err != nil {
			if rollbackErr := rollbackWorkspaceDeleteTransactions(txs); rollbackErr != nil {
				writeError(w, http.StatusInternalServerError, errors.Join(err, fmt.Errorf("restore workspace batch delete after transaction error: %w", rollbackErr)))
				return
			}
			writeError(w, http.StatusInternalServerError, err)
			return
		}
		txs = append(txs, tx)
	}
	auditEvents := make([]pendingWebAuditEvent, 0, len(targets))
	for _, target := range targets {
		auditEvents = append(auditEvents, pendingWebAuditEvent{
			eventType: "web.workspace.delete",
			data: map[string]any{
				"path":  target.rel,
				"type":  target.kind,
				"batch": true,
			},
		})
	}
	if err := s.appendAuditEvents(auditEvents...); err != nil {
		if rollbackErr := rollbackWorkspaceDeleteTransactions(txs); rollbackErr != nil {
			writeError(w, http.StatusInternalServerError, fmt.Errorf("restore workspace batch delete after audit error %v: %w", err, rollbackErr))
			return
		}
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	for _, tx := range txs {
		if err := tx.Finalize(); err != nil {
			writeError(w, http.StatusInternalServerError, err)
			return
		}
	}
	items := make([]map[string]any, 0, len(targets))
	for _, target := range targets {
		items = append(items, map[string]any{
			"path": target.rel,
			"type": target.kind,
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"deleted": true,
		"count":   len(items),
		"items":   items,
	})
}

type workspaceDeleteTarget struct {
	rel         string
	lexicalPath string
	kind        string
}

func resolveWorkspaceDeleteTargets(root, browseRoot string, policy *webFileBrowserReadPolicy, paths []string) ([]workspaceDeleteTarget, int, error) {
	if len(paths) == 0 {
		return nil, http.StatusBadRequest, errors.New("paths are required")
	}
	targets := make([]workspaceDeleteTarget, 0, len(paths))
	seen := map[string]struct{}{}
	for _, path := range paths {
		target, status, err := resolveWorkspaceDeleteTarget(root, browseRoot, policy, path)
		if err != nil {
			return nil, status, err
		}
		if _, ok := seen[target.rel]; ok {
			continue
		}
		seen[target.rel] = struct{}{}
		targets = append(targets, target)
	}
	targets = collapseNestedWorkspaceDeleteTargets(targets)
	if len(targets) == 0 {
		return nil, http.StatusBadRequest, errors.New("paths are required")
	}
	sort.SliceStable(targets, func(i, j int) bool {
		depthI := strings.Count(targets[i].rel, "/")
		depthJ := strings.Count(targets[j].rel, "/")
		if depthI != depthJ {
			return depthI > depthJ
		}
		return targets[i].rel < targets[j].rel
	})
	return targets, http.StatusOK, nil
}

func resolveWorkspaceDeleteTarget(root, browseRoot string, policy *webFileBrowserReadPolicy, requestedPath string) (workspaceDeleteTarget, int, error) {
	path := strings.TrimSpace(requestedPath)
	if path == "" || path == "." {
		return workspaceDeleteTarget{}, http.StatusBadRequest, errors.New("path is required")
	}
	lexicalPath, err := workspaceBrowserLexicalPath(root, browseRoot, path)
	if err != nil {
		return workspaceDeleteTarget{}, http.StatusForbidden, errors.New("access denied")
	}
	resolvedPath, err := resolveWorkspaceBrowserPath(root, browseRoot, path)
	if err != nil {
		return workspaceDeleteTarget{}, http.StatusForbidden, errors.New("access denied")
	}
	if filepath.Clean(lexicalPath) == filepath.Clean(root) || !pathWithinRoot(root, lexicalPath) || !pathWithinRoot(root, resolvedPath) {
		return workspaceDeleteTarget{}, http.StatusForbidden, errors.New("workspace mutations are limited to the workspace root")
	}
	if policy.targetDenied(lexicalPath) || policy.targetDenied(resolvedPath) {
		return workspaceDeleteTarget{}, http.StatusForbidden, errors.New("access denied")
	}
	info, err := os.Lstat(lexicalPath)
	if err != nil {
		return workspaceDeleteTarget{}, workspaceBrowserStatStatus(err), err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return workspaceDeleteTarget{}, http.StatusBadRequest, errors.New("refusing to delete symlink path")
	}
	kind := ""
	switch {
	case info.IsDir():
		kind = "directory"
	case info.Mode().IsRegular():
		kind = "file"
	default:
		return workspaceDeleteTarget{}, http.StatusBadRequest, errors.New("path is not a regular file or directory")
	}
	rel, err := filepath.Rel(root, lexicalPath)
	if err != nil {
		return workspaceDeleteTarget{}, http.StatusInternalServerError, err
	}
	rel = filepath.ToSlash(filepath.Clean(rel))
	if rel == "." {
		return workspaceDeleteTarget{}, http.StatusForbidden, errors.New("workspace root cannot be deleted")
	}
	if kind == "directory" {
		if err := ensureWorkspaceDeleteTreeAllowed(root, browseRoot, lexicalPath, policy); err != nil {
			if errors.Is(err, errWorkspaceDeleteDenied) {
				return workspaceDeleteTarget{}, http.StatusForbidden, err
			}
			return workspaceDeleteTarget{}, workspaceBrowserStatStatus(err), err
		}
	}
	return workspaceDeleteTarget{
		rel:         rel,
		lexicalPath: filepath.Clean(lexicalPath),
		kind:        kind,
	}, http.StatusOK, nil
}

func collapseNestedWorkspaceDeleteTargets(targets []workspaceDeleteTarget) []workspaceDeleteTarget {
	if len(targets) < 2 {
		return targets
	}
	collapsed := make([]workspaceDeleteTarget, 0, len(targets))
	for i, target := range targets {
		covered := false
		for j, parent := range targets {
			if i == j || parent.kind != "directory" {
				continue
			}
			if workspaceDeleteRelContains(parent.rel, target.rel) && parent.rel != target.rel {
				covered = true
				break
			}
		}
		if !covered {
			collapsed = append(collapsed, target)
		}
	}
	return collapsed
}

func workspaceDeleteRelContains(parent, child string) bool {
	parent = strings.Trim(strings.ReplaceAll(parent, "\\", "/"), "/")
	child = strings.Trim(strings.ReplaceAll(child, "\\", "/"), "/")
	return parent != "" && (child == parent || strings.HasPrefix(child, parent+"/"))
}

func rollbackWorkspaceDeleteTransactions(txs []*workspaceDeleteTransaction) error {
	var joined error
	for i := len(txs) - 1; i >= 0; i-- {
		if err := txs[i].Rollback(); err != nil {
			joined = errors.Join(joined, err)
		}
	}
	return joined
}

type workspaceDeleteTransaction struct {
	targetPath string
	backupPath string
	kind       string
}

func prepareWorkspaceDeleteTransaction(targetPath, kind string) (*workspaceDeleteTransaction, error) {
	parent := filepath.Dir(targetPath)
	base := sanitizeDirName(filepath.Base(targetPath))
	if strings.TrimSpace(base) == "" {
		base = "workspace-item"
	}
	backupPath, err := fileutil.MkdirTempNoSymlink(parent, "."+base+".delete-*")
	if err != nil {
		return nil, err
	}
	if err := fileutil.RemoveDirAllNoSymlink(backupPath); err != nil {
		return nil, err
	}
	if err := fileutil.RenamePathNoSymlink(targetPath, backupPath); err != nil {
		return nil, err
	}
	return &workspaceDeleteTransaction{
		targetPath: filepath.Clean(targetPath),
		backupPath: filepath.Clean(backupPath),
		kind:       kind,
	}, nil
}

func (tx *workspaceDeleteTransaction) Finalize() error {
	if tx == nil || tx.backupPath == "" {
		return nil
	}
	var err error
	if tx.kind == "directory" {
		err = fileutil.RemoveDirAllNoSymlink(tx.backupPath)
	} else {
		err = fileutil.RemoveFileNoSymlink(tx.backupPath)
	}
	if err != nil {
		return err
	}
	tx.backupPath = ""
	return nil
}

func (tx *workspaceDeleteTransaction) Rollback() error {
	if tx == nil || tx.backupPath == "" {
		return nil
	}
	if err := fileutil.RenamePathNoSymlink(tx.backupPath, tx.targetPath); err != nil {
		return err
	}
	tx.backupPath = ""
	return nil
}

func ensureWorkspaceDeleteTreeAllowed(root, browseRoot, target string, policy *webFileBrowserReadPolicy) error {
	target = filepath.Clean(target)
	return filepath.WalkDir(target, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if entry == nil || filepath.Clean(path) == target {
			return nil
		}
		if webFileBrowserPathDenied(root, path) || policy.targetDenied(path) {
			return errWorkspaceDeleteDenied
		}
		resolved, err := tools.ResolveWorkspacePath(browseRoot, path)
		if err != nil {
			return errWorkspaceDeleteDenied
		}
		if policy.targetDenied(resolved) {
			return errWorkspaceDeleteDenied
		}
		return nil
	})
}

func workspaceBrowserContext() (string, string, *webFileBrowserReadPolicy, error) {
	root, err := currentServerWorkspaceRoot()
	if err != nil {
		return "", "", nil, err
	}
	browseRoot, err := currentServerBrowseRoot()
	if err != nil {
		return "", "", nil, err
	}
	return root, browseRoot, newWebFileBrowserReadPolicy(root, browseRoot), nil
}

var errWorkspaceUnsupportedText = errors.New("preview supports UTF-8 text only; download this file to view its original bytes")

// workspaceTextPage uses the range reader's three-byte lookahead to finish a rune.
// The read_file tool keeps its stricter output budget and explicit adjusted-start contract.
func workspaceTextPage(data []byte, limit int64) ([]byte, error) {
	end := 0
	for int64(end) < limit && end < len(data) {
		r, size := utf8.DecodeRune(data[end:])
		if (r == utf8.RuneError && size == 1) || r == 0 {
			return nil, errWorkspaceUnsupportedText
		}
		end += size
	}
	return data[:end], nil
}

type workspaceFilePageResponse struct {
	Content    string `json:"content"`
	Offset     int64  `json:"offset"`
	Limit      int64  `json:"limit"`
	Size       int64  `json:"size"`
	Truncated  bool   `json:"truncated"`
	NextOffset int64  `json:"next_offset"`
	EOF        bool   `json:"eof"`
}

func parseWorkspaceFileReadPage(r *http.Request) (bool, int64, int64, error) {
	query := r.URL.Query()
	offsetRaw := strings.TrimSpace(query.Get("offset"))
	limitRaw := strings.TrimSpace(query.Get("limit"))
	if offsetRaw == "" && limitRaw == "" {
		return false, 0, 0, nil
	}
	offset := int64(0)
	if offsetRaw != "" {
		parsed, err := strconv.ParseInt(offsetRaw, 10, 64)
		if err != nil || parsed < 0 {
			return true, 0, 0, errors.New("offset must be a non-negative integer")
		}
		offset = parsed
	}
	limit := int64(workspaceFilePreviewDefaultSize)
	if limitRaw != "" {
		parsed, err := strconv.ParseInt(limitRaw, 10, 64)
		if err != nil || parsed <= 0 {
			return true, 0, 0, errors.New("limit must be a positive integer")
		}
		limit = parsed
	}
	if limit > workspaceFilePreviewMaxSize {
		limit = workspaceFilePreviewMaxSize
	}
	return true, offset, limit, nil
}

func workspaceBrowserStatStatus(err error) int {
	switch {
	case os.IsNotExist(err):
		return http.StatusNotFound
	case os.IsPermission(err):
		return http.StatusForbidden
	default:
		return http.StatusInternalServerError
	}
}

func workspaceMutationStatus(err error) int {
	switch {
	case os.IsNotExist(err):
		return http.StatusNotFound
	case os.IsExist(err), strings.Contains(strings.ToLower(err.Error()), "existing path"):
		return http.StatusConflict
	case os.IsPermission(err):
		return http.StatusForbidden
	default:
		return http.StatusInternalServerError
	}
}

func currentServerWorkspaceRoot() (string, error) {
	cwd, err := procutil.Getwd()
	if err != nil {
		return "", err
	}
	root := filepath.Join(cwd, "workspace")
	if info, err := os.Lstat(root); err == nil {
		if info.Mode()&os.ModeSymlink != 0 {
			return "", fmt.Errorf("default workspace must not be a symlink: %s", root)
		}
		if !info.IsDir() {
			return "", fmt.Errorf("default workspace path is not a directory: %s", root)
		}
	} else if os.IsNotExist(err) {
		if err := fileutil.MkdirAllNoSymlink(root, 0o700); err != nil {
			return "", err
		}
	} else {
		return "", err
	}
	return tools.ResolveWorkspacePath(root, ".")
}

func currentServerBrowseRoot() (string, error) {
	cwd, err := procutil.Getwd()
	if err != nil {
		return "", err
	}
	return tools.ResolveWorkspacePath(cwd, ".")
}

func resolveWorkspaceBrowserPath(workspaceRoot, browseRoot, requestedPath string) (string, error) {
	workspaceRel, err := filepath.Rel(browseRoot, workspaceRoot)
	if err != nil {
		return "", err
	}
	lexicalPath := filepath.Join(workspaceRel, requestedPath)
	if webFileBrowserPathDenied(browseRoot, filepath.Join(browseRoot, lexicalPath)) {
		return "", errors.New("path denied")
	}
	return tools.ResolveWorkspacePath(browseRoot, lexicalPath)
}

func workspaceBrowserLexicalPath(workspaceRoot, browseRoot, requestedPath string) (string, error) {
	workspaceRel, err := filepath.Rel(browseRoot, workspaceRoot)
	if err != nil {
		return "", err
	}
	lexicalPath := filepath.Join(workspaceRel, requestedPath)
	target := filepath.Clean(filepath.Join(browseRoot, lexicalPath))
	if !pathWithinRoot(browseRoot, target) {
		return "", errors.New("path escapes browse root")
	}
	if webFileBrowserPathDenied(browseRoot, target) {
		return "", errors.New("path denied")
	}
	return target, nil
}

func normalizeWorkspaceBrowserRel(path string) string {
	normalized := strings.TrimSpace(strings.ReplaceAll(path, "\\", "/"))
	normalized = strings.Trim(normalized, "/")
	if normalized == "" || normalized == "." {
		return "."
	}
	return filepath.FromSlash(normalized)
}

func workspaceBrowserJoinRel(parentRel, name string) string {
	parentRel = normalizeWorkspaceBrowserRel(parentRel)
	if parentRel == "." || parentRel == "" {
		return filepath.ToSlash(filepath.Clean(name))
	}
	return filepath.ToSlash(filepath.Clean(filepath.Join(parentRel, name)))
}

func validateWorkspaceDirectoryName(name string) error {
	name = strings.TrimSpace(name)
	if name == "" {
		return errors.New("folder name is required (field: name)")
	}
	if name == "." || name == ".." {
		return errors.New("folder name is invalid")
	}
	if strings.ContainsAny(name, `/\`) || filepath.Base(name) != name {
		return errors.New("folder name must not contain path separators")
	}
	if webFileBrowserNameDenied(name) {
		return errors.New("folder name is not allowed")
	}
	return nil
}

func validateWorkspaceFileName(name string) error {
	name = strings.TrimSpace(name)
	if name == "" {
		return errors.New("file name is required")
	}
	if name == "." || name == ".." {
		return errors.New("file name is invalid")
	}
	if strings.ContainsAny(name, `/\`) || filepath.Base(name) != name {
		return errors.New("file name must not contain path separators")
	}
	if webFileBrowserNameDenied(name) {
		return errors.New("file name is not allowed")
	}
	return nil
}

func (s *Service) handleGetConfig(w http.ResponseWriter, r *http.Request) {
	cfg, err := s.configSnapshot()
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	provs := map[string]any{}
	for name, p := range cfg.Providers {
		effectiveAPIProvider, _ := config.EffectiveAPIProvider(name, p)
		provs[name] = map[string]any{
			"source":                          cfg.ProviderSource(name),
			"api_provider":                    strings.TrimSpace(p.APIProvider),
			"effective_api_provider":          effectiveAPIProvider,
			"api_key_env":                     strings.TrimSpace(p.APIKeyEnv),
			"base_url":                        p.BaseURL,
			"model":                           p.Model,
			"context_window_tokens":           p.ContextWindowTokens,
			"effective_context_window_tokens": config.ResolveContextWindowTokens(p.Model, p.ContextWindowTokens),
			"has_key":                         cfg.APIKey(name) != "",
			"timeout_sec":                     p.TimeoutSec,
			"request_timeout_sec":             p.RequestTimeoutSec,
			"stream_idle_timeout_ms":          p.StreamIdleTimeoutMS,
			"retry": map[string]any{
				"max_attempts":    p.Retry.MaxAttempts,
				"base_delay_ms":   p.Retry.BaseDelayMS,
				"retry_429":       p.Retry.Retry429,
				"retry_5xx":       p.Retry.Retry5xx,
				"retry_transport": p.Retry.RetryTransport,
			},
			"anthropic_version":       strings.TrimSpace(p.AnthropicVersion),
			"wire_api":                strings.TrimSpace(p.WireAPI),
			"prompt_cache":            p.PromptCache,
			"store":                   p.Store,
			"send_metadata":           p.SendMetadata,
			"reasoning_mode":          providerReasoningMode(name, p),
			"reasoning_modes":         providerReasoningModes(name, p),
			"reasoning_summary":       providerReasoningSummary(p),
			"reasoning_summary_modes": providerReasoningSummaryModes(name, p),
			"reasoning_effort":        strings.TrimSpace(p.ReasoningEffort),
			"output_config_effort":    strings.TrimSpace(p.OutputConfigEffort),
			"thinking_budget":         p.ThinkingBudget,
			"thinking_mode":           config.NormalizeThinkingMode(p.ThinkingMode),
			"thinking_display":        config.NormalizeThinkingDisplay(p.ThinkingDisplay),
			"include_thoughts":        p.IncludeThoughts,
			"max_output_tokens":       p.MaxOutputTokens,
		}
	}
	childBudgetCheckpointMS := cfg.Runtime.ChildBudget.ActiveRuntimeCheckpointMS
	if childBudgetCheckpointMS <= 0 {
		childBudgetCheckpointMS = config.DefaultChildBudgetActiveRuntimeCheckpointMS
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"default_provider":        cfg.DefaultProvider,
		"guardrails_mode":         cfg.Runtime.GuardrailsMode,
		"max_turns_soft":          cfg.Runtime.MaxTurnsSoft,
		"max_turns_hard":          cfg.Runtime.MaxTurnsHard,
		"disable_hard_turn_limit": cfg.Runtime.MaxTurnsHard <= 0,
		"browser":                 tools.BrowserSettings(cfg),
		"child_budget": map[string]any{
			"disabled":                     cfg.Runtime.ChildBudget.MaxActiveRuntimeSec <= 0 && cfg.Runtime.ChildBudget.MaxElapsedSec <= 0 && cfg.Runtime.ChildBudget.MaxTurnsPerAttempt <= 0,
			"max_active_runtime_sec":       cfg.Runtime.ChildBudget.MaxActiveRuntimeSec,
			"max_elapsed_sec":              cfg.Runtime.ChildBudget.MaxElapsedSec,
			"max_turns_per_attempt":        cfg.Runtime.ChildBudget.MaxTurnsPerAttempt,
			"active_runtime_checkpoint_ms": childBudgetCheckpointMS,
		},
		"providers":      provs,
		"role_providers": roleProviderOverridesResponse(cfg),
	})
}

func (s *Service) handleUpdateConfig(w http.ResponseWriter, r *http.Request) {
	var req UpdateConfigRequest
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	if !configRequestHasSettingsMutation(req) {
		writeError(w, http.StatusBadRequest, errors.New("settings update must include at least one field"))
		return
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	beforeCfg := s.cfg
	updatedCfg, err := config.Clone(s.cfg)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	filePatch := config.FilePatch{
		DefaultProviderBefore: beforeCfg.DefaultProvider,
	}
	providerName := strings.TrimSpace(req.Provider)
	providerScopedUpdate := configRequestHasProviderScopedFields(req)
	if providerName != "" {
		if _, ok := updatedCfg.Providers[providerName]; !ok {
			writeError(w, http.StatusBadRequest, newWebError(
				errorCodeUnknownProvider,
				"unknown provider",
				"provider "+providerName+" is not configured",
				"choose one of the configured providers before saving settings",
			))
			return
		}
		updatedCfg.DefaultProvider = providerName
		dp := providerName
		filePatch.DefaultProvider = &dp
	} else if providerScopedUpdate {
		providerName = strings.TrimSpace(updatedCfg.DefaultProvider)
		if _, ok := updatedCfg.Providers[providerName]; !ok {
			writeError(w, http.StatusBadRequest, newWebError(
				errorCodeUnknownProvider,
				"unknown provider",
				"provider "+providerName+" is not configured",
				"choose one of the configured providers before saving settings",
			))
			return
		}
	}
	if strings.TrimSpace(req.GuardrailsMode) != "" {
		guardrailsMode, err := webGuardrailsMode(req.GuardrailsMode)
		if err != nil {
			writeError(w, http.StatusBadRequest, err)
			return
		}
		updatedCfg.Runtime.GuardrailsMode = guardrailsMode
		gm := guardrailsMode
		filePatch.Runtime.GuardrailsModeBefore = beforeCfg.Runtime.GuardrailsMode
		filePatch.Runtime.GuardrailsMode = &gm
	}
	if req.DisableHardTurnLimit {
		updatedCfg.Runtime.MaxTurnsHard = -1
		hard := -1
		filePatch.Runtime.MaxTurnsHardBefore = beforeCfg.Runtime.MaxTurnsHard
		filePatch.Runtime.MaxTurnsHard = &hard
	} else if req.MaxTurnsHard != nil {
		if *req.MaxTurnsHard <= 0 {
			writeError(w, http.StatusBadRequest, errors.New("max_turns_hard must be positive unless hard turn limit is disabled"))
			return
		}
		updatedCfg.Runtime.MaxTurnsHard = *req.MaxTurnsHard
		hard := *req.MaxTurnsHard
		filePatch.Runtime.MaxTurnsHardBefore = beforeCfg.Runtime.MaxTurnsHard
		filePatch.Runtime.MaxTurnsHard = &hard
	}
	if req.MaxTurnsSoft != nil {
		if *req.MaxTurnsSoft <= 0 {
			writeError(w, http.StatusBadRequest, errors.New("max_turns_soft must be positive"))
			return
		}
		updatedCfg.Runtime.MaxTurnsSoft = *req.MaxTurnsSoft
		soft := *req.MaxTurnsSoft
		filePatch.Runtime.MaxTurnsSoftBefore = beforeCfg.Runtime.MaxTurnsSoft
		filePatch.Runtime.MaxTurnsSoft = &soft
	}
	if req.ChildBudget != nil {
		childBudget := *req.ChildBudget
		if childBudget.MaxActiveRuntimeSec < 0 {
			writeError(w, http.StatusBadRequest, errors.New("child_budget.max_active_runtime_sec must be non-negative"))
			return
		}
		if childBudget.MaxElapsedSec < 0 {
			writeError(w, http.StatusBadRequest, errors.New("child_budget.max_elapsed_sec must be non-negative"))
			return
		}
		if childBudget.MaxTurnsPerAttempt < 0 {
			writeError(w, http.StatusBadRequest, errors.New("child_budget.max_turns_per_attempt must be non-negative"))
			return
		}
		if childBudget.MaxWallClockSec < 0 {
			writeError(w, http.StatusBadRequest, errors.New("child_budget.max_wall_clock_sec must be non-negative"))
			return
		}
		if childBudget.MaxTurns < 0 {
			writeError(w, http.StatusBadRequest, errors.New("child_budget.max_turns must be non-negative"))
			return
		}
		checkpointMS := updatedCfg.Runtime.ChildBudget.ActiveRuntimeCheckpointMS
		if checkpointMS <= 0 {
			checkpointMS = config.DefaultChildBudgetActiveRuntimeCheckpointMS
		}
		if childBudget.ActiveRuntimeCheckpointMS != nil {
			checkpointMS = *childBudget.ActiveRuntimeCheckpointMS
			if checkpointMS < config.MinChildBudgetActiveRuntimeCheckpointMS || checkpointMS > config.MaxChildBudgetActiveRuntimeCheckpointMS {
				writeError(w, http.StatusBadRequest, fmt.Errorf("child_budget.active_runtime_checkpoint_ms must be between %d and %d", config.MinChildBudgetActiveRuntimeCheckpointMS, config.MaxChildBudgetActiveRuntimeCheckpointMS))
				return
			}
		}
		if childBudget.MaxActiveRuntimeSec > 0 && childBudget.MaxWallClockSec > 0 && childBudget.MaxActiveRuntimeSec != childBudget.MaxWallClockSec {
			writeError(w, http.StatusBadRequest, errors.New("child_budget.max_active_runtime_sec conflicts with legacy max_wall_clock_sec"))
			return
		}
		if childBudget.MaxTurnsPerAttempt > 0 && childBudget.MaxTurns > 0 && childBudget.MaxTurnsPerAttempt != childBudget.MaxTurns {
			writeError(w, http.StatusBadRequest, errors.New("child_budget.max_turns_per_attempt conflicts with legacy max_turns"))
			return
		}
		maxActiveRuntimeSec := childBudget.MaxActiveRuntimeSec
		if maxActiveRuntimeSec <= 0 && childBudget.MaxWallClockSec > 0 {
			maxActiveRuntimeSec = childBudget.MaxWallClockSec
		}
		maxTurnsPerAttempt := childBudget.MaxTurnsPerAttempt
		if maxTurnsPerAttempt <= 0 && childBudget.MaxTurns > 0 {
			maxTurnsPerAttempt = childBudget.MaxTurns
		}
		if childBudget.Disabled {
			updatedCfg.Runtime.ChildBudget = config.ChildBudgetConfig{ActiveRuntimeCheckpointMS: checkpointMS}
		} else {
			if maxActiveRuntimeSec == 0 && childBudget.MaxElapsedSec == 0 && maxTurnsPerAttempt == 0 {
				writeError(w, http.StatusBadRequest, errors.New("enabled child_budget requires max_active_runtime_sec, max_elapsed_sec, or max_turns_per_attempt to be positive"))
				return
			}
			updatedCfg.Runtime.ChildBudget = config.ChildBudgetConfig{
				MaxActiveRuntimeSec:       maxActiveRuntimeSec,
				MaxElapsedSec:             childBudget.MaxElapsedSec,
				MaxTurnsPerAttempt:        maxTurnsPerAttempt,
				ActiveRuntimeCheckpointMS: checkpointMS,
			}
		}
		filePatch.Runtime.ChildBudget = &config.ChildBudgetPatch{
			Before: beforeCfg.Runtime.ChildBudget,
			After:  updatedCfg.Runtime.ChildBudget,
		}
	}

	cwd, err := procutil.Getwd()
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}

	var apiKeyAudit map[string]any
	var apiKeyUpdate *webAPIKeyUpdate
	var beforeProvider config.Provider
	var afterProvider config.Provider
	if providerName != "" {
		beforeProvider = beforeCfg.Providers[providerName]
		beforeFamily := providerReasoningFamily(providerName, beforeProvider)
		beforeReasoningMode := providerReasoningMode(providerName, beforeProvider)
		beforeAdaptive := config.AnthropicThinkingModeForLevel(beforeProvider, beforeProvider.Model) == config.ThinkingModeAdaptive
		p := updatedCfg.Providers[providerName]
		if req.BaseURL != nil {
			p.BaseURL = strings.TrimSpace(*req.BaseURL)
		}
		if req.Model != nil {
			p.Model = strings.TrimSpace(*req.Model)
		}
		if req.ContextWindowTokens != nil {
			if *req.ContextWindowTokens <= 0 {
				writeError(w, http.StatusBadRequest, errors.New("context_window_tokens must be positive; omit the field to keep or use the adapter default"))
				return
			}
			p.ContextWindowTokens = *req.ContextWindowTokens
		}
		if req.APIProvider != nil {
			p.APIProvider = strings.TrimSpace(*req.APIProvider)
		}
		afterFamily := providerReasoningFamily(providerName, p)
		afterAdaptive := config.AnthropicThinkingModeForLevel(p, p.Model) == config.ThinkingModeAdaptive
		reasoningModeChanged := false
		if req.ReasoningMode != nil {
			reqMode := strings.TrimSpace(*req.ReasoningMode)
			reasoningModeChanged = reqMode != "" &&
				(!strings.EqualFold(reqMode, beforeReasoningMode) ||
					afterFamily != beforeFamily ||
					beforeAdaptive != afterAdaptive ||
					(strings.EqualFold(reqMode, "off") && strings.TrimSpace(p.OutputConfigEffort) != ""))
			if reasoningModeChanged {
				if err := applyProviderReasoningMode(providerName, &p, reqMode); err != nil {
					writeError(w, http.StatusBadRequest, err)
					return
				}
			}
		}
		if req.ReasoningSummary != nil && strings.TrimSpace(*req.ReasoningSummary) != "" {
			if err := applyProviderReasoningSummary(providerName, &p, *req.ReasoningSummary); err != nil {
				writeError(w, http.StatusBadRequest, err)
				return
			}
		}
		normalizeProviderReasoningFields(providerName, &p)
		if err := config.ValidateProviderProfileOptions(providerName, p, req.Model != nil, req.BaseURL != nil); err != nil {
			writeError(w, http.StatusBadRequest, err)
			return
		}
		if req.APIKey != nil && *req.APIKey != "" && *req.APIKey != maskedAPIKey {
			envPath := config.DefaultEnvFilePath(cwd)
			apiKeyUpdate = &webAPIKeyUpdate{
				envKey:  p.APIKeyEnv,
				envFile: envPath,
				value:   *req.APIKey,
			}
			apiKeyAudit = map[string]any{
				"provider": providerName,
				"env_key":  p.APIKeyEnv,
				"env_file": envPath,
			}
		}
		afterProvider = p
		updatedCfg.Providers[providerName] = p
		filePatch.ProviderName = providerName
		filePatch.ProviderBefore = beforeProvider
		filePatch.ProviderAfter = afterProvider
		filePatch.ProviderFields = config.ProviderFieldMask{
			APIProvider:         req.APIProvider != nil,
			BaseURL:             req.BaseURL != nil,
			Model:               req.Model != nil,
			ContextWindowTokens: req.ContextWindowTokens != nil,
			ReasoningMode:       reasoningModeChanged,
			ReasoningSummary:    req.ReasoningSummary != nil && strings.TrimSpace(*req.ReasoningSummary) != "",
		}
	}
	if req.RoleProviders != nil {
		roleProviders, err := roleProvidersFromRequest(updatedCfg, req.RoleProviders)
		if err != nil {
			writeError(w, http.StatusBadRequest, err)
			return
		}
		updatedCfg.RoleProviders = roleProviders
		if len(req.RoleProviders) > 0 {
			filePatch.RoleProviders = make(map[string]config.RoleProviderPatch, len(req.RoleProviders))
			for rawRole := range req.RoleProviders {
				role := strings.ToLower(strings.TrimSpace(rawRole))
				filePatch.RoleProviders[role] = config.RoleProviderPatch{
					Before: beforeCfg.RoleProviderOverride(role),
					After:  updatedCfg.RoleProviderOverride(role),
				}
			}
		}
	}

	configPath := s.configPath
	if strings.TrimSpace(configPath) == "" {
		configPath = config.PersistPath("", cwd)
	}
	if err := preflightWebConfigAuditTarget(configPath, webAuditLogPath(s.store.Root())); err != nil {
		writeError(w, webSettingsPreflightStatus(err), err)
		return
	}
	if apiKeyUpdate != nil {
		if err := preflightWebAPIKeyUpdate(*apiKeyUpdate); err != nil {
			writeError(w, webSettingsPreflightStatus(err), err)
			return
		}
		if err := preflightWebAPIKeyConfigTarget(configPath, apiKeyUpdate.envFile); err != nil {
			writeError(w, webSettingsPreflightStatus(err), err)
			return
		}
		if err := preflightWebAPIKeyAuditTarget(apiKeyUpdate.envFile, webAuditLogPath(s.store.Root())); err != nil {
			writeError(w, webSettingsPreflightStatus(err), err)
			return
		}
	}
	if err := s.ensureAuditLogWritable(); err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	configSnapshot, err := snapshotWebConfigFile(configPath)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	if providerName != "" && (!configSnapshot.exists || beforeCfg.ProviderSource(providerName) == config.ProviderSourceFile || !config.ProvidersEqual(beforeProvider, afterProvider)) {
		updatedCfg.MarkProviderDeclared(providerName)
	}
	var envSnapshot webConfigFileSnapshot
	var previousEnvValue string
	var previousEnvExists bool
	if apiKeyUpdate != nil {
		envSnapshot, err = snapshotWebConfigFile(apiKeyUpdate.envFile)
		if err != nil {
			writeError(w, http.StatusInternalServerError, err)
			return
		}
		previousEnvValue, previousEnvExists = os.LookupEnv(apiKeyUpdate.envKey)
	}
	if err := config.PatchFile(configPath, updatedCfg, filePatch); err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	if apiKeyUpdate != nil {
		if err := config.UpsertEnvFile(apiKeyUpdate.envFile, apiKeyUpdate.envKey, apiKeyUpdate.value); err != nil {
			if restoreErr := restoreWebConfigFile(configPath, configSnapshot); restoreErr != nil {
				writeError(w, http.StatusInternalServerError, fmt.Errorf("restore config after API key write error %v: %w", err, restoreErr))
				return
			}
			writeError(w, http.StatusInternalServerError, err)
			return
		}
		if err := s.setProcessEnv(apiKeyUpdate.envKey, apiKeyUpdate.value); err != nil {
			if restoreErr := restoreWebSettingsMutation(configPath, configSnapshot, apiKeyUpdate, envSnapshot, previousEnvValue, previousEnvExists, s.setProcessEnv, s.unsetProcessEnv); restoreErr != nil {
				writeError(w, http.StatusInternalServerError, fmt.Errorf("restore settings after process API key env error %v: %w", err, restoreErr))
				return
			}
			writeError(w, http.StatusInternalServerError, err)
			return
		}
	}
	auditEvents := []pendingWebAuditEvent{{
		eventType: "web.config.write",
		data:      configAuditData(updatedCfg, configPath),
	}}
	if apiKeyAudit != nil {
		auditEvents = append(auditEvents, pendingWebAuditEvent{
			eventType: "web.config.api_key_write",
			data:      apiKeyAudit,
		})
	}
	if err := s.appendAuditEvents(auditEvents...); err != nil {
		if restoreErr := restoreWebSettingsMutation(configPath, configSnapshot, apiKeyUpdate, envSnapshot, previousEnvValue, previousEnvExists, s.setProcessEnv, s.unsetProcessEnv); restoreErr != nil {
			writeError(w, http.StatusInternalServerError, fmt.Errorf("restore settings after audit error %v: %w", err, restoreErr))
			return
		}
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	s.cfg = updatedCfg
	s.workers.UpdateConfig(updatedCfg)

	writeJSON(w, http.StatusOK, map[string]bool{"success": true})
}

func configAuditData(updatedCfg *config.Config, configPath string) map[string]any {
	return map[string]any{
		"provider":                        updatedCfg.DefaultProvider,
		"config_path":                     configPath,
		"guardrails_mode":                 updatedCfg.Runtime.GuardrailsMode,
		"max_turns_soft":                  updatedCfg.Runtime.MaxTurnsSoft,
		"max_turns_hard":                  updatedCfg.Runtime.MaxTurnsHard,
		"hard_turn_limit_active":          updatedCfg.Runtime.MaxTurnsHard > 0,
		"child_budget_active":             updatedCfg.Runtime.ChildBudget.MaxActiveRuntimeSec > 0 || updatedCfg.Runtime.ChildBudget.MaxElapsedSec > 0 || updatedCfg.Runtime.ChildBudget.MaxTurnsPerAttempt > 0,
		"child_budget_active_runtime_sec": updatedCfg.Runtime.ChildBudget.MaxActiveRuntimeSec,
		"child_budget_elapsed_sec":        updatedCfg.Runtime.ChildBudget.MaxElapsedSec,
		"child_budget_turns_per_attempt":  updatedCfg.Runtime.ChildBudget.MaxTurnsPerAttempt,
		"child_budget_checkpoint_ms":      updatedCfg.Runtime.ChildBudget.ActiveRuntimeCheckpointMS,
		"api_provider":                    updatedCfg.Providers[updatedCfg.DefaultProvider].APIProvider,
		"reasoning_mode":                  providerReasoningMode(updatedCfg.DefaultProvider, updatedCfg.Providers[updatedCfg.DefaultProvider]),
		"reasoning_summary":               providerReasoningSummary(updatedCfg.Providers[updatedCfg.DefaultProvider]),
		"role_provider_count":             roleProviderOverrideCount(updatedCfg.RoleProviders),
	}
}

func configRequestHasProviderScopedFields(req UpdateConfigRequest) bool {
	return req.APIProvider != nil ||
		req.BaseURL != nil ||
		req.Model != nil ||
		req.ContextWindowTokens != nil ||
		(req.APIKey != nil && *req.APIKey != "" && *req.APIKey != maskedAPIKey) ||
		(req.ReasoningMode != nil && strings.TrimSpace(*req.ReasoningMode) != "") ||
		(req.ReasoningSummary != nil && strings.TrimSpace(*req.ReasoningSummary) != "")
}

func configRequestHasSettingsMutation(req UpdateConfigRequest) bool {
	return strings.TrimSpace(req.Provider) != "" ||
		strings.TrimSpace(req.GuardrailsMode) != "" ||
		req.MaxTurnsSoft != nil ||
		req.MaxTurnsHard != nil ||
		req.DisableHardTurnLimit ||
		req.ChildBudget != nil ||
		configRequestHasProviderScopedFields(req) ||
		len(req.RoleProviders) > 0
}

type webAPIKeyUpdate struct {
	envKey  string
	envFile string
	value   string
}

type webSettingsValidationError struct {
	err error
}

func (e webSettingsValidationError) Error() string {
	return e.err.Error()
}

func (e webSettingsValidationError) Unwrap() error {
	return e.err
}

func newWebSettingsValidationError(format string, args ...any) error {
	return webSettingsValidationError{err: fmt.Errorf(format, args...)}
}

func webSettingsPreflightStatus(err error) int {
	var validation webSettingsValidationError
	if errors.As(err, &validation) {
		return http.StatusBadRequest
	}
	return http.StatusInternalServerError
}

type webConfigFileSnapshot struct {
	data   []byte
	exists bool
}

func snapshotWebConfigFile(path string) (webConfigFileSnapshot, error) {
	data, _, err := fileutil.ReadRegularFileNoSymlink(path)
	if err != nil {
		if os.IsNotExist(err) {
			return webConfigFileSnapshot{}, nil
		}
		return webConfigFileSnapshot{}, err
	}
	return webConfigFileSnapshot{data: append([]byte(nil), data...), exists: true}, nil
}

func restoreWebConfigFile(path string, snapshot webConfigFileSnapshot) error {
	if snapshot.exists {
		return fileutil.AtomicWriteFileNoSymlink(path, snapshot.data, 0o600)
	}
	return fileutil.RemoveFileNoSymlink(path)
}

func restoreWebSettingsMutation(configPath string, configSnapshot webConfigFileSnapshot, apiKeyUpdate *webAPIKeyUpdate, envSnapshot webConfigFileSnapshot, previousEnvValue string, previousEnvExists bool, setProcessEnv func(string, string) error, unsetProcessEnv func(string) error) error {
	var errs []error
	if err := restoreWebConfigFile(configPath, configSnapshot); err != nil {
		errs = append(errs, fmt.Errorf("restore config file: %w", err))
	}
	if apiKeyUpdate != nil {
		if err := restoreWebConfigFile(apiKeyUpdate.envFile, envSnapshot); err != nil {
			errs = append(errs, fmt.Errorf("restore API key env file: %w", err))
		}
		if previousEnvExists {
			if err := setProcessEnv(apiKeyUpdate.envKey, previousEnvValue); err != nil {
				errs = append(errs, fmt.Errorf("restore process API key env: %w", err))
			}
		} else if err := unsetProcessEnv(apiKeyUpdate.envKey); err != nil {
			errs = append(errs, fmt.Errorf("clear process API key env: %w", err))
		}
	}
	return errors.Join(errs...)
}

func preflightWebAPIKeyUpdate(update webAPIKeyUpdate) error {
	if strings.TrimSpace(update.envFile) == "" {
		return newWebSettingsValidationError("env file path is required")
	}
	if strings.TrimSpace(update.envKey) == "" {
		return newWebSettingsValidationError("env key is required")
	}
	if !config.AllowedEnvFileKey(update.envKey) {
		return newWebSettingsValidationError("invalid env key: %s", update.envKey)
	}
	if strings.TrimSpace(update.value) == "" {
		return newWebSettingsValidationError("blank env value for %s", update.envKey)
	}
	if strings.ContainsRune(update.value, 0) {
		return newWebSettingsValidationError("invalid env value for %s", update.envKey)
	}
	if info, err := os.Lstat(update.envFile); err == nil {
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("refusing to update symlinked env file: %s", update.envFile)
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("env file is not a regular file: %s", update.envFile)
		}
	} else if !os.IsNotExist(err) {
		return err
	}
	if _, _, err := fileutil.ReadRegularFileNoSymlink(update.envFile); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

func preflightWebAPIKeyProbeValue(envKey, value string) error {
	if strings.TrimSpace(value) == "" {
		return fmt.Errorf("blank env value for %s", envKey)
	}
	if strings.ContainsRune(value, 0) {
		return fmt.Errorf("invalid env value for %s", envKey)
	}
	return nil
}

func preflightWebConfigAuditTarget(configPath, auditPath string) error {
	same, err := sameWebPath(configPath, auditPath)
	if err != nil {
		return err
	}
	if same {
		return newWebSettingsValidationError("config file and audit log must be separate: %s", configPath)
	}
	return nil
}

func preflightWebAPIKeyAuditTarget(envFile, auditPath string) error {
	same, err := sameWebPath(envFile, auditPath)
	if err != nil {
		return err
	}
	if same {
		return newWebSettingsValidationError("API key env file and audit log must be separate: %s", envFile)
	}
	return nil
}

func preflightWebAPIKeyConfigTarget(configPath, envFile string) error {
	same, err := sameWebPath(configPath, envFile)
	if err != nil {
		return err
	}
	if same {
		return newWebSettingsValidationError("API key env file must be separate from config file: %s", envFile)
	}
	return nil
}

func sameWebPath(a, b string) (bool, error) {
	a = strings.TrimSpace(a)
	b = strings.TrimSpace(b)
	if a == "" || b == "" {
		return false, nil
	}
	absA, err := procutil.Abs(filepath.Clean(a))
	if err != nil {
		return false, err
	}
	absB, err := procutil.Abs(filepath.Clean(b))
	if err != nil {
		return false, err
	}
	return absA == absB, nil
}

func roleProviderOverridesResponse(cfg *config.Config) map[string]any {
	out := map[string]any{}
	for _, role := range []string{"planner", "generator", "evaluator", "explorer"} {
		override := cfg.RoleProviderOverride(role)
		out[role] = map[string]any{
			"provider":             strings.TrimSpace(override.Provider),
			"api_provider":         strings.TrimSpace(override.APIProvider),
			"base_url":             strings.TrimSpace(override.BaseURL),
			"model":                strings.TrimSpace(override.Model),
			"reasoning_effort":     strings.ToLower(strings.TrimSpace(override.ReasoningEffort)),
			"output_config_effort": strings.ToLower(strings.TrimSpace(override.OutputConfigEffort)),
			"max_output_tokens":    override.MaxOutputTokens,
		}
	}
	return out
}

func roleProvidersFromRequest(cfg *config.Config, req map[string]RoleProviderOverrideRequest) (config.RoleProvidersConfig, error) {
	out := cfg.RoleProviders
	for role, value := range req {
		override, err := roleProviderOverrideFromRequest(cfg, role, value)
		if err != nil {
			return out, err
		}
		switch strings.ToLower(strings.TrimSpace(role)) {
		case "planner":
			out.Planner = override
		case "generator":
			out.Generator = override
		case "evaluator":
			out.Evaluator = override
		case "explorer":
			out.Explorer = override
		default:
			return out, fmt.Errorf("unsupported role provider override: %s", role)
		}
	}
	return out, nil
}

func roleProviderOverrideFromRequest(cfg *config.Config, role string, req RoleProviderOverrideRequest) (config.RoleProviderOverride, error) {
	providerName := strings.TrimSpace(req.Provider)
	apiProvider := strings.TrimSpace(req.APIProvider)
	baseURL := strings.TrimSpace(req.BaseURL)
	model := strings.TrimSpace(req.Model)
	reasoningEffort := strings.ToLower(strings.TrimSpace(req.ReasoningEffort))
	// The override is rebuilt from this request, so an omitted
	// output_config_effort has to fall back to the configured value rather than
	// silently clearing it for clients that do not know the field.
	outputConfigEffort := cfg.RoleProviderOverride(role).OutputConfigEffort
	if req.OutputConfigEffort != nil {
		outputConfigEffort = strings.ToLower(strings.TrimSpace(*req.OutputConfigEffort))
	}
	if req.MaxOutputTokens < 0 {
		return config.RoleProviderOverride{}, newWebSettingsValidationError("role_providers.%s.max_output_tokens must be non-negative", strings.TrimSpace(role))
	}
	if providerName != "" {
		if _, ok := cfg.Providers[providerName]; !ok {
			return config.RoleProviderOverride{}, newWebError(
				errorCodeUnknownProvider,
				"unknown role provider",
				"provider "+providerName+" is not configured",
				"choose one of the configured providers or leave the role provider blank",
			)
		}
	}
	override := config.RoleProviderOverride{
		Provider:           providerName,
		APIProvider:        apiProvider,
		BaseURL:            baseURL,
		Model:              model,
		ReasoningEffort:    reasoningEffort,
		OutputConfigEffort: outputConfigEffort,
		MaxOutputTokens:    req.MaxOutputTokens,
	}
	if err := config.ValidateRoleProviderOverride(cfg, role, override); err != nil {
		return config.RoleProviderOverride{}, err
	}
	return override, nil
}

func roleProviderOverrideCount(cfg config.RoleProvidersConfig) int {
	count := 0
	for _, override := range []config.RoleProviderOverride{cfg.Planner, cfg.Generator, cfg.Evaluator, cfg.Explorer} {
		if strings.TrimSpace(override.Provider) != "" ||
			strings.TrimSpace(override.APIProvider) != "" ||
			strings.TrimSpace(override.BaseURL) != "" ||
			strings.TrimSpace(override.Model) != "" ||
			strings.TrimSpace(override.ReasoningEffort) != "" ||
			strings.TrimSpace(override.OutputConfigEffort) != "" ||
			override.MaxOutputTokens > 0 {
			count++
		}
	}
	return count
}

func (s *Service) resolveMissionRolePlan(sessionID string, input []session.MissionRole) []session.MissionRole {
	if len(input) == 0 {
		return nil
	}
	cfg, err := s.configSnapshot()
	if err != nil {
		return append([]session.MissionRole(nil), input...)
	}
	baseProvider := cfg.DefaultProvider
	if meta, err := s.store.LoadMetadata(sessionID); err == nil && strings.TrimSpace(meta.Provider) != "" {
		baseProvider = strings.TrimSpace(meta.Provider)
	}
	out := make([]session.MissionRole, 0, len(input))
	for _, item := range input {
		role := strings.TrimSpace(item.Role)
		if !isConfigurableMissionRole(role) {
			out = append(out, item)
			continue
		}
		override := cfg.RoleProviderOverride(role)
		providerName := firstNonEmpty(strings.TrimSpace(override.Provider), baseProvider)
		if strings.TrimSpace(item.Provider) == "" {
			item.Provider = providerName
		}
		if strings.TrimSpace(item.Model) == "" {
			item.Model = strings.TrimSpace(override.Model)
			if strings.TrimSpace(item.Model) == "" {
				if providerCfg, ok := cfg.Providers[providerName]; ok {
					item.Model = strings.TrimSpace(providerCfg.Model)
				}
			}
		}
		out = append(out, item)
	}
	return out
}

func isConfigurableMissionRole(role string) bool {
	switch strings.ToLower(strings.TrimSpace(role)) {
	case "planner", "generator", "evaluator":
		return true
	default:
		return false
	}
}

func (s *Service) handleTestConfig(w http.ResponseWriter, r *http.Request) {
	var req TestConfigRequest
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}

	testCfg, err := s.configSnapshot()
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	providerName := strings.TrimSpace(req.Provider)
	if providerName == "" {
		providerName = testCfg.DefaultProvider
	}
	p, ok := testCfg.Providers[providerName]
	if !ok {
		writeError(w, http.StatusBadRequest, newWebError(
			errorCodeUnknownProvider,
			"unknown provider",
			"provider "+providerName+" is not configured",
			"choose one of the configured providers before testing settings",
		))
		return
	}
	beforeFamily := providerReasoningFamily(providerName, p)
	beforeReasoningMode := providerReasoningMode(providerName, p)
	beforeAdaptive := config.AnthropicThinkingModeForLevel(p, p.Model) == config.ThinkingModeAdaptive
	testCfg.DefaultProvider = providerName
	if req.BaseURL != nil {
		p.BaseURL = strings.TrimSpace(*req.BaseURL)
	}
	if req.Model != nil {
		p.Model = strings.TrimSpace(*req.Model)
	}
	if req.ContextWindowTokens != nil {
		if *req.ContextWindowTokens <= 0 {
			writeError(w, http.StatusBadRequest, errors.New("context_window_tokens must be positive; omit the field to keep or use the adapter default"))
			return
		}
		p.ContextWindowTokens = *req.ContextWindowTokens
	}
	if req.APIProvider != nil {
		p.APIProvider = strings.TrimSpace(*req.APIProvider)
	}
	afterFamily := providerReasoningFamily(providerName, p)
	afterAdaptive := config.AnthropicThinkingModeForLevel(p, p.Model) == config.ThinkingModeAdaptive
	if req.ReasoningMode != nil {
		reqMode := strings.TrimSpace(*req.ReasoningMode)
		shouldApplyReasoningMode := reqMode != "" &&
			(!strings.EqualFold(reqMode, beforeReasoningMode) ||
				afterFamily != beforeFamily ||
				beforeAdaptive != afterAdaptive ||
				(strings.EqualFold(reqMode, "off") && strings.TrimSpace(p.OutputConfigEffort) != ""))
		if shouldApplyReasoningMode {
			if err := applyProviderReasoningMode(providerName, &p, reqMode); err != nil {
				writeError(w, http.StatusBadRequest, err)
				return
			}
		}
	}
	if req.ReasoningSummary != nil && strings.TrimSpace(*req.ReasoningSummary) != "" {
		if err := applyProviderReasoningSummary(providerName, &p, *req.ReasoningSummary); err != nil {
			writeError(w, http.StatusBadRequest, err)
			return
		}
	}
	normalizeProviderReasoningFields(providerName, &p)
	if err := config.ValidateProviderProfileOptions(providerName, p, true, true); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	effectiveAPIProvider, err := effectiveWebSettingsAPIProvider(providerName, p)
	if err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	probeReq := runtime.ProbeRequest{Provider: providerName, APIProvider: p.APIProvider, ThinkingProbe: true, ReasoningSummary: p.ReasoningSummary}
	if req.APIKey != nil && *req.APIKey != "" && *req.APIKey != maskedAPIKey {
		apiKeyEnv := fmt.Sprintf("AEGIS_AGENT_SETTINGS_TEST_API_KEY_%d", time.Now().UnixNano())
		if err := preflightWebAPIKeyProbeValue(apiKeyEnv, *req.APIKey); err != nil {
			writeError(w, http.StatusBadRequest, err)
			return
		}
		if err := os.Setenv(apiKeyEnv, *req.APIKey); err != nil {
			writeError(w, http.StatusInternalServerError, err)
			return
		}
		defer os.Unsetenv(apiKeyEnv)
		probeReq.APIKeyEnv = apiKeyEnv
	}
	testCfg.Providers[providerName] = p

	ctx, cancel := context.WithTimeout(r.Context(), settingsProbeTimeout)
	defer cancel()
	result, err := runtime.NewRunner(testCfg).Probe(ctx, probeReq)
	if err != nil {
		writeError(w, http.StatusBadGateway, err)
		return
	}
	writeJSON(w, http.StatusOK, TestConfigResponse{
		Success:                      true,
		Provider:                     result.Provider,
		APIProvider:                  strings.TrimSpace(p.APIProvider),
		EffectiveAPIProvider:         effectiveAPIProvider,
		Model:                        result.Model,
		ContextWindowTokens:          p.ContextWindowTokens,
		EffectiveContextWindowTokens: config.ResolveContextWindowTokens(p.Model, p.ContextWindowTokens),
		ReasoningMode:                providerReasoningMode(providerName, p),
		ReasoningSummary:             providerReasoningSummary(p),
		StopReason:                   result.StopReason,
		FinishMessage:                result.FinishMessage,
		ReasoningEffort:              strings.TrimSpace(p.ReasoningEffort),
		OutputConfigEffort:           strings.TrimSpace(p.OutputConfigEffort),
		ReasoningSummaryObserved:     result.ReasoningSummaryObserved,
		ReasoningEncryptedObserved:   result.ReasoningEncryptedObserved,
		ReasoningTokens:              result.ReasoningTokens,
		ThinkingBudget:               config.CloneIntPtr(p.ThinkingBudget),
		ThinkingMode:                 config.NormalizeThinkingMode(p.ThinkingMode),
		ThinkingDisplay:              config.NormalizeThinkingDisplay(p.ThinkingDisplay),
		ThinkingVisibleObserved:      result.ThinkingVisibleObserved,
		ThinkingReplayObserved:       result.ThinkingReplayObserved,
		ThinkingDetail:               result.ThinkingDetail,
		ThinkingStrategy:             result.ThinkingStrategy,
		MaxOutputTokens:              p.MaxOutputTokens,
		IncludeThoughts:              p.IncludeThoughts,
	})
}

func webGuardrailsMode(value string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "standard":
		return "standard", nil
	case "yolo":
		return "yolo", nil
	default:
		return "", fmt.Errorf("unsupported guardrails_mode: %s", strings.TrimSpace(value))
	}
}

func effectiveWebSettingsAPIProvider(providerName string, provider config.Provider) (string, error) {
	apiProvider, err := config.EffectiveAPIProvider(providerName, provider)
	if err != nil {
		return "", err
	}
	switch apiProvider {
	case "openai-compatible", "anthropic-compatible", "google":
		return apiProvider, nil
	default:
		return "", fmt.Errorf("unsupported api_provider for %s: %s", providerName, apiProvider)
	}
}

func providerReasoningModes(providerName string, provider config.Provider) []string {
	switch providerReasoningFamily(providerName, provider) {
	case "openai":
		return []string{"default", "low", "medium", "high", "xhigh", "max"}
	case "thinking":
		return []string{"default", "standard", "max", "off"}
	default:
		return []string{"default"}
	}
}

func providerReasoningMode(providerName string, provider config.Provider) string {
	switch providerReasoningFamily(providerName, provider) {
	case "openai":
		switch strings.ToLower(strings.TrimSpace(provider.ReasoningEffort)) {
		case "low", "medium", "high", "xhigh", "max":
			return strings.ToLower(strings.TrimSpace(provider.ReasoningEffort))
		default:
			return "default"
		}
	case "thinking":
		mode := config.NormalizeThinkingMode(provider.ThinkingMode)
		if mode == config.ThinkingModeDisabled || (provider.IncludeThoughts != nil && !*provider.IncludeThoughts) || (provider.ThinkingBudget != nil && *provider.ThinkingBudget == 0) {
			return "off"
		}
		if mode == config.ThinkingModeAdaptive {
			if strings.EqualFold(strings.TrimSpace(provider.OutputConfigEffort), "max") {
				return "max"
			}
			return "standard"
		}
		maxBudget := settingsThinkingMaxBudgetForProvider(providerName, provider)
		budget := config.ThinkingBudgetValue(provider.ThinkingBudget)
		if budget >= maxBudget {
			return "max"
		}
		if budget > 0 || (provider.ThinkingBudget != nil && *provider.ThinkingBudget == -1) || (provider.IncludeThoughts != nil && *provider.IncludeThoughts) {
			return "standard"
		}
		if effort := strings.ToLower(strings.TrimSpace(provider.OutputConfigEffort)); effort != "" {
			if effort == "max" {
				return "max"
			}
			return "standard"
		}
		return "default"
	default:
		return "default"
	}
}

func applyProviderReasoningMode(providerName string, provider *config.Provider, mode string) error {
	normalized := strings.ToLower(strings.TrimSpace(mode))
	if normalized == "" {
		return nil
	}
	switch providerReasoningFamily(providerName, *provider) {
	case "openai":
		switch normalized {
		case "default", "off":
			provider.ReasoningEffort = ""
		case "low", "medium", "high", "xhigh", "max":
			provider.ReasoningEffort = normalized
		default:
			return fmt.Errorf("unsupported reasoning mode for %s: %s", providerName, mode)
		}
	case "thinking":
		apiProvider, _ := config.EffectiveAPIProvider(providerName, *provider)
		isAdaptive := apiProvider == "anthropic-compatible" && config.AnthropicThinkingModeForLevel(*provider, provider.Model) == config.ThinkingModeAdaptive
		switch normalized {
		case "default":
			provider.ThinkingBudget = nil
			provider.ThinkingMode = ""
			provider.ThinkingDisplay = ""
			provider.IncludeThoughts = nil
			provider.OutputConfigEffort = ""
		case "off":
			provider.ThinkingMode = config.ThinkingModeDisabled
			provider.ThinkingBudget = nil
			provider.IncludeThoughts = nil
			provider.OutputConfigEffort = ""
		case "standard":
			if isAdaptive {
				provider.ThinkingMode = config.ThinkingModeAdaptive
				provider.ThinkingBudget = nil
				provider.IncludeThoughts = nil
				provider.OutputConfigEffort = "medium"
			} else {
				value := true
				provider.ThinkingMode = config.ThinkingModeEnabled
				provider.ThinkingBudget = config.IntPtr(settingsThinkingStandardBudget)
				provider.IncludeThoughts = &value
				provider.OutputConfigEffort = ""
				if provider.MaxOutputTokens > 0 && provider.MaxOutputTokens <= settingsThinkingStandardBudget {
					provider.MaxOutputTokens = settingsThinkingStandardBudget + 1024
				}
			}
		case "max":
			if isAdaptive {
				provider.ThinkingMode = config.ThinkingModeAdaptive
				provider.ThinkingBudget = nil
				provider.IncludeThoughts = nil
				provider.OutputConfigEffort = "max"
			} else {
				value := true
				maxBudget := settingsThinkingMaxBudgetForProvider(providerName, *provider)
				provider.ThinkingMode = config.ThinkingModeEnabled
				provider.ThinkingBudget = config.IntPtr(maxBudget)
				provider.IncludeThoughts = &value
				provider.OutputConfigEffort = ""
				if provider.MaxOutputTokens < settingsThinkingMaxOutputTokens {
					provider.MaxOutputTokens = settingsThinkingMaxOutputTokens
				}
			}
		default:
			return fmt.Errorf("unsupported thinking mode for %s: %s", providerName, mode)
		}
	default:
		if normalized != "default" {
			return fmt.Errorf("provider %s does not support reasoning mode %s", providerName, mode)
		}
	}
	return nil
}

func providerReasoningSummaryModes(providerName string, provider config.Provider) []string {
	if providerReasoningFamily(providerName, provider) == "openai" {
		return []string{"default", "auto", "concise", "detailed", "off"}
	}
	return []string{"default"}
}

func providerReasoningSummary(provider config.Provider) string {
	switch strings.ToLower(strings.TrimSpace(provider.ReasoningSummary)) {
	case "auto", "concise", "detailed":
		return strings.ToLower(strings.TrimSpace(provider.ReasoningSummary))
	case "none":
		return "off"
	default:
		return "default"
	}
}

func applyProviderReasoningSummary(providerName string, provider *config.Provider, summary string) error {
	normalized := strings.ToLower(strings.TrimSpace(summary))
	if normalized == "" {
		return nil
	}
	if providerReasoningFamily(providerName, *provider) != "openai" {
		if normalized == "default" {
			provider.ReasoningSummary = ""
			return nil
		}
		return fmt.Errorf("provider %s does not support reasoning summary %s", providerName, summary)
	}
	switch normalized {
	case "default":
		provider.ReasoningSummary = ""
	case "auto", "concise", "detailed":
		provider.ReasoningSummary = normalized
	case "off", "none":
		provider.ReasoningSummary = "none"
	default:
		return fmt.Errorf("unsupported reasoning summary for %s: %s", providerName, summary)
	}
	return nil
}

func normalizeProviderReasoningFields(providerName string, provider *config.Provider) {
	if provider == nil {
		return
	}
	switch providerReasoningFamily(providerName, *provider) {
	case "openai":
		provider.ThinkingBudget = nil
		provider.ThinkingMode = ""
		provider.ThinkingDisplay = ""
		provider.IncludeThoughts = nil
		provider.OutputConfigEffort = ""
	case "thinking":
		provider.ReasoningEffort = ""
		provider.ReasoningSummary = ""
	}
}

func settingsThinkingMaxBudgetForProvider(providerName string, provider config.Provider) int {
	apiProvider, err := config.EffectiveAPIProvider(providerName, provider)
	if err == nil && apiProvider == "google" {
		return config.GoogleThinkingBudgetSpec(provider.Model).MaxBudget
	}
	return settingsThinkingMaxBudget
}

func providerReasoningFamily(providerName string, provider config.Provider) string {
	apiProvider, err := config.EffectiveAPIProvider(providerName, provider)
	if err != nil {
		return ""
	}
	switch apiProvider {
	case "openai-compatible":
		return "openai"
	case "anthropic-compatible", "google":
		return "thinking"
	default:
		return ""
	}
}

func readOnlySkillDirReason(managed bool) string {
	if managed {
		return ""
	}
	return "Only the first configured skill directory is managed by this WebConsole."
}

func manageableSkillID(id string) bool {
	return strings.TrimSpace(id) != "" && sanitizeDirName(id) == id
}

func (s *Service) handleListSkills(w http.ResponseWriter, r *http.Request) {
	type skillMeta struct {
		ID             string   `json:"id"`
		Name           string   `json:"name"`
		Author         string   `json:"author"`
		Description    string   `json:"description"`
		Icon           string   `json:"icon"`
		Tags           []string `json:"tags"`
		Downloads      int      `json:"downloads"`
		Installed      bool     `json:"installed"`
		ReadOnly       bool     `json:"read_only,omitempty"`
		Trust          string   `json:"trust,omitempty"`
		ExtensionPath  string   `json:"extension_path,omitempty"`
		DiscoveryPath  string   `json:"discovery_path,omitempty"`
		DisabledReason string   `json:"disabled_reason,omitempty"`
	}

	var skillList []skillMeta

	cfg, err := s.configSnapshot()
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	managedSkillDir := ""
	managedSkillIndex := -1
	if index, rawManagedDir, ok := firstConfiguredSkillDir(cfg.Skills.Dirs); ok {
		managedSkillIndex = index
		managedSkillDir, err = resolveManagedSkillDir(rawManagedDir)
		if err != nil {
			writeError(w, http.StatusInternalServerError, err)
			return
		}
	}
	for index, rawDir := range cfg.Skills.Dirs {
		if strings.TrimSpace(rawDir) == "" {
			continue
		}
		dir := managedSkillDir
		if index != managedSkillIndex {
			dir, err = resolveReadOnlySkillDir(rawDir)
			if err != nil {
				writeError(w, http.StatusInternalServerError, err)
				return
			}
		}
		managed := index == managedSkillIndex && filepath.Clean(dir) == filepath.Clean(managedSkillDir)
		entries, err := os.ReadDir(dir)
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				continue
			}
			writeError(w, http.StatusInternalServerError, fmt.Errorf("read skills dir %s: %w", dir, err))
			return
		}
		for _, entry := range entries {
			if !entry.IsDir() {
				continue
			}
			skillDir := filepath.Join(dir, entry.Name())
			manifestPath := filepath.Join(skillDir, "SKILL.md")
			mdData, _, err := fileutil.ReadRegularFileNoSymlink(manifestPath)
			if err != nil {
				if errors.Is(err, fs.ErrNotExist) {
					continue
				}
				writeError(w, http.StatusInternalServerError, fmt.Errorf("read skill manifest %s: %w", manifestPath, err))
				return
			}
			desc := "Local skill"
			name := entry.Name()
			// Parse front matter with the same YAML-aware logic the runtime
			// catalog uses so block scalars (`description: >-`), quoted values,
			// and CRLF/BOM manifests surface identical metadata here.
			if meta, parseErr := skills.ParseManifest(mdData); parseErr == nil {
				if strings.TrimSpace(meta.Description) != "" {
					desc = strings.TrimSpace(meta.Description)
				}
				if strings.TrimSpace(meta.Name) != "" {
					name = strings.TrimSpace(meta.Name)
				}
			}
			readOnly := !managed
			disabledReason := readOnlySkillDirReason(managed)
			if managed && !manageableSkillID(entry.Name()) {
				readOnly = true
				disabledReason = "Skill id is not manageable by this WebConsole."
			}
			skillList = append(skillList, skillMeta{
				ID:             entry.Name(),
				Name:           name,
				Author:         "Local",
				Description:    desc,
				Icon:           "Box",
				Tags:           []string{"local", entry.Name()},
				Downloads:      1,
				Installed:      true,
				ReadOnly:       readOnly,
				DiscoveryPath:  dir,
				DisabledReason: disabledReason,
			})
		}
	}
	cwd, err := procutil.Getwd()
	if err != nil {
		writeError(w, http.StatusInternalServerError, fmt.Errorf("discover workspace extensions: %w", err))
		return
	}
	discovery, err := extensions.Discover(cwd, false)
	if err != nil {
		writeError(w, http.StatusInternalServerError, fmt.Errorf("discover workspace extensions: %w", err))
		return
	}
	for _, candidate := range discovery.Candidates {
		skillList = append(skillList, skillMeta{
			ID:             candidate.QualifiedName,
			Name:           candidate.Name,
			Author:         "Workspace extension",
			Description:    "Discovery-only workspace extension.",
			Icon:           "folder-git-2",
			Tags:           []string{"workspace-extension", string(candidate.Trust)},
			Downloads:      0,
			Installed:      false,
			ReadOnly:       true,
			Trust:          string(candidate.Trust),
			ExtensionPath:  candidate.Path,
			DiscoveryPath:  discovery.DiscoveryPath,
			DisabledReason: candidate.DisabledReason,
		})
	}

	if len(skillList) == 0 {
		skillList = make([]skillMeta, 0)
	}
	writeJSON(w, http.StatusOK, skillList)
}

func (s *Service) handleInstallSkill(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, errors.New("method not allowed"))
		return
	}
	if !decodeOptionalEmptyJSONRequest(w, r) {
		return
	}
	writeError(w, http.StatusNotImplemented, errors.New("installing marketplace skills is not supported; upload a .zip skill instead"))
}

type skillZipPlan struct {
	Root       string
	TargetPath string
}

type skillZipPackageError struct {
	err error
}

func (e *skillZipPackageError) Error() string {
	return e.err.Error()
}

func (e *skillZipPackageError) Unwrap() error {
	return e.err
}

func skillZipPackageErrorf(format string, args ...any) error {
	return &skillZipPackageError{err: fmt.Errorf(format, args...)}
}

func wrapSkillZipPackageError(err error) error {
	if err == nil {
		return nil
	}
	var packageErr *skillZipPackageError
	if errors.As(err, &packageErr) {
		return err
	}
	return &skillZipPackageError{err: err}
}

func isSkillZipPackageError(err error) bool {
	var packageErr *skillZipPackageError
	return errors.As(err, &packageErr)
}

func skillUploadProcessErrorStatus(err error) int {
	if isSkillZipPackageError(err) {
		return http.StatusBadRequest
	}
	return http.StatusInternalServerError
}

func processSkillZip(src string, globalDest string) (int, error) {
	tx, err := processSkillZipTransaction(src, globalDest)
	if err != nil {
		return 0, err
	}
	if err := tx.Finalize(); err != nil {
		return tx.Count(), err
	}
	return tx.Count(), nil
}

func processSkillZipTransaction(src string, globalDest string) (*skillZipInstallTransaction, error) {
	r, err := zip.OpenReader(src)
	if err != nil {
		return nil, wrapSkillZipPackageError(err)
	}
	defer r.Close()
	return processSkillZipReader(&r.Reader, globalDest)
}

func processSkillZipTransactionReader(src io.ReaderAt, size int64, globalDest string) (*skillZipInstallTransaction, error) {
	r, err := zip.NewReader(src, size)
	if err != nil {
		return nil, wrapSkillZipPackageError(err)
	}
	return processSkillZipReader(r, globalDest)
}

func processSkillZipReader(r *zip.Reader, globalDest string) (*skillZipInstallTransaction, error) {
	globalDest, err := prepareSkillZipDestination(globalDest)
	if err != nil {
		return nil, err
	}
	if len(r.File) > maxSkillZipFiles {
		return nil, skillZipPackageErrorf("skill zip has too many entries: %d > %d", len(r.File), maxSkillZipFiles)
	}
	var totalUncompressed uint64
	for _, f := range r.File {
		if f.FileInfo().IsDir() {
			continue
		}
		if f.UncompressedSize64 > uint64(maxSkillZipEntryBytes) {
			return nil, skillZipPackageErrorf("skill zip entry too large: %s exceeds %d bytes", f.Name, maxSkillZipEntryBytes)
		}
		if totalUncompressed > uint64(maxSkillZipTotalBytes)-f.UncompressedSize64 {
			return nil, skillZipPackageErrorf("skill zip uncompressed size exceeds %d bytes", maxSkillZipTotalBytes)
		}
		totalUncompressed += f.UncompressedSize64
	}

	var skillRoots []string
	cleanNames := make(map[*zip.File]string, len(r.File))
	for _, f := range r.File {
		cleaned, err := cleanZipEntryName(f.Name)
		if err != nil {
			return nil, wrapSkillZipPackageError(err)
		}
		if f.Mode()&os.ModeSymlink != 0 {
			return nil, skillZipPackageErrorf("skill zip symlink entry is not allowed: %s", cleaned)
		}
		if !f.FileInfo().IsDir() && f.Mode().Type() != 0 {
			return nil, skillZipPackageErrorf("skill zip non-regular entry is not allowed: %s", cleaned)
		}
		cleanNames[f] = cleaned
		if path.Base(cleaned) == "SKILL.md" {
			if f.FileInfo().IsDir() {
				return nil, skillZipPackageErrorf("skill zip manifest must be a regular file: %s", cleaned)
			}
			dir := path.Dir(cleaned)
			skillRoots = append(skillRoots, dir)
		}
	}

	if len(skillRoots) == 0 {
		return nil, wrapSkillZipPackageError(errors.New("no SKILL.md found in zip, not a valid skill package"))
	}
	if err := validateSkillZipRootsNotNested(skillRoots); err != nil {
		return nil, wrapSkillZipPackageError(err)
	}

	plans := make([]skillZipPlan, 0, len(skillRoots))
	seenTargets := make(map[string]string, len(skillRoots))
	for _, root := range skillRoots {
		var targetDirName string
		mdPath := "SKILL.md"
		if root != "." && root != "/" && root != "" {
			mdPath = root + "/" + "SKILL.md"
		} else {
			root = "."
		}

		for _, f := range r.File {
			if cleanNames[f] == path.Clean(mdPath) {
				data, err := readZipFileLimited(f, maxSkillZipEntryBytes)
				if err != nil {
					return nil, wrapSkillZipPackageError(err)
				}
				targetDirName = extractSkillNameFromMd(data)
				break
			}
		}

		if targetDirName == "" {
			if root == "." {
				targetDirName = "skill_" + strconv.FormatInt(time.Now().UnixNano(), 10)
			} else {
				targetDirName = filepath.Base(root)
			}
		}

		targetDirName = sanitizeDirName(targetDirName)
		if targetDirName == "" {
			return nil, skillZipPackageErrorf("skill target directory name is empty for zip root %s", root)
		}
		targetPath := filepath.Join(globalDest, targetDirName)
		if !pathWithinRoot(globalDest, targetPath) || filepath.Clean(targetPath) == filepath.Clean(globalDest) || filepath.Dir(targetPath) != globalDest {
			return nil, fmt.Errorf("invalid skill target directory: %s", targetDirName)
		}
		if previousRoot, exists := seenTargets[targetDirName]; exists {
			return nil, skillZipPackageErrorf("duplicate skill target directory %s from zip roots %s and %s", targetDirName, previousRoot, root)
		}
		seenTargets[targetDirName] = root
		if err := validateSkillZipRootEntries(cleanNames, r.File, root); err != nil {
			return nil, wrapSkillZipPackageError(err)
		}
		if info, err := os.Lstat(targetPath); err == nil && info.Mode()&os.ModeSymlink != 0 {
			return nil, fmt.Errorf("refusing to replace symlinked skill directory: %s", targetPath)
		} else if err == nil && !info.IsDir() {
			return nil, fmt.Errorf("refusing to replace non-directory skill path: %s", targetPath)
		} else if err != nil && !os.IsNotExist(err) {
			return nil, err
		}
		plans = append(plans, skillZipPlan{Root: root, TargetPath: targetPath})
	}

	if beforeSkillUploadStagingRootCreate != nil {
		if err := beforeSkillUploadStagingRootCreate(globalDest); err != nil {
			return nil, err
		}
	}
	stagingRoot, err := fileutil.MkdirTempNoSymlink(globalDest, ".skill-upload-*")
	if err != nil {
		return nil, err
	}
	defer func() {
		_ = fileutil.RemoveDirAllNoSymlink(stagingRoot)
	}()

	extractedCount := 0
	extractedBytes := int64(0)

	for _, plan := range plans {
		root := plan.Root
		targetPath := stagedSkillTargetPath(stagingRoot, plan.TargetPath)

		if err := fileutil.MkdirAllNoSymlink(targetPath, skillZipDirectoryMode); err != nil {
			return nil, err
		}

		for _, f := range r.File {
			cleanedName := cleanNames[f]
			cleanRoot := path.Clean(root)

			var rel string
			var isInRoot bool

			if cleanRoot == "." {
				rel = cleanedName
				isInRoot = true
			} else {
				if strings.HasPrefix(cleanedName, cleanRoot+"/") {
					rel = strings.TrimPrefix(cleanedName, cleanRoot+"/")
					isInRoot = true
				} else if cleanedName == cleanRoot {
					continue
				}
			}

			if !isInRoot {
				continue
			}

			if rel == "." || rel == "" {
				continue
			}
			outPath := filepath.Join(targetPath, filepath.FromSlash(rel))
			if !pathWithinRoot(targetPath, outPath) {
				return nil, skillZipPackageErrorf("zip entry escapes skill target: %s", f.Name)
			}

			if f.FileInfo().IsDir() {
				if err := fileutil.MkdirAllNoSymlink(outPath, skillZipDirectoryMode); err != nil {
					return nil, err
				}
				continue
			}
			if err := fileutil.MkdirAllNoSymlink(filepath.Dir(outPath), skillZipDirectoryMode); err != nil {
				return nil, err
			}

			data, err := readZipFileLimited(f, maxSkillZipEntryBytes)
			if err != nil {
				return nil, wrapSkillZipPackageError(err)
			}
			extractedBytes += int64(len(data))
			if extractedBytes > maxSkillZipTotalBytes {
				return nil, skillZipPackageErrorf("skill zip uncompressed size exceeds %d bytes", maxSkillZipTotalBytes)
			}
			mode := sanitizedSkillZipFileMode(f.Mode())
			if err := fileutil.AtomicWriteFileNoSymlink(outPath, data, mode); err != nil {
				return nil, err
			}
		}
		extractedCount++
	}
	committed, err := commitStagedSkillZipPlans(plans, stagingRoot)
	if err != nil {
		return nil, err
	}
	return &skillZipInstallTransaction{count: extractedCount, committed: committed}, nil
}

func stagedSkillTargetPath(stagingRoot, targetPath string) string {
	return filepath.Join(stagingRoot, filepath.Base(targetPath))
}

type committedSkillZipPlan struct {
	targetPath string
	backupPath string
	installed  bool
}

type skillZipInstallTransaction struct {
	count     int
	committed []committedSkillZipPlan
}

func (tx *skillZipInstallTransaction) Count() int {
	if tx == nil {
		return 0
	}
	return tx.count
}

func (tx *skillZipInstallTransaction) Finalize() error {
	if tx == nil {
		return nil
	}
	if err := finalizeCommittedSkillZipPlans(tx.committed); err != nil {
		return err
	}
	tx.committed = nil
	return nil
}

func (tx *skillZipInstallTransaction) Rollback() error {
	if tx == nil {
		return nil
	}
	if err := restoreCommittedSkillZipPlans(tx.committed); err != nil {
		return err
	}
	tx.committed = nil
	return nil
}

func commitStagedSkillZipPlans(plans []skillZipPlan, stagingRoot string) ([]committedSkillZipPlan, error) {
	committed := make([]committedSkillZipPlan, 0, len(plans))
	for _, plan := range plans {
		stagePath := stagedSkillTargetPath(stagingRoot, plan.TargetPath)
		if !pathWithinRoot(stagingRoot, stagePath) || filepath.Dir(stagePath) != stagingRoot {
			return nil, rollbackCommittedSkillZipPlans(committed, fmt.Errorf("invalid staged skill path: %s", stagePath))
		}
		if _, err := os.Lstat(stagePath); err != nil {
			return nil, rollbackCommittedSkillZipPlans(committed, err)
		}

		entry := committedSkillZipPlan{targetPath: plan.TargetPath}
		if info, err := os.Lstat(plan.TargetPath); err == nil {
			if info.Mode()&os.ModeSymlink != 0 {
				return nil, rollbackCommittedSkillZipPlans(committed, fmt.Errorf("refusing to replace symlinked skill directory: %s", plan.TargetPath))
			}
			if !info.IsDir() {
				return nil, rollbackCommittedSkillZipPlans(committed, fmt.Errorf("refusing to replace non-directory skill path: %s", plan.TargetPath))
			}
			backupPath, err := reserveSkillBackupPath(filepath.Dir(plan.TargetPath), filepath.Base(plan.TargetPath))
			if err != nil {
				return nil, rollbackCommittedSkillZipPlans(committed, err)
			}
			if err := fileutil.RenameDirNoSymlink(plan.TargetPath, backupPath); err != nil {
				return nil, rollbackCommittedSkillZipPlans(committed, err)
			}
			entry.backupPath = backupPath
			committed = append(committed, entry)
		} else if !os.IsNotExist(err) {
			return nil, rollbackCommittedSkillZipPlans(committed, err)
		} else {
			committed = append(committed, entry)
		}

		if err := fileutil.RenameDirNoSymlink(stagePath, plan.TargetPath); err != nil {
			return nil, rollbackCommittedSkillZipPlans(committed, err)
		}
		committed[len(committed)-1].installed = true
	}
	return committed, nil
}

func finalizeCommittedSkillZipPlans(committed []committedSkillZipPlan) error {
	for _, entry := range committed {
		if entry.backupPath == "" {
			continue
		}
		if err := fileutil.RemoveDirAllNoSymlink(entry.backupPath); err != nil {
			return err
		}
	}
	return nil
}

func reserveSkillBackupPath(parent, name string) (string, error) {
	backupPath, err := fileutil.MkdirTempNoSymlink(parent, "."+name+".backup-*")
	if err != nil {
		return "", err
	}
	if !pathWithinRoot(parent, backupPath) || filepath.Dir(backupPath) != parent {
		_ = fileutil.RemoveDirAllNoSymlink(backupPath)
		return "", fmt.Errorf("invalid skill backup path: %s", backupPath)
	}
	if beforeReserveSkillBackupCleanup != nil {
		if err := beforeReserveSkillBackupCleanup(backupPath); err != nil {
			_ = fileutil.RemoveDirAllNoSymlink(backupPath)
			return "", err
		}
	}
	if err := fileutil.RemoveDirAllNoSymlink(backupPath); err != nil {
		return "", err
	}
	return backupPath, nil
}

func rollbackCommittedSkillZipPlans(committed []committedSkillZipPlan, cause error) error {
	if err := restoreCommittedSkillZipPlans(committed); err != nil {
		return fmt.Errorf("%w (%v)", cause, err)
	}
	return cause
}

func restoreCommittedSkillZipPlans(committed []committedSkillZipPlan) error {
	var rollbackErrs []string
	for i := len(committed) - 1; i >= 0; i-- {
		entry := committed[i]
		if entry.installed {
			if err := fileutil.RemoveDirAllNoSymlink(entry.targetPath); err != nil {
				rollbackErrs = append(rollbackErrs, err.Error())
			}
		}
		if entry.backupPath != "" {
			if err := fileutil.RenameDirNoSymlink(entry.backupPath, entry.targetPath); err != nil {
				rollbackErrs = append(rollbackErrs, err.Error())
			}
		}
	}
	if len(rollbackErrs) > 0 {
		return fmt.Errorf("rollback failed: %s", strings.Join(rollbackErrs, "; "))
	}
	return nil
}

func validateSkillZipRootEntries(cleanNames map[*zip.File]string, files []*zip.File, root string) error {
	cleanRoot := path.Clean(root)
	filesSeen := make(map[string]string)
	dirsSeen := make(map[string]string)
	for _, f := range files {
		cleanedName := cleanNames[f]
		rel, ok := skillZipRootRelativeName(cleanRoot, cleanedName)
		if !ok || rel == "." || rel == "" {
			continue
		}
		if f.FileInfo().IsDir() {
			dirsSeen[rel] = f.Name
		} else {
			if previous, ok := filesSeen[rel]; ok {
				return fmt.Errorf("skill zip duplicate path: %s and %s normalize to %s", previous, f.Name, rel)
			}
			filesSeen[rel] = f.Name
		}
		for dir := path.Dir(rel); dir != "." && dir != "/" && dir != ""; dir = path.Dir(dir) {
			dirsSeen[dir] = f.Name
		}
	}
	for fileRel, fileName := range filesSeen {
		if dirName, ok := dirsSeen[fileRel]; ok {
			return fmt.Errorf("skill zip path conflict: %s is both file and directory entry via %s", fileName, dirName)
		}
	}
	return nil
}

func validateSkillZipRootsNotNested(roots []string) error {
	cleaned := make([]string, 0, len(roots))
	for _, root := range roots {
		root = path.Clean(root)
		if root == "" || root == "/" {
			root = "."
		}
		cleaned = append(cleaned, root)
	}
	sort.Strings(cleaned)
	for i, outer := range cleaned {
		for _, inner := range cleaned[i+1:] {
			if outer == inner {
				continue
			}
			if outer == "." || strings.HasPrefix(inner, outer+"/") {
				return fmt.Errorf("nested skill root %s is inside %s", inner, outer)
			}
		}
	}
	return nil
}

func skillZipRootRelativeName(cleanRoot, cleanedName string) (string, bool) {
	if cleanRoot == "." {
		return cleanedName, true
	}
	if cleanedName == cleanRoot {
		return "", true
	}
	if strings.HasPrefix(cleanedName, cleanRoot+"/") {
		return strings.TrimPrefix(cleanedName, cleanRoot+"/"), true
	}
	return "", false
}

func sanitizedSkillZipFileMode(mode os.FileMode) os.FileMode {
	perm := mode.Perm()
	if perm == 0 {
		return 0o600
	}
	sanitized := perm & 0o700
	sanitized |= 0o600
	if perm&0o111 != 0 {
		sanitized |= 0o100
	}
	return sanitized
}

func readZipFileLimited(f *zip.File, limit int) ([]byte, error) {
	if f.UncompressedSize64 > uint64(limit) {
		return nil, fmt.Errorf("skill zip entry too large: %s exceeds %d bytes", f.Name, limit)
	}
	rc, err := f.Open()
	if err != nil {
		return nil, err
	}
	defer rc.Close()
	return readAllWithLimit(rc, int64(limit), fmt.Sprintf("skill zip entry too large: %s exceeds %d bytes", f.Name, limit))
}

func readAllWithLimit(reader io.Reader, limit int64, message string) ([]byte, error) {
	limited := io.LimitReader(reader, limit+1)
	data, err := io.ReadAll(limited)
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, errors.New(message)
	}
	return data, nil
}

func prepareSkillZipDestination(globalDest string) (string, error) {
	cleaned := filepath.Clean(strings.TrimSpace(globalDest))
	if cleaned == "" || cleaned == "." {
		return "", errors.New("skill destination is required")
	}
	if info, err := os.Lstat(cleaned); err == nil {
		if info.Mode()&os.ModeSymlink != 0 {
			return "", fmt.Errorf("skill destination must not be a symlink: %s", cleaned)
		}
		if !info.IsDir() {
			return "", fmt.Errorf("skill destination is not a directory: %s", cleaned)
		}
	} else if !os.IsNotExist(err) {
		return "", err
	}
	resolved := canonicalManagedPath(cleaned)
	if err := fileutil.MkdirAllNoSymlink(resolved, 0o755); err != nil {
		return "", err
	}
	if info, err := os.Lstat(resolved); err != nil {
		return "", err
	} else if info.Mode()&os.ModeSymlink != 0 {
		return "", fmt.Errorf("skill destination must not be a symlink: %s", resolved)
	} else if !info.IsDir() {
		return "", fmt.Errorf("skill destination is not a directory: %s", resolved)
	}
	return resolved, nil
}

func cleanZipEntryName(name string) (string, error) {
	original := name
	name = strings.TrimSpace(strings.ReplaceAll(name, "\\", "/"))
	if name == "" {
		return "", fmt.Errorf("invalid empty zip entry name")
	}
	if strings.HasPrefix(name, "/") || (len(name) >= 2 && name[1] == ':') {
		return "", fmt.Errorf("zip entry uses absolute path: %s", original)
	}
	cleaned := path.Clean(name)
	if cleaned == "." || cleaned == ".." || strings.HasPrefix(cleaned, "../") {
		return "", fmt.Errorf("zip entry uses path traversal: %s", original)
	}
	return cleaned, nil
}

func pathWithinRoot(root, target string) bool {
	root = filepath.Clean(root)
	target = filepath.Clean(target)
	rel, err := filepath.Rel(root, target)
	if err != nil {
		return false
	}
	return rel == "." || (rel != "" && rel != ".." && !strings.HasPrefix(rel, ".."+string(os.PathSeparator)) && !filepath.IsAbs(rel))
}

func sanitizeDirName(s string) string {
	var b strings.Builder
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
			b.WriteRune(r)
		} else {
			b.WriteRune('_')
		}
	}
	return b.String()
}

func extractSkillNameFromMd(data []byte) string {
	// Reuse the canonical parser so uploaded skills whose name/description use
	// YAML block scalars or CRLF still resolve a correct target directory name.
	meta, err := skills.ParseManifest(data)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(meta.Name)
}

func (s *Service) handleUploadSkill(w http.ResponseWriter, r *http.Request) {
	cfg, err := s.configSnapshot()
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	if len(cfg.Skills.Dirs) == 0 {
		writeError(w, http.StatusInternalServerError, errors.New("no skill directory configured"))
		return
	}
	if r.Body == nil || r.Body == http.NoBody {
		writeError(w, http.StatusBadRequest, errors.New("skill upload request body is required"))
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxSkillUploadBytes)
	if err := r.ParseMultipartForm(8 << 20); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	file, _, err := r.FormFile("file")
	if err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	defer file.Close()

	_, rawManagedDir, ok := firstConfiguredSkillDir(cfg.Skills.Dirs)
	if !ok {
		writeError(w, http.StatusInternalServerError, errors.New("no skill directory configured"))
		return
	}
	dest, err := resolveManagedSkillDir(rawManagedDir)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	if err := fileutil.MkdirAllNoSymlink(dest, 0o755); err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}

	tmpFile, err := fileutil.CreateTempNoSymlink(os.TempDir(), "skill-upload-*.zip")
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	tmpPath := tmpFile.Name()
	if err := fileutil.RemoveFileNoSymlink(tmpPath); err != nil {
		_ = tmpFile.Close()
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	defer tmpFile.Close()
	written, err := io.Copy(tmpFile, io.LimitReader(file, maxSkillUploadBytes+1))
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	if written > maxSkillUploadBytes {
		writeError(w, http.StatusRequestEntityTooLarge, fmt.Errorf("skill upload exceeds %d bytes", maxSkillUploadBytes))
		return
	}
	if beforeSkillUploadTempProcess != nil {
		if err := beforeSkillUploadTempProcess(tmpPath); err != nil {
			writeError(w, http.StatusInternalServerError, err)
			return
		}
	}

	if err := s.ensureAuditLogWritable(); err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	installTx, err := processSkillZipTransactionReader(tmpFile, written, dest)
	if err != nil {
		writeError(w, skillUploadProcessErrorStatus(err), err)
		return
	}
	if err := s.appendAuditEvent("web.skill.install", map[string]any{
		"skill_dir":       dest,
		"installed_count": installTx.Count(),
	}); err != nil {
		if rollbackErr := installTx.Rollback(); rollbackErr != nil {
			writeError(w, http.StatusInternalServerError, fmt.Errorf("restore skill install after audit error %v: %w", err, rollbackErr))
			return
		}
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	if err := installTx.Finalize(); err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{"success": true, "installed_count": installTx.Count()})
}

func (s *Service) handleUninstallSkill(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, errors.New("method not allowed"))
		return
	}
	if !decodeOptionalEmptyJSONRequest(w, r) {
		return
	}
	cfg, err := s.configSnapshot()
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	if len(cfg.Skills.Dirs) == 0 {
		writeError(w, http.StatusInternalServerError, errors.New("no skill directory configured"))
		return
	}
	parts := strings.Split(r.URL.Path, "/")
	if len(parts) != 5 || parts[1] != "api" || parts[2] != "skills" || parts[4] != "uninstall" {
		writeError(w, http.StatusBadRequest, errors.New("invalid path format"))
		return
	}
	skillID := parts[3]
	if !manageableSkillID(skillID) {
		writeError(w, http.StatusBadRequest, errors.New("invalid skill id"))
		return
	}

	_, rawManagedDir, ok := firstConfiguredSkillDir(cfg.Skills.Dirs)
	if !ok {
		writeError(w, http.StatusInternalServerError, errors.New("no skill directory configured"))
		return
	}
	rootDir, err := resolveManagedSkillDir(rawManagedDir)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	targetDir := filepath.Join(rootDir, skillID)
	if !pathWithinRoot(rootDir, targetDir) {
		writeError(w, http.StatusForbidden, errors.New("access denied"))
		return
	}
	if filepath.Dir(targetDir) != rootDir {
		writeError(w, http.StatusForbidden, errors.New("skill must be a direct child of the skill root"))
		return
	}
	if _, _, err := fileutil.ReadRegularFileNoSymlink(filepath.Join(targetDir, "SKILL.md")); err != nil {
		writeError(w, http.StatusBadRequest, errors.New("target is not an installed skill"))
		return
	}

	if err := s.ensureAuditLogWritable(); err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	removeTx, err := removeSkillDirTransaction(rootDir, targetDir)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	if err := s.appendAuditEvent("web.skill.uninstall", map[string]any{
		"skill_id":  skillID,
		"skill_dir": targetDir,
	}); err != nil {
		if rollbackErr := removeTx.Rollback(); rollbackErr != nil {
			writeError(w, http.StatusInternalServerError, fmt.Errorf("restore skill uninstall after audit error %v: %w", err, rollbackErr))
			return
		}
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	if err := removeTx.Finalize(); err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"success": true})
}

type skillRemoveTransaction struct {
	targetPath string
	backupPath string
}

func removeSkillDirTransaction(rootDir, targetDir string) (*skillRemoveTransaction, error) {
	if !pathWithinRoot(rootDir, targetDir) || filepath.Dir(targetDir) != rootDir {
		return nil, fmt.Errorf("invalid skill target: %s", targetDir)
	}
	info, err := os.Lstat(targetDir)
	if err != nil {
		return nil, err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return nil, fmt.Errorf("refusing to remove symlinked skill directory: %s", targetDir)
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("refusing to remove non-directory skill path: %s", targetDir)
	}
	backupPath, err := reserveSkillBackupPath(rootDir, filepath.Base(targetDir))
	if err != nil {
		return nil, err
	}
	if err := fileutil.RenameDirNoSymlink(targetDir, backupPath); err != nil {
		return nil, err
	}
	return &skillRemoveTransaction{targetPath: targetDir, backupPath: backupPath}, nil
}

func (tx *skillRemoveTransaction) Finalize() error {
	if tx == nil || tx.backupPath == "" {
		return nil
	}
	if err := fileutil.RemoveDirAllNoSymlink(tx.backupPath); err != nil {
		return err
	}
	tx.backupPath = ""
	return nil
}

func (tx *skillRemoveTransaction) Rollback() error {
	if tx == nil || tx.backupPath == "" {
		return nil
	}
	if err := fileutil.RenameDirNoSymlink(tx.backupPath, tx.targetPath); err != nil {
		return err
	}
	tx.backupPath = ""
	return nil
}

func (s *Service) listDirectory(root, browseRoot, current string, policy *webFileBrowserReadPolicy) ([]any, error) {
	entries, err := os.ReadDir(current)
	if err != nil {
		return nil, err
	}
	sort.Slice(entries, func(i, j int) bool {
		if entries[i].IsDir() != entries[j].IsDir() {
			return entries[i].IsDir()
		}
		return strings.ToLower(entries[i].Name()) < strings.ToLower(entries[j].Name())
	})
	tree := []any{}
	if current != browseRoot {
		parent := filepath.Dir(current)
		parentRel, _ := filepath.Rel(root, parent)
		if parentRel == "." {
			parentRel = ""
		}
		tree = append(tree, map[string]any{
			"name":       "..",
			"path":       parentRel,
			"type":       "directory",
			"navigation": "parent",
		})
	}
	for _, entry := range entries {
		if entry.Name() == "node_modules" || webFileBrowserNameDenied(entry.Name()) {
			continue
		}
		fullPath := filepath.Join(current, entry.Name())
		resolvedPath, err := tools.ResolveWorkspacePath(browseRoot, fullPath)
		if err != nil {
			continue
		}
		if policy.targetDenied(resolvedPath) {
			continue
		}
		relPath, _ := filepath.Rel(root, fullPath)
		if relPath == "." {
			relPath = ""
		}
		node := map[string]any{
			"name": entry.Name(),
			"path": relPath,
		}
		if entry.IsDir() {
			node["type"] = "directory"
		} else {
			node["type"] = "file"
		}
		// Display-only metadata from the directory entry itself (no symlink
		// follow); omitted when the entry vanished between ReadDir and Info.
		if info, infoErr := entry.Info(); infoErr == nil {
			if info.Mode().IsRegular() {
				node["size"] = info.Size()
			}
			node["modified_at"] = info.ModTime().UTC().Format(time.RFC3339)
		}
		tree = append(tree, node)
	}
	return tree, nil
}

type webFileBrowserReadPolicy struct {
	workspaceRoot string
	browseRoot    string

	workspaceAliasOnce    sync.Once
	workspaceAliasTargets []string
}

func newWebFileBrowserReadPolicy(workspaceRoot, browseRoot string) *webFileBrowserReadPolicy {
	return &webFileBrowserReadPolicy{
		workspaceRoot: filepath.Clean(workspaceRoot),
		browseRoot:    filepath.Clean(browseRoot),
	}
}

func (p *webFileBrowserReadPolicy) targetDenied(target string) bool {
	if p == nil {
		return true
	}
	target = filepath.Clean(target)
	if webFileBrowserPathDenied(p.browseRoot, target) {
		return true
	}
	if pathWithinRoot(p.workspaceRoot, target) {
		if webFileBrowserPathDenied(p.workspaceRoot, target) {
			return true
		}
		if p.workspaceAliasTargetDenied(target) {
			return true
		}
	}
	return false
}

func (p *webFileBrowserReadPolicy) workspaceAliasTargetDenied(target string) bool {
	p.workspaceAliasOnce.Do(p.loadWorkspaceAliasTargets)
	for _, aliasTarget := range p.workspaceAliasTargets {
		if pathWithinRoot(aliasTarget, target) {
			return true
		}
	}
	return false
}

func (p *webFileBrowserReadPolicy) loadWorkspaceAliasTargets() {
	seen := map[string]struct{}{}
	_ = filepath.WalkDir(p.workspaceRoot, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil || entry == nil || filepath.Clean(path) == p.workspaceRoot {
			return nil
		}
		if entry.Type()&fs.ModeSymlink == 0 {
			return nil
		}
		rel, err := filepath.Rel(p.workspaceRoot, path)
		if err != nil {
			return nil
		}
		candidates := webFileBrowserSensitiveAliasCandidates(p.workspaceRoot, rel)
		for _, candidate := range candidates {
			resolved, err := tools.ResolveWorkspacePath(p.workspaceRoot, candidate)
			if err != nil || !pathWithinRoot(p.workspaceRoot, resolved) {
				continue
			}
			resolved = filepath.Clean(resolved)
			if _, ok := seen[resolved]; ok {
				continue
			}
			seen[resolved] = struct{}{}
			p.workspaceAliasTargets = append(p.workspaceAliasTargets, resolved)
		}
		return nil
	})
}

func webFileBrowserSensitiveAliasCandidates(root, rel string) []string {
	cleanRel := filepath.Clean(rel)
	if cleanRel == "." || cleanRel == "" {
		return nil
	}
	var candidates []string
	if webFileBrowserPathDenied(root, filepath.Join(root, cleanRel)) {
		candidates = append(candidates, cleanRel)
	}
	candidates = append(candidates, webFileBrowserSensitiveAliasChildCandidates(cleanRel)...)
	return candidates
}

var webFileBrowserSensitiveChildPathPatterns = [][]string{
	{".m2", "settings.xml"},
	{".m2", "settings-security.xml"},
	{".gradle", "gradle.properties"},
	{".nuget", "NuGet.Config"},
	{".pip", "pip.conf"},
	{".config", "gcloud"},
	{".config", "pip", "pip.conf"},
}

func webFileBrowserSensitiveAliasChildCandidates(rel string) []string {
	displayRel := filepath.ToSlash(filepath.Clean(rel))
	if displayRel == "." || displayRel == "" {
		return nil
	}
	relParts := strings.Split(displayRel, "/")
	var candidates []string
	for _, pattern := range webFileBrowserSensitiveChildPathPatterns {
		for prefixLen := 1; prefixLen < len(pattern); prefixLen++ {
			if len(relParts) < prefixLen {
				continue
			}
			if !webFileBrowserPathPartsEqualFold(relParts[len(relParts)-prefixLen:], pattern[:prefixLen]) {
				continue
			}
			parts := append([]string{}, relParts...)
			parts = append(parts, pattern[prefixLen:]...)
			candidates = append(candidates, filepath.FromSlash(strings.Join(parts, "/")))
		}
	}
	return candidates
}

func webFileBrowserPathPartsEqualFold(left, right []string) bool {
	if len(left) != len(right) {
		return false
	}
	for i := range left {
		if !strings.EqualFold(strings.TrimSpace(left[i]), strings.TrimSpace(right[i])) {
			return false
		}
	}
	return true
}

func webFileBrowserPathDenied(root, target string) bool {
	rel, err := filepath.Rel(root, target)
	if err != nil {
		return true
	}
	rel = filepath.ToSlash(filepath.Clean(rel))
	if rel == "." || rel == "" {
		return false
	}
	parts := strings.Split(rel, "/")
	for _, part := range parts {
		if webFileBrowserNameDenied(part) {
			return true
		}
	}
	if webFileBrowserCloudCredentialPathDenied(parts) {
		return true
	}
	if webFileBrowserPackageCredentialPathDenied(parts) {
		return true
	}
	return false
}

func webFileBrowserNameDenied(name string) bool {
	name = strings.ToLower(strings.TrimSpace(name))
	if name == "" {
		return false
	}
	switch name {
	case ".git", ".aegis-agent", ".ssh", ".aws", ".azure", ".oci", ".gnupg", ".kube", ".docker",
		"credentials":
		return true
	case ".envrc", ".npmrc", ".netrc", "_netrc", ".pypirc", ".git-credentials", ".dockercfg":
		return true
	case ".yarnrc", ".yarnrc.yml", ".pnpmrc":
		return true
	case ".env":
		return true
	case ".env.example", ".env.sample", ".env.template":
		return false
	default:
		return strings.HasPrefix(name, ".env.") ||
			webFileBrowserPrivateKeyNameDenied(name) ||
			webFileBrowserCredentialNameDenied(name)
	}
}

func webFileBrowserCloudCredentialPathDenied(parts []string) bool {
	for i := 0; i+1 < len(parts); i++ {
		if strings.EqualFold(strings.TrimSpace(parts[i]), ".config") &&
			strings.EqualFold(strings.TrimSpace(parts[i+1]), "gcloud") {
			return true
		}
	}
	return false
}

func webFileBrowserPackageCredentialPathDenied(parts []string) bool {
	lowerParts := make([]string, 0, len(parts))
	for _, part := range parts {
		lowerParts = append(lowerParts, strings.ToLower(strings.TrimSpace(part)))
	}
	for i := 0; i+1 < len(lowerParts); i++ {
		dir := lowerParts[i]
		name := lowerParts[i+1]
		switch dir {
		case ".m2":
			if name == "settings.xml" || name == "settings-security.xml" {
				return true
			}
		case ".gradle":
			if name == "gradle.properties" {
				return true
			}
		case ".nuget":
			if name == "nuget.config" {
				return true
			}
		case ".pip":
			if name == "pip.conf" {
				return true
			}
		}
		if i+2 < len(lowerParts) && dir == ".config" && name == "pip" && lowerParts[i+2] == "pip.conf" {
			return true
		}
	}
	return false
}

func webFileBrowserPrivateKeyNameDenied(name string) bool {
	if name == "identity" || strings.HasPrefix(name, "id_") {
		return true
	}
	if strings.Contains(name, "private_key") || strings.Contains(name, "private-key") {
		return true
	}
	switch {
	case strings.HasSuffix(name, ".pem"),
		strings.HasSuffix(name, ".key"),
		strings.HasSuffix(name, ".p12"),
		strings.HasSuffix(name, ".pfx"):
		return true
	default:
		return false
	}
}

func webFileBrowserCredentialNameDenied(name string) bool {
	return strings.Contains(name, "client_secret") ||
		strings.Contains(name, "client-secret") ||
		strings.Contains(name, "service_account") ||
		strings.Contains(name, "service-account") ||
		strings.HasPrefix(name, "credentials.") ||
		strings.HasSuffix(name, "_credentials.json") ||
		strings.HasSuffix(name, "-credentials.json") ||
		strings.HasSuffix(name, ".credentials")
}

func (s *Service) hasActiveHandle(sessionID string) bool {
	s.pruneInactiveHandles()
	s.mu.RLock()
	defer s.mu.RUnlock()
	_, ok := s.handles[sessionID]
	return ok
}

func (s *Service) waitForSettlingActiveHandle(ctx context.Context, sessionID, stateUpdatedAt string) bool {
	s.pruneInactiveHandles()
	s.mu.RLock()
	handle, ok := s.handles[sessionID]
	s.mu.RUnlock()
	if !ok {
		return true
	}
	if !handleStartedNoLaterThanState(handle.startedAt, stateUpdatedAt) {
		return false
	}

	timer := time.NewTimer(continueHandleSettleWait)
	defer timer.Stop()
	ticker := time.NewTicker(continueHandleSettlePoll)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return false
		case <-timer.C:
			return false
		case <-ticker.C:
			s.mu.RLock()
			current, exists := s.handles[sessionID]
			s.mu.RUnlock()
			if !exists {
				return true
			}
			if current != handle {
				return false
			}
		}
	}
}

func handleStartedNoLaterThanState(handleStartedAt, stateUpdatedAt string) bool {
	handleStarted, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(handleStartedAt))
	if err != nil {
		return false
	}
	stateUpdated, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(stateUpdatedAt))
	if err != nil {
		return false
	}
	return !handleStarted.After(stateUpdated)
}

func (s *Service) activeHandleOwner(sessionID, sessionStatus string, eventsList []events.Event) ActiveHandleOwner {
	s.pruneInactiveHandles()
	s.mu.RLock()
	handle, ok := s.handles[sessionID]
	s.mu.RUnlock()
	if ok {
		return ActiveHandleOwner{
			State:                 "current_process",
			OwnedByCurrentProcess: true,
			ProcessStartID:        handle.processStartID,
			PID:                   handle.pid,
			StartedAt:             handle.startedAt,
			Action:                "interrupt and stop are available from this web console process",
		}
	}

	owner := latestActiveOwnerFromEvents(eventsList)
	if sessionStatus == session.StatusRunning {
		if ownerEventTypeIsRelease(owner.EventType) {
			owner.State = "settled"
			owner.OwnedByCurrentProcess = false
			owner.Action = "refresh the session or continue it if the current state is resumable"
			return owner
		}
		owner.State = "running_not_owned"
		owner.OwnedByCurrentProcess = false
		switch {
		case ownerProcessKnownDead(owner):
			owner.Action = "the recorded owner process is no longer running; stop or delete can reconcile this orphaned run"
		case ownerEventTypeIsAcquire(owner.EventType):
			owner.Action = "stop and interrupt queue a durable interrupt steer for the owning process; continue after the active run settles"
		default:
			owner.Action = "no run owner event was recorded; stop, delete, ?force=true, or 'aegis-agent sessions reconcile' can recover this run if stalled"
		}
		return owner
	}
	owner.State = "settled"
	owner.OwnedByCurrentProcess = false
	owner.Action = "refresh the session or continue it if the current state is resumable"
	return owner
}

func latestActiveOwnerFromEvents(eventsList []events.Event) ActiveHandleOwner {
	for i := len(eventsList) - 1; i >= 0; i-- {
		evt := eventsList[i]
		if !ownerEventTypeIsAcquire(evt.Type) && !ownerEventTypeIsRelease(evt.Type) {
			continue
		}
		owner := ActiveHandleOwner{
			EventType:      evt.Type,
			ProcessStartID: eventString(evt.Data, "process_start_id"),
			PID:            eventInt(evt.Data, "pid"),
			StartedAt:      eventString(evt.Data, "started_at"),
			ReleasedAt:     eventString(evt.Data, "released_at"),
			LastEventAt:    evt.Time,
		}
		return owner
	}
	return ActiveHandleOwner{}
}

// hasAnyActiveHandle reports live handles, starts that have not yet promoted
// to a handle, and launches still validating; clear must refuse all of them.
func (s *Service) hasAnyActiveHandle() bool {
	s.pruneInactiveHandles()
	s.mu.RLock()
	defer s.mu.RUnlock()
	return len(s.handles) > 0 || len(s.pendingStarts) > 0 || len(s.launching) > 0
}

// hasActiveTreeHandle reports whether sessionID itself or any descendant
// holds a live handle in this process. A run blocked in Plan Mode
// request_user_input keeps its handle while its state is awaiting_input, so
// the running-status check alone does not cover it.
func (s *Service) hasActiveTreeHandle(sessionID string) (bool, error) {
	handles, err := s.activeDescendantHandles(sessionID)
	if err != nil {
		return false, err
	}
	return len(handles) > 0 || s.hasActiveHandle(sessionID), nil
}

func (s *Service) activeDescendantHandles(sessionID string) ([]*launchHandle, error) {
	s.pruneInactiveHandles()
	s.mu.RLock()
	handles := make(map[string]*launchHandle, len(s.handles))
	for id, handle := range s.handles {
		handles[id] = handle
	}
	s.mu.RUnlock()
	if len(handles) == 0 {
		return nil, nil
	}
	items, _, err := s.store.ListPage(1000000, 0)
	if err != nil {
		return nil, err
	}
	targets := sessionTreeTargetIDs(sessionID, items)
	out := make([]*launchHandle, 0, len(handles))
	for id, handle := range handles {
		if id == sessionID {
			continue
		}
		if _, ok := targets[id]; ok {
			out = append(out, handle)
		}
	}
	return out, nil
}

func (s *Service) stopActiveDescendantSessions(sessionID string) (int, error) {
	handles, err := s.activeDescendantHandles(sessionID)
	if err != nil {
		return 0, err
	}
	stopped := 0
	for _, handle := range handles {
		if err := handle.runner.InterruptWithReason(handle.sessionID, "manual_stop"); err != nil {
			state, loadErr := s.store.LoadState(handle.sessionID)
			if loadErr == nil && state.Status != session.StatusRunning {
				continue
			}
			return stopped, fmt.Errorf("stop descendant session %s: %w", handle.sessionID, err)
		}
		stopped++
	}
	return stopped, nil
}

func (s *Service) stopDescendantSessionsAndJobs(sessionID string) (int, error) {
	return s.stopDescendantSessionsAndJobsWithOptions(sessionID, false)
}

func (s *Service) stopDescendantSessionsAndJobsWithOptions(sessionID string, forceMissingOwner bool) (int, error) {
	stopped, err := s.stopActiveDescendantSessions(sessionID)
	if err != nil {
		return stopped, err
	}
	items, _, err := s.store.ListPage(1000000, 0)
	if err != nil {
		return stopped, err
	}
	targets := sessionTreeTargetIDs(sessionID, items)
	ids := make([]string, 0, len(targets))
	for id := range targets {
		if id == sessionID {
			continue
		}
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		if s.hasActiveHandle(id) {
			continue
		}
		reconciled, err := s.reconcileStaleRunningSessionWithOptions(id, "manual_stop", forceMissingOwner)
		if err != nil {
			return stopped, fmt.Errorf("stop descendant session %s: %w", id, err)
		}
		if reconciled {
			stopped++
		}
	}
	jobs, _, err := s.store.ListJobsPage(1000000, 0)
	if err != nil {
		return stopped, err
	}
	for _, job := range jobs {
		if !queueJobBelongsToTargets(job, targets) || job.Status != session.QueueStatusQueued {
			continue
		}
		blocked, err := s.store.BlockQueuedJobForParentStop(job.ID, job.ParentSessionID)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) || strings.Contains(err.Error(), "cannot be blocked before worker claim") {
				continue
			}
			return stopped, fmt.Errorf("stop queued descendant job %s: %w", job.ID, err)
		}
		stopped++
		if strings.TrimSpace(blocked.ParentSessionID) != "" {
			if err := s.store.EnsureBackgroundNotification(blocked.ParentSessionID, session.NewBackgroundNotification(blocked)); err != nil {
				return stopped, fmt.Errorf("notify parent-stopped job %s: %w", blocked.ID, err)
			}
			if err := s.store.AppendEvent(blocked.ParentSessionID, events.New(blocked.ParentSessionID, "queue.job.parent_stopped", "webconsole", map[string]any{
				"job_id":     blocked.ID,
				"status":     blocked.Status,
				"last_error": blocked.LastError,
			})); err != nil {
				return stopped, fmt.Errorf("record parent-stopped job %s: %w", blocked.ID, err)
			}
		}
	}
	return stopped, nil
}

func queueJobBelongsToTargets(job session.QueueJob, targets map[string]struct{}) bool {
	if len(targets) == 0 {
		return false
	}
	if _, ok := targets[job.ParentSessionID]; ok {
		return true
	}
	if _, ok := targets[job.SessionID]; ok {
		return true
	}
	if _, ok := targets[job.RootSessionID]; ok {
		return true
	}
	return false
}

func (s *Service) pruneInactiveHandles() {
	s.mu.RLock()
	handles := make(map[string]*launchHandle, len(s.handles))
	for id, handle := range s.handles {
		handles[id] = handle
	}
	s.mu.RUnlock()
	if len(handles) == 0 {
		return
	}
	stale := make(map[string]*launchHandle, len(handles))
	for id, handle := range handles {
		state, err := s.store.LoadState(id)
		if err != nil {
			continue
		}
		if currentProcessHandleCanBePruned(state.Status) && handleStartedNoLaterThanState(handle.startedAt, state.UpdatedAt) {
			stale[id] = handle
		}
	}
	if len(stale) == 0 {
		return
	}
	s.removeMatchingInactiveHandles(stale)
}

func (s *Service) removeMatchingInactiveHandles(stale map[string]*launchHandle) []*launchHandle {
	s.mu.Lock()
	prunedHandles := make([]*launchHandle, 0, len(stale))
	for id, staleHandle := range stale {
		if handle, ok := s.handles[id]; ok && handle == staleHandle {
			_ = s.recordLaunchHandleEvent(handle, "webconsole.handle.released", map[string]any{"reason": "pruned_terminal_state"})
			prunedHandles = append(prunedHandles, handle)
			delete(s.handles, id)
		}
	}
	s.mu.Unlock()
	return prunedHandles
}

func currentProcessHandleCanBePruned(status string) bool {
	return status == session.StatusCompleted || status == session.StatusCancelled || status == session.StatusFailed
}

func (s *Service) reconcileStaleRunningSessionTree(sessionID, pauseReason string, forceMissingOwner bool) error {
	items, _, err := s.store.ListPage(1000000, 0)
	if err != nil {
		return err
	}
	targets := sessionTreeTargetIDs(sessionID, items)
	ids := make([]string, 0, len(targets))
	for id := range targets {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		if _, err := s.reconcileStaleRunningSessionWithOptions(id, pauseReason, forceMissingOwner); err != nil {
			return err
		}
	}
	return nil
}

const staleMissingOwnerGrace = 5 * time.Second

func (s *goalMutationService) reconcileStaleRunningSession(sessionID, pauseReason string, forceMissingOwner bool) (bool, error) {
	if s.hasActiveHandle(sessionID) {
		return false, nil
	}
	state, err := s.store.LoadState(sessionID)
	if err != nil {
		return false, err
	}
	if state.Status != session.StatusRunning {
		return false, nil
	}
	deadExecutingApproval := runtime.HasDeadExecutingApprovalOperation(s.store, sessionID, state.RunGeneration)
	canReconcile, err := runtime.CanReconcileApprovalPreparation(s.store, sessionID)
	if err != nil {
		if !errors.Is(err, session.ErrApprovalConflict) {
			return false, err
		}
		manual := pauseReason == "manual_stop" || pauseReason == "manual_interrupt" || pauseReason == "delete_session"
		autoDeadApproval := pauseReason == queueReaperPauseReason && deadExecutingApproval
		if !manual && !autoDeadApproval {
			return false, err
		}
		canReconcile = true
	}
	if !canReconcile {
		return false, nil
	}
	eventsList, err := s.store.LoadEvents(sessionID)
	if err != nil {
		return false, err
	}
	owner := effectiveRunningOwner(latestActiveOwnerFromEvents(eventsList), state)
	if !staleRunningOwnerCanBeReconciledAt(owner, state, time.Now().UTC(), forceMissingOwner || deadExecutingApproval) {
		return false, nil
	}
	effectivePauseReason := pauseReason
	approvalRecovery := deadExecutingApproval
	if pauseReason == queueReaperPauseReason {
		if deadExecutingApproval {
			effectivePauseReason = "stale_owner_reconciled_approval_recovery"
		} else if owner.EventType == "" {
			effectivePauseReason = "stale_owner_missing"
		}
	}
	requests, err := s.store.LoadSteerRequests(sessionID)
	if err != nil {
		return false, err
	}

	previousState := state
	previousEvents := append([]events.Event(nil), eventsList...)
	previousRequests := append([]session.SteerRequest(nil), requests...)
	state.Status = session.StatusPaused
	state.Phase = "interrupt"
	state.PauseReason = effectivePauseReason
	state.LastError = ""
	committed, saved, err := s.store.SwapStateIfCurrent(sessionID, previousState, state)
	if err != nil {
		return false, err
	}
	if !saved {
		return false, session.ErrApprovalConflict
	}

	released := events.New(sessionID, "webconsole.handle.released", "webconsole", map[string]any{
		"source":            "webconsole",
		"process_start_id":  owner.ProcessStartID,
		"pid":               owner.PID,
		"started_at":        owner.StartedAt,
		"released_at":       nowString(),
		"reason":            "stale_owner_reconciled",
		"missing_owner":     owner.EventType == "",
		"previous_event_at": owner.LastEventAt,
	})
	if err := s.store.AppendEvent(sessionID, released); err != nil {
		return false, s.restoreStaleRunningSessionReconcile(sessionID, previousState, previousEvents, previousRequests, err, committed)
	}
	paused := events.New(sessionID, "session.paused", "interrupt", map[string]any{
		"reason":             effectivePauseReason,
		"source":             "webconsole",
		"reconciled":         true,
		"reconciled_from":    "stale_webconsole_owner",
		"owner_process_id":   owner.PID,
		"owner_process_dead": ownerProcessKnownDead(owner),
		"missing_owner":      owner.EventType == "",
		"approval_recovery":  approvalRecovery,
		"process_start_id":   owner.ProcessStartID,
	})
	if err := s.store.AppendEvent(sessionID, paused); err != nil {
		return false, s.restoreStaleRunningSessionReconcile(sessionID, previousState, previousEvents, previousRequests, err, committed)
	}
	if _, err := s.rejectPendingStopFallbackSteers(sessionID, requests, effectivePauseReason, &committed); err != nil {
		return false, s.restoreStaleRunningSessionReconcile(sessionID, previousState, previousEvents, previousRequests, err, committed)
	}
	return true, nil
}

func (s *Service) rejectStopFallbackSteersForPausedStop(sessionID, pauseReason string) (bool, error) {
	state, err := s.store.LoadState(sessionID)
	if err != nil {
		return false, err
	}
	if state.Status != session.StatusPaused || state.PauseReason != pauseReason {
		return false, nil
	}
	eventsList, err := s.store.LoadEvents(sessionID)
	if err != nil {
		return false, err
	}
	requests, err := s.store.LoadSteerRequests(sessionID)
	if err != nil {
		return false, err
	}
	previousState := state
	previousEvents := append([]events.Event(nil), eventsList...)
	previousRequests := append([]session.SteerRequest(nil), requests...)
	changed, err := s.rejectPendingStopFallbackSteers(sessionID, requests, pauseReason)
	if err != nil {
		return false, s.restoreStaleRunningSessionReconcile(sessionID, previousState, previousEvents, previousRequests, err)
	}
	return changed, nil
}

func (s *Service) rejectPendingStopFallbackSteers(sessionID string, requests []session.SteerRequest, pauseReason string, expected ...*session.State) (bool, error) {
	rejectedEvents := make([]events.Event, 0)
	changed := false
	for i := range requests {
		if requests[i].Status != session.SteerStatusPending && requests[i].Status != session.SteerStatusDeferred {
			continue
		}
		if !isStopFallbackSteerRequest(requests[i]) {
			continue
		}
		requests[i].Status = session.SteerStatusRejected
		changed = true
		rejectedEvents = append(rejectedEvents, events.New(sessionID, "session.steer.rejected", "control", map[string]any{
			"id":                 requests[i].ID,
			"interrupt":          requests[i].Interrupt,
			"reason":             "stale_owner_stop_reconciled",
			"pause_reason":       pauseReason,
			"reconciled_session": true,
		}))
	}
	if !changed {
		return false, nil
	}
	if err := s.store.UpdateSteerRequests(sessionID, requests); err != nil {
		return false, err
	}
	if len(expected) > 0 {
		updated, saved, err := s.store.SwapStateIfCurrent(sessionID, *expected[0], *expected[0])
		if err != nil {
			return false, err
		}
		if !saved {
			return false, session.ErrApprovalConflict
		}
		*expected[0] = updated
	} else {
		if _, err := s.store.RefreshPendingSteerCount(sessionID); err != nil {
			return false, err
		}
	}
	if err := s.store.AppendEvents(sessionID, rejectedEvents); err != nil {
		return false, err
	}
	return true, nil
}

func isStopFallbackSteerRequest(request session.SteerRequest) bool {
	return request.Interrupt && strings.TrimSpace(request.Text) == stopFallbackSteerMessage
}

func (s *goalMutationService) restoreStaleRunningSessionReconcile(sessionID string, previousState session.State, previousEvents []events.Event, previousRequests []session.SteerRequest, cause error, expected ...session.State) error {
	if len(expected) > 0 {
		// Restore running before rollback so a normal continue cannot claim the
		// temporary paused state while its control facts are being restored.
		saved, err := s.store.SaveStateIfCurrent(sessionID, expected[0], previousState)
		if err != nil {
			return errors.Join(cause, err)
		}
		if !saved {
			return errors.Join(cause, session.ErrApprovalConflict)
		}
	}
	if err := s.store.RestoreEvents(sessionID, previousEvents); err != nil {
		return fmt.Errorf("restore events after stale session reconcile error %v: %w", cause, err)
	}
	if err := s.store.UpdateSteerRequests(sessionID, previousRequests); err != nil {
		return fmt.Errorf("restore steer requests after stale session reconcile error %v: %w", cause, err)
	}
	if len(expected) == 0 {
		if err := s.store.SaveState(sessionID, previousState); err != nil {
			return fmt.Errorf("restore state after stale session reconcile error %v: %w", cause, err)
		}
	}
	return cause
}

// ownerEventTypeIsAcquire reports whether eventType records that a process took
// ownership of a run. Web console handle events and runtime run-owner events are
// both durable owner facts.
func ownerEventTypeIsAcquire(eventType string) bool {
	return eventType == "webconsole.handle.acquired" || runtime.IsRunOwnerAcquireEventType(eventType)
}

// ownerEventTypeIsRelease reports whether eventType records that the owner
// process released the run.
func ownerEventTypeIsRelease(eventType string) bool {
	return eventType == "webconsole.handle.released" || runtime.IsRunOwnerReleaseEventType(eventType)
}

func staleRunningOwnerCanBeReconciled(owner ActiveHandleOwner) bool {
	if ownerEventTypeIsRelease(owner.EventType) {
		return true
	}
	if !ownerEventTypeIsAcquire(owner.EventType) {
		return false
	}
	if ownerIsCurrentProcess(owner) {
		return true
	}
	return ownerProcessKnownDead(owner)
}

func parseRFC3339OwnerTime(raw string) (time.Time, bool) {
	stamp := strings.TrimSpace(raw)
	if stamp == "" {
		return time.Time{}, false
	}
	if parsed, err := time.Parse(time.RFC3339Nano, stamp); err == nil {
		return parsed, true
	}
	if parsed, err := time.Parse(time.RFC3339, stamp); err == nil {
		return parsed, true
	}
	return time.Time{}, false
}

func ownerReleasePredatesState(owner ActiveHandleOwner, state session.State) bool {
	if !ownerEventTypeIsRelease(owner.EventType) {
		return false
	}
	updatedAt, hasStateTime := parseRFC3339OwnerTime(state.UpdatedAt)
	if !hasStateTime {
		return false
	}
	releaseTime, hasReleaseTime := parseRFC3339OwnerTime(owner.ReleasedAt)
	if !hasReleaseTime {
		releaseTime, hasReleaseTime = parseRFC3339OwnerTime(owner.LastEventAt)
	}
	return hasReleaseTime && releaseTime.Before(updatedAt)
}

func effectiveRunningOwner(owner ActiveHandleOwner, state session.State) ActiveHandleOwner {
	if ownerReleasePredatesState(owner, state) {
		return ActiveHandleOwner{}
	}
	return owner
}

func staleRunningOwnerCanBeReconciledAt(owner ActiveHandleOwner, state session.State, now time.Time, forceMissingOwner bool) bool {
	owner = effectiveRunningOwner(owner, state)
	if staleRunningOwnerCanBeReconciled(owner) {
		return true
	}
	if owner.EventType != "" {
		return false
	}
	if forceMissingOwner {
		return true
	}
	updatedAt, hasStateTime := parseRFC3339OwnerTime(state.UpdatedAt)
	if !hasStateTime {
		return true
	}
	return now.Sub(updatedAt) >= staleMissingOwnerGrace
}

// ownerIsCurrentProcess reports whether the durable owner clue names this
// process. The PID is checked next to the process start id so a runtime-written
// owner event from this process is recognized even when its start timestamp
// differs from the Web console handle events.
func ownerIsCurrentProcess(owner ActiveHandleOwner) bool {
	if owner.ProcessStartID != "" && owner.ProcessStartID == webconsoleProcessOwner.processStartID {
		return true
	}
	pid := owner.PID
	if pid <= 0 {
		pid = pidFromProcessStartID(owner.ProcessStartID)
	}
	return pid > 0 && pid == os.Getpid()
}

func ownerProcessKnownDead(owner ActiveHandleOwner) bool {
	pid := owner.PID
	if pid <= 0 {
		pid = pidFromProcessStartID(owner.ProcessStartID)
	}
	if pid <= 0 {
		return false
	}
	return !webconsoleProcessAlive(pid)
}

func pidFromProcessStartID(processStartID string) int {
	pidText, _, ok := strings.Cut(strings.TrimSpace(processStartID), ":")
	if !ok {
		return 0
	}
	pid, err := strconv.Atoi(pidText)
	if err != nil {
		return 0
	}
	return pid
}

func (s *Service) ensureSessionTreeNotLive(sessionID string) error {
	hasRunningSessions, err := s.hasRunningSessions(sessionID)
	if err != nil {
		return err
	}
	if hasRunningSessions {
		return errors.New("cannot delete a running session tree")
	}
	hasUnsettledJobs, err := s.hasUnsafeQueueJobsForSessionDelete(sessionID)
	if err != nil {
		return err
	}
	if hasUnsettledJobs {
		return errors.New("cannot delete a session tree with unsettled queue work")
	}
	return nil
}

func (s *Service) hasUnsafeQueueJobsForSessionDelete(sessionID string) (bool, error) {
	jobs, _, err := s.store.ListJobsPage(1000000, 0)
	if err != nil {
		return false, err
	}
	items, _, err := s.store.ListPage(1000000, 0)
	if err != nil {
		return false, err
	}
	targets := sessionTreeTargetIDs(sessionID, items)
	linkedSessionByJob := make(map[string]string, len(targets))
	for id := range targets {
		meta, loadErr := s.store.LoadMetadata(id)
		if loadErr == nil && strings.TrimSpace(meta.QueueJobID) != "" {
			linkedSessionByJob[meta.QueueJobID] = id
		}
	}
	for _, job := range jobs {
		if !queueJobTargetsSessionTree(job, targets) {
			continue
		}
		if !queueJobIsUnsettled(job.Status) {
			continue
		}
		if job.Status != session.QueueStatusBlocked {
			return true, nil
		}
		linkedSessionID := strings.TrimSpace(job.SessionID)
		if linkedSessionID == "" {
			linkedSessionID = linkedSessionByJob[job.ID]
		}
		if _, ok := targets[linkedSessionID]; !ok {
			return true, nil
		}
		state, loadErr := s.store.LoadState(linkedSessionID)
		if loadErr != nil || (state.Status != session.StatusPaused && state.Status != session.StatusAwaitingInput) {
			return true, nil
		}
	}
	return false, nil
}

func queueJobTargetsSessionTree(job session.QueueJob, targets map[string]struct{}) bool {
	for _, id := range []string{job.ParentSessionID, job.SessionID, job.RootSessionID} {
		if _, ok := targets[id]; ok {
			return true
		}
	}
	return false
}

func (s *Service) hasRunningSessions(sessionID string) (bool, error) {
	items, _, err := s.store.ListPage(1000000, 0)
	if err != nil {
		return false, err
	}
	var targets map[string]struct{}
	if strings.TrimSpace(sessionID) != "" {
		targets = sessionTreeTargetIDs(sessionID, items)
	}
	for _, item := range items {
		if len(targets) > 0 {
			if _, ok := targets[item.ID]; !ok {
				continue
			}
		}
		state, err := s.store.LoadState(item.ID)
		if err != nil {
			continue
		}
		if state.Status == session.StatusRunning {
			return true, nil
		}
	}
	return false, nil
}

func (s *Service) hasUnsettledQueueJobs(sessionID string) (bool, error) {
	jobs, _, err := s.store.ListJobsPage(1000000, 0)
	if err != nil {
		return false, err
	}
	if sessionID == "" {
		for _, job := range jobs {
			if queueJobIsUnsettled(job.Status) {
				return true, nil
			}
		}
		return false, nil
	}

	items, _, err := s.store.ListPage(1000000, 0)
	if err != nil {
		return false, err
	}
	targets := sessionTreeTargetIDs(sessionID, items)
	for _, job := range jobs {
		if !queueJobIsUnsettled(job.Status) {
			continue
		}
		if _, ok := targets[job.ParentSessionID]; ok {
			return true, nil
		}
		if _, ok := targets[job.SessionID]; ok {
			return true, nil
		}
		if _, ok := targets[job.RootSessionID]; ok {
			return true, nil
		}
	}
	return false, nil
}

func queueJobIsUnsettled(status string) bool {
	switch status {
	case session.QueueStatusQueued, session.QueueStatusRunning, session.QueueStatusBlocked:
		return true
	default:
		return false
	}
}

func sessionTreeTargetIDs(sessionID string, items []session.SessionSummary) map[string]struct{} {
	sessionID = strings.TrimSpace(sessionID)
	targets := map[string]struct{}{}
	if sessionID == "" {
		return targets
	}
	targets[sessionID] = struct{}{}
	changed := true
	for changed {
		changed = false
		for _, item := range items {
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
	return targets
}

func (s *Service) handleForSession(sessionID string) (*launchHandle, bool) {
	s.pruneInactiveHandles()
	s.mu.RLock()
	defer s.mu.RUnlock()
	handle, ok := s.handles[sessionID]
	return handle, ok
}

type launchOutcome struct {
	result runtime.RunResult
	err    error
}

func waitForSessionID(sub <-chan events.Event, outcomeCh <-chan launchOutcome) (string, *launchOutcome, error) {
	return waitForSessionIDWithTimeout(sub, outcomeCh, sessionStartObservationTimeout)
}

func waitForSessionIDWithTimeout(sub <-chan events.Event, outcomeCh <-chan launchOutcome, timeoutDuration time.Duration) (string, *launchOutcome, error) {
	timeout := time.NewTimer(timeoutDuration)
	defer timeout.Stop()
	for {
		select {
		case evt := <-sub:
			if evt.Type == "session.created" || evt.Type == "session.started" {
				return evt.SessionID, nil, nil
			}
		case outcome := <-outcomeCh:
			if outcome.result.SessionID != "" {
				return outcome.result.SessionID, &outcome, nil
			}
			if outcome.err != nil {
				return "", &outcome, outcome.err
			}
			return "", &outcome, errors.New("session start returned without session id")
		case <-timeout.C:
			return "", nil, errors.New("timed out waiting for session creation")
		}
	}
}

func goalDraftFromWebRequest(req *GoalDraftRequest, source string) (*session.GoalDraft, error) {
	if req == nil {
		return nil, nil
	}
	if !req.Enabled {
		return nil, nil
	}
	objective := strings.TrimSpace(req.Objective)
	if objective == "" {
		return nil, errors.New("goal objective is required")
	}
	var tokenBudget *int64
	if req.TokenBudget != nil {
		if *req.TokenBudget <= 0 {
			return nil, errors.New("goal token budget must be positive")
		}
		value := *req.TokenBudget
		tokenBudget = &value
	}
	var timeBudgetSeconds *int64
	timeBudgetMinutes := req.ProviderTimeBudgetMinutes
	if timeBudgetMinutes == nil {
		timeBudgetMinutes = req.TimeBudgetMinutes
	}
	if timeBudgetMinutes != nil {
		if *timeBudgetMinutes <= 0 {
			return nil, errors.New("goal provider time budget must be positive")
		}
		value := *timeBudgetMinutes * 60
		timeBudgetSeconds = &value
	}
	draft := &session.GoalDraft{
		Enabled:                   true,
		Mode:                      req.Mode,
		Objective:                 objective,
		SuccessCriteria:           append([]string(nil), req.SuccessCriteria...),
		ValidationPlan:            append([]string(nil), req.ValidationPlan...),
		TokenBudget:               tokenBudget,
		TimeBudgetSeconds:         timeBudgetSeconds,
		Autonomy:                  req.Autonomy,
		RequirePlanApproval:       req.RequirePlanApproval,
		StopOnBudget:              req.StopOnBudget,
		CreateTasksFromPlan:       req.CreateTasksFromPlan,
		Features:                  append([]string(nil), req.Features...),
		Milestones:                append([]string(nil), req.Milestones...),
		Source:                    source,
		AskBeforeLargeChanges:     req.AskBeforeLargeChanges,
		AskBeforeDependencyChange: req.AskBeforeDependencyChange,
	}
	if _, err := session.NewSessionGoalFromDraft("session_web_goal_draft", *draft); err != nil {
		return nil, err
	}
	return draft, nil
}

func isGoalClientError(err error) bool {
	if err == nil {
		return false
	}
	text := err.Error()
	return strings.Contains(text, "goal objective") ||
		strings.Contains(text, "objective exceeds") ||
		strings.Contains(text, "goal token budget") ||
		strings.Contains(text, "goal provider time budget") ||
		strings.Contains(text, "goal time budget") ||
		strings.Contains(text, "invalid goal mode") ||
		strings.Contains(text, "invalid goal status") ||
		strings.Contains(text, "success criteria") ||
		strings.Contains(text, "validation plan item") ||
		strings.Contains(text, "mission requirement") ||
		strings.Contains(text, "mission feature") ||
		strings.Contains(text, "mission milestone") ||
		strings.Contains(text, "mission validation contract item") ||
		strings.Contains(text, "mission role")
}

func isStoreIDClientError(err error) bool {
	if err == nil {
		return false
	}
	text := err.Error()
	return strings.Contains(text, "id is required") ||
		strings.Contains(text, "leading or trailing whitespace is not allowed") ||
		strings.Contains(text, "path separators and traversal are not allowed")
}

func goalDraftFromWebStartRequest(req *GoalDraftRequest, prompt string) (*session.GoalDraft, error) {
	if req == nil || !req.Enabled {
		return nil, nil
	}
	draftReq := *req
	if strings.TrimSpace(draftReq.Objective) == "" {
		draftReq.Objective = prompt
	}
	if strings.TrimSpace(draftReq.Mode) == "" {
		draftReq.Mode = session.GoalModeGoal
	}
	return goalDraftFromWebRequest(&draftReq, session.GoalSourceWeb)
}

func planModeDraftFromWebRequest(req *PlanModeDraftRequest, fallbackObjective string) (*session.PlanModeDraft, error) {
	if req == nil || !req.Enabled {
		return nil, nil
	}
	objective := strings.TrimSpace(req.Objective)
	if objective == "" {
		objective = strings.TrimSpace(fallbackObjective)
	}
	draft := &session.PlanModeDraft{
		Enabled:   true,
		Objective: objective,
		Source:    session.PlanModeSourceWeb,
	}
	if _, err := session.NewPlanModeFromDraft("session_web_planmode_draft", *draft, ""); err != nil {
		return nil, err
	}
	return draft, nil
}

func goalStoreStatus(err error) int {
	if errors.Is(err, fs.ErrNotExist) {
		return http.StatusNotFound
	}
	if isGoalClientError(err) {
		return http.StatusBadRequest
	}
	return http.StatusInternalServerError
}

func goalPatchRequestHasFields(req GoalPatchRequest) bool {
	return req.SuccessCriteria != nil ||
		req.ValidationPlan != nil ||
		req.Control != nil ||
		req.Mission != nil
}

func missionPlanPatchRequestHasFields(req MissionPlanPatchRequest) bool {
	return req.Requirements != nil ||
		req.Features != nil ||
		req.Milestones != nil ||
		req.ValidationContract != nil ||
		req.RolePlan != nil ||
		req.SharedArtifacts != nil ||
		req.KnowledgeArtifacts != nil ||
		strings.TrimSpace(req.PlanStatus) != "" ||
		req.CreateTasksFromPlan != nil
}

func ensureMissionPlan(plan *session.MissionPlan) *session.MissionPlan {
	if plan == nil {
		return &session.MissionPlan{PlanStatus: session.MissionPlanStatusDraft}
	}
	copyPlan := *plan
	copyPlan.PlanStatus = session.NormalizeMissionPlanStatus(copyPlan.PlanStatus)
	return &copyPlan
}

func normalizeMissionPlanPatchStatus(value string) (string, error) {
	status := session.NormalizeMissionPlanStatus(value)
	if !session.IsMissionPlanStatus(status) {
		return "", fmt.Errorf("invalid mission plan status: %s", strings.TrimSpace(value))
	}
	if status == session.MissionPlanStatusApproved {
		return "", errors.New("mission plan approval must use the mission plan approve endpoint")
	}
	return status, nil
}

func rejectMissionPlanApprovalByPatch(value string) error {
	status := session.NormalizeMissionPlanStatus(value)
	if !session.IsMissionPlanStatus(status) {
		return fmt.Errorf("invalid mission plan status: %s", strings.TrimSpace(value))
	}
	if status == session.MissionPlanStatusApproved {
		return errors.New("mission plan approval must use the mission plan approve endpoint")
	}
	return nil
}

func missionPlanPatchTouchesApprovalScopedContent(req MissionPlanPatchRequest) bool {
	return req.Requirements != nil ||
		req.Features != nil ||
		req.Milestones != nil ||
		req.ValidationContract != nil ||
		req.RolePlan != nil ||
		req.SharedArtifacts != nil ||
		req.KnowledgeArtifacts != nil
}

func decodeOptionalMissionPlanApproveRequest(w http.ResponseWriter, r *http.Request) (MissionPlanApproveRequest, bool) {
	var req MissionPlanApproveRequest
	if _, err := decodeOptionalJSON(r, &req); err != nil {
		status := http.StatusBadRequest
		if errors.Is(err, errJSONMutationContentType) {
			status = http.StatusForbidden
		}
		writeError(w, status, err)
		return MissionPlanApproveRequest{}, false
	}
	return req, true
}

func decodeOptionalEmptyJSONRequest(w http.ResponseWriter, r *http.Request) bool {
	var req struct{}
	if _, err := decodeOptionalJSON(r, &req); err != nil {
		status := http.StatusBadRequest
		if errors.Is(err, errJSONMutationContentType) {
			status = http.StatusForbidden
		}
		writeError(w, status, err)
		return false
	}
	return true
}

func ensureWebMissionCoverage(goal session.SessionGoal, override bool) error {
	coverage := session.CheckMissionPlanCoverage(goal)
	if !coverage.ApprovalBlocked || override {
		return nil
	}
	return fmt.Errorf("mission validation coverage blocks approval: %s", coverage.BlockingSummary())
}

func optionalGoalCriteria(items []session.GoalCriterion) *[]session.GoalCriterion {
	if items == nil {
		return nil
	}
	copyItems := append([]session.GoalCriterion(nil), items...)
	return &copyItems
}

func optionalGoalValidations(items []session.GoalValidation) *[]session.GoalValidation {
	if items == nil {
		return nil
	}
	copyItems := append([]session.GoalValidation(nil), items...)
	return &copyItems
}

func (s *goalMutationService) appendGoalMutation(sessionID string, goal session.SessionGoal, eventType string, extra map[string]any) error {
	data := webGoalEventData(goal)
	for key, value := range extra {
		data[key] = value
	}
	if s.beforeAppendGoalMutation != nil {
		if err := s.beforeAppendGoalMutation(sessionID, goal, eventType); err != nil {
			return goalMutationAppendError{err: err}
		}
	}
	if err := s.store.AppendGoalHistory(sessionID, session.GoalHistoryEntry{
		GoalID: goal.GoalID,
		Type:   eventType,
		Source: session.GoalSourceWeb,
		Status: goal.Status,
		Data:   data,
	}); err != nil {
		return goalMutationAppendError{err: err}
	}
	if err := s.store.AppendEvent(sessionID, events.New(sessionID, eventType, "goal", data)); err != nil {
		return goalMutationAppendError{err: err, historyAppended: true}
	}
	return nil
}

func (s *goalMutationService) appendLinkedPlanModeEvent(sessionID string, previous session.PlanModeSnapshot, planMode session.PlanModeState, created bool) error {
	eventType := webLinkedPlanModeEventType(previous, planMode, created)
	if eventType == "" {
		return nil
	}
	if err := s.store.AppendEvent(sessionID, events.New(sessionID, eventType, "goal", map[string]any{
		"plan_mode_id":   planMode.PlanModeID,
		"status":         planMode.Status,
		"linked_goal_id": planMode.LinkedGoalID,
	})); err != nil {
		return fmt.Errorf("record %s event: %w", eventType, err)
	}
	return nil
}

func webLinkedPlanModeEventType(previous session.PlanModeSnapshot, planMode session.PlanModeState, created bool) string {
	switch {
	case created:
		return "planmode.created"
	case planMode.PlanModeID != "" && planMode.LinkedGoalID != "" && previous.State.LinkedGoalID != planMode.LinkedGoalID:
		return "planmode.linked_goal"
	default:
		return ""
	}
}

type goalMutationAppendError struct {
	err             error
	historyAppended bool
}

func (e goalMutationAppendError) Error() string {
	return e.err.Error()
}

func (e goalMutationAppendError) Unwrap() error {
	return e.err
}

func goalMutationHistoryAppended(err error) bool {
	var mutationErr goalMutationAppendError
	return errors.As(err, &mutationErr) && mutationErr.historyAppended
}

func webPlanModeChanged(previous session.PlanModeSnapshot, current session.PlanModeState, created bool) bool {
	if created {
		return true
	}
	if current.PlanModeID == "" {
		return false
	}
	return previous.State.PlanModeID != current.PlanModeID ||
		previous.State.LinkedGoalID != current.LinkedGoalID ||
		previous.State.Status != current.Status
}

func (s *goalMutationService) restoreGoalHistoryAfterMutationError(sessionID string, previousHistory []session.GoalHistoryEntry, cause error, context string) error {
	if !goalMutationHistoryAppended(cause) {
		return nil
	}
	if err := s.store.RestoreGoalHistory(sessionID, previousHistory); err != nil {
		return fmt.Errorf("restore goal history after %s error %v: %w", context, cause, err)
	}
	return nil
}

func (s *goalMutationService) restoreEventsAfterMutationError(sessionID string, previousEvents []events.Event, hasSnapshot bool, cause error, context string) error {
	if !hasSnapshot {
		return nil
	}
	if err := s.store.RestoreEvents(sessionID, previousEvents); err != nil {
		return fmt.Errorf("restore events after %s error %v: %w", context, cause, err)
	}
	return nil
}

func (s *goalMutationService) restoreGoalCreateAfterPlanModeError(sessionID string, previousPlanMode session.PlanModeSnapshot, previousPlanModeHistory []session.PlanModeHistoryEntry, previousTasks []session.Task, previousHistory []session.GoalHistoryEntry, cause error) error {
	if err := s.store.RestorePlanModeSnapshot(sessionID, previousPlanMode); err != nil {
		return fmt.Errorf("restore plan mode after linked plan mode error %v: %w", cause, err)
	}
	if err := s.store.RestorePlanModeHistory(sessionID, previousPlanModeHistory); err != nil {
		return fmt.Errorf("restore plan mode history after linked plan mode error %v: %w", cause, err)
	}
	if err := s.store.SaveTasks(sessionID, previousTasks); err != nil {
		return fmt.Errorf("restore tasks after linked plan mode error %v: %w", cause, err)
	}
	if _, err := s.store.ClearGoal(sessionID); err != nil {
		return fmt.Errorf("restore goal after linked plan mode error %v: %w", cause, err)
	}
	if err := s.store.RestoreGoalHistory(sessionID, previousHistory); err != nil {
		return fmt.Errorf("restore goal history after linked plan mode error %v: %w", cause, err)
	}
	return nil
}

func (s *goalMutationService) restoreGoalPatchAfterPlanModeError(sessionID string, previousGoal session.SessionGoal, previousPlanMode session.PlanModeSnapshot, previousPlanModeHistory []session.PlanModeHistoryEntry, previousTasks []session.Task, hasTasksSnapshot bool, cause error) error {
	if err := s.store.RestorePlanModeSnapshot(sessionID, previousPlanMode); err != nil {
		return fmt.Errorf("restore plan mode after linked plan mode error %v: %w", cause, err)
	}
	if err := s.store.RestorePlanModeHistory(sessionID, previousPlanModeHistory); err != nil {
		return fmt.Errorf("restore plan mode history after linked plan mode error %v: %w", cause, err)
	}
	if hasTasksSnapshot {
		if err := s.store.SaveTasks(sessionID, previousTasks); err != nil {
			return fmt.Errorf("restore tasks after linked plan mode error %v: %w", cause, err)
		}
	}
	if err := s.store.SaveGoal(sessionID, previousGoal); err != nil {
		return fmt.Errorf("restore goal after linked plan mode error %v: %w", cause, err)
	}
	return nil
}

func (s *goalMutationService) restoreGoalPatchAfterTaskSyncError(sessionID string, previousGoal session.SessionGoal, previousTasks []session.Task, hasTasksSnapshot bool, cause error) error {
	var restoreErr error
	if hasTasksSnapshot {
		if err := s.store.SaveTasks(sessionID, previousTasks); err != nil {
			// Keep restoring the goal even when the taskboard snapshot cannot be
			// written back (for example the durable taskboard lock is unusable),
			// so a failed task sync never leaves the goal mutated.
			restoreErr = fmt.Errorf("restore tasks after task sync error %v: %w", cause, err)
		}
	}
	if err := s.store.SaveGoal(sessionID, previousGoal); err != nil {
		return errors.Join(restoreErr, fmt.Errorf("restore goal after task sync error %v: %w", cause, err))
	}
	return restoreErr
}

func (s *goalMutationService) appendGoalEvent(sessionID string, goal session.SessionGoal, eventType string, extra map[string]any) error {
	data := webGoalEventData(goal)
	for key, value := range extra {
		data[key] = value
	}
	return s.store.AppendEvent(sessionID, events.New(sessionID, eventType, "goal", data))
}

func (s *goalMutationService) approveMissionPlanWithEvent(sessionID string, input session.MissionPlanApprovalInput, eventExtra map[string]any) (session.SessionGoal, error) {
	previousGoal, err := s.store.LoadGoal(sessionID)
	if err != nil {
		return session.SessionGoal{}, missionPlanApprovalStoreError{err: err}
	}
	previousHistory, err := s.store.LoadGoalHistory(sessionID)
	if err != nil {
		return session.SessionGoal{}, missionPlanApprovalStoreError{err: err}
	}
	goal, err := s.store.ApproveMissionPlan(sessionID, input)
	if err != nil {
		return session.SessionGoal{}, err
	}
	if err := s.appendGoalEvent(sessionID, goal, "mission.plan.approved", eventExtra); err != nil {
		if restoreErr := s.store.SaveGoal(sessionID, previousGoal); restoreErr != nil {
			return session.SessionGoal{}, missionPlanApprovalEventError{err: fmt.Errorf("restore goal after mission plan approval event error %v: %w", err, restoreErr)}
		}
		if restoreErr := s.store.RestoreGoalHistory(sessionID, previousHistory); restoreErr != nil {
			return session.SessionGoal{}, missionPlanApprovalEventError{err: fmt.Errorf("restore goal history after mission plan approval event error %v: %w", err, restoreErr)}
		}
		return session.SessionGoal{}, missionPlanApprovalEventError{err: err}
	}
	return goal, nil
}

type missionPlanApprovalStoreError struct {
	err error
}

func (e missionPlanApprovalStoreError) Error() string {
	return e.err.Error()
}

func (e missionPlanApprovalStoreError) Unwrap() error {
	return e.err
}

type missionPlanApprovalEventError struct {
	err error
}

func (e missionPlanApprovalEventError) Error() string {
	return e.err.Error()
}

func (e missionPlanApprovalEventError) Unwrap() error {
	return e.err
}

func missionPlanApprovalStatus(err error) int {
	var storeErr missionPlanApprovalStoreError
	if errors.As(err, &storeErr) {
		return http.StatusInternalServerError
	}
	var eventErr missionPlanApprovalEventError
	if errors.As(err, &eventErr) {
		return http.StatusInternalServerError
	}
	return http.StatusBadRequest
}

func (s *Service) goalFacts(sessionID string, goal session.SessionGoal, children ChildrenResponse, background []session.BackgroundNotification) (*GoalFactsResponse, error) {
	history, err := s.store.LoadGoalHistory(sessionID)
	if err != nil {
		return nil, fmt.Errorf("load goal-history.jsonl: %w", err)
	}
	if len(history) > 20 {
		history = history[len(history)-20:]
	}
	var latest *session.GoalHistoryEntry
	if len(history) > 0 {
		copyLatest := history[len(history)-1]
		latest = &copyLatest
	}
	childIDs, queueIDs, evaluatorCount, latestBlocker := linkedGoalFacts(goal)
	unresolvedChildren, err := s.unresolvedLinkedChildren(childIDs, children.Sessions)
	if err != nil {
		return nil, err
	}
	unresolvedJobs, err := s.unresolvedLinkedJobs(queueIDs, children.Jobs)
	if err != nil {
		return nil, err
	}
	for _, notification := range background {
		if notification.DeliveryStatus != session.BackgroundNotificationPending {
			continue
		}
		if notification.SessionID != "" {
			unresolvedChildren = appendUniqueString(unresolvedChildren, notification.SessionID)
		}
		if notification.QueueJobID != "" {
			unresolvedJobs = appendUniqueString(unresolvedJobs, notification.QueueJobID)
		}
	}
	return &GoalFactsResponse{
		Coverage:                  session.CheckMissionPlanCoverage(goal),
		LatestHistory:             latest,
		History:                   history,
		Progress:                  append([]session.GoalProgressRecord(nil), goal.Progress...),
		LinkedChildSessionIDs:     childIDs,
		LinkedQueueJobIDs:         queueIDs,
		UnresolvedChildSessionIDs: unresolvedChildren,
		UnresolvedQueueJobIDs:     unresolvedJobs,
		EvaluatorEvidenceCount:    evaluatorCount,
		LatestBlocker:             latestBlocker,
	}, nil
}

func linkedGoalFacts(goal session.SessionGoal) ([]string, []string, int, string) {
	childIDs := []string{}
	queueIDs := []string{}
	evaluatorCount := 0
	evaluatorKeys := map[string]struct{}{}
	latestBlocker := ""
	addValidation := func(validation session.GoalValidation) {
		childIDs = mergeUniqueStrings(childIDs, validation.ChildSessionIDs)
		queueIDs = mergeUniqueStrings(queueIDs, validation.QueueJobIDs)
		for _, evidence := range validation.EvaluatorEvidence {
			key := strings.Join([]string{evidence.ChildSessionID, evidence.QueueJobID, evidence.Artifact, evidence.Summary}, "\x00")
			if _, ok := evaluatorKeys[key]; !ok {
				evaluatorKeys[key] = struct{}{}
				evaluatorCount++
			}
			if evidence.ChildSessionID != "" {
				childIDs = appendUniqueString(childIDs, evidence.ChildSessionID)
			}
			if evidence.QueueJobID != "" {
				queueIDs = appendUniqueString(queueIDs, evidence.QueueJobID)
			}
		}
	}
	for _, validation := range goal.ValidationPlan {
		addValidation(validation)
	}
	if goal.Mission != nil {
		for _, validation := range goal.Mission.ValidationContract {
			addValidation(validation)
		}
		for _, feature := range goal.Mission.Features {
			childIDs = mergeUniqueStrings(childIDs, feature.ChildSessionIDs)
			queueIDs = mergeUniqueStrings(queueIDs, feature.QueueJobIDs)
		}
		for _, milestone := range goal.Mission.Milestones {
			childIDs = mergeUniqueStrings(childIDs, milestone.ChildSessionIDs)
			queueIDs = mergeUniqueStrings(queueIDs, milestone.QueueJobIDs)
		}
	}
	for _, record := range goal.Progress {
		childIDs = mergeUniqueStrings(childIDs, record.ChildSessionIDs)
		queueIDs = mergeUniqueStrings(queueIDs, record.QueueJobIDs)
		if len(record.Blockers) > 0 {
			latestBlocker = record.Blockers[len(record.Blockers)-1]
		}
	}
	return childIDs, queueIDs, evaluatorCount, latestBlocker
}

func (s *Service) unresolvedLinkedChildren(ids []string, children []session.SessionSummary) ([]string, error) {
	statusByID := map[string]string{}
	for _, child := range children {
		statusByID[child.ID] = child.Status
	}
	out := []string{}
	for _, id := range ids {
		status, ok := statusByID[id]
		if !ok {
			state, err := s.store.LoadState(id)
			if errors.Is(err, fs.ErrNotExist) {
				out = append(out, id)
				continue
			}
			if err != nil {
				return nil, fmt.Errorf("load linked child session %s state.json: %w", id, err)
			}
			status = state.Status
		}
		if status == "" || (status != session.StatusCompleted && status != session.StatusCancelled && status != session.StatusFailed) {
			out = append(out, id)
		}
	}
	return out, nil
}

func (s *Service) unresolvedLinkedJobs(ids []string, jobs []session.QueueJob) ([]string, error) {
	statusByID := map[string]string{}
	for _, job := range jobs {
		statusByID[job.ID] = job.Status
	}
	out := []string{}
	for _, id := range ids {
		status, ok := statusByID[id]
		if !ok {
			job, err := s.store.LoadJob(id)
			if errors.Is(err, fs.ErrNotExist) {
				out = append(out, id)
				continue
			}
			if err != nil {
				return nil, fmt.Errorf("load linked queue job %s: %w", id, err)
			}
			status = job.Status
		}
		if status == "" || (status != session.QueueStatusCompleted && status != session.QueueStatusCancelled && status != session.QueueStatusFailed) {
			out = append(out, id)
		}
	}
	return out, nil
}

func mergeUniqueStrings(existing []string, additions []string) []string {
	out := append([]string(nil), existing...)
	for _, value := range additions {
		out = appendUniqueString(out, value)
	}
	return out
}

func appendUniqueString(values []string, value string) []string {
	value = strings.TrimSpace(value)
	if value == "" {
		return values
	}
	for _, existing := range values {
		if existing == value {
			return values
		}
	}
	return append(values, value)
}

func webGoalEventData(goal session.SessionGoal) map[string]any {
	data := map[string]any{
		"goal_id":                    goal.GoalID,
		"mode":                       goal.Mode,
		"status":                     goal.Status,
		"objective":                  goal.Objective,
		"tokens_used":                goal.TokensUsed,
		"provider_time_used_seconds": goal.TimeUsedSeconds,
		"time_used_seconds":          goal.TimeUsedSeconds,
		"accounting_scope":           "provider_time",
		"measurement_source":         "provider_call_elapsed",
	}
	if goal.TokenBudget != nil {
		data["token_budget"] = *goal.TokenBudget
	}
	if goal.TimeBudgetSeconds != nil {
		data["provider_time_budget_seconds"] = *goal.TimeBudgetSeconds
		data["time_budget_seconds"] = *goal.TimeBudgetSeconds
	}
	if goal.CompletedAt != "" {
		data["completed_at"] = goal.CompletedAt
	}
	if goal.CompletionAudit != nil {
		data["completion_evidence_count"] = len(goal.CompletionAudit.Evidence)
		if goal.CompletionAudit.Summary != "" {
			data["completion_summary"] = goal.CompletionAudit.Summary
		}
	}
	if goal.Mission != nil {
		data["mission_plan_status"] = goal.Mission.PlanStatus
		data["mission_feature_count"] = len(goal.Mission.Features)
		data["mission_milestone_count"] = len(goal.Mission.Milestones)
		coverage := session.CheckMissionPlanCoverage(goal)
		if coverage.ValidationTotal > 0 {
			data["mission_validation_total"] = coverage.ValidationTotal
			data["mission_validation_covered"] = coverage.CoveredAssertions
			data["mission_validation_approval_blocked"] = coverage.ApprovalBlocked
		}
	}
	if len(goal.Progress) > 0 {
		latest := goal.Progress[len(goal.Progress)-1]
		data["progress_id"] = latest.ID
		data["kind"] = latest.Kind
		data["summary"] = latest.Summary
	}
	return data
}

func webTaskIDs(tasks []session.Task) []string {
	ids := make([]string, 0, len(tasks))
	for _, task := range tasks {
		if strings.TrimSpace(task.ID) != "" {
			ids = append(ids, task.ID)
		}
	}
	return ids
}

func firstConfiguredSkillDir(dirs []string) (int, string, bool) {
	for index, rawDir := range dirs {
		dir := strings.TrimSpace(rawDir)
		if dir != "" {
			return index, dir, true
		}
	}
	return -1, "", false
}

func resolveSkillDir(rawDir string) (string, error) {
	rawDir = strings.TrimSpace(rawDir)
	if rawDir == "" {
		return "", errors.New("skill directory is required")
	}
	if filepath.IsAbs(rawDir) {
		return filepath.Clean(rawDir), nil
	}
	cwd, err := procutil.Getwd()
	if err != nil {
		return "", err
	}
	return filepath.Join(cwd, rawDir), nil
}

func resolveManagedSkillDir(rawDir string) (string, error) {
	resolved, err := resolveSkillDir(rawDir)
	if err != nil {
		return "", err
	}
	resolved = filepath.Clean(resolved)
	if info, err := os.Lstat(resolved); err == nil {
		if info.Mode()&os.ModeSymlink != 0 {
			return "", fmt.Errorf("skill root must not be a symlink: %s", resolved)
		}
		if !info.IsDir() {
			return "", fmt.Errorf("skill root is not a directory: %s", resolved)
		}
	} else if !os.IsNotExist(err) {
		return "", err
	}
	return canonicalManagedPath(resolved), nil
}

func resolveReadOnlySkillDir(rawDir string) (string, error) {
	resolved, err := resolveSkillDir(rawDir)
	if err != nil {
		return "", err
	}
	return canonicalManagedPath(resolved), nil
}

func canonicalManagedPath(path string) string {
	real, err := filepath.EvalSymlinks(path)
	if err == nil {
		return filepath.Clean(real)
	}
	parent := filepath.Dir(path)
	if parentReal, parentErr := filepath.EvalSymlinks(parent); parentErr == nil {
		return filepath.Join(parentReal, filepath.Base(path))
	}
	return filepath.Clean(path)
}

func newWorkerPool(cfg *config.Config, desired int, hooks runtime.RunLifecycleHooks) *workerPool {
	if desired > maxWorkerCount {
		desired = maxWorkerCount
	}
	pool := &workerPool{
		cfg:            cfg,
		lifecycleHooks: hooks,
		workers:        map[int]*workerHandle{},
	}
	pool.Scale(desired)
	return pool
}

func (p *workerPool) Close() {
	p.Scale(0)
}

func (p *workerPool) Scale(desired int) {
	if desired < 0 {
		desired = 0
	}
	if desired > maxWorkerCount {
		desired = maxWorkerCount
	}
	var toStop []*workerHandle
	p.mu.Lock()
	p.desired = desired
	for len(p.workers) < desired {
		p.startWorkerLocked()
	}
	if len(p.workers) > desired {
		ids := make([]int, 0, len(p.workers))
		for id := range p.workers {
			ids = append(ids, id)
		}
		sort.Ints(ids)
		for len(p.workers) > desired {
			id := ids[len(ids)-1]
			ids = ids[:len(ids)-1]
			worker := p.workers[id]
			delete(p.workers, id)
			toStop = append(toStop, worker)
		}
	}
	p.mu.Unlock()
	for _, worker := range toStop {
		worker.cancel()
		<-worker.done
	}
}

func (p *workerPool) startWorkerLocked() {
	p.nextID++
	id := p.nextID
	ctx, cancel := context.WithCancel(context.Background())
	worker := &workerHandle{
		id:     id,
		runner: runtime.NewRunner(p.cfg),
		cancel: cancel,
		done:   make(chan struct{}),
		status: WorkerStatus{
			ID:        id,
			State:     "starting",
			UpdatedAt: nowString(),
		},
	}
	worker.runner.SetRunLifecycleHooks(p.lifecycleHooks)
	p.workers[id] = worker
	go func() {
		defer close(worker.done)
		p.runWorker(ctx, worker)
	}()
}

func (p *workerPool) runWorker(ctx context.Context, worker *workerHandle) {
	timer := time.NewTimer(0)
	defer timer.Stop()
	for {
		cfg := p.configSnapshot()
		poll := time.Duration(cfg.Runtime.Queue.PollIntervalMS) * time.Millisecond
		if poll <= 0 {
			poll = time.Second
		}
		select {
		case <-ctx.Done():
			worker.setStatus(WorkerStatus{
				ID:        worker.id,
				State:     "stopped",
				UpdatedAt: nowString(),
			})
			return
		case <-timer.C:
		}
		current := worker.snapshot()
		worker.setStatus(WorkerStatus{
			ID:            worker.id,
			State:         "polling",
			LastJobID:     current.LastJobID,
			LastJobStatus: current.LastJobStatus,
			LastError:     current.LastError,
			UpdatedAt:     nowString(),
		})
		worker.runner = runtime.NewRunner(cfg)
		worker.runner.SetRunLifecycleHooks(p.lifecycleHooks)
		job, ok, err := worker.runner.ProcessNextJob(ctx)
		if err != nil {
			current = worker.snapshot()
			worker.setStatus(WorkerStatus{
				ID:            worker.id,
				State:         "error",
				LastJobID:     current.LastJobID,
				LastJobStatus: current.LastJobStatus,
				LastError:     err.Error(),
				UpdatedAt:     nowString(),
			})
			timer.Reset(poll)
			continue
		}
		if ok {
			worker.setStatus(WorkerStatus{
				ID:            worker.id,
				State:         "processed",
				LastJobID:     job.ID,
				LastJobStatus: job.Status,
				LastError:     firstNonEmpty(job.LastError, ""),
				UpdatedAt:     nowString(),
			})
			timer.Reset(0)
			continue
		}
		current = worker.snapshot()
		worker.setStatus(WorkerStatus{
			ID:            worker.id,
			State:         "idle",
			LastJobID:     current.LastJobID,
			LastJobStatus: current.LastJobStatus,
			LastError:     current.LastError,
			UpdatedAt:     nowString(),
		})
		timer.Reset(poll)
	}
}

func (p *workerPool) Snapshot() WorkerPoolSnapshot {
	p.mu.RLock()
	defer p.mu.RUnlock()
	snapshot := WorkerPoolSnapshot{
		DesiredCount: p.desired,
		ActiveCount:  len(p.workers),
		MaxCount:     maxWorkerCount,
		PollInterval: p.cfg.Runtime.Queue.PollIntervalMS,
		Workers:      []WorkerStatus{},
	}
	for _, worker := range p.workers {
		snapshot.Workers = append(snapshot.Workers, worker.snapshot())
	}
	sort.Slice(snapshot.Workers, func(i, j int) bool { return snapshot.Workers[i].ID < snapshot.Workers[j].ID })
	return snapshot
}

func (p *workerPool) UpdateConfig(cfg *config.Config) {
	cloned, err := config.Clone(cfg)
	if err != nil {
		return
	}
	p.mu.Lock()
	p.cfg = cloned
	p.mu.Unlock()
}

func (p *workerPool) configSnapshot() *config.Config {
	p.mu.RLock()
	defer p.mu.RUnlock()
	cloned, err := config.Clone(p.cfg)
	if err != nil {
		return p.cfg
	}
	return cloned
}

func (w *workerHandle) snapshot() WorkerStatus {
	w.mu.RLock()
	defer w.mu.RUnlock()
	return w.status
}

func (w *workerHandle) setStatus(status WorkerStatus) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.status = status
}

func buildTimeline(messages []session.Message, eventsList []events.Event) []TimelineEntry {
	items := make([]TimelineEntry, 0, len(messages)+len(eventsList))
	for _, msg := range messages {
		text := strings.TrimSpace(msg.Text)
		if text == "" && len(msg.ToolResults) > 0 {
			text = msg.ToolResults[0].DisplayOutput
		}
		items = append(items, TimelineEntry{
			Time:      msg.CreatedAt,
			Kind:      "message",
			MessageID: msg.ID,
			Role:      msg.Role,
			Text:      text,
			Data:      msg.Meta,
		})
	}
	for _, evt := range eventsList {
		items = append(items, TimelineEntry{
			Time:      evt.Time,
			Kind:      "event",
			EventID:   evt.ID,
			EventType: evt.Type,
			Phase:     evt.Phase,
			Data:      evt.Data,
		})
	}
	sort.Slice(items, func(i, j int) bool { return items[i].Time > items[j].Time })
	return items
}

// sessionFileChanges returns the durable file-change accounting for a session.
//
// The runtime records changes incrementally as tools succeed, so the durable
// file-changes.json is the source of truth and never depends on how much of the
// message history happens to be loaded. For sessions created before durable
// recording existed (or whose record is missing), it backfills from the full
// message history once and persists the result so later reads are cheap.
func (s *Service) sessionFileChanges(sessionID, workdir string) ([]FileChangeSummary, error) {
	durable, err := s.store.LoadFileChanges(sessionID)
	if err != nil {
		return nil, err
	}
	if len(durable) > 0 {
		return durable, nil
	}
	if s.messagesFileExceeds(sessionID, webFileChangeBackfillMaxBytes) {
		return []FileChangeSummary{}, nil
	}
	backfilled, err := s.backfillSessionFileChanges(sessionID, workdir)
	if err != nil {
		return nil, err
	}
	return backfilled, nil
}

func (s *Service) messagesFileExceeds(sessionID string, maxBytes int64) bool {
	if maxBytes <= 0 {
		return false
	}
	info, err := os.Stat(filepath.Join(s.store.SessionDir(sessionID), "messages.jsonl"))
	return err == nil && info != nil && info.Size() > maxBytes
}

// backfillSessionFileChanges recomputes the file-change record from the full
// message history and persists it. It is used for legacy sessions that predate
// durable recording. Persistence failures (for example a read-only archived
// session) are tolerated: the computed view is still returned.
func (s *Service) backfillSessionFileChanges(sessionID, workdir string) ([]FileChangeSummary, error) {
	collector := filechanges.NewCollector(workdir)
	if err := s.store.VisitMessages(sessionID, func(msg session.Message) error {
		collector.AddMessage(msg)
		return nil
	}); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return []FileChangeSummary{}, nil
		}
		return nil, err
	}
	computed := collector.Summaries()
	if len(computed) == 0 {
		return []FileChangeSummary{}, nil
	}
	if _, err := s.store.MutateFileChanges(sessionID, func(current []session.FileChange) ([]session.FileChange, error) {
		if len(current) > 0 {
			return current, nil
		}
		return computed, nil
	}); err != nil {
		// A derived view must not fail the request if it cannot be cached.
		return computed, nil
	}
	return computed, nil
}

func dedupeBackgroundNotifications(items []session.BackgroundNotification) []session.BackgroundNotification {
	if len(items) <= 1 {
		return items
	}
	seen := make(map[string]struct{}, len(items))
	out := make([]session.BackgroundNotification, 0, len(items))
	for i := len(items) - 1; i >= 0; i-- {
		item := items[i]
		key := item.QueueJobID
		if key == "" {
			key = item.ID
		}
		if key != "" {
			if _, ok := seen[key]; ok {
				continue
			}
			seen[key] = struct{}{}
		}
		out = append(out, item)
	}
	for left, right := 0, len(out)-1; left < right; left, right = left+1, right-1 {
		out[left], out[right] = out[right], out[left]
	}
	return out
}

func tailBackground(items []session.BackgroundNotification, limit int) []session.BackgroundNotification {
	if limit <= 0 || len(items) <= limit {
		return items
	}
	return items[len(items)-limit:]
}

func tailSteers(items []session.SteerRequest, limit int) []session.SteerRequest {
	if limit <= 0 || len(items) <= limit {
		return items
	}
	return items[len(items)-limit:]
}

var (
	embeddedAssetCache sync.Map // content identity -> *assetCacheEntry
)

type assetCacheEntry struct {
	body        []byte
	gzipBody    []byte
	etag        string
	contentType string
}

func loadEmbeddedAsset(files fs.FS, name string) (*assetCacheEntry, error) {
	cacheKey := ""
	if namespaced, ok := files.(interface{ cacheNamespace() string }); ok {
		cacheKey = namespaced.cacheNamespace() + ":" + filepath.Clean(name)
		if v, found := embeddedAssetCache.Load(cacheKey); found {
			return v.(*assetCacheEntry), nil
		}
	}
	data, err := fs.ReadFile(files, filepath.Clean(name))
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256(data)
	if cacheKey == "" {
		cacheKey = filepath.Clean(name) + ":" + hex.EncodeToString(sum[:])
		if v, found := embeddedAssetCache.Load(cacheKey); found {
			return v.(*assetCacheEntry), nil
		}
	}
	contentType := uiContentTypes[strings.ToLower(filepath.Ext(name))]
	if contentType == "" {
		contentType = mime.TypeByExtension(filepath.Ext(name))
	}
	if contentType == "" {
		contentType = "text/html; charset=utf-8"
	}
	entry := &assetCacheEntry{
		body:        data,
		etag:        `"` + hex.EncodeToString(sum[:16]) + `"`,
		contentType: contentType,
	}
	if shouldPrecompressContentType(contentType) && len(data) >= 1024 {
		var buf bytes.Buffer
		gw, err := gzip.NewWriterLevel(&buf, gzip.BestCompression)
		if err == nil {
			if _, werr := gw.Write(data); werr == nil {
				if cerr := gw.Close(); cerr == nil && buf.Len() < len(data) {
					entry.gzipBody = buf.Bytes()
				}
			}
		}
	}
	if actual, loaded := embeddedAssetCache.LoadOrStore(cacheKey, entry); loaded {
		return actual.(*assetCacheEntry), nil
	}
	return entry, nil
}

func shouldPrecompressContentType(contentType string) bool {
	ct := strings.ToLower(contentType)
	switch {
	case strings.HasPrefix(ct, "text/"):
		return true
	case strings.Contains(ct, "javascript"):
		return true
	case strings.Contains(ct, "json"):
		return true
	case strings.Contains(ct, "svg"):
		return true
	case strings.Contains(ct, "wasm"):
		return false
	}
	return false
}

func clientAcceptsGzip(r *http.Request) bool {
	if r == nil {
		return false
	}
	gzipQ := -1.0
	wildcardQ := -1.0
	for _, part := range strings.Split(r.Header.Get("Accept-Encoding"), ",") {
		token, q := parseAcceptEncodingPart(part)
		if token == "" {
			continue
		}
		if strings.EqualFold(token, "gzip") {
			gzipQ = q
			continue
		}
		if token == "*" {
			wildcardQ = q
		}
	}
	if gzipQ >= 0 {
		return gzipQ > 0
	}
	return wildcardQ > 0
}

func parseAcceptEncodingPart(part string) (string, float64) {
	q := 1.0
	fields := strings.Split(part, ";")
	token := strings.ToLower(strings.TrimSpace(fields[0]))
	for _, field := range fields[1:] {
		key, value, ok := strings.Cut(strings.TrimSpace(field), "=")
		if !ok || !strings.EqualFold(strings.TrimSpace(key), "q") {
			continue
		}
		parsed, err := strconv.ParseFloat(strings.TrimSpace(value), 64)
		if err != nil {
			return token, 0
		}
		if parsed < 0 {
			parsed = 0
		}
		if parsed > 1 {
			parsed = 1
		}
		q = parsed
	}
	return token, q
}

func serveEmbeddedFileRequest(w http.ResponseWriter, r *http.Request, files fs.FS, name string) {
	entry, err := loadEmbeddedAsset(files, name)
	if err != nil {
		writeError(w, http.StatusNotFound, err)
		return
	}
	header := w.Header()
	header.Set("Content-Type", entry.contentType)
	header.Set("ETag", entry.etag)
	header.Set("Vary", "Accept-Encoding")
	// HTML is templated/published frequently; assets are content-stable but unhashed,
	// so we still validate via ETag rather than long-cache them.
	header.Set("Cache-Control", "no-cache")

	if r != nil {
		if match := r.Header.Get("If-None-Match"); match != "" && etagMatches(match, entry.etag) {
			w.WriteHeader(http.StatusNotModified)
			return
		}
	}

	if r != nil && entry.gzipBody != nil && clientAcceptsGzip(r) {
		header.Set("Content-Encoding", "gzip")
		header.Set("Content-Length", strconv.Itoa(len(entry.gzipBody)))
		_, _ = w.Write(entry.gzipBody)
		return
	}
	header.Set("Content-Length", strconv.Itoa(len(entry.body)))
	_, _ = w.Write(entry.body)
}

func etagMatches(headerValue, etag string) bool {
	for _, part := range strings.Split(headerValue, ",") {
		candidate := strings.TrimSpace(part)
		if candidate == "" {
			continue
		}
		candidate = strings.TrimPrefix(candidate, "W/")
		if candidate == "*" || candidate == etag {
			return true
		}
	}
	return false
}

func decodeJSON(r *http.Request, target any) error {
	defer r.Body.Close()
	data, err := io.ReadAll(r.Body)
	if err != nil {
		return err
	}
	if !jsonBodyIsObject(data) {
		return errors.New("request body must contain a JSON object")
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(target); err != nil {
		return err
	}
	var extra json.RawMessage
	if err := decoder.Decode(&extra); err != io.EOF {
		if err == nil {
			return errors.New("request body must contain a single JSON value")
		}
		return err
	}
	return nil
}

func decodeOptionalJSON(r *http.Request, target any) (bool, error) {
	if r.Body == nil || r.Body == http.NoBody {
		return false, nil
	}
	defer r.Body.Close()
	data, err := io.ReadAll(r.Body)
	if err != nil {
		return false, err
	}
	if len(bytes.TrimSpace(data)) == 0 {
		return false, nil
	}
	mediaType, _, err := mime.ParseMediaType(strings.TrimSpace(r.Header.Get("Content-Type")))
	if err != nil || !strings.EqualFold(mediaType, "application/json") {
		return false, errJSONMutationContentType
	}
	if !jsonBodyIsObject(data) {
		return false, errors.New("request body must contain a JSON object")
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(target); err != nil {
		return false, err
	}
	var extra json.RawMessage
	if err := decoder.Decode(&extra); err != io.EOF {
		if err == nil {
			return false, errors.New("request body must contain a single JSON value")
		}
		return false, err
	}
	return true, nil
}

func jsonBodyIsObject(data []byte) bool {
	trimmed := bytes.TrimSpace(data)
	return len(trimmed) > 0 && trimmed[0] == '{'
}

func (s *Service) guardUnsafeAPIRequest(r *http.Request) error {
	if !isUnsafeMethod(r.Method) {
		return nil
	}
	policy := jsonBodyPolicyForRequest(r.Method, r.URL.Path)
	if policy == webJSONBodyRequired {
		mediaType, _, err := mime.ParseMediaType(strings.TrimSpace(r.Header.Get("Content-Type")))
		if err != nil || !strings.EqualFold(mediaType, "application/json") {
			return errJSONMutationContentType
		}
	}
	if origin := strings.TrimSpace(r.Header.Get("Origin")); origin != "" {
		originURL, err := url.Parse(origin)
		if err != nil || !s.sameOriginRequest(originURL, r) {
			return errors.New("cross-origin API mutation rejected")
		}
	} else if strings.TrimSpace(r.Header.Get(webMutationHeader)) != "1" {
		return errors.New("API mutation requires same-origin Origin or X-Aegis-Agent-Web header")
	}
	return nil
}

func isUnsafeMethod(method string) bool {
	switch method {
	case http.MethodGet, http.MethodHead, http.MethodOptions:
		return false
	default:
		return true
	}
}

// sameOriginRequest is the CSRF guard for unsafe REST methods and the /ws
// handshake. The Origin must name the request's own trusted Host with the
// scheme the request arrived on, or equal one of the operator-declared
// web.public_origins (an outer proxy that terminates TLS and may rewrite
// Host). The request Host itself was already checked by requestHostAllowed.
func (s *Service) sameOriginRequest(origin *url.URL, r *http.Request) bool {
	if origin == nil || r == nil || strings.TrimSpace(origin.Host) == "" || strings.TrimSpace(r.Host) == "" {
		return false
	}
	if s.publicOrigins.contains(origin) {
		return true
	}
	if !s.requestHostAllowed(&http.Request{Host: origin.Host}) || !s.requestHostAllowed(r) {
		return false
	}
	if !strings.EqualFold(origin.Host, r.Host) {
		return false
	}
	return strings.EqualFold(origin.Scheme, requestOriginScheme(r))
}

func webConsoleHostAllowed(hostport string) bool {
	hostport = strings.TrimSpace(hostport)
	if hostport == "" {
		return false
	}
	host, _, err := net.SplitHostPort(hostport)
	if err != nil {
		host = hostport
	}
	host = strings.Trim(strings.ToLower(strings.TrimSpace(host)), "[]")
	if host == "localhost" || strings.HasSuffix(host, ".localhost") {
		return true
	}
	return net.ParseIP(host) != nil
}

func requestOriginScheme(r *http.Request) string {
	if r != nil && r.TLS != nil {
		return "https"
	}
	return "http"
}

type webJSONBodyPolicy int

const (
	webJSONBodyNone webJSONBodyPolicy = iota
	webJSONBodyOptional
	webJSONBodyRequired
)

func jsonBodyPolicyForRequest(method, path string) webJSONBodyPolicy {
	if method == http.MethodPost {
		switch path {
		case "/api/config",
			"/api/config/test",
			"/api/files/delete",
			"/api/files/mkdir",
			"/api/sessions/start",
			"/api/queue/jobs",
			"/api/workers":
			return webJSONBodyRequired
		case "/api/sessions/clear":
			return webJSONBodyOptional
		}
	}
	if method == http.MethodPatch && path == "/api/files/rename" {
		return webJSONBodyRequired
	}

	if method == http.MethodPost && strings.HasPrefix(path, "/api/skills/") {
		parts := strings.Split(strings.Trim(path, "/"), "/")
		if len(parts) == 4 && parts[0] == "api" && parts[1] == "skills" && (parts[3] == "install" || parts[3] == "uninstall") {
			return webJSONBodyOptional
		}
	}

	if !strings.HasPrefix(path, "/api/sessions/") {
		return webJSONBodyNone
	}
	rest := strings.Trim(strings.TrimPrefix(path, "/api/sessions/"), "/")
	if rest == "" {
		return webJSONBodyNone
	}
	parts := strings.Split(rest, "/")
	if len(parts) == 0 || strings.TrimSpace(parts[0]) == "" {
		return webJSONBodyNone
	}
	if len(parts) == 1 {
		if method == http.MethodDelete {
			return webJSONBodyOptional
		}
		return webJSONBodyNone
	}

	switch {
	case len(parts) == 2 && parts[1] == "goal":
		switch method {
		case http.MethodPost, http.MethodPatch:
			return webJSONBodyRequired
		case http.MethodDelete:
			return webJSONBodyOptional
		default:
			return webJSONBodyNone
		}
	case len(parts) == 2 && parts[1] == "continue" && method == http.MethodPost:
		return webJSONBodyRequired
	case len(parts) == 2 && parts[1] == "steer" && method == http.MethodPost:
		return webJSONBodyRequired
	case len(parts) == 2 && (parts[1] == "interrupt" || parts[1] == "stop") && method == http.MethodPost:
		return webJSONBodyOptional
	case len(parts) == 3 && parts[1] == "planmode" && method == http.MethodPost:
		switch parts[2] {
		case "approve", "cancel":
			return webJSONBodyOptional
		case "revise", "input":
			return webJSONBodyRequired
		default:
			return webJSONBodyNone
		}
	case len(parts) == 3 && parts[1] == "goal" && method == http.MethodPost:
		switch parts[2] {
		case "complete", "pause", "resume":
			return webJSONBodyOptional
		default:
			return webJSONBodyNone
		}
	case len(parts) == 3 && parts[1] == "mission" && method == http.MethodPatch:
		switch parts[2] {
		case "plan", "validation":
			return webJSONBodyRequired
		default:
			return webJSONBodyNone
		}
	case len(parts) == 4 && parts[1] == "mission" && parts[2] == "plan" && parts[3] == "approve" && method == http.MethodPost:
		return webJSONBodyOptional
	default:
		return webJSONBodyNone
	}
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

func writeError(w http.ResponseWriter, status int, err error) {
	resp := ErrorResponse{Error: err.Error()}
	if errors.Is(err, session.ErrApprovalConflict) {
		resp.Code = "APPROVAL_TARGET_CONFLICT"
		resp.Action = "Reload the plan and review it again."
	}
	if errors.Is(err, session.ErrMissingApprovalTarget) {
		resp.Code = "APPROVAL_TARGET_REQUIRED"
	}
	if errors.Is(err, session.ErrMissingApprovalRequestID) {
		resp.Code = "APPROVAL_REQUEST_ID_REQUIRED"
		resp.Action = "Upgrade the client and supply an explicit approval_request_id."
	}
	if errors.Is(err, session.ErrApprovalRequestConflict) {
		resp.Code = "APPROVAL_REQUEST_CONFLICT"
		resp.Action = "Keep the original request parameters, or explicitly start a new approval operation."
	}
	if errors.Is(err, session.ErrApprovalReceiptUnverifiable) {
		resp.Code = "APPROVAL_RECOVERY_REQUIRED"
		resp.Action = "Review durable facts, explicitly stop any uncertain run, and use ordinary continue for recovery."
	}
	var coded webError
	if errors.As(err, &coded) {
		resp.Error = coded.Error()
		resp.Code = coded.code
		resp.Detail = coded.detail
		resp.Action = coded.action
	} else if errors.Is(err, fs.ErrNotExist) {
		resp = sanitizeWebNotExistError(err)
	} else {
		var httpErr *provider.HTTPError
		if errors.As(err, &httpErr) && strings.TrimSpace(httpErr.Class) != "" {
			resp.Code = "PROVIDER_" + strings.ToUpper(strings.TrimSpace(httpErr.Class))
			resp.Detail = fmt.Sprintf("Provider request failed with error_class=%s", strings.TrimSpace(httpErr.Class))
			if httpErr.StatusCode > 0 {
				resp.Detail += fmt.Sprintf(" and HTTP status %d", httpErr.StatusCode)
			}
			resp.Detail += "."
			resp.Action = webProviderErrorAction(httpErr.Class)
		}
	}
	if status == http.StatusConflict {
		enrichWebConflictError(err, &resp)
	}
	writeJSON(w, status, resp)
}

func enrichWebConflictError(err error, resp *ErrorResponse) {
	if resp == nil {
		return
	}
	if resp.Code != "" && resp.Action != "" {
		return
	}
	lower := strings.ToLower(strings.TrimSpace(resp.Error))
	setDefaults := func(code, detail, action string) {
		if resp.Code == "" {
			resp.Code = code
		}
		if resp.Detail == "" && detail != "" {
			resp.Detail = detail
		}
		if resp.Action == "" {
			resp.Action = action
		}
	}
	var notResumable *runtime.SessionNotResumableError
	if errors.As(err, &notResumable) {
		setDefaults(
			errorCodeSessionNotResumable,
			strings.TrimSpace(notResumable.Detail),
			strings.TrimSpace(notResumable.Action),
		)
		if resp.Action == "" {
			resp.Action = "Refresh the session state before retrying continue."
		}
		return
	}
	switch {
	case errors.Is(err, session.ErrSessionNotResumable):
		setDefaults(
			errorCodeSessionNotResumable,
			"",
			"Refresh the session state before retrying continue.",
		)
	case errors.Is(err, errActiveSessionTree) || strings.Contains(lower, "cannot delete a running session tree") || strings.Contains(lower, "cannot delete a session tree with unsettled queue work"):
		setDefaults(
			"SESSION_ACTIVE_CONFLICT",
			"",
			"Stop the active session or wait for it and its queue jobs to settle before deleting, or pass ?force=true if the owning process is gone.",
		)
	case errors.Is(err, errActiveHistory) || strings.Contains(lower, "cannot clear history while"):
		setDefaults(
			"HISTORY_ACTIVE_CONFLICT",
			"",
			"Stop active runs and wait for unsettled queue jobs to finish before clearing history.",
		)
	case errors.Is(err, errHistoryMutation):
		setDefaults(
			"HISTORY_MUTATION_IN_PROGRESS",
			"Another delete or clear history operation is currently removing session files.",
			"Wait for the ongoing delete or clear operation to finish, refresh the session list, and retry.",
		)
	case errors.Is(err, errSessionAlreadyActive) || strings.Contains(lower, "already active in this web console"):
		setDefaults(
			"SESSION_ALREADY_ACTIVE",
			"This session already has an active run handle in the web console.",
			"Send steer to the active run, wait for it to settle, or stop it before starting another continuation.",
		)
	case errors.Is(err, session.ErrApprovalReceiptCapacity):
		setDefaults(
			"APPROVAL_RECEIPT_CAPACITY",
			"The session reached its approval receipt storage limit.",
			"Inspect existing approval receipts and retry after resolving pending operations.",
		)
	case strings.HasPrefix(lower, "mission validation coverage blocks approval") || strings.Contains(lower, "coverage blocks approval"):
		setDefaults(
			"MISSION_COVERAGE_CONFLICT",
			"Mission validation coverage checks have not been satisfied.",
			"Update the mission validation plan or explicitly retry with override_coverage=true after review.",
		)
	case strings.HasPrefix(lower, "plan input request mismatch:") || strings.Contains(lower, "plan input") || strings.Contains(lower, "plan mode") || strings.Contains(lower, "not available before approve or cancel"):
		setDefaults(
			"PLAN_MODE_CONFLICT",
			"The session's Plan Mode state changed or does not match the requested operation.",
			"Reload the session and Plan Mode state before retrying.",
		)
	case strings.Contains(lower, "already has a current goal"):
		setDefaults(
			"GOAL_ALREADY_EXISTS",
			"This session already has an active goal or mission.",
			"Use PATCH /api/sessions/{id}/goal to update the existing goal, or clear it first.",
		)
	case os.IsExist(err) || strings.Contains(lower, "path already exists") || strings.Contains(lower, "existing path"):
		setDefaults(
			"WORKSPACE_PATH_EXISTS",
			"A file or folder already exists at the target workspace path.",
			"Choose a different name or remove the existing path before retrying.",
		)
	case strings.Contains(lower, "use continue instead"):
		setDefaults(
			"SESSION_NOT_RUNNING",
			"Steer can only be delivered to a session that is currently running.",
			"Refresh the session state and use continue instead of steer.",
		)
	case strings.Contains(lower, "not running"):
		setDefaults(
			"SESSION_NOT_RUNNING",
			"The session is not currently running.",
			"Refresh the session state; it may have already settled.",
		)
	default:
		setDefaults(
			"CONFLICT",
			"",
			"Refresh the latest resource state and retry with updated parameters.",
		)
	}
}

func sanitizeWebNotExistError(err error) ErrorResponse {
	var pathErr *os.PathError
	if errors.As(err, &pathErr) {
		p := filepath.ToSlash(pathErr.Path)
		switch {
		case strings.Contains(p, "/_queue/"):
			return ErrorResponse{
				Error:  "queue job not found",
				Code:   "QUEUE_JOB_NOT_FOUND",
				Action: "Refresh the queue job list and choose an existing job.",
			}
		case strings.HasSuffix(p, "/session.json") || strings.HasSuffix(p, "/state.json"):
			return ErrorResponse{
				Error:  "session not found",
				Code:   "SESSION_NOT_FOUND",
				Action: "Refresh the session list and choose an existing session.",
			}
		case strings.HasSuffix(p, "/planmode.json"):
			return ErrorResponse{
				Error:  "plan mode is not active for this session",
				Code:   "PLAN_MODE_NOT_FOUND",
				Action: "Enable Plan Mode before cancelling or submitting a revision.",
			}
		case strings.HasSuffix(p, "/goal.json"):
			return ErrorResponse{
				Error:  "session has no goal",
				Code:   "GOAL_NOT_FOUND",
				Action: "Create a goal before updating or clearing it.",
			}
		case strings.HasSuffix(p, "/approval-operations.json"):
			return ErrorResponse{
				Error:  "approval receipt not found",
				Code:   "APPROVAL_RECEIPT_NOT_FOUND",
				Action: "Verify the session and approval_request_id.",
			}
		default:
			return ErrorResponse{
				Error:  "file or resource not found",
				Code:   "NOT_FOUND",
				Action: "Verify the requested path or resource exists.",
			}
		}
	}
	msg := err.Error()
	if strings.Contains(msg, string(filepath.Separator)) || msg == fs.ErrNotExist.Error() {
		msg = "resource not found"
	}
	return ErrorResponse{
		Error:  msg,
		Code:   "NOT_FOUND",
		Action: "Verify the requested resource exists.",
	}
}

func webProviderErrorAction(class string) string {
	switch strings.TrimSpace(class) {
	case "auth_error":
		return "Check the API key and provider account access."
	case "invalid_request":
		return "Check the provider profile, base URL, wire API, model, and request options."
	case "rate_limit":
		return "Retry later or adjust the provider quota."
	case "upstream_timeout":
		return "Check provider availability, timeout settings, and network or proxy stability."
	case "upstream_unavailable":
		return "Check network connectivity, TLS or proxy settings, and provider endpoint availability."
	case "response_parse_error":
		return "Check the provider adapter family, wire API, model compatibility, and upstream response shape."
	default:
		return ""
	}
}

func queryInt(r *http.Request, key string, fallback int) int {
	value := strings.TrimSpace(r.URL.Query().Get(key))
	if value == "" {
		return fallback
	}
	parsed, err := strconv.Atoi(value)
	if err != nil {
		return fallback
	}
	return parsed
}

func queryBoundedInt(r *http.Request, key string, fallback, minValue, maxValue int) int {
	value := queryInt(r, key, fallback)
	if value < minValue || value > maxValue {
		return fallback
	}
	return value
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return value
		}
	}
	return ""
}

func eventString(data map[string]any, key string) string {
	if data == nil {
		return ""
	}
	value, _ := data[key].(string)
	return value
}

func eventInt(data map[string]any, key string) int {
	if data == nil {
		return 0
	}
	switch value := data[key].(type) {
	case int:
		return value
	case int64:
		return int(value)
	case float64:
		return int(value)
	case json.Number:
		parsed, _ := strconv.Atoi(value.String())
		return parsed
	default:
		return 0
	}
}

func nowString() string {
	return time.Now().UTC().Format(time.RFC3339Nano)
}
