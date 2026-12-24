package pluginhost

import (
	"archive/zip"
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"io"
	"strings"

	"github.com/movieclaw/movieclaw/server/internal/apperr"
	"github.com/movieclaw/movieclaw/server/internal/updatesign"
)

const (
	maxPackageBytes = 32 << 20
	maxWasmBytes    = 16 << 20
	maxWebFileBytes = 8 << 20
	maxWebFiles     = 200
	maxWebTotal     = 32 << 20
)

// ParsedPackage is a verified package ready to be persisted.
type ParsedPackage struct {
	Manifest      Manifest
	ManifestJSON  []byte
	Signature     string
	Wasm          []byte
	WasmSHA256    string
	PackageSHA256 string
	WebFiles      map[string][]byte
	Readme        string
}

// ParsePackage verifies and parses a .mcwasm zip package or a raw .wasm module.
// For raw .wasm modules the manifest and base64 signature must be supplied
// separately (multipart form fields). Signatures are always required.
func ParsePackage(filename string, data []byte, rawManifest, rawSignature, pubkeyB64 string) (*ParsedPackage, error) {
	if len(data) == 0 {
		return nil, apperr.BadRequest("wasmPlugins.errors.invalidPackage", map[string]any{"reason": "empty package"})
	}
	if len(data) > maxPackageBytes {
		return nil, apperr.BadRequest("wasmPlugins.errors.packageTooLarge", nil)
	}
	if pubkeyB64 == "" {
		return nil, apperr.BadRequest("wasmPlugins.errors.signatureRequired", nil)
	}
	isZip := len(data) >= 4 && data[0] == 'P' && data[1] == 'K' && data[2] == 3 && data[3] == 4
	isWasm := len(data) >= 4 && data[0] == 0 && data[1] == 'a' && data[2] == 's' && data[3] == 'm'
	if isZip || strings.HasSuffix(strings.ToLower(filename), ".mcwasm") {
		return parseZipPackage(data, pubkeyB64)
	}
	if isWasm || strings.HasSuffix(strings.ToLower(filename), ".wasm") {
		return parseRawWasm(data, rawManifest, rawSignature, pubkeyB64)
	}
	return nil, apperr.BadRequest("wasmPlugins.errors.unsupportedFormat", nil)
}

func parseRawWasm(data []byte, rawManifest, rawSignature, pubkeyB64 string) (*ParsedPackage, error) {
	if strings.TrimSpace(rawManifest) == "" || strings.TrimSpace(rawSignature) == "" {
		return nil, apperr.BadRequest("wasmPlugins.errors.signatureRequired", nil)
	}
	manifestBytes := []byte(rawManifest)
	if err := verifyManifestSignature(manifestBytes, []byte(rawSignature), pubkeyB64); err != nil {
		return nil, err
	}
	m, err := parseManifest(manifestBytes)
	if err != nil {
		return nil, apperr.BadRequest("wasmPlugins.errors.invalidManifest", map[string]any{"reason": "invalid json"})
	}
	if m.Entrypoint != "" && m.Entrypoint != "plugin.wasm" {
		return nil, apperr.BadRequest("wasmPlugins.errors.invalidManifest", map[string]any{"reason": "raw wasm entrypoint must be plugin.wasm"})
	}
	m.Entrypoint = "plugin.wasm"
	if err := m.Validate(); err != nil {
		return nil, err
	}
	if len(data) > maxWasmBytes {
		return nil, apperr.BadRequest("wasmPlugins.errors.packageTooLarge", nil)
	}
	sum := sha256.Sum256(data)
	wasmSHA := hex.EncodeToString(sum[:])
	if wasmSHA != m.SHA256 {
		return nil, apperr.BadRequest("wasmPlugins.errors.hashMismatch", nil)
	}
	pkgSum := sha256.Sum256(append(append([]byte{}, manifestBytes...), data...))
	return finishParsed(m, manifestBytes, rawSignature, data, wasmSHA, hex.EncodeToString(pkgSum[:]), map[string][]byte{}, ""), nil
}

