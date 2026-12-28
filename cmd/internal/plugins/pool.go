package plugin

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/tetratelabs/wazero"
	"github.com/tetratelabs/wazero/api"
)

// maxIdleInstances bounds how many idle instances a plugin keeps; extra ones
// are closed when returned.
const maxIdleInstances = 8

// instancePool hands out module instances of one plugin, one per concurrent
// call (instances aren't safe for concurrent use). Unlike sync.Pool it never
// drops an instance without closing it, and each instance gets a unique
// module name ("<plugin>#<n>"), as wazero requires.
type instancePool struct {
	rt       wazero.Runtime
	compiled wazero.CompiledModule
	plugin   string
	ctx      context.Context

	seq    atomic.Uint64
	mu     sync.Mutex
	idle   []api.Module
	closed bool
}

func newInstancePool(ctx context.Context, rt wazero.Runtime, compiled wazero.CompiledModule, plugin string) *instancePool {
	return &instancePool{rt: rt, compiled: compiled, plugin: plugin, ctx: ctx}
}

// get returns an idle instance or instantiates a new one.
func (p *instancePool) get() (api.Module, error) {
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return nil, fmt.Errorf("plugin %q is unloaded", p.plugin)
	}
	if n := len(p.idle); n > 0 {
		mod := p.idle[n-1]
		p.idle = p.idle[:n-1]
		p.mu.Unlock()
		return mod, nil
	}
	p.mu.Unlock()

	name := fmt.Sprintf("%s#%d", p.plugin, p.seq.Add(1))
	// _initialize runs a WASI "reactor" module's runtime setup (TinyGo, Go
	// c-shared); _start is the command-module entry.
	cfg := wazero.NewModuleConfig().WithName(name).WithStartFunctions("_initialize", "_start")
	return p.rt.InstantiateModule(p.ctx, p.compiled, cfg)
}

// put returns an instance for reuse, closing it if the pool is full or closed.
func (p *instancePool) put(mod api.Module) {
	if mod == nil {
		return
	}
	p.mu.Lock()
	if !p.closed && len(p.idle) < maxIdleInstances && !mod.IsClosed() {
		p.idle = append(p.idle, mod)
		p.mu.Unlock()
		return
	}
	p.mu.Unlock()
	mod.Close(context.Background()) //nolint:errcheck
}

// close closes all idle instances; instances in use are closed when returned.
func (p *instancePool) close(ctx context.Context) {
	p.mu.Lock()
	idle := p.idle
	p.idle, p.closed = nil, true
	p.mu.Unlock()
	for _, mod := range idle {
		mod.Close(ctx) //nolint:errcheck
	}
}

// pluginName maps an instance's module name back to its plugin name.
func pluginName(mod api.Module) string {
	name := mod.Name()
	if i := strings.LastIndexByte(name, '#'); i != -1 {
		return name[:i]
	}
	return name
}
