// Package httpapi implements the M0 compatibility probe HTTP surface.
package httpapi

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/go-chi/chi/v5"

	"github.com/amby/amby/server/contracts"
	"github.com/amby/amby/server/internal/apperr"
	"github.com/amby/amby/server/internal/auth"
	"github.com/amby/amby/server/internal/buildinfo"
	"github.com/amby/amby/server/internal/config"
	"github.com/amby/amby/server/internal/cryptox"
	"github.com/amby/amby/server/internal/db"
	"github.com/amby/amby/server/internal/events"
	"github.com/amby/amby/server/internal/i18n"
	"github.com/amby/amby/server/internal/jobs"
	"github.com/amby/amby/server/internal/library"
	"github.com/amby/amby/server/internal/pan115"
	"github.com/amby/amby/server/internal/panquark"
	"github.com/amby/amby/server/internal/pluginhost"
	"github.com/amby/amby/server/internal/pyjson"
	"github.com/amby/amby/server/internal/scheduler"
	"github.com/amby/amby/server/internal/settings"
	"github.com/amby/amby/server/internal/update"

	"github.com/amby/amby/server/internal/storageprov"
)

// App bundles the M0 dependencies.
type App struct {
	Cfg        config.Config
	DB         *db.DB
	Box        *cryptox.SecretBox
	Store      *settings.Store
	Auth       *auth.Service
	Library    *library.Service
	Events     *events.Store
	Jobs       *jobs.Store
	JobHub     *jobs.Hub
	Dispatcher *jobs.Dispatcher
	Scheduler  *scheduler.Service
	PluginHost *pluginhost.Service
	Update     *update.Service
	Pan115     *pan115.Client
	PanQuark   *panquark.Client
	// StorageProviders is the registry backing Settings → Storage accounts.
	StorageProviders *storageprov.Registry
	storageQRMu      sync.Mutex
	storageQRs       map[string]*storageQRState
	cloudURLCacheMu  sync.Mutex
	cloudURLCache    map[string]cloudDownloadURLCacheEntry
	WebDir           string
	Router           chi.Router
	// Restart is invoked when an update or rollback needs a full restart
	// (convention exit code 43). The command entrypoint wires it to graceful
	// shutdown and process exit; tests intercept it.
	Restart func(code int)

	procResources processResourceSampler

	scrapeMu      sync.Mutex
	langCache     []languageOption
	countryCache  []countryOption
	playActivity  *playbackActivity
	hwProbeMu     sync.Mutex
	hwProbeCache  []hwBackendStatus
	hwProbeCached bool

	sessionMu          sync.Mutex
	sessions           map[string]*transcodeSession
	playSessionsMu     sync.Mutex
	playSessions       map[string]string
	workers            *workerRegistry
	workerLimitsMu     sync.Mutex
	warnMu             sync.Mutex
	warnedAt           map[string]time.Time
	trickplayMu        sync.Mutex
	trickplayInFlight  map[int64]bool
	subExtractMu       sync.Mutex
	subExtractInFlight map[string]bool
	subExtractFailed   map[string]int64
	chapterMu          sync.Mutex
	chapterInFlight    map[int64]bool
	reelMu             sync.Mutex
	reelInFlight       map[int64]*reelSegmentCall
	reelComputeGate    chan struct{}
	reelFillMu         sync.Mutex
	reelFillStarted    map[bool]bool
	reelNoBackground   bool
	reelClipNoWorker   bool
	reelClipPoll       time.Duration
	clips              *reelClipManager
	storage            *storageManager
	webhookDeliveries  *webhookDeliveryStore
	pushDispatcher     *pushDispatcher
	titleSortMu        sync.Mutex
	titleSortCache     map[titleSortCacheKey]titleSortCacheEntry
	reaperStop         chan struct{}
	closeCtx           context.Context
	closeCancel        context.CancelFunc
	bgWG               sync.WaitGroup

	addressMu        sync.Mutex
	addressLoaded    bool
	addressRecords   map[string]serverAddressRecord
	addressOrder     []string
	addressPersisted map[string]int64
	addressRecent    map[string]int64
}

