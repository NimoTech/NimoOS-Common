package resourcelease_test

import (
	"context"
	"strconv"
	"testing"
	"time"

	rl "github.com/NimoTech/NimoOS-Common/pkg/resourcelease"
	"github.com/NimoTech/NimoOS-Common/pkg/resourcelease/leasetest"
)

// assertPace fails unless p has this state and concurrency percentage.
func assertPace(t *testing.T, what string, p rl.Pace, state string, pct int) {
	t.Helper()
	if p.State != state || p.ConcurrencyPct != pct {
		t.Fatalf("%s = %+v, want %s/%d", what, p, state, pct)
	}
}

func paceReq(tier rl.Tier, maxWait time.Duration) rl.Request {
	return rl.Request{Task: "t", DevicePref: []string{"gpu.1"}, Tier: tier, Priority: 2, Workload: "w", PID: 42, MaxWait: maxWait}
}

func TestPaceFromAcquireAnswer(t *testing.T) {
	f := leasetest.New(t)
	f.SetPace(rl.PaceSlow, 50, "host_low,psi_some")
	c := newClient(t, photosOpts(f))

	before := time.Now()
	res := c.Acquire(context.Background(), paceReq(rl.TierAutoBatch, -1))
	if res.Outcome != rl.OutcomeHeld {
		t.Fatalf("outcome %v", res.Outcome)
	}
	lp := res.Lease.Pace()
	assertPace(t, "Lease.Pace", lp, rl.PaceSlow, 50)
	if lp.Reason != "host_low,psi_some" {
		t.Fatalf("Lease.Pace reason %q", lp.Reason)
	}
	cp := c.Pace(time.Now())
	assertPace(t, "Client.Pace", cp, rl.PaceSlow, 50)
	if cp.Reason != "host_low,psi_some" || cp.At.Before(before) || cp.At.After(time.Now()) {
		t.Fatalf("Client.Pace = %+v (acquire started %v)", cp, before)
	}
}

func TestPaceFromHeartbeatAnswer(t *testing.T) {
	f := leasetest.New(t)
	c := newClient(t, photosOpts(f))
	l := c.Acquire(context.Background(), paceReq(rl.TierAutoBatch, -1)).Lease
	assertPace(t, "Lease.Pace before", l.Pace(), rl.PaceCoexist, 100)

	f.SetPace(rl.PaceHold, 50, "host_floor")
	c.HeartbeatWith(context.Background(), l, rl.HeartbeatInfo{InUse: 1})
	assertPace(t, "Lease.Pace", l.Pace(), rl.PaceHold, 50)
	if r := l.Pace().Reason; r != "host_floor" {
		t.Fatalf("Lease.Pace reason %q", r)
	}
	assertPace(t, "Client.Pace", c.Pace(time.Now()), rl.PaceHold, 50)

	// A later answer back at coexist refreshes both.
	f.SetPace(rl.PaceCoexist, 100, "")
	c.Heartbeat(context.Background(), l)
	assertPace(t, "Lease.Pace after", l.Pace(), rl.PaceCoexist, 100)
	assertPace(t, "Client.Pace after", c.Pace(time.Now()), rl.PaceCoexist, 100)
}

func TestPaceAbsentIsCoexist(t *testing.T) {
	f := leasetest.New(t) // an older core: no pace fields at all
	c := newClient(t, photosOpts(f))
	assertPace(t, "Client.Pace before any answer", c.Pace(time.Now()), rl.PaceCoexist, 100)

	l := c.Acquire(context.Background(), paceReq(rl.TierAutoBatch, -1)).Lease
	c.Heartbeat(context.Background(), l)
	assertPace(t, "Lease.Pace", l.Pace(), rl.PaceCoexist, 100)
	assertPace(t, "Client.Pace", c.Pace(time.Now()), rl.PaceCoexist, 100)

	// Leases built by hand and placeholders are coexist too.
	assertPace(t, "hand-built lease", leasetest.Lease("x", "cpu", rl.StateHeld).Pace(), rl.PaceCoexist, 100)
	var nilLease *rl.Lease
	assertPace(t, "nil lease", nilLease.Pace(), rl.PaceCoexist, 100)
}

