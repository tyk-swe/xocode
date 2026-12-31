package orchestrator

import (
	"cmp"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/provider"
)

type pacerState string

const (
	pacerStateSteady     pacerState = "steady"
	pacerStateRecovering pacerState = "recovering"
	pacerStateQuotaHold  pacerState = "quota_hold"
)

type pacerDeferReason string

const (
	pacerReasonCapacity      pacerDeferReason = "pacer_capacity"
	pacerReasonPacedInterval pacerDeferReason = "pacer_interval"
	pacerReasonBackoff       pacerDeferReason = "pacer_backoff"
	pacerReasonQuotaHold     pacerDeferReason = "pacer_quota_hold"
	pacerReasonFairness      pacerDeferReason = "pacer_fairness"
)

type pressureKind string

const (
	pressureKindRateLimit  pressureKind = "rate_limit"
	pressureKindOverloaded pressureKind = "overloaded"
	pressureKindUsageLimit pressureKind = "usage_limit"
)

type pressureSignal struct {
	Kind    pressureKind
	Code    string
	RetryAt *time.Time
}

type pacerDeferError struct {
	Reason         pacerDeferReason
	State          pacerState
	AccountKey     string
	Delay          time.Duration
	RetryAt        time.Time
	DelegatedLimit int
	Cause          error
}

func (e *pacerDeferError) Error() string {
	if e.Cause != nil {
		return fmt.Sprintf("delegation pacer deferred (%s, account=%s, delay=%s): %v", e.Reason, e.AccountKey, e.Delay, e.Cause)
	}
	return fmt.Sprintf("delegation pacer deferred (%s, account=%s, delay=%s)", e.Reason, e.AccountKey, e.Delay)
}

func (e *pacerDeferError) Unwrap() error { return e.Cause }

type pacerConfig struct {
	MaxDelegatedLimit      int
	InitialBackoff         time.Duration
	MaxBackoff             time.Duration
	RecoveringPaceInterval time.Duration
	SuccessesPerRampStep   int
	CapacityRetryDelay     time.Duration
}

func defaultPacerConfig() pacerConfig {
	return pacerConfig{
		MaxDelegatedLimit:      MaxRunningDelegatedTasks,
		InitialBackoff:         time.Second,
		MaxBackoff:             30 * time.Second,
		RecoveringPaceInterval: 250 * time.Millisecond,
		SuccessesPerRampStep:   2,
		CapacityRetryDelay:     50 * time.Millisecond,
	}
}

func (c pacerConfig) normalized() pacerConfig {
	def := defaultPacerConfig()
	c.MaxDelegatedLimit = cmp.Or(c.MaxDelegatedLimit, def.MaxDelegatedLimit)
	c.InitialBackoff = cmp.Or(c.InitialBackoff, def.InitialBackoff)
	c.MaxBackoff = cmp.Or(c.MaxBackoff, def.MaxBackoff)
	c.RecoveringPaceInterval = cmp.Or(c.RecoveringPaceInterval, def.RecoveringPaceInterval)
	c.SuccessesPerRampStep = cmp.Or(c.SuccessesPerRampStep, def.SuccessesPerRampStep)
	c.CapacityRetryDelay = cmp.Or(c.CapacityRetryDelay, def.CapacityRetryDelay)
	return c
}

type delegatedLaunchRequest struct {
	RunID          domain.RunID
	ThreadID       domain.ThreadID
	ParentThreadID domain.ThreadID
}

type activeDelegatedRun struct {
	runID          domain.RunID
	threadID       domain.ThreadID
	parentThreadID domain.ThreadID
	startedAt      time.Time
}

type delegatedWaiter struct {
	runID          domain.RunID
	threadID       domain.ThreadID
	parentThreadID domain.ThreadID
}

