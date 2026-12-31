package handlers

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"regexp"
	"strings"
	"sync"

	"gopkg.in/yaml.v3"
)

// yamlDocSeparator splits a multi-document YAML stream.
var yamlDocSeparator = regexp.MustCompile(`(?m)^---[ \t]*$`)

// apiResource is what discovery says about one kind.
type apiResource struct {
	name       string
	namespaced bool
}

// resourceCache maps "apiVersion/Kind" to its API resource.
var resourceCache sync.Map

// applyYAMLLocally applies every object in body with Kubernetes server-side
// apply (the API behind `kubectl apply --server-side`), talking to the API
// server directly, so no kubectl binary is needed. Objects without a
// namespace go to "default", as with kubectl. It stops at the first object
// that fails; the returned text lists what was applied and, on failure, why.
// Shared by HandleApplyYAML and the GitOps reconciler.
func (h *KubernetesHandler) applyYAMLLocally(ctx context.Context, body []byte) (string, error) {
	var out []string
	for _, doc := range yamlDocSeparator.Split(string(body), -1) {
		var obj struct {
			APIVersion string `yaml:"apiVersion"`
			Kind       string `yaml:"kind"`
			Metadata   struct {
				Name      string `yaml:"name"`
				Namespace string `yaml:"namespace"`
			} `yaml:"metadata"`
		}
		if err := yaml.Unmarshal([]byte(doc), &obj); err != nil {
			out = append(out, "invalid YAML: "+err.Error())
			return strings.Join(out, "\n"), fmt.Errorf("invalid YAML")
		}
		if obj.APIVersion == "" && obj.Kind == "" {
			continue // empty document or only comments
		}
		ref := strings.ToLower(obj.Kind) + "/" + obj.Metadata.Name
		fail := func(msg string) (string, error) {
			out = append(out, ref+": "+msg)
			return strings.Join(out, "\n"), fmt.Errorf("apply %s failed", ref)
		}
		if obj.APIVersion == "" || obj.Kind == "" || obj.Metadata.Name == "" {
			return fail("apiVersion, kind and metadata.name are required")
		}
		res, err := h.discoverResource(ctx, obj.APIVersion, obj.Kind)
		if err != nil {
			return fail(err.Error())
		}
		path := apiBasePath(obj.APIVersion)
		if res.namespaced {
			ns := obj.Metadata.Namespace
			if ns == "" {
				ns = "default"
			}
			path += "/namespaces/" + url.PathEscape(ns)
		}
		path += "/" + res.name + "/" + url.PathEscape(obj.Metadata.Name) + "?fieldManager=scutum&force=true"
		if _, err := h.client.DoRaw(ctx, "PATCH", path, "application/apply-patch+yaml", []byte(doc)); err != nil {
			return fail(err.Error())
		}
		out = append(out, ref+" serverside-applied")
	}
	if len(out) == 0 {
		return "no objects found", fmt.Errorf("no objects to apply")
	}
	return strings.Join(out, "\n"), nil
}

// apiBasePath is the URL prefix of an apiVersion: /api/v1 for the core
// group, /apis/<group>/<version> otherwise.
func apiBasePath(apiVersion string) string {
	if !strings.Contains(apiVersion, "/") {
		return "/api/" + url.PathEscape(apiVersion)
	}
	group, version, _ := strings.Cut(apiVersion, "/")
	return "/apis/" + url.PathEscape(group) + "/" + url.PathEscape(version)
}

// discoverResource asks the API server which resource serves kind in
// apiVersion and whether it is namespaced.
func (h *KubernetesHandler) discoverResource(ctx context.Context, apiVersion, kind string) (apiResource, error) {
	key := apiVersion + "/" + kind
	if v, ok := resourceCache.Load(key); ok {
		return v.(apiResource), nil
	}
	data, err := h.client.DoRaw(ctx, "GET", apiBasePath(apiVersion), "application/json", nil)
	if err != nil {
		return apiResource{}, fmt.Errorf("unknown apiVersion %q: %v", apiVersion, err)
	}
	var list struct {
		Resources []struct {
			Name       string `json:"name"`
			Kind       string `json:"kind"`
			Namespaced bool   `json:"namespaced"`
		} `json:"resources"`
	}
	if err := json.Unmarshal(data, &list); err != nil {
		return apiResource{}, fmt.Errorf("read API discovery: %v", err)
	}
	for _, r := range list.Resources {
		if r.Kind == kind && !strings.Contains(r.Name, "/") { // skip subresources
			res := apiResource{name: r.Name, namespaced: r.Namespaced}
			resourceCache.Store(key, res)
			return res, nil
		}
	}
	return apiResource{}, fmt.Errorf("kind %q is not served by %s", kind, apiVersion)
}
