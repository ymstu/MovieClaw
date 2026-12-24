package httpapi

import (
	"bufio"
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/movieclaw/movieclaw/server/internal/apperr"
	"github.com/movieclaw/movieclaw/server/internal/pyjson"
)

const (
	serverAddressesNamespace = "app.server.addresses"
	learnedAddressTTLSeconds = 30 * 86400
	addressTouchPersistSecs  = 6 * 3600
	maxLearnedAddresses      = 16
	addressObserveThrottleS  = 60
	addressRecentMax         = 64
)

var lanAddressSuffixes = []string{".local", ".lan", ".home.arpa", ".internal", ".localdomain"}

type serverAddressRecord struct {
	URL      string `json:"url"`
	Kind     string `json:"kind"`
	Source   string `json:"source"`
	LastSeen *int64 `json:"last_seen"`
}

type serverAddressesSetting struct {
	Records []serverAddressRecord `json:"records"`
}

type serverAddressViewItem struct {
	URL      string  `json:"url"`
	Kind     string  `json:"kind"`
	Source   string  `json:"source"`
	LastSeen *string `json:"last_seen"`
}

type serverAddressesView struct {
	InstanceID string                  `json:"instance_id"`
	HostKey    string                  `json:"host_key"`
	Addresses  []serverAddressViewItem `json:"addresses"`
	LanSubnets []string                `json:"lan_subnets"`
}

func serverHostKind(host string) string {
	name := strings.ToLower(strings.TrimSpace(strings.Trim(host, "[]")))
	name = strings.TrimRight(name, ".")
	if name == "" {
		return "lan"
	}
	if ip := net.ParseIP(name); ip != nil {
		if ip4 := ip.To4(); ip4 != nil {
			if ip4[0] == 100 && ip4[1] >= 64 && ip4[1] <= 127 {
				return "wan"
			}
		}
		if ip.IsPrivate() || ip.IsLoopback() || ip.IsLinkLocalUnicast() || ip.IsUnspecified() {
			return "lan"
		}
		return "wan"
	}
	if !strings.Contains(name, ".") {
		return "lan"
	}
	for _, suffix := range lanAddressSuffixes {
		if strings.HasSuffix(name, suffix) {
			return "lan"
		}
	}
	return "wan"
}

func isLanIPv4Literal(host string) bool {
	ip := net.ParseIP(strings.TrimSpace(strings.Trim(host, "[]")))
	if ip == nil {
		return false
	}
	ip4 := ip.To4()
	if ip4 == nil {
		return false
	}
	if ip.IsLoopback() || ip.IsUnspecified() {
		return false
	}
	return ip.IsPrivate() || ip.IsLinkLocalUnicast()
}

func normalizeServerAddressURL(raw string) (string, *apperr.Error) {
	value := strings.TrimSpace(raw)
	u, err := url.Parse(value)
	if err != nil {
		if strings.Contains(strings.ToLower(err.Error()), "port") {
			return "", apperr.BadRequest("errors.addresses.port", nil)
		}
		return "", apperr.BadRequest("errors.addresses.scheme", nil)
	}
	scheme := strings.ToLower(u.Scheme)
	if (scheme != "http" && scheme != "https") || u.Host == "" {
		return "", apperr.BadRequest("errors.addresses.scheme", nil)
	}
	if u.User != nil {
		_, hasPassword := u.User.Password()
		if u.User.Username() != "" || hasPassword {
			return "", apperr.BadRequest("errors.addresses.credentials", nil)
		}
	}
	port := u.Port()
	if port != "" {
		n, perr := strconv.Atoi(port)
		if perr != nil || n < 0 || n > 65535 {
			return "", apperr.BadRequest("errors.addresses.port", nil)
		}
	}
	host := strings.ToLower(u.Hostname())
	if host == "" {
		return "", apperr.BadRequest("errors.addresses.scheme", nil)
	}
	if strings.Contains(host, ":") {
		host = "[" + host + "]"
	}
	defaultPort := (scheme == "http" && port == "80") || (scheme == "https" && port == "443")
	if port == "" || defaultPort {
		return scheme + "://" + host, nil
	}
	return scheme + "://" + host + ":" + port, nil
}