type accountPacerState struct {
	key                 string
	state               pacerState
	delegatedLimit      int
	maxDelegatedLimit   int
	activeForeground    map[domain.RunID]struct{}
	activeDelegated     map[domain.RunID]activeDelegatedRun
	peakConcurrency     int
	lastGrantAt         time.Time
	holdUntil           time.Time
	consecutivePressure int
	cleanSuccesses      int
	paceInterval        time.Duration
	waitersByParent     map[domain.ThreadID][]delegatedWaiter
	parentOrder         []domain.ThreadID
	waiterIndex         map[domain.RunID]domain.ThreadID
}

type accountPacerSnapshot struct {
	AccountKey       string
	State            pacerState
	DelegatedLimit   int
	ActiveDelegated  int
	ActiveForeground int
	QueuedWaiters    int
	HoldUntil        time.Time
	PaceInterval     time.Duration
}

type delegationPacer struct {
	mu           sync.Mutex
	registry     *provider.Registry
	cfg          pacerConfig
	accounts     map[string]*accountPacerState
	runAccounts  map[domain.RunID]string
	onWakeThread func(domain.ThreadID)
}

func newDelegationPacer(registry *provider.Registry, cfg pacerConfig, onWakeThread func(domain.ThreadID)) *delegationPacer {
	return &delegationPacer{
		registry:     registry,
		cfg:          cfg.normalized(),
		accounts:     make(map[string]*accountPacerState),
		runAccounts:  make(map[domain.RunID]string),
		onWakeThread: onWakeThread,
	}
}

func (p *delegationPacer) accountKey(instanceID domain.ProviderInstanceID) string {
	if instanceID == "" {
		return "instance:unknown"
	}
	if p.registry != nil {
		if adapter, ok := p.registry.Get(instanceID); ok {
			if storeKey := provider.SessionStoreKey(adapter); storeKey != "" {
				return fmt.Sprintf("%s:%s", adapter.Driver(), storeKey)
			}
		}
	}
	return fmt.Sprintf("instance:%s", instanceID)
}

func (p *delegationPacer) accountLocked(key string) *accountPacerState {
	if acc, ok := p.accounts[key]; ok {
		return acc
	}
	acc := &accountPacerState{
		key:               key,
		state:             pacerStateSteady,
		delegatedLimit:    p.cfg.MaxDelegatedLimit,
		maxDelegatedLimit: p.cfg.MaxDelegatedLimit,
		activeForeground:  make(map[domain.RunID]struct{}),
		activeDelegated:   make(map[domain.RunID]activeDelegatedRun),
		waitersByParent:   make(map[domain.ThreadID][]delegatedWaiter),
		waiterIndex:       make(map[domain.RunID]domain.ThreadID),
	}
	p.accounts[key] = acc
	return acc
}

func (p *delegationPacer) AcquireForeground(instanceID domain.ProviderInstanceID, runID domain.RunID, _ time.Time) {
	if p == nil || runID == "" {
		return
	}
	key := p.accountKey(instanceID)
	p.mu.Lock()
	acc := p.accountLocked(key)
	acc.activeForeground[runID] = struct{}{}
	acc.peakConcurrency = max(acc.peakConcurrency, len(acc.activeForeground)+len(acc.activeDelegated))
	p.runAccounts[runID] = key
	p.mu.Unlock()
}

