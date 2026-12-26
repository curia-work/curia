package ptyhost

import (
	"sync"
	"unicode/utf8"
)

// UTF8Pump is a non-blocking, bounded, UTF-8 incremental output pump that splits
// arbitrary PTY/tmux byte streams into <= 64 KiB valid UTF-8 chunks without splitting
// multi-byte code points across frames. Backpressure drops oldest bytes cleanly at
// UTF-8 boundaries when the consumer stalls beyond maxBufBytes (default 2 MiB).
type UTF8Pump struct {
	maxBufBytes   int
	maxChunkBytes int
	sendFn        func(chunk string) error

	mu      sync.Mutex
	cond    *sync.Cond
	buf     []byte
	carry   []byte // incomplete trailing UTF-8 bytes (0..3 bytes)
	live    bool
	closed  bool
	started bool
	wg      sync.WaitGroup
}

// NewUTF8Pump constructs a new UTF8Pump. Call StartLive() after sending the initial
// terminal snapshot so pre-snapshot output is either cleared or flushed in order.
func NewUTF8Pump(sendFn func(chunk string) error) *UTF8Pump {
	return NewUTF8PumpWithLimits(sendFn, MaxPumpBufBytes, MaxChunkBytes)
}

// NewUTF8PumpWithLimits constructs a UTF8Pump with custom buffer and frame caps.
func NewUTF8PumpWithLimits(sendFn func(chunk string) error, maxBufBytes, maxChunkBytes int) *UTF8Pump {
	if maxBufBytes <= 0 {
		maxBufBytes = MaxPumpBufBytes
	}
	if maxChunkBytes <= 0 {
		maxChunkBytes = MaxChunkBytes
	}
	p := &UTF8Pump{
		maxBufBytes:   maxBufBytes,
		maxChunkBytes: maxChunkBytes,
		sendFn:        sendFn,
	}
	p.cond = sync.NewCond(&p.mu)
	return p
}

// Push enqueues raw bytes without blocking the producer.
func (p *UTF8Pump) Push(data []byte) {
	if len(data) == 0 {
		return
	}
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return
	}
	p.buf = append(p.buf, data...)
	if len(p.buf) > p.maxBufBytes {
		excess := len(p.buf) - p.maxBufBytes
		// Advance past UTF-8 continuation bytes so we drop at a clean character boundary.
		for excess < len(p.buf) && (p.buf[excess]&0xC0) == 0x80 {
			excess++
		}
		copy(p.buf, p.buf[excess:])
		p.buf = p.buf[:len(p.buf)-excess]
		// Reset any stale carry since oldest stream prefix was dropped.
		p.carry = nil
	}
	if p.live {
		p.cond.Signal()
	}
	p.mu.Unlock()
}

// ClearPending drops any buffered pre-snapshot bytes (e.g. from initial resize).
func (p *UTF8Pump) ClearPending() {
	p.mu.Lock()
	p.buf = nil
	p.carry = nil
	p.mu.Unlock()
}

// StartLive begins draining queued and incoming bytes to sendFn in a dedicated goroutine.
func (p *UTF8Pump) StartLive() {
	p.mu.Lock()
	if p.closed || p.started {
		p.mu.Unlock()
		return
	}
	p.live = true
	p.started = true
	p.wg.Add(1)
	go p.run()
	p.cond.Signal()
	p.mu.Unlock()
}

// SignalClose triggers non-blocking pump shutdown without waiting for the goroutine.
func (p *UTF8Pump) SignalClose() {
	p.mu.Lock()
	p.closed = true
	p.buf = nil
	p.carry = nil
	p.cond.Broadcast()
	p.mu.Unlock()
}

// Close stops the pump and waits for its goroutine to exit cleanly.
func (p *UTF8Pump) Close() {
	p.SignalClose()
	p.wg.Wait()
}

func (p *UTF8Pump) run() {
	defer p.wg.Done()
	for {
		p.mu.Lock()
		for !p.closed && len(p.buf) == 0 {
			p.cond.Wait()
		}
		if p.closed {
			p.mu.Unlock()
			return
		}

		// Combine carry + up to maxChunkBytes of buffered bytes.
		take := len(p.buf)
		limit := p.maxChunkBytes - len(p.carry)
		if limit < 4 {
			limit = 4
		}
		if take > limit {
			take = limit
		}
		combined := make([]byte, len(p.carry)+take)
		copy(combined, p.carry)
		copy(combined[len(p.carry):], p.buf[:take])
		p.carry = nil

		rem := len(p.buf) - take
		if rem > 0 {
			copy(p.buf, p.buf[take:])
			p.buf = p.buf[:rem]
		} else {
			p.buf = p.buf[:0]
		}

		// Split trailing incomplete UTF-8 sequence (1..3 bytes) into carry so we never
		// split a multi-byte rune across frames!
		valid, tail := splitTrailingIncompleteUTF8(combined)
		if len(tail) > 0 {
			p.carry = append([]byte(nil), tail...)
		}
		p.mu.Unlock()

		if len(valid) == 0 {
			continue
		}
		if err := p.sendFn(string(valid)); err != nil {
			p.SignalClose()
			return
		}
	}
}

// splitTrailingIncompleteUTF8 separates a valid UTF-8 prefix from an incomplete
// trailing multi-byte UTF-8 sequence (at most 3 bytes). Invalid bytes in the middle
// are preserved for standard UTF-8 replacement by the consumer.
func splitTrailingIncompleteUTF8(b []byte) (ready []byte, trailing []byte) {
	n := len(b)
	if n == 0 {
		return nil, nil
	}
	// Check up to the last 3 bytes for a UTF-8 starter byte whose sequence isn't complete yet.
	maxBack := 3
	if n < maxBack {
		maxBack = n
	}
	for back := 1; back <= maxBack; back++ {
		idx := n - back
		lead := b[idx]
		if lead < 0x80 {
			// ASCII byte terminates any trailing check.
			return b, nil
		}
		if (lead & 0xC0) == 0x80 {
			// Continuation byte; keep looking backward for lead byte.
			continue
		}
		// Found a multi-byte lead byte at idx. Determine expected UTF-8 length.
		want := 0
		switch {
		case lead&0xE0 == 0xC0:
			want = 2
		case lead&0xF0 == 0xE0:
			want = 3
		case lead&0xF8 == 0xF0:
			want = 4
		default:
			// Invalid lead byte; emit as-is.
			return b, nil
		}
		have := n - idx
		if have < want && !utf8.FullRune(b[idx:]) {
			return b[:idx], b[idx:]
		}
		return b, nil
	}
	return b, nil
}
