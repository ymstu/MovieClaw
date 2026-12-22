//go:build windows

package library

import "os"

// inodeOf has no cheap equivalent on Windows: without a device/inode pair the
// engine falls back to the size + duration fingerprint, which is what the
// Python reference does when stat fails.
func inodeOf(_ os.FileInfo) *inodeKey { return nil }
