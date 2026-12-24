// Package releaseartifact builds and verifies the Go overlay release artifacts
// consumed by the in-app updater (manifest.json + Ed25519 signature).
package releaseartifact

import (
	"archive/tar"
	"compress/gzip"
	"crypto/ed25519"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/movieclaw/movieclaw/server/contracts"
)

var (
	safeVersionRe  = regexp.MustCompile(`^\d+(?:\.\d+)*(?:-[0-9A-Za-z.-]+)?(?:\+[0-9A-Za-z.-]+)?$`)
	safePlatformRe = regexp.MustCompile(`^[a-z0-9]+/[a-z0-9]+$`)
)

// ManifestFile is one platform artifact entry in manifest.json.
type ManifestFile struct {
	SHA256 string `json:"sha256"`
	Size   int64  `json:"size"`
	URL    string `json:"url"`
}

// Manifest is the release manifest written to manifest.json.
type Manifest struct {
	Schema          int                     `json:"schema"`
	Version         string                  `json:"version"`
	RequiresRuntime int                     `json:"requires_runtime"`
	Changelog       string                  `json:"changelog"`
	DownloadBaseURL string                  `json:"download_base_url"`
	Platforms       map[string]string       `json:"platforms"`
	AlembicHeads    []string                `json:"alembic_heads"`
	Files           map[string]ManifestFile `json:"files"`
}

// BuildOptions describes one release artifact build.
type BuildOptions struct {
	OutDir          string
	Version         string
	RequiresRuntime int
	Platforms       map[string]string
	DownloadBaseURL string
	Changelog       string
	AlembicHeads    []string
	SigningKeyPEM   []byte
}

// VerifyOptions describes artifact validation.
type VerifyOptions struct {
	Dir              string
	ExpectedVersion  string
	PublicKeyB64     string
	RequireSignature bool
}

// Build packs each platform stage directory into a deterministic tar.gz,
// writes manifest.json and optionally signs it with manifest.json.sig.
func Build(opts BuildOptions) (*Manifest, error) {
	if !safeVersionRe.MatchString(strings.TrimSpace(opts.Version)) {
		return nil, fmt.Errorf("invalid version %q", opts.Version)
	}
	if opts.RequiresRuntime < 0 {
		return nil, fmt.Errorf("invalid requires_runtime %d", opts.RequiresRuntime)
	}
	if len(opts.Platforms) == 0 {
		return nil, errors.New("no platforms provided")
	}
	baseURL := strings.TrimRight(strings.TrimSpace(opts.DownloadBaseURL), "/")
	if baseURL == "" {
		baseURL = "https://github.com/movieclaw/movieclaw/releases/download/v" + opts.Version
	}
	heads := opts.AlembicHeads
	if len(heads) == 0 {
		heads = []string{contracts.AlembicHead}
	}
	if err := os.MkdirAll(opts.OutDir, 0o755); err != nil {
		return nil, err
	}

	manifest := &Manifest{
		Schema:          1,
		Version:         strings.TrimSpace(opts.Version),
		RequiresRuntime: opts.RequiresRuntime,
		Changelog:       opts.Changelog,
		DownloadBaseURL: baseURL,
		Platforms:       map[string]string{},
		AlembicHeads:    append([]string(nil), heads...),
		Files:           map[string]ManifestFile{},
	}

	platforms := make([]string, 0, len(opts.Platforms))
	for platform := range opts.Platforms {
		platforms = append(platforms, platform)
	}
	sort.Strings(platforms)

	for _, platform := range platforms {
		if !safePlatformRe.MatchString(platform) {
			return nil, fmt.Errorf("invalid platform %q", platform)
		}
		stageDir := opts.Platforms[platform]
		artifact := artifactName(platform)
		if err := validateStage(stageDir); err != nil {
			return nil, fmt.Errorf("%s: %w", platform, err)
		}
		target := filepath.Join(opts.OutDir, artifact)
		if err := writeArtifactTarGz(stageDir, target); err != nil {
			return nil, fmt.Errorf("pack %s: %w", platform, err)
		}
		sha, size, err := fileDigest(target)
		if err != nil {
			return nil, err
		}
		manifest.Platforms[platform] = artifact
		manifest.Files[artifact] = ManifestFile{
			SHA256: sha,
			Size:   size,
			URL:    baseURL + "/" + artifact,
		}
	}

	raw, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		return nil, err
	}
	raw = append(raw, '\n')
	if err := writeFileAtomic(filepath.Join(opts.OutDir, "manifest.json"), raw, 0o644); err != nil {
		return nil, err
	}

	sigPath := filepath.Join(opts.OutDir, "manifest.json.sig")
	if len(strings.TrimSpace(string(opts.SigningKeyPEM))) == 0 {
		_ = os.Remove(sigPath)
		return manifest, nil
	}
	sig, err := Sign(raw, opts.SigningKeyPEM)
	if err != nil {
		return nil, err
	}
	if err := writeFileAtomic(sigPath, sig, 0o644); err != nil {
		return nil, err
	}
	return manifest, nil
}

