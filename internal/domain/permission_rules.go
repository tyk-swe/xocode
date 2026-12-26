package domain

import (
	"fmt"
	"path"
	"path/filepath"
	"slices"
	"strings"
)

type PermissionRuleAction string

const (
	PermissionRuleAllow PermissionRuleAction = "allow"
	PermissionRuleAsk   PermissionRuleAction = "ask"
	PermissionRuleDeny  PermissionRuleAction = "deny"
)

type PermissionRuleTier string

const (
	PermissionRuleTierProject PermissionRuleTier = "project"
	PermissionRuleTierGlobal  PermissionRuleTier = "global"
	PermissionRuleTierRepo    PermissionRuleTier = "repo"
)

func ValidPermissionRuleAction(action PermissionRuleAction) bool {
	switch action {
	case PermissionRuleAllow, PermissionRuleAsk, PermissionRuleDeny:
		return true
	default:
		return false
	}
}

func ParsePermissionRuleAction(raw string) (PermissionRuleAction, error) {
	action := PermissionRuleAction(strings.ToLower(strings.TrimSpace(raw)))
	if !ValidPermissionRuleAction(action) {
		return "", fmt.Errorf("invalid permission rule action %q (expected allow, ask, or deny)", raw)
	}
	return action, nil
}

func ValidPermissionRuleKind(kind RequestKind) bool {
	switch kind {
	case "", RequestKindCommand, RequestKindFileRead, RequestKindFileChange, RequestKindMCPElicitation, RequestKindDynamicToolCall:
		return true
	default:
		return false
	}
}

func PermissionRuleKinds() []RequestKind {
	return []RequestKind{
		RequestKindCommand,
		RequestKindFileRead,
		RequestKindFileChange,
		RequestKindMCPElicitation,
		RequestKindDynamicToolCall,
	}
}

type PermissionRule struct {
	Name          string               `toml:"name,omitempty" json:"name,omitempty"`
	Action        PermissionRuleAction `toml:"action" json:"action"`
	Kind          RequestKind          `toml:"kind,omitempty" json:"kind,omitempty"`
	CommandPrefix string               `toml:"command_prefix,omitempty" json:"commandPrefix,omitempty"`
	Tool          string               `toml:"tool,omitempty" json:"tool,omitempty"`
	Path          string               `toml:"path,omitempty" json:"path,omitempty"`
}

type ResolvedPermissionRule struct {
	Rule      PermissionRule     `json:"rule"`
	Tier      PermissionRuleTier `json:"tier"`
	Active    bool               `json:"active"`
	Untrusted bool               `json:"untrusted,omitempty"`
}

func (r PermissionRule) Normalized() PermissionRule {
	return PermissionRule{
		Name:          strings.TrimSpace(r.Name),
		Action:        PermissionRuleAction(strings.ToLower(strings.TrimSpace(string(r.Action)))),
		Kind:          RequestKind(strings.ToLower(strings.TrimSpace(string(r.Kind)))),
		CommandPrefix: strings.TrimSpace(r.CommandPrefix),
		Tool:          strings.TrimSpace(r.Tool),
		Path:          strings.TrimSpace(r.Path),
	}
}

func (r PermissionRule) Validate() error {
	norm := r.Normalized()
	if !ValidPermissionRuleAction(norm.Action) {
		return fmt.Errorf("invalid permission rule action %q (expected allow, ask, or deny)", r.Action)
	}
	if !ValidPermissionRuleKind(norm.Kind) {
		return fmt.Errorf("invalid permission rule kind %q (expected command, file-read, file-change, mcp-elicitation, or dynamic_tool_call)", r.Kind)
	}
	if norm.Kind == "" && norm.CommandPrefix == "" && norm.Tool == "" && norm.Path == "" {
		return fmt.Errorf("permission rule requires at least one target (kind, command_prefix, tool, or path)")
	}
	if norm.CommandPrefix != "" {
		if norm.Kind != "" && norm.Kind != RequestKindCommand {
			return fmt.Errorf("permission rule command_prefix can only be used with kind %q, got %q", RequestKindCommand, norm.Kind)
		}
		parsed, err := ParseShellCommand(norm.CommandPrefix)
		if err != nil {
			return fmt.Errorf("invalid permission rule command_prefix %q: %w", r.CommandPrefix, err)
		}
		if parsed.HasCompound || parsed.HasSubshell || parsed.HasRedirection || len(parsed.Segments) != 1 || len(parsed.Segments[0]) == 0 {
			return fmt.Errorf("invalid permission rule command_prefix %q: must be a single command prefix without shell operators or redirections", r.CommandPrefix)
		}
	}
	if norm.Tool != "" {
		if err := validateGlobPattern(norm.Tool); err != nil {
			return fmt.Errorf("invalid permission rule tool pattern %q: %w", r.Tool, err)
		}
	}
	if norm.Path != "" {
		if err := validateGlobPattern(norm.Path); err != nil {
			return fmt.Errorf("invalid permission rule path pattern %q: %w", r.Path, err)
		}
	}
	return nil
}

