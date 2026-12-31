package provider

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/gofrs/flock"

	"github.com/tyk-swe/xocode/internal/domain"
)

const (
	DefaultReleaseFetchTimeout = 10 * time.Second
	DefaultVendorCmdTimeout    = 5 * time.Minute
	DefaultAutoUpdateSoak      = 24 * time.Hour
	DefaultNPMRegistryBaseURL  = "https://registry.npmjs.org"
	maxNPMMetadataBytes        = 4 << 20
)

var (
	ErrProviderBusy          = errors.New("provider has active turns in progress; retry after active turns finish")
	ErrIncompatibleCandidate = errors.New("candidate release is incompatible with xocode policy")
)

type VendorCLISpec struct {
	InstanceID      domain.ProviderInstanceID `json:"instanceId"`
	Driver          domain.ProviderDriverKind `json:"driver"`
	DisplayName     string                    `json:"displayName"`
	CLIName         string                    `json:"cliName"`
	Binary          string                    `json:"binary"`
	NPMPackage      string                    `json:"npmPackage"`
	HomebrewFormula string                    `json:"homebrewFormula"`
	Guidance        string                    `json:"guidance"`
}

var vendorCLISpecs = []VendorCLISpec{
	{
		InstanceID:      domain.DefaultInstanceIDForDriver(domain.DriverClaude),
		Driver:          domain.DriverClaude,
		DisplayName:     "Claude Code",
		CLIName:         "Claude",
		Binary:          "claude",
		NPMPackage:      "@anthropic-ai/claude-code",
		HomebrewFormula: "claude-code",
		Guidance:        "npm install -g @anthropic-ai/claude-code",
	},
	{
		InstanceID:      domain.DefaultInstanceIDForDriver(domain.DriverCodex),
		Driver:          domain.DriverCodex,
		DisplayName:     "Codex",
		CLIName:         "Codex",
		Binary:          "codex",
		NPMPackage:      "@openai/codex",
		HomebrewFormula: "codex",
		Guidance:        "npm install -g @openai/codex",
	},
	{
		InstanceID:      domain.DefaultInstanceIDForDriver(domain.DriverPi),
		Driver:          domain.DriverPi,
		DisplayName:     "Pi",
		CLIName:         "Pi",
		Binary:          "pi",
		NPMPackage:      "@mariozechner/pi-coding-agent",
		HomebrewFormula: "pi-coding-agent",
		Guidance:        "npm install -g @mariozechner/pi-coding-agent",
	},
}

func VendorCLISpecs() []VendorCLISpec {
	return slices.Clone(vendorCLISpecs)
}

func VendorCLISpecByID(id string) (VendorCLISpec, bool) {
	norm := strings.ToLower(strings.TrimSpace(id))
	for _, spec := range vendorCLISpecs {
		if string(spec.InstanceID) == norm || string(spec.Driver) == norm {
			return spec, true
		}
	}
	return VendorCLISpec{}, false
}

func VendorCLISpecByDriver(driver domain.ProviderDriverKind) (VendorCLISpec, bool) {
	for _, spec := range vendorCLISpecs {
		if spec.Driver == driver {
			return spec, true
		}
	}
	return VendorCLISpec{}, false
}

type ReleaseInfo struct {
	Version     string    `json:"version"`
	PublishedAt time.Time `json:"publishedAt,omitempty"`
	Source      string    `json:"source,omitempty"`
}

type ReleaseFetcher func(ctx context.Context, spec VendorCLISpec) (ReleaseInfo, error)

type VendorCommandRunner func(ctx context.Context, argv []string, env []string) (string, error)

type ActiveTurnChecker func(ctx context.Context, id domain.ProviderInstanceID, driver domain.ProviderDriverKind) (bool, error)

type VendorUpdateStatus struct {
	InstanceID             domain.ProviderInstanceID `json:"id"`
	Driver                 domain.ProviderDriverKind `json:"driver"`
	Name                   string                    `json:"name"`
	Installed              bool                      `json:"installed"`
	ExecutablePath         string                    `json:"executablePath,omitempty"`
	InstalledVersion       string                    `json:"installedVersion,omitempty"`
	InstalledCompatibility CompatibilityStatus       `json:"installedCompatibility,omitempty"`
	LatestVersion          string                    `json:"latestVersion,omitempty"`
	LatestPublishedAt      *time.Time                `json:"latestPublishedAt,omitempty"`
	LatestCompatibility    CompatibilityStatus       `json:"latestCompatibility,omitempty"`
	UpdateAvailable        bool                      `json:"updateAvailable"`
	BlockedReason          string                    `json:"blockedReason,omitempty"`
	PackageManagerHint     string                    `json:"packageManagerHint,omitempty"`
	CheckError             string                    `json:"checkError,omitempty"`
}

