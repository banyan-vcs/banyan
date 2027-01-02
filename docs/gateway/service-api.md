# 服务层抽象与 API 服务层（httpd / Gitaly 双前端）

> 背景（用户决策）：banyand 抽象中间层，前端可插拔——**httpd** 为本地 demo 服务
> （git smart HTTP + `/api/v1` JSON，也是 **CLI 的一等契约**）；另规划 **Gitaly gRPC
> 兼容前端**，使 GitLab 可直接把 banyand 当作底层存储节点。本文设计 CLI 所需的
> API 服务层，命令面见 [cli.md](../client/cli.md)。

## 0. 决策变更记录

docs/design/big-picture.md 初版把 Gitaly RPC 列为非目标（私有契约跟随者风险）。本篇改为**可选、
分阶段兼容**：私有契约的差异与版本漂移被隔离在 gitaly 适配层内，核心服务与
CLI 契约不受影响。协议原生（标准 git 远端）仍是第一优先路线，Gitaly 兼容是
加深 GitLab 集成的第二路线（比 08 §3.2 镜像拓扑更深一层：无需镜像，单真相源）。

## 1. 分层架构与依赖方向

```
 banyan CLI           GitLab(Rails/workhorse)          任意 git 客户端
    │ JSON /api/v1         │ Gitaly gRPC                   │ smart HTTP
┌───▼───────────────┐ ┌────▼──────────────┐        ┌───────▼───────┐
│ rpc（httpd api）   │ │ gitaly 适配        │        │ gitwire        │
└───┬───────────────┘ └────┬──────────────┘        └───────┬───────┘
    │     前端薄层：解析 / 鉴权 / 序列化，零业务逻辑          │
    └────────────────┬───┴───────────────────────────────┘
              ┌─────▼──────────────────────────┐
              │ service 层（Go 接口，协议无关）    │
              │ Repo / Ref / Object / Tree /     │
              │ Commit / History / Admin         │
              └─────┬──────────────────────────┘
                    │
       model / view（v5 装配）/ derived / storage（Meta + Shard）
```

规则：

1. 前端（rpc / gitaly / gitwire）只依赖 service 接口；前端之间零 import；
2. service 只依赖 model/view/derived/storage，协议类型（HTTP/gRPC）不出 service 层；
3. **pack 协议引擎**（现 gitwire 内部的 upload/receive 解析与闭包计算）是可复用
   组件：smart HTTP 与 Gitaly `PostUploadPack`/`PostReceivePack` 共用；
4. **鉴权唯一挂点在 service 边界**（M5 token / 仓库级 scope）：三个前端同权收敛，
   不在各前端重复实现。

## 2. 核心服务接口（internal/service，设计稿）

```go
type RepoService interface {
    Create(ctx, repo string) error                 // M5 建仓收紧后走 scope
    List(ctx) ([]RepoInfo, error)
    Delete(ctx, repo string) error
}

type RefService interface {                        // heads / tags / 任意 refs/<ns>
    List(ctx, repo string) ([]Ref, error)          // name + head OID
    CAS(ctx, repo, name string, old, new OID) error // old=0 创建，new=0 删除
}

type ObjectService interface {
    Get(ctx, repo string, oid OID) (Object, error)          // cat / 回填
    BatchMeta(ctx, repo string, oids []OID) (map[OID]Meta, error)
    Put(ctx, repo string, blobs map[OID][]byte) error       // commit 前置上传
}

type TreeService interface {                       // CLI 取码：薄工作区的根
    Fetch(ctx, repo, sub, rev string, haveTree OID, paths []string) (FetchResult, error)
    // FetchResult = 变更路径上的新树 + 新 blob（≤256KiB 内联，其余列 pending）
}

type CommitService interface {
    Create(ctx, req CommitRequest) (CommitResult, error)
    // req = {repo, sub, base, message, author, changes[{path, blob|delete}]}
    // res = {head, rootView}
    // **发布语义唯一化**：锚定 + 目录时间线 CAS（v5 写路径）只在此实现，
    // receive-pack / CLI commit RPC / Gitaly receive 三处复用。
}

type HistoryService interface {                    // 读侧集中计算
    Log(ctx, repo, rev, path string, n int) ([]CommitInfo, error)
    Commit(ctx, repo, rev string) (CommitInfo, error)   // show 元数据
    Diff(ctx, repo string, from, to, path string) ([]FileDiff, error)
    FileHistory(ctx, repo, path string) ([]PathChange, error)
    Blame(ctx, repo, rev, path string) ([]BlameLine, error)  // M3
}

type AdminService interface {
    Timelines(ctx, repo string) ([]TimelineInfo, error)
    Repack(ctx, repo string, threshold int) (RepackResult, error)
}
```

## 3. CLI API 契约（`/api/v1`，httpd 参考实现）

CLI 的稳定契约是这层 JSON API（版本化 `/api/v1`），与前端启停无关——生产形态
可只开 gitaly 前端，CLI 仍指向任一开启 httpd 的节点。

2026-12-04 起契约的真源是 protobuf IDL（`api/proto/banyan/v1`，流程与写法见
`api/README.md`）：每个操作的路径、请求/响应 schema、鉴权与具名错误码先写进 IDL，
`go generate ./api` 由此生成 OpenAPI 3.1 文档（`api/gen/openapi.json`），网关
匿名下发于 `GET /api/v1/openapi.json`。下表是人工索引，
逐字段口径以生成文档为准。

### 3.1 端点总表（命令 → 端点 → service 方法）