func (r PermissionRule) DisplayName() string {
	norm := r.Normalized()
	if norm.Name != "" {
		return norm.Name
	}
	var parts []string
	if norm.Kind != "" {
		parts = append(parts, string(norm.Kind))
	}
	if norm.CommandPrefix != "" {
		parts = append(parts, fmt.Sprintf("cmd:%q", norm.CommandPrefix))
	}
	if norm.Tool != "" {
		parts = append(parts, "tool:"+norm.Tool)
	}
	if norm.Path != "" {
		parts = append(parts, "path:"+norm.Path)
	}
	if len(parts) == 0 {
		return string(norm.Action)
	}
	return strings.Join(parts, " ")
}

func (r PermissionRule) Equal(other PermissionRule) bool {
	a, b := r.Normalized(), other.Normalized()
	return a.Name == b.Name &&
		a.Action == b.Action &&
		a.Kind == b.Kind &&
		a.CommandPrefix == b.CommandPrefix &&
		a.Tool == b.Tool &&
		a.Path == b.Path
}

func (r PermissionRule) SameTargetAndAction(other PermissionRule) bool {
	a, b := r.Normalized(), other.Normalized()
	return a.Action == b.Action &&
		a.Kind == b.Kind &&
		a.CommandPrefix == b.CommandPrefix &&
		a.Tool == b.Tool &&
		a.Path == b.Path
}

type ParsedShellCommand struct {
	Segments       [][]string
	NestedCommands []string
	HasCompound    bool
	HasSubshell    bool
	HasRedirection bool
}

func ParseShellCommand(raw string) (ParsedShellCommand, error) {
	parsed, err := parseShellCommand(raw)
	if err != nil {
		return ParsedShellCommand{}, err
	}
	return parsed, nil
}

