package orchestrator

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/tyk-swe/xocode/internal/checkpoint"
	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/store"
)

type commandExecutor struct {
	cancelStart          func(domain.ThreadID, domain.RunID)
	respondSecret        func(domain.RuntimeRequestID, SecretResponse) bool
	respondApproval      func(domain.RuntimeRequestID, ToolApprovalResponse) bool
	invalidateCompaction func(domain.ThreadID)
	loadProjection       func(context.Context, domain.ThreadID) (domain.ThreadProjection, bool, error)
	store                *store.Store
	sink                 *EventSink
	clock                func() time.Time
	policy               CommandPolicy
	worktreeCache        *checkpoint.WorktreeCheckoutCache
	locksMu              sync.Mutex
	threadLocks          map[domain.ThreadID]*sync.Mutex
	cacheMu              sync.Mutex
	streamCache          map[domain.ThreadID]domain.ThreadProjection
}

type commandScope struct {
	domain.BaseCommand
	source    domain.ThreadID
	create    domain.ThreadID
	generated bool
}

type commandState struct {
	target       *threadChange
	source       domain.ThreadProjection
	sourceChange *threadChange
	child        *threadChange
	workspace    threadWorkspace
}

type execution[T any] struct {
	value     T
	receipt   domain.CommandReceipt
	duplicate bool
}

func execute[T any](ctx context.Context, e *commandExecutor, scope commandScope, decide func(*commandState) (T, error)) (execution[T], error) {
	base := normalizedBase(scope.BaseCommand, scope.Type)
	unlock := e.lockThreads(base.ThreadID, scope.source, scope.create)
	defer unlock()
	expected := base.ThreadID
	if scope.generated {
		expected = ""
	}
	receipt, found, err := e.matchingReceipt(ctx, base.CommandID, base.Type, expected)
	if err != nil {
		return execution[T]{}, err
	}
	if found {
		if receipt.Status == domain.ReceiptRejected {
			return execution[T]{receipt: receipt, duplicate: true}, rejectedReceiptError(receipt)
		}
		return execution[T]{receipt: receipt, duplicate: true}, nil
	}
	if scope.create != "" {
		if _, exists, err := e.store.Projections().Get(ctx, scope.create); err != nil {
			return execution[T]{}, err
		} else if exists {
			return execution[T]{}, fmt.Errorf("%w: thread %s already exists", ErrCommandRejected, scope.create)
		}
	}
	now := e.now()
	var state commandState
	if scope.source != "" {
		source, err := e.requireThread(ctx, scope.source)
		if err != nil {
			return execution[T]{}, err
		}
		state.source = source
		sourceCopy := CloneProjection(source)
		state.sourceChange = &threadChange{cmdID: base.CommandID, proj: &sourceCopy, now: now}
	}
	proj := domain.ThreadProjection{Thread: domain.AppThread{ID: base.ThreadID}}
	if scope.create != base.ThreadID || scope.create == "" {
		target, err := e.requireThread(ctx, base.ThreadID)
		if err != nil {
			return execution[T]{}, err
		}
		proj = target
	}
	state.target = &threadChange{cmdID: base.CommandID, proj: &proj, now: now}
	if scope.create != "" && scope.create != base.ThreadID {
		state.child = &threadChange{cmdID: base.CommandID, proj: &domain.ThreadProjection{Thread: domain.AppThread{ID: scope.create}}, now: now}
	}
	value, err := decide(&state)
	if err != nil {
		cleanupErr := state.workspace.discard(ctx)
		if scope.BaseCommand.CommandID != "" && shouldPersistRejection(err) {
			rejected := newRejectedThreadReceipt(base.CommandID, base.ThreadID, base.Type, now, err.Error())
			inserted, persistErr := e.store.Receipts().InsertIfAbsent(ctx, rejected)
			if persistErr != nil {
				return execution[T]{}, errors.Join(err, cleanupErr, persistErr)
			}
			if !inserted {
				existing, found, lookupErr := e.matchingReceipt(ctx, base.CommandID, base.Type, expected)
				if lookupErr != nil {
					return execution[T]{}, errors.Join(err, cleanupErr, lookupErr)
				}
				if found {
					if existing.Status == domain.ReceiptRejected {
						return execution[T]{receipt: existing, duplicate: true}, errors.Join(rejectedReceiptError(existing), cleanupErr)
					}
					return execution[T]{receipt: existing, duplicate: true}, cleanupErr
				}
			}
		}
		return execution[T]{}, errors.Join(err, cleanupErr)
	}
	accepted := newThreadReceipt(base.CommandID, base.ThreadID, base.Type, now)
	input := CommitInput{CommandID: &base.CommandID, Receipt: &accepted}
	if state.sourceChange != nil {
		input.include(state.sourceChange)
	}
	if state.child != nil {
		input.include(state.child)
	}
	input.include(state.target)
	e.evictCachedProjections(base.ThreadID, scope.source, scope.create)
	res, err := e.sink.Commit(ctx, input)
	if err != nil || res.DuplicateReceipt {
		cleanup := state.workspace.discard(ctx)
		if err != nil || cleanup != nil {
			return execution[T]{}, errors.Join(err, cleanup)
		}
		if res.Receipt != nil && res.Receipt.Status == domain.ReceiptRejected {
			return execution[T]{receipt: *res.Receipt, duplicate: true}, rejectedReceiptError(*res.Receipt)
		}
		return execution[T]{receipt: *res.Receipt, duplicate: true}, nil
	}
	if run := state.target.cancelStart; run != nil {
		e.cancelStart(base.ThreadID, *run)
	}
	if response := state.target.secret; response != nil {
		e.respondSecret(response.RequestID, secretResponseFromCommand(*response))
	}
	if response := state.target.approval; response != nil && e.respondApproval != nil {
		e.respondApproval(response.RequestID, toolApprovalResponseFromCommand(*response))
	}
	if state.target.invalidateCompaction && e.invalidateCompaction != nil {
		e.invalidateCompaction(base.ThreadID)
	}
	return execution[T]{value: value, receipt: *res.Receipt}, nil
}

