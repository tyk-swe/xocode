package provider

import (
	"fmt"
	"math/big"
	"regexp"
	"strconv"
	"strings"

	"github.com/tyk-swe/xocode/internal/domain"
)

type CompatibilityStatus string

const (
	CompatibilitySupported   CompatibilityStatus = "supported"
	CompatibilityGraceful    CompatibilityStatus = "graceful"
	CompatibilityUnsupported CompatibilityStatus = "unsupported"
	CompatibilityBroken      CompatibilityStatus = "broken"
	CompatibilityUnknown     CompatibilityStatus = "unknown"
)

type CompatibilityRange struct {
	Range  string              `json:"range"`
	Status CompatibilityStatus `json:"status"`
}

type CompatibilityPolicy struct {
	Driver             domain.ProviderDriverKind `json:"driver"`
	VersionPattern     string                    `json:"versionPattern,omitempty"`
	RecommendedRange   string                    `json:"recommendedRange,omitempty"`
	RecommendedVersion string                    `json:"recommendedVersion,omitempty"`
	Ranges             []CompatibilityRange      `json:"ranges"`
}

type CompatibilityAdvisory struct {
	Status             CompatibilityStatus `json:"status"`
	Message            string              `json:"message,omitempty"`
	RecommendedVersion string              `json:"recommendedVersion,omitempty"`
	RecommendedRange   string              `json:"recommendedRange,omitempty"`
}

var (
	semverNumberPattern    = regexp.MustCompile(`^\d+$`)
	stableVersionPattern   = regexp.MustCompile(`^\d+\.\d+\.\d+$`)
	looseVersionPattern    = regexp.MustCompile(`^(\d+)(?:\.(\d+))?(?:\.(\d+))?(?:-[0-9A-Za-z.-]+)?(?:\+[0-9A-Za-z-]+(?:\.[0-9A-Za-z-]+)*)?$`)
	operatorSpacingPattern = regexp.MustCompile(`(\^|>=|>|<=|<|=)\s+(v?\d)`)
	comparatorPattern      = regexp.MustCompile(`^(\^|>=|>|<=|<|=)?\s*v?(\d+(?:\.\d+){0,2})$`)
	targetVersionPattern   = regexp.MustCompile(`^(\d+)(?:\.(\d+))?(?:\.(\d+))?$`)
)

type parsedSemver struct {
	major      int
	minor      int
	patch      int
	prerelease []string
}

func NormalizeSemverVersion(version string) string {
	withoutBuild, _, _ := strings.Cut(strings.TrimSpace(version), "+")
	mainPart, prerelease, hasPre := strings.Cut(withoutBuild, "-")
	rawSegments := strings.Split(mainPart, ".")
	segments := make([]string, 0, 3)
	for _, seg := range rawSegments {
		trimmed := strings.TrimSpace(seg)
		if trimmed != "" {
			segments = append(segments, trimmed)
		}
	}
	for len(segments) > 0 && len(segments) < 3 {
		segments = append(segments, "0")
	}
	joined := strings.Join(segments, ".")
	if hasPre && prerelease != "" {
		return joined + "-" + prerelease
	}
	return joined
}

func parseSemver(value string) (parsedSemver, bool) {
	normalized := strings.TrimPrefix(NormalizeSemverVersion(value), "v")
	mainPart, prePart, _ := strings.Cut(normalized, "-")
	segments := strings.Split(mainPart, ".")
	if len(segments) != 3 {
		return parsedSemver{}, false
	}
	for _, seg := range segments {
		if !semverNumberPattern.MatchString(seg) {
			return parsedSemver{}, false
		}
	}
	major, err1 := strconv.Atoi(segments[0])
	minor, err2 := strconv.Atoi(segments[1])
	patch, err3 := strconv.Atoi(segments[2])
	if err1 != nil || err2 != nil || err3 != nil {
		return parsedSemver{}, false
	}
	var prerelease []string
	if prePart != "" {
		for _, seg := range strings.Split(prePart, ".") {
			if trimmed := strings.TrimSpace(seg); trimmed != "" {
				prerelease = append(prerelease, trimmed)
			}
		}
	}
	return parsedSemver{
		major:      major,
		minor:      minor,
		patch:      patch,
		prerelease: prerelease,
	}, true
}