func (p *delegationPacer) TryAcquireDelegated(instanceID domain.ProviderInstanceID, req delegatedLaunchRequest, now time.Time) error {
	if p == nil || req.RunID == "" {
		return nil
	}
	key := p.accountKey(instanceID)
	var wakeThread domain.ThreadID

	p.mu.Lock()
	acc := p.accountLocked(key)
	if _, active := acc.activeDelegated[req.RunID]; active {
		p.mu.Unlock()
		return nil
	}
	if now.Before(acc.holdUntil) {
		p.enqueueWaiterLocked(acc, req)
		reason := pacerReasonBackoff
		if acc.state == pacerStateQuotaHold {
			reason = pacerReasonQuotaHold
		}
		err := &pacerDeferError{
			Reason:         reason,
			State:          acc.state,
			AccountKey:     key,
			Delay:          acc.holdUntil.Sub(now),
			RetryAt:        acc.holdUntil,
			DelegatedLimit: acc.delegatedLimit,
		}
		p.mu.Unlock()
		return err
	}
	if acc.state == pacerStateQuotaHold {
		acc.state = pacerStateRecovering
	}
	if len(acc.activeDelegated) >= acc.delegatedLimit {
		p.enqueueWaiterLocked(acc, req)
		delay := p.cfg.CapacityRetryDelay
		err := &pacerDeferError{
			Reason:         pacerReasonCapacity,
			State:          acc.state,
			AccountKey:     key,
			Delay:          delay,
			RetryAt:        now.Add(delay),
			DelegatedLimit: acc.delegatedLimit,
		}
		p.mu.Unlock()
		return err
	}
	if acc.state == pacerStateRecovering && acc.paceInterval > 0 && !acc.lastGrantAt.IsZero() {
		nextAllowed := acc.lastGrantAt.Add(acc.paceInterval)
		if now.Before(nextAllowed) {
			p.enqueueWaiterLocked(acc, req)
			err := &pacerDeferError{
				Reason:         pacerReasonPacedInterval,
				State:          acc.state,
				AccountKey:     key,
				Delay:          nextAllowed.Sub(now),
				RetryAt:        nextAllowed,
				DelegatedLimit: acc.delegatedLimit,
			}
			p.mu.Unlock()
			return err
		}
	}
	if head, ok := acc.peekHeadWaiterLocked(); ok {
		if head.runID != req.RunID {
			p.enqueueWaiterLocked(acc, req)
			wakeThread = head.threadID
			delay := p.cfg.CapacityRetryDelay
			err := &pacerDeferError{
				Reason:         pacerReasonFairness,
				State:          acc.state,
				AccountKey:     key,
				Delay:          delay,
				RetryAt:        now.Add(delay),
				DelegatedLimit: acc.delegatedLimit,
			}
			p.mu.Unlock()
			p.wake(wakeThread)
			return err
		}
		p.popHeadWaiterLocked(acc)
	}

	acc.activeDelegated[req.RunID] = activeDelegatedRun{
		runID:          req.RunID,
		threadID:       req.ThreadID,
		parentThreadID: req.ParentThreadID,
		startedAt:      now,
	}
	acc.peakConcurrency = max(acc.peakConcurrency, len(acc.activeForeground)+len(acc.activeDelegated))
	acc.lastGrantAt = now
	p.runAccounts[req.RunID] = key
	if len(acc.activeDelegated) < acc.delegatedLimit && acc.paceInterval == 0 {
		if next, ok := acc.peekHeadWaiterLocked(); ok {
			wakeThread = next.threadID
		}
	}
	p.mu.Unlock()

	p.wake(wakeThread)
	return nil
}

func (p *delegationPacer) RecordPressure(instanceID domain.ProviderInstanceID, sig pressureSignal, now time.Time) *pacerDeferError {
	if p == nil {
		return nil
	}
	key := p.accountKey(instanceID)
	p.mu.Lock()
	acc := p.accountLocked(key)
	err := p.recordPressureLocked(acc, sig, now, nil)
	p.mu.Unlock()
	return err
}

func (p *delegationPacer) DeferAfterStartPressure(
	instanceID domain.ProviderInstanceID,
	req delegatedLaunchRequest,
	sig pressureSignal,
	cause error,
	now time.Time,
) *pacerDeferError {
	if p == nil {
		return nil
	}
	key := p.accountKey(instanceID)
	p.mu.Lock()
	acc := p.accountLocked(key)
	deferErr := p.recordPressureLocked(acc, sig, now, cause)
	delete(acc.activeDelegated, req.RunID)
	delete(p.runAccounts, req.RunID)
	p.enqueueWaiterLocked(acc, req)
	p.mu.Unlock()
	return deferErr
}

