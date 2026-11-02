package resourcelease

import (
	"encoding/json"
	"fmt"
	"net/url"
	"strconv"
	"time"
)

// PlacementsPath is the core's placement route:
//
//	PUT    /v1/resources/placements/:client/:group      register / renew (idempotent), answers an Assignment
//	GET    /v1/resources/placements/:client/:group?wait_for=change&generation=N&wait_ms=W
//	POST   /v1/resources/placements/:client/:group/ack  report a move
//	DELETE /v1/resources/placements/:client/:group      unregister
const PlacementsPath = "/v1/resources/placements"

// Placement weights (PlacementSpec.Weight).
const (
	PlacementWeightHigh  = "high"
	PlacementWeightLow   = "low"
	PlacementWeightLight = "light"
)

// Assignment reasons (Assignment.Reason). All but PlacementReasonNoCore come
// from the core; PlacementReasonNoCore is the SDK's own: no core answer yet,
// or a core without placements.
const (
	PlacementReasonStandard         = "standard"
	PlacementReasonEfficient        = "efficient"
	PlacementReasonYieldInteractive = "yield_interactive"
	PlacementReasonVRAMWatermark    = "vram_watermark"
	PlacementReasonIGPUPriority     = "igpu_priority"
	PlacementReasonNoFit            = "no_fit"
	PlacementReasonCooldown         = "cooldown"
	PlacementReasonWaitingIGPU      = "waiting_igpu" // Device "": pause at the boundary and wait
	PlacementReasonDwell            = "dwell"
	PlacementReasonStartupWindow    = "startup_window"
	PlacementReasonNoCore           = "no_core"
)

// placementPath is PlacementsPath/<client>/<group>, both path-escaped.
func placementPath(client, group string) string {
	return PlacementsPath + "/" + url.PathEscape(client) + "/" + url.PathEscape(group)
}

// placementPollPath is the change long-poll of a group; the query order is
// part of the wire baseline: wait_for, generation, wait_ms.
func placementPollPath(client, group string, generation int64, wait time.Duration) string {
	return placementPath(client, group) + "?wait_for=change&generation=" + strconv.FormatInt(generation, 10) +
		"&wait_ms=" + strconv.FormatInt(int64(wait/time.Millisecond), 10)
}

// registerBody is the PUT body. It is a map so encoding/json writes the keys
// sorted; every field is always sent. Nil caps and estimates are sent as []
// and {} (the core checks them, null would be a type error).
func registerBody(spec PlacementSpec, st PlacementState) map[string]any {
	caps := make([]string, len(spec.Caps))
	copy(caps, spec.Caps)
	est := make(map[string]any, len(spec.Estimates))
	for dev, e := range spec.Estimates {
		est[dev] = map[string]any{"ram_mb": e.RamMB, "vram_mb": e.VramMB}
	}
	return map[string]any{
		"pid":             st.PID,
		"tier":            string(st.Tier),
		"active":          st.Active,
		"weight":          spec.Weight,
		"caps":            caps,
		"estimates":       est,
		"current":         st.Current,
		"no_cpu_when_gpu": spec.NoCPUWhenGPU,
		"shared_with":     st.SharedWith,
	}
}

// ms is d in whole milliseconds (sub-millisecond parts are dropped; a
// negative duration is 0).
func ms(d time.Duration) int64 {
	if d <= 0 {
		return 0
	}
	return int64(d / time.Millisecond)
}

// ackBody is the ack POST body; every field is always sent, durations in
// integer milliseconds.
func ackBody(r MoveReport) map[string]any {
	return map[string]any{
		"generation":       r.Generation,
		"device":           r.Device,
		"ok":               r.OK,
		"error":            r.Error,
		"boundary_wait_ms": ms(r.BoundaryWait),
		"load_ms":          ms(r.Load),
		"pause_ms":         ms(r.Pause),
		"total_ms":         ms(r.Total),
		"first_compile":    r.FirstCompile,
	}
}

// assignmentWire is the Assignment of a core answer (envelope.data).
// Unknown fields are ignored: a newer core may add some.
type assignmentWire struct {
	Client          string `json:"client"`
	Group           string `json:"group"`
	Device          string `json:"device"`
	PCI             string `json:"pci"`
	Generation      int64  `json:"generation"`
	Reason          string `json:"reason"`
	BreakBeforeMake bool   `json:"break_before_make"`
	Since           string `json:"since"`
}

// decodeAssignment decodes envelope.data of a placement answer. An answer
// without a reason is not an assignment (the core always sends one). An
// unparsable since is the zero time.
func decodeAssignment(data json.RawMessage) (Assignment, error) {
	var w assignmentWire
	if err := json.Unmarshal(data, &w); err != nil {
		return Assignment{}, fmt.Errorf("%w: decode assignment: %v", ErrUnavailable, err)
	}
	if w.Reason == "" {
		return Assignment{}, fmt.Errorf("%w: answer without an assignment", ErrUnavailable)
	}
	a := Assignment{
		Client: w.Client, Group: w.Group, Device: w.Device, PCI: w.PCI, Reason: w.Reason,
		Generation: w.Generation, BreakBeforeMake: w.BreakBeforeMake,
	}
	if w.Since != "" {
		if t, err := time.Parse(time.RFC3339Nano, w.Since); err == nil {
			a.Since = t
		}
	}
	return a, nil
}
