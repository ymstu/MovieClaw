package httpapi

import (
	"errors"
	"net/http"
	"testing"

	"github.com/movieclaw/movieclaw/server/internal/procmetrics"
)

type fakeProcessResourceSampler struct {
	snapshot procmetrics.Snapshot
	err      error
}

func (f fakeProcessResourceSampler) Sample() (procmetrics.Snapshot, error) {
	return f.snapshot, f.err
}

func TestSystemResourcesPermissionsAndPayload(t *testing.T) {
	app := newAcceptanceTestApp(t)
	admin := adminCookies(t, app)
	member := memberCookies(t, app)
	app.procResources = fakeProcessResourceSampler{snapshot: procmetrics.Snapshot{
		CPUPercent:  12.5,
		MemoryBytes: 123456789,
		Cores:       4,
	}}

	if rec := doRequest(t, app, http.MethodGet, "/api/v1/system/resources", "", nil); rec.Code != http.StatusUnauthorized {
		t.Fatalf("anonymous resources status=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec := doRequest(t, app, http.MethodGet, "/api/v1/system/resources", "", nil, member...); rec.Code != http.StatusForbidden {
		t.Fatalf("member resources status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec := doRequest(t, app, http.MethodGet, "/api/v1/system/resources", "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("admin resources status=%d body=%s", rec.Code, rec.Body.String())
	}
	data := dataMap(t, rec)
	if data["cpu_percent"] != 12.5 || data["memory_bytes"] != float64(123456789) || data["cores"] != float64(4) {
		t.Fatalf("resources payload=%v", data)
	}
	if _, ok := data["memory_percent"]; ok {
		t.Fatalf("unexpected memory_percent in payload=%v", data)
	}
}

func TestSystemResourcesSamplerError(t *testing.T) {
	app := newAcceptanceTestApp(t)
	admin := adminCookies(t, app)
	app.procResources = fakeProcessResourceSampler{err: errors.New("sample failed")}
	rec := doRequest(t, app, http.MethodGet, "/api/v1/system/resources", "", nil, admin...)
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("sampler error status=%d body=%s", rec.Code, rec.Body.String())
	}
}

func TestSystemResourcesRealSampler(t *testing.T) {
	app := newAcceptanceTestApp(t)
	admin := adminCookies(t, app)
	rec := doRequest(t, app, http.MethodGet, "/api/v1/system/resources", "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("resources status=%d body=%s", rec.Code, rec.Body.String())
	}
	data := dataMap(t, rec)
	cpu, ok := data["cpu_percent"].(float64)
	if !ok || cpu < 0 || cpu > 100 {
		t.Fatalf("cpu_percent=%v", data["cpu_percent"])
	}
	memory, ok := data["memory_bytes"].(float64)
	if !ok || memory <= 0 {
		t.Fatalf("memory_bytes=%v", data["memory_bytes"])
	}
	cores, ok := data["cores"].(float64)
	if !ok || cores < 1 {
		t.Fatalf("cores=%v", data["cores"])
	}
}