func (input *CommitInput) include(change *threadChange) {
	input.Events = append(input.Events, change.events...)
	input.Effects = append(input.Effects, change.effects...)
	input.UsageRecords = append(input.UsageRecords, change.usageRecords...)
	input.ProviderQuotas = append(input.ProviderQuotas, change.providerQuotas...)
	if len(change.events) > 0 {
		input.Projections = append(input.Projections, *change.proj)
		if change.hasSearchSync {
			if input.SearchSyncPlans == nil {
				input.SearchSyncPlans = make(map[domain.ThreadID]store.SearchSyncPlan, 1)
			}
			tid := change.proj.Thread.ID
			if prev, ok := input.SearchSyncPlans[tid]; ok {
				input.SearchSyncPlans[tid] = mergeSearchSyncPlan(prev, change.searchSync)
			} else {
				input.SearchSyncPlans[tid] = change.searchSync
			}
		}
	}
}

func (e *commandExecutor) amendThread(ctx context.Context, threadID domain.ThreadID, cmdID domain.CommandID, cmdType domain.CommandType, amend threadAmendment) (domain.CommandReceipt, error) {
	scope := commandScope{BaseCommand: domain.BaseCommand{CommandID: cmdID, ThreadID: threadID, Type: cmdType}}
	res, err := execute(ctx, e, scope, func(state *commandState) (struct{}, error) { return struct{}{}, amend(state.target) })
	return res.receipt, err
}

func (e *commandExecutor) now() time.Time { return e.clock().UTC() }

func (e *commandExecutor) takeCachedProjection(threadID domain.ThreadID) (domain.ThreadProjection, bool) {
	e.cacheMu.Lock()
	defer e.cacheMu.Unlock()
	proj, ok := e.streamCache[threadID]
	if ok {
		delete(e.streamCache, threadID)
	}
	return proj, ok
}

func (e *commandExecutor) putCachedProjection(threadID domain.ThreadID, proj domain.ThreadProjection) {
	e.cacheMu.Lock()
	defer e.cacheMu.Unlock()
	if e.streamCache == nil {
		e.streamCache = make(map[domain.ThreadID]domain.ThreadProjection)
	}
	e.streamCache[threadID] = proj
}

