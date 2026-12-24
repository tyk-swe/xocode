package provider

import (
	"strings"
	"sync"
	"time"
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
	text      strings.Builder
	unflushed strings.Builder
	dirty     bool
	completed bool
}

type TextDeltaCoalescer struct {
	interval time.Duration
	emit     func(TextDeltaUpdate)

	emitMu    sync.Mutex
	mu        sync.Mutex
	buffers   map[textBufferKey]*bufferedText
	timer     *time.Timer
	scheduled bool
	closed    bool
}

func NewTextDeltaCoalescer(interval time.Duration, emit func(TextDeltaUpdate)) *TextDeltaCoalescer {
	if interval <= 0 {
		interval = 50 * time.Millisecond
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
	buf.text.WriteString(delta)
	buf.unflushed.WriteString(delta)
	buf.dirty = true
	buf.completed = false
	if !c.scheduled {
		c.scheduled = true
		c.timer = time.AfterFunc(c.interval, c.flushDirty)
	}
}

func (c *TextDeltaCoalescer) flush(clearScheduled, complete bool, match func(textBufferKey, *bufferedText) bool) {
	c.emitMu.Lock()
	defer c.emitMu.Unlock()
	c.mu.Lock()
	if clearScheduled {
		c.scheduled = false
	}
	if c.closed {
		c.mu.Unlock()
		return
	}
	var updates []TextDeltaUpdate
	for key, buf := range c.buffers {
		if !match(key, buf) {
			continue
		}
		var text string
		if complete {
			text = buf.text.String()
		}
		updates = append(updates, TextDeltaUpdate{
			TurnID:    buf.turnID,
			ItemID:    buf.itemID,
			Kind:      buf.kind,
			Text:      text,
			Delta:     buf.unflushed.String(),
			Completed: complete,
		})
		if complete {
			delete(c.buffers, key)
		} else {
			buf.unflushed.Reset()
			buf.dirty = false
		}
	}
	c.mu.Unlock()

	for _, u := range updates {
		c.emit(u)
	}
}

func (c *TextDeltaCoalescer) Text(turnID, itemID, kind string) string {
	c.mu.Lock()
	defer c.mu.Unlock()
	buf := c.buffers[textBufferKey{turnID: turnID, itemID: itemID, kind: kind}]
	if buf == nil {
		return ""
	}
	return buf.text.String()
}

func (c *TextDeltaCoalescer) flushDirty() {
	c.flush(true, false, func(_ textBufferKey, buf *bufferedText) bool { return buf.dirty })
}

func (c *TextDeltaCoalescer) FlushPending(turnID string) {
	c.flush(false, false, func(key textBufferKey, buf *bufferedText) bool { return key.turnID == turnID && buf.dirty })
}

func (c *TextDeltaCoalescer) FlushTurn(turnID string) {
	c.emitMu.Lock()
	defer c.emitMu.Unlock()
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return
	}
	var updates []TextDeltaUpdate
	for key, buf := range c.buffers {
		if key.turnID != turnID {
			continue
		}
		if !buf.completed || buf.dirty {
			updates = append(updates, TextDeltaUpdate{
				TurnID:    buf.turnID,
				ItemID:    buf.itemID,
				Kind:      buf.kind,
				Text:      buf.text.String(),
				Delta:     buf.unflushed.String(),
				Completed: true,
			})
		}
		delete(c.buffers, key)
	}
	c.mu.Unlock()

	for _, u := range updates {
		c.emit(u)
	}
}

func (c *TextDeltaCoalescer) Complete(turnID, itemID, kind, finalText string, emitEmpty bool) string {
	c.emitMu.Lock()
	defer c.emitMu.Unlock()
	c.mu.Lock()
	key := textBufferKey{turnID: turnID, itemID: itemID, kind: kind}
	buf := c.buffers[key]
	if buf != nil && buf.completed && !buf.dirty && finalText == "" {
		text := buf.text.String()
		c.mu.Unlock()
		return text
	}

	text := finalText
	var delta string
	if buf != nil {
		if text == "" {
			text = buf.text.String()
		} else {
			buf.text.Reset()
			buf.text.WriteString(text)
		}
		delta = buf.unflushed.String()
		buf.unflushed.Reset()
		buf.dirty = false
		buf.completed = true
	} else if finalText != "" {
		delta = finalText
		if !c.closed {
			b := &bufferedText{turnID: turnID, itemID: itemID, kind: kind, completed: true}
			b.text.WriteString(finalText)
			c.buffers[key] = b
		}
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

func (c *TextDeltaCoalescer) Replace(turnID, itemID, kind, fullText string) {
	c.emitMu.Lock()
	defer c.emitMu.Unlock()
	c.mu.Lock()
	closed := c.closed
	if !closed {
		key := textBufferKey{turnID: turnID, itemID: itemID, kind: kind}
		buf, ok := c.buffers[key]
		if !ok {
			buf = &bufferedText{turnID: turnID, itemID: itemID, kind: kind}
			c.buffers[key] = buf
		}
		buf.text.Reset()
		buf.text.WriteString(fullText)
		buf.unflushed.Reset()
		buf.dirty = false
		buf.completed = true
	}
	c.mu.Unlock()
	if closed {
		return
	}
	c.emit(TextDeltaUpdate{
		TurnID:    turnID,
		ItemID:    itemID,
		Kind:      kind,
		Text:      fullText,
		Completed: true,
	})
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
