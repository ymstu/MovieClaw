// Command release-artifacts builds and verifies Go overlay release artifacts
// (movieclaw-linux-<arch>.tar.gz, manifest.json, manifest.json.sig).
package main

import (
	"errors"
	"flag"
	"fmt"
	"os"
	"strings"

	"github.com/movieclaw/movieclaw/server/contracts"
	"github.com/movieclaw/movieclaw/server/internal/releaseartifact"
)

type stringList []string

func (s *stringList) String() string { return strings.Join(*s, ",") }

func (s *stringList) Set(value string) error {
	*s = append(*s, value)
	return nil
}

func main() {
	if len(os.Args) < 2 {
		usage()
		os.Exit(2)
	}
	switch os.Args[1] {
	case "build":
		if err := runBuild(os.Args[2:]); err != nil {
			fmt.Fprintln(os.Stderr, "release-artifacts build:", err)
			os.Exit(1)
		}
	case "verify":
		if err := runVerify(os.Args[2:]); err != nil {
			fmt.Fprintln(os.Stderr, "release-artifacts verify:", err)
			os.Exit(1)
		}
	default:
		usage()
		os.Exit(2)
	}
}

func usage() {
	fmt.Fprintln(os.Stderr, "usage: release-artifacts build [flags] | release-artifacts verify [flags]")
}

func runBuild(args []string) error {
	fs := flag.NewFlagSet("build", flag.ContinueOnError)
	outDir := fs.String("out", "dist/release", "output directory")
	version := fs.String("version", contracts.Version, "application version")
	runtimeVersion := fs.Int("runtime", 0, "required runtime version")
	downloadBase := fs.String("download-base-url", "", "download URL prefix (default GitHub release URL)")
	changelogFile := fs.String("changelog-file", "", "optional changelog file")
	keyFile := fs.String("signing-key-file", "", "optional Ed25519 private key PEM file")
	var platforms stringList
	var heads stringList
	fs.Var(&platforms, "platform", "platform=stage-dir (repeatable, e.g. linux/amd64=/tmp/stage)")
	fs.Var(&heads, "alembic-head", "accepted Alembic head (repeatable)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *runtimeVersion < 0 {
		return errors.New("runtime must be >= 0")
	}
	platformMap := map[string]string{}
	for _, item := range platforms {
		platform, dir, ok := strings.Cut(item, "=")
		if !ok || platform == "" || dir == "" {
			return fmt.Errorf("invalid -platform %q (want os/arch=dir)", item)
		}
		platformMap[platform] = dir
	}
	if len(platformMap) == 0 {
		return errors.New("at least one -platform is required")
	}
	changelog := ""
	if *changelogFile != "" {
		raw, err := os.ReadFile(*changelogFile)
		if err != nil {
			return err
		}
		changelog = strings.TrimSpace(string(raw))
	}
	keyPEM, err := loadSigningKey(*keyFile)
	if err != nil {
		return err
	}
	manifest, err := releaseartifact.Build(releaseartifact.BuildOptions{
		OutDir:          *outDir,
		Version:         *version,
		RequiresRuntime: *runtimeVersion,
		Platforms:       platformMap,
		DownloadBaseURL: *downloadBase,
		Changelog:       changelog,
		AlembicHeads:    heads,
		SigningKeyPEM:   keyPEM,
	})
	if err != nil {
		return err
	}
	fmt.Printf("manifest.json: version=%s requires_runtime=%d files=%d\n",
		manifest.Version, manifest.RequiresRuntime, len(manifest.Files))
	if len(keyPEM) > 0 {
		fmt.Println("manifest.json.sig: signed")
	}
	return nil
}

func runVerify(args []string) error {
	fs := flag.NewFlagSet("verify", flag.ContinueOnError)
	dir := fs.String("out", "dist/release", "artifact directory")
	version := fs.String("version", "", "expected version")
	pubkey := fs.String("pubkey", "", "base64 raw Ed25519 public key")
	requireSig := fs.Bool("require-signature", false, "require manifest.json.sig")
	keyFile := fs.String("signing-key-file", "", "optional private key PEM file to derive public key")
	if err := fs.Parse(args); err != nil {
		return err
	}
	pk := strings.TrimSpace(*pubkey)
	if pk == "" {
		keyPEM, err := loadSigningKey(*keyFile)
		if err != nil {
			return err
		}
		if len(keyPEM) > 0 {
			derived, err := releaseartifact.PublicKeyB64(keyPEM)
			if err != nil {
				return err
			}
			pk = derived
		}
	}
	if *requireSig && pk == "" {
		return errors.New("-require-signature needs -pubkey or signing key")
	}
	manifest, err := releaseartifact.Verify(releaseartifact.VerifyOptions{
		Dir:              *dir,
		ExpectedVersion:  *version,
		PublicKeyB64:     pk,
		RequireSignature: *requireSig,
	})
	if err != nil {
		return err
	}
	fmt.Printf("verified: version=%s requires_runtime=%d platforms=%d files=%d\n",
		manifest.Version, manifest.RequiresRuntime, len(manifest.Platforms), len(manifest.Files))
	return nil
}

func loadSigningKey(file string) ([]byte, error) {
	if file != "" {
		return os.ReadFile(file)
	}
	raw := os.Getenv("RELEASE_SIGNING_KEY")
	if strings.TrimSpace(raw) == "" {
		return nil, nil
	}
	return []byte(raw), nil
}
