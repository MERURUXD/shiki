// Package plugin runs source plugins: WebAssembly modules built with the
// sdk module, executed on wazero with no access to the outside except the
// host functions defined here.
package plugin

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"math"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"os"
	"path/filepath"
	goruntime "runtime"
	"runtime/debug"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/MERURUXD/shiki/internal/fsutil"
	"github.com/MERURUXD/shiki/internal/netproxy"
	"github.com/tetratelabs/wazero"
	"github.com/tetratelabs/wazero/api"
	"github.com/tetratelabs/wazero/experimental"
	"github.com/tetratelabs/wazero/imports/wasi_snapshot_preview1"
)

type Config struct {
	// CacheDir holds compiled modules across restarts; empty keeps them in
	// memory only.
	CacheDir string
	// SharedCache disables cache index tracking and PruneCache so multiple
	// runtimes (such as tests) may share CacheDir without evicting each
	// other's compiled modules.
	SharedCache bool
	Log         *slog.Logger
	// CallTimeout bounds one plugin call including its HTTP requests.
	CallTimeout time.Duration
	// CompileTimeout bounds how long callers wait for a module to compile.
	// wazero cannot stop all of compiling (decoding, validation and the
	// functions already in progress run on), so a crafted module may keep
	// compiling past it in the background; maxModuleSize where plugins are
	// installed bounds that work.
	CompileTimeout time.Duration
	// IdleTimeout is how long an unused instance, and then an unused
	// compiled module, is kept.
	IdleTimeout time.Duration
	// MaxInstances bounds concurrent calls into one plugin.
	MaxInstances int
	// MemoryLimit bounds one instance's linear memory, in bytes.
	MemoryLimit int
	// Transport carries plugin HTTP requests. Nil means the guarded
	// transport, which refuses non-public addresses. Only tests set it, to
	// reach local fakes; nothing user-configurable may.
	Transport http.RoundTripper
	// Proxy is what the guarded transport sends requests through.
	Proxy *netproxy.Proxy
}

const (
	defaultRateLimit = 5 // requests per second per source
	maxGuestRequest  = 4 << 20
	maxGuestReply    = 64 << 20
	maxResponseBody  = 8 << 20
	maxLogLine       = 2 << 10
	// compileWorkers compiles a module in parallel; with maxCompiles it
	// bounds the CPU compiling takes.
	compileWorkers = 2
	// maxCompiles bounds the modules compiling at once across plugins.
	maxCompiles = 2
	// instantiateTimeout bounds a module's start functions.
	instantiateTimeout = 30 * time.Second
)

type sharedCacheKey struct {
	dir string
	sha string
}

type sharedCacheEntry struct {
	warmed atomic.Bool
	mu     sync.Mutex
}

// sharedCacheEntries ensures only the first (cold) compile for a given
// (CacheDir, wasmSHA) writes to wazero's file cache at a time—avoiding
// duplicate cold compiles and concurrent os.Rename collisions on Windows—
// while subsequent cache hits run lock-free in parallel.
var sharedCacheEntries sync.Map // sharedCacheKey -> *sharedCacheEntry

func compileWithSharedCache(dir, sha string, compile func() (wazero.CompiledModule, error)) (wazero.CompiledModule, error) {
	if dir == "" || sha == "" {
		return compile()
	}
	v, _ := sharedCacheEntries.LoadOrStore(sharedCacheKey{dir: dir, sha: sha}, &sharedCacheEntry{})
	e := v.(*sharedCacheEntry)
	if e.warmed.Load() {
		return compile()
	}
	e.mu.Lock()
	if !e.warmed.Load() {
		c, err := compile()
		if err == nil {
			e.warmed.Store(true)
		}
		e.mu.Unlock()
		return c, err
	}
	e.mu.Unlock()
	return compile()
}

// wazeroVersionOnce serializes the first wazero.NewCompilationCacheWithDir
// call because wazero's internal GetWazeroVersion caches its result in an
// unsynchronized package variable on first call.
var (
	wazeroCacheInitMu sync.Mutex
	wazeroCacheInited atomic.Bool
)

func openCompilationCache(absDir string) (wazero.CompilationCache, error) {
	if wazeroCacheInited.Load() {
		return wazero.NewCompilationCacheWithDir(absDir)
	}
	wazeroCacheInitMu.Lock()
	defer wazeroCacheInitMu.Unlock()
	cache, err := wazero.NewCompilationCacheWithDir(absDir)
	if err == nil {
		wazeroCacheInited.Store(true)
	}
	return cache, err
}

// compileModule is a seam for tests that hold a compile in progress.
var compileModule = func(ctx context.Context, rt wazero.Runtime, wasm []byte) (wazero.CompiledModule, error) {
	return rt.CompileModule(ctx, wasm)
}

// closeWait bounds how long Close waits for compiles it stopped to return.
// wazero stops a compile between functions, within milliseconds, but not
// while it decodes and validates a module or compiles one function, which
// a crafted module can stretch out. Tests change it.
var closeWait = 5 * time.Second

// maxManifestReply caps a plugin's manifest, icon included. The manifest
// is stored and parsed again whenever sources are listed, so it is held
// far below other replies. Tests lower it.
var maxManifestReply uint32 = 1 << 20

// ErrClosed is returned by calls into a plugin or runtime that was closed.
var ErrClosed = errors.New("plugin: closed")

// ErrUnsupported matches an Error whose source does not offer the call.
var ErrUnsupported = errors.New("plugin: unsupported")

// ErrTimeout matches an Error whose call ran out of time, or failed when the
// last request it made to its site did.
var ErrTimeout = errors.New("plugin: timed out")

// Error is a failed plugin call: one the plugin reported (codes
// unsupported, http, failed, panic), or one the host saw (timeout, crashed,
// bad_reply). Message is safe to show: URLs in it keep no query, fragment
// or user info. Err holds the host-side cause.
type Error struct {
	Plugin  string
	Code    string
	Message string
	Err     error
	// siteTimeout is set when the site did not answer the call's last
	// request in time. The guest sees only an error text and may reword
	// it, so the host keeps track itself.
	siteTimeout bool
}

func (e *Error) Error() string {
	if e.Plugin == "" {
		return fmt.Sprintf("plugin: %s", e.Message)
	}
	return fmt.Sprintf("plugin %s: %s", e.Plugin, e.Message)
}

func (e *Error) Unwrap() error { return e.Err }

func (e *Error) Is(target error) bool {
	switch target {
	case ErrUnsupported:
		return e.Code == "unsupported"
	case ErrTimeout:
		return e.Code == "timeout" || e.siteTimeout
	}
	return false
}

