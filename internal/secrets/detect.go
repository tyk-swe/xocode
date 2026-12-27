package secrets

import (
	"cmp"
	"fmt"
	"regexp"
	"slices"
	"strings"
)

type Match struct {
	Start int
	End   int
	Name  string
	Value string
}

var publicEnvPrefixes = []string{
	"VITE_",
	"NEXT_PUBLIC_",
	"PUBLIC_",
	"REACT_APP_",
	"NUXT_PUBLIC_",
	"EXPO_PUBLIC_",
	"GATSBY_",
	"STORYBOOK_",
	"ASTRO_PUBLIC_",
}

var secretEnvKeywords = []string{
	"API_KEY",
	"APIKEY",
	"SECRET",
	"TOKEN",
	"PASSWORD",
	"PASSWD",
	"CREDENTIAL",
	"AUTH",
	"PRIVATE",
	"ACCESS_KEY",
	"DATABASE_URL",
	"CONNECTION_STRING",
	"DSN",
	"PAT",
	"BEARER",
	"COOKIE",
	"SESSION",
	"KEY",
}

var placeholderValues = map[string]struct{}{
	"true":         {},
	"false":        {},
	"null":         {},
	"none":         {},
	"undefined":    {},
	"changeme":     {},
	"change_me":    {},
	"your_api_key": {},
	"your-api-key": {},
	"your_token":   {},
	"your-token":   {},
	"your_secret":  {},
	"your-secret":  {},
	"replace_me":   {},
	"replace-me":   {},
	"placeholder":  {},
	"example":      {},
	"test":         {},
	"dummy":        {},
	"localhost":    {},
	"127.0.0.1":    {},
	"development":  {},
	"production":   {},
	"staging":      {},
	"sandbox":      {},
}

type prefixedTokenRule struct {
	needle  string
	pattern *regexp.Regexp
}

var (
	pemKeyPattern = regexp.MustCompile(`-----BEGIN [A-Z0-9 ]*PRIVATE KEY-----[\s\S]+?-----END [A-Z0-9 ]*PRIVATE KEY-----`)
	bearerPattern = regexp.MustCompile(`(?i)\bBearer[ \t]+([A-Za-z0-9._~+/=-]{20,})`)
	tokenRules    = []prefixedTokenRule{
		{needle: "sk-", pattern: regexp.MustCompile(`\bsk-(?:proj-|ant-|svcacct-|live-|test-)?[A-Za-z0-9_-]{20,}\b`)},
		{needle: "sk_live_", pattern: regexp.MustCompile(`\bsk_live_[A-Za-z0-9]{16,}\b`)},
		{needle: "sk_test_", pattern: regexp.MustCompile(`\bsk_test_[A-Za-z0-9]{16,}\b`)},
		{needle: "rk_live_", pattern: regexp.MustCompile(`\brk_live_[A-Za-z0-9]{16,}\b`)},
		{needle: "rk_test_", pattern: regexp.MustCompile(`\brk_test_[A-Za-z0-9]{16,}\b`)},
		{needle: "whsec_", pattern: regexp.MustCompile(`\bwhsec_[A-Za-z0-9]{16,}\b`)},
		{needle: "ghp_", pattern: regexp.MustCompile(`\bghp_[A-Za-z0-9]{20,}\b`)},
		{needle: "gho_", pattern: regexp.MustCompile(`\bgho_[A-Za-z0-9]{20,}\b`)},
		{needle: "ghu_", pattern: regexp.MustCompile(`\bghu_[A-Za-z0-9]{20,}\b`)},
		{needle: "ghs_", pattern: regexp.MustCompile(`\bghs_[A-Za-z0-9]{20,}\b`)},
		{needle: "ghr_", pattern: regexp.MustCompile(`\bghr_[A-Za-z0-9]{20,}\b`)},
		{needle: "github_pat_", pattern: regexp.MustCompile(`\bgithub_pat_[A-Za-z0-9_]{20,}\b`)},
		{needle: "glpat-", pattern: regexp.MustCompile(`\bglpat-[A-Za-z0-9_-]{20,}\b`)},
		{needle: "AIza", pattern: regexp.MustCompile(`\bAIza[0-9A-Za-z_-]{30,}\b`)},
		{needle: "AKIA", pattern: regexp.MustCompile(`\bAKIA[0-9A-Z]{16}\b`)},
		{needle: "ASIA", pattern: regexp.MustCompile(`\bASIA[0-9A-Z]{16}\b`)},
		{needle: "xox", pattern: regexp.MustCompile(`\bxox[baprs]-[0-9A-Za-z-]{10,}\b`)},
		{needle: "hf_", pattern: regexp.MustCompile(`\bhf_[A-Za-z0-9]{20,}\b`)},
		{needle: "pplx-", pattern: regexp.MustCompile(`\bpplx-[A-Za-z0-9]{20,}\b`)},
		{needle: "gsk_", pattern: regexp.MustCompile(`\bgsk_[A-Za-z0-9]{20,}\b`)},
		{needle: "xai-", pattern: regexp.MustCompile(`\bxai-[A-Za-z0-9]{20,}\b`)},
		{needle: "r8_", pattern: regexp.MustCompile(`\br8_[A-Za-z0-9]{20,}\b`)},
		{needle: "npm_", pattern: regexp.MustCompile(`\bnpm_[A-Za-z0-9]{20,}\b`)},
		{needle: "pypi-", pattern: regexp.MustCompile(`\bpypi-[A-Za-z0-9_-]{20,}\b`)},
		{needle: "SG.", pattern: regexp.MustCompile(`\bSG\.[A-Za-z0-9_-]{16,}\.[A-Za-z0-9_-]{16,}\b`)},
		{needle: "lin_api_", pattern: regexp.MustCompile(`\blin_api_[A-Za-z0-9]{20,}\b`)},
		{needle: "dapi", pattern: regexp.MustCompile(`\bdapi[a-f0-9]{32}\b`)},
		{needle: "dop_v1_", pattern: regexp.MustCompile(`\bdop_v1_[a-f0-9]{32}\b`)},
	}
)

