# web 层：`banyand web`（三层独立站）

> 2026-11-14。web 层从 Node BFF 演化为 Go 服务（`internal/webapp`），成为
> `banyand` 的子命令。独立站模式下形成 **web / gateway / 存储** 三层；
> web 层有自己的数据库，可与 gateway 共用；独立站档位下 web 是唯一控制面，
> GitLab 集成档位下只透出 banyan 特有的子树功能。

## 0. 拓扑与请求流

```
浏览器 ── React SPA（web/，Vite）
   │ same-origin cookie（banyan-sid，HttpOnly）
banyand web（:3000，internal/webapp）
   · web_sessions / web_oauth_states / web_imports（表前缀 web_）
   · 登录：local（转发 gateway /api/v1/auth/login）
     或 OAuth（GitHub / gitlab.com / 私有 GitLab，多实例并存）
     或飞书 / 企业微信（code 交给 gateway，会话是 gateway 签的 banyan 令牌，§2a）
   · /api/v1/* 与 /r/*/info/refs 反代（注入会话凭证，剥 BASE_PATH）
   · 导入编排（web_imports 状态机 → gateway 同步导入 API）
   │ Authorization: Basic（local 密码 / oauth2:token / x-access-token:token / user:banyan 令牌）
banyand serve（gateway / all-in-one）
   · gitwire（smart HTTP/SSH）+ rpc（/api/v1）
   · auth：静态表 | auth.gitlab_sso | auth.oauth 多 provider（docs/gateway/authorization.md §8d）
   · POST /api/v1/imports（internal/importer，go-git 服务端 fetch）
   ▼
存储（demo: LocalShardStore；集群: store 节点 + refs 服务）
```

SPA 永远见不到凭证：每个被代理的调用由 web 层注入会话的 Authorization，
即同一用户 git 客户端使用的凭证形态。

## 1. 数据库（独立或共用）

`-db`（env `BANYAN_WEB_DB`）三种形态：`sqlite:<path>`（缺省）、`mysql:<dsn>`、
`postgres:<dsn>`。全部表带 `web_` 前缀，因此**可以与 gateway 的元数据库共用
同一个库**——demo compose 里两者指向同一个 sqlite 文件
（`/var/lib/banyan/banyan.db`），少起一个实例；多进程共用 sqlite 的契约是
WAL + busy_timeout + immediate 事务（`meta.SQLiteDSN` 导出的同一套 pragma）。
生产可独立成库（mysql/pg DSN）。

| 表 | 内容 |
|---|---|
| `web_sessions` | 会话：username、credential、provider 标识、过期。TTL 12h，惰性清扫 |
| `web_oauth_states` | OAuth state（anti-CSRF；入库使回调可落在任一实例）；0003 起带 code_verifier 与 bind_user（§2a） |
| `web_link_tickets` | 飞书 / 企业微信首登的待关联票据（§2a）：一次性行，10 分钟，取走即删 |
| `web_imports` | 导入任务史（running/succeeded/failed）；重启时遗留 running 标记 failed("interrupted") |

**安全姿态（诚实清单）**：credential 列明文存储——与静态策略 YAML 明文密码
同档位（demo 姿态）；at-rest 加密列是登记的后续项。web 层不落任何 source
凭证：导入的 `source_authorization` 只存在于运行中的调用里。

## 2. 登录与 OAuth provider

provider 配置四源合并、按 id 去重（先到先得）：
`BANYAN_OAUTH_PROVIDERS`（env JSON，数组或 `{"providers":[…]}`）、
`OAUTH_PROVIDERS_FILE`（缺省 `/config/oauth-providers.json`）、legacy
`BANYAN_GITLAB_*` env 三件套、legacy `/config/gitlab-oauth.json`
（GitLab demo 的 provision.sh 原样兼容）。

流程是标准 authorization-code + state。state 只证明回调对应本层发起过的
某一趟，不证明是这台浏览器发起的：发起人从重定向地址里读得到 state，
拿它拼一条回调链接（自己的 code）让别的浏览器打开，那台浏览器就被登成
发起人。所以发起时另种一枚 `banyan-trip`（值就是 state，HttpOnly、
SameSite=Lax、10 分钟；回调是跨站顶层导航，带得上）；回调先认这枚
cookie，认不上就按 state 无效落登录页——停在库里的 state 不动，发起的
那台浏览器回来仍然成。一趟一枚：第二次发起覆盖第一次的，第一次的回调
随之被拒。scope：GitLab `read_api
read_repository`，GitHub `repo`（私有仓导入必需，consent 页明示）。
token exchange 对 GitHub 带 `Accept: application/json`；用户识别走各
provider 的 `/user`（GitLab `username` / GitHub `login`）。

gateway 侧对应 `auth.oauth`（多 provider 的 MultiSSO 策略，legacy
`auth.gitlab_sso` 单实例不变）——见 docs/gateway/authorization.md §8d。
web 层只做"识别与代持"，授权判定永远在 gateway 的策略里。

## 2a. 外部身份登录：飞书（2027-01-02）

