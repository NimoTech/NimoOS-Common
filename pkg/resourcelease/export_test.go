package resourcelease

import (
	"context"
	"encoding/json"
	"sync"
	"time"
)

// Hooks for the external tests (package resourcelease_test), which cannot be
// internal tests because they import leasetest (an import cycle otherwise).

// RegisteredForTest reports whether a lease with id is registered on c.
func RegisteredForTest(c *Client, id string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	_, ok := c.leases[id]
	return ok
}

// HoldIntervalForTest is the Hold period clamp.
var HoldIntervalForTest = holdInterval

// WatchTimingForTest returns the WatchRelease poll, fast-return threshold
// and backoff.
func WatchTimingForTest() (poll, fast, backoff time.Duration) {
	return watchPoll.Load(), watchFast.Load(), watchBackoff.Load()
}

// SetWatchTimingForTest overrides the WatchRelease timings (0 keeps one) and
// returns a func restoring the previous values.
func SetWatchTimingForTest(poll, fast, backoff time.Duration) (restore func()) {
	p, f, b := WatchTimingForTest()
	set := func(d *atomicDuration, v time.Duration) {
		if v > 0 {
			d.Store(v)
		}
	}
	set(&watchPoll, poll)
	set(&watchFast, fast)
	set(&watchBackoff, backoff)
	return func() {
		watchPoll.Store(p)
		watchFast.Store(f)
		watchBackoff.Store(b)
	}
}

// WaitersForTest returns how many callers wait on the in-flight call for
// key (0 when there is none).
func WaitersForTest(s *Singleflight, key string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	if f, ok := s.calls[key]; ok {
		return f.waiters
	}
	return 0
}

// SetHandoffAfterReadForTest installs a hook ReleaseHandoff runs right after
// reading the handoff file (nil removes it).
func SetHandoffAfterReadForTest(fn func()) {
	if fn == nil {
		handoffAfterRead.Store(nil)
		return
	}
	handoffAfterRead.Store(&fn)
}

// ClosedForTest reports whether Close has started on c.
func ClosedForTest(c *Client) bool { return c.isClosed() }

// FakeClockForTest is a manual clock for Placement: timers fire only on
// Advance.
type FakeClockForTest struct {
	mu      sync.Mutex
	now     time.Time
	waiters []*fakeTimer
}

type fakeTimer struct {
	at time.Time
	ch chan time.Time
}

// NewFakeClockForTest returns a fake clock at 2026-10-30T10:00:00Z.
func NewFakeClockForTest() *FakeClockForTest {
	return &FakeClockForTest{now: time.Date(2026, 10, 30, 10, 0, 0, 0, time.UTC)}
}

func (f *FakeClockForTest) Now() time.Time {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.now
}

func (f *FakeClockForTest) After(d time.Duration) (<-chan time.Time, func()) {
	f.mu.Lock()
	defer f.mu.Unlock()
	ch := make(chan time.Time, 1)
	if d <= 0 {
		ch <- f.now
		return ch, func() {}
	}
	t := &fakeTimer{at: f.now.Add(d), ch: ch}
	f.waiters = append(f.waiters, t)
	return ch, func() { f.remove(t) }
}

func (f *FakeClockForTest) remove(t *fakeTimer) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for i, w := range f.waiters {
		if w == t {
			f.waiters = append(f.waiters[:i], f.waiters[i+1:]...)
			return
		}
	}
}

// Advance moves the clock by d and fires every timer that is due.
func (f *FakeClockForTest) Advance(d time.Duration) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.now = f.now.Add(d)
	kept := f.waiters[:0]
	for _, w := range f.waiters {
		if !w.at.After(f.now) {
			w.ch <- f.now
			continue
		}
		kept = append(kept, w)
	}
	f.waiters = kept
}

// Waiters is the number of armed timers.
func (f *FakeClockForTest) Waiters() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.waiters)
}

// SetPlacementClockForTest makes p use clk; call it before Start.
func SetPlacementClockForTest(p *Placement, clk *FakeClockForTest) {
	p.clock = clk
}

// CoreFeaturesForTest is c.coreFeatures at now.
func CoreFeaturesForTest(c *Client, ctx context.Context, now time.Time) []string {
	return c.coreFeatures(ctx, now)
}

// AgeLeasePaceForTest moves the time l's pace was received back by d.
func AgeLeasePaceForTest(l *Lease, d time.Duration) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.pace.At = l.pace.At.Add(-d)
}

// NotePaceForTest feeds c a lease answer carrying pace state (with pct and
// reason) as if do had received it at at.
func NotePaceForTest(c *Client, state string, pct int, reason string, at time.Time) {
	enc := func(v any) json.RawMessage { b, _ := json.Marshal(v); return b }
	c.notePace(&leaseWire{ID: "x", State: StateHeld, Pace: enc(state), BgConcurrencyPct: enc(pct), PaceReason: enc(reason)}, at)
}
