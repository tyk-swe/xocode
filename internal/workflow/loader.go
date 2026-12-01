package workflow

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"text/template"
	"time"

	"github.com/tyk-swe/xocode/internal/config"
	"github.com/tyk-swe/xocode/internal/domain"
	"gopkg.in/yaml.v3"
)

// StepType identifies the execution kind of a declarative workflow step.
type StepType string

const (
	StepTypeShell StepType = StepType(domain.WorkflowStepShell)
	StepTypeAgent StepType = StepType(domain.WorkflowStepAgent)
	StepTypeAsk   StepType = StepType(domain.WorkflowStepAsk)
)

// InputType declares the expected scalar type of a workflow input parameter.
type InputType string

const (
	InputTypeString InputType = "string"
	InputTypeInt    InputType = "int"
	InputTypeNumber InputType = "number"
	InputTypeBool   InputType = "bool"
)

// Definition represents a declarative YAML workflow pipeline.
type Definition struct {
	Name        string               `yaml:"name" json:"name"`
	Version     int                  `yaml:"version,omitempty" json:"version,omitempty"`
	Description string               `yaml:"description,omitempty" json:"description,omitempty"`
	Title       string               `yaml:"title,omitempty" json:"title,omitempty"`
	Concurrency int                  `yaml:"concurrency,omitempty" json:"concurrency,omitempty"`
	Inputs      map[string]InputSpec `yaml:"inputs,omitempty" json:"inputs,omitempty"`
	Steps       []StepSpec           `yaml:"steps" json:"steps"`

	// Metadata populated by the loader (excluded from YAML).
	SourcePath string `yaml:"-" json:"sourcePath,omitempty"`
	RawYAML    string `yaml:"-" json:"-"`
}

// InputSpec describes one typed workflow input with optional default and required flag.
type InputSpec struct {
	Type        InputType `yaml:"type,omitempty" json:"type,omitempty"`
	Description string    `yaml:"description,omitempty" json:"description,omitempty"`
	Required    bool      `yaml:"required,omitempty" json:"required,omitempty"`
	Default     any       `yaml:"default,omitempty" json:"default,omitempty"`
}

// StepSpec describes one ordered step in a workflow Definition.
type StepSpec struct {
	ID          string   `yaml:"id" json:"id"`
	Name        string   `yaml:"name,omitempty" json:"name,omitempty"`
	Type        StepType `yaml:"type" json:"type"`
	Description string   `yaml:"description,omitempty" json:"description,omitempty"`
	When        string   `yaml:"when,omitempty" json:"when,omitempty"`
	Retries     int      `yaml:"retries,omitempty" json:"retries,omitempty"`

	// Shell step configuration.
	Cmd     string            `yaml:"cmd,omitempty" json:"cmd,omitempty"`
	Command string            `yaml:"command,omitempty" json:"command,omitempty"`
	Cwd     string            `yaml:"cwd,omitempty" json:"cwd,omitempty"`
	Env     map[string]string `yaml:"env,omitempty" json:"env,omitempty"`
	Timeout string            `yaml:"timeout,omitempty" json:"timeout,omitempty"`

	// Agent step configuration.
	Prompt          string                    `yaml:"prompt,omitempty" json:"prompt,omitempty"`
	Provider        domain.ProviderInstanceID `yaml:"provider,omitempty" json:"provider,omitempty"`
	Model           string                    `yaml:"model,omitempty" json:"model,omitempty"`
	RuntimeMode     domain.RuntimeMode        `yaml:"runtime_mode,omitempty" json:"runtimeMode,omitempty"`
	InteractionMode domain.InteractionMode    `yaml:"interaction_mode,omitempty" json:"interactionMode,omitempty"`
	Worktree        bool                      `yaml:"worktree,omitempty" json:"worktree,omitempty"`

	// Ask step configuration.
	Title    string            `yaml:"title,omitempty" json:"title,omitempty"`
	Choices  []AskChoiceSpec   `yaml:"choices,omitempty" json:"choices,omitempty"`
	OnChoice map[string]string `yaml:"on_choice,omitempty" json:"onChoice,omitempty"`
}

// EffectiveCmd returns the shell command configured on the step.
func (s StepSpec) EffectiveCmd() string {
	if s.Cmd != "" {
		return s.Cmd
	}
	return s.Command
}

