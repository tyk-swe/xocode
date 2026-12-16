package transcript

import (
	"time"

	"github.com/tyk-swe/xocode/internal/domain"
)

type State int

const (
	Done State = iota
	Pending
	Failed
	Stopped
)

type Entry struct {
	MessageID *domain.MessageID
	Key       string
	Block     Block
}

type Block interface{ block() }

type User struct {
	Text        string
	Attachments []string
	Tag         string
	Mode        domain.InteractionMode
	Turn        int
}

type Reply struct{ Text string }

type Thought struct {
	Title   string
	Text    string
	Elapsed time.Duration
	State   State
}

type Call struct {
	Icon   string
	Label  string
	Output string
	State  State
}

type Tool struct{ Call Call }

type Explored struct{ Calls []Call }

type Edit struct {
	Verb    string
	Paths   []string
	Patch   string
	Edits   []domain.TextEdit
	Problem string
	State   State
}

type Shell struct {
	Command  string
	Output   string
	ExitCode int
	State    State
}

type Todos struct{ Steps []domain.PlanStep }

type Plan struct {
	Title    string
	Markdown string
}

type Subagent struct {
	Title  string
	Status string
	Body   string
	State  State
}

type TurnEnd struct {
	Mode       domain.InteractionMode
	Model      string
	Elapsed    time.Duration
	Status     domain.RunStatus
	Totals     domain.CheckpointFileTotals
	Checkpoint domain.CheckpointID
}

type Failure struct{ Message string }

type Notice struct {
	Text string
	Body string
}

func (User) block()     {}
func (Reply) block()    {}
func (Thought) block()  {}
func (Tool) block()     {}
func (Explored) block() {}
func (Edit) block()     {}
func (Shell) block()    {}
func (Todos) block()    {}
func (Plan) block()     {}
func (Subagent) block() {}
func (TurnEnd) block()  {}
func (Failure) block()  {}
func (Notice) block()   {}
