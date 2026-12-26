package httpapi

import (
	"context"
	"crypto/tls"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/movieclaw/movieclaw/server/internal/apperr"
)

const (
	shareProxyAccept = "image/avif,image/webp,image/apng,image/*,*/*;q=0.8"
	shareProxyUA     = "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/126.0.0.0 Safari/537.36"
)

var (
	shareProxyMaxBytes int64 = 15 * 1024 * 1024
	shareProxyResolve        = func(ctx context.Context, host string) ([]net.IP, error) {
		addrs, err := net.DefaultResolver.LookupIPAddr(ctx, host)
		if err != nil {
			return nil, err
		}
		out := make([]net.IP, 0, len(addrs))
		for _, addr := range addrs {
			out = append(out, addr.IP)
		}
		return out, nil
	}
	// OpenSSL DEFAULT cipher order: some image CDNs (Douban's EdgeOne) gate on
	// the TLS ClientHello fingerprint and answer Go's default suite order with
	// an HTML challenge page instead of the image.
	shareProxyCipherSuites = []uint16{
		tls.TLS_ECDHE_ECDSA_WITH_AES_256_GCM_SHA384,
		tls.TLS_ECDHE_RSA_WITH_AES_256_GCM_SHA384,
		tls.TLS_ECDHE_ECDSA_WITH_CHACHA20_POLY1305_SHA256,
		tls.TLS_ECDHE_RSA_WITH_CHACHA20_POLY1305_SHA256,
		tls.TLS_ECDHE_ECDSA_WITH_AES_128_GCM_SHA256,
		tls.TLS_ECDHE_RSA_WITH_AES_128_GCM_SHA256,
		tls.TLS_ECDHE_ECDSA_WITH_AES_256_CBC_SHA,
		tls.TLS_ECDHE_RSA_WITH_AES_256_CBC_SHA,
		tls.TLS_ECDHE_ECDSA_WITH_AES_128_CBC_SHA,
		tls.TLS_ECDHE_RSA_WITH_AES_128_CBC_SHA,
		tls.TLS_RSA_WITH_AES_256_GCM_SHA384,
		tls.TLS_RSA_WITH_AES_128_GCM_SHA256,
		tls.TLS_RSA_WITH_AES_256_CBC_SHA,
		tls.TLS_RSA_WITH_AES_128_CBC_SHA,
	}
	shareProxyClient = &http.Client{
		Timeout: 20 * time.Second,
		Transport: &http.Transport{
			Proxy: http.ProxyFromEnvironment,
			TLSClientConfig: &tls.Config{
				MinVersion:   tls.VersionTLS12,
				CipherSuites: shareProxyCipherSuites,
			},
		},
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	shareProxyBlockedPrefixes = []netip.Prefix{
		netip.MustParsePrefix("64:ff9b:1::/48"),
		netip.MustParsePrefix("100::/64"),
		netip.MustParsePrefix("2001::/23"),
		netip.MustParsePrefix("2001:db8::/32"),
		netip.MustParsePrefix("2002::/16"),
		netip.MustParsePrefix("3fff::/20"),
	}
	shareProxyGlobalExceptions = []netip.Prefix{
		netip.MustParsePrefix("2001:1::1/128"),
		netip.MustParsePrefix("2001:1::2/128"),
		netip.MustParsePrefix("2001:3::/32"),
		netip.MustParsePrefix("2001:4:112::/48"),
		netip.MustParsePrefix("2001:20::/28"),
		netip.MustParsePrefix("2001:30::/28"),
	}
	defaultShareProxyClient = shareProxyClient
)

// isDoubanHost reports whether host belongs to Douban (images and pages).
// Douban traffic is always direct and must never enter the egress proxy.
func isDoubanHost(host string) bool {
	h := strings.ToLower(strings.TrimSpace(host))
	return h == "doubanio.com" || strings.HasSuffix(h, ".doubanio.com") ||
		h == "douban.com" || strings.HasSuffix(h, ".douban.com")
}

func imageEgressServiceForHost(host string) string {
	if isDoubanHost(host) {
		return ""
	}
	if strings.EqualFold(host, "assets.fanart.tv") {
		return "fanart"
	}
	return "image"
}

func (a *App) imageProxyHTTPClient(ctx context.Context, host string) *http.Client {
	if shareProxyClient != defaultShareProxyClient {
		return shareProxyClient
	}
	var proxyURL *url.URL
	if service := imageEgressServiceForHost(host); service != "" {
		proxyURL = parseNetworkProxyURL(a.egressProxyURL(ctx, service, false))
	}
	return egressHTTPClientForProxy(proxyURL, 20*time.Second, false, &tls.Config{
		MinVersion:   tls.VersionTLS12,
		CipherSuites: shareProxyCipherSuites,
	})
}

func shareProxyErr(key string, params map[string]any) *apperr.Error {
	return apperr.New(http.StatusBadGateway, "UPSTREAM_ERROR", key, params)
}

func shareProxyIPGlobal(addr netip.Addr) bool {
	if !addr.IsValid() {
		return false
	}
	if addr.IsUnspecified() || addr.IsLoopback() || addr.IsMulticast() ||
		addr.IsInterfaceLocalMulticast() || addr.IsLinkLocalUnicast() ||
		addr.IsLinkLocalMulticast() || addr.IsPrivate() {
		return false
	}
	if addr.Is4() {
		b := addr.As4()
		if b[0] == 0 {
			return false
		}
		if b[0] == 100 && b[1] >= 64 && b[1] <= 127 {
			return false
		}
		if b[0] == 192 && b[1] == 0 && (b[2] == 0 || b[2] == 2) {
			return b == [4]byte{192, 0, 0, 9} || b == [4]byte{192, 0, 0, 10}
		}
		if b[0] == 198 && b[1] == 51 && b[2] == 100 {
			return false
		}
		if b[0] == 203 && b[1] == 0 && b[2] == 113 {
			return false
		}
		if b[0] >= 240 {
			return false
		}
		return true
	}
	for _, prefix := range shareProxyBlockedPrefixes {
		if prefix.Contains(addr) {
			for _, ex := range shareProxyGlobalExceptions {
				if ex.Contains(addr) {
					return true
				}
			}
			return false
		}
	}
	return addr.IsGlobalUnicast()
}

func (a *App) shareProxyValidateHost(ctx context.Context, rawURL string) (string, error) {
	u, err := url.Parse(rawURL)
	if err != nil {
		return "", apperr.BadRequest("errors.images.urlInvalid", nil)
	}
	scheme := strings.ToLower(u.Scheme)
	host := strings.ToLower(u.Hostname())
	if (scheme != "http" && scheme != "https") || host == "" {
		return "", apperr.BadRequest("errors.images.urlInvalid", nil)
	}
	if u.User != nil {
		_, hasPassword := u.User.Password()
		if u.User.Username() != "" || hasPassword {
			return "", apperr.BadRequest("errors.images.urlInvalid", nil)
		}
	}
	if p := u.Port(); p != "" {
		if (scheme == "http" && p != "80") || (scheme == "https" && p != "443") {
			return "", apperr.BadRequest("errors.images.portInvalid", nil)
		}
	}
	if net.ParseIP(host) != nil {
		return "", apperr.BadRequest("errors.images.ipForbidden", nil)
	}
	if service := imageEgressServiceForHost(host); service != "" && a.egressProxyURL(ctx, service, false) != "" {
		return host, nil
	}
	ips, err := shareProxyResolve(ctx, host)
	if err != nil || len(ips) == 0 {
		return "", shareProxyErr("errors.images.dnsFailed", map[string]any{"host": host})
	}
	for _, ip := range ips {
		addr, ok := netip.AddrFromSlice(ip)
		if !ok {
			continue
		}
		if addr.Is4In6() {
			addr = addr.Unmap()
		}
		if addr.Is4() {
			b := addr.As4()
			if b[0] == 198 && (b[1] == 18 || b[1] == 19) {
				// Clash / Surge fake-ip range; the proxy transport forwards it.
				continue
			}
		}
		if !shareProxyIPGlobal(addr) {
			return "", apperr.BadRequest("errors.images.privateAddress", nil)
		}
	}
	return host, nil
}

func shareProxyReferer(rawURL, host string) string {
	if host == "doubanio.com" || strings.HasSuffix(host, ".doubanio.com") {
		return "https://m.douban.com/"
	}
	scheme := "http"
	if u, err := url.Parse(rawURL); err == nil && u.Scheme != "" {
		scheme = strings.ToLower(u.Scheme)
	}
	return scheme + "://" + host + "/"
}

func shareIsRedirectStatus(status int) bool {
	switch status {
	case http.StatusMovedPermanently, http.StatusFound, http.StatusSeeOther,
		http.StatusTemporaryRedirect, http.StatusPermanentRedirect:
		return true
	}
	return false
}

func (a *App) shareProxyFetch(ctx context.Context, rawURL string) ([]byte, string, error) {
	current := rawURL
	for i := 0; i <= 3; i++ {
		host, err := a.shareProxyValidateHost(ctx, current)
		if err != nil {
			return nil, "", err
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, current, nil)
		if err != nil {
			return nil, "", shareProxyErr("errors.images.remoteLoadFailed", nil)
		}
		req.Header.Set("Accept", shareProxyAccept)
		req.Header.Set("User-Agent", shareProxyUA)
		req.Header.Set("Referer", shareProxyReferer(current, host))
		resp, err := a.imageProxyHTTPClient(ctx, host).Do(req)
		if err != nil {
			return nil, "", shareProxyErr("errors.images.remoteLoadFailed", nil)
		}
		if shareIsRedirectStatus(resp.StatusCode) && len(resp.Header.Values("Location")) > 0 {
			location := resp.Header.Get("Location")
			_ = resp.Body.Close()
			if location == "" {
				return nil, "", shareProxyErr("errors.images.redirectTargetMissing", nil)
			}
			base, err := url.Parse(current)
			if err != nil {
				return nil, "", shareProxyErr("errors.images.remoteLoadFailed", nil)
			}
			next, err := base.Parse(location)
			if err != nil {
				return nil, "", shareProxyErr("errors.images.remoteLoadFailed", nil)
			}
			current = next.String()
			continue
		}
		if resp.StatusCode >= 400 {
			_ = resp.Body.Close()
			return nil, "", shareProxyErr("errors.images.remoteLoadFailed", nil)
		}
		contentType := strings.ToLower(strings.SplitN(resp.Header.Get("Content-Type"), ";", 2)[0])
		if !strings.HasPrefix(contentType, "image/") {
			_ = resp.Body.Close()
			return nil, "", shareProxyErr("errors.images.contentTypeInvalid", nil)
		}
		if rawLen := strings.TrimSpace(resp.Header.Get("Content-Length")); rawLen != "" {
			if n, err := strconv.ParseInt(rawLen, 10, 64); err == nil && n > shareProxyMaxBytes {
				_ = resp.Body.Close()
				return nil, "", shareProxyErr("errors.images.proxySizeLimit", nil)
			}
		}
		data, readErr := io.ReadAll(io.LimitReader(resp.Body, shareProxyMaxBytes+1))
		_ = resp.Body.Close()
		if readErr != nil {
			return nil, "", shareProxyErr("errors.images.remoteLoadFailed", nil)
		}
		if int64(len(data)) > shareProxyMaxBytes {
			return nil, "", shareProxyErr("errors.images.proxySizeLimit", nil)
		}
		return data, contentType, nil
	}
	return nil, "", shareProxyErr("errors.images.tooManyRedirects", nil)
}
