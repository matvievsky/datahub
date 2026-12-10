//go:build !datahub_specgen

// Package openapi holds the generated OpenAPI spec for the DataHub API.
//
// make spec runs apispec with openapi/apispec.yaml and restores literal chi
// action suffixes before publishing the document.
package openapi

import _ "embed"

// Spec is the generated OpenAPI spec (YAML); served on GET /openapi.yaml.
//
//go:embed openapi.yaml
var Spec []byte
