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
	HasCompound    bool
	HasSubshell    bool
	HasRedirection bool
}

func ParseShellCommand(raw string) (ParsedShellCommand, error) {
	var res ParsedShellCommand
	var curSegment []string
	var curToken strings.Builder
	hasToken := false
	inSingle := false
	inDouble := false
	escaped := false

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
				curToken.WriteByte(ch)
				hasToken = true
			case '$':
				if i+1 < n && raw[i+1] == '(' {
					res.HasSubshell = true
				}
				curToken.WriteByte(ch)
				hasToken = true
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
				i = skipRedirectTarget(raw, i)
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
			curToken.WriteByte(ch)
			hasToken = true
		case '$':
			if i+1 < n && raw[i+1] == '(' {
				res.HasSubshell = true
			}
			curToken.WriteByte(ch)
			hasToken = true
		case '>', '<':
			if i+1 < n && raw[i+1] == '(' {
				res.HasSubshell = true
				flushToken()
				i++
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
			i = skipRedirectTarget(raw, i)
		default:
			curToken.WriteByte(ch)
			hasToken = true
		}
	}

	if escaped {
		return ParsedShellCommand{}, fmt.Errorf("trailing backslash escape")
	}
	if inSingle {
		return ParsedShellCommand{}, fmt.Errorf("unclosed single quote")
	}
	if inDouble {
		return ParsedShellCommand{}, fmt.Errorf("unclosed double quote")
	}
	flushSegment()
	return res, nil
}

func skipRedirectTarget(raw string, opEnd int) int {
	i := opEnd + 1
	for i < len(raw) && (raw[i] == ' ' || raw[i] == '\t') {
		i++
	}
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
			if ch == '\\' && i+1 < len(raw) {
				i += 2
				continue
			}
			if ch == '"' {
				inDouble = false
			}
			i++
			continue
		}
		if ch == '\'' {
			inSingle = true
			i++
			continue
		}
		if ch == '"' {
			inDouble = true
			i++
			continue
		}
		if ch == '\\' && i+1 < len(raw) {
			i += 2
			continue
		}
		if ch == ' ' || ch == '\t' || ch == '\n' || ch == ';' || ch == '|' || ch == '&' || ch == '>' || ch == '<' {
			break
		}
		i++
	}
	return i - 1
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

func MatchGlob(pattern, value string) bool {
	pat := filepath.ToSlash(strings.TrimSpace(pattern))
	val := filepath.ToSlash(strings.TrimSpace(value))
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
	if len(patParts) == 0 {
		return len(valParts) == 0
	}
	if patParts[0] == "**" {
		for len(patParts) > 1 && patParts[1] == "**" {
			patParts = patParts[1:]
		}
		if len(patParts) == 1 {
			return true
		}
		for i := 0; i <= len(valParts); i++ {
			if matchGlobParts(patParts[1:], valParts[i:]) {
				return true
			}
		}
		return false
	}
	if len(valParts) == 0 {
		return false
	}
	ok, err := path.Match(patParts[0], valParts[0])
	if err != nil || !ok {
		return false
	}
	return matchGlobParts(patParts[1:], valParts[1:])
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
	if hasCommand {
		parsedCmd, parseErr = ParseShellCommand(input.Command)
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
			if ruleMatchesAnySegment(rr.Rule, input, parsedCmd, parseErr, hasCommand) {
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

	if hasCommand {
		if parseErr != nil || parsedCmd.HasSubshell || parsedCmd.HasRedirection || len(parsedCmd.Segments) == 0 {
			return PermissionEvalResult{}
		}
		var firstMatched *ResolvedPermissionRule
		for _, seg := range parsedCmd.Segments {
			var segMatch *ResolvedPermissionRule
			for i := range allowRules {
				if ruleMatchesSegment(allowRules[i].Rule, input, seg) {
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

func ruleMatchesAnySegment(rule PermissionRule, input PermissionEvalInput, parsed ParsedShellCommand, parseErr error, hasCommand bool) bool {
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
	if !hasCommand || parseErr != nil {
		return false
	}
	prefixParsed, err := ParseShellCommand(norm.CommandPrefix)
	if err != nil || len(prefixParsed.Segments) != 1 || len(prefixParsed.Segments[0]) == 0 {
		return false
	}
	prefix := prefixParsed.Segments[0]
	for _, seg := range parsed.Segments {
		if hasTokenPrefix(seg, prefix) {
			return true
		}
	}
	return false
}

func ruleMatchesSegment(rule PermissionRule, input PermissionEvalInput, segment []string) bool {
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
	if norm.Path != "" && !matchesAnyPath(norm.Path, input.FilePaths, input.WorkspaceRoot) {
		return false
	}
	return true
}

func hasTokenPrefix(tokens, prefix []string) bool {
	if len(prefix) == 0 || len(tokens) < len(prefix) {
		return false
	}
	return slices.Equal(tokens[:len(prefix)], prefix)
}

func matchesAnyPath(pattern string, paths []string, workspaceRoot string) bool {
	if len(paths) == 0 {
		return false
	}
	root := filepath.Clean(strings.TrimSpace(workspaceRoot))
	for _, p := range paths {
		cleaned := strings.TrimSpace(p)
		if cleaned == "" {
			continue
		}
		if MatchGlob(pattern, cleaned) {
			return true
		}
		if root != "" && root != "." {
			if rel, err := filepath.Rel(root, cleaned); err == nil && !strings.HasPrefix(rel, "..") {
				if MatchGlob(pattern, rel) {
					return true
				}
			}
		}
	}
	return false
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
		prefix := tokens[0]
		if len(tokens) >= 2 && isSubcommandToken(tokens[1]) {
			prefix = tokens[0] + " " + tokens[1]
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

	toolName := ""
	if item != nil {
		toolName = strings.TrimSpace(item.ToolName)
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
