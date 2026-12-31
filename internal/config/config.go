package config

import (
	"bytes"
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"math"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/BurntSushi/toml"
	"github.com/gofrs/flock"
	"github.com/tyk-swe/xocode/internal/domain"
)

var (
	ErrConfigConflict    = errors.New("configuration changed concurrently, retry the update")
	ErrInsufficientScope = errors.New("insufficient token scope")
)

const (
	EnvHomeDir              = "XOCODE_HOME"
	DefaultDirName          = ".xocode"
	ConfigFileName          = "config.toml"
	HistoryFileName         = "history.jsonl"
	DraftsFileName          = "drafts.json"
	DraftAttachmentsDirName = "draft-attachments"
	ServiceEnvFileName      = "service.env"
	DefaultDBFileName       = "state.db"
	WorkflowsDirName        = "workflows"

	SecretsDirName     = "secrets"
	RunDirName         = "run"
	TracesDirName      = "traces"
	AttachmentsDirName = "attachments"
	TerminalsDirName   = "terminals"
	AgentsDirName      = "agents"
	DBGateSuffix       = ".gate"
	DBLockSuffix       = ".lock"

	ServerTempPattern    = "server-*.tmp"
	MCPOAuthTempPattern  = ".mcp-oauth-*.tmp"
	AbandonedTempFileAge = time.Hour

	FollowUpBehaviorSteer = "steer"
	FollowUpBehaviorQueue = "queue"

	PairingScopeReadOnly   = "read-only"
	PairingScopeOperate    = "operate"
	PairingScopeFullAccess = "full-access"

	ThemeAuto  = "auto"
	ThemeDark  = "dark"
	ThemeLight = "light"

	DefaultLeaderKey      = "ctrl+x"
	SendShortcutEnter     = "enter"
	SendShortcutCtrlEnter = "ctrl+enter"

	ToolCallVisibilityShowAll        = "show_all"
	ToolCallVisibilityHideSuccessful = "hide_successful"
	ToolCallVisibilityHideAll        = "hide_all"
	ToolCallVisibilityZen            = "zen"
)

func ValidPairingScope(scope string) bool {
	switch scope {
	case PairingScopeReadOnly, PairingScopeOperate, PairingScopeFullAccess:
		return true
	default:
		return false
	}
}

func PairingScopeAllows(granted, required string) bool {
	rank := func(s string) int {
		switch s {
		case PairingScopeReadOnly:
			return 1
		case PairingScopeOperate:
			return 2
		case PairingScopeFullAccess:
			return 3
		default:
			return 0
		}
	}
	return rank(granted) >= rank(required) && rank(required) > 0
}

func PairingScopeModeCeiling(scope string) (domain.RuntimeMode, domain.InteractionMode) {
	switch scope {
	case PairingScopeFullAccess:
		return domain.RuntimeModeFullAccess, domain.InteractionModeDefault
	case PairingScopeOperate:
		return domain.RuntimeModeAuto, domain.InteractionModeDefault
	default:
		return domain.RuntimeModeApprovalRequired, domain.InteractionModePlan
	}
}

func HashPairingToken(raw string) string {
	return HashBytes([]byte(raw))
}

type ServerConfig struct {
	Host               string   `toml:"host,omitempty" json:"host,omitempty"`
	Port               int      `toml:"port,omitempty" json:"port,omitempty"`
	TLSCertFile        string   `toml:"tls_cert_file,omitempty" json:"tlsCertFile,omitempty"`
	TLSKeyFile         string   `toml:"tls_key_file,omitempty" json:"tlsKeyFile,omitempty"`
	AllowedOrigins     []string `toml:"allowed_origins,omitempty" json:"allowedOrigins,omitempty"`
	TailscaleServe     bool     `toml:"tailscale_serve,omitempty" json:"tailscaleServe,omitempty"`
	TailscaleServePort int      `toml:"tailscale_serve_port,omitempty" json:"tailscaleServePort,omitempty"`
}

func (s ServerConfig) EffectiveHost() string {
	return cmp.Or(strings.TrimSpace(s.Host), "127.0.0.1")
}

type PairingToken struct {
	ID        string     `toml:"id" json:"id"`
	Label     string     `toml:"label,omitempty" json:"label,omitempty"`
	Scope     string     `toml:"scope" json:"scope"`
	TokenHash string     `toml:"token_hash" json:"-"`
	CreatedAt time.Time  `toml:"created_at" json:"createdAt"`
	ExpiresAt *time.Time `toml:"expires_at,omitempty" json:"expiresAt,omitempty"`
}

func (p PairingToken) IsExpired(now time.Time) bool {
	return p.ExpiresAt != nil && !p.ExpiresAt.IsZero() && now.After(*p.ExpiresAt)
}

type PeerEnvironment struct {
	Name               string               `toml:"name" json:"name"`
	EnvironmentID      domain.EnvironmentID `toml:"environment_id,omitempty" json:"environmentId,omitempty"`
	URL                string               `toml:"url,omitempty" json:"url,omitempty"`
	Token              string               `toml:"token,omitempty" json:"-"`
	Scope              string               `toml:"scope,omitempty" json:"scope,omitempty"`
	TLSFingerprint     string               `toml:"tls_fingerprint,omitempty" json:"tlsFingerprint,omitempty"`
	InsecureSkipVerify bool                 `toml:"insecure_skip_verify,omitempty" json:"insecureSkipVerify,omitempty"`
	SSHTarget          string               `toml:"ssh_target,omitempty" json:"sshTarget,omitempty"`
	RemoteHome         string               `toml:"remote_home,omitempty" json:"remoteHome,omitempty"`
	BinaryURL          string               `toml:"binary_url,omitempty" json:"binaryUrl,omitempty"`
	LinkedAt           time.Time            `toml:"linked_at,omitempty" json:"linkedAt,omitempty"`
}

func (p PeerEnvironment) IsSSH() bool {
	return strings.TrimSpace(p.SSHTarget) != ""
}

type DiagnosticsConfig struct {
	PruneIntervalHours           int               `toml:"prune_interval_hours,omitempty" json:"pruneIntervalHours,omitempty"`
	OutboxRetentionHours         int               `toml:"outbox_retention_hours,omitempty" json:"outboxRetentionHours,omitempty"`
	ToolPayloadRetentionDays     int               `toml:"tool_payload_retention_days,omitempty" json:"toolPayloadRetentionDays,omitempty"`
	OTLPEndpoint                 string            `toml:"otlp_endpoint,omitempty" json:"otlpEndpoint,omitempty"`
	OTLPHeaders                  map[string]string `toml:"otlp_headers,omitempty" json:"-"`
	KeepAwake                    *bool             `toml:"keep_awake,omitempty" json:"keepAwake,omitempty"`
	TraceEnabled                 *bool             `toml:"trace_enabled,omitempty" json:"traceEnabled,omitempty"`
	TraceMaxBytes                int64             `toml:"trace_max_bytes,omitempty" json:"traceMaxBytes,omitempty"`
	TraceMaxFiles                int               `toml:"trace_max_files,omitempty" json:"traceMaxFiles,omitempty"`
	TraceBatchWindowMs           int               `toml:"trace_batch_window_ms,omitempty" json:"traceBatchWindowMs,omitempty"`
	IncrementalVacuumBatchPages  int               `toml:"incremental_vacuum_batch_pages,omitempty" json:"incrementalVacuumBatchPages,omitempty"`
	IncrementalVacuumMaxWALBytes int64             `toml:"incremental_vacuum_max_wal_bytes,omitempty" json:"incrementalVacuumMaxWalBytes,omitempty"`
	IncrementalVacuumRestMs      int               `toml:"incremental_vacuum_rest_ms,omitempty" json:"incrementalVacuumRestMs,omitempty"`
}

func (d DiagnosticsConfig) EffectivePruneInterval() time.Duration {
	if d.PruneIntervalHours <= 0 {
		return 6 * time.Hour
	}
	return time.Duration(d.PruneIntervalHours) * time.Hour
}

func (d DiagnosticsConfig) EffectiveOutboxRetention() time.Duration {
	if d.OutboxRetentionHours <= 0 {
		return 24 * time.Hour
	}
	return time.Duration(d.OutboxRetentionHours) * time.Hour
}

func (d DiagnosticsConfig) EffectiveToolPayloadRetention() time.Duration {
	if d.ToolPayloadRetentionDays <= 0 {
		return 7 * 24 * time.Hour
	}
	return time.Duration(d.ToolPayloadRetentionDays) * 24 * time.Hour
}

func (d DiagnosticsConfig) KeepAwakeEnabled() bool {
	return d.KeepAwake == nil || *d.KeepAwake
}

func (d DiagnosticsConfig) TraceSinkEnabled() bool {
	return d.TraceEnabled == nil || *d.TraceEnabled
}

func (d DiagnosticsConfig) EffectiveTraceMaxBytes() int64 {
	if d.TraceMaxBytes <= 0 {
		return 10 * 1024 * 1024
	}
	return d.TraceMaxBytes
}

func (d DiagnosticsConfig) EffectiveTraceMaxFiles() int {
	if d.TraceMaxFiles <= 0 {
		return 5
	}
	return d.TraceMaxFiles
}

func (d DiagnosticsConfig) EffectiveTraceBatchWindow() time.Duration {
	if d.TraceBatchWindowMs <= 0 {
		return 200 * time.Millisecond
	}
	return time.Duration(d.TraceBatchWindowMs) * time.Millisecond
}

func (d DiagnosticsConfig) EffectiveIncrementalVacuumBatchPages() int {
	if d.IncrementalVacuumBatchPages <= 0 {
		return 128
	}
	return d.IncrementalVacuumBatchPages
}

func (d DiagnosticsConfig) EffectiveIncrementalVacuumMaxWALBytes() int64 {
	if d.IncrementalVacuumMaxWALBytes <= 0 {
		return 32 * 1024 * 1024
	}
	return d.IncrementalVacuumMaxWALBytes
}

func (d DiagnosticsConfig) EffectiveIncrementalVacuumRestInterval() time.Duration {
	if d.IncrementalVacuumRestMs <= 0 {
		return 25 * time.Millisecond
	}
	return time.Duration(d.IncrementalVacuumRestMs) * time.Millisecond
}

func ValidFollowUpBehavior(v string) bool {
	return v == FollowUpBehaviorSteer || v == FollowUpBehaviorQueue
}

func ValidTheme(v string) bool {
	return v == ThemeAuto || v == ThemeDark || v == ThemeLight
}

func ValidSendShortcut(v string) bool {
	return v == SendShortcutEnter || v == SendShortcutCtrlEnter
}

func ValidToolCallVisibility(v string) bool {
	switch v {
	case ToolCallVisibilityShowAll, ToolCallVisibilityHideSuccessful, ToolCallVisibilityHideAll, ToolCallVisibilityZen:
		return true
	default:
		return false
	}
}

func ValidKeyToken(v string) bool {
	trimmed := strings.TrimSpace(v)
	if trimmed == "" || strings.ContainsAny(trimmed, " \t\r\n") {
		return false
	}
	if len(trimmed) > 1 && (strings.HasPrefix(trimmed, "+") || strings.HasSuffix(trimmed, "+") || strings.Contains(trimmed, "++")) {
		return false
	}
	return true
}

func ValidLeaderKey(v string) bool {
	return ValidKeyToken(v)
}

func NormalizeKeyToken(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if !strings.Contains(trimmed, "+") {
		if utf8.RuneCountInString(trimmed) <= 1 {
			return trimmed
		}
		return strings.ToLower(trimmed)
	}
	if strings.HasPrefix(trimmed, "+") || strings.HasSuffix(trimmed, "+") || strings.Contains(trimmed, "++") {
		return strings.ToLower(trimmed)
	}
	parts := strings.Split(trimmed, "+")
	key := strings.ToLower(parts[len(parts)-1])
	var hasCtrl, hasAlt, hasShift, hasMeta, hasHyper, hasSuper bool
	var unknown []string
	for _, part := range parts[:len(parts)-1] {
		switch strings.ToLower(part) {
		case "ctrl", "control":
			hasCtrl = true
		case "alt", "option", "opt":
			hasAlt = true
		case "shift":
			hasShift = true
		case "meta":
			hasMeta = true
		case "hyper":
			hasHyper = true
		case "super", "cmd", "command":
			hasSuper = true
		default:
			unknown = append(unknown, strings.ToLower(part))
		}
	}
	out := make([]string, 0, len(parts))
	if hasCtrl {
		out = append(out, "ctrl")
	}
	if hasAlt {
		out = append(out, "alt")
	}
	if hasShift {
		out = append(out, "shift")
	}
	if hasMeta {
		out = append(out, "meta")
	}
	if hasHyper {
		out = append(out, "hyper")
	}
	if hasSuper {
		out = append(out, "super")
	}
	out = append(out, unknown...)
	out = append(out, key)
	return strings.Join(out, "+")
}

