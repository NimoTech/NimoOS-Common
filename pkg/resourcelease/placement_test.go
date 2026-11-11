package resourcelease_test

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"

	rl "github.com/NimoTech/NimoOS-Common/pkg/resourcelease"
	"github.com/NimoTech/NimoOS-Common/pkg/resourcelease/leasetest"
)

const placementsPath = "/v1/resources/placements"

// placementGolden is testdata/placement_requests.json, shared with the
// Python SDK.
type placementGolden struct {
	Schema   int    `json:"schema"`
	Source   string `json:"source"`
	Register []struct {
		Name   string `json:"name"`
		Client string `json:"client"`
		Spec   struct {
			Group     string   `json:"group"`
			Weight    string   `json:"weight"`
			Caps      []string `json:"caps"`
			Estimates map[string]struct {
				RamMB  uint64 `json:"ram_mb"`
				VramMB uint64 `json:"vram_mb"`
			} `json:"estimates"`
			NoCPUWhenGPU bool   `json:"no_cpu_when_gpu"`
			LocalDefault string `json:"local_default"`
		} `json:"spec"`
		State struct {
			PID        int    `json:"pid"`
			Tier       string `json:"tier"`
			Active     bool   `json:"active"`
			Current    string `json:"current"`
			SharedWith string `json:"shared_with"`
		} `json:"state"`
		Method string          `json:"method"`
		Path   string          `json:"path"`
		Body   json.RawMessage `json:"body"`
	} `json:"register"`
	Assignment []struct {
		Name   string          `json:"name"`
		Client string          `json:"client"`
		Group  string          `json:"group"`
		Data   json.RawMessage `json:"data"`
	} `json:"assignment"`
	Poll []struct {
		Name       string `json:"name"`
		Client     string `json:"client"`
		Group      string `json:"group"`
		Generation int64  `json:"generation"`
		Method     string `json:"method"`
		Path       string `json:"path"`
		Query      string `json:"query"`
	} `json:"poll"`
	Ack []struct {
		Name   string `json:"name"`
		Client string `json:"client"`
		Group  string `json:"group"`
		Report struct {
			Generation     int64  `json:"generation"`
			Device         string `json:"device"`
			OK             bool   `json:"ok"`
			Error          string `json:"error"`
			BoundaryWaitMs int64  `json:"boundary_wait_ms"`
			LoadMs         int64  `json:"load_ms"`
			PauseMs        int64  `json:"pause_ms"`
			TotalMs        int64  `json:"total_ms"`
			FirstCompile   bool   `json:"first_compile"`
		} `json:"report"`
		Method string          `json:"method"`
		Path   string          `json:"path"`
		Body   json.RawMessage `json:"body"`
	} `json:"ack"`
	Delete []struct {
		Name   string          `json:"name"`
		Client string          `json:"client"`
		Group  string          `json:"group"`
		Method string          `json:"method"`
		Path   string          `json:"path"`
		Body   json.RawMessage `json:"body"`
	} `json:"delete"`
}

func loadPlacementGolden(t *testing.T) placementGolden {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", "placement_requests.json"))
	if err != nil {
		t.Fatal(err)
	}
	var g placementGolden
	dec := json.NewDecoder(strings.NewReader(string(b)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&g); err != nil {
		t.Fatalf("placement golden file: %v", err)
	}
	if g.Schema != 1 || len(g.Register) == 0 || len(g.Assignment) == 0 || len(g.Poll) == 0 || len(g.Ack) == 0 || len(g.Delete) == 0 {
		t.Fatalf("placement golden file: schema %d, %d register, %d assignment, %d poll, %d ack, %d delete",
			g.Schema, len(g.Register), len(g.Assignment), len(g.Poll), len(g.Ack), len(g.Delete))
	}
	return g
}

func generic(t *testing.T, raw json.RawMessage) any {
	t.Helper()
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		t.Fatal(err)
	}
	return v
}

// sameJSON compares a recorded body with a golden one field by field.
func sameJSON(t *testing.T, what string, got map[string]any, want any) {
	t.Helper()
	var g any
	if got != nil {
		g = got
	}
	if !reflect.DeepEqual(g, want) {
		gb, _ := json.Marshal(g)
		wb, _ := json.Marshal(want)
		t.Fatalf("%s mismatch\n got %s\nwant %s", what, gb, wb)
	}
}

func placementReqs(f *leasetest.FakeCore, method string) []leasetest.Recorded {
	return filter(f, method, func(p string) bool { return strings.HasPrefix(p, placementsPath+"/") })
}

func placementPuts(f *leasetest.FakeCore) []leasetest.Recorded {
	return placementReqs(f, http.MethodPut)
}

// bothParked waits until the registration loop and the long-poll loop both
// sleep on clk (during an outage neither has a request in flight), so the
// next Advance reaches a registration timer armed no later than now.
func bothParked(t *testing.T, clk *rl.FakeClockForTest) {
	t.Helper()
	eventually(t, 2*time.Second, func() bool { return clk.Waiters() >= 2 }, "the placement loops did not both wait on the clock")
}

// stepClock advances clk by step until total has passed, waiting before each
// step until some loop is parked on the clock (so every timer is armed
// against the time it was meant for).
func stepClock(t *testing.T, clk *rl.FakeClockForTest, total, step time.Duration) {
	t.Helper()
	for elapsed := time.Duration(0); elapsed < total; elapsed += step {
		eventually(t, 2*time.Second, func() bool { return clk.Waiters() >= 1 }, "no placement loop waits on the clock")
		clk.Advance(step)
	}
}

func ingestSpec() rl.PlacementSpec {
	return rl.PlacementSpec{
		Group:  "photos-ingest",
		Weight: "low",
		Caps:   []string{"gpu.0", "gpu.1", "cpu"},
		Estimates: map[string]rl.PlacementEstimate{
			"gpu.1": {RamMB: 300, VramMB: 2000},
			"cpu":   {RamMB: 2200},
		},
		LocalDefault: "cpu",
	}
}

func ingestState() rl.PlacementState {
	return rl.PlacementState{PID: 4242, Tier: rl.TierAutoBatch, Current: "cpu"}
}

func noChange(t *testing.T, p *rl.Placement, d time.Duration) {
	t.Helper()
	select {
	case a := <-p.Changes():
		t.Fatalf("unexpected change %+v", a)
	case <-time.After(d):
	}
}