| 命令（docs/client/cli.md） | 端点 | service 方法 | 状态 |
|---|---|---|---|
| API 契约 | `GET /api/v1/openapi.json` | — | **已落地**（2026-12-04：由 IDL 生成的 OpenAPI 3.1，匿名可读、`ETag`=内容摘要、`Cache-Control: no-cache`；api/README.md，T132） |
| clone / fetch / pull | `POST /api/v1/fetch-trees` | Tree.Fetch | **已落地**；`"format":"binz"` = v2 帧（记录级 zlib + `d` 差量记录，docs/client/cli.md §4.4） |
| fetch-objects / cat / restore 回填 | `POST /api/v1/objects`（批量定位）/ `GET /api/v1/objects?repo&oid` | Object.BatchMeta / Get | 批量**已有**，GET **已落地** |
| 大 blob 批量下行（pending 回填） | `POST /api/v1/objects/batch {repo, oids[]}` | Object.Get ×N | **已落地**（2026-11-15；响应=objects 帧 zlib 流，缺失 oid 静默略过——客户端逐 oid 兜底；docs/operations/performance.md §9 D） |
| commit（blob 上传） | `POST /api/v1/objects/content` | Object.Put | **已落地**；`Content-Type: application/x-banyan-objects-1` = 二进制 zlib 帧（JSON 体保留，老客户端不变） |
| raw 文件（README 图片等） | `GET /api/v1/repos/<repo>/raw/<path>?rev=&sub=` | Resolve + Object.Get | **已落地**（2026-11-21；同一 oid 字节、按扩展名给展示 content-type，未知扩展 octet-stream 下载；全部响应 `nosniff`，SVG 加 `Content-Security-Policy: default-src 'none'` 防直航脚本——web 层代理转发该头） |
| 协议能力广播 | `GET /api/v1/proto` | — | **已落地**（2026-11-15；`{"proto":2,"features":[...],"ssh":...,"web":...}`——登录路径地址随能力广播，匿名可读（login 本身需要它）；客户端缓存于 `.banyan/server.json`；404=proto 1。docs/client/cli.md §4.4） |
| CLI 短时会话铸造 | `POST /api/v1/auth/cli-session` | auth.MintSession | **已落地**（2026-11-15，docs/gateway/authorization.md §8a：登录身份 → 为自己铸 12h/write 会话，明文只出现一次；web 控制台 /cli-auth 批准流的调用方。body 可选 `{"label":"<device>"}` 命名设备（吊销可定向）；**write 域才可铸造**——read 凭证 403） |
| 管理员密码重置 | `POST /api/v1/auth/reset-password {user}` | UserStore + auth | **已落地**（2026-11-21，authorization.md §2a：admin 重置表账号，随机密码**明文只在响应出现一次**、旧密码立即失效、must_change 起立——PAT/SSH-key 铸造面 403 直至自助改密；CLI 面 `banyan user reset-password`） |
| 身份自查 | `GET /api/v1/auth/whoami` | Identify + UserStore | **已落地**（2026-11-21：`{user, mustChange}`——web 层 /api/session 折进此位，管理员重置落在已登录浏览器的下一次会话刷新上；没有鉴权服务的服务器答 501 `AUTH_DISABLED`——CLI 取提交作者时会问它，那里原先是 nil 解引用、被兜成 500；`tokens`、`ssh-keys`、`password` 三个自助面是同一处解引用，2026-12-05 起同答 501，四个端点共用一道门 `requireIdentity`（T144）；2027-01-02 起带 `identities[]`——账号绑定的外部身份，没有即空表（§8g）） |
| 外部身份 provider 列表 | `GET /api/v1/auth/sso/providers` | sso.Service | **已落地**（2027-01-02，authorization.md §8g：匿名；答 `{providers:[{id, kind, label, authorizeUrl, clientId, scopes, autoRegister}]}`，不含密钥；没配答空表） |
| 飞书登录换会话 | `POST /api/v1/auth/sso/session` | sso.Service.Login / Create | **已落地**（2027-01-02，§8g：匿名；body `{provider, code, redirectUri?, codeVerifier?}` 或 `{provider, ticket, username?}`。答 `{state: linked\|created\|pending, provider, user, token, expires, ticket, name, suggestedUsername, usernameTaken}`——已绑定签 12h 会话；未绑定时带 `auto_register` 直接建号，否则答 10 分钟票据。提供方拒 401 `SSO_DENIED`、不答 502 `SSO_UNAVAILABLE`、票据坏 400 `SSO_TICKET`、撞名 409 `CONFLICT_SSO_NAME`、票据期间已被绑 409 `CONFLICT_SSO_LINKED`；没配或元数据面缺表 501 `NO_SSO`） |
| 绑定外部身份 | `POST /api/v1/auth/sso/identities` | sso.Service.Link | **已落地**（2027-01-02，§8g：匿名可调，证明对账号的控制——body 带 `password`，或带该用户 write 域的会话（read 凭证 403）；人已属他人 409 `CONFLICT_SSO_LINKED`，凭证不对 401 `INVALID_CREDENTIALS`；成功答该账号的会话） |
| 解绑外部身份 | `DELETE /api/v1/auth/sso/identities/{provider}` | sso.Service.Unlink | **已落地**（2027-01-02，§8g：write 域；解掉自己全部该 provider 的绑定，没有 404 `NOT_FOUND`） |
| 通知测试消息 | `POST /api/v1/notify/test` | notify.Emitter | **已落地**（2027-01-02，§3.4：已认证即可；把测试卡片排给调用者——其账号绑定过的每个应用机器人一条；答 202 `{queued}`，投递是 worker 的事；没配 501 `NO_NOTIFY`） |
| 通知队列 | `GET /api/v1/notify?limit=` | notify（outbox） | **已落地**（2027-01-02，§3.4：管理员；最近行 newest first，`{notifications:[{id, event, repo, iid, sink, receiveId, status, attempts, nextAttempt, created, sentAt, lastError}]}`，不含消息体；`limit` 1–500 缺省 50；元数据面没有队列表 501 `NO_NOTIFY`；CLI `banyan notify ls`） |
| 死信重排 | `POST /api/v1/notify/requeue` | notify（outbox） | **已落地**（2027-01-02，§3.4：管理员；body `{ids?}`——点名 `dead` 行，空即全部 dead 行；没 dead 的行不动，答 `{requeued}`；回去的行立刻到期、尝试次数清零、那一天从头算；没有队列表 501 `NO_NOTIFY`；CLI `banyan notify requeue <id>… \| --all`） |
| commit | `POST /api/v1/commit` | Commit.Create | **已落地**（2026-12-05 起发布时的 CAS 比对建树前读到的存储头：与并发 push 撞上的提交答 409 `CONFLICT_BASE_MOVED`、`data.head` 是此刻的视图头——此前建树后重读一次头再 CAS，撞上的提交落在 push 之上、把它挤出了分支，T148；变更清单里的删除指向基里没有的路径答 400 `INVALID_ARG`，此前静默略过、落一笔空提交，T149） |
| sync | `POST /api/v1/sync` | Timeline.Sync | **已落地**（2026-11-08，docs/design/data-model.md §12 真分叉显式对齐；body `{repo, sub, branch?}`，与 commit 同推送授权门；409 `CONFLICT_SYNC_CONFLICT` 具名提交+路径，400 `SYNC_UNSUPPORTED`=merge 链） |
| log | `POST /api/v1/log` | History.Log | **已有**（已下沉 service；`rev` 收分支名、标签名或提交 id，2026-12-04，T142；2026-12-28 起 `sub` 读目录视图的历史——提交与 `/tree/<dir>` 克隆里的相同，`path` 相对目录写，此前服务端不认 `sub`，T256） |
| show | `POST /api/v1/log`（n=1）+ `GET /api/v1/diff` | Log + Diff | **已落地**（diff 引擎与 gitaly 同源） |
| diff | `GET /api/v1/diff?repo&from&to&path` | History.Diff | **已落地**（2026-11-06；字节对 `git diff`，T81；path 支持目录前缀 `lib/`） |
| file-history | `POST /api/v1/file-history` | History.FileHistory | M2 |
| blame | `GET /api/v1/blame?repo&rev&path` | History.Blame | **已落地**（2026-11-06；`--line-porcelain` 字节对 `git blame`，T81。2026-12-04 起 `rev` 里的注释标签剥到它指向的提交，不是提交的 id 答 404——原先是 panic 断连；gitaly 引擎的状态码自此映成 HTTP 码，NotFound 是 404 而非 500。2026-12-28 起 `sub` 把修订读在目录上——目录视图的头，`path` 相对目录，T256） |
| cat（非 HEAD rev / 缓存脱靶） | `POST /api/v1/resolve` | Resolve | **已落地**（计划外增补：rev:path → 对象指针。2026-12-04 起 `rev` 收分支名、标签名或提交 id——raw、tree 与 resolve 读得到发布标签或历史提交时的文件，此前只认分支、答“仓库是空的”，T142；子树视图仍只认分支） |
| branch / tag | `GET /api/v1/refs` / `POST /api/v1/refs` | Ref.List / Ref.CAS | **已落地**（POST 原限根仓库，2026-12-28 起带 `sub` 写子仓自己的分支——建、删根上没有的名字，根上有同名分支的答 409 `SHARED_BRANCH`；`GET` 带 `sub` 列出该目录的全部分支，此前只有默认分支，T254；2026-12-04 起 old 严格对广告头——对已存在的引用再创建、拿陈旧 old 移动/删除答 409 `CONFLICT_REF_CAS` 且 `data.head` 带当前头，T133；进程内写者仍走无条件 `UpdateRef`；删默认分支要显式 `force`，否则 400 `FORCE_REQUIRED`——此前只有 CLI 自己的预检在拦，T150；带规则分支上的改写（非快进）与删除同样要 `force`，管理员也在内，T165） |
| merge requests | `GET|POST /api/v1/repos/{repo}/merge-requests`、`…/{iid}[/approve|merge|close|reopen]` | — | **已落地**（2026-11-20，T99-T104；docs/design/merge-requests.md：服务端三方合并+审批门+保护档。2026-12-28 起带 `sub` 是子仓的 merge request：`POST …?sub=/dir` 源与目标读在该目录、合并落在目录时间线上，记录带 `anchor`；`GET …?sub=/dir` 只列该目录的，不带 `sub` 列全仓的，T157） |
| merge request 讨论/评审 | `GET|POST …/{iid}/comments`、`POST …/{iid}/comments/{id}/resolve`、`POST …/{iid}/review` | — | **已落地**（2026-11-27，T131；§4a：GET=ledger+带时间戳审批事件，POST 锚定评论**服务端盖章** anchor；review verdict approve 同记审批、request-changes 阻塞合并至同人复审） |
| 头像 | `PUT /api/v1/me/avatar`、`GET /api/v1/users/{name}/avatar` | — | **已落地**（2026-11-27，T131；data:image/ 或 https:、4000 字符上限、空串清除=名字首字符默认） |
| branch rules | `GET/PUT/PATCH/DELETE /api/v1/repos/{repo}/branch-rules[/{branch}][?sub=/dir]` | — | **已落地**（规则是四个设置——`direct_push`、`delete`、`force_push`、`approvals`——键带锚点，`level` 留作派生标签与 PUT 的两档简写；PUT 整条规则、没给的字段取缺省，PATCH 只改点名的字段，查询串 `sub` 选时间线；`direct_push: none` 只能在根上，带 `sub` 写它答 400 `INVALID_ARG`（T215）；库 owner 或服务管理员写，读要在这座仓里有份（authorization.md §2c，T213），仓不存在答 404；2026-12-07 起走统一判定，T163/T164；2026-12-08 契约补齐，T167；branch 段可含 `/`——尾段整体即分支名，如 `release/v2`） |
| repo owner | `GET/PUT /api/v1/repos/{repo}/owner` | Repo.GetOwner/SetOwner | **已落地**（库 owner，docs/design/branch-protection.md §6；读答 `owner` 与调用者的 `viewer_rank`，转让归现任 owner 或服务管理员，没有 owner 的仓只有服务管理员能指定第一个；名字照单全收，不核对用户表；T167） |
| repo create/ls | `GET/POST /api/v1/repos` | Repo.List/Create | **已落地**（GET 列表含层级 `parent` 字段；POST body `{name, parent?}`——带 parent 即建子项目，link 失败回滚建仓、write-rank 门；名字已被占用、或被改名退役，答 409 `CONFLICT_REPO_NAME`，此前是 500，T146）|
| 项目层级 | `GET/PUT /api/v1/repos/<repo>/parent` | Repo.Parent | **已落地**（2026-11-15，docs/design/data-model.md §14：GET `{repo,parent}`；PUT body `{parent}`——空串摘根；环/深度（≤16 级）由存储校验，INVALID_ARG；改挂为 admin 门）|
| repo rename | `POST /api/v1/repos/<repo>/rename` | Repo.Rename | **已落地**（docs/storage/storage.md §6；目标名已被占用答 409 `CONFLICT_REPO_NAME`，T146；合并请求与讨论、审批、分支规则、组标签、成员表随仓迁走，此前留在旧名下，T147） |
| repo delete | `DELETE /api/v1/repos/<repo>` | Repo.Delete | **已落地**（2026-12-05，T151：删除不可撤销——先删存储字节（named 寻址下各持有节点的目录），再删注册表行与全部按仓键的行（T147 的清单）；管理员；不存在的名字答 404；改名围栏立着时答 409 `CONFLICT_REPO_RENAMING`，稍后重试） |
| 副本数 | `GET/PUT /api/v1/repos/<repo>/placement` | Admin.Placement | **已落地**（docs/storage/ha.md §6；GET 仓库成员可读、PUT 要服务管理员，T277） |
| force-push 开关 | `GET/PUT /api/v1/repos/<repo>/force-push` | Repo.ForcePush | **已落地**（docs/gateway/git-compat.md §6a；PUT body `{"enabled":bool}`，运行时生效无需重启；只管链上没有规则的子树分支，有规则时由规则的 `force_push` 决定，T166；GET 仓库成员可读、PUT 要服务管理员，T277） |
| 仓库规模 | `GET /api/v1/repos/<repo>/size` | Repo.Size | **已落地**（docs/operations/performance.md §6；返回 `{bytes, packs}`，全 clone 预算同源） |
| 钩子注册表 | `GET/PUT/DELETE /api/v1/repos/<repo>/hooks[?id=]` | Admin.Hooks | **已落地**（docs/gateway/git-compat.md §7；PUT body `{id,dir,events[],url,secret?,timeout_ms?}`，元数据面存储——多网关一致；不合规的 hook 答 400 `INVALID_ARG`，存储层的拒绝此前落成 500，T145） |
| timelines（诊断） | `GET /api/v1/timelines` | Admin.Timelines | **已有**（已接 ListAllTimelines） |
| subtrees（管理清单） | `GET /api/v1/subtrees?repo=` | Repo.Subtrees | **已落地**（docs/gateway/authorization.md §8c：过滤 `/.woven`/aux ref、按锚分组、支线 head 带最近提交、projected=投影 ref 集） |
| 仓库导入 | `POST /api/v1/imports` | Repo.Import | **已落地**（2026-11-14；docs/gateway/authorization.md §8d、docs/web/web-layer.md §4：body `{name?, url, source_authorization?}`，同步执行——建仓→服务端 fetch（internal/importer）→采用远端 HEAD；409 已存在、失败回滚；T95） |
| 子树访问规则 | `GET/PUT/DELETE /api/v1/repos/<repo>/subtree-access` | Admin.SubtreeRules | **已落地**（docs/gateway/authorization.md §8c：PUT body `{path, users[]}` 锚形路径；元数据面存储，rename/delete 随迁） |
| admin repack | `POST /api/v1/repack` | Admin.Repack | **已有** |