type KeybindingRule struct {
	Key     string `toml:"key,omitempty" json:"key,omitempty"`
	Command string `toml:"command" json:"command"`
	When    string `toml:"when,omitempty" json:"when,omitempty"`
	Unbind  bool   `toml:"unbind,omitempty" json:"unbind,omitempty"`
}

type TUIConfig struct {
	LeaderKey          string           `toml:"leader_key,omitempty" json:"leaderKey,omitempty"`
	SendShortcut       string           `toml:"send_shortcut,omitempty" json:"sendShortcut,omitempty"`
	ToolCallVisibility string           `toml:"tool_call_visibility,omitempty" json:"toolCallVisibility,omitempty"`
	HiddenTags         []string         `toml:"hidden_tags,omitempty" json:"hiddenTags,omitempty"`
	Keybindings        []KeybindingRule `toml:"keybindings,omitempty" json:"keybindings,omitempty"`
}

func (t TUIConfig) EffectiveLeaderKey() string {
	if key := NormalizeKeyToken(t.LeaderKey); ValidLeaderKey(key) {
		return key
	}
	return DefaultLeaderKey
}

func (t TUIConfig) EffectiveSendShortcut() string {
	if shortcut := strings.ToLower(strings.TrimSpace(t.SendShortcut)); ValidSendShortcut(shortcut) {
		return shortcut
	}
	return SendShortcutEnter
}

func (t TUIConfig) EffectiveToolCallVisibility() string {
	if vis := strings.ToLower(strings.TrimSpace(t.ToolCallVisibility)); ValidToolCallVisibility(vis) {
		return vis
	}
	return ToolCallVisibilityShowAll
}

type ProviderInstanceConfig struct {
	Driver          domain.ProviderDriverKind   `toml:"driver" json:"driver"`
	DisplayName     string                      `toml:"display_name,omitempty" json:"displayName,omitempty"`
	Enabled         *bool                       `toml:"enabled,omitempty" json:"enabled,omitempty"`
	Command         string                      `toml:"command,omitempty" json:"command,omitempty"`
	Args            []string                    `toml:"args,omitempty" json:"args,omitempty"`
	Env             map[string]string           `toml:"env,omitempty" json:"-"`
	SecretEnv       map[string]domain.SecretRef `toml:"secret_env,omitempty" json:"secretEnv,omitempty"`
	ConfigDir       string                      `toml:"config_dir,omitempty" json:"configDir,omitempty"`
	ShadowHome      string                      `toml:"shadow_home,omitempty" json:"shadowHome,omitempty"`
	DefaultModel    string                      `toml:"default_model,omitempty" json:"defaultModel,omitempty"`
	Models          []string                    `toml:"models,omitempty" json:"models,omitempty"`
	HiddenModels    []string                    `toml:"hidden_models,omitempty" json:"hiddenModels,omitempty"`
	ModelOrder      []string                    `toml:"model_order,omitempty" json:"modelOrder,omitempty"`
	Workdir         string                      `toml:"workdir,omitempty" json:"workdir,omitempty"`
	AuthMethod      string                      `toml:"auth_method,omitempty" json:"authMethod,omitempty"`
	RegistryVersion string                      `toml:"registry_version,omitempty" json:"registryVersion,omitempty"`
	UpgradeCommand  []string                    `toml:"upgrade_command,omitempty" json:"upgradeCommand,omitempty"`
}

func (p ProviderInstanceConfig) IsEnabled() bool {
	return p.Enabled == nil || *p.Enabled
}

type SettlementConfig struct {
	AfterDays                   *float64 `toml:"after_days,omitempty" json:"afterDays,omitempty"`
	SettleOnPullRequestTerminal *bool    `toml:"settle_on_pull_request_terminal,omitempty" json:"settleOnPullRequestTerminal,omitempty"`
	KeepThreadsWithPullRequests bool     `toml:"keep_threads_with_pull_requests,omitempty" json:"keepThreadsWithPullRequests,omitempty"`
}

func (s SettlementConfig) EffectiveAfterDays() float64 {
	if s.AfterDays == nil {
		return 7
	}
	return *s.AfterDays
}

func (s SettlementConfig) EffectiveSettleOnPullRequestTerminal() bool {
	return s.SettleOnPullRequestTerminal == nil || *s.SettleOnPullRequestTerminal
}

type WorktreeCleanupConfig struct {
	Enabled           *bool    `toml:"enabled,omitempty" json:"enabled,omitempty"`
	InactiveAfterDays *float64 `toml:"inactive_after_days,omitempty" json:"inactiveAfterDays,omitempty"`
	CleanSettled      *bool    `toml:"clean_settled,omitempty" json:"cleanSettled,omitempty"`
	CleanMergedPR     *bool    `toml:"clean_merged_pr,omitempty" json:"cleanMergedPr,omitempty"`
	ProtectDirty      *bool    `toml:"protect_dirty,omitempty" json:"protectDirty,omitempty"`
}

func (w WorktreeCleanupConfig) EffectiveEnabled() bool {
	return w.Enabled != nil && *w.Enabled
}

func (w WorktreeCleanupConfig) EffectiveInactiveAfterDays() float64 {
	if w.InactiveAfterDays == nil {
		return 7
	}
	return *w.InactiveAfterDays
}

func (w WorktreeCleanupConfig) EffectiveCleanSettled() bool {
	return w.CleanSettled == nil || *w.CleanSettled
}

func (w WorktreeCleanupConfig) EffectiveCleanMergedPR() bool {
	return w.CleanMergedPR == nil || *w.CleanMergedPR
}

func (w WorktreeCleanupConfig) EffectiveProtectDirty() bool {
	return w.ProtectDirty == nil || *w.ProtectDirty
}

type DefaultsConfig struct {
	Provider         domain.ProviderInstanceID `toml:"provider,omitempty" json:"provider"`
	Model            string                    `toml:"model,omitempty" json:"model"`
	FallbackProvider domain.ProviderInstanceID `toml:"fallback_provider,omitempty" json:"fallbackProvider,omitempty"`
	FallbackModel    string                    `toml:"fallback_model,omitempty" json:"fallbackModel,omitempty"`
	Effort           string                    `toml:"effort,omitempty" json:"effort,omitempty"`
	FastMode         bool                      `toml:"fast_mode,omitempty" json:"fastMode,omitempty"`
	FollowUpBehavior string                    `toml:"follow_up_behavior,omitempty" json:"followUpBehavior,omitempty"`
	RuntimeMode      domain.RuntimeMode        `toml:"runtime_mode" json:"runtimeMode"`
	InteractionMode  domain.InteractionMode    `toml:"interaction_mode" json:"interactionMode"`
	UseWorktree      bool                      `toml:"use_worktree" json:"useWorktree"`
	AutoCheckpoint   *bool                     `toml:"auto_checkpoint,omitempty" json:"autoCheckpoint,omitempty"`
	UsageLimitRetry  *bool                     `toml:"usage_limit_retry,omitempty" json:"usageLimitRetry,omitempty"`
	Theme            string                    `toml:"theme,omitempty" json:"theme,omitempty"`
}

func (d DefaultsConfig) EffectiveTheme() string {
	if theme := strings.ToLower(strings.TrimSpace(d.Theme)); ValidTheme(theme) {
		return theme
	}
	return ThemeAuto
}

func (d DefaultsConfig) AutoCheckpointEnabled() bool {
	return d.AutoCheckpoint == nil || *d.AutoCheckpoint
}

func (d DefaultsConfig) UsageLimitRetryEnabled() bool {
	return d.UsageLimitRetry == nil || *d.UsageLimitRetry
}

type GlobalExplicit struct {
	Tracked                          bool
	Provider                         bool
	Model                            bool
	UseWorktree                      bool
	StartFromOrigin                  bool
	WorktreeCleanupEnabled           bool
	WorktreeCleanupInactiveAfterDays bool
	WorktreeCleanupCleanSettled      bool
	WorktreeCleanupCleanMergedPR     bool
	WorktreeCleanupProtectDirty      bool
}

func ExplicitFromMetaData(md toml.MetaData) GlobalExplicit {
	return GlobalExplicit{
		Tracked:                          true,
		Provider:                         md.IsDefined("defaults", "provider"),
		Model:                            md.IsDefined("defaults", "model"),
		UseWorktree:                      md.IsDefined("defaults", "use_worktree"),
		StartFromOrigin:                  md.IsDefined("new_worktrees_start_from_origin"),
		WorktreeCleanupEnabled:           md.IsDefined("worktree_cleanup", "enabled"),
		WorktreeCleanupInactiveAfterDays: md.IsDefined("worktree_cleanup", "inactive_after_days"),
		WorktreeCleanupCleanSettled:      md.IsDefined("worktree_cleanup", "clean_settled"),
		WorktreeCleanupCleanMergedPR:     md.IsDefined("worktree_cleanup", "clean_merged_pr"),
		WorktreeCleanupProtectDirty:      md.IsDefined("worktree_cleanup", "protect_dirty"),
	}
}

const (
	TextGenProviderOpenAI           = "openai"
	TextGenProviderAnthropic        = "anthropic"
	TextGenProviderOpenRouter       = "openrouter"
	TextGenProviderOllama           = "ollama"
	TextGenProviderOpenAICompatible = "openai-compatible"
)

func ValidTextGenerationProvider(provider string) bool {
	switch strings.ToLower(strings.TrimSpace(provider)) {
	case "", TextGenProviderOpenAI, TextGenProviderAnthropic, TextGenProviderOpenRouter, TextGenProviderOllama, TextGenProviderOpenAICompatible:
		return true
	default:
		return false
	}
}

type TextGenerationModelsConfig struct {
	Default     string `toml:"default,omitempty" json:"default,omitempty"`
	ThreadTitle string `toml:"thread_title,omitempty" json:"threadTitle,omitempty"`
	PRGuide     string `toml:"pr_guide,omitempty" json:"prGuide,omitempty"`
	Commit      string `toml:"commit,omitempty" json:"commit,omitempty"`
	Branch      string `toml:"branch,omitempty" json:"branch,omitempty"`
	PRCopy      string `toml:"pr_copy,omitempty" json:"prCopy,omitempty"`
}

type TextGenerationConfig struct {
	Provider  string                     `toml:"provider,omitempty" json:"provider,omitempty"`
	BaseURL   string                     `toml:"base_url,omitempty" json:"baseUrl,omitempty"`
	APIKeyEnv string                     `toml:"api_key_env,omitempty" json:"apiKeyEnv,omitempty"`
	APIKeyRef domain.SecretRef           `toml:"api_key_ref,omitempty" json:"apiKeyRef,omitempty"`
	Model     string                     `toml:"model,omitempty" json:"model,omitempty"`
	Models    TextGenerationModelsConfig `toml:"models,omitempty" json:"models,omitempty"`
}

func (t TextGenerationConfig) NormalizedProvider() string {
	return strings.ToLower(strings.TrimSpace(t.Provider))
}

func (t TextGenerationConfig) IsConfigured() bool {
	return t.NormalizedProvider() != ""
}

func (t TextGenerationConfig) ModelFor(feature string) string {
	var specific string
	switch strings.ToLower(strings.TrimSpace(feature)) {
	case "thread_title":
		specific = t.Models.ThreadTitle
	case "pr_guide":
		specific = t.Models.PRGuide
	case "commit":
		specific = t.Models.Commit
	case "branch":
		specific = t.Models.Branch
	case "pr_copy":
		specific = t.Models.PRCopy
	}
	return cmp.Or(
		strings.TrimSpace(specific),
		strings.TrimSpace(t.Models.Default),
		strings.TrimSpace(t.Model),
	)
}

type ExternalMCPConfig struct {
	BindAddress        string `toml:"bind_address,omitempty" json:"bindAddress,omitempty"`
	Port               int    `toml:"port,omitempty" json:"port,omitempty"`
	AllowLocalWebhooks bool   `toml:"allow_local_webhooks,omitempty" json:"allowLocalWebhooks,omitempty"`
}

