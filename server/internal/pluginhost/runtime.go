package pluginhost

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/tetratelabs/wazero"
	"github.com/tetratelabs/wazero/api"
	"github.com/tetratelabs/wazero/experimental"
	"github.com/tetratelabs/wazero/imports/wasi_snapshot_preview1"

	"github.com/movieclaw/movieclaw/server/internal/apperr"
)

// RuntimeOptions controls sandbox resource limits.
type RuntimeOptions struct {
	MaxMemoryPages uint32
	CallTimeout    time.Duration
	EventTimeout   time.Duration
	Fuel           uint64
	MaxInstances   int
}

var errFuelExceeded = errors.New("wasm fuel exhausted")

type fuelKey struct{}

type fuelState struct {
	limit uint64
	used  atomic.Uint64
}

type fuelListenerFactory struct{}

func (f *fuelListenerFactory) NewFunctionListener(api.FunctionDefinition) experimental.FunctionListener {
	return fuelListener{}
}

type fuelListener struct{}

func (l fuelListener) Before(ctx context.Context, _ api.Module, _ api.FunctionDefinition, _ []uint64, _ experimental.StackIterator) {
	state, _ := ctx.Value(fuelKey{}).(*fuelState)
	if state != nil && state.used.Add(1) > state.limit {
		panic(errFuelExceeded)
	}
}

func (fuelListener) After(context.Context, api.Module, api.FunctionDefinition, []uint64) {}
func (fuelListener) Abort(context.Context, api.Module, api.FunctionDefinition, error)    {}

// compiledPlugin is a compiled module shared by all instances of one version.
type compiledPlugin struct {
	compiled wazero.CompiledModule
	wasm     []byte
}

type pluginRuntime struct {
	svc        *Service
	pluginID   string
	version    string
	manifest   Manifest
	approved   map[string]bool
	compiled   *compiledPlugin
	pool       chan *pluginInstance
	mu         sync.Mutex
	closed     bool
	instances  int
	ctx        context.Context
	cancelFunc context.CancelFunc
}

type pluginInstance struct {
	rt     *pluginRuntime
	mod    api.Module
	name   string
	closed atomic.Bool
	callMu sync.Mutex
}

// runtimeManager owns the shared wazero runtime and host imports.
type runtimeManager struct {
	rt       wazero.Runtime
	opts     RuntimeOptions
	svc      *Service
	mu       sync.Mutex
	modSeq   atomic.Uint64
	modules  sync.Map // module name -> *pluginInstance
	compiled map[string]*compiledPlugin
}

func newRuntimeManager(ctx context.Context, svc *Service, opts RuntimeOptions) (*runtimeManager, error) {
	cfg := wazero.NewRuntimeConfig().
		WithCloseOnContextDone(true).
		WithMemoryLimitPages(opts.MaxMemoryPages)
	listenerCtx := experimental.WithFunctionListenerFactory(ctx, &fuelListenerFactory{})
	rt := wazero.NewRuntimeWithConfig(listenerCtx, cfg)
	if _, err := wasi_snapshot_preview1.Instantiate(ctx, rt); err != nil {
		_ = rt.Close(ctx)
		return nil, fmt.Errorf("instantiate wasi: %w", err)
	}
	rm := &runtimeManager{rt: rt, opts: opts, svc: svc, compiled: map[string]*compiledPlugin{}}
	if err := rm.instantiateHostModule(ctx); err != nil {
		_ = rt.Close(ctx)
		return nil, err
	}
	return rm, nil
}

func (rm *runtimeManager) close(ctx context.Context) {
	rm.mu.Lock()
	compiled := make([]*compiledPlugin, 0, len(rm.compiled))
	for k, c := range rm.compiled {
		compiled = append(compiled, c)
		delete(rm.compiled, k)
	}
	rm.mu.Unlock()
	for _, c := range compiled {
		_ = c.compiled.Close(ctx)
	}
	_ = rm.rt.Close(ctx)
}

