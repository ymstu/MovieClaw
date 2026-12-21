package httpapi

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func BenchmarkM1StreamRange64K(b *testing.B) {
	app := newBenchAcceptanceApp(b)
	cookies := benchLogin(b, app)
	dir := b.TempDir()
	content := make([]byte, 1024*1024)
	path := filepath.Join(dir, "Some.Movie.2020.1080p.mkv")
	if err := os.WriteFile(path, content, 0o644); err != nil {
		b.Fatal(err)
	}
	if _, err := app.DB.SQL.Exec("UPDATE library_file SET file_path = ?, size_bytes = ? WHERE id = 1", path, len(content)); err != nil {
		b.Fatal(err)
	}
	raw, err := json.Marshal(map[string]any{"media_item_id": 1, "file_id": 1})
	if err != nil {
		b.Fatal(err)
	}
	linkRec := benchRequest(app, http.MethodPost, "/api/v1/playback/external-link", string(raw), cookies)
	if linkRec.Code != http.StatusOK {
		b.Fatalf("external-link status=%d body=%s", linkRec.Code, linkRec.Body.String())
	}
	var linkBody struct {
		Data struct {
			StreamURL string `json:"stream_url"`
		} `json:"data"`
	}
	if err := json.Unmarshal(linkRec.Body.Bytes(), &linkBody); err != nil {
		b.Fatal(err)
	}
	_, token, ok := strings.Cut(linkBody.Data.StreamURL, "token=")
	if !ok {
		b.Fatal("no token in stream_url")
	}
	target := "/api/v1/playback/files/1/stream?token=" + token
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, target, nil)
		req.Header.Set("Range", "bytes=0-65535")
		app.Router.ServeHTTP(rec, req)
		if rec.Code != http.StatusPartialContent || rec.Body.Len() != 65536 {
			b.Fatalf("stream status=%d len=%d", rec.Code, rec.Body.Len())
		}
	}
}