2026-10-23 落地批次：internal/service + rpc 薄化 + internal/cli（T22/T22b
真 git 客户端交叉验证）。

### 3.2 统一约定

- 鉴权：`Authorization: Basic <user>:<token>`——口令位置放 PAT（`banyan_…`）或 12 小时
  CLI 会话；用户名可为空，只送 token 亦可（docs/gateway/authorization.md §8、§8a）。
  `/api/v1/proto`、`/api/v1/auth/login`、契约端点与外部身份登录面
  （`/api/v1/auth/sso/*`，authorization.md §8g）匿名；其余未认证答 401
  text/plain 并带 `WWW-Authenticate: Basic`（契约里 `security: [{}]` 即匿名）。
  `/api/v1/` 下没有任何操作认领的路径答 404 信封 `NOT_FOUND`，任何方法、不要凭证，
  与嵌入它的进程在 `/` 上挂了什么无关；
- 缓存：读响应 `ETag: <视图 head OID>`，不可变可缓存；
- 错误信封（前端翻译 HTTP 状态，CLI 翻译退出码）：

```json
{ "error": { "code": "CONFLICT_BASE_MOVED", "message": "…", "data": { "head": "…" } } }
```

| code | HTTP | CLI 退出码 |
|---|---|---|
| OK | 200 | 0 |
| CONFLICT_BASE_MOVED / CONFLICT_REF_CAS | 409 | 1 |
| CONFLICT_REPO_NAME | 409 | 1 |
| CONFLICT_REPO_RENAMING | 409 | 1 |
| CONFLICT_BACKUP_PATH | 409 | 1 |
| CONFLICT_SSO_NAME / CONFLICT_SSO_LINKED | 409 | 1 |
| SHARED_BRANCH | 409 | 2 |
| FORCE_REQUIRED | 400 | 2 |
| SSO_TICKET | 400 | 2 |
| INVALID_ARG / NOT_FOUND | 400 / 404 | 2 |
| BRANCH_PROTECTED | 403 | 2 |
| UNAUTHORIZED / FORBIDDEN / SSO_DENIED | 401 / 403 / 401 | 2 |
| NO_SSO | 501 | 2 |
| NO_NOTIFY | 501 | 2 |
| SSO_UNAVAILABLE | 502 | 2 |
| INTERNAL / UNAVAILABLE | 500 / 503 | 2 |
| （传输层失败） | —— | 3 |