func serverAddressURLKind(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return "wan"
	}
	return serverHostKind(u.Hostname())
}

func (a *App) ensureAddressBookLoadedLocked(ctx context.Context) error {
	if a.addressLoaded {
		return nil
	}
	if a.addressRecords == nil {
		a.addressRecords = map[string]serverAddressRecord{}
	}
	if a.addressPersisted == nil {
		a.addressPersisted = map[string]int64{}
	}
	if a.addressRecent == nil {
		a.addressRecent = map[string]int64{}
	}
	raw, ok, err := a.Store.GetRaw(ctx, serverAddressesNamespace)
	if err != nil {
		return err
	}
	if ok && strings.TrimSpace(raw) != "" {
		var stored serverAddressesSetting
		if json.Unmarshal([]byte(raw), &stored) == nil {
			for _, rec := range stored.Records {
				if rec.URL == "" {
					continue
				}
				if _, exists := a.addressRecords[rec.URL]; exists {
					continue
				}
				if rec.Kind != "lan" && rec.Kind != "wan" {
					rec.Kind = serverAddressURLKind(rec.URL)
				}
				a.addressRecords[rec.URL] = rec
				a.addressOrder = append(a.addressOrder, rec.URL)
				if rec.LastSeen != nil {
					a.addressPersisted[rec.URL] = *rec.LastSeen
				}
			}
		}
	}
	a.addressLoaded = true
	return nil
}

func (a *App) persistAddressBookLocked(ctx context.Context) error {
	records := make([]serverAddressRecord, 0, len(a.addressRecords))
	for _, rec := range a.addressRecords {
		records = append(records, rec)
	}
	sort.Slice(records, func(i, j int) bool { return records[i].URL < records[j].URL })
	raw, err := pyjson.Spaced(serverAddressesSetting{Records: records})
	if err != nil {
		return err
	}
	if err := a.Store.SetRaw(ctx, serverAddressesNamespace, string(raw)); err != nil {
		return err
	}
	a.addressPersisted = map[string]int64{}
	for _, rec := range records {
		if rec.LastSeen != nil {
			a.addressPersisted[rec.URL] = *rec.LastSeen
		}
	}
	return nil
}

func (a *App) removeAddressOrderLocked(url string) {
	out := a.addressOrder[:0]
	for _, item := range a.addressOrder {
		if item != url {
			out = append(out, item)
		}
	}
	a.addressOrder = out
}

func (a *App) addressBookLearn(ctx context.Context, url string, now int64) error {
	a.addressMu.Lock()
	defer a.addressMu.Unlock()
	if err := a.ensureAddressBookLoadedLocked(ctx); err != nil {
		return err
	}
	if rec, exists := a.addressRecords[url]; exists {
		rec.LastSeen = &now
		a.addressRecords[url] = rec
		if persisted, ok := a.addressPersisted[url]; ok && now-persisted < addressTouchPersistSecs {
			return nil
		}
		return a.persistAddressBookLocked(ctx)
	}
	learned := 0
	for _, rec := range a.addressRecords {
		if rec.Source == "learned" {
			learned++
		}
	}
	if learned >= maxLearnedAddresses {
		var oldestURL string
		var oldestSeen int64
		first := true
		for _, u := range a.addressOrder {
			rec := a.addressRecords[u]
			if rec.Source != "learned" {
				continue
			}
			seen := int64(0)
			if rec.LastSeen != nil {
				seen = *rec.LastSeen
			}
			if first || seen < oldestSeen {
				first = false
				oldestSeen = seen
				oldestURL = u
			}
		}
		if oldestURL != "" {
			delete(a.addressRecords, oldestURL)
			a.removeAddressOrderLocked(oldestURL)
		}
	}
	a.addressRecords[url] = serverAddressRecord{
		URL:      url,
		Kind:     serverAddressURLKind(url),
		Source:   "learned",
		LastSeen: &now,
	}
	a.addressOrder = append(a.addressOrder, url)
	return a.persistAddressBookLocked(ctx)
}