func (rm *runtimeManager) compile(ctx context.Context, pluginID, version string, wasm []byte) (*compiledPlugin, error) {
	key := pluginID + "@" + version
	rm.mu.Lock()
	if c, ok := rm.compiled[key]; ok {
		rm.mu.Unlock()
		return c, nil
	}
	rm.mu.Unlock()
	listenerCtx := experimental.WithFunctionListenerFactory(ctx, &fuelListenerFactory{})
	compiled, err := rm.rt.CompileModule(listenerCtx, wasm)
	if err != nil {
		return nil, apperr.BadRequest("wasmPlugins.errors.invalidPackage", map[string]any{"reason": "wasm compile failed: " + truncate(err.Error(), 200)})
	}
	c := &compiledPlugin{compiled: compiled, wasm: wasm}
	rm.mu.Lock()
	if existing, ok := rm.compiled[key]; ok {
		rm.mu.Unlock()
		_ = compiled.Close(ctx)
		return existing, nil
	}
	rm.compiled[key] = c
	rm.mu.Unlock()
	return c, nil
}

func (rm *runtimeManager) dropCompiled(ctx context.Context, pluginID, version string) {
	key := pluginID + "@" + version
	rm.mu.Lock()
	c := rm.compiled[key]
	delete(rm.compiled, key)
	rm.mu.Unlock()
	if c != nil {
		_ = c.compiled.Close(ctx)
	}
}

func (rm *runtimeManager) registerInstance(name string, inst *pluginInstance) {
	rm.modules.Store(name, inst)
}

func (rm *runtimeManager) unregisterInstance(name string) {
	rm.modules.Delete(name)
}

func (rm *runtimeManager) lookupInstance(m api.Module) *pluginInstance {
	if m == nil {
		return nil
	}
	v, ok := rm.modules.Load(m.Name())
	if !ok {
		return nil
	}
	return v.(*pluginInstance)
}

// newPluginRuntime compiles and initializes a fresh runtime for a plugin
// version. The caller owns closing it.
func (rm *runtimeManager) newPluginRuntime(ctx context.Context, pluginID, version string, manifest Manifest, approved map[string]bool) (*pluginRuntime, error) {
	rm.mu.Lock()
	c, ok := rm.compiled[pluginID+"@"+version]
	rm.mu.Unlock()
	if !ok {
		return nil, apperr.BadRequest("wasmPlugins.errors.notActive", nil)
	}
	rctx, cancel := context.WithCancel(context.Background())
	rt := &pluginRuntime{
		svc:        rm.svc,
		pluginID:   pluginID,
		version:    version,
		manifest:   manifest,
		approved:   approved,
		compiled:   c,
		pool:       make(chan *pluginInstance, rm.opts.MaxInstances),
		ctx:        rctx,
		cancelFunc: cancel,
	}
	// Validate the module exports before creating instances.
	exports := c.compiled.ExportedFunctions()
	for _, name := range requiredExports {
		if _, ok := exports[name]; !ok {
			_ = rt.Close(ctx)
			return nil, apperr.BadRequest("wasmPlugins.errors.abiMismatch", map[string]any{"export": name})
		}
	}
	inst, err := rt.createInstance(ctx)
	if err != nil {
		_ = rt.Close(ctx)
		return nil, err
	}
	configJSON, err := rm.svc.pluginConfigJSON(ctx, pluginID, manifest)
	if err != nil {
		rt.destroyInstance(ctx, inst)
		_ = rt.Close(ctx)
		return nil, err
	}
	if _, err := inst.callInit(ctx, configJSON, rm.opts.CallTimeout); err != nil {
		rt.destroyInstance(ctx, inst)
		_ = rt.Close(ctx)
		return nil, err
	}
	rt.releaseInstance(inst)
	return rt, nil
}

var requiredExports = []string{
	"mc_alloc", "mc_free", "mc_init", "mc_handle", "mc_shutdown",
	"mc_result_ptr", "mc_result_len", "mc_last_error",
}

func (rt *pluginRuntime) createInstance(ctx context.Context) (*pluginInstance, error) {
	rt.mu.Lock()
	if rt.closed {
		rt.mu.Unlock()
		return nil, apperr.Conflict("wasmPlugins.errors.notActive", nil)
	}
	if rt.instances >= rt.svc.runtime.opts.MaxInstances {
		rt.mu.Unlock()
		return nil, apperr.Conflict("wasmPlugins.errors.busy", nil)
	}
	rt.instances++
	rt.mu.Unlock()
	name := fmt.Sprintf("wasm:%s:%s:%d", rt.pluginID, rt.version, rt.svc.runtime.modSeq.Add(1))
	modCfg := wazero.NewModuleConfig().
		WithName(name).
		WithStartFunctions().
		WithStdout(io.Discard).
		WithStderr(io.Discard)
	listenerCtx := experimental.WithFunctionListenerFactory(ctx, &fuelListenerFactory{})
	mod, err := rt.svc.runtime.rt.InstantiateModule(listenerCtx, rt.compiled.compiled, modCfg)
	if err != nil {
		rt.mu.Lock()
		rt.instances--
		rt.mu.Unlock()
		return nil, apperr.BadRequest("wasmPlugins.errors.abiMismatch", map[string]any{"reason": truncate(err.Error(), 200)})
	}
	inst := &pluginInstance{rt: rt, mod: mod, name: name}
	rt.svc.runtime.registerInstance(name, inst)
	return inst, nil
}

