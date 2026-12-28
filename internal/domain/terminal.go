package domain

import "time"

type TerminalID string

type TerminalStatus string

const (
	TerminalStatusRunning TerminalStatus = "running"
	TerminalStatusExited  TerminalStatus = "exited"
)

type TerminalSession struct {
	ID        TerminalID     `json:"id"`
	ThreadID  ThreadID       `json:"threadId"`
	Label     string         `json:"label"`
	Workdir   string         `json:"workdir"`
	Shell     string         `json:"shell"`
	PID       int            `json:"pid,omitempty"`
	Status    TerminalStatus `json:"status"`
	ExitCode  int            `json:"exitCode,omitempty"`
	Cols      int            `json:"cols"`
	Rows      int            `json:"rows"`
	LineCount int            `json:"lineCount"`
	Truncated bool           `json:"truncated,omitempty"`
	CreatedAt time.Time      `json:"createdAt"`
	UpdatedAt time.Time      `json:"updatedAt"`
	ExitedAt  *time.Time     `json:"exitedAt,omitempty"`
}

type TerminalSnapshot struct {
	Session TerminalSession `json:"session"`
	Lines   []string        `json:"lines,omitempty"`
}

type TerminalOpenInput struct {
	ThreadID   ThreadID          `json:"threadId"`
	TerminalID TerminalID        `json:"terminalId,omitempty"`
	CreateNew  bool              `json:"createNew,omitempty"`
	Label      string            `json:"label,omitempty"`
	Workdir    string            `json:"workdir"`
	Shell      string            `json:"shell,omitempty"`
	Env        map[string]string `json:"env,omitempty"`
	Cols       int               `json:"cols,omitempty"`
	Rows       int               `json:"rows,omitempty"`
}

type TerminalWriteInput struct {
	ThreadID   ThreadID   `json:"threadId"`
	TerminalID TerminalID `json:"terminalId"`
	Data       string     `json:"data"`
}

type TerminalResizeInput struct {
	ThreadID   ThreadID   `json:"threadId"`
	TerminalID TerminalID `json:"terminalId"`
	Cols       int        `json:"cols"`
	Rows       int        `json:"rows"`
}

type TerminalCloseInput struct {
	ThreadID   ThreadID   `json:"threadId"`
	TerminalID TerminalID `json:"terminalId"`
}

type TerminalEvent struct {
	ThreadID   ThreadID        `json:"threadId"`
	TerminalID TerminalID      `json:"terminalId"`
	Session    TerminalSession `json:"session"`
	Output     string          `json:"output,omitempty"`
	Removed    bool            `json:"removed,omitempty"`
}

type TerminalReference struct {
	TerminalID    TerminalID `json:"terminalId"`
	TerminalLabel string     `json:"terminalLabel"`
	LineStart     int        `json:"lineStart"`
	LineEnd       int        `json:"lineEnd"`
}
