package claude

import (
	"cmp"
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/provider"
)

const localAgentTask = "local_agent"

type nativeTask struct {
	turn       *activeTurnState
	subagent   domain.Subagent
	unreported bool
}

type taskAsker struct {
	taskID     string
	subagentID domain.NodeID
	title      string
	turn       *activeTurnState
}

func (a *taskAsker) task() string {
	if a == nil {
		return ""
	}
	return a.taskID
}

func (a *taskAsker) attribute(prompt string) string {
	if a == nil {
		return prompt
	}
	return fmt.Sprintf("Subagent %q: %s", a.title, prompt)
}

func (a *taskAsker) tag(request *domain.RuntimeRequest, item *domain.TurnItem) {
	if a == nil {
		return
	}
	request.SubagentID = &a.subagentID
	request.ToolItemID = nil
	item.SubagentID = &a.subagentID
}

func (s *Session) askerLocked(taskID string) *taskAsker {
	task, known := s.tasks[taskID]
	if !known || !task.subagent.IsRunning() {
		return nil
	}
	return &taskAsker{taskID: taskID, subagentID: task.subagent.ID, title: task.subagent.Title, turn: task.turn}
}

func (s *Session) outlivesTurnLocked(pending *pendingRequest) bool {
	return s.askerLocked(pending.taskID) != nil
}

func (s *Session) hasRunningTaskLocked() bool {
	for _, task := range s.tasks {
		if task.subagent.IsRunning() || task.unreported {
			return true
		}
	}
	return false
}

func (s *Session) handleTask(msg *TaskMessage) {
	switch msg.Subtype {
	case "task_started":
		if msg.TaskType == shellTask && msg.TaskID != "" {
			s.mu.Lock()
			if !slices.Contains(s.shells, msg.TaskID) {
				s.shells = append(s.shells, msg.TaskID)
			}
			s.mu.Unlock()
			return
		}
		s.startTask(msg)
	case "task_progress":
		s.updateTask(msg.TaskID, func(sub *domain.Subagent) {
			sub.Progress = cmp.Or(msg.Description, msg.LastToolName)
		})
	case "task_updated":
		if msg.Patch != nil {
			s.endTask(msg.TaskID, msg.Patch.Status, "")
		}
	case "task_notification":
		s.endTask(msg.TaskID, msg.Status, msg.Summary)
	}
}

func (s *Session) startTask(msg *TaskMessage) {
	if msg.TaskType != localAgentTask || msg.TaskID == "" {
		return
	}
	s.mu.Lock()
	turn := s.activeTurn
	if turn != nil && turn.settled.Load() {
		turn = nil
	}
	var parentNode domain.NodeID
	if parent, nested := s.tasks[msg.ParentTaskID]; nested {
		turn, parentNode = parent.turn, parent.subagent.ID
	}
	if turn == nil {
		s.mu.Unlock()
		return
	}
	now := time.Now().UTC()
	runID := turn.input.RunID
	providerThreadID := turn.input.ProviderThread.ID
	sub := domain.Subagent{
		ID:                 domain.NewNodeID(),
		ThreadID:           turn.input.ThreadID,
		RunID:              &runID,
		ParentNodeID:       cmp.Or(parentNode, turn.input.RootNodeID),
		Origin:             domain.SubagentOriginProviderNative,
		Driver:             domain.DriverClaude,
		ProviderInstanceID: s.adapter.cfg.InstanceID,
		ProviderThreadID:   &providerThreadID,
		NativeTaskRef:      turn.scope.StrongRef(msg.TaskID),
		Title:              cmp.Or(msg.Description, msg.SubagentType),
		Prompt:             msg.Prompt,
		Status:             domain.SubagentStatusRunning,
		StartedAt:          &now,
		UpdatedAt:          now,
	}
	s.tasks[msg.TaskID] = &nativeTask{turn: turn, subagent: sub}
	s.mu.Unlock()
	s.emit(provider.SubagentEvent(sub))
}

func (s *Session) endTask(taskID, nativeStatus, result string) {
	var status domain.SubagentStatus
	switch nativeStatus {
	case "completed":
		status = domain.SubagentStatusCompleted
	case "failed":
		status = domain.SubagentStatusFailed
	case "killed", "stopped":
		status, result = domain.SubagentStatusCancelled, ""
	default:
		return
	}
	s.mu.Lock()
	task, known := s.tasks[taskID]
	if !known && slices.Contains(s.shells, taskID) {
		shells := slices.DeleteFunc(slices.Clone(s.shells), func(id string) bool { return id == taskID })
		s.mu.Unlock()
		s.replaceShells(shells)
		return
	}
	if !known {
		s.mu.Unlock()
		return
	}
	now := time.Now().UTC()
	task.subagent.Status = status
	task.subagent.Result = cmp.Or(result, task.subagent.Result)
	task.subagent.CompletedAt = cmp.Or(task.subagent.CompletedAt, &now)
	task.subagent.UpdatedAt = now
	userWaiting := s.attendedLocked() && !s.activeTurn.input.Continuation
	task.unreported = status != domain.SubagentStatusCancelled && !userWaiting
	if task.unreported {
		s.armReportTimerLocked()
		s.mu.Unlock()
		return
	}
	sub := task.subagent
	s.mu.Unlock()
	s.reportEndedTask(taskID, sub)
}

func (s *Session) reportEndedTask(taskID string, sub domain.Subagent) {
	s.emit(provider.SubagentEvent(sub))
	s.cancelPendingRequests(domain.RuntimeRequestCancelled, func(pending *pendingRequest) bool {
		return pending.taskID == taskID
	})
}

func (s *Session) armReportTimerLocked() {
	if s.reportTimer != nil {
		s.reportTimer.Stop()
	}
	s.reportTimer = time.AfterFunc(s.adapter.cfg.WakeGrace, s.reportOverdueTasks)
}

func (s *Session) reportOverdueTasks() {
	s.mu.Lock()
	if s.attendedLocked() && s.activeTurn.input.Continuation {
		s.armReportTimerLocked()
		s.mu.Unlock()
		return
	}
	s.mu.Unlock()
	s.releaseReports()
}

func (s *Session) releaseReports() {
	s.mu.Lock()
	if s.reportTimer != nil {
		s.reportTimer.Stop()
		s.reportTimer = nil
	}
	ended := make(map[string]domain.Subagent)
	for taskID, task := range s.tasks {
		if task.unreported {
			task.unreported = false
			ended[taskID] = task.subagent
		}
	}
	s.mu.Unlock()
	for _, taskID := range slices.Sorted(maps.Keys(ended)) {
		s.reportEndedTask(taskID, ended[taskID])
	}
}

func (s *Session) updateTask(taskID string, apply func(*domain.Subagent)) {
	s.mu.Lock()
	task, known := s.tasks[taskID]
	if !known {
		s.mu.Unlock()
		return
	}
	apply(&task.subagent)
	task.subagent.UpdatedAt = time.Now().UTC()
	sub, unreported := task.subagent, task.unreported
	s.mu.Unlock()
	if !unreported {
		s.emit(provider.SubagentEvent(sub))
	}
}
