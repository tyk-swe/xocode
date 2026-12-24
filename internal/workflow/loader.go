package workflow

import (
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"math/big"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"text/template"
	"time"

	"github.com/santhosh-tekuri/jsonschema/v6"
	"github.com/tyk-swe/xocode/internal/config"
	"github.com/tyk-swe/xocode/internal/domain"
	"gopkg.in/yaml.v3"
)

type StepType string

const (
	StepTypeShell StepType = StepType(domain.WorkflowStepShell)
	StepTypeAgent StepType = StepType(domain.WorkflowStepAgent)
	StepTypeAsk   StepType = StepType(domain.WorkflowStepAsk)
	StepTypeWait  StepType = StepType(domain.WorkflowStepWait)
)

type InputType string

const (
	InputTypeString InputType = "string"
	InputTypeInt    InputType = "int"
	InputTypeNumber InputType = "number"
	InputTypeBool   InputType = "bool"
)

type TriggerType string

const (
	TriggerTypeSchedule    TriggerType = "schedule"
	TriggerTypeIssue       TriggerType = "issue"
	TriggerTypePullRequest TriggerType = "pull_request"
)

type PoolSpec struct {
	Concurrency int `yaml:"concurrency" json:"concurrency"`
}

func (p *PoolSpec) UnmarshalYAML(node *yaml.Node) error {
	if node.Kind == yaml.ScalarNode {
		var limit int
		if err := node.Decode(&limit); err != nil {
			return fmt.Errorf("pool concurrency must be an integer: %w", err)
		}
		p.Concurrency = limit
		return nil
	}
	if node.Kind != yaml.MappingNode {
		return errors.New("pool definition must be an integer or mapping")
	}
	for i := 0; i+1 < len(node.Content); i += 2 {
		key := node.Content[i].Value
		if key != "concurrency" {
			return fmt.Errorf("unknown field %q in pool definition", key)
		}
	}
	type rawPool PoolSpec
	var raw rawPool
	if err := node.Decode(&raw); err != nil {
		return err
	}
	*p = PoolSpec(raw)
	return nil
}

type TriggerSpec struct {
	Type      TriggerType    `yaml:"type" json:"type"`
	Every     string         `yaml:"every,omitempty" json:"every,omitempty"`
	TimeOfDay string         `yaml:"time_of_day,omitempty" json:"timeOfDay,omitempty"`
	TimeZone  string         `yaml:"time_zone,omitempty" json:"timeZone,omitempty"`
	Weekdays  []int          `yaml:"weekdays,omitempty" json:"weekdays,omitempty"`
	State     string         `yaml:"state,omitempty" json:"state,omitempty"`
	Query     string         `yaml:"query,omitempty" json:"query,omitempty"`
	Labels    []string       `yaml:"labels,omitempty" json:"labels,omitempty"`
	Draft     *bool          `yaml:"draft,omitempty" json:"draft,omitempty"`
	Limit     int            `yaml:"limit,omitempty" json:"limit,omitempty"`
	Inputs    map[string]any `yaml:"inputs,omitempty" json:"inputs,omitempty"`
}

type Definition struct {
	Tags        []string             `yaml:"tags,omitempty" json:"tags,omitempty"`
	Subject     string               `yaml:"subject,omitempty" json:"subject,omitempty"`
	Name        string               `yaml:"name" json:"name"`
	Version     int                  `yaml:"version,omitempty" json:"version,omitempty"`
	Description string               `yaml:"description,omitempty" json:"description,omitempty"`
	Title       string               `yaml:"title,omitempty" json:"title,omitempty"`
	Concurrency int                  `yaml:"concurrency,omitempty" json:"concurrency,omitempty"`
	Pools       map[string]PoolSpec  `yaml:"pools,omitempty" json:"pools,omitempty"`
	Inputs      map[string]InputSpec `yaml:"inputs,omitempty" json:"inputs,omitempty"`
	Hooks       []string             `yaml:"hooks,omitempty" json:"hooks,omitempty"`
	Triggers    []TriggerSpec        `yaml:"triggers,omitempty" json:"triggers,omitempty"`
	Steps       []StepSpec           `yaml:"steps" json:"steps"`

	SourcePath string `yaml:"-" json:"sourcePath,omitempty"`
	RawYAML    string `yaml:"-" json:"-"`
}

