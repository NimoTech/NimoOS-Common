package sysdisk_test

import (
	"io"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/NimoTech/NimoOS-Common/pkg/sysdisk"
	"github.com/NimoTech/NimoOS-Common/pkg/sysdisk/sysdisktest"
)

const policy = `{"version":1,"status":"ok","hide_system_disk":true,"has_data_volume":true,
 "system_disk":{"block_devices":["/dev/test"],"devs":["0:27"]},
 "user_volume_devs":{"mount_devs":["0:27","8:01","0:31","0:32"]},
 "unsupported_mounts":[{"dev":"0:31","mount_point":"/pool","fstype":"fuse.mergerfs","reason":"merged_pool"}],
 "data_volumes":[],"removable_volumes":[],"anchors_on_system_disk":[]}`

const mounts = `1 9 0:27 / / rw - overlay none rw
2 1 8:1 / /volume rw shared:2 - ext4 disk rw
3 2 0:27 /file /volume/f rw - overlay none rw
4 1 0:31 / /alias rw - fuse other rw
5 1 0:32 / /pool rw - fuse.mergerfs.foo none rw
6 1 0:33 / /unlisted rw - tmpfs none rw
7 2 0:27 / /volume rw - overlay none rw
9 2 8:1 /@subvol /volume/nested rw - btrfs disk rw,subvol=/@subvol
`

func fixture() sysdisktest.Fixture {
	return sysdisktest.Fixture{
		ReadProfile:   func() ([]byte, error) { return []byte(policy), nil },
		ReadMountinfo: func() ([]byte, error) { return []byte(mounts), nil },
		ValidFD:       func(fd int) bool { return fd < 10 },
		MountID:       func(fd int) uint64 { return uint64(fd) },
		ResolvePath:   func(path string) (uint64, sysdisk.Reason) { return 2, "" },
	}
}

func check(t *testing.T, got sysdisk.Result, v sysdisk.Verdict, r sysdisk.Reason) {
	t.Helper()
	if got.Verdict != v || got.Reason != r {
		t.Errorf("got %+v, want %s / %s", got, v, r)
	}
}

func TestDecisions(t *testing.T) {
	c := sysdisktest.New(fixture())
	s := c.Snapshot()
	check(t, s.ClassifyFD(1), sysdisk.SystemDisk, "system_disk")
	check(t, s.ClassifyFD(2), sysdisk.Allowed, "user_volume")
	check(t, s.ClassifyFD(3), sysdisk.SystemDisk, "system_disk")
	check(t, s.ClassifyFD(4), sysdisk.OutsideStorage, "unsupported_mount")
	check(t, s.ClassifyFD(5), sysdisk.OutsideStorage, "unsupported_mount")
	check(t, s.ClassifyFD(6), sysdisk.OutsideStorage, "not_in_user_storage")
	check(t, s.ClassifyFD(7), sysdisk.SystemDisk, "system_disk")
	check(t, s.ClassifyFD(8), sysdisk.OutsideStorage, "mount_id_unknown")
	check(t, s.ClassifyFD(9), sysdisk.Allowed, "user_volume")
	check(t, s.ClassifyFD(0), sysdisk.OutsideStorage, "mount_id_unknown")
	check(t, s.ClassifyFD(10), sysdisk.OutsideStorage, "invalid_fd")
}