type span struct {
	start int
	end   int
}

func PillLabel(name, path string) string {
	if trimmed := strings.TrimSpace(name); trimmed != "" {
		return fmt.Sprintf("[Secret %s: %s]", trimmed, path)
	}
	return fmt.Sprintf("[Secret: %s]", path)
}

func PendingPillLabel(name string) string {
	if trimmed := strings.TrimSpace(name); trimmed != "" {
		return fmt.Sprintf("[Redacting %s…]", trimmed)
	}
	return "[Redacting secret…]"
}

func FailedPillLabel(name string) string {
	if trimmed := strings.TrimSpace(name); trimmed != "" {
		return fmt.Sprintf("[Secret %s: redaction failed]", trimmed)
	}
	return "[Secret: redaction failed]"
}

func Detect(text string) []Match {
	if strings.TrimSpace(text) == "" {
		return nil
	}

	var matches []Match
	var skipped []span

	if strings.ContainsRune(text, '=') {
		scanEnvAssignments(text, &matches, &skipped)
	}

	if strings.Contains(text, "PRIVATE KEY-----") {
		for _, idx := range pemKeyPattern.FindAllStringIndex(text, -1) {
			if overlapsAny(idx[0], idx[1], matches, skipped) {
				continue
			}
			matches = append(matches, Match{
				Start: idx[0],
				End:   idx[1],
				Value: text[idx[0]:idx[1]],
			})
		}
	}

	if strings.Contains(strings.ToLower(text), "bearer") {
		for _, idx := range bearerPattern.FindAllStringSubmatchIndex(text, -1) {
			valStart, valEnd := idx[2], idx[3]
			if overlapsAny(valStart, valEnd, matches, skipped) {
				continue
			}
			val := text[valStart:valEnd]
			if isIgnoredValue(val) {
				continue
			}
			matches = append(matches, Match{
				Start: valStart,
				End:   valEnd,
				Value: val,
			})
		}
	}

	for _, rule := range tokenRules {
		if !strings.Contains(text, rule.needle) {
			continue
		}
		for _, idx := range rule.pattern.FindAllStringIndex(text, -1) {
			if overlapsAny(idx[0], idx[1], matches, skipped) {
				continue
			}
			matches = append(matches, Match{
				Start: idx[0],
				End:   idx[1],
				Value: text[idx[0]:idx[1]],
			})
		}
	}

	slices.SortFunc(matches, func(a, b Match) int {
		return cmp.Compare(a.Start, b.Start)
	})
	return matches
}

func matchesKnownToken(val string) bool {
	for _, rule := range tokenRules {
		if strings.Contains(val, rule.needle) && rule.pattern.MatchString(val) {
			return true
		}
	}
	return false
}

