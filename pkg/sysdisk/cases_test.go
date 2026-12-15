//go:build linux

package sysdisk_test

import (
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/NimoTech/NimoOS-Common/pkg/sysdisk"
	"github.com/NimoTech/NimoOS-Common/pkg/sysdisk/sysdisktest"
)

type sharedCase struct {
	ID         int
	Name       string
	PythonOnly bool `json:"python_only"`
	Profile    struct {
		Hidden bool
		Data   bool     `json:"has_data_volume"`
		Users  []string `json:"user_volume_devs"`
	}
	Variants []string `json:"profile_variants"`
	Mounts   map[string]string
	FS       struct {
		Dirs, Files, Noperm []string
		Loops               [][2]string
		Symlinks            map[string]string
	}
	Paths  []string
	Expect sysdisk.Verdict
	Common sysdisk.Verdict `json:"expect_common"`
	Code   sysdisk.Reason  `json:"expect_code"`
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func (c sharedCase) profile(t *testing.T, system []string, variant string) ([]byte, error) {
	p := map[string]any{
		"version": 1, "status": "ok", "hide_system_disk": c.Profile.Hidden, "has_data_volume": c.Profile.Data,
		"system_disk":      map[string]any{"block_devices": []string{"/dev/test"}, "devs": system},
		"user_volume_devs": map[string]any{"mount_devs": append([]string{}, c.Profile.Users...)},
		"data_volumes":     []any{}, "removable_volumes": []any{}, "anchors_on_system_disk": []string{}, "unsupported_mounts": []any{},
	}
	switch variant {
	case "":
	case "missing":
		return nil, fs.ErrNotExist
	case "not_json":
		return []byte("{"), nil
	case "unknown_version":
		p["version"] = 99
	case "missing_field":
		p["hide_system_disk"] = true
		delete(p, "has_data_volume")
	case "status_error":
		p["status"] = "error"
	default:
		t.Fatalf("unexpected profile variant %q", variant)
	}
	raw, err := json.Marshal(p)
	must(t, err)
	return raw, nil
}

// Only the virtual fixture models mount IDs by longest component prefix.
// The classifier sees an FD and a synthetic mountinfo, never that prefix.
func (c sharedCase) tree(t *testing.T, base map[string]string) (string, sysdisktest.Fixture) {
	root := t.TempDir()
	mkdir := func(p string) { must(t, os.MkdirAll(root+p, 0700)) }
	link := func(p, target string) {
		mkdir(filepath.Dir(p))
		if filepath.IsAbs(target) {
			target = root + target
		}
		must(t, os.Symlink(target, root+p))
	}
	points := map[string]string{}
	for p, d := range base {
		points[p] = d
	}
	for p, d := range c.Mounts {
		points[p] = d
	}
	for _, p := range c.FS.Dirs {
		mkdir(p)
	}
	for _, p := range c.FS.Files {
		mkdir(filepath.Dir(p))
		must(t, os.WriteFile(root+p, nil, 0600))
	}
	var table strings.Builder
	ids := map[string]uint64{}
	for p, d := range points {
		if _, err := os.Lstat(root + p); os.IsNotExist(err) {
			mkdir(p)
		}
		ids[p] = uint64(len(ids) + 1)
		fmt.Fprintf(&table, "%d 1 %s / %s rw - ext4 disk rw\n", ids[p], d, p)
	}
	for p, target := range c.FS.Symlinks {
		link(p, target)
	}
	for _, pair := range c.FS.Loops {
		link(pair[0], pair[1])
		link(pair[1], pair[0])
	}
	for _, p := range c.FS.Noperm {
		path := root + p
		must(t, os.Chmod(path, 0))
		t.Cleanup(func() { must(t, os.Chmod(path, 0700)) })
	}
	return root, sysdisktest.Fixture{
		ReadMountinfo: func() ([]byte, error) { return []byte(table.String()), nil },
		MountID: func(fd int) uint64 {
			path, err := os.Readlink("/proc/self/fd/" + strconv.Itoa(fd))
			must(t, err)
			if path != root && !strings.HasPrefix(path, root+"/") {
				t.Fatalf("outside fixture: %q", path)
			}
			rel := strings.TrimPrefix(path, root)
			best := "/"
			for p := range ids {
				if len(p) > len(best) && (rel == p || strings.HasPrefix(rel, p+"/")) {
					best = p
				}
			}
			return ids[best]
		},
	}
}

func TestSharedCases(t *testing.T) {
	raw, err := os.ReadFile("testdata/sysdisk_cases.json")
	must(t, err)
	var table struct {
		Schema int
		System []string          `json:"system_devs"`
		Base   map[string]string `json:"base_mounts"`
		Cases  []sharedCase
	}
	must(t, json.Unmarshal(raw, &table))
	if table.Schema != 1 || len(table.Cases) == 0 {
		t.Fatal("invalid case table")
	}
	reasons := map[string]sysdisk.Reason{
		"missing": "profile_missing", "not_json": "profile_invalid", "unknown_version": "profile_version",
		"missing_field": "profile_incomplete", "status_error": "profile_not_ok",
	}
	for _, c := range table.Cases {
		t.Run(fmt.Sprintf("%02d_%s", c.ID, c.Name), func(t *testing.T) {
			if c.PythonOnly {
				t.Skip("python_only")
			}
			root, f := c.tree(t, table.Base)
			if len(c.Paths) == 0 {
				t.Fatal("no paths")
			}
			if len(c.Variants) == 0 {
				c.Variants = []string{""}
			}
			for _, v := range c.Variants {
				profile, readErr := c.profile(t, table.System, v)
				f.ReadProfile = func() ([]byte, error) { return profile, readErr }
				snapshot := sysdisktest.New(f).Snapshot()
				want, why := c.Expect, c.Code
				if c.Common != "" {
					want, why = c.Common, ""
				}
				if v != "" {
					why = reasons[v]
				}
				for _, p := range c.Paths {
					if os.Geteuid() == 0 && underLockedDir(p, c.FS.Noperm) {
						continue
					}
					got := snapshot.Classify(root + p)
					if got.Verdict != want || (why != "" && got.Reason != why) {
						t.Errorf("%q variant %q: got %+v, want %s %s", p, v, got, want, why)
					}
				}
			}
		})
	}
}

func underLockedDir(path string, dirs []string) bool {
	for _, d := range dirs {
		if strings.HasPrefix(path, d+"/") {
			return true
		}
	}
	return false
}