func (a *App) addressBookObserve(ctx context.Context, r *http.Request) {
	host := r.Host
	if host == "" {
		return
	}
	forwardedHost := r.Header.Get("X-Forwarded-Host")
	forwardedProto := r.Header.Get("X-Forwarded-Proto")
	chosenHost := forwardedHost
	if chosenHost == "" {
		chosenHost = host
	}
	chosenProto := forwardedProto
	if chosenProto == "" {
		chosenProto = "http"
	}
	now := time.Now().Unix()
	key := chosenHost + "\x00" + chosenProto
	a.addressMu.Lock()
	if a.addressRecent == nil {
		a.addressRecent = map[string]int64{}
	}
	if seen, ok := a.addressRecent[key]; ok && now-seen < addressObserveThrottleS {
		a.addressMu.Unlock()
		return
	}
	if len(a.addressRecent) >= addressRecentMax {
		a.addressRecent = map[string]int64{}
	}
	a.addressRecent[key] = now
	a.addressMu.Unlock()

	netloc := strings.TrimSpace(strings.SplitN(chosenHost, ",", 2)[0])
	proto := strings.ToLower(strings.TrimSpace(strings.SplitN(chosenProto, ",", 2)[0]))
	if proto != "http" && proto != "https" {
		proto = "http"
	}
	normalized, aerr := normalizeServerAddressURL(proto + "://" + netloc)
	if aerr != nil {
		return
	}
	u, err := url.Parse(normalized)
	if err != nil {
		return
	}
	hostname := u.Hostname()
	if serverHostKind(hostname) == "lan" && !isLanIPv4Literal(hostname) {
		return
	}
	_ = a.addressBookLearn(ctx, normalized, now)
}

func formatAddressLastSeen(epoch *int64) *string {
	if epoch == nil {
		return nil
	}
	s := time.Unix(*epoch, 0).UTC().Format("2006-01-02T15:04:05+00:00")
	return &s
}

func (a *App) configuredServerAddresses(ctx context.Context) []string {
	var urls []string
	if raw, ok, err := a.Store.GetRaw(ctx, "app.server"); err == nil && ok {
		var obj appServerSetting
		if json.Unmarshal([]byte(raw), &obj) == nil {
			if normalized, aerr := normalizeServerAddressURL(obj.ExternalURL); aerr == nil && normalized != "" {
				urls = append(urls, normalized)
			}
		}
	}
	if compat, err := a.Store.GetJellyfinCompat(ctx); err == nil {
		if normalized, aerr := normalizeServerAddressURL(compat.PublishedServerURL); aerr == nil && normalized != "" {
			dup := false
			for _, existing := range urls {
				if existing == normalized {
					dup = true
					break
				}
			}
			if !dup {
				urls = append(urls, normalized)
			}
		}
	}
	return urls
}

