// Package buildinfo carries the server version injected at build time.
package buildinfo

import "github.com/amby/amby/server/contracts"

// Version defaults to the frozen contract version and is overridden in release
// builds with -ldflags "-X github.com/amby/amby/server/internal/buildinfo.Version=<version>".
var Version = contracts.Version
