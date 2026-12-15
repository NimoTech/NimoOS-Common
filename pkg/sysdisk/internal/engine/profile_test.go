package engine

import (
	"errors"
	"io/fs"
	"os"
	"strings"
	"testing"
)

const sample = `{"version":1,"status":"ok","hide_system_disk":true,"has_data_volume":true,
 "system_disk":{"devs":["0:27"],"block_devices":["/dev/test"],"mounts":[{"mount_point":"/","dev":"0:27","fstype":"overlay"}]},
 "user_volume_devs":{"mount_devs":["8:2"]},
 "data_volumes":[{"mount_devs":["8:2"]}],"removable_volumes":[],
 "unsupported_mounts":[{"mount_point":"/pool","dev":"0:88","fstype":"fuse.mergerfs","reason":"merged_pool"}],
 "anchors_on_system_disk":[],"future":{"display":true}}`

func TestPolicyFields(t *testing.T) {
	for _, hidden := range []bool{false, true} {
		raw := sample
		if !hidden {
			raw = strings.Replace(raw, "true", "false", 1)
		}
		for _, key := range []string{"devs", "block_devices", "data_volumes", "removable_volumes", "mount_devs", "unsupported_mounts", "anchors_on_system_disk", "hide_system_disk", "has_data_volume"} {
			prefix := `"` + key + `":`
			for _, replacement := range []string{`"other":`, prefix + `null,"other":`, prefix + `0,"other":`} {
				changed := strings.Replace(raw, prefix, replacement, 1)
				if p, reason := parseProfile([]byte(changed), nil); p != nil || reason != "profile_incomplete" {
					t.Errorf("hidden=%v %s: %v", hidden, replacement, reason)
				}
			}
		}
		for _, field := range []string{`["0:27"]`, `["/dev/test"]`} {
			changed := strings.Replace(raw, field, "[]", 1)
			if p, _ := parseProfile([]byte(changed), nil); (p == nil) != hidden {
				t.Errorf("hidden=%v empty %s", hidden, field)
			}
		}
	}
	for _, bad := range []string{"0:0", "00:00", "0", "-1:1", "8:", "8: 2", "1:1:1", "4294967296:1", "8:x", ""} {
		raw := strings.Replace(sample, "8:2", bad, 1)
		if p, _ := parseProfile([]byte(raw), nil); p != nil {
			t.Errorf("accepted %q", bad)
		}
	}
	for old, replacement := range map[string]string{
		`"dev":"0:27"`:             `"dev":"0:0"`,
		`"dev":"0:88"`:             `"dev":"0:0"`,
		`[{"mount_devs":["8:2"]}]`: `[{"mount_devs":["0:0"]}]`,
		`"merged_pool"`:            `"unknown"`,
		`["/dev/test"]`:            `[null]`,
	} {
		if p, why := parseProfile([]byte(strings.Replace(sample, old, replacement, 1)), nil); p != nil || why != "profile_incomplete" {
			t.Errorf("accepted corrupted %q", old)
		}
	}
}

func TestReadFailures(t *testing.T) {
	for _, tc := range []struct {
		body   string
		err    error
		reason Reason
	}{
		{"", fs.ErrNotExist, "profile_missing"},
		{sample, errors.New("partial read"), "profile_unreadable"},
		{"null", nil, "profile_invalid"}, {"[]", nil, "profile_invalid"},
		{sample + "{}", nil, "profile_invalid"},
		{"{}", nil, "profile_incomplete"},
		{`{"version":1,"status":"error"}`, nil, "profile_not_ok"},
		{`{"version":99}`, nil, "profile_version"},
	} {
		if p, why := parseProfile([]byte(tc.body), tc.err); p != nil || why != tc.reason {
			t.Errorf("got %v, want %v", why, tc.reason)
		}
	}
}

func TestProfileBounds(t *testing.T) {
	file := t.TempDir() + "/profile"
	for _, n := range []int{maxProfile, maxProfile + 1024} {
		if err := os.WriteFile(file, []byte(sample+strings.Repeat(" ", n-len(sample))), 0600); err != nil {
			t.Fatal(err)
		}
		b, err := readProfile(file)
		if err != nil || len(b) != min(n, maxProfile+1) {
			t.Fatalf("read %d: %v", len(b), err)
		}
		_, why := parseProfile(b, err)
		if n == maxProfile && why != "" || n > maxProfile && why != "profile_invalid" {
			t.Errorf("size %d: %s", n, why)
		}
	}
}

func TestAtomicReplacement(t *testing.T) {
	file := t.TempDir() + "/profile"
	replace := func(raw string) {
		if err := os.WriteFile(file+".new", []byte(raw), 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(file+".new", file); err != nil {
			t.Fatal(err)
		}
	}
	c := New(Sources{
		ReadProfile:   func() ([]byte, error) { return readProfile(file) },
		ReadMountinfo: func() ([]byte, error) { return []byte("2 1 8:2 / / rw - ext4 dev rw"), nil },
		ResolvePath:   func(string) (uint64, Reason) { return 2, "" },
	})
	replace(sample)
	old := c.Snapshot()
	replace(strings.Replace(sample, "8:2", "8:3", 1))
	if c.Classify("/x").Verdict != OutsideStorage {
		t.Fatal("missed same-size replacement")
	}
	replace("{")
	if c.Classify("/x").Reason != "profile_invalid" {
		t.Fatal("kept stale policy")
	}
	if err := os.Remove(file); err != nil {
		t.Fatal(err)
	}
	if c.Classify("/x").Reason != "profile_missing" {
		t.Fatal("missed removal")
	}
	if old.Classify("/x").Verdict != Allowed {
		t.Fatal("changed existing snapshot")
	}
}
