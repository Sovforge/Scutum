package plugin

import (
	"context"
	"fmt"
	"os"
	"regexp"
)

var validName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,63}$`)

// ValidName reports whether name can be used as a plugin name: it becomes
// part of the plugin's URL (/api/plugin/{name}/...) and module names.
func ValidName(name string) bool { return validName.MatchString(name) }

// Loaded reports whether a plugin called name is loaded.
func (r *Runtime) Loaded(name string) bool {
	_, ok := r.get(name)
	return ok
}

// Load reads a .wasm file, compiles it, and initializes an instance pool.
func (r *Runtime) Load(ctx context.Context, name, path string, rr *RouteRegistrar) error {
	if !ValidName(name) {
		return fmt.Errorf("invalid plugin name %q: use letters, digits, '-' and '_' (max 64)", name)
	}
	r.loadMu.Lock()
	defer r.loadMu.Unlock()
	if _, exists := r.get(name); exists {
		return fmt.Errorf("plugin %q already loaded", name)
	}

	wasmBytes, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("read wasm: %w", err)
	}

	compiled, err := r.rt.CompileModule(ctx, wasmBytes)
	if err != nil {
		return fmt.Errorf("compile %s: %w", name, err)
	}

	pluginCtx, cancel := context.WithCancel(ctx)

	pluginCtx = context.WithValue(pluginCtx, RegistrarKey{}, rr)

	p := &Plugin{
		name:     name,
		path:     path,
		compiled: compiled,
		cancel:   cancel,
	}

	p.instancePool = newInstancePool(pluginCtx, r.rt, compiled, name)

	// Warm up: Initialize one instance to call on_load and verify it works
	mod, err := p.instancePool.get()
	if err != nil {
		cancel()
		compiled.Close(ctx) //nolint:errcheck
		return fmt.Errorf("instantiate %s: %w", name, err)
	}
	defer p.instancePool.put(mod)

	if fn := mod.ExportedFunction("on_load"); fn != nil {
		if _, err := fn.Call(pluginCtx); err != nil {
			p.instancePool.close(ctx)
			cancel()
			compiled.Close(ctx) //nolint:errcheck
			return fmt.Errorf("on_load %s: %w", name, err)
		}
	}

	r.mu.Lock()
	r.plugins[name] = p
	r.mu.Unlock()
	return nil
}

// Unload cleans up the plugin and closes all instances in the pool.
func (r *Runtime) Unload(ctx context.Context, name string) error {
	r.loadMu.Lock()
	defer r.loadMu.Unlock()
	p, exists := r.get(name)
	if !exists {
		return fmt.Errorf("plugin %q not found", name)
	}

	if mod, err := p.instancePool.get(); err == nil {
		if fn := mod.ExportedFunction("on_unload"); fn != nil {
			_, _ = fn.Call(ctx)
		}
		p.instancePool.put(mod)
	}

	p.instancePool.close(ctx)
	p.cancel()
	if err := p.compiled.Close(ctx); err != nil {
		return fmt.Errorf("close compiled %s: %w", name, err)
	}

	r.mu.Lock()
	delete(r.plugins, name)
	r.mu.Unlock()
	return nil
}

// PluginInfo is the public view of a loaded plugin.
type PluginInfo struct {
	Name string `json:"name"`
	Path string `json:"path"`
}

// List returns metadata for all loaded plugins.
func (r *Runtime) List() []PluginInfo {
	plugins := r.snapshot()
	out := make([]PluginInfo, 0, len(plugins))
	for _, p := range plugins {
		out = append(out, PluginInfo{Name: p.name, Path: p.path})
	}
	return out
}
