package resourcelease

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"go.uber.org/zap"
)

// Placement timings. A group is renewed well inside the core's 65 s TTL and
// re-registers within 20 s of a core restart (the core does not assign
// during its 35 s startup window). A long-poll that comes back with the
// generation it asked for in under placementFastReturn is followed by a
// placementFastPause, so a core that does not long-poll is not hammered.
const (
	placementReregisterEvery = 20 * time.Second
	placementPollWait        = MaxLongPoll
	placementPollSlack       = 5 * time.Second
	placementFastReturn      = time.Second
	placementFastPause       = 5 * time.Second
)

// PlacementEstimate is what a group needs on one device, in MB.
type PlacementEstimate struct{ RamMB, VramMB uint64 }

// PlacementSpec describes a placement group. It does not change after
// Client.Placement (the SDK keeps its own copy).
type PlacementSpec struct {
	Group        string
	Weight       string                       // PlacementWeightHigh / Low / Light
	Caps         []string                     // core device ids the group can run on ("cpu", "gpu.N")
	Estimates    map[string]PlacementEstimate // per device of Caps
	NoCPUWhenGPU bool                         // never fall back to cpu while a gpu is in Caps
	LocalDefault string                       // device used when the core is unreachable or does not support placements
}

// PlacementState is the live part of a registration, read from the state
// callback before every PUT.
type PlacementState struct {
	PID        int    // <= 0: this process
	Tier       Tier   // sent as is, "" included
	Active     bool   // the group has work (or had some in the last minute)
	Current    string // device the group runs on now ("" = nothing loaded)
	SharedWith string // non-empty: shares an interactive instance (not charged twice)
}

// Assignment is the device the core assigned to a group.
//
// Device "" assigns no device; Reason says what the service does then:
//
//   - PlacementReasonWaitingIGPU: pause at the next task boundary and wait
//     (queue) for a new assignment;
//   - PlacementReasonNoFit: unload the group and keep it unloaded until a new
//     assignment;
//   - any other reason (e.g. PlacementReasonStartupWindow,
//     PlacementReasonDwell): keep things as they are, loaded or not; nothing
//     moves.
//
// The core changes Generation when only Reason changes on Device "", so a
// pause and an unload are told apart.
type Assignment struct {
	Client, Group, Device, PCI, Reason string
	Generation                         int64
	BreakBeforeMake                    bool // unload the old device before loading the new one
	Since                              time.Time
}

// MoveReport is the result of one move, sent with Placement.Ack. Durations
// go on the wire in whole milliseconds.
//
// Error is "" when OK. Otherwise the core classifies it by its prefix:
//
//   - "budget", "admission_refused" or "busy": a temporary failure; the
//     core does not cool the device down and plans again next round;
//   - "load_failed" or any other non-empty text: the group failed to load on
//     Device; the core cools the device down for this group (30 min, or a
//     120 s back-off when that would leave a NoCPUWhenGPU group without any
//     gpu) and plans again. A load_failed report for a generation already
//     acked OK (the device failed later, on a lazy load or a reload) counts
//     as a load failure too.
type MoveReport struct {
	Generation                       int64
	Device                           string
	OK                               bool
	Error                            string // see above; "" when OK
	BoundaryWait, Load, Pause, Total time.Duration
	FirstCompile                     bool
}

// placementClock is the time source of a Placement (tests swap it).
type placementClock interface {
	Now() time.Time
	After(d time.Duration) (<-chan time.Time, func())
}

type realClock struct{}

func (realClock) Now() time.Time { return time.Now() }

func (realClock) After(d time.Duration) (<-chan time.Time, func()) {
	t := time.NewTimer(d)
	return t.C, func() { t.Stop() }
}

// Placement is the registration of one placement group with the core: the
// SDK keeps the group registered, follows its assignment and reports moves.
// The SDK never moves anything itself; the service reads Current / Changes
// and moves at its own task boundary. It is safe for concurrent use.
type Placement struct {
	c       *Client
	spec    PlacementSpec
	state   func() PlacementState
	path    string
	clock   placementClock
	changes chan Assignment // buffered 1, latest wins
	kick    chan struct{}   // buffered 1: register now

	mu          sync.Mutex
	cur         Assignment
	answered    bool   // cur came from the core
	applied     uint64 // bumped whenever cur changes
	unsupported bool
	started     bool
	closed      bool
	invalid     bool // the spec has no group: never sends anything
	cancel      context.CancelFunc
	done        chan struct{}        // closed once the loops returned; nil before Start
	failing     bool                 // an outage (unreachable / disabled core) was logged and not yet recovered
	streak      map[string]bool      // failure kinds logged since the last core answer
	lastLog     map[string]time.Time // last line per failure kind (Options.WarnEvery throttle)
}

