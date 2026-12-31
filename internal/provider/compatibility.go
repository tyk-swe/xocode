package provider

import (
	"cmp"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/tyk-swe/xocode/internal/domain"
)

type CompatibilityStatus string

const (
	CompatibilitySupported   CompatibilityStatus = "supported"
	CompatibilityGraceful    CompatibilityStatus = "graceful"
	CompatibilityUnsupported CompatibilityStatus = "unsupported"
	CompatibilityBroken      CompatibilityStatus = "broken"
)

const FailureIncompatibleCLIVersion = "incompatible_cli_version"

func (s CompatibilityStatus) BlocksExecution() bool {
	return s == CompatibilityBroken || s == CompatibilityUnsupported
}

type Semver struct {
	Major      int
	Minor      int
	Patch      int
	majorStr   string
	minorStr   string
	patchStr   string
	Prerelease string
	Build      string
	Raw        string
}

func (v Semver) majorDecimal() string {
	if v.majorStr != "" {
		return v.majorStr
	}
	return strconv.Itoa(v.Major)
}

func (v Semver) minorDecimal() string {
	if v.minorStr != "" {
		return v.minorStr
	}
	return strconv.Itoa(v.Minor)
}

func (v Semver) patchDecimal() string {
	if v.patchStr != "" {
		return v.patchStr
	}
	return strconv.Itoa(v.Patch)
}

func (v Semver) String() string {
	base := fmt.Sprintf("%s.%s.%s", v.majorDecimal(), v.minorDecimal(), v.patchDecimal())
	if v.Prerelease != "" {
		base += "-" + v.Prerelease
	}
	if v.Build != "" {
		base += "+" + v.Build
	}
	return base
}

func ParseSemver(token string) (Semver, bool) {
	trimmed := strings.TrimSpace(token)
	tok := strings.TrimPrefix(trimmed, "v")
	if tok == "" {
		return Semver{}, false
	}

	coreAndPre := tok
	build := ""
	if beforeBuild, afterBuild, hasBuild := strings.Cut(tok, "+"); hasBuild {
		if afterBuild == "" || strings.Contains(afterBuild, "+") {
			return Semver{}, false
		}
		for _, ident := range strings.Split(afterBuild, ".") {
			if !isValidSemverIdent(ident, false) {
				return Semver{}, false
			}
		}
		build = afterBuild
		coreAndPre = beforeBuild
	}

	core := coreAndPre
	prerelease := ""
	if beforePre, afterPre, hasPre := strings.Cut(coreAndPre, "-"); hasPre {
		if afterPre == "" {
			return Semver{}, false
		}
		for _, ident := range strings.Split(afterPre, ".") {
			if !isValidSemverIdent(ident, true) {
				return Semver{}, false
			}
		}
		prerelease = afterPre
		core = beforePre
	}

	parts := strings.Split(core, ".")
	if len(parts) != 3 {
		return Semver{}, false
	}
	nums := make([]int, 3)
	for i, part := range parts {
		if !isDigitsOnly(part) || (len(part) > 1 && part[0] == '0') {
			return Semver{}, false
		}
		if n, err := strconv.Atoi(part); err == nil {
			nums[i] = n
		}
	}

	return Semver{
		Major:      nums[0],
		Minor:      nums[1],
		Patch:      nums[2],
		majorStr:   parts[0],
		minorStr:   parts[1],
		patchStr:   parts[2],
		Prerelease: prerelease,
		Build:      build,
		Raw:        trimmed,
	}, true
}

func ExtractSemver(raw string) (Semver, bool) {
	for _, field := range strings.Fields(raw) {
		cleaned := strings.Trim(field, "(),;[]")
		if v, ok := ParseSemver(cleaned); ok {
			return v, true
		}
	}
	return Semver{}, false
}

func compareDecimalStrings(a, b string) int {
	if c := cmp.Compare(len(a), len(b)); c != 0 {
		return c
	}
	return cmp.Compare(a, b)
}

