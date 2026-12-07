# Recipes

`demo` stands for the repository. `-R demo` is not needed inside a clone,
where the workspace supplies the repository and its branch.

## Check that you can reach the server

```sh
banyan version
banyan whoami
banyan api openapi.json --jq .info.version
```

`whoami` exits 2 with `HTTP_401` when the credential is missing or dead.
`version` exits 0 either way and notes an unreachable server on stderr.

## Mint a token for a script

While holding a write credential:

```sh
export BANYAN_TOKEN=$(banyan token create ci --expires-days 30)
```

The token is the only thing on stdout; its record goes to stderr. A token
never expires unless `--expires-days` says otherwise. `token ls` shows
what exists, `token revoke <hash>` ends one.

## Create a repository and land its first commit

```sh
banyan repo create demo -d "A place for the demo"
printf '# demo\n' > README.md
banyan -R demo file commit -m "first commit" --put README.md=README.md
banyan -R demo log
```

A repository without commits takes its first commit on the default branch;
`-b` gives way to it. On a server that protects every `main` this first
commit is any writer's — there is nothing to protect yet — and the branch
is administrator-only from the second commit on.

## Change a file on a new branch, with no working tree

```sh
banyan -R demo branch ls
banyan -R demo file cat src/app.go > app.go        # read first
$EDITOR app.go                                      # or edit it however you do
banyan -R demo file put src/app.go=app.go -m "guard the empty input" -b fix-typo
printf 'and a note\n' >> NOTES.md
banyan -R demo file commit -m "add a note" --put NOTES.md=NOTES.md -b fix-typo
banyan -R demo show
```

`-b` created `fix-typo` at the default head and put the first commit
there. The second write says `-b fix-typo` again, as every write must:
without it the commit would go to the default branch. The name has no
slash: branch names are one segment. Both commits are authored as the
account behind the credential.

## Commit several changes at once

```sh
banyan -R demo file commit -m "move the parser into its own package" -b fix-typo \
  --put internal/parser.go=parser.go --rm cmd/parse.go --mv docs/parsing.md=docs/parser.md
```

One commit, one compare-and-swap. Doing this as three commits invites two
conflicts.

## Delete a file, or move one

```sh
banyan -R demo file rm old/notes.txt -m "drop the stale notes" -b fix-typo
banyan -R demo file mv config/settings.go=config/settings_test.go -m "the test belongs beside it" -b fix-typo
```

A move copies the blob to the new path and deletes the old one, so it moves
a file only. To move a directory, move its files. A removal that names a
path the branch does not have is refused — 400 `INVALID_ARG`, exit code 2 —
so `file ls` first when in doubt; nothing lands on a refusal.

## Read history

```sh
banyan -R demo log -n 20
banyan -R demo log src/app.go                   # the commits that touched this path
banyan -R demo log --rev v1.0 -n 5              # the history up to a tag
banyan -R demo show                             # the tip: its message and patch
banyan -R demo show 3f2a1b                      # a short oid works when it is unique
banyan -R demo show v1.1                        # an annotated tag, then the commit it names
banyan -R demo diff main..fix-typo
banyan -R demo diff v1.0..v1.1 --path src/
banyan -R demo blame src/app.go
banyan -R demo cat v1.0:src/app.go               # a file as of a tag
banyan -R demo file cat src/app.go --rev 3f2a1b  # or as of any commit
```

## Check with a real clone

```sh
git clone http://<user>:<token>@<host>/r/demo.git check   # the token is the password
```

`<user>` is the token's account (`whoami`). The URL, token included, lands
in `check/.git/config`; when the token must not touch the disk, send it as
a header instead (SKILL.md, rule 7). `git log`, `git tag -l` and the files
should agree with what the CLI answered.

## Branches and tags

```sh
banyan -R demo branch create fix-typo               # at the default branch's head
banyan -R demo branch create explore --from v1.0
banyan -R demo branch rename fix-typo fix-typo-in-parser
banyan -R demo tag create v1.1 -m "Release 1.1" --at main
banyan -R demo tag ls
banyan -R demo branch delete fix-typo              # once its merge request is merged
```

