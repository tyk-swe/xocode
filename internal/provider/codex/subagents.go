package codex

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"path"
	"time"

	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/provider"
)

const (
	itemSubAgentActivity    = "subAgentActivity"
	itemCollabAgentToolCall = "collabAgentToolCall"
)

type nativeAgent struct {
	turn         *activeTurnState
	subagent     domain.Subagent
	nativeTurnID string
}

type agentAsker struct {
	threadID   string
	subagentID domain.NodeID
	title      string
	turn       *activeTurnState
}

func (a *agentAsker) thread() string {
	if a == nil {
		return ""
	}
	return a.threadID
}

func (a *agentAsker) tag(request *domain.RuntimeRequest, item *domain.TurnItem) {
	if a == nil {
		return
	}
	request.SubagentID = &a.subagentID
	request.ToolItemID = nil
	item.SubagentID = &a.subagentID
	if request.Prompt != "" {
		request.Prompt = fmt.Sprintf("Subagent %q: %s", a.title, request.Prompt)
		item.Prompt = request.Prompt
	}
}

func (s *Session) askerLocked(threadID string) *agentAsker {
	agent, known := s.agents[threadID]
	if !known || !agent.subagent.IsRunning() {
		return nil
	}
	return &agentAsker{threadID: threadID, subagentID: agent.subagent.ID, title: agent.subagent.Title, turn: agent.turn}
}

func (s *Session) handleAgentItem(n ItemNotification, completed bool) bool {
	item := n.Item
	switch item.Type {
	case itemSubAgentActivity:
		switch item.Kind {
		case "started":
			s.addAgent(n, item.AgentThreadID, domain.Subagent{
				Title: path.Base(item.AgentPath),
				Model: item.Model,
			})
		case "completed":
			s.reportAgent(item.AgentThreadID, domain.SubagentStatusCompleted, "")
		case "interrupted":
			s.reportAgent(item.AgentThreadID, domain.SubagentStatusInterrupted, "")
		}
		return true
	case itemCollabAgentToolCall:
		if item.Tool == "spawnAgent" {
			for _, threadID := range item.ReceiverThreadIDs {
				s.addAgent(n, threadID, domain.Subagent{Title: "Subagent", Prompt: item.Prompt, Model: item.Model})
			}
		}
		for threadID, state := range item.AgentsStates {
			if status, ok := collabStatus(state.Status); ok {
				s.reportAgent(threadID, status, state.Message)
			}
		}
		return true
	}

	s.mu.Lock()
	_, fromAgent := s.agents[n.ThreadID]
	s.mu.Unlock()
	if fromAgent && completed && item.Type == "agentMessage" {
		s.updateAgent(n.ThreadID, func(agent *nativeAgent) bool {
			if item.Phase == "commentary" {
				agent.subagent.Progress = item.Text
			} else {
				agent.subagent.Result = item.Text
			}
			return true
		})
	}
	return fromAgent
}

func collabStatus(native string) (domain.SubagentStatus, bool) {
	switch native {
	case "completed":
		return domain.SubagentStatusCompleted, true
	case "interrupted":
		return domain.SubagentStatusInterrupted, true
	case "errored", "notFound":
		return domain.SubagentStatusFailed, true
	case "shutdown":
		return domain.SubagentStatusCancelled, true
	}
	return "", false
}

func (s *Session) addAgent(n ItemNotification, threadID string, sub domain.Subagent) {
	if threadID == "" {
		return
	}
	turn := s.findActiveTurn(n.ThreadID, n.TurnID)
	s.mu.Lock()
	var parentNode domain.NodeID
	if parent, nested := s.agents[n.ThreadID]; nested {
		turn, parentNode = parent.turn, parent.subagent.ID
	}
	if _, known := s.agents[threadID]; known || turn == nil {
		s.mu.Unlock()
		return
	}
	now := time.Now().UTC()
	runID := turn.input.RunID
	providerThreadID := turn.input.ProviderThread.ID
	sub.ID = domain.NewNodeID()
	sub.ThreadID = turn.input.ThreadID
	sub.RunID = &runID
	sub.ParentNodeID = cmp.Or(parentNode, turn.input.RootNodeID)
	sub.Origin = domain.SubagentOriginProviderNative
	sub.Driver = domain.DriverCodex
	sub.ProviderInstanceID = s.adapter.cfg.InstanceID
	sub.ProviderThreadID = &providerThreadID
	sub.NativeTaskRef = &domain.ProviderRef{Driver: domain.DriverCodex, NativeID: threadID, Strength: domain.NativeRefStrong}
	sub.Status = domain.SubagentStatusRunning
	sub.StartedAt = &now
	sub.UpdatedAt = now
	s.agents[threadID] = &nativeAgent{turn: turn, subagent: sub}
	s.mu.Unlock()
	s.emitSubagent(sub)
}

