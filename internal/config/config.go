package config

import (
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"unicode"

	"aegis-agent/internal/fileutil"

	"gopkg.in/yaml.v3"
)

const (
	legacyIsolationRootDir                      = ".aegis-agent/_worktrees"
	defaultProviderRequestTimeoutSec            = 300
	defaultProviderStreamIdleTimeoutMS          = 300000
	defaultRetryMaxAttempts                     = 5
	defaultRetryBaseDelayMS                     = 1000
	defaultProviderAutoResumeMaxAttempt         = 2
	DefaultChildBudgetActiveRuntimeCheckpointMS = 1000
	MinChildBudgetActiveRuntimeCheckpointMS     = 100
	MaxChildBudgetActiveRuntimeCheckpointMS     = 60000
	DefaultToolOutputLLMMaxBytes                = 32 * 1024
	MinToolOutputLLMMaxBytes                    = 512
	MaxToolOutputLLMMaxBytes                    = 1024 * 1024
	DefaultToolOutputDisplayMaxBytes            = 128 * 1024
	MinToolOutputDisplayMaxBytes                = 512
	MaxToolOutputDisplayMaxBytes                = 4 * 1024 * 1024
	DefaultToolOutputArtifactFileMaxBytes       = 16 * 1024 * 1024
	MinToolOutputArtifactFileMaxBytes           = 1024
	MaxToolOutputArtifactFileMaxBytes           = 64 * 1024 * 1024
	DefaultToolOutputArtifactSessionMaxBytes    = 128 * 1024 * 1024
	MinToolOutputArtifactSessionMaxBytes        = 1024
	MaxToolOutputArtifactSessionMaxBytes        = 1024 * 1024 * 1024
	DefaultToolOutputArtifactMaxFiles           = 256
	MinToolOutputArtifactMaxFiles               = 1
	MaxToolOutputArtifactMaxFiles               = 4096
	DefaultCompactKeepRecentToolResults         = 16
	DefaultCompactKeepRecentToolResultBytes     = 256 * 1024
)

const (
	ProviderSourceFile    = "file"
	ProviderSourceBuiltin = "builtin"
)

type Config struct {
	SchemaVersion   int                 `yaml:"schema_version"`
	DefaultProvider string              `yaml:"default_provider"`
	Providers       map[string]Provider `yaml:"providers"`
	RoleProviders   RoleProvidersConfig `yaml:"role_providers,omitempty"`
	Web             WebConfig           `yaml:"web,omitempty"`
	Session         SessionConfig       `yaml:"session"`
	Skills          SkillsConfig        `yaml:"skills"`
	Tools           ToolsConfig         `yaml:"tools,omitempty"`
	Runtime         RuntimeConfig       `yaml:"runtime"`
	Output          OutputConfig        `yaml:"output"`
	Hooks           HooksConfig         `yaml:"hooks"`

	// Transient facts from the same load that produced this configuration.
	// Unexported so they cannot be supplied by or persisted into YAML/JSON.
	loadReport            LoadReport
	hasProviderProvenance bool
	declaredProviders     map[string]bool
	allowBuiltinConfig    bool
}

type Provider struct {
	APIProvider         string   `yaml:"api_provider,omitempty"`
	APIKeyEnv           string   `yaml:"api_key_env"`
	BaseURL             string   `yaml:"base_url"`
	Model               string   `yaml:"model"`
	ContextWindowTokens int      `yaml:"context_window_tokens,omitempty"`
	TimeoutSec          int      `yaml:"timeout_sec,omitempty"`
	RequestTimeoutSec   int      `yaml:"request_timeout_sec,omitempty"`
	StreamIdleTimeoutMS int      `yaml:"stream_idle_timeout_ms,omitempty"`
	Retry               Retry    `yaml:"retry,omitempty"`
	AnthropicVersion    string   `yaml:"anthropic_version,omitempty"`
	WireAPI             string   `yaml:"wire_api,omitempty"`
	Temperature         *float64 `yaml:"temperature,omitempty"`
	TopP                *float64 `yaml:"top_p,omitempty"`
	MaxOutputTokens     int      `yaml:"max_output_tokens,omitempty"`
	ReasoningEffort     string   `yaml:"reasoning_effort,omitempty"`
	ReasoningSummary    string   `yaml:"reasoning_summary,omitempty"`
	TextVerbosity       string   `yaml:"text_verbosity,omitempty"`
	ThinkingBudget      *int     `yaml:"thinking_budget,omitempty"`
	ThinkingMode        string   `yaml:"thinking_mode,omitempty"`
	ThinkingDisplay     string   `yaml:"thinking_display,omitempty"`
	IncludeThoughts     *bool    `yaml:"include_thoughts,omitempty"`
	// OutputConfigEffort maps to the Anthropic Messages `output_config.effort`
	// field (official Anthropic API on effort-capable Claude models, and the
	// OpenAI effort scale on MiniMax and compatible gateways). It is
	// independent of ThinkingBudget and is only sent when non-empty.
	OutputConfigEffort string `yaml:"output_config_effort,omitempty"`
	PromptCache        *bool  `yaml:"prompt_cache,omitempty"`
	Store              *bool  `yaml:"store,omitempty"`
	SendMetadata       *bool  `yaml:"send_metadata,omitempty"`
	RawSidecar         *bool  `yaml:"raw_sidecar,omitempty"`
}

type RoleProvidersConfig struct {
	Planner   RoleProviderOverride `yaml:"planner,omitempty"`
	Generator RoleProviderOverride `yaml:"generator,omitempty"`
	Evaluator RoleProviderOverride `yaml:"evaluator,omitempty"`
	Explorer  RoleProviderOverride `yaml:"explorer,omitempty"`
}

type RoleProviderOverride struct {
	Provider           string `yaml:"provider,omitempty"`
	APIProvider        string `yaml:"api_provider,omitempty"`
	BaseURL            string `yaml:"base_url,omitempty"`
	Model              string `yaml:"model,omitempty"`
	ReasoningEffort    string `yaml:"reasoning_effort,omitempty"`
	OutputConfigEffort string `yaml:"output_config_effort,omitempty"`
	MaxOutputTokens    int    `yaml:"max_output_tokens,omitempty"`
}

// WebConfig controls the local WebConsole adapter. The runtime and session
// stores do not depend on these operator-surface settings.
type WebConfig struct {
	BasicAuth WebBasicAuthConfig `yaml:"basic_auth,omitempty"`
	// LegacyUIEnabled is deprecated and ignored. The legacy Web console page
	// and its /legacy/ rollback route were removed; the key stays parseable so
	// existing configuration files keep loading under strict parsing, but it
	// is never written back (see DeprecatedBool).
	LegacyUIEnabled DeprecatedBool `yaml:"legacy_ui_enabled,omitempty"`
	// AllowedHosts extends the Host-header allowlist (localhost, *.localhost,
	// and IP literals are always allowed) with explicit proxy or LAN hostnames
	// for deployments behind a reverse proxy.
	AllowedHosts []string `yaml:"allowed_hosts,omitempty"`
	// PublicOrigins lists the browser-facing origins (scheme://host[:port]) of
	// an outer proxy, for example "https://agent.example" when TLS terminates
	// before the console. The same-origin guard for REST mutations and /ws
	// accepts exactly these Origin values; X-Forwarded-* headers are never
	// trusted.
	PublicOrigins []string `yaml:"public_origins,omitempty"`
}