func (a *App) listServerAddressesLocked(ctx context.Context) ([]serverAddressViewItem, error) {
	if err := a.ensureAddressBookLoadedLocked(ctx); err != nil {
		return nil, err
	}
	now := time.Now().Unix()
	views := map[string]serverAddressViewItem{}
	order := []string{}
	addView := func(item serverAddressViewItem) {
		if _, exists := views[item.URL]; exists {
			return
		}
		views[item.URL] = item
		order = append(order, item.URL)
	}
	for _, u := range a.addressOrder {
		rec, ok := a.addressRecords[u]
		if !ok || rec.Source != "manual" {
			continue
		}
		addView(serverAddressViewItem{
			URL: rec.URL, Kind: rec.Kind, Source: "manual", LastSeen: formatAddressLastSeen(rec.LastSeen),
		})
	}
	for _, configured := range a.configuredServerAddresses(ctx) {
		if _, exists := views[configured]; exists {
			continue
		}
		var seen *int64
		if rec, ok := a.addressRecords[configured]; ok {
			seen = rec.LastSeen
		}
		addView(serverAddressViewItem{
			URL: configured, Kind: serverAddressURLKind(configured), Source: "configured", LastSeen: formatAddressLastSeen(seen),
		})
	}
	for _, u := range a.addressOrder {
		rec, ok := a.addressRecords[u]
		if !ok || rec.Source != "learned" {
			continue
		}
		if _, exists := views[rec.URL]; exists {
			continue
		}
		if rec.LastSeen == nil || now-*rec.LastSeen > learnedAddressTTLSeconds {
			continue
		}
		addView(serverAddressViewItem{
			URL: rec.URL, Kind: rec.Kind, Source: "learned", LastSeen: formatAddressLastSeen(rec.LastSeen),
		})
	}
	out := make([]serverAddressViewItem, 0, len(order))
	for _, u := range order {
		out = append(out, views[u])
	}
	seenOf := func(v serverAddressViewItem) int64 {
		if v.LastSeen == nil {
			return 0
		}
		t, err := time.Parse("2006-01-02T15:04:05+00:00", *v.LastSeen)
		if err != nil {
			return 0
		}
		return t.Unix()
	}
	sort.SliceStable(out, func(i, j int) bool {
		li := out[i].Kind != "lan"
		lj := out[j].Kind != "lan"
		if li != lj {
			return !li
		}
		return seenOf(out[i]) > seenOf(out[j])
	})
	return out, nil
}

func serverAddressLanSubnets(addresses []serverAddressViewItem) []string {
	subnets := []string{}
	seen := map[string]bool{}
	for _, item := range addresses {
		if item.Kind != "lan" {
			continue
		}
		u, err := url.Parse(item.URL)
		if err != nil {
			continue
		}
		ip := net.ParseIP(u.Hostname())
		if ip == nil {
			continue
		}
		ip4 := ip.To4()
		if ip4 == nil || ip.IsLoopback() {
			continue
		}
		netStr := fmt.Sprintf("%d.%d.%d.0/24", ip4[0], ip4[1], ip4[2])
		if !seen[netStr] {
			seen[netStr] = true
			subnets = append(subnets, netStr)
		}
	}
	return subnets
}

func (a *App) serverAddressesView(ctx context.Context) (serverAddressesView, error) {
	a.addressMu.Lock()
	addresses, err := a.listServerAddressesLocked(ctx)
	a.addressMu.Unlock()
	if err != nil {
		return serverAddressesView{}, err
	}
	compat, err := a.Store.GetJellyfinCompat(ctx)
	if err != nil {
		return serverAddressesView{}, err
	}
	priv, err := a.Store.GetHostPrivateKey(ctx)
	if err != nil {
		return serverAddressesView{}, err
	}
	pub := priv.Public().(ed25519.PublicKey)
	return serverAddressesView{
		InstanceID: compat.ServerID,
		HostKey:    base64.RawURLEncoding.EncodeToString(pub),
		Addresses:  addresses,
		LanSubnets: serverAddressLanSubnets(addresses),
	}, nil
}

func (a *App) handleServerAddressesList(w http.ResponseWriter, r *http.Request) {
	locale := localeFrom(r)
	view, err := a.serverAddressesView(r.Context())
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	writeOK(w, view, "success")
}