// DisplayName returns the step's human-friendly name, falling back to ID.
func (s StepSpec) DisplayName() string {
	if s.Name != "" {
		return s.Name
	}
	return s.ID
}

// AskChoiceSpec describes one selectable choice in an `ask` workflow step.
// It supports both YAML scalars ("approve") and structured objects ({value, label, description, require_reason}).
type AskChoiceSpec struct {
	Value         string `yaml:"value" json:"value"`
	Label         string `yaml:"label,omitempty" json:"label,omitempty"`
	Description   string `yaml:"description,omitempty" json:"description,omitempty"`
	RequireReason bool   `yaml:"require_reason,omitempty" json:"requireReason,omitempty"`
}

// UnmarshalYAML accepts either a plain string or a structured mapping.
func (c *AskChoiceSpec) UnmarshalYAML(node *yaml.Node) error {
	if node.Kind == yaml.ScalarNode {
		var s string
		if err := node.Decode(&s); err != nil {
			return err
		}
		c.Value = s
		c.Label = s
		return nil
	}
	type rawChoice AskChoiceSpec
	var raw rawChoice
	if err := node.Decode(&raw); err != nil {
		return err
	}
	*c = AskChoiceSpec(raw)
	if c.Label == "" {
		c.Label = c.Value
	}
	return nil
}

func (c AskChoiceSpec) ToDomainOption() domain.WorkflowAskOption {
	label := c.Label
	if label == "" {
		label = c.Value
	}
	return domain.WorkflowAskOption{
		Value:         c.Value,
		Label:         label,
		Description:   c.Description,
		RequireReason: c.RequireReason,
	}
}

var validStepIDPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]*$`)

// Parse decodes and validates a YAML workflow definition.
func Parse(data []byte, sourcePath string) (Definition, error) {
	var def Definition
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(&def); err != nil {
		if sourcePath != "" {
			return Definition{}, fmt.Errorf("parse workflow %s: %w", sourcePath, err)
		}
		return Definition{}, fmt.Errorf("parse workflow: %w", err)
	}
	def.SourcePath = sourcePath
	def.RawYAML = string(data)
	normalizeDefinition(&def)
	if err := Validate(def); err != nil {
		if sourcePath != "" {
			return Definition{}, fmt.Errorf("validate workflow %s: %w", sourcePath, err)
		}
		return Definition{}, fmt.Errorf("validate workflow: %w", err)
	}
	return def, nil
}

// LoadFile reads, parses, and validates a single workflow YAML file from disk.
func LoadFile(path string) (Definition, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return Definition{}, fmt.Errorf("read workflow %s: %w", path, err)
	}
	return Parse(data, path)
}

func normalizeDefinition(def *Definition) {
	if def.Version == 0 {
		def.Version = 1
	}
	for name, spec := range def.Inputs {
		if spec.Type == "" {
			spec.Type = InputTypeString
			def.Inputs[name] = spec
		}
	}
	for i := range def.Steps {
		if def.Steps[i].ID == "" && def.Steps[i].Name != "" {
			def.Steps[i].ID = def.Steps[i].Name
		}
		for j := range def.Steps[i].Choices {
			if def.Steps[i].Choices[j].Label == "" {
				def.Steps[i].Choices[j].Label = def.Steps[i].Choices[j].Value
			}
		}
	}
}

// Validate checks that a workflow Definition is structurally valid and safe to run.
func Validate(def Definition) error {
	if strings.TrimSpace(def.Name) == "" {
		return errors.New("workflow name is required")
	}
	if def.Version < 1 {
		return fmt.Errorf("workflow %q: version must be >= 1, got %d", def.Name, def.Version)
	}
	if def.Concurrency < 0 {
		return fmt.Errorf("workflow %q: concurrency must be >= 0, got %d", def.Name, def.Concurrency)
	}
	if def.Title != "" {
		if err := validateTemplateSyntax("title", def.Title); err != nil {
			return fmt.Errorf("workflow %q: %w", def.Name, err)
		}
	}

	for inputName, spec := range def.Inputs {
		if strings.TrimSpace(inputName) == "" {
			return fmt.Errorf("workflow %q: input name must not be empty", def.Name)
		}
		t := spec.Type
		if t == "" {
			t = InputTypeString
		}
		if !validInputType(t) {
			return fmt.Errorf("workflow %q: input %q has unsupported type %q", def.Name, inputName, spec.Type)
		}
		if spec.Default != nil {
			if _, err := coerceInputValue(inputName, t, spec.Default); err != nil {
				return fmt.Errorf("workflow %q: input %q default: %w", def.Name, inputName, err)
			}
		}
	}

	if len(def.Steps) == 0 {
		return fmt.Errorf("workflow %q: must define at least one step", def.Name)
	}

	seenIDs := make(map[string]int, len(def.Steps))
	for i, step := range def.Steps {
		if strings.TrimSpace(step.ID) == "" {
			return fmt.Errorf("workflow %q: step[%d] missing required id", def.Name, i)
		}
		if !validStepIDPattern.MatchString(step.ID) {
			return fmt.Errorf("workflow %q: step %q has invalid id (allowed: letters, digits, '_', '-')", def.Name, step.ID)
		}
		if prevIdx, dup := seenIDs[step.ID]; dup {
			return fmt.Errorf("workflow %q: duplicate step id %q (at step[%d] and step[%d])", def.Name, step.ID, prevIdx, i)
		}
		seenIDs[step.ID] = i

		if step.Retries < 0 {
			return fmt.Errorf("workflow %q: step %q retries must be >= 0, got %d", def.Name, step.ID, step.Retries)
		}
		if step.Timeout != "" {
			dur, err := time.ParseDuration(step.Timeout)
			if err != nil || dur <= 0 {
				return fmt.Errorf("workflow %q: step %q invalid timeout %q", def.Name, step.ID, step.Timeout)
			}
		}
		if step.When != "" {
			if err := validateTemplateSyntax(step.ID+".when", step.When); err != nil {
				return fmt.Errorf("workflow %q: %w", def.Name, err)
			}
		}

		switch step.Type {
		case StepTypeShell:
			cmd := step.EffectiveCmd()
			if strings.TrimSpace(cmd) == "" {
				return fmt.Errorf("workflow %q: shell step %q requires non-empty cmd", def.Name, step.ID)
			}
			if err := validateTemplateSyntax(step.ID+".cmd", cmd); err != nil {
				return fmt.Errorf("workflow %q: %w", def.Name, err)
			}
			if step.Cwd != "" {
				if err := validateTemplateSyntax(step.ID+".cwd", step.Cwd); err != nil {
					return fmt.Errorf("workflow %q: %w", def.Name, err)
				}
			}
			for k, v := range step.Env {
				if err := validateTemplateSyntax(step.ID+".env."+k, v); err != nil {
					return fmt.Errorf("workflow %q: %w", def.Name, err)
				}
			}

		case StepTypeAgent:
			if strings.TrimSpace(step.Prompt) == "" {
				return fmt.Errorf("workflow %q: agent step %q requires non-empty prompt", def.Name, step.ID)
			}
			if err := validateTemplateSyntax(step.ID+".prompt", step.Prompt); err != nil {
				return fmt.Errorf("workflow %q: %w", def.Name, err)
			}
			if step.RuntimeMode != "" && !domain.ValidRuntimeMode(step.RuntimeMode) {
				return fmt.Errorf("workflow %q: agent step %q has invalid runtime_mode %q", def.Name, step.ID, step.RuntimeMode)
			}
			if step.InteractionMode != "" && !domain.ValidInteractionMode(step.InteractionMode) {
				return fmt.Errorf("workflow %q: agent step %q has invalid interaction_mode %q", def.Name, step.ID, step.InteractionMode)
			}

		case StepTypeAsk:
			if strings.TrimSpace(step.Title) == "" && strings.TrimSpace(step.Prompt) == "" {
				return fmt.Errorf("workflow %q: ask step %q requires title or prompt", def.Name, step.ID)
			}
			if step.Title != "" {
				if err := validateTemplateSyntax(step.ID+".title", step.Title); err != nil {
					return fmt.Errorf("workflow %q: %w", def.Name, err)
				}
			}
			if step.Prompt != "" {
				if err := validateTemplateSyntax(step.ID+".prompt", step.Prompt); err != nil {
					return fmt.Errorf("workflow %q: %w", def.Name, err)
				}
			}
			seenChoices := make(map[string]bool, len(step.Choices))
			for j, ch := range step.Choices {
				if strings.TrimSpace(ch.Value) == "" {
					return fmt.Errorf("workflow %q: ask step %q choice[%d] missing value", def.Name, step.ID, j)
				}
				if seenChoices[ch.Value] {
					return fmt.Errorf("workflow %q: ask step %q has duplicate choice value %q", def.Name, step.ID, ch.Value)
				}
				seenChoices[ch.Value] = true
			}

		default:
			return fmt.Errorf("workflow %q: step %q has invalid type %q (expected shell, agent, or ask)", def.Name, step.ID, step.Type)
		}
	}

	for i, step := range def.Steps {
		if step.Type != StepTypeAsk || len(step.OnChoice) == 0 {
			continue
		}
		validChoices := make(map[string]bool, len(step.Choices))
		for _, ch := range step.Choices {
			validChoices[ch.Value] = true
		}
		choices := make([]string, 0, len(step.OnChoice))
		for choice := range step.OnChoice {
			choices = append(choices, choice)
		}
		sort.Strings(choices)
		for _, choice := range choices {
			if len(validChoices) > 0 && !validChoices[choice] {
				return fmt.Errorf("workflow %q: ask step %q on_choice references undeclared choice %q", def.Name, step.ID, choice)
			}
			target := step.OnChoice[choice]
			switch target {
			case "", "continue", "stop", "cancel":
				continue
			default:
				targetIdx, ok := seenIDs[target]
				if !ok {
					return fmt.Errorf("workflow %q: ask step %q on_choice[%q] references unknown step %q", def.Name, step.ID, choice, target)
				}
				if targetIdx <= i {
					return fmt.Errorf("workflow %q: ask step %q on_choice[%q] target %q must refer to a later step", def.Name, step.ID, choice, target)
				}
			}
		}
	}

	return nil
}

// ResolveInputs validates user-supplied inputs against def.Inputs and applies defaults.
func ResolveInputs(def Definition, provided map[string]any) (map[string]any, error) {
	resolved := make(map[string]any, len(def.Inputs)+len(provided))
	for k, v := range provided {
		resolved[k] = v
	}

	// Sort keys for deterministic error reporting.
	names := make([]string, 0, len(def.Inputs))
	for name := range def.Inputs {
		names = append(names, name)
	}
	sort.Strings(names)

	for _, name := range names {
		spec := def.Inputs[name]
		t := spec.Type
		if t == "" {
			t = InputTypeString
		}
		val, hasProvided := provided[name]
		if hasProvided && val != nil {
			coerced, err := coerceInputValue(name, t, val)
			if err != nil {
				return nil, fmt.Errorf("workflow %q: %w", def.Name, err)
			}
			resolved[name] = coerced
			continue
		}
		if spec.Default != nil {
			coerced, err := coerceInputValue(name, t, spec.Default)
			if err != nil {
				return nil, fmt.Errorf("workflow %q: input %q default: %w", def.Name, name, err)
			}
			resolved[name] = coerced
			continue
		}
		if spec.Required {
			return nil, fmt.Errorf("workflow %q: missing required input %q", def.Name, name)
		}
		resolved[name] = zeroValueForInputType(t)
	}

	return resolved, nil
}

func validInputType(t InputType) bool {
	switch t {
	case InputTypeString, InputTypeInt, InputTypeNumber, InputTypeBool:
		return true
	default:
		return false
	}
}

func zeroValueForInputType(t InputType) any {
	switch t {
	case InputTypeInt:
		return 0
	case InputTypeNumber:
		return float64(0)
	case InputTypeBool:
		return false
	default:
		return ""
	}
}

func coerceInputValue(name string, t InputType, val any) (any, error) {
	switch t {
	case InputTypeString:
		switch v := val.(type) {
		case string:
			return v, nil
		default:
			return nil, fmt.Errorf("input %q expects string, got %T", name, val)
		}
	case InputTypeInt:
		switch v := val.(type) {
		case int:
			return v, nil
		case int64:
			return int(v), nil
		case int32:
			return int(v), nil
		case uint:
			return int(v), nil
		case uint64:
			return int(v), nil
		case float64:
			if math.IsNaN(v) || math.IsInf(v, 0) || math.Trunc(v) != v {
				return nil, fmt.Errorf("input %q expects int, got non-integer number %v", name, v)
			}
			return int(v), nil
		case json.Number:
			resolved, err := coerceInputValue(name, t, v.String())
			if err != nil && v.String() == strconv.FormatFloat(float64(math.MinInt), 'f', -1, 64) {
				return math.MinInt, nil
			}
			return resolved, err
		case string:
			parsed, err := strconv.Atoi(strings.TrimSpace(v))
			if err != nil {
				return nil, fmt.Errorf("input %q expects int, got %q", name, v)
			}
			return parsed, nil
		default:
			return nil, fmt.Errorf("input %q expects int, got %T", name, val)
		}
	case InputTypeNumber:
		switch v := val.(type) {
		case float64:
			if math.IsNaN(v) || math.IsInf(v, 0) {
				return nil, fmt.Errorf("input %q expects finite number", name)
			}
			return v, nil
		case float32:
			return coerceInputValue(name, t, float64(v))
		case int:
			return float64(v), nil
		case int64:
			return float64(v), nil
		case json.Number:
			return coerceInputValue(name, t, v.String())
		case string:
			parsed, err := strconv.ParseFloat(strings.TrimSpace(v), 64)
			if err != nil {
				return nil, fmt.Errorf("input %q expects number, got %q", name, v)
			}
			return coerceInputValue(name, t, parsed)
		default:
			return nil, fmt.Errorf("input %q expects number, got %T", name, val)
		}
	case InputTypeBool:
		switch v := val.(type) {
		case bool:
			return v, nil
		case string:
			parsed, err := strconv.ParseBool(strings.TrimSpace(v))
			if err != nil {
				return nil, fmt.Errorf("input %q expects bool, got %q", name, v)
			}
			return parsed, nil
		default:
			return nil, fmt.Errorf("input %q expects bool, got %T", name, val)
		}
	default:
		return nil, fmt.Errorf("input %q has unsupported type %q", name, t)
	}
}

// DiscoverDir loads and validates all *.yaml / *.yml workflow files directly inside dir.
// Dot-files and subdirectories are ignored. A missing directory returns (nil, nil).
func DiscoverDir(dir string) ([]Definition, error) {
	if strings.TrimSpace(dir) == "" {
		return nil, nil
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("read workflows dir %s: %w", dir, err)
	}

	var files []string
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		name := entry.Name()
		if strings.HasPrefix(name, ".") {
			continue
		}
		ext := strings.ToLower(filepath.Ext(name))
		if ext != ".yaml" && ext != ".yml" {
			continue
		}
		files = append(files, filepath.Join(dir, name))
	}
	sort.Strings(files)

	defs := make([]Definition, 0, len(files))
	for _, f := range files {
		def, err := LoadFile(f)
		if err != nil {
			return nil, err
		}
		defs = append(defs, def)
	}
	return defs, nil
}

// Discover loads workflows from the user config home (`<homeDir>/workflows`) and the
// project directory (`<projectDir>/.xocode/workflows`). Project workflows override global
// workflows with the same name.
// If homeDir is empty, config.ResolveHomeDir() is used.
func Discover(homeDir, projectDir string) ([]Definition, error) {
	if homeDir == "" {
		resolved, err := config.ResolveHomeDir()
		if err == nil {
			homeDir = resolved
		}
	}

	byName := make(map[string]Definition)
	if homeDir != "" {
		globalDir := filepath.Join(homeDir, config.WorkflowsDirName)
		globalDefs, err := DiscoverDir(globalDir)
		if err != nil {
			return nil, err
		}
		for _, d := range globalDefs {
			byName[d.Name] = d
		}
	}

	if projectDir != "" {
		projDir := filepath.Join(projectDir, config.DefaultDirName, config.WorkflowsDirName)
		projDefs, err := DiscoverDir(projDir)
		if err != nil {
			return nil, err
		}
		for _, d := range projDefs {
			byName[d.Name] = d
		}
	}

	out := make([]Definition, 0, len(byName))
	for _, d := range byName {
		out = append(out, d)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Name != out[j].Name {
			return out[i].Name < out[j].Name
		}
		return out[i].Version < out[j].Version
	})
	return out, nil
}

// FindByName locates a workflow by name from global/project workflow directories,
// or loads it directly if nameOrPath refers to an existing YAML file on disk.
func FindByName(homeDir, projectDir, nameOrPath string) (Definition, bool, error) {
	if strings.TrimSpace(nameOrPath) == "" {
		return Definition{}, false, nil
	}
	if info, err := os.Stat(nameOrPath); err == nil && !info.IsDir() {
		def, err := LoadFile(nameOrPath)
		if err != nil {
			return Definition{}, false, err
		}
		return def, true, nil
	}
	defs, err := Discover(homeDir, projectDir)
	if err != nil {
		return Definition{}, false, err
	}
	for _, d := range defs {
		if d.Name == nameOrPath {
			return d, true, nil
		}
	}
	return Definition{}, false, nil
}

// StepTemplateData exposes a completed/skipped step's outputs to subsequent templates
// via `{{.Steps.<id>.Output}}`, `{{.Steps.<id>.Choice}}`, etc.
type StepTemplateData struct {
	ID       string
	Status   string
	Output   string
	Stdout   string
	Stderr   string
	ExitCode int
	Choice   string
	Reason   string
	ThreadID string
	Error    string
}

// TemplateContext is the root data object passed to safe text/template interpolation.
type TemplateContext struct {
	RunID        string
	WorkflowName string
	WorkDir      string
	Inputs       map[string]any
	Steps        map[string]StepTemplateData
}

var safeTemplateFuncs = template.FuncMap{
	"trim":      strings.TrimSpace,
	"lower":     strings.ToLower,
	"upper":     strings.ToUpper,
	"contains":  strings.Contains,
	"hasPrefix": strings.HasPrefix,
	"hasSuffix": strings.HasSuffix,
	"default": func(fallback, val any) any {
		if val == nil {
			return fallback
		}
		if s, ok := val.(string); ok && s == "" {
			return fallback
		}
		return val
	},
	"json": func(v any) (string, error) {
		raw, err := json.Marshal(v)
		if err != nil {
			return "", err
		}
		return string(raw), nil
	},
	"shellQuote": func(v any) string {
		s := fmt.Sprint(v)
		return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
	},
}

func validateTemplateSyntax(field, text string) error {
	if !strings.Contains(text, "{{") {
		return nil
	}
	_, err := template.New(field).Funcs(safeTemplateFuncs).Option("missingkey=error").Parse(text)
	if err != nil {
		return fmt.Errorf("invalid template in %s: %w", field, err)
	}
	return nil
}

// RenderTemplate safely interpolates a Go text/template string with missingkey=error.
func RenderTemplate(field, tmplText string, ctx TemplateContext) (string, error) {
	if !strings.Contains(tmplText, "{{") {
		return tmplText, nil
	}
	t, err := template.New(field).Funcs(safeTemplateFuncs).Option("missingkey=error").Parse(tmplText)
	if err != nil {
		return "", fmt.Errorf("parse template %s: %w", field, err)
	}
	var buf bytes.Buffer
	if err := t.Execute(&buf, ctx); err != nil {
		return "", fmt.Errorf("render template %s: %w", field, err)
	}
	return buf.String(), nil
}

// EvalWhen evaluates a step's optional `when` condition against TemplateContext.
// Supports Go template boolean expressions (e.g. `{{eq .Steps.gate.Choice "ship"}}`),
// simple truthy values (e.g. `{{.Inputs.deploy}}`), and `==` / `!=` comparisons
// (e.g. `{{.Steps.gate.Choice}} == ship`).
func EvalWhen(expr string, ctx TemplateContext) (bool, error) {
	expr = strings.TrimSpace(expr)
	if expr == "" {
		return true, nil
	}
	rendered, err := RenderTemplate("when", expr, ctx)
	if err != nil {
		return false, err
	}
	rendered = strings.TrimSpace(rendered)
	if lhs, rhs, ok := splitComparison(rendered, "=="); ok {
		return unquoteToken(lhs) == unquoteToken(rhs), nil
	}
	if lhs, rhs, ok := splitComparison(rendered, "!="); ok {
		return unquoteToken(lhs) != unquoteToken(rhs), nil
	}
	return isTruthy(rendered), nil
}

func splitComparison(s, op string) (string, string, bool) {
	idx := strings.Index(s, op)
	if idx < 0 {
		return "", "", false
	}
	return strings.TrimSpace(s[:idx]), strings.TrimSpace(s[idx+len(op):]), true
}

func unquoteToken(s string) string {
	s = strings.TrimSpace(s)
	if len(s) >= 2 {
		if (s[0] == '"' && s[len(s)-1] == '"') || (s[0] == '\'' && s[len(s)-1] == '\'') {
			return s[1 : len(s)-1]
		}
	}
	return s
}

func isTruthy(s string) bool {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "", "false", "0", "no", "off", "nil", "null", "<no value>":
		return false
	default:
		return true
	}
}
