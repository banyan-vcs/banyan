# banyan web

The banyan web console: a React SPA (Vite + TypeScript + react-router +
TanStack Query + highlight.js) served by `banyand web` — the web tier of
the three-layer deployment (web → gateway → storage, `internal/webapp`).
The browser never talks to the gateway directly and never sees a
credential: the web tier keeps sessions in its own database
(sqlite / mysql / postgres) and attaches the session's Authorization
header to every proxied call — pages see exactly what the same user's
git client sees.

```bash
# frontend
npm install
npm run build          # tsc (type-check) + vite build → dist/
npm test               # vitest (parsers, blame/diff, blob rendering)
npm run dev            # vite on :5173, proxying /api to the web tier on :3000

# web tier (from the repo root)
go run ./cmd/banyand web -listen :3000 -gateway http://127.0.0.1:8080 \
  -db sqlite:./web/web.db -dist ./web/dist
```

## The web tier (`banyand web`)

- **Database** (`-db`): `sqlite:<path>` (default), `mysql:<dsn>`,
  `postgres:<dsn>` — every table prefixed `web_`, so the web tier may
  share the gateway's database (the demo compose points both at the same
  sqlite file; WAL + busy_timeout + immediate transactions are the
  multi-process contract, `meta.SQLiteDSN`). Sessions and import history
  survive restarts; still-running imports at boot are marked failed
  ("interrupted").
- **Login**: local form (the gateway's `POST /api/v1/auth/login` stays the
  single check) and OAuth providers — GitHub and any number of GitLab
  instances. Provider config merges from `BANYAN_OAUTH_PROVIDERS` (env
  JSON), `OAUTH_PROVIDERS_FILE` (default `/config/oauth-providers.json`,
  `{"providers":[…]}`), and the two legacy single-GitLab shapes
  (`BANYAN_GITLAB_*` env, `/config/gitlab-oauth.json`) — de-duplicated by
  provider id. Scopes: GitLab `read_api read_repository`, GitHub `repo`
  (private-repo import needs it).
- **Profiles** (`-profile`): `standalone` (default — the full console and
  the single control plane) or `gitlab` (the console narrows to banyan's
  subtree features; GitLab keeps project management and code browsing).
  `/api/mode` advertises `{profile, sso, providers, capabilities}` and the
  SPA renders to that list.
- **Proxy**: `/api/v1/*` and the git ref advertisement
  (`/r/<repo>.git/info/refs`) are forwarded with the session's
  credentials; the path forwarded is BASE_PATH-stripped.
- **Repo import**: `POST /api/imports` (session token or pasted PAT;
  local passwords are never sent to a source host) drives the gateway's
  synchronous import API and tracks the job in `web_imports`;
  `GET /api/imports` lists them.

## Environment (container spellings)

| Variable | Flag | Purpose |
|---|---|---|
| `PORT` | `-listen` | listen port (bare number) |
| `BANYAN_URL` | `-gateway` | the gateway (banyand serve) base URL |
| `BANYAN_WEB_DB` | `-db` | `sqlite:<path>` \| `mysql:<dsn>` \| `postgres:<dsn>` |
| `BANYAN_WEB_PROFILE` | `-profile` | `standalone` \| `gitlab` |
| `DIST_DIR` | `-dist` | the SPA build directory |
| `BASE_PATH` | `-base-path` | mount under a URL prefix (GitLab `/-/banyan`) — stripped at request time; baked into the SPA at build time |
| `BANYAN_OAUTH_PROVIDERS` | — | provider list as env JSON (see above) |
| `OAUTH_PROVIDERS_FILE` | — | provider list file, default `/config/oauth-providers.json` |
| `BANYAN_GITLAB_URL` / `BANYAN_GITLAB_CLIENT_ID` / `BANYAN_GITLAB_CLIENT_SECRET` / `BANYAN_GITLAB_EXTERNAL_URL` | — | legacy single-GitLab provider (the demo provisioning keeps working) |
| `OAUTH_CONFIG_FILE` | — | legacy single-GitLab provider file, default `/config/gitlab-oauth.json` |

## Pages

