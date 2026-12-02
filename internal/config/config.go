// Package config loads the harness's v1 configuration: a TOML file at the
// user config dir overlaid on pure defaults, with env overrides on top and
// API keys that live only in the environment. Precedence is
// defaults < file < env. A missing config file is pure defaults; malformed
// TOML and unknown keys fail fast with an error.
//
// After og-z1m.8 there are no top-level model/base_url/api_key_env/wire/
// gateway keys: every boot parameter lives in a [providers.<name>] table, and
// the only top-level selector key is `provider` (with GENIE_PROVIDER the one
// surviving env override for it).
package config

import (
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/BurntSushi/toml"
	"github.com/okayest-dev/genie/internal/gates"
	"github.com/okayest-dev/genie/internal/llm"
	"github.com/okayest-dev/genie/internal/modelinfo"
	"github.com/okayest-dev/genie/internal/tasktools"
	"github.com/okayest-dev/genie/internal/theme"
	"github.com/okayest-dev/genie/internal/worktree"
)

// Defaults for every configurable scalar.
const (
	defaultModel       = "big-pickle"
	defaultBaseURL     = "https://opencode.ai/zen/v1"
	defaultAPIKeyEnv   = "OPENCODE_API_KEY"
	defaultBashTimeout = 120 * time.Second

	// defaultHookFailureThreshold is the consecutive-failure count at which a
	// (plugin, event) hook is dropped from participation. Three is the smallest
	// value that both tolerates a single transient hiccup and still bounds a
	// deterministically-broken hook within a few calls.
	defaultHookFailureThreshold = 3
	// defaultHookRecovery is the cooldown before a single half-open probe is
	// admitted on a tripped (plugin, event) hook.
	defaultHookRecovery = 60 * time.Second

	configFileName = "config.toml"
)

// defaultProviders are the shipped config defaults: every valid provider a
// fresh install can boot on, one per bundled wire, each carrying whatever can
// be defaulted — a known base_url, the conventional api_key_env name, and a
// sane default model. Onboarding is pick a provider (and set a key if you need
// to). A file [providers.*] table overlays the same-name default, so a user
// overrides only what they set.
var defaultProviders = map[string]Provider{
	"zen": {
		Wire: llm.WireOpenAI, BaseURL: defaultBaseURL,
		APIKeyEnv: defaultAPIKeyEnv, Model: defaultModel,
	},
	"openai": {
		Wire: llm.WireOpenAI, BaseURL: "https://api.openai.com/v1",
		APIKeyEnv: "OPENAI_API_KEY", Model: "gpt-4o",
	},
	"anthropic": {
		Wire: llm.WireAnthropic, BaseURL: "https://api.anthropic.com",
		APIKeyEnv: "ANTHROPIC_API_KEY", Model: "claude-sonnet-4-5",
	},
	"responses": {
		Wire: llm.WireOpenAIResponses, BaseURL: "https://api.openai.com/v1",
		APIKeyEnv: "OPENAI_API_KEY", Model: "gpt-4o",
	},
	"google": {
		Wire: llm.WireGoogle, BaseURL: "https://generativelanguage.googleapis.com/v1beta",
		APIKeyEnv: "GEMINI_API_KEY", Model: "gemini-2.5-pro",
	},
	"copilot": {
		// Copilot authenticates through its own credential store (ADR-0002);
		// there is no api_key_env, and its API base comes from the token
		// exchange's endpoints.api rather than a configured base_url. The
		// active GitHub host defaults to github.com; a GHE tenant sets
		// opts.domain.
		Wire:  llm.WireCopilot,
		Model: "gpt-4o",
	},
	"bedrock": {
		// Bedrock authenticates through the AWS SDK standard credential chain
		// (env vars, shared config, SSO, assume-role, credential_process) —
		// no api_key_env, no base_url (the SDK resolves the regional
		// endpoint). A specific AWS profile or region is selected with
		// opts.profile / opts.region; absent, the chain's defaults apply.
		Wire:  llm.WireBedrock,
		Model: "anthropic.claude-sonnet-4-6",
	},
	"openrouter": {
		// OpenRouter provides an OpenAI-compatible API gateway to many models.
		// The base URL is the OpenRouter API endpoint; the API key is the
		// OpenRouter key from the user's account. The default model is one of
		// the free models available on OpenRouter.
		Wire: llm.WireOpenAI, BaseURL: "https://openrouter.ai/api/v1",
		APIKeyEnv: "OPENROUTER_API_KEY", Model: "recursive/flint-v1.0:free",
	},
	"litellm": {
		// LiteLLM is an OpenAI-compatible proxy that can route to many LLM backends.
		// The base URL is the LiteLLM proxy endpoint (default local); the API key
		// is the LiteLLM master key if configured. The default model is a common
		// model alias.
		Wire: llm.WireLiteLLM, BaseURL: "http://localhost:4000/v1",
		APIKeyEnv: "LITELLM_API_KEY", Model: "gpt-3.5-turbo",
	},
	"litellm-oauth": {
		// LiteLLM Enterprise with OAuth2 authentication.
		// The proxy validates tokens against an IdP; the client uses OAuth2
		// (client credentials or device flow) to obtain access tokens.
		// Configure oauth2_token_url, oauth2_client_id, oauth2_client_secret_env,
		// and optionally oauth2_scopes, oauth2_audience, or device flow endpoints.
		Wire:  llm.WireLiteLLMOAuth,
		BaseURL: "http://localhost:4000/v1",
		Model: "gpt-3.5-turbo",
		AuthType: "oauth2",
		Opts: map[string]any{
			"oauth2_token_url":          "https://example.com/oauth/token",
			"oauth2_client_id":          "test-client",
			"oauth2_client_secret_env":  "LITELLM_OAUTH_CLIENT_SECRET",
			"oauth2_scopes":             []string{"openid", "profile"},
		},
	},
}

// Tools holds the four per-tool toggles. All default to enabled; a disabled
// tool is omitted from the tools array sent to the provider.
type Tools struct {
	Read        bool
	Write       bool
	Edit        bool
	Bash        bool
	Code        bool
	CodeTimeout time.Duration
}

// Context holds the harness-level context-management knobs. These control how
// prior conversation turns are carried into each new turn and the budget the
// conversation is kept within.
type Context struct {
	// Turns is the number of prior turns of history injected into each new
	// turn's request. Zero means unlimited (the whole conversation), which is
	// the default so the model remembers every earlier turn.
	Turns int
	// BudgetTokens, when > 0, is the absolute context budget in tokens.
	// When zero, the budget is derived from BudgetPercent of the model's
	// authoritative context window.
	BudgetTokens int
	// BudgetPercent is the context budget expressed as a percentage of the
	// model's context window, used when BudgetTokens is not set. Defaults to
	// 75, keeping headroom so a conversation cannot silently blow the window.
	BudgetPercent float64
	// Windows maps a model ID to an explicit context-window override (in
	// tokens). An override takes precedence over provider-reported data.
	Windows map[string]int
	// DefaultWindowTokens is the fallback context window used when no
	// authoritative provider window exists and no per-model override is set.
	// This is a last-resort fallback, never a replacement for provider data:
	// an override still wins, and a reported window still wins.
	DefaultWindowTokens int
	// PluginsOrder is the deterministic chain order for plugin context hooks
	// (before_request/after_response). A plugin not listed is appended in
	// registration order. Empty means registration order for all.
	PluginsOrder []string
	// ActiveCompact and ActiveCondense name the single-active compact/condense
	// implementation. "builtin" selects the harness's own (the default); empty
	// auto-resolves and errors when ambiguous.
	ActiveCompact  string
	ActiveCondense string
	// CondenseSize is the per-call token threshold above which a prior-turn
	// tool result is condensed (or, with net-drop, dropped) before a request is
	// forwarded. Zero disables condensation.
	CondenseSize int
	// NetDrop drops oversized prior-turn tool results from requests entirely
	// (their assistant tool-call stays), so the model sees the call was
	// invoked. Off by default.
	NetDrop bool
	// SummaryModel names the model used to generate LLM-written compaction
	// summaries and handoff briefs. When unset, compaction stays mechanical
	// (buildSummary) while briefs use the session's active model. When set,
	// that model writes both. The value must name a model in the active
	// provider's catalog.
	SummaryModel string
	// MaxOutputTokens is the global output token cap sent to every wire.
	// 0 preserves each wire's current behaviour (anthropic/bedrock keep their
	// 4096 fallback; openai, responses, google, copilot send no cap).
	// Set means every wire gets this cap. Provider 400s on the cap retry once
	// with the cap dropped before the tools fallback.
	MaxOutputTokens int
	// AutoContinue enables automatic continuation when a turn ends with
	// FinishLength and no native tool calls. The continuation request uses a
	// pinned preamble, disables tools, and runs max_continuations additional
	// attempts. On give-up, the partial reply is persisted verbatim.
	AutoContinue bool
	// MaxContinuations is the number of *additional* continuation attempts
	// after the initial truncated response. Default 2 means 3 total requests.
	MaxContinuations int
}