func TestPaceExpiresWithoutFreshAnswer(t *testing.T) {
	f := leasetest.New(t)
	f.SetPace(rl.PaceSlow, 50, "host_low")
	c := newClient(t, photosOpts(f))
	l := c.Acquire(context.Background(), paceReq(rl.TierAutoBatch, -1)).Lease
	at := c.Pace(time.Now()).At

	assertPace(t, "Client.Pace at +89s", c.Pace(at.Add(89*time.Second)), rl.PaceSlow, 50)
	assertPace(t, "Client.Pace at +90s", c.Pace(at.Add(90*time.Second)), rl.PaceCoexist, 100)
	assertPace(t, "Client.Pace at +10m", c.Pace(at.Add(10*time.Minute)), rl.PaceCoexist, 100)

	// The lease's own pace ages the same way (against the wall clock).
	rl.AgeLeasePaceForTest(l, 89*time.Second)
	assertPace(t, "Lease.Pace aged 89s", l.Pace(), rl.PaceSlow, 50)
	rl.AgeLeasePaceForTest(l, 2*time.Second)
	assertPace(t, "Lease.Pace aged 91s", l.Pace(), rl.PaceCoexist, 100)

	// A fresh answer brings it back.
	c.Heartbeat(context.Background(), l)
	assertPace(t, "Lease.Pace after heartbeat", l.Pace(), rl.PaceSlow, 50)
	assertPace(t, "Client.Pace after heartbeat", c.Pace(time.Now()), rl.PaceSlow, 50)
}

func TestPaceQueuedAnswerUpdates(t *testing.T) {
	f := leasetest.New(t)
	f.SetPace(rl.PaceHold, 50, "psi_full")
	f.QueueNext(0)
	c := newClient(t, photosOpts(f))

	// MaxWait 0: the queued POST answer is the only lease answer (the
	// cancel DELETE answers 204 without a body).
	res := c.Acquire(context.Background(), paceReq(rl.TierAutoBatch, 0))
	if res.Outcome != rl.OutcomeFailOpen || res.Reason != rl.ReasonQueuedNoWait {
		t.Fatalf("result %+v", res)
	}
	assertPace(t, "Client.Pace", c.Pace(time.Now()), rl.PaceHold, 50)

	// A queued lease that is granted later carries the pace of its answers.
	f.SetPace(rl.PaceSlow, 50, "host_low")
	f.QueueNext(2)
	res = c.Acquire(context.Background(), paceReq(rl.TierAutoBatch, 10*time.Second), rl.WithPollWait(10*time.Millisecond))
	if res.Outcome != rl.OutcomeHeld {
		t.Fatalf("outcome %v", res.Outcome)
	}
	assertPace(t, "Lease.Pace", res.Lease.Pace(), rl.PaceSlow, 50)
	assertPace(t, "Client.Pace after grant", c.Pace(time.Now()), rl.PaceSlow, 50)
}

func TestUnknownPaceValueIsCoexist(t *testing.T) {
	f := leasetest.New(t)
	f.SetPace(rl.PaceSlow, 50, "host_low")
	c := newClient(t, photosOpts(f))
	l := c.Acquire(context.Background(), paceReq(rl.TierAutoBatch, -1)).Lease
	assertPace(t, "Client.Pace", c.Pace(time.Now()), rl.PaceSlow, 50)

	// A value this SDK does not know (a newer core) is a fresh answer
	// meaning coexist: it replaces the slow pace.
	f.SetPace("turbo", 30, "something_new")
	c.Heartbeat(context.Background(), l)
	assertPace(t, "Lease.Pace", l.Pace(), rl.PaceCoexist, 100)
	assertPace(t, "Client.Pace", c.Pace(time.Now()), rl.PaceCoexist, 100)
	if r := c.Pace(time.Now()).Reason; r != "" {
		t.Fatalf("unknown pace keeps reason %q", r)
	}
}

func TestPaceConcurrencyPct(t *testing.T) {
	f := leasetest.New(t)
	c := newClient(t, photosOpts(f))
	l := c.Acquire(context.Background(), paceReq(rl.TierAutoBatch, -1)).Lease
	cases := []struct {
		state   string
		pct     int // < 0: field omitted
		wantPct int
	}{
		{rl.PaceSlow, 25, 25},
		{rl.PaceSlow, -1, 50},  // pct missing: the frozen default of slow
		{rl.PaceHold, -1, 50},  // pct missing: the frozen default of hold
		{rl.PaceSlow, 0, 50},   // out of range: the default
		{rl.PaceSlow, 150, 50}, // out of range: the default
		{rl.PaceCoexist, 40, 100},
	}
	for _, tc := range cases {
		f.SetPace(tc.state, tc.pct, "r")
		c.Heartbeat(context.Background(), l)
		assertPace(t, tc.state+" pct", c.Pace(time.Now()), tc.state, tc.wantPct)
		assertPace(t, tc.state+" lease pct", l.Pace(), tc.state, tc.wantPct)
	}
}