func parseZipPackage(data []byte, pubkeyB64 string) (*ParsedPackage, error) {
	zr, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return nil, apperr.BadRequest("wasmPlugins.errors.invalidPackage", map[string]any{"reason": "invalid zip"})
	}
	if len(zr.File) > maxWebFiles+16 {
		return nil, apperr.BadRequest("wasmPlugins.errors.invalidPackage", map[string]any{"reason": "too many files"})
	}
	files := map[string][]byte{}
	var totalWeb int
	var totalAll int
	var webCount int
	for _, f := range zr.File {
		name := f.Name
		if strings.HasSuffix(name, "/") {
			continue
		}
		if !cleanRelativePath(name) {
			return nil, apperr.BadRequest("wasmPlugins.errors.pathTraversal", map[string]any{"path": name})
		}
		if f.Mode()&0o170000 == 0o120000 {
			return nil, apperr.BadRequest("wasmPlugins.errors.pathTraversal", map[string]any{"path": name})
		}
		rc, err := f.Open()
		if err != nil {
			return nil, apperr.BadRequest("wasmPlugins.errors.invalidPackage", map[string]any{"reason": "unreadable zip entry"})
		}
		limit := int64(maxWasmBytes + 1)
		if strings.HasPrefix(name, "web/") {
			limit = maxWebFileBytes + 1
		}
		raw, err := io.ReadAll(io.LimitReader(rc, limit))
		_ = rc.Close()
		if err != nil {
			return nil, apperr.BadRequest("wasmPlugins.errors.invalidPackage", map[string]any{"reason": "unreadable zip entry"})
		}
		if int64(len(raw)) > limit-1 {
			return nil, apperr.BadRequest("wasmPlugins.errors.packageTooLarge", map[string]any{"path": name})
		}
		totalAll += len(raw)
		if totalAll > maxPackageBytes*2 {
			return nil, apperr.BadRequest("wasmPlugins.errors.packageTooLarge", map[string]any{"path": name})
		}
		if strings.HasPrefix(name, "web/") {
			webCount++
			totalWeb += len(raw)
			if webCount > maxWebFiles || totalWeb > maxWebTotal {
				return nil, apperr.BadRequest("wasmPlugins.errors.packageTooLarge", map[string]any{"path": name})
			}
		}
		files[name] = raw
	}
	manifestBytes, ok := files["manifest.json"]
	if !ok {
		return nil, apperr.BadRequest("wasmPlugins.errors.invalidManifest", map[string]any{"reason": "missing manifest.json"})
	}
	m, err := parseManifest(manifestBytes)
	if err != nil {
		return nil, apperr.BadRequest("wasmPlugins.errors.invalidManifest", map[string]any{"reason": "invalid json"})
	}
	sigFile := m.Signature
	if sigFile == "" {
		sigFile = "manifest.json.sig"
	}
	if !cleanRelativePath(sigFile) {
		return nil, apperr.BadRequest("wasmPlugins.errors.pathTraversal", map[string]any{"path": sigFile})
	}
	sigRaw, ok := files[sigFile]
	if !ok {
		return nil, apperr.BadRequest("wasmPlugins.errors.signatureRequired", nil)
	}
	if err := verifyManifestSignature(manifestBytes, sigRaw, pubkeyB64); err != nil {
		return nil, err
	}
	if m.Entrypoint == "" {
		m.Entrypoint = "plugin.wasm"
	}
	if err := m.Validate(); err != nil {
		return nil, err
	}
	wasm, ok := files[m.Entrypoint]
	if !ok {
		return nil, apperr.BadRequest("wasmPlugins.errors.invalidPackage", map[string]any{"reason": "missing entrypoint"})
	}
	if len(wasm) > maxWasmBytes {
		return nil, apperr.BadRequest("wasmPlugins.errors.packageTooLarge", map[string]any{"path": m.Entrypoint})
	}
	sum := sha256.Sum256(wasm)
	wasmSHA := hex.EncodeToString(sum[:])
	if wasmSHA != m.SHA256 {
		return nil, apperr.BadRequest("wasmPlugins.errors.hashMismatch", nil)
	}
	if m.Permissions.Settings != nil && m.Permissions.Settings.Schema != "" {
		if !cleanRelativePath(m.Permissions.Settings.Schema) {
			return nil, apperr.BadRequest("wasmPlugins.errors.pathTraversal", map[string]any{"path": m.Permissions.Settings.Schema})
		}
		schemaRaw, ok := files[m.Permissions.Settings.Schema]
		if !ok {
			return nil, apperr.BadRequest("wasmPlugins.errors.invalidManifest", map[string]any{"reason": "missing settings schema"})
		}
		var schema SettingsSchema
		if err := json.Unmarshal(schemaRaw, &schema); err != nil {
			return nil, apperr.BadRequest("wasmPlugins.errors.invalidManifest", map[string]any{"reason": "invalid settings schema"})
		}
		if len(schema.Fields) > 0 {
			m.Permissions.Settings.Fields = schema.Fields
		}
	}
	if err := m.Validate(); err != nil {
		return nil, err
	}
	allowed := map[string]bool{
		"manifest.json": true,
		sigFile:         true,
		"README.md":     true,
		m.Entrypoint:    true,
	}
	if m.Permissions.Settings != nil && m.Permissions.Settings.Schema != "" {
		allowed[m.Permissions.Settings.Schema] = true
	}
	for name := range files {
		if allowed[name] || strings.HasPrefix(name, "web/") {
			continue
		}
		return nil, apperr.BadRequest("wasmPlugins.errors.invalidPackage", map[string]any{"reason": "unexpected file " + name})
	}
	webFiles := map[string][]byte{}
	for name, raw := range files {
		if strings.HasPrefix(name, "web/") {
			webFiles[strings.TrimPrefix(name, "web/")] = raw
		}
	}
	readme := string(files["README.md"])
	pkgSum := sha256.Sum256(data)
	normalized, err := json.Marshal(m)
	if err != nil {
		return nil, err
	}
	return finishParsed(m, normalized, string(sigRaw), wasm, wasmSHA, hex.EncodeToString(pkgSum[:]), webFiles, readme), nil
}