func parseShellCommand(raw string) (ParsedShellCommand, error) {
	var res ParsedShellCommand
	var curSegment []string
	var curToken strings.Builder
	hasToken := false
	inSingle := false
	inDouble := false
	escaped := false
	unclosedSubshell := false
	unclosedBacktick := false

	flushToken := func() {
		if hasToken {
			curSegment = append(curSegment, curToken.String())
			curToken.Reset()
			hasToken = false
		}
	}
	flushSegment := func() {
		flushToken()
		if len(curSegment) > 0 {
			res.Segments = append(res.Segments, curSegment)
			curSegment = nil
		}
	}

	isDigit := func(b byte) bool { return b >= '0' && b <= '9' }
	allDigits := func(s string) bool {
		if s == "" {
			return false
		}
		for i := range len(s) {
			if !isDigit(s[i]) {
				return false
			}
		}
		return true
	}

	n := len(raw)
	for i := 0; i < n; i++ {
		ch := raw[i]
		if escaped {
			curToken.WriteByte(ch)
			hasToken = true
			escaped = false
			continue
		}
		if inSingle {
			if ch == '\'' {
				inSingle = false
			} else {
				curToken.WriteByte(ch)
			}
			continue
		}
		if inDouble {
			switch ch {
			case '"':
				inDouble = false
			case '\\':
				escaped = true
			case '`':
				res.HasSubshell = true
				inner, closeIdx, closed := extractBacktickSubshell(raw, i)
				if strings.TrimSpace(inner) != "" {
					res.NestedCommands = append(res.NestedCommands, inner)
				}
				curToken.WriteString(raw[i : closeIdx+1])
				hasToken = true
				i = closeIdx
				if !closed {
					unclosedBacktick = true
				}
			case '$':
				if i+1 < n && raw[i+1] == '(' {
					res.HasSubshell = true
					inner, closeIdx, closed := extractBalancedSubshell(raw, i+1)
					if strings.TrimSpace(inner) != "" {
						res.NestedCommands = append(res.NestedCommands, inner)
					}
					curToken.WriteString(raw[i : closeIdx+1])
					hasToken = true
					i = closeIdx
					if !closed {
						unclosedSubshell = true
					}
				} else {
					curToken.WriteByte(ch)
					hasToken = true
				}
			default:
				curToken.WriteByte(ch)
				hasToken = true
			}
			continue
		}

		switch ch {
		case '\\':
			escaped = true
		case '\'':
			inSingle = true
			hasToken = true
		case '"':
			inDouble = true
			hasToken = true
		case ' ', '\t', '\r':
			flushToken()
		case '\n':
			flushSegment()
			if len(res.Segments) > 0 && strings.TrimSpace(raw[i+1:]) != "" {
				res.HasCompound = true
			}
		case ';':
			res.HasCompound = true
			flushSegment()
		case '|':
			res.HasCompound = true
			if i+1 < n && (raw[i+1] == '|' || raw[i+1] == '&') {
				i++
			}
			flushSegment()
		case '&':
			if i+1 < n && raw[i+1] == '&' {
				res.HasCompound = true
				i++
				flushSegment()
			} else if i+1 < n && raw[i+1] == '>' {
				res.HasRedirection = true
				flushToken()
				i++
				if i+1 < n && raw[i+1] == '>' {
					i++
				}
				scanned := scanRedirectTarget(raw, i, &res)
				i = scanned.end
				inSingle = inSingle || scanned.unclosedSingle
				inDouble = inDouble || scanned.unclosedDouble
				unclosedSubshell = unclosedSubshell || scanned.unclosedSubshell
				unclosedBacktick = unclosedBacktick || scanned.unclosedBacktick
				escaped = escaped || scanned.trailingEscape
			} else {
				res.HasCompound = true
				res.HasSubshell = true
				flushSegment()
			}
		case '(', ')':
			res.HasSubshell = true
			flushToken()
		case '`':
			res.HasSubshell = true
			inner, closeIdx, closed := extractBacktickSubshell(raw, i)
			if strings.TrimSpace(inner) != "" {
				res.NestedCommands = append(res.NestedCommands, inner)
			}
			curToken.WriteString(raw[i : closeIdx+1])
			hasToken = true
			i = closeIdx
			if !closed {
				unclosedBacktick = true
			}
		case '$':
			if i+1 < n && raw[i+1] == '(' {
				res.HasSubshell = true
				inner, closeIdx, closed := extractBalancedSubshell(raw, i+1)
				if strings.TrimSpace(inner) != "" {
					res.NestedCommands = append(res.NestedCommands, inner)
				}
				curToken.WriteString(raw[i : closeIdx+1])
				hasToken = true
				i = closeIdx
				if !closed {
					unclosedSubshell = true
				}
			} else {
				curToken.WriteByte(ch)
				hasToken = true
			}
		case '>', '<':
			if i+1 < n && raw[i+1] == '(' {
				res.HasSubshell = true
				flushToken()
				inner, closeIdx, closed := extractBalancedSubshell(raw, i+1)
				if strings.TrimSpace(inner) != "" {
					res.NestedCommands = append(res.NestedCommands, inner)
				}
				i = closeIdx
				if !closed {
					unclosedSubshell = true
				}
				continue
			}
			res.HasRedirection = true
			if hasToken && allDigits(curToken.String()) {
				curToken.Reset()
				hasToken = false
			} else {
				flushToken()
			}
			if i+1 < n && (raw[i+1] == ch || (ch == '<' && raw[i+1] == '>') || raw[i+1] == '&') {
				i++
				if ch == '<' && i+1 < n && raw[i+1] == '<' {
					i++
				}
			}
			scanned := scanRedirectTarget(raw, i, &res)
			i = scanned.end
			inSingle = inSingle || scanned.unclosedSingle
			inDouble = inDouble || scanned.unclosedDouble
			unclosedSubshell = unclosedSubshell || scanned.unclosedSubshell
			unclosedBacktick = unclosedBacktick || scanned.unclosedBacktick
			escaped = escaped || scanned.trailingEscape
		default:
			curToken.WriteByte(ch)
			hasToken = true
		}
	}

	flushSegment()
	if escaped {
		return res, fmt.Errorf("trailing backslash escape")
	}
	if inSingle {
		return res, fmt.Errorf("unclosed single quote")
	}
	if inDouble {
		return res, fmt.Errorf("unclosed double quote")
	}
	if unclosedSubshell {
		return res, fmt.Errorf("unclosed command substitution")
	}
	if unclosedBacktick {
		return res, fmt.Errorf("unclosed backtick substitution")
	}
	return res, nil
}

func extractBalancedSubshell(raw string, openParenIdx int) (string, int, bool) {
	depth := 1
	inSingle := false
	inDouble := false
	escaped := false
	for j := openParenIdx + 1; j < len(raw); j++ {
		ch := raw[j]
		if escaped {
			escaped = false
			continue
		}
		if inSingle {
			if ch == '\'' {
				inSingle = false
			}
			continue
		}
		if inDouble {
			switch ch {
			case '\\':
				escaped = true
			case '"':
				inDouble = false
			case '$':
				if j+1 < len(raw) && raw[j+1] == '(' {
					_, closeIdx, closed := extractBalancedSubshell(raw, j+1)
					j = closeIdx
					if !closed {
						return raw[openParenIdx+1:], len(raw) - 1, false
					}
				}
			}
			continue
		}
		switch ch {
		case '\\':
			escaped = true
		case '\'':
			inSingle = true
		case '"':
			inDouble = true
		case '(':
			depth++
		case ')':
			depth--
			if depth == 0 {
				return raw[openParenIdx+1 : j], j, true
			}
		}
	}
	return raw[openParenIdx+1:], len(raw) - 1, false
}

func extractBacktickSubshell(raw string, openTickIdx int) (string, int, bool) {
	var inner strings.Builder
	for j := openTickIdx + 1; j < len(raw); j++ {
		ch := raw[j]
		if ch == '\\' && j+1 < len(raw) {
			next := raw[j+1]
			if next == '`' || next == '$' || next == '\\' {
				inner.WriteByte(next)
				j++
				continue
			}
		}
		if ch == '`' {
			return inner.String(), j, true
		}
		inner.WriteByte(ch)
	}
	return inner.String(), len(raw) - 1, false
}