// DeprecatedBool is the type of retired boolean configuration keys. It still
// decodes (so strict parsing accepts old files) but always reports itself as
// empty, which makes omitempty drop it whenever a configuration is marshaled
// by init, Settings saves or Clone.
type DeprecatedBool bool

// IsZero implements yaml.IsZeroer so retired keys are never emitted.
func (DeprecatedBool) IsZero() bool {
	return true
}

// WebBasicAuthConfig enables HTTP Basic authentication when both fields are
// set. PasswordHash must be a bcrypt hash; the clear-text password never
// belongs in the configuration file.
type WebBasicAuthConfig struct {
	Username     string `yaml:"username,omitempty"`
	PasswordHash string `yaml:"password_hash,omitempty"`
}

func (p Provider) ResolvedAPIKey() string {
	if envValue := strings.TrimSpace(os.Getenv(p.APIKeyEnv)); envValue != "" {
		return envValue
	}
	return ""
}

type Retry struct {
	MaxAttempts    int  `yaml:"max_attempts,omitempty"`
	BaseDelayMS    int  `yaml:"base_delay_ms,omitempty"`
	Retry429       bool `yaml:"retry_429,omitempty"`
	Retry5xx       bool `yaml:"retry_5xx,omitempty"`
	RetryTransport bool `yaml:"retry_transport,omitempty"`
}

type SessionConfig struct {
	Dir     string `yaml:"dir"`
	DirMode string `yaml:"dir_mode"`
}

type SkillsConfig struct {
	Dirs []string `yaml:"dirs"`
}

type RuntimeConfig struct {
	ExecFinishRequired bool                     `yaml:"exec_finish_required"`
	MaxTurnsSoft       int                      `yaml:"max_turns_soft"`
	MaxTurnsHard       int                      `yaml:"max_turns_hard"`
	CommandTimeoutSec  int                      `yaml:"command_timeout_sec"`
	GuardrailsMode     string                   `yaml:"guardrails_mode"`
	ProviderAutoResume ProviderAutoResumeConfig `yaml:"provider_auto_resume"`
	Steer              SteerConfig              `yaml:"steer"`
	MultiAgent         MultiAgentConfig         `yaml:"multi_agent"`
	Isolation          IsolationConfig          `yaml:"isolation"`
	Queue              QueueConfig              `yaml:"queue"`
	ChildBudget        ChildBudgetConfig        `yaml:"child_budget"`
	Shell              ShellConfig              `yaml:"shell"`
	ExecPolicy         ExecPolicyConfig         `yaml:"exec_policy"`
	ShellEnvAllowlist  []string                 `yaml:"shell_env_allowlist"`
	Compact            CompactConfig            `yaml:"compact"`
	ToolOutput         ToolOutputConfig         `yaml:"tool_output"`
	Ephemeral          EphemeralConfig          `yaml:"ephemeral"`
	Degeneration       DegenerationConfig       `yaml:"degeneration"`
	RalphLoop          RalphLoopConfig          `yaml:"ralph_loop"`
	PreCompletion      PreCompletionConfig      `yaml:"pre_completion"`
}

type SteerConfig struct {
	PollIntervalMS  int    `yaml:"poll_interval_ms"`
	DefaultBehavior string `yaml:"default_behavior"`
}

type MultiAgentConfig struct {
	Enabled           bool                            `yaml:"enabled"`
	MaxDepth          int                             `yaml:"max_depth"`
	MaxActiveChildren int                             `yaml:"max_active_children"`
	CancelGraceSec    int                             `yaml:"cancel_grace_sec"`
	WorkerProfiles    map[string]RoleProviderOverride `yaml:"worker_profiles,omitempty"`
}

type IsolationConfig struct {
	DefaultMode string `yaml:"default_mode"`
	RootDir     string `yaml:"root_dir"`
}

type QueueConfig struct {
	PollIntervalMS           int  `yaml:"poll_interval_ms"`
	AutoWorker               bool `yaml:"auto_worker"`
	ReaperIntervalMS         int  `yaml:"reaper_interval_ms"`
	LeaseStaleAfterSec       int  `yaml:"lease_stale_after_sec"`
	BackgroundWaitTimeoutSec int  `yaml:"background_wait_timeout_sec"`
}

// ChildBudgetConfig optionally bounds child/background sessions so a single
// delegated run cannot loop indefinitely. It does not apply to root master
// sessions. Canonical dimensions default to zero (disabled). MaxWallClockSec
// and MaxTurns are deprecated read-compatibility aliases migrated during
// normalization; new config writes use the explicit accounting names.
type ChildBudgetConfig struct {
	MaxActiveRuntimeSec       int   `yaml:"max_active_runtime_sec"`
	MaxElapsedSec             int   `yaml:"max_elapsed_sec"`
	MaxTurnsPerAttempt        int   `yaml:"max_turns_per_attempt"`
	MaxTokens                 int64 `yaml:"max_tokens,omitempty"`
	MaxRequests               int   `yaml:"max_requests,omitempty"`
	LeaseTTLSec               int   `yaml:"lease_ttl_sec,omitempty"`
	HeartbeatTTLMS            int64 `yaml:"heartbeat_ttl_ms,omitempty"`
	ActiveRuntimeCheckpointMS int   `yaml:"active_runtime_checkpoint_ms"`
	MaxWallClockSec           int   `yaml:"max_wall_clock_sec,omitempty"`
	MaxTurns                  int   `yaml:"max_turns,omitempty"`
}

type ShellConfig struct {
	Sandbox string `yaml:"sandbox,omitempty"`
}

type ExecPolicyConfig struct {
	Mode string `yaml:"mode,omitempty"`
}

type CompactConfig struct {
	InputCharThreshold        int                              `yaml:"input_char_threshold"`
	KeepRecentToolResults     int                              `yaml:"keep_recent_tool_results"`
	KeepRecentToolResultBytes int                              `yaml:"keep_recent_tool_result_bytes"`
	HysteresisDeltaChars      int                              `yaml:"hysteresis_delta_chars,omitempty"`
	KeepRecentMessages        int                              `yaml:"keep_recent_messages,omitempty"`
	UtilizationFactor         float64                          `yaml:"utilization_factor,omitempty"`
	SemanticSummary           CompactSemanticSummaryConfig     `yaml:"semantic_summary,omitempty"`
	ContextProfiles           map[string]CompactContextProfile `yaml:"context_profiles,omitempty"`
}