### 3.3 关键 schema（字段级）

```jsonc
// POST /api/v1/fetch-trees —— clone 无 haveTree；pull 有 → 下载量 = 两检出差异
→ { "repo": "demo", "sub": "/src/lib", "rev": "main", "haveTree": "sha…", "paths": ["core"], "format": "bin" }
← { "trees": {"<oid>": "<raw>"}, "blobs": {"<oid>": "<raw，≤256KiB 内联>"},
    "pending": ["<大 blob oid，走 GET /api/v1/objects>"] }
// format:"bin"（薄 CLI 默认）→ Content-Type: application/x-banyan-fetch-trees，
// 二进制帧（docs/operations/performance.md P1-2，JSON base64 的 +33% 消失）：
//   "banyan-fetch-1
" + JSON 头行（branch/head/tree/full/pending/algo）
//   + *记录：kind('t'|'b') + 原始 oid（20/32B）+ uvarint 长度 + 内容；省略 format 走 JSON（兼容）

// POST /api/v1/commit —— changeset 语义，服务端组装（docs/client/cli.md §4.2）
→ { "repo": "demo", "sub": "/src/lib", "base": "sha…", "message": "…",
    "author": {"name": "…", "email": "…"},
    "changes": [{"path": "core/x.go", "blob": "sha…"}, {"path": "old.go", "delete": true}] }
← { "head": "sha…", "rootView": "sha…" }        // rootView 供 CI/webhook 定位
← 409 { "error": { "code": "CONFLICT_BASE_MOVED", "data": { "head": "当前 head" } } }

// POST /api/v1/refs —— CAS：old 零值=创建，new 零值=删除（heads/tags/自定义 ns 同一入口）
// old 必须等于 GET /api/v1/refs 广告的头：分支广告的是织入根视图 tip，aux ref 是存储头。
// 对已存在的引用再“创建”、拿陈旧 old 移动或删除 → 409 CONFLICT_REF_CAS，data.head 带当前头。
// 零值两种写法皆可：空串或全零十六进制。进程内写者（gitaly fork/快照、导入、演示种子）
// 走无条件的 UpdateRef，不受此约束。
// 删默认分支要显式 "force": true——不带答 400 FORCE_REQUIRED，data 带 repo 与 ref，任何部署都一样。
// 带规则的分支，改写（非快进）与删除同样要 "force": true，服务管理员也不例外（docs/gateway/authorization.md §8f）。
→ { "repo": "demo", "name": "refs/tags/v1.1", "old": "sha…|0", "new": "sha…|0" }
← 409 { "error": { "code": "CONFLICT_REF_CAS", "data": { "head": "当前头；引用不存在时为空串" } } }
→ { "repo": "demo", "name": "refs/heads/main", "old": "sha…", "new": "", "force": true }
← 400 { "error": { "code": "FORCE_REQUIRED", "data": { "repo": "demo", "ref": "refs/heads/main" } } }
// 带 "sub": "/src/lib" 写的是子仓自己的分支（docs/design/subtree-parity.md §5）：建、删根上没有的名字，
// old 同样对子仓视图的广告尖（GET /api/v1/refs?sub= 的头）。根上有同名分支的，建与删都答
// 409 SHARED_BRANCH——它是整个仓库的分支；子仓分支的头只能靠 push 或 commit 移动，这里只建与删。
// 子仓里没有 tag 与自定义 ref，带了答 400 INVALID_ARG。建的分支基在默认分支的根本地头上。
→ { "repo": "demo", "sub": "/src/lib", "name": "refs/heads/topic", "old": "", "new": "sha…" }
← 409 { "error": { "code": "SHARED_BRANCH", "data": { "repo": "demo", "sub": "/src/lib", "ref": "refs/heads/feature" } } }

// PUT/PATCH /api/v1/repos/{repo}/branch-rules/{branch}[?sub=/dir] —— 规则是四个设置
// （docs/design/branch-protection.md §8）。PUT 是整条规则：没给的字段取缺省（owner 直推、
// 禁删、禁改写、一个审批）；level 仍是 direct_push 的两档简写，写 merge-request-only 即 none。
// PATCH 只改点名的字段，规则不在答 404。查询串 sub 选时间线：不带是根仓库，/lib 是该目录
// 自己的时间线。GET 不带 sub 列出所有时间线上的规则，每条带 anchor。
// direct_push none（merge-request-only）只能在根上：目录时间线没有 merge request，带 sub
// 写这种规则答 400 INVALID_ARG。
// force_push 为假时，delete 与 direct_push 都放进来的开发者不能删这条分支（删掉就能用别的历史
// 重建，等于绕开 force_push）：答 403 BRANCH_PROTECTED，reason 是 delete-rewrites。库 owner 与
// 服务管理员照规则删。
→ PUT   { "direct_push": "developer", "delete": "owner", "force_push": true, "approvals": 2 }
← { "repo": "demo", "branch": "main", "level": "protected", "approvals": 2, "anchor": "/",
    "direct_push": "developer", "delete": "owner", "force_push": true }
→ PATCH { "approvals": 0 }
← 同一条规则，approvals 为 0，其余不动
// 规则拒绝一次写入（refs、commit、sync 三个入口）：403 BRANCH_PROTECTED，data 指出仓、引用、
// 锚点与拒绝的那一行——merge-request-required、force-push-blocked、delete-blocked 或
// delete-rewrites。
← 403 { "error": { "code": "BRANCH_PROTECTED", "message": "main: protected branch: open a merge request",
                    "data": { "repo": "demo", "ref": "refs/heads/main", "anchor": "/", "reason": "merge-request-required" } } }

// GET/PUT /api/v1/repos/{repo}/owner —— 库 owner（docs/design/branch-protection.md §6）。
// 读要在这座仓里有份（取得到、是库 owner、或是管理员，authorization.md §2c）；转让归现任 owner
// 或服务管理员，没有 owner 的仓只有服务管理员能指定第一个。
// viewer_rank 是调用者在这个仓里的位置：developer、owner 或 admin。
→ { "owner": "bob" }
← { "repo": "demo", "owner": "bob", "viewer_rank": "developer" }   // 交出去的人从此是开发者
```

