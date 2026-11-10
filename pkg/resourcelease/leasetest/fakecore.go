// Package leasetest provides an in-process fake of the core resource
// scheduler (/v1/resources/leases and /v1/resources/placements) for tests
// of resourcelease clients.
package leasetest

import (
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/NimoTech/NimoOS-Common/pkg/resourcelease"
)

const (
	leasesPath   = "/v1/resources/leases"
	overviewPath = "/v1/resources/overview"
	maxLongPoll  = 30 * time.Second
)

// Recorded is one request the fake core received. Body is nil when the
// request had no body (or a body that is not a JSON object); Raw is the
// body as received (nil when empty).
type Recorded struct {
	Method, Path, Query string
	Body                map[string]any
	Raw                 []byte
}

type fakeLease struct {
	id               string
	seq              int
	state            string
	device           string
	releaseRequested bool
	grantAfterPolls  int // queued only: grant on this many GETs; 0 = never
	polls            int
}

// FakeCore is an httptest server speaking the lease protocol of the core:
//
//	POST   /v1/resources/leases               -> 200 envelope, held (or queued after QueueNext)
//	GET    /v1/resources/leases/{id}           -> 200 envelope; wait_ms long-polls a queued lease,
//	                                              wait_ms&wait_for=release long-polls a held one
//	POST   /v1/resources/leases/{id}/heartbeat -> 200 envelope
//	DELETE /v1/resources/leases/{id}           -> 204
//	GET    /v1/resources/overview              -> 200 envelope {"placement":{"features":[...]}}
//	                                              (features only after SetPlacementFeatures)
//
// Unknown ids answer 404 {"success":90002}. The placement routes are those
// of the core (see servePlacement). Lease ids look like "<n>-fake".
// A POST body the core would refuse (priority outside 0..2, empty
// device_pref, a resident without pid, an unknown class/kind/tier, ...)
// answers 400 {"success":4000} like the core; budgets are not checked.
// Unlike the real core, a queued POST answers at once even with wait_ms > 0,
// unless HoldQueuedPost(true) is set.
type FakeCore struct {
	URL     string // base URL of the server
	URLFile string // <t.TempDir()>/nimoos.url holding URL

	srv  *httptest.Server
	done chan struct{} // closed on cleanup: ends every hang and long-poll

	mu        sync.Mutex
	changed   chan struct{} // closed and replaced on every lease change
	requests  []Recorded
	leases    map[string]*fakeLease
	next      int
	queueNext []int // grantAfterPolls of the next POSTs
	hang      time.Duration
	holdPost  bool
	respond   func(r Recorded) (status int, body any, handled bool)

	placements    map[string]*fakePlacement // by "<client>/<group>"
	placementsOff bool
	features      []string // placement.features of the overview; nil = an older core

	// pace is the machine-level pace every lease answer carries; "" = an
	// older core without the fields.
	pace       string
	pacePct    int
	paceReason string
}

// New starts a fake core, writes its URL to <t.TempDir()>/nimoos.url and
// closes it on t.Cleanup.
func New(t testing.TB) *FakeCore {
	t.Helper()
	f := &FakeCore{
		done:       make(chan struct{}),
		changed:    make(chan struct{}),
		leases:     map[string]*fakeLease{},
		placements: map[string]*fakePlacement{},
	}
	f.srv = httptest.NewServer(http.HandlerFunc(f.serve))
	f.URL = f.srv.URL
	f.URLFile = filepath.Join(t.TempDir(), "nimoos.url")
	if err := os.WriteFile(f.URLFile, []byte(f.URL+"\n"), 0o644); err != nil {
		f.srv.Close()
		t.Fatalf("leasetest: write url file: %v", err)
	}
	t.Cleanup(func() {
		close(f.done)
		f.srv.CloseClientConnections()
		f.srv.Close()
	})
	return f
}

// Requests returns a copy of every request received so far, in order.
func (f *FakeCore) Requests() []Recorded {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]Recorded, len(f.requests))
	copy(out, f.requests)
	return out
}

// Live returns the ids currently held or queued, oldest first.
func (f *FakeCore) Live() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	live := make([]*fakeLease, 0, len(f.leases))
	for _, l := range f.leases {
		live = append(live, l)
	}
	sort.Slice(live, func(i, j int) bool { return live[i].seq < live[j].seq })
	ids := make([]string, len(live))
	for i, l := range live {
		ids[i] = l.id
	}
	return ids
}

