package http

// Тесты OpenAPI-документации (аддитивные маршруты /openapi.yaml и /docs).
// Спека отдаётся как есть и парсится как YAML (путей ≥13 — 12 контрактных
// + /health + auxiliary); /docs — HTML-обёртка со Scalar. БД не нужна:
// хендлеры не трогают пул, поэтому Server собирается пустым, а запросы
// идут через настоящий Router().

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
		t.Fatalf("код ответа = %d, want 200", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); ct != "application/yaml" {
		t.Errorf("Content-Type = %q, want application/yaml", ct)
	}

	var spec struct {
		OpenAPI string         `yaml:"openapi"`
		Paths   map[string]any `yaml:"paths"`
	}
	if err := yaml.Unmarshal(rec.Body.Bytes(), &spec); err != nil {
		t.Fatalf("тело не парсится как YAML: %v", err)
	}
	if !strings.HasPrefix(spec.OpenAPI, "3.") {
		t.Errorf("openapi = %q, want версию 3.x", spec.OpenAPI)
	}
	if len(spec.Paths) < 13 {
		t.Errorf("число путей = %d, want >= 13", len(spec.Paths))
	}
}

func TestDocsRoute(t *testing.T) {
	srv := &Server{}
	rec := httptest.NewRecorder()
	srv.Router().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/docs", nil))

	if rec.Code != http.StatusOK {
		t.Fatalf("код ответа = %d, want 200", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), "scalar") {
		t.Error("страница /docs не содержит ссылки на Scalar")
	}
}