// Placement returns the handle of group spec.Group; nothing is sent before
// Start. state is read before every registration (nil = zero state). A
// placement of a closed or disabled client never sends anything and stays
// on spec.LocalDefault. A spec without a group (empty or blank) is a
// programming error: it is logged at Error (here and by Start) and the
// handle never sends anything and stays on spec.LocalDefault, so it is not
// mistaken for an older core.
func (c *Client) Placement(spec PlacementSpec, state func() PlacementState) *Placement {
	spec.Caps = append([]string(nil), spec.Caps...)
	est := make(map[string]PlacementEstimate, len(spec.Estimates))
	for k, v := range spec.Estimates {
		est[k] = v
	}
	spec.Estimates = est
	p := &Placement{
		c:       c,
		spec:    spec,
		state:   state,
		path:    placementPath(c.opts.Client, spec.Group),
		clock:   realClock{},
		changes: make(chan Assignment, 1),
		kick:    make(chan struct{}, 1),
		streak:  map[string]bool{},
		lastLog: map[string]time.Time{},
	}
	p.cur = p.localDefault()
	if strings.TrimSpace(spec.Group) == "" {
		p.invalid = true
		p.logInvalid()
		return p
	}
	c.mu.Lock()
	if c.closed {
		p.closed = true
	} else {
		if c.placements == nil {
			c.placements = map[*Placement]struct{}{}
		}
		c.placements[p] = struct{}{}
	}
	c.mu.Unlock()
	return p
}

// logInvalid logs that the handle has no group and stays local.
func (p *Placement) logInvalid() {
	p.c.logger().Error("resource placement without a group; not registered, using the local default device",
		zap.String("client", p.c.opts.Client), zap.String("group", p.spec.Group), zap.String("device", p.spec.LocalDefault))
}

func (p *Placement) localDefault() Assignment {
	return Assignment{Client: p.c.opts.Client, Group: p.spec.Group, Device: p.spec.LocalDefault, Reason: PlacementReasonNoCore}
}

// Start registers the group (PUT), renews it every 20 s with the latest
// state and long-polls for assignment changes (wait_ms 30000). It returns at
// once; the loops run until ctx ends, Close or Client.Close. When ctx ends
// the group is left to the core's TTL (Close unregisters it). Calls after
// the first, or after Close, do nothing; on a handle without a group it
// only logs an Error.
//
// An unreachable core keeps the last known assignment (spec.LocalDefault
// before any answer) and is retried along Options.Retry.Backoff, each step
// capped at 20 s; one outage is logged at Warn once however long it lasts
// (and the next outage again, no sooner than Options.WarnEvery, 5 min, after
// that line), the core answering again once at Info. A 400 is logged at
// Error with the core's error_code, once per code until the core accepts a
// request again and at most once per Options.WarnEvery. These lines are the
// placement's own: they do not use up the client's admission warning
// throttle, nor the other way round. A core that answers the registration with a
// plain 404 does not know placements (an older core): the handle stops for
// good and Current stays spec.LocalDefault with PlacementReasonNoCore.
func (p *Placement) Start(ctx context.Context) {
	if ctx == nil {
		ctx = context.Background()
	}
	if p.invalid {
		p.logInvalid()
		return
	}
	p.mu.Lock()
	if p.started || p.closed || p.unsupported || p.c.opts.Disabled {
		p.mu.Unlock()
		return
	}
	p.started = true
	lctx, cancel := context.WithCancel(ctx)
	p.cancel = cancel
	done := make(chan struct{})
	p.done = done
	p.mu.Unlock()

	stop := func() bool { return false }
	if p.c.closeCtx != nil {
		stop = context.AfterFunc(p.c.closeCtx, cancel)
	}
	registered := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		p.registerLoop(lctx, registered)
	}()
	go func() {
		defer wg.Done()
		p.pollLoop(lctx, registered)
	}()
	go func() {
		wg.Wait()
		stop()
		cancel()
		close(done)
	}()
}

