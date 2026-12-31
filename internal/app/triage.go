package app

import (
	"bufio"
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"runtime/debug"
	"slices"
	"strings"
	"time"

	"github.com/tyk-swe/xocode/internal/config"
	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/secrets"
	"github.com/tyk-swe/xocode/internal/trace"
	"github.com/tyk-swe/xocode/internal/tui"
)

const (
	triagePlaybookFilename = "TRIAGE_PLAYBOOK.md"
	triageSummaryFilename  = "diagnostic-summary.json"
	triageContextFilename  = "diagnostic-context.md"
	triagePromptFilename   = "triage-prompt.txt"
	triageMaxLogTailBytes  = 64 * 1024
	triageMaxErrorEntries  = 25
)

const TriagePlaybook = `# xocode Triage Playbook

You are helping a user diagnose a xocode startup failure, provider connection issue, or runtime error using the redacted diagnostic bundle in this session directory.

## Workflow

1. Read ` + "`diagnostic-context.md`" + ` and ` + "`diagnostic-summary.json`" + ` in the bundle directory first.
2. Identify the most likely root cause from doctor checks, provider probes, recent error summaries, and local log paths.
3. Ask the user to reproduce or confirm symptoms, and run only safe read-only checks (such as inspecting local logs or checking binary versions on PATH) to narrow down the issue.
4. Suggest safe, targeted local fixes. Explain each command clearly before asking the user to run it.
5. If local fixes cannot resolve the issue, draft a structured, copy-ready GitHub issue for ` + "`tyk-swe/xocode`" + `.

## Secret-Exclusion and Safety Rules

- NEVER read, copy, or print ` + "`.env`" + ` files, ` + "`service.env`" + `, ` + "`~/.xocode/secrets`" + `, provider credential files (` + "`~/.claude`" + `, ` + "`~/.codex`" + `, auth tokens), SSH keys, or raw secret values from ` + "`config.toml`" + `.
- NEVER include API keys, bearer tokens, authorization headers, cookies, or home-directory usernames in terminal output or GitHub issue drafts.
- NEVER run destructive repairs, delete files, or run database cleanup (` + "`xocode doctor --fix`" + `, SQLite ` + "`VACUUM`" + `, or removing state files) without explicit user confirmation.
- Work offline with local files and diagnostics. Do not clone repositories or submit GitHub issues automatically.

## GitHub Issue Draft Format

When drafting an issue for ` + "`https://github.com/tyk-swe/xocode/issues/new`" + `, include:

- **Title**: concise summary of the failure
- **Summary**: what failed and when
- **Environment**: xocode version, commit, Go version, OS/arch, Git version, and provider driver
- **Steps to Reproduce**: minimal steps
- **Expected vs Actual Behavior**
- **Redacted Diagnostics**: relevant excerpts from ` + "`diagnostic-context.md`" + ` with all secrets and usernames removed
`

type TriageBuildInfo struct {
	Version   string `json:"version"`
	Commit    string `json:"commit"`
	BuildDate string `json:"buildDate"`
	GoVersion string `json:"goVersion"`
	OS        string `json:"os"`
	Arch      string `json:"arch"`
}

type TriageBundleInput struct {
	BuildInfo TriageBuildInfo `json:"buildInfo,omitempty"`
}

type SanitizedProvider struct {
	InstanceID      domain.ProviderInstanceID `json:"instanceId"`
	Driver          domain.ProviderDriverKind `json:"driver"`
	DisplayName     string                    `json:"displayName"`
	Enabled         bool                      `json:"enabled"`
	Command         string                    `json:"command,omitempty"`
	Args            []string                  `json:"args,omitempty"`
	EnvKeys         []string                  `json:"envKeys,omitempty"`
	SecretEnvKeys   []string                  `json:"secretEnvKeys,omitempty"`
	DefaultModel    string                    `json:"defaultModel,omitempty"`
	AuthMethod      string                    `json:"authMethod,omitempty"`
	RegistryVersion string                    `json:"registryVersion,omitempty"`
}

type SanitizedMCPServer struct {
	Name            string   `json:"name"`
	Enabled         bool     `json:"enabled"`
	TransportKind   string   `json:"transportKind,omitempty"`
	EnvKeys         []string `json:"envKeys,omitempty"`
	HeaderKeys      []string `json:"headerKeys,omitempty"`
	OAuthConfigured bool     `json:"oauthConfigured,omitempty"`
}

type SanitizedConfig struct {
	EnvironmentLabel        string                 `json:"environmentLabel,omitempty"`
	ServerHost              string                 `json:"serverHost,omitempty"`
	ServerPort              int                    `json:"serverPort,omitempty"`
	TLSEnabled              bool                   `json:"tlsEnabled,omitempty"`
	DefaultProvider         string                 `json:"defaultProvider,omitempty"`
	DefaultModel            string                 `json:"defaultModel,omitempty"`
	RuntimeMode             domain.RuntimeMode     `json:"runtimeMode,omitempty"`
	InteractionMode         domain.InteractionMode `json:"interactionMode,omitempty"`
	Theme                   string                 `json:"theme,omitempty"`
	ExternalMCPEnabled      bool                   `json:"externalMcpEnabled,omitempty"`
	TextGenProvider         string                 `json:"textGenProvider,omitempty"`
	TextGenModel            string                 `json:"textGenModel,omitempty"`
	TextGenAPIKeyConfigured bool                   `json:"textGenApiKeyConfigured,omitempty"`
	OTLPEndpointConfigured  bool                   `json:"otlpEndpointConfigured,omitempty"`
	OTLPHeaderKeys          []string               `json:"otlpHeaderKeys,omitempty"`
	PairingTokenCount       int                    `json:"pairingTokenCount,omitempty"`
	PeerNames               []string               `json:"peerNames,omitempty"`
	Providers               []SanitizedProvider    `json:"providers"`
	MCPServers              []SanitizedMCPServer   `json:"mcpServers,omitempty"`
}