// TestInteractiveAnswerKeepsBackgroundPace: the core's pace is a machine
// state carried by every answer (rev1/H1), so an interactive answer must not
// wash out the background pace of a client shared by search and background
// work. Only an answer that carries the field refreshes the client's pace.
func TestInteractiveAnswerKeepsBackgroundPace(t *testing.T) {
	f := leasetest.New(t)
	c := newClient(t, photosOpts(f))
	bg := c.Acquire(context.Background(), paceReq(rl.TierAutoBatch, -1)).Lease

	f.SetPace(rl.PaceSlow, 50, "host_low")
	c.HeartbeatWith(context.Background(), bg, rl.HeartbeatInfo{InUse: 1, Tier: rl.TierAutoBatch})
	assertPace(t, "Client.Pace after background heartbeat", c.Pace(time.Now()), rl.PaceSlow, 50)

	ia := c.Acquire(context.Background(), paceReq(rl.TierInteractive, -1))
	if ia.Outcome != rl.OutcomeHeld {
		t.Fatalf("interactive outcome %v", ia.Outcome)
	}
	assertPace(t, "interactive Lease.Pace", ia.Lease.Pace(), rl.PaceSlow, 50)
	assertPace(t, "Client.Pace after interactive acquire", c.Pace(time.Now()), rl.PaceSlow, 50)
	c.Release(context.Background(), ia.Lease)

	// An older core's interactive answer (no pace fields) does not
	// overwrite the slow pace; it only runs out after 90 s.
	at := c.Pace(time.Now()).At
	f.SetPace("", 0, "")
	old := c.Acquire(context.Background(), paceReq(rl.TierInteractive, -1))
	if old.Outcome != rl.OutcomeHeld {
		t.Fatalf("old-core interactive outcome %v", old.Outcome)
	}
	assertPace(t, "old-core interactive Lease.Pace", old.Lease.Pace(), rl.PaceCoexist, 100)
	assertPace(t, "Client.Pace after old-core answer", c.Pace(time.Now()), rl.PaceSlow, 50)
	if got := c.Pace(time.Now()).At; !got.Equal(at) {
		t.Fatalf("answer without pace moved At %v -> %v", at, got)
	}
	assertPace(t, "Client.Pace 90 s after the last pace", c.Pace(at.Add(90*time.Second)), rl.PaceCoexist, 100)

	// The same holds for the lease: an answer without the field keeps its
	// last pace.
	c.Heartbeat(context.Background(), bg)
	assertPace(t, "background Lease.Pace after old-core heartbeat", bg.Pace(), rl.PaceSlow, 50)
}

func TestClonedLeaseKeepsPace(t *testing.T) {
	f := leasetest.New(t)
	f.SetPace(rl.PaceSlow, 50, "host_low")
	c := newClient(t, photosOpts(f))
	l := c.Acquire(context.Background(), paceReq(rl.TierAutoBatch, -1)).Lease
	assertPace(t, "clone", l.Clone().Pace(), rl.PaceSlow, 50)
}

