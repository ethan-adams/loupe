package trace

import (
	"sync"
	"time"
)

// DefaultRetain is how long a finished run's stream stays in the hub, so a
// viewer that connects just after the run ends still gets the full replay.
// After that the run is read from the store instead.
const DefaultRetain = 2 * time.Minute

// Hub routes events to a per-run Stream, so a server can host many runs at once
// and a watcher can subscribe to just the run it cares about. Each run gets its
// own Stream (history + live fan-out); the Hub is only the lookup in front.
//
// The hub is bounded by the runs this process is working on: a stream is
// dropped Retain after its run ends, and a stream a viewer opened for a run
// this process never ran is dropped when the last viewer leaves.
type Hub struct {
	Retain time.Duration // how long to keep a finished run's stream

	mu      sync.Mutex
	streams map[string]*entry
}

type entry struct {
	s     *Stream
	owned bool // a publisher (an agent in this process) holds this stream
	subs  int
}

// NewHub returns an empty hub that keeps finished streams for DefaultRetain.
func NewHub() *Hub { return &Hub{Retain: DefaultRetain, streams: map[string]*entry{}} }

// Stream returns the Stream for a run, creating it on first use. Hand this to an
// agent as its stream so its steps land on the right run's channel.
func (h *Hub) Stream(runID string) *Stream {
	h.mu.Lock()
	defer h.mu.Unlock()
	e := h.get(runID)
	e.owned = true
	return e.s
}

// Live reports whether this process has a stream for the run, meaning it is
// running the run now or finished it within Retain.
func (h *Hub) Live(runID string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	_, ok := h.streams[runID]
	return ok
}

// Subscribe watches one run: it replays that run's history, then delivers new
// events live. The cancel func closes the subscription.
func (h *Hub) Subscribe(runID string) (<-chan Event, func()) {
	h.mu.Lock()
	e := h.get(runID)
	e.subs++
	h.mu.Unlock()

	ch, cancel := e.s.Subscribe()
	var once sync.Once
	return ch, func() {
		once.Do(func() {
			cancel()
			h.mu.Lock()
			defer h.mu.Unlock()
			e.subs--
			if e.subs == 0 && !e.owned && h.streams[runID] == e {
				delete(h.streams, runID)
			}
		})
	}
}

// Publish routes an event to its run's Stream. When a run ends (whether the
// event comes through here or straight from an agent holding the Stream), its
// stream is scheduled for removal after Retain.
func (h *Hub) Publish(e Event) { h.Stream(e.RunID).Publish(e) }

// Len is the number of streams the hub holds.
func (h *Hub) Len() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.streams)
}

func (h *Hub) get(runID string) *entry {
	e := h.streams[runID]
	if e == nil {
		e = &entry{s: New()}
		e.s.onEnd = func() { h.evictLater(runID, e.s) }
		h.streams[runID] = e
	}
	return e
}

// evictLater drops the run's stream after Retain, unless it was replaced by a
// newer stream for the same run in the meantime.
func (h *Hub) evictLater(runID string, s *Stream) {
	time.AfterFunc(h.Retain, func() {
		h.mu.Lock()
		defer h.mu.Unlock()
		if e := h.streams[runID]; e != nil && e.s == s {
			delete(h.streams, runID)
		}
	})
}