飞书与企业微信登录不走上面那套"web 层自己换 token、代持 token"——飞书的用户
token 两小时过期、长 1~2 KB，不该由这一层拿着；企业微信的 code 换回的只是一个人。
它们走 gateway 的外部身份登录（docs/gateway/authorization.md §8g、§8h）：
**web 层只送浏览器去授权页，code 交给 gateway，会话用的是 gateway 签的 banyan
令牌**。

- **provider 来源**：`GET /api/v1/auth/sso/providers`（匿名），按需拉取、
  缓存 30 秒；刷新失败保留上一次的好结果，首次失败就当没有。刷新在
  缓存的锁外进行、同一时刻只跑一次：刷新进行中先答上一份清单，首次
  加载没有可答的，等那一次的答案。与 §2 的四源
  合并、按 id 去重后进 `/api/mode`（配置源先到先得）。web 层没有提供方的
  secret，登录按钮用的 authorizeUrl 与 client_id 都来自 gateway；企业微信的行
  另带 `agentId`，没有它的半截行不列（登录页与个人设置页都只认 feishu、wecom
  两种 kind）。`/api/auth/<id>/link`（要会话）是绑定一趟的入口，去的是同一个
  授权页。
- **授权请求**：`client_id`、`redirect_uri`、`state`、scopes（列表给的）加
  PKCE（S256）。verifier 存在 `web_oauth_states.code_verifier`，绑定趟另存
  `bind_user`（发起绑定的账号）。state 10 分钟、单次，与 §2 一样绑在
  发起它的浏览器上（`banyan-trip`）。企业微信不带 PKCE：
  浏览器 UA 含 `wxwork`（企业微信内置浏览器）时走网页授权地址
  （`snsapi_base`，免扫码），否则走列表给的扫码 / 桌面端快速登录页；两条地址
  都带 appid、agentid、redirect_uri、state。
- **回调地址**：`redirect_uri` 是 `<scheme>://<Host><base-path>/auth/callback`，
  scheme 取 `X-Forwarded-Proto`（缺省 http）、Host 取请求头——反向代理要把原来的
  两个头透传过来。代理不透传、或不打算信请求带来的头时，
  `banyand web -public-url https://<控制台地址><base-path>`（env
  `BANYAN_WEB_PUBLIC_URL`）把地址钉死：回调一律按它拼，不看请求头；不是 http(s)
  地址就不起。
- **回调三条出路**：gateway 答 linked/created → 种会话（`provider_kind` 是
  provider 的 kind——feishu 或 wecom，credential 是 banyan 令牌，`Basic()` 走
  默认的 `user:token`）落首页；答 pending → 把 gateway 的票据存进
  `web_link_tickets`（一次性行，10 分钟），转到 `/link-account#id=<随机>`——
  票据不进 URL，id 走 fragment 不进访问日志；gateway 拒了 → 落登录页带一句
  人话（拒了/没答/没说出人），不透传 gateway 的 body。会话种不上（会话库写不进）
  也一样：四处种会话的地方——本地登录 `/api/login`、OAuth 回调、飞书 / 企业微信
  回调、「关联账号」页的那次调用——都只答一句「稍后再试，原因在服务端日志」，
  存储的错误文本带着路径与 SQL，写进日志，不进应答、不上 URL。GitLab / GitHub
  回调里提供方连不上（换 token、读用户）也一样：一句「the login provider did
  not answer」落登录页，传输层的错误文本（主机、端口、拨号错误）只进日志。
- **绑定趟**：回调里浏览器必须仍带着发起绑定的那个会话（`bind_user` 对得
  上）——gateway 拿这个会话当"对账号的控制"的证明。那一次交给 gateway 的登录
  请求带 `link: true`：`auto_register` 开着时 gateway 也只答票据——不带这个
  标记，人会得到一个自己的新账号，发起绑定的账号反而绑不上。答 pending 就以
  会话调
  `POST /api/v1/auth/sso/identities`；已绑到本人算成、绑到别人算 taken；结果
  以 `?sso=linked|taken|failed|signin` 落在个人设置页。
- **`/api/session`**：本地与飞书 / 企业微信会话多问一次 gateway 的 whoami，带
  `identities[]`（个人设置页列绑定）与 mustChange；GitLab/GitHub 会话照旧
  不问。
- **边界**：这类会话的凭证是 banyan 自己的令牌——导入的 session 模式不把它
  发给第三方源站，与本地密码同一条规矩。