func finishParsed(m Manifest, manifestJSON []byte, sig string, wasm []byte, wasmSHA, pkgSHA string, web map[string][]byte, readme string) *ParsedPackage {
	if web == nil {
		web = map[string][]byte{}
	}
	return &ParsedPackage{
		Manifest:      m,
		ManifestJSON:  manifestJSON,
		Signature:     strings.TrimSpace(sig),
		Wasm:          wasm,
		WasmSHA256:    wasmSHA,
		PackageSHA256: pkgSHA,
		WebFiles:      web,
		Readme:        readme,
	}
}

func verifyManifestSignature(raw, sig []byte, pubkeyB64 string) error {
	if err := updatesign.Verify(raw, sig, pubkeyB64); err != nil {
		return apperr.BadRequest("wasmPlugins.errors.signatureInvalid", map[string]any{"reason": err.Error()})
	}
	return nil
}

// VerifyCatalogIndex verifies a signed catalog index (same Ed25519 scheme as
// app updates) and checks every listed package hash against its sha256 field.
func VerifyCatalogIndex(rawIndex, signature []byte, pubkeyB64 string) ([]CatalogEntry, error) {
	if err := updatesign.Verify(rawIndex, signature, pubkeyB64); err != nil {
		return nil, apperr.BadRequest("wasmPlugins.errors.signatureInvalid", map[string]any{"reason": err.Error()})
	}
	var doc struct {
		Plugins []CatalogEntry `json:"plugins"`
	}
	if err := json.Unmarshal(rawIndex, &doc); err != nil {
		return nil, apperr.BadRequest("wasmPlugins.errors.invalidManifest", map[string]any{"reason": "invalid catalog"})
	}
	for i := range doc.Plugins {
		e := &doc.Plugins[i]
		if !pluginIDRe.MatchString(e.ID) || !pluginVerRe.MatchString(e.Version) || !sha256HexRe.MatchString(e.SHA256) {
			return nil, apperr.BadRequest("wasmPlugins.errors.invalidManifest", map[string]any{"reason": "invalid catalog entry"})
		}
	}
	return doc.Plugins, nil
}

// CatalogEntry is one package entry in a signed plugin catalog index.
type CatalogEntry struct {
	ID      string `json:"id"`
	Name    string `json:"name,omitempty"`
	Version string `json:"version"`
	SHA256  string `json:"sha256"`
	URL     string `json:"url,omitempty"`
}

// VerifyPackageHash checks a downloaded package against the catalog sha256.
func VerifyPackageHash(data []byte, expected string) error {
	sum := sha256.Sum256(data)
	if hex.EncodeToString(sum[:]) != strings.ToLower(strings.TrimSpace(expected)) {
		return apperr.BadRequest("wasmPlugins.errors.hashMismatch", nil)
	}
	return nil
}

// DecodeSignature decodes a base64 signature for diagnostics.
func DecodeSignature(raw string) ([]byte, error) {
	return base64.StdEncoding.DecodeString(strings.TrimSpace(raw))
}