// QueueNext makes the next POST answer queued; the lease is granted on the
// grantAfterPolls-th GET of it (0 = never). Calls stack, one per POST.
func (f *FakeCore) QueueNext(grantAfterPolls int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.queueNext = append(f.queueNext, grantAfterPolls)
}

// Drop makes a lease vanish: later calls on it get 404 {"success":90002}
// and pending long-polls on it end with that answer.
func (f *FakeCore) Drop(id string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := f.leases[id]; ok {
		delete(f.leases, id)
		f.notifyLocked()
	}
}

// RequestRelease sets release_requested on a lease and wakes a pending
// wait_for=release long-poll.
func (f *FakeCore) RequestRelease(id string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if l, ok := f.leases[id]; ok {
		l.releaseRequested = true
		f.notifyLocked()
	}
}

// Hang makes every handler sleep d before answering (0 = off). The sleep
// ends early when the client goes away or the fake core is closed.
func (f *FakeCore) Hang(d time.Duration) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.hang = d
}

// HoldQueuedPost makes a POST that the fake core queues long-poll like the
// real core: it answers when the lease changes (granted, dropped) or after
// the body's wait_ms (capped at 30 s), whichever comes first. A client that
// goes away during the hold has its queued lease deleted, as the core does.
func (f *FakeCore) HoldQueuedPost(on bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.holdPost = on
}

// Respond installs an override hook run for every request after it is
// recorded (and after any Hang). When it reports handled, the fake core
// answers status with body JSON-encoded (nil body = no body) and does
// nothing else. Respond(nil) removes the hook.
func (f *FakeCore) Respond(fn func(r Recorded) (status int, body any, handled bool)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.respond = fn
}

// SetPace makes every lease answer (POST, GET, heartbeat; held and queued
// alike, whatever the lease's tier) carry the core's machine-level pace:
// pace = state, bg_concurrency_pct = pct (omitted when pct < 0) and
// pace_reason = reason (omitted when ""). An empty state removes all three
// fields, as an older core answers.
func (f *FakeCore) SetPace(state string, pct int, reason string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.pace, f.pacePct, f.paceReason = state, pct, reason
}

// Lease builds a lease as Acquire would return it, for tests that need one
// without a client. It has no owning client.
func Lease(id, device, state string) *resourcelease.Lease {
	return &resourcelease.Lease{ID: id, Device: device, State: state}
}

// notifyLocked wakes every long-poll; f.mu must be held.
func (f *FakeCore) notifyLocked() {
	close(f.changed)
	f.changed = make(chan struct{})
}

func (f *FakeCore) serve(w http.ResponseWriter, r *http.Request) {
	raw, _ := io.ReadAll(r.Body)
	rec := Recorded{Method: r.Method, Path: r.URL.Path, Query: r.URL.RawQuery}
	if len(raw) > 0 {
		rec.Raw = raw
		var body map[string]any
		if json.Unmarshal(raw, &body) == nil {
			rec.Body = body
		}
	}

	f.mu.Lock()
	f.requests = append(f.requests, rec)
	hang, respond := f.hang, f.respond
	f.mu.Unlock()

	if hang > 0 {
		t := time.NewTimer(hang)
		select {
		case <-t.C:
		case <-r.Context().Done():
		case <-f.done:
		}
		t.Stop()
		if r.Context().Err() != nil {
			return
		}
	}
	if respond != nil {
		if status, body, handled := respond(rec); handled {
			writeJSON(w, status, body)
			return
		}
	}
	if r.Context().Err() != nil {
		return // the client went away: create nothing, answer nothing
	}

	switch {
	case r.Method == http.MethodGet && rec.Path == overviewPath:
		f.overview(w)
	case strings.HasPrefix(rec.Path, resourcelease.PlacementsPath+"/"):
		f.servePlacement(w, r, rec, raw)
	case r.Method == http.MethodPost && rec.Path == leasesPath:
		f.create(w, r, rec)
	case strings.HasPrefix(rec.Path, leasesPath+"/"):
		rest := strings.TrimPrefix(rec.Path, leasesPath+"/")
		switch {
		case r.Method == http.MethodGet && !strings.Contains(rest, "/"):
			f.get(w, r, rest)
		case r.Method == http.MethodPost && strings.HasSuffix(rest, "/heartbeat") && strings.Count(rest, "/") == 1:
			f.heartbeat(w, strings.TrimSuffix(rest, "/heartbeat"))
		case r.Method == http.MethodDelete && !strings.Contains(rest, "/"):
			f.delete(w, rest)
		default:
			writeJSON(w, http.StatusNotFound, map[string]any{"success": http.StatusNotFound, "message": "no such route"})
		}
	default:
		writeJSON(w, http.StatusNotFound, map[string]any{"success": http.StatusNotFound, "message": "no such route"})
	}
}

