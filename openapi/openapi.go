// Package openapi holds the generated OpenAPI spec for the DataHub API.
//
// The spec is generated from Go code by the apispec analyzer (make spec);
// openapi/openapi.yaml is not edited by hand — edits are overwritten on
// regeneration. Curate only via openapi/apispec.yaml.
package openapi

import _ "embed"

// Spec is the generated OpenAPI spec (YAML); served on GET /openapi.yaml.
//
//go:embed openapi.yaml
var Spec []byte
