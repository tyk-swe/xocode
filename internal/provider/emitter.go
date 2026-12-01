package provider

import (
	"sync"
	"time"

	"github.com/tyk-swe/xocode/internal/domain"
)

type EventEmitter struct {
	driver    domain.ProviderDriverKind
	sessionID domain.ProviderSessionID
	events    chan ProviderEvent
	stopCh    chan struct{}
	stopOnce  sync.Once
	mu        sync.RWMutex
	closed    bool
}

func NewEventEmitter(driver domain.ProviderDriverKind, sessionID domain.ProviderSessionID, bufSize int) *EventEmitter {
	if bufSize <= 0 {
		bufSize = 256
	}
	return &EventEmitter{
		driver:    driver,
		sessionID: sessionID,
		events:    make(chan ProviderEvent, bufSize),
		stopCh:    make(chan struct{}),
	}
}

func (e *EventEmitter) Channel() <-chan ProviderEvent {
	return e.events
}

func (e *EventEmitter) Emit(ev ProviderEvent) {
	if ev.Driver == "" {
		ev.Driver = e.driver
	}
	if ev.ProviderSessionID == "" {
		ev.ProviderSessionID = e.sessionID
	}
	if ev.Timestamp.IsZero() {
		ev.Timestamp = time.Now().UTC()
	}
	e.mu.RLock()
	defer e.mu.RUnlock()
	if e.closed {
		return
	}
	select {
	case e.events <- ev:
	case <-e.stopCh:
		select {
		case e.events <- ev:
		default:
		}
	}
}

func (e *EventEmitter) Stop() {
	e.stopOnce.Do(func() {
		close(e.stopCh)
	})
}

func (e *EventEmitter) Close() {
	e.Stop()
	e.mu.Lock()
	defer e.mu.Unlock()
	if !e.closed {
		e.closed = true
		close(e.events)
	}
}
