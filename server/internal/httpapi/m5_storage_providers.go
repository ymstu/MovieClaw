package httpapi

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"sync"

	"github.com/movieclaw/movieclaw/server/internal/apperr"
	"github.com/movieclaw/movieclaw/server/internal/pan115"
	"github.com/movieclaw/movieclaw/server/internal/panquark"
	"github.com/movieclaw/movieclaw/server/internal/storageprov"
)

// newStorageProviderRegistry is the single registration point for cloud
// storage integrations. Add a new netdisk by implementing storageprov.Provider
// and registering it here; the account CRUD and Settings UI are provider-neutral.
func newStorageProviderRegistry(app *App) *storageprov.Registry {
	registry := storageprov.NewRegistry()
	registry.Register(&storage115Provider{app: app})
	registry.Register(&storageQuarkProvider{app: app})
	return registry
}

func (a *App) storageProviderRegistry() *storageprov.Registry {
	if a.StorageProviders != nil {
		return a.StorageProviders
	}
	return newStorageProviderRegistry(a)
}

func storageProviderAppError(err error) *apperr.Error {
	var se *storageprov.Error
	if errors.As(err, &se) {
		switch se.Kind {
		case storageprov.KindInvalidCredentials:
			return apperr.BadRequest("errors.storage.credentialInvalid", map[string]any{"reason": se.Message})
		case storageprov.KindRiskControl:
			return apperr.New(http.StatusTooManyRequests, "RISK_CONTROL", "errors.storage.riskControl", map[string]any{"reason": se.Message})
		case storageprov.KindShareInvalid:
			return apperr.New(http.StatusBadRequest, "SHARE_INVALID", "errors.storage.shareInvalid", map[string]any{"reason": se.Message})
		default:
			return apperr.New(http.StatusBadGateway, "STORAGE_UPSTREAM_ERROR", "errors.storage.upstream", map[string]any{"reason": se.Message})
		}
	}
	return apperr.New(http.StatusBadGateway, "STORAGE_UPSTREAM_ERROR", "errors.storage.upstream", map[string]any{"reason": err.Error()})
}

func storageProvErrorFromPan115(err error) error {
	var pe *pan115.Error
	if errors.As(err, &pe) {
		kind := storageprov.KindUpstream
		switch pe.Kind {
		case pan115.KindAuth, pan115.KindParse:
			kind = storageprov.KindInvalidCredentials
		case pan115.KindRiskControl:
			kind = storageprov.KindRiskControl
		case pan115.KindShareInvalid:
			kind = storageprov.KindShareInvalid
		}
		return &storageprov.Error{Kind: kind, Message: pe.Message}
	}
	return &storageprov.Error{Kind: storageprov.KindUpstream, Message: err.Error()}
}

// storage115Provider adapts the built-in 115 client to the provider contract.
type storage115Provider struct{ app *App }

func (p *storage115Provider) Descriptor() storageprov.Descriptor {
	return storageprov.Descriptor{
		ID:   "115",
		Name: "115",
		Help: "115 网盘通过浏览器 Cookie 读取分享直链",
		Fields: []storageprov.Field{{
			Key:         "cookie",
			Label:       "Cookie",
			Type:        "textarea",
			Placeholder: "UID=...; CID=...; SEID=...; KID=...",
			Hint:        "在已登录 115 的浏览器中复制请求头里的 Cookie，需包含 UID、CID、SEID、KID。",
			Required:    true,
			Secret:      true,
		}},
	}
}

func (p *storage115Provider) Normalize(credentials map[string]string) (map[string]string, error) {
	normalized, err := pan115.ParseCookie(strings.TrimSpace(credentials["cookie"]))
	if err != nil {
		return nil, &storageprov.Error{Kind: storageprov.KindInvalidCredentials, Message: err.Error()}
	}
	return map[string]string{"cookie": normalized}, nil
}

func (p *storage115Provider) Validate(ctx context.Context, credentials map[string]string, userAgent string) (storageprov.AccountInfo, error) {
	if p.app == nil || p.app.Pan115 == nil {
		return storageprov.AccountInfo{}, &storageprov.Error{Kind: storageprov.KindUpstream, Message: "client not configured"}
	}
	info, err := p.app.Pan115.ValidateCookie(ctx, credentials["cookie"], userAgent)
	if err != nil {
		return storageprov.AccountInfo{}, storageProvErrorFromPan115(err)
	}
	return storageprov.AccountInfo{UserID: info.UserID, UserName: info.UserName}, nil
}

