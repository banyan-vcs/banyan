---
name: banyan
description: Operate a Banyan code host with the banyan CLI over its REST API - read and write files, branches, tags and merge requests without a working tree, review and merge, manage tokens and SSH keys, and call any documented endpoint. Use when a task mentions Banyan, a banyan server or repository, or asks to commit, branch, tag, open or review a merge request, or script against a Banyan API. Covers non-interactive token auth for agents and CI.
license: MIT
compatibility: The banyan CLI of 2026-12 or later, and a server that serves its REST contract at /api/v1. POSIX shell or Git Bash. git and jq are optional, for checking results.
---

# Banyan from the command line

Banyan is a git server where every directory can be its own timeline. The
`banyan` CLI drives its REST contract directly: most commands need no clone
and no working tree, which suits an agent that changes a few files, opens a
merge request and reads the discussion back.

## Start here

Three commands tell you where you are and as whom. Run them before
anything else.

```sh
banyan version                            # the client's build; the server's protocol when one is reachable
banyan whoami                             # the account behind the credential
banyan api openapi.json --jq .info.version
```

**Server.** `--server <url>` wins; then the server named by a `-R` clone
URL; then the enclosing workspace, `BANYAN_SERVER`, and the logged-in
default host. In a script, set `BANYAN_SERVER` once.

**Credential.** `BANYAN_TOKEN` in the environment carries a personal access
token and is never written to disk. `BANYAN_USER` is optional and only pins
the account (a wrong pin is rejected). Without the variable the CLI uses a
stored login session, or the `user:token` of a clone URL. A token comes from
an administrator, or from `banyan token create <name>` while you hold a
write credential.

**Repository.** `-R <repo>` names one; `-R http://host/r/<repo>` names the
server as well. `--subtree /dir` roots every path at that directory. Inside
a `banyan clone` all of these default to the workspace.

## Find the command

Read:

| To | Run |
|---|---|
| List a directory | `banyan -R demo file ls [path] [--rev <rev>]` |
| Read a file | `banyan -R demo file cat <path> [--rev <rev>]` (the bytes as they are) |
| See the history | `banyan -R demo log [path] [-n N] [--rev <rev>]` |
| See one commit | `banyan -R demo show [<rev>]`; an annotated tag: the tag, then the commit it names |
| Diff two revisions | `banyan -R demo diff <from>..<to> [--path <p>]` |
| Who wrote a line | `banyan -R demo blame <path> [--rev <rev>]` |
| Is it mergeable | `banyan -R demo merge-request show <iid>` |

A revision is a branch's name, a tag's name, a commit's id or an
abbreviation of one: `file cat CHANGELOG --rev v1.0` reads the file as of
the release, `log --rev v1.0` the history up to it.

Write:

| To | Run |
|---|---|
| Put a local file | `banyan -R demo file put <path>=<local> -m "<message>" [-b <branch>]` |
| Remove, move | `banyan -R demo file rm <path> -m "<message>"`, `file mv <from>=<to> -m "<message>"` |
| Several changes as one commit | `banyan -R demo file commit -m "<message>" --put a=local --rm b --mv c=d` |

Branches, tags and their rules:

| To | Run |
|---|---|
| Branches | `banyan -R demo branch` (bare lists), `branch create <name> [--from <rev>]`, `branch delete <name>`, `branch rename <old> <new>` |
| A directory's branches | the same with `--subtree /dir` — or inside a subtree clone, where the workspace's subtree is meant. They act on that directory's branches: each root branch's view there, and the directory's own. A root branch is listed there too but is the root's to create over, rename or delete: `SHARED_BRANCH`, exit 2 |
| Tags | `banyan -R demo tag`, `tag create <name> [-m "<message>"] [--at <rev>]`, `tag delete <name>` |
| Protection | `banyan -R demo branch rule ls`, `rule set <branch> [--direct-push none\|owner\|developer] [--delete …] [--force-push] [--approvals N] [--sub /dir]`, `rule edit <branch>`, `rule delete <branch>` |

Merge requests:

| To | Run |
|---|---|
| Open | `banyan -R demo merge-request open <source> <target> <title> [-d "<text>"]` (prints `!<iid> <url>`) |
| List | `banyan -R demo merge-request ls [open\|merged\|closed]`; without `-R`, every repository's |
| A directory's merge requests | the same with `--subtree /dir` — or inside a subtree clone. `open` reads both branches there; `ls` lists that directory's alone, and a list that spans the repository prefixes each with its directory (`/lib!1`). The verbs that take an IID need no flag: the request carries its own directory |
| State | `merge-request show <iid>`: mergeable, conflicts, approvals, who blocks |
| Discuss | `comments <iid>`, `comment <iid> "<body>" [--path <p> --side old\|new --line N] [--reply <id>]` |
| Review | `review <iid> approve\|request-changes\|comment ["<body>"]`, `approve <iid>`, `unapprove <iid>` |
| Threads | `resolve <iid> <id>`, `unresolve <iid> <id>` |
| The patch | `diff <iid> [--path <p>]` |
| Finish | `merge <iid> [-m "<message>"]`, `close <iid>`, `reopen <iid>` |

