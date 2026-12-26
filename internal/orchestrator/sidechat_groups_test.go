package orchestrator

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/store"
)

func TestSideChatForkLifecycleAndRestrictions(t *testing.T) {
	t.Parallel()
	env := newOrchestratorTestEnv(t, false)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	primary := env.createThread("Primary task", false)

	sideChat, err := env.engine.Transfers.ForkThread(ctx, domain.ThreadForkCommand{
		SourceThreadID: primary.Thread.ID,
		SourcePoint:    domain.ThreadForkSourcePoint{Type: "latest_stable"},
		SideChat:       true,
	})
	if err != nil {
		t.Fatalf("ForkThread(SideChat): %v", err)
	}
	if !sideChat.Projection.Thread.Lineage.SideChat {
		t.Fatal("expected side chat lineage flag to be true")
	}
	if sideChat.Projection.Thread.Lineage.SideChatContextThreadID == nil || *sideChat.Projection.Thread.Lineage.SideChatContextThreadID != primary.Thread.ID {
		t.Fatalf("SideChatContextThreadID = %v, want %s", sideChat.Projection.Thread.Lineage.SideChatContextThreadID, primary.Thread.ID)
	}
	if sideChat.Projection.Thread.Group != nil {
		t.Fatalf("side chat must not join a thread group: %+v", sideChat.Projection.Thread.Group)
	}

	parentAfter, found, err := env.engine.Threads.GetThreadProjection(ctx, primary.Thread.ID)
	if err != nil || !found {
		t.Fatalf("GetThreadProjection(primary): found=%v err=%v", found, err)
	}
	if parentAfter.Thread.Group != nil {
		t.Fatalf("side chat fork must not assign a group to parent: %+v", parentAfter.Thread.Group)
	}

	listed, err := env.engine.Threads.ListThreadShells(ctx, store.ThreadListFilter{ProjectID: env.project.ID})
	if err != nil {
		t.Fatalf("ListThreadShells: %v", err)
	}
	if slices.ContainsFunc(listed, func(s domain.ThreadShell) bool { return s.ID == sideChat.TargetThreadID }) {
		t.Fatalf("side chat %s must be hidden from default thread list", sideChat.TargetThreadID)
	}

	if _, err := env.engine.Transfers.ForkThread(ctx, domain.ThreadForkCommand{
		SourceThreadID: sideChat.TargetThreadID,
		SourcePoint:    domain.ThreadForkSourcePoint{Type: "latest_stable"},
		SideChat:       true,
	}); !errors.Is(err, ErrCommandRejected) {
		t.Fatalf("nested side chat error = %v, want ErrCommandRejected", err)
	}

	subRel := domain.ThreadRelationshipSubagent
	parentID := primary.Thread.ID
	subID := domain.NewThreadID()
	subThread := primary.Thread
	subThread.ID = subID
	subThread.Title = "Worker"
	subThread.Lineage = domain.ThreadLineage{
		ParentThreadID:       &parentID,
		RelationshipToParent: &subRel,
		RootThreadID:         parentID,
	}
	if err := env.engine.store.Projections().Upsert(ctx, domain.ThreadProjection{
		Thread:    subThread,
		UpdatedAt: subThread.UpdatedAt,
	}, 0); err != nil {
		t.Fatalf("upsert subagent thread: %v", err)
	}
	if _, err := env.engine.Transfers.ForkThread(ctx, domain.ThreadForkCommand{
		SourceThreadID: subID,
		SourcePoint:    domain.ThreadForkSourcePoint{Type: "latest_stable"},
		SideChat:       true,
	}); !errors.Is(err, ErrCommandRejected) {
		t.Fatalf("subagent side chat error = %v, want ErrCommandRejected", err)
	}

	if _, err := env.engine.Dispatch(ctx, domain.ThreadDeleteCommand{
		BaseCommand:  domain.NewBaseCommand(sideChat.TargetThreadID, domain.CmdThreadDelete),
		OnlyIfUnused: true,
	}); err != nil {
		t.Fatalf("delete unused side chat: %v", err)
	}
	deletedProj, found, err := env.engine.Threads.GetThreadProjection(ctx, sideChat.TargetThreadID)
	if err != nil || !found || deletedProj.Thread.DeletedAt == nil {
		t.Fatalf("expected unused side chat to be deleted: found=%v deletedAt=%v err=%v", found, deletedProj.Thread.DeletedAt, err)
	}

	usedSideChat, err := env.engine.Transfers.ForkThread(ctx, domain.ThreadForkCommand{
		SourceThreadID: primary.Thread.ID,
		SourcePoint:    domain.ThreadForkSourcePoint{Type: "latest_stable"},
		SideChat:       true,
	})
	if err != nil {
		t.Fatalf("ForkThread(used SideChat): %v", err)
	}
	if _, err := env.engine.Dispatch(ctx, domain.MessageDispatchCommand{
		BaseCommand:    domain.NewBaseCommand(usedSideChat.TargetThreadID, domain.CmdMessageDispatch),
		MessageID:      domain.NewMessageID(),
		Text:           "Quick question",
		DispatchMode:   domain.DispatchMode{Type: domain.DispatchStartImmediately},
		CreatedBy:      domain.ActorUser,
		CreationSource: domain.CreationSourceTUI,
	}); err != nil {
		t.Fatalf("dispatch side chat message: %v", err)
	}
	if _, err := env.engine.Dispatch(ctx, domain.ThreadDeleteCommand{
		BaseCommand:  domain.NewBaseCommand(usedSideChat.TargetThreadID, domain.CmdThreadDelete),
		OnlyIfUnused: true,
	}); !errors.Is(err, ErrCommandRejected) {
		t.Fatalf("delete used side chat error = %v, want ErrCommandRejected", err)
	}
	preserved, found, err := env.engine.Threads.GetThreadProjection(ctx, usedSideChat.TargetThreadID)
	if err != nil || !found || preserved.Thread.DeletedAt != nil {
		t.Fatalf("expected used side chat to be preserved: found=%v deletedAt=%v err=%v", found, preserved.Thread.DeletedAt, err)
	}
}