func CompareSemver(a, b Semver) int {
	if c := compareDecimalStrings(a.majorDecimal(), b.majorDecimal()); c != 0 {
		return c
	}
	if c := compareDecimalStrings(a.minorDecimal(), b.minorDecimal()); c != 0 {
		return c
	}
	if c := compareDecimalStrings(a.patchDecimal(), b.patchDecimal()); c != 0 {
		return c
	}
	if a.Prerelease == b.Prerelease {
		return 0
	}
	if a.Prerelease == "" {
		return 1
	}
	if b.Prerelease == "" {
		return -1
	}
	aParts := strings.Split(a.Prerelease, ".")
	bParts := strings.Split(b.Prerelease, ".")
	limit := min(len(aParts), len(bParts))
	for i := 0; i < limit; i++ {
		if aParts[i] == bParts[i] {
			continue
		}
		aNum := isDigitsOnly(aParts[i])
		bNum := isDigitsOnly(bParts[i])
		switch {
		case aNum && bNum:
			return compareDecimalStrings(aParts[i], bParts[i])
		case aNum:
			return -1
		case bNum:
			return 1
		default:
			return cmp.Compare(aParts[i], bParts[i])
		}
	}
	return cmp.Compare(len(aParts), len(bParts))
}

func isDigitsOnly(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func isSemverIdentChar(b byte) bool {
	return (b >= '0' && b <= '9') || (b >= 'A' && b <= 'Z') || (b >= 'a' && b <= 'z') || b == '-'
}

func isValidSemverIdent(s string, rejectNumericLeadingZero bool) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if !isSemverIdentChar(s[i]) {
			return false
		}
	}
	if rejectNumericLeadingZero && isDigitsOnly(s) && len(s) > 1 && s[0] == '0' {
		return false
	}
	return true
}

type BrokenVersionRange struct {
	Min          Semver
	MaxExclusive Semver
	Reason       string
}

func (r BrokenVersionRange) Contains(v Semver) bool {
	return CompareSemver(v, r.Min) >= 0 && CompareSemver(v, r.MaxExclusive) < 0
}

type CompatibilityPolicy struct {
	Driver          domain.ProviderDriverKind
	CLIName         string
	InstanceID      domain.ProviderInstanceID
	HomebrewFormula string
	MinSupported    Semver
	MinGraceful     Semver
	BrokenRanges    []BrokenVersionRange
}

type CompatibilityResult struct {
	Status             CompatibilityStatus `json:"status"`
	ParsedVersion      string              `json:"parsedVersion,omitempty"`
	PolicyDetail       string              `json:"policyDetail,omitempty"`
	Remediation        string              `json:"remediation,omitempty"`
	PackageManagerHint string              `json:"packageManagerHint,omitempty"`
	UpgradeCommand     string              `json:"upgradeCommand,omitempty"`
}

var vendorCompatibilityPolicies = map[domain.ProviderDriverKind]CompatibilityPolicy{
	domain.DriverClaude: {
		Driver:          domain.DriverClaude,
		CLIName:         "Claude",
		InstanceID:      domain.DefaultInstanceIDForDriver(domain.DriverClaude),
		HomebrewFormula: "claude-code",
		MinSupported:    Semver{Major: 2, Minor: 0, Patch: 0},
		MinGraceful:     Semver{Major: 1, Minor: 0, Patch: 0},
		BrokenRanges: []BrokenVersionRange{
			{
				Min:          Semver{Major: 2, Minor: 0, Patch: 0},
				MaxExclusive: Semver{Major: 2, Minor: 0, Patch: 1},
				Reason:       "Claude CLI 2.0.0 has a known stream-json framing regression",
			},
		},
	},
	domain.DriverCodex: {
		Driver:          domain.DriverCodex,
		CLIName:         "Codex",
		InstanceID:      domain.DefaultInstanceIDForDriver(domain.DriverCodex),
		HomebrewFormula: "codex",
		MinSupported:    Semver{Major: 0, Minor: 100, Patch: 0},
		MinGraceful:     Semver{Major: 0, Minor: 50, Patch: 0},
		BrokenRanges: []BrokenVersionRange{
			{
				Min:          Semver{Major: 0, Minor: 98, Patch: 0},
				MaxExclusive: Semver{Major: 0, Minor: 99, Patch: 0},
				Reason:       "Codex CLI 0.98.x has a known app-server handshake regression",
			},
		},
	},
	domain.DriverPi: {
		Driver:          domain.DriverPi,
		CLIName:         "Pi",
		InstanceID:      domain.DefaultInstanceIDForDriver(domain.DriverPi),
		HomebrewFormula: "pi-coding-agent",
		MinSupported:    Semver{Major: 0, Minor: 50, Patch: 0},
		MinGraceful:     Semver{Major: 0, Minor: 30, Patch: 0},
		BrokenRanges: []BrokenVersionRange{
			{
				Min:          Semver{Major: 0, Minor: 49, Patch: 0},
				MaxExclusive: Semver{Major: 0, Minor: 50, Patch: 0},
				Reason:       "Pi CLI 0.49.x has a known RPC framing regression",
			},
		},
	},
}