type Runtime struct {
	cfg                Config
	log                *slog.Logger
	rt                 wazero.Runtime
	cache              wazero.CompilationCache
	cacheDir           string
	cacheSubdir        string
	sharedCacheDir     string
	cacheMu            sync.Mutex
	cacheKeys          map[string][]string
	cacheCompiling     int
	pendingPrune       bool
	pendingPruneActive map[string]struct{}
	pendingPruneKeep   map[string]struct{}
	transport          http.RoundTripper
	guard              netGuard

	mu      sync.Mutex
	plugins map[*Plugin]struct{}
	closed  bool
	// compiling counts compiles still running. wazero's runtime must not
	// close under one (it would panic), so a Close that finds any leaves
	// freeing to the last of them, setting freeLater.
	compiling int
	freeLater bool
	// freed is closed once a runtime left to the last compile is freed.
	freed chan struct{}
	// compiles is the parent of every compile's context; Close cancels it.
	compiles     context.Context
	stopCompiles context.CancelFunc
	// compileSlots bounds the compiles running at once, including those
	// still running after their callers gave up.
	compileSlots chan struct{}
	stop         chan struct{}
	done         chan struct{}
}

func NewRuntime(ctx context.Context, cfg Config) (*Runtime, error) {
	if cfg.Log == nil {
		cfg.Log = slog.New(slog.DiscardHandler)
	}
	if cfg.CallTimeout <= 0 {
		cfg.CallTimeout = time.Minute
	}
	if cfg.CompileTimeout <= 0 {
		cfg.CompileTimeout = 2 * time.Minute
	}
	if cfg.IdleTimeout <= 0 {
		cfg.IdleTimeout = 5 * time.Minute
	}
	if cfg.MaxInstances <= 0 {
		cfg.MaxInstances = 2
	}
	if cfg.MemoryLimit <= 0 {
		cfg.MemoryLimit = 256 << 20
	}
	r := &Runtime{cfg: cfg, log: cfg.Log, transport: cfg.Transport, plugins: map[*Plugin]struct{}{},
		compileSlots: make(chan struct{}, maxCompiles), stop: make(chan struct{}), done: make(chan struct{}),
		freed: make(chan struct{})}
	r.compiles, r.stopCompiles = context.WithCancel(context.Background())
	if r.transport == nil {
		r.transport = r.guard.newTransport(cfg.Proxy)
	}
	rc := wazero.NewRuntimeConfig().
		WithCloseOnContextDone(true).
		WithMemoryLimitPages(uint32(cfg.MemoryLimit / 65536))
	if cfg.CacheDir != "" {
		absDir, err := filepath.Abs(cfg.CacheDir)
		if err != nil {
			return nil, err
		}
		cache, err := openCompilationCache(absDir)
		if err != nil {
			return nil, err
		}
		r.cache = cache
		if cfg.SharedCache {
			r.sharedCacheDir = absDir
		} else {
			r.cacheDir = absDir
			if sub := filepath.Join(absDir, wazeroCacheSubdirName()); isDir(sub) {
				r.cacheSubdir = sub
				r.cacheKeys = loadCacheIndex(filepath.Join(absDir, cacheIndexFile))
			}
		}
		rc = rc.WithCompilationCache(cache)
	}
	r.rt = wazero.NewRuntimeWithConfig(ctx, rc)
	if _, err := wasi_snapshot_preview1.Instantiate(ctx, r.rt); err != nil {
		r.stopCompiles()
		return nil, errors.Join(err, r.rt.Close(ctx))
	}
	_, err := r.rt.NewHostModuleBuilder("shiki").
		NewFunctionBuilder().WithFunc(r.hostHTTP).Export("http").
		NewFunctionBuilder().WithFunc(r.hostLog).Export("log").
		Instantiate(ctx)
	if err != nil {
		r.stopCompiles()
		return nil, errors.Join(err, r.rt.Close(ctx))
	}
	go r.reaper()
	return r, nil
}

// Close stops every plugin and frees the runtime. Compiles in progress are
// stopped and waited for, up to closeWait or until ctx ends, so that
// wazero is done with Config.CacheDir when Close returns; one that runs
// on past that frees the runtime when it ends.
func (r *Runtime) Close(ctx context.Context) error {
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return nil
	}
	r.closed = true
	ps := make([]*Plugin, 0, len(r.plugins))
	for p := range r.plugins {
		ps = append(ps, p)
	}
	r.mu.Unlock()
	close(r.stop)
	<-r.done
	for _, p := range ps {
		p.Close()
	}
	r.stopCompiles()
	r.mu.Lock()
	later := r.compiling > 0
	r.freeLater = later
	r.mu.Unlock()
	if !later {
		return r.free(ctx)
	}
	t := time.NewTimer(closeWait)
	defer t.Stop()
	select {
	case <-r.freed:
	case <-t.C:
		r.log.Warn("a plugin module is still compiling; the runtime is freed when it ends")
	case <-ctx.Done():
	}
	return nil
}

func (r *Runtime) free(ctx context.Context) error {
	err := r.rt.Close(ctx)
	if r.cache != nil {
		err = errors.Join(err, r.cache.Close(ctx))
	}
	// The runtime's own transport would keep idle site connections open
	// until they time out; one the host passed in is the host's.
	if t, ok := r.transport.(interface{ CloseIdleConnections() }); ok && r.cfg.Transport == nil {
		t.CloseIdleConnections()
	}
	return err
}

// admitCompile waits for a compile slot for the caller, before any compile
// goroutine exists, so callers that give up leave nothing queued behind.
// The slot is given back by endCompile. It returns the deadline the
// compile must keep: waiting and compiling share one CompileTimeout.
func (r *Runtime) admitCompile(ctx context.Context) (time.Time, error) {
	deadline := time.Now().Add(r.cfg.CompileTimeout)
	t := time.NewTimer(time.Until(deadline))
	defer t.Stop()
	select {
	case r.compileSlots <- struct{}{}:
	case <-ctx.Done():
		return deadline, ctx.Err()
	case <-t.C:
		return deadline, fmt.Errorf("plugin: compile: waiting for a slot: %w", context.DeadlineExceeded)
	case <-r.stop:
		return deadline, ErrClosed
	}
	// select picks at random among ready cases, so the slot may have won
	// over a caller that already gave up.
	if err := ctx.Err(); err != nil {
		<-r.compileSlots
		return deadline, err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		<-r.compileSlots
		return deadline, ErrClosed
	}
	r.compiling++
	return deadline, nil
}

