package daemon

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"sync"
	"time"
)

const (
	EventHistoryMaxLen = 500
)

// WSEventEnvelope is the canonical /ws/events JSON frame matching daemon-http-ws-v1 §3.1.
type WSEventEnvelope struct {
	ID      int64          `json:"id"`
	Seq     int64          `json:"seq"`
	Type    string         `json:"type"`
	Session string         `json:"session,omitempty"`
	Payload map[string]any `json:"payload"`
	At      string         `json:"at"`
}

type eventSubscriber struct {
	id      uint64
	ws      *WSConn
	sendCh  chan WSEventEnvelope
	lastSeq int64
	reset   bool
	mu      sync.Mutex
	closed  bool
}

// EventHub manages `/ws/events` subscribers, monotonic sequence numbers, a 500-event
// ring history for lossless `since_id` replay, and semantic `state.updated` dedup.
type EventHub struct {
	mu               sync.Mutex
	seq              int64
	history          []WSEventEnvelope
	nextSubID        uint64
	subs             map[uint64]*eventSubscriber
	lastStateDigest  string
	lastStateSentAt  time.Time
	throttleInterval time.Duration
}

// NewEventHub creates an EventHub with non-urgent state.updated throttling (default 2s).
func NewEventHub(throttle time.Duration) *EventHub {
	if throttle < 0 {
		throttle = 0
	}
	return &EventHub{
		history:          make([]WSEventEnvelope, 0, EventHistoryMaxLen),
		subs:             map[uint64]*eventSubscriber{},
		throttleInterval: throttle,
	}
}

// CurrentSeq returns the latest event sequence number.
func (h *EventHub) CurrentSeq() int64 {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.seq
}

// ClientCount returns the number of active `/ws/events` subscribers.
func (h *EventHub) ClientCount() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.subs)
}

// Broadcast appends an event to the ring buffer and delivers it asynchronously to all subscribers.
func (h *EventHub) Broadcast(eventType string, payload map[string]any, session string) WSEventEnvelope {
	if payload == nil {
		payload = map[string]any{}
	}
	h.mu.Lock()
	h.seq++
	ev := WSEventEnvelope{
		ID:      h.seq,
		Seq:     h.seq,
		Type:    eventType,
		Session: session,
		Payload: payload,
		At:      time.Now().UTC().Format(time.RFC3339),
	}
	if len(h.history) >= EventHistoryMaxLen {
		copy(h.history, h.history[1:])
		h.history[len(h.history)-1] = ev
	} else {
		h.history = append(h.history, ev)
	}
	subs := make([]*eventSubscriber, 0, len(h.subs))
	for _, s := range h.subs {
		subs = append(subs, s)
	}
	h.mu.Unlock()

	for _, s := range subs {
		s.mu.Lock()
		if !s.closed {
			select {
			case s.sendCh <- ev:
			default:
				// Slow consumer: drop oldest queued event to avoid blocking broadcaster.
				select {
				case <-s.sendCh:
				default:
				}
				select {
				case s.sendCh <- ev:
				default:
				}
			}
		}
		s.mu.Unlock()
	}
	return ev
}