type VendorLifecycleRequest struct {
	InstanceID     domain.ProviderInstanceID
	Spec           VendorCLISpec
	Binary         string
	ExtraArgs      []string
	Env            []string
	UpgradeCommand []string
	TargetVersion  string
}

type VendorLifecycleResult struct {
	InstanceID      domain.ProviderInstanceID `json:"id"`
	Driver          domain.ProviderDriverKind `json:"driver"`
	Name            string                    `json:"name"`
	PreviousVersion string                    `json:"previousVersion,omitempty"`
	Version         string                    `json:"version"`
	Compatibility   CompatibilityStatus       `json:"compatibility,omitempty"`
	ExecutablePath  string                    `json:"executablePath,omitempty"`
	Command         []string                  `json:"command,omitempty"`
	Upgraded        bool                      `json:"upgraded"`
	Installed       bool                      `json:"installed"`
	Output          string                    `json:"output,omitempty"`
}

type UpgradeCoordinator struct {
	HomeDir      string
	Fetcher      ReleaseFetcher
	Runner       VendorCommandRunner
	ActiveTurns  ActiveTurnChecker
	Now          func() time.Time
	WaitTimeout  time.Duration
	PollInterval time.Duration

	mu    sync.Mutex
	locks map[domain.ProviderInstanceID]*sync.Mutex
}

func NewUpgradeCoordinator(homeDir string, httpClient *http.Client) *UpgradeCoordinator {
	client := cmp.Or(httpClient, &http.Client{Timeout: DefaultReleaseFetchTimeout})
	return &UpgradeCoordinator{
		HomeDir: homeDir,
		Fetcher: func(ctx context.Context, spec VendorCLISpec) (ReleaseInfo, error) {
			return FetchNPMRelease(ctx, client, DefaultNPMRegistryBaseURL, spec)
		},
		Runner:       RunVendorCommand,
		Now:          func() time.Time { return time.Now().UTC() },
		PollInterval: 50 * time.Millisecond,
		locks:        make(map[domain.ProviderInstanceID]*sync.Mutex),
	}
}

func (c *UpgradeCoordinator) providerMutex(id domain.ProviderInstanceID) *sync.Mutex {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.locks == nil {
		c.locks = make(map[domain.ProviderInstanceID]*sync.Mutex)
	}
	if m, ok := c.locks[id]; ok {
		return m
	}
	m := &sync.Mutex{}
	c.locks[id] = m
	return m
}

func (c *UpgradeCoordinator) acquireLock(ctx context.Context, id domain.ProviderInstanceID) (func(), error) {
	pm := c.providerMutex(id)
	pm.Lock()

	var fl *flock.Flock
	if strings.TrimSpace(c.HomeDir) != "" {
		lockDir := filepath.Join(c.HomeDir, "run")
		if err := os.MkdirAll(lockDir, 0o700); err != nil {
			pm.Unlock()
			return nil, fmt.Errorf("create provider upgrade lock dir: %w", err)
		}
		lockPath := filepath.Join(lockDir, fmt.Sprintf("provider-upgrade-%s.lock", sanitizeLockName(string(id))))
		fl = flock.New(lockPath)
		ok, err := fl.TryLockContext(ctx, 50*time.Millisecond)
		if err != nil {
			pm.Unlock()
			return nil, fmt.Errorf("acquire provider upgrade lock for %s: %w", id, err)
		}
		if !ok {
			pm.Unlock()
			return nil, fmt.Errorf("provider %q upgrade is already in progress", id)
		}
	}

	return func() {
		if fl != nil {
			_ = fl.Unlock()
		}
		pm.Unlock()
	}, nil
}

func sanitizeLockName(raw string) string {
	var b strings.Builder
	for _, r := range raw {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
	}
	return cmp.Or(b.String(), "provider")
}

func (c *UpgradeCoordinator) waitForIdleProvider(ctx context.Context, id domain.ProviderInstanceID, driver domain.ProviderDriverKind) error {
	if c.ActiveTurns == nil {
		return nil
	}
	busy, err := c.ActiveTurns(ctx, id, driver)
	if err != nil {
		return fmt.Errorf("check active turns for %s: %w", id, err)
	}
	if !busy {
		return nil
	}
	if c.WaitTimeout <= 0 {
		return fmt.Errorf("%w (%s)", ErrProviderBusy, id)
	}

	poll := c.PollInterval
	if poll <= 0 {
		poll = 50 * time.Millisecond
	}
	deadline := time.NewTimer(c.WaitTimeout)
	defer deadline.Stop()
	ticker := time.NewTicker(poll)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-deadline.C:
			return fmt.Errorf("%w (%s)", ErrProviderBusy, id)
		case <-ticker.C:
			stillBusy, checkErr := c.ActiveTurns(ctx, id, driver)
			if checkErr != nil {
				return fmt.Errorf("check active turns for %s: %w", id, checkErr)
			}
			if !stillBusy {
				return nil
			}
		}
	}
}