// New opens the database and builds the router.
func New(ctx context.Context, cfg config.Config) (*App, error) {
	if err := cfg.EnsureDataLayout(); err != nil {
		return nil, err
	}
	box, err := cryptox.OpenSecretBox(cfg.MasterKey, cfg.SecretKeyFile)
	if err != nil {
		return nil, err
	}
	codeSource := os.Getenv("AMBY_CODE_SOURCE")
	if codeSource == "" {
		codeSource = "dev"
	}
	imageRoot := os.Getenv("AMBY_APP_ROOT")
	if imageRoot == "" {
		imageRoot = "/app"
	}
	updateSvc := update.New(update.Options{
		UpdatesDir:     cfg.UpdatesDir,
		CurrentVersion: buildinfo.Version,
		CodeSource:     codeSource,
		OverlayVersion: os.Getenv("AMBY_OVERLAY_VERSION"),
		ImageRoot:      imageRoot,
		RuntimeVersion: update.ParseRuntimeVersion(os.Getenv("AMBY_RUNTIME_VERSION")),
		APIBaseURL:     cfg.UpdateAPIBaseURL,
		DownloadMirror: cfg.UpdateDownloadMirror,
		ManifestPubKey: cfg.UpdateManifestPubKey,
		Repo:           cfg.UpdateRepo,
		DBPath:         cfg.DatabasePath,
		Now:            time.Now,
	})
	if err := updateSvc.RecoverInterruptedRestore(); err != nil {
		return nil, err
	}
	database, err := db.Open(ctx, cfg.DatabasePath, cfg.DBCacheMB)
	if err != nil {
		return nil, err
	}
	store := settings.New(database, box)
	authSvc := auth.NewService(database, store)
	libSvc := library.NewService(database, authSvc, cfg.MediaDir, cfg.MetadataDir, store)
	eventStore := events.NewStore(database)
	jobStore := jobs.NewStore(database)
	libSvc.Jobs = jobStore
	libSvc.Events = eventStore
	hub := jobs.NewHub()
	dispatcher := jobs.NewDispatcher(jobStore, jobs.DefaultParallel)
	jobStore.OnChange = func() {
		hub.Notify()
		dispatcher.Wake()
	}
	schedSvc := scheduler.NewService(scheduler.NewStore(database))
	app := &App{Cfg: cfg, DB: database, Box: box, Store: store, Auth: authSvc, Library: libSvc,
		Events: eventStore, Jobs: jobStore, JobHub: hub, Dispatcher: dispatcher, Scheduler: schedSvc,
		Update: updateSvc,
		Pan115: pan115.NewClient(pan115.Config{
			WebAPIBase: cfg.Pan115WebAPIBase,
			ProAPIBase: cfg.Pan115ProAPIBase,
			MyAPIBase:  cfg.Pan115MyAPIBase,
		}),
		PanQuark: panquark.NewClient(panquark.Config{
			PanBase:   cfg.PanQuarkPanBase,
			DriveBase: cfg.PanQuarkDriveBase,
			UOPBase:   cfg.PanQuarkUOPBase,
		}),
		WebDir:        staticWebDir(),
		procResources: newProcessResourceSampler(),
		playActivity:  newPlaybackActivity(), sessions: map[string]*transcodeSession{},
		playSessions:      map[string]string{},
		trickplayInFlight: map[int64]bool{}, subExtractInFlight: map[string]bool{},
		subExtractFailed: map[string]int64{}, chapterInFlight: map[int64]bool{}, warnedAt: map[string]time.Time{},
		reelInFlight: map[int64]*reelSegmentCall{}, reelComputeGate: make(chan struct{}, 3),
		reelFillStarted:   map[bool]bool{},
		storage:           newStorageManager(),
		webhookDeliveries: newWebhookDeliveryStore(),
		reaperStop:        make(chan struct{})}
	app.clips = newReelClipManager(app)
	app.Library.TMDBClient = app.libraryTMDBClient
	app.StorageProviders = newStorageProviderRegistry(app)
	app.closeCtx, app.closeCancel = context.WithCancel(context.Background())
	updateSvc.Store = store
	updateSvc.Box = box
	updateSvc.Restart = func(code int) {
		if app.Restart != nil {
			app.Restart(code)
			return
		}
		log.Printf("update: restart requested (exit code %d)", code)
	}
	app.configureUpdateProxy()
	updateSvc.RecordBaselineVersion(ctx)
	updateSvc.PruneStaleOverlays()
	app.pushDispatcher = newPushDispatcher(app)
	app.pushDispatcher.start()
	pluginHost, err := pluginhost.New(context.Background(), pluginhost.Options{
		DB:               database,
		Box:              box,
		DataDir:          cfg.WasmDir,
		PubKey:           cfg.UpdateManifestPubKey,
		Library:          libSvc,
		DisableScheduler: !cfg.SchedulerEnabled,
	})
	if err != nil {
		app.closeCancel()
		_ = database.Close()
		return nil, err
	}
	app.PluginHost = pluginHost
	pluginHost.Start(app.closeCtx)
	app.workers = newWorkerRegistry()
	app.workers.enabled = func() bool {
		cfg, err := app.loadRemoteTranscodeConfig(context.Background())
		return err == nil && cfg.enabled && len(cfg.issueRefs()) == 0
	}
	app.registerJobHandlers()
	app.registerShareImportJobHandlers()
	app.registerCloudImportJobHandlers()
	app.registerReelClipJobHandler()
	app.registerSubscriptionJobHandlers()
	app.registerSchedulerTasks()
	dispatcher.Start(context.Background())
	if cfg.SchedulerEnabled {
		if err := schedSvc.Start(context.Background()); err != nil {
			dispatcher.Close(context.Background())
			return nil, err
		}
	} else if err := schedSvc.Store.SyncRegistry(context.Background()); err != nil {
		dispatcher.Close(context.Background())
		return nil, err
	}
	app.Router = app.routes()
	app.bgWG.Add(1)
	go app.sessionReaperLoop()
	app.bgWG.Add(1)
	go app.pinyinBackfillLoop()
	return app, nil
}

