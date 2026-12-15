// Package sysdisk checks objects against the local device profile. Only Allowed
// grants access under this policy. Callers still enforce their own path scope
// and permissions. Do not clean paths before checking them.
//
// A path result is advisory. Before writing or truncating, recheck the opened
// file with ClassifyFD. For creation, pin and recheck the parent directory
// before creating relative to it. Never carry an allowance across requests.
package sysdisk

import "github.com/NimoTech/NimoOS-Common/pkg/sysdisk/internal/engine"

// Verdict is the four-state decision exposed by directory APIs.
type Verdict = engine.Verdict

const (
	Allowed        = engine.Allowed
	SystemDisk     = engine.SystemDisk
	OutsideStorage = engine.OutsideStorage
	Unavailable    = engine.Unavailable
)

// Reason is a machine-readable explanation of a verdict.
type Reason = engine.Reason

// Result contains both the verdict and its reason.
type Result = engine.Result

// Checker opens a fresh profile for every call. It is safe for concurrent use.
type Checker = engine.Checker

// Snapshot freezes the policy and mount index for one request. It is safe
// for concurrent use. Paths and descriptors are still resolved per call.
// Use Snapshot.Facts for a copy of the storage inventory from the same read.
type Snapshot = engine.Snapshot

// Facts describes the profile's storage policy and data volumes.
type Facts = engine.Facts

// Volume describes a data volume identified by its filesystem UUID.
type Volume = engine.Volume

// NewChecker uses the system device profile and this process's mount namespace.
func NewChecker() *Checker { return engine.System() }

// Classify checks an absolute path, including a possibly missing tail.
func Classify(path string) Result { return NewChecker().Classify(path) }

// ClassifyFD checks a borrowed descriptor. Keep it open until this returns.
func ClassifyFD(fd int) Result { return NewChecker().ClassifyFD(fd) }
