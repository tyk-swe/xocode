package providertest

import (
	"context"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/provider"
)

func OpenSession(t *testing.T, ctx context.Context, adapter provider.ProviderAdapter, input provider.OpenSessionInput) provider.SessionHandle {
	t.Helper()
	sess, err := adapter.OpenSession(ctx, input)
	if err != nil {
		t.Fatalf("OpenSession: %v", err)
	}
	t.Cleanup(func() { _ = sess.Close(context.Background()) })
	return sess
}

func OpenThread(t *testing.T, ctx context.Context, adapter provider.ProviderAdapter, threadID domain.ThreadID, policy provider.RuntimePolicy) (provider.SessionHandle, domain.ProviderThread) {
	t.Helper()
	sess := OpenSession(t, ctx, adapter, provider.OpenSessionInput{ThreadID: threadID, RuntimePolicy: policy})
	thread, err := sess.EnsureThread(ctx, provider.EnsureThreadInput{ThreadID: threadID, RuntimePolicy: policy})
	if err != nil {
		t.Fatalf("EnsureThread: %v", err)
	}
	return sess, thread
}

func StartTurn(t *testing.T, ctx context.Context, sess provider.SessionHandle, input provider.StartTurnInput) {
	t.Helper()
	if err := sess.StartTurn(ctx, input); err != nil {
		t.Fatalf("StartTurn(%q): %v", input.Message.Text, err)
	}
}

func TurnReply(t *testing.T, ctx context.Context, sess provider.SessionHandle, input provider.StartTurnInput) string {
	t.Helper()
	StartTurn(t, ctx, sess, input)
	var reply string
	for ev := range sess.Events() {
		if ev.Type == provider.EventMessageUpdated && ev.Message != nil && !ev.Message.Streaming {
			reply = ev.Message.Text
		}
		if ev.Type == provider.EventTurnTerminal {
			return reply
		}
	}
	t.Fatal("provider event stream closed before the terminal event")
	return ""
}

func TurnInput(threadID domain.ThreadID, pt domain.ProviderThread, text string, policy provider.RuntimePolicy, selection domain.ModelSelection) provider.StartTurnInput {
	return provider.StartTurnInput{
		ThreadID:            threadID,
		RunID:               domain.NewRunID(),
		RunOrdinal:          1,
		ProviderTurnOrdinal: 1,
		AttemptID:           domain.NewRunAttemptID(),
		RootNodeID:          domain.NewNodeID(),
		ProviderThread:      pt,
		Message: provider.TurnMessage{
			MessageID:      domain.NewMessageID(),
			Text:           text,
			CreatedBy:      domain.ActorUser,
			CreationSource: domain.CreationSourceCLI,
		},
		ModelSelection: selection,
		RuntimePolicy:  policy,
	}
}

func NextEvent(t *testing.T, sess provider.SessionHandle) provider.ProviderEvent {
	t.Helper()
	return NextEventBefore(t, sess, time.After(5*time.Second))
}

func NextEventBefore(t *testing.T, sess provider.SessionHandle, timeout <-chan time.Time) provider.ProviderEvent {
	t.Helper()
	select {
	case ev, ok := <-sess.Events():
		if !ok {
			t.Fatal("events closed early")
		}
		return ev
	case <-timeout:
		t.Fatal("timed out waiting for a provider event")
		return provider.ProviderEvent{}
	}
}

func AssertOwnProcessGroup(t *testing.T, pidFile string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		return
	}
	pid, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatalf("read provider pid: %v", err)
	}
	group, err := exec.Command("ps", "-o", "pgid=", "-p", string(pid)).Output()
	if err != nil {
		t.Fatalf("read process group: %v", err)
	}
	if strings.TrimSpace(string(group)) != string(pid) {
		t.Fatalf("provider process %s is in group %s, so Ctrl-C in the terminal would reach it", pid, strings.TrimSpace(string(group)))
	}
}

func AwaitStalledProcess(t *testing.T, gate, pidFile string) *os.Process {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		if _, err := os.Stat(gate); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("fake provider never started reading its input")
		}
	}
	data, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatalf("read fake provider pid: %v", err)
	}
	pid, err := strconv.Atoi(string(data))
	if err != nil {
		t.Fatalf("parse fake provider pid: %v", err)
	}
	proc, err := os.FindProcess(pid)
	if err != nil {
		t.Fatalf("find fake provider: %v", err)
	}
	return proc
}

func CheckSubagentApprovals(t *testing.T, sess provider.SessionHandle, input provider.StartTurnInput, gate, title, report string) domain.Subagent {
	t.Helper()
	var started, finished domain.Subagent
	var asked []domain.RuntimeRequestID
	turnEnded, resolved := false, 0
	for finished.Result == "" || resolved < 2 {
		if turnEnded && len(asked) == 2 {
			for _, requestID := range asked {
				decision := domain.ApprovalAccept
				if err := sess.RespondToRuntimeRequest(context.Background(), provider.RespondToRequestInput{RequestID: requestID, Decision: &decision}); err != nil {
					t.Fatalf("answer the subagent after its parent turn ended: %v", err)
				}
			}
			asked = nil
		}
		ev := NextEvent(t, sess)
		switch {
		case ev.Type == provider.EventTurnTerminal:
			turnEnded = true
		case ev.Subagent != nil:
			if started.ID == "" {
				started = *ev.Subagent
			}
			if ev.Subagent.ID != started.ID {
				t.Fatalf("only the agent is a subagent, not its background shell: %+v", ev.Subagent)
			}
			if !ev.Subagent.IsRunning() {
				finished = *ev.Subagent
			}
		case ev.TurnItem != nil && ev.TurnItem.Type == domain.TurnItemCommandExecution:
			t.Fatalf("a subagent's tool calls must stay out of the parent transcript: %+v", ev.TurnItem)
		case ev.RuntimeRequest != nil && ev.RuntimeRequest.Status == domain.RuntimeRequestPending:
			if ev.RuntimeRequest.SubagentID == nil || *ev.RuntimeRequest.SubagentID != started.ID ||
				!strings.Contains(ev.RuntimeRequest.Prompt, title) {
				t.Fatalf("the approval should name the subagent asking: %+v", ev.RuntimeRequest)
			}
			asked = append(asked, ev.RuntimeRequest.ID)
			if err := os.WriteFile(gate, nil, 0o600); err != nil {
				t.Fatalf("let the parent turn finish: %v", err)
			}
		case ev.RuntimeRequest != nil:
			if ev.RuntimeRequest.Status != domain.RuntimeRequestResolved {
				t.Fatalf("the subagent's approval should be resolved, got %s", ev.RuntimeRequest.Status)
			}
			resolved++
		}
	}
	if started.Title != title || started.ParentNodeID != input.RootNodeID ||
		started.RunID == nil || *started.RunID != input.RunID || started.Status != domain.SubagentStatusRunning {
		t.Fatalf("unexpected subagent: %+v", started)
	}
	if finished.Status != domain.SubagentStatusCompleted || finished.Result != report {
		t.Fatalf("the subagent should finish with its report after being allowed: %+v", finished)
	}
	return started
}
