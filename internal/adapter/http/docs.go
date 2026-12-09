package http

import (
	"net/http"

	"github.com/matvievsky/polygon/openapi"
)

// docsHTML — минимальная HTML-обёртка: Scalar (CDN) рендерит спеку,
// загруженную с /openapi.yaml. Тёмная тема — moon.
const docsHTML = `<!doctype html>
<html lang="ru">
<head>
  <meta charset="utf-8">
  <meta name="viewport" content="width=device-width, initial-scale=1">
  <title>DataHub API — документация</title>
  <style>body { margin: 0; }</style>
</head>
<body>
  <div id="app"></div>
  <!-- Скачивание с CDN без SRI-интегрити осознанно: URL без версии (@latest),
       зафиксированный хэш сломал бы страницу при обновлении пакета. Страница
       отдаёт только документацию, секретов и cookie не несёт. -->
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

// handleOpenAPISpec отдаёт сгенерированную OpenAPI-спеку
// (openapi/openapi.yaml, go:embed). Контент-тип — application/yaml.
func (s *Server) handleOpenAPISpec(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/yaml")
	_, _ = w.Write(openapi.Spec)
}

// handleDocs отдаёт HTML-страницу интерактивной документации (Scalar).
func (s *Server) handleDocs(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = w.Write([]byte(docsHTML))
}