// Lifecycle holds the lifecycle-hooks plugin seam knobs (og-cbu.3/og-cbu.4).
type Lifecycle struct {
	// PluginsOrder is the shared chain order for lifecycle events (default:
	// registration order). Request-side events fire in this order, response-side
	// events reversed (onion).
	PluginsOrder []string
}

// Hooks is the plugin-hook circuit-breaker policy (og-9xd). It governs every
// hook seam — the five lifecycle events and the four context events — which
// share one per-(plugin, event) breaker.
type Hooks struct {
	// FailureThreshold is the number of *consecutive* failures on one
	// (plugin, event) before that hook is dropped from participation for the
	// cooldown. Zero disables the breaker (every failure degrades as before).
	FailureThreshold int
	// Recovery is the cooldown before a single half-open probe is admitted on a
	// tripped event. Zero makes the breaker a one-way door for the process
	// lifetime.
	Recovery time.Duration
}

// Skills holds the skill-discovery knobs (og-uem.12.2). Defaults to a
// three-directory stack in priority order: the project-local .genie/skills,
// the external ecosystem at ~/.agents/skills, and the user config dir.
// Enable is an allowlist (when set, only named skills load); Disable is a
// denylist applied on top.
type Skills struct {
	Dirs    []string
	Enable  []string
	Disable []string
}

// Provider is one declared provider, named by its [providers.<name>] table
// key. A provider is the config unit the harness boots on and switches
// between: one wire, one endpoint, one default model. The shape itself is
// llm.Provider — this alias keeps config's public surface without a second
// declaration of the same six fields.
//
// The surface is exactly six keys — wire, base_url, api_key_env, model,
// models, opts — each a multi-valued knob. Singleton settings (which provider
// is active, which wire hosts a provider) live in code or the top-level
// selector, never as a fixed-value config key, so a user cannot configure them
// wrong.
type Provider = llm.Provider

// TaskTools holds configuration for the task tools (og-wm7.1).
type TaskToolsConfig = tasktools.TaskToolsConfig

// GatesConfig holds configuration for quality gates (og-wm7.2).
type GatesConfig = gates.GateConfig

// WorktreeConfig holds configuration for git-worktree task isolation (og-wm7.3).
type WorktreeConfig = worktree.Config

// LoopConfig holds configuration for the autonomous loop driver (og-wm7.6).
type LoopConfig struct {
	// RefixAttempts is the maximum number of consecutive refix attempts before escalation.
	RefixAttempts int
	// EmptyFrontierAction is what to do when the frontier is empty: "stop" or "suggest".
	EmptyFrontierAction string
	// EscalationLabel is the label applied to a task when refix attempts are exhausted.
	EscalationLabel string
	// MaxTasksPerRun is the maximum number of tasks to process in one run (0 = unlimited).
	MaxTasksPerRun int
	// PreferReadyForAgent controls whether to prefer ready-for-agent labelled tickets.
	PreferReadyForAgent bool
	// ReadyForAgentLabel is the label used to identify tasks ready for agent work.
	ReadyForAgentLabel string
	// ReadyForHumanLabel is the label applied to tasks escalated to human review.
	ReadyForHumanLabel string
	// TaskStateClaimed is the state marker for a claimed task.
	TaskStateClaimed string
	// TaskStateProgress is the state marker for a task in progress.
	TaskStateProgress string
	// TaskStateGate is the state marker for a task at gate check.
	TaskStateGate string
	// TaskStateResolve is the state marker for a task being resolved.
	TaskStateResolve string
	// SkipTaskTypes is a list of task types to skip in auto mode (e.g., "epic", "feature").
	SkipTaskTypes []string
}

// Config is the resolved harness configuration.
type Config struct {
	// Providers is the set of declared providers keyed by name, seeded with
	// the shipped defaults for every bundled wire.
	Providers map[string]Provider
	// Provider is the active provider's name. Empty means unselected: an
	// interactive run prompts to pick one, a one-shot -p run falls back to the
	// first declared provider (og-z1m.4). There is no global model — every
	// model a turn can start on belongs to the active provider.
	Provider string
	// Theme is the active theme name (builtin preset or user theme file).
	// Empty means unset; defaults to "classic" at load time.
	Theme string
	// GlyphTier is the terminal glyph tier: "nerd", "powerline", or "ascii".
	// Defaults to "ascii".
	GlyphTier string
	// InstructionFile is an optional agent-instruction source loaded after
	// the built-in default. Unset means none.
	InstructionFile string
	// SessionDir is where sessions and their change ledgers live.
	SessionDir string
	// BashTimeout is the default kill timeout for bash tool commands.
	BashTimeout time.Duration
	// Tools are the four per-tool enable switches.
	Tools Tools
	// PluginDir is the directory where plugins are discovered.
	PluginDir string
	// PluginEnable is an explicit allowlist of plugin names to load.
	PluginEnable []string
	// PluginDisable is a denylist of plugin names to skip.
	PluginDisable []string
	// DefaultAgent is the name of the agent definition loaded at startup.
	// Empty means no default agent (current behaviour).
	DefaultAgent string
	// Permissions is the resolved per-axis policy surface (base scopes per
	// axis plus the permanent grants loaded at startup).
	Permissions Permissions
	// Context configures harness-level context management (history window).
	Context   Context
	Lifecycle Lifecycle
	// Hooks is the plugin-hook circuit-breaker policy, resolved from
	// [plugins] hook_failure_threshold / hook_recovery_seconds.
	Hooks     Hooks
	Skills    Skills
	AgentReg  *AgentReg
	TaskTools TaskToolsConfig
	Gates     GatesConfig
	// Worktree is the git-worktree task-isolation surface (og-wm7.3).
	Worktree WorktreeConfig
	// Loop is the autonomous frontier loop configuration (og-wm7.6).
	Loop LoopConfig
}

// Permissions is the resolved permission policy. Base maps each axis name
// (read/write/net/run/env) to its covered scopes; Permanent carries every
// [[permissions.permanent]] entry verbatim. The restrictive default is a
// single read scope (the project tree), with no grant on any other axis.
type Permissions struct {
	Base      map[string][]string
	Permanent []PermanentGrant
}

// PermanentGrant is one [[permissions.permanent]] entry.
type PermanentGrant struct {
	Permission string
	Scope      string
	Granted    time.Time
}

// fileConfig is the TOML schema. Tool booleans and bash_timeout are pointers
// so an omitted key leaves the default; scalars fall back to defaults when
// empty. The top-level surface holds only singleton selectors and harness
// paths — model/base_url/wire/api_key_env/gateway belong to a provider's table
// (og-z1m.8). provider keeps its dual role as the file-set selection and the
// GENIE_PROVIDER env override.
type fileConfig struct {
	Provider        string          `toml:"provider"`
	Theme           string          `toml:"theme"`
	GlyphTier       string          `toml:"glyph_tier"`
	InstructionFile string          `toml:"instruction_file"`
	SessionDir      string          `toml:"session_dir"`
	BashTimeout     *int            `toml:"bash_timeout"` // seconds
	Tools           toolsFile       `toml:"tools"`
	Plugins         pluginsFile     `toml:"plugins"`
	Skills          skillsFile      `toml:"skills"`
	Context         contextFile     `toml:"context"`
	Lifecycle       lifecycleFile   `toml:"lifecycle"`
	DefaultAgent    string          `toml:"default_agent"`
	Providers       providerFiles   `toml:"providers"`
	Permissions     permissionsFile `toml:"permissions"`
	TaskTools       taskToolsFile   `toml:"task_tools"`
	Gates           gatesFile       `toml:"gates"`
	Worktree        worktreeFile    `toml:"worktree"`
	Loop            loopFile        `toml:"loop"`
}