type redirectScanResult struct {
	end              int
	unclosedSingle   bool
	unclosedDouble   bool
	unclosedSubshell bool
	unclosedBacktick bool
	trailingEscape   bool
}

func scanRedirectTarget(raw string, opEnd int, res *ParsedShellCommand) redirectScanResult {
	i := opEnd + 1
	for i < len(raw) && (raw[i] == ' ' || raw[i] == '\t') {
		i++
	}
	var out redirectScanResult
	inSingle := false
	inDouble := false
	for i < len(raw) {
		ch := raw[i]
		if inSingle {
			if ch == '\'' {
				inSingle = false
			}
			i++
			continue
		}
		if inDouble {
			switch ch {
			case '\\':
				if i+1 < len(raw) {
					i += 2
				} else {
					out.trailingEscape = true
					i++
				}
			case '"':
				inDouble = false
				i++
			case '`':
				res.HasSubshell = true
				inner, closeIdx, closed := extractBacktickSubshell(raw, i)
				if strings.TrimSpace(inner) != "" {
					res.NestedCommands = append(res.NestedCommands, inner)
				}
				if !closed {
					out.unclosedBacktick = true
				}
				i = closeIdx + 1
			case '$':
				if i+1 < len(raw) && raw[i+1] == '(' {
					res.HasSubshell = true
					inner, closeIdx, closed := extractBalancedSubshell(raw, i+1)
					if strings.TrimSpace(inner) != "" {
						res.NestedCommands = append(res.NestedCommands, inner)
					}
					if !closed {
						out.unclosedSubshell = true
					}
					i = closeIdx + 1
				} else {
					i++
				}
			default:
				i++
			}
			continue
		}
		switch ch {
		case '\'':
			inSingle = true
			i++
		case '"':
			inDouble = true
			i++
		case '\\':
			if i+1 < len(raw) {
				i += 2
			} else {
				out.trailingEscape = true
				i++
			}
		case '`':
			res.HasSubshell = true
			inner, closeIdx, closed := extractBacktickSubshell(raw, i)
			if strings.TrimSpace(inner) != "" {
				res.NestedCommands = append(res.NestedCommands, inner)
			}
			if !closed {
				out.unclosedBacktick = true
			}
			i = closeIdx + 1
		case '$':
			if i+1 < len(raw) && raw[i+1] == '(' {
				res.HasSubshell = true
				inner, closeIdx, closed := extractBalancedSubshell(raw, i+1)
				if strings.TrimSpace(inner) != "" {
					res.NestedCommands = append(res.NestedCommands, inner)
				}
				if !closed {
					out.unclosedSubshell = true
				}
				i = closeIdx + 1
			} else {
				i++
			}
		case ' ', '\t', '\r', '\n', ';', '|', '&', '>', '<', '(', ')':
			out.end = i - 1
			return out
		default:
			i++
		}
	}
	out.end = i - 1
	out.unclosedSingle = inSingle
	out.unclosedDouble = inDouble
	return out
}

func validateGlobPattern(pattern string) error {
	for _, seg := range strings.Split(filepath.ToSlash(pattern), "/") {
		if seg == "**" {
			continue
		}
		if _, err := path.Match(seg, ""); err != nil {
			return err
		}
	}
	return nil
}

func cleanGlobValue(value string) string {
	trimmed := strings.TrimSpace(value)
	if trimmed == "" {
		return ""
	}
	return path.Clean(strings.ReplaceAll(trimmed, "\\", "/"))
}

func MatchGlob(pattern, value string) bool {
	pat := filepath.ToSlash(strings.TrimSpace(pattern))
	val := cleanGlobValue(value)
	if pat == "" || val == "" {
		return false
	}
	if !strings.Contains(pat, "**") {
		ok, err := path.Match(pat, val)
		return err == nil && ok
	}
	patParts := strings.Split(pat, "/")
	valParts := strings.Split(val, "/")
	return matchGlobParts(patParts, valParts)
}

func matchGlobParts(patParts, valParts []string) bool {
	pLen := len(patParts)
	vLen := len(valParts)
	next := make([]bool, vLen+1)
	curr := make([]bool, vLen+1)
	next[vLen] = true

	for pi := pLen - 1; pi >= 0; pi-- {
		clear(curr)
		if patParts[pi] == "**" {
			curr[vLen] = next[vLen]
			for vi := vLen - 1; vi >= 0; vi-- {
				curr[vi] = next[vi] || curr[vi+1]
			}
		} else {
			for vi := vLen - 1; vi >= 0; vi-- {
				if !next[vi+1] {
					continue
				}
				ok, err := path.Match(patParts[pi], valParts[vi])
				curr[vi] = err == nil && ok
			}
		}
		next, curr = curr, next
	}
	return next[0]
}