type TriageErrorSummary struct {
	Source    string `json:"source"`
	Timestamp string `json:"timestamp,omitempty"`
	Message   string `json:"message"`
}

type TriageLocalPaths struct {
	HomeDir         string `json:"homeDir"`
	ConfigPath      string `json:"configPath"`
	DBPath          string `json:"dbPath"`
	ServerLogPath   string `json:"serverLogPath"`
	ServerLogExists bool   `json:"serverLogExists"`
	TracesDir       string `json:"tracesDir,omitempty"`
	TracesExist     bool   `json:"tracesExist,omitempty"`
	OTLPEndpoint    string `json:"otlpEndpoint,omitempty"`
}

type TriageDiagnosticSummary struct {
	GeneratedAt      time.Time                 `json:"generatedAt"`
	Offline          bool                      `json:"offline,omitempty"`
	StartupError     string                    `json:"startupError,omitempty"`
	BuildInfo        TriageBuildInfo           `json:"buildInfo"`
	Doctor           DoctorReport              `json:"doctor"`
	Config           SanitizedConfig           `json:"config"`
	RecentErrors     []TriageErrorSummary      `json:"recentErrors"`
	TraceDiagnostics *trace.DiagnosticsSummary `json:"traceDiagnostics,omitempty"`
	LocalPaths       TriageLocalPaths          `json:"localPaths"`
}

type TriageBundleFiles struct {
	Playbook string `json:"playbook,omitempty"`
	Context  string `json:"context,omitempty"`
	Summary  string `json:"summary,omitempty"`
	Prompt   string `json:"prompt,omitempty"`
}

type TriageBundle struct {
	Dir          string                  `json:"dir"`
	PlaybookPath string                  `json:"playbookPath"`
	ContextPath  string                  `json:"contextPath"`
	SummaryPath  string                  `json:"summaryPath"`
	PromptPath   string                  `json:"promptPath"`
	Prompt       string                  `json:"prompt"`
	Summary      TriageDiagnosticSummary `json:"summary"`
	Files        *TriageBundleFiles      `json:"files,omitempty"`
}

var (
	triageHeaderSecretPattern = regexp.MustCompile(`(?im)\b(authorization|proxy-authorization|x-api-key|api-key|x-auth-token|cookie|set-cookie)\s*([:=])\s*([^\r\n]+)`)
	triageBasicAuthPattern    = regexp.MustCompile(`(?i)\bBasic[ \t]+[A-Za-z0-9+/=]{8,}`)
	triageQuerySecretPattern  = regexp.MustCompile(`(?i)([?&](?:api[_-]?key|token|access_token|secret|auth|key)=)([^&\s"'` + "`" + `]+)`)
	triageUnixUsersPattern    = regexp.MustCompile(`(/Users/)([^/\s"'` + "`" + `]+)`)
	triageUnixHomePattern     = regexp.MustCompile(`(/home/)([^/\s"'` + "`" + `]+)`)
	triageWindowsUsersPattern = regexp.MustCompile(`(?i)([A-Z]:\\Users\\)([^\\\s"'` + "`" + `]+)`)
)

func (a *App) PrepareTriage(ctx context.Context, in TriageBundleInput) (TriageBundle, error) {
	if ctx == nil {
		ctx = context.Background()
	}

	cfg := a.Config()
	doctorReport, docErr := a.Doctor(ctx, false)

	secretLiterals := collectConfigSecretLiterals(cfg)
	redact := func(s string) string {
		return redactTriageTextWithLiterals(s, cfg.HomeDir, secretLiterals)
	}

	var recentErrors []TriageErrorSummary
	if docErr != nil {
		recentErrors = append(recentErrors, TriageErrorSummary{
			Source:  "doctor",
			Message: redact(docErr.Error()),
		})
	}
	recentErrors = append(recentErrors, collectDoctorErrors(doctorReport, redact)...)
	recentErrors = append(recentErrors, a.collectOutboxErrors(ctx, redact)...)
	recentErrors = append(recentErrors, collectServerLogErrors(cfg.HomeDir, redact)...)
	if len(recentErrors) > triageMaxErrorEntries {
		recentErrors = recentErrors[:triageMaxErrorEntries]
	}

	if a.traceSink != nil {
		_ = a.traceSink.Flush(ctx)
	}
	var droppedSpans int64
	if a.traceSink != nil {
		droppedSpans = a.traceSink.Dropped()
	}
	traceDiag := trace.AnalyzeDir(trace.TracesDir(cfg.HomeDir), trace.AnalyzeOptions{
		DroppedSpans: droppedSpans,
		Redact:       redact,
	})

	summary := TriageDiagnosticSummary{
		GeneratedAt:      time.Now().UTC(),
		BuildInfo:        normalizeTriageBuildInfo(in.BuildInfo),
		Doctor:           redactDoctorReport(doctorReport, redact),
		Config:           sanitizeConfigForTriage(cfg, redact),
		RecentErrors:     nonNilErrors(recentErrors),
		TraceDiagnostics: &traceDiag,
		LocalPaths:       buildTriageLocalPaths(cfg, doctorReport.DBPath, redact),
	}

	return writeTriageBundle(summary)
}

