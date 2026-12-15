package sysdisk_test

import (
	"io"
	"reflect"
	"strings"
	"testing"

	"github.com/NimoTech/NimoOS-Common/pkg/sysdisk"
	"github.com/NimoTech/NimoOS-Common/pkg/sysdisk/sysdisktest"
)

const dataRow = `{"id":"vol-A","mount_point":"/volume","display_name":"Data","fstype":"ext4","mount_devs":["8:1","8:2"]}`

const inventory = `{"version":1,"status":"ok","hide_system_disk":true,"has_data_volume":true,
 "system_disk":{"block_devices":["/dev/test"],"devs":["0:27"]},
 "user_volume_devs":{"mount_devs":["8:1","8:2"]},"unsupported_mounts":[],
 "primary_data_volume":"vol-A","data_volumes":[` + dataRow + `],
 "removable_volumes":[],"anchors_on_system_disk":["AppData"]}`

func inventorySnapshot(raw string) *sysdisk.Snapshot {
	f := fixture()
	f.ReadProfile = func() ([]byte, error) { return []byte(raw), nil }
	return sysdisktest.New(f).Snapshot()
}

func TestFactsCopy(t *testing.T) {
	reads := 0
	c := sysdisktest.New(sysdisktest.Fixture{
		ReadProfile: func() ([]byte, error) {
			reads++
			if reads > 1 {
				return nil, io.ErrUnexpectedEOF
			}
			return []byte(inventory), nil
		},
	})
	s := c.Snapshot()
	id := "vol-A"
	want := sysdisk.Facts{
		HideSystemDisk: true, HasDataVolume: true, PrimaryDataVolume: &id,
		DataVolumes: []sysdisk.Volume{{
			ID: id, MountPoint: "/volume", DisplayName: "Data", FSType: "ext4", MountDevs: []string{"8:1", "8:2"},
		}},
		AnchorsOnSystemDisk: []string{"AppData"},
	}
	for i := 0; i < 2; i++ {
		got, err := s.Facts()
		if err != nil || !reflect.DeepEqual(got, want) || reads != 1 {
			t.Fatalf("Facts() = %+v, %v after %d reads, want %+v from one read", got, err, reads, want)
		}
		*got.PrimaryDataVolume = "other"
		got.DataVolumes[0].DisplayName = "other"
		got.DataVolumes[0].MountDevs[0] = "0:27"
		got.AnchorsOnSystemDisk[0] = "other"
	}
	// A new snapshot must not reuse the last successful read.
	requireUnavailable(t, c.Snapshot())
}

func TestFactsNullPrimary(t *testing.T) {
	raw := strings.Replace(inventory, `"primary_data_volume":"vol-A"`, `"primary_data_volume":null`, 1)
	got, err := inventorySnapshot(raw).Facts()
	if err != nil || got.PrimaryDataVolume != nil || !got.HasDataVolume || len(got.DataVolumes) != 1 {
		t.Fatalf("with data volume: %+v, %v", got, err)
	}

	raw = strings.NewReplacer(
		`"hide_system_disk":true`, `"hide_system_disk":false`,
		`"has_data_volume":true`, `"has_data_volume":false`,
		dataRow, "", `"AppData"`, "", `"8:1","8:2"`, "",
	).Replace(raw)
	got, err = inventorySnapshot(raw).Facts()
	want := sysdisk.Facts{DataVolumes: []sysdisk.Volume{}, AnchorsOnSystemDisk: []string{}}
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("without data volume: %+v, %v", got, err)
	}
}

func requireUnavailable(t *testing.T, s *sysdisk.Snapshot) {
	t.Helper()
	got, err := s.Facts()
	if err == nil || !reflect.DeepEqual(got, sysdisk.Facts{HideSystemDisk: true}) {
		t.Fatalf("expected unavailable with no partial inventory, got %+v, %v", got, err)
	}
}

func TestFactsInvalidProfile(t *testing.T) {
	requireUnavailable(t, nil)
	requireUnavailable(t, new(sysdisk.Snapshot))
	for _, tc := range []struct{ name, from, to string }{
		{"status", `"ok"`, `"error"`},
		{"missing hide", `"hide_system_disk":true,`, ""},
		{"wrong data flag", `"has_data_volume":true`, `"has_data_volume":1`},
		{"missing data volumes", `"data_volumes":[` + dataRow + `],`, ""},
		{"invalid devices", `"mount_devs":["8:1","8:2"]}]`, `"mount_devs":[false]}]`},
		{"missing anchors", `,"anchors_on_system_disk":["AppData"]`, ""},
		{"invalid anchor", `"AppData"`, "null"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			requireUnavailable(t, inventorySnapshot(strings.Replace(inventory, tc.from, tc.to, 1)))
		})
	}
}

func TestFactsOnlyValidation(t *testing.T) {
	for _, tc := range []struct{ name, from, to string }{
		{"missing primary", `"primary_data_volume":"vol-A",`, ""},
		{"invalid primary", `"primary_data_volume":"vol-A"`, `"primary_data_volume":false`},
		{"unknown primary", `"primary_data_volume":"vol-A"`, `"primary_data_volume":"other"`},
		{"missing ID", `"id":"vol-A",`, ""},
		{"duplicate ID", dataRow, dataRow + "," + dataRow},
		{"wrong mount point", `"/volume"`, `"relative"`},
		{"wrong display name", `"Data"`, "1"},
		{"empty filesystem", `"ext4"`, `""`},
		{"inconsistent data flag", `"has_data_volume":true`, `"has_data_volume":false`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := inventorySnapshot(strings.Replace(inventory, tc.from, tc.to, 1))
			requireUnavailable(t, s)
			check(t, s.Classify("/volume"), sysdisk.Allowed, "user_volume")
			check(t, s.ClassifyFD(2), sysdisk.Allowed, "user_volume")
		})
	}
}