func scanEnvAssignments(text string, matches *[]Match, skipped *[]span) {
	offset := 0
	for offset < len(text) {
		lineEnd := len(text)
		if nl := strings.IndexByte(text[offset:], '\n'); nl >= 0 {
			lineEnd = offset + nl
		}
		line := text[offset:lineEnd]
		if assignStart, assignEnd, name, val, ok := parseEnvLine(line, offset); ok {
			if isPublicEnvName(name) {
				*skipped = append(*skipped, span{start: assignStart, end: assignEnd})
			} else if !isIgnoredValue(val) {
				knownToken := matchesKnownToken(val)
				if (isUpperEnvName(name) && isSecretEnvName(name) && len(val) >= 8) || knownToken {
					*matches = append(*matches, Match{
						Start: assignStart,
						End:   assignEnd,
						Name:  name,
						Value: val,
					})
				}
			}
		}
		offset = lineEnd + 1
	}
}

func parseEnvLine(line string, base int) (start, end int, name, val string, ok bool) {
	if len(line) == 0 || line[0] == ' ' || line[0] == '\t' || line[0] == '#' {
		return 0, 0, "", "", false
	}
	i := 0
	assignStart := base
	if strings.HasPrefix(line, "export") && len(line) > 6 && (line[6] == ' ' || line[6] == '\t') {
		i = 6
		for i < len(line) && (line[i] == ' ' || line[i] == '\t') {
			i++
		}
	}
	nameStart := i
	if i >= len(line) || !isIdentStart(line[i]) {
		return 0, 0, "", "", false
	}
	i++
	for i < len(line) && isIdentChar(line[i]) {
		i++
	}
	name = line[nameStart:i]
	if i >= len(line) || line[i] != '=' {
		return 0, 0, "", "", false
	}
	i++
	if i >= len(line) || line[i] == ' ' || line[i] == '\t' {
		return 0, 0, "", "", false
	}
	if line[i] == '"' || line[i] == '\'' {
		quote := line[i]
		valStart := i + 1
		closeIdx := strings.IndexByte(line[valStart:], quote)
		if closeIdx < 0 {
			return 0, 0, "", "", false
		}
		val = line[valStart : valStart+closeIdx]
		return assignStart, base + valStart + closeIdx + 1, name, val, true
	}
	valStart := i
	for i < len(line) && line[i] != ' ' && line[i] != '\t' && line[i] != '#' && line[i] != '\r' {
		i++
	}
	if i == valStart {
		return 0, 0, "", "", false
	}
	return assignStart, base + i, name, line[valStart:i], true
}

func isUpperEnvName(name string) bool {
	hasUpper := false
	for i := range len(name) {
		b := name[i]
		if b >= 'a' && b <= 'z' {
			return false
		}
		if b >= 'A' && b <= 'Z' {
			hasUpper = true
		}
	}
	return hasUpper
}

func isIdentStart(b byte) bool {
	return (b >= 'A' && b <= 'Z') || (b >= 'a' && b <= 'z') || b == '_'
}

func isIdentChar(b byte) bool {
	return isIdentStart(b) || (b >= '0' && b <= '9')
}

func isPublicEnvName(name string) bool {
	upper := strings.ToUpper(name)
	for _, prefix := range publicEnvPrefixes {
		if strings.HasPrefix(upper, prefix) {
			return true
		}
	}
	return false
}

func isSecretEnvName(name string) bool {
	upper := strings.ToUpper(name)
	if strings.Contains(upper, "PUBLIC") {
		return false
	}
	for _, kw := range secretEnvKeywords {
		if upper == kw || strings.Contains(upper, "_"+kw) || strings.HasPrefix(upper, kw+"_") {
			return true
		}
	}
	return false
}

func isIgnoredValue(val string) bool {
	trimmed := strings.TrimSpace(val)
	if trimmed == "" {
		return true
	}
	if isOnePasswordRef(trimmed) {
		return true
	}
	if strings.HasPrefix(trimmed, "$") || (strings.HasPrefix(trimmed, "<") && strings.HasSuffix(trimmed, ">")) {
		return true
	}
	if _, ok := placeholderValues[strings.ToLower(trimmed)]; ok {
		return true
	}
	if strings.Trim(trimmed, "xX*.-_") == "" {
		return true
	}
	return false
}

func overlapsAny(start, end int, matches []Match, skipped []span) bool {
	for _, m := range matches {
		if start < m.End && end > m.Start {
			return true
		}
	}
	for _, s := range skipped {
		if start < s.end && end > s.start {
			return true
		}
	}
	return false
}