func (rt *pluginRuntime) acquire(ctx context.Context) (*pluginInstance, error) {
	select {
	case inst := <-rt.pool:
		if inst != nil && !inst.closed.Load() {
			return inst, nil
		}
	default:
	}
	rt.mu.Lock()
	canCreate := !rt.closed && rt.instances < rt.svc.runtime.opts.MaxInstances
	rt.mu.Unlock()
	if canCreate {
		return rt.createInstance(ctx)
	}
	select {
	case inst := <-rt.pool:
		if inst != nil && !inst.closed.Load() {
			return inst, nil
		}
		return rt.createInstance(ctx)
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-rt.ctx.Done():
		return nil, apperr.Conflict("wasmPlugins.errors.notActive", nil)
	}
}

func (rt *pluginRuntime) releaseInstance(inst *pluginInstance) {
	if inst == nil {
		return
	}
	rt.mu.Lock()
	closed := rt.closed
	rt.mu.Unlock()
	if closed || inst.closed.Load() {
		rt.destroyInstance(context.Background(), inst)
		return
	}
	select {
	case rt.pool <- inst:
	default:
		rt.destroyInstance(context.Background(), inst)
	}
}

func (rt *pluginRuntime) destroyInstance(ctx context.Context, inst *pluginInstance) {
	if inst == nil {
		return
	}
	if !inst.closed.Swap(true) {
		rt.svc.runtime.unregisterInstance(inst.name)
		if inst.mod != nil {
			_ = inst.mod.Close(ctx)
		}
		rt.mu.Lock()
		if rt.instances > 0 {
			rt.instances--
		}
		rt.mu.Unlock()
	}
}

// Close shuts down all pooled instances and releases the compiled reference.
func (rt *pluginRuntime) Close(ctx context.Context) error {
	rt.mu.Lock()
	if rt.closed {
		rt.mu.Unlock()
		return nil
	}
	rt.closed = true
	if rt.cancelFunc != nil {
		rt.cancelFunc()
	}
	rt.mu.Unlock()
	var instances []*pluginInstance
	for {
		select {
		case inst := <-rt.pool:
			if inst != nil {
				instances = append(instances, inst)
			}
		default:
			goto drained
		}
	}
drained:
	for _, inst := range instances {
		rt.callShutdown(ctx, inst)
		rt.destroyInstance(ctx, inst)
	}
	return nil
}

// callWithTimeout invokes a guest function with fuel and timeout enforcement.
func (rt *pluginRuntime) callWithTimeout(ctx context.Context, inst *pluginInstance, timeout time.Duration, fn func(context.Context) error) error {
	if timeout <= 0 {
		timeout = rt.svc.runtime.opts.CallTimeout
	}
	cctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	state := &fuelState{limit: rt.svc.runtime.opts.Fuel}
	cctx = context.WithValue(cctx, fuelKey{}, state)
	var panicVal any
	err := func() (err error) {
		defer func() {
			if r := recover(); r != nil {
				panicVal = r
			}
		}()
		return fn(cctx)
	}()
	if panicVal != nil {
		if pe, ok := panicVal.(error); ok && errors.Is(pe, errFuelExceeded) {
			return apperr.BadRequest("wasmPlugins.errors.fuelExhausted", map[string]any{"limit": rt.svc.runtime.opts.Fuel})
		}
		return apperr.BadRequest("wasmPlugins.errors.handleFailed", map[string]any{"reason": fmt.Sprintf("guest panic: %v", panicVal)})
	}
	if err != nil {
		return mapRuntimeError(err)
	}
	return nil
}