type CompactContextProfile struct {
	InputCharThreshold        int `yaml:"input_char_threshold,omitempty"`
	KeepRecentToolResults     int `yaml:"keep_recent_tool_results,omitempty"`
	KeepRecentToolResultBytes int `yaml:"keep_recent_tool_result_bytes,omitempty"`
	HysteresisDeltaChars      int `yaml:"hysteresis_delta_chars,omitempty"`
	KeepRecentMessages        int `yaml:"keep_recent_messages,omitempty"`
}

type CompactSemanticSummaryConfig struct {
	Enabled       bool `yaml:"enabled"`
	MaxInputChars int  `yaml:"max_input_chars,omitempty"`
	TimeoutSec    int  `yaml:"timeout_sec,omitempty"`
}

type ProviderAutoResumeConfig struct {
	Enabled     bool `yaml:"enabled"`
	MaxAttempts int  `yaml:"max_attempts"`
}

type EphemeralConfig struct {
	Enabled     bool   `yaml:"enabled"`
	ArtifactDir string `yaml:"artifact_dir"`
}

type ToolOutputConfig struct {
	LLMOutputMaxBytes       int `yaml:"llm_output_max_bytes"`
	DisplayOutputMaxBytes   int `yaml:"display_output_max_bytes"`
	ArtifactFileMaxBytes    int `yaml:"artifact_file_max_bytes"`
	ArtifactSessionMaxBytes int `yaml:"artifact_session_max_bytes"`
	ArtifactMaxFiles        int `yaml:"artifact_max_files"`
}

type DegenerationConfig struct {
	Enabled          bool `yaml:"enabled"`
	ReminderAfter    int  `yaml:"reminder_after"`
	GiveUpAfter      int  `yaml:"give_up_after"`
	DetectLowQuality bool `yaml:"detect_low_quality"`
}

type RalphLoopConfig struct {
	Enabled       bool `yaml:"enabled"`
	MaxIterations int  `yaml:"max_iterations"`
}

type PreCompletionConfig struct {
	Enabled       bool `yaml:"enabled"`
	CheckFeatures bool `yaml:"check_features"`
}

type OutputConfig struct {
	Format        string `yaml:"format"`
	ShowRawEvents bool   `yaml:"show_raw_events"`
}

type HooksConfig struct {
	DefaultTimeoutSec int              `yaml:"default_timeout_sec"`
	SessionStart      []HookDefinition `yaml:"session_start,omitempty"`
	SessionAwaiting   []HookDefinition `yaml:"session_awaiting_input,omitempty"`
	SessionPause      []HookDefinition `yaml:"session_pause,omitempty"`
	SessionComplete   []HookDefinition `yaml:"session_complete,omitempty"`
	SessionFail       []HookDefinition `yaml:"session_fail,omitempty"`
	UserMessage       []HookDefinition `yaml:"user_message,omitempty"`
	AssistantMessage  []HookDefinition `yaml:"assistant_message,omitempty"`
	ToolBefore        []HookDefinition `yaml:"tool_before,omitempty"`
	ToolAfter         []HookDefinition `yaml:"tool_after,omitempty"`
}

type HookDefinition struct {
	Name       string      `yaml:"name"`
	Match      HookMatch   `yaml:"match,omitempty"`
	Command    []string    `yaml:"command,omitempty"`
	TimeoutSec int         `yaml:"timeout_sec,omitempty"`
	FailClosed bool        `yaml:"fail_closed,omitempty"`
	Inject     *HookInject `yaml:"inject,omitempty"`
	Filter     *HookFilter `yaml:"filter,omitempty"`
}

type HookMatch struct {
	Tool   string `yaml:"tool,omitempty"`
	Mode   string `yaml:"mode,omitempty"`
	Status string `yaml:"status,omitempty"`
}

type HookInject struct {
	Field  string `yaml:"field"`
	Prefix string `yaml:"prefix,omitempty"`
	Suffix string `yaml:"suffix,omitempty"`
	Set    string `yaml:"set,omitempty"`
}

type HookFilter struct {
	Field            string `yaml:"field"`
	RejectIfContains string `yaml:"reject_if_contains,omitempty"`
}