func (m ExternalMCPConfig) Enabled() bool {
	return strings.TrimSpace(m.BindAddress) != "" || m.Port > 0
}

func (m ExternalMCPConfig) ListenAddr() string {
	if !m.Enabled() {
		return ""
	}
	host := cmp.Or(strings.TrimSpace(m.BindAddress), "127.0.0.1")
	return net.JoinHostPort(host, strconv.Itoa(m.Port))
}

func validateExternalMCP(m ExternalMCPConfig) error {
	if m.Port < 0 || m.Port > 65535 {
		return fmt.Errorf("invalid mcp.port %d: expected 0..65535", m.Port)
	}
	host := strings.TrimSpace(m.BindAddress)
	if host != "" {
		if strings.ContainsAny(host, " \t\r\n/") {
			return fmt.Errorf("invalid mcp.bind_address %q", m.BindAddress)
		}
		if _, _, err := net.SplitHostPort(host); err == nil {
			return fmt.Errorf("invalid mcp.bind_address %q: specify port in mcp.port instead", m.BindAddress)
		}
	}
	return nil
}

type NotificationMethod string

const (
	NotificationMethodAuto   NotificationMethod = "auto"
	NotificationMethodOSC9   NotificationMethod = "osc9"
	NotificationMethodOSC777 NotificationMethod = "osc777"
	NotificationMethodBEL    NotificationMethod = "bel"
	NotificationMethodOff    NotificationMethod = "off"
)

func ValidNotificationMethod(m NotificationMethod) bool {
	switch m {
	case NotificationMethodAuto, NotificationMethodOSC9, NotificationMethodOSC777, NotificationMethodBEL, NotificationMethodOff:
		return true
	default:
		return false
	}
}

type NotificationsConfig struct {
	Enabled           *bool              `toml:"enabled,omitempty" json:"enabled,omitempty"`
	Method            NotificationMethod `toml:"method,omitempty" json:"method,omitempty"`
	OnlyWhenUnfocused *bool              `toml:"only_when_unfocused,omitempty" json:"onlyWhenUnfocused,omitempty"`
	TmuxPassthrough   *bool              `toml:"tmux_passthrough,omitempty" json:"tmuxPassthrough,omitempty"`
	OnComplete        *bool              `toml:"on_complete,omitempty" json:"onComplete,omitempty"`
	OnFailure         *bool              `toml:"on_failure,omitempty" json:"onFailure,omitempty"`
	OnPrompt          *bool              `toml:"on_prompt,omitempty" json:"onPrompt,omitempty"`
}

func (n NotificationsConfig) IsEnabled() bool {
	return n.Enabled == nil || *n.Enabled
}

func (n NotificationsConfig) EffectiveMethod() NotificationMethod {
	if n.Method == "" {
		return NotificationMethodAuto
	}
	return n.Method
}

func (n NotificationsConfig) EffectiveOnlyWhenUnfocused() bool {
	return n.OnlyWhenUnfocused == nil || *n.OnlyWhenUnfocused
}

func (n NotificationsConfig) EffectiveTmuxPassthrough() bool {
	return n.TmuxPassthrough == nil || *n.TmuxPassthrough
}

func (n NotificationsConfig) EffectiveOnComplete() bool {
	return n.OnComplete == nil || *n.OnComplete
}

func (n NotificationsConfig) EffectiveOnFailure() bool {
	return n.OnFailure == nil || *n.OnFailure
}

func (n NotificationsConfig) EffectiveOnPrompt() bool {
	return n.OnPrompt == nil || *n.OnPrompt
}

type IdleCompactionMode string

const (
	IdleCompactionBeforeCacheExpiry IdleCompactionMode = "before_cache_expiry"
	IdleCompactionOnReturn          IdleCompactionMode = "on_return"
	IdleCompactionNever             IdleCompactionMode = "never"

	MinAutoCompactTokens          = 100_000
	MaxAutoCompactTokens          = 1_000_000
	DefaultAutoCompactTokens      = 100_000
	DefaultBackgroundCompactRatio = 0.65
	DefaultIdleLeadSeconds        = 120
	MinHandoffTokenCap            = 1024
	MaxHandoffTokenCap            = 64000
	DefaultHandoffTokenCap        = 4000
)

func ValidIdleCompactionMode(mode IdleCompactionMode) bool {
	switch mode {
	case IdleCompactionBeforeCacheExpiry, IdleCompactionOnReturn, IdleCompactionNever:
		return true
	default:
		return false
	}
}

type CompactionConfig struct {
	AutoCompactTokens      int                `toml:"auto_compact_tokens,omitempty" json:"autoCompactTokens,omitempty"`
	BackgroundCompactRatio *float64           `toml:"background_compact_ratio,omitempty" json:"backgroundCompactRatio,omitempty"`
	IdleMode               IdleCompactionMode `toml:"idle_mode,omitempty" json:"idleMode,omitempty"`
	IdleLeadSeconds        *int               `toml:"idle_lead_seconds,omitempty" json:"idleLeadSeconds,omitempty"`
	HandoffTokenCap        int                `toml:"handoff_token_cap,omitempty" json:"handoffTokenCap,omitempty"`
}

func (c CompactionConfig) EffectiveAutoCompactTokens() int {
	if c.AutoCompactTokens <= 0 {
		return DefaultAutoCompactTokens
	}
	return c.AutoCompactTokens
}

func (c CompactionConfig) EffectiveBackgroundCompactRatio() float64 {
	if c.BackgroundCompactRatio == nil || math.IsNaN(*c.BackgroundCompactRatio) || math.IsInf(*c.BackgroundCompactRatio, 0) || *c.BackgroundCompactRatio <= 0 || *c.BackgroundCompactRatio > 1 {
		return DefaultBackgroundCompactRatio
	}
	return *c.BackgroundCompactRatio
}

func (c CompactionConfig) EffectiveBackgroundCompactTokens() int {
	return int(math.Round(float64(c.EffectiveAutoCompactTokens()) * c.EffectiveBackgroundCompactRatio()))
}

func (c CompactionConfig) EffectiveIdleMode() IdleCompactionMode {
	if c.IdleMode == "" {
		return IdleCompactionBeforeCacheExpiry
	}
	return c.IdleMode
}

func (c CompactionConfig) EffectiveIdleLead() time.Duration {
	if c.IdleLeadSeconds == nil || *c.IdleLeadSeconds <= 0 {
		return DefaultIdleLeadSeconds * time.Second
	}
	return time.Duration(*c.IdleLeadSeconds) * time.Second
}

func (c CompactionConfig) EffectiveHandoffTokenCap() int {
	if c.HandoffTokenCap <= 0 {
		return DefaultHandoffTokenCap
	}
	return c.HandoffTokenCap
}

type GitHubAccountsConfig struct {
	Hosts  map[string]string `toml:"hosts,omitempty" json:"hosts,omitempty"`
	Owners map[string]string `toml:"owners,omitempty" json:"owners,omitempty"`
	Repos  map[string]string `toml:"repos,omitempty" json:"repos,omitempty"`
}

func (g GitHubAccountsConfig) IsEmpty() bool {
	return len(g.Hosts) == 0 && len(g.Owners) == 0 && len(g.Repos) == 0
}

type GitHubConfig struct {
	Accounts GitHubAccountsConfig `toml:"accounts,omitempty" json:"accounts,omitempty"`
}

const DefaultVCSFetchIntervalSeconds = 60

type VCSConfig struct {
	FetchIntervalSeconds *int `toml:"fetch_interval_seconds,omitempty" json:"fetchIntervalSeconds,omitempty"`
}

const (
	DefaultProviderUpdateCheckIntervalHours = 6
	DefaultProviderUpdateSoakWindowHours    = 24
)

type ProviderUpdatesConfig struct {
	AutoUpdate         bool `toml:"auto_update,omitempty" json:"autoUpdate,omitempty"`
	CheckIntervalHours int  `toml:"check_interval_hours,omitempty" json:"checkIntervalHours,omitempty"`
	SoakWindowHours    int  `toml:"soak_window_hours,omitempty" json:"soakWindowHours,omitempty"`
}

func (p ProviderUpdatesConfig) EffectiveCheckInterval() time.Duration {
	if p.CheckIntervalHours <= 0 {
		return DefaultProviderUpdateCheckIntervalHours * time.Hour
	}
	return time.Duration(p.CheckIntervalHours) * time.Hour
}

func (p ProviderUpdatesConfig) EffectiveSoakWindow() time.Duration {
	if p.SoakWindowHours <= 0 {
		return DefaultProviderUpdateSoakWindowHours * time.Hour
	}
	return time.Duration(p.SoakWindowHours) * time.Hour
}

func validateProviderUpdates(p ProviderUpdatesConfig) error {
	if p.CheckIntervalHours < 0 {
		return fmt.Errorf("invalid provider_updates.check_interval_hours %d: expected >= 0", p.CheckIntervalHours)
	}
	if p.SoakWindowHours < 0 {
		return fmt.Errorf("invalid provider_updates.soak_window_hours %d: expected >= 0", p.SoakWindowHours)
	}
	return nil
}

func (v VCSConfig) EffectiveFetchInterval() time.Duration {
	if v.FetchIntervalSeconds == nil {
		return DefaultVCSFetchIntervalSeconds * time.Second
	}
	if *v.FetchIntervalSeconds <= 0 {
		return 0
	}
	return time.Duration(*v.FetchIntervalSeconds) * time.Second
}

type Config struct {
	HomeDir                     string                                               `toml:"-" json:"homeDir"`
	Explicit                    GlobalExplicit                                       `toml:"-" json:"-"`
	ManagedPolicy               ManagedPolicyState                                   `toml:"-" json:"managedPolicy,omitempty"`
	DBPath                      string                                               `toml:"db_path,omitempty" json:"dbPath,omitempty"`
	EnvironmentID               domain.EnvironmentID                                 `toml:"environment_id,omitempty" json:"environmentId,omitempty"`
	EnvironmentLabel            string                                               `toml:"environment_label,omitempty" json:"environmentLabel,omitempty"`
	CustomInstructions          string                                               `toml:"custom_instructions,omitempty" json:"customInstructions,omitempty"`
	NewWorktreesStartFromOrigin bool                                                 `toml:"new_worktrees_start_from_origin,omitempty" json:"newWorktreesStartFromOrigin,omitempty"`
	Settlement                  SettlementConfig                                     `toml:"settlement" json:"settlement"`
	WorktreeCleanup             WorktreeCleanupConfig                                `toml:"worktree_cleanup" json:"worktreeCleanup"`
	Compaction                  CompactionConfig                                     `toml:"compaction,omitempty" json:"compaction,omitempty"`
	Server                      ServerConfig                                         `toml:"server,omitempty" json:"server,omitempty"`
	Diagnostics                 DiagnosticsConfig                                    `toml:"diagnostics,omitempty" json:"diagnostics,omitempty"`
	PairingTokens               []PairingToken                                       `toml:"pairing_tokens,omitempty" json:"pairingTokens,omitempty"`
	Peers                       map[string]PeerEnvironment                           `toml:"peers,omitempty" json:"peers,omitempty"`
	Notifications               NotificationsConfig                                  `toml:"notifications" json:"notifications"`
	Defaults                    DefaultsConfig                                       `toml:"defaults" json:"defaults"`
	TUI                         TUIConfig                                            `toml:"tui,omitempty" json:"tui,omitempty"`
	TextGeneration              TextGenerationConfig                                 `toml:"text_generation,omitempty" json:"textGeneration,omitempty"`
	MCP                         ExternalMCPConfig                                    `toml:"mcp,omitempty" json:"mcp,omitempty"`
	GitHub                      GitHubConfig                                         `toml:"github,omitempty" json:"github,omitempty"`
	VCS                         VCSConfig                                            `toml:"vcs,omitempty" json:"vcs,omitempty"`
	ProviderUpdates             ProviderUpdatesConfig                                `toml:"provider_updates,omitempty" json:"providerUpdates,omitempty"`
	Providers                   map[domain.ProviderInstanceID]ProviderInstanceConfig `toml:"providers" json:"providers"`
	MCPServers                  map[string]domain.MCPServerConfig                    `toml:"mcp_servers,omitempty" json:"mcpServers,omitempty"`
	DisabledSkills              []string                                             `toml:"disabled_skills,omitempty" json:"disabledSkills,omitempty"`
	Hooks                       []HookConfig                                         `toml:"hooks,omitempty" json:"hooks,omitempty"`
	PermissionRules             []domain.PermissionRule                              `toml:"permission_rules,omitempty" json:"permissionRules,omitempty"`
}