func mapRuntimeError(err error) error {
	if err == nil {
		return nil
	}
	var appErr *apperr.Error
	if errors.As(err, &appErr) {
		return err
	}
	if strings.Contains(strings.ToLower(err.Error()), "wasm fuel exhausted") {
		return apperr.BadRequest("wasmPlugins.errors.fuelExhausted", nil)
	}
	if errors.Is(err, context.DeadlineExceeded) || strings.Contains(strings.ToLower(err.Error()), "context deadline exceeded") {
		return apperr.BadRequest("wasmPlugins.errors.timeout", nil)
	}
	if errors.Is(err, context.Canceled) || strings.Contains(strings.ToLower(err.Error()), "module closed") {
		return apperr.BadRequest("wasmPlugins.errors.notActive", nil)
	}
	if strings.Contains(strings.ToLower(err.Error()), "memory") || strings.Contains(strings.ToLower(err.Error()), "out of bounds") {
		return apperr.BadRequest("wasmPlugins.errors.memoryLimit", map[string]any{"reason": truncate(err.Error(), 160)})
	}
	return apperr.BadRequest("wasmPlugins.errors.handleFailed", map[string]any{"reason": truncate(err.Error(), 200)})
}

func (inst *pluginInstance) callInit(ctx context.Context, configJSON []byte, timeout time.Duration) ([]byte, error) {
	inst.callMu.Lock()
	defer inst.callMu.Unlock()
	var result []byte
	err := inst.rt.callWithTimeout(ctx, inst, timeout, func(cctx context.Context) error {
		ptr, err := inst.writeGuest(cctx, configJSON)
		if err != nil {
			return err
		}
		defer inst.freeGuest(context.Background(), ptr, uint32(len(configJSON)))
		fn := inst.mod.ExportedFunction("mc_init")
		res, err := fn.Call(cctx, uint64(ptr), uint64(len(configJSON)))
		if err != nil {
			return err
		}
		if len(res) == 0 || int32(res[0]) != 0 {
			return apperr.BadRequest("wasmPlugins.errors.initFailed", map[string]any{"reason": inst.lastError(cctx)})
		}
		return nil
	})
	return result, err
}

func (inst *pluginInstance) callHandle(ctx context.Context, payload []byte, timeout time.Duration) ([]byte, error) {
	inst.callMu.Lock()
	defer inst.callMu.Unlock()
	var result []byte
	err := inst.rt.callWithTimeout(ctx, inst, timeout, func(cctx context.Context) error {
		ptr, err := inst.writeGuest(cctx, payload)
		if err != nil {
			return err
		}
		defer inst.freeGuest(context.Background(), ptr, uint32(len(payload)))
		fn := inst.mod.ExportedFunction("mc_handle")
		res, err := fn.Call(cctx, uint64(ptr), uint64(len(payload)))
		if err != nil {
			return err
		}
		if len(res) == 0 || int32(res[0]) != 0 {
			return apperr.BadRequest("wasmPlugins.errors.handleFailed", map[string]any{"reason": inst.lastError(cctx)})
		}
		out, err := inst.readResult(cctx)
		if err != nil {
			return err
		}
		result = out
		return nil
	})
	return result, err
}

func (inst *pluginInstance) callRenderPage(ctx context.Context, pageID []byte, timeout time.Duration) ([]byte, error) {
	fn := inst.mod.ExportedFunction("mc_render_page")
	if fn == nil {
		return nil, apperr.NotFound("wasmPlugins.errors.webDenied", nil)
	}
	inst.callMu.Lock()
	defer inst.callMu.Unlock()
	var result []byte
	err := inst.rt.callWithTimeout(ctx, inst, timeout, func(cctx context.Context) error {
		ptr, err := inst.writeGuest(cctx, pageID)
		if err != nil {
			return err
		}
		defer inst.freeGuest(context.Background(), ptr, uint32(len(pageID)))
		res, err := fn.Call(cctx, uint64(ptr), uint64(len(pageID)))
		if err != nil {
			return err
		}
		if len(res) == 0 || int32(res[0]) != 0 {
			return apperr.BadRequest("wasmPlugins.errors.handleFailed", map[string]any{"reason": inst.lastError(cctx)})
		}
		out, err := inst.readResult(cctx)
		if err != nil {
			return err
		}
		result = out
		return nil
	})
	return result, err
}