`open` prints the link on the web console the server advertises, or on the
API server's own origin when it advertises none. A merge lands on the
target as a single-parent commit, not a two-parent merge: `git log --graph`
shows a straight line, with the request's author and the merger as
committer. `show <iid>` names the commit.

Repositories, groups, credentials:

| To | Run |
|---|---|
| Repositories | `banyan repo`, `repo create <name> [-d "<text>"] [--parent <repo>] [--group <name>]`, or from a remote the server fetches: `repo create [name] --import <http(s) url> [--authorization <header>]` (`-` reads the header from stdin), `repo show`, `repo edit`, `repo rename <old> <new>`, `repo members`, `repo member add\|remove [repo] <user>`, `repo force-push [repo] [--on\|--off]`, `repo placement [repo] [--replicas N]` (members read both; turning them is an administrator's) |
| Groups | `banyan group ls\|create\|delete\|members`, `group member add\|remove <name> <user>` |
| Tokens | `banyan token ls [--all]`, `token create <name> [--scope read\|write\|admin] [--expires-days N]`, `token revoke <hash>` |
| SSH keys | `banyan ssh-key ls`, `ssh-key add [key]`, `ssh-key rm <fingerprint>` |
| Passwords | `banyan user password`, `user reset-password <name>` (an administrator's) |
| Avatars | `banyan user avatar [name]` (your own when no name), `user avatar set [url]` (no URL clears it; `-` reads the URL from stdin; only accounts in the account table have one) |
| Receive hooks | `banyan hook ls [repo]`, `hook set [repo] <id> --url <http(s) url> [--event pre-receive\|update\|post-receive] [--dir <dir>] [--secret <s>]`, `hook delete [repo] <id>` (the repository owner's or an administrator's) |
| Directory access | `banyan access ls [repo]`, `access set [repo] </path> <user> [<user>…]`, `access delete [repo] </path>` (the repository owner's or an administrator's). In Git Bash set `MSYS_NO_PATHCONV=1`, or `/path` arrives rewritten and is refused |
| Operations | `banyan admin nodes`, `admin timelines [repo]`, `admin subtrees [repo]`, `admin repack [repo] [--min-packs N]`, `admin backup <path-on-the-server>` (`nodes`, `repack`, `backup` are an administrator's; `repack` and `backup` wait for the server without a timeout) |

A member table is not any writer's to change. `repo member`,
`repo edit --group` and `repo edit --owner` take the repository's owner —
whoever created it, or a member of owner rank — or a service
administrator, and a repository that names no owner takes its first one
from an administrator; `group member` and `group delete` take the
group's creator or a service administrator. Anyone else gets `FORBIDDEN`,
and so does an owner on a `read` token.

Every command with its flags is in `references/cli.md`; worked sequences
are in `references/recipes.md`.

## Read the answer

- Text by default: one line per item, tabs between fields; notes go to
  stderr.
- `--json` prints the server's answer, indented, as it came.
- `--jq '<expr>'` filters it: a string prints raw, every other result on
  its own line, and 64-bit ids keep their digits. It is compiled before
  anything is sent, so a typo writes nothing.
- Field names are the server's, where `snake_case` and `lowerCamelCase`
  both occur. Look once with `--json` before writing a filter.
- `diff`, `cat`, `file cat`, `blame --raw` and `merge-request diff` are
  bytes: `--jq` sees the whole body as one string.
- A slow command reports on stderr while it works, named after itself:
  `clone: receiving objects 456 of 1,234 objects (36%) · 5s`, repeated as a
  heartbeat, and `note: stopped while …` before the error when it fails
  there. stdout is unaffected. `BANYAN_PROGRESS=never` silences it;
  `always` shows every step at once.

Exit codes: `0` ok, `1` conflict, `2` usage or server error, `3` network.
A failure prints `error: <CODE>: <message>`. The codes and what to do about
them are in `references/json-and-errors.md`.

## Rules that keep a write safe

1. Writes compare and swap. A `file` write, and a `branch` or `tag` create
   or delete, carries the head it just read. If someone moved it in
   between, the server answers 409 and the CLI exits 1; nothing was
   overwritten. On exit 1, read again, redo the change on the new head,
   retry. Three conflicts in a row means someone else is working there:
   stop and say so.
2. One logical change, one commit. Put every `--put`, `--rm` and `--mv` of
   a change into one `file commit`. Each commit is a compare-and-swap of
   its own, so splitting them multiplies the conflicts.
3. Branch and tag names are one segment: `fix-typo`, not `fix/typo`. (A
   branch rule's name may carry slashes.)
4. Every write names its branch with `-b`. A `file` write without `-b`
   lands on the default branch, which is often under a rule and answers
   `BRANCH_PROTECTED`. `-b` creates the branch at the default head when it
   does not exist yet. A repository without commits has no rule: its first
   commit lands on the default branch from any writer — and so does the
   second, until someone sets a rule.
5. A commit is authored as the account behind the token
   (`alice <alice@banyan.local>`), not as the user logged in on the
   machine. `--name` and `--email` on the write say otherwise.
6. Read before you write. `file cat` to a temporary file, edit it, `file
   put` it back. `file mv` moves a file only: a directory is a tree, so
   move its files.
7. Verify after you write: `show` for the tip, `log -n 1`, `file ls`; for
   an annotated tag, `show <tag>`. A `git clone` is the final check when it
   matters: `git clone http://<host>/r/<repo>` takes the same credential
   as a password, `http://<user>:<token>@<host>/r/<repo>` with `<user>` the
   token's account. git keeps that URL in `.git/config`, so for a token
   that must not touch the disk send it as a header:
   `git -c http.extraHeader="Authorization: Basic $(printf '%s' '<user>:<token>' | base64 | tr -d '\n')" clone http://<host>/r/<repo>`.
8. Never self-approve. The author of a merge request cannot approve it or
   request changes on it; a second account has to.
9. Protection is the server's. `branch rule ls` before writing to a branch
   you did not create: a rule on it is what refuses the write. A rule is
   four settings:
   who pushes directly (`none`, `owner` or `developer`), who deletes,
   whether a rewind may land (`force push`), and the approvals a merge
   needs. The default rule is owner / none / off / 1 — the repository
   owner pushes directly and nobody else does, nobody deletes, nobody
   rewinds. Under any rule the change arrives as a merge request that any
   developer merges once its approvals stand, and a service administrator
   is above the rule. `branch rule set` writes the whole rule, so a
   setting its flags leave out is back at its default; `branch rule edit`
   changes only what its flags name; `--sub /dir` sets the rule on a
   directory's own timeline — but `none` for the direct push (the
   `merge-request-only` shorthand) belongs on the root timeline alone; the
   CLI refuses the two together. Rules are the repository owner's or a
   service administrator's to change. A rewind of a branch under a
   rule — a `push --force` that moves it to a commit the branch left
   behind — is refused unless the rule allows it, the owner included:
   `non-fast-forward: update would rewind the timeline`. A rule on the
   root's branch covers the branch of that name in every directory of the
   repository — a `/tree/<dir>` clone, the projection ref, a commit or a
   sync with `sub` — and a directory's own rule only adds to it, never
   loosens it. The repository owner is a field of its own: `repo show`
   lists it, and `repo edit --owner <user>` transfers it.

## Ask first

Merging a merge request. Closing or reopening one. Deleting a repository.
Deleting a branch or a tag (the default branch, and any branch with a
rule, need `--force`; that pause is meant).
Writing to the default branch, or to any branch with a rule. Changing or
removing a branch rule. Transferring the repository owner. Minting a
token with the `admin` scope or without
an expiry. Revoking a token you did not create. Changing a password. Say
what is about to happen, then wait for the answer.

Never print a token into a transcript that will be shared, and never write
one to a file. Passwords given as `--current` and `--next` are visible in
the process list: prefer a token, or the terminal prompt.

## When there is no verb

`banyan api` sends any request the contract describes:

```sh
banyan api repos/demo/branch-rules                       # GET, path relative to /api/v1
banyan api -X PUT repos/demo/branch-rules/main -f level=protected -F approvals=0
banyan api -X POST repos/demo/merge-requests -f source=feat -f target=main -f title="Feat" --jq .iid
```

`-f` is a string field and `-F` a typed one (a JSON value, or `@file`);
on GET and HEAD they ride the query string, elsewhere the JSON body.
With `-f`, `-F` or `--input` and no `-X`, the call is a POST, and the CLI
says so on stderr. Check the method in `references/rest.md` first: one path
often answers GET and POST with two different operations (`objects` does),
and the wrong one's answer looks like a right one.
`--input <file|->` sends a body as it is, `-i` prints the status and
headers first. `references/rest.md` lists every operation with its
parameters, body and answers; `banyan api openapi.json` is the document
itself, field by field.

## What the CLI does not do

It resolves no merge conflicts: when `merge-request show` lists conflicts,
fix the source branch and commit again, or use the web review's inline
edit. `log <path>` follows a path, not a rename. Nothing here force-pushes
or rewrites history.

## References

- `references/cli.md`: every command, its flags and help (kept current by a
  test).
- `references/rest.md`: every operation of the contract (kept current by a
  test).
- `references/recipes.md`: sequences from start to finish.
- `references/json-and-errors.md`: output modes, jq, exit codes, the error
  envelope.