func (f *FakeCore) create(w http.ResponseWriter, r *http.Request, rec Recorded) {
	if msg := invalidRequest(rec.Body); msg != "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"success": invalidParams, "message": "invalid request: " + msg})
		return
	}
	device := "cpu"
	if prefs, ok := rec.Body["device_pref"].([]any); ok && len(prefs) > 0 {
		if d, ok := prefs[0].(string); ok && d != "" {
			device = d
		}
	}
	f.mu.Lock()
	f.next++
	l := &fakeLease{id: strconv.Itoa(f.next) + "-fake", seq: f.next, state: resourcelease.StateHeld, device: device}
	if len(f.queueNext) > 0 {
		l.state, l.grantAfterPolls = resourcelease.StateQueued, f.queueNext[0]
		f.queueNext = f.queueNext[1:]
	}
	f.leases[l.id] = l
	f.notifyLocked()
	data := f.wireLocked(l)
	hold := f.holdPost && l.state == resourcelease.StateQueued
	f.mu.Unlock()
	if hold {
		if ms, ok := rec.Body["wait_ms"].(float64); ok && ms > 0 {
			var answered bool
			if data, answered = f.holdQueued(w, r, l.id, min(time.Duration(ms)*time.Millisecond, maxLongPoll)); !answered {
				return
			}
		}
	}
	writeOK(w, data)
}

// holdQueued long-polls a freshly queued lease for up to wait. It returns
// the lease to answer, or false when nothing is to be answered: the client
// went away (its queued lease is deleted), the fake core closed, or the
// lease vanished (a 404 has then been written).
func (f *FakeCore) holdQueued(w http.ResponseWriter, r *http.Request, id string, wait time.Duration) (map[string]any, bool) {
	t := time.NewTimer(wait)
	defer t.Stop()
	for {
		f.mu.Lock()
		l, ok := f.leases[id]
		if !ok {
			f.mu.Unlock()
			writeGone(w)
			return nil, false
		}
		if l.state != resourcelease.StateQueued {
			data := f.wireLocked(l)
			f.mu.Unlock()
			return data, true
		}
		changed := f.changed
		f.mu.Unlock()
		select {
		case <-changed:
		case <-t.C:
			f.mu.Lock()
			l, ok := f.leases[id]
			var data map[string]any
			if ok {
				data = f.wireLocked(l)
			}
			f.mu.Unlock()
			if !ok {
				writeGone(w)
			}
			return data, ok
		case <-r.Context().Done():
			f.mu.Lock()
			if _, ok := f.leases[id]; ok {
				delete(f.leases, id)
				f.notifyLocked()
			}
			f.mu.Unlock()
			return nil, false
		case <-f.done:
			return nil, false
		}
	}
}

func (f *FakeCore) get(w http.ResponseWriter, r *http.Request, id string) {
	q := r.URL.Query()
	wait := time.Duration(0)
	if ms, err := strconv.Atoi(q.Get("wait_ms")); err == nil && ms > 0 {
		wait = min(time.Duration(ms)*time.Millisecond, maxLongPoll)
	}
	forRelease := q.Get("wait_for") == "release"

	f.mu.Lock()
	l, ok := f.leases[id]
	if !ok {
		f.mu.Unlock()
		writeGone(w)
		return
	}
	// As on the core, wait_for=release only changes the wait of a held
	// lease; a queued one keeps the grant long-poll.
	forRelease = forRelease && l.state != resourcelease.StateQueued
	if l.state == resourcelease.StateQueued {
		l.polls++
		if l.grantAfterPolls > 0 && l.polls >= l.grantAfterPolls {
			l.state = resourcelease.StateHeld
			f.notifyLocked()
		}
	}
	f.mu.Unlock()

	// ready reports whether the long-poll is over; f.mu must be held.
	ready := func(l *fakeLease) bool {
		if l.state == resourcelease.StateQueued {
			return false
		}
		return !forRelease || l.releaseRequested
	}
	var deadline <-chan time.Time
	if wait > 0 {
		t := time.NewTimer(wait)
		defer t.Stop()
		deadline = t.C
	}
	for {
		f.mu.Lock()
		l, ok := f.leases[id]
		if !ok {
			f.mu.Unlock()
			writeGone(w)
			return
		}
		if wait == 0 || ready(l) {
			data := f.wireLocked(l)
			f.mu.Unlock()
			writeOK(w, data)
			return
		}
		changed := f.changed
		f.mu.Unlock()
		select {
		case <-changed:
		case <-deadline:
			wait = 0 // answer the current state on the next loop
		case <-r.Context().Done():
			return
		case <-f.done:
			return
		}
	}
}