func (c *UpgradeCoordinator) CheckUpdate(ctx context.Context, req VendorLifecycleRequest) VendorUpdateStatus {
	id := cmp.Or(req.InstanceID, req.Spec.InstanceID)
	binary := cmp.Or(strings.TrimSpace(req.Binary), req.Spec.Binary)
	probe := ProbeCLI(ctx, ProbeCLISpec{
		InstanceID:  id,
		Driver:      req.Spec.Driver,
		DisplayName: req.Spec.DisplayName,
		CLIName:     req.Spec.CLIName,
		Binary:      binary,
		ExtraArgs:   req.ExtraArgs,
		Env:         req.Env,
	})

	status := VendorUpdateStatus{
		InstanceID:             id,
		Driver:                 req.Spec.Driver,
		Name:                   req.Spec.DisplayName,
		Installed:              probe.Installed,
		ExecutablePath:         probe.ExecutablePath,
		InstalledCompatibility: probe.Compatibility,
		PackageManagerHint:     probe.PackageManagerHint,
	}
	if parsed, ok := ExtractSemver(probe.Version); ok {
		status.InstalledVersion = parsed.String()
	} else if probe.Version != "" {
		status.InstalledVersion = probe.Version
	}

	if c.Fetcher == nil {
		status.CheckError = "release fetcher not configured"
		return status
	}

	fetchCtx, cancel := WithDefaultTimeout(ctx, DefaultReleaseFetchTimeout)
	defer cancel()
	rel, err := c.Fetcher(fetchCtx, req.Spec)
	if err != nil {
		status.CheckError = err.Error()
		return status
	}
	status.LatestVersion = strings.TrimSpace(rel.Version)
	if !rel.PublishedAt.IsZero() {
		ts := rel.PublishedAt.UTC()
		status.LatestPublishedAt = &ts
	}

	if compat, ok := EvaluateCompatibility(req.Spec.Driver, status.LatestVersion, probe.ExecutablePath); ok {
		status.LatestCompatibility = compat.Status
		if compat.Status.BlocksExecution() {
			status.BlockedReason = compat.PolicyDetail
			return status
		}
	}

	if IsNewerSemver(status.LatestVersion, status.InstalledVersion) {
		status.UpdateAvailable = true
	}
	return status
}

func (c *UpgradeCoordinator) Install(ctx context.Context, req VendorLifecycleRequest) (VendorLifecycleResult, error) {
	return c.executeLifecycle(ctx, req, false)
}

func (c *UpgradeCoordinator) Upgrade(ctx context.Context, req VendorLifecycleRequest) (VendorLifecycleResult, error) {
	return c.executeLifecycle(ctx, req, true)
}

