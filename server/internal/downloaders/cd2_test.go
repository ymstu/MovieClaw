package downloaders

import (
	"context"
	"crypto/sha1"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

func newCD2TestServer(t *testing.T, handler http.HandlerFunc) *httptest.Server {
	t.Helper()
	srv := httptest.NewUnstartedServer(handler)
	p := new(http.Protocols)
	p.SetUnencryptedHTTP2(true)
	srv.Config.Protocols = p
	srv.Start()
	t.Cleanup(srv.Close)
	return srv
}

func cd2TestFrame(msg []byte) []byte {
	out := make([]byte, 5, 5+len(msg))
	binary.BigEndian.PutUint32(out[1:], uint32(len(msg)))
	return append(out, msg...)
}

func cd2TestWriteFrames(w http.ResponseWriter, msgs ...[]byte) {
	w.Header().Set("Content-Type", "application/grpc")
	w.Header().Set("Trailer", "Grpc-Status")
	w.WriteHeader(http.StatusOK)
	for _, m := range msgs {
		_, _ = w.Write(cd2TestFrame(m))
	}
	w.Header().Set("Grpc-Status", "0")
}

func cd2TestReadRequest(t *testing.T, r *http.Request) []byte {
	t.Helper()
	raw, err := io.ReadAll(r.Body)
	if err != nil {
		t.Fatal(err)
	}
	if len(raw) < 5 {
		t.Fatalf("missing gRPC frame: %q", raw)
	}
	n := int(binary.BigEndian.Uint32(raw[1:5]))
	if len(raw) < 5+n {
		t.Fatalf("truncated gRPC frame")
	}
	return raw[5 : 5+n]
}

func cd2TestFields(t *testing.T, msg []byte) map[int][]cd2Field {
	t.Helper()
	fs, err := cd2ParseFields(msg)
	if err != nil {
		t.Fatal(err)
	}
	out := map[int][]cd2Field{}
	for _, f := range fs {
		out[f.num] = append(out[f.num], f)
	}
	return out
}

func TestCD2TestConnection(t *testing.T) {
	var gotPath, gotAuth, gotProto string
	var gotDir string
	srv := newCD2TestServer(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/clouddrive.CloudDriveFileSrv/GetSubFiles" {
			http.NotFound(w, r)
			return
		}
		gotPath, gotAuth, gotProto = r.URL.Path, r.Header.Get("Authorization"), r.Proto
		fs := cd2TestFields(t, cd2TestReadRequest(t, r))
		if len(fs[1]) > 0 {
			gotDir = string(fs[1][0].b)
		}
		cd2TestWriteFrames(w)
	})
	version, err := TestConnection(context.Background(), Config{
		Type: "clouddrive2", URL: srv.URL, Password: "tok", SavePath: "/115/offline",
	})
	if err != nil {
		t.Fatal(err)
	}
	if version != "CloudDrive2" || gotPath != "/clouddrive.CloudDriveFileSrv/GetSubFiles" ||
		gotAuth != "Bearer tok" || gotProto != "HTTP/2.0" || gotDir != "/115/offline" {
		t.Fatalf("version=%q path=%q auth=%q proto=%q dir=%q", version, gotPath, gotAuth, gotProto, gotDir)
	}
}

func TestCD2TestConnectionAuthError(t *testing.T) {
	srv := newCD2TestServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/grpc")
		w.Header().Set("Grpc-Status", "16")
		w.Header().Set("Grpc-Message", url.PathEscape("token invalid"))
		w.WriteHeader(http.StatusOK)
	})
	_, err := TestConnection(context.Background(), Config{Type: "clouddrive2", URL: srv.URL, Password: "bad"})
	if !errors.Is(err, ErrAuth) {
		t.Fatalf("expected ErrAuth, got %v", err)
	}
}