// StateSnapshotDigest computes a deterministic SHA-256 semantic digest of a state snapshot
// EXCLUDING volatile `updated_at`, `server.uptime_sec`, and ticking quota/budget countdowns
// so idle polling/ticks produce ZERO redundant `state.updated` broadcasts!
func StateSnapshotDigest(snap map[string]any) string {
	stable := make(map[string]any, len(snap))
	for k, v := range snap {
		if k == "updated_at" {
			continue
		}
		if k == "server" {
			if srv, ok := v.(map[string]any); ok {
				srvCopy := make(map[string]any, len(srv))
				for sk, sv := range srv {
					if sk == "uptime_sec" {
						continue
					}
					srvCopy[sk] = sv
				}
				stable[k] = srvCopy
				continue
			}
		}
		if k == "cost" || k == "cost_today" {
			if cm, ok := v.(map[string]any); ok {
				stable[k] = stripVolatileCostFields(cm)
				continue
			}
		}
		stable[k] = v
	}
	// Go's encoding/json sorts map keys deterministically!
	raw, _ := json.Marshal(stable)
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

func stripVolatileCostFields(cm map[string]any) map[string]any {
	out := make(map[string]any, len(cm))
	for k, v := range cm {
		switch k {
		case "buckets":
			if raw, err := json.Marshal(v); err == nil {
				var list []map[string]any
				if json.Unmarshal(raw, &list) == nil {
					cleaned := make([]map[string]any, 0, len(list))
					for _, item := range list {
						cp := make(map[string]any, len(item))
						for bk, bv := range item {
							if bk == "reset_in_seconds" {
								continue
							}
							cp[bk] = bv
						}
						cleaned = append(cleaned, cp)
					}
					out[k] = cleaned
					continue
				}
			}
		case "quota":
			if raw, err := json.Marshal(v); err == nil {
				var qm map[string]any
				if json.Unmarshal(raw, &qm) == nil {
					if _, hasB := qm["buckets"]; hasB {
						qm = stripVolatileCostFields(qm)
					}
					out[k] = qm
					continue
				}
			}
		case "budget":
			if raw, err := json.Marshal(v); err == nil {
				var bm map[string]any
				if json.Unmarshal(raw, &bm) == nil {
					delete(bm, "time_used_ratio")
					out[k] = bm
					continue
				}
			}
		}
		out[k] = v
	}
	return out
}

// ThrottleInterval returns the configured non-urgent state.updated throttle duration.
func (h *EventHub) ThrottleInterval() time.Duration {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.throttleInterval
}

// NextStateBroadcastDelay returns how long a non-urgent state.updated broadcast must wait
// before the throttle window expires. Returns 0 when an immediate broadcast is allowed.
func (h *EventHub) NextStateBroadcastDelay(urgent bool) time.Duration {
	if urgent {
		return 0
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.throttleInterval <= 0 || h.lastStateSentAt.IsZero() {
		return 0
	}
	elapsed := time.Since(h.lastStateSentAt)
	if elapsed >= h.throttleInterval {
		return 0
	}
	return h.throttleInterval - elapsed
}

// CanBroadcastState reports whether a state.updated broadcast is currently outside the
// throttle window (always true for urgent broadcasts).
func (h *EventHub) CanBroadcastState(urgent bool) bool {
	return h.NextStateBroadcastDelay(urgent) == 0
}

// BroadcastStateUpdated computes the snapshot digest and broadcasts `state.updated`
// only when semantic state changed (when dedup=true) and respecting non-urgent throttle.
func (h *EventHub) BroadcastStateUpdated(snap map[string]any, urgent bool, reason string, dedup bool) bool {
	digest := StateSnapshotDigest(snap)
	now := time.Now()

	h.mu.Lock()
	if !urgent && h.throttleInterval > 0 && !h.lastStateSentAt.IsZero() && now.Sub(h.lastStateSentAt) < h.throttleInterval {
		h.mu.Unlock()
		return false
	}
	if dedup && digest == h.lastStateDigest {
		h.mu.Unlock()
		return false
	}
	h.lastStateDigest = digest
	h.lastStateSentAt = now
	h.mu.Unlock()

	payload := map[string]any{"state": snap}
	if reason != "" {
		payload["reason"] = reason
	}
	h.Broadcast("state.updated", payload, "")
	return true
}

// Subscribe atomically snapshots current seq and any replay events with seq > effectiveSince,
// registers the subscriber, and returns (sub, curSeq, replay, unsubscribe).
// When *sinceID > curSeq (e.g. daemon restarted and seq reset to 0), sub.lastSeq is reset to 0
// and sub.reset is set to true so subsequent new events are never silently dropped and the
// client is signaled to reset its cursor and perform a full sync.
func (h *EventHub) Subscribe(ws *WSConn, sinceID *int64) (*eventSubscriber, int64, []WSEventEnvelope, func()) {
	h.mu.Lock()
	curSeq := h.seq
	var replay []WSEventEnvelope
	lastSeq := int64(0)
	reset := false
	if sinceID != nil {
		if *sinceID > curSeq {
			reset = true
			lastSeq = 0
			for _, ev := range h.history {
				if ev.Seq > 0 {
					replay = append(replay, ev)
				}
			}
		} else {
			if *sinceID > 0 {
				lastSeq = *sinceID
			}
			for _, ev := range h.history {
				if ev.Seq > lastSeq {
					replay = append(replay, ev)
				}
			}
		}
	}
	h.nextSubID++
	sub := &eventSubscriber{
		id:      h.nextSubID,
		ws:      ws,
		sendCh:  make(chan WSEventEnvelope, 256),
		lastSeq: lastSeq,
		reset:   reset,
	}
	h.subs[sub.id] = sub
	h.mu.Unlock()

	var once sync.Once
	unsub := func() {
		once.Do(func() {
			h.mu.Lock()
			delete(h.subs, sub.id)
			h.mu.Unlock()
			sub.mu.Lock()
			if !sub.closed {
				sub.closed = true
				close(sub.sendCh)
			}
			sub.mu.Unlock()
		})
	}
	return sub, curSeq, replay, unsub
}

// CloseAll closes all active `/ws/events` client sockets cleanly.
func (h *EventHub) CloseAll() {
	h.mu.Lock()
	subs := make([]*eventSubscriber, 0, len(h.subs))
	for _, s := range h.subs {
		subs = append(subs, s)
	}
	h.subs = map[uint64]*eventSubscriber{}
	h.mu.Unlock()

	for _, s := range subs {
		s.ws.Abort()
	}
}
