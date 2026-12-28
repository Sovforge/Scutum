package plugin

import (
	"context"
	"fmt"
	"sync"

	"github.com/tetratelabs/wazero"
	"github.com/tetratelabs/wazero/imports/wasi_snapshot_preview1"
)

type Runtime struct {
	rt wazero.Runtime

	loadMu  sync.Mutex   // serialises Load and Unload
	mu      sync.RWMutex // guards plugins
	plugins map[string]*Plugin
}

// get returns the loaded plugin called name.
func (r *Runtime) get(name string) (*Plugin, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	p, ok := r.plugins[name]
	return p, ok
}

// snapshot returns the loaded plugins.
func (r *Runtime) snapshot() map[string]*Plugin {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make(map[string]*Plugin, len(r.plugins))
	for k, v := range r.plugins {
		out[k] = v
	}
	return out
}

type Plugin struct {
	name         string
	path         string
	compiled     wazero.CompiledModule // Keep the compiled code
	instancePool *instancePool
	cancel       context.CancelFunc
}

func NewRuntime(ctx context.Context) (*Runtime, error) {
	cfg := wazero.NewRuntimeConfig().WithMemoryLimitPages(32)
	rt := wazero.NewRuntimeWithConfig(ctx, cfg)

	r := &Runtime{
		rt:      rt,
		plugins: make(map[string]*Plugin),
	}

	if err := r.registerHostFunctions(ctx); err != nil {
		return nil, fmt.Errorf("register host functions: %w", err)
	}
	// WASI is instantiated once per runtime (a second instantiation panics),
	// so plugins built for WASI targets can use standard I/O.
	if _, err := wasi_snapshot_preview1.Instantiate(ctx, rt); err != nil {
		return nil, fmt.Errorf("instantiate wasi: %w", err)
	}

	return r, nil
}

func (r *Runtime) Close(ctx context.Context) error {
	for _, p := range r.snapshot() {
		p.instancePool.close(ctx)
		p.cancel()
		if err := p.compiled.Close(ctx); err != nil {
			return fmt.Errorf("close plugin %s: %w", p.name, err)
		}
	}
	return r.rt.Close(ctx)
}