func ValidDriver(d domain.ProviderDriverKind) bool {
	if d.SpeaksACP() {
		return true
	}
	switch d {
	case domain.DriverClaude, domain.DriverCodex, domain.DriverPi, domain.DriverMock:
		return true
	default:
		return false
	}
}

func expandHome(path string) (string, error) {
	if path == "~" {
		return os.UserHomeDir()
	}
	if strings.HasPrefix(path, "~/") || strings.HasPrefix(path, "~\\") {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", fmt.Errorf("resolve user home dir: %w", err)
		}
		return filepath.Join(home, path[2:]), nil
	}
	return path, nil
}

func ResolveHomeDir() (string, error) {
	if override := strings.TrimSpace(os.Getenv(EnvHomeDir)); override != "" {
		expanded, err := expandHome(override)
		if err != nil {
			return "", err
		}
		return filepath.Clean(expanded), nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("resolve user home dir: %w", err)
	}
	return filepath.Join(home, DefaultDirName), nil
}

func ConfigPath(homeDir string) string {
	return filepath.Join(homeDir, ConfigFileName)
}

func HistoryPath(homeDir string) string {
	return filepath.Join(homeDir, HistoryFileName)
}

func DraftsPath(homeDir string) string {
	return filepath.Join(homeDir, DraftsFileName)
}

func DraftAttachmentsDir(homeDir string) string {
	return filepath.Join(homeDir, DraftAttachmentsDirName)
}

func TerminalsDir(homeDir string) string {
	return filepath.Join(homeDir, TerminalsDirName)
}

func atomicTempPattern(fileName string) string {
	return fileName + ".*.tmp"
}

func SweepAbandonedTempFiles(homeDir string, cutoff time.Time) int {
	runDir := filepath.Join(homeDir, RunDirName)
	removed := removeStaleTempFiles(homeDir, cutoff, atomicTempPattern(ConfigFileName), atomicTempPattern(HistoryFileName)) +
		removeStaleTempFiles(runDir, cutoff, ServerTempPattern, atomicTempPattern(DraftsFileName)) +
		removeStaleTempFiles(filepath.Join(homeDir, SecretsDirName), cutoff, MCPOAuthTempPattern) +
		removeStaleTempFiles(DraftAttachmentsDir(homeDir), cutoff, "*.*.tmp")
	terminalsDir := TerminalsDir(homeDir)
	threads, err := os.ReadDir(terminalsDir)
	if err != nil {
		return removed
	}
	for _, thread := range threads {
		if thread.IsDir() {
			removed += removeStaleTempFiles(filepath.Join(terminalsDir, thread.Name()), cutoff, "*.json.*.tmp", "*.log.*.tmp")
		}
	}
	return removed
}

func removeStaleTempFiles(dir string, cutoff time.Time, patterns ...string) int {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return 0
	}
	removed := 0
	for _, entry := range entries {
		name := entry.Name()
		matches := func(pattern string) bool {
			ok, _ := filepath.Match(pattern, name)
			return ok
		}
		if !entry.Type().IsRegular() || !slices.ContainsFunc(patterns, matches) {
			continue
		}
		info, err := entry.Info()
		if err != nil || info.ModTime().After(cutoff) {
			continue
		}
		if os.Remove(filepath.Join(dir, name)) == nil {
			removed++
		}
	}
	return removed
}

// Default models verified 2026-11-29 against claude CLI v2.1.332 (Anthropic docs)
// and codex-cli 0.172.0 app-server model/list.
func DefaultConfig(homeDir string) Config {
	hostname, _ := os.Hostname()
	return Config{
		HomeDir:          homeDir,
		DBPath:           filepath.Join(homeDir, DefaultDBFileName),
		EnvironmentID:    domain.NewEnvironmentID(),
		EnvironmentLabel: cmp.Or(strings.TrimSpace(hostname), "local"),
		Settlement: SettlementConfig{
			AfterDays:                   new(7.0),
			SettleOnPullRequestTerminal: new(true),
		},
		WorktreeCleanup: WorktreeCleanupConfig{
			Enabled:           new(false),
			InactiveAfterDays: new(7.0),
			CleanSettled:      new(true),
			CleanMergedPR:     new(true),
			ProtectDirty:      new(true),
		},
		Compaction: CompactionConfig{
			AutoCompactTokens:      DefaultAutoCompactTokens,
			BackgroundCompactRatio: new(DefaultBackgroundCompactRatio),
			IdleMode:               IdleCompactionBeforeCacheExpiry,
			IdleLeadSeconds:        new(DefaultIdleLeadSeconds),
		},
		Notifications: NotificationsConfig{
			Enabled:           new(true),
			Method:            NotificationMethodAuto,
			OnlyWhenUnfocused: new(true),
			TmuxPassthrough:   new(true),
			OnComplete:        new(true),
			OnFailure:         new(true),
			OnPrompt:          new(true),
		},
		Defaults: DefaultsConfig{
			Provider:         domain.DefaultInstanceIDForDriver(domain.DriverClaude),
			Model:            "claude-opus-5-5",
			FollowUpBehavior: FollowUpBehaviorSteer,
			RuntimeMode:      domain.RuntimeModeApprovalRequired,
			InteractionMode:  domain.InteractionModeDefault,
			UseWorktree:      false,
			AutoCheckpoint:   new(true),
			UsageLimitRetry:  new(true),
			Theme:            ThemeAuto,
		},
		Providers: map[domain.ProviderInstanceID]ProviderInstanceConfig{
			domain.DefaultInstanceIDForDriver(domain.DriverClaude): {
				Driver:       domain.DriverClaude,
				DisplayName:  "Claude Code",
				Enabled:      new(true),
				Command:      "claude",
				DefaultModel: "claude-opus-5-5",
			},
			domain.DefaultInstanceIDForDriver(domain.DriverCodex): {
				Driver:       domain.DriverCodex,
				DisplayName:  "Codex",
				Enabled:      new(true),
				Command:      "codex",
				DefaultModel: "gpt-6.2-sol",
			},
		},
	}
}

func LoadFromDir(homeDir string) (Config, error) {
	policy, err := LoadManagedPolicy()
	if err != nil {
		return Config{}, err
	}
	cfg := DefaultConfig(homeDir)
	path := ConfigPath(homeDir)

	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			cfg.Explicit = GlobalExplicit{Tracked: true}
			return policy.Apply(cfg), nil
		}
		return Config{}, fmt.Errorf("read config %s: %w", path, err)
	}

	return parseConfigWithPolicy(homeDir, path, data, policy)
}

func Parse(homeDir string, data []byte) (Config, error) {
	return parseConfig(homeDir, ConfigPath(homeDir), data)
}

func parseConfig(homeDir, path string, data []byte) (Config, error) {
	policy, err := LoadManagedPolicy()
	if err != nil {
		return Config{}, err
	}
	return parseConfigWithPolicy(homeDir, path, data, policy)
}

