// Package openapi хранит сгенерированную OpenAPI-спеку DataHub API.
//
// Спека генерится из Go-кода анализатором apispec (make spec); файл
// openapi/openapi.yaml руками не редактируется — правки затираются
// регенерацией. Курация — только через openapi/apispec.yaml.
package openapi

import _ "embed"

// Spec — сгенерированная OpenAPI-спека (YAML); отдаётся на GET /openapi.yaml.
//
//go:embed openapi.yaml
var Spec []byte