func BuildOfflineTriageBundle(ctx context.Context, homeDir string, in TriageBundleInput, startupErr error) (TriageBundle, error) {
	if ctx == nil {
		ctx = context.Background()
	}

	resolvedHome := strings.TrimSpace(homeDir)
	if resolvedHome == "" {
		if h, err := config.ResolveHomeDir(); err == nil {
			resolvedHome = h
		}
	}

	cfg, cfgErr := config.LoadFromDir(resolvedHome)
	if cfgErr != nil {
		cfg = config.DefaultConfig(resolvedHome)
	}
	secretLiterals := collectConfigSecretLiterals(cfg)
	redact := func(s string) string {
		return redactTriageTextWithLiterals(s, resolvedHome, secretLiterals)
	}

	dbPath := cfg.EffectiveDBPath()
	report := DoctorReport{
		HomeDir:              resolvedHome,
		ConfigPath:           config.ConfigPath(resolvedHome),
		DBPath:               dbPath,
		Git:                  probeGitStatus(ctx),
		Providers:            offlineProviderSummaries(cfg.Providers),
		OutboxCounts:         map[string]int64{},
		OrphanCheckpointRefs: []OrphanCheckpointRef{},
	}
	if fi, err := os.Stat(dbPath); err == nil {
		report.DBSizeBytes = fi.Size()
	}

	var recentErrors []TriageErrorSummary
	if startupErr != nil {
		recentErrors = append(recentErrors, TriageErrorSummary{
			Source:  "startup",
			Message: redact(startupErr.Error()),
		})
	}
	if cfgErr != nil {
		recentErrors = append(recentErrors, TriageErrorSummary{
			Source:  "config",
			Message: redact(cfgErr.Error()),
		})
	}
	recentErrors = append(recentErrors, collectDoctorErrors(report, redact)...)
	recentErrors = append(recentErrors, collectServerLogErrors(resolvedHome, redact)...)
	if len(recentErrors) > triageMaxErrorEntries {
		recentErrors = recentErrors[:triageMaxErrorEntries]
	}

	startupMsg := ""
	if startupErr != nil {
		startupMsg = redact(startupErr.Error())
	}

	traceDiag := trace.AnalyzeDir(trace.TracesDir(resolvedHome), trace.AnalyzeOptions{
		Redact: redact,
	})

	summary := TriageDiagnosticSummary{
		GeneratedAt:      time.Now().UTC(),
		Offline:          true,
		StartupError:     startupMsg,
		BuildInfo:        normalizeTriageBuildInfo(in.BuildInfo),
		Doctor:           redactDoctorReport(report, redact),
		Config:           sanitizeConfigForTriage(cfg, redact),
		RecentErrors:     nonNilErrors(recentErrors),
		TraceDiagnostics: &traceDiag,
		LocalPaths:       buildTriageLocalPaths(cfg, dbPath, redact),
	}

	return writeTriageBundle(summary)
}

func RedactTriageText(text, homeDir string) string {
	return redactTriageTextWithLiterals(text, homeDir, nil)
}

func TriageBundleForTUI(bundle TriageBundle) tui.TriageBundle {
	return tui.TriageBundle{
		Dir:          bundle.Dir,
		PlaybookPath: bundle.PlaybookPath,
		ContextPath:  bundle.ContextPath,
		SummaryPath:  bundle.SummaryPath,
		PromptPath:   bundle.PromptPath,
		Prompt:       bundle.Prompt,
		Offline:      bundle.Summary.Offline,
	}
}

func normalizeTriageBuildInfo(in TriageBuildInfo) TriageBuildInfo {
	out := in
	if info, ok := debug.ReadBuildInfo(); ok && info != nil {
		if out.Version == "" && info.Main.Version != "" && info.Main.Version != "(devel)" {
			out.Version = strings.TrimPrefix(info.Main.Version, "v")
		}
		var rev, vcsTime string
		var modified bool
		for _, setting := range info.Settings {
			switch setting.Key {
			case "vcs.revision":
				rev = setting.Value
			case "vcs.time":
				vcsTime = setting.Value
			case "vcs.modified":
				modified = setting.Value == "true"
			}
		}
		if out.Commit == "" && rev != "" {
			if len(rev) > 12 {
				rev = rev[:12]
			}
			if modified {
				rev += "-dirty"
			}
			out.Commit = rev
		}
		if out.BuildDate == "" && vcsTime != "" {
			out.BuildDate = vcsTime
		}
	}
	out.Version = cmp.Or(strings.TrimSpace(out.Version), "0.1.0")
	out.Commit = cmp.Or(strings.TrimSpace(out.Commit), "dev")
	out.BuildDate = cmp.Or(strings.TrimSpace(out.BuildDate), "unknown")
	out.GoVersion = cmp.Or(strings.TrimSpace(out.GoVersion), runtime.Version())
	out.OS = cmp.Or(strings.TrimSpace(out.OS), runtime.GOOS)
	out.Arch = cmp.Or(strings.TrimSpace(out.Arch), runtime.GOARCH)
	return out
}