func parseConfigWithPolicy(homeDir, path string, data []byte, policy ManagedPolicyState) (Config, error) {
	cfg := DefaultConfig(homeDir)

	var parsed Config
	md, err := toml.Decode(string(data), &parsed)
	if err != nil {
		return Config{}, fmt.Errorf("parse config %s: %w", path, err)
	}
	if undecoded := md.Undecoded(); len(undecoded) > 0 {
		keys := make([]string, len(undecoded))
		for i, k := range undecoded {
			keys[i] = k.String()
		}
		return Config{}, fmt.Errorf("parse config %s: unknown config keys: %s", path, strings.Join(keys, ", "))
	}

	cfg.Explicit = ExplicitFromMetaData(md)

	cfg.DBPath = cmp.Or(parsed.DBPath, cfg.DBPath)
	cfg.EnvironmentID = cmp.Or(parsed.EnvironmentID, cfg.EnvironmentID)
	cfg.EnvironmentLabel = cmp.Or(strings.TrimSpace(parsed.EnvironmentLabel), cfg.EnvironmentLabel)
	cfg.CustomInstructions = parsed.CustomInstructions
	cfg.NewWorktreesStartFromOrigin = parsed.NewWorktreesStartFromOrigin
	cfg.Settlement.AfterDays = cmp.Or(parsed.Settlement.AfterDays, cfg.Settlement.AfterDays)
	cfg.Settlement.SettleOnPullRequestTerminal = cmp.Or(parsed.Settlement.SettleOnPullRequestTerminal, cfg.Settlement.SettleOnPullRequestTerminal)
	cfg.Settlement.KeepThreadsWithPullRequests = parsed.Settlement.KeepThreadsWithPullRequests
	if err := validateSettlement(cfg.Settlement); err != nil {
		return Config{}, err
	}
	cfg.WorktreeCleanup.Enabled = cmp.Or(parsed.WorktreeCleanup.Enabled, cfg.WorktreeCleanup.Enabled)
	cfg.WorktreeCleanup.InactiveAfterDays = cmp.Or(parsed.WorktreeCleanup.InactiveAfterDays, cfg.WorktreeCleanup.InactiveAfterDays)
	cfg.WorktreeCleanup.CleanSettled = cmp.Or(parsed.WorktreeCleanup.CleanSettled, cfg.WorktreeCleanup.CleanSettled)
	cfg.WorktreeCleanup.CleanMergedPR = cmp.Or(parsed.WorktreeCleanup.CleanMergedPR, cfg.WorktreeCleanup.CleanMergedPR)
	cfg.WorktreeCleanup.ProtectDirty = cmp.Or(parsed.WorktreeCleanup.ProtectDirty, cfg.WorktreeCleanup.ProtectDirty)
	if err := validateWorktreeCleanup(cfg.WorktreeCleanup); err != nil {
		return Config{}, err
	}
	if parsed.Compaction.AutoCompactTokens != 0 {
		cfg.Compaction.AutoCompactTokens = parsed.Compaction.AutoCompactTokens
	}
	cfg.Compaction.BackgroundCompactRatio = cmp.Or(parsed.Compaction.BackgroundCompactRatio, cfg.Compaction.BackgroundCompactRatio)
	if mode := IdleCompactionMode(strings.ToLower(strings.TrimSpace(string(parsed.Compaction.IdleMode)))); mode != "" {
		cfg.Compaction.IdleMode = mode
	}
	cfg.Compaction.IdleLeadSeconds = cmp.Or(parsed.Compaction.IdleLeadSeconds, cfg.Compaction.IdleLeadSeconds)
	if parsed.Compaction.HandoffTokenCap != 0 {
		cfg.Compaction.HandoffTokenCap = parsed.Compaction.HandoffTokenCap
	}
	if err := validateCompaction(cfg.Compaction); err != nil {
		return Config{}, err
	}
	cfg.TextGeneration = normalizeTextGeneration(parsed.TextGeneration)
	if err := validateTextGeneration(cfg.TextGeneration); err != nil {
		return Config{}, err
	}
	cfg.MCP = ExternalMCPConfig{
		BindAddress:        strings.TrimSpace(parsed.MCP.BindAddress),
		Port:               parsed.MCP.Port,
		AllowLocalWebhooks: parsed.MCP.AllowLocalWebhooks,
	}
	if err := validateExternalMCP(cfg.MCP); err != nil {
		return Config{}, err
	}
	cfg.GitHub = normalizeGitHubConfig(parsed.GitHub)
	if err := validateGitHubConfig(cfg.GitHub); err != nil {
		return Config{}, err
	}
	cfg.VCS = VCSConfig{
		FetchIntervalSeconds: clonePtr(parsed.VCS.FetchIntervalSeconds),
	}
	if err := validateVCS(cfg.VCS); err != nil {
		return Config{}, err
	}
	cfg.ProviderUpdates = parsed.ProviderUpdates
	if err := validateProviderUpdates(cfg.ProviderUpdates); err != nil {
		return Config{}, err
	}
	cfg.Server = ServerConfig{
		Host:               strings.TrimSpace(parsed.Server.Host),
		Port:               parsed.Server.Port,
		TLSCertFile:        strings.TrimSpace(parsed.Server.TLSCertFile),
		TLSKeyFile:         strings.TrimSpace(parsed.Server.TLSKeyFile),
		AllowedOrigins:     slices.Clone(parsed.Server.AllowedOrigins),
		TailscaleServe:     parsed.Server.TailscaleServe,
		TailscaleServePort: parsed.Server.TailscaleServePort,
	}
	cfg.Diagnostics = DiagnosticsConfig{
		PruneIntervalHours:           parsed.Diagnostics.PruneIntervalHours,
		OutboxRetentionHours:         parsed.Diagnostics.OutboxRetentionHours,
		ToolPayloadRetentionDays:     parsed.Diagnostics.ToolPayloadRetentionDays,
		OTLPEndpoint:                 strings.TrimSpace(parsed.Diagnostics.OTLPEndpoint),
		OTLPHeaders:                  maps.Clone(parsed.Diagnostics.OTLPHeaders),
		KeepAwake:                    clonePtr(parsed.Diagnostics.KeepAwake),
		TraceEnabled:                 clonePtr(parsed.Diagnostics.TraceEnabled),
		TraceMaxBytes:                parsed.Diagnostics.TraceMaxBytes,
		TraceMaxFiles:                parsed.Diagnostics.TraceMaxFiles,
		TraceBatchWindowMs:           parsed.Diagnostics.TraceBatchWindowMs,
		IncrementalVacuumBatchPages:  parsed.Diagnostics.IncrementalVacuumBatchPages,
		IncrementalVacuumMaxWALBytes: parsed.Diagnostics.IncrementalVacuumMaxWALBytes,
		IncrementalVacuumRestMs:      parsed.Diagnostics.IncrementalVacuumRestMs,
	}
	if len(parsed.PairingTokens) > 0 {
		cfg.PairingTokens = slices.Clone(parsed.PairingTokens)
	}
	if len(parsed.Peers) > 0 {
		cfg.Peers = make(map[string]PeerEnvironment, len(parsed.Peers))
		for name, peer := range parsed.Peers {
			peer.Name = cmp.Or(strings.TrimSpace(peer.Name), strings.TrimSpace(name))
			cfg.Peers[name] = peer
		}
	}
	if err := validateRemoteAndDiagnostics(cfg.Server, cfg.Diagnostics, cfg.PairingTokens, cfg.Peers); err != nil {
		return Config{}, err
	}
	cfg.Notifications.Enabled = cmp.Or(parsed.Notifications.Enabled, cfg.Notifications.Enabled)
	if method := NotificationMethod(strings.ToLower(strings.TrimSpace(string(parsed.Notifications.Method)))); method != "" {
		cfg.Notifications.Method = method
	}
	cfg.Notifications.OnlyWhenUnfocused = cmp.Or(parsed.Notifications.OnlyWhenUnfocused, cfg.Notifications.OnlyWhenUnfocused)
	cfg.Notifications.TmuxPassthrough = cmp.Or(parsed.Notifications.TmuxPassthrough, cfg.Notifications.TmuxPassthrough)
	cfg.Notifications.OnComplete = cmp.Or(parsed.Notifications.OnComplete, cfg.Notifications.OnComplete)
	cfg.Notifications.OnFailure = cmp.Or(parsed.Notifications.OnFailure, cfg.Notifications.OnFailure)
	cfg.Notifications.OnPrompt = cmp.Or(parsed.Notifications.OnPrompt, cfg.Notifications.OnPrompt)
	if err := validateNotifications(cfg.Notifications); err != nil {
		return Config{}, err
	}
	if len(parsed.MCPServers) > 0 {
		cfg.MCPServers = make(map[string]domain.MCPServerConfig, len(parsed.MCPServers))
		for rawName, server := range parsed.MCPServers {
			name, err := domain.ValidateMCPServerName(rawName)
			if err != nil {
				return Config{}, fmt.Errorf("invalid mcp_servers.%s: %w", rawName, err)
			}
			cfg.MCPServers[name] = server
		}
	}
	if len(parsed.DisabledSkills) > 0 {
		cfg.DisabledSkills = slices.Clone(parsed.DisabledSkills)
	}
	if len(parsed.Hooks) > 0 {
		cfg.Hooks = NormalizeHooks(parsed.Hooks)
		if err := ValidateHooks(ConfigFileName, cfg.Hooks); err != nil {
			return Config{}, err
		}
	}
	if len(parsed.PermissionRules) > 0 {
		cfg.PermissionRules = make([]domain.PermissionRule, len(parsed.PermissionRules))
		for i, rule := range parsed.PermissionRules {
			norm := rule.Normalized()
			if err := norm.Validate(); err != nil {
				return Config{}, fmt.Errorf("invalid permission_rules[%d]: %w", i, err)
			}
			cfg.PermissionRules[i] = norm
		}
	}
	cfg.Defaults.Provider = cmp.Or(parsed.Defaults.Provider, cfg.Defaults.Provider)
	explicitDefaultModel := strings.TrimSpace(parsed.Defaults.Model)
	cfg.Defaults.Model = cmp.Or(explicitDefaultModel, cfg.Defaults.Model)
	cfg.Defaults.FallbackProvider = domain.ProviderInstanceID(strings.TrimSpace(string(parsed.Defaults.FallbackProvider)))
	cfg.Defaults.FallbackModel = strings.TrimSpace(parsed.Defaults.FallbackModel)

	effort, err := domain.NormalizeEffort(parsed.Defaults.Effort)
	if err != nil {
		return Config{}, fmt.Errorf("invalid defaults.effort: %w", err)
	}
	cfg.Defaults.Effort = cmp.Or(effort, cfg.Defaults.Effort)
	cfg.Defaults.FastMode = parsed.Defaults.FastMode
	if behavior := strings.TrimSpace(parsed.Defaults.FollowUpBehavior); behavior != "" {
		if !ValidFollowUpBehavior(behavior) {
			return Config{}, fmt.Errorf("invalid defaults.follow_up_behavior %q", behavior)
		}
		cfg.Defaults.FollowUpBehavior = behavior
	}
	if parsed.Defaults.RuntimeMode != "" {
		if !domain.ValidRuntimeMode(parsed.Defaults.RuntimeMode) {
			return Config{}, fmt.Errorf("invalid defaults.runtime_mode %q", parsed.Defaults.RuntimeMode)
		}
		cfg.Defaults.RuntimeMode = parsed.Defaults.RuntimeMode
	}
	if parsed.Defaults.InteractionMode != "" {
		if !domain.ValidInteractionMode(parsed.Defaults.InteractionMode) {
			return Config{}, fmt.Errorf("invalid defaults.interaction_mode %q", parsed.Defaults.InteractionMode)
		}
		cfg.Defaults.InteractionMode = parsed.Defaults.InteractionMode
	}
	cfg.Defaults.UseWorktree = parsed.Defaults.UseWorktree
	cfg.Defaults.AutoCheckpoint = cmp.Or(parsed.Defaults.AutoCheckpoint, cfg.Defaults.AutoCheckpoint)
	cfg.Defaults.UsageLimitRetry = cmp.Or(parsed.Defaults.UsageLimitRetry, cfg.Defaults.UsageLimitRetry)
	if rawTheme := strings.TrimSpace(parsed.Defaults.Theme); rawTheme != "" {
		theme := strings.ToLower(rawTheme)
		if !ValidTheme(theme) {
			return Config{}, fmt.Errorf("invalid defaults.theme %q (expected auto, dark, or light)", rawTheme)
		}
		cfg.Defaults.Theme = theme
	}
	cfg.TUI = normalizeTUI(parsed.TUI)
	if err := validateTUI(cfg.TUI); err != nil {
		return Config{}, err
	}

	for id, preset := range localProviderPresets() {
		override, configured := parsed.Providers[id]
		if !configured && parsed.Defaults.Provider != id {
			continue
		}
		if override.Driver == "" || override.Driver == preset.Driver && override.Command == "" {
			cfg.Providers[id] = preset
		}
	}
	for id, inst := range parsed.Providers {
		inst.HiddenModels = normalizeStringList(inst.HiddenModels)
		inst.ModelOrder = normalizeStringList(inst.ModelOrder)
		if existing, ok := cfg.Providers[id]; ok {
			merged := mergeProviderConfig(existing, inst)
			if err := validateProviderInstance(id, merged); err != nil {
				return Config{}, err
			}
			cfg.Providers[id] = merged
			continue
		}
		if err := validateProviderInstance(id, inst); err != nil {
			return Config{}, err
		}
		inst.DisplayName = cmp.Or(inst.DisplayName, string(id))
		cfg.Providers[id] = inst
	}

	if parsed.Defaults.Provider != "" {
		prov, ok := cfg.Providers[cfg.Defaults.Provider]
		if !ok {
			return Config{}, fmt.Errorf("invalid defaults.provider %q: not configured under [providers]", cfg.Defaults.Provider)
		}
		if !prov.IsEnabled() {
			return Config{}, fmt.Errorf("invalid defaults.provider %q: provider is disabled", cfg.Defaults.Provider)
		}
	} else if prov, ok := cfg.Providers[cfg.Defaults.Provider]; !ok || !prov.IsEnabled() {
		cfg.Defaults.Provider = FallbackEnabledProvider(cfg.Providers)
	}

	if explicitDefaultModel == "" {
		if prov, ok := cfg.Providers[cfg.Defaults.Provider]; ok {
			cfg.Defaults.Model = strings.TrimSpace(prov.DefaultModel)
		} else {
			cfg.Defaults.Model = ""
		}
	}

	return policy.Apply(cfg), nil
}

func FallbackEnabledProvider(providers map[domain.ProviderInstanceID]ProviderInstanceConfig) domain.ProviderInstanceID {
	for _, preferred := range []domain.ProviderInstanceID{
		domain.DefaultInstanceIDForDriver(domain.DriverClaude),
		domain.DefaultInstanceIDForDriver(domain.DriverCodex),
	} {
		if prov, ok := providers[preferred]; ok && prov.IsEnabled() {
			return preferred
		}
	}
	ids := make([]domain.ProviderInstanceID, 0, len(providers))
	for id, prov := range providers {
		if prov.IsEnabled() {
			ids = append(ids, id)
		}
	}
	slices.Sort(ids)
	if len(ids) > 0 {
		return ids[0]
	}
	return ""
}