func CompatibilityPolicyFor(driver domain.ProviderDriverKind) (CompatibilityPolicy, bool) {
	policy, ok := vendorCompatibilityPolicies[driver]
	return policy, ok
}

func EvaluateCompatibility(driver domain.ProviderDriverKind, rawVersion, execPath string) (CompatibilityResult, bool) {
	policy, ok := CompatibilityPolicyFor(driver)
	if !ok {
		return CompatibilityResult{}, false
	}
	return EvaluateCompatibilityWithPolicy(policy, rawVersion, execPath), true
}

func EvaluateCompatibilityWithPolicy(policy CompatibilityPolicy, rawVersion, execPath string) CompatibilityResult {
	upgradeCmd := fmt.Sprintf("xocode provider upgrade %s", policy.InstanceID)
	pkgHint := detectPackageManagerHint(execPath, policy.HomebrewFormula)

	parsed, ok := ExtractSemver(rawVersion)
	if !ok {
		return CompatibilityResult{
			Status:             CompatibilityUnsupported,
			PolicyDetail:       fmt.Sprintf("%s CLI version output is unrecognized (%q)", policy.CLIName, strings.TrimSpace(rawVersion)),
			Remediation:        formatRemediation(upgradeCmd, pkgHint),
			PackageManagerHint: pkgHint,
			UpgradeCommand:     upgradeCmd,
		}
	}

	parsedStr := parsed.String()
	for _, broken := range policy.BrokenRanges {
		if broken.Contains(parsed) {
			reason := cmp.Or(strings.TrimSpace(broken.Reason), fmt.Sprintf("%s CLI %s is known to be broken", policy.CLIName, parsedStr))
			return CompatibilityResult{
				Status:             CompatibilityBroken,
				ParsedVersion:      parsedStr,
				PolicyDetail:       reason,
				Remediation:        formatRemediation(upgradeCmd, pkgHint),
				PackageManagerHint: pkgHint,
				UpgradeCommand:     upgradeCmd,
			}
		}
	}

	if CompareSemver(parsed, policy.MinGraceful) < 0 {
		return CompatibilityResult{
			Status:             CompatibilityUnsupported,
			ParsedVersion:      parsedStr,
			PolicyDetail:       fmt.Sprintf("%s CLI %s is unsupported (minimum %s, recommended >= %s)", policy.CLIName, parsedStr, policy.MinGraceful.String(), policy.MinSupported.String()),
			Remediation:        formatRemediation(upgradeCmd, pkgHint),
			PackageManagerHint: pkgHint,
			UpgradeCommand:     upgradeCmd,
		}
	}

	if CompareSemver(parsed, policy.MinSupported) < 0 {
		return CompatibilityResult{
			Status:             CompatibilityGraceful,
			ParsedVersion:      parsedStr,
			PolicyDetail:       fmt.Sprintf("%s CLI %s is in graceful compatibility mode (recommended >= %s)", policy.CLIName, parsedStr, policy.MinSupported.String()),
			Remediation:        formatRemediation(upgradeCmd, pkgHint),
			PackageManagerHint: pkgHint,
			UpgradeCommand:     upgradeCmd,
		}
	}

	return CompatibilityResult{
		Status:             CompatibilitySupported,
		ParsedVersion:      parsedStr,
		PolicyDetail:       fmt.Sprintf("%s CLI %s meets minimum supported version %s", policy.CLIName, parsedStr, policy.MinSupported.String()),
		PackageManagerHint: pkgHint,
		UpgradeCommand:     upgradeCmd,
	}
}

