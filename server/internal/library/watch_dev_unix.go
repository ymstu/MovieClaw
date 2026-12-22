//go:build !windows

package library

import (
	"os"
	"syscall"
)

// statDevice returns the filesystem device id of path (st_dev), the check
// import_watch_config._validate uses for hardlink feasibility.
func statDevice(path string) (uint64, bool) {
	info, err := os.Stat(path)
	if err != nil {
		return 0, false
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, false
	}
	return uint64(stat.Dev), true
}