func TestPlacementGoldenRequests(t *testing.T) {
	g := loadPlacementGolden(t)
	for _, reg := range g.Register {
		reg := reg
		t.Run(reg.Name, func(t *testing.T) {
			f := leasetest.New(t)
			opts := photosOpts(f)
			opts.Client = reg.Client
			c := newClient(t, opts)

			group := reg.Spec.Group
			spec := rl.PlacementSpec{
				Group: group, Weight: reg.Spec.Weight, Caps: reg.Spec.Caps,
				Estimates:    map[string]rl.PlacementEstimate{},
				NoCPUWhenGPU: reg.Spec.NoCPUWhenGPU, LocalDefault: reg.Spec.LocalDefault,
			}
			for k, e := range reg.Spec.Estimates {
				spec.Estimates[k] = rl.PlacementEstimate{RamMB: e.RamMB, VramMB: e.VramMB}
			}
			state := rl.PlacementState{
				PID: reg.State.PID, Tier: rl.Tier(reg.State.Tier), Active: reg.State.Active,
				Current: reg.State.Current, SharedWith: reg.State.SharedWith,
			}

			// The golden assignment of this group answers every placement
			// request, so the poll goes out with its generation.
			var data json.RawMessage
			var want rl.Assignment
			for _, a := range g.Assignment {
				if a.Client == reg.Client && a.Group == group {
					data = a.Data
					var m struct {
						Client, Group, Device, PCI, Reason string
						Generation                         int64
						BreakBeforeMake                    bool `json:"break_before_make"`
						Since                              string
					}
					if err := json.Unmarshal(a.Data, &m); err != nil {
						t.Fatal(err)
					}
					since, err := time.Parse(time.RFC3339, m.Since)
					if err != nil {
						t.Fatal(err)
					}
					want = rl.Assignment{Client: m.Client, Group: m.Group, Device: m.Device, PCI: m.PCI,
						Reason: m.Reason, Generation: m.Generation, BreakBeforeMake: m.BreakBeforeMake, Since: since}
				}
			}
			if data == nil {
				t.Fatalf("no golden assignment for %s/%s", reg.Client, group)
			}
			f.Respond(func(r leasetest.Recorded) (int, any, bool) {
				if !strings.HasPrefix(r.Path, placementsPath+"/") {
					return 0, nil, false
				}
				if r.Method == http.MethodDelete {
					return http.StatusNoContent, nil, true
				}
				return http.StatusOK, env(generic(t, data).(map[string]any)), true
			})

			p := c.Placement(spec, func() rl.PlacementState { return state })
			if cur := p.Current(); cur.Device != reg.Spec.LocalDefault || cur.Reason != rl.PlacementReasonNoCore {
				t.Fatalf("Current before any reply = %+v", cur)
			}
			clk := rl.NewFakeClockForTest()
			rl.SetPlacementClockForTest(p, clk)
			p.Start(context.Background())

			eventually(t, 2*time.Second, func() bool { return len(placementPuts(f)) == 1 }, "no registration")
			put := placementPuts(f)[0]
			if put.Method != reg.Method || put.Path != reg.Path || put.Query != "" {
				t.Fatalf("register %s %s?%s, want %s %s", put.Method, put.Path, put.Query, reg.Method, reg.Path)
			}
			sameJSON(t, "register body", put.Body, generic(t, reg.Body))

			eventually(t, 2*time.Second, func() bool { return p.Current().Generation == want.Generation }, "golden assignment not taken")
			if got := p.Current(); !reflect.DeepEqual(got, want) {
				t.Fatalf("Current = %+v, want %+v", got, want)
			}
			select {
			case a := <-p.Changes():
				if !reflect.DeepEqual(a, want) {
					t.Fatalf("change %+v, want %+v", a, want)
				}
			case <-time.After(2 * time.Second):
				t.Fatal("first assignment not published")
			}

			for _, pl := range g.Poll {
				if pl.Client != reg.Client || pl.Group != group {
					continue
				}
				eventually(t, 2*time.Second, func() bool { return len(placementReqs(f, http.MethodGet)) >= 1 }, "no long-poll")
				get := placementReqs(f, http.MethodGet)[0]
				if get.Method != pl.Method || get.Path != pl.Path || get.Query != pl.Query || get.Body != nil {
					t.Fatalf("poll %s %s?%s body %v, want %s %s?%s", get.Method, get.Path, get.Query, get.Body, pl.Method, pl.Path, pl.Query)
				}
			}

			for _, ack := range g.Ack {
				if ack.Client != reg.Client || ack.Group != group {
					continue
				}
				ms := func(v int64) time.Duration { return time.Duration(v) * time.Millisecond }
				r := ack.Report
				p.Ack(context.Background(), rl.MoveReport{
					Generation: r.Generation, Device: r.Device, OK: r.OK, Error: r.Error,
					BoundaryWait: ms(r.BoundaryWaitMs), Load: ms(r.LoadMs), Pause: ms(r.PauseMs),
					Total:        ms(r.TotalMs) + 400*time.Microsecond, // sub-millisecond parts are truncated
					FirstCompile: r.FirstCompile,
				})
				acks := placementReqs(f, http.MethodPost)
				if len(acks) != 1 {
					t.Fatalf("%d ack requests, want 1", len(acks))
				}
				if acks[0].Path != ack.Path || acks[0].Method != ack.Method || acks[0].Query != "" {
					t.Fatalf("ack %s %s, want %s %s", acks[0].Method, acks[0].Path, ack.Method, ack.Path)
				}
				sameJSON(t, "ack body", acks[0].Body, generic(t, ack.Body))
			}

			p.Close(context.Background())
			for _, del := range g.Delete {
				if del.Client != reg.Client || del.Group != group {
					continue
				}
				dels := placementReqs(f, http.MethodDelete)
				if len(dels) != 1 || dels[0].Path != del.Path || dels[0].Method != del.Method {
					t.Fatalf("deletes %+v, want one %s %s", dels, del.Method, del.Path)
				}
				sameJSON(t, "delete body", dels[0].Body, generic(t, del.Body))
			}
		})
	}
}