func (s *Session) startAgentTurn(threadID, nativeTurnID string) bool {
	return s.updateAgent(threadID, func(agent *nativeAgent) bool {
		agent.nativeTurnID = nativeTurnID
		if agent.subagent.IsRunning() {
			return false
		}
		now := time.Now().UTC()
		agent.subagent.Status = domain.SubagentStatusRunning
		agent.subagent.StartedAt = &now
		agent.subagent.CompletedAt = nil
		agent.subagent.Progress = ""
		agent.subagent.Result = ""
		return true
	})
}

func (s *Session) endAgentTurn(threadID string, turn TurnObject) bool {
	return s.finishAgent(threadID, func(agent *nativeAgent) bool {
		agent.nativeTurnID = ""
		switch turn.Status {
		case "interrupted":
			agent.subagent.Status = domain.SubagentStatusInterrupted
		case "failed":
			agent.subagent.Status = domain.SubagentStatusFailed
			if turn.Error != nil {
				agent.subagent.Result = turn.Error.Message
			}
		default:
			agent.subagent.Status = domain.SubagentStatusCompleted
		}
		return true
	})
}

func (s *Session) reportAgent(threadID string, status domain.SubagentStatus, result string) {
	s.finishAgent(threadID, func(agent *nativeAgent) bool {
		if agent.nativeTurnID != "" || !agent.subagent.IsRunning() {
			return false
		}
		agent.subagent.Status = status
		agent.subagent.Result = cmp.Or(result, agent.subagent.Result)
		return true
	})
}

func (s *Session) finishAgent(threadID string, apply func(*nativeAgent) bool) bool {
	known := s.updateAgent(threadID, func(agent *nativeAgent) bool {
		if !apply(agent) {
			return false
		}
		now := time.Now().UTC()
		agent.subagent.CompletedAt = &now
		return true
	})
	if known {
		s.cancelEndedAgentRequests(threadID)
	}
	return known
}

func (s *Session) cancelEndedAgentRequests(threadID string) {
	s.mu.Lock()
	var ended []*pendingRequest
	for id, pending := range s.pendingReqs {
		if pending.agentID == threadID && s.askerLocked(threadID) == nil {
			ended = append(ended, pending)
			delete(s.pendingReqs, id)
		}
	}
	s.mu.Unlock()
	s.emitCancelledRequests(ended, domain.RuntimeRequestCancelled)
}

func (s *Session) updateAgent(threadID string, apply func(*nativeAgent) bool) bool {
	s.mu.Lock()
	agent, known := s.agents[threadID]
	if !known || !apply(agent) {
		s.mu.Unlock()
		return known
	}
	agent.subagent.UpdatedAt = time.Now().UTC()
	sub := agent.subagent
	s.mu.Unlock()
	s.emitSubagent(sub)
	return true
}

func (s *Session) interruptAgents(ctx context.Context, parentThreadID string) error {
	type agentTurn struct{ threadID, turnID string }
	s.mu.Lock()
	var running []agentTurn
	for threadID, agent := range s.agents {
		if agent.turn.nativeThreadID == parentThreadID && agent.nativeTurnID != "" {
			running = append(running, agentTurn{threadID, agent.nativeTurnID})
		}
	}
	s.mu.Unlock()

	var failures []error
	for _, target := range running {
		err := s.requestInterrupt(ctx, target.threadID, target.turnID)
		s.mu.Lock()
		stillRunning := s.agents[target.threadID].nativeTurnID == target.turnID
		s.mu.Unlock()
		if err != nil && stillRunning {
			failures = append(failures, err)
		}
	}
	return errors.Join(failures...)
}

func (s *Session) emitSubagent(sub domain.Subagent) {
	s.emit(provider.ProviderEvent{
		Type:             provider.EventSubagentUpdated,
		ThreadID:         sub.ThreadID,
		RunID:            sub.RunID,
		ProviderThreadID: sub.ProviderThreadID,
		Subagent:         &sub,
	})
}
