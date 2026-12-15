package engine

import (
	"strconv"
	"strings"
)

type mount struct {
	dev       device
	point, fs string
}

func decodeField(s string) (string, bool) {
	var b strings.Builder
	for {
		before, after, found := strings.Cut(s, "\\")
		if !found {
			if b.Len() == 0 {
				return s, true
			}
			b.WriteString(s)
			return b.String(), true
		}
		if len(after) < 3 {
			return "", false
		}
		c, err := strconv.ParseUint(after[:3], 8, 8)
		if err != nil || c == 0 {
			return "", false
		}
		b.WriteString(before)
		b.WriteByte(byte(c))
		s = after[3:]
	}
}

// Index by ID, not by mount point. Stacked mounts and file binds can share
// paths. The root field may be a synthetic name such as net:[...] for nsfs.
func parseMounts(raw []byte) map[uint64]mount {
	index := make(map[uint64]mount)
	seen := make(map[uint64]bool)
	for _, line := range strings.Split(strings.TrimSuffix(string(raw), "\n"), "\n") {
		left, right, ok := strings.Cut(line, " - ")
		fields := strings.Split(left, " ")
		id, err := strconv.ParseUint(fields[0], 10, 64)
		if err != nil || id == 0 {
			continue
		}
		// A repeated ID is ambiguous even if one row is malformed.
		// Remember it after deletion so a third row cannot restore it.
		if seen[id] {
			delete(index, id)
			continue
		}
		seen[id] = true

		// The source between the filesystem type and options can be empty.
		tail := strings.Split(right, " ")
		if !ok || len(fields) < 6 || len(tail) != 3 || !strings.HasPrefix(fields[4], "/") ||
			fields[3] == "" || fields[5] == "" || tail[0] == "" || tail[2] == "" {
			continue
		}
		_, parentErr := strconv.ParseUint(fields[1], 10, 64)
		dev, valid := parseDevice(fields[2])
		point, pointOK := decodeField(fields[4])
		if parentErr != nil || !valid || !pointOK {
			continue
		}
		index[id] = mount{dev, point, tail[0]}
	}
	if len(index) == 0 {
		return nil
	}
	return index
}
