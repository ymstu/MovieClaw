// Package contracts embeds the frozen v0.54.0 API and SQLite schema contracts.
package contracts

import (
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"strings"
)

//go:embed openapi.json
var OpenAPI []byte

//go:embed schema-baseline.sql
var SchemaBaseline string

// Version is the Python server version the contracts were exported from.
const Version = "0.54.0"

// AlembicHead is the migration revision the schema baseline ends at.
const AlembicHead = "c4e8a1d7f293"

// DomainTableCount is the number of domain tables in the v0.54.0 baseline.
const DomainTableCount = 82

// SpecHash is the first 16 hex characters of SHA-256 over the canonical spec
// bytes without the trailing newline. It matches movieclaw_api.export_openapi.
var SpecHash = computeSpecHash(OpenAPI)

func computeSpecHash(spec []byte) string {
	canonical := strings.TrimSuffix(string(spec), "\n")
	sum := sha256.Sum256([]byte(canonical))
	return hex.EncodeToString(sum[:])[:16]
}