func normalizeStringList(items []string) []string {
	if len(items) == 0 {
		return nil
	}
	out := make([]string, 0, len(items))
	seen := make(map[string]struct{}, len(items))
	for _, raw := range items {
		item := strings.TrimSpace(raw)
		if item == "" {
			continue
		}
		if _, dup := seen[item]; dup {
			continue
		}
		seen[item] = struct{}{}
		out = append(out, item)
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func mergeProviderConfig(base, override ProviderInstanceConfig) ProviderInstanceConfig {
	merged := ProviderInstanceConfig{
		Driver:          cmp.Or(override.Driver, base.Driver),
		DisplayName:     cmp.Or(override.DisplayName, base.DisplayName),
		Enabled:         cmp.Or(override.Enabled, base.Enabled),
		Command:         cmp.Or(override.Command, base.Command),
		Args:            base.Args,
		Env:             base.Env,
		SecretEnv:       base.SecretEnv,
		ConfigDir:       cmp.Or(strings.TrimSpace(override.ConfigDir), strings.TrimSpace(base.ConfigDir)),
		ShadowHome:      cmp.Or(strings.TrimSpace(override.ShadowHome), strings.TrimSpace(base.ShadowHome)),
		DefaultModel:    cmp.Or(override.DefaultModel, base.DefaultModel),
		Models:          base.Models,
		HiddenModels:    base.HiddenModels,
		ModelOrder:      base.ModelOrder,
		Workdir:         cmp.Or(override.Workdir, base.Workdir),
		AuthMethod:      cmp.Or(override.AuthMethod, base.AuthMethod),
		RegistryVersion: cmp.Or(override.RegistryVersion, base.RegistryVersion),
		UpgradeCommand:  slices.Clone(base.UpgradeCommand),
	}
	if len(override.UpgradeCommand) > 0 {
		merged.UpgradeCommand = slices.Clone(override.UpgradeCommand)
	}
	if len(override.Args) > 0 {
		merged.Args = override.Args
	}
	if len(override.Models) > 0 {
		merged.Models = override.Models
	}
	if len(override.HiddenModels) > 0 {
		merged.HiddenModels = override.HiddenModels
	}
	if len(override.ModelOrder) > 0 {
		merged.ModelOrder = override.ModelOrder
	}
	if len(override.Env) > 0 {
		merged.Env = maps.Clone(base.Env)
		if merged.Env == nil {
			merged.Env = make(map[string]string, len(override.Env))
		}
		maps.Copy(merged.Env, override.Env)
	}
	if len(override.SecretEnv) > 0 {
		merged.SecretEnv = maps.Clone(base.SecretEnv)
		if merged.SecretEnv == nil {
			merged.SecretEnv = make(map[string]domain.SecretRef, len(override.SecretEnv))
		}
		maps.Copy(merged.SecretEnv, override.SecretEnv)
	}
	return merged
}

func validateProviderInstance(id domain.ProviderInstanceID, inst ProviderInstanceConfig) error {
	if inst.Driver == "" {
		return fmt.Errorf("provider %q missing required driver field", id)
	}
	if !ValidDriver(inst.Driver) {
		return fmt.Errorf("provider %q has unsupported driver %q", id, inst.Driver)
	}
	if inst.Driver.SpeaksACP() && strings.TrimSpace(inst.Command) == "" {
		return fmt.Errorf("%s provider %q requires a non-empty command", inst.Driver, id)
	}
	if strings.TrimSpace(inst.ShadowHome) != "" && inst.Driver != domain.DriverCodex {
		return fmt.Errorf("provider %q: shadow_home is only supported for codex providers", id)
	}
	for k, ref := range inst.SecretEnv {
		if strings.TrimSpace(k) == "" {
			return fmt.Errorf("provider %q: secret_env key must not be empty", id)
		}
		rawRef := strings.TrimSpace(string(ref))
		if rawRef == "" {
			return fmt.Errorf("provider %q: secret_env.%s reference must not be empty", id, k)
		}
		if !strings.HasPrefix(rawRef, "sec_") && !strings.HasPrefix(rawRef, "op://") {
			return fmt.Errorf("provider %q: secret_env.%s must be a secret store reference (sec_...) or 1Password reference (op://...)", id, k)
		}
	}
	return nil
}

func validateSettlement(s SettlementConfig) error {
	maxDays := float64(math.MaxInt64) / float64(24*time.Hour)
	if s.AfterDays != nil && (*s.AfterDays <= 0 || *s.AfterDays > maxDays || math.IsNaN(*s.AfterDays) || math.IsInf(*s.AfterDays, 0)) {
		return fmt.Errorf("invalid settlement.after_days %v: expected a positive number of days", *s.AfterDays)
	}
	return nil
}

func validateWorktreeCleanup(w WorktreeCleanupConfig) error {
	maxDays := float64(math.MaxInt64) / float64(24*time.Hour)
	if w.InactiveAfterDays != nil && (*w.InactiveAfterDays <= 0 || *w.InactiveAfterDays > maxDays || math.IsNaN(*w.InactiveAfterDays) || math.IsInf(*w.InactiveAfterDays, 0)) {
		return fmt.Errorf("invalid worktree_cleanup.inactive_after_days %v: expected a positive number of days", *w.InactiveAfterDays)
	}
	return nil
}

func validateVCS(v VCSConfig) error {
	if v.FetchIntervalSeconds != nil && *v.FetchIntervalSeconds < 0 {
		return fmt.Errorf("invalid vcs.fetch_interval_seconds %d: expected >= 0", *v.FetchIntervalSeconds)
	}
	return nil
}

func normalizeTextGeneration(t TextGenerationConfig) TextGenerationConfig {
	return TextGenerationConfig{
		Provider:  t.NormalizedProvider(),
		BaseURL:   strings.TrimSpace(t.BaseURL),
		APIKeyEnv: strings.TrimSpace(t.APIKeyEnv),
		APIKeyRef: domain.SecretRef(strings.TrimSpace(string(t.APIKeyRef))),
		Model:     strings.TrimSpace(t.Model),
		Models: TextGenerationModelsConfig{
			Default:     strings.TrimSpace(t.Models.Default),
			ThreadTitle: strings.TrimSpace(t.Models.ThreadTitle),
			PRGuide:     strings.TrimSpace(t.Models.PRGuide),
			Commit:      strings.TrimSpace(t.Models.Commit),
			Branch:      strings.TrimSpace(t.Models.Branch),
			PRCopy:      strings.TrimSpace(t.Models.PRCopy),
		},
	}
}

func validateTextGeneration(t TextGenerationConfig) error {
	p := t.NormalizedProvider()
	if !ValidTextGenerationProvider(p) {
		return fmt.Errorf("invalid text_generation.provider %q", t.Provider)
	}
	baseURL := strings.TrimSpace(t.BaseURL)
	if p == TextGenProviderOpenAICompatible && baseURL == "" {
		return fmt.Errorf("text_generation.base_url is required for %s provider", TextGenProviderOpenAICompatible)
	}
	if baseURL != "" {
		u, err := url.Parse(baseURL)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return fmt.Errorf("invalid text_generation.base_url %q: expected http or https URL", t.BaseURL)
		}
	}
	return nil
}

func validateRemoteAndDiagnostics(srv ServerConfig, diag DiagnosticsConfig, tokens []PairingToken, peers map[string]PeerEnvironment) error {
	if srv.Port < 0 || srv.Port > 65535 {
		return fmt.Errorf("invalid server.port %d: expected 0..65535", srv.Port)
	}
	if srv.TailscaleServePort < 0 || srv.TailscaleServePort > 65535 {
		return fmt.Errorf("invalid server.tailscale_serve_port %d: expected 0..65535", srv.TailscaleServePort)
	}
	if (srv.TLSCertFile == "") != (srv.TLSKeyFile == "") {
		return fmt.Errorf("server.tls_cert_file and server.tls_key_file must both be set")
	}
	if diag.PruneIntervalHours < 0 {
		return fmt.Errorf("invalid diagnostics.prune_interval_hours %d", diag.PruneIntervalHours)
	}
	if diag.OutboxRetentionHours < 0 {
		return fmt.Errorf("invalid diagnostics.outbox_retention_hours %d", diag.OutboxRetentionHours)
	}
	if diag.ToolPayloadRetentionDays < 0 {
		return fmt.Errorf("invalid diagnostics.tool_payload_retention_days %d", diag.ToolPayloadRetentionDays)
	}
	if diag.TraceMaxBytes < 0 {
		return fmt.Errorf("invalid diagnostics.trace_max_bytes %d", diag.TraceMaxBytes)
	}
	if diag.TraceMaxFiles < 0 {
		return fmt.Errorf("invalid diagnostics.trace_max_files %d", diag.TraceMaxFiles)
	}
	if diag.TraceBatchWindowMs < 0 {
		return fmt.Errorf("invalid diagnostics.trace_batch_window_ms %d", diag.TraceBatchWindowMs)
	}
	if diag.IncrementalVacuumBatchPages < 0 {
		return fmt.Errorf("invalid diagnostics.incremental_vacuum_batch_pages %d", diag.IncrementalVacuumBatchPages)
	}
	if diag.IncrementalVacuumMaxWALBytes < 0 {
		return fmt.Errorf("invalid diagnostics.incremental_vacuum_max_wal_bytes %d", diag.IncrementalVacuumMaxWALBytes)
	}
	if diag.IncrementalVacuumRestMs < 0 {
		return fmt.Errorf("invalid diagnostics.incremental_vacuum_rest_ms %d", diag.IncrementalVacuumRestMs)
	}
	for _, tok := range tokens {
		if strings.TrimSpace(tok.ID) == "" || strings.TrimSpace(tok.TokenHash) == "" {
			return fmt.Errorf("pairing token requires non-empty id and token_hash")
		}
		if !ValidPairingScope(tok.Scope) {
			return fmt.Errorf("pairing token %q has invalid scope %q", tok.ID, tok.Scope)
		}
	}
	for name, peer := range peers {
		if strings.TrimSpace(name) == "" {
			return fmt.Errorf("peer environment name must not be empty")
		}
		sshTarget := strings.TrimSpace(peer.SSHTarget)
		if sshTarget != "" {
			if strings.HasPrefix(sshTarget, "-") || strings.ContainsAny(sshTarget, " \t\r\n") {
				return fmt.Errorf("peer %q has invalid ssh_target %q", name, peer.SSHTarget)
			}
			if binURL := strings.TrimSpace(peer.BinaryURL); binURL != "" {
				u, err := url.Parse(binURL)
				if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
					return fmt.Errorf("peer %q has invalid binary_url %q: expected http or https URL", name, peer.BinaryURL)
				}
			}
		} else if strings.TrimSpace(peer.URL) == "" {
			return fmt.Errorf("peer %q requires a url or ssh_target", name)
		}
		if peer.Scope != "" && !ValidPairingScope(peer.Scope) {
			return fmt.Errorf("peer %q has invalid scope %q", name, peer.Scope)
		}
	}
	return nil
}

func validateNotifications(n NotificationsConfig) error {
	if n.Method != "" && !ValidNotificationMethod(n.Method) {
		return fmt.Errorf("invalid notifications.method %q: expected auto, osc9, osc777, bel, or off", n.Method)
	}
	return nil
}

func validateCompaction(c CompactionConfig) error {
	if c.AutoCompactTokens != 0 && (c.AutoCompactTokens < MinAutoCompactTokens || c.AutoCompactTokens > MaxAutoCompactTokens) {
		return fmt.Errorf("invalid compaction.auto_compact_tokens %d: expected %d..%d", c.AutoCompactTokens, MinAutoCompactTokens, MaxAutoCompactTokens)
	}
	if c.BackgroundCompactRatio != nil && (math.IsNaN(*c.BackgroundCompactRatio) || math.IsInf(*c.BackgroundCompactRatio, 0) || *c.BackgroundCompactRatio <= 0 || *c.BackgroundCompactRatio > 1) {
		return fmt.Errorf("invalid compaction.background_compact_ratio %v: expected (0, 1]", *c.BackgroundCompactRatio)
	}
	if c.IdleMode != "" && !ValidIdleCompactionMode(c.IdleMode) {
		return fmt.Errorf("invalid compaction.idle_mode %q: expected before_cache_expiry, on_return, or never", c.IdleMode)
	}
	if c.IdleLeadSeconds != nil && *c.IdleLeadSeconds <= 0 {
		return fmt.Errorf("invalid compaction.idle_lead_seconds %d: expected positive integer", *c.IdleLeadSeconds)
	}
	if c.HandoffTokenCap != 0 && (c.HandoffTokenCap < MinHandoffTokenCap || c.HandoffTokenCap > MaxHandoffTokenCap) {
		return fmt.Errorf("invalid compaction.handoff_token_cap %d: expected %d..%d", c.HandoffTokenCap, MinHandoffTokenCap, MaxHandoffTokenCap)
	}
	return nil
}

func normalizeTUI(t TUIConfig) TUIConfig {
	out := TUIConfig{
		LeaderKey:          NormalizeKeyToken(t.LeaderKey),
		SendShortcut:       strings.ToLower(strings.TrimSpace(t.SendShortcut)),
		ToolCallVisibility: strings.ToLower(strings.TrimSpace(t.ToolCallVisibility)),
		HiddenTags:         domain.SanitizeStoredThreadTags(t.HiddenTags),
	}
	if len(t.Keybindings) > 0 {
		out.Keybindings = make([]KeybindingRule, len(t.Keybindings))
		for i, rule := range t.Keybindings {
			out.Keybindings[i] = KeybindingRule{
				Key:     strings.TrimSpace(rule.Key),
				Command: strings.TrimSpace(rule.Command),
				When:    strings.TrimSpace(rule.When),
				Unbind:  rule.Unbind,
			}
		}
	}
	return out
}

func validateTUI(t TUIConfig) error {
	if leader := strings.TrimSpace(t.LeaderKey); leader != "" && !ValidLeaderKey(leader) {
		return fmt.Errorf("invalid tui.leader_key %q", t.LeaderKey)
	}
	if shortcut := strings.ToLower(strings.TrimSpace(t.SendShortcut)); shortcut != "" && !ValidSendShortcut(shortcut) {
		return fmt.Errorf("invalid tui.send_shortcut %q (expected enter or ctrl+enter)", t.SendShortcut)
	}
	if vis := strings.ToLower(strings.TrimSpace(t.ToolCallVisibility)); vis != "" && !ValidToolCallVisibility(vis) {
		return fmt.Errorf("invalid tui.tool_call_visibility %q (expected show_all, hide_successful, hide_all, or zen)", t.ToolCallVisibility)
	}
	return nil
}