func TestPlacementLongPollDeliversLatest(t *testing.T) {
	f := leasetest.New(t)
	c := newClient(t, photosOpts(f))
	t.Cleanup(func() { c.Close(context.Background()) })
	p := c.Placement(ingestSpec(), ingestState)
	p.Start(context.Background())

	select {
	case a := <-p.Changes():
		if a.Generation != 1 || a.Device != "gpu.0" || a.Reason != rl.PlacementReasonStandard || a.Client != "photos" || a.Group != "photos-ingest" {
			t.Fatalf("first assignment %+v", a)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("first assignment not published")
	}

	if gen := f.AssignPlacement("photos", "photos-ingest", "gpu.1", rl.PlacementReasonEfficient); gen != 2 {
		t.Fatalf("generation %d, want 2", gen)
	}
	eventually(t, 2*time.Second, func() bool { return p.Current().Generation == 2 }, "generation 2 not delivered")
	// Nobody reads Changes: the writer must not block on it.
	if gen := f.AssignPlacement("photos", "photos-ingest", "cpu", rl.PlacementReasonYieldInteractive); gen != 3 {
		t.Fatalf("generation %d, want 3", gen)
	}
	eventually(t, 2*time.Second, func() bool { return p.Current().Generation == 3 }, "generation 3 not delivered")

	select {
	case a := <-p.Changes():
		if a.Generation != 3 || a.Device != "cpu" || a.Reason != rl.PlacementReasonYieldInteractive {
			t.Fatalf("latest change %+v, want generation 3 on cpu", a)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("no change published")
	}
	noChange(t, p, 100*time.Millisecond)

	var sawGen2 bool
	for _, r := range placementReqs(f, http.MethodGet) {
		if r.Query == "wait_for=change&generation=2&wait_ms=30000" {
			sawGen2 = true
		}
	}
	if !sawGen2 {
		t.Fatalf("no long-poll with generation=2: %+v", placementReqs(f, http.MethodGet))
	}
}

func TestPlacementReRegistersEvery20s(t *testing.T) {
	f := leasetest.New(t)
	c := newClient(t, photosOpts(f))
	t.Cleanup(func() { c.Close(context.Background()) })

	var mu sync.Mutex
	st := rl.PlacementState{PID: 4242, Tier: rl.TierAutoBatch}
	p := c.Placement(ingestSpec(), func() rl.PlacementState {
		mu.Lock()
		defer mu.Unlock()
		return st
	})
	clk := rl.NewFakeClockForTest()
	rl.SetPlacementClockForTest(p, clk)
	p.Start(context.Background())
	eventually(t, 2*time.Second, func() bool { return len(placementPuts(f)) == 1 }, "no registration")
	if b := placementPuts(f)[0].Body; b["active"] != false || b["current"] != "" {
		t.Fatalf("first registration %v", b)
	}

	mu.Lock()
	st.Active, st.Current, st.Tier = true, "gpu.1", rl.TierUserBatch
	mu.Unlock()
	stepClock(t, clk, 41*time.Second, time.Second)
	eventually(t, 2*time.Second, func() bool { return len(placementPuts(f)) >= 3 }, "fewer than 3 registrations in 41 s")
	time.Sleep(50 * time.Millisecond)
	puts := placementPuts(f)
	if len(puts) != 3 {
		t.Fatalf("%d registrations in 41 s, want 3 (t=0, 20, 40)", len(puts))
	}
	last := puts[len(puts)-1].Body
	if last["active"] != true || last["current"] != "gpu.1" || last["tier"] != "user_batch" {
		t.Fatalf("re-registration does not carry the latest state: %v", last)
	}
	if !f.Placement("photos", "photos-ingest").Registered {
		t.Fatal("fake core lost the registration")
	}
}

func TestPlacementOldCore404KeepsLocalDefault(t *testing.T) {
	f := leasetest.New(t)
	f.PlacementsUnsupported(true)
	opts := photosOpts(f)
	logs := observed(&opts)
	c := newClient(t, opts)
	p := c.Placement(ingestSpec(), ingestState)
	clk := rl.NewFakeClockForTest()
	rl.SetPlacementClockForTest(p, clk)
	p.Start(context.Background())

	eventually(t, 2*time.Second, func() bool { return len(placementPuts(f)) == 1 }, "no registration")
	eventually(t, 2*time.Second, func() bool { return p.Unsupported() }, "404 not taken as unsupported")
	want := rl.Assignment{Client: "photos", Group: "photos-ingest", Device: "cpu", Reason: rl.PlacementReasonNoCore}
	if got := p.Current(); !reflect.DeepEqual(got, want) {
		t.Fatalf("Current = %+v, want %+v", got, want)
	}
	for i := 0; i < 10; i++ {
		clk.Advance(time.Minute)
		time.Sleep(5 * time.Millisecond)
	}
	time.Sleep(50 * time.Millisecond)
	if n := len(f.Requests()); n != 1 {
		t.Fatalf("%d requests after a 404, want only the first registration: %+v", n, f.Requests())
	}
	if got := p.Current(); !reflect.DeepEqual(got, want) {
		t.Fatalf("Current = %+v, want %+v", got, want)
	}
	noChange(t, p, 50*time.Millisecond)
	p.Ack(context.Background(), rl.MoveReport{Generation: 1, Device: "cpu", OK: true})
	c.Close(context.Background())
	if n := len(f.Requests()); n != 1 {
		t.Fatalf("ack/close after a 404 sent requests: %+v", f.Requests())
	}
	for _, e := range logs.All() {
		if e.Level >= zapcore.WarnLevel {
			t.Fatalf("an old core is not a warning: %s", e.Message)
		}
	}
}

func TestPlacementCoreDownKeepsLastAssignment(t *testing.T) {
	f := leasetest.New(t)
	f.AssignPlacement("photos", "photos-ingest", "gpu.1", rl.PlacementReasonStandard)
	f.AssignPlacement("photos", "photos-ingest", "gpu.0", rl.PlacementReasonIGPUPriority)
	opts := photosOpts(f)
	logs := observed(&opts)
	c := newClient(t, opts)
	t.Cleanup(func() { c.Close(context.Background()) })
	p := c.Placement(ingestSpec(), ingestState)
	clk := rl.NewFakeClockForTest()
	rl.SetPlacementClockForTest(p, clk)
	p.Start(context.Background())

	eventually(t, 2*time.Second, func() bool { return p.Current().Generation == 2 }, "generation 2 not taken")
	if a := <-p.Changes(); a.Generation != 2 || a.Device != "gpu.0" {
		t.Fatalf("first change %+v", a)
	}
	eventually(t, 2*time.Second, func() bool { return len(placementReqs(f, http.MethodGet)) == 1 }, "no long-poll")

	f.Down(true)
	stepClock(t, clk, 4*time.Minute, time.Second)
	if got := p.Current(); got.Device != "gpu.0" || got.Generation != 2 || got.Reason != rl.PlacementReasonIGPUPriority {
		t.Fatalf("Current while the core is down = %+v, want the last assignment", got)
	}
	noChange(t, p, 50*time.Millisecond)
	warns := 0
	for _, e := range logs.All() {
		if e.Level >= zapcore.WarnLevel {
			warns++
		}
	}
	if warns > 1 {
		t.Fatalf("%d warnings in 4 min of a down core, want at most 1: %+v", warns, logs.All())
	}
	if p.Unsupported() {
		t.Fatal("an unreachable core is not an old core")
	}

	// The core comes back: the group registers again and keeps its device.
	n := len(placementPuts(f))
	f.Down(false)
	stepClock(t, clk, 21*time.Second, time.Second)
	eventually(t, 2*time.Second, func() bool { return len(placementPuts(f)) > n }, "no re-registration after the core came back")
	if got := p.Current(); got.Device != "gpu.0" || got.Generation != 2 {
		t.Fatalf("Current after the core came back = %+v", got)
	}
}

func TestPlacementCloseDeletes(t *testing.T) {
	f := leasetest.New(t)
	c := newClient(t, photosOpts(f))
	p := c.Placement(ingestSpec(), ingestState)
	p.Start(context.Background())
	eventually(t, 2*time.Second, func() bool { return f.Placement("photos", "photos-ingest").Registered }, "not registered")
	eventually(t, 2*time.Second, func() bool { return len(placementReqs(f, http.MethodGet)) == 1 }, "no long-poll")

	c.Close(context.Background())
	dels := placementReqs(f, http.MethodDelete)
	if len(dels) != 1 || dels[0].Path != placementsPath+"/photos/photos-ingest" {
		t.Fatalf("deletes after Client.Close: %+v", dels)
	}
	if f.Placement("photos", "photos-ingest").Registered {
		t.Fatal("group still registered after Close")
	}
	n := len(f.Requests())
	p.Close(context.Background())
	p.Start(context.Background())
	time.Sleep(50 * time.Millisecond)
	if len(f.Requests()) != n {
		t.Fatalf("requests after Close: %+v", f.Requests()[n:])
	}

	// A placement made after Close never sends anything.
	q := c.Placement(ingestSpec(), ingestState)
	q.Start(context.Background())
	time.Sleep(50 * time.Millisecond)
	if len(f.Requests()) != n {
		t.Fatalf("a placement of a closed client sent requests: %+v", f.Requests()[n:])
	}
	if cur := q.Current(); cur.Device != "cpu" || cur.Reason != rl.PlacementReasonNoCore {
		t.Fatalf("Current of a closed client's placement = %+v", cur)
	}
}

func TestPlacementGroupGoneReRegisters(t *testing.T) {
	f := leasetest.New(t)
	c := newClient(t, photosOpts(f))
	t.Cleanup(func() { c.Close(context.Background()) })
	p := c.Placement(ingestSpec(), ingestState)
	clk := rl.NewFakeClockForTest()
	rl.SetPlacementClockForTest(p, clk)
	p.Start(context.Background())
	eventually(t, 2*time.Second, func() bool { return len(placementReqs(f, http.MethodGet)) == 1 }, "no long-poll")

	// The core restarted and forgot the group: the pending long-poll ends
	// with 404 and the group registers again at once, without waiting for
	// the 20 s period.
	f.DropPlacement("photos", "photos-ingest")
	eventually(t, 2*time.Second, func() bool { return len(placementPuts(f)) == 2 }, "no immediate re-registration")
	if p.Unsupported() {
		t.Fatal("a 404 of the long-poll marked the core unsupported")
	}
}

func TestPlacementDisabledClientSendsNothing(t *testing.T) {
	f := leasetest.New(t)
	opts := photosOpts(f)
	opts.Disabled = true
	c := newClient(t, opts)
	var calls atomic.Int32
	p := c.Placement(ingestSpec(), func() rl.PlacementState { calls.Add(1); return ingestState() })
	p.Start(context.Background())
	time.Sleep(50 * time.Millisecond)
	p.Ack(context.Background(), rl.MoveReport{Generation: 1})
	p.Close(context.Background())
	if len(f.Requests()) != 0 {
		t.Fatalf("a disabled client sent %+v", f.Requests())
	}
	if cur := p.Current(); cur.Device != "cpu" || cur.Reason != rl.PlacementReasonNoCore {
		t.Fatalf("Current = %+v", cur)
	}
}

// placementLogs returns the placement log lines at level (message prefix
// "resource placement").
func placementLogs(logs *observer.ObservedLogs, level zapcore.Level) []observer.LoggedEntry {
	var out []observer.LoggedEntry
	for _, e := range logs.All() {
		if e.Level == level && strings.HasPrefix(e.Message, "resource placement") {
			out = append(out, e)
		}
	}
	return out
}

func noFailOpenWording(t *testing.T, logs *observer.ObservedLogs) {
	t.Helper()
	for _, e := range logs.All() {
		if strings.HasPrefix(e.Message, "resource placement") && strings.Contains(e.Message, "fail-open") {
			t.Fatalf("placement log uses the admission wording: %q", e.Message)
		}
	}
}

// A 400 to the registration is logged at Error with the core's error_code,
// once per code per Options.WarnEvery; a different code is logged too.
func TestPlacementRejectionLogsErrorCode(t *testing.T) {
	f := leasetest.New(t)
	opts := photosOpts(f)
	logs := observed(&opts)
	c := newClient(t, opts)
	t.Cleanup(func() { c.Close(context.Background()) })
	var code atomic.Value
	code.Store("npu_not_placeable")
	f.Respond(func(r leasetest.Recorded) (int, any, bool) {
		if r.Method != http.MethodPut || !strings.HasPrefix(r.Path, placementsPath+"/") {
			return 0, nil, false
		}
		return http.StatusBadRequest, map[string]any{"success": 4000, "message": "invalid placement", "error_code": code.Load()}, true
	})
	p := c.Placement(ingestSpec(), ingestState)
	clk := rl.NewFakeClockForTest()
	rl.SetPlacementClockForTest(p, clk)
	p.Start(context.Background())

	eventually(t, 2*time.Second, func() bool { return len(placementLogs(logs, zapcore.ErrorLevel)) == 1 }, "rejection not logged")
	// The same code again and again within WarnEvery: still one line.
	stepClock(t, clk, 2*time.Minute, time.Second)
	if n := len(placementPuts(f)); n < 5 {
		t.Fatalf("%d registrations in 2 min, want the group to keep trying", n)
	}
	code.Store("unknown_device")
	stepClock(t, clk, 21*time.Second, time.Second)
	eventually(t, 2*time.Second, func() bool { return len(placementLogs(logs, zapcore.ErrorLevel)) == 2 }, "a new error_code not logged")
	stepClock(t, clk, time.Minute, time.Second)
	time.Sleep(50 * time.Millisecond)
	errs := placementLogs(logs, zapcore.ErrorLevel)
	if len(errs) != 2 {
		t.Fatalf("%d rejection lines, want 2 (one per code): %+v", len(errs), errs)
	}
	for i, want := range []string{"npu_not_placeable", "unknown_device"} {
		if got := errs[i].ContextMap()["error_code"]; got != want {
			t.Fatalf("rejection %d error_code = %v, want %s (fields %v)", i, got, want, errs[i].ContextMap())
		}
	}
	if n := len(placementLogs(logs, zapcore.WarnLevel)); n != 0 {
		t.Fatalf("a rejection is not an unreachable core: %d warnings", n)
	}
	for _, e := range placementLogs(logs, zapcore.InfoLevel) {
		if strings.Contains(e.Message, "reachable again") {
			t.Fatalf("a rejection is not an outage: %q", e.Message)
		}
	}
	noFailOpenWording(t, logs)
	if p.Unsupported() {
		t.Fatal("a 400 is not an old core")
	}
}

// The fake core's own NPU check: its 400 code reaches the log.
func TestPlacementNPUCapRejectedWithCode(t *testing.T) {
	f := leasetest.New(t)
	opts := photosOpts(f)
	logs := observed(&opts)
	c := newClient(t, opts)
	t.Cleanup(func() { c.Close(context.Background()) })
	spec := ingestSpec()
	spec.Caps = []string{"npu.0", "cpu"}
	spec.Estimates = map[string]rl.PlacementEstimate{"cpu": {RamMB: 2200}}
	p := c.Placement(spec, ingestState)
	p.Start(context.Background())
	eventually(t, 2*time.Second, func() bool { return len(placementLogs(logs, zapcore.ErrorLevel)) == 1 }, "rejection not logged")
	e := placementLogs(logs, zapcore.ErrorLevel)[0]
	if got := e.ContextMap()["error_code"]; got != "npu_not_placeable" {
		t.Fatalf("error_code = %v, want npu_not_placeable (fields %v)", got, e.ContextMap())
	}
	if cur := p.Current(); cur.Device != "cpu" || cur.Reason != rl.PlacementReasonNoCore {
		t.Fatalf("Current = %+v, want the local default", cur)
	}
}

// One outage is one warning however long it lasts; the core coming back is
// one Info; the next outage warns again (once WarnEvery passed since the
// last warning).
func TestPlacementCoreDownWarnsOncePerOutage(t *testing.T) {
	f := leasetest.New(t)
	opts := photosOpts(f)
	// No keep-alive: f.Down cuts the open long-poll, but the fake server
	// keeps listening at its old address, and net/http silently replays an
	// idempotent GET whose reused connection was closed. The replay reached
	// the still-listening server and parked the long-poll loop in a real-time
	// long-poll for the whole fake outage, so which loops waited on the fake
	// clock depended on the transport. A fresh connection per request is
	// not replayed: the cut long-poll fails as it would on a real outage.
	opts.HTTPClient = &http.Client{Timeout: 35 * time.Second, Transport: &http.Transport{DisableKeepAlives: true}}
	logs := observed(&opts)
	c := newClient(t, opts)
	t.Cleanup(func() { c.Close(context.Background()) })
	p := c.Placement(ingestSpec(), ingestState)
	clk := rl.NewFakeClockForTest()
	rl.SetPlacementClockForTest(p, clk)
	p.Start(context.Background())
	eventually(t, 2*time.Second, func() bool { return len(placementReqs(f, http.MethodGet)) == 1 }, "no long-poll")

	warns := func() int { return len(placementLogs(logs, zapcore.WarnLevel)) }
	back := func() int {
		n := 0
		for _, e := range placementLogs(logs, zapcore.InfoLevel) {
			if strings.Contains(e.Message, "reachable again") {
				n++
			}
		}
		return n
	}

	f.Down(true)
	stepClock(t, clk, 12*time.Minute, 5*time.Second)
	eventually(t, 2*time.Second, func() bool { return warns() >= 1 }, "outage not logged")
	if n := warns(); n != 1 {
		t.Fatalf("%d warnings in one 12 min outage, want 1: %+v", n, placementLogs(logs, zapcore.WarnLevel))
	}

	// Recovery is only seen by the next registration (the long-poll answers
	// 204). stepClock advances as soon as any one loop waits on the clock,
	// so a registration still in flight from the outage would re-arm its
	// 20 s timer after part of the window was already stepped, and the
	// window would end before it fires. Let both loops park first.
	bothParked(t, clk)
	f.Down(false)
	stepClock(t, clk, 21*time.Second, time.Second)
	eventually(t, 2*time.Second, func() bool { return back() == 1 }, "recovery not logged")

	f.Down(true)
	stepClock(t, clk, 12*time.Minute, 5*time.Second)
	eventually(t, 2*time.Second, func() bool { return warns() >= 2 }, "second outage not logged")
	if n := warns(); n != 2 {
		t.Fatalf("%d warnings in two outages, want 2", n)
	}
	bothParked(t, clk)
	f.Down(false)
	stepClock(t, clk, 21*time.Second, time.Second)
	eventually(t, 2*time.Second, func() bool { return back() == 2 }, "second recovery not logged")
	noFailOpenWording(t, logs)
}

// The placement warning and the client's admission fail-open warning have
// separate throttles: one outage logs both, in either order.
func TestPlacementWarningDoesNotSwallowAdmissionWarning(t *testing.T) {
	f := leasetest.New(t)
	opts := photosOpts(f)
	opts.Retry = rl.RetryPolicy{Backoff: []time.Duration{time.Millisecond}, Cooldown: time.Millisecond}
	logs := observed(&opts)
	c := newClient(t, opts)
	t.Cleanup(func() { c.Close(context.Background()) })
	p := c.Placement(ingestSpec(), ingestState)
	clk := rl.NewFakeClockForTest()
	rl.SetPlacementClockForTest(p, clk)
	p.Start(context.Background())
	eventually(t, 2*time.Second, func() bool { return len(placementReqs(f, http.MethodGet)) == 1 }, "no long-poll")

	f.Down(true)
	if res := c.Acquire(context.Background(), req(-1)); res.Outcome != rl.OutcomeFailOpen {
		t.Fatalf("acquire on a down core: %+v", res)
	}
	if n := failOpenWarns(logs); n != 1 {
		t.Fatalf("%d admission fail-open warnings, want 1", n)
	}
	stepClock(t, clk, time.Minute, time.Second)
	eventually(t, 2*time.Second, func() bool { return len(placementLogs(logs, zapcore.WarnLevel)) == 1 },
		"the admission warning swallowed the placement warning")
	if n := failOpenWarns(logs); n != 1 {
		t.Fatalf("the placement warning changed the admission count: %d", n)
	}
	noFailOpenWording(t, logs)
}

// A placement without a group is refused: it logs an Error, sends nothing
// (an empty group would 404 and look like an older core) and stays on the
// local default.
func TestPlacementEmptyGroupRefused(t *testing.T) {
	for _, group := range []string{"", "  "} {
		f := leasetest.New(t)
		opts := photosOpts(f)
		logs := observed(&opts)
		c := newClient(t, opts)
		spec := ingestSpec()
		spec.Group = group
		var calls atomic.Int32
		p := c.Placement(spec, func() rl.PlacementState { calls.Add(1); return ingestState() })
		if n := len(logs.FilterLevelExact(zapcore.ErrorLevel).All()); n != 1 {
			t.Fatalf("group %q: %d Error lines from Placement, want 1", group, n)
		}
		p.Start(context.Background())
		if n := len(logs.FilterLevelExact(zapcore.ErrorLevel).All()); n != 2 {
			t.Fatalf("group %q: %d Error lines after Start, want 2", group, n)
		}
		time.Sleep(50 * time.Millisecond)
		p.Ack(context.Background(), rl.MoveReport{Generation: 1, Device: "cpu", OK: true})
		want := rl.Assignment{Client: "photos", Group: group, Device: "cpu", Reason: rl.PlacementReasonNoCore}
		if got := p.Current(); !reflect.DeepEqual(got, want) {
			t.Fatalf("group %q: Current = %+v, want %+v", group, got, want)
		}
		if p.Unsupported() {
			t.Fatalf("group %q: an empty group is not an older core", group)
		}
		p.Close(context.Background())
		c.Close(context.Background())
		if n := len(f.Requests()); n != 0 {
			t.Fatalf("group %q: sent %+v", group, f.Requests())
		}
		if calls.Load() != 0 {
			t.Fatalf("group %q: state read %d times", group, calls.Load())
		}
	}
}

// ---- 3B2-1: capability details and raw estimates, negotiated with the core ----

const overviewPath = "/v1/resources/overview"

// placementV2Golden is testdata/placement_v2_body.json.
type placementV2Golden struct {
	Schema int    `json:"schema"`
	Source string `json:"source"`
	Cases  []struct {
		Name     string   `json:"name"`
		Client   string   `json:"client"`
		Features []string `json:"features"`
		Spec     struct {
			Group     string   `json:"group"`
			Weight    string   `json:"weight"`
			Caps      []string `json:"caps"`
			Estimates map[string]struct {
				RamMB  uint64 `json:"ram_mb"`
				VramMB uint64 `json:"vram_mb"`
			} `json:"estimates"`
			NoCPUWhenGPU bool   `json:"no_cpu_when_gpu"`
			LocalDefault string `json:"local_default"`
		} `json:"spec"`
		State struct {
			PID        int    `json:"pid"`
			Tier       string `json:"tier"`
			Active     bool   `json:"active"`
			Current    string `json:"current"`
			SharedWith string `json:"shared_with"`
		} `json:"state"`
		Details struct {
			CapDetails []struct {
				Device      string            `json:"device"`
				Runtime     string            `json:"runtime"`
				Threshold   string            `json:"threshold"`
				Members     map[string]string `json:"members"`
				Fingerprint string            `json:"fingerprint"`
				LastError   string            `json:"last_error"`
				UnitsPerMin float64           `json:"units_per_min"`
			} `json:"cap_details"`
			RawEstimates map[string]struct {
				HostMB   uint64 `json:"host_mb"`
				DeviceMB uint64 `json:"device_mb"`
			} `json:"raw_estimates"`
		} `json:"details"`
		Method string          `json:"method"`
		Path   string          `json:"path"`
		Body   json.RawMessage `json:"body"`
	} `json:"cases"`
}

func loadPlacementV2Golden(t *testing.T) placementV2Golden {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", "placement_v2_body.json"))
	if err != nil {
		t.Fatal(err)
	}
	var g placementV2Golden
	dec := json.NewDecoder(strings.NewReader(string(b)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&g); err != nil {
		t.Fatalf("placement v2 golden file: %v", err)
	}
	if g.Schema != 1 || len(g.Cases) < 3 {
		t.Fatalf("placement v2 golden file: schema %d, %d cases", g.Schema, len(g.Cases))
	}
	return g
}

func overviewGets(f *leasetest.FakeCore) []leasetest.Recorded {
	return filter(f, http.MethodGet, func(p string) bool { return p == overviewPath })
}

// detailedSpec is ingestSpec with capability details and raw estimates.
func detailedSpec(details func() rl.PlacementDetails) rl.PlacementSpec {
	s := ingestSpec()
	s.Details = details
	return s
}

func ingestDetails() rl.PlacementDetails {
	return rl.PlacementDetails{
		CapDetails: []rl.CapDetail{{
			Device: "gpu.0", Runtime: "ort-openvino", Threshold: rl.CapAvailable,
			Members:     map[string]string{"clip_visual": rl.CapAvailable, "face": rl.CapLoadable, "ocr": rl.CapAvailable},
			Fingerprint: "sha256:" + strings.Repeat("ab", 32), UnitsPerMin: 12.5,
		}},
		RawEstimates: map[string]rl.RawEstimate{"gpu.1": {HostMB: 300, DeviceMB: 2000}, "cpu": {HostMB: 2200}},
	}
}

func hasDetails(body map[string]any) bool {
	_, cd := body["cap_details"]
	_, re := body["raw_estimates"]
	return cd || re
}

// startGoldenV2 registers the group of one golden case and returns the
// first PUT once it is recorded.
func runV2Case(t *testing.T, g placementV2Golden, i int) (leasetest.Recorded, *rl.Placement, *leasetest.FakeCore) {
	t.Helper()
	tc := g.Cases[i]
	f := leasetest.New(t)
	f.SetPlacementFeatures(tc.Features...)
	opts := photosOpts(f)
	opts.Client = tc.Client
	c := newClient(t, opts)
	t.Cleanup(func() { c.Close(context.Background()) })
	spec := rl.PlacementSpec{
		Group: tc.Spec.Group, Weight: tc.Spec.Weight, Caps: tc.Spec.Caps,
		Estimates:    map[string]rl.PlacementEstimate{},
		NoCPUWhenGPU: tc.Spec.NoCPUWhenGPU, LocalDefault: tc.Spec.LocalDefault,
	}
	for k, e := range tc.Spec.Estimates {
		spec.Estimates[k] = rl.PlacementEstimate{RamMB: e.RamMB, VramMB: e.VramMB}
	}
	var d rl.PlacementDetails
	for _, cd := range tc.Details.CapDetails {
		d.CapDetails = append(d.CapDetails, rl.CapDetail{
			Device: cd.Device, Runtime: cd.Runtime, Threshold: cd.Threshold, Members: cd.Members,
			Fingerprint: cd.Fingerprint, LastError: cd.LastError, UnitsPerMin: cd.UnitsPerMin,
		})
	}
	if tc.Details.RawEstimates != nil {
		d.RawEstimates = map[string]rl.RawEstimate{}
		for k, e := range tc.Details.RawEstimates {
			d.RawEstimates[k] = rl.RawEstimate{HostMB: e.HostMB, DeviceMB: e.DeviceMB}
		}
	}
	spec.Details = func() rl.PlacementDetails { return d }
	state := rl.PlacementState{
		PID: tc.State.PID, Tier: rl.Tier(tc.State.Tier), Active: tc.State.Active,
		Current: tc.State.Current, SharedWith: tc.State.SharedWith,
	}
	p := c.Placement(spec, func() rl.PlacementState { return state })
	p.Start(context.Background())
	eventually(t, 2*time.Second, func() bool { return len(placementPuts(f)) >= 1 }, "no registration")
	put := placementPuts(f)[0]
	if put.Method != tc.Method || put.Path != tc.Path {
		t.Fatalf("register %s %s, want %s %s", put.Method, put.Path, tc.Method, tc.Path)
	}
	if n := len(overviewGets(f)); n != 1 {
		t.Fatalf("%d overview reads before the registration, want 1", n)
	}
	eventually(t, 2*time.Second, func() bool { return p.Current().Reason == rl.PlacementReasonStandard }, "registration not accepted")
	return put, p, f
}

// An older core (no placement.features in the overview) gets the 3B1 body,
// byte for byte, whatever the service's Details say; a spec without Details
// never reads the overview at all.
func TestPlacementSendsLegacyBodyWithoutFeatures(t *testing.T) {
	g := loadPlacementV2Golden(t)
	b1 := loadPlacementGolden(t)
	idx := -1
	for i, tc := range g.Cases {
		if len(tc.Features) == 0 {
			idx = i
		}
	}
	if idx < 0 {
		t.Fatal("no older-core case in the v2 golden file")
	}
	put, _, _ := runV2Case(t, g, idx)
	sameJSON(t, "legacy register body", put.Body, generic(t, g.Cases[idx].Body))
	if hasDetails(put.Body) {
		t.Fatalf("an older core got the new fields: %v", put.Body)
	}
	// Byte for byte the body the 3B1 SDK sends for this group (encoding/json
	// of the golden map: sorted keys, same numbers).
	var want json.RawMessage
	for _, reg := range b1.Register {
		if reg.Client == g.Cases[idx].Client && reg.Spec.Group == g.Cases[idx].Spec.Group {
			want = reg.Body
		}
	}
	if want == nil {
		t.Fatal("no 3B1 golden registration for the older-core case")
	}
	wantBytes, err := json.Marshal(generic(t, want))
	if err != nil {
		t.Fatal(err)
	}
	if string(put.Raw) != string(wantBytes) {
		t.Fatalf("legacy body bytes differ from 3B1\n got %s\nwant %s", put.Raw, wantBytes)
	}

	t.Run("no Details, no overview read", func(t *testing.T) {
		f := leasetest.New(t)
		f.SetPlacementFeatures(rl.PlacementFeatureCapDetails, rl.PlacementFeatureRawEstimates)
		c := newClient(t, photosOpts(f))
		t.Cleanup(func() { c.Close(context.Background()) })
		p := c.Placement(ingestSpec(), ingestState)
		clk := rl.NewFakeClockForTest()
		rl.SetPlacementClockForTest(p, clk)
		p.Start(context.Background())
		eventually(t, 2*time.Second, func() bool { return len(placementPuts(f)) == 1 }, "no registration")
		stepClock(t, clk, 6*time.Minute, 20*time.Second)
		eventually(t, 2*time.Second, func() bool { return len(placementPuts(f)) >= 10 }, "group not renewed")
		if n := len(overviewGets(f)); n != 0 {
			t.Fatalf("a placement without Details read the overview %d times", n)
		}
		for _, put := range placementPuts(f) {
			if hasDetails(put.Body) {
				t.Fatalf("a placement without Details sent new fields: %v", put.Body)
			}
		}
	})

	t.Run("empty Details on a featured core", func(t *testing.T) {
		f := leasetest.New(t)
		f.SetPlacementFeatures(rl.PlacementFeatureCapDetails, rl.PlacementFeatureRawEstimates)
		c := newClient(t, photosOpts(f))
		t.Cleanup(func() { c.Close(context.Background()) })
		p := c.Placement(detailedSpec(func() rl.PlacementDetails { return rl.PlacementDetails{} }), ingestState)
		p.Start(context.Background())
		eventually(t, 2*time.Second, func() bool { return len(placementPuts(f)) == 1 }, "no registration")
		if body := placementPuts(f)[0].Body; hasDetails(body) {
			t.Fatalf("empty details were sent: %v", body)
		}
	})
}

// A core declaring the features gets the fields it declared, as in the
// golden file.
func TestPlacementSendsDetailsWhenFeatured(t *testing.T) {
	g := loadPlacementV2Golden(t)
	n := 0
	for i, tc := range g.Cases {
		if len(tc.Features) == 0 {
			continue
		}
		n++
		t.Run(tc.Name, func(t *testing.T) {
			put, _, f := runV2Case(t, g, i)
			sameJSON(t, "register body", put.Body, generic(t, tc.Body))
			info := f.Placement(tc.Client, tc.Spec.Group)
			if !info.Registered {
				t.Fatal("the featured core did not take the registration")
			}
		})
	}
	if n < 2 {
		t.Fatalf("%d featured golden cases, want 2", n)
	}

	t.Run("raw estimates outside caps are dropped", func(t *testing.T) {
		f := leasetest.New(t)
		f.SetPlacementFeatures(rl.PlacementFeatureCapDetails, rl.PlacementFeatureRawEstimates)
		c := newClient(t, photosOpts(f))
		t.Cleanup(func() { c.Close(context.Background()) })
		d := ingestDetails()
		d.RawEstimates["gpu.7"] = rl.RawEstimate{HostMB: 1}
		p := c.Placement(detailedSpec(func() rl.PlacementDetails { return d }), ingestState)
		p.Start(context.Background())
		eventually(t, 2*time.Second, func() bool { return p.Current().Reason == rl.PlacementReasonStandard }, "registration refused")
		raw, _ := placementPuts(f)[0].Body["raw_estimates"].(map[string]any)
		if _, ok := raw["gpu.7"]; ok || len(raw) != 2 {
			t.Fatalf("raw_estimates = %v, want gpu.1 and cpu only", raw)
		}
	})

	t.Run("details are read before every registration", func(t *testing.T) {
		f := leasetest.New(t)
		f.SetPlacementFeatures(rl.PlacementFeatureCapDetails)
		c := newClient(t, photosOpts(f))
		t.Cleanup(func() { c.Close(context.Background()) })
		var calls atomic.Int32
		p := c.Placement(detailedSpec(func() rl.PlacementDetails {
			d := ingestDetails()
			d.CapDetails[0].LastError = "attempt " + string(rune('0'+calls.Add(1)))
			return d
		}), ingestState)
		clk := rl.NewFakeClockForTest()
		rl.SetPlacementClockForTest(p, clk)
		p.Start(context.Background())
		eventually(t, 2*time.Second, func() bool { return len(placementPuts(f)) == 1 }, "no registration")
		stepClock(t, clk, 20*time.Second, 20*time.Second)
		eventually(t, 2*time.Second, func() bool { return len(placementPuts(f)) == 2 }, "no renewal")
		for i, put := range placementPuts(f) {
			cds, _ := put.Body["cap_details"].([]any)
			if len(cds) != 1 || cds[0].(map[string]any)["last_error"] != "attempt "+string(rune('1'+i)) {
				t.Fatalf("PUT %d cap_details = %v", i, put.Body["cap_details"])
			}
		}
	})

	t.Run("a panicking Details callback sends the legacy body", func(t *testing.T) {
		f := leasetest.New(t)
		f.SetPlacementFeatures(rl.PlacementFeatureCapDetails, rl.PlacementFeatureRawEstimates)
		opts := photosOpts(f)
		logs := observed(&opts)
		c := newClient(t, opts)
		t.Cleanup(func() { c.Close(context.Background()) })
		p := c.Placement(detailedSpec(func() rl.PlacementDetails { panic("capability table broken") }), ingestState)
		p.Start(context.Background())
		eventually(t, 2*time.Second, func() bool { return p.Current().Reason == rl.PlacementReasonStandard }, "registration lost")
		if body := placementPuts(f)[0].Body; hasDetails(body) {
			t.Fatalf("details sent after a panic: %v", body)
		}
		if n := len(placementLogs(logs, zapcore.ErrorLevel)); n != 1 {
			t.Fatalf("%d error lines for the panicking callback, want 1", n)
		}
	})
}

// An older core refuses the new fields with 400 invalid_body: the same round
// registers again with the legacy body, the next 10 min send only the legacy
// body (one warning), then the new body is tried again.
func TestPlacementFallsBackToLegacyBodyOn400(t *testing.T) {
	f := leasetest.New(t)
	f.SetPlacementFeatures(rl.PlacementFeatureCapDetails, rl.PlacementFeatureRawEstimates)
	f.Respond(func(r leasetest.Recorded) (int, any, bool) {
		if r.Method == http.MethodPut && hasDetails(r.Body) {
			return http.StatusBadRequest, map[string]any{"success": 4000, "message": "invalid placement body: json: unknown field \"cap_details\"", "error_code": "invalid_body"}, true
		}
		return 0, nil, false
	})
	opts := photosOpts(f)
	logs := observed(&opts)
	c := newClient(t, opts)
	t.Cleanup(func() { c.Close(context.Background()) })
	p := c.Placement(detailedSpec(ingestDetails), ingestState)
	clk := rl.NewFakeClockForTest()
	rl.SetPlacementClockForTest(p, clk)
	p.Start(context.Background())

	// Same round: refused new body, accepted legacy body.
	eventually(t, 2*time.Second, func() bool { return p.Current().Reason == rl.PlacementReasonStandard }, "the round did not register")
	puts := placementPuts(f)
	if len(puts) != 2 || !hasDetails(puts[0].Body) || hasDetails(puts[1].Body) {
		t.Fatalf("first round PUTs = %v, want new body then legacy body", puts)
	}
	if !f.Placement("photos", "photos-ingest").Registered {
		t.Fatal("the legacy body did not register")
	}
	if n := len(placementLogs(logs, zapcore.ErrorLevel)); n != 0 {
		t.Fatalf("the fallback logged %d errors", n)
	}

	// Just under 10 min: legacy bodies only, and no overview read (the
	// features do not matter while the hold runs).
	stepClock(t, clk, 9*time.Minute+50*time.Second, 10*time.Second)
	eventually(t, 2*time.Second, func() bool { return len(placementPuts(f)) >= 2+29 }, "group not renewed")
	puts = placementPuts(f)
	for i, put := range puts[1:] {
		if hasDetails(put.Body) {
			t.Fatalf("PUT %d within 10 min carried the new fields", i+1)
		}
	}
	if n := len(overviewGets(f)); n != 1 {
		t.Fatalf("%d overview reads during the legacy hold, want only the first", n)
	}
	if n := len(placementLogs(logs, zapcore.WarnLevel)); n != 1 {
		t.Fatalf("%d warnings in the legacy period, want 1", n)
	}

	// After 10 min the new body is tried again (and refused again).
	before := len(puts)
	stepClock(t, clk, 30*time.Second, 10*time.Second)
	eventually(t, 2*time.Second, func() bool {
		for _, put := range placementPuts(f)[before:] {
			if hasDetails(put.Body) {
				return true
			}
		}
		return false
	}, "the new body was not tried again after 10 min")
	if n := len(overviewGets(f)); n != 2 {
		t.Fatalf("%d overview reads, want the expired cache read again once the hold ended", n)
	}
	// The second refusal starts a new hold: one more warning, not an error.
	eventually(t, 2*time.Second, func() bool { return len(placementLogs(logs, zapcore.WarnLevel)) == 2 }, "no warning for the second hold")
	if n := len(placementLogs(logs, zapcore.ErrorLevel)); n != 0 {
		t.Fatalf("the fallback logged %d errors", n)
	}
	if cur := p.Current(); cur.Reason != rl.PlacementReasonStandard || cur.Device != "gpu.0" {
		t.Fatalf("Current = %+v", cur)
	}
	noFailOpenWording(t, logs)
}

// Only invalid_body / invalid_placement to a body with new fields fall
// back: another 400 code is a rejection as before (logged, retried next
// round with the same body), and either code to a legacy body is not
// retried within the round.
func TestPlacement400OtherCodeNotFallback(t *testing.T) {
	for _, tc := range []struct {
		name     string
		features []string
		code     string
	}{
		{"npu_not_placeable to the new body", []string{rl.PlacementFeatureCapDetails, rl.PlacementFeatureRawEstimates}, "npu_not_placeable"},
		{"invalid_placement to the legacy body", nil, "invalid_placement"},
		{"unknown_device to the new body", []string{rl.PlacementFeatureCapDetails}, "unknown_device"},
		{"invalid_body to the legacy body", nil, "invalid_body"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := leasetest.New(t)
			f.SetPlacementFeatures(tc.features...)
			f.Respond(func(r leasetest.Recorded) (int, any, bool) {
				if r.Method == http.MethodPut {
					return http.StatusBadRequest, map[string]any{"success": 4000, "message": "refused", "error_code": tc.code}, true
				}
				return 0, nil, false
			})
			opts := photosOpts(f)
			logs := observed(&opts)
			c := newClient(t, opts)
			t.Cleanup(func() { c.Close(context.Background()) })
			p := c.Placement(detailedSpec(ingestDetails), ingestState)
			clk := rl.NewFakeClockForTest()
			rl.SetPlacementClockForTest(p, clk)
			p.Start(context.Background())

			eventually(t, 2*time.Second, func() bool { return len(placementLogs(logs, zapcore.ErrorLevel)) == 1 }, "rejection not logged")
			eventually(t, 2*time.Second, func() bool { return clk.Waiters() >= 1 }, "register loop not waiting")
			time.Sleep(50 * time.Millisecond)
			if n := len(placementPuts(f)); n != 1 {
				t.Fatalf("%d PUTs in the first round, want 1 (no fallback)", n)
			}
			if got := placementLogs(logs, zapcore.ErrorLevel)[0].ContextMap()["error_code"]; got != tc.code {
				t.Fatalf("error_code = %v, want %s", got, tc.code)
			}
			stepClock(t, clk, 20*time.Second, 20*time.Second)
			eventually(t, 2*time.Second, func() bool { return len(placementPuts(f)) == 2 }, "no second round")
			puts := placementPuts(f)
			if hasDetails(puts[0].Body) != (len(tc.features) > 0) || hasDetails(puts[1].Body) != hasDetails(puts[0].Body) {
				t.Fatalf("PUT bodies changed without a fallback: %v / %v", puts[0].Body, puts[1].Body)
			}
			if n := len(placementLogs(logs, zapcore.WarnLevel)); n != 0 {
				t.Fatalf("%d warnings, want none", n)
			}
		})
	}
}

// The core's features are read from the overview and cached 5 min; a failed
// read keeps the last answer (empty before any) and is retried no sooner
// than a minute later.
func TestCoreFeaturesCached(t *testing.T) {
	f := leasetest.New(t)
	var fail atomic.Bool
	f.Respond(func(r leasetest.Recorded) (int, any, bool) {
		if r.Path == overviewPath && fail.Load() {
			return http.StatusInternalServerError, map[string]any{"success": 500}, true
		}
		return 0, nil, false
	})
	c := newClient(t, photosOpts(f))
	t.Cleanup(func() { c.Close(context.Background()) })
	ctx := context.Background()
	t0 := time.Date(2026, 11, 4, 10, 0, 0, 0, time.UTC)
	same := func(got []string, want ...string) bool { return strings.Join(got, ",") == strings.Join(want, ",") }

	// A failure before any answer: nothing declared.
	fail.Store(true)
	if got := rl.CoreFeaturesForTest(c, ctx, t0); len(got) != 0 {
		t.Fatalf("features after a failed first read = %v", got)
	}
	if got := rl.CoreFeaturesForTest(c, ctx, t0.Add(30*time.Second)); len(got) != 0 || len(overviewGets(f)) != 1 {
		t.Fatalf("a failed read was retried within a minute (%d reads)", len(overviewGets(f)))
	}
	fail.Store(false)
	f.SetPlacementFeatures(rl.PlacementFeatureCapDetails, rl.PlacementFeatureRawEstimates)
	if got := rl.CoreFeaturesForTest(c, ctx, t0.Add(time.Minute)); !same(got, "cap_details", "raw_estimates") || len(overviewGets(f)) != 2 {
		t.Fatalf("features = %v after %d reads", got, len(overviewGets(f)))
	}
	t1 := t0.Add(time.Minute)

	// Cached for 5 min.
	f.SetPlacementFeatures(rl.PlacementFeatureCapDetails)
	if got := rl.CoreFeaturesForTest(c, ctx, t1.Add(4*time.Minute+59*time.Second)); !same(got, "cap_details", "raw_estimates") || len(overviewGets(f)) != 2 {
		t.Fatalf("cache not used: %v after %d reads", got, len(overviewGets(f)))
	}
	if got := rl.CoreFeaturesForTest(c, ctx, t1.Add(5*time.Minute)); !same(got, "cap_details") || len(overviewGets(f)) != 3 {
		t.Fatalf("cache not refreshed after 5 min: %v after %d reads", got, len(overviewGets(f)))
	}
	t2 := t1.Add(5 * time.Minute)

	// A failed refresh keeps the last answer.
	fail.Store(true)
	if got := rl.CoreFeaturesForTest(c, ctx, t2.Add(5*time.Minute)); !same(got, "cap_details") || len(overviewGets(f)) != 4 {
		t.Fatalf("failed refresh: %v after %d reads", got, len(overviewGets(f)))
	}
	// An older core: no features at all.
	fail.Store(false)
	f.SetPlacementFeatures()
	if got := rl.CoreFeaturesForTest(c, ctx, t2.Add(6*time.Minute)); len(got) != 0 || len(overviewGets(f)) != 5 {
		t.Fatalf("older core: %v after %d reads", got, len(overviewGets(f)))
	}
}

// The reasons the core adds in 3B2-1 come with a device and reach the
// service unchanged.
func TestNewReasonsPassThrough(t *testing.T) {
	if rl.PlacementReasonNeverFits != "never_fits" || rl.PlacementReasonNoCapableGPU != "no_capable_gpu" {
		t.Fatalf("reason constants %q %q", rl.PlacementReasonNeverFits, rl.PlacementReasonNoCapableGPU)
	}
	f := leasetest.New(t)
	c := newClient(t, photosOpts(f))
	t.Cleanup(func() { c.Close(context.Background()) })
	f.AssignPlacement("photos", "photos-ingest", "cpu", rl.PlacementReasonNeverFits)
	p := c.Placement(ingestSpec(), ingestState)
	p.Start(context.Background())
	select {
	case a := <-p.Changes():
		if a.Device != "cpu" || a.Reason != rl.PlacementReasonNeverFits {
			t.Fatalf("first change %+v", a)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("no first assignment")
	}
	gen := f.AssignPlacement("photos", "photos-ingest", "cpu", rl.PlacementReasonNoCapableGPU)
	select {
	case a := <-p.Changes():
		if a.Device != "cpu" || a.Reason != rl.PlacementReasonNoCapableGPU || a.Generation != gen {
			t.Fatalf("second change %+v", a)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no second assignment")
	}
	if cur := p.Current(); cur.Reason != rl.PlacementReasonNoCapableGPU {
		t.Fatalf("Current = %+v", cur)
	}
}

// G1: bad details (400 invalid_placement to a body carrying them) must not
// keep the group unregistered: the same round registers without details,
// the group sends none for 10 min (one Error with the group and the core's
// detail), then tries them again. Other groups of the client keep theirs.
func TestPlacementDropsDetailsOn400InvalidPlacement(t *testing.T) {
	f := leasetest.New(t)
	f.SetPlacementFeatures(rl.PlacementFeatureCapDetails, rl.PlacementFeatureRawEstimates)
	const detail = `invalid_placement: cap_details member "ocr" state "maybe"`
	f.Respond(func(r leasetest.Recorded) (int, any, bool) {
		if r.Method == http.MethodPut && strings.HasSuffix(r.Path, "/photos-ingest") && hasDetails(r.Body) {
			return http.StatusBadRequest, map[string]any{"success": 4000, "message": detail, "error_code": "invalid_placement"}, true
		}
		return 0, nil, false
	})
	opts := photosOpts(f)
	logs := observed(&opts)
	c := newClient(t, opts)
	t.Cleanup(func() { c.Close(context.Background()) })
	p := c.Placement(detailedSpec(ingestDetails), ingestState)
	clk := rl.NewFakeClockForTest()
	rl.SetPlacementClockForTest(p, clk)
	otherSpec := detailedSpec(ingestDetails)
	otherSpec.Group = "photos-other"
	other := c.Placement(otherSpec, ingestState)
	oclk := rl.NewFakeClockForTest()
	rl.SetPlacementClockForTest(other, oclk)
	p.Start(context.Background())

	groupPuts := func(group string) []leasetest.Recorded {
		var out []leasetest.Recorded
		for _, put := range placementPuts(f) {
			if strings.HasSuffix(put.Path, "/"+group) {
				out = append(out, put)
			}
		}
		return out
	}

	// Same round: refused details, accepted registration without them.
	eventually(t, 2*time.Second, func() bool { return p.Current().Reason == rl.PlacementReasonStandard }, "the round did not register")
	puts := groupPuts("photos-ingest")
	if len(puts) != 2 || !hasDetails(puts[0].Body) || hasDetails(puts[1].Body) {
		t.Fatalf("first round PUTs = %v, want with then without details", puts)
	}
	// Without details the body is the new format minus the two fields,
	// which is byte for byte the legacy body.
	var keys []string
	for k := range puts[1].Body {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	if got := strings.Join(keys, ","); got != "active,caps,current,estimates,no_cpu_when_gpu,pid,shared_with,tier,weight" {
		t.Fatalf("resent body keys = %s", got)
	}
	if !f.Placement("photos", "photos-ingest").Registered {
		t.Fatal("the registration without details was not taken")
	}
	errs := placementLogs(logs, zapcore.ErrorLevel)
	if len(errs) != 1 {
		t.Fatalf("%d error lines, want 1: %+v", len(errs), errs)
	}
	if m := errs[0].ContextMap(); m["group"] != "photos-ingest" || m["detail"] != detail || m["error_code"] != "invalid_placement" {
		t.Fatalf("error fields = %v", m)
	}
	if n := len(placementLogs(logs, zapcore.WarnLevel)); n != 0 {
		t.Fatalf("%d warnings, want none", n)
	}

	// Another group of the same client keeps sending its details.
	other.Start(context.Background())
	eventually(t, 2*time.Second, func() bool { return other.Current().Reason == rl.PlacementReasonStandard }, "other group not registered")
	if op := groupPuts("photos-other"); len(op) != 1 || !hasDetails(op[0].Body) {
		t.Fatalf("other group PUTs = %v, want one with details", op)
	}

	// Just under 10 min: no details from this group, no new Error.
	stepClock(t, clk, 9*time.Minute+50*time.Second, 10*time.Second)
	eventually(t, 2*time.Second, func() bool { return len(groupPuts("photos-ingest")) >= 2+29 }, "group not renewed")
	for i, put := range groupPuts("photos-ingest")[1:] {
		if hasDetails(put.Body) {
			t.Fatalf("PUT %d within 10 min carried details", i+1)
		}
	}
	if n := len(placementLogs(logs, zapcore.ErrorLevel)); n != 1 {
		t.Fatalf("%d error lines during the hold, want 1", n)
	}

	// After 10 min the details are tried again (refused again: one more Error).
	before := len(groupPuts("photos-ingest"))
	stepClock(t, clk, 30*time.Second, 10*time.Second)
	eventually(t, 2*time.Second, func() bool {
		for _, put := range groupPuts("photos-ingest")[before:] {
			if hasDetails(put.Body) {
				return true
			}
		}
		return false
	}, "details not tried again after 10 min")
	eventually(t, 2*time.Second, func() bool { return len(placementLogs(logs, zapcore.ErrorLevel)) == 2 }, "no Error for the second hold")
	if cur := p.Current(); cur.Reason != rl.PlacementReasonStandard {
		t.Fatalf("Current = %+v", cur)
	}
	noFailOpenWording(t, logs)
}

// Review L2: when the registration without details is refused too, the
// details were not the cause: no details hold and no Error blaming them;
// the rejection is logged as before and the next round sends the details.
func TestPlacementDetailsKeptWhenResendAlsoRefused(t *testing.T) {
	f := leasetest.New(t)
	f.SetPlacementFeatures(rl.PlacementFeatureCapDetails, rl.PlacementFeatureRawEstimates)
	f.Respond(func(r leasetest.Recorded) (int, any, bool) {
		if r.Method == http.MethodPut {
			return http.StatusBadRequest, map[string]any{"success": 4000, "message": `invalid_placement: tier "urgent"`, "error_code": "invalid_placement"}, true
		}
		return 0, nil, false
	})
	opts := photosOpts(f)
	logs := observed(&opts)
	c := newClient(t, opts)
	t.Cleanup(func() { c.Close(context.Background()) })
	p := c.Placement(detailedSpec(ingestDetails), ingestState)
	clk := rl.NewFakeClockForTest()
	rl.SetPlacementClockForTest(p, clk)
	p.Start(context.Background())

	eventually(t, 2*time.Second, func() bool { return len(placementPuts(f)) == 2 && clk.Waiters() >= 1 }, "first round not over")
	puts := placementPuts(f)
	if !hasDetails(puts[0].Body) || hasDetails(puts[1].Body) {
		t.Fatalf("first round PUTs = %v, want with then without details", puts)
	}
	errs := placementLogs(logs, zapcore.ErrorLevel)
	if len(errs) != 1 || strings.Contains(errs[0].Message, "capability details") || errs[0].ContextMap()["error_code"] != "invalid_placement" {
		t.Fatalf("error lines = %+v, want one plain rejection", errs)
	}
	stepClock(t, clk, 20*time.Second, 20*time.Second)
	eventually(t, 2*time.Second, func() bool { return len(placementPuts(f)) == 4 }, "no second round")
	if puts := placementPuts(f); !hasDetails(puts[2].Body) {
		t.Fatalf("second round dropped the details: %v", puts[2].Body)
	}
	for _, e := range logs.All() {
		if strings.Contains(e.Message, "capability details") {
			t.Fatalf("a line blames the details: %q", e.Message)
		}
	}
}

// Review L3: a raw estimate for a device outside Caps is dropped with a
// warning, at most once an hour per group and device.
func TestPlacementWarnsDroppedRawEstimate(t *testing.T) {
	f := leasetest.New(t)
	f.SetPlacementFeatures(rl.PlacementFeatureCapDetails, rl.PlacementFeatureRawEstimates)
	opts := photosOpts(f)
	logs := observed(&opts)
	c := newClient(t, opts)
	t.Cleanup(func() { c.Close(context.Background()) })
	d := ingestDetails()
	d.RawEstimates["gpu.7"] = rl.RawEstimate{HostMB: 1}
	d.RawEstimates["gpu.8"] = rl.RawEstimate{HostMB: 2}
	p := c.Placement(detailedSpec(func() rl.PlacementDetails { return d }), ingestState)
	clk := rl.NewFakeClockForTest()
	rl.SetPlacementClockForTest(p, clk)
	p.Start(context.Background())

	dropped := func() map[string]int {
		n := map[string]int{}
		for _, e := range placementLogs(logs, zapcore.WarnLevel) {
			m := e.ContextMap()
			if m["group"] != "photos-ingest" {
				t.Fatalf("warning without the group: %v", m)
			}
			n[m["device"].(string)]++
		}
		return n
	}
	eventually(t, 2*time.Second, func() bool { return p.Current().Reason == rl.PlacementReasonStandard }, "registration refused")
	if n := dropped(); n["gpu.7"] != 1 || n["gpu.8"] != 1 || len(n) != 2 {
		t.Fatalf("warnings per device = %v, want one each for gpu.7 and gpu.8", n)
	}
	stepClock(t, clk, 59*time.Minute+40*time.Second, 20*time.Second)
	eventually(t, 2*time.Second, func() bool { return len(placementPuts(f)) >= 180 }, "group not renewed")
	if n := dropped(); n["gpu.7"] != 1 || n["gpu.8"] != 1 {
		t.Fatalf("warnings within the hour = %v, want still one each", n)
	}
	stepClock(t, clk, 20*time.Second, 20*time.Second)
	eventually(t, 2*time.Second, func() bool { n := dropped(); return n["gpu.7"] == 2 && n["gpu.8"] == 2 }, "no warning after an hour")
	for _, put := range placementPuts(f) {
		raw, _ := put.Body["raw_estimates"].(map[string]any)
		if _, ok := raw["gpu.7"]; ok {
			t.Fatal("gpu.7 sent")
		}
	}
}
