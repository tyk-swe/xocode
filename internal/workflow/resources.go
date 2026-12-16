package workflow

import (
	"encoding/json"
	"slices"

	"github.com/tyk-swe/xocode/internal/domain"
)

type StoreRequest struct {
	Action, Key string
	Value       json.RawMessage
}

type Entry struct {
	Key   string          `json:"key"`
	Value json.RawMessage `json:"value"`
}

type HookRequest struct {
	ProjectID      domain.ProjectID
	Workflow, Name string
	Reveal         bool
}

type Hook struct {
	Workflow string `json:"workflow"`
	Name     string `json:"name"`
	URL      string `json:"url,omitempty"`
}

type Labels struct{ Tag, Subject string }

func (l Labels) Matches(run domain.WorkflowRun) bool {
	return (l.Tag == "" || slices.Contains(run.Tags, l.Tag)) && (l.Subject == "" || l.Subject == run.Subject)
}

func (l Labels) Apply(def Definition) Definition {
	out := def
	if l.Tag != "" && !slices.Contains(def.Tags, l.Tag) {
		out.Tags = append(slices.Clip(def.Tags), l.Tag)
	}
	if l.Subject != "" {
		out.Subject = l.Subject
	}
	return out
}