// worktreeFile is the TOML schema for [worktree] (og-wm7.3).
type worktreeFile struct {
	Policy       *string `toml:"policy"`
	Path         *string `toml:"path"`
	BranchPrefix *string `toml:"branch_prefix"`
	Merge        *string `toml:"merge"`
	BaseBranch   *string `toml:"base_branch"`
	DriftCheck   *string `toml:"drift_check"`
}

// loopFile is the TOML schema for [loop] (og-wm7.6).
type loopFile struct {
	RefixAttempts        *int      `toml:"refix_attempts"`
	EmptyFrontierAction  *string   `toml:"empty_frontier_action"`
	EscalationLabel      *string   `toml:"escalation_label"`
	MaxTasksPerRun       *int      `toml:"max_tasks_per_run"`
	PreferReadyForAgent  *bool     `toml:"prefer_ready_for_agent"`
	ReadyForAgentLabel   *string   `toml:"ready_for_agent_label"`
	ReadyForHumanLabel   *string   `toml:"ready_for_human_label"`
	TaskStateClaimed     *string   `toml:"task_state_claimed"`
	TaskStateProgress    *string   `toml:"task_state_progress"`
	TaskStateGate        *string   `toml:"task_state_gate"`
	TaskStateResolve     *string   `toml:"task_state_resolve"`
	SkipTaskTypes        []string  `toml:"skip_task_types"`
}

// providerFiles is the TOML schema for [providers.*]: nested tables keyed by
// provider name, each carrying the Provider surface.
type providerFiles map[string]providerFile

type providerFile struct {
	Wire              string         `toml:"wire"`
	BaseURL           string         `toml:"base_url"`
	APIKeyEnv         string         `toml:"api_key_env"`
	Model             string         `toml:"model"`
	Models            []string       `toml:"models"`
	Opts              map[string]any `toml:"opts"`
	AuthType          string         `toml:"auth_type"`
	OAuth2TokenURL    string         `toml:"oauth2_token_url"`
	OAuth2ClientID    string         `toml:"oauth2_client_id"`
	OAuth2ClientSecretEnv string     `toml:"oauth2_client_secret_env"`
	OAuth2Scopes      []string       `toml:"oauth2_scopes"`
	OAuth2DeviceAuthURL   string     `toml:"oauth2_device_auth_url"`
	OAuth2DeviceTokenURL  string     `toml:"oauth2_device_token_url"`
	OAuth2DeviceClientID  string     `toml:"oauth2_device_client_id"`
	OAuth2Audience        string     `toml:"oauth2_audience"`
}

type toolsFile struct {
	Read        *bool `toml:"read"`
	Write       *bool `toml:"write"`
	Edit        *bool `toml:"edit"`
	Bash        *bool `toml:"bash"`
	Code        *bool `toml:"code"`
	CodeTimeout *int  `toml:"code_timeout"` // seconds
}

type taskToolsFile struct {
	Enable             *bool        `toml:"enable"`
	CommandTimeout     *int         `toml:"command_timeout"`      // seconds
	TrackerGuardPolicy *string      `toml:"tracker_guard_policy"` // strict, permissive, off
	Followup           followupFile `toml:"followup"`
}

type followupFile struct {
	PrioritySecurity             *int     `toml:"priority_security"`
	PriorityRecurrenceThreshold  *int     `toml:"priority_recurrence_threshold"`
	PriorityBlastRadiusThreshold *int     `toml:"priority_blast_radius_threshold"`
	DedupSimilarityThreshold     *float64 `toml:"dedup_similarity_threshold"`
	AutoWontfixRules             []string `toml:"auto_wontfix_rules"`
}

type gatesFile struct {
	CoverageThreshold *float64 `toml:"coverage_threshold"`
	RefixAttempts     *int     `toml:"refix_attempts"`
	EnabledGates      []string `toml:"enabled_gates"`
	ReportingGates    []string `toml:"reporting_gates"`
	TestCommand       *string  `toml:"test_command"`
	BuildCommand      *string  `toml:"build_command"`
	CoverageCommand   *string  `toml:"coverage_command"`
}

// permissionsFile is the TOML schema for [permissions]: per-axis base scopes
// (restrictive default read=["."]) plus [[permissions.permanent]] grants
// carrying the axis, scope and the granted timestamp.
type permissionsFile struct {
	Read      []string             `toml:"read"`
	Write     []string             `toml:"write"`
	Net       []string             `toml:"net"`
	Run       []string             `toml:"run"`
	Env       []string             `toml:"env"`
	Permanent []permanentGrantFile `toml:"permanent"`
}

type permanentGrantFile struct {
	Permission string    `toml:"permission"`
	Scope      string    `toml:"scope"`
	Granted    time.Time `toml:"granted"`
}

type pluginsFile struct {
	Dir     string   `toml:"dir"`
	Enable  []string `toml:"enable"`
	Disable []string `toml:"disable"`
	// HookFailureThreshold is the consecutive-failure count at which a
	// (plugin, event) hook is dropped from participation. HookRecoverySeconds
	// is the cooldown before a single half-open probe is admitted. Both are
	// pointers so an explicit 0 is distinguishable from unset.
	HookFailureThreshold *int `toml:"hook_failure_threshold"`
	HookRecoverySeconds  *int `toml:"hook_recovery_seconds"`
}

type skillsFile struct {
	Dirs    []string `toml:"dirs"`
	Enable  []string `toml:"enable"`
	Disable []string `toml:"disable"`
}

type contextFile struct {
	Turns               *int               `toml:"turns"`
	BudgetTokens        *int               `toml:"budget_tokens"`
	BudgetPercent       *float64           `toml:"budget_percent"`
	DefaultWindowTokens *int               `toml:"default_window_tokens"`
	Windows             map[string]int     `toml:"windows"`
	Plugins             contextPluginsFile `toml:"plugins"`
	CondenseSize        *int               `toml:"condense_size"`
	NetDrop             *bool              `toml:"net_drop"`
	SummaryModel        string             `toml:"summary_model"`
	MaxOutputTokens     *int               `toml:"max_output_tokens"`
	AutoContinue        *bool              `toml:"auto_continue"`
	MaxContinuations    *int               `toml:"max_continuations"`
}

type contextPluginsFile struct {
	Order          []string `toml:"order"`
	ActiveCompact  string   `toml:"active_compact"`
	ActiveCondense string   `toml:"active_condense"`
}

type lifecycleFile struct {
	Plugins lifecyclePluginsFile `toml:"plugins"`
}

type lifecyclePluginsFile struct {
	// Order is the shared chain order for all lifecycle events (default:
	// registration order). Request-side events fire in this order, response-side
	// events reversed (onion).
	Order []string `toml:"order"`
}

