package downloaders

import (
	"bytes"
	"context"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

// CloudDrive2 (CD2) offline download adapter.
//
// CD2 exposes a gRPC service (clouddrive.CloudDriveFileSrv, default port 19798,
// plaintext h2c, Authorization: Bearer <API token>). We only need a handful of
// unary RPCs, so we speak the wire format directly (HTTP/2 + 5-byte gRPC frame +
// protobuf) instead of pulling in grpc-go/protobuf dependencies. Go's stdlib
// http.Transport supports h2c via http.Protocols (Go 1.24+).

const (
	cd2ServiceName     = "clouddrive.CloudDriveFileSrv"
	cd2OfflineInit     = 0
	cd2OfflineDownload = 1
	cd2OfflineFinished = 2
	cd2OfflineError    = 3
)

var errCD2OfflineExists = errors.New("CloudDrive2 offline task already exists")

type cd2Client struct {
	baseURL string
	token   string
	http    *http.Client
}

func newCD2Client(c Config, timeout time.Duration) (*cd2Client, error) {
	base := strings.TrimRight(strings.TrimSpace(c.URL), "/")
	token := strings.TrimSpace(c.Password)
	if base == "" || token == "" {
		return nil, errors.New("CloudDrive2 URL and API token are required")
	}
	if !strings.Contains(base, "://") {
		base = "http://" + base
	}
	u, err := url.Parse(base)
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return nil, fmt.Errorf("invalid CloudDrive2 URL: %s", base)
	}
	protocols := new(http.Protocols)
	if u.Scheme == "https" {
		protocols.SetHTTP2(true)
		protocols.SetHTTP1(true)
	} else {
		protocols.SetUnencryptedHTTP2(true)
	}
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	return &cd2Client{
		baseURL: base,
		token:   token,
		http:    &http.Client{Transport: &http.Transport{Protocols: protocols}, Timeout: timeout},
	}, nil
}

func cd2OfflineTaskExists(msg string) bool {
	return strings.Contains(msg, "10008") || strings.Contains(msg, "任务已存在")
}

func cd2GRPCError(code, msg string) error {
	if dec, err := url.PathUnescape(msg); err == nil {
		msg = dec
	}
	n, _ := strconv.Atoi(code)
	if msg == "" {
		msg = "gRPC status " + code
	}
	switch n {
	case 7, 16:
		return fmt.Errorf("%w: CloudDrive2: %s", ErrAuth, msg)
	case 12:
		return fmt.Errorf("CloudDrive2: method not implemented: %s", msg)
	case 14:
		return fmt.Errorf("CloudDrive2: unreachable: %s", msg)
	}
	return fmt.Errorf("CloudDrive2 gRPC %s: %s", code, msg)
}