func (e *commandExecutor) evictCachedProjections(ids ...domain.ThreadID) {
	e.cacheMu.Lock()
	defer e.cacheMu.Unlock()
	for _, id := range ids {
		if id != "" {
			delete(e.streamCache, id)
		}
	}
}

func (e *commandExecutor) clearCachedProjections() {
	e.cacheMu.Lock()
	defer e.cacheMu.Unlock()
	clear(e.streamCache)
}

func (e *commandExecutor) getProjection(ctx context.Context, threadID domain.ThreadID) (domain.ThreadProjection, bool, error) {
	if e.loadProjection != nil {
		return e.loadProjection(ctx, threadID)
	}
	return e.store.Projections().Get(ctx, threadID)
}

func (e *commandExecutor) lockThread(threadID domain.ThreadID) func() {
	e.locksMu.Lock()
	mu, ok := e.threadLocks[threadID]
	if !ok {
		mu = &sync.Mutex{}
		e.threadLocks[threadID] = mu
	}
	e.locksMu.Unlock()
	mu.Lock()
	return mu.Unlock
}

func (e *commandExecutor) lockThreads(ids ...domain.ThreadID) func() {
	uniq := slices.DeleteFunc(slices.Clone(ids), func(id domain.ThreadID) bool { return id == "" })
	slices.Sort(uniq)
	uniq = slices.Compact(uniq)

	unlocks := make([]func(), len(uniq))
	for i, id := range uniq {
		unlocks[i] = e.lockThread(id)
	}
	return func() {
		for _, unlock := range slices.Backward(unlocks) {
			unlock()
		}
	}
}

type threadAmendment func(*threadChange) error

func validateReceiptMatch(existing domain.CommandReceipt, cmdType domain.CommandType, aggID string) error {
	if existing.CommandType != cmdType || (aggID != "" && existing.AggregateID != aggID) {
		return fmt.Errorf("%w: command %s was already used for another request", ErrCommandRejected, existing.CommandID)
	}
	return nil
}

func (e *commandExecutor) amendLiveThread(ctx context.Context, threadID domain.ThreadID, cmdID domain.CommandID, cmdType domain.CommandType, amend threadAmendment) (domain.CommandReceipt, error) {
	return e.amendThread(ctx, threadID, cmdID, cmdType, func(change *threadChange) error {
		if change.proj.Thread.DeletedAt != nil {
			return ErrThreadDeleted
		}
		return amend(change)
	})
}

func (e *commandExecutor) matchingReceipt(ctx context.Context, id domain.CommandID, typ domain.CommandType, thread domain.ThreadID) (domain.CommandReceipt, bool, error) {
	receipt, found, err := e.store.Receipts().GetByCommandID(ctx, id)
	if err == nil && found {
		err = validateReceiptMatch(receipt, typ, string(thread))
	}
	if err != nil {
		return domain.CommandReceipt{}, false, err
	}
	return receipt, found, nil
}

func (e *commandExecutor) requireThread(ctx context.Context, id domain.ThreadID) (domain.ThreadProjection, error) {
	proj, found, err := e.store.Projections().Get(ctx, id)
	if err == nil && !found {
		return domain.ThreadProjection{}, ErrThreadNotFound
	}
	return proj, err
}

func normalizedBase(base domain.BaseCommand, commandType domain.CommandType) domain.BaseCommand {
	id := base.CommandID
	if id == "" {
		id = domain.NewCommandID()
	}
	return domain.BaseCommand{CommandID: id, ThreadID: base.ThreadID, Type: commandType}
}

func newThreadReceipt(cmdID domain.CommandID, threadID domain.ThreadID, cmdType domain.CommandType, now time.Time) domain.CommandReceipt {
	return domain.CommandReceipt{
		CommandID:     cmdID,
		AggregateKind: domain.AggregateThread,
		AggregateID:   string(threadID),
		CommandType:   cmdType,
		AcceptedAt:    now,
		Status:        domain.ReceiptAccepted,
	}
}