- **「关联账号」页**（`/link-account`，服务端渲染、不依赖 SPA 构建）：页面只
  知道 fragment 里的行 id。`POST /api/link/describe {id}` 给它看什么——提供方
  叫这个人什么、provider 的名字、新账号会取的用户名（候选全被占时
  `usernameTaken`，"新建账号"一栏藏起来）；`POST /api/link {id, action,
  user, password}` 收尾：`existing` 以账号密码调 gateway 的绑定，`new` 以
  票据建号（`user` 留空取建议名）。票据所属 provider 的 kind 取自同一份列表，
  列表暂时拿不到时 `POST /api/link` 答 502、不种 cookie——会话的 kind 是让令牌
  不出门的依据，查不到就不去问网关（票据留着，不绑定不建号）。gateway 的拒绝码
  翻成页面上的话
  （`CONFLICT_SSO_NAME` 名字被占、`CONFLICT_SSO_LINKED` 已绑到别的账号、
  `SSO_TICKET` 过期……），票据不出这一层。成功即种会话 cookie 回首页、
  一次性行取走；被拒不消耗行——密码敲错不是这次登录的终点，过期才是。两个
  调用都不要会话，所以只收 `Content-Type: application/json` 的体（其余 415）：
  浏览器的表单发不出 JSON，别的站点的页面就替浏览器说不了话。行过期即删，
  没人回来取的在进程启动时清一遍。
- **个人设置页**（SPA）：`/settings/profile` 的「关联账号」区按 `/api/mode` 里
  kind 为 feishu 或 wecom 的 provider 逐行列出——会话的 `identities[]` 里有它就显示
  "已关联：<名字>"与「解除关联」（`DELETE /api/v1/auth/sso/identities/<id>`，
  之后重取会话）；没有就是一个「关联 <provider>」链接，整页跳去
  `/api/auth/<id>/link`。回调带回的 `?sso=` 结果说一次就从 URL 擦掉。

## 3. 档位（profile）

`-profile standalone | gitlab`（env `BANYAN_WEB_PROFILE`）。
`/api/mode` 广播 `{profile, sso, providers, capabilities}`，SPA 按能力表
裁剪导航与页面（路由级 Gate 兜底）：

| 档位 | 登录 | 能力 |
|---|---|---|
| standalone | local 表单 + 全部 provider 按钮 | 全量（仓库/代码浏览/历史/diff/blame/分支/token/子树/设置/建仓/导入）——**唯一控制面** |
| gitlab | 仅 GitLab SSO | 仓库列表（只读导航）+ 仓库 overview + **subtrees**（列表/活动/访问规则/clone recipe）；GitLab 保有项目管理与代码浏览 |

palette 跟随会话的 provider：GitLab 紫、GitHub/本地为 banyan 绿。

## 4. 仓库导入

`POST /api/imports`（web 层）：`{name?, url, auth:{mode, token?}}`。
- **session 模式**：仅 provider 会话可用——token 按约定包装
  （github → `x-access-token:<t>`、gitlab → `oauth2:<t>`）；**本地密码
  永不发给第三方源站**（该组合直接拒绝）。
- **token 模式**：粘贴 PAT；按 URL host 匹配 provider 决定包装；`banyan_`
  前缀的 banyan 自有 PAT 按属主约定 `<session-user>:<token>`（docs/web/console.md §4）。

web 层把任务写库后由 goroutine 调 gateway 的**同步**
`POST /api/v1/imports`（30min 超时），状态轮询 `GET /api/imports`。
gateway 侧：requireWriteRank、目标名必须不存在（409）、失败回滚建仓、
成功采用远端 HEAD 为默认分支；导入器跳过 `refs/banyan/*` 派生投影 ref。
导入引擎（`internal/importer`）与 gitaly FetchRemote 共用，pack 流式落盘
（大仓内存与小仓同价）。SSH remote 不支持（docs/integration/gitaly-compat.md 登记项）。

## 4a. 项目层级（子项目树）

仓库列表渲染为可折叠的项目树（注册表 `parent` 链接，docs/design/data-model.md §14）：子项目缩进 + 数量角标；建仓表单带父选择器（选项以全祖先路径标注）。仓库首页带祖先面包屑、sub-projects 区（直达子项目 + 内嵌 create sub-project 表单）。全部走既有 `GET /api/v1/repos` 缓存（零额外请求）与 `POST /api/v1/repos {name, parent}`；改挂/摘根属管理面，走 `PUT /api/v1/repos/<repo>/parent`（admin）。createRepos 能力门控——gitlab 档不显示。

## 5. 部署形态

| 栈 | 形态 |
|---|---|
| 根 docker-compose（demo） | `banyan` + `web`（`banyand web`，共用 sqlite 卷）—— 2 容器 |
| demo/gitlab | `banyan`（gitaly 面）+ `banyan-web`（`-profile gitlab -base-path /-/banyan`）+ GitLab-CE |
| 生产（示例） | web ×N（独立 mysql/pg）→ gateway ×N → refs + store 节点 |

镜像：`web/Dockerfile` 三阶段（node 构建 SPA → golang 构建 banyand →
alpine 仅二进制 + dist/，运行时无 Node）。`BASE_PATH` 构建期烘入 SPA、
运行期由 web 层剥除。

## 6. 与 console（`banyand console`）的边界

console 是产品端控制面（组/项目/成员继承、PAT、逻辑仓库路由、
`auth.upstream` 签名身份模式）——与 web 层是两个面：web 层走
"gateway 策略直通"（会话代持凭证），console 走"签名身份 + 策略快照"。
docs/web/console.md §7 的 M6.4（web 会话 + 管理 UI）在独立站形态由本层
承担；console 自身的 web UI 仍是后续项。