// Close releases resources.
func (a *App) Close() error {
	if a == nil || a.DB == nil {
		return nil
	}
	if a.clips != nil {
		a.clips.shutdown()
	}
	if a.Dispatcher != nil {
		a.Dispatcher.Close(context.Background())
	}
	if a.Scheduler != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		_ = a.Scheduler.Stop(ctx)
		cancel()
	}
	close(a.reaperStop)
	if a.closeCancel != nil {
		a.closeCancel()
	}
	a.stopAllSessions()
	a.bgWG.Wait()
	if a.PluginHost != nil {
		a.PluginHost.Close(context.Background())
	}
	if a.workers != nil {
		a.workers.shutdown()
	}
	return a.DB.Close()
}

type localeKey struct{}

// requestClientHeader reads the current client header, falling back to the pre-rename one.
func requestClientHeader(r *http.Request) string {
	if value := r.Header.Get("X-Amby-Client"); value != "" {
		return value
	}
	return r.Header.Get("X-MovieClaw-Client")
}

// requestTimezone reads the current header, falling back to the pre-rename client header.
func requestTimezone(r *http.Request) string {
	if tz := r.Header.Get("x-amby-timezone"); tz != "" {
		return tz
	}
	return r.Header.Get("x-movieclaw-timezone")
}

func localeFrom(r *http.Request) string {
	if v, ok := r.Context().Value(localeKey{}).(string); ok {
		return v
	}
	return "zh-Hans"
}

func (a *App) routes() chi.Router {
	r := chi.NewRouter()
	r.Use(a.middleware)
	r.NotFound(func(w http.ResponseWriter, r *http.Request) {
		if _, ok := jellyfinRest(r.URL.Path); ok && backendJellyfinPath(r.URL.Path) {
			jfEmpty(w, http.StatusNotFound)
			return
		}
		if a.serveStatic(w, r) {
			return
		}
		writeJSON(w, http.StatusNotFound, map[string]string{"detail": "Not Found"})
	})
	r.MethodNotAllowed(func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"detail": "Method Not Allowed"})
	})
	r.Get("/api/v1/health", a.handleHealth)
	r.Get("/api/v1/auth/bootstrap", a.handleBootstrapGet)
	r.Post("/api/v1/auth/bootstrap", a.handleBootstrapPost)
	r.Post("/api/v1/auth/login", a.handleLogin)
	r.Post("/api/v1/auth/logout", a.handleLogout)
	r.Get("/api/v1/auth/me", a.handleMe)
	r.Get("/api/v1/app/config", a.handleAppConfig)
	r.Get("/api/v1/app/features", a.handleAppFeatures)
	r.Get("/api/v1/members", a.handleMembersList)
	r.Get("/api/v1/members/{member_id}", a.handleMemberGet)
	r.Get("/api/v1/libraries", a.handleLibraries)
	a.registerRecycleRoutes(r)
	a.registerStrmRoutes(r)
	a.registerLibraryWriteRoutes(r)
	a.registerImportWatchRoutes(r)
	a.registerIdentificationRoutes(r)
	a.registerMetadataRoutes(r)
	a.registerSimilarRoutes(r)
	a.registerShareRoutes(r)
	a.registerCollectionRoutes(r)
	a.registerScrapeRoutes(r)
	a.registerShowcaseRoutes(r)
	a.registerM4MediaRoutes(r)
	a.registerLibraryRoutes(r)
	a.registerAccountRoutes(r)
	a.registerDeviceRoutes(r)
	a.registerMemberWriteRoutes(r)
	a.registerJobRoutes(r)
	a.registerSchedulerRoutes(r)
	a.registerSiteRoutes(r)
	a.registerDownloaderRoutes(r)
	a.registerRuleSetRoutes(r)
	a.registerSubscriptionRoutes(r)
	a.registerSearchRoutes(r)
	a.registerPushRoutes(r)
	a.registerChannelPushRoutes(r)
	a.registerWebhookRoutes(r)
	a.registerWasmPluginRoutes(r)
	a.registerNanShareRoutes(r)
	a.registerPanSouRoutes(r)
	a.registerStorageAccountRoutes(r)
	a.registerShareImportRoutes(r)
	a.registerCloudImportRoutes(r)
	a.registerUpdateRoutes(r)
	a.registerPlaybackRoutes(r)
	a.registerM4PlaybackRoutes(r)
	a.registerM4ReelsRoutes(r)
	a.registerM4DrivesRoutes(r)
	a.registerM4FSRoutes(r)
	a.registerM4StorageRoutes(r)
	a.registerAppearanceRoutes(r)
	a.registerThemeRoutes(r)
	a.registerUIPreferenceRoutes(r)
	a.registerSystemNoticeRoutes(r)
	a.registerSystemResourceRoutes(r)
	a.registerUIDiscoveryRoutes(r)
	a.registerTipsRoutes(r)
	a.registerDiscoverRoutes(r)
	r.Get("/api/v1/people/{tmdb_person_id}", a.handlePeopleShow)
	a.registerNetworkAndAddressRoutes(r)
	a.registerJellyfinRoutes(r)
	return r
}