`rename` is two writes, the new branch first. The default branch cannot be
renamed — its name is the repository's HEAD. Deleting it needs `--force`,
which the server insists on whatever its authorization setup: ask whoever
owns the repository first.

## Open a merge request and watch it

```sh
banyan -R demo merge-request open fix-typo main "Guard the empty input" -d "Found while reading #12."
banyan -R demo merge-request show 1
```

`show` says whether the merge would go through, which paths conflict, how
many approvals stand against how many are needed, and who is blocking.
`open` prints the link on the web console the server advertises, else on
the API server's own origin.

## Review a merge request

```sh
banyan -R demo merge-request diff 1
banyan -R demo merge-request comment 1 "this returns nil on an empty slice" --path src/app.go --side new --line 42
banyan -R demo merge-request review 1 request-changes "one more case below"
banyan -R demo merge-request comments 1
banyan -R demo merge-request resolve 1 2
banyan -R demo merge-request review 1 approve "ship it"
```

Comment ids are per merge request and count up; `comments` shows them.
`resolve` takes a thread head, never a reply. A `request-changes` verdict
blocks the merge until the same reviewer approves. The author of a merge
request cannot review their own verdicts.

## Merge (after asking)

```sh
banyan -R demo merge-request merge 1 -m "Merge fix-typo"
banyan -R demo branch delete fix-typo
```

A 409 here means a gate holds: `show` says which. Once more, only after
reading it. The merge lands on the target as a single-parent commit, not a
two-parent merge: `git log --graph` shows a straight line.

## A conflict while writing

```sh
banyan -R demo file put src/app.go=app.go -m "guard the empty input" -b fix-typo
# error: CONFLICT_BASE_MOVED: base moved        (exit 1)
banyan -R demo log -n 3
banyan -R demo file cat src/app.go --rev fix-typo > app.go   # redo the change on the new head
banyan -R demo file put src/app.go=app.go -m "guard the empty input" -b fix-typo
```

## Work inside one directory

```sh
banyan -R demo --subtree /docs file ls
banyan -R demo --subtree /docs file commit -m "describe the flags" --put cli.md=cli.md -b docs-cli
```

Paths are relative to that directory, and the commit lands on the
directory's own timeline.

## A repository, its metadata and its people

```sh
banyan repo ls
banyan -R demo repo show
banyan -R demo repo edit --description "The demo, revised"
banyan -R demo repo members
banyan -R demo repo member add mole --rank developer
banyan group create platform -d "platform tooling"
banyan -R demo repo edit --group platform
```

`repo delete <repo>` removes a repository for good — its refs, merge
requests, rules, members and stored objects — and only an administrator's
credential can call it. Ask first, and spell the name back in the question.

The membership writes are not any writer's: `repo member add|remove` and
`repo edit --group` take the repository's owner — whoever created it, or a
member of owner rank — or a service administrator, and `group member` takes
the group's creator or a service administrator. `FORBIDDEN` on one of these
means the credential is none of these; `repo members` still lists the table
to any member.

## Which merge requests wait, across every repository

```sh
banyan merge-request ls open
banyan merge-request ls open --jq '.merge_requests[] | select(.author != "mole") | "\(.repo)!\(.iid) \(.title)"'
```

## A raw call when no verb covers it

```sh
banyan api repos/demo/branch-rules
banyan api -X PUT repos/demo/branch-rules/main -f level=merge-request-only -F approvals=2   # the two-level shorthand
banyan api -X PUT repos/demo/branch-rules/main -f direct_push=developer -F force_push=true -F approvals=0
banyan api -X PATCH repos/demo/branch-rules/main -F approvals=2                              # only what it names
banyan api -X PUT "repos/demo/branch-rules/main?sub=/lib" -f direct_push=none                 # a directory's own timeline
banyan api -X DELETE auth/tokens/<hash>
banyan api -X GET objects -f repo=demo -f oid=<oid>       # fields on a GET ride the query string
```

`references/rest.md` lists every operation with its parameters and body.
Without `-X`, fields make a call a POST, and the CLI says so on stderr:
check the method there first, since one path can answer GET and POST with
two different operations.
