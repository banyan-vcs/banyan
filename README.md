<p align="center"><img src="docs/assets/avatar.png" width="120" alt="banyan" /></p>

# Banyan

**English** | [简体中文](README.zh-CN.md)

A git server for large monorepos. Clients stay on standard git: banyan
replaces the server behind the protocol and gives every directory a history
of its own.

> The name comes from the banyan tree (榕树， "one tree becomes a forest"):
> the trunk is the root timeline; the aerial roots are directory timelines —
> each an independent repo, all anchored to the same tree.

## Problems it solves

Three things get hard when a git repository grows:

- Big repositories are expensive to clone. An Android-scale monorepo is
  tens of gigabytes and millions of objects. Shallow, sparse and partial
  clone soften this; "reachable means cloned" is still the rule underneath.
- Permissions stop at the repository. A monorepo needs access control per
  directory: team boundaries, compliance, contractors. Git has no such
  notion, and splitting the monorepo into many repositories gives up what a
  monorepo is for.
- Writers queue on one reference. AI agents push every few minutes, and
  git's centralized refs answer with push locks, full negotiation and
  force-push cascades.

## The design

Three decisions answer them:

1. Every directory has its own **timeline**. A commit belongs to a
   directory, so any subdirectory is a complete repository and a permission
   boundary is a timeline boundary.
2. A push writes one timeline. Writers in different directories never block
   each other; the root repository is **woven on read**, its history
   assembled linearly and never merged on write.
3. Pack shards are immutable and metadata is central. Shards are
   content-addressed and replicated across storage nodes; the
   **refs service** is the only serialization point. The bytes need no
   consensus protocol, and storage grows by adding nodes.

<p align="center">
  <img src="docs/assets/architecture-simple.svg" width="800" alt="banyan simplified architecture: browsers reach a stateless web tier (banyand web — sign-in, import, capability profiles); git, GitLab and thin-CLI clients go straight to stateless gateways; a refs service as the only serialization point beside scattered pack storage; directory timelines woven into the root repository on read" />
</p>

Thin fronts sit over one protocol-agnostic core: git Smart HTTP v1/v2, SSH,
the gitaly gRPC protocol and a JSON API. The reasoning is in
[docs/design/overview.md](docs/design/overview.md) and
[docs/design/data-model.md](docs/design/data-model.md); where banyan sits
among existing platforms is in
[docs/design/big-picture.md](docs/design/big-picture.md).

## What you get

| Area | What you get |
|---|---|
| [Git clients](docs/gateway/git-compat.md) | `clone / fetch / push` over Smart HTTP v1 and v2 and over SSH; partial and shallow clone; push options |
| [Directory timelines](docs/design/data-model.md) | any directory clones as a complete repository, `/r/{repo}/tree/{subdir}`, with its full history |
| [GitLab on banyan storage](docs/integration/gitaly-compat.md) | the gitaly gRPC protocol, 163 of 163 RPCs; verified against a real GitLab-CE 19.5 |
| [Review](docs/design/merge-requests.md) and [branch rules](docs/design/branch-protection.md) | merge requests with approval, discussion and inline edits; per-branch rules for direct push, deletion, force push and approvals |
| [Access control](docs/gateway/authorization.md) | repository, directory and branch granularity; passwords, tokens, SSH keys, OAuth login, GitLab SSO, Feishu / Lark and WeCom sign-in |
| [Cluster](docs/storage/ha.md) | stateless gateways, one refs service, storage nodes with per-repository replication; a storage node can fail with reads and writes alive |
| [Web tier](docs/web/web-layer.md) and [console](docs/web/console.md) | code browsing, history, diff and blame, merge requests, branch rules, members, tokens, repository import |
| [CLI](docs/client/cli.md), [contract](api/README.md) and [agent skill](skills/README.md) | the thin-workspace CLI `banyan` (no `.git`, history stays on the server); an OpenAPI contract at `/api/v1/openapi.json`; a skill that teaches a coding agent to use it |
| [Agent workflow](docs/design/workflow.md) | `banyan snapshot / stack / sync`: many commits to one directory land without rejecting each other |

