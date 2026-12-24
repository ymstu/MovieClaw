package httpapi

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/movieclaw/movieclaw/server/internal/apperr"
	"github.com/movieclaw/movieclaw/server/internal/i18n"
	"github.com/movieclaw/movieclaw/server/internal/pyjson"
)

const (
	appWebPortDefault      = 3000
	appBackendPort         = 8000
	appRestartExitCode     = 42
	appFullRestartExitCode = 43
	appRestartDelayDefault = time.Second
)

var appRestartDelay = appRestartDelayDefault

type appConfigView struct {
	ExternalURL     string `json:"external_url"`
	WebPort         int    `json:"web_port"`
	WebPortSource   string `json:"web_port_source"`
	WebPortDefault  int    `json:"web_port_default"`
	WebPortReset    int    `json:"web_port_reset_target"`
	WebPortRejected *int   `json:"web_port_rejected"`
	WebPortConfig   bool   `json:"web_port_configurable"`
}

type appServerSetting struct {
	ExternalURL string `json:"external_url"`
}

func parsePortValue(raw string) (int, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" || len(raw) > 5 {
		return 0, false
	}
	for _, c := range raw {
		if c < '0' || c > '9' {
			return 0, false
		}
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n < 1 || n > 65535 {
		return 0, false
	}
	return n, true
}

func (a *App) storedExternalURL(r *http.Request) string {
	raw, ok, err := a.Store.GetRaw(r.Context(), "app.server")
	if err != nil || !ok {
		return ""
	}
	var obj appServerSetting
	if json.Unmarshal([]byte(raw), &obj) != nil {
		return ""
	}
	return obj.ExternalURL
}

func (a *App) readWebPortState() (int, string, *int) {
	port := appWebPortDefault
	source := "default"
	if raw, err := os.ReadFile(a.Cfg.WebPortFile); err == nil {
		if parsed, ok := parsePortValue(string(raw)); ok {
			port = parsed
			source = "setting"
		}
	}
	if source != "setting" {
		if envPort, ok := parsePortValue(os.Getenv("MOVIECLAW_WEB_PORT")); ok {
			port = envPort
			source = "env"
		}
	}
	var rejected *int
	if raw, err := os.ReadFile(a.Cfg.WebPortFile + ".rejected"); err == nil {
		if parsed, ok := parsePortValue(string(raw)); ok {
			v := parsed
			rejected = &v
		}
	}
	return port, source, rejected
}

func (a *App) appConfigView(r *http.Request) appConfigView {
	port, source, rejected := a.readWebPortState()
	resetTarget := appWebPortDefault
	if envPort, ok := parsePortValue(os.Getenv("MOVIECLAW_WEB_PORT")); ok {
		resetTarget = envPort
	}
	return appConfigView{
		ExternalURL:     a.storedExternalURL(r),
		WebPort:         port,
		WebPortSource:   source,
		WebPortDefault:  appWebPortDefault,
		WebPortReset:    resetTarget,
		WebPortRejected: rejected,
		WebPortConfig:   os.Getenv("MOVIECLAW_CODE_SOURCE") != "",
	}
}

func (a *App) handleAppConfig(w http.ResponseWriter, r *http.Request) {
	writeOK(w, a.appConfigView(r), "success")
}

func (a *App) handleAppConfigPut(w http.ResponseWriter, r *http.Request) {
	locale := localeFrom(r)
	body, err := readBody(r)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	obj, ok := parseJSONObject(body)
	if !ok {
		validationError(w, r, locale, []map[string]any{detail("json_invalid", []string{"body", "0"}, "JSON decode error", map[string]any{})})
		return
	}
	externalURL := ""
	if raw, present := obj["external_url"]; present {
		s, ok := raw.(string)
		if !ok {
			validationError(w, r, locale, []map[string]any{detail("string_type", []string{"body", "external_url"}, "Input should be a valid string", raw)})
			return
		}
		externalURL = s
	}
	trimmed := strings.TrimSpace(externalURL)
	if trimmed != "" {
		u, err := url.Parse(trimmed)
		if err != nil || (strings.ToLower(u.Scheme) != "http" && strings.ToLower(u.Scheme) != "https") || u.Host == "" {
			writeAppError(w, r, locale, apperr.BadRequest("errors.appConfig.externalUrlInvalid", nil))
			return
		}
	}
	saved := appServerSetting{ExternalURL: strings.TrimRight(trimmed, "/")}
	raw, err := pyjson.Spaced(saved)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	if err := a.Store.SetRaw(r.Context(), "app.server", string(raw)); err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	writeOK(w, a.appConfigView(r), "success")
}

func (a *App) scheduleAppRestart(code int) {
	restart := a.Restart
	if restart == nil {
		return
	}
	delay := appRestartDelay
	if delay <= 0 {
		restart(code)
		return
	}
	time.AfterFunc(delay, func() { restart(code) })
}

func (a *App) handleAppPortPut(w http.ResponseWriter, r *http.Request) {
	locale := localeFrom(r)
	body, err := readBody(r)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	obj, ok := parseJSONObject(body)
	if !ok {
		validationError(w, r, locale, []map[string]any{detail("json_invalid", []string{"body", "0"}, "JSON decode error", map[string]any{})})
		return
	}
	var port *int
	if raw, present := obj["port"]; present && raw != nil {
		n, ok := decodeJSONNumberInt(raw)
		if !ok {
			validationError(w, r, locale, []map[string]any{detail("int_parsing", []string{"body", "port"}, "Input should be a valid integer", raw)})
			return
		}
		v := int(n)
		port = &v
	}
	if os.Getenv("MOVIECLAW_CODE_SOURCE") == "" {
		writeAppError(w, r, locale, apperr.BadRequest("errors.appConfig.portUnsupported", nil))
		return
	}
	if port != nil && *port != 0 {
		if *port < 1 || *port > 65535 {
			writeAppError(w, r, locale, apperr.BadRequest("errors.appConfig.portRange", nil))
			return
		}
		if *port == appBackendPort {
			writeAppError(w, r, locale, apperr.BadRequest("errors.appConfig.backendPortConflict", map[string]any{"port": *port}))
			return
		}
	}
	current, _, _ := a.readWebPortState()
	path := a.Cfg.WebPortFile
	rejectedPath := path + ".rejected"
	writeErr := func(err error) {
		writeAppError(w, r, locale, apperr.BadRequest("errors.appConfig.portWriteFailed", map[string]any{"error": err.Error()}))
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		writeErr(err)
		return
	}
	if port == nil || *port == 0 {
		if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
			writeErr(err)
			return
		}
	} else {
		tmp := path + ".tmp"
		if err := os.WriteFile(tmp, []byte(fmt.Sprintf("%d\n", *port)), 0o644); err != nil {
			writeErr(err)
			return
		}
		if err := os.Rename(tmp, path); err != nil {
			_ = os.Remove(tmp)
			writeErr(err)
			return
		}
	}
	if err := os.Remove(rejectedPath); err != nil && !os.IsNotExist(err) {
		writeErr(err)
		return
	}
	view := a.appConfigView(r)
	if view.WebPort != current {
		a.scheduleAppRestart(appFullRestartExitCode)
	}
	writeOK(w, view, i18n.T(locale, "settings.network.portSaved", map[string]any{"port": view.WebPort}))
}

func (a *App) handleAppRestart(w http.ResponseWriter, r *http.Request) {
	locale := localeFrom(r)
	a.scheduleAppRestart(appRestartExitCode)
	writeOK(w, nil, i18n.T(locale, "settings.app.restarting", nil))
}
