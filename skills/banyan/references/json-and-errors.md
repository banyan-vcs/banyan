# Output, JSON and errors

## Three ways an answer can come back

| Mode | Flag | What you get |
|---|---|---|
| text | (default) | one line per item, tabs between fields; notes on stderr |
| JSON | `--json` | the server's answer, indented, as it came |
| filtered | `--jq '<expr>'` | the jq program over the answer: a string prints raw, each other result on its own line |

- A command that is one call prints the server's answer under `--json`. A
  command that assembles its answer (`show`, `blame`, `branch ls --json`)
  prints what it assembled, which is JSON as well.
- `diff`, `cat`, `file cat`, `blame --raw` and `merge-request diff` are
  bytes. `--json` leaves them alone; `--jq` runs over the whole body as one
  string: `--jq length`, `--jq 'split("\n") | length'`.
- Numbers keep their digits: a 64-bit id or an oid passes through `--jq`
  as it came.
- `--jq` is compiled before any request is sent. A typo is exit 2, and the
  write it was going to filter never happens.
- Field names are the server's: `snake_case` and `lowerCamelCase` both
  occur (`source_head` and `defaultBranch`). Read once with `--json` before
  writing a filter. `iid` is a number; `repo`, `source` and `target` are
  strings.

Filters that come up often:

```sh
banyan -R demo branch ls --json --jq '.[].name'                       # one name per line
banyan -R demo file ls --json --jq '[.entries[].name] | sort | join(",")'
banyan -R demo log -n 5 --json --jq '.entries[] | [.oid[0:8], .subject] | @tsv'
banyan merge-request ls open --jq '.merge_requests[] | "\(.repo)!\(.iid) \(.title)"'
banyan -R demo merge-request show 3 --jq '{mergeable, conflicts, approvals, blocking}'
banyan -R demo merge-request comments 3 --jq '[.comments[] | select(.parent_id == null) | .id]'   # thread heads: comments and review verdicts alike
banyan -R demo merge-request comments 3 --jq '[.comments[] | select(.path != null and .resolved == false) | .id]'   # anchored threads still open
```

A review verdict is a comment of its own (`kind: review`, no `parent_id`);
only a reply carries `parent_id`, the head it answers.

## Exit codes

| Code | Meaning | What to do |
|---|---|---|
| 0 | ok | read the answer |
| 1 | conflict: the server refused a write because the state moved or a gate holds (HTTP 409, a `CONFLICT_*` code) | read again, redo the change, retry; after three, stop and report |
| 2 | usage or server error: a bad argument (nothing was sent), another 4xx, a 5xx | the message says which; fix the call |
| 3 | network: the server could not be reached | check `--server` and `BANYAN_SERVER`; retry later |

## The error envelope

A JSON endpoint answers a failure as

```json
{"error": {"code": "CONFLICT_BASE_MOVED", "message": "base moved", "data": {"head": "…"}}}
```

and the CLI prints `error: <code>: <message>` on stderr. A 401 from the git
plane is plain text and prints as `error: HTTP_401: authentication
required`.

| Code | Where | Why | Next |
|---|---|---|---|
| `CONFLICT_BASE_MOVED` | a `file` write | the branch head moved since it was read | `log -n 3`, redo the change on the new head |
| `CONFLICT_REF_CAS` | `branch` / `tag` create and delete | the ref is not at the head you listed | `branch ls` again |
| `CONFLICT_MERGE_REQUEST` | `merge-request merge` | approvals short, a reviewer blocks, the trees conflict, or the target moved | `merge-request show <iid>` |
| `CONFLICT_REPO_NAME` | `repo create`, `repo rename` | a repository of that name exists, or a rename retired the name | `repo ls`; pick another name — not a retry |
| `CONFLICT_REPO_RENAMING` | any write, `repo delete` | a rename of the repository is in flight; a fence stands over the name until it settles | wait a moment, then the same call again |
| `NOT_FOUND` | anything | no such repository, ref, merge request, token or path; `file ls` on an empty repository. From `api`: a path no operation owns | check the names; `repo ls`, `branch ls`; the endpoint against `references/rest.md` |
| `INVALID_ARG` | anything | malformed input: a bad iid, a reply named where a thread head is wanted, a key or a hook that does not validate, a removal that names no path the branch has | fix the arguments |
| `FORCE_REQUIRED` | `branch delete`, `POST /api/v1/refs` | the request did not say `force` and either deletes the repository's default branch or rewrites or deletes a branch under a rule | nothing was written; `--force` goes through with it — a deleted default branch leaves a clone answering empty, a rewritten branch loses the commits it dropped |
| `BRANCH_PROTECTED` | `branch` create and delete, `file commit`, `sync`, `POST /api/v1/refs` | a branch rule refused the write; `data` names the repository, the ref, the anchor and the row that refused — `merge-request-required`, `force-push-blocked`, `delete-blocked` or `delete-rewrites` | `branch rule ls`; open a merge request, revert instead of rewinding, or ask for the rule's leave |
| `FORBIDDEN` | a write | the credential lacks the rank or the scope | `whoami`; ask for a token with more scope |
| `UNAUTHORIZED`, `HTTP_401` | anything | no credential, a revoked one, or a wrong `BANYAN_USER` pin | set `BANYAN_TOKEN` |
| `PASSWORD_CHANGE_REQUIRED` | minting | the account still owes a password an administrator reset | `user password` |
| `HTTP_404` | `api` | a path outside `/api/v1` that nothing serves; a wrong method on a route reads as `INVALID_ARG` or 405 | `references/rest.md` |

A write that answers `BRANCH_PROTECTED` is a protection rule: the message
says which row refused — open a merge request, the deletion is blocked, the
rewind (`non-fast-forward: update would rewind the timeline`), or the
deletion that would let the branch be rebuilt from another history
(`delete-rewrites`: with force pushes off, a developer who may delete the
branch and push it directly does not delete it) — and `data.reason` says it
as a value. `branch rule ls` shows the settings every ruled branch has, one
line each: the timeline, the branch, and the four settings.

## Retry discipline

Only exit 1 is worth a retry, and only after reading again. Exit 2 does not
change by itself; exit 3 is worth a pause, not a loop. Never loop a write
blindly: each attempt is a fresh compare-and-swap, and a loop that ignores
the conflict it was handed is how two writers overwrite each other's work.