// TestMalformedPaceKeepsTheLease: pace fields of the wrong type never make
// the lease answer undecodable; the pace reads as coexist (or the default
// percentage).
func TestMalformedPaceKeepsTheLease(t *testing.T) {
	f := leasetest.New(t)
	c := newClient(t, photosOpts(f))
	body := func(id string, pace map[string]any) map[string]any {
		data := map[string]any{"id": id, "state": rl.StateHeld, "device": "gpu.1", "release_requested": false}
		for k, v := range pace {
			data[k] = v
		}
		return map[string]any{"success": 200, "message": "ok", "data": data}
	}
	cases := []struct {
		name    string
		pace    map[string]any
		state   string
		pct     int
		refresh bool
	}{
		{"pace not a string", map[string]any{"pace": 7}, rl.PaceCoexist, 100, true},
		{"pct not a number", map[string]any{"pace": "slow", "bg_concurrency_pct": "half", "pace_reason": 3}, rl.PaceSlow, 50, true},
		{"pct as a float", map[string]any{"pace": "hold", "bg_concurrency_pct": 37.0}, rl.PaceHold, 37, true},
		{"pace null", map[string]any{"pace": nil, "bg_concurrency_pct": 10}, "", 0, false},
	}
	for i, tc := range cases {
		id := strconv.Itoa(100+i) + "-fake"
		// Seed a known pace first so "no refresh" is observable.
		f.Respond(func(r leasetest.Recorded) (int, any, bool) {
			return 200, body(id, map[string]any{"pace": "slow", "bg_concurrency_pct": 20}), true
		})
		c.Acquire(context.Background(), paceReq(rl.TierAutoBatch, -1))
		f.Respond(func(r leasetest.Recorded) (int, any, bool) { return 200, body(id, tc.pace), true })
		res := c.Acquire(context.Background(), paceReq(rl.TierAutoBatch, -1))
		if res.Outcome != rl.OutcomeHeld || res.Lease.ID != id {
			t.Fatalf("%s: result %+v err %v", tc.name, res, res.Err)
		}
		state, pct := tc.state, tc.pct
		if !tc.refresh {
			state, pct = rl.PaceSlow, 20
			assertPace(t, tc.name+" lease", res.Lease.Pace(), rl.PaceCoexist, 100)
		} else {
			assertPace(t, tc.name+" lease", res.Lease.Pace(), state, pct)
		}
		assertPace(t, tc.name+" client", c.Pace(time.Now()), state, pct)
	}
	f.Respond(nil)
}

// TestPaceOutOfOrderAnswersKeepNewest: two answers received almost at once
// may reach the client's pace in the other order (the receive time is taken
// before the lock); the older one must not replace the newer one.
func TestPaceOutOfOrderAnswersKeepNewest(t *testing.T) {
	f := leasetest.New(t)
	c := newClient(t, photosOpts(f))
	t1 := time.Now()
	t2 := t1.Add(3 * time.Millisecond)

	rl.NotePaceForTest(c, rl.PaceSlow, 50, "host_low", t2)
	rl.NotePaceForTest(c, rl.PaceCoexist, 100, "", t1) // received first, written last
	p := c.Pace(t2)
	assertPace(t, "Client.Pace after out-of-order answers", p, rl.PaceSlow, 50)
	if !p.At.Equal(t2) || p.Reason != "host_low" {
		t.Fatalf("Client.Pace = %+v, want the answer received at %v", p, t2)
	}

	// An answer received at the same instant is not older: it is taken.
	rl.NotePaceForTest(c, rl.PaceHold, 50, "psi_full", t2)
	assertPace(t, "Client.Pace after same-instant answer", c.Pace(t2), rl.PaceHold, 50)

	// A newer answer still replaces it.
	t3 := t2.Add(time.Millisecond)
	rl.NotePaceForTest(c, rl.PaceCoexist, 100, "", t3)
	assertPace(t, "Client.Pace after newer answer", c.Pace(t3), rl.PaceCoexist, 100)
}

// TestInteractiveAnswerRefreshesClientPace: an interactive answer is a
// machine-level pace like any other and refreshes Client.Pace by itself.
func TestInteractiveAnswerRefreshesClientPace(t *testing.T) {
	f := leasetest.New(t)
	c := newClient(t, photosOpts(f))
	bg := c.Acquire(context.Background(), paceReq(rl.TierAutoBatch, -1)).Lease
	f.SetPace(rl.PaceSlow, 50, "host_low")
	c.Heartbeat(context.Background(), bg)
	before := c.Pace(time.Now())
	assertPace(t, "Client.Pace after background heartbeat", before, rl.PaceSlow, 50)

	// Only the interactive acquire answers between the two reads.
	f.SetPace(rl.PaceHold, 40, "psi_full")
	time.Sleep(2 * time.Millisecond) // make the receive times distinguishable
	ia := c.Acquire(context.Background(), paceReq(rl.TierInteractive, -1))
	if ia.Outcome != rl.OutcomeHeld {
		t.Fatalf("interactive outcome %v", ia.Outcome)
	}
	after := c.Pace(time.Now())
	assertPace(t, "Client.Pace after interactive acquire", after, rl.PaceHold, 40)
	if after.Reason != "psi_full" || !after.At.After(before.At) {
		t.Fatalf("Client.Pace = %+v, want the interactive answer (after %v)", after, before.At)
	}
}