func ValidateGitHubAccountName(raw string) error {
	name := strings.TrimSpace(raw)
	if name == "" {
		return errors.New("GitHub account name must not be empty")
	}
	if strings.HasPrefix(name, "-") || strings.ContainsAny(name, " \t\r\n\x00/\\") {
		return fmt.Errorf("invalid GitHub account name %q", raw)
	}
	return nil
}

func normalizeGitHubAccountMap(src map[string]string) map[string]string {
	if len(src) == 0 {
		return nil
	}
	out := make(map[string]string, len(src))
	for k, v := range src {
		out[strings.TrimSpace(k)] = strings.TrimSpace(v)
	}
	return out
}

func normalizeGitHubConfig(g GitHubConfig) GitHubConfig {
	return GitHubConfig{
		Accounts: GitHubAccountsConfig{
			Hosts:  normalizeGitHubAccountMap(g.Accounts.Hosts),
			Owners: normalizeGitHubAccountMap(g.Accounts.Owners),
			Repos:  normalizeGitHubAccountMap(g.Accounts.Repos),
		},
	}
}

func validateGitHubConfig(g GitHubConfig) error {
	checkMap := func(section string, entries map[string]string, validateKey func(string) error) error {
		seen := make(map[string]string, len(entries))
		for rawKey, rawAccount := range entries {
			key := strings.TrimSpace(rawKey)
			if err := validateKey(key); err != nil {
				return fmt.Errorf("invalid github.accounts.%s key %q: %w", section, rawKey, err)
			}
			lower := strings.ToLower(key)
			if prev, dup := seen[lower]; dup {
				return fmt.Errorf("duplicate github.accounts.%s entry %q conflicts with %q", section, rawKey, prev)
			}
			seen[lower] = rawKey
			if err := ValidateGitHubAccountName(rawAccount); err != nil {
				return fmt.Errorf("invalid github.accounts.%s[%q]: %w", section, rawKey, err)
			}
		}
		return nil
	}
	isValidSegment := func(seg string) bool {
		return seg != "" && !strings.HasPrefix(seg, "-") && !strings.ContainsAny(seg, " \t\r\n\x00/\\?#@")
	}
	if err := checkMap("hosts", g.Accounts.Hosts, func(key string) error {
		if !isValidSegment(key) {
			return errors.New("expected a GitHub hostname")
		}
		return nil
	}); err != nil {
		return err
	}
	if err := checkMap("owners", g.Accounts.Owners, func(key string) error {
		parts := strings.Split(key, "/")
		if len(parts) < 1 || len(parts) > 2 {
			return errors.New("expected owner or host/owner")
		}
		for _, part := range parts {
			if !isValidSegment(part) {
				return errors.New("expected owner or host/owner")
			}
		}
		return nil
	}); err != nil {
		return err
	}
	return checkMap("repos", g.Accounts.Repos, func(key string) error {
		parts := strings.Split(key, "/")
		if len(parts) < 2 || len(parts) > 3 {
			return errors.New("expected owner/repo or host/owner/repo")
		}
		for _, part := range parts {
			if !isValidSegment(part) {
				return errors.New("expected owner/repo or host/owner/repo")
			}
		}
		return nil
	})
}

func Validate(cfg Config) error {
	if err := validateSettlement(cfg.Settlement); err != nil {
		return err
	}
	if err := validateWorktreeCleanup(cfg.WorktreeCleanup); err != nil {
		return err
	}
	if err := validateCompaction(cfg.Compaction); err != nil {
		return err
	}
	if err := validateTextGeneration(cfg.TextGeneration); err != nil {
		return err
	}
	if err := validateExternalMCP(cfg.MCP); err != nil {
		return err
	}
	if err := validateGitHubConfig(cfg.GitHub); err != nil {
		return err
	}
	if err := validateRemoteAndDiagnostics(cfg.Server, cfg.Diagnostics, cfg.PairingTokens, cfg.Peers); err != nil {
		return err
	}
	if err := validateNotifications(cfg.Notifications); err != nil {
		return err
	}
	if err := validateTUI(cfg.TUI); err != nil {
		return err
	}
	if _, err := domain.NormalizeEffort(cfg.Defaults.Effort); err != nil {
		return fmt.Errorf("invalid defaults.effort: %w", err)
	}
	if behavior := strings.TrimSpace(cfg.Defaults.FollowUpBehavior); behavior != "" && !ValidFollowUpBehavior(behavior) {
		return fmt.Errorf("invalid defaults.follow_up_behavior %q", behavior)
	}
	if cfg.Defaults.RuntimeMode != "" && !domain.ValidRuntimeMode(cfg.Defaults.RuntimeMode) {
		return fmt.Errorf("invalid defaults.runtime_mode %q", cfg.Defaults.RuntimeMode)
	}
	if cfg.Defaults.InteractionMode != "" && !domain.ValidInteractionMode(cfg.Defaults.InteractionMode) {
		return fmt.Errorf("invalid defaults.interaction_mode %q", cfg.Defaults.InteractionMode)
	}
	if rawTheme := strings.TrimSpace(cfg.Defaults.Theme); rawTheme != "" && !ValidTheme(strings.ToLower(rawTheme)) {
		return fmt.Errorf("invalid defaults.theme %q (expected auto, dark, or light)", rawTheme)
	}
	for id, inst := range cfg.Providers {
		if err := validateProviderInstance(id, inst); err != nil {
			return err
		}
	}
	if cfg.Defaults.Provider != "" && len(cfg.Providers) > 0 {
		prov, ok := cfg.Providers[cfg.Defaults.Provider]
		if !ok {
			return fmt.Errorf("invalid defaults.provider %q: not configured under [providers]", cfg.Defaults.Provider)
		}
		if !prov.IsEnabled() {
			return fmt.Errorf("invalid defaults.provider %q: provider is disabled", cfg.Defaults.Provider)
		}
	}
	for rawName := range cfg.MCPServers {
		if _, err := domain.ValidateMCPServerName(rawName); err != nil {
			return fmt.Errorf("invalid mcp_servers.%s: %w", rawName, err)
		}
	}
	if err := ValidateHooks(ConfigFileName, cfg.Hooks); err != nil {
		return err
	}
	for i, rule := range cfg.PermissionRules {
		if err := rule.Validate(); err != nil {
			return fmt.Errorf("invalid permission_rules[%d]: %w", i, err)
		}
	}
	return nil
}

func (c Config) HasExplicitDefaultProvider() bool {
	if c.Explicit.Tracked {
		return c.Explicit.Provider
	}
	builtin := DefaultConfig(c.HomeDir)
	return c.Defaults.Provider != "" && c.Defaults.Provider != builtin.Defaults.Provider
}

func (c Config) HasExplicitDefaultModel() bool {
	if c.Explicit.Tracked {
		return c.Explicit.Model
	}
	builtin := DefaultConfig(c.HomeDir)
	return c.Defaults.Model != "" && c.Defaults.Model != builtin.Defaults.Model
}

func (c Config) HasExplicitUseWorktree() bool {
	return globalHasExplicitUseWorktree(c)
}

func (c Config) HasExplicitStartFromOrigin() bool {
	return globalHasExplicitStartFromOrigin(c)
}

type TOMLDefaultsConfig struct {
	Provider         domain.ProviderInstanceID `toml:"provider,omitempty"`
	Model            string                    `toml:"model,omitempty"`
	FallbackProvider domain.ProviderInstanceID `toml:"fallback_provider,omitempty"`
	FallbackModel    string                    `toml:"fallback_model,omitempty"`
	Effort           string                    `toml:"effort,omitempty"`
	FastMode         bool                      `toml:"fast_mode,omitempty"`
	FollowUpBehavior string                    `toml:"follow_up_behavior,omitempty"`
	RuntimeMode      domain.RuntimeMode        `toml:"runtime_mode"`
	InteractionMode  domain.InteractionMode    `toml:"interaction_mode"`
	UseWorktree      *bool                     `toml:"use_worktree,omitempty"`
	AutoCheckpoint   *bool                     `toml:"auto_checkpoint,omitempty"`
	UsageLimitRetry  *bool                     `toml:"usage_limit_retry,omitempty"`
	Theme            string                    `toml:"theme,omitempty"`
}

type TOMLConfig struct {
	DBPath                      string                                               `toml:"db_path,omitempty"`
	EnvironmentID               domain.EnvironmentID                                 `toml:"environment_id,omitempty"`
	EnvironmentLabel            string                                               `toml:"environment_label,omitempty"`
	CustomInstructions          string                                               `toml:"custom_instructions,omitempty"`
	NewWorktreesStartFromOrigin *bool                                                `toml:"new_worktrees_start_from_origin,omitempty"`
	Settlement                  SettlementConfig                                     `toml:"settlement"`
	WorktreeCleanup             WorktreeCleanupConfig                                `toml:"worktree_cleanup"`
	Compaction                  CompactionConfig                                     `toml:"compaction,omitempty"`
	Server                      ServerConfig                                         `toml:"server,omitempty"`
	Diagnostics                 DiagnosticsConfig                                    `toml:"diagnostics,omitempty"`
	PairingTokens               []PairingToken                                       `toml:"pairing_tokens,omitempty"`
	Peers                       map[string]PeerEnvironment                           `toml:"peers,omitempty"`
	Notifications               NotificationsConfig                                  `toml:"notifications"`
	Defaults                    TOMLDefaultsConfig                                   `toml:"defaults"`
	TUI                         TUIConfig                                            `toml:"tui,omitempty"`
	TextGeneration              TextGenerationConfig                                 `toml:"text_generation,omitempty"`
	MCP                         ExternalMCPConfig                                    `toml:"mcp,omitempty"`
	GitHub                      GitHubConfig                                         `toml:"github,omitempty"`
	VCS                         VCSConfig                                            `toml:"vcs,omitempty"`
	Providers                   map[domain.ProviderInstanceID]ProviderInstanceConfig `toml:"providers"`
	MCPServers                  map[string]domain.MCPServerConfig                    `toml:"mcp_servers,omitempty"`
	DisabledSkills              []string                                             `toml:"disabled_skills,omitempty"`
	Hooks                       []HookConfig                                         `toml:"hooks,omitempty"`
	PermissionRules             []domain.PermissionRule                              `toml:"permission_rules,omitempty"`
}

func (c Config) ForTOMLEncode() TOMLConfig {
	out := c
	if !out.HasExplicitDefaultProvider() {
		out.Defaults.Provider = ""
	}
	if !out.HasExplicitDefaultModel() {
		out.Defaults.Model = ""
	}
	var startFromOrigin *bool
	if out.HasExplicitStartFromOrigin() {
		v := out.NewWorktreesStartFromOrigin
		startFromOrigin = &v
	}
	var useWorktree *bool
	if out.HasExplicitUseWorktree() {
		v := out.Defaults.UseWorktree
		useWorktree = &v
	}
	return TOMLConfig{
		DBPath:                      out.DBPath,
		EnvironmentID:               out.EnvironmentID,
		EnvironmentLabel:            out.EnvironmentLabel,
		CustomInstructions:          out.CustomInstructions,
		NewWorktreesStartFromOrigin: startFromOrigin,
		Settlement:                  out.Settlement,
		WorktreeCleanup:             out.WorktreeCleanup,
		Compaction:                  out.Compaction,
		Server:                      out.Server,
		Diagnostics:                 out.Diagnostics,
		PairingTokens:               out.PairingTokens,
		Peers:                       out.Peers,
		Notifications:               out.Notifications,
		Defaults: TOMLDefaultsConfig{
			Provider:         out.Defaults.Provider,
			Model:            out.Defaults.Model,
			FallbackProvider: out.Defaults.FallbackProvider,
			FallbackModel:    out.Defaults.FallbackModel,
			Effort:           out.Defaults.Effort,
			FastMode:         out.Defaults.FastMode,
			FollowUpBehavior: out.Defaults.FollowUpBehavior,
			RuntimeMode:      out.Defaults.RuntimeMode,
			InteractionMode:  out.Defaults.InteractionMode,
			UseWorktree:      useWorktree,
			AutoCheckpoint:   out.Defaults.AutoCheckpoint,
			UsageLimitRetry:  out.Defaults.UsageLimitRetry,
			Theme:            out.Defaults.Theme,
		},
		TUI:             out.TUI,
		TextGeneration:  out.TextGeneration,
		MCP:             out.MCP,
		GitHub:          out.GitHub,
		VCS:             out.VCS,
		Providers:       out.Providers,
		MCPServers:      out.MCPServers,
		DisabledSkills:  out.DisabledSkills,
		Hooks:           out.Hooks,
		PermissionRules: out.PermissionRules,
	}
}

