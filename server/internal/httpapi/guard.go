package httpapi

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"strings"
	"sync"

	"github.com/movieclaw/movieclaw/server/contracts"
	"github.com/movieclaw/movieclaw/server/internal/apperr"
	"github.com/movieclaw/movieclaw/server/internal/auth"
)

type principalContextKey struct{}

func principalFromContext(ctx context.Context) *auth.Principal {
	p, _ := ctx.Value(principalContextKey{}).(*auth.Principal)
	return p
}

func withPrincipal(ctx context.Context, p *auth.Principal) context.Context {
	return context.WithValue(ctx, principalContextKey{}, p)
}

func bearerToken(r *http.Request) string {
	authz := strings.TrimSpace(r.Header.Get("Authorization"))
	if len(authz) > 7 && strings.EqualFold(authz[:7], "Bearer ") {
		return strings.TrimSpace(authz[7:])
	}
	return ""
}

type pathPattern struct {
	template string
	segs     []string
}

type specPattern struct {
	method string
	pathPattern
	staticSegments int
}

type removedRoutePattern struct {
	method string
	pathPattern
}

type authGuard struct {
	once        sync.Once
	removed     []removedRoutePattern
	ops         []specPattern
	public      map[string]bool
	member      map[string]bool
	initialized bool
}

var globalGuard authGuard

func splitPath(p string) []string {
	p = strings.Trim(p, "/")
	if p == "" {
		return nil
	}
	return strings.Split(p, "/")
}

func patternSegs(template string) []string { return splitPath(template) }

func matchSegs(pattern, path []string) bool {
	if len(pattern) > 0 && pattern[len(pattern)-1] == "{path}" {
		if len(path) <= len(pattern)-1 {
			return false
		}
		for i := 0; i < len(pattern)-1; i++ {
			seg := pattern[i]
			if strings.HasPrefix(seg, "{") && strings.HasSuffix(seg, "}") {
				if path[i] == "" {
					return false
				}
				continue
			}
			if seg != path[i] {
				return false
			}
		}
		return true
	}
	if len(pattern) != len(path) {
		return false
	}
	for i, seg := range pattern {
		if strings.HasPrefix(seg, "{") && strings.HasSuffix(seg, "}") {
			if path[i] == "" {
				return false
			}
			continue
		}
		if seg != path[i] {
			return false
		}
	}
	return true
}

func matchPath(pattern []string, rawPath string) bool {
	path := splitPath(rawPath)
	return matchSegs(pattern, path)
}

func decodeAllowlist(raw string) map[string]bool {
	out := map[string]bool{}
	data, err := base64.StdEncoding.DecodeString(raw)
	if err != nil {
		return out
	}
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		method, path, ok := strings.Cut(line, " ")
		if ok {
			out[method+" "+path] = true
		}
	}
	return out
}

func (g *authGuard) init() {
	g.once.Do(func() {
		for _, r := range contracts.RemovedRoutes {
			g.removed = append(g.removed, removedRoutePattern{method: r.Method, pathPattern: pathPattern{template: r.Path, segs: patternSegs(r.Path)}})
		}
		var doc struct {
			Paths map[string]map[string]json.RawMessage `json:"paths"`
		}
		if err := json.Unmarshal(contracts.OpenAPI, &doc); err == nil {
			for path, item := range doc.Paths {
				segs := patternSegs(path)
				static := 0
				for _, s := range segs {
					if !strings.HasPrefix(s, "{") {
						static++
					}
				}
				for method := range item {
					upper := strings.ToUpper(method)
					switch upper {
					case "GET", "POST", "PUT", "PATCH", "DELETE", "HEAD", "OPTIONS":
						g.ops = append(g.ops, specPattern{
							method: upper, pathPattern: pathPattern{template: path, segs: segs},
							staticSegments: static,
						})
					}
				}
			}
		}
		g.public = decodeAllowlist(authPublicData)
		g.member = decodeAllowlist(authMemberData)
		g.initialized = true
	})
}

func (g *authGuard) isRemovedPath(method, path string) bool {
	g.init()
	for _, p := range g.removed {
		if p.method == method && matchPath(p.segs, path) {
			return true
		}
	}
	return false
}

func (g *authGuard) matchOp(method, path string) (template string, ok bool) {
	g.init()
	segs := splitPath(path)
	bestStatic := -1
	for _, op := range g.ops {
		if op.method != method {
			continue
		}
		if matchSegs(op.segs, segs) && op.staticSegments > bestStatic {
			template = op.template
			bestStatic = op.staticSegments
			ok = true
		}
	}
	return
}

func writePlainNotFound(w http.ResponseWriter) {
	writeJSON(w, http.StatusNotFound, map[string]string{"detail": "Not Found"})
}

// guardBusiness applies the global auth partition before business routing.
// It returns true when the request should continue to chi handlers.
func (a *App) guardBusiness(w http.ResponseWriter, r *http.Request) bool {
	path := r.URL.Path
	if !strings.HasPrefix(path, a.Cfg.APIV1Prefix+"/") {
		return true
	}
	g := &globalGuard
	if g.isRemovedPath(r.Method, path) {
		writePlainNotFound(w)
		return false
	}
	if strings.HasPrefix(path, "/api/v1/transcode-worker/sessions/") {
		return true
	}
	template, ok := g.matchOp(r.Method, path)
	if !ok {
		return true
	}
	key := r.Method + " " + template
	if g.public[key] {
		return true
	}
	locale := localeFrom(r)
	ctx := r.Context()
	token := requestCookie(r, auth.SessionCookieName)
	var p *auth.Principal
	var err error
	if token != "" {
		p, err = a.Auth.VerifyCookieToken(ctx, token, clientAddress(r), r.UserAgent(), true)
	} else if bearer := bearerToken(r); bearer != "" {
		p, err = a.Auth.VerifyBearerDeviceToken(ctx, bearer, clientAddress(r), r.UserAgent(), true)
		if err == nil && p.Device != nil && p.Device.Scope == "transcode" {
			err = apperr.Forbidden("errors.auth.workerScope", nil)
		}
	} else {
		p, err = a.Auth.VerifyCookieToken(ctx, "", clientAddress(r), r.UserAgent(), true)
	}
	if err != nil {
		writeAppError(w, r, locale, err)
		return false
	}
	if err := a.Auth.RecordRequestLanguage(ctx, p, locale, r.Header.Get("x-movieclaw-timezone")); err != nil {
		writeAppError(w, r, locale, err)
		return false
	}
	if !p.IsAdmin && !g.member[key] {
		writeAppError(w, r, locale, apperr.Forbidden("errors.auth.adminRequired", nil))
		return false
	}
	*r = *r.WithContext(withPrincipal(ctx, p))
	return true
}