func (a *App) middleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Security headers (only fill missing values).
		sec := map[string]string{
			"X-Content-Type-Options":  "nosniff",
			"X-Frame-Options":         "DENY",
			"Content-Security-Policy": "frame-ancestors 'none'; object-src 'none'; base-uri 'none'",
			"Referrer-Policy":         "no-referrer",
		}
		for k, v := range sec {
			if w.Header().Get(k) == "" {
				w.Header().Set(k, v)
			}
		}
		locale := negotiateRequestLocale(r)
		w.Header().Set("Content-Language", locale)
		w.Header().Set("Vary", "Accept-Language, Cookie")
		if strings.HasPrefix(r.URL.Path, a.Cfg.APIV1Prefix) {
			w.Header().Set("X-Amby-Spec-Hash", contracts.SpecHash)
			// Older clients still look for the pre-rename header.
			w.Header().Set("X-Movieclaw-Spec-Hash", contracts.SpecHash)
		}
		ctx := context.WithValue(r.Context(), localeKey{}, locale)
		r = r.WithContext(ctx)
		defer func() {
			if rec := recover(); rec != nil {
				writeAppError(w, r, locale, errors.New("panic"))
			}
		}()
		normalizeJellyfinRequest(r)
		if !a.guardBusiness(w, r) {
			return
		}
		if a.staticFrontendRequest(r) && a.serveStatic(w, r) {
			return
		}
		if !a.guardJellyfin(w, r) {
			return
		}
		cw := &statusCaptureWriter{ResponseWriter: w}
		next.ServeHTTP(cw, r)
		if cw.status == 0 || cw.status < http.StatusBadRequest {
			if p := principalFromContext(r.Context()); p != nil && p.IsAdmin {
				a.addressBookObserve(r.Context(), r)
			}
		}
	})
}