// Current returns the last known assignment; before any core answer (and
// for good on a core without placements) it is {Device: spec.LocalDefault,
// Reason: PlacementReasonNoCore}.
func (p *Placement) Current() Assignment {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.cur
}

// Changes delivers every new assignment (a new generation or device, the
// first core answer, and the fall-back to LocalDefault on an older core).
// It is buffered 1 and the latest value wins: an unread older value is
// dropped, the writer never blocks. It is never closed.
func (p *Placement) Changes() <-chan Assignment {
	return p.changes
}

// Unsupported reports whether the core answered the registration with 404
// (it does not know placements).
func (p *Placement) Unsupported() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.unsupported
}

// Ack reports the result of a move (one attempt, bounded by
// Options.BookkeepingTimeout). An ack of an older generation is ignored by
// the core. Nothing is sent before Start, after Close, on a disabled client
// or on a core without placements; failures are logged (throttled) and
// otherwise ignored.
func (p *Placement) Ack(ctx context.Context, r MoveReport) {
	if ctx == nil {
		ctx = context.Background()
	}
	p.mu.Lock()
	skip := !p.started || p.closed || p.unsupported || p.c.opts.Disabled
	p.mu.Unlock()
	if skip {
		return
	}
	rctx, cancel := p.c.bookkeeping(ctx)
	defer cancel()
	_, _, err := p.c.send(rctx, http.MethodPost, p.path+"/ack", ackBody(r))
	switch {
	case err == nil:
		p.recovered()
	case errors.Is(err, ErrNotFound), errors.Is(err, ErrLeaseGone):
		// The core forgot the group (restart): register again at once.
		p.kickRegister()
		p.c.logger().Debug("resource placement ack of an unknown group; registering again",
			zap.String("group", p.spec.Group), zap.Int64("generation", r.Generation))
	default:
		p.failed(ctx, "ack", err)
	}
}

// Close stops the loops and unregisters the group (DELETE, bounded by ctx
// and Options.BookkeepingTimeout). It is idempotent; Client.Close calls it
// for every placement of the client.
func (p *Placement) Close(ctx context.Context) {
	p.c.forgetPlacement(p)
	p.shutdown(ctx)
}

func (c *Client) forgetPlacement(p *Placement) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.placements, p)
}

func (p *Placement) shutdown(ctx context.Context) {
	if ctx == nil {
		ctx = context.Background()
	}
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return
	}
	p.closed = true
	started, cancel, done := p.started, p.cancel, p.done
	p.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	if done != nil {
		select {
		case <-done:
		case <-ctx.Done():
		}
	}
	p.mu.Lock()
	unsupported := p.unsupported
	p.mu.Unlock()
	if !started || unsupported || p.c.opts.Disabled {
		return
	}
	rctx, cancelReq := p.c.bookkeeping(ctx)
	defer cancelReq()
	if _, _, err := p.c.send(rctx, http.MethodDelete, p.path, nil); err != nil &&
		!errors.Is(err, ErrNotFound) && !errors.Is(err, ErrLeaseGone) {
		// The core expires the group by TTL.
		p.c.logger().Debug("resource placement not unregistered", zap.String("group", p.spec.Group), zap.Error(err))
	}
}

// kickRegister makes the register loop register at once.
func (p *Placement) kickRegister() {
	select {
	case p.kick <- struct{}{}:
	default:
	}
}

// retryDelay is the pause after the n-th consecutive failure (0 = the
// first): Options.Retry.Backoff[n] (its last step once exhausted), capped
// at the 20 s renewal period; the period itself without a backoff.
func (p *Placement) retryDelay(n int) time.Duration {
	b := p.c.opts.Retry.Backoff
	if len(b) == 0 {
		return placementReregisterEvery
	}
	d := b[min(n, len(b)-1)]
	if d <= 0 || d > placementReregisterEvery {
		return placementReregisterEvery
	}
	return d
}

// sleep waits d on the placement clock; false when ctx ended. A kick ends
// the wait early when kickable.
func (p *Placement) sleep(ctx context.Context, d time.Duration, kickable bool) bool {
	ch, stop := p.clock.After(d)
	defer stop()
	var kick <-chan struct{}
	if kickable {
		kick = p.kick
	}
	select {
	case <-ctx.Done():
		return false
	case <-kick:
	case <-ch:
	}
	return true
}