func newRejectedThreadReceipt(cmdID domain.CommandID, threadID domain.ThreadID, cmdType domain.CommandType, now time.Time, errMsg string) domain.CommandReceipt {
	return domain.CommandReceipt{
		CommandID:     cmdID,
		AggregateKind: domain.AggregateThread,
		AggregateID:   string(threadID),
		CommandType:   cmdType,
		AcceptedAt:    now,
		Status:        domain.ReceiptRejected,
		Error:         errMsg,
	}
}

func shouldPersistRejection(err error) bool {
	if err == nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	return errors.Is(err, ErrCommandRejected) ||
		errors.Is(err, ErrActiveRunInProgress) ||
		errors.Is(err, ErrThreadDeleted) ||
		errors.Is(err, ErrThreadArchived) ||
		errors.Is(err, ErrRunNotFound) ||
		errors.Is(err, ErrRuntimeRequestNotFound) ||
		errors.Is(err, ErrCapabilityUnsupported) ||
		errors.Is(err, ErrInvalidMode) ||
		errors.Is(err, ErrCheckpointNotFound) ||
		errors.Is(err, ErrRollbackNotAllowed)
}

func rejectedReceiptError(r domain.CommandReceipt) error {
	if r.Error == "" {
		return ErrCommandRejected
	}
	return fmt.Errorf("%w: %s", ErrCommandRejected, r.Error)
}

func applyDecision[C domain.Command](ctx context.Context, e *commandExecutor, cmd C, decide func(domain.ThreadProjection, C, time.Time) (CommandDecision, error)) (domain.CommandReceipt, error) {
	return e.decideThread(ctx, cmd, func(proj domain.ThreadProjection, now time.Time) (CommandDecision, error) {
		return decide(proj, cmd, now)
	})
}

func (e *commandExecutor) decideThread(ctx context.Context, cmd domain.Command, decide func(domain.ThreadProjection, time.Time) (CommandDecision, error)) (domain.CommandReceipt, error) {
	return e.amendThread(ctx, cmd.GetThreadID(), cmd.GetCommandID(), cmd.GetType(), func(change *threadChange) error {
		decision, err := decide(*change.proj, change.now)
		if err != nil {
			return err
		}
		change.events, change.effects, change.proj = decision.Events, decision.Effects, &decision.Projection
		change.cancelStart = decision.cancelStart
		return nil
	})
}

func (e *commandExecutor) updateThread(ctx context.Context, threadID domain.ThreadID, update func(*threadChange) error) error {
	unlock := e.lockThread(threadID)
	defer unlock()

	proj, ok, err := e.store.Projections().Get(ctx, threadID)
	if err != nil || !ok {
		return err
	}
	change := &threadChange{cmdID: domain.NewCommandID(), proj: &proj, now: e.now()}
	if err := update(change); err != nil {
		return err
	}
	if len(change.events) == 0 && len(change.effects) == 0 {
		return nil
	}
	var input CommitInput
	input.include(change)
	e.evictCachedProjections(threadID)
	_, err = e.sink.Commit(ctx, input)
	if err == nil && change.invalidateCompaction && e.invalidateCompaction != nil {
		e.invalidateCompaction(threadID)
	}
	return err
}

func (e *commandExecutor) RecordSystemNotice(ctx context.Context, threadID domain.ThreadID, runID *domain.RunID, level, text string) error {
	trimmed := strings.TrimSpace(text)
	if threadID == "" || trimmed == "" {
		return nil
	}
	if level == "" {
		level = "info"
	}
	return e.updateThread(ctx, threadID, func(change *threadChange) error {
		if change.proj.Thread.DeletedAt != nil {
			return nil
		}
		return change.emitItem(domain.TurnItem{
			ID:          domain.NewTurnItemID(),
			Type:        domain.TurnItemSystemNotice,
			ThreadID:    threadID,
			RunID:       runID,
			Status:      domain.TurnItemStatusCompleted,
			Text:        trimmed,
			NoticeLevel: level,
			CreatedBy:   domain.ActorSystem,
			CompletedAt: &change.now,
			UpdatedAt:   change.now,
		})
	})
}
