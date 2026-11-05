package resourcelease

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"sync"
	"time"

	"go.uber.org/zap"
)

// Placement feature negotiation. The core declares what the placement PUT
// accepts beyond the 3B1 body in its overview (placement.features); an
// older core declares nothing and refuses unknown fields with 400
// invalid_body.
const (
	overviewPath = "/v1/resources/overview"

	// coreFeaturesTTL is how long an overview answer is used.
	coreFeaturesTTL = 5 * time.Minute
	// coreFeaturesRetry is the pause after a failed overview read (the last
	// answer, empty before any, is used meanwhile).
	coreFeaturesRetry = time.Minute
	// legacyBodyHold is how long only the 3B1 body is sent after the core
	// refused the new fields with 400 invalid_body.
	legacyBodyHold = 10 * time.Minute
)

// featureState is the client's view of the core's placement features. Its
// zero value is ready: nothing declared, overview not read yet.
type featureState struct {
	fetchMu sync.Mutex // one overview read at a time

	mu          sync.Mutex
	list        []string  // last declared features (never mutated, replaced)
	next        time.Time // no overview read before this
	legacyUntil time.Time // only the 3B1 body before this
}

// cached returns the features when no read is due at now.
func (f *featureState) cached(now time.Time) ([]string, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.next.IsZero() && now.Before(f.next) {
		return f.list, true
	}
	return nil, false
}

// coreFeatures returns the placement features the core declares
// (PlacementFeature*). The overview is read at most once per 5 min; a
// failed read keeps the last answer (none before any) and is retried a
// minute later. now is the caller's clock.
func (c *Client) coreFeatures(ctx context.Context, now time.Time) []string {
	f := &c.features
	if l, ok := f.cached(now); ok {
		return l
	}
	f.fetchMu.Lock()
	defer f.fetchMu.Unlock()
	if l, ok := f.cached(now); ok { // read by another caller meanwhile
		return l
	}
	rctx, cancel := c.bookkeeping(ctx)
	defer cancel()
	list, err := c.readFeatures(rctx)
	f.mu.Lock()
	defer f.mu.Unlock()
	if err != nil {
		f.next = now.Add(coreFeaturesRetry)
		c.logger().Debug("resource placement: core features not read; keeping the last answer",
			zap.Strings("features", f.list), zap.Error(err))
		return f.list
	}
	f.list, f.next = list, now.Add(coreFeaturesTTL)
	return list
}

// readFeatures reads placement.features of the overview; an overview
// without them (an older core, placements off) declares none.
func (c *Client) readFeatures(ctx context.Context) ([]string, error) {
	data, noContent, err := c.send(ctx, http.MethodGet, overviewPath, nil)
	if err != nil {
		return nil, err
	}
	if noContent {
		return nil, fmt.Errorf("%w: overview without a body", ErrUnavailable)
	}
	var ov struct {
		Placement *struct {
			Features []string `json:"features"`
		} `json:"placement"`
	}
	if err := json.Unmarshal(data, &ov); err != nil {
		return nil, fmt.Errorf("%w: decode overview: %v", ErrUnavailable, err)
	}
	if ov.Placement == nil {
		return nil, nil
	}
	return append([]string(nil), ov.Placement.Features...), nil
}

// legacyHeld reports whether only the 3B1 body may be sent at now.
func (c *Client) legacyHeld(now time.Time) bool {
	f := &c.features
	f.mu.Lock()
	defer f.mu.Unlock()
	return now.Before(f.legacyUntil)
}

// holdLegacy sends only the 3B1 body for 10 min from now; it reports
// whether no hold was running (a new one starts: worth one warning).
func (c *Client) holdLegacy(now time.Time) bool {
	f := &c.features
	f.mu.Lock()
	defer f.mu.Unlock()
	fresh := !now.Before(f.legacyUntil)
	if until := now.Add(legacyBodyHold); until.After(f.legacyUntil) {
		f.legacyUntil = until
	}
	return fresh
}

func hasFeature(list []string, feature string) bool {
	for _, x := range list {
		if x == feature {
			return true
		}
	}
	return false
}
