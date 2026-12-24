package pluginhost

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/movieclaw/movieclaw/server/internal/apperr"
	"github.com/movieclaw/movieclaw/server/internal/cryptox"
	"github.com/movieclaw/movieclaw/server/internal/db"
)

const testFernetKey = "IUIqPc6v3_vsUvsCi08pVl65fgJcwMNylQBTG4ofASI="

type testHost struct {
	svc    *Service
	db     *db.DB
	pub    ed25519.PublicKey
	priv   ed25519.PrivateKey
	pubB64 string
	dir    string
}

func newTestHost(t *testing.T, mutate func(*Options)) *testHost {
	t.Helper()
	ctx := context.Background()
	dir := t.TempDir()
	database, err := db.Open(ctx, filepath.Join(dir, "movieclaw.db"), 32)
	if err != nil {
		t.Fatal(err)
	}
	box, err := cryptox.NewSecretBoxWithKey(testFernetKey)
	if err != nil {
		t.Fatal(err)
	}
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	opts := Options{
		DB:      database,
		Box:     box,
		DataDir: filepath.Join(dir, "plugins"),
		PubKey:  base64.StdEncoding.EncodeToString(pub),
		Runtime: RuntimeOptions{
			MaxMemoryPages: 1,
			CallTimeout:    300 * time.Millisecond,
			EventTimeout:   500 * time.Millisecond,
			Fuel:           500,
			MaxInstances:   2,
		},
	}
	if mutate != nil {
		mutate(&opts)
	}
	svc, err := New(ctx, opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		svc.Close(context.Background())
		_ = database.Close()
	})
	return &testHost{svc: svc, db: database, pub: pub, priv: priv, pubB64: opts.PubKey, dir: dir}
}

func readFixture(t *testing.T, name string) []byte {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("testdata", name+".wasm"))
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func (h *testHost) manifest(id, version string, wasm []byte, perms map[string]any) map[string]any {
	sum := sha256.Sum256(wasm)
	m := map[string]any{
		"schema":      1,
		"id":          id,
		"name":        "Test " + id,
		"version":     version,
		"api_version": 1,
		"entrypoint":  "plugin.wasm",
		"sha256":      hex.EncodeToString(sum[:]),
		"publisher":   "Test Org",
	}
	if perms != nil {
		m["permissions"] = perms
	}
	return m
}