// Parse resolves the full configuration from raw config-file content and an
// environment, with precedence defaults < file < env. userConfigDir is the
// base the session-dir default is derived from. A nil file is pure defaults.
func Parse(file []byte, userConfigDir string, env map[string]string) (*Config, error) {
	cfg := defaults(userConfigDir)

	if len(file) > 0 {
		var fc fileConfig
		md, err := toml.Decode(string(file), &fc)
		if err != nil {
			return nil, fmt.Errorf("config: %w", err)
		}
		if unknown := md.Undecoded(); len(unknown) > 0 {
			keys := make([]string, len(unknown))
			for i, k := range unknown {
				keys[i] = k.String()
			}
			return nil, fmt.Errorf("config: unknown key(s): %s", strings.Join(keys, ", "))
		}
		if fc.Provider != "" {
			cfg.Provider = fc.Provider
		}
		if fc.Theme != "" {
			cfg.Theme = fc.Theme
		}
		if fc.GlyphTier != "" {
			cfg.GlyphTier = fc.GlyphTier
		}
		cfg.InstructionFile = fc.InstructionFile
		if fc.SessionDir != "" {
			cfg.SessionDir = fc.SessionDir
		}
		if fc.BashTimeout != nil {
			if *fc.BashTimeout <= 0 {
				return nil, fmt.Errorf("config: bash_timeout must be a positive number of seconds, got %d", *fc.BashTimeout)
			}
			cfg.BashTimeout = time.Duration(*fc.BashTimeout) * time.Second
		}
		applyTools(&cfg.Tools, fc.Tools)
		if fc.Tools.CodeTimeout != nil {
			if *fc.Tools.CodeTimeout <= 0 {
				return nil, fmt.Errorf("config: tools.code_timeout must be a positive number of seconds, got %d", *fc.Tools.CodeTimeout)
			}
			cfg.Tools.CodeTimeout = time.Duration(*fc.Tools.CodeTimeout) * time.Second
		}
		applyTaskTools(&cfg.TaskTools, fc.TaskTools)
		if err := cfg.TaskTools.Validate(); err != nil {
			return nil, err
		}
		applyGates(&cfg.Gates, fc.Gates)
		applyWorktree(&cfg.Worktree, fc.Worktree)
		if err := cfg.Worktree.Validate(); err != nil {
			return nil, fmt.Errorf("config: %w", err)
		}
		applyLoop(&cfg.Loop, fc.Loop)
		applyPluginsErr := applyPlugins(&cfg, fc.Plugins, userConfigDir)
		if applyPluginsErr != nil {
			return nil, applyPluginsErr
		}
		applySkills(&cfg, fc.Skills)
		if err := applyPermissions(&cfg.Permissions, fc.Permissions); err != nil {
			return nil, err
		}
		if fc.Context.Turns != nil {
			if *fc.Context.Turns < 0 {
				return nil, fmt.Errorf("config: context.turns must be non-negative, got %d", *fc.Context.Turns)
			}
			cfg.Context.Turns = *fc.Context.Turns
		}
		if fc.Context.BudgetTokens != nil {
			if *fc.Context.BudgetTokens <= 0 {
				return nil, fmt.Errorf("config: context.budget_tokens must be a positive number of tokens, got %d", *fc.Context.BudgetTokens)
			}
			cfg.Context.BudgetTokens = *fc.Context.BudgetTokens
		}
		if fc.Context.BudgetPercent != nil {
			if err := validateBudgetPercent(*fc.Context.BudgetPercent); err != nil {
				return nil, err
			}
			cfg.Context.BudgetPercent = *fc.Context.BudgetPercent
		}
		if fc.Context.DefaultWindowTokens != nil {
			if *fc.Context.DefaultWindowTokens <= 0 {
				return nil, fmt.Errorf("config: context.default_window_tokens must be a positive number of tokens, got %d", *fc.Context.DefaultWindowTokens)
			}
			cfg.Context.DefaultWindowTokens = *fc.Context.DefaultWindowTokens
		}
		if len(fc.Context.Windows) > 0 {
			cfg.Context.Windows = make(map[string]int, len(fc.Context.Windows))
			for model, window := range fc.Context.Windows {
				if window <= 0 {
					return nil, fmt.Errorf("config: context.windows[%q] must be a positive number of tokens, got %d", model, window)
				}
				cfg.Context.Windows[model] = window
			}
		}
		if len(fc.Context.Plugins.Order) > 0 {
			cfg.Context.PluginsOrder = fc.Context.Plugins.Order
		}
		if fc.Context.Plugins.ActiveCompact != "" {
			cfg.Context.ActiveCompact = fc.Context.Plugins.ActiveCompact
		}
		if fc.Context.Plugins.ActiveCondense != "" {
			cfg.Context.ActiveCondense = fc.Context.Plugins.ActiveCondense
		}
		if fc.Context.CondenseSize != nil {
			if *fc.Context.CondenseSize < 0 {
				return nil, fmt.Errorf("config: context.condense_size must be non-negative, got %d", *fc.Context.CondenseSize)
			}
			cfg.Context.CondenseSize = *fc.Context.CondenseSize
		}
		if fc.Context.NetDrop != nil {
			cfg.Context.NetDrop = *fc.Context.NetDrop
		}
		if fc.Context.SummaryModel != "" {
			cfg.Context.SummaryModel = fc.Context.SummaryModel
		}
		if fc.Context.MaxOutputTokens != nil {
			if *fc.Context.MaxOutputTokens < 0 {
				return nil, fmt.Errorf("config: context.max_output_tokens must be non-negative, got %d", *fc.Context.MaxOutputTokens)
			}
			cfg.Context.MaxOutputTokens = *fc.Context.MaxOutputTokens
		}
		if fc.Context.AutoContinue != nil {
			cfg.Context.AutoContinue = *fc.Context.AutoContinue
		}
		if fc.Context.MaxContinuations != nil {
			if *fc.Context.MaxContinuations < 0 {
				return nil, fmt.Errorf("config: context.max_continuations must be non-negative, got %d", *fc.Context.MaxContinuations)
			}
			cfg.Context.MaxContinuations = *fc.Context.MaxContinuations
		}
		if len(fc.Providers) > 0 {
			applyProviders(&cfg, fc.Providers)
		}
		if len(fc.Lifecycle.Plugins.Order) > 0 {
			cfg.Lifecycle.PluginsOrder = fc.Lifecycle.Plugins.Order
		}
		if fc.DefaultAgent != "" {
			cfg.DefaultAgent = fc.DefaultAgent
		}
	}

	applied, err := applyEnv(&cfg, env)
	if err != nil {
		return nil, err
	}

	if err := validateGlyphTier(cfg.GlyphTier); err != nil {
		return nil, err
	}

	if err := resolveTheme(&cfg, userConfigDir); err != nil {
		return nil, err
	}

	if err := validateProviders(cfg.Providers); err != nil {
		return nil, err
	}

	slog.Info("config loaded",
		"provider", cfg.Provider,
		"providers", providerSummary(cfg.Providers),
		"instruction_file", cfg.InstructionFile,
		"session_dir", cfg.SessionDir,
		"default_agent", cfg.DefaultAgent,
	)
	slog.Debug("config resolved",
		"instruction_file", cfg.InstructionFile,
		"session_dir", cfg.SessionDir,
		"bash_timeout_s", int(cfg.BashTimeout.Seconds()),
		"code_timeout_s", int(cfg.Tools.CodeTimeout.Seconds()),
		"tools_read", cfg.Tools.Read,
		"tools_write", cfg.Tools.Write,
		"tools_edit", cfg.Tools.Edit,
		"tools_bash", cfg.Tools.Bash,
		"tools_code", cfg.Tools.Code,
	)
	if len(applied) > 0 {
		slog.Info("env overrides applied", "vars", strings.Join(applied, ","))
	}

	return &cfg, nil
}

// Load reads the config file from os.UserConfigDir()/genie/config.toml (missing
// means pure defaults) and resolves the full configuration from the process
// environment. GENIE_CONFIG_DIR overrides the config directory used for deriving
// default paths.
func Load() (*Config, error) {
	dir := os.Getenv("GENIE_CONFIG_DIR")
	if dir == "" {
		var err error
		dir, err = os.UserConfigDir()
		if err != nil {
			return nil, fmt.Errorf("config: %w", err)
		}
	}
	path := filepath.Join(dir, "genie", configFileName)
	file, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			slog.Info("config file not found, using defaults", "path", path)
			file = nil
		} else {
			return nil, fmt.Errorf("config: read %s: %w", path, err)
		}
	} else {
		slog.Info("config file loaded", "path", path)
	}
	return Parse(file, dir, environMap())
}

