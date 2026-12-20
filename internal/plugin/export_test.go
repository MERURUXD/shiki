package plugin

import (
	"context"
	"sync/atomic"
	"time"

	"github.com/tetratelabs/wazero"
)

// SetMaxManifestReply lowers the manifest size limit for a test.
func SetMaxManifestReply(n uint32) (restore func()) {
	old := maxManifestReply
	maxManifestReply = n
	return func() { maxManifestReply = old }
}

// HeldModule is a module compiled under HoldCompiles. It must not be
// instantiated: wazero only instantiates its own type.
type HeldModule struct {
	wazero.CompiledModule
	Closed atomic.Bool
}

func (m *HeldModule) Close(ctx context.Context) error {
	m.Closed.Store(true)
	return m.CompiledModule.Close(ctx)
}

// HoldCompiles makes every compile wait for release before it starts, as a
// module wazero cannot stop compiling would, then compile regardless of the
// deadline and report the module on done. started counts the compiles
// that reached wazero.
func HoldCompiles(release <-chan struct{}, done chan<- *HeldModule) (restore func(), started func() int) {
	old := compileModule
	var n atomic.Int32
	compileModule = func(ctx context.Context, rt wazero.Runtime, wasm []byte) (wazero.CompiledModule, error) {
		n.Add(1)
		<-release
		c, err := old(context.WithoutCancel(ctx), rt, wasm)
		if err != nil {
			done <- nil
			return nil, err
		}
		m := &HeldModule{CompiledModule: c}
		done <- m
		return m, nil
	}
	return func() { compileModule = old }, func() int { return int(n.Load()) }
}

// SetCompileTimeout changes how long the next compiles may take.
func SetCompileTimeout(r *Runtime, d time.Duration) { r.cfg.CompileTimeout = d }

// Resident reports what p holds in memory: its compiled module and the
// instances it keeps alive.
func Resident(p *Plugin) (compiled bool, live int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.compiled != nil, p.live
}

// HasRawWasm reports whether p currently retains raw wasm bytecode in memory.
func HasRawWasm(p *Plugin) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.wasm) > 0
}

// PoolCounts reports the number of live and idle instances held by p.
func PoolCounts(p *Plugin) (live, idle int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.live, len(p.idle)
}

// DropIdle frees p's idle instances, so its next call starts one.
func DropIdle(p *Plugin) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, in := range p.idle {
		in.close()
		p.live--
	}
	p.idle = nil
}

// WatchCompiles reports when each compile reaches wazero on started and
// when wazero returns on finished, leaving the compile itself as it is.
func WatchCompiles(started chan<- struct{}, finished chan<- error) (restore func()) {
	old := compileModule
	compileModule = func(ctx context.Context, rt wazero.Runtime, wasm []byte) (wazero.CompiledModule, error) {
		started <- struct{}{}
		c, err := old(ctx, rt, wasm)
		finished <- err
		return c, err
	}
	return func() { compileModule = old }
}

// HookCompiles runs before right before wazero compiles a module and after
// right after wazero returns (before finishCacheCompile runs).
func HookCompiles(before, after func()) (restore func()) {
	old := compileModule
	compileModule = func(ctx context.Context, rt wazero.Runtime, wasm []byte) (wazero.CompiledModule, error) {
		if before != nil {
			before()
		}
		c, err := old(ctx, rt, wasm)
		if after != nil {
			after()
		}
		return c, err
	}
	return func() { compileModule = old }
}

// SetCloseWait changes how long Close waits for compiles to stop.
func SetCloseWait(d time.Duration) (restore func()) {
	old := closeWait
	closeWait = d
	return func() { closeWait = old }
}