func (f *FakeCore) heartbeat(w http.ResponseWriter, id string) {
	f.mu.Lock()
	l, ok := f.leases[id]
	var data map[string]any
	if ok {
		data = f.wireLocked(l)
	}
	f.mu.Unlock()
	if !ok {
		writeGone(w)
		return
	}
	writeOK(w, data)
}

func (f *FakeCore) delete(w http.ResponseWriter, id string) {
	f.mu.Lock()
	_, ok := f.leases[id]
	if ok {
		delete(f.leases, id)
		f.notifyLocked()
	}
	f.mu.Unlock()
	if !ok {
		writeGone(w)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// invalidParams is common_err.INVALID_PARAMS, the success code of a 400.
const invalidParams = 4000

// maxEstMB is the core's cap on est_vram_mb / est_ram_mb.
const maxEstMB = 65536

// invalidRequest mirrors the request checks of the core's admission
// controller (pkg/resources Controller.validate) that do not depend on its
// state: it returns why the core would answer 400, or "" when it accepts
// the body. Budget validation and unknown devices are not checked.
func invalidRequest(b map[string]any) string {
	str := func(k string) string { v, _ := b[k].(string); return v }
	num := func(k string) float64 { v, _ := b[k].(float64); return v }
	flag := func(k string) bool { v, _ := b[k].(bool); return v }
	switch str("tier") {
	case "", "interactive", "user_batch", "auto_batch", "maintenance":
	default:
		return "tier " + strconv.Quote(str("tier"))
	}
	switch str("kind") {
	case "", resourcelease.KindTask:
		if flag("already_loaded") {
			return "already_loaded requires kind resident"
		}
		if flag("already_running") && num("pid") <= 0 {
			return "already_running requires pid"
		}
	case resourcelease.KindResident:
		switch {
		case flag("already_running"):
			return "already_running requires kind task"
		case num("pid") <= 0:
			return "resident lease requires pid"
		case str("class") == resourcelease.ClassHeavy:
			return "resident lease cannot be heavy"
		}
	default:
		return "kind " + strconv.Quote(str("kind"))
	}
	prefs, _ := b["device_pref"].([]any)
	prio, isNum := b["priority"].(float64)
	switch class := str("class"); {
	case str("client") == "":
		return "client required"
	case class != resourcelease.ClassHeavy && class != resourcelease.ClassLight && class != resourcelease.ClassMemory:
		return "class " + strconv.Quote(class)
	case !isNum || prio < 0 || prio > 2:
		return "priority " + strconv.FormatFloat(prio, 'g', -1, 64)
	case len(prefs) == 0:
		return "device_pref required"
	case num("est_vram_mb") > maxEstMB || num("est_ram_mb") > maxEstMB:
		return "estimate too large"
	}
	return ""
}

// wireLocked is the lease object of an answer about l, with the pace fields
// of SetPace; f.mu must be held.
func (f *FakeCore) wireLocked(l *fakeLease) map[string]any {
	data := map[string]any{"id": l.id, "state": l.state, "device": l.device, "release_requested": l.releaseRequested}
	if f.pace != "" {
		data["pace"] = f.pace
		if f.pacePct >= 0 {
			data["bg_concurrency_pct"] = f.pacePct
		}
		if f.paceReason != "" {
			data["pace_reason"] = f.paceReason
		}
	}
	return data
}

func writeOK(w http.ResponseWriter, data map[string]any) {
	writeJSON(w, http.StatusOK, map[string]any{"success": http.StatusOK, "message": "ok", "data": data})
}

func writeGone(w http.ResponseWriter) {
	writeJSON(w, http.StatusNotFound, map[string]any{"success": resourcelease.CodeLeaseNotFound, "message": "lease not found"})
}

func writeJSON(w http.ResponseWriter, status int, body any) {
	if body == nil {
		w.WriteHeader(status)
		return
	}
	b, err := json.Marshal(body)
	if err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(b)
}

// fakePlacement is one placement group: its last registration and the
// assignment the fake core hands out.
type fakePlacement struct {
	registered bool
	body       map[string]any
	assignment resourcelease.Assignment
	acks       []map[string]any
}

// PlacementInfo is what the fake core knows about a placement group.
type PlacementInfo struct {
	Registered bool
	Body       map[string]any // last accepted PUT body
	Assignment resourcelease.Assignment
	Acks       []map[string]any // accepted ack bodies, in order
}

// Placement returns what the fake core knows about client/group.
func (f *FakeCore) Placement(client, group string) PlacementInfo {
	f.mu.Lock()
	defer f.mu.Unlock()
	fp, ok := f.placements[client+"/"+group]
	if !ok {
		return PlacementInfo{}
	}
	acks := make([]map[string]any, len(fp.acks))
	copy(acks, fp.acks)
	return PlacementInfo{Registered: fp.registered, Body: fp.body, Assignment: fp.assignment, Acks: acks}
}

// AssignPlacement gives client/group a new assignment (the next
// generation, since now, no PCI, break_before_make false), wakes its
// long-polls and returns the generation. It may be called before the group
// registers: the registration then answers this assignment.
func (f *FakeCore) AssignPlacement(client, group, device, reason string) int64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	fp := f.placementLocked(client, group)
	fp.assignment = resourcelease.Assignment{
		Client: client, Group: group, Device: device, Reason: reason,
		Generation: fp.assignment.Generation + 1, Since: time.Now().UTC().Truncate(time.Second),
	}
	f.notifyLocked()
	return fp.assignment.Generation
}

// SetPlacement sets the assignment of client/group as given (generation
// included) and wakes its long-polls.
func (f *FakeCore) SetPlacement(client, group string, a resourcelease.Assignment) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.placementLocked(client, group).assignment = a
	f.notifyLocked()
}