func (c *UpgradeCoordinator) executeLifecycle(ctx context.Context, req VendorLifecycleRequest, isUpgrade bool) (VendorLifecycleResult, error) {
	id := cmp.Or(req.InstanceID, req.Spec.InstanceID)
	binary := cmp.Or(strings.TrimSpace(req.Binary), req.Spec.Binary)

	releaseLock, err := c.acquireLock(ctx, id)
	if err != nil {
		return VendorLifecycleResult{}, err
	}
	defer releaseLock()

	if err := c.waitForIdleProvider(ctx, id, req.Spec.Driver); err != nil {
		return VendorLifecycleResult{}, err
	}

	before := ProbeCLI(ctx, ProbeCLISpec{
		InstanceID:  id,
		Driver:      req.Spec.Driver,
		DisplayName: req.Spec.DisplayName,
		CLIName:     req.Spec.CLIName,
		Binary:      binary,
		ExtraArgs:   req.ExtraArgs,
		Env:         req.Env,
	})
	prevVersion := before.Version
	if parsed, ok := ExtractSemver(before.Version); ok {
		prevVersion = parsed.String()
	}

	candidateVersion := strings.TrimSpace(req.TargetVersion)
	if candidateVersion == "" && c.Fetcher != nil {
		fetchCtx, cancel := WithDefaultTimeout(ctx, DefaultReleaseFetchTimeout)
		rel, fetchErr := c.Fetcher(fetchCtx, req.Spec)
		cancel()
		if fetchErr != nil {
			if isUpgrade {
				return VendorLifecycleResult{}, fmt.Errorf("fetch latest %s release: %w", req.Spec.DisplayName, fetchErr)
			}
		} else {
			candidateVersion = strings.TrimSpace(rel.Version)
		}
	}

	if candidateVersion != "" {
		if compat, ok := EvaluateCompatibility(req.Spec.Driver, candidateVersion, before.ExecutablePath); ok && compat.Status.BlocksExecution() {
			return VendorLifecycleResult{}, fmt.Errorf("%w: %s %s is rated %s (%s)", ErrIncompatibleCandidate, req.Spec.DisplayName, candidateVersion, compat.Status, compat.PolicyDetail)
		}
		if isUpgrade && before.Installed && !before.Compatibility.BlocksExecution() && !IsNewerSemver(candidateVersion, prevVersion) {
			return VendorLifecycleResult{
				InstanceID:      id,
				Driver:          req.Spec.Driver,
				Name:            req.Spec.DisplayName,
				PreviousVersion: prevVersion,
				Version:         cmp.Or(prevVersion, candidateVersion),
				Compatibility:   before.Compatibility,
				ExecutablePath:  before.ExecutablePath,
				Upgraded:        false,
				Installed:       true,
			}, nil
		}
	}

	argv := buildVendorLifecycleArgv(req.Spec, before.ExecutablePath, req.UpgradeCommand, candidateVersion, isUpgrade)
	runner := c.Runner
	if runner == nil {
		runner = RunVendorCommand
	}
	output, err := runner(ctx, argv, req.Env)
	if err != nil {
		return VendorLifecycleResult{}, fmt.Errorf("run %s (%s): %w; manual install: %s", strings.Join(argv, " "), req.Spec.DisplayName, err, req.Spec.Guidance)
	}

	after := ProbeCLI(ctx, ProbeCLISpec{
		InstanceID:  id,
		Driver:      req.Spec.Driver,
		DisplayName: req.Spec.DisplayName,
		CLIName:     req.Spec.CLIName,
		Binary:      binary,
		ExtraArgs:   req.ExtraArgs,
		Env:         req.Env,
	})
	if !after.Installed {
		return VendorLifecycleResult{}, fmt.Errorf("%s CLI verification failed after running %q: %s", req.Spec.DisplayName, strings.Join(argv, " "), cmp.Or(after.Error, after.Detail))
	}
	if after.Compatibility.BlocksExecution() {
		return VendorLifecycleResult{}, fmt.Errorf("%w: verified %s version %s is rated %s (%s)", ErrIncompatibleCandidate, req.Spec.DisplayName, after.Version, after.Compatibility, after.PolicyDetail)
	}

	verifiedVersion := after.Version
	if parsed, ok := ExtractSemver(after.Version); ok {
		verifiedVersion = parsed.String()
	}
	return VendorLifecycleResult{
		InstanceID:      id,
		Driver:          req.Spec.Driver,
		Name:            req.Spec.DisplayName,
		PreviousVersion: prevVersion,
		Version:         cmp.Or(verifiedVersion, candidateVersion),
		Compatibility:   after.Compatibility,
		ExecutablePath:  after.ExecutablePath,
		Command:         argv,
		Upgraded:        isUpgrade,
		Installed:       true,
		Output:          output,
	}, nil
}

func buildVendorLifecycleArgv(spec VendorCLISpec, execPath string, customCmd []string, targetVersion string, isUpgrade bool) []string {
	if len(customCmd) > 0 {
		out := make([]string, len(customCmd))
		for i, part := range customCmd {
			out[i] = strings.ReplaceAll(part, "{version}", targetVersion)
		}
		return out
	}
	if isUpgrade && detectPackageManagerHint(execPath, spec.HomebrewFormula) != "" {
		return []string{"brew", "upgrade", spec.HomebrewFormula}
	}
	pkg := spec.NPMPackage
	if targetVersion != "" {
		pkg = pkg + "@" + targetVersion
	} else {
		pkg = pkg + "@latest"
	}
	return []string{"npm", "install", "-g", pkg}
}

func RunVendorCommand(ctx context.Context, argv []string, env []string) (string, error) {
	if len(argv) == 0 {
		return "", errors.New("empty vendor command")
	}
	cmdCtx, cancel := WithDefaultTimeout(ctx, DefaultVendorCmdTimeout)
	defer cancel()
	cmd := exec.CommandContext(cmdCtx, argv[0], argv[1:]...)
	if effectiveEnv := EnsureBaseEnv(env); len(effectiveEnv) > 0 {
		cmd.Env = effectiveEnv
	}
	out, err := cmd.CombinedOutput()
	trimmed := strings.TrimSpace(string(out))
	if err != nil {
		if trimmed != "" {
			return trimmed, fmt.Errorf("%w (%s)", err, trimmed)
		}
		return "", err
	}
	return trimmed, nil
}

