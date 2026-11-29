package domain

import "time"

type WorkflowRunStatus string

const (
	WorkflowRunPending   WorkflowRunStatus = "pending"
	WorkflowRunRunning   WorkflowRunStatus = "running"
	WorkflowRunWaiting   WorkflowRunStatus = "waiting"
	WorkflowRunPaused    WorkflowRunStatus = "paused"
	WorkflowRunCompleted WorkflowRunStatus = "completed"
	WorkflowRunFailed    WorkflowRunStatus = "failed"
	WorkflowRunStopped   WorkflowRunStatus = "stopped"
	WorkflowRunCancelled WorkflowRunStatus = "cancelled"
)

func IsWorkflowRunTerminal(s WorkflowRunStatus) bool {
	switch s {
	case WorkflowRunCompleted, WorkflowRunFailed, WorkflowRunStopped, WorkflowRunCancelled:
		return true
	default:
		return false
	}
}

func CanResumeWorkflowRun(s WorkflowRunStatus) bool {
	switch s {
	case WorkflowRunCompleted, WorkflowRunStopped, WorkflowRunCancelled:
		return false
	default:
		return true
	}
}

type WorkflowStepKind string

const (
	WorkflowStepAgent WorkflowStepKind = "agent"
	WorkflowStepShell WorkflowStepKind = "shell"
	WorkflowStepAsk   WorkflowStepKind = "ask"
	WorkflowStepWait  WorkflowStepKind = "wait"
	WorkflowStepSleep WorkflowStepKind = "sleep"
)

type WorkflowStepStatus string

const (
	WorkflowStepPending   WorkflowStepStatus = "pending"
	WorkflowStepRunning   WorkflowStepStatus = "running"
	WorkflowStepWaiting   WorkflowStepStatus = "waiting"
	WorkflowStepCompleted WorkflowStepStatus = "completed"
	WorkflowStepFailed    WorkflowStepStatus = "failed"
	WorkflowStepSkipped   WorkflowStepStatus = "skipped"
	WorkflowStepCancelled WorkflowStepStatus = "cancelled"
)

type WorkflowAskStatus string

const (
	WorkflowAskPending   WorkflowAskStatus = "pending"
	WorkflowAskAnswered  WorkflowAskStatus = "answered"
	WorkflowAskCancelled WorkflowAskStatus = "cancelled"
)

// WorkflowDefinition describes a YAML-authored durable pipeline in `.xocode/workflows/*.yaml`.
type WorkflowDefinition struct {
	Name        string             `yaml:"name" json:"name"`
	Version     int                `yaml:"version" json:"version"`
	Description string             `yaml:"description,omitempty" json:"description,omitempty"`
	Steps       []WorkflowStepSpec `yaml:"steps" json:"steps"`
}

// WorkflowStepSpec defines one declarative step inside a WorkflowDefinition.
type WorkflowStepSpec struct {
	Name     string              `yaml:"name" json:"name"`
	Kind     WorkflowStepKind    `yaml:"kind" json:"kind"` // "agent" | "shell" | "ask"
	Prompt   string              `yaml:"prompt,omitempty" json:"prompt,omitempty"`
	Command  string              `yaml:"command,omitempty" json:"command,omitempty"`
	Provider ProviderInstanceID  `yaml:"provider,omitempty" json:"provider,omitempty"`
	Model    string              `yaml:"model,omitempty" json:"model,omitempty"`
	Mode     RuntimeMode         `yaml:"mode,omitempty" json:"mode,omitempty"`
	Question string              `yaml:"question,omitempty" json:"question,omitempty"`
	Choices  []WorkflowAskOption `yaml:"choices,omitempty" json:"choices,omitempty"`
	OnChoice map[string]string   `yaml:"on_choice,omitempty" json:"onChoice,omitempty"` // choice -> "continue" | "cancel" | step name
	Timeout  string              `yaml:"timeout,omitempty" json:"timeout,omitempty"`
	Cwd      string              `yaml:"cwd,omitempty" json:"cwd,omitempty"`
}

type WorkflowAskOption struct {
	Value       string `yaml:"value" json:"value"`
	Label       string `yaml:"label" json:"label"`
	Description string `yaml:"description,omitempty" json:"description,omitempty"`
}

// WorkflowRun is the durable persisted state of a workflow execution.
type WorkflowRun struct {
	ID            WorkflowRunID     `json:"id"`
	ProjectID     ProjectID         `json:"projectId"`
	WorkflowName  string            `json:"workflowName"`
	Version       int               `json:"version"`
	Title         string            `json:"title"`
	Status        WorkflowRunStatus `json:"status"`
	CurrentStep   int               `json:"currentStep"`
	SourcePath    string            `json:"sourcePath,omitempty"`
	DefinitionRaw string            `json:"definitionRaw,omitempty"`
	Inputs        map[string]any    `json:"inputs,omitempty"`
	Detail        string            `json:"detail,omitempty"`
	Result        any               `json:"result,omitempty"`
	ParentRunID   *WorkflowRunID    `json:"parentRunId,omitempty"`
	ParentStep    string            `json:"parentStep,omitempty"`
	StartedAt     time.Time         `json:"startedAt"`
	UpdatedAt     time.Time         `json:"updatedAt"`
	EndedAt       *time.Time        `json:"endedAt,omitempty"`
}

// WorkflowStep is the durable persisted state of a single step within a WorkflowRun.
type WorkflowStep struct {
	ID            WorkflowStepID     `json:"id"`
	WorkflowRunID WorkflowRunID      `json:"workflowRunId"`
	Ordinal       int                `json:"ordinal"`
	Name          string             `json:"name"`
	Kind          WorkflowStepKind   `json:"kind"`
	Status        WorkflowStepStatus `json:"status"`
	Attempts      int                `json:"attempts"`
	Detail        string             `json:"detail,omitempty"`
	ThreadID      *ThreadID          `json:"threadId,omitempty"`
	Output        string             `json:"output,omitempty"`
	Result        any                `json:"result,omitempty"`
	ExitCode      *int               `json:"exitCode,omitempty"`
	StartedAt     *time.Time         `json:"startedAt,omitempty"`
	EndedAt       *time.Time         `json:"endedAt,omitempty"`
	UpdatedAt     time.Time          `json:"updatedAt"`
}

// WorkflowAsk is a human approval/decision gate created by an `ask` workflow step.
type WorkflowAsk struct {
	ID            WorkflowAskID       `json:"id"`
	WorkflowRunID WorkflowRunID       `json:"workflowRunId"`
	StepID        WorkflowStepID      `json:"stepId"`
	StepName      string              `json:"stepName"`
	Status        WorkflowAskStatus   `json:"status"`
	Question      string              `json:"question"`
	Choices       []WorkflowAskOption `json:"choices,omitempty"`
	ThreadID      *ThreadID           `json:"threadId,omitempty"`
	Choice        string              `json:"choice,omitempty"`
	Reason        string              `json:"reason,omitempty"`
	AskedAt       time.Time           `json:"askedAt"`
	AnsweredAt    *time.Time          `json:"answeredAt,omitempty"`
}