func (a *App) handleServerAddressAdd(w http.ResponseWriter, r *http.Request) {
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
	rawURL, present := obj["url"]
	if !present {
		validationError(w, r, locale, []map[string]any{detail("missing", []string{"body", "url"}, "Field required", nil)})
		return
	}
	urlStr, ok := rawURL.(string)
	if !ok {
		validationError(w, r, locale, []map[string]any{detail("string_type", []string{"body", "url"}, "Input should be a valid string", rawURL)})
		return
	}
	kind := ""
	if rawKind, present := obj["kind"]; present && rawKind != nil {
		k, ok := rawKind.(string)
		if !ok || (k != "lan" && k != "wan") {
			validationError(w, r, locale, []map[string]any{detail("literal_error", []string{"body", "kind"}, "Input should be 'lan' or 'wan'", rawKind)})
			return
		}
		kind = k
	}
	normalized, aerr := normalizeServerAddressURL(urlStr)
	if aerr != nil {
		writeAppError(w, r, locale, aerr)
		return
	}
	ctx := r.Context()
	a.addressMu.Lock()
	if err := a.ensureAddressBookLoadedLocked(ctx); err != nil {
		a.addressMu.Unlock()
		writeAppError(w, r, locale, err)
		return
	}
	previous, exists := a.addressRecords[normalized]
	var lastSeen *int64
	if exists {
		lastSeen = previous.LastSeen
	}
	if kind == "" {
		kind = serverAddressURLKind(normalized)
	}
	a.addressRecords[normalized] = serverAddressRecord{
		URL: normalized, Kind: kind, Source: "manual", LastSeen: lastSeen,
	}
	if !exists {
		a.addressOrder = append(a.addressOrder, normalized)
	}
	if err := a.persistAddressBookLocked(ctx); err != nil {
		a.addressMu.Unlock()
		writeAppError(w, r, locale, err)
		return
	}
	a.addressMu.Unlock()
	view, err := a.serverAddressesView(ctx)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	writeOK(w, view, "success")
}

func (a *App) handleServerAddressRemove(w http.ResponseWriter, r *http.Request) {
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
	rawURL, present := obj["url"]
	if !present {
		validationError(w, r, locale, []map[string]any{detail("missing", []string{"body", "url"}, "Field required", nil)})
		return
	}
	urlStr, ok := rawURL.(string)
	if !ok {
		validationError(w, r, locale, []map[string]any{detail("string_type", []string{"body", "url"}, "Input should be a valid string", rawURL)})
		return
	}
	normalized, aerr := normalizeServerAddressURL(urlStr)
	if aerr != nil {
		writeAppError(w, r, locale, aerr)
		return
	}
	ctx := r.Context()
	a.addressMu.Lock()
	if err := a.ensureAddressBookLoadedLocked(ctx); err != nil {
		a.addressMu.Unlock()
		writeAppError(w, r, locale, err)
		return
	}
	if _, exists := a.addressRecords[normalized]; !exists {
		a.addressMu.Unlock()
		writeAppError(w, r, locale, apperr.NotFound("errors.serverAddresses.missing", nil))
		return
	}
	delete(a.addressRecords, normalized)
	a.removeAddressOrderLocked(normalized)
	a.addressRecent = map[string]int64{}
	if err := a.persistAddressBookLocked(ctx); err != nil {
		a.addressMu.Unlock()
		writeAppError(w, r, locale, err)
		return
	}
	a.addressMu.Unlock()
	view, err := a.serverAddressesView(ctx)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	writeOK(w, view, "success")
}

type statusCaptureWriter struct {
	http.ResponseWriter
	status int
}

func (w *statusCaptureWriter) WriteHeader(code int) {
	if w.status == 0 {
		w.status = code
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *statusCaptureWriter) Write(p []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	return w.ResponseWriter.Write(p)
}

func (w *statusCaptureWriter) Flush() {
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (w *statusCaptureWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	if h, ok := w.ResponseWriter.(http.Hijacker); ok {
		return h.Hijack()
	}
	return nil, nil, fmt.Errorf("hijacking not supported")
}

func (w *statusCaptureWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (a *App) registerNetworkAndAddressRoutes(r chi.Router) {
	r.Get("/api/v1/network/config", a.handleNetworkConfigGet)
	r.Put("/api/v1/network/config", a.handleNetworkConfigPut)
	r.Post("/api/v1/network/test", a.handleNetworkTest)
	r.Get("/api/v1/server/addresses", a.handleServerAddressesList)
	r.Post("/api/v1/server/addresses", a.handleServerAddressAdd)
	r.Post("/api/v1/server/addresses/remove", a.handleServerAddressRemove)
	r.Put("/api/v1/app/config", a.handleAppConfigPut)
	r.Put("/api/v1/app/port", a.handleAppPortPut)
	r.Post("/api/v1/app/restart", a.handleAppRestart)
}
