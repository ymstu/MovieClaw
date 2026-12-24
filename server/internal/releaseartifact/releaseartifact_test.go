package releaseartifact

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"os"
	"path/filepath"
	"testing"
)

func testKeyPEM(t *testing.T) ([]byte, string) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKCS8PrivateKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})
	return keyPEM, base64.StdEncoding.EncodeToString(pub)
}

func makeStage(t *testing.T, root, arch string) string {
	t.Helper()
	dir := filepath.Join(root, "stage-"+arch)
	if err := os.MkdirAll(filepath.Join(dir, "web", "assets"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "movieclaw"), []byte("binary-"+arch), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "web", "index.html"), []byte("<html></html>"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "web", "assets", "app.js"), []byte("console.log(1)"), 0o644); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestBuildDeterministicAndVerify(t *testing.T) {
	root := t.TempDir()
	keyPEM, pubB64 := testKeyPEM(t)
	platforms := map[string]string{
		"linux/amd64": makeStage(t, root, "amd64"),
		"linux/arm64": makeStage(t, root, "arm64"),
	}
	opts := BuildOptions{
		Version:         "0.54.0",
		RequiresRuntime: 26,
		Platforms:       platforms,
		Changelog:       "- test release",
		SigningKeyPEM:   keyPEM,
	}

	out1 := filepath.Join(root, "out1")
	opts.OutDir = out1
	manifest, err := Build(opts)
	if err != nil {
		t.Fatalf("build 1: %v", err)
	}
	if manifest.Version != "0.54.0" || manifest.RequiresRuntime != 26 {
		t.Fatalf("unexpected manifest: %+v", manifest)
	}
	if manifest.Platforms["linux/amd64"] != "movieclaw-linux-amd64.tar.gz" {
		t.Fatalf("unexpected platform artifact: %+v", manifest.Platforms)
	}
	if manifest.Files["movieclaw-linux-amd64.tar.gz"].URL == "" {
		t.Fatal("missing download url")
	}

	out2 := filepath.Join(root, "out2")
	opts.OutDir = out2
	if _, err := Build(opts); err != nil {
		t.Fatalf("build 2: %v", err)
	}
	for _, name := range []string{
		"movieclaw-linux-amd64.tar.gz",
		"movieclaw-linux-arm64.tar.gz",
		"manifest.json",
		"manifest.json.sig",
	} {
		a, err := os.ReadFile(filepath.Join(out1, name))
		if err != nil {
			t.Fatal(err)
		}
		b, err := os.ReadFile(filepath.Join(out2, name))
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(a, b) {
			t.Fatalf("%s is not reproducible", name)
		}
	}

	got, err := Verify(VerifyOptions{
		Dir:              out1,
		ExpectedVersion:  "0.54.0",
		PublicKeyB64:     pubB64,
		RequireSignature: true,
	})
	if err != nil {
		t.Fatalf("verify: %v", err)
	}
	if got.Files["movieclaw-linux-arm64.tar.gz"].SHA256 == "" {
		t.Fatal("verify returned incomplete manifest")
	}

	// Tampered artifact must fail hash verification.
	artifactPath := filepath.Join(out1, "movieclaw-linux-amd64.tar.gz")
	raw, err := os.ReadFile(artifactPath)
	if err != nil {
		t.Fatal(err)
	}
	raw[len(raw)-1] ^= 0xff
	if err := os.WriteFile(artifactPath, raw, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := Verify(VerifyOptions{Dir: out1, PublicKeyB64: pubB64}); err == nil {
		t.Fatal("tampered artifact accepted")
	}
}

func TestVerifyRejectsBadSignatureAndMissingSignature(t *testing.T) {
	root := t.TempDir()
	keyPEM, pubB64 := testKeyPEM(t)
	out := filepath.Join(root, "out")
	if _, err := Build(BuildOptions{
		OutDir:          out,
		Version:         "0.54.0",
		RequiresRuntime: 26,
		Platforms:       map[string]string{"linux/amd64": makeStage(t, root, "amd64")},
		SigningKeyPEM:   keyPEM,
	}); err != nil {
		t.Fatal(err)
	}
	sigPath := filepath.Join(out, "manifest.json.sig")
	sig, err := os.ReadFile(sigPath)
	if err != nil {
		t.Fatal(err)
	}
	sig[0] ^= 'A'
	if err := os.WriteFile(sigPath, sig, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := Verify(VerifyOptions{Dir: out, PublicKeyB64: pubB64, RequireSignature: true}); err == nil {
		t.Fatal("bad signature accepted")
	}

	// Unsigned build removes stale signature and verification requires it only on demand.
	unsigned := filepath.Join(root, "unsigned")
	if _, err := Build(BuildOptions{
		OutDir:          unsigned,
		Version:         "0.54.0",
		RequiresRuntime: 26,
		Platforms:       map[string]string{"linux/amd64": makeStage(t, root, "amd64")},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(unsigned, "manifest.json.sig")); !os.IsNotExist(err) {
		t.Fatalf("unsigned build left signature: %v", err)
	}
	if _, err := Verify(VerifyOptions{Dir: unsigned}); err != nil {
		t.Fatalf("unsigned verify: %v", err)
	}
	if _, err := Verify(VerifyOptions{Dir: unsigned, RequireSignature: true}); err == nil {
		t.Fatal("missing required signature accepted")
	}
}