func collectConfigSecretLiterals(cfg config.Config) []string {
	seen := make(map[string]struct{})
	add := func(val string) {
		trimmed := strings.TrimSpace(val)
		if len(trimmed) < 4 {
			return
		}
		seen[trimmed] = struct{}{}
	}
	for _, p := range cfg.Providers {
		for _, v := range p.Env {
			add(v)
		}
		for _, ref := range p.SecretEnv {
			add(string(ref))
		}
	}
	for _, v := range cfg.Diagnostics.OTLPHeaders {
		add(v)
	}
	if cfg.TextGeneration.APIKeyRef != "" {
		add(string(cfg.TextGeneration.APIKeyRef))
	}
	for _, tok := range cfg.PairingTokens {
		add(tok.TokenHash)
	}
	for _, srv := range cfg.MCPServers {
		for _, v := range srv.Transport.Env {
			add(v.Value)
			add(string(v.SecretRef))
		}
		for _, v := range srv.Transport.Headers {
			add(v.Value)
			add(string(v.SecretRef))
		}
		if srv.Transport.OAuth != nil && srv.Transport.OAuth.ClientSecret != nil {
			add(srv.Transport.OAuth.ClientSecret.Value)
			add(string(srv.Transport.OAuth.ClientSecret.SecretRef))
		}
	}

	literals := slices.Collect(maps.Keys(seen))
	slices.SortFunc(literals, func(a, b string) int {
		return cmp.Or(cmp.Compare(len(b), len(a)), cmp.Compare(a, b))
	})
	return literals
}