// LoadWithProject loads the global config and merges it with a project config
// if one exists at cwd/.genie/config.toml. Project config overlays global config.
func LoadWithProject(cwd string) (*Config, error) {
	cfg, err := Load()
	if err != nil {
		return nil, err
	}

	projectPath := filepath.Join(cwd, ".genie", configFileName)
	projectFile, err := os.ReadFile(projectPath)
	if err != nil {
		if os.IsNotExist(err) {
			return cfg, nil
		}
		return nil, fmt.Errorf("config: read project %s: %w", projectPath, err)
	}

	slog.Info("project config file loaded", "path", projectPath)

	// Parse project config and merge
	var fc fileConfig
	md, err := toml.Decode(string(projectFile), &fc)
	if err != nil {
		return nil, fmt.Errorf("config: parse project: %w", err)
	}
	if unknown := md.Undecoded(); len(unknown) > 0 {
		keys := make([]string, len(unknown))
		for i, k := range unknown {
			keys[i] = k.String()
		}
		return nil, fmt.Errorf("config: project unknown key(s): %s", strings.Join(keys, ", "))
	}

	// Apply project config overlays (same logic as Parse but without env)
	if fc.Provider != "" {
		cfg.Provider = fc.Provider
	}
	if fc.Theme != "" {
		cfg.Theme = fc.Theme
	}
	if fc.GlyphTier != "" {
		cfg.GlyphTier = fc.GlyphTier
	}
	cfg.InstructionFile = fc.InstructionFile
	if fc.SessionDir != "" {
		cfg.SessionDir = fc.SessionDir
	}
	if fc.BashTimeout != nil {
		if *fc.BashTimeout <= 0 {
			return nil, fmt.Errorf("config: bash_timeout must be a positive number of seconds, got %d", *fc.BashTimeout)
		}
		cfg.BashTimeout = time.Duration(*fc.BashTimeout) * time.Second
	}
	applyTools(&cfg.Tools, fc.Tools)
	if fc.Tools.CodeTimeout != nil {
		if *fc.Tools.CodeTimeout <= 0 {
			return nil, fmt.Errorf("config: tools.code_timeout must be a positive number of seconds, got %d", *fc.Tools.CodeTimeout)
		}
		cfg.Tools.CodeTimeout = time.Duration(*fc.Tools.CodeTimeout) * time.Second
	}
	applyTaskTools(&cfg.TaskTools, fc.TaskTools)
	if err := cfg.TaskTools.Validate(); err != nil {
		return nil, err
	}
	applyGates(&cfg.Gates, fc.Gates)
	applyWorktree(&cfg.Worktree, fc.Worktree)
	if err := cfg.Worktree.Validate(); err != nil {
		return nil, fmt.Errorf("config: %w", err)
	}
	applyLoop(&cfg.Loop, fc.Loop)
	applyPluginsErr := applyPlugins(cfg, fc.Plugins, cfg.GetUserConfigDir())
	if applyPluginsErr != nil {
		return nil, applyPluginsErr
	}
	applySkills(cfg, fc.Skills)
	if err := applyPermissions(&cfg.Permissions, fc.Permissions); err != nil {
		return nil, err
	}
	if fc.Context.Turns != nil {
		if *fc.Context.Turns < 0 {
			return nil, fmt.Errorf("config: context.turns must be non-negative, got %d", *fc.Context.Turns)
		}
		cfg.Context.Turns = *fc.Context.Turns
	}
	if fc.Context.BudgetTokens != nil {
		if *fc.Context.BudgetTokens <= 0 {
			return nil, fmt.Errorf("config: context.budget_tokens must be a positive number of tokens, got %d", *fc.Context.BudgetTokens)
		}
		cfg.Context.BudgetTokens = *fc.Context.BudgetTokens
	}
	if fc.Context.BudgetPercent != nil {
		if err := validateBudgetPercent(*fc.Context.BudgetPercent); err != nil {
			return nil, err
		}
		cfg.Context.BudgetPercent = *fc.Context.BudgetPercent
	}
	if fc.Context.DefaultWindowTokens != nil {
		if *fc.Context.DefaultWindowTokens <= 0 {
			return nil, fmt.Errorf("config: context.default_window_tokens must be a positive number of tokens, got %d", *fc.Context.DefaultWindowTokens)
		}
		cfg.Context.DefaultWindowTokens = *fc.Context.DefaultWindowTokens
	}
	if len(fc.Context.Windows) > 0 {
		cfg.Context.Windows = make(map[string]int, len(fc.Context.Windows))
		for model, window := range fc.Context.Windows {
			if window <= 0 {
				return nil, fmt.Errorf("config: context.windows[%q] must be a positive number of tokens, got %d", model, window)
			}
			cfg.Context.Windows[model] = window
		}
	}
	if len(fc.Context.Plugins.Order) > 0 {
		cfg.Context.PluginsOrder = fc.Context.Plugins.Order
	}
	if fc.Context.Plugins.ActiveCompact != "" {
		cfg.Context.ActiveCompact = fc.Context.Plugins.ActiveCompact
	}
	if fc.Context.Plugins.ActiveCondense != "" {
		cfg.Context.ActiveCondense = fc.Context.Plugins.ActiveCondense
	}
	if fc.Context.CondenseSize != nil {
		if *fc.Context.CondenseSize < 0 {
			return nil, fmt.Errorf("config: context.condense_size must be non-negative, got %d", *fc.Context.CondenseSize)
		}
		cfg.Context.CondenseSize = *fc.Context.CondenseSize
	}
	if fc.Context.NetDrop != nil {
		cfg.Context.NetDrop = *fc.Context.NetDrop
	}
	if fc.Context.SummaryModel != "" {
		cfg.Context.SummaryModel = fc.Context.SummaryModel
	}
	if fc.Context.MaxOutputTokens != nil {
		if *fc.Context.MaxOutputTokens < 0 {
			return nil, fmt.Errorf("config: context.max_output_tokens must be non-negative, got %d", *fc.Context.MaxOutputTokens)
		}
		cfg.Context.MaxOutputTokens = *fc.Context.MaxOutputTokens
	}
	if fc.Context.AutoContinue != nil {
		cfg.Context.AutoContinue = *fc.Context.AutoContinue
	}
	if fc.Context.MaxContinuations != nil {
		if *fc.Context.MaxContinuations < 0 {
			return nil, fmt.Errorf("config: context.max_continuations must be non-negative, got %d", *fc.Context.MaxContinuations)
		}
		cfg.Context.MaxContinuations = *fc.Context.MaxContinuations
	}
	if len(fc.Providers) > 0 {
		applyProviders(cfg, fc.Providers)
	}
	if len(fc.Lifecycle.Plugins.Order) > 0 {
		cfg.Lifecycle.PluginsOrder = fc.Lifecycle.Plugins.Order
	}
	if fc.DefaultAgent != "" {
		cfg.DefaultAgent = fc.DefaultAgent
	}

	// Re-validate providers after merge
	if err := validateProviders(cfg.Providers); err != nil {
		return nil, err
	}

	// Re-resolve theme
	if err := resolveTheme(cfg, cfg.GetUserConfigDir()); err != nil {
		return nil, err
	}

	return cfg, nil
}

func defaults(userConfigDir string) Config {
	return Config{
		Providers:   cloneProviders(defaultProviders),
		SessionDir:  filepath.Join(userConfigDir, "genie", "sessions"),
		BashTimeout: defaultBashTimeout,
		Tools:       Tools{Read: true, Write: true, Edit: true, Bash: true, Code: true, CodeTimeout: 30 * time.Second},
		PluginDir:   filepath.Join(userConfigDir, "genie", "plugins"),
		Skills:      Skills{Dirs: defaultSkillDirs(userConfigDir)},
		Context:     Context{BudgetPercent: modelinfo.DefaultBudgetPercent, AutoContinue: true, MaxContinuations: 2},
		Hooks:       Hooks{FailureThreshold: defaultHookFailureThreshold, Recovery: defaultHookRecovery},
		Permissions: Permissions{Base: map[string][]string{"read": {"."}}},
		TaskTools:   tasktools.DefaultTaskToolsConfig(),
		Gates:       defaultGateConfig(),
		Worktree:    worktree.DefaultConfig(),
		Theme:       "classic",
		GlyphTier:   "ascii",
		Loop: LoopConfig{
			RefixAttempts:       3,
			EmptyFrontierAction: "stop",
			EscalationLabel:     "ready-for-human",
			MaxTasksPerRun:      0,
			PreferReadyForAgent: true,
			ReadyForAgentLabel:  "ready-for-agent",
			ReadyForHumanLabel:  "ready-for-human",
			TaskStateClaimed:    "claimed",
			TaskStateProgress:   "progress",
			TaskStateGate:       "gate",
			TaskStateResolve:    "resolve",
			SkipTaskTypes:       []string{"epic", "feature", "grilling", "prototype"},
		},
	}
}

// applyPermissions overlays the file's [permissions] section on the
// restrictive default (read=["."], no other axis covered). An axis keyed in
// the file replaces its default scope list outright (replace-not-merge, like
// agent tools); permanent grants append verbatim — no dedup at load.
func applyPermissions(dst *Permissions, src permissionsFile) error {
	if dst.Base == nil {
		dst.Base = map[string][]string{}
	}
	for axis, scopes := range map[string][]string{
		"read":  src.Read,
		"write": src.Write,
		"net":   src.Net,
		"run":   src.Run,
		"env":   src.Env,
	} {
		if scopes != nil {
			dst.Base[axis] = append([]string(nil), scopes...)
		}
	}
	for i, g := range src.Permanent {
		if g.Permission == "" {
			return fmt.Errorf("config: permissions.permanent[%d]: missing permission axis", i)
		}
		dst.Permanent = append(dst.Permanent, PermanentGrant{
			Permission: g.Permission,
			Scope:      g.Scope,
			Granted:    g.Granted,
		})
	}
	return nil
}