func (p *Placement) registerLoop(ctx context.Context, registered chan<- struct{}) {
	failures := 0
	first := true
	for {
		err := p.register(ctx)
		if ctx.Err() != nil {
			return
		}
		wait := placementReregisterEvery
		switch {
		case err == nil:
			failures = 0
			if first {
				first = false
				close(registered)
			}
		case errors.Is(err, ErrNotFound):
			p.markUnsupported()
			return
		case errors.Is(err, errTransient):
			wait = p.retryDelay(failures)
			failures++
		}
		if !p.sleep(ctx, wait, true) {
			return
		}
	}
}

// register sends one PUT with the latest state and applies the answer.
func (p *Placement) register(ctx context.Context) error {
	var st PlacementState
	if p.state != nil {
		st = p.state()
	}
	if st.PID <= 0 {
		st.PID = os.Getpid()
	}
	seq := p.seq()
	rctx, cancel := p.c.bookkeeping(ctx)
	defer cancel()
	data, noContent, err := p.c.send(rctx, http.MethodPut, p.path, registerBody(p.spec, st))
	if err == nil && noContent {
		err = fmt.Errorf("%w: registration answer without an assignment", ErrUnavailable)
	}
	var a Assignment
	if err == nil {
		a, err = decodeAssignment(data)
	}
	if err != nil {
		if !errors.Is(err, ErrNotFound) {
			p.failed(ctx, "register", err)
		}
		return err
	}
	p.recovered()
	p.apply(a, seq)
	return nil
}

func (p *Placement) pollLoop(ctx context.Context, registered <-chan struct{}) {
	select {
	case <-ctx.Done():
		return
	case <-registered:
	}
	failures := 0
	for {
		p.mu.Lock()
		gen := p.cur.Generation
		p.mu.Unlock()
		seq := p.seq()
		start := p.clock.Now()
		a, got, err := p.poll(ctx, gen)
		if ctx.Err() != nil {
			return
		}
		var wait time.Duration
		switch {
		case err == nil:
			failures = 0
			if got {
				p.recovered()
				p.apply(a, seq)
			}
			if (!got || a.Generation == gen) && p.clock.Now().Sub(start) < placementFastReturn {
				wait = placementFastPause
			}
		case errors.Is(err, ErrNotFound), errors.Is(err, ErrLeaseGone):
			// The core forgot the group (restart, TTL expiry): register
			// again at once, poll again after a backoff step.
			p.kickRegister()
			wait = p.retryDelay(failures)
			failures++
		case errors.Is(err, errTransient):
			p.failed(ctx, "poll", err)
			wait = p.retryDelay(failures)
			failures++
		default:
			p.failed(ctx, "poll", err)
			wait = placementReregisterEvery
		}
		if wait > 0 && !p.sleep(ctx, wait, false) {
			return
		}
	}
}

// poll sends one change long-poll for gen; got is false on a 204.
func (p *Placement) poll(ctx context.Context, gen int64) (Assignment, bool, error) {
	pctx, cancel := context.WithTimeout(ctx, placementPollWait+placementPollSlack)
	defer cancel()
	data, noContent, err := p.c.send(pctx, http.MethodGet, placementPollPath(p.c.opts.Client, p.spec.Group, gen, placementPollWait), nil)
	if err != nil || noContent {
		return Assignment{}, false, err
	}
	a, err := decodeAssignment(data)
	return a, err == nil, err
}

func (p *Placement) seq() uint64 {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.applied
}

func sameAssignment(a, b Assignment) bool {
	return a.Client == b.Client && a.Group == b.Group && a.Device == b.Device && a.PCI == b.PCI &&
		a.Reason == b.Reason && a.Generation == b.Generation && a.BreakBeforeMake == b.BreakBeforeMake &&
		a.Since.Equal(b.Since)
}