// DropPlacement makes the fake core forget the registration of
// client/group, as a core restart does: later GET/ack answer 404 (a pending
// long-poll too); the assignment is kept for the next registration.
func (f *FakeCore) DropPlacement(client, group string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if fp, ok := f.placements[client+"/"+group]; ok {
		fp.registered = false
		f.notifyLocked()
	}
}

// PlacementsUnsupported makes every placement route answer a plain 404 like
// an older core without them.
func (f *FakeCore) PlacementsUnsupported(on bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.placementsOff = on
}

// SetPlacementFeatures makes the overview declare these placement features
// (resourcelease.PlacementFeatureCapDetails, ...), and the placement PUT
// accept the fields of the declared ones. No feature at all (the default)
// is an older core: the overview has no placement.features and a PUT with
// cap_details or raw_estimates is refused 400 invalid_body like any unknown
// field.
func (f *FakeCore) SetPlacementFeatures(features ...string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.features = append([]string(nil), features...)
}

// overview answers the placement part of GET /v1/resources/overview.
func (f *FakeCore) overview(w http.ResponseWriter) {
	f.mu.Lock()
	placement := map[string]any{}
	if len(f.features) > 0 {
		placement["features"] = append([]string(nil), f.features...)
	}
	f.mu.Unlock()
	writeOK(w, map[string]any{"placement": placement})
}

func (f *FakeCore) declares(feature string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, x := range f.features {
		if x == feature {
			return true
		}
	}
	return false
}

// Down simulates an unreachable core: on rewrites URLFile to an address
// nobody listens on and cuts every open connection (pending long-polls
// fail); off writes the server's URL back. BaseURL clients are not affected
// by the rewrite.
func (f *FakeCore) Down(on bool) {
	u := f.URL
	if on {
		u = "http://" + deadAddr()
	}
	_ = os.WriteFile(f.URLFile, []byte(u+"\n"), 0o644)
	if on {
		f.srv.CloseClientConnections()
	}
}

// deadAddr is a loopback address that was just free.
func deadAddr() string {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return "127.0.0.1:1"
	}
	addr := l.Addr().String()
	_ = l.Close()
	return addr
}