func (p *delegationPacer) recordPressureLocked(acc *accountPacerState, sig pressureSignal, now time.Time, cause error) *pacerDeferError {
	observed := max(acc.peakConcurrency, len(acc.activeForeground)+len(acc.activeDelegated))
	target := max(1, observed-2)
	if target >= acc.delegatedLimit {
		target = max(1, acc.delegatedLimit-1)
	}
	acc.delegatedLimit = target
	acc.peakConcurrency = len(acc.activeForeground) + len(acc.activeDelegated)
	acc.cleanSuccesses = 0
	acc.consecutivePressure++
	acc.paceInterval = p.cfg.RecoveringPaceInterval

	shift := min(acc.consecutivePressure-1, 6)
	backoff := min(p.cfg.MaxBackoff, p.cfg.InitialBackoff<<shift)
	holdUntil := now.Add(backoff)
	if sig.RetryAt != nil && sig.RetryAt.After(now) {
		holdUntil = *sig.RetryAt
	}
	if holdUntil.After(acc.holdUntil) {
		acc.holdUntil = holdUntil
	}
	if sig.Kind == pressureKindUsageLimit {
		acc.state = pacerStateQuotaHold
	} else if acc.state != pacerStateQuotaHold {
		acc.state = pacerStateRecovering
	}

	reason := pacerReasonBackoff
	if acc.state == pacerStateQuotaHold {
		reason = pacerReasonQuotaHold
	}
	delay := max(0, acc.holdUntil.Sub(now))
	return &pacerDeferError{
		Reason:         reason,
		State:          acc.state,
		AccountKey:     acc.key,
		Delay:          delay,
		RetryAt:        acc.holdUntil,
		DelegatedLimit: acc.delegatedLimit,
		Cause:          cause,
	}
}

func (p *delegationPacer) RecordRunCompleted(instanceID domain.ProviderInstanceID, runID domain.RunID, clean bool, now time.Time) {
	if p == nil {
		return
	}
	var wakeThread domain.ThreadID
	p.mu.Lock()
	key := p.runAccounts[runID]
	if key == "" && instanceID != "" {
		key = p.accountKey(instanceID)
	}
	if key == "" {
		p.mu.Unlock()
		return
	}
	acc := p.accountLocked(key)
	p.releaseRunLocked(acc, runID)
	if clean && !now.Before(acc.holdUntil) {
		acc.consecutivePressure = 0
		if acc.state == pacerStateQuotaHold {
			acc.state = pacerStateRecovering
		}
		if acc.state == pacerStateRecovering {
			acc.cleanSuccesses++
			if acc.cleanSuccesses >= p.cfg.SuccessesPerRampStep {
				acc.cleanSuccesses = 0
				if acc.delegatedLimit < acc.maxDelegatedLimit {
					acc.delegatedLimit++
				}
				if acc.delegatedLimit >= acc.maxDelegatedLimit {
					acc.state = pacerStateSteady
					acc.paceInterval = 0
				}
			}
		}
	}
	wakeThread = p.nextWakeableWaiterLocked(acc, now)
	p.mu.Unlock()

	p.wake(wakeThread)
}

func (p *delegationPacer) ReleaseRun(runID domain.RunID) {
	if p == nil || runID == "" {
		return
	}
	var wakeThread domain.ThreadID
	now := time.Now().UTC()
	p.mu.Lock()
	key := p.runAccounts[runID]
	if key != "" {
		if acc, ok := p.accounts[key]; ok {
			p.releaseRunLocked(acc, runID)
			wakeThread = p.nextWakeableWaiterLocked(acc, now)
		}
	}
	p.mu.Unlock()

	p.wake(wakeThread)
}