func (c *cd2Client) do(ctx context.Context, method string, msgs ...[]byte) ([][]byte, error) {
	var body []byte
	for _, m := range msgs {
		var hdr [5]byte
		binary.BigEndian.PutUint32(hdr[1:], uint32(len(m)))
		body = append(body, hdr[:]...)
		body = append(body, m...)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+"/"+cd2ServiceName+"/"+method, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/grpc")
	req.Header.Set("Te", "trailers")
	req.Header.Set("Authorization", "Bearer "+c.token)
	req.Header.Set("User-Agent", "grpc-go/1.60.0")
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("CloudDrive2 unreachable (%s): %w", c.baseURL, err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return nil, fmt.Errorf("CloudDrive2 HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(b)))
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 64<<20))
	if err != nil {
		return nil, err
	}
	status := resp.Trailer.Get("Grpc-Status")
	if status == "" {
		status = resp.Header.Get("Grpc-Status")
	}
	if status != "" && status != "0" {
		msg := resp.Trailer.Get("Grpc-Message")
		if msg == "" {
			msg = resp.Header.Get("Grpc-Message")
		}
		return nil, cd2GRPCError(status, msg)
	}
	var out [][]byte
	for len(raw) >= 5 {
		n := int(binary.BigEndian.Uint32(raw[1:5]))
		if len(raw) < 5+n {
			break
		}
		if raw[0] != 0 {
			return nil, errors.New("CloudDrive2 returned a compressed frame")
		}
		out = append(out, raw[5:5+n])
		raw = raw[5+n:]
	}
	return out, nil
}

func (c *cd2Client) unary(ctx context.Context, method string, msg []byte) ([]byte, error) {
	frames, err := c.do(ctx, method, msg)
	if err != nil {
		return nil, err
	}
	if len(frames) == 0 {
		return nil, nil
	}
	return frames[len(frames)-1], nil
}

func (c *cd2Client) listSubFiles(ctx context.Context, path string) error {
	req := cd2PB{}
	req.str(1, path)
	_, err := c.do(ctx, "GetSubFiles", req.bytes())
	return err
}

func (c *cd2Client) addOffline(ctx context.Context, source, toFolder string) error {
	req := cd2PB{}
	req.str(1, source)
	req.str(2, toFolder)
	body, err := c.unary(ctx, "AddOfflineFiles", req.bytes())
	if err != nil {
		if cd2OfflineTaskExists(err.Error()) {
			return fmt.Errorf("%w: %v", errCD2OfflineExists, err)
		}
		return err
	}
	r := cd2DecodeOperationResult(body)
	if !r.success {
		if cd2OfflineTaskExists(r.errorMessage) {
			return fmt.Errorf("%w: %s", errCD2OfflineExists, r.errorMessage)
		}
		return fmt.Errorf("CloudDrive2: add offline task failed: %s", r.errorMessage)
	}
	return nil
}

type cd2OfflineFile struct {
	Name        string
	Size        uint64
	URL         string
	Status      int
	InfoHash    string
	PercentDone float64
}

func (c *cd2Client) listOffline(ctx context.Context, path string) ([]cd2OfflineFile, error) {
	req := cd2PB{}
	req.str(1, path)
	body, err := c.unary(ctx, "ListOfflineFilesByPath", req.bytes())
	if err != nil {
		return nil, err
	}
	fs, err := cd2ParseFields(body)
	if err != nil {
		return nil, err
	}
	var out []cd2OfflineFile
	for _, f := range fs {
		if f.num != 1 || f.wire != 2 {
			continue
		}
		of, err := cd2DecodeOfflineFile(f.b)
		if err != nil {
			return nil, err
		}
		out = append(out, of)
	}
	return out, nil
}

func cd2DecodeOfflineFile(b []byte) (cd2OfflineFile, error) {
	fs, err := cd2ParseFields(b)
	if err != nil {
		return cd2OfflineFile{}, err
	}
	var o cd2OfflineFile
	for _, x := range fs {
		switch x.num {
		case 1:
			o.Name = string(x.b)
		case 2:
			o.Size = x.u64
		case 3:
			o.URL = string(x.b)
		case 4:
			o.Status = int(x.u64)
		case 5:
			o.InfoHash = string(x.b)
		case 9:
			o.PercentDone = math.Float64frombits(x.u64)
		}
	}
	return o, nil
}

type cd2CloudAPI struct {
	Name     string
	UserName string
}

func (c *cd2Client) listCloudAPIs(ctx context.Context) ([]cd2CloudAPI, error) {
	body, err := c.unary(ctx, "GetAllCloudApis", nil)
	if err != nil {
		return nil, err
	}
	fs, err := cd2ParseFields(body)
	if err != nil {
		return nil, err
	}
	var out []cd2CloudAPI
	for _, f := range fs {
		if f.num != 1 || f.wire != 2 {
			continue
		}
		inner, err := cd2ParseFields(f.b)
		if err != nil {
			continue
		}
		var a cd2CloudAPI
		for _, x := range inner {
			switch x.num {
			case 1:
				a.Name = string(x.b)
			case 2:
				a.UserName = string(x.b)
			}
		}
		if a.Name != "" && a.UserName != "" {
			out = append(out, a)
		}
	}
	return out, nil
}

func (c *cd2Client) removeOffline(ctx context.Context, cloudName, accountID, path string, hashes []string, deleteFiles bool) error {
	req := cd2PB{}
	req.str(1, cloudName)
	req.str(2, accountID)
	req.bool(3, deleteFiles)
	for _, h := range hashes {
		req.str(4, h)
	}
	req.str(5, path)
	body, err := c.unary(ctx, "RemoveOfflineFiles", req.bytes())
	if err != nil {
		return err
	}
	if r := cd2DecodeOperationResult(body); !r.success {
		return fmt.Errorf("CloudDrive2: remove offline task failed: %s", r.errorMessage)
	}
	return nil
}

// ---- adapter operations ----

func cd2TestConnection(ctx context.Context, c Config) (string, error) {
	cli, err := newCD2Client(c, timeoutOr(c))
	if err != nil {
		return "", err
	}
	path := strings.TrimSpace(c.SavePath)
	if path == "" {
		path = "/"
	}
	if err := cli.listSubFiles(ctx, path); err != nil {
		return "", err
	}
	return "CloudDrive2", nil
}

func cd2Add(ctx context.Context, c Config, req AddRequest) (SubmitResult, error) {
	source := strings.TrimSpace(req.URL)
	var infoHash, name string
	if source != "" {
		if strings.HasPrefix(strings.ToLower(source), "magnet:") {
			infoHash = cd2MagnetHash(source)
			name = cd2MagnetName(source)
		}
	} else if len(req.TorrentData) > 0 {
		raw := strings.TrimSpace(string(req.TorrentData))
		if strings.HasPrefix(strings.ToLower(raw), "magnet:") {
			source = raw
			infoHash = cd2MagnetHash(source)
			name = cd2MagnetName(source)
		} else {
			magnet, ih, n, ok := cd2TorrentMagnet(req.TorrentData)
			if !ok {
				return SubmitResult{}, errors.New("CloudDrive2: cannot parse torrent file")
			}
			source, infoHash, name = magnet, ih, n
		}
	}
	if source == "" {
		return SubmitResult{}, errors.New("CloudDrive2: magnet link or URL is required")
	}
	cli, err := newCD2Client(c, timeoutOr(c))
	if err != nil {
		return SubmitResult{}, err
	}
	folder := strings.TrimSpace(req.SavePath)
	if folder == "" {
		folder = strings.TrimSpace(c.SavePath)
	}
	err = cli.addOffline(ctx, source, folder)
	if errors.Is(err, errCD2OfflineExists) {
		cd2InvalidateList(c)
		return SubmitResult{InfoHash: infoHash, Name: name, AlreadyExists: true}, nil
	}
	if err != nil {
		return SubmitResult{}, err
	}
	cd2InvalidateList(c)
	return SubmitResult{InfoHash: infoHash, Name: name}, nil
}

func cd2DeleteTorrent(ctx context.Context, c Config, infoHash string, deleteFiles bool) error {
	cli, err := newCD2Client(c, timeoutOr(c))
	if err != nil {
		return err
	}
	accounts, err := cli.listCloudAPIs(ctx)
	if err != nil {
		return fmt.Errorf("CloudDrive2: list cloud accounts failed (API token needs allow_get_cloud_apis): %w", err)
	}
	if len(accounts) == 0 {
		return errors.New("CloudDrive2: no cloud account configured")
	}
	path := strings.TrimSpace(c.SavePath)
	hash := strings.ToLower(strings.TrimSpace(infoHash))
	var lastErr error
	for _, a := range accounts {
		if err := cli.removeOffline(ctx, a.Name, a.UserName, path, []string{hash}, deleteFiles); err != nil {
			lastErr = err
			continue
		}
		cd2InvalidateList(c)
		return nil
	}
	if lastErr == nil {
		lastErr = errors.New("CloudDrive2: offline task not found")
	}
	return lastErr
}

// ---- listing with background refresh ----
//
// ListOfflineFilesByPath on a real CD2/115 account can take ~50s, while the
// tasks endpoint gives each downloader 5s. We therefore cache the last snapshot
// and refresh it in the background, returning stale data immediately once we
// have it.

const (
	cd2ListTTL     = 15 * time.Second
	cd2ListTimeout = 2 * time.Minute
)

type cd2ListEntry struct {
	mu         sync.Mutex
	tasks      []Torrent
	lastOK     time.Time
	checked    time.Time
	lastErr    error
	refreshing bool
	done       chan struct{}
}

var (
	cd2ListMu      sync.Mutex
	cd2ListEntries = map[string]*cd2ListEntry{}
)

func cd2ListKey(c Config) string {
	sum := sha256.Sum256([]byte(strings.TrimSpace(c.Password)))
	return normalizeURL(c.URL) + "|" + hex.EncodeToString(sum[:8]) + "|" + strings.TrimSpace(c.SavePath)
}

func cd2ListEntryFor(c Config) *cd2ListEntry {
	key := cd2ListKey(c)
	cd2ListMu.Lock()
	defer cd2ListMu.Unlock()
	e := cd2ListEntries[key]
	if e == nil {
		e = &cd2ListEntry{}
		cd2ListEntries[key] = e
	}
	return e
}

func cd2InvalidateList(c Config) {
	key := cd2ListKey(c)
	cd2ListMu.Lock()
	delete(cd2ListEntries, key)
	cd2ListMu.Unlock()
}

func cd2ListTorrents(ctx context.Context, c Config) ([]Torrent, error) {
	e := cd2ListEntryFor(c)
	e.mu.Lock()
	now := time.Now()
	if !e.checked.IsZero() && now.Sub(e.checked) < cd2ListTTL {
		if e.lastErr != nil && e.lastOK.IsZero() {
			err := e.lastErr
			e.mu.Unlock()
			return nil, err
		}
		tasks := append([]Torrent(nil), e.tasks...)
		e.mu.Unlock()
		return tasks, nil
	}
	if e.refreshing {
		if !e.lastOK.IsZero() {
			tasks := append([]Torrent(nil), e.tasks...)
			e.mu.Unlock()
			return tasks, nil
		}
		done := e.done
		e.mu.Unlock()
		return cd2WaitList(ctx, e, done)
	}
	done := make(chan struct{})
	e.done = done
	e.refreshing = true
	hasData := !e.lastOK.IsZero()
	var stale []Torrent
	if hasData {
		stale = append([]Torrent(nil), e.tasks...)
	}
	e.mu.Unlock()

	go cd2RefreshList(e, c, done)
	if hasData {
		return stale, nil
	}
	return cd2WaitList(ctx, e, done)
}

func cd2WaitList(ctx context.Context, e *cd2ListEntry, done chan struct{}) ([]Torrent, error) {
	select {
	case <-done:
	case <-ctx.Done():
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			// A slow-but-working CD2 is still refreshing in the background.
			return []Torrent{}, nil
		}
		return nil, ctx.Err()
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.lastErr != nil && e.lastOK.IsZero() {
		return nil, e.lastErr
	}
	return append([]Torrent(nil), e.tasks...), nil
}

func cd2RefreshList(e *cd2ListEntry, c Config, done chan struct{}) {
	ctx, cancel := context.WithTimeout(context.Background(), cd2ListTimeout)
	defer cancel()
	tasks, err := cd2FetchTorrents(ctx, c)
	e.mu.Lock()
	e.checked = time.Now()
	if err == nil {
		e.tasks = tasks
		e.lastOK = e.checked
		e.lastErr = nil
	} else {
		e.lastErr = err
	}
	e.refreshing = false
	e.mu.Unlock()
	close(done)
}

func cd2FetchTorrents(ctx context.Context, c Config) ([]Torrent, error) {
	cli, err := newCD2Client(c, cd2ListTimeout)
	if err != nil {
		return nil, err
	}
	path := strings.TrimSpace(c.SavePath)
	files, err := cli.listOffline(ctx, path)
	if err != nil {
		return nil, err
	}
	out := make([]Torrent, 0, len(files))
	for _, f := range files {
		hash := strings.ToLower(strings.TrimSpace(f.InfoHash))
		if hash == "" {
			hash = cd2MagnetHash(f.URL)
		}
		if hash == "" {
			continue
		}
		pct := f.PercentDone
		if pct > 1 {
			pct = pct / 100
		}
		pct = math.Min(math.Max(pct, 0), 1)
		state := "unknown"
		errMsg := ""
		switch f.Status {
		case cd2OfflineInit:
			state = "queued"
			pct = 0
		case cd2OfflineDownload:
			state = "downloading"
		case cd2OfflineFinished:
			state = "completed"
			pct = 1
		case cd2OfflineError:
			state = "error"
			pct = 0
			errMsg = "CloudDrive2 offline task failed"
		}
		size := int64(f.Size)
		completed := int64(pct * float64(size))
		if completed > size {
			completed = size
		}
		name := f.Name
		if name == "" {
			name = hash
		}
		out = append(out, Torrent{
			InfoHash: hash, Name: name, Progress: pct, SizeBytes: size,
			Completed: completed, AmountLeft: size - completed, State: state,
			SavePath: path, Error: errMsg,
		})
	}
	return out, nil
}

// ---- magnet / torrent helpers ----

func cd2MagnetHash(raw string) string {
	if !strings.HasPrefix(strings.ToLower(raw), "magnet:") {
		return ""
	}
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	xt := u.Query().Get("xt")
	if !strings.HasPrefix(strings.ToLower(xt), "urn:btih:") {
		return ""
	}
	h := xt[len("urn:btih:"):]
	if len(h) == 40 || len(h) == 64 {
		return strings.ToLower(h)
	}
	if len(h) == 32 {
		const alphabet = "ABCDEFGHIJKLMNOPQRSTUVWXYZ234567"
		var out []byte
		bits, val := 0, 0
		for _, ch := range strings.ToUpper(h) {
			idx := strings.IndexRune(alphabet, ch)
			if idx < 0 {
				return ""
			}
			val = (val << 5) | idx
			bits += 5
			if bits >= 8 {
				bits -= 8
				out = append(out, byte(val>>bits))
			}
		}
		if len(out) == 20 {
			return hex.EncodeToString(out)
		}
	}
	return strings.ToLower(h)
}

func cd2MagnetName(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	return u.Query().Get("dn")
}

// cd2TorrentMagnet builds a magnet link from a .torrent file so CD2 offline
// download (which only accepts links) can be used by the site/manual submit
// flows that download .torrent bytes with site credentials.
func cd2TorrentMagnet(data []byte) (magnet, infoHash, name string, ok bool) {
	if len(data) == 0 || data[0] != 'd' {
		return "", "", "", false
	}
	i := 1
	infoStart, infoEnd := -1, -1
	var announce string
	for i < len(data) && data[i] != 'e' {
		key, next, k := cd2BencodeString(data, i)
		if !k {
			return "", "", "", false
		}
		vStart := next
		vEnd, k := cd2BencodeValueEnd(data, vStart)
		if !k {
			return "", "", "", false
		}
		switch key {
		case "info":
			infoStart, infoEnd = vStart, vEnd
		case "announce":
			if s, _, k := cd2BencodeString(data, vStart); k {
				announce = s
			}
		}
		i = vEnd
	}
	if infoStart < 0 {
		return "", "", "", false
	}
	sum := sha1.Sum(data[infoStart:infoEnd])
	infoHash = hex.EncodeToString(sum[:])

	name = infoHash
	j := infoStart + 1
	for j < infoEnd-1 && data[j] != 'e' {
		key, next, k := cd2BencodeString(data, j)
		if !k {
			break
		}
		vEnd, k := cd2BencodeValueEnd(data, next)
		if !k {
			break
		}
		if key == "name" || key == "name.utf-8" {
			if s, _, k := cd2BencodeString(data, next); k && s != "" {
				if key == "name.utf-8" || name == infoHash {
					name = s
				}
			}
		}
		j = vEnd
	}

	magnet = "magnet:?xt=urn:btih:" + infoHash
	if name != "" && name != infoHash {
		magnet += "&dn=" + url.QueryEscape(name)
	}
	if announce != "" {
		magnet += "&tr=" + url.QueryEscape(announce)
	}
	return magnet, infoHash, name, true
}

func cd2BencodeString(data []byte, i int) (string, int, bool) {
	colon := i
	for colon < len(data) && data[colon] != ':' {
		if data[colon] < '0' || data[colon] > '9' {
			return "", i, false
		}
		colon++
	}
	if colon >= len(data) {
		return "", i, false
	}
	n, err := strconv.Atoi(string(data[i:colon]))
	if err != nil || n < 0 || colon+1+n > len(data) {
		return "", i, false
	}
	return string(data[colon+1 : colon+1+n]), colon + 1 + n, true
}

func cd2BencodeValueEnd(data []byte, i int) (int, bool) {
	if i >= len(data) {
		return i, false
	}
	switch c := data[i]; {
	case c == 'i':
		j := i + 1
		for j < len(data) && data[j] != 'e' {
			j++
		}
		if j >= len(data) {
			return i, false
		}
		return j + 1, true
	case c == 'l' || c == 'd':
		j := i + 1
		for j < len(data) && data[j] != 'e' {
			next, ok := cd2BencodeValueEnd(data, j)
			if !ok {
				return i, false
			}
			j = next
		}
		if j >= len(data) {
			return i, false
		}
		return j + 1, true
	case c >= '0' && c <= '9':
		_, next, ok := cd2BencodeString(data, i)
		return next, ok
	}
	return i, false
}

// ---- protobuf encode/decode ----

type cd2PB struct{ b []byte }

func (p *cd2PB) varint(num int, v uint64) {
	p.b = cd2AppendVarint(p.b, uint64(num)<<3)
	p.b = cd2AppendVarint(p.b, v)
}

func (p *cd2PB) str(num int, s string) {
	if s == "" {
		return
	}
	p.bytesField(num, []byte(s))
}

func (p *cd2PB) bytesField(num int, b []byte) {
	p.b = cd2AppendVarint(p.b, uint64(num)<<3|2)
	p.b = cd2AppendVarint(p.b, uint64(len(b)))
	p.b = append(p.b, b...)
}

func (p *cd2PB) bool(num int, v bool) {
	if v {
		p.varint(num, 1)
	}
}

func (p *cd2PB) bytes() []byte { return p.b }

func cd2AppendVarint(b []byte, v uint64) []byte {
	for v >= 0x80 {
		b = append(b, byte(v)|0x80)
		v >>= 7
	}
	return append(b, byte(v))
}

type cd2Field struct {
	num  int
	wire int
	u64  uint64
	b    []byte
}

func cd2ParseFields(b []byte) ([]cd2Field, error) {
	var out []cd2Field
	for len(b) > 0 {
		key, n := binary.Uvarint(b)
		if n <= 0 {
			return nil, errors.New("CloudDrive2: invalid protobuf key")
		}
		b = b[n:]
		f := cd2Field{num: int(key >> 3), wire: int(key & 7)}
		switch f.wire {
		case 0:
			v, n := binary.Uvarint(b)
			if n <= 0 {
				return nil, errors.New("CloudDrive2: invalid protobuf varint")
			}
			f.u64 = v
			b = b[n:]
		case 1:
			if len(b) < 8 {
				return nil, errors.New("CloudDrive2: invalid protobuf fixed64")
			}
			f.u64 = binary.LittleEndian.Uint64(b)
			b = b[8:]
		case 2:
			l, n := binary.Uvarint(b)
			if n <= 0 || uint64(len(b)-n) < l {
				return nil, errors.New("CloudDrive2: invalid protobuf bytes")
			}
			f.b = b[n : n+int(l)]
			b = b[n+int(l):]
		case 5:
			if len(b) < 4 {
				return nil, errors.New("CloudDrive2: invalid protobuf fixed32")
			}
			f.u64 = uint64(binary.LittleEndian.Uint32(b))
			b = b[4:]
		default:
			return nil, fmt.Errorf("CloudDrive2: unsupported protobuf wire type %d", f.wire)
		}
		out = append(out, f)
	}
	return out, nil
}

type cd2OperationResult struct {
	success      bool
	errorMessage string
}

func cd2DecodeOperationResult(b []byte) cd2OperationResult {
	fs, err := cd2ParseFields(b)
	if err != nil {
		return cd2OperationResult{errorMessage: err.Error()}
	}
	var r cd2OperationResult
	for _, f := range fs {
		switch f.num {
		case 1:
			r.success = f.u64 == 1
		case 2:
			r.errorMessage = string(f.b)
		}
	}
	return r
}
