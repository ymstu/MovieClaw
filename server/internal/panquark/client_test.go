package panquark

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

type fakeQuark struct {
	mu sync.Mutex

	waitingPolls      int
	pollCalls         int
	expired           bool
	issuePuusAtConfig bool
}

func newFakeQuark(t *testing.T) (*fakeQuark, *httptest.Server) {
	t.Helper()
	f := &fakeQuark{waitingPolls: 1}
	srv := httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(srv.Close)
	return f, srv
}

func (f *fakeQuark) serve(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	switch r.URL.Path {
	case "/":
		_, _ = w.Write([]byte(`{"ok":true}`))
	case "/cas/ajax/getTokenForQrcodeLogin":
		if r.URL.Query().Get("client_id") != "532" || r.URL.Query().Get("request_id") == "" {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		_, _ = w.Write([]byte(`{"status":2000000,"data":{"members":{"token":"tok-1"}}}`))
	case "/cas/ajax/getServiceTicketByQrcodeToken":
		if r.URL.Query().Get("token") != "tok-1" {
			http.Error(w, "bad token", http.StatusBadRequest)
			return
		}
		f.mu.Lock()
		f.pollCalls++
		expired := f.expired
		waiting := f.pollCalls <= f.waitingPolls
		f.mu.Unlock()
		if expired {
			_, _ = w.Write([]byte(`{"status":50004002,"message":"二维码已过期"}`))
			return
		}
		if waiting {
			_, _ = w.Write([]byte(`{"status":50004001}`))
			return
		}
		_, _ = w.Write([]byte(`{"status":2000000,"data":{"members":{"service_ticket":"ticket-1"}}}`))
	case "/account/info":
		if r.URL.Query().Get("st") != "" {
			if r.URL.Query().Get("st") != "ticket-1" {
				http.Error(w, "bad ticket", http.StatusBadRequest)
				return
			}
			http.SetCookie(w, &http.Cookie{Name: "__pus", Value: "pus-1", Path: "/"})
			http.SetCookie(w, &http.Cookie{Name: "__uid", Value: "uid-1", Path: "/"})
			f.mu.Lock()
			issueLater := f.issuePuusAtConfig
			f.mu.Unlock()
			if !issueLater {
				http.SetCookie(w, &http.Cookie{Name: "__puus", Value: "puus-1", Path: "/"})
			}
			_, _ = w.Write([]byte(`{"success":true,"code":"OK","data":{"nickname":"扫码用户","uid":88888}}`))
			return
		}
		if !hasQuarkCookie(r.Header.Get("Cookie"), "__pus=pus-1") || !hasQuarkCookie(r.Header.Get("Cookie"), "__puus=puus-1") {
			_, _ = w.Write([]byte(`{"success":true,"code":"OK","data":{}}`))
			return
		}
		_, _ = w.Write([]byte(`{"success":true,"code":"OK","data":{"nickname":"扫码用户","uid":88888}}`))
	case "/account/user_login_method_info":
		_, _ = w.Write([]byte(`{"success":true,"code":"OK","data":{}}`))
	case "/1/clouddrive/auth/pc/flush":
		_, _ = w.Write([]byte(`{"status":200,"code":0,"data":{}}`))
	case "/1/clouddrive/config":
		f.mu.Lock()
		issue := f.issuePuusAtConfig
		f.mu.Unlock()
		if issue && hasQuarkCookie(r.Header.Get("Cookie"), "__pus=pus-1") {
			http.SetCookie(w, &http.Cookie{Name: "__puus", Value: "puus-1", Path: "/"})
		}
		_, _ = w.Write([]byte(`{"status":200,"code":0,"data":{}}`))
	case "/1/clouddrive/file/sort":
		_, _ = w.Write([]byte(`{"status":200,"code":0,"data":{"list":[]}}`))
	case "/1/clouddrive/member":
		if !hasQuarkCookie(r.Header.Get("Cookie"), "__pus=pus-1") || !hasQuarkCookie(r.Header.Get("Cookie"), "__puus=puus-1") {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"status":401,"code":31001,"message":"login required"}`))
			return
		}
		_, _ = w.Write([]byte(`{"status":200,"code":0,"data":{"member_type":"MEMBER"}}`))
	default:
		http.NotFound(w, r)
	}
}

func hasQuarkCookie(header, pair string) bool {
	for _, part := range strings.Split(header, ";") {
		if strings.TrimSpace(part) == pair {
			return true
		}
	}
	return false
}

func TestNormalizeCookie(t *testing.T) {
	cases := []struct {
		in   string
		want string
		bad  bool
	}{
		{in: "__pus=a; __puus=b; extra=c", want: "__pus=a; __puus=b; extra=c"},
		{in: "Cookie: __pus=a; __puus=b", want: "__pus=a; __puus=b"},
		{in: "__pus=a\n__puus=b", want: "__pus=a; __puus=b"},
		{in: "UID=1; CID=2", bad: true},
		{in: "   ", bad: true},
	}
	for _, tc := range cases {
		got, err := NormalizeCookie(tc.in)
		if tc.bad {
			if err == nil {
				t.Errorf("NormalizeCookie(%q) = %q, want error", tc.in, got)
			}
			continue
		}
		if err != nil || got != tc.want {
			t.Errorf("NormalizeCookie(%q) = %q, %v; want %q", tc.in, got, err, tc.want)
		}
	}
}

func TestValidateCookie(t *testing.T) {
	_, srv := newFakeQuark(t)
	client := NewClient(Config{PanBase: srv.URL, DriveBase: srv.URL, UOPBase: srv.URL})
	info, err := client.ValidateCookie(context.Background(), "__pus=pus-1; __puus=puus-1; __uid=uid-1", "")
	if err != nil {
		t.Fatalf("ValidateCookie: %v", err)
	}
	if info.UserID != "88888" || info.UserName != "扫码用户" {
		t.Fatalf("info = %+v", info)
	}
	_, err = client.ValidateCookie(context.Background(), "__pus=bad; __puus=bad", "")
	var qe *Error
	if !errors.As(err, &qe) || qe.Kind != KindAuth {
		t.Fatalf("invalid cookie err = %v, want KindAuth", err)
	}
}

func TestQRLoginFlow(t *testing.T) {
	f, srv := newFakeQuark(t)
	f.issuePuusAtConfig = true
	now := time.Now()
	client := NewClient(Config{
		PanBase:   srv.URL,
		DriveBase: srv.URL,
		UOPBase:   srv.URL,
		Now:       func() time.Time { return now },
	})
	mgr := client.NewQRManager()
	start, err := mgr.Start(context.Background())
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	if start.ID == "" || start.ExpiresIn != 180 || !strings.HasPrefix(start.Image, "data:image/png;base64,") {
		t.Fatalf("start = %+v", start)
	}
	if start.URL != "" && !strings.Contains(start.URL, "token=tok-1") {
		t.Fatalf("qr url = %q", start.URL)
	}

	// Polling before the poll delay returns waiting without touching upstream.
	if poll, err := mgr.Poll(context.Background(), start.ID); err != nil || poll.Status != "waiting" {
		t.Fatalf("early poll = %+v, %v", poll, err)
	}
	now = now.Add(3 * time.Second)
	if poll, err := mgr.Poll(context.Background(), start.ID); err != nil || poll.Status != "waiting" {
		t.Fatalf("first poll = %+v, %v", poll, err)
	}
	now = now.Add(3 * time.Second)
	poll, err := mgr.Poll(context.Background(), start.ID)
	if err != nil {
		t.Fatalf("second poll: %v", err)
	}
	if poll.Status != "confirmed" {
		t.Fatalf("second poll = %+v", poll)
	}
	for _, want := range []string{"__pus=pus-1", "__puus=puus-1", "__uid=uid-1"} {
		if !hasQuarkCookie(poll.Cookie, want) {
			t.Fatalf("cookie %q missing %q", poll.Cookie, want)
		}
	}
	info, err := client.ValidateCookie(context.Background(), poll.Cookie, "")
	if err != nil || info.UserName != "扫码用户" {
		t.Fatalf("validate exchanged cookie: info=%+v err=%v", info, err)
	}
	// Confirmed cookie is replayed until the caller cancels.
	again, err := mgr.Poll(context.Background(), start.ID)
	if err != nil || again.Status != "confirmed" || again.Cookie != poll.Cookie {
		t.Fatalf("confirmed replay = %+v, %v", again, err)
	}
	mgr.Cancel(start.ID)
	if gone, err := mgr.Poll(context.Background(), start.ID); err != nil || gone.Status != "expired" {
		t.Fatalf("cancelled poll = %+v, %v", gone, err)
	}
}

func TestQRLoginExpired(t *testing.T) {
	f, srv := newFakeQuark(t)
	f.expired = true
	now := time.Now()
	client := NewClient(Config{
		PanBase:   srv.URL,
		DriveBase: srv.URL,
		UOPBase:   srv.URL,
		Now:       func() time.Time { return now },
	})
	mgr := client.NewQRManager()
	start, err := mgr.Start(context.Background())
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	now = now.Add(3 * time.Second)
	poll, err := mgr.Poll(context.Background(), start.ID)
	if err != nil || poll.Status != "expired" {
		t.Fatalf("expired poll = %+v, %v", poll, err)
	}
	if poll.Message == "" {
		t.Fatal("expired poll should carry a message")
	}
}

func TestQRStartError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/cas/ajax/getTokenForQrcodeLogin" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"status":5000000,"message":"denied"}`))
			return
		}
		_, _ = w.Write([]byte(`{}`))
	}))
	defer srv.Close()
	client := NewClient(Config{PanBase: srv.URL, DriveBase: srv.URL, UOPBase: srv.URL})
	_, err := client.NewQRManager().Start(context.Background())
	if err == nil || !strings.Contains(err.Error(), "denied") {
		t.Fatalf("Start err = %v", err)
	}
}

