//go:build windows

package library

import (
	"os"
	"path/filepath"
)

// statDevice approximates st_dev on Windows by the volume name: hardlinks
// cannot cross volumes there either, which is the property being checked.
func statDevice(path string) (uint64, bool) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return 0, false
	}
	if _, err := os.Stat(abs); err != nil {
		return 0, false
	}
	volume := filepath.VolumeName(abs)
	var h uint64 = 1469598103934665603
	for i := 0; i < len(volume); i++ {
		h ^= uint64(volume[i])
		h *= 1099511628211
	}
	return h, true
}