// apply takes a core answer to a request sent when p.applied was seq. The
// register PUT and the change long-poll run concurrently: when another
// answer changed the assignment after this request went out, this one may
// be older than it, so it is dropped (the long-poll asks again with the
// current generation, and the core answers at once when that is stale).
func (p *Placement) apply(a Assignment, seq uint64) {
	if a.Client == "" {
		a.Client = p.c.opts.Client
	}
	if a.Group == "" {
		a.Group = p.spec.Group
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed || p.unsupported {
		return
	}
	if p.answered && (sameAssignment(a, p.cur) || p.applied != seq) {
		return
	}
	prev, first := p.cur, !p.answered
	p.cur, p.answered = a, true
	p.applied++
	if first || a.Generation != prev.Generation || a.Device != prev.Device {
		p.publishLocked(a)
	}
}

// publishLocked hands a to Changes, replacing an unread older value; p.mu
// held (the only writer).
func (p *Placement) publishLocked(a Assignment) {
	select {
	case p.changes <- a:
		return
	default:
	}
	select {
	case <-p.changes:
	default:
	}
	select {
	case p.changes <- a:
	default:
	}
}

// markUnsupported handles a 404 to the registration: the core has no
// placement route. The handle falls back to LocalDefault for good.
func (p *Placement) markUnsupported() {
	p.mu.Lock()
	if p.unsupported || p.closed {
		p.mu.Unlock()
		return
	}
	p.unsupported = true
	ld := p.localDefault()
	if p.answered {
		p.publishLocked(ld)
	}
	p.cur, p.answered = ld, false
	p.applied++
	cancel := p.cancel
	p.mu.Unlock()
	p.c.logger().Info("resource placement not supported by the core; using the local default device",
		zap.String("client", p.c.opts.Client), zap.String("group", p.spec.Group), zap.String("device", ld.Device))
	if cancel != nil {
		cancel()
	}
}

// Failure kinds of the placement log (failureKind).
const (
	failRejected    = "rejected" // a 400; the kind is "rejected:" + error_code
	failDisabled    = "disabled"
	failUnavailable = "unavailable"
)

// failureKind groups failures for the log: one core outage fails the
// registration and the long-poll alike and is logged once; each 400
// error_code is a kind of its own.
func failureKind(err error) string {
	switch {
	case errors.Is(err, ErrInvalidRequest), errors.Is(err, ErrBudgetRejected):
		return failRejected + ":" + rejectionCode(err)
	case errors.Is(err, errDisabled):
		return failDisabled
	}
	return failUnavailable
}

// failed logs a failed request: once per kind of failure until the core
// answers again (one line per outage, per 400 error_code), and at most once
// per Options.WarnEvery per kind; nothing once ctx ended (Close, the
// caller).
func (p *Placement) failed(ctx context.Context, op string, err error) {
	if ctx.Err() != nil {
		return
	}
	every := p.c.opts.WarnEvery
	if every <= 0 {
		every = defaultWarnEvery
	}
	kind := failureKind(err)
	outage := kind == failUnavailable || kind == failDisabled
	now := p.clock.Now()
	p.mu.Lock()
	if p.streak[kind] {
		p.mu.Unlock()
		return
	}
	if last, seen := p.lastLog[kind]; seen && now.Sub(last) < every {
		p.mu.Unlock()
		return
	}
	p.streak[kind] = true
	p.lastLog[kind] = now
	if outage {
		p.failing = true
	}
	device := p.cur.Device
	p.mu.Unlock()
	fields := []zap.Field{zap.String("client", p.c.opts.Client), zap.String("group", p.spec.Group),
		zap.String("op", op), zap.String("device", device)}
	switch kind {
	case failDisabled:
		p.c.logger().Info("resource placement: scheduler disabled; keeping the current device", append(fields, zap.Error(err))...)
	case failUnavailable:
		p.c.logger().Warn("resource placement: core unreachable; keeping the current device", append(fields, zap.Error(err))...)
	default:
		fields = append(fields, zap.String("error_code", rejectionCode(err)), zap.Error(err))
		p.c.logger().Error("resource placement request rejected by the core", fields...)
	}
}

// recovered ends the failure streak when the core answers; it logs once
// that the core is reachable again after a logged outage.
func (p *Placement) recovered() {
	p.mu.Lock()
	was := p.failing
	p.failing = false
	clear(p.streak)
	p.mu.Unlock()
	if was {
		p.c.logger().Info("resource placement: core reachable again",
			zap.String("client", p.c.opts.Client), zap.String("group", p.spec.Group))
	}
}