### 3.4 通知派发（notify，2027-01-02 落地）

合并请求的六件事——打开、批准、评审、评论、合并、关闭——在处理器写完之后排进元数据面的
outbox（docs/design/data-model.md §20），同进程的 worker 轮询投递到 `notify.sinks`。消息在入队时
渲染，之后改渲染不动已排队的行。

```yaml
notify:
  sinks:
    - kind: feishu_app          # 应用机器人：卡片，私聊 + 群
      provider: feishu          # auth.sso 里的 provider id——机器人就是那个应用
      chat_id: oc_xxx           # 打开/合并的卡片发到这个群；不填只私聊
    - kind: feishu_webhook      # 群自定义机器人：纯文本
      url: https://open.feishu.cn/open-apis/bot/v2/hook/xxx
      secret: "..."             # 机器人开了签名校验时填
    - kind: wecom_app           # 企业微信应用消息：模板卡片，只私聊
      provider: wecom           # 同上，须是 kind: wecom 的 provider
    - kind: wecom_webhook       # 企业微信群机器人：markdown
      url: https://qyapi.weixin.qq.com/cgi-bin/webhook/send?key=xxx
  card_actions: true           # 新建卡片带「批准」按钮，并起长连接把点击带回来（§3.5）；飞书专属
  poll_interval_sec: 2          # worker 轮询间隔（缺省 2）
```

