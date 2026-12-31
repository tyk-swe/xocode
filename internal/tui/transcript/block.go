package transcript

import (
	"slices"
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
	ItemIDs   []string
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
	Mode        domain.InteractionMode
	Model       string
	Elapsed     time.Duration
	Status      domain.RunStatus
	Totals      domain.CheckpointFileTotals
	Checkpoint  domain.CheckpointID
	HiddenTools int
}

type Failure struct {
	Message    string
	ResetAt    time.Time
	AutoResume bool
}

func (f Failure) ResetLine() string {
	if f.ResetAt.IsZero() {
		return ""
	}
	verb := "Resets at "
	if f.AutoResume {
		verb = "Auto-resumes at "
	}
	return verb + f.ResetAt.Local().Format("Jan 2 15:04")
}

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

func blocksEqual(a, b Block) bool {
	switch x := a.(type) {
	case User:
		y, ok := b.(User)
		return ok && x.Text == y.Text && x.Tag == y.Tag && x.Mode == y.Mode && x.Turn == y.Turn && slices.Equal(x.Attachments, y.Attachments)
	case Reply:
		y, ok := b.(Reply)
		return ok && x == y
	case Thought:
		y, ok := b.(Thought)
		return ok && x == y
	case Tool:
		y, ok := b.(Tool)
		return ok && x == y
	case Explored:
		y, ok := b.(Explored)
		return ok && slices.Equal(x.Calls, y.Calls)
	case Edit:
		y, ok := b.(Edit)
		return ok && x.Verb == y.Verb && x.Patch == y.Patch && x.Problem == y.Problem && x.State == y.State && slices.Equal(x.Paths, y.Paths) && slices.Equal(x.Edits, y.Edits)
	case Shell:
		y, ok := b.(Shell)
		return ok && x == y
	case Todos:
		y, ok := b.(Todos)
		return ok && slices.Equal(x.Steps, y.Steps)
	case Plan:
		y, ok := b.(Plan)
		return ok && x == y
	case Subagent:
		y, ok := b.(Subagent)
		return ok && x == y
	case TurnEnd:
		y, ok := b.(TurnEnd)
		return ok && x == y
	case Failure:
		y, ok := b.(Failure)
		return ok && x == y
	case Notice:
		y, ok := b.(Notice)
		return ok && x == y
	default:
		return a == nil && b == nil
	}
}
