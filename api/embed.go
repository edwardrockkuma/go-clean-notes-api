// Package api carries the OpenAPI contract, the single source of truth for
// the HTTP API. The server code in internal/note/noteapi is generated from
// it, and the request validator (Task 6) reads Spec at startup.
package api

import _ "embed"

//go:generate go tool oapi-codegen -config ../oapi-codegen.yaml openapi.yaml

// Spec is openapi.yaml, compiled into the binary. go:embed can only bind to
// a package-level variable; it is read-only data, not wiring.
//
//go:embed openapi.yaml
var Spec []byte