## Measured against git

Same machine, against a real `git http-backend`, on git.git itself
(85K commits, 2,031 refs, 324 MiB packs). Method and full tables are in
[docs/operations/performance.md](docs/operations/performance.md) §3b.

| | banyan against git |
|---|---|
| Full clone | 1.13× the bytes, wall time at parity (0.99×) |
| Shallow clone | 0.61× the wall time, 1.08× the bytes |
| Advertisement of all 2,031 refs | 0.99× the bytes |
| Subtree clone, on a real repository | 35% of a full clone's bytes, a shape git does not have |
| Memory | the flagship clone peaks at 2.4 GB heap under a 6 GB soft limit; the pack-serve window is bounded (12.3 MiB peak for a 72 MiB three-pack clone, integration-tested under 64 MiB) |

The full clone streams the consolidated single pack verbatim: no
enumeration, no re-encoding.

## Quick start

One command starts the demo stack; three demo accounts come with it and
data persists in the `banyan-data` volume.

```bash
docker compose up -d
# web UI  http://localhost:8101  (alice / bob / admin, password demo)

git remote add banyan http://admin:demo@localhost:8100/r/demo.git   # the first push creates the repository
git push banyan main

git clone http://alice:demo@localhost:8100/r/demo.git               # the whole repository
git clone http://alice:demo@localhost:8100/r/demo.git/tree/<dir>    # one directory of it
```

Git over SSH listens on port 8102; the throwaway demo keys are in
[demo/ssh/](demo/ssh/). A constrained network builds through a mirror:
`docker compose build --build-arg GOPROXY=https://mirrors.aliyun.com/goproxy/`.
The step-by-step walkthrough, pitfalls included, is
[docs/operations/docker-demo.md](docs/operations/docker-demo.md).

### The cluster

A refs service, four storage nodes and a stateless gateway. Packs scatter
over the nodes with three replicas each; kill a node and reads and writes
continue while the reconciler restores the replica target.

```bash
bash demo/cluster-demo.sh   # push, kill a node, recover, resize the replicas
```

By hand: `docker compose -f docker-compose.cluster.yml up -d`. It shares
port 8100 with the single-node stack, so run one at a time. Design in
[docs/storage/ha.md](docs/storage/ha.md).

### GitLab on banyan storage

A real GitLab whose only gitaly storage node is banyan.

```bash
docker compose -f demo/gitlab/docker-compose.yml up -d   # GitLab-CE 19.5 + banyan (~4 GiB)
demo/gitlab/provision.sh                                  # seed, push, read back
# GitLab UI http://localhost:8180: every git byte lives in banyan
```

Wiring an existing GitLab-CE is
[docs/integration/gitlab-integration.md](docs/integration/gitlab-integration.md).

### From source

```bash
go build ./... && go vet ./... && go test ./...   # integration needs git on PATH
go run ./cmd/banyand -dev -listen 127.0.0.1:8097 -root ./banyan-data -meta sqlite

git remote add banyan http://127.0.0.1:8097/r/myrepo.git   # the first push creates the repository
git push banyan main
git clone http://127.0.0.1:8097/r/myrepo.git/tree/<dir>

go run ./cmd/banyan clone http://127.0.0.1:8097/r/myrepo.git   # thin workspace: no .git, history stays on the server
```

`-dev` is the unauthenticated local mode. Without it a server that faces
clients refuses to start until authentication is configured
([banyan.example.yaml](banyan.example.yaml),
docs/gateway/authorization.md §0).

## Status

191 integration test functions in 13 packages drive the real git CLI
([docs/operations/testing.md](docs/operations/testing.md)); the GitLab rows
were verified against a real GitLab-CE as well
([docs/integration/gitaly-compat.md](docs/integration/gitaly-compat.md) §8).

What is not there yet:

- Push stays on protocol v0; git itself never defined v2 for receive-pack.
  Fetch speaks v2 natively (docs/gateway/git-compat.md §9b).
