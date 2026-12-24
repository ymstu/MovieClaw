package update

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/movieclaw/movieclaw/server/internal/releaseartifact"
)

func TestReleaseArtifactManifestParsesForUpdater(t *testing.T) {
	root := t.TempDir()
	stage := filepath.Join(root, "stage")
	if err := os.MkdirAll(filepath.Join(stage, "web"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stage, "movieclaw"), []byte("binary"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stage, "web", "index.html"), []byte("<html></html>"), 0o644); err != nil {
		t.Fatal(err)
	}
	platform := runtime.GOOS + "/" + runtime.GOARCH
	out := filepath.Join(root, "out")
	built, err := releaseartifact.Build(releaseartifact.BuildOptions{
		OutDir:          out,
		Version:         "0.54.0",
		RequiresRuntime: 26,
		Platforms:       map[string]string{platform: stage},
		Changelog:       "release notes",
	})
	if err != nil {
		t.Fatalf("build manifest: %v", err)
	}
	raw, err := os.ReadFile(filepath.Join(out, "manifest.json"))
	if err != nil {
		t.Fatal(err)
	}
	parsed, err := parseManifest(raw)
	if err != nil {
		t.Fatalf("parse release manifest: %v", err)
	}
	if parsed.Version != "0.54.0" || parsed.RequiresRuntime != 26 {
		t.Fatalf("unexpected parsed manifest: %+v", parsed)
	}
	wantArtifact := built.Platforms[platform]
	if parsed.Artifact != wantArtifact {
		t.Fatalf("artifact = %q, want %q", parsed.Artifact, wantArtifact)
	}
	required := parsed.RequiredFiles()
	if len(required) != 1 || required[0] != wantArtifact {
		t.Fatalf("required files = %v", required)
	}
	if len(parsed.AlembicHeads) == 0 {
		t.Fatal("missing default alembic head")
	}
}