func (h *testHost) packageBytes(t *testing.T, manifest map[string]any, wasm []byte, web map[string]string, extra map[string][]byte) []byte {
	t.Helper()
	rawManifest, err := json.Marshal(manifest)
	if err != nil {
		t.Fatal(err)
	}
	sig := ed25519.Sign(h.priv, rawManifest)
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	write := func(name string, data []byte) {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write(data); err != nil {
			t.Fatal(err)
		}
	}
	write("manifest.json", rawManifest)
	write("manifest.json.sig", []byte(base64.StdEncoding.EncodeToString(sig)+"\n"))
	write("plugin.wasm", wasm)
	for name, content := range web {
		write("web/"+name, []byte(content))
	}
	for name, data := range extra {
		write(name, data)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func (h *testHost) install(t *testing.T, id, version string, wasm []byte, perms map[string]any, web map[string]string) *PluginView {
	t.Helper()
	ctx := context.Background()
	manifest := h.manifest(id, version, wasm, perms)
	pkg := h.packageBytes(t, manifest, wasm, web, nil)
	if _, err := h.svc.InstallPackage(ctx, id+".mcwasm", pkg, "", ""); err != nil {
		t.Fatalf("install %s@%s: %v", id, version, err)
	}
	return h.approve(t, id, nil)
}

func (h *testHost) approve(t *testing.T, id string, perms []string) *PluginView {
	t.Helper()
	view, err := h.svc.Approve(context.Background(), id, perms)
	if err != nil {
		t.Fatalf("approve %s: %v", id, err)
	}
	return view
}

func expectAppErrKey(t *testing.T, err error, key string) {
	t.Helper()
	if err == nil {
		t.Fatalf("expected error %s, got nil", key)
	}
	var ae *apperr.Error
	if !errorsAsTest(err, &ae) {
		t.Fatalf("expected apperr %s, got %T: %v", key, err, err)
	}
	if ae.MessageKey != key {
		t.Fatalf("error key = %s, want %s (%v)", ae.MessageKey, key, err)
	}
}

func errorsAsTest(err error, target **apperr.Error) bool {
	for err != nil {
		if ae, ok := err.(*apperr.Error); ok {
			*target = ae
			return true
		}
		type unwrapper interface{ Unwrap() error }
		u, ok := err.(unwrapper)
		if !ok {
			return false
		}
		err = u.Unwrap()
	}
	return false
}

func TestEchoPluginLifecycleAndABI(t *testing.T) {
	h := newTestHost(t, nil)
	ctx := context.Background()
	wasm := readFixture(t, "echo")
	view := h.install(t, "com.example.echo", "1.0.0", wasm, nil, nil)
	if view.State != StateActive || !view.Enabled || view.ActiveVersion == nil || *view.ActiveVersion != "1.0.0" {
		t.Fatalf("unexpected view after approve: %+v", view)
	}
	out, err := h.svc.Invoke(ctx, "com.example.echo", []byte(`{"action":"echo"}`), false)
	if err != nil {
		t.Fatalf("invoke: %v", err)
	}
	if string(out) != `{"ok":true}` {
		t.Fatalf("result = %q", out)
	}
	// Echo fixture returns 1 when payload starts with 'f'.
	_, err = h.svc.Invoke(ctx, "com.example.echo", []byte(`fail`), false)
	expectAppErrKey(t, err, "wasmPlugins.errors.handleFailed")

	// Disable stops invocation, enable restores it.
	if _, err := h.svc.SetEnabled(ctx, "com.example.echo", false); err != nil {
		t.Fatal(err)
	}
	_, err = h.svc.Invoke(ctx, "com.example.echo", []byte(`{"action":"echo"}`), false)
	expectAppErrKey(t, err, "wasmPlugins.errors.notActive")
	if _, err := h.svc.SetEnabled(ctx, "com.example.echo", true); err != nil {
		t.Fatal(err)
	}
	if _, err := h.svc.Invoke(ctx, "com.example.echo", []byte(`{"action":"echo"}`), false); err != nil {
		t.Fatalf("invoke after re-enable: %v", err)
	}
}

func TestInitFailureAndRuntimeLimits(t *testing.T) {
	t.Run("init failure", func(t *testing.T) {
		h := newTestHost(t, nil)
		ctx := context.Background()
		wasm := readFixture(t, "init_fail")
		manifest := h.manifest("com.example.initfail", "1.0.0", wasm, nil)
		pkg := h.packageBytes(t, manifest, wasm, nil, nil)
		if _, err := h.svc.InstallPackage(ctx, "init_fail.mcwasm", pkg, "", ""); err != nil {
			t.Fatal(err)
		}
		_, err := h.svc.Approve(ctx, "com.example.initfail", nil)
		expectAppErrKey(t, err, "wasmPlugins.errors.initFailed")
		v, _ := h.svc.Get(ctx, "com.example.initfail")
		if v.State != StateFailed || v.Enabled {
			t.Fatalf("state after init failure = %+v", v)
		}
	})

	t.Run("timeout", func(t *testing.T) {
		h := newTestHost(t, func(o *Options) { o.Runtime.CallTimeout = 80 * time.Millisecond })
		wasm := readFixture(t, "loop")
		h.install(t, "com.example.loop", "1.0.0", wasm, nil, nil)
		_, err := h.svc.Invoke(context.Background(), "com.example.loop", []byte(`{"go":true}`), false)
		expectAppErrKey(t, err, "wasmPlugins.errors.timeout")
	})

	t.Run("fuel", func(t *testing.T) {
		h := newTestHost(t, func(o *Options) { o.Runtime.Fuel = 50 })
		wasm := readFixture(t, "recurse")
		h.install(t, "com.example.recurse", "1.0.0", wasm, nil, nil)
		_, err := h.svc.Invoke(context.Background(), "com.example.recurse", []byte(`{"go":true}`), false)
		expectAppErrKey(t, err, "wasmPlugins.errors.fuelExhausted")
	})

	t.Run("memory", func(t *testing.T) {
		h := newTestHost(t, func(o *Options) { o.Runtime.MaxMemoryPages = 1 })
		wasm := readFixture(t, "grow")
		h.install(t, "com.example.grow", "1.0.0", wasm, nil, nil)
		_, err := h.svc.Invoke(context.Background(), "com.example.grow", []byte(`{"go":true}`), false)
		expectAppErrKey(t, err, "wasmPlugins.errors.handleFailed")
	})
}

func TestPackageSignatureHashAndTraversal(t *testing.T) {
	h := newTestHost(t, nil)
	ctx := context.Background()
	wasm := readFixture(t, "echo")
	manifest := h.manifest("com.example.bad", "1.0.0", wasm, nil)

	// Invalid signature.
	pkg := h.packageBytes(t, manifest, wasm, nil, nil)
	zr, _ := zip.NewReader(bytes.NewReader(pkg), int64(len(pkg)))
	var tampered bytes.Buffer
	zw := zip.NewWriter(&tampered)
	for _, f := range zr.File {
		w, _ := zw.Create(f.Name)
		rc, _ := f.Open()
		buf := new(bytes.Buffer)
		_, _ = buf.ReadFrom(rc)
		_ = rc.Close()
		if f.Name == "manifest.json.sig" {
			buf.Reset()
			buf.WriteString(base64.StdEncoding.EncodeToString(make([]byte, 64)))
		}
		_, _ = w.Write(buf.Bytes())
	}
	_ = zw.Close()
	_, err := h.svc.InstallPackage(ctx, "bad.mcwasm", tampered.Bytes(), "", "")
	expectAppErrKey(t, err, "wasmPlugins.errors.signatureInvalid")

	// Hash mismatch.
	badManifest := h.manifest("com.example.hashbad", "1.0.0", wasm, nil)
	badManifest["sha256"] = strings.Repeat("0", 64)
	badPkg := h.packageBytes(t, badManifest, wasm, nil, nil)
	_, err = h.svc.InstallPackage(ctx, "bad.mcwasm", badPkg, "", "")
	expectAppErrKey(t, err, "wasmPlugins.errors.hashMismatch")

	// API version mismatch.
	badAPI := h.manifest("com.example.apibad", "1.0.0", wasm, nil)
	badAPI["api_version"] = 99
	badPkg = h.packageBytes(t, badAPI, wasm, nil, nil)
	_, err = h.svc.InstallPackage(ctx, "bad.mcwasm", badPkg, "", "")
	expectAppErrKey(t, err, "wasmPlugins.errors.apiVersion")

	// Zip path traversal.
	rawManifest, _ := json.Marshal(manifest)
	sig := ed25519.Sign(h.priv, rawManifest)
	var evil bytes.Buffer
	ew := zip.NewWriter(&evil)
	for name, data := range map[string][]byte{
		"manifest.json":     rawManifest,
		"manifest.json.sig": []byte(base64.StdEncoding.EncodeToString(sig)),
		"plugin.wasm":       wasm,
		"web/../evil.txt":   []byte("evil"),
	} {
		w, _ := ew.Create(name)
		_, _ = w.Write(data)
	}
	_ = ew.Close()
	_, err = h.svc.InstallPackage(ctx, "evil.mcwasm", evil.Bytes(), "", "")
	expectAppErrKey(t, err, "wasmPlugins.errors.pathTraversal")

	// Missing signature.
	_, err = h.svc.InstallPackage(ctx, "raw.wasm", wasm, string(rawManifest), "")
	expectAppErrKey(t, err, "wasmPlugins.errors.signatureRequired")

	// Raw .wasm with sidecar manifest/signature works.
	view, err := h.svc.InstallPackage(ctx, "raw.wasm", wasm, string(rawManifest), base64.StdEncoding.EncodeToString(sig))
	if err != nil {
		t.Fatalf("raw wasm install: %v", err)
	}
	if view.State != StatePending {
		t.Fatalf("raw wasm state = %s", view.State)
	}
}

func TestCatalogSignature(t *testing.T) {
	h := newTestHost(t, nil)
	raw := []byte(`{"plugins":[{"id":"com.example.echo","version":"1.0.0","sha256":"` + strings.Repeat("a", 64) + `"}]}`)
	sig := ed25519.Sign(h.priv, raw)
	entries, err := VerifyCatalogIndex(raw, []byte(base64.StdEncoding.EncodeToString(sig)), h.pubB64)
	if err != nil || len(entries) != 1 || entries[0].ID != "com.example.echo" {
		t.Fatalf("catalog verify: entries=%v err=%v", entries, err)
	}
	_, err = VerifyCatalogIndex([]byte(`{"plugins":[]}`), []byte(base64.StdEncoding.EncodeToString(sig)), h.pubB64)
	expectAppErrKey(t, err, "wasmPlugins.errors.signatureInvalid")
	if err := VerifyPackageHash([]byte("abc"), sha256Hex([]byte("abc"))); err != nil {
		t.Fatal(err)
	}
}

func sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}
