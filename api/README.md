# api: the HTTP contract

The protobuf IDL under `proto/banyan/v1` is the public HTTP contract of a
banyan server. `gen/openapi.json` is generated from it, and the gateway
serves it anonymously at `/api/v1/openapi.json`. The CLI's Go types in
`internal/apitypes` are generated from the JSON in the same run. The IDL
is the contract; nothing under `gen/` and nothing named `*.gen.go` is
written by hand.

## Change the contract

1. Edit the IDL under `proto/banyan/v1`.
2. From the repository root, run `go generate ./api`.
3. Commit the IDL together with `gen/` and
   `internal/apitypes/types.gen.go`.

CI does the same and fails on any diff, so a generated file that was edited
by hand or not regenerated is caught before a merge. `buf breaking` compares
the module against the merge target once that branch carries it: removing a
field, an operation or an enum value, or changing a path, fails the job. A
change that has to break clients opens `banyan.v2` next to `banyan.v1`.

No protoc and no plugin on the PATH: every step is `go run module@version`,
pinned in `generate.go` (buf, oapi-codegen) and `buf.gen.yaml`
(protoc-gen-openapiv3). The modules are fetched through the Go module proxy
and verified against the checksum database like any dependency. The first
run downloads them; after that a regeneration takes about half a minute.

## The chain

    buf generate        proto → gen/raw/<package>/<file>.openapi.json
    tools/openapinorm   per-file documents → gen/openapi.json
    oapi-codegen        gen/openapi.json → internal/apitypes/types.gen.go

protoc-gen-openapiv3 (grpc-gateway v2.34.0, labelled alpha by its authors)
emits OpenAPI 3.1: one document per proto file that has HTTP bindings, in
the shape protojson would put on the wire. The server answers with Go's
`encoding/json` from hand-written structs and has a history of its own: field
names mix snake_case and lowerCamelCase, 64-bit integers are numbers, enum
values are lowercase words. The normalizer reconciles the two.

oapi-codegen (v2.9.0) reads the normalized document last and writes one Go
struct per component schema, the wire names as JSON tags, into package
`apitypes`. The CLI's API-backed commands build their requests from these
types (docs/client/cli.md §5b), so a field the contract renames stops
compiling instead of going out empty. Only the types are generated: the
server keeps its hand-written structs. The config is
`internal/apitypes/oapi-codegen.yaml`; `skip-prune` is on because the CLI
picks types by hand and there are no generated operations for the pruner to
follow.

The normalizer has no judgement of its own. Each rule is deterministic and
unit-tested, and where the IDL leaves a choice the normalizer fails rather
than picking a winner.

## What the normalizer does

| Rule | From | To |
|---|---|---|
| Merge | one document per proto file | one document; the root file's `info` and tags lead |
| Requests | request body schema inline at the operation | the component `<Rpc>Request`, referenced by the operation |
| Names | `banyan.v1.Foo` | `Foo`, in component names and in every `$ref` |
| Integers | 64-bit integers typed `string` | `integer` |
| Enums | `TOKEN_SCOPE_READ` | `read` |
| Security | nothing on most operations | every operation carries its requirement |
| Errors | the codes the IDL names | plus `401` on authenticated operations, `403` on gateway writes and `default` on all |
| Success | the generator's `200` | replaced when the IDL declares `201`, `202` or a redirect |
| Raw bodies | `google.api.HttpBody` as `content: {"*/*": {}}` | the media type named by `x-banyan-body` |
| Tier | `x-banyan-tier` on the document | on each path item |
| Text | comment lines as written | summaries on one line, descriptions as paragraphs |

Details the table cannot hold:

- The root is the one file whose `openapiv3_document` carries
  `info.description` (`meta.proto`). Its tags come first; the rest follow by
  file name.
- A request schema is named after the rpc: `rpc Foo(FooRequest)` becomes the
  component `FooRequest`. buf lint enforces the naming, so the generated name
  is the proto message's name.
