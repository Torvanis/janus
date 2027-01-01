package voice

import (
	"bytes"
	"context"
	"slices"
	"sync"
	"time"
)

// Outbox holds what is on its way to the caller. Providers produce speech
// faster than it plays (Realtime is about 12 s ahead); Outbox hands it out at
// playing speed, at most lead ahead, so ending a call ends the speech. Events
// that do not belong to the speech overtake it. Text that is still being
// checked waits in its place (Gate), and everything but speech waits behind it.
type Outbox struct {
	mu       sync.Mutex
	urgent   []queued
	line     []queued
	size     int
	lead     time.Duration
	playhead time.Time // when everything handed out so far has been played
	changed  chan struct{}
	closed   bool
}

type queued struct {
	raw    []byte
	audio  time.Duration
	gate   *Gate
	passes bool
	begins bool
}

func (q queued) held() bool { return q.gate != nil && !q.gate.open }

// Gate holds events back until Outbox.Open. The zero value is shut.
type Gate struct{ open bool }

// maxQueued bounds what is held for one caller. Past it Janus stops reading
// from the provider, and from a caller that sends faster than it listens,
// until the caller has caught up.
const maxQueued = 32 << 20

// NewOutbox returns an outbox that delivers speech at most lead ahead.
func NewOutbox(lead time.Duration) *Outbox {
	return &Outbox{lead: lead, changed: make(chan struct{})}
}

func (o *Outbox) signal() {
	close(o.changed)
	o.changed = make(chan struct{})
}

// Push queues an event; it waits while too much is queued.
func (o *Outbox) Push(ctx context.Context, ev Event) {
	if len(ev.Raw) == 0 {
		return
	}
	o.mu.Lock()
	for o.size >= maxQueued && !o.closed {
		wait := o.changed
		o.mu.Unlock()
		select {
		case <-ctx.Done():
			return
		case <-wait:
		}
		o.mu.Lock()
	}
	defer o.mu.Unlock()
	if o.closed {
		return
	}
	if ev.Ordered {
		o.line = append(o.line, queued{raw: ev.Raw, audio: time.Duration(ev.AudioMs * float64(time.Millisecond)), gate: ev.Gate, passes: ev.Passes, begins: ev.Begins})
	} else {
		o.urgent = append(o.urgent, queued{raw: ev.Raw, gate: ev.Gate})
	}
	o.size += len(ev.Raw)
	o.signal()
}

// Open lets held events go.
func (o *Outbox) Open(gates ...*Gate) {
	if len(gates) == 0 {
		return
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	for _, g := range gates {
		g.open = true
	}
	o.signal()
}

// Rewrite changes what is in line behind the speech, held or not. An event f
// changes goes out, one for which it returns nil is dropped.
func (o *Outbox) Rewrite(f func(raw []byte) []byte) {
	o.mu.Lock()
	defer o.mu.Unlock()
	var kept []queued
	for _, q := range o.line {
		raw := f(q.raw)
		o.size += len(raw) - len(q.raw)
		if raw == nil {
			continue
		}
		if !bytes.Equal(raw, q.raw) {
			q.raw, q.gate = raw, nil
		}
		kept = append(kept, q)
	}
	o.line = kept
	o.signal()
}

// DropSpeech forgets speech not yet delivered and reports how much there was.
func (o *Outbox) DropSpeech() time.Duration {
	o.mu.Lock()
	defer o.mu.Unlock()
	var dropped time.Duration
	var kept []queued
	for _, q := range o.line {
		if q.audio > 0 {
			dropped += q.audio
			o.size -= len(q.raw)
			continue
		}
		kept = append(kept, q)
	}
	o.line = kept
	o.playhead = time.Time{} // the client drops what it had buffered too
	o.signal()
	return dropped
}

// Cut drops everything queued and delivers only last from here on.
func (o *Outbox) Cut(last ...[]byte) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.line, o.size = nil, 0
	o.urgent = nil
	for _, raw := range last {
		o.urgent = append(o.urgent, queued{raw: raw})
	}
	o.closed = true
	o.signal()
}

// Close takes nothing more; what is queued still goes out.
func (o *Outbox) Close() {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.closed = true
	o.signal()
}

// Next is the next event to send, waiting until it is due. ok is false when
// ctx ended, or the outbox is closed and empty.
func (o *Outbox) Next(ctx context.Context) (raw []byte, ok bool) {
	for {
		raw, wait, due, state := o.take()
		switch state {
		case taken:
			return raw, true
		case drained:
			return nil, false
		}
		timer := time.NewTimer(due)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, false
		case <-wait:
		case <-timer.C:
		}
		timer.Stop()
	}
}

type takeState int

const (
	taken takeState = iota
	drained
	waiting
)

func (o *Outbox) take() (raw []byte, wait <-chan struct{}, due time.Duration, state takeState) {
	o.mu.Lock()
	defer o.mu.Unlock()
	for i, q := range o.urgent {
		if q.held() {
			continue
		}
		o.urgent = slices.Delete(o.urgent, i, i+1)
		o.size = max(0, o.size-len(q.raw)) // Cut's last events were never counted
		o.signal()
		return q.raw, nil, 0, taken
	}
	at := o.next()
	if at < 0 {
		if o.closed && len(o.line)+len(o.urgent) == 0 {
			return nil, nil, 0, drained
		}
		return nil, o.changed, time.Hour, waiting
	}
	q, now := o.line[at], time.Now()
	if o.playhead.Before(now) {
		o.playhead = now
	}
	if early := o.playhead.Sub(now) - o.lead; q.audio > 0 && early > 0 {
		return nil, o.changed, early, waiting
	}
	if at == 0 {
		o.line = o.line[1:]
	} else {
		o.line = slices.Delete(o.line, at, at+1)
	}
	o.size -= len(q.raw)
	o.playhead = o.playhead.Add(q.audio)
	o.signal()
	return q.raw, nil, 0, taken
}

// next is the position in line of what goes out next, -1 for nothing. Behind
// held text only what may pass it moves, and not beyond the answer it is in.
func (o *Outbox) next() int {
	behind := false
	for i, q := range o.line {
		switch {
		case q.held():
			behind = true
		case !behind, q.passes:
			return i
		case q.begins:
			return -1
		}
	}
	return -1
}
