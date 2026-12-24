package httpapi

import (
	"net/http"
	"os"
	"strings"
	"testing"
)

func TestAppConfigExternalURLAndRestart(t *testing.T) {
	t.Setenv("MOVIECLAW_WEB_PORT", "")
	t.Setenv("MOVIECLAW_CODE_SOURCE", "")
	app := newAcceptanceTestApp(t)
	admin := adminCookies(t, app)
	member := memberCookies(t, app)

	oldDelay := appRestartDelay
	appRestartDelay = 0
	t.Cleanup(func() { appRestartDelay = oldDelay })
	var restartCodes []int
	app.Restart = func(code int) { restartCodes = append(restartCodes, code) }

	if rec := doRequest(t, app, http.MethodGet, "/api/v1/app/config", "", nil); rec.Code != http.StatusUnauthorized {
		t.Fatalf("anonymous config status=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec := doRequest(t, app, http.MethodGet, "/api/v1/app/config", "", nil, member...); rec.Code != http.StatusForbidden {
		t.Fatalf("member config status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec := doRequest(t, app, http.MethodGet, "/api/v1/app/config", "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("config status=%d body=%s", rec.Code, rec.Body.String())
	}
	data := dataMap(t, rec)
	if data["external_url"] != "" || data["web_port"] != float64(3000) || data["web_port_source"] != "default" ||
		data["web_port_default"] != float64(3000) || data["web_port_reset_target"] != float64(3000) ||
		data["web_port_rejected"] != nil || data["web_port_configurable"] != false {
		t.Fatalf("default config=%v", data)
	}

	rec = doRequest(t, app, http.MethodPut, "/api/v1/app/config", `{"external_url":"http://192.168.1.10:3000/"}`, nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("save url status=%d body=%s", rec.Code, rec.Body.String())
	}
	if dataMap(t, rec)["external_url"] != "http://192.168.1.10:3000" {
		t.Fatalf("saved url=%v", dataMap(t, rec))
	}
	rec = doRequest(t, app, http.MethodGet, "/api/v1/app/config", "", nil, admin...)
	if dataMap(t, rec)["external_url"] != "http://192.168.1.10:3000" {
		t.Fatalf("reloaded url=%v", dataMap(t, rec))
	}

	// Legacy port field is tolerated and ignored.
	rec = doRequest(t, app, http.MethodPut, "/api/v1/app/config", `{"port":12345,"external_url":"https://media.example.org/"}`, nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("legacy port status=%d body=%s", rec.Code, rec.Body.String())
	}
	saved := dataMap(t, rec)
	if saved["external_url"] != "https://media.example.org" {
		t.Fatalf("legacy save=%v", saved)
	}
	if _, exists := saved["port"]; exists {
		t.Fatalf("legacy port leaked: %v", saved)
	}

	rec = doRequest(t, app, http.MethodPut, "/api/v1/app/config", `{"external_url":"192.168.1.10:3000"}`, nil, admin...)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("bad url status=%d body=%s", rec.Code, rec.Body.String())
	}
	if _, msg, key := errorFields(t, rec); key != "errors.appConfig.externalUrlInvalid" || !strings.Contains(msg, "http(s)") {
		t.Fatalf("bad url msg/key=%q/%q", msg, key)
	}

	rec = doRequest(t, app, http.MethodPost, "/api/v1/app/restart", "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("restart status=%d body=%s", rec.Code, rec.Body.String())
	}
	body := decodeJSON(t, rec)
	if body["data"] != nil {
		t.Fatalf("restart data=%v", body["data"])
	}
	if msg, _ := body["message"].(string); !strings.Contains(msg, "重启") {
		t.Fatalf("restart message=%q", msg)
	}
	if len(restartCodes) != 1 || restartCodes[0] != appRestartExitCode {
		t.Fatalf("restart codes=%v", restartCodes)
	}
	if rec := doRequest(t, app, http.MethodPost, "/api/v1/app/restart", "", nil, member...); rec.Code != http.StatusForbidden {
		t.Fatalf("member restart status=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec := doRequest(t, app, http.MethodPost, "/api/v1/app/restart", "", nil); rec.Code != http.StatusUnauthorized {
		t.Fatalf("anonymous restart status=%d body=%s", rec.Code, rec.Body.String())
	}
}

func TestAppPortManagedSaveClearValidationAndRestart(t *testing.T) {
	t.Setenv("MOVIECLAW_WEB_PORT", "")
	t.Setenv("MOVIECLAW_CODE_SOURCE", "")
	app := newAcceptanceTestApp(t)
	admin := adminCookies(t, app)
	portFile := app.Cfg.WebPortFile

	oldDelay := appRestartDelay
	appRestartDelay = 0
	t.Cleanup(func() { appRestartDelay = oldDelay })
	var restartCodes []int
	app.Restart = func(code int) { restartCodes = append(restartCodes, code) }

	// Unmanaged deployment rejects port changes.
	rec := doRequest(t, app, http.MethodPut, "/api/v1/app/port", `{"port":8096}`, nil, admin...)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("unmanaged port status=%d body=%s", rec.Code, rec.Body.String())
	}
	if _, msg, key := errorFields(t, rec); key != "errors.appConfig.portUnsupported" || !strings.Contains(msg, "不支持应用内修改端口") {
		t.Fatalf("unmanaged msg/key=%q/%q", msg, key)
	}
	if len(restartCodes) != 0 {
		t.Fatalf("unmanaged restart codes=%v", restartCodes)
	}
	if _, err := os.Stat(portFile); !os.IsNotExist(err) {
		t.Fatalf("port file unexpectedly exists: %v", err)
	}

	t.Setenv("MOVIECLAW_CODE_SOURCE", "baseline")
	rec = doRequest(t, app, http.MethodGet, "/api/v1/app/config", "", nil, admin...)
	if dataMap(t, rec)["web_port_configurable"] != true {
		t.Fatalf("configurable flag=%v", dataMap(t, rec))
	}

	// Reserved and out-of-range ports.
	for _, tc := range []struct {
		body string
		key  string
	}{
		{`{"port":8000}`, "errors.appConfig.backendPortConflict"},
		{`{"port":-1}`, "errors.appConfig.portRange"},
		{`{"port":65536}`, "errors.appConfig.portRange"},
		{`{"port":999999}`, "errors.appConfig.portRange"},
	} {
		rec = doRequest(t, app, http.MethodPut, "/api/v1/app/port", tc.body, nil, admin...)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("bad port %s status=%d body=%s", tc.body, rec.Code, rec.Body.String())
		}
		if _, _, key := errorFields(t, rec); key != tc.key {
			t.Fatalf("bad port %s key=%q", tc.body, key)
		}
	}
	if len(restartCodes) != 0 {
		t.Fatalf("bad port restarts=%v", restartCodes)
	}

	// Saving a new port writes the file and schedules a full restart.
	rec = doRequest(t, app, http.MethodPut, "/api/v1/app/port", `{"port":8096}`, nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("save port status=%d body=%s", rec.Code, rec.Body.String())
	}
	saved := dataMap(t, rec)
	if saved["web_port"] != float64(8096) || saved["web_port_source"] != "setting" {
		t.Fatalf("saved port=%v", saved)
	}
	if msg, _ := decodeJSON(t, rec)["message"].(string); !strings.Contains(msg, "8096") {
		t.Fatalf("saved port message=%q", msg)
	}
	raw, err := os.ReadFile(portFile)
	if err != nil || string(raw) != "8096\n" {
		t.Fatalf("port file=%q err=%v", string(raw), err)
	}
	if len(restartCodes) != 1 || restartCodes[0] != appFullRestartExitCode {
		t.Fatalf("save port restarts=%v", restartCodes)
	}

	// Clearing restores the default and restarts again.
	restartCodes = nil
	rec = doRequest(t, app, http.MethodPut, "/api/v1/app/port", `{"port":null}`, nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("clear port status=%d body=%s", rec.Code, rec.Body.String())
	}
	cleared := dataMap(t, rec)
	if cleared["web_port"] != float64(3000) || cleared["web_port_source"] != "default" {
		t.Fatalf("cleared port=%v", cleared)
	}
	if _, err := os.Stat(portFile); !os.IsNotExist(err) {
		t.Fatalf("port file still exists: %v", err)
	}
	if len(restartCodes) != 1 || restartCodes[0] != appFullRestartExitCode {
		t.Fatalf("clear port restarts=%v", restartCodes)
	}

	// Saving the effective env port does not restart.
	t.Setenv("MOVIECLAW_WEB_PORT", "8096")
	restartCodes = nil
	rec = doRequest(t, app, http.MethodPut, "/api/v1/app/port", `{"port":8096}`, nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("same env port status=%d body=%s", rec.Code, rec.Body.String())
	}
	if len(restartCodes) != 0 {
		t.Fatalf("same env port restarts=%v", restartCodes)
	}
	if err := os.Remove(portFile); err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}

	// Rejected file is surfaced and cleared on the next save.
	rejected := portFile + ".rejected"
	if err := os.WriteFile(rejected, []byte("8096\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	rec = doRequest(t, app, http.MethodGet, "/api/v1/app/config", "", nil, admin...)
	if dataMap(t, rec)["web_port_rejected"] != float64(8096) {
		t.Fatalf("rejected not surfaced: %v", dataMap(t, rec))
	}
	restartCodes = nil
	rec = doRequest(t, app, http.MethodPut, "/api/v1/app/port", `{"port":9000}`, nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("save after rejected status=%d body=%s", rec.Code, rec.Body.String())
	}
	if _, err := os.Stat(rejected); !os.IsNotExist(err) {
		t.Fatalf("rejected file still exists: %v", err)
	}
	rec = doRequest(t, app, http.MethodGet, "/api/v1/app/config", "", nil, admin...)
	if dataMap(t, rec)["web_port_rejected"] != nil {
		t.Fatalf("rejected not cleared: %v", dataMap(t, rec))
	}
	if len(restartCodes) != 1 || restartCodes[0] != appFullRestartExitCode {
		t.Fatalf("save after rejected restarts=%v", restartCodes)
	}

	// Reset target respects MOVIECLAW_WEB_PORT.
	if err := os.Remove(portFile); err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	t.Setenv("MOVIECLAW_WEB_PORT", "18880")
	restartCodes = nil
	rec = doRequest(t, app, http.MethodGet, "/api/v1/app/config", "", nil, admin...)
	initial := dataMap(t, rec)
	if initial["web_port_default"] != float64(3000) || initial["web_port_reset_target"] != float64(18880) ||
		initial["web_port"] != float64(18880) || initial["web_port_source"] != "env" {
		t.Fatalf("env config=%v", initial)
	}
	rec = doRequest(t, app, http.MethodPut, "/api/v1/app/port", `{"port":18881}`, nil, admin...)
	if rec.Code != http.StatusOK || dataMap(t, rec)["web_port"] != float64(18881) || dataMap(t, rec)["web_port_reset_target"] != float64(18880) {
		t.Fatalf("env save status=%d data=%v", rec.Code, dataMap(t, rec))
	}
	rec = doRequest(t, app, http.MethodPut, "/api/v1/app/port", `{"port":null}`, nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("env restore status=%d body=%s", rec.Code, rec.Body.String())
	}
	restored := dataMap(t, rec)
	if restored["web_port"] != float64(18880) || restored["web_port_source"] != "env" {
		t.Fatalf("env restored=%v", restored)
	}
	if len(restartCodes) != 2 || restartCodes[0] != appFullRestartExitCode || restartCodes[1] != appFullRestartExitCode {
		t.Fatalf("env restarts=%v", restartCodes)
	}

	// Member cannot change the port.
	if rec := doRequest(t, app, http.MethodPut, "/api/v1/app/port", `{"port":9000}`, nil, memberCookies(t, app)...); rec.Code != http.StatusForbidden {
		t.Fatalf("member port status=%d body=%s", rec.Code, rec.Body.String())
	}
}
