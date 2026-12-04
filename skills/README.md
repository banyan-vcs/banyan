# Skills

`banyan/` is an agent skill for the `banyan` CLI: it lets a coding agent
read and write files, branches, tags and merge requests on a Banyan server
over the REST contract, with no clone and no working tree. It follows the
[Agent Skills](https://agentskills.io) format: a `SKILL.md` with YAML
front matter, and references it points to.

## Install

Copy or link `skills/banyan` into the directory your agent reads
skills from. The convention differs per agent, so check its
documentation; the directory is self-contained, so a copy or a
symbolic link both work.

The skill needs the `banyan` binary on `PATH` and a server to talk to.
`SKILL.md` opens with the three commands that check both.

## Layout

| File | What it is | Kept current by |
|---|---|---|
| `banyan/SKILL.md` | when to use it, how to connect, the command table, the rules | hand |
| `banyan/references/cli.md` | every command with its flags and help | a test |
| `banyan/references/rest.md` | every operation of the contract | a test |
| `banyan/references/recipes.md` | worked sequences | hand |
| `banyan/references/json-and-errors.md` | output modes, jq, exit codes, the error envelope | hand |

The two generated references come from the code: `cli.md` is the cobra
command tree rendered, and `rest.md` an index of `api/gen/openapi.json`.
After changing a command or the contract, rewrite them with

```sh
go test ./internal/cli -run TestSkillReferences -update
```

Without `-update` the same test fails when either file has drifted, which
`go test ./...` runs in CI. A skill in this directory can therefore not
describe a command that is not there.

## Changing the skill

Edit `SKILL.md` and the hand-written references in place; keep to what the
CLI does, and check a claim against `references/cli.md` or a real server
when unsure. The guardrails in `SKILL.md` (ask before merging, never
self-approve, respect branch rules) are deliberate: they are what makes an
agent with write access safe to leave alone.