type PermissionEvalInput struct {
	Kind          RequestKind
	Command       string
	ToolName      string
	FilePaths     []string
	WorkspaceRoot string
}

type PermissionEvalResult struct {
	Matched bool
	Action  PermissionRuleAction
	Rule    ResolvedPermissionRule
}

func EvaluatePermissionRules(input PermissionEvalInput, rules []ResolvedPermissionRule) PermissionEvalResult {
	var parsedCmd ParsedShellCommand
	var parseErr error
	hasCommand := input.Kind == RequestKindCommand && strings.TrimSpace(input.Command) != ""
	var inspectCandidates [][]string
	if hasCommand {
		parsedCmd, parseErr = parseShellCommand(input.Command)
		inspectCandidates = collectCommandCandidates(parsedCmd, 4)
	}

	var activeRules []ResolvedPermissionRule
	for _, r := range rules {
		if r.Active {
			activeRules = append(activeRules, r)
		}
	}
	if len(activeRules) == 0 {
		return PermissionEvalResult{}
	}

	for _, action := range []PermissionRuleAction{PermissionRuleDeny, PermissionRuleAsk} {
		for _, rr := range activeRules {
			if rr.Rule.Normalized().Action != action {
				continue
			}
			if ruleMatchesAnySegment(rr.Rule, input, inspectCandidates, hasCommand) {
				return PermissionEvalResult{Matched: true, Action: action, Rule: rr}
			}
		}
	}

	var allowRules []ResolvedPermissionRule
	for _, rr := range activeRules {
		if rr.Rule.Normalized().Action == PermissionRuleAllow {
			allowRules = append(allowRules, rr)
		}
	}
	if len(allowRules) == 0 {
		return PermissionEvalResult{}
	}

	if input.Kind == RequestKindCommand {
		if !hasCommand || parseErr != nil || parsedCmd.HasSubshell || parsedCmd.HasRedirection || len(parsedCmd.Segments) == 0 {
			return PermissionEvalResult{}
		}
		for _, seg := range parsedCmd.Segments {
			if segmentHasShellExec(seg) {
				return PermissionEvalResult{}
			}
		}
		var firstMatched *ResolvedPermissionRule
		for _, seg := range parsedCmd.Segments {
			var segMatch *ResolvedPermissionRule
			for i := range allowRules {
				if ruleMatchesSegment(allowRules[i].Rule, input, seg, parsedCmd.HasCompound) {
					segMatch = &allowRules[i]
					break
				}
			}
			if segMatch == nil {
				return PermissionEvalResult{}
			}
			if firstMatched == nil {
				firstMatched = segMatch
			}
		}
		if firstMatched != nil {
			return PermissionEvalResult{Matched: true, Action: PermissionRuleAllow, Rule: *firstMatched}
		}
		return PermissionEvalResult{}
	}

	for _, rr := range allowRules {
		if ruleMatchesNonCommand(rr.Rule, input) {
			return PermissionEvalResult{Matched: true, Action: PermissionRuleAllow, Rule: rr}
		}
	}
	return PermissionEvalResult{}
}

func ruleMatchesAnySegment(rule PermissionRule, input PermissionEvalInput, candidates [][]string, hasCommand bool) bool {
	norm := rule.Normalized()
	if norm.Kind != "" && norm.Kind != input.Kind {
		return false
	}
	if norm.Tool != "" && !MatchGlob(norm.Tool, input.ToolName) {
		return false
	}
	if norm.Path != "" && !matchesAnyPath(norm.Path, input.FilePaths, input.WorkspaceRoot) {
		return false
	}
	if norm.CommandPrefix == "" {
		return true
	}
	if !hasCommand {
		return false
	}
	prefixParsed, err := ParseShellCommand(norm.CommandPrefix)
	if err != nil || len(prefixParsed.Segments) != 1 || len(prefixParsed.Segments[0]) == 0 {
		return false
	}
	prefix := prefixParsed.Segments[0]
	for _, seg := range candidates {
		if hasTokenPrefix(seg, prefix) {
			return true
		}
	}
	return false
}

func ruleMatchesSegment(rule PermissionRule, input PermissionEvalInput, segment []string, isCompound bool) bool {
	norm := rule.Normalized()
	if norm.Kind != "" && norm.Kind != input.Kind {
		return false
	}
	if norm.Tool != "" && !MatchGlob(norm.Tool, input.ToolName) {
		return false
	}
	if norm.Path != "" && !matchesAllPaths(norm.Path, input.FilePaths, input.WorkspaceRoot) {
		return false
	}
	if norm.CommandPrefix == "" {
		return !isCompound
	}
	prefixParsed, err := ParseShellCommand(norm.CommandPrefix)
	if err != nil || len(prefixParsed.Segments) != 1 || len(prefixParsed.Segments[0]) == 0 {
		return false
	}
	return hasTokenPrefix(segment, prefixParsed.Segments[0])
}

