// Package api carries the public HTTP contract. The protobuf IDL under
// proto/banyan/v1 is the source of truth; gen/openapi.json is generated
// from it (go generate ./api) and the gateway serves it at
// /api/v1/openapi.json. The workflow and the IDL conventions are in
// api/README.md.
package api

import _ "embed"

// The generation chain, every step pinned so a checkout reproduces the
// committed output. No protoc: buf compiles the IDL and runs
// protoc-gen-openapiv3 (buf.gen.yaml) through go run; the normalizer merges
// the per-file documents onto the server's wire facts.
//go:generate go run github.com/bufbuild/buf/cmd/buf@v1.76.0 generate
//go:generate go run ./tools/openapinorm

//go:embed gen/openapi.json
var openAPIJSON []byte

// OpenAPIJSON returns the contract as OpenAPI 3.1 JSON.
func OpenAPIJSON() []byte { return openAPIJSON }
