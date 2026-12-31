package handlers

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"scutum/cmd/internal/clients"
)

func TestApplyYAMLUsesServerSideApply(t *testing.T) {
	var applied []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == "GET" && r.URL.Path == "/api/v1":
			io.WriteString(w, `{"resources":[{"name":"configmaps","kind":"ConfigMap","namespaced":true},{"name":"namespaces","kind":"Namespace","namespaced":false},{"name":"pods/log","kind":"Pod","namespaced":true}]}`)
		case r.Method == "GET" && r.URL.Path == "/apis/apps/v1":
			io.WriteString(w, `{"resources":[{"name":"deployments","kind":"Deployment","namespaced":true}]}`)
		case r.Method == "PATCH":
			if ct := r.Header.Get("Content-Type"); ct != "application/apply-patch+yaml" {
				t.Errorf("content type %q", ct)
			}
			if r.URL.Query().Get("fieldManager") != "scutum" {
				t.Errorf("no fieldManager in %s", r.URL)
			}
			if strings.Contains(r.URL.Path, "/deployments/bad") {
				w.WriteHeader(http.StatusUnprocessableEntity)
				io.WriteString(w, `{"kind":"Status","message":"spec.replicas: Invalid value"}`)
				return
			}
			applied = append(applied, r.URL.Path)
			io.WriteString(w, `{}`)
		default:
			w.WriteHeader(http.StatusNotFound)
			io.WriteString(w, `{"message":"not found"}`)
		}
	}))
	defer srv.Close()
	h := &KubernetesHandler{client: clients.NewKubernetesClient(srv.Client(), srv.URL, "tok")}

	out, err := h.applyYAMLLocally(context.Background(), []byte(`# leading comment
apiVersion: v1
kind: Namespace
metadata:
  name: team-a
---
apiVersion: v1
kind: ConfigMap
metadata:
  name: cm1
data: {a: b}
---
apiVersion: apps/v1
kind: Deployment
metadata:
  name: web
  namespace: team-a
---
`))
	if err != nil {
		t.Fatalf("apply: %v\n%s", err, out)
	}
	want := []string{
		"/api/v1/namespaces/team-a",
		"/api/v1/namespaces/default/configmaps/cm1",
		"/apis/apps/v1/namespaces/team-a/deployments/web",
	}
	if strings.Join(applied, ",") != strings.Join(want, ",") {
		t.Fatalf("applied %v, want %v", applied, want)
	}
	if !strings.Contains(out, "deployment/web serverside-applied") {
		t.Fatalf("output %q", out)
	}

	out, err = h.applyYAMLLocally(context.Background(), []byte("apiVersion: apps/v1\nkind: Deployment\nmetadata:\n  name: bad\n"))
	if err == nil || !strings.Contains(out, "spec.replicas: Invalid value") {
		t.Fatalf("API error not reported: %v %q", err, out)
	}
	if _, err := h.applyYAMLLocally(context.Background(), []byte("apiVersion: v1\nkind: Widget\nmetadata:\n  name: x\n")); err == nil {
		t.Fatal("unknown kind was accepted")
	}
}