func negotiateRequestLocale(r *http.Request) string {
	if c, err := r.Cookie("mc_locale"); err == nil {
		if loc, ok := i18n.NormalizeLocale(c.Value); ok {
			return loc
		}
	}
	return i18n.Negotiate(r.Header.Get("Accept-Language"))
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	body, err := pyjson.Compact(v)
	if err != nil {
		http.Error(w, "internal server error", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(body)
}

type successEnvelope struct {
	Success bool   `json:"success"`
	Code    string `json:"code"`
	Message string `json:"message"`
	Data    any    `json:"data"`
}

type errorEnvelope struct {
	Success    bool            `json:"success"`
	Code       string          `json:"code"`
	Message    string          `json:"message"`
	Details    any             `json:"details,omitempty"`
	MessageKey *string         `json:"message_key,omitempty"`
	Params     *map[string]any `json:"params,omitempty"`
}

func writeOK(w http.ResponseWriter, data any, message string) {
	if message == "" {
		message = "success"
	}
	writeJSON(w, http.StatusOK, successEnvelope{Success: true, Code: "OK", Message: message, Data: data})
}

func writeAppError(w http.ResponseWriter, r *http.Request, locale string, err error) {
	var appErr *apperr.Error
	if !errors.As(err, &appErr) {
		appErr = &apperr.Error{Status: 500, Code: "INTERNAL_SERVER_ERROR", Message: "internal server error"}
	}
	message := appErr.Message
	var msgKey *string
	var params *map[string]any
	if appErr.MessageKey != "" {
		if appErr.Params == nil {
			appErr.Params = map[string]any{}
		}
		message = i18n.T(locale, appErr.MessageKey, resolveStoredParams(locale, appErr.Params))
		key := appErr.MessageKey
		msgKey = &key
		p := appErr.Params
		params = &p
	}
	if message == "" {
		message = "request failed"
	}
	env := errorEnvelope{
		Success:    false,
		Code:       appErr.Code,
		Message:    message,
		Details:    appErr.Details,
		MessageKey: msgKey,
		Params:     params,
	}
	writeJSON(w, appErr.Status, env)
}

func validationError(w http.ResponseWriter, r *http.Request, locale string, details []map[string]any) {
	env := errorEnvelope{
		Success: false,
		Code:    "VALIDATION_ERROR",
		Message: "request validation failed",
		Details: details,
	}
	writeJSON(w, http.StatusUnprocessableEntity, env)
}

func detail(typ string, loc []string, msg string, input any) map[string]any {
	return map[string]any{"type": typ, "location": loc, "message": msg, "input": input}
}

func readBody(r *http.Request) ([]byte, error) {
	if r.Body == nil {
		return nil, nil
	}
	defer func() { _ = r.Body.Close() }()
	return io.ReadAll(io.LimitReader(r.Body, 4<<20))
}

func clientAddress(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	host = strings.TrimSpace(host)
	ip := net.ParseIP(host)
	if ip == nil || ip.IsLoopback() || ip.IsUnspecified() {
		return ""
	}
	return host
}

var nonceRe = regexp.MustCompile(`^[A-Za-z0-9_-]{16,128}$`)

type healthResponse struct {
	Status      string  `json:"status"`
	Service     string  `json:"service"`
	Environment string  `json:"environment"`
	SpecHash    string  `json:"spec_hash"`
	Version     string  `json:"version"`
	InstanceID  *string `json:"instance_id"`
	Proof       *string `json:"proof"`
}

func (a *App) handleHealth(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	var instanceID *string
	if compat, err := a.Store.GetJellyfinCompat(ctx); err == nil && compat.ServerID != "" {
		id := compat.ServerID
		instanceID = &id
	}
	var proof *string
	nonce := r.URL.Query().Get("nonce")
	if nonce != "" && instanceID != nil && nonceRe.MatchString(nonce) {
		if priv, err := a.Store.GetHostPrivateKey(ctx); err == nil {
			sig := ed25519.Sign(priv, []byte("amby-health\n"+*instanceID+"\n"+nonce))
			encoded := base64.RawURLEncoding.EncodeToString(sig)
			proof = &encoded
		}
	}
	writeJSON(w, http.StatusOK, healthResponse{
		Status:      "ok",
		Service:     a.Cfg.AppName,
		Environment: a.Cfg.AppEnv,
		SpecHash:    contracts.SpecHash,
		Version:     buildinfo.Version,
		InstanceID:  instanceID,
		Proof:       proof,
	})
}

type sessionCapabilities struct {
	AllowSubscribe      bool `json:"allow_subscribe"`
	AllowSearch         bool `json:"allow_search"`
	AllowDirectDownload bool `json:"allow_direct_download"`
	AllowVideoDownload  bool `json:"allow_video_download"`
}

type deviceBrief struct {
	ID   string `json:"id"`
	Kind string `json:"kind"`
	Name string `json:"name"`
}

type sessionView struct {
	Username     string              `json:"username"`
	Nickname     string              `json:"nickname"`
	AvatarURL    *string             `json:"avatar_url"`
	Role         string              `json:"role"`
	Capabilities sessionCapabilities `json:"capabilities"`
	Device       *deviceBrief        `json:"device"`
}

func (a *App) avatarURL(stem string) *string {
	exts := []string{".jpg", ".png", ".webp", ".avif", ".gif"}
	for _, ext := range exts {
		path := filepath.Join(a.Cfg.MediaDir, stem+ext)
		info, err := os.Stat(path)
		if err == nil && !info.IsDir() {
			u := a.Cfg.APIV1Prefix + "/auth/avatar?v=" + strconv.FormatInt(info.ModTime().UnixNano(), 10)
			return &u
		}
	}
	return nil
}

func (a *App) adminSessionView(ctx context.Context) (sessionView, error) {
	account, err := a.Store.GetAdmin(ctx)
	if err != nil {
		return sessionView{}, err
	}
	nickname := account.Nickname
	if nickname == "" {
		nickname = account.Username
	}
	return sessionView{
		Username:  account.Username,
		Nickname:  nickname,
		AvatarURL: a.avatarURL("avatar"),
		Role:      "admin",
		Capabilities: sessionCapabilities{
			AllowSubscribe: true, AllowSearch: true, AllowDirectDownload: true, AllowVideoDownload: true,
		},
	}, nil
}

func (a *App) memberSessionView(m *auth.Member) sessionView {
	nickname := m.Nickname
	if nickname == "" {
		nickname = m.Username
	}
	stem := "avatar-member-" + strconv.FormatInt(m.ID, 10)
	return sessionView{
		Username:  m.Username,
		Nickname:  nickname,
		AvatarURL: a.avatarURL(stem),
		Role:      "member",
		Capabilities: sessionCapabilities{
			AllowSubscribe:      m.AllowSubscribe,
			AllowSearch:         m.AllowSearch,
			AllowDirectDownload: m.AllowDirectDownload,
			AllowVideoDownload:  m.AllowVideoDownload,
		},
	}
}

func (a *App) principalSessionView(ctx context.Context, p *auth.Principal) (sessionView, error) {
	var view sessionView
	var err error
	if p.Kind == "member" && p.Member != nil {
		view = a.memberSessionView(p.Member)
	} else {
		view, err = a.adminSessionView(ctx)
		if err != nil {
			return sessionView{}, err
		}
	}
	if p.Device != nil {
		view.Device = &deviceBrief{
			ID:   "ld-" + strconv.FormatInt(p.Device.ID, 10),
			Kind: p.Device.Kind,
			Name: p.Device.Name,
		}
	}
	return view, nil
}

// Cookie helpers reproduce Starlette's exact Set-Cookie formatting.

func cookieAttrs(maxAge *int, expires string, secure bool) string {
	return cookieAttrsPath(maxAge, expires, "/", secure)
}

func cookieAttrsPath(maxAge *int, expires, path string, secure bool) string {
	var parts []string
	if expires != "" {
		parts = append(parts, "expires="+expires)
	}
	parts = append(parts, "HttpOnly")
	if maxAge != nil {
		parts = append(parts, "Max-Age="+strconv.Itoa(*maxAge))
	}
	parts = append(parts, "Path="+path)
	parts = append(parts, "SameSite=lax")
	if secure {
		parts = append(parts, "Secure")
	}
	return strings.Join(parts, "; ")
}

func appendSetCookie(w http.ResponseWriter, key, value string, maxAge int, secure bool) {
	ma := maxAge
	w.Header().Add("Set-Cookie", key+"="+value+"; "+cookieAttrs(&ma, "", secure))
}

func appendSetCookiePath(w http.ResponseWriter, key, value, path string, maxAge int, secure bool) {
	ma := maxAge
	w.Header().Add("Set-Cookie", key+"="+value+"; "+cookieAttrsPath(&ma, "", path, secure))
}

func appendDeleteCookie(w http.ResponseWriter, key string) {
	// Starlette's delete_cookie emits no HttpOnly/Secure attributes.
	expires := time.Now().UTC().Format(http.TimeFormat)
	w.Header().Add("Set-Cookie", key+"=\"\"; expires="+expires+"; Max-Age=0; Path=/; SameSite=lax")
}

func (a *App) setSessionCookie(w http.ResponseWriter, token string, maxAge int) {
	appendSetCookie(w, auth.SessionCookieName, token, maxAge, a.Cfg.SessionCookieSecure)
}

func (a *App) setAccountsCookie(ctx context.Context, w http.ResponseWriter, accounts []auth.SavedAccount) error {
	if len(accounts) == 0 {
		appendDeleteCookie(w, auth.AccountsCookieName)
		return nil
	}
	value, err := a.Auth.AccountsToken(ctx, accounts)
	if err != nil {
		return err
	}
	appendSetCookie(w, auth.AccountsCookieName, value, auth.SessionTTLRememberSeconds, a.Cfg.SessionCookieSecure)
	return nil
}

func requestCookie(r *http.Request, name string) string {
	c, err := r.Cookie(name)
	if err != nil {
		return ""
	}
	return c.Value
}

func (a *App) rememberLogin(ctx context.Context, w http.ResponseWriter, r *http.Request, token string, maxAge int, p *auth.Principal) error {
	a.setSessionCookie(w, token, maxAge)
	before, err := a.Auth.ResolveSavedAccounts(ctx,
		requestCookie(r, auth.AccountsCookieName),
		requestCookie(r, auth.SessionCookieName),
		clientAddress(r), r.UserAgent())
	if err != nil {
		return err
	}
	accounts := auth.MergeSavedAccount(before, token, p)
	kept := map[string]bool{}
	for _, a := range accounts {
		kept[a.Token] = true
	}
	for _, saved := range before {
		if !kept[saved.Token] {
			if err := a.Auth.RevokeToken(ctx, saved.Token); err != nil {
				return err
			}
		}
	}
	return a.setAccountsCookie(ctx, w, accounts)
}

type loginRequest struct {
	Username string
	Password string
	Remember bool
}

func parseLoginRequest(body []byte) (loginRequest, []map[string]any) {
	var raw any
	dec := json.NewDecoder(strings.NewReader(string(body)))
	dec.UseNumber()
	if err := dec.Decode(&raw); err != nil {
		return loginRequest{}, []map[string]any{detail("json_invalid", []string{"body", "0"}, "JSON decode error", map[string]any{})}
	}
	obj, ok := raw.(map[string]any)
	if !ok {
		return loginRequest{}, []map[string]any{detail("model_attributes_type", []string{"body"}, "Input should be a valid dictionary or object to extract fields from", raw)}
	}
	var req loginRequest
	var details []map[string]any
	validateString := func(field string, minLen, maxLen int) (string, bool) {
		v, present := obj[field]
		if !present {
			details = append(details, detail("missing", []string{"body", field}, "Field required", raw))
			return "", false
		}
		s, ok := v.(string)
		if !ok {
			details = append(details, detail("string_type", []string{"body", field}, "Input should be a valid string", v))
			return "", false
		}
		n := utf8.RuneCountInString(s)
		if n < minLen {
			msg := "String should have at least 1 character"
			if minLen != 1 {
				msg = "String should have at least " + strconv.Itoa(minLen) + " characters"
			}
			details = append(details, detail("string_too_short", []string{"body", field}, msg, v))
			return "", false
		}
		if n > maxLen {
			msg := "String should have at most " + strconv.Itoa(maxLen) + " characters"
			details = append(details, detail("string_too_long", []string{"body", field}, msg, v))
			return "", false
		}
		return s, true
	}
	req.Username, _ = validateString("username", 1, 32)
	req.Password, _ = validateString("password", 1, 128)
	if v, present := obj["remember"]; present {
		b, ok := v.(bool)
		if !ok {
			details = append(details, detail("bool_type", []string{"body", "remember"}, "Input should be a valid boolean", v))
		} else {
			req.Remember = b
		}
	}
	return req, details
}

func (a *App) handleLogin(w http.ResponseWriter, r *http.Request) {
	locale := localeFrom(r)
	ctx := r.Context()
	body, err := readBody(r)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	req, details := parseLoginRequest(body)
	if len(details) > 0 {
		validationError(w, r, locale, details)
		return
	}
	admin, member, err := a.Auth.Authenticate(ctx, req.Username, req.Password)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	ttl := auth.SessionTTLSeconds
	if req.Remember {
		ttl = auth.SessionTTLRememberSeconds
	}
	var ownerID int64
	var principal *auth.Principal
	var view sessionView
	if member != nil {
		ownerID = member.ID
		principal = &auth.Principal{Kind: "member", Name: member.Username, MemberID: member.ID, Member: member}
		view = a.memberSessionView(member)
	} else {
		principal = &auth.Principal{Kind: "admin", Name: admin.Username, IsAdmin: true}
		view, err = a.adminSessionView(ctx)
		if err != nil {
			writeAppError(w, r, locale, err)
			return
		}
	}
	token, err := a.Auth.IssueWebSession(ctx, ownerID, ttl, r.UserAgent(), clientAddress(r), locale)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	if err := a.rememberLogin(ctx, w, r, token, ttl, principal); err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	writeOK(w, view, i18n.T(locale, "auth.status.signedIn", nil))
}

func (a *App) handleMe(w http.ResponseWriter, r *http.Request) {
	locale := localeFrom(r)
	ctx := r.Context()
	p, ok := a.requireLogin(w, r, locale)
	if !ok {
		return
	}
	view, err := a.principalSessionView(ctx, p)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	writeOK(w, view, "success")
}

func (a *App) requireLogin(w http.ResponseWriter, r *http.Request, locale string) (*auth.Principal, bool) {
	if p := principalFromContext(r.Context()); p != nil {
		return p, true
	}
	ctx := r.Context()
	token := requestCookie(r, auth.SessionCookieName)
	p, err := a.Auth.VerifyCookieToken(ctx, token, clientAddress(r), r.UserAgent(), true)
	if err != nil {
		writeAppError(w, r, locale, err)
		return nil, false
	}
	tz := requestTimezone(r)
	if err := a.Auth.RecordRequestLanguage(ctx, p, locale, tz); err != nil {
		writeAppError(w, r, locale, err)
		return nil, false
	}
	return p, true
}

func (a *App) handleLogout(w http.ResponseWriter, r *http.Request) {
	locale := localeFrom(r)
	ctx := r.Context()
	body, err := readBody(r)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	all := false
	trimmed := strings.TrimSpace(string(body))
	if trimmed != "" && trimmed != "null" {
		var raw any
		dec := json.NewDecoder(strings.NewReader(trimmed))
		dec.UseNumber()
		if err := dec.Decode(&raw); err != nil {
			validationError(w, r, locale, []map[string]any{detail("json_invalid", []string{"body", "0"}, "JSON decode error", map[string]any{})})
			return
		}
		obj, ok := raw.(map[string]any)
		if !ok {
			validationError(w, r, locale, []map[string]any{detail("model_attributes_type", []string{"body"}, "Input should be a valid dictionary or object to extract fields from", raw)})
			return
		}
		if v, present := obj["all"]; present {
			b, ok := v.(bool)
			if !ok {
				validationError(w, r, locale, []map[string]any{detail("bool_type", []string{"body", "all"}, "Input should be a valid boolean", v)})
				return
			}
			all = b
		}
	}
	active := requestCookie(r, auth.SessionCookieName)
	accountsCookie := requestCookie(r, auth.AccountsCookieName)
	if all {
		saved, err := a.Auth.ResolveSavedAccounts(ctx, accountsCookie, active, clientAddress(r), r.UserAgent())
		if err != nil {
			writeAppError(w, r, locale, err)
			return
		}
		for _, s := range saved {
			if err := a.Auth.RevokeToken(ctx, s.Token); err != nil {
				writeAppError(w, r, locale, err)
				return
			}
		}
		if active != "" {
			if err := a.Auth.RevokeToken(ctx, active); err != nil {
				writeAppError(w, r, locale, err)
				return
			}
		}
		appendDeleteCookie(w, auth.SessionCookieName)
		appendDeleteCookie(w, auth.AccountsCookieName)
		writeOK(w, nil, i18n.T(locale, "auth.status.allSignedOut", nil))
		return
	}
	if active != "" {
		if err := a.Auth.RevokeToken(ctx, active); err != nil {
			writeAppError(w, r, locale, err)
			return
		}
	}
	saved, err := a.Auth.ResolveSavedAccounts(ctx, accountsCookie, active, clientAddress(r), r.UserAgent())
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	var remaining []auth.SavedAccount
	for _, s := range saved {
		if s.Token != active {
			remaining = append(remaining, s)
		}
	}
	if len(remaining) == 0 {
		appendDeleteCookie(w, auth.SessionCookieName)
		appendDeleteCookie(w, auth.AccountsCookieName)
		writeOK(w, nil, i18n.T(locale, "auth.status.signedOut", nil))
		return
	}
	target := remaining[0]
	a.setSessionCookie(w, target.Token, auth.SessionTTLRememberSeconds)
	ordered := []auth.SavedAccount{target}
	for _, s := range remaining {
		if s.Token != target.Token {
			ordered = append(ordered, s)
		}
	}
	if err := a.setAccountsCookie(ctx, w, ordered); err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	view, err := a.principalSessionView(ctx, target.Principal)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	writeOK(w, view, i18n.T(locale, "auth.status.signedOutSwitched", map[string]any{"name": view.Nickname}))
}

func (a *App) handleLibraries(w http.ResponseWriter, r *http.Request) {
	locale := localeFrom(r)
	ctx := r.Context()
	p, ok := a.requireLogin(w, r, locale)
	if !ok {
		return
	}
	kind := r.URL.Query().Get("kind")
	scope := r.URL.Query().Get("scope")
	if scope == "" {
		scope = "visible"
	}
	if scope != "visible" && scope != "all" {
		validationError(w, r, locale, []map[string]any{
			detail("literal_error", []string{"query", "scope"}, "Input should be 'visible' or 'all'", scope),
		})
		return
	}
	views, err := a.Library.List(ctx, p, kind, scope)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	if views == nil {
		views = []library.View{}
	}
	writeOK(w, views, "success")
}