func (d Definition) WithAgentDefaults(modes domain.StartedModes) Definition {
	steps := slices.Clone(d.Steps)
	for i, step := range steps {
		if step.Type != StepTypeAgent {
			continue
		}
		steps[i].RuntimeMode = cmp.Or(step.RuntimeMode, modes.RuntimeMode)
		steps[i].InteractionMode = cmp.Or(step.InteractionMode, modes.InteractionMode)
	}
	resolved := d
	resolved.Steps = steps
	return resolved
}

type InputSpec struct {
	Type        InputType `yaml:"type,omitempty" json:"type,omitempty"`
	Description string    `yaml:"description,omitempty" json:"description,omitempty"`
	Required    bool      `yaml:"required,omitempty" json:"required,omitempty"`
	Default     any       `yaml:"default,omitempty" json:"default,omitempty"`
}

type StepSpec struct {
	Kind        string   `yaml:"kind,omitempty" json:"kind,omitempty"`
	ID          string   `yaml:"id" json:"id"`
	Name        string   `yaml:"name,omitempty" json:"name,omitempty"`
	Type        StepType `yaml:"type" json:"type"`
	Description string   `yaml:"description,omitempty" json:"description,omitempty"`
	When        string   `yaml:"when,omitempty" json:"when,omitempty"`
	Retries     int      `yaml:"retries,omitempty" json:"retries,omitempty"`
	Pool        string   `yaml:"pool,omitempty" json:"pool,omitempty"`

	Cmd     string            `yaml:"cmd,omitempty" json:"cmd,omitempty"`
	Command string            `yaml:"command,omitempty" json:"command,omitempty"`
	Cwd     string            `yaml:"cwd,omitempty" json:"cwd,omitempty"`
	Env     map[string]string `yaml:"env,omitempty" json:"env,omitempty"`
	Timeout string            `yaml:"timeout,omitempty" json:"timeout,omitempty"`

	Prompt          string                    `yaml:"prompt,omitempty" json:"prompt,omitempty"`
	Provider        domain.ProviderInstanceID `yaml:"provider,omitempty" json:"provider,omitempty"`
	Model           string                    `yaml:"model,omitempty" json:"model,omitempty"`
	RuntimeMode     domain.RuntimeMode        `yaml:"runtime_mode,omitempty" json:"runtimeMode,omitempty"`
	InteractionMode domain.InteractionMode    `yaml:"interaction_mode,omitempty" json:"interactionMode,omitempty"`
	Worktree        bool                      `yaml:"worktree,omitempty" json:"worktree,omitempty"`
	OutputSchema    map[string]any            `yaml:"output_schema,omitempty" json:"outputSchema,omitempty"`
	Quiet           string                    `yaml:"quiet,omitempty" json:"quiet,omitempty"`

	Title    string            `yaml:"title,omitempty" json:"title,omitempty"`
	Choices  []AskChoiceSpec   `yaml:"choices,omitempty" json:"choices,omitempty"`
	OnChoice map[string]string `yaml:"on_choice,omitempty" json:"onChoice,omitempty"`
	Channel  string            `yaml:"channel,omitempty" json:"channel,omitempty"`
}

func (s StepSpec) EffectiveCmd() string { return cmp.Or(s.Cmd, s.Command) }
func (s StepSpec) DisplayName() string  { return cmp.Or(s.Name, s.ID) }

type AskChoiceSpec struct {
	Value         string `yaml:"value" json:"value"`
	Label         string `yaml:"label,omitempty" json:"label,omitempty"`
	Description   string `yaml:"description,omitempty" json:"description,omitempty"`
	RequireReason bool   `yaml:"require_reason,omitempty" json:"requireReason,omitempty"`
}

func (c *AskChoiceSpec) UnmarshalYAML(node *yaml.Node) error {
	if node.Kind == yaml.ScalarNode {
		var s string
		if err := node.Decode(&s); err != nil {
			return err
		}
		c.Value, c.Label = s, s
		return nil
	}
	if node.Kind != yaml.MappingNode {
		return fmt.Errorf("ask choice must be a string or mapping")
	}
	for i := 0; i+1 < len(node.Content); i += 2 {
		key := node.Content[i].Value
		switch key {
		case "value", "label", "description", "require_reason":
		default:
			return fmt.Errorf("unknown field %q in ask choice", key)
		}
	}
	type rawChoice AskChoiceSpec
	var raw rawChoice
	if err := node.Decode(&raw); err != nil {
		return err
	}
	*c = AskChoiceSpec(raw)
	c.Label = cmp.Or(c.Label, c.Value)
	return nil
}

