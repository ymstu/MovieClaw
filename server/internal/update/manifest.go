package update

import (
	"context"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/movieclaw/movieclaw/server/contracts"
	"github.com/movieclaw/movieclaw/server/internal/apperr"
	"github.com/movieclaw/movieclaw/server/internal/updatesign"
)

func newUpdateError(key string, params map[string]any) *apperr.Error {
	return apperr.BadRequest(key, params)
}

// Manifest is the parsed release manifest. The Go overlay layout supports a
// single artifact (movieclaw.tar.gz or movieclaw-<os>-<arch>.tar.gz) or an
// explicit platforms map selecting the artifact for the running platform.
type Manifest struct {
	Version         string
	RequiresRuntime int
	Files           map[string]ManifestFile
	Artifact        string
	Required        []string
	AlembicHeads    []string
	Raw             []byte
}

// RequiredFiles returns the sorted list of artifacts that must be downloaded
// for this platform.
func (m *Manifest) RequiredFiles() []string {
	out := append([]string(nil), m.Required...)
	sort.Strings(out)
	return out
}

// ManifestFile is one artifact entry in manifest.json.
type ManifestFile struct {
	SHA256 string `json:"sha256"`
	Size   int64  `json:"size"`
}

type githubAsset struct {
	Name               string `json:"name"`
	BrowserDownloadURL string `json:"browser_download_url"`
}

type githubRelease struct {
	TagName     string        `json:"tag_name"`
	Draft       bool          `json:"draft"`
	Prerelease  bool          `json:"prerelease"`
	Body        string        `json:"body"`
	PublishedAt string        `json:"published_at"`
	Assets      []githubAsset `json:"assets"`
}

var (
	stableAppTagRe = regexp.MustCompile(`^v\d+(?:\.\d+)*$`)
	appTagRe       = regexp.MustCompile(`^v\d+(?:\.\d+)*(?:[-+].*)?$`)
	safeVersionRe  = regexp.MustCompile(`^\d+(?:\.\d+)*(?:-[0-9A-Za-z.-]+)?(?:\+[0-9A-Za-z.-]+)?$`)
)

func (s *Service) mirrorURL(raw string) string {
	mirror := strings.TrimSpace(s.DownloadMirror)
	if mirror == "" {
		return raw
	}
	return strings.TrimRight(mirror, "/") + "/" + raw
}

func (s *Service) proxyRef() map[string]any {
	return refMap("errors.github.directHint", nil)
}

func (s *Service) scopeRef() map[string]any {
	return refMap("settings.updates.applicationScope", nil)
}

func (s *Service) githubStatusError(status int, header http.Header, hasToken bool) error {
	what := s.scopeRef()
	proxy := s.proxyRef()
	if status == 401 && hasToken {
		return apperr.BadRequest("errors.github.tokenRejected", map[string]any{"what": what})
	}
	if status == 403 || status == 429 {
		if header.Get("x-ratelimit-remaining") == "0" {
			quotaKey := "errors.github.anonymousQuota"
			if hasToken {
				quotaKey = "errors.github.authenticatedQuota"
			}
			var recover any = ""
			if reset := header.Get("x-ratelimit-reset"); isDigits(reset) {
				if sec, err := strconv.ParseInt(reset, 10, 64); err == nil {
					minutes := (sec - s.Now().Unix()) / 60
					if minutes < 0 {
						minutes = 0
					}
					recover = refMap("errors.github.quotaRecovery", map[string]any{"minutes": minutes + 1})
				}
			}
			return apperr.BadRequest("errors.github.quotaExhausted", map[string]any{
				"what": what, "quota": refMap(quotaKey, nil), "recover": recover, "proxy": proxy,
			})
		}
		return apperr.BadRequest("errors.github.requestRejected", map[string]any{
			"what": what, "status": status, "proxy": proxy,
		})
	}
	return apperr.BadRequest("errors.github.statusUnexpected", map[string]any{
		"what": what, "status": status, "proxy": proxy,
	})
}

