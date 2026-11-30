package acp

import (
	"sync"
	"time"
)

const (
	DefaultTextCoalesceInterval  = 50 * time.Millisecond
	SubagentTextCoalesceInterval = 400 * time.Millisecond
)

type TextDeltaUpdate struct {
	TurnID    string
	ItemID    string
	Kind      string
	Text      string
	Delta     string
	Completed bool
}

type textBufferKey struct {
	turnID string
	itemID string
	kind   string
}

type bufferedText struct {
	turnID    string
	itemID    string
	kind      string
	text      string
	unflushed string
	dirty     bool
}

type TextDeltaCoalescer struct {
	interval time.Duration
	emit     func(TextDeltaUpdate)

	mu        sync.Mutex
	buffers   map[textBufferKey]*bufferedText
	timer     *time.Timer
	scheduled bool
	closed    bool
}

func NewTextDeltaCoalescer(interval time.Duration, emit func(TextDeltaUpdate)) *TextDeltaCoalescer {
	if interval <= 0 {
		interval = DefaultTextCoalesceInterval
	}
	return &TextDeltaCoalescer{
		interval: interval,
		emit:     emit,
		buffers:  make(map[textBufferKey]*bufferedText),
	}
}

func (c *TextDeltaCoalescer) Append(turnID, itemID, kind, delta string) {
	if delta == "" {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return
	}
	key := textBufferKey{turnID: turnID, itemID: itemID, kind: kind}
	buf, ok := c.buffers[key]
	if !ok {
		buf = &bufferedText{turnID: turnID, itemID: itemID, kind: kind}
		c.buffers[key] = buf
	}
	buf.text += delta
	buf.unflushed += delta
	buf.dirty = true
	if !c.scheduled {
		c.scheduled = true
		c.timer = time.AfterFunc(c.interval, c.flushDirty)
	}
}

func (c *TextDeltaCoalescer) flushDirty() {
	c.mu.Lock()
	c.scheduled = false
	if c.closed {
		c.mu.Unlock()
		return
	}
	updates := make([]TextDeltaUpdate, 0, len(c.buffers))
	for _, buf := range c.buffers {
		if !buf.dirty {
			continue
		}
		updates = append(updates, TextDeltaUpdate{
			TurnID:    buf.turnID,
			ItemID:    buf.itemID,
			Kind:      buf.kind,
			Text:      buf.text,
			Delta:     buf.unflushed,
			Completed: false,
		})
		buf.unflushed = ""
		buf.dirty = false
	}
	c.mu.Unlock()

	for _, u := range updates {
		c.emit(u)
	}
}

func (c *TextDeltaCoalescer) FlushPending(turnID string) {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return
	}
	updates := make([]TextDeltaUpdate, 0)
	for key, buf := range c.buffers {
		if key.turnID != turnID || !buf.dirty {
			continue
		}
		updates = append(updates, TextDeltaUpdate{
			TurnID:    buf.turnID,
			ItemID:    buf.itemID,
			Kind:      buf.kind,
			Text:      buf.text,
			Delta:     buf.unflushed,
			Completed: false,
		})
		buf.unflushed = ""
		buf.dirty = false
	}
	c.mu.Unlock()

	for _, u := range updates {
		c.emit(u)
	}
}

func (c *TextDeltaCoalescer) Complete(turnID, itemID, kind, finalText string, emitEmpty bool) string {
	c.mu.Lock()
	key := textBufferKey{turnID: turnID, itemID: itemID, kind: kind}
	buf := c.buffers[key]
	delete(c.buffers, key)

	text := finalText
	var delta string
	if buf != nil {
		if text == "" {
			text = buf.text
		}
		delta = buf.unflushed
	} else if finalText != "" {
		delta = finalText
	}
	closed := c.closed
	c.mu.Unlock()

	if !closed && (emitEmpty || text != "") {
		c.emit(TextDeltaUpdate{
			TurnID:    turnID,
			ItemID:    itemID,
			Kind:      kind,
			Text:      text,
			Delta:     delta,
			Completed: true,
		})
	}
	return text
}

func (c *TextDeltaCoalescer) FlushTurn(turnID string) {
	c.mu.Lock()
	updates := make([]TextDeltaUpdate, 0)
	for key, buf := range c.buffers {
		if key.turnID != turnID {
			continue
		}
		updates = append(updates, TextDeltaUpdate{
			TurnID:    buf.turnID,
			ItemID:    buf.itemID,
			Kind:      buf.kind,
			Text:      buf.text,
			Delta:     buf.unflushed,
			Completed: true,
		})
		delete(c.buffers, key)
	}
	closed := c.closed
	c.mu.Unlock()

	if closed {
		return
	}
	for _, u := range updates {
		c.emit(u)
	}
}

func (c *TextDeltaCoalescer) Close() {
	c.mu.Lock()
	c.closed = true
	if c.timer != nil {
		c.timer.Stop()
		c.timer = nil
	}
	c.scheduled = false
	clear(c.buffers)
	c.mu.Unlock()
}