func Default() *Config {
	return &Config{
		SchemaVersion:   1,
		DefaultProvider: "openai",
		Providers: map[string]Provider{
			"openai": {
				APIProvider:         "openai-compatible",
				APIKeyEnv:           "OPENAI_API_KEY",
				BaseURL:             "https://api.openai.com/v1",
				Model:               "gpt-5.4",
				TimeoutSec:          defaultProviderRequestTimeoutSec,
				RequestTimeoutSec:   defaultProviderRequestTimeoutSec,
				StreamIdleTimeoutMS: defaultProviderStreamIdleTimeoutMS,
				Retry: Retry{
					MaxAttempts:    defaultRetryMaxAttempts,
					BaseDelayMS:    defaultRetryBaseDelayMS,
					Retry5xx:       true,
					RetryTransport: true,
				},
				WireAPI: "responses",
				Store:   boolPtr(false),
			},
			"anthropic": {
				APIProvider:         "anthropic-compatible",
				APIKeyEnv:           "ANTHROPIC_API_KEY",
				BaseURL:             "https://api.anthropic.com",
				Model:               "claude-sonnet-4-6",
				TimeoutSec:          defaultProviderRequestTimeoutSec,
				RequestTimeoutSec:   defaultProviderRequestTimeoutSec,
				StreamIdleTimeoutMS: defaultProviderStreamIdleTimeoutMS,
				Retry: Retry{
					MaxAttempts:    defaultRetryMaxAttempts,
					BaseDelayMS:    defaultRetryBaseDelayMS,
					Retry5xx:       true,
					RetryTransport: true,
				},
				AnthropicVersion: "2023-06-01",
			},
			"google": {
				APIProvider:         "google",
				APIKeyEnv:           "GEMINI_API_KEY",
				BaseURL:             "https://generativelanguage.googleapis.com",
				Model:               "gemini-2.5-flash",
				TimeoutSec:          defaultProviderRequestTimeoutSec,
				RequestTimeoutSec:   defaultProviderRequestTimeoutSec,
				StreamIdleTimeoutMS: defaultProviderStreamIdleTimeoutMS,
				Retry: Retry{
					MaxAttempts:    defaultRetryMaxAttempts,
					BaseDelayMS:    defaultRetryBaseDelayMS,
					Retry5xx:       true,
					RetryTransport: true,
				},
			},
			"openai-compatible": {
				APIProvider:         "openai-compatible",
				APIKeyEnv:           "OPENAI_API_KEY",
				BaseURL:             "http://localhost:3000/v1",
				Model:               "gpt-5.4",
				TimeoutSec:          defaultProviderRequestTimeoutSec,
				RequestTimeoutSec:   defaultProviderRequestTimeoutSec,
				StreamIdleTimeoutMS: defaultProviderStreamIdleTimeoutMS,
				Retry: Retry{
					MaxAttempts:    defaultRetryMaxAttempts,
					BaseDelayMS:    defaultRetryBaseDelayMS,
					Retry5xx:       true,
					RetryTransport: true,
				},
				WireAPI: "responses",
				Store:   boolPtr(false),
			},
		},
		Tools: ToolsConfig{Browser: BrowserConfig{InstallRoot: DefaultBrowserInstallRoot()}},
		Session: SessionConfig{
			Dir:     ".aegis-agent/sessions",
			DirMode: "0700",
		},
		Skills: SkillsConfig{
			Dirs: []string{"./skills"},
		},
		Runtime: RuntimeConfig{
			ExecFinishRequired: true,
			MaxTurnsSoft:       24,
			MaxTurnsHard:       -1,
			CommandTimeoutSec:  300,
			GuardrailsMode:     "yolo",
			ProviderAutoResume: ProviderAutoResumeConfig{
				Enabled:     true,
				MaxAttempts: defaultProviderAutoResumeMaxAttempt,
			},
			Steer: SteerConfig{
				PollIntervalMS:  250,
				DefaultBehavior: "queue",
			},
			MultiAgent: MultiAgentConfig{
				Enabled:           true,
				MaxDepth:          1,
				MaxActiveChildren: 4,
				CancelGraceSec:    5,
			},
			Isolation: IsolationConfig{
				DefaultMode: "off",
				RootDir:     defaultIsolationRootDir(),
			},
			Queue: QueueConfig{
				PollIntervalMS:           1000,
				AutoWorker:               true,
				ReaperIntervalMS:         60000,
				LeaseStaleAfterSec:       900,
				BackgroundWaitTimeoutSec: 0,
			},
			ChildBudget: ChildBudgetConfig{
				MaxActiveRuntimeSec:       0,
				MaxElapsedSec:             0,
				MaxTurnsPerAttempt:        0,
				ActiveRuntimeCheckpointMS: DefaultChildBudgetActiveRuntimeCheckpointMS,
			},
			ExecPolicy: ExecPolicyConfig{
				Mode: "warn",
			},
			ShellEnvAllowlist: []string{"PATH", "HOME", "LANG", "TERM"},
			Compact: CompactConfig{
				KeepRecentToolResults:     DefaultCompactKeepRecentToolResults,
				KeepRecentToolResultBytes: DefaultCompactKeepRecentToolResultBytes,
				UtilizationFactor:         DefaultCompactUtilizationFactor,
				SemanticSummary: CompactSemanticSummaryConfig{
					Enabled:       true,
					MaxInputChars: DefaultCompactSemanticSummaryMaxInputChars,
					TimeoutSec:    DefaultCompactSemanticSummaryTimeoutSec,
				},
			},
			ToolOutput: ToolOutputConfig{
				LLMOutputMaxBytes:       DefaultToolOutputLLMMaxBytes,
				DisplayOutputMaxBytes:   DefaultToolOutputDisplayMaxBytes,
				ArtifactFileMaxBytes:    DefaultToolOutputArtifactFileMaxBytes,
				ArtifactSessionMaxBytes: DefaultToolOutputArtifactSessionMaxBytes,
				ArtifactMaxFiles:        DefaultToolOutputArtifactMaxFiles,
			},
			Ephemeral: EphemeralConfig{
				Enabled:     true,
				ArtifactDir: ".artifacts/tool-outputs",
			},
			Degeneration: DegenerationConfig{
				Enabled:       true,
				ReminderAfter: 2,
				GiveUpAfter:   4,
			},
			RalphLoop: RalphLoopConfig{
				Enabled:       false,
				MaxIterations: 5,
			},
			PreCompletion: PreCompletionConfig{
				Enabled:       true,
				CheckFeatures: true,
			},
		},
		Output: OutputConfig{
			Format:        "text",
			ShowRawEvents: false,
		},
		Hooks: HooksConfig{
			DefaultTimeoutSec: 300,
		},
	}
}

func Load(explicitPath, cwd string) (*Config, error) {
	cfg, _, err := LoadWithReport(explicitPath, cwd)
	return cfg, err
}

func PersistPath(explicitPath, cwd string) string {
	if strings.TrimSpace(explicitPath) != "" {
		return resolveMaybeRelative(cwd, explicitPath)
	}
	if envPath := strings.TrimSpace(os.Getenv("AEGIS_AGENT_CONFIG")); envPath != "" {
		return resolveMaybeRelative(cwd, envPath)
	}
	return filepath.Join(cwd, ".aegis-agent", "config.yaml")
}

func WorkspaceConfigTrusted(cwd string) bool {
	return workspaceConfigTrusted(cwd)
}