- `--shallow-since` and `--shallow-exclude` are not offered, and a push from
  a shallow clone is refused (docs/gateway/git-compat.md §8).
- A force push that rewrites a subtree's history is refused unless the
  repository opts in or a branch rule allows it.
- The refs service is a single instance; storage nodes replicate through it.
  Metadata lives in SQLite, MySQL or PostgreSQL, packs on local disks.
- There is no praefect replication protocol: GitLab sees a cluster of one,
  and replication is banyan's own (docs/storage/storage.md).
- banyan is a storage layer, not a DevOps platform. It has what writing
  needs (merge requests, branch rules, a web console) and leaves CI, issues
  and the rest to platforms such as GitLab, which can run on banyan storage.

Milestones and what comes next:
[docs/project/roadmap.md](docs/project/roadmap.md).

## Documentation

[docs/README.md](docs/README.md) indexes every document by what you want
to do. The ones not linked above:

| Document | Read it for |
|---|---|
| [docs/gateway/service-api.md](docs/gateway/service-api.md) | the service layer and how `banyand` assembles its roles |
| [docs/storage/storage.md](docs/storage/storage.md) · [docs/storage/indexing-packing.md](docs/storage/indexing-packing.md) | how packs are stored, indexed and repacked |
| [docs/storage/distribution.md](docs/storage/distribution.md) | how packs spread across the cluster as storage blocks and who holds a replica; access trade-offs for large repositories; how a push enters the cluster |
| [docs/design/derived-data.md](docs/design/derived-data.md) | how answers such as log and blame are derived |
| [docs/operations/performance.md](docs/operations/performance.md) | benchmarks, method and capacity estimates |
| [docs/integration/gitaly-compat.md](docs/integration/gitaly-compat.md) | the gitaly protocol coverage, RPC by RPC |
| [docs/integration/lark-integration.md](docs/integration/lark-integration.md) | Feishu / Lark sign-in, merge-request notifications and approvals from a card: the provider-side checklist, configuration, verification and troubleshooting |
| [docs/integration/wecom-integration.md](docs/integration/wecom-integration.md) | WeCom sign-in, merge-request notifications and an approve link on the message: the provider-side checklist, configuration, verification and troubleshooting |

## Repository layout

```
cmd/banyand/        the server daemon: four serving roles, plus web / console / bench
cmd/banyan/         the thin-workspace CLI
internal/model/     the data model: anchored commit, timeline, assembly, projection
internal/meta/      metadata: memory / SQLite / MySQL / PostgreSQL, refs client, tokens, rules
internal/storage/   the object plane: sharded packs and their indexes, repack
internal/view/      the read-time view engine: weaving, subtree views
internal/gitwire/   git Smart HTTP: upload-pack and receive-pack
internal/gitaly/    the gitaly gRPC frontend (vendored protocol in internal/gitalypb/)
internal/service/   the protocol-agnostic service layer, shared by every front
internal/rpc/       the JSON API (/api/v1)
internal/importer/  server-side fetch from another git server: repository import, gitaly FetchRemote
internal/webapp/    the web tier behind `banyand web`
internal/console/   the control plane behind `banyand console`
web/                the React console
internal/cli/       the CLI's implementation
internal/config/    layered config: defaults, then YAML, then flags
```

## Contributing

The rules are in [AGENTS.md](AGENTS.md). In short: git's source is the
behavioral reference; every commit builds and passes its tests on its own;
a new capability lands with an integration case registered in
[docs/operations/testing.md](docs/operations/testing.md).

Go, no cgo. [go-git](https://github.com/go-git/go-git) is a library here:
it decodes packs and is the client when banyan talks to another git
server. The serving path is banyan's own.

## License

The core is **MIT** ([LICENSE](LICENSE)), everything outside
[enterprise/](enterprise/). Enterprise capabilities are a separate Go
module under [enterprise/LICENSE.enterprise](enterprise/LICENSE.enterprise):
free to modify and test, production use requires a subscription. The core
never imports enterprise; only enterprise imports the core.