- An operation may split its request instead: `body: "settings"` puts one
  field of the request message on the wire as the body, and the rest of the
  fields ride the path and the query string. The body keeps its message's
  name (`BranchRuleWrite`); the request message itself never shows in the
  document. The contract test accepts a body not named after an rpc only
  where the operation takes query parameters, which is the document's own
  evidence of a split request.
- An enum member is `<ENUM_NAME>_<VALUE>` in UPPER_SNAKE. The normalizer
  strips the enum name's prefix, lowercases the rest and turns `_` into `-`
  (`MERGE_REQUEST_STATE_MERGE_REQUEST_ONLY` → `merge-request-only`). An
  acronym run in the enum name is one word (`HTTPVerb` → `HTTP_VERB_`).
- Security resolves in three steps: the operation's own requirement, then
  its proto file's document-level requirement, then the tier default. The
  gateway tier defaults to `basic`; an operation that sets `security: {}` is
  anonymous. The web tier has no default: its files declare what they need.
- `401` is documented without content on the gateway tier, where the body is
  text/plain and the response carries a `WWW-Authenticate: Basic` challenge.
  The web tier answers the `WebErrorResponse` envelope. `default` answers
  `ErrorResponse` on the gateway tier. A code the operation declared itself
  keeps its own wording. Both envelopes are messages in the IDL.
- `403` is documented on every authenticated gateway write: each one passes
  a rank gate before it reaches its handler. A read may be refused too, by a
  subtree access rule; `default` covers that.
- An operation that declares `201`, `202` or a redirect loses the `200` the
  generator emits by default. An `HttpBody` response without a `200` needs
  no `x-banyan-body`: a redirect has no body to type.
- An `x-banyan-body` of `application/json` yields a free-form schema,
  `text/*` a string, anything else a binary string.
- `x-banyan-optional-body` on an operation marks its request body optional.
  The generator marks every request body required, which is right for the
  handlers that use `decodeBody`; the few that accept an absent body say so.
- Indented lines in a comment pass through verbatim, as in Go doc comments,
  so a code example survives.

The merge fails on: `info.description` in two files; the same schema,
security scheme or tag defined differently in two files; one operation
declared in two files (different methods of one path are fine, they become
one path item); one path on two tiers; two operations deriving the same
request schema with different bodies; a request body whose operationId names
no rpc; an enum member without its prefix; a `$ref` to a missing component;
`x-banyan-body` on a response that is not an `HttpBody`, or an `HttpBody`
response without it; `x-banyan-optional-body` on an operation without a
request body; the gateway tier without a `basic` scheme; a web-tier file
without a document-level security requirement.

## Writing the IDL

- `package banyan.v1`. One rpc is one operation; its `google.api.http`
  annotation gives the method, the path and the body. A path parameter that
  spans segments is `{path=**}`. The generator drops the `=**` and writes
  `{path}`, and OpenAPI has no syntax to say it back: state it in the
  field's comment, which becomes the parameter's description.
- Request messages are named after the rpc and response messages describe
  what the handler writes. The server keeps its hand-written structs: pb
  types with protojson would change the wire. So the contract describes the
  handlers instead of generating them, and tests rather than shared types
  hold the two together (docs/operations/testing.md). The CLI is the other
  way round: it owns no structs of its own for the API-backed families and
  compiles against the generated ones.
- Field names are snake_case in proto. Where the server's wire name differs
  (`mustChange`, `addedAt`), declare it with `json_name`. Describe what the
  server answers; do not normalize it.
- A field the handler requires carries
  `(google.api.field_behavior) = REQUIRED`. It becomes the schema's
  `required` list.
- Zero is a real value on the wire (`TOKEN_SCOPE_READ = 0`), so the lint
  rule that demands an `_UNSPECIFIED = 0` member is off.
- `meta.proto` is the document root: `info`, the `basic` security scheme,
  the document-level security requirement and `x-banyan-tier: gateway`. The
  requirement is what makes the generator emit the scheme and the tier at
  all. Other gateway files declare none of these and get the tier default.