func (r *Runtime) endCompile() {
	<-r.compileSlots
	r.mu.Lock()
	r.compiling--
	free := r.compiling == 0 && r.freeLater
	r.mu.Unlock()
	if free {
		if err := r.free(context.Background()); err != nil {
			r.log.Warn("closing the plugin runtime failed", "err", err)
		}
		close(r.freed)
	}
}

func (r *Runtime) reaper() {
	defer close(r.done)
	t := time.NewTicker(max(r.cfg.IdleTimeout/2, 10*time.Millisecond))
	defer t.Stop()
	for {
		select {
		case <-r.stop:
			return
		case now := <-t.C:
			r.mu.Lock()
			ps := make([]*Plugin, 0, len(r.plugins))
			for p := range r.plugins {
				ps = append(ps, p)
			}
			r.mu.Unlock()
			for _, p := range ps {
				p.reap(now)
			}
		}
	}
}

// Load compiles a module, checks its ABI and reads its manifest. The
// plugin keeps wasm and recompiles from it after idling unless SetLoader is
// configured.
func (r *Runtime) Load(ctx context.Context, wasm []byte) (*Plugin, error) {
	sum := sha256.Sum256(wasm)
	p := &Plugin{
		rt:       r,
		wasm:     bytes.Clone(wasm),
		wasmSHA:  hex.EncodeToString(sum[:]),
		sem:      make(chan struct{}, r.cfg.MaxInstances),
		lastUsed: time.Now(),
	}
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return nil, ErrClosed
	}
	r.plugins[p] = struct{}{}
	r.mu.Unlock()
	m, err := p.readManifest(ctx)
	if err != nil {
		p.Close()
		return nil, err
	}
	p.man = m
	p.sources = map[string]*sourceState{}
	for _, s := range m.Sources {
		p.sources[s.Key] = newSourceState(s, r.transport)
	}
	return p, nil
}

const cacheIndexFile = "index.json"

func wazeroCacheSubdirName() string {
	ver := "dev"
	if info, ok := debug.ReadBuildInfo(); ok {
		var found string
		for _, dep := range info.Deps {
			if strings.Contains(dep.Path, "github.com/tetratelabs/wazero") {
				found = dep.Version
			}
		}
		if found == "" || found == "(devel)" {
			found = info.Main.Version
		}
		if found != "" && found != "(devel)" {
			ver = found
		}
	}
	return "wazero-" + ver + "-" + goruntime.GOARCH + "-" + goruntime.GOOS
}

func isDir(path string) bool {
	st, err := os.Stat(path)
	return err == nil && st.IsDir()
}

func loadCacheIndex(path string) map[string][]string {
	b, err := os.ReadFile(path)
	if err != nil {
		return map[string][]string{}
	}
	var m map[string][]string
	if err := json.Unmarshal(b, &m); err != nil || m == nil {
		return map[string][]string{}
	}
	return m
}

func saveCacheIndex(path string, m map[string][]string) error {
	b, err := json.Marshal(m)
	if err != nil {
		return err
	}
	return fsutil.WriteFileAtomic(path, b, 0o600)
}

func (r *Runtime) beginCacheCompile(wasmSHA string) (before map[string]struct{}, tracked bool) {
	if r.cacheSubdir == "" {
		return nil, false
	}
	r.cacheMu.Lock()
	defer r.cacheMu.Unlock()
	r.cacheCompiling++
	if wasmSHA == "" {
		return nil, true
	}
	if fnames := r.cacheKeys[wasmSHA]; len(fnames) > 0 {
		allExist := true
		for _, fname := range fnames {
			if _, err := os.Stat(filepath.Join(r.cacheSubdir, fname)); err != nil {
				allExist = false
				break
			}
		}
		if allExist {
			return nil, true
		}
		delete(r.cacheKeys, wasmSHA)
	}
	entries, err := os.ReadDir(r.cacheSubdir)
	if err != nil {
		return nil, true
	}
	snap := make(map[string]struct{}, len(entries))
	for _, e := range entries {
		if !e.IsDir() && !strings.HasSuffix(e.Name(), ".tmp") {
			snap[e.Name()] = struct{}{}
		}
	}
	return snap, true
}

func (r *Runtime) recordCacheCompileLocked(wasmSHA string, before map[string]struct{}) {
	if before == nil || r.cacheSubdir == "" || wasmSHA == "" {
		return
	}
	entries, err := os.ReadDir(r.cacheSubdir)
	if err != nil {
		return
	}
	var added []string
	for _, e := range entries {
		if e.IsDir() || strings.HasSuffix(e.Name(), ".tmp") {
			continue
		}
		if _, existed := before[e.Name()]; !existed {
			added = append(added, e.Name())
		}
	}
	if len(added) == 0 {
		return
	}
	// If multiple compiles ran concurrently, filter out files already recorded
	// under other digests; if all newly observed files are already claimed,
	// keep all of them under wasmSHA (keep-over-delete) so active artifacts
	// are never pruned prematurely.
	if len(added) > 1 {
		claimed := make(map[string]struct{})
		for sha, fnames := range r.cacheKeys {
			if sha == wasmSHA {
				continue
			}
			for _, fn := range fnames {
				claimed[fn] = struct{}{}
			}
		}
		var unclaimed []string
		for _, fn := range added {
			if _, used := claimed[fn]; !used {
				unclaimed = append(unclaimed, fn)
			}
		}
		if len(unclaimed) > 0 {
			added = unclaimed
		}
	}
	slices.Sort(added)
	if r.cacheKeys == nil {
		r.cacheKeys = map[string][]string{}
	}
	r.cacheKeys[wasmSHA] = added
	if err := saveCacheIndex(filepath.Join(r.cacheDir, cacheIndexFile), r.cacheKeys); err != nil {
		r.log.Warn("could not save the plugin cache index", "err", err)
	}
}

func (r *Runtime) finishCacheCompile(wasmSHA string, before map[string]struct{}, tracked, ok bool) {
	if !tracked {
		return
	}
	r.cacheMu.Lock()
	defer r.cacheMu.Unlock()
	if ok {
		r.recordCacheCompileLocked(wasmSHA, before)
		if r.pendingPrune && wasmSHA != "" {
			if r.pendingPruneKeep == nil {
				r.pendingPruneKeep = map[string]struct{}{}
			}
			r.pendingPruneKeep[wasmSHA] = struct{}{}
		}
	}
	r.cacheCompiling--
	if r.cacheCompiling == 0 && r.pendingPrune {
		active := r.pendingPruneActive
		keep := r.pendingPruneKeep
		r.pendingPrune = false
		r.pendingPruneActive = nil
		r.pendingPruneKeep = nil

		r.mu.Lock()
		closed := r.closed
		r.mu.Unlock()
		if !closed {
			if active == nil && len(keep) > 0 {
				active = make(map[string]struct{}, len(keep))
			}
			for sha := range keep {
				active[sha] = struct{}{}
			}
			if err := r.pruneCacheSubdirLocked(active); err != nil {
				r.log.Warn("could not prune plugin compilation cache", "err", err)
			}
		}
	}
}