func (p *delegationPacer) ReleaseThread(threadID domain.ThreadID) {
	if p == nil || threadID == "" {
		return
	}
	var wakeThreads []domain.ThreadID
	now := time.Now().UTC()
	p.mu.Lock()
	for _, acc := range p.accounts {
		changed := false
		for runID, active := range acc.activeDelegated {
			if active.threadID == threadID {
				delete(acc.activeDelegated, runID)
				delete(p.runAccounts, runID)
				changed = true
			}
		}
		for runID := range acc.waiterIndex {
			parent := acc.waiterIndex[runID]
			waiters := acc.waitersByParent[parent]
			for _, w := range waiters {
				if w.runID == runID && w.threadID == threadID {
					p.removeWaiterLocked(acc, runID)
					changed = true
					break
				}
			}
		}
		if changed {
			if next := p.nextWakeableWaiterLocked(acc, now); next != "" {
				wakeThreads = append(wakeThreads, next)
			}
		}
	}
	p.mu.Unlock()

	for _, tid := range wakeThreads {
		p.wake(tid)
	}
}

func (p *delegationPacer) RemoveWaiter(runID domain.RunID) {
	if p == nil || runID == "" {
		return
	}
	var wakeThread domain.ThreadID
	now := time.Now().UTC()
	p.mu.Lock()
	for _, acc := range p.accounts {
		if _, ok := acc.waiterIndex[runID]; ok {
			p.removeWaiterLocked(acc, runID)
			wakeThread = p.nextWakeableWaiterLocked(acc, now)
			break
		}
	}
	p.mu.Unlock()

	p.wake(wakeThread)
}

func (p *delegationPacer) Snapshot(instanceID domain.ProviderInstanceID) accountPacerSnapshot {
	if p == nil {
		return accountPacerSnapshot{}
	}
	key := p.accountKey(instanceID)
	p.mu.Lock()
	defer p.mu.Unlock()
	acc, ok := p.accounts[key]
	if !ok {
		return accountPacerSnapshot{
			AccountKey:     key,
			State:          pacerStateSteady,
			DelegatedLimit: p.cfg.MaxDelegatedLimit,
		}
	}
	return accountPacerSnapshot{
		AccountKey:       acc.key,
		State:            acc.state,
		DelegatedLimit:   acc.delegatedLimit,
		ActiveDelegated:  len(acc.activeDelegated),
		ActiveForeground: len(acc.activeForeground),
		QueuedWaiters:    len(acc.waiterIndex),
		HoldUntil:        acc.holdUntil,
		PaceInterval:     acc.paceInterval,
	}
}

func (p *delegationPacer) releaseRunLocked(acc *accountPacerState, runID domain.RunID) {
	delete(acc.activeForeground, runID)
	delete(acc.activeDelegated, runID)
	delete(p.runAccounts, runID)
	p.removeWaiterLocked(acc, runID)
}

func (p *delegationPacer) enqueueWaiterLocked(acc *accountPacerState, req delegatedLaunchRequest) {
	if _, exists := acc.waiterIndex[req.RunID]; exists {
		return
	}
	parent := cmp.Or(req.ParentThreadID, req.ThreadID)
	if len(acc.waitersByParent[parent]) == 0 {
		acc.parentOrder = append(acc.parentOrder, parent)
	}
	acc.waitersByParent[parent] = append(acc.waitersByParent[parent], delegatedWaiter{
		runID:          req.RunID,
		threadID:       req.ThreadID,
		parentThreadID: parent,
	})
	acc.waiterIndex[req.RunID] = parent
}

func (acc *accountPacerState) peekHeadWaiterLocked() (delegatedWaiter, bool) {
	for len(acc.parentOrder) > 0 {
		parent := acc.parentOrder[0]
		waiters := acc.waitersByParent[parent]
		if len(waiters) == 0 {
			acc.parentOrder = acc.parentOrder[1:]
			delete(acc.waitersByParent, parent)
			continue
		}
		return waiters[0], true
	}
	return delegatedWaiter{}, false
}