- A web-tier file sets `x-banyan-tier: web` and declares its own scheme and
  document-level requirement, because the web tier authenticates with the
  `banyan-sid` cookie, not with Basic.
- One service is one tag: `openapiv3_tag { name: "...", description: "..." }`.
- An operation whose handler answers raw bytes or plain text returns
  `google.api.HttpBody` and names the media type:
  `extensions: { key: "x-banyan-body", value: { string_value: "text/plain" } }`.
- A named failure is a `responses` entry on the operation with its
  description; the generic `401`, `403` and `default` need no entry. The
  same entries declare a `201`, a `202` or a `302` when the handler answers
  one: the default `200` then steps aside.
- The rpc's leading comment is the operation's summary (first paragraph) and
  description (the rest). Write it for the author of a client. A response
  message's comment becomes the `200` description; a message without one
  reads "A successful response."

## Layout

| File | Holds |
|---|---|
| `common.proto` | the messages more than one service answers: the error envelope, `OkResponse`, `Identity`, `LoginRequest` |
| `meta.proto` | the document root and the capability broadcast |
| `auth.proto` | login check, identity, tokens, SSH keys, password, avatars |
| `repo.proto` | the registry, hierarchy, description, group label, members |
| `ref.proto` | the ref listing and the compare-and-swap |
| `content.proto` | objects, tree, raw files, changeset commit, subtree sync |
| `history.proto` | log, diff, blame |
| `merge_request.proto` | merge requests and branch rules |
| `group.proto` | groups and their members |
| `import.proto` | the gateway's synchronous import |
| `admin.proto` | placement, hooks, subtree access rules, repack, inventories, backup |
| `web.proto` | the web tier: session, import jobs, the CLI login's browser side |
| `tools/openapinorm` | the normalizer between the generator and the committed document |
| `../internal/apitypes` | the Go types the CLI compiles against: `types.gen.go` and its oapi-codegen config |

Two tiers share the one document. Gateway paths are served by `banyan serve`
under `/api/v1`; web paths by `banyan web`, relative to its base path. Each
path item says which with `x-banyan-tier`. The console's static files, the
`/internal/*` plane, git smart HTTP and the gitaly gRPC frontend are not in
the contract.

## Lint

`buf.yaml` runs the STANDARD rules with three exceptions, each for a reason
the wire dictates:

| Excepted rule | Why |
|---|---|
| `ENUM_ZERO_VALUE_SUFFIX` | 0 is a real value on the wire |
| `RPC_REQUEST_RESPONSE_UNIQUE` | wire-shaped messages are shared: `OkResponse` answers many operations, `google.api.HttpBody` too |
| `RPC_RESPONSE_STANDARD_NAME` | same reason: the response is named for its shape |

Request naming is standard and stays linted, because the normalizer derives
the lifted component's name from it.

The vendored directories `proto/google` and `proto/protoc-gen-openapiv3`
are excluded from lint and from the breaking check: they keep their own
layout and change only when the pinned versions do.

## Vendored definitions

| Directory | Source | License |
|---|---|---|
| `proto/google/api` | github.com/googleapis/googleapis at `8630e245fdf1c06def10bc50bbe77ced58ba537c` (`annotations`, `http`, `httpbody`, `field_behavior`) | Apache-2.0; the header is in each file, the text in `proto/google/LICENSE` |
| `proto/protoc-gen-openapiv3/options` | github.com/grpc-ecosystem/grpc-gateway/v2 at v2.34.0 | BSD-3-Clause; `proto/protoc-gen-openapiv3/LICENSE` |

They are copied verbatim so the module compiles without network access to a
second source. To upgrade, copy the files again from the named version and
record the new provenance here.

## Served

`rpc.Server.Register` mounts the document next to the capability
broadcast. It answers the committed bytes with an `ETag` that is the body's
digest and `Cache-Control: no-cache`, so a client revalidates cheaply and
never keeps a contract from an older server build. The web tier's `/api/v1`
proxy forwards it unchanged. The endpoint is anonymous so that a client
can read the contract before it holds a credential.