func storageProvErrorFromPanQuark(err error) error {
	if errors.Is(err, panquark.ErrQRTooManySessions) {
		return &storageprov.Error{Kind: storageprov.KindRiskControl, Message: "扫码登录请求过多，请稍后再试"}
	}
	var pe *panquark.Error
	if errors.As(err, &pe) {
		kind := storageprov.KindUpstream
		switch pe.Kind {
		case panquark.KindAuth, panquark.KindParse:
			kind = storageprov.KindInvalidCredentials
		case panquark.KindRiskControl:
			kind = storageprov.KindRiskControl
		}
		return &storageprov.Error{Kind: kind, Message: pe.Message}
	}
	return &storageprov.Error{Kind: storageprov.KindUpstream, Message: err.Error()}
}

// storageQuarkProvider adapts the built-in Quark client to the provider contract.
type storageQuarkProvider struct {
	app *App

	mu       sync.Mutex
	qrClient *panquark.Client
	qr       *panquark.QRManager
}

func (p *storageQuarkProvider) Descriptor() storageprov.Descriptor {
	return storageprov.Descriptor{
		ID:      "quark",
		Name:    "夸克网盘",
		Help:    "夸克网盘支持扫码登录，也可以粘贴浏览器 Cookie；用于读取夸克分享直链",
		QRLogin: true,
		Fields: []storageprov.Field{{
			Key:         "cookie",
			Label:       "Cookie",
			Type:        "textarea",
			Placeholder: "__pus=...; __puus=...; __uid=...",
			Hint:        "在已登录夸克网页版的浏览器中复制请求头里的 Cookie，需包含 __pus 和 __puus。",
			Required:    true,
			Secret:      true,
		}},
	}
}

func (p *storageQuarkProvider) Normalize(credentials map[string]string) (map[string]string, error) {
	normalized, err := panquark.NormalizeCookie(strings.TrimSpace(credentials["cookie"]))
	if err != nil {
		return nil, &storageprov.Error{Kind: storageprov.KindInvalidCredentials, Message: err.Error()}
	}
	return map[string]string{"cookie": normalized}, nil
}

func (p *storageQuarkProvider) Validate(ctx context.Context, credentials map[string]string, userAgent string) (storageprov.AccountInfo, error) {
	if p.app == nil || p.app.PanQuark == nil {
		return storageprov.AccountInfo{}, &storageprov.Error{Kind: storageprov.KindUpstream, Message: "client not configured"}
	}
	info, err := p.app.PanQuark.ValidateCookie(ctx, credentials["cookie"], userAgent)
	if err != nil {
		return storageprov.AccountInfo{}, storageProvErrorFromPanQuark(err)
	}
	return storageprov.AccountInfo{UserID: info.UserID, UserName: info.UserName}, nil
}

func (p *storageQuarkProvider) qrManager() (*panquark.QRManager, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.app == nil || p.app.PanQuark == nil {
		return nil, &storageprov.Error{Kind: storageprov.KindUpstream, Message: "client not configured"}
	}
	if p.qr == nil || p.qrClient != p.app.PanQuark {
		p.qrClient = p.app.PanQuark
		p.qr = p.app.PanQuark.NewQRManager()
	}
	return p.qr, nil
}

func (p *storageQuarkProvider) StartQRLogin(ctx context.Context) (storageprov.QRStart, error) {
	mgr, err := p.qrManager()
	if err != nil {
		return storageprov.QRStart{}, err
	}
	start, err := mgr.Start(ctx)
	if err != nil {
		return storageprov.QRStart{}, storageProvErrorFromPanQuark(err)
	}
	return storageprov.QRStart{ID: start.ID, Image: start.Image, ExpiresIn: start.ExpiresIn}, nil
}

func (p *storageQuarkProvider) PollQRLogin(ctx context.Context, loginID string) (storageprov.QRPoll, error) {
	mgr, err := p.qrManager()
	if err != nil {
		return storageprov.QRPoll{}, err
	}
	res, err := mgr.Poll(ctx, loginID)
	if err != nil {
		return storageprov.QRPoll{}, storageProvErrorFromPanQuark(err)
	}
	out := storageprov.QRPoll{Status: res.Status, Message: res.Message}
	if res.Status == "confirmed" && res.Cookie != "" {
		out.Credentials = map[string]string{"cookie": res.Cookie}
	}
	return out, nil
}

func (p *storageQuarkProvider) CancelQRLogin(loginID string) {
	mgr, err := p.qrManager()
	if err != nil {
		return
	}
	mgr.Cancel(loginID)
}