// Verify checks manifest.json, every referenced artifact (sha256, size, tar
// layout) and the optional Ed25519 signature.
func Verify(opts VerifyOptions) (*Manifest, error) {
	raw, err := os.ReadFile(filepath.Join(opts.Dir, "manifest.json"))
	if err != nil {
		return nil, err
	}
	var manifest Manifest
	if err := json.Unmarshal(raw, &manifest); err != nil {
		return nil, fmt.Errorf("parse manifest: %w", err)
	}
	if !safeVersionRe.MatchString(manifest.Version) {
		return nil, fmt.Errorf("invalid manifest version %q", manifest.Version)
	}
	if opts.ExpectedVersion != "" && manifest.Version != opts.ExpectedVersion {
		return nil, fmt.Errorf("manifest version %q != expected %q", manifest.Version, opts.ExpectedVersion)
	}
	if manifest.RequiresRuntime < 0 {
		return nil, fmt.Errorf("invalid requires_runtime %d", manifest.RequiresRuntime)
	}
	if len(manifest.Files) == 0 || len(manifest.Platforms) == 0 {
		return nil, errors.New("manifest missing files or platforms")
	}
	seen := map[string]bool{}
	for platform, artifact := range manifest.Platforms {
		file, ok := manifest.Files[artifact]
		if !ok {
			return nil, fmt.Errorf("platform %s references unknown artifact %s", platform, artifact)
		}
		if seen[artifact] {
			return nil, fmt.Errorf("artifact %s referenced by multiple platforms", artifact)
		}
		seen[artifact] = true
		if file.URL == "" {
			return nil, fmt.Errorf("artifact %s missing download url", artifact)
		}
	}
	for name, file := range manifest.Files {
		if !strings.HasSuffix(name, ".tar.gz") || strings.ContainsAny(name, `/\`) {
			return nil, fmt.Errorf("invalid artifact name %q", name)
		}
		if len(file.SHA256) != 64 {
			return nil, fmt.Errorf("artifact %s has invalid sha256", name)
		}
		if _, err := hex.DecodeString(file.SHA256); err != nil {
			return nil, fmt.Errorf("artifact %s has invalid sha256", name)
		}
		if file.Size <= 0 {
			return nil, fmt.Errorf("artifact %s has invalid size", name)
		}
		path := filepath.Join(opts.Dir, name)
		sha, size, err := fileDigest(path)
		if err != nil {
			return nil, err
		}
		if size != file.Size {
			return nil, fmt.Errorf("artifact %s size mismatch: got %d want %d", name, size, file.Size)
		}
		if sha != file.SHA256 {
			return nil, fmt.Errorf("artifact %s sha256 mismatch", name)
		}
		if err := validateArtifactTarGz(path); err != nil {
			return nil, fmt.Errorf("artifact %s: %w", name, err)
		}
	}

	sigPath := filepath.Join(opts.Dir, "manifest.json.sig")
	sig, sigErr := os.ReadFile(sigPath)
	if sigErr != nil && !errors.Is(sigErr, os.ErrNotExist) {
		return nil, sigErr
	}
	hasSig := sigErr == nil
	if opts.RequireSignature && !hasSig {
		return nil, errors.New("manifest.json.sig missing")
	}
	if hasSig {
		if strings.TrimSpace(opts.PublicKeyB64) == "" {
			return nil, errors.New("public key required to verify manifest.json.sig")
		}
		if err := VerifySignature(raw, sig, opts.PublicKeyB64); err != nil {
			return nil, err
		}
	}
	return &manifest, nil
}

// Sign signs raw with the PKCS8 Ed25519 private key PEM and returns the
// standard-base64 signature followed by a newline.
func Sign(raw, keyPEM []byte) ([]byte, error) {
	priv, err := ParsePrivateKeyPEM(keyPEM)
	if err != nil {
		return nil, err
	}
	return []byte(base64.StdEncoding.EncodeToString(ed25519.Sign(priv, raw)) + "\n"), nil
}

// VerifySignature verifies a standard-base64 Ed25519 signature over raw.
func VerifySignature(raw, sigText []byte, pubkeyB64 string) error {
	pub, err := base64.StdEncoding.DecodeString(strings.TrimSpace(pubkeyB64))
	if err != nil || len(pub) != ed25519.PublicKeySize {
		return errors.New("invalid ed25519 public key")
	}
	sig, err := base64.StdEncoding.DecodeString(strings.TrimSpace(string(sigText)))
	if err != nil || len(sig) != ed25519.SignatureSize {
		return errors.New("invalid ed25519 signature encoding")
	}
	if !ed25519.Verify(ed25519.PublicKey(pub), raw, sig) {
		return errors.New("invalid ed25519 signature")
	}
	return nil
}

// ParsePrivateKeyPEM parses a PKCS8 Ed25519 private key PEM.
func ParsePrivateKeyPEM(keyPEM []byte) (ed25519.PrivateKey, error) {
	block, _ := pem.Decode(keyPEM)
	if block == nil {
		return nil, errors.New("invalid signing key PEM")
	}
	parsed, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		return nil, fmt.Errorf("parse signing key: %w", err)
	}
	priv, ok := parsed.(ed25519.PrivateKey)
	if !ok {
		return nil, errors.New("signing key is not Ed25519")
	}
	return priv, nil
}

// PublicKeyB64 returns the standard-base64 raw public key for a PKCS8 Ed25519
// private key PEM.
func PublicKeyB64(keyPEM []byte) (string, error) {
	priv, err := ParsePrivateKeyPEM(keyPEM)
	if err != nil {
		return "", err
	}
	pub, ok := priv.Public().(ed25519.PublicKey)
	if !ok {
		return "", errors.New("invalid ed25519 public key")
	}
	return base64.StdEncoding.EncodeToString(pub), nil
}

func artifactName(platform string) string {
	return "movieclaw-" + strings.ReplaceAll(platform, "/", "-") + ".tar.gz"
}

func validateStage(stageDir string) error {
	info, err := os.Stat(filepath.Join(stageDir, "movieclaw"))
	if err != nil || !info.Mode().IsRegular() {
		return errors.New("missing regular movieclaw binary")
	}
	index, err := os.Stat(filepath.Join(stageDir, "web", "index.html"))
	if err != nil || !index.Mode().IsRegular() {
		return errors.New("missing web/index.html")
	}
	return nil
}

func writeArtifactTarGz(stageDir, target string) error {
	tmp, err := os.CreateTemp(filepath.Dir(target), ".artifact-*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	cleanup := func() {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
	}

	gw := gzip.NewWriter(tmp)
	gw.ModTime = time.Unix(0, 0).UTC()
	gw.OS = 255
	tw := tar.NewWriter(gw)

	var entries []string
	err = filepath.WalkDir(stageDir, func(path string, d os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if path == stageDir {
			return nil
		}
		rel, err := filepath.Rel(stageDir, path)
		if err != nil {
			return err
		}
		if d.Type()&os.ModeSymlink != 0 || (!d.IsDir() && !d.Type().IsRegular()) {
			return fmt.Errorf("unsupported file type: %s", rel)
		}
		if d.IsDir() {
			return nil
		}
		entries = append(entries, rel)
		return nil
	})
	if err != nil {
		cleanup()
		return err
	}
	sort.Strings(entries)
	for _, rel := range entries {
		path := filepath.Join(stageDir, rel)
		info, err := os.Stat(path)
		if err != nil {
			cleanup()
			return err
		}
		name := filepath.ToSlash(rel)
		mode := int64(0o644)
		if name == "movieclaw" || info.Mode()&0o111 != 0 {
			mode = 0o755
		}
		hdr := &tar.Header{
			Name:     name,
			Mode:     mode,
			Size:     info.Size(),
			ModTime:  time.Unix(0, 0).UTC(),
			Typeflag: tar.TypeReg,
			Format:   tar.FormatGNU,
		}
		if err := tw.WriteHeader(hdr); err != nil {
			cleanup()
			return err
		}
		file, err := os.Open(path)
		if err != nil {
			cleanup()
			return err
		}
		_, copyErr := io.Copy(tw, file)
		closeErr := file.Close()
		if copyErr != nil {
			cleanup()
			return copyErr
		}
		if closeErr != nil {
			cleanup()
			return closeErr
		}
	}
	if err := tw.Close(); err != nil {
		cleanup()
		return err
	}
	if err := gw.Close(); err != nil {
		cleanup()
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	if err := os.Chmod(tmpName, 0o644); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	if err := os.Rename(tmpName, target); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	return nil
}

func validateArtifactTarGz(path string) error {
	file, err := os.Open(path)
	if err != nil {
		return err
	}
	defer func() { _ = file.Close() }()
	gr, err := gzip.NewReader(file)
	if err != nil {
		return err
	}
	defer func() { _ = gr.Close() }()
	tr := tar.NewReader(gr)
	hasBinary := false
	hasWebIndex := false
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return err
		}
		name := hdr.Name
		clean := filepath.Clean(name)
		if filepath.IsAbs(name) || clean == ".." || strings.HasPrefix(clean, ".."+string(filepath.Separator)) {
			return fmt.Errorf("unsafe tar member %q", name)
		}
		if hdr.Typeflag != tar.TypeReg && hdr.Typeflag != tar.TypeDir {
			return fmt.Errorf("unsupported tar member %q", name)
		}
		if hdr.Typeflag == tar.TypeReg {
			if _, err := io.Copy(io.Discard, tr); err != nil {
				return err
			}
		}
		switch filepath.ToSlash(clean) {
		case "movieclaw":
			if hdr.Typeflag != tar.TypeReg || hdr.Mode&0o111 == 0 {
				return errors.New("movieclaw is not executable")
			}
			hasBinary = true
		case "web/index.html":
			if hdr.Typeflag == tar.TypeReg {
				hasWebIndex = true
			}
		}
	}
	if !hasBinary {
		return errors.New("artifact missing movieclaw")
	}
	if !hasWebIndex {
		return errors.New("artifact missing web/index.html")
	}
	return nil
}

func fileDigest(path string) (string, int64, error) {
	file, err := os.Open(path)
	if err != nil {
		return "", 0, err
	}
	defer func() { _ = file.Close() }()
	h := sha256.New()
	n, err := io.Copy(h, file)
	if err != nil {
		return "", 0, err
	}
	return hex.EncodeToString(h.Sum(nil)), n, nil
}

func writeFileAtomic(path string, data []byte, mode os.FileMode) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), ".tmp-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	if err := os.Chmod(tmpName, mode); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	return nil
}