- 收件人：打开、合并 → 群（群机器人 sink 都收，飞书应用 sink 配了 `chat_id` 也收）；批准、评审、评论、合并、关闭 → 私聊合并请求作者，
  回复再私聊被回复的人。操作者本人不收，没绑定的账号跳过。私聊只走应用 sink，地址是绑定里的
  应用内地址（飞书 `open_id`、企业微信 `userid`）——它只在该应用内有效，所以 sink 的 `provider` 必须就是人们绑定时用的那个应用。
- 卡片：标题 `!<iid> <标题>`（目录里的请求是 `/<目录>!<iid>`，与控制台列表同一叫法），正文是谁做了
  什么、仓库与分支、引用的评论或评审，按钮「查看」开
  `web_url + /r/<repo>/-/merge_requests/<iid>`（目录里的请求开在 `/r/<repo>/-/subtrees<目录>/merge_requests/<iid>`）。
  群自定义机器人只收纯文本。
- 企业微信的两种 sink：`wecom_app` 发模板卡片到人绑定时的 `userid`，按钮与整张卡片都开
  请求页——没有「批准」按钮，也没有群（应用群聊会话没接）；`wecom_webhook` 发 markdown，
  打开事件多一个「批准」链接 `<请求页>?approve=1`：控制台打开这张请求、问一次，确认即调
  页面上同一个 `POST …/approve`，参数随即从地址里抹掉。`provider` 必须是一个 `kind: wecom`
  的 `auth.sso` 项；`wecom_webhook` 不带 `secret`——群机器人没有签名校验，url 就是凭据。
- 投递：每轮取到期行；一周前的终态行每小时清一次（首轮即清）。同一收件人两条消息间隔 ≥250ms。
  飞书与企业微信答瞬态（5xx、网络、限频码）按 30s 起倍增退避、封顶 10 分钟，入队满一天仍失败
  才 `dead`（`last_error` 写明）；答永久错误立刻 `dead`；sink 名字对不上的行（配置改过）也
  `dead`。应用机器人的 `uuid` 带行 id，重试不会被
  发两遍。一个 sink 在一轮里没应答（网络、5xx），它余下的行不再逐个去叫——各记一次没试的
  失败（不计尝试）、等下一轮，别的 sink 的行不被拖住：一次故障每轮只花一次调用。应用凭证被飞书判作废
  （99991663、99991665）时丢掉缓存换新重发一次。企业微信同一套：卡片带行 id 当 `task_id`
  并开 30 分钟重复检查；-1 系统繁忙与 45009 限流是瞬态；回包 `invaliduser` 或
  `unlicenseduser` 点名收件人（不在可见范围、已离职、没有接口许可）算永久；凭证作废码
  是 42001、40014。
- 一体化角色专属：处理器、outbox、worker 在一个进程里。没配 sink 时处理器不排队，三个端点答
  501 `NO_NOTIFY`。webhook url 带机器人令牌，不进日志——sink 名取 url 的短摘要。
- 排错：`banyan notify test` 给自己排一条测试卡片（没绑定答 `queued: 0`）；
  `banyan notify ls`（管理员）看最近每行的状态、次数与错误。`dead` 行修好原因后由管理员
  重排：`banyan notify requeue <id>…` 点名，或 `--all` 把全部 dead 行放回队列（CLI 调
  `POST /api/v1/notify/requeue`）。回去的行立刻到期、尝试次数清零，入队时间改成重排时刻——
  worker 给一行的那一天从头算；没 dead 的行不动，`requeued` 只数回去的。

### 3.5 卡片动作与长连接（2027-01-02 落地）

`notify.card_actions: true` 时，群里的新建卡片多一个「批准」按钮，
`value={v:1, a:"approve", repo, iid}`。点下去的回调走长连接回到 banyand：本进程用
应用的凭据向飞书拨出一条 websocket（SDK 的长连接客户端，自动重连），监听端口为零——
内网部署只需出站。没开就不拨。需要至少一个飞书应用 sink（webhook 的文本带不了按钮）。

- 点击：`open_id` → 这个应用上的绑定 → 账号；过与 `POST …/approve` 相同的门（请求
  所在目录的 push 权限），再走同一个 `ApproveMergeRequest`——作者不能批准自己的票、
  已关闭的票拒绝，作者照常收到「已批准」的私聊。每一下点都答一个 toast：成功，或是
  拒绝的理由；没绑定的人、不认识的 value 也答 toast 而不是报错，一下点坏不了连接。
- 启停：一体化角色里随进程起，每个应用 sink 一条；日志记 up / dropped / reconnected /
  closed；进程退出时等它收尾（至多 5 秒）。
- 飞书后台把应用的「事件与回调」设成「长连接」时，保存前 banyand 得在线——先起服务
  再去保存。回调里不带任何授权：连接本身就是凭据。
- 只认飞书的应用 sink。企业微信没有这条连接，它的「批准」是群消息里的一条链接（§3.4）。