func TestCD2AddOffline(t *testing.T) {
	var gotSource, gotFolder string
	srv := newCD2TestServer(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/clouddrive.CloudDriveFileSrv/AddOfflineFiles" {
			http.NotFound(w, r)
			return
		}
		fs := cd2TestFields(t, cd2TestReadRequest(t, r))
		gotSource = string(fs[1][0].b)
		gotFolder = string(fs[2][0].b)
		var res cd2PB
		res.varint(1, 1)
		cd2TestWriteFrames(w, res.bytes())
	})
	cfg := Config{Type: "clouddrive2", URL: srv.URL, Password: "tok", SavePath: "/115/offline"}
	magnet := "magnet:?xt=urn:btih:ABCDEF0123456789ABCDEF0123456789ABCDEF01&dn=Movie.2024.1080p"
	res, err := Add(context.Background(), cfg, AddRequest{URL: magnet, SavePath: "/115/offline/action"})
	if err != nil {
		t.Fatal(err)
	}
	if res.InfoHash != "abcdef0123456789abcdef0123456789abcdef01" || res.Name != "Movie.2024.1080p" || res.AlreadyExists {
		t.Fatalf("result=%+v", res)
	}
	if gotSource != magnet || gotFolder != "/115/offline/action" {
		t.Fatalf("source=%q folder=%q", gotSource, gotFolder)
	}
}

func TestCD2AddOfflineTorrentBytes(t *testing.T) {
	var gotSource string
	srv := newCD2TestServer(t, func(w http.ResponseWriter, r *http.Request) {
		fs := cd2TestFields(t, cd2TestReadRequest(t, r))
		gotSource = string(fs[1][0].b)
		var res cd2PB
		res.varint(1, 1)
		cd2TestWriteFrames(w, res.bytes())
	})
	torrent := cd2TestTorrent("http://tracker.example/announce", "Movie.2024.1080p.mkv")
	res, err := Add(context.Background(), Config{Type: "clouddrive2", URL: srv.URL, Password: "tok"},
		AddRequest{TorrentData: torrent})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(gotSource, "magnet:?xt=urn:btih:"+res.InfoHash) ||
		!strings.Contains(gotSource, "dn=Movie.2024.1080p.mkv") ||
		!strings.Contains(gotSource, "tr="+url.QueryEscape("http://tracker.example/announce")) {
		t.Fatalf("source=%q", gotSource)
	}
	if res.Name != "Movie.2024.1080p.mkv" {
		t.Fatalf("result=%+v", res)
	}
}

func TestCD2AddOfflineDuplicate(t *testing.T) {
	t.Run("result", func(t *testing.T) {
		srv := newCD2TestServer(t, func(w http.ResponseWriter, r *http.Request) {
			var res cd2PB
			res.varint(1, 0)
			res.str(2, "api error: code: 10008, message: 任务已存在，请勿输入重复的链接地址")
			cd2TestWriteFrames(w, res.bytes())
		})
		res, err := Add(context.Background(), Config{Type: "clouddrive2", URL: srv.URL, Password: "tok"},
			AddRequest{URL: "magnet:?xt=urn:btih:abcdef0123456789abcdef0123456789abcdef01"})
		if err != nil || !res.AlreadyExists {
			t.Fatalf("res=%+v err=%v", res, err)
		}
	})
	t.Run("grpc status", func(t *testing.T) {
		srv := newCD2TestServer(t, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/grpc")
			w.Header().Set("Grpc-Status", "13")
			w.Header().Set("Grpc-Message", url.PathEscape("api error: code: 10008, message: 任务已存在，请勿输入重复的链接地址"))
			w.WriteHeader(http.StatusOK)
		})
		res, err := Add(context.Background(), Config{Type: "clouddrive2", URL: srv.URL, Password: "tok"},
			AddRequest{URL: "magnet:?xt=urn:btih:abcdef0123456789abcdef0123456789abcdef01"})
		if err != nil || !res.AlreadyExists {
			t.Fatalf("res=%+v err=%v", res, err)
		}
	})
	t.Run("other failure", func(t *testing.T) {
		srv := newCD2TestServer(t, func(w http.ResponseWriter, r *http.Request) {
			var res cd2PB
			res.varint(1, 0)
			res.str(2, "api error: code: 990002, message: 空间不足")
			cd2TestWriteFrames(w, res.bytes())
		})
		res, err := Add(context.Background(), Config{Type: "clouddrive2", URL: srv.URL, Password: "tok"},
			AddRequest{URL: "magnet:?xt=urn:btih:abcdef0123456789abcdef0123456789abcdef01"})
		if err == nil || res.AlreadyExists || strings.Contains(err.Error(), "already exists") {
			t.Fatalf("res=%+v err=%v", res, err)
		}
	})
}