// placementLocked returns (creating) the entry of client/group; f.mu held.
func (f *FakeCore) placementLocked(client, group string) *fakePlacement {
	key := client + "/" + group
	fp, ok := f.placements[key]
	if !ok {
		fp = &fakePlacement{}
		f.placements[key] = fp
	}
	return fp
}

// servePlacement speaks the core's placement routes:
//
//	PUT    /v1/resources/placements/{client}/{group}      -> 200 envelope, the assignment
//	GET    .../{client}/{group}?wait_for=change&generation=N&wait_ms=W
//	                                                       -> 200 envelope; long-polls while the generation is N
//	POST   .../{client}/{group}/ack                        -> 200 envelope, the assignment
//	DELETE .../{client}/{group}                            -> 204
//
// A body the core refuses answers 400 {"success":4000} with the core's
// error_code: unknown fields invalid_body (cap_details and raw_estimates
// are unknown fields unless SetPlacementFeatures declared them), weight
// outside high/low/light bad_weight, and invalid_placement for an unknown
// tier, an estimate or raw estimate outside caps and capability details
// breaking the frozen limits; besides, a cap that is neither "cpu" nor "gpu.N"
// (an NPU cap with error_code npu_not_placeable), an estimate for a device
// outside caps, an unknown tier. Any gpu.N is accepted (the core checks it
// against its device snapshot). The first registration of a group without
// an assignment gets generation 1 on caps[0] (reason standard). An
// unregistered group answers GET/ack/DELETE with 404.
func (f *FakeCore) servePlacement(w http.ResponseWriter, r *http.Request, rec Recorded, raw []byte) {
	f.mu.Lock()
	off := f.placementsOff
	f.mu.Unlock()
	rest := strings.Split(strings.TrimPrefix(rec.Path, resourcelease.PlacementsPath+"/"), "/")
	ack := len(rest) == 3 && rest[2] == "ack"
	if off || (len(rest) != 2 && !ack) || rest[0] == "" || rest[1] == "" {
		writeJSON(w, http.StatusNotFound, map[string]any{"message": "Not Found"})
		return
	}
	client, group := rest[0], rest[1]
	switch {
	case ack && r.Method == http.MethodPost:
		f.placementAck(w, client, group, raw)
	case !ack && r.Method == http.MethodPut:
		f.placementPut(w, client, group, raw)
	case !ack && r.Method == http.MethodGet:
		f.placementGet(w, r, client, group)
	case !ack && r.Method == http.MethodDelete:
		f.mu.Lock()
		fp, ok := f.placements[client+"/"+group]
		ok = ok && fp.registered
		if ok {
			delete(f.placements, client+"/"+group)
			f.notifyLocked()
		}
		f.mu.Unlock()
		if !ok {
			writePlacementGone(w)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	default:
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"message": "Method Not Allowed"})
	}
}

// placementPutBody is the PUT body the core accepts.
type placementPutBody struct {
	PID       int      `json:"pid"`
	Tier      string   `json:"tier"`
	Active    bool     `json:"active"`
	Weight    string   `json:"weight"`
	Caps      []string `json:"caps"`
	Estimates map[string]struct {
		RamMB  uint64 `json:"ram_mb"`
		VramMB uint64 `json:"vram_mb"`
	} `json:"estimates"`
	Current      string `json:"current"`
	NoCPUWhenGPU bool   `json:"no_cpu_when_gpu"`
	SharedWith   string `json:"shared_with"`
}

// placementCapDetail is one cap_details item the core accepts.
type placementCapDetail struct {
	Device      string            `json:"device"`
	Runtime     string            `json:"runtime"`
	Threshold   string            `json:"threshold"`
	Members     map[string]string `json:"members"`
	Fingerprint string            `json:"fingerprint"`
	LastError   string            `json:"last_error"`
	UnitsPerMin float64           `json:"units_per_min"`
}

// placementRawEstimate is one raw_estimates value the core accepts.
type placementRawEstimate struct {
	HostMB   uint64 `json:"host_mb"`
	DeviceMB uint64 `json:"device_mb"`
}

// placementPutBodyV2 is the PUT body of a core declaring both features.
type placementPutBodyV2 struct {
	placementPutBody
	CapDetails   []placementCapDetail            `json:"cap_details"`
	RawEstimates map[string]placementRawEstimate `json:"raw_estimates"`
}

