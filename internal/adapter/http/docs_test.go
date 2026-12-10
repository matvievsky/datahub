package http

// Tests for the OpenAPI docs (additive routes /openapi.yaml and /docs).
// The spec is served as-is and parses as YAML (≥13 paths — 12 contract
// + /health + auxiliary); /docs is an HTML wrapper with Scalar. No DB
// needed: handlers do not touch the pool, so Server is built empty and
// requests go through the real Router().

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

func TestOpenAPISpecRoute(t *testing.T) {
	srv := &Server{}
	rec := httptest.NewRecorder()
	srv.Router().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/openapi.yaml", nil))

	if rec.Code != http.StatusOK {
		t.Fatalf("status code = %d, want 200", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); ct != "application/yaml" {
		t.Errorf("Content-Type = %q, want application/yaml", ct)
	}

	var spec struct {
		OpenAPI string         `yaml:"openapi"`
		Paths   map[string]any `yaml:"paths"`
	}
	if err := yaml.Unmarshal(rec.Body.Bytes(), &spec); err != nil {
		t.Fatalf("body does not parse as YAML: %v", err)
	}
	if !strings.HasPrefix(spec.OpenAPI, "3.") {
		t.Errorf("openapi = %q, want a 3.x version", spec.OpenAPI)
	}
	if len(spec.Paths) < 13 {
		t.Errorf("path count = %d, want >= 13", len(spec.Paths))
	}
}

func TestDocsRoute(t *testing.T) {
	srv := &Server{}
	rec := httptest.NewRecorder()
	srv.Router().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/docs", nil))

	if rec.Code != http.StatusOK {
		t.Fatalf("status code = %d, want 200", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), "scalar") {
		t.Error("the /docs page does not contain a Scalar link")
	}
}
