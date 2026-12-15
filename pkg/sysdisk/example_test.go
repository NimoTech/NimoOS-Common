package sysdisk_test

import (
	"fmt"

	"github.com/NimoTech/NimoOS-Common/pkg/sysdisk"
)

func ExampleChecker_Snapshot() {
	checker := sysdisk.NewChecker()
	batch := checker.Snapshot()
	for _, path := range []string{"/DATA/Documents", "/media/usb"} {
		result := batch.Classify(path)
		fmt.Println(path, result.Verdict, result.Reason)
	}
	// For a later write, check the opened file with checker.ClassifyFD
	// before changing its contents. Do not reuse the listing snapshot.
}