func comparePrereleaseIdentifier(left, right string) int {
	leftNum := semverNumberPattern.MatchString(left)
	rightNum := semverNumberPattern.MatchString(right)
	if leftNum && rightNum {
		l, lok := new(big.Int).SetString(left, 10)
		r, rok := new(big.Int).SetString(right, 10)
		if lok && rok {
			return l.Cmp(r)
		}
	}
	if leftNum {
		return -1
	}
	if rightNum {
		return 1
	}
	return strings.Compare(left, right)
}

func CompareSemverVersions(left, right string) int {
	pl, lok := parseSemver(left)
	pr, rok := parseSemver(right)
	if !lok || !rok {
		return strings.Compare(left, right)
	}
	if pl.major != pr.major {
		return compareInt(pl.major, pr.major)
	}
	if pl.minor != pr.minor {
		return compareInt(pl.minor, pr.minor)
	}
	if pl.patch != pr.patch {
		return compareInt(pl.patch, pr.patch)
	}
	if len(pl.prerelease) == 0 && len(pr.prerelease) == 0 {
		return 0
	}
	if len(pl.prerelease) == 0 {
		return 1
	}
	if len(pr.prerelease) == 0 {
		return -1
	}
	limit := max(len(pl.prerelease), len(pr.prerelease))
	for i := range limit {
		if i >= len(pl.prerelease) {
			return -1
		}
		if i >= len(pr.prerelease) {
			return 1
		}
		if cmp := comparePrereleaseIdentifier(pl.prerelease[i], pr.prerelease[i]); cmp != 0 {
			return cmp
		}
	}
	return 0
}

func compareInt(a, b int) int {
	if a < b {
		return -1
	}
	if a > b {
		return 1
	}
	return 0
}

func SatisfiesSemverRange(rawVersion, rangeExpr string) bool {
	normalized := strings.TrimPrefix(strings.TrimSpace(rawVersion), "v")
	verMatch := looseVersionPattern.FindStringSubmatch(normalized)
	if verMatch == nil {
		return false
	}
	vMajor, _ := strconv.Atoi(verMatch[1])
	vMinor, _ := strconv.Atoi(verMatch[2])
	vPatch, _ := strconv.Atoi(verMatch[3])

	for _, group := range strings.Split(rangeExpr, "||") {
		collapsed := operatorSpacingPattern.ReplaceAllString(strings.TrimSpace(group), "$1$2")
		comparators := strings.Fields(collapsed)
		if len(comparators) == 0 {
			continue
		}
		if matchesAllComparators(vMajor, vMinor, vPatch, comparators) {
			return true
		}
	}
	return false
}

func matchesAllComparators(vMajor, vMinor, vPatch int, comparators []string) bool {
	for _, comp := range comparators {
		match := comparatorPattern.FindStringSubmatch(strings.TrimSpace(comp))
		if match == nil {
			return false
		}
		targetMatch := targetVersionPattern.FindStringSubmatch(match[2])
		if targetMatch == nil {
			return false
		}
		tMajor, _ := strconv.Atoi(targetMatch[1])
		tMinor, _ := strconv.Atoi(targetMatch[2])
		tPatch, _ := strconv.Atoi(targetMatch[3])

		compared := compareTriple(vMajor, vMinor, vPatch, tMajor, tMinor, tPatch)
		op := match[1]
		if op == "" {
			op = "="
		}
		switch op {
		case "^":
			if compared < 0 {
				return false
			}
			if tMajor > 0 || targetMatch[2] == "" {
				if vMajor != tMajor {
					return false
				}
			} else if tMinor > 0 || targetMatch[3] == "" {
				if vMajor != 0 || vMinor != tMinor {
					return false
				}
			} else if vMajor != 0 || vMinor != 0 || vPatch != tPatch {
				return false
			}
		case ">=":
			if compared < 0 {
				return false
			}
		case ">":
			if compared <= 0 {
				return false
			}
		case "<=":
			if compared > 0 {
				return false
			}
		case "<":
			if compared >= 0 {
				return false
			}
		case "=":
			if compared != 0 {
				return false
			}
		default:
			return false
		}
	}
	return true
}