func cd2TestOfflineFile(name string, size uint64, status int, hash, magnetURL string, pct float64) []byte {
	var o cd2PB
	o.str(1, name)
	o.varint(2, size)
	o.str(3, magnetURL)
	o.varint(4, uint64(status))
	o.str(5, hash)
	o.b = append(o.b, cd2AppendVarint(nil, uint64(9)<<3|1)...)
	var f64 [8]byte
	binary.LittleEndian.PutUint64(f64[:], math.Float64bits(pct))
	o.b = append(o.b, f64[:]...)
	return o.bytes()
}

func TestCD2ListTorrents(t *testing.T) {
	var gotPath string
	srv := newCD2TestServer(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/clouddrive.CloudDriveFileSrv/ListOfflineFilesByPath" {
			http.NotFound(w, r)
			return
		}
		fs := cd2TestFields(t, cd2TestReadRequest(t, r))
		if len(fs[1]) > 0 {
			gotPath = string(fs[1][0].b)
		}
		var reply cd2PB
		reply.bytesField(1, cd2TestOfflineFile("queued", 100, cd2OfflineInit, "aa", "", 0))
		reply.bytesField(1, cd2TestOfflineFile("downloading", 200, cd2OfflineDownload, "BB", "", 0.5))
		reply.bytesField(1, cd2TestOfflineFile("done", 300, cd2OfflineFinished, "cc", "", 0.2))
		reply.bytesField(1, cd2TestOfflineFile("failed", 400, cd2OfflineError, "dd", "", 0))
		reply.bytesField(1, cd2TestOfflineFile("fallback", 500, cd2OfflineDownload, "",
			"magnet:?xt=urn:btih:FFEEDDCCBBAA99887766554433221100AABBCCDD", 1))
		cd2TestWriteFrames(w, reply.bytes())
	})
	cfg := Config{Type: "clouddrive2", URL: srv.URL, Password: "tok", SavePath: "/115/offline"}
	list, err := ListTorrents(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	if gotPath != "/115/offline" {
		t.Fatalf("path=%q", gotPath)
	}
	if len(list) != 5 {
		t.Fatalf("len=%d %+v", len(list), list)
	}
	wantStates := []string{"queued", "downloading", "completed", "error", "downloading"}
	for i, want := range wantStates {
		if list[i].State != want {
			t.Fatalf("item %d state=%q want %q (%+v)", i, list[i].State, want, list[i])
		}
	}
	if list[1].InfoHash != "bb" || list[1].Progress != 0.5 || list[1].Completed != 100 || list[1].AmountLeft != 100 {
		t.Fatalf("downloading=%+v", list[1])
	}
	if list[2].Progress != 1 || list[2].Completed != 300 {
		t.Fatalf("finished=%+v", list[2])
	}
	if list[3].Error == "" {
		t.Fatalf("error item missing message: %+v", list[3])
	}
	if list[4].InfoHash == "" || list[4].Progress != 1 {
		t.Fatalf("fallback=%+v", list[4])
	}
}