func normalizeConfig(cfg *Config, cwd string) {
	if cfg.DefaultProvider == "" {
		cfg.DefaultProvider = "openai"
	}
	if cfg.Runtime.CommandTimeoutSec <= 0 {
		cfg.Runtime.CommandTimeoutSec = 300
	}
	cfg.Runtime.GuardrailsMode = normalizeGuardrailsMode(cfg.Runtime.GuardrailsMode)
	normalizeRoleProviderOverride(&cfg.RoleProviders.Planner)
	normalizeRoleProviderOverride(&cfg.RoleProviders.Generator)
	normalizeRoleProviderOverride(&cfg.RoleProviders.Evaluator)
	normalizeRoleProviderOverride(&cfg.RoleProviders.Explorer)
	if len(cfg.Runtime.MultiAgent.WorkerProfiles) > 0 {
		normalizedProfiles := make(map[string]RoleProviderOverride, len(cfg.Runtime.MultiAgent.WorkerProfiles))
		for rawName, profile := range cfg.Runtime.MultiAgent.WorkerProfiles {
			name := strings.ToLower(strings.TrimSpace(rawName))
			if name == "" {
				continue
			}
			normalizeRoleProviderOverride(&profile)
			normalizedProfiles[name] = profile
		}
		cfg.Runtime.MultiAgent.WorkerProfiles = normalizedProfiles
	}
	for name, provider := range cfg.Providers {
		provider.APIProvider = normalizeAPIProvider(provider.APIProvider)
		provider.ReasoningSummary = normalizeReasoningSummary(provider.ReasoningSummary)
		// The Messages API only accepts lower-case effort levels; normalize the
		// same way role overrides and thinking levels already are.
		provider.OutputConfigEffort = strings.ToLower(strings.TrimSpace(provider.OutputConfigEffort))
		normalizeProviderThinking(&provider)
		if provider.ContextWindowTokens < 0 {
			provider.ContextWindowTokens = 0
		}
		normalizeProviderTimeouts(&provider)
		normalizeProviderRetry(&provider)
		if apiProvider, err := EffectiveAPIProvider(name, provider); err == nil && apiProvider == "openai-compatible" && provider.WireAPI == "" {
			provider.WireAPI = "responses"
		}
		cfg.Providers[name] = provider
	}
	if cfg.Runtime.MaxTurnsSoft <= 0 {
		cfg.Runtime.MaxTurnsSoft = 24
	}
	if cfg.Runtime.MaxTurnsHard <= 0 {
		cfg.Runtime.MaxTurnsHard = -1
	}
	if cfg.Runtime.Steer.PollIntervalMS <= 0 {
		cfg.Runtime.Steer.PollIntervalMS = 250
	}
	if cfg.Runtime.MultiAgent.MaxDepth <= 0 {
		cfg.Runtime.MultiAgent.MaxDepth = 1
	}
	if cfg.Runtime.MultiAgent.MaxActiveChildren <= 0 {
		cfg.Runtime.MultiAgent.MaxActiveChildren = 4
	}
	if cfg.Runtime.MultiAgent.CancelGraceSec <= 0 {
		cfg.Runtime.MultiAgent.CancelGraceSec = 5
	}
	if strings.TrimSpace(cfg.Runtime.Isolation.DefaultMode) == "" {
		cfg.Runtime.Isolation.DefaultMode = "off"
	}
	if cfg.Runtime.Queue.PollIntervalMS <= 0 {
		cfg.Runtime.Queue.PollIntervalMS = 1000
	}
	if cfg.Runtime.Queue.ReaperIntervalMS < 0 {
		cfg.Runtime.Queue.ReaperIntervalMS = 0
	}
	if cfg.Runtime.Queue.LeaseStaleAfterSec < 0 {
		cfg.Runtime.Queue.LeaseStaleAfterSec = 0
	}
	if cfg.Runtime.Queue.BackgroundWaitTimeoutSec < 0 {
		cfg.Runtime.Queue.BackgroundWaitTimeoutSec = 0
	}
	normalizeChildBudget(&cfg.Runtime.ChildBudget)
	cfg.Runtime.Shell.Sandbox = strings.ToLower(strings.TrimSpace(cfg.Runtime.Shell.Sandbox))
	cfg.Runtime.ExecPolicy.Mode = normalizeExecPolicyMode(cfg.Runtime.ExecPolicy.Mode)
	if cfg.Runtime.Compact.KeepRecentToolResults <= 0 {
		cfg.Runtime.Compact.KeepRecentToolResults = 3
	}
	if cfg.Runtime.Compact.KeepRecentToolResultBytes <= 0 {
		cfg.Runtime.Compact.KeepRecentToolResultBytes = DefaultCompactKeepRecentToolResultBytes
	}
	if cfg.Runtime.Compact.UtilizationFactor <= 0 || cfg.Runtime.Compact.UtilizationFactor > 1 {
		cfg.Runtime.Compact.UtilizationFactor = DefaultCompactUtilizationFactor
	}
	if cfg.Runtime.Compact.KeepRecentMessages < 0 {
		cfg.Runtime.Compact.KeepRecentMessages = 0
	}
	if cfg.Runtime.Compact.SemanticSummary.MaxInputChars <= 0 {
		cfg.Runtime.Compact.SemanticSummary.MaxInputChars = DefaultCompactSemanticSummaryMaxInputChars
	}
	if cfg.Runtime.Compact.SemanticSummary.TimeoutSec <= 0 {
		cfg.Runtime.Compact.SemanticSummary.TimeoutSec = DefaultCompactSemanticSummaryTimeoutSec
	}
	normalizeToolOutput(&cfg.Runtime.ToolOutput)
	if cfg.Runtime.ProviderAutoResume.MaxAttempts <= 0 {
		cfg.Runtime.ProviderAutoResume.MaxAttempts = defaultProviderAutoResumeMaxAttempt
	}
	if cfg.Runtime.Degeneration.ReminderAfter <= 0 {
		cfg.Runtime.Degeneration.ReminderAfter = 2
	}
	if cfg.Runtime.Degeneration.GiveUpAfter <= cfg.Runtime.Degeneration.ReminderAfter {
		cfg.Runtime.Degeneration.GiveUpAfter = cfg.Runtime.Degeneration.ReminderAfter + 2
	}
	if cfg.Hooks.DefaultTimeoutSec <= 0 {
		cfg.Hooks.DefaultTimeoutSec = 300
	}
	if cfg.Runtime.RalphLoop.MaxIterations <= 0 {
		cfg.Runtime.RalphLoop.MaxIterations = 5
	}
	if len(cfg.Runtime.ShellEnvAllowlist) == 0 {
		cfg.Runtime.ShellEnvAllowlist = []string{"PATH", "HOME", "LANG", "TERM"}
	}
	cfg.Session.Dir = resolveMaybeRelative(cwd, cfg.Session.Dir)
	cfg.Runtime.Isolation.RootDir = normalizeIsolationRootDir(cwd, cfg.Runtime.Isolation.RootDir)
	for i, dir := range cfg.Skills.Dirs {
		cfg.Skills.Dirs[i] = resolveMaybeRelative(cwd, dir)
	}
}

func normalizeToolOutput(policy *ToolOutputConfig) {
	if policy == nil {
		return
	}
	policy.LLMOutputMaxBytes = normalizeBoundedPositive(policy.LLMOutputMaxBytes, DefaultToolOutputLLMMaxBytes, MinToolOutputLLMMaxBytes, MaxToolOutputLLMMaxBytes)
	policy.DisplayOutputMaxBytes = normalizeBoundedPositive(policy.DisplayOutputMaxBytes, DefaultToolOutputDisplayMaxBytes, MinToolOutputDisplayMaxBytes, MaxToolOutputDisplayMaxBytes)
	policy.ArtifactFileMaxBytes = normalizeBoundedPositive(policy.ArtifactFileMaxBytes, DefaultToolOutputArtifactFileMaxBytes, MinToolOutputArtifactFileMaxBytes, MaxToolOutputArtifactFileMaxBytes)
	policy.ArtifactSessionMaxBytes = normalizeBoundedPositive(policy.ArtifactSessionMaxBytes, DefaultToolOutputArtifactSessionMaxBytes, MinToolOutputArtifactSessionMaxBytes, MaxToolOutputArtifactSessionMaxBytes)
	policy.ArtifactMaxFiles = normalizeBoundedPositive(policy.ArtifactMaxFiles, DefaultToolOutputArtifactMaxFiles, MinToolOutputArtifactMaxFiles, MaxToolOutputArtifactMaxFiles)
}

func normalizeBoundedPositive(value, fallback, minimum, maximum int) int {
	if value <= 0 {
		return fallback
	}
	if value < minimum {
		return minimum
	}
	if value > maximum {
		return maximum
	}
	return value
}