type npmPackageMetadata struct {
	DistTags map[string]string `json:"dist-tags"`
	Time     map[string]string `json:"time"`
}

func FetchNPMRelease(ctx context.Context, httpClient *http.Client, baseURL string, spec VendorCLISpec) (ReleaseInfo, error) {
	if strings.TrimSpace(spec.NPMPackage) == "" {
		return ReleaseInfo{}, fmt.Errorf("no npm package configured for %s", spec.DisplayName)
	}
	client := cmp.Or(httpClient, &http.Client{Timeout: DefaultReleaseFetchTimeout})
	endpoint := strings.TrimRight(cmp.Or(strings.TrimSpace(baseURL), DefaultNPMRegistryBaseURL), "/") + "/" + url.PathEscape(spec.NPMPackage)

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return ReleaseInfo{}, err
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "xocode")

	resp, err := client.Do(req)
	if err != nil {
		return ReleaseInfo{}, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return ReleaseInfo{}, fmt.Errorf("npm registry returned HTTP %d for %s", resp.StatusCode, spec.NPMPackage)
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxNPMMetadataBytes))
	if err != nil {
		return ReleaseInfo{}, err
	}
	var meta npmPackageMetadata
	if err := json.Unmarshal(body, &meta); err != nil {
		return ReleaseInfo{}, fmt.Errorf("parse npm metadata for %s: %w", spec.NPMPackage, err)
	}
	latest := strings.TrimSpace(meta.DistTags["latest"])
	if latest == "" {
		return ReleaseInfo{}, fmt.Errorf("npm metadata for %s missing dist-tags.latest", spec.NPMPackage)
	}

	var publishedAt time.Time
	if rawTime := strings.TrimSpace(meta.Time[latest]); rawTime != "" {
		if parsed, parseErr := time.Parse(time.RFC3339, rawTime); parseErr == nil {
			publishedAt = parsed.UTC()
		}
	}

	return ReleaseInfo{
		Version:     latest,
		PublishedAt: publishedAt,
		Source:      "npm",
	}, nil
}

func IsNewerSemver(candidate, installed string) bool {
	candVer, okCand := ExtractSemver(candidate)
	if !okCand {
		return false
	}
	instVer, okInst := ExtractSemver(installed)
	if !okInst {
		return true
	}
	return CompareSemver(candVer, instVer) > 0
}

type AutoUpdateDecisionInput struct {
	Enabled          bool
	Driver           domain.ProviderDriverKind
	ExecutablePath   string
	InstalledVersion string
	Candidate        ReleaseInfo
	HasActiveTurns   bool
	SoakWindow       time.Duration
	Now              time.Time
}

type AutoUpdateDecision struct {
	Allow  bool
	Reason string
}

func ShouldAutoUpdate(in AutoUpdateDecisionInput) AutoUpdateDecision {
	if !in.Enabled {
		return AutoUpdateDecision{Allow: false, Reason: "auto-update disabled"}
	}
	if in.HasActiveTurns {
		return AutoUpdateDecision{Allow: false, Reason: "provider has active turns"}
	}
	if !IsNewerSemver(in.Candidate.Version, in.InstalledVersion) {
		return AutoUpdateDecision{Allow: false, Reason: "already up to date"}
	}
	if compat, ok := EvaluateCompatibility(in.Driver, in.Candidate.Version, in.ExecutablePath); ok && compat.Status.BlocksExecution() {
		return AutoUpdateDecision{Allow: false, Reason: fmt.Sprintf("candidate %s is rated %s", in.Candidate.Version, compat.Status)}
	}
	soak := in.SoakWindow
	if soak <= 0 {
		soak = DefaultAutoUpdateSoak
	}
	now := in.Now
	if now.IsZero() {
		now = time.Now().UTC()
	}
	if in.Candidate.PublishedAt.IsZero() {
		return AutoUpdateDecision{Allow: false, Reason: "candidate release timestamp unavailable"}
	}
	age := now.Sub(in.Candidate.PublishedAt)
	if age < soak {
		return AutoUpdateDecision{Allow: false, Reason: fmt.Sprintf("candidate %s is still within %s soak window", in.Candidate.Version, soak)}
	}
	return AutoUpdateDecision{Allow: true, Reason: "eligible"}
}