func (p *delegationPacer) popHeadWaiterLocked(acc *accountPacerState) {
	if len(acc.parentOrder) == 0 {
		return
	}
	parent := acc.parentOrder[0]
	waiters := acc.waitersByParent[parent]
	if len(waiters) == 0 {
		acc.parentOrder = acc.parentOrder[1:]
		delete(acc.waitersByParent, parent)
		return
	}
	head := waiters[0]
	delete(acc.waiterIndex, head.runID)
	remaining := waiters[1:]
	acc.parentOrder = acc.parentOrder[1:]
	if len(remaining) == 0 {
		delete(acc.waitersByParent, parent)
		return
	}
	acc.waitersByParent[parent] = remaining
	acc.parentOrder = append(acc.parentOrder, parent)
}

func (p *delegationPacer) removeWaiterLocked(acc *accountPacerState, runID domain.RunID) {
	parent, ok := acc.waiterIndex[runID]
	if !ok {
		return
	}
	delete(acc.waiterIndex, runID)
	waiters := slices.DeleteFunc(acc.waitersByParent[parent], func(w delegatedWaiter) bool {
		return w.runID == runID
	})
	if len(waiters) > 0 {
		acc.waitersByParent[parent] = waiters
		return
	}
	delete(acc.waitersByParent, parent)
	acc.parentOrder = slices.DeleteFunc(acc.parentOrder, func(id domain.ThreadID) bool {
		return id == parent
	})
}

func (p *delegationPacer) nextWakeableWaiterLocked(acc *accountPacerState, now time.Time) domain.ThreadID {
	if len(acc.activeDelegated) >= acc.delegatedLimit {
		return ""
	}
	if now.Before(acc.holdUntil) {
		return ""
	}
	if acc.state == pacerStateRecovering && acc.paceInterval > 0 && !acc.lastGrantAt.IsZero() && now.Before(acc.lastGrantAt.Add(acc.paceInterval)) {
		return ""
	}
	head, ok := acc.peekHeadWaiterLocked()
	if !ok {
		return ""
	}
	return head.threadID
}

func (p *delegationPacer) wake(threadID domain.ThreadID) {
	if threadID != "" && p.onWakeThread != nil {
		p.onWakeThread(threadID)
	}
}

var (
	retryAfterSecondsPattern = regexp.MustCompile(`(?i)\bretry[-_ ]after\s*[:= ]\s*(\d+(?:\.\d+)?)\s*(ms|s|sec|secs|seconds|m|min|mins|minutes)?\b`)
	retryAfterDatePattern    = regexp.MustCompile(`(?i)\bretry[-_ ]after\s*[:=]\s*([^\r\n;)]+)`)
	resetAfterPattern        = regexp.MustCompile(`(?i)\breset after\s+(?:(\d+)h\s*)?(?:(\d+)m\s*)?(?:(\d+)s)?`)
)

func classifyProviderError(err error, now time.Time) (pressureSignal, bool) {
	if err == nil || provider.IsContextOverflowError(err) || errors.Is(err, provider.ErrRequiresSignIn) {
		return pressureSignal{}, false
	}
	var adapterErr *provider.AdapterError
	if errors.As(err, &adapterErr) {
		failure := adapterErr.ToProviderFailure()
		return classifyProviderFailure(&failure, now)
	}
	return classifyPressureText("", "", err.Error(), nil, now)
}

func classifyProviderFailure(failure *domain.ProviderFailure, now time.Time) (pressureSignal, bool) {
	if failure == nil || provider.IsContextOverflowFailure(failure) {
		return pressureSignal{}, false
	}
	return classifyPressureText(failure.Class, failure.Code, failure.Message, failure.ResetAt, now)
}

