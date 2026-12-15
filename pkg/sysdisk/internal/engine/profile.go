package engine

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"os"
	"strconv"
	"strings"
	"unicode/utf8"
)

const maxProfile = 1 << 20

func readProfile(path string) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return io.ReadAll(io.LimitReader(f, maxProfile+1))
}

type device struct{ major, minor uint32 }
type devices map[device]bool
type policy struct {
	hidden, hasData           bool
	system, user, unsupported devices
	anchors                   []string
	volumes                   []any
	primary                   any
	primaryPresent            bool
}

func parseDevice(s string) (device, bool) {
	a, b, ok := strings.Cut(s, ":")
	if !ok {
		return device{}, false
	}
	major, e1 := strconv.ParseUint(a, 10, 32)
	minor, e2 := strconv.ParseUint(b, 10, 32)
	return device{uint32(major), uint32(minor)}, e1 == nil && e2 == nil && (major != 0 || minor != 0)
}

// Read exact keys and distinguish absent/null fields from false and [].
// In particular, missing hide_system_disk must never select unrestricted.
func parseProfile(raw []byte, err error) (*policy, Reason) {
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return nil, "profile_missing"
	case err != nil:
		return nil, "profile_unreadable"
	case len(raw) > maxProfile || !utf8.Valid(raw) || !json.Valid(raw):
		return nil, "profile_invalid"
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var obj map[string]any
	if dec.Decode(&obj) != nil || obj == nil {
		return nil, "profile_invalid"
	}
	v, vOK := obj["version"].(json.Number)
	status, sOK := obj["status"].(string)
	if !vOK {
		return nil, "profile_incomplete"
	}
	if v != "1" {
		return nil, "profile_version"
	}
	if !sOK {
		return nil, "profile_incomplete"
	}
	if status != "ok" {
		return nil, "profile_not_ok"
	}

	hidden, hOK := obj["hide_system_disk"].(bool)
	data, dOK := obj["has_data_volume"].(bool)
	system, _ := obj["system_disk"].(map[string]any)
	user, _ := obj["user_volume_devs"].(map[string]any)
	blocks, bOK := stringList(system["block_devices"])
	sys := deviceList(system["devs"])
	users := deviceList(user["mount_devs"])
	unsupported := mountDevices(obj["unsupported_mounts"], true)
	anchors, anchorsOK := stringList(obj["anchors_on_system_disk"])
	if !hOK || !dOK || !bOK || sys == nil || users == nil || unsupported == nil || !anchorsOK ||
		!validVolumes(obj["data_volumes"]) || !validVolumes(obj["removable_volumes"]) ||
		(hidden && (len(blocks) == 0 || len(sys) == 0)) {
		return nil, "profile_incomplete"
	}
	if mounts, present := system["mounts"]; present && mountDevices(mounts, false) == nil {
		return nil, "profile_incomplete"
	}
	// Retain inventory from this read. Only Facts needs the extra volume
	// metadata and the distinction between a null and a missing primary ID.
	volumes, _ := obj["data_volumes"].([]any)
	primary, present := obj["primary_data_volume"]
	return &policy{
		hidden: hidden, hasData: data, system: sys, user: users, unsupported: unsupported,
		anchors: anchors, volumes: volumes, primary: primary, primaryPresent: present,
	}, ""
}

func stringList(x any) ([]string, bool) {
	list, ok := x.([]any)
	if !ok {
		return nil, false
	}
	out := make([]string, 0, len(list))
	for _, item := range list {
		s, _ := item.(string)
		if s == "" {
			return nil, false
		}
		out = append(out, s)
	}
	return out, true
}

func deviceList(x any) devices {
	items, ok := stringList(x)
	if !ok {
		return nil
	}
	out := make(devices, len(items))
	for _, s := range items {
		dev, ok := parseDevice(s)
		if !ok {
			return nil
		}
		out[dev] = true
	}
	return out
}

func validVolumes(x any) bool {
	volumes, ok := x.([]any)
	for _, v := range volumes {
		volume, _ := v.(map[string]any)
		if len(deviceList(volume["mount_devs"])) == 0 {
			return false
		}
	}
	return ok
}

func mountDevices(x any, unsupported bool) devices {
	mounts, ok := x.([]any)
	if !ok {
		return nil
	}
	out := make(devices, len(mounts))
	for _, entry := range mounts {
		m, _ := entry.(map[string]any)
		s, _ := m["dev"].(string)
		d, ok := parseDevice(s)
		point, _ := m["mount_point"].(string)
		fsType, _ := m["fstype"].(string)
		if !ok || !strings.HasPrefix(point, "/") || fsType == "" || (unsupported && m["reason"] != "merged_pool") {
			return nil
		}
		out[d] = true
	}
	return out
}
