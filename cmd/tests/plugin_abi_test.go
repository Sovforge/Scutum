package tests

import (
	"bytes"
	"context"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"

	"scutum/cmd/internal/handlers"
	plugin "scutum/cmd/internal/plugins"
)

// loadABIPlugin loads testdata/plugins/abi_test_plugin.wasm (built from the
// .wat next to it) behind guard.
func loadABIPlugin(t *testing.T, guard plugin.RouteGuard) *http.ServeMux {
	t.Helper()
	ctx := context.Background()
	plugin.ClearKVStore()
	t.Cleanup(plugin.ClearKVStore)

	rt, err := plugin.NewRuntime(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { rt.Close(ctx) })
	mux := http.NewServeMux()
	rr := plugin.NewRouteRegistrar(mux, rt, guard)
	if err := rt.Load(ctx, "abi", "testdata/plugins/abi_test_plugin.wasm", rr); err != nil {
		t.Fatalf("Load: %v", err)
	}
	return mux
}

func TestPluginHandlerResponseBody(t *testing.T) {
	mux := loadABIPlugin(t, nil)

	req := httptest.NewRequest(http.MethodPost, "/plugin/abi/echo", strings.NewReader("ping from host"))
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || rec.Body.String() != "ping from host" {
		t.Fatalf("echo = %d %q", rec.Code, rec.Body.String())
	}
}

func TestPluginKVGetReturnsValueWithLength(t *testing.T) {
	mux := loadABIPlugin(t, nil)

	if v, ok := plugin.KVGet("greeting"); !ok || v != "hello from kv" {
		t.Fatalf("kv_set from on_load: %q %v", v, ok)
	}
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/plugin/abi/kv", nil))
	if rec.Code != http.StatusOK || rec.Body.String() != "hello from kv" {
		t.Fatalf("kv route = %d %q", rec.Code, rec.Body.String())
	}
}

func TestPluginRoutesGoThroughGuard(t *testing.T) {
	var methods []string
	guard := func(method string, h http.Handler) http.Handler {
		methods = append(methods, method)
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("Authorization") == "" {
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
			h.ServeHTTP(w, r)
		})
	}
	mux := loadABIPlugin(t, guard)

	if strings.Join(methods, ",") != "POST,GET" {
		t.Errorf("guard saw methods %v, want POST,GET", methods)
	}

	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/plugin/abi/kv", nil))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated plugin route = %d, want 401", rec.Code)
	}

	req := httptest.NewRequest(http.MethodGet, "/plugin/abi/kv", nil)
	req.Header.Set("Authorization", "Bearer x")
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || rec.Body.String() != "hello from kv" {
		t.Fatalf("authenticated plugin route = %d %q", rec.Code, rec.Body.String())
	}
}