## 4. Gitaly gRPC 兼容前端

### 4.1 定位与寻址

GitLab Rails/workhorse 经 gRPC 访问存储节点；banyand 实现 Gitaly 服务子集后，
`gitlab.rb` 指向 banyand（`gitaly_token` 对齐），即成"GitLab 底层存储"。
寻址：Gitaly `repository{storage_name, relative_path}` → **默认 verbatim**
（`@hashed/xx/yy/zz.git` 整体作为 banyan repo 名，不透明 id）；可选 repos 表
映射（08 §3.3 命名空间映射）。proto 按**目标 GitLab 大版本锁定 vendored**，
版本漂移在适配层吸收。

### 4.2 分期

| 期 | Gitaly service | RPC 子集（代表） | 映射到核心 | GitLab 解锁 |
|---|---|---|---|---|
| P1 | ServerService | ServerInfo / DiskStatistics | Admin | 存活/容量检查 |
| P1 | RepositoryService | RepositoryExists / Create / Delete / Size / HasLocalBranches | Repo | 项目建删、空仓 |
| P1 | SmartHTTPService | InfoRef* / PostUploadPack / PostReceivePack | pack 引擎 + Ref + Commit.Create | git HTTP clone/fetch/push |
| P1 | RefService | FindDefaultBranchName / ListBranches / ListTags | Ref.List | 分支/tag 列表 |
| P1 | CommitService | FindCommit / CommitLog / CommitsBetween / TreeEntries / ListFiles | History + Tree | 历史页/文件树浏览 |
| P1 | BlobService | GetBlob(s) | Object.Get | 文件查看/raw |
| P1 | DiffService | CommitDiff(s) | History.Diff | 变更视图 |
| P2 | OperationService | UserCommitFiles / User*Branch | Commit.Create + Ref.CAS | Web IDE/网页提交 |
| P2 | TagService | CreateTag / DeleteTag | Ref.CAS + tag 对象管线 | tag 管理 |
| P2 | SSHService | SSHReceivePack / SSHUploadPack | pack 引擎 | git over SSH |
| P3 | RemoteService | FetchRemote | 拉取引擎 | GitLab 项目拉取镜像 |
| P3 | HousekeepingService | OptimizeRepository | **Admin.Repack**（天然映射） | GitLab 触发存储优化 |

### 4.3 receive 链路的 Rails hook 回调（关键风险点）

GitLab 的 push 校验（保护分支、大小限额、push 事件）由存储节点回调 Rails
internal API（PreReceive/PostReceive）完成。banyand 不跑 git hook——gitaly
前端在 receive 提交点直接调 `internal_url`（config 开关）。P1 关闭时 push
可用但保护分支/事件失效（demo 可接受）；P2 完整实现，与 M5 webhook 派发
共用同一 receive 后挂点。

### 4.4 明确不承诺

praefect 复制/事务协议（RefTransaction/Replication，直连单节点模式先行）、
ObjectPool、Wiki、Conflicts（远期评估）。多副本走 banyan 自身路线（docs/storage/storage.md
分布式规划），不借 praefect。

## 5. banyand 装配与配置

单二进制，前端按 config 启停；demo profile = 现状（`listen` 即 httpd 全开）。

```yaml
listen: 127.0.0.1:8100       # httpd：/r/*（git smart HTTP）+ /api/v1（CLI）
root: …
meta: sqlite
gitaly:
  enable: false
  listen: 127.0.0.1:8102
  token: "<与 gitlab.rb gitaly_token 一致>"
  storage: default           # 对 GitLab 暴露的 storage_name
  hooks:
    enabled: true            # P2 起生效：receive 后回调 Rails internal API
    internal_url: "https://gitlab.example/api/v4/internal"
debug:
  pprof_addr: 127.0.0.1:6060 # 运维面（§5a）；缺省整层关闭
```

### 5a. 运维面（debug 节，2026-10-26 落地）

性能跟踪端点跑在**独立辅助监听**上（`debug.pprof_addr`，四个角色通用，
缺省关闭——刻意不搭公开 git/API 端口：profile 与计数器描述仓库内容
与工作模式，暴露是部署决策）。启动失败仅告警不退出（运维面从不是
启动依赖）。

- `/debug/pprof/*`：pprof 全家（heap/allocs/goroutine/block/mutex/
  threadcreate/profile/trace/cmdline/symbol）。
- `/debug/stats`：一次性运行时快照（uptime、Go 版本、GOMAXPROCS、
  goroutine/线程数、**GOMEMLIMIT 读数**（内存链纪律的软上限）、
  MemStats 精要——heap/stack/sys/alloc/GC 次数与停顿）。
- `/debug/vars`（expvar）：**gitwire 服务路径计数器**——
  `banyan_fetch_exact_pack_stream`（clone 形态快路径，闭包跳过）/
  `banyan_fetch_verbatim_pack`（闭包后精确命中直传）/
  `banyan_fetch_closure_cache`（响应缓存）/
  `banyan_fetch_streamed`（多包闭包流式编码）/
  `banyan_fetch_group_splice`（块组拼接直传，docs/storage/distribution.md §4.2）/
  `banyan_fetch_encoded`（在线编码）/
  `banyan_fetch_thin` / `banyan_push_accepted`。任何服务事故的第一个
  性能问题（"实际走的哪级阶梯"）从此读数即答。
- 采样率旋钮：`debug.mutex_profile_fraction` /
  `debug.block_profile_rate_ns`（0=关；block 低于 ~10µs 有实测吞吐
  代价）；设了采样率而没开 pprof_addr 会被严格校验拒绝。

### 5b. 集群内部端点与 `/metrics`（2026-11-05 登记）

`/api/v1` 与 git 面之外，集群内部有两套平面（设计细节归 docs/storage/storage.md/10，
本节是总册登记）：

**refs 服务内部面**（`/internal/*`）：

