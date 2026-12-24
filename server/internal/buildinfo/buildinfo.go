// Package buildinfo carries the server version injected at build time.
package buildinfo

import "github.com/movieclaw/movieclaw/server/contracts"

// Version defaults to the frozen contract version and is overridden in release
// builds with -ldflags "-X github.com/movieclaw/movieclaw/server/internal/buildinfo.Version=<version>".
var Version = contracts.Version
