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
	case WorkflowRunRunning, WorkflowRunCompleted, WorkflowRunStopped, WorkflowRunCancelled:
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

func IsWorkflowStepTerminal(s WorkflowStepStatus) bool {
	switch s {
	case WorkflowStepCompleted, WorkflowStepFailed, WorkflowStepSkipped, WorkflowStepCancelled:
		return true
	default:
		return false
	}
}

type WorkflowAskStatus string

const (
	WorkflowAskPending   WorkflowAskStatus = "pending"
	WorkflowAskAnswered  WorkflowAskStatus = "answered"
	WorkflowAskWithdrawn WorkflowAskStatus = "withdrawn"
	WorkflowAskCancelled WorkflowAskStatus = "cancelled"
)

type WorkflowAskOption struct {
	Value         string `yaml:"value" json:"value"`
	Label         string `yaml:"label" json:"label"`
	Description   string `yaml:"description,omitempty" json:"description,omitempty"`
	RequireReason bool   `yaml:"require_reason,omitempty" json:"requireReason,omitempty"`
}

type WorkflowRun struct {
	ID             WorkflowRunID     `json:"id"`
	ProjectID      ProjectID         `json:"projectId"`
	WorkflowName   string            `json:"workflowName"`
	IdempotencyKey string            `json:"idempotencyKey,omitempty"`
	Tags           []string          `json:"tags,omitempty"`
	Subject        string            `json:"subject,omitempty"`
	Version        int               `json:"version"`
	Title          string            `json:"title"`
	Status         WorkflowRunStatus `json:"status"`
	CurrentStep    int               `json:"currentStep"`
	SourcePath     string            `json:"sourcePath,omitempty"`
	DefinitionRaw  string            `json:"definitionRaw,omitempty"`
	Inputs         map[string]any    `json:"inputs,omitempty"`
	Detail         string            `json:"detail,omitempty"`
	Result         any               `json:"result,omitempty"`
	ParentRunID    *WorkflowRunID    `json:"parentRunId,omitempty"`
	ParentStep     string            `json:"parentStep,omitempty"`
	StartedAt      time.Time         `json:"startedAt"`
	UpdatedAt      time.Time         `json:"updatedAt"`
	EndedAt        *time.Time        `json:"endedAt,omitempty"`
}

type WorkflowStep struct {
	SignalID      string             `json:"signalId,omitempty"`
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
	WaitOpenedAt  *time.Time         `json:"waitOpenedAt,omitempty"`
	WaitDeadline  *time.Time         `json:"waitDeadline,omitempty"`
	EndedAt       *time.Time         `json:"endedAt,omitempty"`
	UpdatedAt     time.Time          `json:"updatedAt"`
}

type WorkflowAsk struct {
	ID            WorkflowAskID       `json:"id"`
	WorkflowRunID WorkflowRunID       `json:"workflowRunId"`
	StepID        WorkflowStepID      `json:"stepId"`
	StepName      string              `json:"stepName"`
	Kind          string              `json:"kind,omitempty"`
	Status        WorkflowAskStatus   `json:"status"`
	Question      string              `json:"question"`
	Choices       []WorkflowAskOption `json:"choices,omitempty"`
	ThreadID      *ThreadID           `json:"threadId,omitempty"`
	Choice        string              `json:"choice,omitempty"`
	Reason        string              `json:"reason,omitempty"`
	AskedAt       time.Time           `json:"askedAt"`
	AnsweredAt    *time.Time          `json:"answeredAt,omitempty"`
}