func (inst *pluginInstance) writeGuest(ctx context.Context, data []byte) (uint32, error) {
	if len(data) == 0 {
		data = []byte{}
	}
	alloc := inst.mod.ExportedFunction("mc_alloc")
	res, err := alloc.Call(ctx, uint64(len(data)))
	if err != nil {
		return 0, err
	}
	if len(res) == 0 || uint32(res[0]) == 0 {
		return 0, apperr.BadRequest("wasmPlugins.errors.memoryLimit", map[string]any{"reason": "mc_alloc returned null"})
	}
	ptr := uint32(res[0])
	if !inst.mod.Memory().Write(ptr, data) {
		return 0, apperr.BadRequest("wasmPlugins.errors.memoryLimit", map[string]any{"reason": "guest memory write failed"})
	}
	return ptr, nil
}

func (inst *pluginInstance) freeGuest(ctx context.Context, ptr, size uint32) {
	fn := inst.mod.ExportedFunction("mc_free")
	if fn == nil || ptr == 0 {
		return
	}
	_, _ = fn.Call(ctx, uint64(ptr), uint64(size))
}

func (inst *pluginInstance) readResult(ctx context.Context) ([]byte, error) {
	ptrFn := inst.mod.ExportedFunction("mc_result_ptr")
	lenFn := inst.mod.ExportedFunction("mc_result_len")
	pr, err := ptrFn.Call(ctx)
	if err != nil {
		return nil, err
	}
	lr, err := lenFn.Call(ctx)
	if err != nil {
		return nil, err
	}
	if len(pr) == 0 || len(lr) == 0 {
		return nil, nil
	}
	ptr, length := uint32(pr[0]), uint32(lr[0])
	if length == 0 {
		return []byte{}, nil
	}
	if length > 4<<20 {
		return nil, apperr.BadRequest("wasmPlugins.errors.memoryLimit", map[string]any{"reason": "result too large"})
	}
	out, ok := inst.mod.Memory().Read(ptr, length)
	if !ok {
		return nil, apperr.BadRequest("wasmPlugins.errors.memoryLimit", map[string]any{"reason": "invalid result pointer"})
	}
	cp := append([]byte(nil), out...)
	inst.freeGuest(ctx, ptr, length)
	return cp, nil
}

func (inst *pluginInstance) lastError(ctx context.Context) string {
	fn := inst.mod.ExportedFunction("mc_last_error")
	if fn == nil {
		return ""
	}
	res, err := fn.Call(ctx)
	if err != nil || len(res) == 0 {
		return ""
	}
	ptr := uint32(res[0])
	if ptr == 0 {
		return ""
	}
	// mc_last_error returns a NUL-terminated UTF-8 string in guest memory.
	mem := inst.mod.Memory()
	out := make([]byte, 0, 128)
	for i := uint32(0); i < 4096; i++ {
		b, ok := mem.ReadByte(ptr + i)
		if !ok || b == 0 {
			break
		}
		out = append(out, b)
	}
	return string(out)
}

func (rt *pluginRuntime) callShutdown(ctx context.Context, inst *pluginInstance) {
	if inst == nil || inst.mod == nil {
		return
	}
	fn := inst.mod.ExportedFunction("mc_shutdown")
	if fn == nil {
		return
	}
	cctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	_, _ = fn.Call(cctx)
}

// Handle invokes mc_handle on an available instance.
func (rt *pluginRuntime) Handle(ctx context.Context, payload []byte, event bool) ([]byte, error) {
	inst, err := rt.acquire(ctx)
	if err != nil {
		return nil, err
	}
	released := false
	defer func() {
		if !released {
			rt.releaseInstance(inst)
		}
	}()
	timeout := rt.svc.runtime.opts.CallTimeout
	if event {
		timeout = rt.svc.runtime.opts.EventTimeout
	}
	out, err := inst.callHandle(ctx, payload, timeout)
	if err != nil {
		if inst.closed.Load() {
			rt.destroyInstance(context.Background(), inst)
			released = true
			return nil, err
		}
		return nil, err
	}
	rt.releaseInstance(inst)
	released = true
	return out, nil
}

// RenderPage invokes the optional mc_render_page export.
func (rt *pluginRuntime) RenderPage(ctx context.Context, pageID string) ([]byte, error) {
	inst, err := rt.acquire(ctx)
	if err != nil {
		return nil, err
	}
	defer rt.releaseInstance(inst)
	return inst.callRenderPage(ctx, []byte(pageID), rt.svc.runtime.opts.CallTimeout)
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n]
}
