package plugin

import (
	"context"
	"fmt"
	"io"
	"log"
	"net/http"
	"sync"
)

// RouteGuard wraps a plugin route's handler with authentication and
// authorization. method is the route's HTTP method.
type RouteGuard func(method string, h http.Handler) http.Handler

// RouteRegistrar allows plugins to register HTTP routes at runtime.
type RouteRegistrar struct {
	mux     *http.ServeMux
	runtime *Runtime
	guard   RouteGuard

	mu       sync.RWMutex
	handlers map[string]string // mux pattern -> plugin export handling it
}

// NewRouteRegistrar mounts plugin routes on mux, each wrapped by guard.
// Plugin routes are only reachable through the guard; pass nil only in tests.
func NewRouteRegistrar(mux *http.ServeMux, rt *Runtime, guard RouteGuard) *RouteRegistrar {
	return &RouteRegistrar{mux: mux, runtime: rt, guard: guard, handlers: map[string]string{}}
}

// RegisterRoutes calls each loaded plugin's register_routes export,
// which tells the host what paths the plugin wants to handle.
func (rr *RouteRegistrar) RegisterRoutes(ctx context.Context) error {
	for name, p := range rr.runtime.snapshot() {
		mod, err := p.instancePool.get()
		if err != nil {
			return fmt.Errorf("register_routes %s: %w", name, err)
		}
		fn := mod.ExportedFunction("register_routes")
		if fn != nil {
			if _, err := fn.Call(ctx); err != nil {
				p.instancePool.put(mod)
				return fmt.Errorf("register_routes %s: %w", name, err)
			}
		}
		p.instancePool.put(mod)
	}
	return nil
}

// AddRoute is called by host functions when a plugin registers a route.
// The plugin provides method, path, and its handler function name.
//
// http.ServeMux can't remove routes, so a route stays mounted after its
// plugin is unloaded (answering 503) and a reloaded plugin re-registering it
// only updates which export handles it.
func (rr *RouteRegistrar) AddRoute(pluginName, method, path, handlerFn string) {
	pattern := fmt.Sprintf("%s /plugin/%s%s", method, pluginName, path)
	rr.mu.Lock()
	_, mounted := rr.handlers[pattern]
	rr.handlers[pattern] = handlerFn
	rr.mu.Unlock()
	if mounted {
		return
	}

	var h http.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rr.mu.RLock()
		handlerFn := rr.handlers[pattern]
		rr.mu.RUnlock()

		p, ok := rr.runtime.get(pluginName)
		if !ok {
			http.Error(w, "plugin not loaded", http.StatusServiceUnavailable)
			return
		}

		// 1. Get an execution instance from the pool
		mod, err := p.instancePool.get()
		if err != nil {
			http.Error(w, "no available plugin instances", http.StatusServiceUnavailable)
			return
		}
		defer p.instancePool.put(mod)

		fn := mod.ExportedFunction(handlerFn)
		if fn == nil {
			http.Error(w, "handler not found in plugin", http.StatusNotFound)
			return
		}

		// 3. Process the body
		body, _ := io.ReadAll(r.Body)
		var ptr uint32
		if len(body) > 0 {
			ptr = writeToPluginMemory(mod, body)
			if ptr != 0 {
				defer freePluginMemory(r.Context(), mod, ptr, uint32(len(body)))
			}
		}

		// 4. Call the handler on the specific pooled instance
		results, err := fn.Call(r.Context(), uint64(ptr), uint64(len(body)))
		if err != nil {
			http.Error(w, fmt.Sprintf("plugin error: %v", err), http.StatusInternalServerError)
			return
		}

		// 5. A handler that returns an i64 packs its response body as
		// (ptr << 32) | len, in memory it got from its own alloc. 0 (or no
		// result) means an empty body.
		if len(results) == 0 || results[0] == 0 {
			return
		}
		respPtr, respLen := uint32(results[0]>>32), uint32(results[0])
		resp, ok := mod.Memory().Read(respPtr, respLen)
		if !ok {
			http.Error(w, "plugin returned an out-of-bounds response", http.StatusInternalServerError)
			return
		}
		w.Write(resp) //nolint:errcheck
		if respPtr != ptr {
			freePluginMemory(r.Context(), mod, respPtr, respLen)
		}
	})
	if rr.guard != nil {
		h = rr.guard(method, h)
	}
	// ServeMux panics on malformed or conflicting patterns; a plugin must
	// not be able to take the host down that way.
	defer func() {
		if err := recover(); err != nil {
			rr.mu.Lock()
			delete(rr.handlers, pattern)
			rr.mu.Unlock()
			log.Printf("[plugin:%s] rejected route %q: %v", pluginName, pattern, err)
		}
	}()
	rr.mux.Handle(pattern, h)
}