// compileCached compiles a module through the compilation cache and records
// which artifacts it wrote there.
func (r *Runtime) compileCached(ctx context.Context, wasmSHA string, wasm []byte) (c wazero.CompiledModule, err error) {
	before, tracked := r.beginCacheCompile(wasmSHA)
	compiledOK := false
	defer func() { r.finishCacheCompile(wasmSHA, before, tracked, compiledOK) }()
	run := func() (wazero.CompiledModule, error) {
		return compileModule(experimental.WithCompilationWorkers(ctx, compileWorkers), r.rt, wasm)
	}
	if r.sharedCacheDir != "" {
		c, err = compileWithSharedCache(r.sharedCacheDir, wasmSHA, run)
	} else {
		c, err = run()
	}
	compiledOK = err == nil
	return c, err
}

// dropBadCache reports whether a compile that failed with err may have failed
// for the compilation cache and not the module, so that it is worth another
// try. wazero fails a compile whose artifact is damaged or unreadable, every
// time, and one whose artifact it cannot store, once: it has the module in
// memory by then. The module's recorded artifacts are removed, to be made
// again; only a module that compiled before has any.
func (r *Runtime) dropBadCache(wasmSHA string, err error) bool {
	var pathErr *fs.PathError
	var linkErr *os.LinkError
	bad := errors.As(err, &pathErr) || errors.As(err, &linkErr)
	r.cacheMu.Lock()
	defer r.cacheMu.Unlock()
	for _, name := range r.cacheKeys[wasmSHA] {
		if os.Remove(filepath.Join(r.cacheSubdir, name)) == nil {
			bad = true
		}
	}
	delete(r.cacheKeys, wasmSHA)
	if bad {
		r.log.Warn("the plugin compilation cache failed; compiling again", "err", err)
	}
	return bad
}