func TestGetDownloadURLRetriesWithClientUAOnSizeLimit(t *testing.T) {
	var uas []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/1/clouddrive/file/download" {
			http.NotFound(w, r)
			return
		}
		ua := r.Header.Get("User-Agent")
		uas = append(uas, ua)
		if ua != DownloadUA {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"status":400,"code":23018,"message":"download file size limit[fid-1]"}`))
			return
		}
		_, _ = w.Write([]byte(`{"status":200,"code":0,"data":[{"fid":"fid-1","download_url":"https://dl.example/file.mkv"}]}`))
	}))
	defer srv.Close()
	client := NewClient(Config{DriveBase: srv.URL})
	got, err := client.GetDownloadURL(context.Background(), "cookie", DefaultUA, "fid-1")
	if err != nil || got != "https://dl.example/file.mkv" {
		t.Fatalf("GetDownloadURL = %q, %v", got, err)
	}
	if len(uas) != 2 || uas[0] != DefaultUA || uas[1] != DownloadUA {
		t.Fatalf("user agents = %q", uas)
	}
}

func TestGetDownloadURLDoesNotRetryOtherErrors(t *testing.T) {
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"status":400,"code":14001,"message":"bad parameter"}`))
	}))
	defer srv.Close()
	client := NewClient(Config{DriveBase: srv.URL})
	if _, err := client.GetDownloadURL(context.Background(), "cookie", DefaultUA, "fid-1"); err == nil {
		t.Fatal("expected error")
	}
	if calls != 1 {
		t.Fatalf("calls = %d, want 1", calls)
	}
}