func ruleMatchesNonCommand(rule PermissionRule, input PermissionEvalInput) bool {
	norm := rule.Normalized()
	if norm.CommandPrefix != "" {
		return false
	}
	if norm.Kind != "" && norm.Kind != input.Kind {
		return false
	}
	if norm.Tool != "" && !MatchGlob(norm.Tool, input.ToolName) {
		return false
	}
	if norm.Path != "" && !matchesAllPaths(norm.Path, input.FilePaths, input.WorkspaceRoot) {
		return false
	}
	return true
}

func collectCommandCandidates(parsed ParsedShellCommand, maxDepth int) [][]string {
	var out [][]string
	var visit func(cur ParsedShellCommand, depth int)
	visit = func(cur ParsedShellCommand, depth int) {
		for _, seg := range cur.Segments {
			expanded := expandCommandCandidates(seg)
			out = append(out, expanded...)
			if depth >= maxDepth {
				continue
			}
			for _, cand := range expanded {
				if payload, ok := extractShellExecPayload(cand); ok {
					nested, _ := parseShellCommand(payload)
					visit(nested, depth+1)
				}
			}
		}
		if depth >= maxDepth {
			return
		}
		for _, nestedRaw := range cur.NestedCommands {
			nested, _ := parseShellCommand(nestedRaw)
			visit(nested, depth+1)
		}
	}
	visit(parsed, 0)
	return out
}

func expandCommandCandidates(segment []string) [][]string {
	if len(segment) == 0 {
		return nil
	}
	var out [][]string
	addWithBase := func(seg []string) {
		if len(seg) == 0 {
			return
		}
		out = append(out, seg)
		if base := commandBaseName(seg[0]); base != seg[0] {
			cloned := slices.Clone(seg)
			cloned[0] = base
			out = append(out, cloned)
		}
	}
	cur := segment
	for range 16 {
		addWithBase(cur)
		next, ok := unwrapSingleWrapper(cur)
		if !ok || len(next) == 0 {
			break
		}
		cur = next
	}
	return out
}

func segmentHasShellExec(segment []string) bool {
	for _, cand := range expandCommandCandidates(segment) {
		if _, ok := extractShellExecPayload(cand); ok {
			return true
		}
	}
	return false
}

func commandBaseName(tok string) string {
	slashed := strings.ReplaceAll(tok, "\\", "/")
	if !strings.Contains(slashed, "/") {
		return tok
	}
	base := path.Base(slashed)
	if base == "" || base == "." || base == "/" {
		return tok
	}
	return base
}

func isEnvAssignment(tok string) bool {
	eq := strings.IndexByte(tok, '=')
	if eq <= 0 {
		return false
	}
	for i := range eq {
		ch := tok[i]
		isAlpha := (ch >= 'a' && ch <= 'z') || (ch >= 'A' && ch <= 'Z') || ch == '_'
		isDigit := ch >= '0' && ch <= '9'
		if i == 0 && !isAlpha {
			return false
		}
		if i > 0 && !isAlpha && !isDigit {
			return false
		}
	}
	return true
}

func sudoOptionTakesArg(tok string) bool {
	switch tok {
	case "-u", "-g", "-C", "-D", "-R", "-T", "-h", "-p", "-r", "-t", "-U",
		"--user", "--group", "--chdir", "--chroot", "--command-timeout",
		"--host", "--prompt", "--role", "--type", "--other-user":
		return true
	default:
		return false
	}
}

func unwrapSingleWrapper(tokens []string) ([]string, bool) {
	if len(tokens) == 0 {
		return nil, false
	}
	if isEnvAssignment(tokens[0]) {
		i := 1
		for i < len(tokens) && isEnvAssignment(tokens[i]) {
			i++
		}
		if i < len(tokens) {
			return tokens[i:], true
		}
		return nil, false
	}

	switch commandBaseName(tokens[0]) {
	case "env":
		i := 1
		for i < len(tokens) {
			tok := tokens[i]
			if tok == "--" {
				i++
				break
			}
			if tok == "-" {
				i++
				continue
			}
			if tok == "-u" || tok == "--unset" || tok == "-C" || tok == "--chdir" || tok == "-P" || tok == "-a" || tok == "--argv0" || tok == "-S" || tok == "--split-string" {
				i += 2
				continue
			}
			if strings.HasPrefix(tok, "-") || isEnvAssignment(tok) {
				i++
				continue
			}
			break
		}
		if i < len(tokens) {
			return tokens[i:], true
		}
	case "command":
		i := 1
		for i < len(tokens) {
			tok := tokens[i]
			if tok == "--" {
				i++
				break
			}
			if strings.HasPrefix(tok, "-") && !strings.HasPrefix(tok, "--") {
				i++
				continue
			}
			break
		}
		if i < len(tokens) {
			return tokens[i:], true
		}
	case "exec":
		i := 1
		for i < len(tokens) {
			tok := tokens[i]
			if tok == "--" {
				i++
				break
			}
			if tok == "-a" {
				i += 2
				continue
			}
			if strings.HasPrefix(tok, "-") && !strings.HasPrefix(tok, "--") {
				i++
				continue
			}
			break
		}
		if i < len(tokens) {
			return tokens[i:], true
		}
	case "sudo":
		i := 1
		for i < len(tokens) {
			tok := tokens[i]
			if tok == "--" {
				i++
				break
			}
			if sudoOptionTakesArg(tok) {
				i += 2
				continue
			}
			if strings.HasPrefix(tok, "-") || isEnvAssignment(tok) {
				i++
				continue
			}
			break
		}
		if i < len(tokens) {
			return tokens[i:], true
		}
	case "busybox":
		if len(tokens) > 1 && !strings.HasPrefix(tokens[1], "-") {
			return tokens[1:], true
		}
	}
	return nil, false
}