func compareTriple(a1, a2, a3, b1, b2, b3 int) int {
	if a1 != b1 {
		return compareInt(a1, b1)
	}
	if a2 != b2 {
		return compareInt(a2, b2)
	}
	return compareInt(a3, b3)
}

func DefaultCompatibilityPolicies() []CompatibilityPolicy {
	return []CompatibilityPolicy{
		{
			Driver:           domain.DriverCodex,
			RecommendedRange: ">=0.159.0",
			Ranges: []CompatibilityRange{
				{Range: ">=0.156.0", Status: CompatibilitySupported},
				{Range: ">=0.149.0 <0.156.0", Status: CompatibilityUnsupported},
				{Range: "<0.149.0", Status: CompatibilityBroken},
			},
		},
		{
			Driver:           domain.DriverClaude,
			RecommendedRange: ">=2.1.301",
			Ranges: []CompatibilityRange{
				{Range: ">=2.1.280", Status: CompatibilitySupported},
				{Range: ">=2.1.111 <2.1.280", Status: CompatibilityGraceful},
				{Range: "<2.1.111", Status: CompatibilityUnsupported},
			},
		},
		{
			Driver:           domain.ProviderDriverKind("cursor"),
			VersionPattern:   `^(\d{4}\.\d{2}\.\d{2})-[a-f0-9]+$`,
			RecommendedRange: ">=2026.05.09",
			Ranges: []CompatibilityRange{
				{Range: ">=2026.05.09", Status: CompatibilitySupported},
				{Range: "<2026.05.09", Status: CompatibilityUnknown},
			},
		},
		{
			Driver:           domain.DriverGrok,
			RecommendedRange: ">=1.0.13",
			Ranges: []CompatibilityRange{
				{Range: ">=1.0.13", Status: CompatibilitySupported},
				{Range: "<1.0.13", Status: CompatibilityBroken},
			},
		},
		{
			Driver:           domain.DriverOpenCode,
			VersionPattern:   `^(\d+\.\d+\.\d+)(?:-[0-9A-Za-z.-]+)?(?:\+[0-9A-Za-z.-]+)?$`,
			RecommendedRange: ">=2.0.18",
			Ranges: []CompatibilityRange{
				{Range: ">=2.0.18", Status: CompatibilitySupported},
				{Range: ">=2.0.0 <2.0.18", Status: CompatibilityUnsupported},
				{Range: ">=1.14.19 <2.0.0", Status: CompatibilityGraceful},
				{Range: "<1.14.19", Status: CompatibilityBroken},
			},
		},
		{
			Driver:           domain.DriverAntigravity,
			VersionPattern:   `^(?:agy_acp_server_)?(\d+\.\d+\.\d+)(?:-[0-9A-Za-z.-]+)?$`,
			RecommendedRange: ">=1.5.12 <2",
			Ranges: []CompatibilityRange{
				{Range: ">=1.5.0 <2", Status: CompatibilitySupported},
				{Range: "<1.5.0", Status: CompatibilityBroken},
			},
		},
		{
			Driver:           domain.DriverKiro,
			RecommendedRange: ">=2.27.0",
			Ranges: []CompatibilityRange{
				{Range: ">=2.27.0", Status: CompatibilitySupported},
			},
		},
		{
			Driver:           domain.DriverPi,
			RecommendedRange: ">=1.0.0",
			Ranges: []CompatibilityRange{
				{Range: ">=0.84.3", Status: CompatibilitySupported},
				{Range: "<0.84.3", Status: CompatibilityBroken},
			},
		},
		{
			Driver:           domain.DriverMuse,
			VersionPattern:   `^(\d+\.\d+\.\d+)-R\d+(?:\.\d+)?$`,
			RecommendedRange: ">=1.4.2",
			Ranges: []CompatibilityRange{
				{Range: ">=1.4.2", Status: CompatibilitySupported},
				{Range: "<1.4.2", Status: CompatibilityUnknown},
			},
		},
		{
			Driver:           domain.DriverFx,
			RecommendedRange: ">=0.0.13",
			Ranges: []CompatibilityRange{
				{Range: ">=0.0.13", Status: CompatibilitySupported},
				{Range: "<0.0.13", Status: CompatibilityUnsupported},
			},
		},
	}
}