func (s *Service) githubNetworkError(err error) error {
	what := s.scopeRef()
	proxy := s.proxyRef()
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return apperr.BadRequest("errors.github.timeout", map[string]any{"what": what, "proxy": proxy})
	}
	return apperr.BadRequest("errors.github.connectionFailed", map[string]any{
		"what": what, "type": fmt.Sprintf("%T", err), "error": err.Error(), "proxy": proxy,
	})
}

func (s *Service) githubGetBytes(ctx context.Context, path string, missingOK bool) ([]byte, bool, error) {
	prefs, _ := s.LoadPrefs(ctx)
	token := strings.TrimSpace(prefs.GithubToken)
	apiURL := s.APIBaseURL + "/repos/" + s.Repo + path

	s.etagMu.Lock()
	cached, hasCached := s.etagCache[apiURL]
	s.etagMu.Unlock()

	newReq := func() (*http.Request, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, apiURL, nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("Accept", "application/vnd.github+json")
		req.Header.Set("User-Agent", "movieclaw-updater")
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		if hasCached {
			req.Header.Set("If-None-Match", cached.etag)
		}
		return req, nil
	}

	var resp *http.Response
	var err error
	for attempt := 0; ; attempt++ {
		req, reqErr := newReq()
		if reqErr != nil {
			return nil, false, s.githubNetworkError(reqErr)
		}
		resp, err = s.Client.Do(req)
		if err == nil {
			break
		}
		if ctx.Err() != nil || attempt >= len(s.RetryBackoffs) {
			return nil, false, s.githubNetworkError(err)
		}
		select {
		case <-ctx.Done():
			return nil, false, s.githubNetworkError(err)
		case <-time.After(s.RetryBackoffs[attempt]):
		}
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode == http.StatusNotModified && hasCached {
		return cached.body, true, nil
	}
	if resp.StatusCode == http.StatusNotFound && missingOK {
		return nil, false, nil
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, false, s.githubStatusError(resp.StatusCode, resp.Header, token != "")
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	if err != nil {
		return nil, false, s.githubNetworkError(err)
	}
	if etag := resp.Header.Get("etag"); etag != "" {
		s.etagMu.Lock()
		s.etagCache[apiURL] = etagEntry{etag: etag, body: body}
		s.etagMu.Unlock()
	}
	return body, true, nil
}

func (s *Service) githubGetJSON(ctx context.Context, path string, out any, missingOK bool) (bool, error) {
	body, ok, err := s.githubGetBytes(ctx, path, missingOK)
	if err != nil || !ok {
		return ok, err
	}
	if err := json.Unmarshal(body, out); err != nil {
		return false, apperr.BadRequest("errors.github.statusUnexpected", map[string]any{
			"what": s.scopeRef(), "status": 200, "proxy": s.proxyRef(),
		})
	}
	return true, nil
}

func (s *Service) findRelease(ctx context.Context) (*githubRelease, error) {
	var refs []struct {
		Ref string `json:"ref"`
	}
	ok, err := s.githubGetJSON(ctx, "/git/matching-refs/tags/v", &refs, true)
	if err != nil {
		return nil, err
	}
	if ok {
		var tags []string
		for _, ref := range refs {
			tag := strings.TrimPrefix(ref.Ref, "refs/tags/")
			if stableAppTagRe.MatchString(tag) {
				tags = append(tags, tag)
			}
		}
		sort.SliceStable(tags, func(i, j int) bool {
			return compareStableTag(tags[i], tags[j]) > 0
		})
		if len(tags) > 5 {
			tags = tags[:5]
		}
		for _, tag := range tags {
			var release githubRelease
			found, err := s.githubGetJSON(ctx, "/releases/tags/"+tag, &release, true)
			if err != nil {
				return nil, err
			}
			if found && !release.Draft && !release.Prerelease {
				return &release, nil
			}
		}
	}
	var releases []githubRelease
	if _, err := s.githubGetJSON(ctx, "/releases?per_page=100", &releases, false); err != nil {
		return nil, err
	}
	var latest *githubRelease
	for i := range releases {
		release := &releases[i]
		if release.Draft || release.Prerelease || !appTagRe.MatchString(release.TagName) {
			continue
		}
		if latest == nil || IsNewer(release.TagName[1:], latest.TagName[1:]) {
			latest = release
		}
	}
	if latest == nil {
		return nil, apperr.BadRequest("errors.appUpdate.noRelease", nil)
	}
	return latest, nil
}

func compareStableTag(a, b string) int {
	ap := strings.Split(a[1:], ".")
	bp := strings.Split(b[1:], ".")
	width := len(ap)
	if len(bp) > width {
		width = len(bp)
	}
	for i := 0; i < width; i++ {
		var an, bn int
		if i < len(ap) {
			an, _ = strconv.Atoi(ap[i])
		}
		if i < len(bp) {
			bn, _ = strconv.Atoi(bp[i])
		}
		if an != bn {
			if an > bn {
				return 1
			}
			return -1
		}
	}
	return 0
}

func (s *Service) fetchBytes(ctx context.Context, rawURL string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("User-Agent", "movieclaw-updater")
	resp, err := s.Client.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("http status %d", resp.StatusCode)
	}
	return io.ReadAll(io.LimitReader(resp.Body, 16<<20))
}

func (s *Service) verifyManifestSignature(raw, sig []byte) error {
	pubkey := strings.TrimSpace(s.ManifestPubKey)
	decoded, err := base64.StdEncoding.DecodeString(pubkey)
	if err != nil || len(decoded) != 32 {
		return apperr.BadRequest("errors.appUpdate.publicKeyInvalid", nil)
	}
	if err := updatesign.Verify(raw, sig, pubkey); err != nil {
		return apperr.BadRequest("errors.appUpdate.signatureInvalid", nil)
	}
	return nil
}

func (s *Service) downloadManifestBytes(ctx context.Context, release *githubRelease) ([]byte, error) {
	signed := strings.TrimSpace(s.ManifestPubKey) != ""
	var manifestAsset *githubAsset
	for i := range release.Assets {
		if release.Assets[i].Name == manifestName {
			manifestAsset = &release.Assets[i]
			break
		}
	}
	if manifestAsset == nil {
		return nil, apperr.BadRequest("errors.appUpdate.manifestMissing", map[string]any{"tag": release.TagName})
	}
	manifestURL := manifestAsset.BrowserDownloadURL
	if signed {
		manifestURL = s.mirrorURL(manifestURL)
	}
	raw, err := s.fetchBytes(ctx, manifestURL)
	if err != nil {
		return nil, apperr.BadRequest("errors.appUpdate.manifestDownloadFailed", nil)
	}
	if signed {
		var sigAsset *githubAsset
		for i := range release.Assets {
			if release.Assets[i].Name == signatureName {
				sigAsset = &release.Assets[i]
				break
			}
		}
		if sigAsset == nil {
			return nil, apperr.BadRequest("errors.appUpdate.signatureMissing", map[string]any{
				"tag": release.TagName, "name": signatureName,
			})
		}
		sigRaw, err := s.fetchBytes(ctx, s.mirrorURL(sigAsset.BrowserDownloadURL))
		if err != nil {
			return nil, apperr.BadRequest("errors.appUpdate.signatureDownloadFailed", nil)
		}
		if err := s.verifyManifestSignature(raw, sigRaw); err != nil {
			return nil, err
		}
	}
	return raw, nil
}

func validArtifactName(name string) bool {
	if name == "" || name == "." || name == ".." {
		return false
	}
	if strings.ContainsAny(name, `/\`) || filepath.Base(name) != name {
		return false
	}
	return strings.HasSuffix(name, ".tar.gz")
}

func parseManifest(raw []byte) (*Manifest, error) {
	var wire struct {
		Version         string                  `json:"version"`
		RequiresRuntime *int                    `json:"requires_runtime"`
		Files           map[string]ManifestFile `json:"files"`
		Platforms       map[string]string       `json:"platforms"`
		AlembicHeads    []string                `json:"alembic_heads"`
	}
	if err := json.Unmarshal(raw, &wire); err != nil {
		return nil, newUpdateError("errors.appUpdate.manifestInvalid", nil)
	}
	if strings.TrimSpace(wire.Version) == "" || wire.RequiresRuntime == nil || len(wire.Files) == 0 || !safeVersionRe.MatchString(strings.TrimSpace(wire.Version)) {
		return nil, newUpdateError("errors.appUpdate.manifestInvalid", nil)
	}
	for name, file := range wire.Files {
		if !validArtifactName(name) || strings.TrimSpace(file.SHA256) == "" {
			return nil, newUpdateError("errors.appUpdate.manifestInvalid", nil)
		}
		if len(file.SHA256) != 64 {
			return nil, newUpdateError("errors.appUpdate.manifestInvalid", nil)
		}
		if _, err := hex.DecodeString(file.SHA256); err != nil {
			return nil, newUpdateError("errors.appUpdate.manifestInvalid", nil)
		}
	}
	required := make([]string, 0, len(wire.Files))
	artifact := ""
	if len(wire.Platforms) > 0 {
		platform := runtime.GOOS + "/" + runtime.GOARCH
		artifact = wire.Platforms[platform]
		if artifact == "" {
			return nil, newUpdateError("errors.appUpdate.manifestInvalid", nil)
		}
		if _, ok := wire.Files[artifact]; !ok {
			return nil, newUpdateError("errors.appUpdate.manifestInvalid", nil)
		}
		required = append(required, artifact)
	} else {
		platformName := "movieclaw-" + runtime.GOOS + "-" + runtime.GOARCH + ".tar.gz"
		if _, ok := wire.Files[platformName]; ok {
			artifact = platformName
		} else if _, ok := wire.Files[artifactName]; ok {
			artifact = artifactName
		} else {
			return nil, newUpdateError("errors.appUpdate.manifestInvalid", nil)
		}
		for name := range wire.Files {
			required = append(required, name)
		}
	}
	if !validArtifactName(artifact) {
		return nil, newUpdateError("errors.appUpdate.manifestInvalid", nil)
	}
	heads := wire.AlembicHeads
	if len(heads) == 0 {
		heads = []string{contracts.AlembicHead}
	}
	return &Manifest{
		Version:         strings.TrimSpace(wire.Version),
		RequiresRuntime: *wire.RequiresRuntime,
		Files:           wire.Files,
		Artifact:        artifact,
		Required:        required,
		AlembicHeads:    heads,
		Raw:             raw,
	}, nil
}

func (s *Service) fetchLatestRelease(ctx context.Context) (*githubRelease, *Manifest, error) {
	release, err := s.findRelease(ctx)
	if err != nil {
		return nil, nil, err
	}
	raw, err := s.downloadManifestBytes(ctx, release)
	if err != nil {
		return nil, nil, err
	}
	manifest, err := parseManifest(raw)
	if err != nil {
		return nil, nil, err
	}
	if release.TagName != "v"+manifest.Version {
		return nil, nil, apperr.BadRequest("errors.appUpdate.versionMismatch", map[string]any{
			"tag": release.TagName, "version": manifest.Version,
		})
	}
	return release, manifest, nil
}

func (s *Service) checkUpdate(ctx context.Context) (CheckView, error) {
	release, manifest, err := s.fetchLatestRelease(ctx)
	if err != nil {
		return CheckView{}, err
	}
	compatible := s.RuntimeVersion != nil && manifest.RequiresRuntime == *s.RuntimeVersion
	return CheckView{
		CurrentVersion:  s.CurrentVersion,
		LatestVersion:   manifest.Version,
		UpdateAvailable: IsNewer(manifest.Version, s.CurrentVersion),
		Compatible:      compatible,
		RequiresRuntime: manifest.RequiresRuntime,
		Changelog:       release.Body,
		PublishedAt:     release.PublishedAt,
		LatestKnownBad:  s.isMarkedBad(manifest.Version),
	}, nil
}

// CheckUpdateNow checks GitHub and records the pending-update snapshot.
func (s *Service) CheckUpdateNow(ctx context.Context) (CheckView, error) {
	view, err := s.checkUpdate(ctx)
	if err != nil {
		return CheckView{}, err
	}
	if err := s.recordCheck(ctx, view); err != nil {
		return CheckView{}, err
	}
	return view, nil
}
