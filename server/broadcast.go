package server

import (
	"encoding/json"
	"fmt"
	"net/http"
	"sync"

	"github.com/jaykwok/artex/db"
)

// StreamEventKind discriminates typed live SSE frames delivered by Broadcaster.
type StreamEventKind uint8

const (
	StreamActivity StreamEventKind = iota
	StreamDelta
	StreamStatus
)

// StreamDeltaPayload is the JSON wire body for transient `event: delta` SSE frames.
type StreamDeltaPayload struct {
	Worker   string `json:"worker,omitempty"`
	Kind     string `json:"kind"`
	Delta    string `json:"delta"`
	IntentID *int64 `json:"intent_id,omitempty"`
	MainSeg  *int   `json:"main_seg,omitempty"`
}

// StreamEvent is a typed pub/sub item fanned out by Broadcaster.
type StreamEvent struct {
	Kind     StreamEventKind
	Activity db.Activity
	Delta    StreamDeltaPayload
	Running  bool
}

func writeDeltaSSE(w http.ResponseWriter, flusher http.Flusher, d StreamDeltaPayload) {
	if d.Delta == "" {
		return
	}
	b, err := json.Marshal(d)
	if err != nil {
		return
	}
	fmt.Fprintf(w, "event: delta\ndata: %s\n\n", b)
	flusher.Flush()
}

type subscriber struct {
	ch     chan StreamEvent
	closed bool
}

// Broadcaster is a per-stream in-process pub/sub for live activity, status, and
// transient token delta events. Persisted activities and status transitions are
// never silently skipped: if a slow subscriber's buffer fills up, that
// subscriber is evicted and closed so EventSource reconnects with its last
// delivered Last-Event-ID and replays the exact gap from SQLite.
type Broadcaster struct {
	mu   sync.Mutex
	subs map[string]map[*subscriber]struct{}
}

func NewBroadcaster() *Broadcaster {
	return &Broadcaster{subs: map[string]map[*subscriber]struct{}{}}
}

func (b *Broadcaster) evictLocked(key string, sub *subscriber) {
	if m := b.subs[key]; m != nil {
		delete(m, sub)
		if len(m) == 0 {
			delete(b.subs, key)
		}
	}
	if !sub.closed {
		sub.closed = true
		close(sub.ch)
	}
}

// Subscribe returns a buffered channel of StreamEvents for key plus an
// unsubscribe func the caller must invoke (defer) to release it.
func (b *Broadcaster) Subscribe(key string) (<-chan StreamEvent, func()) {
	sub := &subscriber{ch: make(chan StreamEvent, 256)}
	b.mu.Lock()
	if b.subs[key] == nil {
		b.subs[key] = map[*subscriber]struct{}{}
	}
	b.subs[key][sub] = struct{}{}
	b.mu.Unlock()

	return sub.ch, func() {
		b.mu.Lock()
		b.evictLocked(key, sub)
		b.mu.Unlock()
	}
}

// SubscriberCount reports the active subscriber count for key.
func (b *Broadcaster) SubscriberCount(key string) int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return len(b.subs[key])
}

func (b *Broadcaster) publishReliable(key string, ev StreamEvent) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for sub := range b.subs[key] {
		select {
		case sub.ch <- ev:
		default:
			// Slow consumer cannot keep up with persisted events: close its
			// stream instead of silently dropping an item and later advancing
			// Last-Event-ID past the gap. Native EventSource reconnects from
			// its last acknowledged cursor and replays gap-free from SQLite.
			b.evictLocked(key, sub)
		}
	}
}

// Publish fans a persisted activity out to all subscribers of key.
func (b *Broadcaster) Publish(key string, a db.Activity) {
	b.publishReliable(key, StreamEvent{Kind: StreamActivity, Activity: a})
}

// PublishStatus fans a conversation running-state transition out to subscribers.
func (b *Broadcaster) PublishStatus(key string, running bool) {
	b.publishReliable(key, StreamEvent{Kind: StreamStatus, Running: running})
}

// PublishDelta fans a non-persisted live token delta out to subscribers only
// when their buffer has >50% headroom, so high-frequency chunks never push
// subscribers into overflow eviction or crowd out persisted activity frames.
func (b *Broadcaster) PublishDelta(key string, d StreamDeltaPayload) {
	if d.Delta == "" {
		return
	}
	ev := StreamEvent{Kind: StreamDelta, Delta: d}
	b.mu.Lock()
	defer b.mu.Unlock()
	for sub := range b.subs[key] {
		if len(sub.ch) >= cap(sub.ch)/2 {
			continue
		}
		select {
		case sub.ch <- ev:
		default:
		}
	}
}