| Route | What it shows |
|---|---|
| `/login` | a split door: the site's constant-dark sky on the left (brand, the one-key shortcuts), the local form + one button per OAuth provider on the right |
| `/` | the workbench: a stats strip (repositories, open merge requests, groups — what the list endpoints can answer), a search with a recently-updated / by-name sort, and one card per repository (name with its group prefix, description, default branch, relative freshness) |
| `/groups` | every group with its member repositories and deletion |
| `/groups/:name` | one group: the member table (what labeled repositories inherit — viewer/developer/owner) and the group's repositories |
| `/merge_requests` | the workspace-wide request list (state filter; rows link into the repository's page) |
| `/new?kind=repo\|group` | the topbar "+" target: a blank repository (group required, name, description, optional parent nest), an import from URL (with the job list), or a new group |
| `/r/:repo` or `/r/:group/:project` | every repository page answers both shapes — the group form is the canonical address, the one-level form keeps old links alive; the project segment is the physical id |
| `/r/:repo` (legacy) | branch list (**your** filtered view, parsed from the same ref advertisement git gets) + recent commits + the root README rendered as Markdown (relative images ride `GET /api/v1/repos/<repo>/raw/<path>`, file links open the tree route) |
| `/r/:repo/tree/…` | code browser: lazy one-level directory walk (`GET /api/v1/tree`), file contents with line numbers + syntax highlighting + binary detection + 64 KiB preview cap, branch switcher, blame links |
| `/r/:repo/history/:ref` | the Commits page — branch history with cursor paging and a path filter (the /history URL keeps old links alive) |
| `/r/:repo/commit/:oid` | commit metadata + the unified diff against its first parent |
| `/r/:repo/blame/…` | blame view: single-line attribution per commit run |
| `/r/:repo/branches` | branch management through the same ref CAS a git push rides |
| `/r/:repo/subtrees` | subtree management: directory timelines, branch heads, per-path activity, admin access rules |
| `/r/:repo/-/subtrees/<dir>/…` | a directory's own pages (docs/design/subtree-parity.md §6): the repository's tree, history, branches, blame and merge-request pages rendered inside the directory — the data carries `sub`, the advertisement is the directory's (`/tree/<dir>`), the sidebar carries the directory's destinations and the trail names it. The page segment is the first one named like a page; a URL naming the directory alone lands on its tree. Every directory row of a tree listing and every row of the subtree page link into it |
| `/r/:repo/members` | the repository's member table, a first-class destination: the effective table with inherited rows marked (direct grants strictly above the inherited rank) and the direct add form |
| `/r/:repo/settings` | the settings area's General page: size, description, group label, owner, rename, repack |
| `/r/:repo/settings/branch-protection` | the settings area's Branch Protection page: the force-push switch and the branch rules — four settings on one timeline, each row saved whole; read-only for a developer |
| `/settings/profile` | the settings area's Profile section: the theme (auto / day / night), the language (auto / 中文 / English) and the password change (server-managed accounts; config-file accounts get the explaining refusal — the change ends the session). Behind an administrator's reset every route lands here until a self-chosen password is set (the must-change fence) |
| `/settings/ssh-keys` | the settings area's SSH Keys section: paste one authorized_keys line, list (type / fingerprint / comment / added — the key material never echoes), remove your own. The keys authenticate git-over-SSH as their owner (`ssh://git@host/<repo>.git`) |
| `/settings/tokens` | the settings area's Access Tokens section: mint (plaintext shown exactly once), list your own, list and revoke anyone's with admin |

Groups are organizational containers only (docs/design/data-model.md §15):
they folder the list and nothing else — the repository's physical name and
every URL stay untouched. The theme picker lives in the settings area's
Profile section (the pre-paint snippet in `index.html` still applies the
stored choice before first paint); both three-state pickers label their
first choice "auto" with the explanation in the hint below.

The console is bilingual (Chinese / English). The default follows the
browser's language (`zh*` tags pick Chinese, everything else English); the
picker in the settings area overrides it per browser (`localStorage
"banyan.locale"`, with "auto" stored by removing the key — the theme's
pattern). The dictionary is English-source-as-key: the English text is its
own fallback and `zh.ts` is the only table, so a missing entry degrades to
English instead of breaking; a vitest pins both placeholder parity and
that every static call-site key carries a zh entry. Menus and headings
wear Title Case (Repositories, Merge Requests, Access Tokens), acronyms
keep their caps (SSH Keys); labels, buttons and table columns stay
sentence case.

The chrome: the avatar at the top bar's right end opens the account menu
(click or right-click — identity, Settings, Log Out). The sidebar
is contextual, one group at a time: the workspace pages carry the three
global destinations (Repositories, Groups, Merge Requests) with one-key
shortcuts; inside /r/&lt;repo&gt; it carries only that repository's
navigation (Overview, Code, Commits, Branches, Merge Requests, Members,
Subtrees, Settings) — the breadcrumb atop the content is the way back
out, and it starts at the group (group / repo; groupless repos show the
repo alone; the merge-request pages append their section —
group / repo / Merge Requests / !iid); under /r/&lt;repo&gt;/settings
and /settings the sidebar swaps to those areas' own sections (General /
Branch Protection, Profile / SSH Keys / Access Tokens — the breadcrumb
or the brand link leads back out). The fold control sits at the sidebar's
bottom edge;
`[` works everywhere (plain keys only — never while typing, never with
modifiers; R/G/M stay live on repository and settings pages too).
⌘K / Ctrl+K opens the command palette over any page: jump to a
repository or a merge request, create a repository, cycle the theme
(auto → day → night → auto, the stored choice).

In the `gitlab` profile the SPA narrows to the repositories list and each
repo's subtree pages; login is the GitLab provider only.