func TestPrecedence(t *testing.T) {
	check(t, new(sysdisk.Checker).Classify("/"), sysdisk.Unavailable, "profile_unreadable")
	check(t, new(sysdisk.Snapshot).ClassifyFD(-1), sysdisk.Unavailable, "profile_unreadable")
	f := fixture()
	f.ReadProfile = func() ([]byte, error) { return nil, io.ErrUnexpectedEOF }
	f.ReadMountinfo = func() ([]byte, error) { panic("unexpected mount table lookup") }
	f.MountID = func(int) uint64 { panic("unexpected FD lookup") }
	f.ResolvePath = func(string) (uint64, sysdisk.Reason) { panic("unexpected path lookup") }
	c := sysdisktest.New(f)
	check(t, c.Classify(""), sysdisk.Unavailable, "profile_unreadable")
	check(t, c.ClassifyFD(-1), sysdisk.Unavailable, "profile_unreadable")
	f.ReadProfile = func() ([]byte, error) { return []byte(strings.Replace(policy, "true", "false", 1)), nil }
	c = sysdisktest.New(f)
	for _, p := range []string{"", "relative", "/bad\x00path"} {
		check(t, c.Classify(p), sysdisk.OutsideStorage, "invalid_path")
	}
	check(t, c.ClassifyFD(-1), sysdisk.OutsideStorage, "invalid_fd")
	check(t, c.ClassifyFD(10), sysdisk.OutsideStorage, "invalid_fd")
	check(t, c.Classify("/pool"), sysdisk.Allowed, "unrestricted")
	check(t, c.ClassifyFD(1), sysdisk.Allowed, "unrestricted")
	f.ReadProfile = fixture().ReadProfile
	f.ReadMountinfo = func() ([]byte, error) { return []byte(mounts), io.ErrUnexpectedEOF }
	s := sysdisktest.New(f).Snapshot()
	check(t, s.Classify("/"), sysdisk.Unavailable, "mountinfo_unavailable")
	check(t, s.ClassifyFD(2), sysdisk.Unavailable, "mountinfo_unavailable")
	check(t, s.Classify(""), sysdisk.OutsideStorage, "invalid_path")
}

func TestMountFailureScope(t *testing.T) {
	const mixed = "1 9 0:27 / / rw - overlay overlay rw\n" +
		"2 1 8:1 / /volume rw - ext4  rw\n" +
		"3 1 0:0 / /bad rw - tmpfs none rw\n" +
		"4 1 8:1 / /volume rw - ext4 disk rw\n" +
		"4 1 0:27 / /other rw - overlay none rw\n" +
		"5 1 8:1 / /bad\\xyz rw - ext4 disk rw\n" +
		"6 1 8:1 / /bad rw - ext4\n"
	f := fixture()
	f.ReadMountinfo = func() ([]byte, error) { return []byte(mixed), nil }
	s := sysdisktest.New(f).Snapshot()
	check(t, s.ClassifyFD(1), sysdisk.SystemDisk, "system_disk")
	check(t, s.ClassifyFD(2), sysdisk.Allowed, "user_volume")
	for _, fd := range []int{3, 4, 5, 6} {
		check(t, s.ClassifyFD(fd), sysdisk.OutsideStorage, "mount_id_unknown")
	}
	for _, bad := range []string{"", "\n", "broken\n2 1 0:0 / / rw - ext4 disk rw\n"} {
		f.ReadMountinfo = func() ([]byte, error) { return []byte(bad), nil }
		check(t, sysdisktest.New(f).ClassifyFD(2), sysdisk.Unavailable, "mountinfo_unavailable")
	}
}

func TestSharedSnapshot(t *testing.T) {
	var profiles, tables atomic.Int32
	f := fixture()
	f.ReadProfile = func() ([]byte, error) { profiles.Add(1); return []byte(policy), nil }
	f.ReadMountinfo = func() ([]byte, error) { tables.Add(1); return []byte(mounts), nil }
	c := sysdisktest.New(f)
	s := c.Snapshot()
	var wg sync.WaitGroup
	const n = 32
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			check(t, s.Classify("/x"), sysdisk.Allowed, "user_volume")
			check(t, s.ClassifyFD(1), sysdisk.SystemDisk, "system_disk")
			check(t, c.Classify("/x"), sysdisk.Allowed, "user_volume")
			check(t, c.ClassifyFD(2), sysdisk.Allowed, "user_volume")
		}()
	}
	wg.Wait()
	if profiles.Load() != 2*n+1 || tables.Load() != 2*n+1 {
		t.Fatalf("reads: %d profiles, %d tables", profiles.Load(), tables.Load())
	}
}
