package handlers

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"

	plugin "scutum/cmd/internal/plugins"
)

// pluginRecordStore persists which plugins are loaded, so they are loaded
// again on startup.
type pluginRecordStore interface {
	SavePlugin(ctx context.Context, name, path string) error
	DeletePlugin(ctx context.Context, name string) error
}

type PluginHandler struct {
	runtime   *plugin.Runtime
	registrar *plugin.RouteRegistrar
	store     pluginRecordStore // nil: nothing is persisted
}

func NewPluginHandler(rt *plugin.Runtime, rr *plugin.RouteRegistrar, store pluginRecordStore) *PluginHandler {
	return &PluginHandler{
		runtime:   rt,
		registrar: rr,
		store:     store,
	}
}

// loadAndSave loads a plugin and records it for startup. If recording fails
// the plugin is unloaded again, so the running state matches what a restart
// would bring back.
func (h *PluginHandler) loadAndSave(ctx context.Context, name, path string) (int, error) {
	if !plugin.ValidName(name) {
		return http.StatusBadRequest, fmt.Errorf("invalid plugin name: use letters, digits, '-' and '_' (max 64)")
	}
	if h.runtime.Loaded(name) {
		return http.StatusConflict, fmt.Errorf("plugin %q is already loaded; unload it first", name)
	}
	if err := h.runtime.Load(ctx, name, path, h.registrar); err != nil {
		return http.StatusUnprocessableEntity, fmt.Errorf("failed to load plugin: %w", err)
	}
	if h.store != nil {
		if err := h.store.SavePlugin(ctx, name, path); err != nil {
			_ = h.runtime.Unload(ctx, name)
			return http.StatusInternalServerError, fmt.Errorf("failed to record plugin: %w", err)
		}
	}
	return http.StatusOK, nil
}

type loadRequest struct {
	Name string `json:"name"`
	Path string `json:"path"`
}

func (h *PluginHandler) HandleLoad(w http.ResponseWriter, r *http.Request) {
	var req loadRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "invalid JSON", http.StatusBadRequest)
		return
	}
	if req.Name == "" || req.Path == "" {
		http.Error(w, "name and path are required", http.StatusBadRequest)
		return
	}
	if status, err := h.loadAndSave(r.Context(), req.Name, req.Path); err != nil {
		http.Error(w, err.Error(), status)
		return
	}
	audit("PLUGIN_LOADED", r, "plugin_name", req.Name, "plugin_path", req.Path)
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte("plugin loaded"))
}

func (h *PluginHandler) HandleUnload(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if name == "" {
		http.Error(w, "name is required", http.StatusBadRequest)
		return
	}
	if err := h.runtime.Unload(r.Context(), name); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if h.store != nil {
		if err := h.store.DeletePlugin(r.Context(), name); err != nil {
			http.Error(w, "plugin unloaded, but removing its record failed; it will load again on restart: "+err.Error(), http.StatusInternalServerError)
			return
		}
	}
	audit("PLUGIN_UNLOADED", r, "plugin_name", name)
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte("plugin unloaded"))
}

func (h *PluginHandler) HandleList(w http.ResponseWriter, r *http.Request) {
	plugins := h.runtime.List()
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(mustJSON(plugins))
}

func mustJSON(v any) []byte {
	b, _ := json.Marshal(v)
	return b
}

// HandleUpload accepts a multipart .wasm upload, saves it, and loads it.
func (h *PluginHandler) HandleUpload(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseMultipartForm(32 << 20); err != nil {
		http.Error(w, "failed to parse form", http.StatusBadRequest)
		return
	}

	name := r.FormValue("name")
	if !plugin.ValidName(name) {
		http.Error(w, "name is required: letters, digits, '-' and '_' (max 64)", http.StatusBadRequest)
		return
	}
	if h.runtime.Loaded(name) {
		http.Error(w, "plugin "+name+" is already loaded; unload it first", http.StatusConflict)
		return
	}

	file, header, err := r.FormFile("file")
	if err != nil {
		http.Error(w, "file is required", http.StatusBadRequest)
		return
	}
	defer file.Close()

	if filepath.Ext(header.Filename) != ".wasm" {
		http.Error(w, "only .wasm files are accepted", http.StatusBadRequest)
		return
	}

	pluginsDir := PluginsDir()
	if err := os.MkdirAll(pluginsDir, 0755); err != nil {
		http.Error(w, "failed to create plugins directory", http.StatusInternalServerError)
		return
	}

	// Stored by plugin name, not upload filename, so one plugin's upload can
	// never overwrite or delete another plugin's file.
	destPath := filepath.Join(pluginsDir, name+".wasm")
	tmp, err := os.CreateTemp(pluginsDir, name+".*.uploading")
	if err != nil {
		http.Error(w, "failed to save plugin", http.StatusInternalServerError)
		return
	}
	_, copyErr := io.Copy(tmp, file)
	closeErr := tmp.Close()
	if copyErr != nil || closeErr != nil {
		os.Remove(tmp.Name())
		http.Error(w, "failed to write plugin", http.StatusInternalServerError)
		return
	}
	if err := os.Rename(tmp.Name(), destPath); err != nil {
		os.Remove(tmp.Name())
		http.Error(w, "failed to save plugin", http.StatusInternalServerError)
		return
	}

	if status, err := h.loadAndSave(r.Context(), name, destPath); err != nil {
		if status != http.StatusConflict { // a concurrent upload of this name owns the file
			os.Remove(destPath)
		}
		http.Error(w, err.Error(), status)
		return
	}

	audit("PLUGIN_UPLOADED", r, "plugin_name", name, "plugin_path", destPath, "filename", header.Filename)

	w.WriteHeader(http.StatusCreated)
	json.NewEncoder(w).Encode(map[string]string{
		"name": name,
		"path": destPath,
	})
}

// defaultPluginsDir is where uploads go when PLUGINS_DIR isn't set; main
// sets it to $DATA_DIR/plugins so plugins live on the data volume. It used
// to be /app/plugins, inside the container, so recreating the container
// (any image upgrade) lost every uploaded plugin.
var defaultPluginsDir = "plugins"

// SetDefaultPluginsDir sets the plugins directory used when PLUGINS_DIR is
// unset.
func SetDefaultPluginsDir(dir string) { defaultPluginsDir = dir }

// PluginsDir is where uploaded plugins are stored.
func PluginsDir() string {
	if d := os.Getenv("PLUGINS_DIR"); d != "" {
		return d
	}
	return defaultPluginsDir
}
