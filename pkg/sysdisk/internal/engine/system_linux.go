package engine

import (
	"os"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"
)

func System() *Checker {
	return New(Sources{
		ReadProfile:   func() ([]byte, error) { return readProfile("/var/run/nimoos/device-profile.json") },
		ReadMountinfo: func() ([]byte, error) { return os.ReadFile("/proc/self/mountinfo") },
		MountID:       func(fd int) uint64 { return mountID(fd, unix.Statx, os.ReadFile) },
	})
}

func validFD(fd int) bool {
	if fd < 0 || int(int32(fd)) != fd {
		return false
	}
	_, err := unix.FcntlInt(uintptr(fd), unix.F_GETFD, 0)
	return err == nil
}

// STATX_MNT_ID_UNIQUE does not correspond to the IDs in mountinfo.
// Never fall back to an inode's device number (notably on overlayfs).
func mountID(fd int, statx func(int, string, int, int, *unix.Statx_t) error, read func(string) ([]byte, error)) uint64 {
	var st unix.Statx_t
	if statx(fd, "", unix.AT_EMPTY_PATH, unix.STATX_MNT_ID, &st) == nil &&
		st.Mask&unix.STATX_MNT_ID != 0 && st.Mnt_id != 0 {
		return st.Mnt_id
	}
	info, err := read("/proc/self/fdinfo/" + strconv.Itoa(fd))
	if err != nil {
		return 0
	}
	for _, line := range strings.Split(string(info), "\n") {
		if s, ok := strings.CutPrefix(line, "mnt_id:"); ok {
			id, err := strconv.ParseUint(strings.TrimSpace(s), 10, 64)
			if err == nil {
				return id
			}
			return 0
		}
	}
	return 0
}