| 端点 | 用途 |
|---|---|
| `POST /internal/meta/begin-rename` · `abort-rename` | rename 写屏障两段式（docs/storage/storage.md §6b：围栏+墓碑） |
| `POST /internal/meta/stage-pack` · `commit-pack` · `drop-staged-pack` · `staged-packs` | 收到的包先暂存后转正（docs/storage/distribution.md §5）：暂存只有持有者行与对象位置、没有 pack 行，`list-packs` 不列它 |
| `POST /internal/sweep {"min_age_sec":n,"dry_run":b}` | 手动跑一轮 fleet GC 三段（暂存、整键、pack；docs/storage/ha.md §8.7）；refs 与一体化角色另按 `sweep_interval_sec`（默认 3600，0 关闭）自己跑，一体化角色配了 `internal_token` 才挂这个端点 |
| `/internal/heartbeat` · `/internal/health/nodes` · `/internal/reconcile` · `/internal/authz/policy` · `/internal/meta/*` | 既有平面（docs/storage/ha.md） |

**存储节点内部面**（storenode）：`/internal/pack`（GET 整包/流式）、
`/internal/pack/idx`（PUT/GET，idx 走请求体：放不进 `/internal/pack` 请求头的
idx 从这里落盘，补副本也从这里取）、
`/internal/object`（单对象）、`/internal/pack/list`（带 mtime，sweep 用）、
`/internal/keys`（节点存储键清单，sweep 用）、`/internal/pack/clean-tmp`、
`/internal/pack/rename`·`delete-repo`、`/internal/status`。

**内部令牌**（2026-12-14，T221，docs/storage/ha.md §9）：两套内部面都认
同一个 `internal_token`，每个请求带 `Authorization: Bearer <token>`，没带
或带错一律 401，路径存不存在都这么答。生产姿态下 gateway/refs/storage
三个角色必须配置（同一个值，只有 YAML 键，没有命令行标志），没配即拒启；
`dev: true` 下可以不配，此时两面照旧不设门，refs 与存储节点的启动日志会
写明。一体化角色没有这些面，这个键在它那里只管一件事：配了才挂出
`POST /internal/sweep`（T243）。手工调用因此要带
请求头：

```sh
curl -s -XPOST -H "Authorization: Bearer $INTERNAL_TOKEN" \
  http://refs:8102/internal/reconcile
```

升级次序：旧版本的调用方不带令牌，新版本的 refs 或存储节点一旦配了令牌
就会拒掉它们。所以先把令牌写进全部角色的配置，再依次升网关、存储节点，
最后升 refs（新调用方对旧服务端多带一个请求头，没有影响）。存储节点升上去
之后、refs 还没升的那一段，旧 refs 的对账器不带令牌，调不动新节点：副本的
补齐与裁剪、fleet 清扫要等 refs 升完才恢复，读写不经过对账器。

**`/metrics`**（Prometheus 文本，每角色：all-in-one/gateway 的主监听 +
refs 自有监听；零依赖自研 registry，internal/metrics）——值班第一眼
切的面：

| 指标 | 类型 | 语义 |
|---|---|---|
| `banyan_git_requests_total{transport,op,result}` | counter | git 会话数（http/ssh × upload_pack/receive_pack 等 × ok/rejected/error） |
| `banyan_git_request_seconds{transport,op}` | histogram | 会话耗时 |
| `banyan_git_inflight{transport,op}` | gauge | 在途会话（drain 观测） |
| `banyan_ingest_packs_total` / `banyan_ingest_bytes_total` | counter | 落盘 pack 数与字节 |
| `banyan_cas_conflicts_total` | counter | timeline head CAS 冲突（实现源头计数，双拓扑成立） |
| `banyan_pack_holder_fallbacks_total` | counter | 散布存储 holder 校验失败回退（抽取终验击中即计数——腐坏副本信号） |
| `banyan_reconciler_under_replicated` / `banyan_reconciler_failed` | gauge | 最近的欠副本仓数/失败数 |
| `banyan_reconciler_copied_total` / `banyan_reconciler_trimmed_total` | counter | 副本修复字节数/裁剪数 |
| `banyan_sweep_keys_reclaimed_total` / `banyan_sweep_packs_reclaimed_total` / `banyan_sweep_staged_reclaimed_total` / `banyan_sweep_idx_built_total` | counter | fleet GC 回收量（键 / pack 文件 / 收回的暂存登记）与补上的 idx 数，自动与手动共用 |
| `banyan_sweep_failed` | gauge | 最近一轮 fleet sweep（自动或手动）的错误数；看不全注册表的那一轮计 1 |

运维面层级由此定型：`/debug/*`（pprof/stats/expvar）独立辅助监听、
部署决策开关；`/metrics` 在主监听、随进程常开（只读、无仓库内容，
按行抓取）。

## 6. 代码迁移路径（现状 → 目标）

| 现状 | 目标 |
|---|---|
| ~~rpc handlers 直调 storage/view~~ | ✅ 已抽 `internal/service`（2026-10-23）：rpc 为薄适配，log/repack/timelines 亦走服务层 |
| receive-pack 内联锚定 + CAS 逻辑 | 下沉 `CommitService.Create`，gitwire 调用（随 Gitaly 前端：`PostReceivePack` 复用同一发布语义） |
| upload-pack 闭包/减除逻辑 | 留在 pack 引擎（协议专有）；refs 广告改走 `Ref.List` |
| 无 gitaly 前端 | `internal/gitaly`：vendored proto + 适配器（§4） |

## 7. 里程碑对齐

| 里程碑 | 本篇内容 |
|---|---|
| M2 | ✅ 服务层抽取 + fetch-trees / objects 扩展 / commit / refs / resolve / repos RPC + thin CLI（2026-10-23，T22）；✅ diff RPC（2026-11-06，T81）；路径历史=log RPC 既有 path 过滤；file-history 独立端点仍留待 |
| M3 | ✅ blame RPC（2026-11-06，T81）；pull --rebase（服务端重放复用 Commit.Create） |
| M5 | token 认证（service 边界）；Gitaly P1；repo 建仓收紧 |
| M5+ | Gitaly P2（hook 回调 + webhook 共挂点）；P3（housekeeping→repack） |