// defaultSkillDirs is the fresh-install discovery stack in priority order:
// the project-local .genie/skills, the external ecosystem at ~/.agents/skills,
// and the user-config directory.
func defaultSkillDirs(userConfigDir string) []string {
	home, err := os.UserHomeDir()
	if err != nil {
		home = userConfigDir
	}
	return []string{
		".genie/skills",
		filepath.Join(home, ".agents", "skills"),
		filepath.Join(userConfigDir, "genie", "skills"),
	}
}

func applyTools(dst *Tools, src toolsFile) {
	if src.Read != nil {
		dst.Read = *src.Read
	}
	if src.Write != nil {
		dst.Write = *src.Write
	}
	if src.Edit != nil {
		dst.Edit = *src.Edit
	}
	if src.Bash != nil {
		dst.Bash = *src.Bash
	}
	if src.Code != nil {
		dst.Code = *src.Code
	}
	if src.CodeTimeout != nil {
		if *src.CodeTimeout <= 0 {
			return // validation happens in Parse
		}
		dst.CodeTimeout = time.Duration(*src.CodeTimeout) * time.Second
	}
}

func applyTaskTools(dst *tasktools.TaskToolsConfig, src taskToolsFile) {
	if src.Enable != nil {
		dst.Enable = *src.Enable
	}
	if src.CommandTimeout != nil {
		if *src.CommandTimeout <= 0 {
			return // validation happens in Parse
		}
		dst.CommandTimeout = time.Duration(*src.CommandTimeout) * time.Second
	}
	if src.TrackerGuardPolicy != nil {
		dst.TrackerGuardPolicy = *src.TrackerGuardPolicy
	}
	if src.Followup.PrioritySecurity != nil {
		dst.Followup.PrioritySecurity = *src.Followup.PrioritySecurity
	}
	if src.Followup.PriorityRecurrenceThreshold != nil {
		dst.Followup.PriorityRecurrenceThreshold = *src.Followup.PriorityRecurrenceThreshold
	}
	if src.Followup.PriorityBlastRadiusThreshold != nil {
		dst.Followup.PriorityBlastRadiusThreshold = *src.Followup.PriorityBlastRadiusThreshold
	}
	if src.Followup.DedupSimilarityThreshold != nil {
		dst.Followup.DedupSimilarityThreshold = *src.Followup.DedupSimilarityThreshold
	}
	if len(src.Followup.AutoWontfixRules) > 0 {
		dst.Followup.AutoWontfixRules = src.Followup.AutoWontfixRules
	}
}

func applyGates(dst *GatesConfig, src gatesFile) {
	if src.CoverageThreshold != nil {
		dst.CoverageThreshold = *src.CoverageThreshold
	}
	if src.RefixAttempts != nil {
		dst.RefixAttempts = *src.RefixAttempts
	}
	if len(src.EnabledGates) > 0 {
		dst.EnabledGates = src.EnabledGates
	}
	if len(src.ReportingGates) > 0 {
		dst.ReportingGates = src.ReportingGates
	}
	if src.TestCommand != nil {
		dst.TestCommand = *src.TestCommand
	}
	if src.BuildCommand != nil {
		dst.BuildCommand = *src.BuildCommand
	}
	if src.CoverageCommand != nil {
		dst.CoverageCommand = *src.CoverageCommand
	}
}

// applyWorktree overlays the [worktree] table on the defaults. A set key wins;
// an omitted key keeps the default (off, .genie/worktrees, task/, park).
func applyWorktree(dst *worktree.Config, src worktreeFile) {
	if src.Policy != nil {
		dst.Policy = *src.Policy
	}
	if src.Path != nil {
		dst.Path = *src.Path
	}
	if src.BranchPrefix != nil {
		dst.BranchPrefix = *src.BranchPrefix
	}
	if src.Merge != nil {
		dst.Merge = *src.Merge
	}
	if src.BaseBranch != nil {
		dst.BaseBranch = *src.BaseBranch
	}
	if src.DriftCheck != nil {
		dst.DriftCheck = *src.DriftCheck
	}
}

// applyLoop overlays the [loop] table on the defaults. A set key wins;
// an omitted key keeps the default.
func applyLoop(dst *LoopConfig, src loopFile) {
	if src.RefixAttempts != nil {
		dst.RefixAttempts = *src.RefixAttempts
	}
	if src.EmptyFrontierAction != nil {
		dst.EmptyFrontierAction = *src.EmptyFrontierAction
	}
	if src.EscalationLabel != nil {
		dst.EscalationLabel = *src.EscalationLabel
	}
	if src.MaxTasksPerRun != nil {
		dst.MaxTasksPerRun = *src.MaxTasksPerRun
	}
	if src.PreferReadyForAgent != nil {
		dst.PreferReadyForAgent = *src.PreferReadyForAgent
	}
	if src.ReadyForAgentLabel != nil {
		dst.ReadyForAgentLabel = *src.ReadyForAgentLabel
	}
	if src.ReadyForHumanLabel != nil {
		dst.ReadyForHumanLabel = *src.ReadyForHumanLabel
	}
	if src.TaskStateClaimed != nil {
		dst.TaskStateClaimed = *src.TaskStateClaimed
	}
	if src.TaskStateProgress != nil {
		dst.TaskStateProgress = *src.TaskStateProgress
	}
	if src.TaskStateGate != nil {
		dst.TaskStateGate = *src.TaskStateGate
	}
	if src.TaskStateResolve != nil {
		dst.TaskStateResolve = *src.TaskStateResolve
	}
	if src.SkipTaskTypes != nil {
		dst.SkipTaskTypes = src.SkipTaskTypes
	}
}

// defaultGateConfig returns the default gates configuration.
func defaultGateConfig() GatesConfig {
	return GatesConfig{
		CoverageThreshold: 0.8,
		RefixAttempts:     3,
		EnabledGates:      []string{},
		ReportingGates:    []string{},
		TestCommand:       "",
		BuildCommand:      "",
		CoverageCommand:   "",
	}
}

// applyProviders overlays the file's [providers.*] tables on the shipped
// defaults (defaults < file). A table for a known name merges over the
// default: only the keys the file sets change, so overriding base_url keeps
// the default wire, key holder and model.
func applyProviders(cfg *Config, src providerFiles) {
	for name, fp := range src {
		p := cfg.Providers[name]
		if fp.Wire != "" {
			p.Wire = fp.Wire
		}
		if fp.BaseURL != "" {
			p.BaseURL = fp.BaseURL
		}
		if fp.APIKeyEnv != "" {
			p.APIKeyEnv = fp.APIKeyEnv
		}
		if fp.Model != "" {
			p.Model = fp.Model
		}
		if len(fp.Models) > 0 {
			p.Models = fp.Models
		}
		if len(fp.Opts) > 0 {
			p.Opts = fp.Opts
		}
		if fp.AuthType != "" {
			p.AuthType = fp.AuthType
		}
		if fp.OAuth2TokenURL != "" || fp.OAuth2ClientID != "" || fp.OAuth2ClientSecretEnv != "" || len(fp.OAuth2Scopes) > 0 || fp.OAuth2DeviceAuthURL != "" || fp.OAuth2DeviceTokenURL != "" || fp.OAuth2DeviceClientID != "" || fp.OAuth2Audience != "" {
			if p.OAuth2Config == nil {
				p.OAuth2Config = &llm.OAuth2Config{}
			}
			if fp.OAuth2TokenURL != "" {
				p.OAuth2Config.TokenURL = fp.OAuth2TokenURL
			}
			if fp.OAuth2ClientID != "" {
				p.OAuth2Config.ClientID = fp.OAuth2ClientID
			}
			if fp.OAuth2ClientSecretEnv != "" {
				p.OAuth2Config.ClientSecretEnv = fp.OAuth2ClientSecretEnv
			}
			if len(fp.OAuth2Scopes) > 0 {
				p.OAuth2Config.Scopes = fp.OAuth2Scopes
			}
			if fp.OAuth2DeviceAuthURL != "" {
				p.OAuth2Config.DeviceFlowAuthURL = fp.OAuth2DeviceAuthURL
			}
			if fp.OAuth2DeviceTokenURL != "" {
				p.OAuth2Config.DeviceFlowTokenURL = fp.OAuth2DeviceTokenURL
			}
			if fp.OAuth2DeviceClientID != "" {
				p.OAuth2Config.DeviceFlowClientID = fp.OAuth2DeviceClientID
			}
			if fp.OAuth2Audience != "" {
				p.OAuth2Config.Audience = fp.OAuth2Audience
			}
		}
		cfg.Providers[name] = p
	}
}