func TestAutomaticThreadGroupsOnFork(t *testing.T) {
	t.Parallel()
	env := newOrchestratorTestEnv(t, false)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	primary := env.createThread("  Fix   login flow  ", false)

	firstFork, err := env.engine.Transfers.ForkThread(ctx, domain.ThreadForkCommand{
		SourceThreadID: primary.Thread.ID,
		SourcePoint:    domain.ThreadForkSourcePoint{Type: "latest_stable"},
		Title:          "Alt fix",
	})
	if err != nil {
		t.Fatalf("first ForkThread: %v", err)
	}
	if firstFork.Projection.Thread.Group == nil {
		t.Fatal("expected first fork to receive a ThreadGroup")
	}
	group := *firstFork.Projection.Thread.Group
	if _, err := uuid.Parse(group.ID); err != nil {
		t.Fatalf("group ID %q is not a valid UUID: %v", group.ID, err)
	}
	if group.Title != "Fix login flow" {
		t.Fatalf("group Title = %q, want %q", group.Title, "Fix login flow")
	}

	parentAfter, found, err := env.engine.Threads.GetThreadProjection(ctx, primary.Thread.ID)
	if err != nil || !found {
		t.Fatalf("GetThreadProjection(primary): found=%v err=%v", found, err)
	}
	if parentAfter.Thread.Group == nil || *parentAfter.Thread.Group != group {
		t.Fatalf("parent group = %+v, want %+v", parentAfter.Thread.Group, group)
	}

	secondFork, err := env.engine.Transfers.ForkThread(ctx, domain.ThreadForkCommand{
		SourceThreadID: firstFork.TargetThreadID,
		SourcePoint:    domain.ThreadForkSourcePoint{Type: "latest_stable"},
		Title:          "Second alt",
	})
	if err != nil {
		t.Fatalf("second ForkThread: %v", err)
	}
	if secondFork.Projection.Thread.Group == nil || *secondFork.Projection.Thread.Group != group {
		t.Fatalf("second fork group = %+v, want inherited %+v", secondFork.Projection.Thread.Group, group)
	}

	sideChat, err := env.engine.Transfers.ForkThread(ctx, domain.ThreadForkCommand{
		SourceThreadID: primary.Thread.ID,
		SourcePoint:    domain.ThreadForkSourcePoint{Type: "latest_stable"},
		SideChat:       true,
	})
	if err != nil {
		t.Fatalf("side chat from grouped thread: %v", err)
	}
	if sideChat.Projection.Thread.Group != nil {
		t.Fatalf("side chat from grouped thread must not inherit group: %+v", sideChat.Projection.Thread.Group)
	}
}