// placementAckBody is the ack body the core accepts.
type placementAckBody struct {
	Generation     int64  `json:"generation"`
	Device         string `json:"device"`
	OK             bool   `json:"ok"`
	Error          string `json:"error"`
	BoundaryWaitMs int64  `json:"boundary_wait_ms"`
	LoadMs         int64  `json:"load_ms"`
	PauseMs        int64  `json:"pause_ms"`
	TotalMs        int64  `json:"total_ms"`
	FirstCompile   bool   `json:"first_compile"`
}

func decodeStrict(raw []byte, v any) error {
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	dec.DisallowUnknownFields()
	return dec.Decode(v)
}

// invalidPlacement returns the error code and message of a refused PUT
// body, or "" when the core accepts it. capDetails / rawEstimates: the
// core declared that feature (its field is known).
func invalidPlacement(raw []byte, capDetails, rawEstimates bool) (code, msg string) {
	var v2 placementPutBodyV2
	if err := decodeStrict(raw, &v2); err != nil {
		return "invalid_body", err.Error()
	}
	var fields map[string]json.RawMessage
	_ = json.Unmarshal(raw, &fields)
	if _, ok := fields["cap_details"]; ok && !capDetails {
		return "invalid_body", `json: unknown field "cap_details"`
	}
	if _, ok := fields["raw_estimates"]; ok && !rawEstimates {
		return "invalid_body", `json: unknown field "raw_estimates"`
	}
	b := v2.placementPutBody
	// The checks and their order are the core's (RegisterPlacement, then
	// validateCapDetails); device ids are not checked against a snapshot.
	switch b.Weight {
	case resourcelease.PlacementWeightHigh, resourcelease.PlacementWeightLow, resourcelease.PlacementWeightLight:
	default:
		return "bad_weight", "weight " + strconv.Quote(b.Weight)
	}
	switch b.Tier {
	case "", "interactive", "user_batch", "auto_batch", "maintenance":
	default:
		return "invalid_placement", "tier " + strconv.Quote(b.Tier)
	}
	caps := map[string]bool{}
	for _, c := range b.Caps {
		caps[c] = true
	}
	for dev := range b.Estimates {
		if !caps[dev] {
			return "invalid_placement", "estimate for " + strconv.Quote(dev) + " outside caps"
		}
	}
	for dev := range v2.RawEstimates {
		if !caps[dev] {
			return "invalid_placement", "raw estimate for " + strconv.Quote(dev) + " outside caps"
		}
	}
	for _, c := range b.Caps {
		switch {
		case c == "cpu":
		case strings.HasPrefix(c, "npu"):
			return "npu_not_placeable", "cap " + strconv.Quote(c)
		case !isGPUID(c):
			return "unknown_device", "cap " + strconv.Quote(c)
		}
	}
	if len(v2.CapDetails) > 16 {
		return "invalid_placement", "more than 16 cap_details"
	}
	for _, d := range v2.CapDetails {
		if !capRuntimeRe.MatchString(d.Runtime) {
			return "invalid_placement", "cap_details runtime " + strconv.Quote(d.Runtime)
		}
		switch d.Threshold {
		case resourcelease.CapAvailable, resourcelease.CapLoadable, resourcelease.CapVerified:
		default:
			return "invalid_placement", "cap_details threshold " + strconv.Quote(d.Threshold)
		}
		if len(d.Members) == 0 || len(d.Members) > 8 {
			return "invalid_placement", "cap_details members of " + strconv.Quote(d.Device)
		}
		for name, st := range d.Members {
			switch st {
			case resourcelease.CapUnsupported, resourcelease.CapAvailable, resourcelease.CapLoadable, resourcelease.CapVerified:
			default:
				return "invalid_placement", "cap_details member state " + strconv.Quote(st)
			}
			if !capMemberRe.MatchString(name) {
				return "invalid_placement", "cap_details member " + strconv.Quote(name)
			}
		}
		if len(d.Fingerprint) > 80 {
			return "invalid_placement", "cap_details fingerprint longer than 80"
		}
		if !(d.UnitsPerMin >= 0) {
			return "invalid_placement", "cap_details units_per_min of " + strconv.Quote(d.Device)
		}
	}
	return "", ""
}

