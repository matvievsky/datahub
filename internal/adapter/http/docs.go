package http

import (
	"net/http"

	"github.com/matvievsky/datahub/openapi"
)

// docsHTML — minimal HTML wrapper: Scalar (CDN) renders the spec served
// from /openapi.yaml. Dark theme — moon.
const docsHTML = `<!doctype html>
<html lang="ru">
<head>
  <meta charset="utf-8">
  <meta name="viewport" content="width=device-width, initial-scale=1">
  <title>DataHub API — documentation</title>
  <style>body { margin: 0; }</style>
</head>
<body>
  <div id="app"></div>
  <!-- CDN fetch without SRI integrity is deliberate: the unversioned URL
       (@latest) with a pinned hash would break the page on package updates.
       The page serves docs only, carrying no secrets or cookies. -->
  <script src="https://cdn.jsdelivr.net/npm/@scalar/api-reference"></script>
  <script>
    Scalar.createApiReference('#app', {
      url: '/openapi.yaml',
      theme: 'moon',
    })
  </script>
</body>
</html>
`

// handleOpenAPISpec serves the generated OpenAPI spec
// (openapi/openapi.yaml, go:embed). Content type — application/yaml.
func (s *Server) handleOpenAPISpec(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/yaml")
	_, _ = w.Write(openapi.Spec)
}

// handleDocs serves the interactive documentation HTML page (Scalar).
func (s *Server) handleDocs(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = w.Write([]byte(docsHTML))
}
