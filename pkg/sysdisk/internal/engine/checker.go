// Package engine implements the shared production and fixture checker.
package engine

import "strings"

type Verdict string
type Reason string

const (
	Allowed        Verdict = "allowed"
	SystemDisk     Verdict = "system_disk"
	OutsideStorage Verdict = "outside_storage"
	Unavailable    Verdict = "unavailable"
)

type Result struct {
	Verdict Verdict
	Reason  Reason
}

type Sources struct {
	ReadProfile   func() ([]byte, error)
	ReadMountinfo func() ([]byte, error)
	ValidFD       func(int) bool
	MountID       func(int) uint64 // zero means unknown
	ResolvePath   func(string) (uint64, Reason)
}

type Checker struct{ src Sources }

func New(src Sources) *Checker {
	if src.ValidFD == nil {
		src.ValidFD = validFD
	}
	if src.MountID == nil {
		src.MountID = func(int) uint64 { return 0 }
	}
	if src.ResolvePath == nil {
		lookup := src.MountID
		src.ResolvePath = func(path string) (uint64, Reason) { return resolve(path, lookup) }
	}
	return &Checker{src}
}

type Snapshot struct {
	src     Sources
	policy  *policy
	failure Reason
	mounts  map[uint64]mount
}

// Snapshot captures one profile and, only when hiding, one mount table.
// Acquisition failures are retained as verdicts, never replaced with stale data.
func (c *Checker) Snapshot() *Snapshot {
	if c == nil || c.src.ReadProfile == nil {
		return &Snapshot{}
	}
	s := &Snapshot{src: c.src}
	s.policy, s.failure = parseProfile(c.src.ReadProfile())
	if s.policy != nil && s.policy.hidden && c.src.ReadMountinfo != nil {
		if raw, err := c.src.ReadMountinfo(); err == nil {
			s.mounts = parseMounts(raw)
		}
	}
	return s
}

// Classify checks a path using a new snapshot.
func (c *Checker) Classify(path string) Result { return c.Snapshot().Classify(path) }

// ClassifyFD checks a borrowed descriptor using a new snapshot.
func (c *Checker) ClassifyFD(fd int) Result { return c.Snapshot().ClassifyFD(fd) }

// Classify checks an absolute path without lexical normalization.
func (s *Snapshot) Classify(path string) Result {
	return s.check(func() Reason {
		if !strings.HasPrefix(path, "/") || strings.IndexByte(path, 0) >= 0 {
			return "invalid_path"
		}
		return ""
	}, func() (uint64, Reason) { return s.src.ResolvePath(path) })
}

// ClassifyFD borrows fd without reopening it. Do not close or reuse fd
// concurrently with this call.
func (s *Snapshot) ClassifyFD(fd int) Result {
	return s.check(func() Reason {
		if fd < 0 || !s.src.ValidFD(fd) {
			return "invalid_fd"
		}
		return ""
	}, func() (uint64, Reason) { return s.src.MountID(fd), "" })
}

func (s *Snapshot) check(validate func() Reason, lookup func() (uint64, Reason)) Result {
	if s == nil || s.policy == nil {
		if s != nil && s.failure != "" {
			return Result{Unavailable, s.failure}
		}
		return Result{Unavailable, "profile_unreadable"}
	}
	if why := validate(); why != "" {
		return Result{OutsideStorage, why}
	}
	p := s.policy
	if !p.hidden {
		return Result{Allowed, "unrestricted"}
	}
	if s.mounts == nil {
		return Result{Unavailable, "mountinfo_unavailable"}
	}
	id, why := lookup()
	if why != "" {
		return Result{OutsideStorage, why}
	}
	m, ok := s.mounts[id]
	switch {
	case !ok:
		return Result{OutsideStorage, "mount_id_unknown"}
	case p.system[m.dev]:
		if !p.hasData {
			return Result{SystemDisk, "no_data_volume"}
		}
		return Result{SystemDisk, "system_disk"}
	case p.unsupported[m.dev] || strings.HasPrefix(m.fs, "fuse.mergerfs") || m.fs == "mergerfs":
		return Result{OutsideStorage, "unsupported_mount"}
	case p.user[m.dev]:
		return Result{Allowed, "user_volume"}
	default:
		return Result{OutsideStorage, "not_in_user_storage"}
	}
}