func Encode(cfg Config) ([]byte, error) {
	var buf bytes.Buffer
	if err := toml.NewEncoder(&buf).Encode(cfg.ForTOMLEncode()); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func Save(cfg Config) (retErr error) {
	sysPolicy, err := LoadManagedPolicy()
	if err != nil {
		return err
	}
	activePolicy := sysPolicy
	if !activePolicy.Active && cfg.ManagedPolicy.Active {
		activePolicy = cfg.ManagedPolicy
	}
	if err := activePolicy.ValidateConfigWrite(cfg); err != nil {
		return err
	}
	if err := Validate(cfg); err != nil {
		return err
	}
	if cfg.HomeDir == "" {
		homeDir, err := ResolveHomeDir()
		if err != nil {
			return err
		}
		cfg.HomeDir = homeDir
	}
	if err := os.MkdirAll(cfg.HomeDir, 0o700); err != nil {
		return fmt.Errorf("create config dir %s: %w", cfg.HomeDir, err)
	}
	path := ConfigPath(cfg.HomeDir)
	f, err := os.CreateTemp(cfg.HomeDir, atomicTempPattern(ConfigFileName))
	if err != nil {
		return fmt.Errorf("open temp config in %s: %w", cfg.HomeDir, err)
	}
	tmp := f.Name()
	defer func() {
		if retErr != nil {
			_ = f.Close()
			_ = os.Remove(tmp)
		}
	}()
	if err := f.Chmod(0o600); err != nil {
		return fmt.Errorf("chmod temp config %s: %w", tmp, err)
	}
	if err := toml.NewEncoder(f).Encode(cfg.ForTOMLEncode()); err != nil {
		return fmt.Errorf("encode config %s: %w", path, err)
	}
	if err := f.Sync(); err != nil {
		return fmt.Errorf("sync temp config %s: %w", tmp, err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("close temp config %s: %w", tmp, err)
	}
	if err := os.Rename(tmp, path); err != nil {
		return fmt.Errorf("commit config %s: %w", path, err)
	}
	for rawName := range cfg.MCPServers {
		if _, err := domain.ValidateMCPServerName(rawName); err != nil {
			return fmt.Errorf("invalid mcp_servers.%s: %w", rawName, err)
		}
	}
	return nil
}

func HashBytes(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func Hash(cfg Config) (string, error) {
	encoded, err := Encode(cfg)
	if err != nil {
		return "", err
	}
	return HashBytes(encoded), nil
}

func LoadEditable(homeDir string, fallback Config) (Config, string, error) {
	path := ConfigPath(homeDir)
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		h, hashErr := Hash(fallback)
		if hashErr != nil {
			return Config{}, "", hashErr
		}
		return fallback.Clone(), "missing:" + h, nil
	}
	if err != nil {
		return Config{}, "", err
	}
	cfg, err := LoadFromDir(homeDir)
	if err != nil {
		return Config{}, "", err
	}
	var rawMeta struct {
		EnvironmentID domain.EnvironmentID `toml:"environment_id"`
	}
	if _, err := toml.Decode(string(raw), &rawMeta); err == nil && rawMeta.EnvironmentID == "" && fallback.EnvironmentID != "" {
		cfg.EnvironmentID = fallback.EnvironmentID
	}
	return cfg, "file:" + HashBytes(raw), nil
}

func WithLock(homeDir string, fn func(resolvedHome string) error) error {
	if homeDir == "" {
		resolved, err := ResolveHomeDir()
		if err != nil {
			return err
		}
		homeDir = resolved
	}
	runDir := filepath.Join(homeDir, RunDirName)
	if err := os.MkdirAll(runDir, 0o700); err != nil {
		return fmt.Errorf("create config lock dir %s: %w", runDir, err)
	}
	lock := flock.New(filepath.Join(runDir, "config.lock"))
	if err := lock.Lock(); err != nil {
		return fmt.Errorf("lock config: %w", err)
	}
	defer func() { _ = lock.Unlock() }()
	return fn(homeDir)
}

func Update(homeDir string, fn func(*Config) error) (Config, error) {
	var saved Config
	err := WithLock(homeDir, func(dir string) error {
		cfg, err := LoadFromDir(dir)
		if err != nil {
			return err
		}
		prevProvider := cfg.Defaults.Provider
		prevModel := cfg.Defaults.Model
		prevUseWorktree := cfg.Defaults.UseWorktree
		prevStartFromOrigin := cfg.NewWorktreesStartFromOrigin
		if err := fn(&cfg); err != nil {
			return err
		}
		if cfg.Defaults.Provider != prevProvider {
			cfg.Explicit.Provider = cfg.Defaults.Provider != ""
		}
		if cfg.Defaults.Model != prevModel {
			cfg.Explicit.Model = cfg.Defaults.Model != ""
		}
		if cfg.Defaults.UseWorktree != prevUseWorktree {
			cfg.Explicit.UseWorktree = true
		}
		if cfg.NewWorktreesStartFromOrigin != prevStartFromOrigin {
			cfg.Explicit.StartFromOrigin = true
		}
		if err := Save(cfg); err != nil {
			return err
		}
		saved, err = LoadFromDir(dir)
		return err
	})
	return saved, err
}

func Init(homeDir string, force bool) (Config, error) {
	var saved Config
	err := WithLock(homeDir, func(dir string) error {
		path := ConfigPath(dir)
		if !force {
			if _, err := os.Stat(path); err == nil {
				return fmt.Errorf("%w: config file %s already exists (use --force to overwrite)", os.ErrExist, path)
			} else if !errors.Is(err, os.ErrNotExist) {
				return err
			}
		}
		policy, err := LoadManagedPolicy()
		if err != nil {
			return err
		}
		cfg := DefaultConfig(dir)
		cfg.Explicit = GlobalExplicit{Tracked: true}
		cfg = policy.Apply(cfg)
		if err := Save(cfg); err != nil {
			return err
		}
		saved = cfg
		return nil
	})
	return saved, err
}

func (c Config) EffectiveDBPath() string {
	if c.DBPath != "" {
		return c.DBPath
	}
	return filepath.Join(c.HomeDir, DefaultDBFileName)
}

func (c Config) PrivatePaths() []string {
	db := c.EffectiveDBPath()
	return []string{
		c.HomeDir,
		ConfigPath(c.HomeDir),
		DraftsPath(c.HomeDir),
		DraftAttachmentsDir(c.HomeDir),
		filepath.Join(c.HomeDir, ServiceEnvFileName),
		filepath.Join(c.HomeDir, SecretsDirName),
		filepath.Join(c.HomeDir, RunDirName),
		filepath.Join(c.HomeDir, AttachmentsDirName),
		filepath.Join(c.HomeDir, AgentsDirName),
		db, db + "-wal", db + "-shm", db + DBGateSuffix, db + DBLockSuffix,
	}
}

func (c Config) DefaultModelSelection() domain.ModelSelection {
	instID := cmp.Or(c.Defaults.Provider, domain.DefaultInstanceIDForDriver(domain.DriverClaude))
	model := c.Defaults.Model
	if model == "" {
		model = c.Providers[instID].DefaultModel
	}
	var opts map[string]any
	if effort := strings.TrimSpace(c.Defaults.Effort); effort != "" || c.Defaults.FastMode {
		opts = make(map[string]any, 2)
		if effort != "" {
			opts["effort"] = effort
		}
		if c.Defaults.FastMode {
			opts["fastMode"] = true
		}
	}
	return domain.ModelSelection{
		InstanceID: instID,
		Model:      model,
		Options:    opts,
	}
}

func clonePtr[T any](src *T) *T {
	if src == nil {
		return nil
	}
	v := *src
	return &v
}

func (c Config) Clone() Config {
	out := c
	out.ManagedPolicy = c.ManagedPolicy.Clone()
	out.Defaults.AutoCheckpoint = clonePtr(c.Defaults.AutoCheckpoint)
	out.Defaults.UsageLimitRetry = clonePtr(c.Defaults.UsageLimitRetry)
	out.Settlement.AfterDays = clonePtr(c.Settlement.AfterDays)
	out.Settlement.SettleOnPullRequestTerminal = clonePtr(c.Settlement.SettleOnPullRequestTerminal)
	out.WorktreeCleanup.Enabled = clonePtr(c.WorktreeCleanup.Enabled)
	out.WorktreeCleanup.InactiveAfterDays = clonePtr(c.WorktreeCleanup.InactiveAfterDays)
	out.WorktreeCleanup.CleanSettled = clonePtr(c.WorktreeCleanup.CleanSettled)
	out.WorktreeCleanup.CleanMergedPR = clonePtr(c.WorktreeCleanup.CleanMergedPR)
	out.WorktreeCleanup.ProtectDirty = clonePtr(c.WorktreeCleanup.ProtectDirty)
	out.Compaction.BackgroundCompactRatio = clonePtr(c.Compaction.BackgroundCompactRatio)
	out.Compaction.IdleLeadSeconds = clonePtr(c.Compaction.IdleLeadSeconds)
	out.Server.AllowedOrigins = slices.Clone(c.Server.AllowedOrigins)
	out.Diagnostics.OTLPHeaders = maps.Clone(c.Diagnostics.OTLPHeaders)
	out.Diagnostics.KeepAwake = clonePtr(c.Diagnostics.KeepAwake)
	out.Diagnostics.TraceEnabled = clonePtr(c.Diagnostics.TraceEnabled)
	if len(c.PairingTokens) > 0 {
		out.PairingTokens = make([]PairingToken, len(c.PairingTokens))
		for i, tok := range c.PairingTokens {
			tok.ExpiresAt = clonePtr(tok.ExpiresAt)
			out.PairingTokens[i] = tok
		}
	}
	if c.Peers != nil {
		out.Peers = maps.Clone(c.Peers)
	}
	out.Notifications.Enabled = clonePtr(c.Notifications.Enabled)
	out.Notifications.OnlyWhenUnfocused = clonePtr(c.Notifications.OnlyWhenUnfocused)
	out.Notifications.TmuxPassthrough = clonePtr(c.Notifications.TmuxPassthrough)
	out.Notifications.OnComplete = clonePtr(c.Notifications.OnComplete)
	out.Notifications.OnFailure = clonePtr(c.Notifications.OnFailure)
	out.Notifications.OnPrompt = clonePtr(c.Notifications.OnPrompt)
	if c.Providers != nil {
		out.Providers = make(map[domain.ProviderInstanceID]ProviderInstanceConfig, len(c.Providers))
		for id, p := range c.Providers {
			p.Enabled = clonePtr(p.Enabled)
			p.Args = slices.Clone(p.Args)
			p.Models = slices.Clone(p.Models)
			p.HiddenModels = slices.Clone(p.HiddenModels)
			p.ModelOrder = slices.Clone(p.ModelOrder)
			p.Env = maps.Clone(p.Env)
			p.SecretEnv = maps.Clone(p.SecretEnv)
			out.Providers[id] = p
		}
	}
	if c.MCPServers != nil {
		out.MCPServers = make(map[string]domain.MCPServerConfig, len(c.MCPServers))
		for name, srv := range c.MCPServers {
			srv.Transport.Args = slices.Clone(srv.Transport.Args)
			srv.Transport.Env = slices.Clone(srv.Transport.Env)
			srv.Transport.Headers = slices.Clone(srv.Transport.Headers)
			if srv.Transport.OAuth != nil {
				oauth := *srv.Transport.OAuth
				oauth.ClientSecret = clonePtr(oauth.ClientSecret)
				srv.Transport.OAuth = &oauth
			}
			out.MCPServers[name] = srv
		}
	}
	out.DisabledSkills = slices.Clone(c.DisabledSkills)
	out.Hooks = slices.Clone(c.Hooks)
	out.TUI.HiddenTags = slices.Clone(c.TUI.HiddenTags)
	out.TUI.Keybindings = slices.Clone(c.TUI.Keybindings)
	out.GitHub = GitHubConfig{
		Accounts: GitHubAccountsConfig{
			Hosts:  maps.Clone(c.GitHub.Accounts.Hosts),
			Owners: maps.Clone(c.GitHub.Accounts.Owners),
			Repos:  maps.Clone(c.GitHub.Accounts.Repos),
		},
	}
	return out
}