// The core's patterns of a cap_details runtime and member name.
var (
	capRuntimeRe = regexp.MustCompile(`^[a-z0-9:._-]{1,64}$`)
	capMemberRe  = regexp.MustCompile(`^[a-z0-9_]{1,32}$`)
)

func isGPUID(s string) bool {
	n := strings.TrimPrefix(s, "gpu.")
	if n == s || n == "" {
		return false
	}
	for _, r := range n {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

func (f *FakeCore) placementPut(w http.ResponseWriter, client, group string, raw []byte) {
	if code, msg := invalidPlacement(raw, f.declares(resourcelease.PlacementFeatureCapDetails),
		f.declares(resourcelease.PlacementFeatureRawEstimates)); msg != "" {
		body := map[string]any{"success": invalidParams, "message": "invalid placement: " + msg}
		if code != "" {
			body["error_code"] = code
		}
		writeJSON(w, http.StatusBadRequest, body)
		return
	}
	var body map[string]any
	_ = json.Unmarshal(raw, &body)
	var caps []string
	if cs, ok := body["caps"].([]any); ok {
		for _, c := range cs {
			if s, ok := c.(string); ok {
				caps = append(caps, s)
			}
		}
	}
	f.mu.Lock()
	fp := f.placementLocked(client, group)
	fp.registered, fp.body = true, body
	if fp.assignment.Generation == 0 {
		device := ""
		if len(caps) > 0 {
			device = caps[0]
		}
		fp.assignment = resourcelease.Assignment{
			Client: client, Group: group, Device: device, Reason: resourcelease.PlacementReasonStandard,
			Generation: 1, Since: time.Now().UTC().Truncate(time.Second),
		}
	}
	data := assignmentData(fp.assignment)
	f.notifyLocked()
	f.mu.Unlock()
	writeOK(w, data)
}

func (f *FakeCore) placementGet(w http.ResponseWriter, r *http.Request, client, group string) {
	q := r.URL.Query()
	wait := time.Duration(0)
	if ms, err := strconv.Atoi(q.Get("wait_ms")); err == nil && ms > 0 {
		wait = min(time.Duration(ms)*time.Millisecond, maxLongPoll)
	}
	gen, genErr := strconv.ParseInt(q.Get("generation"), 10, 64)
	forChange := q.Get("wait_for") == "change" && genErr == nil
	var deadline <-chan time.Time
	if wait > 0 {
		t := time.NewTimer(wait)
		defer t.Stop()
		deadline = t.C
	}
	for {
		f.mu.Lock()
		fp, ok := f.placements[client+"/"+group]
		if !ok || !fp.registered {
			f.mu.Unlock()
			writePlacementGone(w)
			return
		}
		if !forChange || wait == 0 || fp.assignment.Generation != gen {
			data := assignmentData(fp.assignment)
			f.mu.Unlock()
			writeOK(w, data)
			return
		}
		changed := f.changed
		f.mu.Unlock()
		select {
		case <-changed:
		case <-deadline:
			wait = 0 // answer the current assignment on the next loop
		case <-r.Context().Done():
			return
		case <-f.done:
			return
		}
	}
}

func (f *FakeCore) placementAck(w http.ResponseWriter, client, group string, raw []byte) {
	var b placementAckBody
	if err := decodeStrict(raw, &b); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"success": invalidParams, "message": "invalid ack: " + err.Error()})
		return
	}
	f.mu.Lock()
	fp, ok := f.placements[client+"/"+group]
	if !ok || !fp.registered {
		f.mu.Unlock()
		writePlacementGone(w)
		return
	}
	var body map[string]any
	_ = json.Unmarshal(raw, &body)
	fp.acks = append(fp.acks, body)
	data := assignmentData(fp.assignment)
	f.mu.Unlock()
	writeOK(w, data)
}

func assignmentData(a resourcelease.Assignment) map[string]any {
	since := ""
	if !a.Since.IsZero() {
		since = a.Since.UTC().Format(time.RFC3339Nano)
	}
	return map[string]any{
		"client": a.Client, "group": a.Group, "device": a.Device, "pci": a.PCI,
		"generation": a.Generation, "reason": a.Reason, "break_before_make": a.BreakBeforeMake, "since": since,
	}
}

func writePlacementGone(w http.ResponseWriter) {
	writeJSON(w, http.StatusNotFound, map[string]any{"success": http.StatusNotFound, "message": "placement group not registered"})
}
