package engine

import (
	"strings"

	"golang.org/x/sys/unix"
)

func pathReason(err error) Reason {
	switch err {
	case unix.ELOOP:
		return "symlink_loop"
	case unix.EACCES, unix.EPERM:
		return "permission_denied"
	case unix.ENOTDIR:
		return "not_directory"
	case unix.ENOENT:
		return "missing_parent"
	default:
		return "path_io"
	}
}

func resolve(path string, lookup func(int) uint64) (uint64, Reason) {
	const flags = unix.O_PATH | unix.O_CLOEXEC
	// Let the kernel follow symlinks before interpreting "..". Cleaning or
	// joining any prefix would change which object is checked.
	fd, err := unix.Open(path, flags, 0)
	if err == nil {
		defer unix.Close(fd)
		return lookup(fd), ""
	}
	if err != unix.ENOENT {
		return 0, pathReason(err)
	}

	prefix := strings.TrimRight(path, "/")
	for prefix != "" {
		i := strings.LastIndexByte(prefix, '/')
		name := prefix[i+1:]
		prefix = strings.TrimRight(prefix[:i], "/")
		if name == ".." {
			return 0, "missing_parent"
		}
		if name == "." {
			continue
		}
		parent := prefix
		if parent == "" {
			parent = "/"
		}
		fd, err := unix.Open(parent, flags|unix.O_DIRECTORY, 0)
		if err == unix.ENOENT {
			continue
		}
		if err != nil {
			return 0, pathReason(err)
		}
		defer unix.Close(fd)
		if why := verifyMissing(fd, name); why != "" {
			return 0, why
		}
		return lookup(fd), ""
	}
	return 0, "missing_parent"
}

// ENOENT from open can also mean a dangling link. Check the first missing
// component relative to the pinned directory, without following that link.
func verifyMissing(dir int, name string) Reason {
	var st unix.Stat_t
	err := unix.Fstatat(dir, name, &st, unix.AT_SYMLINK_NOFOLLOW)
	switch {
	case err == unix.ENOENT:
		return ""
	case err != nil:
		return pathReason(err)
	case st.Mode&unix.S_IFMT == unix.S_IFLNK:
		return "dangling_symlink"
	default:
		return "path_changed"
	}
}
