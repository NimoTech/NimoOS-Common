package engine

import (
	"os"
	"strings"
	"testing"

	"golang.org/x/sys/unix"
)

func TestMountID(t *testing.T) {
	for _, tc := range []struct {
		err  error
		mask uint32
		info string
		want uint64
	}{
		{nil, unix.STATX_MNT_ID, "", 17},
		{nil, 0, "mnt_id:\t22\n", 22},
		{unix.ENOSYS, 0, "pos:\t1\nmnt_id:\t3\nino:\t99\n", 3},
		{unix.EPERM, 0, "mnt_id:\tbad", 0},
		{unix.EPERM, 0, "mnt_id:\t18446744073709551616", 0},
		{unix.EPERM, 0, "ino:\t99", 0},
		{unix.EPERM, 0, "", 0},
	} {
		got := mountID(5, func(fd int, path string, flags, mask int, st *unix.Statx_t) error {
			if fd != 5 || path != "" || flags != unix.AT_EMPTY_PATH || mask != unix.STATX_MNT_ID {
				t.Fatal("incorrect statx arguments")
			}
			st.Mask = tc.mask
			st.Mnt_id = 17
			return tc.err
		}, func(path string) ([]byte, error) {
			if path != "/proc/self/fdinfo/5" || tc.want == 17 {
				t.Fatalf("unexpected read %q", path)
			}
			if tc.info == "" {
				return nil, os.ErrPermission
			}
			return []byte(tc.info), nil
		})
		if got != tc.want {
			t.Errorf("%+v: got %d", tc, got)
		}
	}
}

func TestMountTable(t *testing.T) {
	row := "1 9 0:27 / / rw shared:17 - overlay overlay rw\n"
	extra := "2 1 0:15 net:[402653] /a\\040b\\134c rw - nsfs nsfs rw\n"
	idx := parseMounts([]byte(row + extra))
	if len(idx) != 2 || idx[2].point != "/a b\\c" || idx[2].dev != (device{0, 15}) {
		t.Fatalf("bad index: %v", idx)
	}
	for _, bad := range []string{"", row + row, row + row + row, "garbage", strings.Replace(row, "0:27", "0:0", 1),
		"bad 1 8:1 / / rw - ext4 disk rw", "2 x 8:1 / / rw - ext4 disk rw", "2 1 8:1 / / rw - ext4",
		"2 1 8:1 / relative rw - ext4 disk rw", "2 1 8:1 / /bad\\xyz rw - ext4 disk rw"} {
		if parseMounts([]byte(bad)) != nil {
			t.Errorf("accepted %q", bad)
		}
	}
	emptySource := "3 1 0:20 / /tmp rw - tmpfs  rw\n"
	for _, mixed := range []string{
		row + "\ngarbage\n",
		row + extra + extra,
		row + extra + "2 malformed\n",
		"2 malformed\n" + row + extra,
	} {
		idx := parseMounts([]byte(mixed + emptySource))
		if len(idx) != 2 || idx[1].fs != "overlay" || idx[3].fs != "tmpfs" {
			t.Errorf("mixed table %q: %v", mixed, idx)
		}
	}
}

func TestPath(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(root+"/file", nil, 0600); err != nil {
		t.Fatal(err)
	}
	for name, target := range map[string]string{"loop": "loop", "dangling": "missing", "link": "."} {
		if err := os.Symlink(target, root+"/"+name); err != nil {
			t.Fatal(err)
		}
	}
	dir, err := os.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	defer dir.Close()
	if why := verifyMissing(int(dir.Fd()), "file"); why != "path_changed" {
		t.Fatal(why)
	}
	for path, want := range map[string]Reason{
		"/file": "", "/file/": "not_directory", "/file/x": "not_directory", "/loop": "symlink_loop",
		"/dangling/child": "dangling_symlink", "/dangling": "dangling_symlink",
		"/new/../other": "missing_parent", "/link//./new//./dir/": "", "/new/./": "", "/link/../" + strings.Repeat("x", 300): "path_io",
	} {
		owned := -1
		id, why := resolve(root+path, func(fd int) uint64 { owned = fd; return 3 })
		if why != want || (id == 3) != (want == "") {
			t.Errorf("%s: %d %q, want %q", path, id, why, want)
		}
		if owned >= 0 && validFD(owned) {
			t.Error("temporary fd still open")
		}
	}
	if pathReason(unix.EACCES) != "permission_denied" || pathReason(unix.EIO) != "path_io" {
		t.Fatal("unexpected errno mapping")
	}
}