// cloneProviders copies the shipped default map so file overlays never mutate
// the shared package-level defaults.
func cloneProviders(src map[string]Provider) map[string]Provider {
	out := make(map[string]Provider, len(src))
	for name, p := range src {
		out[name] = p
	}
	return out
}

// validateProviders enforces that every provider in the resolved set can serve
// a model: it names a bundled wire and carries a default model, so a typo in a
// [providers.*] table fails at load rather than at the first turn. Errors name
// the provider and are reported in sorted order for determinism.
func validateProviders(providers map[string]Provider) error {
	wires := llm.WireNames()
	for _, name := range sortedProviderNames(providers) {
		p := providers[name]
		switch {
		case p.Wire == "":
			return fmt.Errorf("config: provider %q: missing wire", name)
		case !slices.Contains(wires, p.Wire):
			return fmt.Errorf("config: provider %q: unknown wire %q", name, p.Wire)
		case p.Model == "":
			return fmt.Errorf("config: provider %q: missing default model", name)
		}
	}
	return nil
}

// providerSummary is the config-dump listing of every provider: a sorted,
// comma-joined "name:wire:model" string, e.g.
// "google:google:gemini-2.5-pro,zen:openai:big-pickle". Each provider appears
// once with the wire that serves it and its default model.
func providerSummary(providers map[string]Provider) string {
	names := sortedProviderNames(providers)
	parts := make([]string, 0, len(names))
	for _, name := range names {
		p := providers[name]
		parts = append(parts, fmt.Sprintf("%s:%s:%s", name, p.Wire, p.Model))
	}
	return strings.Join(parts, ",")
}