func redactTriageTextWithLiterals(text, homeDir string, literals []string) string {
	if text == "" {
		return ""
	}
	out := text

	for _, secret := range literals {
		if secret != "" && strings.Contains(out, secret) {
			out = strings.ReplaceAll(out, secret, "[REDACTED]")
		}
	}

	if matches := secrets.Detect(out); len(matches) > 0 {
		var b strings.Builder
		cursor := 0
		for _, m := range matches {
			if m.Start < cursor {
				continue
			}
			b.WriteString(out[cursor:m.Start])
			b.WriteString("[REDACTED]")
			cursor = m.End
		}
		b.WriteString(out[cursor:])
		out = b.String()
	}

	out = triageHeaderSecretPattern.ReplaceAllString(out, "${1}${2} [REDACTED]")
	out = triageBasicAuthPattern.ReplaceAllString(out, "Basic [REDACTED]")
	out = triageQuerySecretPattern.ReplaceAllString(out, "${1}[REDACTED]")

	if userHome, err := os.UserHomeDir(); err == nil && userHome != "" && userHome != "/" && userHome != `\` {
		out = strings.ReplaceAll(out, userHome, "~")
	}
	if trimmed := strings.TrimSpace(homeDir); trimmed != "" {
		if userHome, err := os.UserHomeDir(); err == nil && userHome != "" && strings.HasPrefix(trimmed, userHome) {
			rel := strings.TrimPrefix(trimmed, userHome)
			out = strings.ReplaceAll(out, trimmed, "~"+rel)
		}
	}

	out = triageUnixUsersPattern.ReplaceAllString(out, "${1}<user>")
	out = triageUnixHomePattern.ReplaceAllString(out, "${1}<user>")
	out = triageWindowsUsersPattern.ReplaceAllString(out, "${1}<user>")

	return out
}

func sanitizeConfigForTriage(cfg config.Config, redact func(string) string) SanitizedConfig {
	out := SanitizedConfig{
		EnvironmentLabel:        redact(cfg.EnvironmentLabel),
		ServerHost:              cfg.Server.EffectiveHost(),
		ServerPort:              cfg.Server.Port,
		TLSEnabled:              strings.TrimSpace(cfg.Server.TLSCertFile) != "" || strings.TrimSpace(cfg.Server.TLSKeyFile) != "",
		DefaultProvider:         string(cfg.Defaults.Provider),
		DefaultModel:            cfg.Defaults.Model,
		RuntimeMode:             cfg.Defaults.RuntimeMode,
		InteractionMode:         cfg.Defaults.InteractionMode,
		Theme:                   cfg.Defaults.EffectiveTheme(),
		ExternalMCPEnabled:      cfg.MCP.Enabled(),
		TextGenProvider:         cfg.TextGeneration.NormalizedProvider(),
		TextGenModel:            cfg.TextGeneration.Model,
		TextGenAPIKeyConfigured: strings.TrimSpace(cfg.TextGeneration.APIKeyEnv) != "" || cfg.TextGeneration.APIKeyRef != "",
		OTLPEndpointConfigured:  strings.TrimSpace(cfg.Diagnostics.OTLPEndpoint) != "",
		OTLPHeaderKeys:          slices.Sorted(maps.Keys(cfg.Diagnostics.OTLPHeaders)),
		PairingTokenCount:       len(cfg.PairingTokens),
		PeerNames:               slices.Sorted(maps.Keys(cfg.Peers)),
		Providers:               make([]SanitizedProvider, 0, len(cfg.Providers)),
	}

	for _, id := range slices.Sorted(maps.Keys(cfg.Providers)) {
		p := cfg.Providers[id]
		redactedArgs := make([]string, len(p.Args))
		for i, arg := range p.Args {
			redactedArgs[i] = redact(arg)
		}
		out.Providers = append(out.Providers, SanitizedProvider{
			InstanceID:      id,
			Driver:          p.Driver,
			DisplayName:     cmp.Or(strings.TrimSpace(p.DisplayName), string(id)),
			Enabled:         p.IsEnabled(),
			Command:         redact(p.Command),
			Args:            redactedArgs,
			EnvKeys:         slices.Sorted(maps.Keys(p.Env)),
			SecretEnvKeys:   slices.Sorted(maps.Keys(p.SecretEnv)),
			DefaultModel:    p.DefaultModel,
			AuthMethod:      p.AuthMethod,
			RegistryVersion: p.RegistryVersion,
		})
	}

	if len(cfg.MCPServers) > 0 {
		out.MCPServers = make([]SanitizedMCPServer, 0, len(cfg.MCPServers))
		for _, name := range slices.Sorted(maps.Keys(cfg.MCPServers)) {
			srv := cfg.MCPServers[name]
			envKeys := make([]string, 0, len(srv.Transport.Env))
			for _, v := range srv.Transport.Env {
				if k := strings.TrimSpace(v.Name); k != "" {
					envKeys = append(envKeys, k)
				}
			}
			slices.Sort(envKeys)
			headerKeys := make([]string, 0, len(srv.Transport.Headers))
			for _, v := range srv.Transport.Headers {
				if k := strings.TrimSpace(v.Name); k != "" {
					headerKeys = append(headerKeys, k)
				}
			}
			slices.Sort(headerKeys)
			out.MCPServers = append(out.MCPServers, SanitizedMCPServer{
				Name:            name,
				Enabled:         srv.Enabled,
				TransportKind:   srv.Transport.Type,
				EnvKeys:         envKeys,
				HeaderKeys:      headerKeys,
				OAuthConfigured: srv.Transport.OAuth != nil,
			})
		}
	}

	return out
}

func redactDoctorReport(report DoctorReport, redact func(string) string) DoctorReport {
	out := report
	out.HomeDir = redact(report.HomeDir)
	out.ConfigPath = redact(report.ConfigPath)
	out.DBPath = redact(report.DBPath)
	out.Git.Path = redact(report.Git.Path)
	out.Git.Error = redact(report.Git.Error)

	if len(report.VCS.Repos) > 0 {
		repos := make([]DoctorVCSRepoHealth, len(report.VCS.Repos))
		for i, r := range report.VCS.Repos {
			r.RepoRoot = redact(r.RepoRoot)
			if len(r.Workdirs) > 0 {
				wds := make([]string, len(r.Workdirs))
				for j, wd := range r.Workdirs {
					wds[j] = redact(wd)
				}
				r.Workdirs = wds
			}
			r.LastFetchError = redact(r.LastFetchError)
			r.LastAutoPullError = redact(r.LastAutoPullError)
			r.LastAutoPullSkip = redact(r.LastAutoPullSkip)
			repos[i] = r
		}
		out.VCS.Repos = repos
	}

	providers := make([]DoctorProviderSummary, len(report.Providers))
	for i, p := range report.Providers {
		p.ExecutablePath = redact(p.ExecutablePath)
		p.Error = redact(p.Error)
		providers[i] = p
	}
	out.Providers = providers

	orphans := make([]OrphanCheckpointRef, len(report.OrphanCheckpointRefs))
	for i, ref := range report.OrphanCheckpointRefs {
		ref.RepoRoot = redact(ref.RepoRoot)
		orphans[i] = ref
	}
	out.OrphanCheckpointRefs = orphans

	if len(report.Host.Warnings) > 0 {
		warnings := slices.Clone(report.Host.Warnings)
		for i := range warnings {
			warnings[i].Message = redact(warnings[i].Message)
		}
		out.Host.Warnings = warnings
	}

	out.Processes.Error = redact(report.Processes.Error)
	if len(report.Processes.Processes) > 0 {
		procs := slices.Clone(report.Processes.Processes)
		for i := range procs {
			procs[i].Command = redact(procs[i].Command)
		}
		out.Processes.Processes = procs
	}
	if report.LastWorktreeCleanup != nil {
		cp := *report.LastWorktreeCleanup
		if len(cp.Orphans) > 0 {
			wtOrphans := slices.Clone(cp.Orphans)
			for i := range wtOrphans {
				wtOrphans[i].Path = redact(wtOrphans[i].Path)
				wtOrphans[i].Reason = redact(wtOrphans[i].Reason)
			}
			cp.Orphans = wtOrphans
		}
		out.LastWorktreeCleanup = &cp
	}
	return out
}

func offlineProviderSummaries(configured map[domain.ProviderInstanceID]config.ProviderInstanceConfig) []DoctorProviderSummary {
	summaries := make([]DoctorProviderSummary, 0, len(configured))
	for _, id := range slices.Sorted(maps.Keys(configured)) {
		p := configured[id]
		summaries = append(summaries, DoctorProviderSummary{
			InstanceID:     id,
			Driver:         p.Driver,
			DisplayName:    cmp.Or(strings.TrimSpace(p.DisplayName), string(id)),
			Enabled:        p.IsEnabled(),
			ExecutablePath: p.Command,
		})
	}
	return summaries
}

func collectDoctorErrors(report DoctorReport, redact func(string) string) []TriageErrorSummary {
	var errs []TriageErrorSummary
	if !report.Git.Available && strings.TrimSpace(report.Git.Error) != "" {
		errs = append(errs, TriageErrorSummary{
			Source:  "git",
			Message: redact(report.Git.Error),
		})
	}
	for _, p := range report.Providers {
		if strings.TrimSpace(p.Error) != "" {
			errs = append(errs, TriageErrorSummary{
				Source:  "provider:" + string(p.InstanceID),
				Message: redact(p.Error),
			})
		}
	}
	for _, r := range report.VCS.Repos {
		if strings.TrimSpace(r.LastFetchError) != "" {
			errs = append(errs, TriageErrorSummary{
				Source:  "vcs-fetch:" + redact(r.RepoRoot),
				Message: redact(r.LastFetchError),
			})
		}
		if strings.TrimSpace(r.LastAutoPullError) != "" {
			errs = append(errs, TriageErrorSummary{
				Source:  "vcs-autopull:" + redact(r.RepoRoot),
				Message: redact(r.LastAutoPullError),
			})
		}
	}
	return errs
}

func (a *App) collectOutboxErrors(ctx context.Context, redact func(string) string) []TriageErrorSummary {
	if a.store == nil {
		return nil
	}
	rows, err := a.store.DB().QueryContext(ctx,
		"SELECT effect_type, updated_at, last_error FROM outbox_effects WHERE last_error IS NOT NULL AND last_error != '' ORDER BY seq DESC LIMIT 10")
	if err != nil {
		return nil
	}
	defer rows.Close()

	var errs []TriageErrorSummary
	for rows.Next() {
		var effectType, updatedAt, lastErr string
		if scanErr := rows.Scan(&effectType, &updatedAt, &lastErr); scanErr == nil {
			errs = append(errs, TriageErrorSummary{
				Source:    "outbox:" + effectType,
				Timestamp: updatedAt,
				Message:   redact(lastErr),
			})
		}
	}
	return errs
}

func collectServerLogErrors(homeDir string, redact func(string) string) []TriageErrorSummary {
	if strings.TrimSpace(homeDir) == "" {
		return nil
	}
	logPath := filepath.Join(homeDir, config.RunDirName, "server.log")
	f, err := os.Open(logPath)
	if err != nil {
		return nil
	}
	defer f.Close()

	if info, statErr := f.Stat(); statErr == nil && info.Size() > triageMaxLogTailBytes {
		_, _ = f.Seek(info.Size()-triageMaxLogTailBytes, 0)
	}

	var matched []string
	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 0, 16*1024), 256*1024)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		lower := strings.ToLower(line)
		if strings.Contains(lower, "error") || strings.Contains(lower, "fatal") || strings.Contains(lower, "panic") || strings.Contains(lower, "failed") {
			matched = append(matched, line)
		}
	}
	if len(matched) > 10 {
		matched = matched[len(matched)-10:]
	}

	out := make([]TriageErrorSummary, 0, len(matched))
	for _, line := range matched {
		out = append(out, TriageErrorSummary{
			Source:  "server.log",
			Message: redact(line),
		})
	}
	return out
}

func buildTriageLocalPaths(cfg config.Config, dbPath string, redact func(string) string) TriageLocalPaths {
	serverLog := ""
	logExists := false
	tracesDir := ""
	tracesExist := false
	if strings.TrimSpace(cfg.HomeDir) != "" {
		serverLog = filepath.Join(cfg.HomeDir, config.RunDirName, "server.log")
		if _, err := os.Stat(serverLog); err == nil {
			logExists = true
		}
		tracesDir = trace.TracesDir(cfg.HomeDir)
		if files, err := trace.DiscoverTraceFiles(tracesDir); err == nil && len(files) > 0 {
			tracesExist = true
		}
	}
	resolvedDB := cmp.Or(strings.TrimSpace(dbPath), cfg.EffectiveDBPath())
	otlp := strings.TrimSpace(cfg.Diagnostics.OTLPEndpoint)
	return TriageLocalPaths{
		HomeDir:         redact(cfg.HomeDir),
		ConfigPath:      redact(config.ConfigPath(cfg.HomeDir)),
		DBPath:          redact(resolvedDB),
		ServerLogPath:   redact(serverLog),
		ServerLogExists: logExists,
		TracesDir:       redact(tracesDir),
		TracesExist:     tracesExist,
		OTLPEndpoint:    redact(otlp),
	}
}

func nonNilErrors(in []TriageErrorSummary) []TriageErrorSummary {
	if in == nil {
		return []TriageErrorSummary{}
	}
	return in
}

func writeTriageBundle(summary TriageDiagnosticSummary) (TriageBundle, error) {
	dir, err := os.MkdirTemp("", "xocode-triage-*")
	if err != nil {
		return TriageBundle{}, fmt.Errorf("create triage bundle directory: %w", err)
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		return TriageBundle{}, fmt.Errorf("restrict triage bundle directory permissions: %w", err)
	}

	playbookPath := filepath.Join(dir, triagePlaybookFilename)
	summaryPath := filepath.Join(dir, triageSummaryFilename)
	contextPath := filepath.Join(dir, triageContextFilename)
	promptPath := filepath.Join(dir, triagePromptFilename)

	if err := os.WriteFile(playbookPath, []byte(TriagePlaybook), 0o600); err != nil {
		return TriageBundle{}, fmt.Errorf("write triage playbook: %w", err)
	}

	rawSummary, err := json.MarshalIndent(summary, "", "  ")
	if err != nil {
		return TriageBundle{}, fmt.Errorf("marshal diagnostic summary: %w", err)
	}
	rawSummary = append(rawSummary, '\n')
	if err := os.WriteFile(summaryPath, rawSummary, 0o600); err != nil {
		return TriageBundle{}, fmt.Errorf("write diagnostic summary: %w", err)
	}

	contextMD := renderTriageContextMarkdown(summary)
	if err := os.WriteFile(contextPath, []byte(contextMD), 0o600); err != nil {
		return TriageBundle{}, fmt.Errorf("write diagnostic context: %w", err)
	}

	promptText := buildTriagePrompt(dir, playbookPath, contextPath, summaryPath, summary)
	if err := os.WriteFile(promptPath, []byte(promptText), 0o600); err != nil {
		return TriageBundle{}, fmt.Errorf("write triage prompt: %w", err)
	}

	return TriageBundle{
		Dir:          dir,
		PlaybookPath: playbookPath,
		ContextPath:  contextPath,
		SummaryPath:  summaryPath,
		PromptPath:   promptPath,
		Prompt:       promptText,
		Summary:      summary,
		Files: &TriageBundleFiles{
			Playbook: TriagePlaybook,
			Context:  contextMD,
			Summary:  string(rawSummary),
			Prompt:   promptText,
		},
	}, nil
}

func MaterializeTriageBundle(bundle TriageBundle) (TriageBundle, error) {
	dir, err := os.MkdirTemp("", "xocode-triage-*")
	if err != nil {
		return TriageBundle{}, fmt.Errorf("create local triage bundle directory: %w", err)
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		return TriageBundle{}, fmt.Errorf("restrict local triage bundle directory permissions: %w", err)
	}

	playbookPath := filepath.Join(dir, triagePlaybookFilename)
	summaryPath := filepath.Join(dir, triageSummaryFilename)
	contextPath := filepath.Join(dir, triageContextFilename)
	promptPath := filepath.Join(dir, triagePromptFilename)

	playbook := TriagePlaybook
	var summaryRaw, contextMD string
	if bundle.Files != nil {
		if bundle.Files.Playbook != "" {
			playbook = bundle.Files.Playbook
		}
		summaryRaw = bundle.Files.Summary
		contextMD = bundle.Files.Context
	}
	if summaryRaw == "" {
		raw, err := json.MarshalIndent(bundle.Summary, "", "  ")
		if err != nil {
			return TriageBundle{}, fmt.Errorf("marshal diagnostic summary: %w", err)
		}
		summaryRaw = string(append(raw, '\n'))
	}
	if contextMD == "" {
		contextMD = renderTriageContextMarkdown(bundle.Summary)
	}
	promptText := buildTriagePrompt(dir, playbookPath, contextPath, summaryPath, bundle.Summary)

	if err := os.WriteFile(playbookPath, []byte(playbook), 0o600); err != nil {
		return TriageBundle{}, fmt.Errorf("write local triage playbook: %w", err)
	}
	if err := os.WriteFile(summaryPath, []byte(summaryRaw), 0o600); err != nil {
		return TriageBundle{}, fmt.Errorf("write local diagnostic summary: %w", err)
	}
	if err := os.WriteFile(contextPath, []byte(contextMD), 0o600); err != nil {
		return TriageBundle{}, fmt.Errorf("write local diagnostic context: %w", err)
	}
	if err := os.WriteFile(promptPath, []byte(promptText), 0o600); err != nil {
		return TriageBundle{}, fmt.Errorf("write local triage prompt: %w", err)
	}

	return TriageBundle{
		Dir:          dir,
		PlaybookPath: playbookPath,
		ContextPath:  contextPath,
		SummaryPath:  summaryPath,
		PromptPath:   promptPath,
		Prompt:       promptText,
		Summary:      bundle.Summary,
		Files: &TriageBundleFiles{
			Playbook: playbook,
			Context:  contextMD,
			Summary:  summaryRaw,
			Prompt:   promptText,
		},
	}, nil
}

func renderTriageContextMarkdown(s TriageDiagnosticSummary) string {
	var b strings.Builder
	b.WriteString("# xocode Diagnostic Context (Redacted)\n\n")
	fmt.Fprintf(&b, "- Generated: %s\n", s.GeneratedAt.Format(time.RFC3339))
	fmt.Fprintf(&b, "- Version: %s (commit %s, built %s)\n", s.BuildInfo.Version, s.BuildInfo.Commit, s.BuildInfo.BuildDate)
	fmt.Fprintf(&b, "- Runtime: %s %s/%s\n", s.BuildInfo.GoVersion, s.BuildInfo.OS, s.BuildInfo.Arch)
	if s.Offline {
		b.WriteString("- Mode: offline fallback (local server unavailable)\n")
	}
	if s.StartupError != "" {
		fmt.Fprintf(&b, "- Startup Error: %s\n", s.StartupError)
	}

	b.WriteString("\n## Doctor Summary\n\n")
	fmt.Fprintf(&b, "- Healthy: %v\n", s.Doctor.Healthy)
	fmt.Fprintf(&b, "- SQLite Integrity: %s (%d bytes)\n", cmp.Or(s.Doctor.IntegrityCheck, "unavailable"), s.Doctor.DBSizeBytes)
	if s.Doctor.Git.Available {
		fmt.Fprintf(&b, "- Git: available (%s, %s)\n", s.Doctor.Git.Version, s.Doctor.Git.Path)
	} else {
		fmt.Fprintf(&b, "- Git: unavailable (%s)\n", s.Doctor.Git.Error)
	}
	fmt.Fprintf(&b, "- State: %d projects, %d active threads, %d archived, %d deleted, %d events\n",
		s.Doctor.ProjectCount, s.Doctor.ThreadCount, s.Doctor.ArchivedThreadCount, s.Doctor.DeletedThreadCount, s.Doctor.EventCount)

	b.WriteString("\n## Providers\n\n")
	if len(s.Doctor.Providers) == 0 {
		b.WriteString("- None configured\n")
	} else {
		for _, p := range s.Doctor.Providers {
			status := "missing"
			switch {
			case !p.Enabled:
				status = "disabled"
			case p.Available:
				status = "available"
			case p.Installed:
				status = "installed (unavailable)"
			}
			line := fmt.Sprintf("- %s [%s]: %s", p.InstanceID, p.Driver, status)
			if p.Version != "" {
				line += " (" + p.Version + ")"
			}
			if p.Error != "" {
				line += " - " + p.Error
			}
			b.WriteString(line + "\n")
		}
	}

	b.WriteString("\n## Sanitized Config\n\n")
	fmt.Fprintf(&b, "- Server: %s (port %d, tls=%v)\n", s.Config.ServerHost, s.Config.ServerPort, s.Config.TLSEnabled)
	fmt.Fprintf(&b, "- Defaults: provider=%s model=%s runtime=%s interaction=%s theme=%s\n",
		cmp.Or(s.Config.DefaultProvider, "auto"),
		cmp.Or(s.Config.DefaultModel, "default"),
		cmp.Or(string(s.Config.RuntimeMode), "default"),
		cmp.Or(string(s.Config.InteractionMode), "default"),
		s.Config.Theme)
	fmt.Fprintf(&b, "- External MCP: enabled=%v, MCP servers=%d, OTLP configured=%v\n",
		s.Config.ExternalMCPEnabled, len(s.Config.MCPServers), s.Config.OTLPEndpointConfigured)

	b.WriteString("\n## Local Log and State Paths\n\n")
	fmt.Fprintf(&b, "- Home Dir: %s\n", s.LocalPaths.HomeDir)
	fmt.Fprintf(&b, "- Config: %s\n", s.LocalPaths.ConfigPath)
	fmt.Fprintf(&b, "- Database: %s\n", s.LocalPaths.DBPath)
	fmt.Fprintf(&b, "- Server Log: %s (exists=%v)\n", s.LocalPaths.ServerLogPath, s.LocalPaths.ServerLogExists)
	if s.LocalPaths.TracesDir != "" {
		fmt.Fprintf(&b, "- Local Traces: %s (exists=%v)\n", s.LocalPaths.TracesDir, s.LocalPaths.TracesExist)
	}
	if s.LocalPaths.OTLPEndpoint != "" {
		fmt.Fprintf(&b, "- OTLP Endpoint: %s\n", s.LocalPaths.OTLPEndpoint)
	}

	if td := s.TraceDiagnostics; td != nil && (td.FilesScanned > 0 || td.PartialFailure != nil) {
		b.WriteString("\n## Local Trace Diagnostics\n\n")
		fmt.Fprintf(&b, "- Files Scanned: %d, Total Spans: %d, Errors: %d, Interrupted: %d\n",
			td.FilesScanned, td.TotalSpans, td.ErrorSpans, td.InterruptedCount)
		if len(td.LogLevels) > 0 {
			levels := slices.Sorted(maps.Keys(td.LogLevels))
			parts := make([]string, 0, len(levels))
			for _, lvl := range levels {
				parts = append(parts, fmt.Sprintf("%s=%d", lvl, td.LogLevels[lvl]))
			}
			fmt.Fprintf(&b, "- Log Levels: %s\n", strings.Join(parts, ", "))
		}
		if len(td.SlowSpans) > 0 {
			b.WriteString("- Slowest Spans:\n")
			for _, sp := range td.SlowSpans {
				fmt.Fprintf(&b, "  - %s (%s): %.1fms status=%s\n", sp.Name, cmp.Or(sp.Kind, "span"), sp.DurationMs, sp.Status)
			}
		}
		if len(td.GroupedFailures) > 0 {
			b.WriteString("- Grouped Failures:\n")
			for _, grp := range td.GroupedFailures {
				fmt.Fprintf(&b, "  - %s (x%d): %s\n", grp.Name, grp.Count, grp.Cause)
			}
		}
		if td.PartialFailure != nil {
			fmt.Fprintf(&b, "- Partial Failure: unreadableFiles=%d malformedLines=%d\n",
				td.PartialFailure.UnreadableFiles, td.PartialFailure.MalformedLines)
			for _, w := range td.PartialFailure.Warnings {
				fmt.Fprintf(&b, "  - [%s] %s: %s\n", w.Code, w.File, w.Message)
			}
		}
	}

	b.WriteString("\n## Recent Errors\n\n")
	if len(s.RecentErrors) == 0 {
		b.WriteString("- None recorded\n")
	} else {
		for _, e := range s.RecentErrors {
			if e.Timestamp != "" {
				fmt.Fprintf(&b, "- [%s] (%s) %s\n", e.Source, e.Timestamp, e.Message)
			} else {
				fmt.Fprintf(&b, "- [%s] %s\n", e.Source, e.Message)
			}
		}
	}

	return b.String()
}

func buildTriagePrompt(dir, playbookPath, contextPath, summaryPath string, summary TriageDiagnosticSummary) string {
	var b strings.Builder
	b.WriteString("Help me triage a xocode issue using the redacted diagnostic bundle below.\n\n")
	fmt.Fprintf(&b, "Bundle directory: %s\n", dir)
	fmt.Fprintf(&b, "- Playbook: %s\n", playbookPath)
	fmt.Fprintf(&b, "- Diagnostic context: %s\n", contextPath)
	fmt.Fprintf(&b, "- Diagnostic summary JSON: %s\n\n", summaryPath)
	b.WriteString("Instructions:\n")
	b.WriteString("1. Read the playbook and diagnostic files in the bundle directory.\n")
	b.WriteString("2. Never read .env, service.env, ~/.xocode/secrets, provider credential files, or raw config secrets.\n")
	b.WriteString("3. Do not run destructive repairs or database cleanup without my explicit confirmation.\n")
	b.WriteString("4. Help reproduce and diagnose the issue, suggest safe local fixes, and draft a redacted GitHub issue for tyk-swe/xocode if needed.\n")
	if summary.StartupError != "" {
		fmt.Fprintf(&b, "\nObserved startup error: %s\n", summary.StartupError)
	}
	return b.String()
}