func classifyPressureText(class domain.ProviderFailureClass, code, message string, resetAt *time.Time, now time.Time) (pressureSignal, bool) {
	if class == domain.FailureClassPermissionError {
		return pressureSignal{}, false
	}
	codeLower := strings.ToLower(strings.TrimSpace(code))
	msgLower := strings.ToLower(message)
	if provider.ContainsAny(msgLower, "authentication_error", "invalid api key", "invalid_api_key", "unauthorized", "not logged in") {
		return pressureSignal{}, false
	}

	retryAt := extractRetryAt(resetAt, message, now)

	if class == domain.FailureClassUsageLimit || isUsageLimitCode(codeLower) || isUsageLimitText(msgLower) {
		return pressureSignal{Kind: pressureKindUsageLimit, Code: cmp.Or(code, "usage_limit"), RetryAt: retryAt}, true
	}
	if isOverloadCode(codeLower) || isOverloadText(msgLower) {
		return pressureSignal{Kind: pressureKindOverloaded, Code: cmp.Or(code, "api_error_529"), RetryAt: retryAt}, true
	}
	if isRateLimitCode(codeLower) || isRateLimitText(msgLower) {
		return pressureSignal{Kind: pressureKindRateLimit, Code: cmp.Or(code, "api_error_429"), RetryAt: retryAt}, true
	}
	return pressureSignal{}, false
}

func isUsageLimitCode(code string) bool {
	switch code {
	case "usage_limit", "usagelimitexceeded", "usage_limit_exceeded", "quota_exceeded", "insufficient_quota":
		return true
	default:
		return false
	}
}

func isUsageLimitText(lower string) bool {
	return provider.ContainsAny(lower, "usage limit", "usage_limit", "quota exceeded", "insufficient_quota", "hit your limit")
}

func isOverloadCode(code string) bool {
	switch code {
	case "529", "api_error_529", "overloaded", "overloaded_error", "server_overloaded", "serveroverloaded":
		return true
	default:
		return false
	}
}

func isOverloadText(lower string) bool {
	return provider.ContainsAny(lower, "529", "overloaded", "server_overloaded", "serveroverloaded")
}

func isRateLimitCode(code string) bool {
	switch code {
	case "429", "api_error_429", "rate_limit", "rate_limit_error", "ratelimitexceeded", "rate_limit_exceeded", "too_many_requests":
		return true
	default:
		return false
	}
}

func isRateLimitText(lower string) bool {
	return provider.ContainsAny(lower, "429", "rate limit", "rate_limit", "too many requests")
}

func extractRetryAt(resetAt *time.Time, message string, now time.Time) *time.Time {
	if resetAt != nil && resetAt.After(now) {
		t := resetAt.UTC()
		return &t
	}
	if m := retryAfterSecondsPattern.FindStringSubmatch(message); len(m) > 0 {
		if val, err := strconv.ParseFloat(m[1], 64); err == nil && val > 0 {
			unit := strings.ToLower(m[2])
			var d time.Duration
			switch unit {
			case "ms":
				d = time.Duration(val * float64(time.Millisecond))
			case "m", "min", "mins", "minutes":
				d = time.Duration(val * float64(time.Minute))
			default:
				d = time.Duration(val * float64(time.Second))
			}
			if d > 0 {
				t := now.UTC().Add(d)
				return &t
			}
		}
	}
	if m := retryAfterDatePattern.FindStringSubmatch(message); len(m) > 1 {
		candidate := strings.TrimSpace(strings.Trim(m[1], `"'`))
		for _, layout := range []string{time.RFC3339Nano, time.RFC3339, http.TimeFormat, time.RFC1123Z, time.RFC1123} {
			if parsed, err := time.Parse(layout, candidate); err == nil && parsed.After(now) {
				t := parsed.UTC()
				return &t
			}
		}
	}
	if m := resetAfterPattern.FindStringSubmatch(message); len(m) > 0 {
		multipliers := [3]int64{3600, 60, 1}
		var secs int64
		for i, mult := range multipliers {
			if m[i+1] == "" {
				continue
			}
			if v, err := strconv.ParseInt(m[i+1], 10, 64); err == nil {
				secs += v * mult
			}
		}
		if secs > 0 {
			t := now.UTC().Add(time.Duration(secs) * time.Second)
			return &t
		}
	}
	return nil
}