func normalizeChildBudget(budget *ChildBudgetConfig) {
	if budget == nil {
		return
	}
	if budget.MaxActiveRuntimeSec <= 0 && budget.MaxWallClockSec > 0 {
		budget.MaxActiveRuntimeSec = budget.MaxWallClockSec
	}
	if budget.MaxTurnsPerAttempt <= 0 && budget.MaxTurns > 0 {
		budget.MaxTurnsPerAttempt = budget.MaxTurns
	}
	if budget.MaxActiveRuntimeSec < 0 {
		budget.MaxActiveRuntimeSec = 0
	}
	if budget.MaxElapsedSec < 0 {
		budget.MaxElapsedSec = 0
	}
	if budget.MaxTurnsPerAttempt < 0 {
		budget.MaxTurnsPerAttempt = 0
	}
	if budget.MaxTokens < 0 {
		budget.MaxTokens = 0
	}
	if budget.MaxRequests < 0 {
		budget.MaxRequests = 0
	}
	if budget.LeaseTTLSec < 0 {
		budget.LeaseTTLSec = 0
	}
	if budget.HeartbeatTTLMS < 0 {
		budget.HeartbeatTTLMS = 0
	}
	if budget.ActiveRuntimeCheckpointMS <= 0 {
		budget.ActiveRuntimeCheckpointMS = DefaultChildBudgetActiveRuntimeCheckpointMS
	}
	if budget.ActiveRuntimeCheckpointMS < MinChildBudgetActiveRuntimeCheckpointMS {
		budget.ActiveRuntimeCheckpointMS = MinChildBudgetActiveRuntimeCheckpointMS
	}
	if budget.ActiveRuntimeCheckpointMS > MaxChildBudgetActiveRuntimeCheckpointMS {
		budget.ActiveRuntimeCheckpointMS = MaxChildBudgetActiveRuntimeCheckpointMS
	}
	if budget.MaxWallClockSec < 0 {
		budget.MaxWallClockSec = 0
	}
	if budget.MaxTurns < 0 {
		budget.MaxTurns = 0
	}
	// Legacy aliases are read-only compatibility inputs. Once normalized, keep a
	// single canonical in-memory policy so subsequent writes cannot emit both
	// names with diverging values.
	budget.MaxWallClockSec = 0
	budget.MaxTurns = 0
}

func normalizeRoleProviderOverride(override *RoleProviderOverride) {
	if override == nil {
		return
	}
	override.Provider = strings.TrimSpace(override.Provider)
	override.APIProvider = normalizeAPIProvider(override.APIProvider)
	override.BaseURL = strings.TrimSpace(override.BaseURL)
	override.Model = strings.TrimSpace(override.Model)
	override.ReasoningEffort = strings.ToLower(strings.TrimSpace(override.ReasoningEffort))
	override.OutputConfigEffort = strings.ToLower(strings.TrimSpace(override.OutputConfigEffort))
	if override.MaxOutputTokens < 0 {
		override.MaxOutputTokens = 0
	}
}

func (c *Config) RoleProviderOverride(role string) RoleProviderOverride {
	switch strings.ToLower(strings.TrimSpace(role)) {
	case "planner":
		return c.RoleProviders.Planner
	case "generator":
		return c.RoleProviders.Generator
	case "evaluator":
		return c.RoleProviders.Evaluator
	case "explorer":
		return c.RoleProviders.Explorer
	default:
		return RoleProviderOverride{}
	}
}

func normalizeGuardrailsMode(value string) string {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "", "standard":
		return "standard"
	case "yolo":
		return "yolo"
	default:
		return "standard"
	}
}

func normalizeExecPolicyMode(value string) string {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "", "warn", "warning", "warning-only":
		return "warn"
	case "deny", "block":
		return "deny"
	case "off", "disabled", "none":
		return "off"
	default:
		return "warn"
	}
}

func resolveMaybeRelative(cwd, value string) string {
	if value == "" {
		return value
	}
	value = expandHomeDir(value)
	if filepath.IsAbs(value) {
		return value
	}
	return filepath.Join(cwd, value)
}

// ResolvePath applies the same home and invocation-directory expansion used
// when loading path values from the configuration file.
func ResolvePath(cwd, value string) string {
	return resolveMaybeRelative(cwd, value)
}

func normalizeIsolationRootDir(cwd, value string) string {
	value = strings.TrimSpace(value)
	if value == "" || filepath.Clean(value) == filepath.Clean(legacyIsolationRootDir) {
		return defaultIsolationRootDir()
	}
	return resolveMaybeRelative(cwd, value)
}

func expandHomeDir(value string) string {
	value = strings.TrimSpace(value)
	if value == "" || value[0] != '~' {
		return value
	}
	if value != "~" && !strings.HasPrefix(value, "~/") {
		return value
	}
	home, err := os.UserHomeDir()
	if err != nil || strings.TrimSpace(home) == "" {
		return value
	}
	if value == "~" {
		return home
	}
	return filepath.Join(home, value[2:])
}

func defaultIsolationRootDir() string {
	home, err := os.UserHomeDir()
	if err == nil && strings.TrimSpace(home) != "" {
		return filepath.Join(home, ".aegis-agent", "_worktrees")
	}
	return filepath.Join(os.TempDir(), "aegis-agent", "_worktrees")
}

func (c *Config) ProviderConfig(name string) (Provider, error) {
	if name == "" {
		name = c.DefaultProvider
	}
	value, ok := c.Providers[name]
	if !ok {
		return Provider{}, errors.New("unknown provider: " + name)
	}
	return value, nil
}

func (c *Config) APIKey(providerName string) string {
	provider, ok := c.Providers[providerName]
	if !ok {
		return ""
	}
	return provider.ResolvedAPIKey()
}

func EffectiveAPIProvider(name string, provider Provider) (string, error) {
	if normalized := normalizeAPIProvider(provider.APIProvider); normalized != "" {
		return normalized, nil
	}
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "openai", "openai-compatible":
		return "openai-compatible", nil
	case "anthropic":
		return "anthropic-compatible", nil
	case "google":
		return "google", nil
	default:
		return "", fmt.Errorf("custom provider %q requires api_provider", name)
	}
}

func normalizeAPIProvider(value string) string {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "", "default":
		return ""
	case "openai-compatible", "responses":
		return "openai-compatible"
	case "anthropic-compatible", "anthropic":
		return "anthropic-compatible"
	case "google", "gemini":
		return "google"
	default:
		return strings.ToLower(strings.TrimSpace(value))
	}
}

func normalizeReasoningSummary(value string) string {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "", "default", "provider_default":
		return ""
	case "auto", "concise", "detailed", "none":
		return strings.ToLower(strings.TrimSpace(value))
	case "off":
		return "none"
	default:
		return strings.ToLower(strings.TrimSpace(value))
	}
}

func ParseFileMode(value string, fallback fs.FileMode) (fs.FileMode, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return fallback & 0o777, nil
	}
	parsed, err := strconv.ParseUint(value, 8, 32)
	if err != nil {
		return 0, fmt.Errorf("invalid file mode %q: %w", value, err)
	}
	return fs.FileMode(parsed) & 0o777, nil
}

func MarshalYAML(cfg *Config) ([]byte, error) {
	return yaml.Marshal(cfg)
}