func isShellExecutable(name string) bool {
	switch name {
	case "sh", "bash", "zsh", "dash", "ksh", "ash", "mksh", "fish", "csh", "tcsh":
		return true
	default:
		return false
	}
}

func extractShellExecPayload(tokens []string) (string, bool) {
	if len(tokens) == 0 {
		return "", false
	}
	base := commandBaseName(tokens[0])
	if base == "eval" {
		if len(tokens) > 1 {
			return strings.Join(tokens[1:], " "), true
		}
		return "", false
	}
	if base == "env" {
		for i := 1; i < len(tokens); i++ {
			tok := tokens[i]
			if tok == "--" {
				break
			}
			if tok == "-S" || tok == "--split-string" {
				if i+1 < len(tokens) {
					return tokens[i+1], true
				}
				return "", false
			}
			if rest, ok := strings.CutPrefix(tok, "--split-string="); ok {
				return rest, true
			}
		}
		return "", false
	}
	if !isShellExecutable(base) {
		return "", false
	}
	for i := 1; i < len(tokens); i++ {
		tok := tokens[i]
		if tok == "--" {
			break
		}
		if tok == "-o" || tok == "+o" {
			i++
			continue
		}
		if tok == "--command" {
			if i+1 < len(tokens) {
				return tokens[i+1], true
			}
			return "", false
		}
		if rest, ok := strings.CutPrefix(tok, "--command="); ok {
			return rest, true
		}
		if strings.HasPrefix(tok, "--") {
			continue
		}
		if strings.HasPrefix(tok, "-") && len(tok) > 1 {
			if strings.ContainsRune(tok[1:], 'c') {
				if i+1 < len(tokens) {
					return tokens[i+1], true
				}
				return "", false
			}
			continue
		}
		if strings.HasPrefix(tok, "+") && len(tok) > 1 {
			continue
		}
		break
	}
	return "", false
}

func hasTokenPrefix(tokens, prefix []string) bool {
	if len(prefix) == 0 || len(tokens) < len(prefix) {
		return false
	}
	return slices.Equal(tokens[:len(prefix)], prefix)
}

func matchPathWithRoot(pattern, rawPath, workspaceRoot string) bool {
	cleaned := cleanGlobValue(rawPath)
	if cleaned == "" {
		return false
	}
	if MatchGlob(pattern, cleaned) {
		return true
	}
	root := cleanGlobValue(workspaceRoot)
	if root == "" || root == "." {
		return false
	}
	rel, err := filepath.Rel(filepath.FromSlash(root), filepath.FromSlash(cleaned))
	if err != nil {
		return false
	}
	relSlash := filepath.ToSlash(rel)
	if relSlash == ".." || strings.HasPrefix(relSlash, "../") {
		return false
	}
	return MatchGlob(pattern, relSlash)
}

func matchesAnyPath(pattern string, paths []string, workspaceRoot string) bool {
	for _, p := range paths {
		if strings.TrimSpace(p) == "" {
			continue
		}
		if matchPathWithRoot(pattern, p, workspaceRoot) {
			return true
		}
	}
	return false
}

func matchesAllPaths(pattern string, paths []string, workspaceRoot string) bool {
	seen := false
	for _, p := range paths {
		if strings.TrimSpace(p) == "" {
			continue
		}
		seen = true
		if !matchPathWithRoot(pattern, p, workspaceRoot) {
			return false
		}
	}
	return seen
}

func ExtractCommandFromPrompt(prompt string) string {
	firstLine, _, _ := strings.Cut(strings.TrimSpace(prompt), "\n")
	firstLine = strings.TrimSpace(firstLine)
	for _, prefix := range []string{"Run command: ", "Run: ", "$ "} {
		if rest, ok := strings.CutPrefix(firstLine, prefix); ok {
			return strings.TrimSpace(rest)
		}
	}
	return firstLine
}

