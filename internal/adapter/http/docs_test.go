package http

// Tests for the OpenAPI docs (additive routes /openapi.yaml and /docs).
// The served YAML describes the registered routes and their parameters.
// /docs is an HTML wrapper with Scalar. No DB
// needed: handlers do not touch the pool, so Server is built empty and
// requests go through the real Router().

import (
	"maps"
	"net/http"
	"net/http/httptest"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"gopkg.in/yaml.v3"
)

func TestOpenAPISpecRoute(t *testing.T) {
	router := (&Server{}).Router()
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/openapi.yaml", nil))

	if rec.Code != http.StatusOK {
		t.Fatalf("status code = %d, want 200", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); ct != "application/yaml" {
		t.Errorf("Content-Type = %q, want application/yaml", ct)
	}

	type parameter struct {
		Name, In string
		Required bool
	}
	type operation struct {
		Parameters []parameter
		Responses  map[string]struct {
			Content map[string]struct {
				Schema struct {
					Ref string `yaml:"$ref"`
				}
			}
		}
	}
	var spec struct {
		OpenAPI string
		Paths   map[string]struct {
			Parameters []parameter
			Operations map[string]operation `yaml:",inline"`
		}
	}
	if err := yaml.Unmarshal(rec.Body.Bytes(), &spec); err != nil {
		t.Fatalf("body does not parse as YAML: %v", err)
	}
	if !strings.HasPrefix(spec.OpenAPI, "3.") {
		t.Errorf("openapi = %q, want a 3.x version", spec.OpenAPI)
	}
	export := spec.Paths["/versions/{versionID}/export"].Operations["get"]
	if ref := export.Responses["200"].Content["application/x-ndjson"].Schema.Ref; ref != "#/components/schemas/exportItem" {
		t.Errorf("export must document the JSONL record type, got %q", ref)
	}
	create := spec.Paths["/datasets"].Operations["post"]
	if ref := create.Responses["422"].Content["application/json"].Schema.Ref; ref != "#/components/schemas/errorBody" {
		t.Errorf("dataset validation must document the API error body, got %q", ref)
	}
	placeholder := regexp.MustCompile(`\{([^}]+)\}`)
	err := chi.Walk(router.(chi.Routes), func(method, path string, _ http.Handler, _ ...func(http.Handler) http.Handler) error {
		item := spec.Paths[path]
		verb := strings.ToLower(method)
		op, ok := item.Operations[verb]
		if !ok {
			t.Errorf("missing OpenAPI operation %s %s", method, path)
			return nil
		}
		want := make(map[string]bool)
		for _, match := range placeholder.FindAllStringSubmatch(path, -1) {
			want[match[1]] = true
		}
		got := make(map[string]bool)
		for _, param := range slices.Concat(item.Parameters, op.Parameters) {
			if param.In == "path" {
				got[param.Name] = param.Required
			}
		}
		if !maps.Equal(got, want) {
			t.Errorf("%s %s path parameters (name: required) = %v, want %v", method, path, got, want)
		}
		delete(item.Operations, verb)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	for path, item := range spec.Paths {
		for verb := range item.Operations {
			t.Errorf("OpenAPI operation has no router entry: %s %s", strings.ToUpper(verb), path)
		}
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