func WriteFile(path string, cfg *Config) error {
	if strings.TrimSpace(path) == "" {
		return errors.New("config path is required")
	}
	toWrite := cfg
	if cfg != nil && cfg.hasProviderProvenance {
		cloned, err := Clone(cfg)
		if err != nil {
			return err
		}
		filtered := make(map[string]Provider, len(cloned.Providers))
		for name, p := range cloned.Providers {
			if cfg.declaredProviders[name] {
				if p.RequestTimeoutSec > 0 && p.TimeoutSec == p.RequestTimeoutSec {
					p.TimeoutSec = 0
				}
				filtered[name] = p
			}
		}
		cloned.Providers = filtered
		toWrite = cloned
	}
	data, err := MarshalYAML(toWrite)
	if err != nil {
		return err
	}
	return fileutil.AtomicWriteFileNoSymlink(path, data, 0o600)
}

func workspaceConfigTrusted(_ string) bool {
	value := strings.TrimSpace(os.Getenv("AEGIS_AGENT_TRUST_WORKSPACE_CONFIG"))
	return strings.EqualFold(value, "1") || strings.EqualFold(value, "true")
}

func Clone(cfg *Config) (*Config, error) {
	data, err := MarshalYAML(cfg)
	if err != nil {
		return nil, err
	}
	var out Config
	if err := yaml.Unmarshal(data, &out); err != nil {
		return nil, err
	}
	if cfg != nil {
		out.loadReport = cloneLoadReport(cfg.loadReport)
		out.hasProviderProvenance = cfg.hasProviderProvenance
		out.declaredProviders = maps.Clone(cfg.declaredProviders)
		out.allowBuiltinConfig = cfg.allowBuiltinConfig
	}
	return &out, nil
}

func isBuiltinProviderName(name string) bool {
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "openai", "anthropic", "google", "openai-compatible":
		return true
	default:
		return false
	}
}

// ProviderSource reports whether a provider profile came from a loaded config
// file / explicit settings mutation ("file") or builtin defaults ("builtin").
func (c *Config) ProviderSource(name string) string {
	if c == nil {
		return ProviderSourceBuiltin
	}
	if c.declaredProviders[name] {
		return ProviderSourceFile
	}
	if c.hasProviderProvenance {
		return ProviderSourceBuiltin
	}
	if isBuiltinProviderName(name) {
		return ProviderSourceBuiltin
	}
	return ProviderSourceFile
}

// HasLoadedConfigFile reports whether LoadWithReport read at least one config file.
func (c *Config) HasLoadedConfigFile() bool {
	if c == nil || !c.loadReport.Complete {
		return false
	}
	for _, source := range c.loadReport.Sources {
		if source.Outcome == "loaded" {
			return true
		}
	}
	return false
}

// SetAllowBuiltinConfig records explicit operator authorization (e.g.
// --allow-builtin-config) to execute against builtin provider defaults.
func (c *Config) SetAllowBuiltinConfig(allow bool) {
	if c != nil {
		c.allowBuiltinConfig = allow
	}
}

// AllowBuiltinConfig reports whether builtin provider profiles are authorized
// for execution. Directly assembled configs (SDK/tests without a completed load
// report) are explicit inputs; loaded configurations require explicit
// authorization via SetAllowBuiltinConfig(true).
func (c *Config) AllowBuiltinConfig() bool {
	if c == nil {
		return false
	}
	if !c.loadReport.Complete {
		return true
	}
	return c.allowBuiltinConfig
}

// WorkerModelProfile looks up an explicitly configured worker model profile by name.
func (c *Config) WorkerModelProfile(name string) (RoleProviderOverride, bool) {
	if c == nil || len(c.Runtime.MultiAgent.WorkerProfiles) == 0 {
		return RoleProviderOverride{}, false
	}
	key := strings.ToLower(strings.TrimSpace(name))
	if key == "" {
		return RoleProviderOverride{}, false
	}
	profile, ok := c.Runtime.MultiAgent.WorkerProfiles[key]
	return profile, ok
}

// MarkProviderDeclared marks a provider profile as explicitly declared so
// subsequent writes preserve it without materializing untouched builtin defaults.
func (c *Config) MarkProviderDeclared(name string) {
	if c == nil || strings.TrimSpace(name) == "" {
		return
	}
	if c.declaredProviders == nil {
		c.declaredProviders = make(map[string]bool)
	}
	c.declaredProviders[name] = true
}

// ValidateBaseURL checks that baseURL is a valid http/https URL with a host
// and without embedded userinfo credentials. When required is false, an empty
// baseURL is allowed (for example on role_providers overrides that inherit the
// base provider URL).
func ValidateBaseURL(baseURL string, required bool) error {
	trimmed := strings.TrimSpace(baseURL)
	if trimmed == "" {
		if required {
			return fmt.Errorf("base_url is required")
		}
		return nil
	}
	parsed, err := url.Parse(trimmed)
	if err != nil {
		return fmt.Errorf("base_url is not a valid URL: %w", err)
	}
	scheme := strings.ToLower(strings.TrimSpace(parsed.Scheme))
	if scheme != "http" && scheme != "https" {
		return fmt.Errorf("base_url scheme must be http or https, got %q", parsed.Scheme)
	}
	if strings.TrimSpace(parsed.Host) == "" || strings.TrimSpace(parsed.Hostname()) == "" {
		return fmt.Errorf("base_url must include a host")
	}
	if parsed.User != nil {
		return fmt.Errorf("base_url must not contain userinfo credentials")
	}
	return nil
}

// ValidateAnthropicBaseURL rejects base_url values ending with /v1 (or /v1/) for
// anthropic-compatible providers because AnthropicAdapter appends /v1/messages.
func ValidateAnthropicBaseURL(baseURL string) error {
	trimmed := strings.TrimSpace(baseURL)
	if trimmed == "" {
		return nil
	}
	parsed, err := url.Parse(trimmed)
	if err != nil {
		return nil
	}
	cleanPath := strings.TrimRight(parsed.Path, "/")
	if cleanPath == "/v1" || strings.HasSuffix(strings.ToLower(cleanPath), "/v1") {
		suggested := *parsed
		suggested.User = nil
		suggested.RawQuery = ""
		suggested.Fragment = ""
		suggested.Path = cleanPath[:len(cleanPath)-3]
		origin := strings.TrimRight(suggested.String(), "/")
		return fmt.Errorf("anthropic-compatible base_url must not end with /v1 (got %q; the adapter appends /v1/messages, so use the origin such as %q)", trimmed, origin)
	}
	return nil
}

// ValidateProviderEndpoint validates URL syntax/scheme and protocol-specific
// endpoint conventions for apiProvider.
func ValidateProviderEndpoint(apiProvider, baseURL string, required bool) error {
	if err := ValidateBaseURL(baseURL, required); err != nil {
		return err
	}
	if normalizeAPIProvider(apiProvider) == "anthropic-compatible" {
		if err := ValidateAnthropicBaseURL(baseURL); err != nil {
			return err
		}
	}
	return nil
}

