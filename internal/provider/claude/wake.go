package claude

import (
	"fmt"
	"slices"
	"time"

	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/provider"
)

const (
	taskNotificationOrigin = "task-notification"
	shellTask              = "local_bash"
)

type bufferedWake struct {
	frames   []*Frame
	requests []*ControlRequestMessage
}

func (s *Session) attendedLocked() bool {
	return s.activeTurn != nil && !s.activeTurn.settled.Load()
}

func (s *Session) holdFrame(frame *Frame) bool {
	s.mu.Lock()
	switch {
	case s.attendedLocked():
		s.mu.Unlock()
		return false
	case s.wake != nil:
		s.wake.frames = append(s.wake.frames, frame)
		s.mu.Unlock()
		return true
	case frame.SystemInit != nil:
		s.idleInit = true
		s.mu.Unlock()
		return false
	case !s.idleInit || frame.ParentToolUseID != nil ||
		frame.Assistant == nil && frame.StreamEvent == nil && frame.Result == nil:
		s.mu.Unlock()
		return false
	}
	s.wake, s.idleInit = &bufferedWake{frames: []*Frame{frame}}, false
	s.mu.Unlock()
	s.requestContinuation()
	return true
}

func (s *Session) holdRequest(req *ControlRequestMessage) bool {
	s.frameMu.Lock()
	defer s.frameMu.Unlock()
	s.mu.Lock()
	if req.Request.AgentID != "" || s.attendedLocked() || s.wake == nil && !s.idleInit {
		s.mu.Unlock()
		return false
	}
	starts := s.wake == nil
	if starts {
		s.wake, s.idleInit = &bufferedWake{}, false
	}
	s.wake.requests = append(s.wake.requests, req)
	s.mu.Unlock()
	if starts {
		s.requestContinuation()
	}
	return true
}

func (s *Session) requestContinuation() {
	s.mu.Lock()
	input := s.lastInput
	s.mu.Unlock()
	providerThreadID := input.ProviderThread.ID
	s.emit(provider.ProviderEvent{
		Type:             provider.EventContinuationRequested,
		ThreadID:         input.ThreadID,
		ProviderThreadID: &providerThreadID,
	})
}

func (s *Session) takeWakeLocked() *bufferedWake {
	wake := s.wake
	s.wake, s.idleInit = nil, false
	return wake
}

func (s *Session) replay(wake *bufferedWake) {
	if wake == nil {
		return
	}
	for _, frame := range wake.frames {
		s.route(frame)
	}
	for _, req := range wake.requests {
		go s.handleControlRequest(req)
	}
}

func (s *Session) continueTurn(input provider.StartTurnInput) error {
	s.frameMu.Lock()
	defer s.releaseReports()
	defer s.frameMu.Unlock()

	s.mu.Lock()
	if s.closed || s.client == nil {
		s.mu.Unlock()
		return provider.ErrSessionStopped
	}
	select {
	case <-s.client.Done():
		s.mu.Unlock()
		return provider.ErrSessionStopped
	default:
	}
	if s.attendedLocked() {
		s.mu.Unlock()
		return &provider.AdapterError{
			Driver:  domain.DriverClaude,
			Class:   domain.FailureClassValidationError,
			Message: "another Claude turn is already active on this session",
		}
	}
	turn := s.beginTurnLocked(input)
	model := s.appliedModel
	wake := s.takeWakeLocked()
	s.mu.Unlock()

	s.emitTurnStarted(turn, model)
	turn.markStarted()
	if wake == nil {
		s.deliver(&Frame{Result: &ResultMessage{Subtype: "success"}})
		return nil
	}
	s.replay(wake)
	return nil
}

func (s *Session) settlesLocked(turn *activeTurnState, res *ResultMessage) bool {
	if !turn.input.Continuation && res.Origin != nil && res.Origin.Kind == taskNotificationOrigin {
		return false
	}
	if res.IsError || !s.reportsCommand {
		return true
	}
	for _, started := range turn.commands {
		if !started {
			turn.deferredResult = res
			return false
		}
	}
	return true
}

func (s *Session) handleCommand(command CommandLifecycle) {
	s.mu.Lock()
	s.reportsCommand = true
	turn := s.activeTurn
	if !s.attendedLocked() {
		s.mu.Unlock()
		return
	}
	started, tracked := turn.commands[command.CommandUUID]
	var settle *ResultMessage
	switch {
	case !tracked:
	case command.State == "started":
		turn.commands[command.CommandUUID] = true
		turn.deferredResult = nil
	case command.State == "cancelled" && !started:
		delete(turn.commands, command.CommandUUID)
		settle = turn.deferredResult
		if command.CommandUUID == turn.promptCommand {
			settle = &ResultMessage{
				Subtype:        "error_during_execution",
				IsError:        true,
				TerminalReason: "aborted_before_start",
				Errors:         []string{"Claude dropped the prompt before starting it"},
			}
		}
	}
	s.mu.Unlock()
	if tracked && command.State == "queued" {
		turn.markStarted()
	}
	if settle != nil {
		s.handleResultMessage(settle)
	}
}

func (s *Session) queuedCommands(turn *activeTurnState) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.reportsCommand {
		return nil
	}
	var queued []string
	for commandID, started := range turn.commands {
		if !started {
			queued = append(queued, commandID)
		}
	}
	slices.Sort(queued)
	return queued
}

func (s *Session) trackShells(msg *BackgroundTasksMessage) {
	var shells []string
	for _, task := range msg.Tasks {
		if task.TaskType == shellTask {
			shells = append(shells, task.TaskID)
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.shells = shells
}

func (s *Session) noticeShells(turn *activeTurnState) {
	s.mu.Lock()
	unnoticed := slices.ContainsFunc(s.shells, func(id string) bool {
		_, noticed := s.noticedShells[id]
		return !noticed
	})
	running := len(s.shells)
	for _, id := range s.shells {
		s.noticedShells[id] = struct{}{}
	}
	s.mu.Unlock()
	if !unnoticed {
		return
	}
	text := "A background command is still running in Claude Code and stops when xocode exits"
	if running > 1 {
		text = fmt.Sprintf("%d background commands are still running in Claude Code and stop when xocode exits", running)
	}
	now := time.Now().UTC()
	runID := turn.input.RunID
	providerThreadID := turn.input.ProviderThread.ID
	providerTurnID := turn.providerTurnID
	s.emit(provider.ProviderEvent{
		Type:             provider.EventTurnItemUpdated,
		ThreadID:         turn.input.ThreadID,
		RunID:            &runID,
		ProviderThreadID: &providerThreadID,
		ProviderTurnID:   &providerTurnID,
		TurnItem: &domain.TurnItem{
			ID:               domain.NewTurnItemID(),
			Type:             domain.TurnItemSystemNotice,
			ThreadID:         turn.input.ThreadID,
			RunID:            &runID,
			ProviderThreadID: &providerThreadID,
			ProviderTurnID:   &providerTurnID,
			Ordinal:          turn.nextOrdinal(),
			Status:           domain.TurnItemStatusCompleted,
			Text:             text,
			NoticeLevel:      "info",
			CreatedBy:        domain.ActorSystem,
			CompletedAt:      &now,
			UpdatedAt:        now,
		},
	})
}