// PruneCache removes orphaned compiled module artifacts from Config.CacheDir
// that do not correspond to any SHA-256 digest in activeSHA256. It only
// touches wazero cache directories and index.json inside Config.CacheDir.
func (r *Runtime) PruneCache(activeSHA256 map[string]struct{}) error {
	if r.cacheDir == "" || r.cacheSubdir == "" {
		return nil
	}
	r.cacheMu.Lock()
	defer r.cacheMu.Unlock()
	r.mu.Lock()
	closed := r.closed
	r.mu.Unlock()
	if closed {
		return nil
	}

	var errs error
	activeSubdirName := filepath.Base(r.cacheSubdir)
	if topEntries, err := os.ReadDir(r.cacheDir); err == nil {
		for _, entry := range topEntries {
			name := entry.Name()
			// Only wazero's own versioned cache directories are ours to remove.
			if name == activeSubdirName || !strings.HasPrefix(name, "wazero-") {
				continue
			}
			if err := os.RemoveAll(filepath.Join(r.cacheDir, name)); err != nil && !errors.Is(err, os.ErrNotExist) {
				errs = errors.Join(errs, err)
			}
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		errs = errors.Join(errs, err)
	}

	// Defer pruning the active cache subdir while any compile is in flight so
	// artifacts written between beginCacheCompile and finishCacheCompile are
	// never deleted out from under an active compile. The latest active snapshot
	// is applied once the last in-flight compile exits finishCacheCompile.
	if r.cacheCompiling > 0 {
		activeCopy := make(map[string]struct{}, len(activeSHA256))
		for sha := range activeSHA256 {
			activeCopy[sha] = struct{}{}
		}
		r.pendingPrune = true
		r.pendingPruneActive = activeCopy
		r.pendingPruneKeep = nil
		return errs
	}

	r.pendingPrune = false
	r.pendingPruneActive = nil
	r.pendingPruneKeep = nil
	if err := r.pruneCacheSubdirLocked(activeSHA256); err != nil {
		errs = errors.Join(errs, err)
	}
	return errs
}

func (r *Runtime) pruneCacheSubdirLocked(activeSHA256 map[string]struct{}) error {
	var errs error
	keepFiles := make(map[string]struct{}, len(activeSHA256))
	for sha, fnames := range r.cacheKeys {
		if _, ok := activeSHA256[sha]; ok {
			for _, fname := range fnames {
				keepFiles[fname] = struct{}{}
			}
		} else {
			delete(r.cacheKeys, sha)
		}
	}

	if subEntries, err := os.ReadDir(r.cacheSubdir); err == nil {
		for _, entry := range subEntries {
			name := entry.Name()
			if entry.IsDir() {
				if err := os.RemoveAll(filepath.Join(r.cacheSubdir, name)); err != nil && !errors.Is(err, os.ErrNotExist) {
					errs = errors.Join(errs, err)
				}
				continue
			}
			if _, keep := keepFiles[name]; !keep {
				if err := os.Remove(filepath.Join(r.cacheSubdir, name)); err != nil && !errors.Is(err, os.ErrNotExist) {
					errs = errors.Join(errs, err)
				}
			}
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		errs = errors.Join(errs, err)
	}

	indexPath := filepath.Join(r.cacheDir, cacheIndexFile)
	if len(r.cacheKeys) == 0 {
		if err := os.Remove(indexPath); err != nil && !errors.Is(err, os.ErrNotExist) {
			errs = errors.Join(errs, err)
		}
	} else if err := saveCacheIndex(indexPath, r.cacheKeys); err != nil {
		r.log.Warn("could not save the plugin cache index", "err", err)
		errs = errors.Join(errs, err)
	}
	return errs
}

func limitRedirects(req *http.Request, via []*http.Request) error {
	if len(via) >= 10 {
		return errors.New("too many redirects")
	}
	return nil
}

// ImageClient fetches images for Shiki itself, such as covers and pages,
// through the transport plugins use, so the same dial restrictions apply.
// It carries no source's cookies.
func (r *Runtime) ImageClient() *http.Client {
	return &http.Client{Transport: r.transport, Timeout: time.Minute, CheckRedirect: limitRedirects}
}

func (p *Plugin) readManifest(ctx context.Context) (Manifest, error) {
	in, err := p.acquire(ctx)
	if err != nil {
		return Manifest{}, err
	}
	healthy := false
	defer func() { p.release(in, healthy) }()
	ctx, cancel := context.WithTimeout(ctx, p.rt.cfg.CallTimeout)
	defer cancel()
	unbind := in.serve(ctx)
	res, err := in.mod.ExportedFunction("shiki_abi").Call(ctx)
	unbind()
	if err != nil {
		return Manifest{}, fmt.Errorf("plugin: read ABI: %w", err)
	}
	if abi := int(uint32(res[0])); abi < MinABI || abi > MaxABI {
		return Manifest{}, fmt.Errorf("plugin ABI %d not supported (host runs %d–%d)", abi, MinABI, MaxABI)
	}
	out, err := in.invoke(ctx, mustJSON(call{Method: "manifest"}), maxManifestReply)
	if err != nil {
		return Manifest{}, fmt.Errorf("plugin: read manifest: %w", err)
	}
	var rep reply[Manifest]
	if err := json.Unmarshal(out, &rep); err != nil {
		return Manifest{}, fmt.Errorf("plugin: bad manifest reply: %w", err)
	}
	if rep.Error != nil {
		return Manifest{}, &Error{Code: rep.Error.Code, Message: redactURLs(rep.Error.Message)}
	}
	if rep.Result == nil {
		return Manifest{}, errors.New("plugin: empty manifest reply")
	}
	if err := rep.Result.validate(p.rt.log); err != nil {
		return Manifest{}, fmt.Errorf("plugin manifest: %w", err)
	}
	healthy = true
	return *rep.Result, nil
}

// Plugin is a loaded module. Calls are safe for concurrent use; up to
// Config.MaxInstances run at once, each in its own instance.
type Plugin struct {
	rt      *Runtime
	wasmSHA string
	man     Manifest
	sources map[string]*sourceState
	sem     chan struct{}

	mu        sync.Mutex
	wasm      []byte // nil once compiled/reaped when loader is set
	loader    func() ([]byte, error)
	compiled  wazero.CompiledModule // nil while idle
	compiling *compileCall          // the compile callers are waiting on
	idle      []*instance
	live      int
	// starting counts instances being instantiated off the lock; Close
	// waits for them, so the runtime is not freed under one.
	starting sync.WaitGroup
	lastUsed time.Time
	closed   bool
}

// compileCall is one compile of a plugin's module, shared by every caller
// that needs it. Callers stop waiting at its deadline, or once the
// runtime closes, even when wazero does not.
type compileCall struct {
	deadline <-chan struct{}
	done     chan struct{}
	err      error
}

type sourceState struct {
	info   SourceInfo
	hosts  hostAllowlist
	client *http.Client
	limit  *limiter
}

func newSourceState(info SourceInfo, transport http.RoundTripper) *sourceState {
	jar, _ := cookiejar.New(nil)
	rate := info.RateLimit
	if rate <= 0 || math.IsNaN(rate) || math.IsInf(rate, 0) {
		rate = defaultRateLimit
	}
	st := &sourceState{
		info:  info,
		hosts: newHostAllowlist(info.Hosts),
		limit: newLimiter(rate),
	}
	st.client = &http.Client{
		Transport:     transport,
		Jar:           jar,
		Timeout:       30 * time.Second,
		CheckRedirect: st.checkRedirect,
	}
	return st
}

func (s *sourceState) checkHost(host string) error {
	return s.hosts.check(host)
}

func (s *sourceState) checkRedirect(req *http.Request, via []*http.Request) error {
	if err := limitRedirects(req, via); err != nil {
		return err
	}
	if req.URL == nil || (req.URL.Scheme != "http" && req.URL.Scheme != "https") {
		return errors.New("redirect to unsupported URL scheme")
	}
	if len(via) > 0 && via[len(via)-1].URL != nil && via[len(via)-1].URL.Scheme == "https" && req.URL.Scheme != "https" {
		return errors.New("redirect from https to http is not allowed")
	}
	return s.checkHost(req.URL.Hostname())
}

// withOwnCookies returns s with a cookie jar of its own, for a login: what
// logging in keeps is the secret preferences it returns, so cookies the
// site sets meanwhile must not sign the source in behind them.
func (s *sourceState) withOwnCookies() *sourceState {
	jar, _ := cookiejar.New(nil)
	c := *s.client
	c.Jar = jar
	own := *s
	own.client = &c
	return &own
}

type instance struct {
	mod              api.Module
	alloc, free, run api.Function
	stderr           *tail
	lastUsed         time.Time
	// wake is the Done channel of the call the instance is serving. A
	// sleeping guest waits in the host, where wazero's own context checks
	// cannot reach it, so sleep watches this instead.
	wake atomic.Pointer[<-chan struct{}]
}

// serve ties guest sleeps to ctx until the returned func is called.
func (in *instance) serve(ctx context.Context) func() {
	done := ctx.Done()
	in.wake.Store(&done)
	return func() { in.wake.Store(nil) }
}

func (in *instance) sleep(ns int64) {
	t := time.NewTimer(time.Duration(ns))
	defer t.Stop()
	var done <-chan struct{}
	if d := in.wake.Load(); d != nil {
		done = *d
	}
	select {
	case <-t.C:
	case <-done:
	}
}

func (p *Plugin) Manifest() Manifest { return p.man }

// SetLoader configures an on-demand bytecode loader for p. When set, p does
// not retain raw wasm bytes in memory after compilation or idle reaping,
// reloading them via loader when a future call needs to recompile.
func (p *Plugin) SetLoader(loader func() ([]byte, error)) {
	p.mu.Lock()
	p.loader = loader
	if p.loader != nil && p.compiled != nil && p.compiling == nil {
		p.wasm = nil
	}
	p.mu.Unlock()
}

// Close frees the plugin. Calls in flight finish; later calls fail.
func (p *Plugin) Close() {
	p.mu.Lock()
	p.closed = true
	for _, in := range p.idle {
		in.close()
		p.live--
	}
	p.idle = nil
	p.dropCompiledLocked()
	if p.compiling == nil {
		p.wasm = nil
	}
	p.mu.Unlock()
	p.starting.Wait()
	p.rt.mu.Lock()
	delete(p.rt.plugins, p)
	p.rt.mu.Unlock()
}

func (p *Plugin) dropCompiledLocked() {
	if p.live == 0 && p.compiled != nil {
		_ = p.compiled.Close(context.Background())
		p.compiled = nil
	}
	if p.live == 0 && p.compiled == nil && p.compiling == nil && p.loader != nil {
		p.wasm = nil
	}
}

func (p *Plugin) acquire(ctx context.Context) (*instance, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	select {
	case p.sem <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	if err := ctx.Err(); err != nil {
		<-p.sem
		return nil, err
	}
	in, err := p.take(ctx)
	if err != nil {
		<-p.sem
	}
	return in, err
}

func (p *Plugin) take(ctx context.Context) (*instance, error) {
	for {
		p.mu.Lock()
		if p.closed {
			p.mu.Unlock()
			return nil, ErrClosed
		}
		if err := ctx.Err(); err != nil {
			p.mu.Unlock()
			return nil, err
		}
		if n := len(p.idle); n > 0 {
			in := p.idle[n-1]
			p.idle = p.idle[:n-1]
			p.mu.Unlock()
			return in, nil
		}
		if c := p.compiled; c != nil {
			// Counted live from here, so the module is not freed under the
			// instance, which starts off the lock: its start functions may
			// run for a while, and releases and the reaper must not wait.
			p.live++
			p.starting.Add(1)
			p.mu.Unlock()
			return p.finishTake(ctx, c)
		}
		call := p.compiling
		if call == nil {
			p.mu.Unlock()
			deadline, err := p.rt.admitCompile(ctx)
			if err != nil {
				return nil, err
			}
			p.mu.Lock()
			if p.closed || p.compiled != nil || p.compiling != nil || len(p.idle) > 0 {
				// Things changed while waiting; give the slot back and
				// look again.
				p.mu.Unlock()
				p.rt.endCompile()
				continue
			}
			call = p.compile(deadline)
		}
		p.mu.Unlock()
		select {
		case <-call.done:
			if call.err != nil {
				return nil, call.err
			}
		case <-call.deadline:
			// The deadline also ends once a compile is done, so done is
			// what tells whether it finished in time.
			select {
			case <-call.done:
				if call.err != nil {
					return nil, call.err
				}
				continue
			default:
				if p.rt.compiles.Err() != nil {
					return nil, ErrClosed
				}
				return nil, fmt.Errorf("plugin: compile: %w", context.DeadlineExceeded)
			}
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

func (p *Plugin) finishTake(ctx context.Context, c wazero.CompiledModule) (in *instance, err error) {
	ok := false
	defer func() {
		if !ok {
			p.mu.Lock()
			p.live--
			if p.closed {
				p.dropCompiledLocked()
			}
			p.mu.Unlock()
		}
		p.starting.Done()
	}()
	in, err = p.instantiate(ctx, c)
	p.mu.Lock()
	if err == nil && p.closed {
		in.close()
		in, err = nil, ErrClosed
	}
	if err == nil {
		ok = true
	}
	p.mu.Unlock()
	return in, err
}

// compile starts compiling the module off the lock. The compile is not
// tied to any one caller, so a caller giving up does not fail it for the
// others; a result that arrives after the plugin closed is freed. The
// caller holds a slot from admitCompile, which the compile gives back.
func (p *Plugin) compile(deadline time.Time) *compileCall {
	cctx, cancel := context.WithDeadline(p.rt.compiles, deadline)
	call := &compileCall{deadline: cctx.Done(), done: make(chan struct{})}
	p.compiling = call
	wasm := p.wasm
	loader := p.loader
	wasmSHA := p.wasmSHA
	go func() {
		defer p.rt.endCompile()
		defer cancel()
		var c wazero.CompiledModule
		var err error
		if len(wasm) == 0 {
			if loader == nil {
				err = errors.New("plugin: module bytecode unavailable")
			} else {
				wasm, err = loader()
			}
		}
		if err == nil {
			// The slot taken by admitCompile is held until wazero returns, past
			// the deadline if need be, so compiles that overran cannot pile up.
			// wazero checks for cancellation between functions only when it
			// compiles with several workers.
			c, err = p.rt.compileCached(cctx, wasmSHA, wasm)
			if err != nil && cctx.Err() == nil && p.rt.dropBadCache(wasmSHA, err) {
				c, err = p.rt.compileCached(cctx, wasmSHA, wasm)
			}
			if err == nil {
				if err = checkExports(c); err != nil {
					_ = c.Close(context.Background())
				}
			} else if p.rt.compiles.Err() != nil {
				err = ErrClosed
			} else {
				err = fmt.Errorf("plugin: compile: %w", err)
			}
		}
		p.mu.Lock()
		p.compiling = nil
		if p.closed {
			if err == nil && c != nil {
				_ = c.Close(context.Background())
			}
			p.wasm = nil
			err = ErrClosed
		} else if err == nil {
			p.compiled = c
			// Its callers are about to use it; the reaper must not take it
			// for idle by the time of the plugin's last call.
			p.lastUsed = time.Now()
			if p.loader != nil {
				p.wasm = nil
			}
		}
		call.err = err
		p.mu.Unlock()
		close(call.done)
	}()
	return call
}

func (p *Plugin) release(in *instance, healthy bool) {
	p.mu.Lock()
	now := time.Now()
	p.lastUsed = now
	if healthy && !p.closed {
		in.lastUsed = now
		p.idle = append(p.idle, in)
	} else {
		in.close()
		p.live--
		if p.closed {
			p.dropCompiledLocked()
		}
	}
	p.mu.Unlock()
	<-p.sem
}

func (p *Plugin) reap(now time.Time) {
	idle := p.rt.cfg.IdleTimeout
	p.mu.Lock()
	defer p.mu.Unlock()
	keep := p.idle[:0]
	for _, in := range p.idle {
		if now.Sub(in.lastUsed) >= idle {
			in.close()
			p.live--
		} else {
			keep = append(keep, in)
		}
	}
	clear(p.idle[len(keep):])
	p.idle = keep
	if now.Sub(p.lastUsed) >= idle {
		p.dropCompiledLocked()
	}
}

// requiredExports are the guest functions the host calls, with their
// signatures as the sdk declares them. The host indexes their results
// blindly, so a module must match them exactly.
var requiredExports = []struct {
	name            string
	params, results []api.ValueType
}{
	{"shiki_abi", nil, []api.ValueType{api.ValueTypeI32}},
	{"shiki_alloc", []api.ValueType{api.ValueTypeI32}, []api.ValueType{api.ValueTypeI32}},
	{"shiki_free", []api.ValueType{api.ValueTypeI32}, nil},
	{"shiki_call", []api.ValueType{api.ValueTypeI32, api.ValueTypeI32}, []api.ValueType{api.ValueTypeI64}},
}

// checkExports rejects modules the host cannot drive: missing or
// mistyped entry points, or no exported memory to pass bytes through.
func checkExports(c wazero.CompiledModule) error {
	exports := c.ExportedFunctions()
	for _, want := range requiredExports {
		f, ok := exports[want.name]
		if !ok {
			return fmt.Errorf("plugin: module does not export %s; not a Shiki plugin", want.name)
		}
		if !slices.Equal(f.ParamTypes(), want.params) || !slices.Equal(f.ResultTypes(), want.results) {
			return fmt.Errorf("plugin: %s has the wrong signature; not a Shiki plugin", want.name)
		}
	}
	if _, ok := c.ExportedMemories()["memory"]; !ok {
		return errors.New("plugin: module does not export its memory; not a Shiki plugin")
	}
	return nil
}

func (p *Plugin) instantiate(ctx context.Context, c wazero.CompiledModule) (*instance, error) {
	in := &instance{stderr: &tail{max: 4 << 10}}
	mc := wazero.NewModuleConfig().
		WithName("").
		WithStartFunctions("_initialize").
		WithStderr(in.stderr).
		WithStdout(io.Discard).
		WithSysWalltime().
		WithSysNanotime().
		WithNanosleep(in.sleep).
		WithRandSource(rand.Reader)
	ictx, cancel := context.WithTimeout(ctx, instantiateTimeout)
	defer cancel()
	defer in.serve(ictx)()
	mod, err := p.rt.rt.InstantiateModule(ictx, c, mc)
	if err != nil {
		return nil, fmt.Errorf("plugin: instantiate: %w", err)
	}
	in.mod, in.alloc, in.free, in.run = mod, mod.ExportedFunction("shiki_alloc"), mod.ExportedFunction("shiki_free"),
		mod.ExportedFunction("shiki_call")
	return in, nil
}

func (in *instance) close() { _ = in.mod.Close(context.Background()) }

// invoke runs one shiki_call and returns a copy of the reply bytes.
// invoke calls the guest and returns its reply, refusing one over limit
// bytes before copying it.
func (in *instance) invoke(ctx context.Context, req []byte, limit uint32) ([]byte, error) {
	defer in.serve(ctx)()
	ptr, err := writeGuest(ctx, in.mod, req)
	if err != nil {
		return nil, err
	}
	res, err := in.run.Call(ctx, uint64(ptr), uint64(len(req)))
	if err != nil {
		return nil, err
	}
	if _, err := in.free.Call(ctx, uint64(ptr)); err != nil {
		return nil, err
	}
	op, on := uint32(res[0]>>32), uint32(res[0])
	if on > limit {
		return nil, fmt.Errorf("plugin reply of %d bytes exceeds the limit", on)
	}
	b, ok := in.mod.Memory().Read(op, on)
	if !ok {
		return nil, errors.New("plugin reply outside guest memory")
	}
	out := bytes.Clone(b)
	if _, err := in.free.Call(ctx, uint64(op)); err != nil {
		return nil, err
	}
	return out, nil
}

// writeGuest copies b into a fresh guest buffer.
func writeGuest(ctx context.Context, mod api.Module, b []byte) (uint32, error) {
	res, err := mod.ExportedFunction("shiki_alloc").Call(ctx, uint64(len(b)))
	if err != nil {
		return 0, err
	}
	p := uint32(res[0])
	if !mod.Memory().Write(p, b) {
		return 0, errors.New("plugin allocation outside guest memory")
	}
	return p, nil
}

type stateKey struct{}

// callState is what host functions know about the call they serve. It
// rides in the context wazero passes to them.
type callState struct {
	p   *Plugin
	src *sourceState
	// secrets are the call's secret values, masked in what it logs.
	secrets []string
	// siteTimeout is whether the call's last HTTP request timed out. Only
	// the goroutine running the guest touches it.
	siteTimeout bool
}

// do runs one call. Prefs travel inside the request and are never logged.
func (p *Plugin) do(ctx context.Context, c call, out any) error {
	st := &callState{p: p}
	var secrets []string
	if c.Source != "" {
		if st.src = p.sources[c.Source]; st.src == nil {
			return fmt.Errorf("%w: plugin %s has no source %q", ErrUnknownSource, p.man.ID, c.Source)
		}
		c.Prefs = effectivePrefs(st.src.info, c.Prefs)
		secrets = c.secrets(st.src.info)
		st.secrets = secrets
		if c.Method == "login" {
			st.src = st.src.withOwnCookies()
		}
	}
	in, err := p.acquire(ctx)
	if err != nil {
		return err
	}
	healthy := false
	defer func() { p.release(in, healthy) }()
	// The deadline covers the call, not compiling or instantiating, which
	// after idling can take a second and is bounded separately.
	caller := ctx
	ctx, cancel := context.WithTimeout(caller, p.rt.cfg.CallTimeout)
	defer cancel()
	in.stderr.reset()
	raw, err := in.invoke(context.WithValue(ctx, stateKey{}, st), mustJSON(c), maxGuestReply)
	if err != nil {
		if err := caller.Err(); err != nil {
			return err
		}
		if ctx.Err() != nil {
			return &Error{Plugin: p.man.ID, Code: "timeout", Message: c.Method + " did not finish in time", Err: ctx.Err()}
		}
		p.rt.log.Warn("plugin crashed", "plugin", p.man.ID, "method", c.Method, "err", err, "stderr", redactURLs(redactSecrets(in.stderr.String(), secrets)))
		return &Error{Plugin: p.man.ID, Code: "crashed", Message: c.Method + " crashed", Err: err}
	}
	err = p.decodeReply(c.Method, raw, secrets, out)
	if pe, ok := errors.AsType[*Error](err); ok {
		pe.siteTimeout = st.siteTimeout
	}
	healthy = replyHealthy(err)
	return err
}

// replyHealthy reports whether an instance whose call ended with decodeReply
// result err can safely be returned to the idle pool. A nil error or an
// *Error other than "panic" or "bad_reply" came from a well-formed protocol
// reply; a "panic" *Error means guest Go code unwound through recover with
// possibly corrupted state or held locks, and "bad_reply" or any other error
// means the guest spoke malformed JSON.
func replyHealthy(err error) bool {
	if err == nil {
		return true
	}
	var pe *Error
	return errors.As(err, &pe) && pe.Code != "panic" && pe.Code != "bad_reply"
}

// decodeReply decodes the guest's reply to a method call into out.
func (p *Plugin) decodeReply(method string, raw []byte, secrets []string, out any) error {
	var rep struct {
		Result json.RawMessage `json:"result"`
		Error  *callError      `json:"error"`
	}
	if err := json.Unmarshal(raw, &rep); err != nil {
		return &Error{Plugin: p.man.ID, Code: "bad_reply", Message: redactURLs(redactSecrets("bad reply: "+err.Error(), secrets)), Err: err}
	}
	if rep.Error != nil {
		return &Error{Plugin: p.man.ID, Code: rep.Error.Code, Message: redactURLs(redactSecrets(rep.Error.Message, secrets))}
	}
	if list, ok := replyLists[method]; ok {
		if err := checkReply(rep.Result, list); err != nil {
			return p.invalid(err.Error())
		}
	}
	if err := json.Unmarshal(rep.Result, out); err != nil {
		return &Error{Plugin: p.man.ID, Code: "bad_reply", Message: redactURLs(redactSecrets(fmt.Sprintf("bad %s result: %v", method, err), secrets)), Err: err}
	}
	return nil
}

// AllowFakeIP lets plugin requests reach the address range fake-IP proxies
// answer names with, from the next connection on.
func (r *Runtime) AllowFakeIP(on bool) { r.guard.fakeIP.Store(on) }

// ErrUnknownSource is returned for a source key the plugin does not have.
var ErrUnknownSource = errors.New("plugin: unknown source")

func (r *Runtime) hostHTTP(ctx context.Context, mod api.Module, ptr, n uint32) uint64 {
	var rep httpReply
	st, _ := ctx.Value(stateKey{}).(*callState)
	switch b, ok := mod.Memory().Read(ptr, n); {
	case st == nil || st.src == nil:
		rep.Error = "http is not available in this call"
	case !ok || n > maxGuestRequest:
		rep.Error = "bad request buffer"
	default:
		var req httpRequest
		if err := json.Unmarshal(b, &req); err != nil {
			rep.Error = "bad request: " + err.Error()
		} else {
			resp, err := st.src.do(ctx, req)
			st.siteTimeout = isTimeout(err)
			if err != nil {
				rep.Error = err.Error()
			} else {
				rep.Response = resp
			}
		}
	}
	out := mustJSON(rep)
	p, err := writeGuest(ctx, mod, out)
	if err != nil {
		return 0
	}
	return uint64(p)<<32 | uint64(len(out))
}

// isTimeout reports whether a request failed for want of an answer in time,
// be it the dial, a proxy, the TLS handshake, the response or its body.
func isTimeout(err error) bool {
	// url.Error looks only at the error it directly holds, so look past it.
	if ue, ok := errors.AsType[*url.Error](err); ok {
		if ue.Timeout() {
			return true
		}
		err = ue.Err
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, os.ErrDeadlineExceeded) {
		return true
	}
	ne, ok := errors.AsType[net.Error](err)
	return ok && ne.Timeout()
}

var allowedMethods = map[string]bool{"GET": true, "HEAD": true, "POST": true, "PUT": true, "PATCH": true, "DELETE": true}

func (s *sourceState) do(ctx context.Context, r httpRequest) (*httpResponse, error) {
	u, err := url.Parse(r.URL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" {
		return nil, fmt.Errorf("invalid URL %q", redactURL(r.URL))
	}
	if err := s.checkHost(u.Hostname()); err != nil {
		return nil, err
	}
	method := strings.ToUpper(r.Method)
	if method == "" {
		method = http.MethodGet
	}
	if !allowedMethods[method] {
		return nil, fmt.Errorf("method %s not allowed", method)
	}
	for k, v := range r.Header {
		if !validHeaderName(k) {
			return nil, fmt.Errorf("invalid header name %q", k)
		}
		if strings.ContainsAny(v, "\r\n\x00") {
			return nil, fmt.Errorf("header %s: invalid value", k)
		}
	}
	if err := s.limit.wait(ctx); err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, method, u.String(), bytes.NewReader(r.Body))
	if err != nil {
		return nil, err
	}
	for k, v := range r.Header {
		if isRestrictedHeader(k) {
			continue
		}
		req.Header.Set(k, v)
	}
	resp, err := s.client.Do(req)
	if err != nil {
		var ue *url.Error
		if errors.As(err, &ue) {
			ue.URL = redactURL(ue.URL)
		}
		return nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBody+1))
	if err != nil {
		return nil, err
	}
	if len(body) > maxResponseBody {
		return nil, fmt.Errorf("response from %s exceeds %d bytes", u.Host, maxResponseBody)
	}
	h := make(map[string]string, len(resp.Header))
	for k, v := range resp.Header {
		h[k] = strings.Join(v, ", ")
	}
	return &httpResponse{Status: resp.StatusCode, Header: h, Body: body, URL: resp.Request.URL.String()}, nil
}

func (r *Runtime) hostLog(ctx context.Context, mod api.Module, ptr, n uint32) {
	st, _ := ctx.Value(stateKey{}).(*callState)
	// A secret cut at the line's end is masked whole first: secret values
	// are at most maxPrefValue bytes.
	b, ok := mod.Memory().Read(ptr, min(n, maxLogLine+maxPrefValue))
	if st == nil || !ok {
		return
	}
	text := redactLine(string(b), st.secrets, maxLogLine)
	attrs := []any{"plugin", st.p.man.ID, "text", text}
	if st.src != nil {
		attrs = append(attrs, "source", st.src.info.Key)
	}
	r.log.Info("plugin log", attrs...)
}

func mustJSON(v any) []byte {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return b
}

// tail keeps the last max bytes written to it in a ring. next is the
// next write position and, when the buffer is full, the oldest byte.
type tail struct {
	mu   sync.Mutex
	max  int
	buf  []byte
	next int
}

func (t *tail) Write(b []byte) (int, error) {
	n := len(b)
	b = b[max(0, n-t.max):]
	if len(b) == 0 {
		return n, nil
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.buf == nil {
		t.buf = make([]byte, 0, t.max)
	}
	t.buf = t.buf[:min(t.max, len(t.buf)+len(b))]
	first := copy(t.buf[t.next:], b)
	copy(t.buf, b[first:])
	t.next = (t.next + len(b)) % t.max
	return n, nil
}

func (t *tail) reset() {
	t.mu.Lock()
	t.buf = t.buf[:0]
	t.next = 0
	t.mu.Unlock()
}

func (t *tail) String() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	if len(t.buf) < t.max || t.next == 0 {
		return string(t.buf)
	}
	return string(t.buf[t.next:]) + string(t.buf[:t.next])
}