// ValidateEffortValue rejects control characters or whitespace in effort
// values while allowing forward-compatible provider-native effort names.
func ValidateEffortValue(field, value string) error {
	if value == "" {
		return nil
	}
	for _, r := range value {
		if unicode.IsSpace(r) || unicode.IsControl(r) {
			return fmt.Errorf("invalid %s %q: must not contain whitespace or control characters", field, value)
		}
	}
	return nil
}

// ValidateProviderProfile validates a single provider profile's protocol
// family, required model/base_url fields, URL syntax, and thinking/effort
// settings.
func ValidateProviderProfile(name string, provider Provider) error {
	return ValidateProviderProfileOptions(name, provider, true, true)
}

// ValidateProviderProfileOptions validates a provider profile with explicit
// control over whether model and base_url must be non-empty (partial settings
// mutations that do not touch base_url/model still validate non-empty values
// while explicit updates require them).
func ValidateProviderProfileOptions(name string, provider Provider, requireModel, requireBaseURL bool) error {
	apiProvider, err := EffectiveAPIProvider(name, provider)
	if err != nil {
		return err
	}
	switch apiProvider {
	case "openai-compatible", "anthropic-compatible", "google":
	default:
		return fmt.Errorf("unsupported api_provider for %s: %s", name, apiProvider)
	}
	if requireModel && strings.TrimSpace(provider.Model) == "" {
		return fmt.Errorf("model is required")
	}
	if err := ValidateProviderEndpoint(apiProvider, provider.BaseURL, requireBaseURL); err != nil {
		return err
	}
	if err := ValidateEffortValue("reasoning_effort", provider.ReasoningEffort); err != nil {
		return err
	}
	if err := ValidateEffortValue("output_config_effort", provider.OutputConfigEffort); err != nil {
		return err
	}
	return ValidateProviderThinking(name, provider)
}

// ValidateRoleProviderOverride validates a single role_providers.<role>
// override, inheriting default_provider's protocol family when neither
// provider nor api_provider is explicitly set on the override.
func ValidateRoleProviderOverride(cfg *Config, role string, override RoleProviderOverride) error {
	role = strings.ToLower(strings.TrimSpace(role))
	if override.MaxOutputTokens < 0 {
		return fmt.Errorf("role_providers.%s.max_output_tokens must be non-negative", role)
	}
	if err := ValidateEffortValue("reasoning_effort", override.ReasoningEffort); err != nil {
		return fmt.Errorf("role_providers.%s: %w", role, err)
	}
	if err := ValidateEffortValue("output_config_effort", override.OutputConfigEffort); err != nil {
		return fmt.Errorf("role_providers.%s: %w", role, err)
	}
	apiProvider := normalizeAPIProvider(override.APIProvider)
	if apiProvider != "" {
		switch apiProvider {
		case "openai-compatible", "anthropic-compatible", "google":
		default:
			return fmt.Errorf("role_providers.%s: unsupported api_provider %q", role, override.APIProvider)
		}
	} else if cfg != nil {
		explicitProvider := strings.TrimSpace(override.Provider)
		targetProvider := explicitProvider
		if targetProvider == "" {
			targetProvider = strings.TrimSpace(cfg.DefaultProvider)
		}
		if explicitProvider != "" {
			baseProvider, ok := cfg.Providers[explicitProvider]
			if !ok {
				return fmt.Errorf("role_providers.%s: unknown provider %q", role, explicitProvider)
			}
			resolved, err := EffectiveAPIProvider(explicitProvider, baseProvider)
			if err != nil {
				return fmt.Errorf("role_providers.%s: %w", role, err)
			}
			apiProvider = resolved
		} else if baseProvider, ok := cfg.Providers[targetProvider]; ok {
			resolved, err := EffectiveAPIProvider(targetProvider, baseProvider)
			if err == nil {
				apiProvider = resolved
			}
		}
	}
	if strings.TrimSpace(override.BaseURL) != "" {
		if err := ValidateProviderEndpoint(apiProvider, override.BaseURL, false); err != nil {
			return fmt.Errorf("role_providers.%s: %w", role, err)
		}
	}
	return nil
}

// ValidateRoleProviders validates all role_providers overrides on cfg.
func ValidateRoleProviders(cfg *Config) error {
	if cfg == nil {
		return nil
	}
	for _, entry := range []struct {
		role     string
		override RoleProviderOverride
	}{
		{"planner", cfg.RoleProviders.Planner},
		{"generator", cfg.RoleProviders.Generator},
		{"evaluator", cfg.RoleProviders.Evaluator},
		{"explorer", cfg.RoleProviders.Explorer},
	} {
		if err := ValidateRoleProviderOverride(cfg, entry.role, entry.override); err != nil {
			return err
		}
	}
	return nil
}

// ValidateProvidersConfig validates provider thinking, required fields,
// endpoint conventions, and role_providers overrides.
func ValidateProvidersConfig(cfg *Config) error {
	if err := ValidateProvidersThinking(cfg); err != nil {
		return err
	}
	if cfg == nil {
		return nil
	}
	for name, provider := range cfg.Providers {
		if err := ValidateProviderProfile(name, provider); err != nil {
			return fmt.Errorf("provider %s: %w", name, err)
		}
	}
	if err := ValidateRoleProviders(cfg); err != nil {
		return err
	}
	for name, profile := range cfg.Runtime.MultiAgent.WorkerProfiles {
		if err := ValidateRoleProviderOverride(cfg, "worker_profiles."+name, profile); err != nil {
			return err
		}
	}
	return nil
}

func boolPtr(value bool) *bool {
	return &value
}

func normalizeProviderRetry(retryProvider *Provider) {
	if retryProvider == nil {
		return
	}
	if retryProvider.Retry == (Retry{}) {
		retryProvider.Retry = Retry{
			MaxAttempts:    defaultRetryMaxAttempts,
			BaseDelayMS:    defaultRetryBaseDelayMS,
			Retry5xx:       true,
			RetryTransport: true,
		}
		return
	}
	if retryProvider.Retry.MaxAttempts <= 0 {
		retryProvider.Retry.MaxAttempts = defaultRetryMaxAttempts
	}
	if retryProvider.Retry.BaseDelayMS <= 0 {
		retryProvider.Retry.BaseDelayMS = defaultRetryBaseDelayMS
	}
}

func normalizeProviderTimeouts(provider *Provider) {
	if provider == nil {
		return
	}
	switch {
	case provider.RequestTimeoutSec > 0:
		if provider.TimeoutSec <= 0 {
			provider.TimeoutSec = provider.RequestTimeoutSec
		}
	case provider.TimeoutSec > 0:
		provider.RequestTimeoutSec = provider.TimeoutSec
	default:
		provider.TimeoutSec = defaultProviderRequestTimeoutSec
		provider.RequestTimeoutSec = defaultProviderRequestTimeoutSec
	}
	if provider.StreamIdleTimeoutMS <= 0 {
		provider.StreamIdleTimeoutMS = defaultProviderStreamIdleTimeoutMS
	}
}