func DeriveAllowRuleForRequest(req RuntimeRequest, item *TurnItem) (PermissionRule, bool) {
	if !ValidPermissionRuleKind(req.Kind) || req.Kind == "" {
		return PermissionRule{}, false
	}
	if req.Kind == RequestKindCommand {
		cmd := ""
		if item != nil && strings.TrimSpace(item.Command) != "" {
			cmd = strings.TrimSpace(item.Command)
		} else {
			cmd = ExtractCommandFromPrompt(req.Prompt)
		}
		if cmd == "" {
			return PermissionRule{}, false
		}
		parsed, err := ParseShellCommand(cmd)
		if err != nil || parsed.HasCompound || parsed.HasSubshell || parsed.HasRedirection || len(parsed.Segments) != 1 || len(parsed.Segments[0]) == 0 {
			return PermissionRule{}, false
		}
		tokens := parsed.Segments[0]
		if isEnvAssignment(tokens[0]) || segmentHasShellExec(tokens) {
			return PermissionRule{}, false
		}
		prefix, ok := deriveCommandPrefix(tokens)
		if !ok {
			return PermissionRule{}, false
		}
		rule := PermissionRule{
			Action:        PermissionRuleAllow,
			Kind:          RequestKindCommand,
			CommandPrefix: prefix,
		}
		if rule.Validate() != nil {
			return PermissionRule{}, false
		}
		return rule, true
	}

	if item == nil {
		return PermissionRule{}, false
	}
	toolName := strings.TrimSpace(item.ToolName)
	if req.Kind == RequestKindFileChange || req.Kind == RequestKindFileRead {
		paths := extractItemFilePaths(item)
		if len(paths) > 1 {
			return PermissionRule{}, false
		}
		pathTarget := ""
		if len(paths) == 1 {
			pathTarget = paths[0]
		}
		if toolName == "" && pathTarget == "" {
			return PermissionRule{}, false
		}
		rule := PermissionRule{
			Action: PermissionRuleAllow,
			Kind:   req.Kind,
			Tool:   toolName,
			Path:   pathTarget,
		}
		if rule.Validate() != nil {
			return PermissionRule{}, false
		}
		return rule, true
	}

	if toolName == "" {
		return PermissionRule{}, false
	}
	rule := PermissionRule{
		Action: PermissionRuleAllow,
		Kind:   req.Kind,
		Tool:   toolName,
	}
	if rule.Validate() != nil {
		return PermissionRule{}, false
	}
	return rule, true
}

func isScopedCommandExecutable(name string) bool {
	switch name {
	case "rm", "rmdir", "mv", "cp", "chmod", "chown", "dd", "mkfs", "fdisk",
		"kill", "killall", "pkill",
		"sh", "bash", "zsh", "dash", "ksh", "ash", "mksh", "fish", "csh", "tcsh",
		"sudo", "su", "doas", "env", "exec", "command", "eval", "xargs", "busybox",
		"curl", "wget", "nc", "ncat", "ssh", "scp", "rsync",
		"python", "python3", "node", "ruby", "perl", "php", "awk", "sed", "find":
		return true
	default:
		return false
	}
}

func deriveCommandPrefix(tokens []string) (string, bool) {
	if len(tokens) == 0 {
		return "", false
	}
	base := commandBaseName(tokens[0])
	if isScopedCommandExecutable(base) {
		if len(tokens) < 2 {
			return "", false
		}
		return formatCommandPrefixTokens(tokens)
	}
	if len(tokens) >= 2 && isSubcommandToken(tokens[1]) {
		return formatCommandPrefixTokens(tokens[:2])
	}
	return formatCommandPrefixTokens(tokens[:1])
}

func formatCommandPrefixTokens(tokens []string) (string, bool) {
	formatted := make([]string, len(tokens))
	for i, tok := range tokens {
		if tok == "" {
			return "", false
		}
		if strings.ContainsAny(tok, " \t\r\n;|&<>()$`\"'\\") {
			if strings.ContainsRune(tok, '\'') {
				return "", false
			}
			formatted[i] = "'" + tok + "'"
		} else {
			formatted[i] = tok
		}
	}
	joined := strings.Join(formatted, " ")
	parsed, err := ParseShellCommand(joined)
	if err != nil || parsed.HasCompound || parsed.HasSubshell || parsed.HasRedirection || len(parsed.Segments) != 1 || !slices.Equal(parsed.Segments[0], tokens) {
		return "", false
	}
	return joined, true
}

func extractItemFilePaths(item *TurnItem) []string {
	if item == nil {
		return nil
	}
	var out []string
	add := func(raw string) {
		cleaned := cleanGlobValue(raw)
		if cleaned == "" || slices.Contains(out, cleaned) {
			return
		}
		out = append(out, cleaned)
	}
	add(item.FileName)
	for _, fc := range item.FileChanges {
		add(fc.Path)
		add(fc.OldPath)
	}
	for _, ed := range item.Edits {
		add(ed.Path)
	}
	return out
}

func isSubcommandToken(tok string) bool {
	if tok == "" || strings.HasPrefix(tok, "-") {
		return false
	}
	if strings.ContainsAny(tok, `/\.:=*$"'`) {
		return false
	}
	allDigits := true
	for i := range len(tok) {
		if tok[i] < '0' || tok[i] > '9' {
			allDigits = false
			break
		}
	}
	return !allDigits
}