func (c AskChoiceSpec) ToDomainOption() domain.WorkflowAskOption {
	return domain.WorkflowAskOption{
		Value:         c.Value,
		Label:         cmp.Or(c.Label, c.Value),
		Description:   c.Description,
		RequireReason: c.RequireReason,
	}
}

var validStepIDPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]*$`)

func Parse(data []byte, sourcePath string) (Definition, error) {
	var def Definition
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(&def); err != nil {
		return Definition{}, wrapSourceErr("parse workflow", sourcePath, err)
	}
	def.SourcePath = sourcePath
	def.RawYAML = string(data)
	normalizeDefinition(&def)
	if err := Validate(def); err != nil {
		return Definition{}, wrapSourceErr("validate workflow", sourcePath, err)
	}
	return def, nil
}

func wrapSourceErr(op, sourcePath string, err error) error {
	if sourcePath != "" {
		return fmt.Errorf("%s %s: %w", op, sourcePath, err)
	}
	return fmt.Errorf("%s: %w", op, err)
}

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
	for i := range def.Triggers {
		if def.Triggers[i].Type == "pr" {
			def.Triggers[i].Type = TriggerTypePullRequest
		}
	}
	for i := range def.Steps {
		if def.Steps[i].ID == "" && def.Steps[i].Name != "" {
			def.Steps[i].ID = def.Steps[i].Name
		}
		for j := range def.Steps[i].Choices {
			def.Steps[i].Choices[j].Label = cmp.Or(def.Steps[i].Choices[j].Label, def.Steps[i].Choices[j].Value)
		}
	}
}

func Validate(def Definition) error {
	if strings.TrimSpace(def.Name) == "" {
		return errors.New("workflow name is required")
	}
	if err := validateDefinitionBody(def); err != nil {
		return fmt.Errorf("workflow %q: %w", def.Name, err)
	}
	return nil
}

func validateDefinitionBody(def Definition) error {
	if def.Version < 1 {
		return fmt.Errorf("version must be >= 1, got %d", def.Version)
	}
	if def.Concurrency < 0 {
		return fmt.Errorf("concurrency must be >= 0, got %d", def.Concurrency)
	}
	if err := validateTemplateSyntax("title", def.Title); err != nil {
		return err
	}

	for inputName, spec := range def.Inputs {
		if strings.TrimSpace(inputName) == "" {
			return errors.New("input name must not be empty")
		}
		t := cmp.Or(spec.Type, InputTypeString)
		if !validInputType(t) {
			return fmt.Errorf("input %q has unsupported type %q", inputName, spec.Type)
		}
		if spec.Default != nil {
			if _, err := coerceInputValue(inputName, t, spec.Default); err != nil {
				return fmt.Errorf("input %q default: %w", inputName, err)
			}
		}
	}

	for i, hook := range def.Hooks {
		if strings.TrimSpace(hook) == "" {
			return fmt.Errorf("hook[%d] needs a name", i)
		}
		if slices.Contains(def.Hooks[:i], hook) {
			return fmt.Errorf("duplicate hook %q", hook)
		}
	}

	for poolName, pool := range def.Pools {
		if strings.TrimSpace(poolName) == "" {
			return errors.New("pool name must not be empty")
		}
		if pool.Concurrency < 1 {
			return fmt.Errorf("pool %q concurrency must be >= 1, got %d", poolName, pool.Concurrency)
		}
	}

	for i, trigger := range def.Triggers {
		if err := validateTrigger(i, trigger); err != nil {
			return err
		}
	}

	if len(def.Steps) == 0 {
		return errors.New("must define at least one step")
	}

	seenIDs := make(map[string]int, len(def.Steps))
	for i, step := range def.Steps {
		if err := validateStep(i, step, def.Pools, seenIDs); err != nil {
			return err
		}
		seenIDs[step.ID] = i
	}
	return validateAskRoutingTargets(def.Steps, seenIDs)
}

func validateTrigger(idx int, t TriggerSpec) error {
	switch t.Type {
	case TriggerTypeSchedule:
		hasEvery := strings.TrimSpace(t.Every) != ""
		hasTime := strings.TrimSpace(t.TimeOfDay) != ""
		if hasEvery == hasTime {
			return fmt.Errorf("trigger[%d] schedule must specify either every or time_of_day", idx)
		}
		if hasEvery {
			dur, err := time.ParseDuration(strings.TrimSpace(t.Every))
			if err != nil || dur < time.Second {
				return fmt.Errorf("trigger[%d] schedule every must be a duration >= 1s, got %q", idx, t.Every)
			}
		}
		if hasTime {
			if _, err := time.Parse("15:04", strings.TrimSpace(t.TimeOfDay)); err != nil {
				return fmt.Errorf("trigger[%d] schedule time_of_day must be HH:MM, got %q", idx, t.TimeOfDay)
			}
			if tz := strings.TrimSpace(t.TimeZone); tz != "" {
				if _, err := time.LoadLocation(tz); err != nil {
					return fmt.Errorf("trigger[%d] schedule invalid time_zone %q: %w", idx, t.TimeZone, err)
				}
			}
			for _, day := range t.Weekdays {
				if day < int(time.Sunday) || day > int(time.Saturday) {
					return fmt.Errorf("trigger[%d] schedule invalid weekday %d (expected 0 to 6)", idx, day)
				}
			}
		}
	case TriggerTypeIssue, TriggerTypePullRequest:
		if t.Limit < 0 {
			return fmt.Errorf("trigger[%d] limit must be >= 0, got %d", idx, t.Limit)
		}
		if state := strings.ToLower(strings.TrimSpace(t.State)); state != "" {
			switch state {
			case "open", "closed", "all":
			case "merged":
				if t.Type != TriggerTypePullRequest {
					return fmt.Errorf("trigger[%d] invalid issue state %q", idx, t.State)
				}
			default:
				return fmt.Errorf("trigger[%d] invalid %s state %q", idx, t.Type, t.State)
			}
		}
	default:
		return fmt.Errorf("trigger[%d] has invalid type %q (expected schedule, issue, or pull_request)", idx, t.Type)
	}
	return nil
}

const maxStepOutputSchemaBytes = 32000

func compileOutputSchema(schema map[string]any) (*jsonschema.Schema, error) {
	raw, err := json.Marshal(schema)
	if err != nil || len(raw) > maxStepOutputSchemaBytes {
		return nil, fmt.Errorf("output_schema must be JSON of at most %d bytes", maxStepOutputSchemaBytes)
	}
	var normalized any
	if err := json.Unmarshal(raw, &normalized); err != nil {
		return nil, err
	}
	const resource = "urn:xocode:workflow:output"
	compiler := jsonschema.NewCompiler()
	compiler.UseLoader(jsonschema.SchemeURLLoader{})
	if err := compiler.AddResource(resource, normalized); err != nil {
		return nil, err
	}
	return compiler.Compile(resource)
}

func validateStep(idx int, step StepSpec, pools map[string]PoolSpec, seenIDs map[string]int) error {
	if strings.TrimSpace(step.ID) == "" {
		return fmt.Errorf("step[%d] missing required id", idx)
	}
	if !validStepIDPattern.MatchString(step.ID) {
		return fmt.Errorf("step %q has invalid id (allowed: letters, digits, '_', '-')", step.ID)
	}
	if prevIdx, dup := seenIDs[step.ID]; dup {
		return fmt.Errorf("duplicate step id %q (at step[%d] and step[%d])", step.ID, prevIdx, idx)
	}
	if step.Retries < 0 {
		return fmt.Errorf("step %q retries must be >= 0, got %d", step.ID, step.Retries)
	}
	if step.Timeout != "" {
		if dur, err := time.ParseDuration(step.Timeout); err != nil || dur <= 0 {
			return fmt.Errorf("step %q invalid timeout %q", step.ID, step.Timeout)
		}
	}
	if step.Pool != "" {
		if step.Type != StepTypeShell && step.Type != StepTypeAgent {
			return fmt.Errorf("step %q pool is only supported on shell and agent steps", step.ID)
		}
		if _, ok := pools[step.Pool]; !ok {
			return fmt.Errorf("step %q references undeclared pool %q", step.ID, step.Pool)
		}
	}
	if step.OutputSchema != nil {
		if step.Type != StepTypeAgent {
			return fmt.Errorf("step %q output_schema is only supported on agent steps", step.ID)
		}
		if _, err := compileOutputSchema(step.OutputSchema); err != nil {
			return fmt.Errorf("step %q invalid output_schema: %w", step.ID, err)
		}
	}
	if step.Quiet != "" {
		if step.Type != StepTypeAgent {
			return fmt.Errorf("step %q quiet is only supported on agent steps", step.ID)
		}
		if dur, err := time.ParseDuration(step.Quiet); err != nil || dur <= 0 {
			return fmt.Errorf("step %q invalid quiet duration %q", step.ID, step.Quiet)
		}
	}
	if err := validateWhenSyntax(step.ID+".when", step.When); err != nil {
		return err
	}

	switch step.Type {
	case StepTypeShell:
		cmd := step.EffectiveCmd()
		if strings.TrimSpace(cmd) == "" {
			return fmt.Errorf("shell step %q requires non-empty cmd", step.ID)
		}
		if err := validateTemplates(step.ID+".cmd", cmd, step.ID+".cwd", step.Cwd); err != nil {
			return err
		}
		for k, v := range step.Env {
			if err := validateTemplateSyntax(step.ID+".env."+k, v); err != nil {
				return err
			}
		}
	case StepTypeAgent:
		if strings.TrimSpace(step.Prompt) == "" {
			return fmt.Errorf("agent step %q requires non-empty prompt", step.ID)
		}
		if err := validateTemplateSyntax(step.ID+".prompt", step.Prompt); err != nil {
			return err
		}
		if step.RuntimeMode != "" && !domain.ValidRuntimeMode(step.RuntimeMode) {
			return fmt.Errorf("agent step %q has invalid runtime_mode %q", step.ID, step.RuntimeMode)
		}
		if step.InteractionMode != "" && !domain.ValidInteractionMode(step.InteractionMode) {
			return fmt.Errorf("agent step %q has invalid interaction_mode %q", step.ID, step.InteractionMode)
		}
	case StepTypeAsk:
		if strings.TrimSpace(step.Title) == "" && strings.TrimSpace(step.Prompt) == "" {
			return fmt.Errorf("ask step %q requires title or prompt", step.ID)
		}
		if err := validateTemplates(step.ID+".title", step.Title, step.ID+".prompt", step.Prompt); err != nil {
			return err
		}
		seenChoices := make(map[string]bool, len(step.Choices))
		for j, ch := range step.Choices {
			if strings.TrimSpace(ch.Value) == "" {
				return fmt.Errorf("ask step %q choice[%d] missing value", step.ID, j)
			}
			if seenChoices[ch.Value] {
				return fmt.Errorf("ask step %q has duplicate choice value %q", step.ID, ch.Value)
			}
			seenChoices[ch.Value] = true
		}
	case StepTypeWait:
		if err := validateTemplateSyntax(step.ID+".channel", step.Channel); err != nil {
			return err
		}
	default:
		return fmt.Errorf("step %q has invalid type %q (expected shell, agent, ask, or wait)", step.ID, step.Type)
	}
	return nil
}

func validateAskRoutingTargets(steps []StepSpec, seenIDs map[string]int) error {
	for i, step := range steps {
		if step.Type != StepTypeAsk || len(step.OnChoice) == 0 {
			continue
		}
		validChoices := make(map[string]bool, len(step.Choices))
		for _, ch := range step.Choices {
			validChoices[ch.Value] = true
		}
		for _, choice := range slices.Sorted(maps.Keys(step.OnChoice)) {
			if len(validChoices) > 0 && !validChoices[choice] {
				return fmt.Errorf("ask step %q on_choice references undeclared choice %q", step.ID, choice)
			}
			target := step.OnChoice[choice]
			switch target {
			case "", "continue", "stop", "cancel":
				continue
			default:
				targetIdx, ok := seenIDs[target]
				if !ok {
					return fmt.Errorf("ask step %q on_choice[%q] references unknown step %q", step.ID, choice, target)
				}
				if targetIdx <= i {
					return fmt.Errorf("ask step %q on_choice[%q] target %q must refer to a later step", step.ID, choice, target)
				}
			}
		}
	}
	return nil
}

func ResolveInputs(def Definition, provided map[string]any) (map[string]any, error) {
	resolved := make(map[string]any, len(def.Inputs)+len(provided))
	maps.Copy(resolved, provided)

	for _, name := range slices.Sorted(maps.Keys(def.Inputs)) {
		spec := def.Inputs[name]
		t := cmp.Or(spec.Type, InputTypeString)
		if val, ok := provided[name]; ok && val != nil {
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
	return t == InputTypeString || t == InputTypeInt || t == InputTypeNumber || t == InputTypeBool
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
		if v, ok := val.(string); ok {
			return v, nil
		}
		return nil, fmt.Errorf("input %q expects string, got %T", name, val)
	case InputTypeInt:
		switch v := val.(type) {
		case int:
			return v, nil
		case int64:
			if v > math.MaxInt || v < math.MinInt {
				return nil, fmt.Errorf("input %q value %d overflows int", name, v)
			}
			return int(v), nil
		case int32:
			return int(v), nil
		case uint:
			if v > uint(math.MaxInt) {
				return nil, fmt.Errorf("input %q value %d overflows int", name, v)
			}
			return int(v), nil
		case uint64:
			if v > uint64(math.MaxInt) {
				return nil, fmt.Errorf("input %q value %d overflows int", name, v)
			}
			return int(v), nil
		case float64:
			if math.IsNaN(v) || math.IsInf(v, 0) || math.Trunc(v) != v {
				return nil, fmt.Errorf("input %q expects int, got non-integer number %v", name, v)
			}
			if v < float64(math.MinInt) || v >= float64(uint64(math.MaxInt)+1) {
				return nil, fmt.Errorf("input %q value %v overflows int", name, v)
			}
			return int(v), nil
		case json.Number:
			if n, err := v.Int64(); err == nil {
				return coerceInputValue(name, t, n)
			}
			if v.String() == strconv.FormatFloat(float64(math.MinInt), 'f', -1, 64) {
				return math.MinInt, nil
			}
			n, ok := new(big.Rat).SetString(v.String())
			if !ok || !n.IsInt() || !n.Num().IsInt64() {
				return nil, fmt.Errorf("input %q expects int, got %s", name, v)
			}
			return coerceInputValue(name, t, n.Num().Int64())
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
		name := entry.Name()
		if entry.IsDir() || strings.HasPrefix(name, ".") || !IsYAMLFile(name) {
			continue
		}
		files = append(files, filepath.Join(dir, name))
	}
	slices.Sort(files)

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

func Discover(homeDir, projectDir string) ([]Definition, error) {
	if homeDir == "" {
		if resolved, err := config.ResolveHomeDir(); err == nil {
			homeDir = resolved
		}
	}

	var dirs []string
	if homeDir != "" {
		dirs = append(dirs, filepath.Join(homeDir, config.WorkflowsDirName))
	}
	if projectDir != "" {
		dirs = append(dirs, filepath.Join(projectDir, config.DefaultDirName, config.WorkflowsDirName))
	}

	byName := make(map[string]Definition)
	for _, dir := range dirs {
		defs, err := DiscoverDir(dir)
		if err != nil {
			return nil, err
		}
		for _, d := range defs {
			byName[d.Name] = d
		}
	}

	out := slices.Collect(maps.Values(byName))
	slices.SortFunc(out, func(a, b Definition) int {
		return cmp.Or(cmp.Compare(a.Name, b.Name), cmp.Compare(a.Version, b.Version))
	})
	return out, nil
}

func FindByName(homeDir, projectDir, name string) (Definition, bool, error) {
	if strings.TrimSpace(name) == "" {
		return Definition{}, false, nil
	}
	defs, err := Discover(homeDir, projectDir)
	if err != nil {
		return Definition{}, false, err
	}
	for _, d := range defs {
		if d.Name == name {
			return d, true, nil
		}
	}
	return Definition{}, false, nil
}

var errWorkflowPathNotAllowed = errors.New("workflow path must be inside allowed workflow directories")

func FindByNameOrPath(homeDir, projectDir, nameOrPath string) (Definition, bool, error) {
	if !IsYAMLFile(nameOrPath) {
		return FindByName(homeDir, projectDir, nameOrPath)
	}
	def, err := LoadFile(nameOrPath)
	if err != nil {
		return Definition{}, false, err
	}
	return def, true, nil
}

func FindByNameOrAllowedPath(homeDir, projectDir, nameOrPath string) (Definition, bool, error) {
	if !IsYAMLFile(nameOrPath) {
		return FindByName(homeDir, projectDir, nameOrPath)
	}
	resolved, found, err := resolveAllowedWorkflowPath(homeDir, projectDir, nameOrPath)
	if err != nil || !found {
		return Definition{}, false, err
	}
	def, err := LoadFile(resolved)
	if err != nil {
		return Definition{}, false, err
	}
	return def, true, nil
}

func resolveAllowedWorkflowPath(homeDir, projectDir, rawPath string) (string, bool, error) {
	if strings.TrimSpace(rawPath) == "" || strings.ContainsRune(rawPath, '\x00') {
		return "", false, errWorkflowPathNotAllowed
	}

	allowedRoots := allowedWorkflowRoots(homeDir, projectDir)
	if len(allowedRoots) == 0 {
		return "", false, errWorkflowPathNotAllowed
	}

	candidate := rawPath
	if !filepath.IsAbs(candidate) {
		if strings.TrimSpace(projectDir) == "" {
			return "", false, errWorkflowPathNotAllowed
		}
		candidate = filepath.Join(projectDir, candidate)
	}

	resolved, err := filepath.EvalSymlinks(candidate)
	if err == nil {
		if !isStrictlyWithinAny(resolved, allowedRoots) {
			return "", false, errWorkflowPathNotAllowed
		}
		return resolved, true, nil
	}

	if info, lstatErr := os.Lstat(candidate); lstatErr == nil && info.Mode()&os.ModeSymlink != 0 {
		return "", false, errWorkflowPathNotAllowed
	}

	canon, canonErr := canonicalPathWithMissingSuffix(candidate)
	if canonErr != nil || !isStrictlyWithinAny(canon, allowedRoots) {
		return "", false, errWorkflowPathNotAllowed
	}
	if errors.Is(err, os.ErrNotExist) {
		return "", false, nil
	}
	return "", false, errWorkflowPathNotAllowed
}

func allowedWorkflowRoots(homeDir, projectDir string) []string {
	var rawDirs []string
	if strings.TrimSpace(projectDir) != "" {
		rawDirs = append(rawDirs, filepath.Join(projectDir, config.DefaultDirName, config.WorkflowsDirName))
	}
	if strings.TrimSpace(homeDir) != "" {
		rawDirs = append(rawDirs, filepath.Join(homeDir, config.WorkflowsDirName))
	}

	roots := make([]string, 0, len(rawDirs))
	for _, dir := range rawDirs {
		if canon, err := canonicalPathWithMissingSuffix(dir); err == nil {
			roots = append(roots, canon)
		}
	}
	return roots
}

func isStrictlyWithinAny(target string, roots []string) bool {
	for _, root := range roots {
		rel, err := filepath.Rel(root, target)
		if err != nil {
			continue
		}
		if rel != "." && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel) {
			return true
		}
	}
	return false
}

func canonicalPathWithMissingSuffix(path string) (string, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	cur := abs
	var suffix []string
	for {
		resolved, err := filepath.EvalSymlinks(cur)
		if err == nil {
			parts := append([]string{resolved}, suffix...)
			return filepath.Join(parts...), nil
		}
		if !os.IsNotExist(err) {
			return "", err
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return "", err
		}
		suffix = append([]string{filepath.Base(cur)}, suffix...)
		cur = parent
	}
}

func IsYAMLFile(name string) bool {
	ext := strings.ToLower(filepath.Ext(name))
	return ext == ".yaml" || ext == ".yml"
}

type StepTemplateData struct {
	ID       string
	Status   string
	Output   string
	Value    any
	Stdout   string
	Stderr   string
	ExitCode int
	Choice   string
	Reason   string
	ThreadID string
	Error    string
}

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
		return string(raw), err
	},
	"shellQuote": func(v any) string {
		return "'" + strings.ReplaceAll(fmt.Sprint(v), "'", `'\''`) + "'"
	},
}

func parseWorkflowTemplate(field, text string) (*template.Template, error) {
	return template.New(field).Funcs(safeTemplateFuncs).Option("missingkey=error").Parse(text)
}

func validateTemplates(pairs ...string) error {
	for i := 0; i+1 < len(pairs); i += 2 {
		if err := validateTemplateSyntax(pairs[i], pairs[i+1]); err != nil {
			return err
		}
	}
	return nil
}

func validateTemplateSyntax(field, text string) error {
	if !strings.Contains(text, "{{") {
		return nil
	}
	if _, err := parseWorkflowTemplate(field, text); err != nil {
		return fmt.Errorf("invalid template in %s: %w", field, err)
	}
	return nil
}

func RenderTemplate(field, tmplText string, ctx TemplateContext) (string, error) {
	if !strings.Contains(tmplText, "{{") {
		return tmplText, nil
	}
	t, err := parseWorkflowTemplate(field, tmplText)
	if err != nil {
		return "", fmt.Errorf("parse template %s: %w", field, err)
	}
	var buf bytes.Buffer
	if err := t.Execute(&buf, ctx); err != nil {
		return "", fmt.Errorf("render template %s: %w", field, err)
	}
	return buf.String(), nil
}

func validateWhenSyntax(field, expr string) error {
	expr = strings.TrimSpace(expr)
	if expr == "" {
		return nil
	}
	lhs, op, rhs, err := splitWhenExpression(expr)
	if err != nil {
		return fmt.Errorf("invalid %s: %w", field, err)
	}
	if op != "" {
		return validateTemplates(field+".lhs", unquoteToken(lhs), field+".rhs", unquoteToken(rhs))
	}
	return validateTemplateSyntax(field, expr)
}

func splitWhenExpression(expr string) (lhs, op, rhs string, err error) {
	inAction := false
	var quote byte
	escaped := false
	opIdx := -1

	for i := 0; i < len(expr); i++ {
		c := expr[i]
		if quote != 0 {
			if escaped {
				escaped = false
				continue
			}
			if c == '\\' && quote == '"' {
				escaped = true
				continue
			}
			if c == quote {
				quote = 0
			}
			continue
		}
		if inAction {
			if c == '"' || c == '\'' || c == '`' {
				quote = c
				continue
			}
			if c == '}' && i+1 < len(expr) && expr[i+1] == '}' {
				inAction = false
				i++
			}
			continue
		}
		if c == '{' && i+1 < len(expr) && expr[i+1] == '{' {
			inAction = true
			i++
			continue
		}
		if c == '"' || c == '\'' {
			quote = c
			continue
		}
		if i+2 < len(expr) {
			three := expr[i : i+3]
			if three == "===" || three == "!==" {
				return "", "", "", fmt.Errorf("unsupported operator %q in when expression; use == or !=", three)
			}
		}
		if i+1 < len(expr) {
			two := expr[i : i+2]
			switch two {
			case "&&", "||":
				return "", "", "", fmt.Errorf("unsupported operator %q in when expression; use Go template and/or functions", two)
			case "<=", ">=":
				return "", "", "", fmt.Errorf("unsupported operator %q in when expression; use Go template lt/gt/le/ge functions", two)
			case "==", "!=":
				if opIdx >= 0 {
					return "", "", "", errors.New("when expression supports at most one comparison operator")
				}
				opIdx = i
				op = two
				i++
				continue
			}
		}
		if c == '<' || c == '>' {
			return "", "", "", fmt.Errorf("unsupported operator %q in when expression; use Go template lt/gt/le/ge functions", string(c))
		}
	}
	if opIdx < 0 {
		return expr, "", "", nil
	}
	return strings.TrimSpace(expr[:opIdx]), op, strings.TrimSpace(expr[opIdx+2:]), nil
}

func EvalWhen(expr string, ctx TemplateContext) (bool, error) {
	expr = strings.TrimSpace(expr)
	if expr == "" {
		return true, nil
	}
	lhs, op, rhs, err := splitWhenExpression(expr)
	if err != nil {
		return false, err
	}
	if op != "" {
		left, err := RenderTemplate("when.lhs", unquoteToken(lhs), ctx)
		if err != nil {
			return false, err
		}
		right, err := RenderTemplate("when.rhs", unquoteToken(rhs), ctx)
		if err != nil {
			return false, err
		}
		if op == "==" {
			return strings.TrimSpace(left) == strings.TrimSpace(right), nil
		}
		return strings.TrimSpace(left) != strings.TrimSpace(right), nil
	}
	rendered, err := RenderTemplate("when", expr, ctx)
	if err != nil {
		return false, err
	}
	return isTruthy(rendered), nil
}

func unquoteToken(s string) string {
	s = strings.TrimSpace(s)
	if len(s) >= 2 && s[0] == s[len(s)-1] && (s[0] == '"' || s[0] == '\'') {
		return s[1 : len(s)-1]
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