func TestPluginReloadKeepsRoutesWorking(t *testing.T) {
	ctx := context.Background()
	plugin.ClearKVStore()
	t.Cleanup(plugin.ClearKVStore)
	rt, err := plugin.NewRuntime(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer rt.Close(ctx)
	mux := http.NewServeMux()
	rr := plugin.NewRouteRegistrar(mux, rt, nil)
	const wasm = "testdata/plugins/abi_test_plugin.wasm"

	if err := rt.Load(ctx, "abi", wasm, rr); err != nil {
		t.Fatal(err)
	}
	if err := rt.Unload(ctx, "abi"); err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/plugin/abi/kv", nil))
	if rec.Code != http.StatusServiceUnavailable {
		t.Errorf("route of unloaded plugin = %d, want 503", rec.Code)
	}

	// Loading it again re-registers the same routes; that must not fail.
	if err := rt.Load(ctx, "abi", wasm, rr); err != nil {
		t.Fatalf("reload: %v", err)
	}
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/plugin/abi/kv", nil))
	if rec.Code != http.StatusOK || rec.Body.String() != "hello from kv" {
		t.Fatalf("after reload = %d %q", rec.Code, rec.Body.String())
	}
}

func TestPluginMalformedRouteDoesNotPanic(t *testing.T) {
	ctx := context.Background()
	rt, err := plugin.NewRuntime(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer rt.Close(ctx)
	rr := plugin.NewRouteRegistrar(http.NewServeMux(), rt, nil)
	rr.AddRoute("p", "NOT A METHOD", "/x", "h") // would panic in ServeMux
	rr.AddRoute("p", "GET", "/{a}", "h")
	rr.AddRoute("p", "GET", "/{b}", "h") // conflicts with /{a}
}

// Loading more than one plugin into a runtime used to panic (WASI was
// instantiated on every Load), and sync.Pool dropping instances on GC left
// routes answering 503 forever (re-instantiation collided on module name).
func TestPluginMultipleLoadsAndInstanceChurn(t *testing.T) {
	ctx := context.Background()
	plugin.ClearKVStore()
	t.Cleanup(plugin.ClearKVStore)
	rt, err := plugin.NewRuntime(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer rt.Close(ctx)
	mux := http.NewServeMux()
	rr := plugin.NewRouteRegistrar(mux, rt, nil)
	for _, name := range []string{"one", "two"} {
		if err := rt.Load(ctx, name, "testdata/plugins/abi_test_plugin.wasm", rr); err != nil {
			t.Fatalf("Load %s: %v", name, err)
		}
	}

	var wg sync.WaitGroup
	errs := make(chan string, 64)
	for i := 0; i < 32; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			if i%8 == 0 {
				runtime.GC()
			}
			name := []string{"one", "two"}[i%2]
			rec := httptest.NewRecorder()
			mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/plugin/"+name+"/echo", strings.NewReader("x")))
			if rec.Code != http.StatusOK || rec.Body.String() != "x" {
				errs <- name + ": " + rec.Body.String()
			}
		}(i)
	}
	wg.Wait()
	close(errs)
	for e := range errs {
		t.Error(e)
	}
}

func uploadPlugin(t *testing.T, h *handlers.PluginHandler, name, filename string, content []byte) *httptest.ResponseRecorder {
	t.Helper()
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	mw.WriteField("name", name)
	fw, _ := mw.CreateFormFile("file", filename)
	fw.Write(content)
	mw.Close()
	req := httptest.NewRequest(http.MethodPost, "/plugins/upload", &body)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	rec := httptest.NewRecorder()
	h.HandleUpload(rec, req)
	return rec
}

func TestPluginUploadPersistsAndUnloadForgets(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	t.Setenv("PLUGINS_DIR", dir)
	s := newTestStore(t)
	rt, err := plugin.NewRuntime(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer rt.Close(ctx)
	h := handlers.NewPluginHandler(rt, plugin.NewRouteRegistrar(http.NewServeMux(), rt, nil), s)
	wasm, err := os.ReadFile("testdata/plugins/abi_test_plugin.wasm")
	if err != nil {
		t.Fatal(err)
	}

	if rec := uploadPlugin(t, h, "../evil", "x.wasm", wasm); rec.Code != http.StatusBadRequest {
		t.Errorf("bad name: %d", rec.Code)
	}
	if rec := uploadPlugin(t, h, "abi", "whatever.wasm", wasm); rec.Code != http.StatusCreated {
		t.Fatalf("upload: %d %s", rec.Code, rec.Body.String())
	}
	if _, err := os.Stat(filepath.Join(dir, "abi.wasm")); err != nil {
		t.Errorf("plugin file not stored by name: %v", err)
	}
	recs, err := s.ListEnabledPlugins(ctx)
	if err != nil || len(recs) != 1 || recs[0].Name != "abi" || recs[0].Path != filepath.Join(dir, "abi.wasm") {
		t.Fatalf("records after upload = %+v, %v", recs, err)
	}

	// Same name again while loaded: rejected, and the live file is untouched.
	if rec := uploadPlugin(t, h, "abi", "whatever.wasm", []byte("not wasm")); rec.Code != http.StatusConflict {
		t.Errorf("duplicate upload: %d", rec.Code)
	}
	if got, _ := os.ReadFile(filepath.Join(dir, "abi.wasm")); !bytes.Equal(got, wasm) {
		t.Error("duplicate upload changed the loaded plugin's file")
	}

	// A failed load leaves no file and no record behind.
	if rec := uploadPlugin(t, h, "broken", "b.wasm", []byte("not wasm")); rec.Code != http.StatusUnprocessableEntity {
		t.Errorf("broken upload: %d", rec.Code)
	}
	if _, err := os.Stat(filepath.Join(dir, "broken.wasm")); !os.IsNotExist(err) {
		t.Error("broken plugin file was kept")
	}

	req := httptest.NewRequest(http.MethodDelete, "/plugins/abi", nil)
	req.SetPathValue("name", "abi")
	rec := httptest.NewRecorder()
	h.HandleUnload(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("unload: %d", rec.Code)
	}
	if recs, _ := s.ListEnabledPlugins(ctx); len(recs) != 0 {
		t.Errorf("records after unload = %+v", recs)
	}

	// Re-upload under the same name works after unloading.
	if rec := uploadPlugin(t, h, "abi", "v2.wasm", wasm); rec.Code != http.StatusCreated {
		t.Fatalf("re-upload: %d %s", rec.Code, rec.Body.String())
	}
}