// sortedProviderNames returns the provider names in sorted order, keeping
// validation errors and the config dump deterministic.
func sortedProviderNames(providers map[string]Provider) []string {
	names := make([]string, 0, len(providers))
	for name := range providers {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// applyEnv overlays the env variable overrides on top of the config file. An
// env var that is set but empty leaves the file value in place. Returns the
// names of env vars that were applied.
func applyEnv(cfg *Config, env map[string]string) ([]string, error) {
	var applied []string
	if v := env["GENIE_PROVIDER"]; v != "" {
		cfg.Provider = v
		applied = append(applied, "GENIE_PROVIDER")
	}
	if v := env["GENIE_INSTRUCTION_FILE"]; v != "" {
		cfg.InstructionFile = v
		applied = append(applied, "GENIE_INSTRUCTION_FILE")
	}
	if v := env["GENIE_SESSION_DIR"]; v != "" {
		cfg.SessionDir = v
		applied = append(applied, "GENIE_SESSION_DIR")
	}
	if v := env["GENIE_BASH_TIMEOUT"]; v != "" {
		secs, err := strconv.Atoi(v)
		if err != nil {
			return nil, fmt.Errorf("config: GENIE_BASH_TIMEOUT: %q is not a number of seconds", v)
		}
		if secs <= 0 {
			return nil, fmt.Errorf("config: GENIE_BASH_TIMEOUT must be a positive number of seconds, got %d", secs)
		}
		cfg.BashTimeout = time.Duration(secs) * time.Second
		applied = append(applied, "GENIE_BASH_TIMEOUT")
	}
	if v := env["GENIE_CODE_TIMEOUT"]; v != "" {
		secs, err := strconv.Atoi(v)
		if err != nil {
			return nil, fmt.Errorf("config: GENIE_CODE_TIMEOUT: %q is not a number of seconds", v)
		}
		if secs <= 0 {
			return nil, fmt.Errorf("config: GENIE_CODE_TIMEOUT must be a positive number of seconds, got %d", secs)
		}
		cfg.Tools.CodeTimeout = time.Duration(secs) * time.Second
		applied = append(applied, "GENIE_CODE_TIMEOUT")
	}
	if v := env["GENIE_PLUGIN_DIR"]; v != "" {
		cfg.PluginDir = v
		applied = append(applied, "GENIE_PLUGIN_DIR")
	}
	if v := env["GENIE_SKILL_DIR"]; v != "" {
		cfg.Skills.Dirs = []string{v}
		applied = append(applied, "GENIE_SKILL_DIR")
	}
	if v := env["GENIE_DEFAULT_AGENT"]; v != "" {
		cfg.DefaultAgent = v
		applied = append(applied, "GENIE_DEFAULT_AGENT")
	}
	if v := env["GENIE_CONTEXT_TURNS"]; v != "" {
		n, err := strconv.Atoi(v)
		if err != nil {
			return nil, fmt.Errorf("config: GENIE_CONTEXT_TURNS: %q is not a number", v)
		}
		if n < 0 {
			return nil, fmt.Errorf("config: GENIE_CONTEXT_TURNS must be non-negative, got %d", n)
		}
		cfg.Context.Turns = n
		applied = append(applied, "GENIE_CONTEXT_TURNS")
	}
	if v := env["GENIE_CONTEXT_BUDGET_TOKENS"]; v != "" {
		n, err := strconv.Atoi(v)
		if err != nil {
			return nil, fmt.Errorf("config: GENIE_CONTEXT_BUDGET_TOKENS: %q is not a number", v)
		}
		if n <= 0 {
			return nil, fmt.Errorf("config: GENIE_CONTEXT_BUDGET_TOKENS must be a positive number of tokens, got %d", n)
		}
		cfg.Context.BudgetTokens = n
		applied = append(applied, "GENIE_CONTEXT_BUDGET_TOKENS")
	}
	if v := env["GENIE_CONTEXT_BUDGET_PERCENT"]; v != "" {
		p, err := strconv.ParseFloat(v, 64)
		if err != nil {
			return nil, fmt.Errorf("config: GENIE_CONTEXT_BUDGET_PERCENT: %q is not a number", v)
		}
		if err := validateBudgetPercent(p); err != nil {
			return nil, fmt.Errorf("config: GENIE_CONTEXT_BUDGET_PERCENT: %w", err)
		}
		cfg.Context.BudgetPercent = p
		applied = append(applied, "GENIE_CONTEXT_BUDGET_PERCENT")
	}
	if v := env["GENIE_CONTEXT_CONDENSE_SIZE"]; v != "" {
		n, err := strconv.Atoi(v)
		if err != nil {
			return nil, fmt.Errorf("config: GENIE_CONTEXT_CONDENSE_SIZE: %q is not a number", v)
		}
		if n < 0 {
			return nil, fmt.Errorf("config: GENIE_CONTEXT_CONDENSE_SIZE must be non-negative, got %d", n)
		}
		cfg.Context.CondenseSize = n
		applied = append(applied, "GENIE_CONTEXT_CONDENSE_SIZE")
	}
	if v := env["GENIE_CONTEXT_NET_DROP"]; v != "" {
		b, err := strconv.ParseBool(v)
		if err != nil {
			return nil, fmt.Errorf("config: GENIE_CONTEXT_NET_DROP: %q is not a boolean", v)
		}
		cfg.Context.NetDrop = b
		applied = append(applied, "GENIE_CONTEXT_NET_DROP")
	}
	if v := env["GENIE_CONTEXT_SUMMARY_MODEL"]; v != "" {
		cfg.Context.SummaryModel = v
		applied = append(applied, "GENIE_CONTEXT_SUMMARY_MODEL")
	}
	if v := env["GENIE_CONTEXT_MAX_OUTPUT_TOKENS"]; v != "" {
		n, err := strconv.Atoi(v)
		if err != nil {
			return nil, fmt.Errorf("config: GENIE_CONTEXT_MAX_OUTPUT_TOKENS: %q is not a number", v)
		}
		if n < 0 {
			return nil, fmt.Errorf("config: GENIE_CONTEXT_MAX_OUTPUT_TOKENS must be non-negative, got %d", n)
		}
		cfg.Context.MaxOutputTokens = n
		applied = append(applied, "GENIE_CONTEXT_MAX_OUTPUT_TOKENS")
	}
	if v := env["GENIE_CONTEXT_AUTO_CONTINUE"]; v != "" {
		b, err := strconv.ParseBool(v)
		if err != nil {
			return nil, fmt.Errorf("config: GENIE_CONTEXT_AUTO_CONTINUE: %q is not a boolean", v)
		}
		cfg.Context.AutoContinue = b
		applied = append(applied, "GENIE_CONTEXT_AUTO_CONTINUE")
	}
	if v := env["GENIE_CONTEXT_MAX_CONTINUATIONS"]; v != "" {
		n, err := strconv.Atoi(v)
		if err != nil {
			return nil, fmt.Errorf("config: GENIE_CONTEXT_MAX_CONTINUATIONS: %q is not a number", v)
		}
		if n < 0 {
			return nil, fmt.Errorf("config: GENIE_CONTEXT_MAX_CONTINUATIONS must be non-negative, got %d", n)
		}
		cfg.Context.MaxContinuations = n
		applied = append(applied, "GENIE_CONTEXT_MAX_CONTINUATIONS")
	}
	if v := env["GENIE_THEME"]; v != "" {
		cfg.Theme = v
		applied = append(applied, "GENIE_THEME")
	}
	if v := env["GENIE_GLYPH_TIER"]; v != "" {
		cfg.GlyphTier = v
		applied = append(applied, "GENIE_GLYPH_TIER")
	}
	return applied, nil
}

// validateBudgetPercent enforces that a budget percentage lands in (0, 100]:
// zero or negative leaves no usable budget, and over 100 would budget past
// the context window itself.
func validateBudgetPercent(p float64) error {
	if p <= 0 || p > 100 {
		return fmt.Errorf("context.budget_percent must be in (0, 100], got %v", p)
	}
	return nil
}

func applyPlugins(cfg *Config, src pluginsFile, userConfigDir string) error {
	if src.Dir != "" {
		cfg.PluginDir = expandPath(src.Dir)
	} else {
		cfg.PluginDir = filepath.Join(userConfigDir, "genie", "plugins")
	}
	if len(src.Enable) > 0 {
		cfg.PluginEnable = src.Enable
	}
	if len(src.Disable) > 0 {
		cfg.PluginDisable = src.Disable
	}
	if src.HookFailureThreshold != nil {
		if *src.HookFailureThreshold < 0 {
			return fmt.Errorf("config: plugins.hook_failure_threshold must be non-negative, got %d", *src.HookFailureThreshold)
		}
		cfg.Hooks.FailureThreshold = *src.HookFailureThreshold
	}
	if src.HookRecoverySeconds != nil {
		if *src.HookRecoverySeconds < 0 {
			return fmt.Errorf("config: plugins.hook_recovery_seconds must be non-negative, got %d", *src.HookRecoverySeconds)
		}
		cfg.Hooks.Recovery = time.Duration(*src.HookRecoverySeconds) * time.Second
	}
	return nil
}

// applySkills overlays the [skills] table on the defaults. A non-empty dirs
// list replaces the default stack entirely; empty enable/disable keep any
// prior (default) values empty so they stay allowlist/denylist-neutral.
func applySkills(cfg *Config, src skillsFile) {
	if len(src.Dirs) > 0 {
		dirs := make([]string, len(src.Dirs))
		for i, d := range src.Dirs {
			dirs[i] = expandPath(d)
		}
		cfg.Skills.Dirs = dirs
	}
	cfg.Skills.Enable = src.Enable
	cfg.Skills.Disable = src.Disable
}

// expandPath expands a leading ~ or ~/ to the current user's home directory.
func expandPath(path string) string {
	if path == "~" {
		if home, err := os.UserHomeDir(); err == nil {
			return home
		}
		return path
	}
	if strings.HasPrefix(path, "~/") {
		if home, err := os.UserHomeDir(); err == nil {
			return filepath.Join(home, path[2:])
		}
	}
	return path
}

// Path returns the config file path Load reads and ApplyPermanentGrant writes:
// <config dir>/genie/config.toml, honoring GENIE_CONFIG_DIR.
func Path() (string, error) {
	dir := os.Getenv("GENIE_CONFIG_DIR")
	if dir == "" {
		var err error
		dir, err = os.UserConfigDir()
		if err != nil {
			return "", fmt.Errorf("config: %w", err)
		}
	}
	return filepath.Join(dir, "genie", configFileName), nil
}

// ApplyPermanentGrant appends a [[permissions.permanent]] block to the config
// file, preserving the existing structure (the block is written at the end,
// keeping every other table and comment untouched). Missing files are created.
// Returns the grant's granted timestamp so the caller can update the in-memory
// policy in lockstep with the on-disk record.
func ApplyPermanentGrant(path string, g PermanentGrant) (time.Time, error) {
	if g.Permission == "" {
		return time.Time{}, fmt.Errorf("config: ApplyPermanentGrant: missing permission axis")
	}
	if g.Granted.IsZero() {
		g.Granted = time.Now().UTC()
	}
	block := fmt.Sprintf("\n[[permissions.permanent]]\npermission = %q\nscope = %q\ngranted = %s\n",
		g.Permission, g.Scope, g.Granted.UTC().Format(time.RFC3339))
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return time.Time{}, fmt.Errorf("config: ApplyPermanentGrant: %w", err)
	}
	defer f.Close()
	if _, err := f.WriteString(block); err != nil {
		return time.Time{}, fmt.Errorf("config: ApplyPermanentGrant: %w", err)
	}
	return g.Granted, nil
}

func environMap() map[string]string {
	out := make(map[string]string)
	for _, kv := range os.Environ() {
		if i := strings.IndexByte(kv, '='); i >= 0 {
			out[kv[:i]] = kv[i+1:]
		}
	}
	return out
}

// validateGlyphTier validates that the glyph_tier value is one of the allowed values.
func validateGlyphTier(tier string) error {
	_, err := theme.ResolveGlyphTier(tier)
	if err != nil {
		return fmt.Errorf("config: invalid glyph_tier: %w", err)
	}
	return nil
}

// resolveTheme resolves the theme name to either a builtin preset or a user theme file.
// Builtin presets (classic, lean) take precedence and cannot be shadowed by user files.
// If the theme is not a builtin and no user theme file exists, returns an error.
func resolveTheme(cfg *Config, userConfigDir string) error {
	theme := cfg.Theme
	if theme == "" {
		theme = "classic"
		cfg.Theme = theme
	}

	// Builtin presets - closed set, cannot be shadowed
	if theme == "classic" || theme == "lean" {
		slog.Debug("theme resolved", "theme", theme, "source", "builtin")
		return nil
	}

	// User theme file: <config-dir>/genie/themes/<name>.toml
	themesDir := filepath.Join(userConfigDir, "genie", "themes")
	themeFile := filepath.Join(themesDir, theme+".toml")

	// Check if themes dir exists
	info, err := os.Stat(themesDir)
	if err != nil {
		if os.IsNotExist(err) {
			slog.Info("themes directory not found, no user themes available", "dir", themesDir)
			return fmt.Errorf("config: theme %q not found (not a builtin preset, no user theme file at %s)", theme, themeFile)
		}
		return fmt.Errorf("config: cannot read themes directory %s: %w", themesDir, err)
	}
	if !info.IsDir() {
		return fmt.Errorf("config: themes path %s exists but is not a directory", themesDir)
	}

	// Check if theme file exists
	if _, err := os.Stat(themeFile); err != nil {
		if os.IsNotExist(err) {
			return fmt.Errorf("config: theme %q not found (not a builtin preset, no user theme file at %s)", theme, themeFile)
		}
		return fmt.Errorf("config: cannot read theme file %s: %w", themeFile, err)
	}

	slog.Debug("theme resolved", "theme", theme, "source", "file", "path", themeFile)
	return nil
}

// LoadTheme loads and parses the theme specified in the config.
// This should be called after Load() to get the fully resolved theme data.
func (c *Config) LoadTheme() (*theme.Theme, error) {
	th, err := theme.Load(c.Theme, c.GetUserConfigDir())
	if err != nil {
		return nil, fmt.Errorf("config: load theme: %w", err)
	}
	return th, nil
}

// GetUserConfigDir returns the user config directory used for deriving paths.
func (c *Config) GetUserConfigDir() string {
	dir := os.Getenv("GENIE_CONFIG_DIR")
	if dir == "" {
		var err error
		dir, err = os.UserConfigDir()
		if err != nil {
			// Fallback to session dir parent's parent (config dir)
			dir = filepath.Dir(filepath.Dir(c.SessionDir))
		}
	}
	return dir
}