func formatRemediation(upgradeCmd, pkgHint string) string {
	base := fmt.Sprintf("Run `%s` to upgrade.", upgradeCmd)
	if strings.TrimSpace(pkgHint) == "" {
		return base
	}
	return base + " " + pkgHint
}

func detectPackageManagerHint(execPath, homebrewFormula string) string {
	cleaned := filepath.ToSlash(strings.TrimSpace(execPath))
	if cleaned == "" || strings.TrimSpace(homebrewFormula) == "" {
		return ""
	}
	isHomebrew := strings.Contains(cleaned, "/opt/homebrew/") ||
		strings.Contains(cleaned, "/usr/local/Cellar/") ||
		strings.Contains(cleaned, "/home/linuxbrew/.linuxbrew/")
	if !isHomebrew {
		return ""
	}
	return fmt.Sprintf("Homebrew install detected; if upgrades report already up-to-date, run `brew update && brew upgrade %s` to refresh stale Homebrew metadata.", homebrewFormula)
}

type versionGateCacheKey struct {
	driver    domain.ProviderDriverKind
	execPath  string
	modTime   int64
	size      int64
	extraArgs string
}

var (
	versionGateCacheMu sync.RWMutex
	versionGateCache   = map[versionGateCacheKey]CompatibilityResult{}
)

func ValidateSessionCompatibility(ctx context.Context, spec ProbeCLISpec) error {
	policy, ok := CompatibilityPolicyFor(spec.Driver)
	if !ok {
		return nil
	}

	execPath, err := ResolveExecutable(spec.Binary)
	if err != nil {
		return nil
	}

	useCache := !isTestHarnessArgs(spec.ExtraArgs)
	var cacheKey versionGateCacheKey
	if useCache {
		if fi, statErr := os.Stat(execPath); statErr == nil {
			cacheKey = versionGateCacheKey{
				driver:    spec.Driver,
				execPath:  execPath,
				modTime:   fi.ModTime().UnixNano(),
				size:      fi.Size(),
				extraArgs: strings.Join(spec.ExtraArgs, "\x00"),
			}
			versionGateCacheMu.RLock()
			cached, hit := versionGateCache[cacheKey]
			versionGateCacheMu.RUnlock()
			if hit {
				return compatibilityGateError(policy.Driver, cached)
			}
		} else {
			useCache = false
		}
	}

	probeCtx, cancel := WithDefaultTimeout(ctx, 5*time.Second)
	defer cancel()
	version, err := ProbeVersion(probeCtx, execPath, spec.ExtraArgs, spec.Env)
	if err != nil {
		return nil
	}

	result := EvaluateCompatibilityWithPolicy(policy, version, execPath)
	if useCache {
		versionGateCacheMu.Lock()
		versionGateCache[cacheKey] = result
		versionGateCacheMu.Unlock()
	}
	return compatibilityGateError(policy.Driver, result)
}

func compatibilityGateError(driver domain.ProviderDriverKind, result CompatibilityResult) error {
	if !result.Status.BlocksExecution() {
		return nil
	}
	msg := result.PolicyDetail
	if result.Remediation != "" {
		msg = fmt.Sprintf("%s. %s", strings.TrimSuffix(msg, "."), result.Remediation)
	}
	return &AdapterError{
		Driver:              driver,
		Code:                FailureIncompatibleCLIVersion,
		Class:               domain.FailureClassValidationError,
		Message:             msg,
		Retryable:           false,
		RefusedBeforePrompt: true,
	}
}
