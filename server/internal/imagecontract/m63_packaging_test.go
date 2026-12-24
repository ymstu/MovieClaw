package imagecontract

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func readRepoFile(t *testing.T, rel string) string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(repoRoot(t), rel))
	if err != nil {
		t.Fatalf("read %s: %v", rel, err)
	}
	return string(raw)
}

func nonCommentLines(text string) string {
	var b strings.Builder
	for _, line := range strings.Split(text, "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "#") {
			continue
		}
		b.WriteString(line)
		b.WriteByte('\n')
	}
	return b.String()
}

func TestM63DockerfileGoMultiStageContract(t *testing.T) {
	raw := readRepoFile(t, "Dockerfile")
	for _, want := range []string{
		"FROM --platform=$BUILDPLATFORM golang:",
		"ARG TARGETARCH",
		"CGO_ENABLED=0 GOOS=linux GOARCH=$TARGETARCH",
		"-X github.com/movieclaw/movieclaw/server/internal/buildinfo.Version=$VERSION",
		"COPY --from=go-builder /out/movieclaw ./bin/movieclaw",
		"COPY --from=web-builder /out/web ./web",
		"COPY docker/runtime-version /etc/movieclaw-runtime",
		"COPY docker/entrypoint.sh /entrypoint.sh",
		"COPY docker/nginx.conf.template /etc/movieclaw/nginx.conf.template",
		"jellyfin-ffmpeg7",
		"tesseract-ocr",
		"COPY --from=seconv-dist /out /opt/movieclaw/seconv",
		"movieclaw-subtitle-smoke-test",
	} {
		if !strings.Contains(raw, want) {
			t.Errorf("Dockerfile missing %q", want)
		}
	}
	finalIdx := strings.LastIndex(raw, "\nFROM debian:bookworm-slim")
	if finalIdx < 0 {
		t.Fatal("Dockerfile missing final debian runtime stage")
	}
	finalStage := strings.ToLower(nonCommentLines(raw[finalIdx:]))
	for _, banned := range []string{
		"python", "node", "npm", "pnpm", "venv", "mclaw", "ml/", "models/", "app-backend", "app-web",
	} {
		if strings.Contains(finalStage, banned) {
			t.Errorf("final runtime stage must not contain %q", banned)
		}
	}
	if strings.Contains(raw, "COPY --from=model") || strings.Contains(raw, "ml/models") {
		t.Error("Dockerfile must not copy removed model/plugin runtimes")
	}
}

func TestM63ImageAndReleaseScriptsContract(t *testing.T) {
	buildImage := readRepoFile(t, "scripts/build-image.sh")
	for _, want := range []string{
		"TAG=", "PLATFORM", "CN_MIRROR", "OFFLINE_BASE",
		"--build-arg \"VERSION=$VERSION\"", "docker/image-smoke-test.sh",
	} {
		if !strings.Contains(buildImage, want) {
			t.Errorf("scripts/build-image.sh missing %q", want)
		}
	}

	smoke := readRepoFile(t, "docker/image-smoke-test.sh")
	for _, want := range []string{
		"movieclaw-subtitle-smoke-test",
		"/api/v1/health",
		"spec_hash",
		"/api/v1/auth/bootstrap",
		"/api/v1/auth/login",
		"/etc/movieclaw-runtime",
		"/library/1",
	} {
		if !strings.Contains(smoke, want) {
			t.Errorf("docker/image-smoke-test.sh missing %q", want)
		}
	}

	release := readRepoFile(t, "scripts/build-release-artifacts.sh")
	for _, want := range []string{
		"scripts/build-web-static.mjs",
		"./cmd/release-artifacts",
		"-platform \"linux/amd64=$STAGE/linux-amd64\"",
		"-platform \"linux/arm64=$STAGE/linux-arm64\"",
		"RELEASE_SIGNING_KEY_FILE",
		"manifest.json.sig",
	} {
		if !strings.Contains(release, want) {
			t.Errorf("scripts/build-release-artifacts.sh missing %q", want)
		}
	}

	makefile := readRepoFile(t, "server/Makefile")
	for _, want := range []string{
		"cross:", "web-static:", "release-artifacts:",
		"ci: fmt-check vet lint test contract bench-smoke cross",
	} {
		if !strings.Contains(makefile, want) {
			t.Errorf("server/Makefile missing %q", want)
		}
	}
}

func TestM63WorkflowContracts(t *testing.T) {
	goWorkflow := readRepoFile(t, ".github/workflows/go.yml")
	for _, want := range []string{"cross-compile:", "release-artifacts:", "image:", "build-image.sh"} {
		if !strings.Contains(goWorkflow, want) {
			t.Errorf("go.yml missing %q", want)
		}
	}
	releaseWorkflow := readRepoFile(t, ".github/workflows/release.yml")
	for _, want := range []string{
		"movieclaw-linux-amd64.tar.gz", "movieclaw-linux-arm64.tar.gz",
		"manifest.json", "manifest.json.sig", "build-release-artifacts.sh",
	} {
		if !strings.Contains(releaseWorkflow, want) {
			t.Errorf("release.yml missing %q", want)
		}
	}
	if strings.Contains(releaseWorkflow, "host-constraints") {
		t.Error("release.yml must not publish Python host-constraints for Go image")
	}
	dockerWorkflow := readRepoFile(t, ".github/workflows/docker-image.yml")
	if !strings.Contains(dockerWorkflow, "docker/image-smoke-test.sh") {
		t.Error("docker-image.yml must run docker/image-smoke-test.sh")
	}
	guard := readRepoFile(t, ".github/workflows/runtime-guard.yml")
	for _, want := range []string{
		"docker/runtime-version", "docker/entrypoint.sh", "docker/nginx.conf.template",
	} {
		if !strings.Contains(guard, want) {
			t.Errorf("runtime-guard.yml missing %q", want)
		}
	}
}
