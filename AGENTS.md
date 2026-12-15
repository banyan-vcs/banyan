# AGENTS.md — Banyan Working Rules

Banyan: a git-compatible version-control **server** built for large-scale
subtree-parallel iteration in monorepos (design doc `docs/`, current model:
v5, timelines on the write path and weaving on the read path — see
`docs/design/data-model.md` §13).

## Design Goal (top constraint)

**Target git compatibility; the git source is the sole behavioral reference.**

1. Match git behavior, not go-git behavior. When semantics are unclear, read
   the git source (`upload-pack.c` / `receive-pack.c` / `http-backend.c` /
   `Documentation/technical/*.adoc`) — do not guess.
2. Settle disputes with captured reference traffic: a standard git
   `http-backend` behind a tiny CGI shim (kept in the test workspace, dumps
   both directions byte-level) plus `GIT_TRACE_PACKET` on the client side.
   Protocol-level cases replay via hand-crafted pkt-line requests
   (`rawPush` in `integration/`).
3. go-git is a library, not a boundary. It decodes packs
   (`internal/storage/packfile.go`, `shardstore.go`) and is the client
   when banyan talks to another git server (`internal/importer`, the
   gitaly remote mirror); the serving path is banyan's own. Where it falls
   short (protocol v2, server-side filter, deltas), implement against the
   git source instead. Acceptance for any replacement: byte-level
   behavioral parity with git.
4. Advertise only fully implemented capabilities (not advertising a
   capability makes git clients disable or downgrade it). Track accepted
   divergences in `docs/gateway/git-compat.md` §8–§10; register new ones there.

## Conventions

- Build & test: `go build ./... && go test ./...` (integration tests need
  `git` on PATH). Run the server via `go run ./cmd/banyand`.
- Commits: layered (docs → model → storage → gitwire → test), each one
  buildable on its own; the message explains *why* and cites the git-source
  or reference-trace basis.
- Tests: every new capability gets an integration case, registered in the
  matrix in `docs/operations/testing.md`. Prefer blob-hash assertions over worktree diffs
  (line-ending noise). Protocol bugs surface only under the real git CLI.
- Comments: English first, stating constraints the code cannot show.

- HTTP contract: the protobuf IDL under `api/proto/banyan/v1` is the source
  of truth for every `/api/v1` and web-tier operation. Change the IDL first,
  then `go generate ./api` (buf, protoc-gen-openapiv3, the normalizer,
  oapi-codegen) and commit the regenerated `api/gen` and
  `internal/apitypes/types.gen.go`; never edit a generated file by hand — CI
  regenerates and fails on any diff. A breaking change opens `banyan.v2`.
  Conventions: `api/README.md`.

- Agent skill: `skills/banyan` teaches an agent the CLI and the contract.
  Two of its references are generated — `references/cli.md` from the
  command tree, `references/rest.md` from `api/gen/openapi.json`. After
  changing a command or the contract run
  `go test ./internal/cli -run TestSkillReferences -update` and commit the
  result; without `-update` the same test fails on drift. The hand-written
  `SKILL.md` and recipes state what the CLI does: check a claim against a
  real server before adding one.

- `enterprise/` is a SEPARATE Go module under a separate license
  (`enterprise/LICENSE.enterprise`). Dependency direction is one-way:
  enterprise may import the core; the core must never import enterprise
  (and neither may core CI, docs examples, or tests). Keep new commercial
  capabilities inside that module.