func normalizeCompatibilityDriver(driver domain.ProviderDriverKind) domain.ProviderDriverKind {
	if driver == "claudeAgent" {
		return domain.DriverClaude
	}
	return driver
}

func ResolveCompatibility(driver domain.ProviderDriverKind, version string, policies ...CompatibilityPolicy) *CompatibilityAdvisory {
	list := policies
	if len(list) == 0 {
		list = DefaultCompatibilityPolicies()
	}
	canonicalDriver := normalizeCompatibilityDriver(driver)
	var policy *CompatibilityPolicy
	for i := range list {
		if normalizeCompatibilityDriver(list[i].Driver) == canonicalDriver {
			policy = &list[i]
			break
		}
	}
	if policy == nil {
		return nil
	}

	unprefixed := strings.TrimPrefix(strings.TrimSpace(version), "v")
	stable := unprefixed
	if policy.VersionPattern != "" {
		if re, err := regexp.Compile(policy.VersionPattern); err == nil {
			if m := re.FindStringSubmatch(unprefixed); len(m) > 1 && m[1] != "" {
				stable = m[1]
			}
		}
	}

	status := CompatibilityUnknown
	if stable != "" && stableVersionPattern.MatchString(stable) {
		for _, entry := range policy.Ranges {
			if SatisfiesSemverRange(stable, entry.Range) {
				status = entry.Status
				break
			}
		}
	}

	var baseMessage string
	switch status {
	case CompatibilityBroken:
		baseMessage = "This provider version is known to be incompatible with this T3 Code release."
	case CompatibilityUnsupported:
		baseMessage = "This provider version is outside the supported range for this T3 Code release."
	case CompatibilityGraceful:
		baseMessage = "This provider version has limited compatibility with this T3 Code release."
	}

	recommendation := policy.RecommendedVersion
	if recommendation == "" {
		recommendation = policy.RecommendedRange
	}
	message := baseMessage
	if baseMessage != "" && recommendation != "" {
		message = fmt.Sprintf("%s Use %s.", baseMessage, recommendation)
	}

	return &CompatibilityAdvisory{
		Status:             status,
		Message:            message,
		RecommendedVersion: policy.RecommendedVersion,
		RecommendedRange:   policy.RecommendedRange,
	}
}

func BrokenVersionDetail(name, version string, advisory *CompatibilityAdvisory, action string) string {
	if advisory == nil || advisory.Status != CompatibilityBroken {
		return ""
	}
	target := advisory.RecommendedVersion
	if target == "" {
		target = advisory.RecommendedRange
	}
	if target == "" {
		target = "a newer version"
	}
	act := strings.TrimSpace(action)
	if act == "" {
		act = "Update " + name
	}
	return fmt.Sprintf("%s %s does not work with this T3 Code release. %s to %s, then retry.", name, version, act, target)
}

func BrokenRuntimeError(driver domain.ProviderDriverKind, name, version string, advisory *CompatibilityAdvisory, action string) *AdapterError {
	detail := BrokenVersionDetail(name, version, advisory, action)
	if detail == "" {
		return nil
	}
	return &AdapterError{
		Driver:              driver,
		Code:                "incompatible_runtime_version",
		Class:               domain.FailureClassValidationError,
		Message:             detail,
		RefusedBeforePrompt: true,
		Err:                 ErrUnsupported,
	}
}
