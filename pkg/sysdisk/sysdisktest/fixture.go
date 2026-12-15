// Package sysdisktest builds isolated checkers without changing process state.
package sysdisktest

import (
	"github.com/NimoTech/NimoOS-Common/pkg/sysdisk"
	"github.com/NimoTech/NimoOS-Common/pkg/sysdisk/internal/engine"
)

// Fixture supplies per-checker callbacks. Missing profile, table or mount ID
// sources fail closed. By default, paths and FD validity use OS operations,
// so tests can exercise real symlinks in temporary directories. ResolvePath
// can return a synthetic mount ID and an empty reason, or a rejection reason.
// To exercise Snapshot.Facts, supply the full data_volumes rows and an
// explicit primary_data_volume (ID or null) in the JSON from ReadProfile.
// Callbacks must be concurrency-safe if the checker is shared.
type Fixture = engine.Sources

// New uses the same policy checks as sysdisk.NewChecker.
func New(f Fixture) *sysdisk.Checker { return engine.New(f) }