func TestCD2ListTorrentsSlowRefreshReturnsEmptyThenCached(t *testing.T) {
	srv := newCD2TestServer(t, func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(120 * time.Millisecond)
		var reply cd2PB
		reply.bytesField(1, cd2TestOfflineFile("slow", 10, cd2OfflineFinished, "ee", "", 1))
		cd2TestWriteFrames(w, reply.bytes())
	})
	cfg := Config{Type: "clouddrive2", URL: srv.URL, Password: "tok", SavePath: "/slow"}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	list, err := ListTorrents(ctx, cfg)
	if err != nil || len(list) != 0 {
		t.Fatalf("first slow call list=%v err=%v", list, err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for {
		list, err = ListTorrents(context.Background(), cfg)
		if err != nil {
			t.Fatal(err)
		}
		if len(list) == 1 && list[0].InfoHash == "ee" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("background refresh did not populate cache: %v", list)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestCD2DeleteTorrent(t *testing.T) {
	var gotCloud, gotAccount, gotPath, gotHash string
	var gotDeleteFiles bool
	srv := newCD2TestServer(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/clouddrive.CloudDriveFileSrv/GetAllCloudApis":
			var api1, api2 cd2PB
			api1.str(1, "115open")
			api1.str(2, "user-1")
			api2.str(1, "Aliyun")
			api2.str(2, "user-2")
			var reply cd2PB
			reply.bytesField(1, api1.bytes())
			reply.bytesField(1, api2.bytes())
			cd2TestWriteFrames(w, reply.bytes())
		case "/clouddrive.CloudDriveFileSrv/RemoveOfflineFiles":
			fs := cd2TestFields(t, cd2TestReadRequest(t, r))
			gotCloud = string(fs[1][0].b)
			gotAccount = string(fs[2][0].b)
			gotDeleteFiles = len(fs[3]) > 0 && fs[3][0].u64 == 1
			gotHash = string(fs[4][0].b)
			gotPath = string(fs[5][0].b)
			var res cd2PB
			if gotCloud == "115open" {
				res.str(2, "task not found")
			} else {
				res.varint(1, 1)
			}
			cd2TestWriteFrames(w, res.bytes())
		default:
			http.NotFound(w, r)
		}
	})
	cfg := Config{Type: "clouddrive2", URL: srv.URL, Password: "tok", SavePath: "/115/offline"}
	err := DeleteTorrent(context.Background(), cfg, "ABCDEF0123456789ABCDEF0123456789ABCDEF01", true)
	if err != nil {
		t.Fatal(err)
	}
	if gotCloud != "Aliyun" || gotAccount != "user-2" || !gotDeleteFiles ||
		gotHash != "abcdef0123456789abcdef0123456789abcdef01" || gotPath != "/115/offline" {
		t.Fatalf("cloud=%q account=%q delete=%v hash=%q path=%q", gotCloud, gotAccount, gotDeleteFiles, gotHash, gotPath)
	}
}

func TestCD2DeleteTorrentNeedsCloudAPIListPermission(t *testing.T) {
	srv := newCD2TestServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/grpc")
		w.Header().Set("Grpc-Status", "7")
		w.Header().Set("Grpc-Message", url.PathEscape("permission denied"))
		w.WriteHeader(http.StatusOK)
	})
	err := DeleteTorrent(context.Background(), Config{Type: "clouddrive2", URL: srv.URL, Password: "tok"},
		"abcdef0123456789abcdef0123456789abcdef01", false)
	if err == nil || !strings.Contains(err.Error(), "allow_get_cloud_apis") {
		t.Fatalf("err=%v", err)
	}
}

func TestCD2TorrentMagnet(t *testing.T) {
	announce := "http://tracker.example/announce"
	name := "Movie.2024.1080p.mkv"
	torrent := cd2TestTorrent(announce, name)
	info := cd2TestTorrentInfo(name)
	sum := sha1.Sum(info)
	wantHash := hex.EncodeToString(sum[:])

	magnet, hash, gotName, ok := cd2TorrentMagnet(torrent)
	if !ok {
		t.Fatal("expected torrent to convert")
	}
	if hash != wantHash || gotName != name {
		t.Fatalf("hash=%s want=%s name=%q", hash, wantHash, gotName)
	}
	if !strings.HasPrefix(magnet, "magnet:?xt=urn:btih:"+wantHash) ||
		!strings.Contains(magnet, "dn="+name) ||
		!strings.Contains(magnet, "tr="+url.QueryEscape(announce)) {
		t.Fatalf("magnet=%s", magnet)
	}
	if _, _, _, ok := cd2TorrentMagnet([]byte("not a torrent")); ok {
		t.Fatal("invalid torrent should not convert")
	}
}

func cd2TestTorrentInfo(name string) []byte {
	s := func(v string) string { return fmt.Sprintf("%d:%s", len(v), v) }
	return []byte("d" + s("length") + "i123e" + s("name") + s(name) + s("piece length") + "i16384e" + "e")
}

func cd2TestTorrent(announce, name string) []byte {
	s := func(v string) string { return fmt.Sprintf("%d:%s", len(v), v) }
	return []byte("d" + s("announce") + s(announce) + s("info") + string(cd2TestTorrentInfo(name)) + "e")
}
