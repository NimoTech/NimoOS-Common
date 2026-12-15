package engine

import (
	"fmt"
	"slices"
	"strings"
)

// Facts is a caller-owned copy of one device profile's storage inventory.
type Facts struct {
	HideSystemDisk      bool     `json:"hide_system_disk"`
	HasDataVolume       bool     `json:"has_data_volume"`
	PrimaryDataVolume   *string  `json:"primary_data_volume"` // nil when no primary was selected
	DataVolumes         []Volume `json:"data_volumes"`
	AnchorsOnSystemDisk []string `json:"anchors_on_system_disk"`
}

// Volume identifies one data filesystem and its mount devices.
type Volume struct {
	ID          string   `json:"id"`
	MountPoint  string   `json:"mount_point"`
	DisplayName string   `json:"display_name"`
	FSType      string   `json:"fstype"`
	MountDevs   []string `json:"mount_devs"`
}

// Facts returns a fresh copy without consulting the mount table or rereading
// the profile. On error the inventory is unavailable. Callers must check the
// error before using any fields. Use Classify or ClassifyFD for access checks.
func (s *Snapshot) Facts() (Facts, error) {
	if s == nil || s.policy == nil {
		reason := Reason("profile_unreadable")
		if s != nil && s.failure != "" {
			reason = s.failure
		}
		return unavailableFacts(reason)
	}
	p := s.policy
	if !p.primaryPresent || p.hasData != (len(p.volumes) != 0) {
		return unavailableFacts("profile_incomplete")
	}

	volumes := make([]Volume, len(p.volumes))
	ids := make(map[string]bool, len(p.volumes))
	for i, raw := range p.volumes {
		// parseProfile already validated each row's mount_devs. Build a
		// new slice here so callers cannot mutate the snapshot or each other.
		row, _ := raw.(map[string]any)
		v := &volumes[i]
		v.ID, _ = row["id"].(string)
		v.MountPoint, _ = row["mount_point"].(string)
		v.DisplayName, _ = row["display_name"].(string)
		v.FSType, _ = row["fstype"].(string)
		v.MountDevs, _ = stringList(row["mount_devs"])
		if v.ID == "" || ids[v.ID] || v.DisplayName == "" || v.FSType == "" ||
			!strings.HasPrefix(v.MountPoint, "/") || strings.IndexByte(v.MountPoint, 0) >= 0 {
			return unavailableFacts("profile_incomplete")
		}
		ids[v.ID] = true
	}

	facts := Facts{
		HideSystemDisk: p.hidden, HasDataVolume: p.hasData,
		DataVolumes: volumes, AnchorsOnSystemDisk: slices.Clone(p.anchors),
	}
	if p.primary != nil {
		id, ok := p.primary.(string)
		if !ok || !ids[id] {
			return unavailableFacts("profile_incomplete")
		}
		facts.PrimaryDataVolume = &id
	}
	return facts, nil
}

func unavailableFacts(reason Reason) (Facts, error) {
	// Never default to an unrestricted policy, even on a failed read.
	return Facts{HideSystemDisk: true}, fmt.Errorf("sysdisk: %s: %s", Unavailable, reason)
}
