// Package apitypes holds the Go types of the public HTTP contract: one
// struct per schema in api/gen/openapi.json, with the wire names as their
// JSON tags. types.gen.go is generated (oapi-codegen, the last step of
// api/generate.go — do not edit it; change the protobuf IDL and run go
// generate ./api). The CLI's API-backed commands build their requests from
// these types, so a renamed field in the contract is a compile error here
// rather than a silently empty wire field.
//
// The gateway's own handlers keep their hand-written structs (api/README.md):
// the contract tests under api/ hold the two together.
package apitypes
