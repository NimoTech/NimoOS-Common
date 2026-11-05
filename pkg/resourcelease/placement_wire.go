package resourcelease

import (
	"encoding/json"
	"fmt"
	"math"
	"net/url"
	"sort"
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
	// Since 3B2-1, always with a non-empty Device (the core still assigns
	// one; the reason says why the group got no better device).
	PlacementReasonNeverFits    = "never_fits"     // no capable device can ever hold the group
	PlacementReasonNoCapableGPU = "no_capable_gpu" // no gpu passes the group's capability details
)

// Placement features a core declares in its overview (placement.features).
// The SDK sends the matching registration fields only to a core declaring
// them; an older core declares none.
const (
	PlacementFeatureCapDetails   = "cap_details"
	PlacementFeatureRawEstimates = "raw_estimates"
)

// Capability states (CapDetail.Members) and thresholds (CapDetail.Threshold),
// ordered CapUnsupported < CapAvailable < CapLoadable < CapVerified. A
// threshold is one of CapAvailable, CapLoadable, CapVerified.
const (
	CapUnsupported = "unsupported"
	CapAvailable   = "available"
	CapLoadable    = "loadable"
	CapVerified    = "verified"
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

// capDetailsBody is the cap_details of a PUT: every field always sent
// (nil members as {}), units_per_min only when measured (> 0 and finite).
func capDetailsBody(details []CapDetail) []map[string]any {
	out := make([]map[string]any, 0, len(details))
	for _, d := range details {
		members := make(map[string]string, len(d.Members))
		for k, v := range d.Members {
			members[k] = v
		}
		item := map[string]any{
			"device":      d.Device,
			"runtime":     d.Runtime,
			"threshold":   d.Threshold,
			"members":     members,
			"fingerprint": d.Fingerprint,
			"last_error":  d.LastError,
		}
		if d.UnitsPerMin > 0 && !math.IsInf(d.UnitsPerMin, 1) {
			item["units_per_min"] = d.UnitsPerMin
		}
		out = append(out, item)
	}
	return out
}

// rawEstimatesBody is the raw_estimates of a PUT, keeping only devices of
// caps (the core refuses the whole registration over a key outside them);
// dropped lists the others, sorted.
func rawEstimatesBody(raw map[string]RawEstimate, caps []string) (out map[string]any, dropped []string) {
	in := make(map[string]bool, len(caps))
	out = make(map[string]any, len(raw))
	for _, dev := range caps {
		in[dev] = true
		if e, ok := raw[dev]; ok {
			out[dev] = map[string]any{"host_mb": e.HostMB, "device_mb": e.DeviceMB}
		}
	}
	for dev := range raw {
		if !in[dev] {
			dropped = append(dropped, dev)
		}
	}
	sort.Strings(dropped)
	return out, dropped
}

// detailedBody adds to body the details parts of the declared features;
// it reports whether it added any (an empty part is not sent) and the raw
// estimate devices it left out (outside spec.Caps).
func detailedBody(body map[string]any, spec PlacementSpec, d PlacementDetails, features []string) (added bool, dropped []string) {
	if hasFeature(features, PlacementFeatureCapDetails) && len(d.CapDetails) > 0 {
		body["cap_details"] = capDetailsBody(d.CapDetails)
		added = true
	}
	if hasFeature(features, PlacementFeatureRawEstimates) {
		var raw map[string]any
		raw, dropped = rawEstimatesBody(d.RawEstimates, spec.Caps)
		if len(raw) > 0 {
			body["raw_estimates"] = raw
			added = true
		}
	}
	return added, dropped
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
