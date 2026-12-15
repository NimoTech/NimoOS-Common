package sysdisk_test

import (
	"os"
	"testing"

	"github.com/NimoTech/NimoOS-Common/pkg/sysdisk"
	"github.com/NimoTech/NimoOS-Common/pkg/sysdisk/sysdisktest"
)

func TestBorrowedFD(t *testing.T) {
	path := t.TempDir() + "/file"
	opened, err := os.Create(path)
	must(t, err)
	fd := int(opened.Fd())
	f := fixture()
	f.ValidFD = nil
	f.ResolvePath = nil
	// The original object is a system file bind. The replacement is on a user volume.
	f.MountID = func(n int) uint64 {
		if n == fd {
			return 3
		}
		return 2
	}
	c := sysdisktest.New(f)
	must(t, os.Rename(path, path+".old"))
	must(t, os.WriteFile(path, nil, 0600))
	check(t, c.Classify(path), sysdisk.Allowed, "user_volume")
	check(t, c.ClassifyFD(fd), sysdisk.SystemDisk, "system_disk")
	_, err = opened.Stat()
	must(t, err)
	must(t, opened.Close())
	check(t, c.ClassifyFD(fd), sysdisk.OutsideStorage, "invalid_fd")
}
