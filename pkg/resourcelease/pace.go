package resourcelease

import (
	"encoding/json"
	"time"
)

// The pace states of the core: the machine-level background pace every
// lease answer carries (pace, bg_concurrency_pct, pace_reason).
const (
	PaceCoexist = "coexist" // background work runs at full concurrency
	PaceSlow    = "slow"    // background work runs at ConcurrencyPct
	PaceHold    = "hold"    // new background leases queue on the core; running work as slow
)

// paceTTL is how long the last pace an answer carried stays valid: a core
// that restarted (it starts at coexist) or that the client cannot reach
// must not leave the service in a slow pace.
const paceTTL = 90 * time.Second

// defaultSlowPct is the concurrency of slow and hold when the answer has no
// usable bg_concurrency_pct.
const defaultSlowPct = 50

// Pace is the core's background pace as of one lease answer.
//
// It is a machine state, the same on every answer (any lease, any tier,
// queued or held): which work it applies to is up to the service, by the
// tier of its own call (interactive calls are never limited, user_batch
// treats hold as slow, the other background tiers follow State).
type Pace struct {
	State          string    // PaceCoexist, PaceSlow or PaceHold
	ConcurrencyPct int       // 1..100; 100 for coexist
	Reason         string    // the core's reason codes, comma separated; "" for coexist
	At             time.Time // when the answer was received; zero when no answer carried a pace
}

// coexistPace is the pace when no valid answer says otherwise.
func coexistPace() Pace {
	return Pace{State: PaceCoexist, ConcurrencyPct: 100}
}

// paceOf is the pace a lease answer carries, received at at, and whether it
// carries one at all. An answer without the pace field, or with "pace":
// null (an older core), does not carry one, whatever the other two fields
// say. Any other value this SDK does not know (a newer state, a non-string)
// is coexist. slow and hold take bg_concurrency_pct when it is a number in
// 1..100 (truncated), else the default 50.
func paceOf(lw *leaseWire, at time.Time) (Pace, bool) {
	if lw == nil || len(lw.Pace) == 0 || string(lw.Pace) == "null" {
		return Pace{}, false
	}
	p := coexistPace()
	p.At = at
	var state string
	_ = json.Unmarshal(lw.Pace, &state)
	switch state {
	case PaceSlow, PaceHold:
		p.State = state
		p.ConcurrencyPct = defaultSlowPct
		var pct float64
		if json.Unmarshal(lw.BgConcurrencyPct, &pct) == nil && pct >= 1 && pct <= 100 {
			p.ConcurrencyPct = int(pct)
		}
		_ = json.Unmarshal(lw.PaceReason, &p.Reason)
	}
	return p, true
}

// validAt is p, or coexist when p is unset or paceTTL old at now.
func (p Pace) validAt(now time.Time) Pace {
	if p.At.IsZero() || now.Sub(p.At) >= paceTTL {
		return coexistPace()
	}
	return p
}

// notePace keeps the pace of a lease answer as the client's latest one;
// an answer without the pace field leaves it as is. at is taken before the
// lock, so two answers received almost at once may get here in the other
// order: one received before the kept pace is dropped.
func (c *Client) notePace(lw *leaseWire, at time.Time) {
	p, ok := paceOf(lw, at)
	if !ok {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.pace.At.IsZero() && p.At.Before(c.pace.At) {
		return
	}
	c.pace = p
}

// Pace is the core's background pace from the latest lease answer that
// carried one (any lease, any tier, queued or held), or coexist/100 when
// there was none or it is paceTTL (90 s) old at now.
func (c *Client) Pace(now time.Time) Pace {
	c.mu.Lock()
	p := c.pace
	c.mu.Unlock()
	return p.validAt(now)
}

// Pace is the core's background pace from the latest answer about l that
// carried one, or coexist/100 when there was none or it is paceTTL (90 s)
// old. Client.Pace sees the answers of every lease; this is l's own view.
// A nil lease is coexist.
func (l *Lease) Pace() Pace {
	if l == nil {
		return coexistPace()
	}
	l.mu.Lock()
	p := l.pace
	l.mu.Unlock()
	return p.validAt(time.Now())
}
