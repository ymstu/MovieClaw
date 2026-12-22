//go:build !windows

package library

import (
	"os"
	"syscall"
)

// inodeOf returns the (device, inode) pair of a stat result.
func inodeOf(info os.FileInfo) *inodeKey {
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return nil
	}
	return &inodeKey{Dev: uint64(stat.Dev), Ino: uint64(stat.Ino)}
}
