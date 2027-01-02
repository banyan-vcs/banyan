# 授权设计与个人分支可见性（M5 切片）

> 2026-10-25 落地。定位：**抽象层 + demo 策略 + 集群控制层 + Web 演示**。
> 能力广告诚实：认证是 demo 级 HTTP Basic（静态用户表），策略是静态
> 规则表——生产形态（token introspection / SSO / 数据库策略）在同一个
> `auth.Service` 缝隙替换，wire 层零改动。

## 0. 启动姿态：安全默认（2026-11-05，docs/project/roadmap.md 生产主轴 P0）

**生产缺省下，无认证的进程拒绝启动**——部署错误不该等第一个请求到达
才暴露：

- 客户端面角色（role 为空 / all-in-one / gateway）在**既无
  `auth.upstream` 又无 `auth.users`、也无持久元数据可承载账号表**时启动即
  报错，错误信息直接给出出路：`set dev: true for an unauthenticated local
  deployment`。**账号表即用户源**（2026-11-21，§2a）：持久 meta
  （sqlite/mysql/postgres——生产 all-in-one 的缺省即 postgres）与
  `demo: true` 都算已认证姿态，mem 不算（账号随进程蒸发）；网关角色的
  `auth.remote` 也是认证来源（2026-12-09，T211）——它对着 refs 同步来的
  快照裁决，快照没到之前一律 401。此前启动检查没把它算进去，按文档只配
  `remote: true` 的网关在生产姿态下被拒，绕过去的办法只有 `-dev`，也就是
  一个不鉴权的网关。这个键只属于网关角色，别的角色配了拒启；
- `gitaly.listen` 配置了而 `gitaly.token` 为空：同样拒启（gRPC 面同权
  严肃，docs/integration/gitaly-compat.md §3）；
- `dev: true`（YAML）或 `-dev`（旗标）= **显式开发模式**：免认证本地
  跑，`-help` usage 与配置 Describe 均标注。demo 栈即此形态（单体
  compose 挂 auth-demo.yaml 走正路；集群 demo 网关走 `-dev`）。dev 的
  nil-means-open 语义不因持久 meta 而收窄——`-dev` 就是免认证；
- 集群角色（gateway/refs/storage）另有一道同类的检查：生产姿态下必须
  配置 `internal_token`（2026-12-14，T221，docs/storage/ha.md §9）。refs
  与存储节点的 `/internal/*` 面只答带它的请求，三个角色对外调用时都带
  上；没配即拒启，`dev: true` 是显式出路。这几个面不接客户端流量，
  客户端流量永远经网关，这一条不变；
- **元数据同姿态**（2026-11-05）：生产（非 dev）下持有元数据的角色
  （all-in-one/refs）`meta` 缺省即 **postgres**（mysql 并列支持、sqlite
  为单机显式选择）；`meta: mem` 内存态仅 dev 合法，生产拒启。缺 DSN
  的报错自带示例串。gateway/storage 不持有元数据、不受影响；
- 首推建仓（auto-create）无需新开关：有认证时匿名推不进（CanPush
  挡在 receive-pack），无认证时进程不再启动。

§1 的"nil Service = 授权关闭"由此收窄：**nil 只在 dev 模式合法**。
回归：TestProductionRequiresAuth（单测：三种客户端角色 ×
有/无认证、gitaly token 对、集群角色有无 `internal_token`、dev 出路、
持久 meta 姿态）。

## 1. 抽象（internal/auth）

nil Service = 授权关闭（**仅 dev 模式下能启动到这一步**，§0；测试即
-dev 形态）；一经接线，**wire 层没有任何绕过点**：

| 决策 | 语义 | 粒度 |
|---|---|---|
| `Identify(r)` | 凭证 → 身份（Basic 校验；token/SSO 的替换缝） | — |
| `IdentifyKey(user, key)` | SSH 公钥 → 身份（§7；authorized_keys 载荷比对） | — |
| `VisibleRefs(id, repo, refs)` | 广告过滤 = 身份视角的 ref 视图 | 分支 |
| `CanFetch(id, repo, sub)` | 下载准入（sub="" 根仓库，"/lib" 子树虚拟仓库）；发现与一次会话能不能开，问的也是它（§2d） | 仓库 / 目录 |
| `CanPush(id, repo, sub, branch)` | 提交互准（branch 为 refs/heads/ 后段；辅助 ref 传 ""）；推在取之内，每个策略都是（§2d） | 仓库 / 目录 / 分支 |

## 2. 执行点（gitwire）

| 端点 | 执行 |
|---|---|
| `info/refs`（v1 + receive 发现） | 匿名 401（带 Basic challenge）；CanFetch，否则 403（§2d）；广告 = VisibleRefs；自动建仓需 push 权 |
| `ls-refs`（v2） | 同上过滤 |
| `upload-pack`（v1/v2 fetch） | CanFetch；want 覆盖检查改为**对可见 tips**（`wantsBeyondTips`）——经他人个人分支才可达的对象，按裸 OID 也取不走 |
| `receive-pack` | 先问 CanFetch，否则 403、请求体一个字节不读（§2d）；逐 ref CanPush → report-status `ng permission denied`；越权不改任何 ref |
| `/api/v1/*`（rpc） | 认证门（middleware）；内容读问 CanFetch、按名字读的过 VisibleRefs（§2c）；写在 §5、§8b |

三粒度 × 两操作的 demo 矩阵（StaticPolicy）：

| | 下载（fetch/clone） | 提交（push） |
|---|---|---|
| 仓库 | 认证用户 | 认证用户 |
| 目录（子树虚拟仓库） | `subtree_access` 名单 | 同一份名单（§2d） |
| 分支 | 可见才可取（want 覆盖） | 个人命名空间仅本人；分支名在策略层不受保护，保护是仓库的规则（§8f） |

### 2c. JSON 面的读门（2026-12-10，T213）

上面这张表此前只对 git 面成立：`/api/v1/*` 只有一道认证门，`CanFetch` 与
`VisibleRefs` 全仓只有 gitwire 在调。成员账本挡住的仓、`subtree_access` 挡住的
目录，在 JSON 面上任何认证用户都读得到；别人个人分支的名字和内容，按名字也
读得到（本机真二进制上量过）。现在读路由问 git 面同一个问题：

- **内容读**要 `(repo, sub)` 上的 `CanFetch`，否则 403 `FORBIDDEN`：对象
  （`/objects`、`/objects/batch`、`/fetch-trees`）、引用与时间线清单、`/log`、
  `/tree`、`/repos/<repo>/raw`、`/resolve`、`/diff`、`/blame`、合并请求。
- **仓库自己的管理读**（owner、分支规则、成员表、组标签、描述、体积）要在这座
  仓里有份：取得到、是库 owner、或是管理员。记录上的 owner 没有访问权也读得到
  这些（§8f），与他能改规则相称。
- **列表只列有份的仓**：`GET /api/v1/repos`、工作区级的
  `GET /api/v1/merge-requests`、组列表里的 assignments 表。三个列表把整张单
  一次问完（`auth.FetchAll`：成员账本与根规则各读一次，T214），不在每一行上
  问一遍。列表里的 owner 取列表自带的记录，管理面的读仍问策略——账本里是
  owner 档、却被根规则挡住 fetch 的那种 owner，按名字读得到管理面，列表里
  见不到自己的仓。
- **个人分支**：`GET /api/v1/refs` 与 `/timelines` 套广告的同一个过滤（跟着
  分支走的目录时间线一并隐去）；按名字读的（`rev`、`from`、`to`，带 `~`/`^`
  后缀的先看名字）看不见的引用答 404 `NOT_FOUND`，字样与 git 面的
  `not our ref` 一致。
- **按提交 id 读**（`rev`、`from` 是对象 id）只拒证明得了的：提交在这个身份看不见
  的某个引用之下，且不在它看得见的任何一个之下，答 404。证明不了就读——不在
  任何引用之下的（分支删掉之后留下的）、比祖先走查到的更深的（一次最多走 10 万
  个提交）、走查路上有读不出的提交挡着的。这与 git 面不同：那边对够不着的 want
  一律拒，这里要继续服务合并请求留下的历史。看得见的起点有两处：广告出去的 tip
  和时间线自己的头，合并请求的合并提交在后一处，已落地的分支连同它自己的合并
  提交都在目标分支之下。管理员、看不见任何隐藏分支的身份，不做这次走查。
  起点每个仓读一次、存 30 秒（读一遍要每个分支两次存储查询）：缓存里的起点
  证明得了「在可见 tip 之下」就直接放行；证明不了的按当时的起点重判，每仓至多
  每秒重读一次。所以经 git 线刚推到隐藏分支上的提交，至多一秒内按 id 读得到；
  新建的分支至多 30 秒内不在读数里。经 API 的提交、改引用、合并请求落地不在这
  两个窗口里——处理器直接丢缓存。
- **打开中的合并请求发布它的两个分支**：请求页按提交 id 读
  `merge_base..source_tip` 的 diff，读得到请求的人就读得到这两边。所以请求打开
  期间，源分支和目标分支按名字、按 id 都可读，不看策略怎么隐它们；清单照旧按
  策略过滤。请求关闭或合并之后回到策略的视图。
- **不检查的一处**：按对象 id 直接读 blob 与树（`/objects?oid=`）。这类 id 只在
  见得到的内容里出现——隐藏提交的树要先把那个提交读出来才拿得到。git 面对任何
  want 都做覆盖检查，这里比它松一档。

两处顺带收紧：`POST /api/v1/objects/content`（上传对象）此前只有认证门，现在
要目标仓的 push 权限；`PUT /repos/<repo>/description` 此前只要写权限级，现在
还要在这座仓里有份。

### 2d. 发现也是读（2026-12-10，T219）

§2c 给 JSON 面补上读门的时候，git 面自己还留着一处不问 `CanFetch` 的读：发现。
`info/refs` 与 SSH 会话开头的广告列出每个可见引用的名字和 tip——成员账本挡在
外面的仓、`subtree_access` 挡住的目录，任何认证用户 `git ls-remote` 一下都看得到
（本机真二进制上量过；克隆本身是拒的）。现在发现问取的那个问题：

- HTTP 的 `info/refs`（两个服务、v1 与 v2）答 403 `permission denied`，与
  upload-pack 的拒绝同一句。
- SSH 会话在写任何广告之前结束，退出码 1，`banyand: permission denied` 写在
  客户端的 stderr 上，git 原样打印。不写在协议流里：广告位置上的 ERR 包，git
  客户端只报 `protocol error: bad line length character`。
- 推的那一半问同一个问题：推送在取之内（角色、个人分支、运行时目录规则的"同门"
  （§8c），每个策略都是），所以 receive-pack 的发现问 `CanFetch`，`POST
  git-receive-pack` 在读请求体之前也问——跳过广告直接投 pack 的客户端拿到同一个
  403，pack 不落盘。过了这道门的推送照旧走逐引用的 `CanPush` 与分支规则。
- 无 auth 服务的进程（`-dev`，以及 gitaly 那条有自己门禁的流式前端）照旧全开。

静态策略的目录名单一并补齐。`auth.subtree_access` 此前只管取：名单外的人取不到
那个目录，推得进去。现在 `CanPush` 先过 `CanFetch`，名单外的推送（git 面逐引用，
JSON 面的 commit 与 sync）一并拒。名单的根键 `"/"` 两种拼法都认——JSON 面传 `""`，
git 面传 `"/"`——设在根上的名单在两个面上是同一份。

### 2a. 服务端管理的账号与密码自助（2026-11-21，docs/design/data-model.md §18）

元数据面自此有**账号表** `users`（bcrypt 哈希，is_admin 旗标）——
StaticPolicy 的 Identify 先查表后查配置文件，且**表拥有它记的名字**：
表内名字配错密码即匿名，绝不落到同名配置条目；表不知道的名字照旧落
配置表（两种来源共存）。admin 旗标与配置 admins 任一授管理权。bcrypt
有意慢（~100ms），而 web 层每个代理调用都重发会话的 Basic 头——已验
凭证对挂 60s TTL 缓存（改密的旧值最迟 60s 失效；`POST /api/v1/auth/
password {current, next}` 走 CredentialInvalidator 链**立即**清缓存，
装饰器逐层转发），新密码下限 8 字符，配置文件账号答 400 说明原委。

**两种首启形态**：生产（无 `demo:`、无 auth.users）首次启动由后端建
`admin` 账号——**随机密码（crypto/rand，16 字符 url-safe）只在终端打印
一次**，落库的只有哈希；`demo: true` 则走一键种子（internal/demoseed）：
admin/alice/bob 三账号（密码 `demo`——演示的凭据不该是秘密，终端与引导
文档都写明）、platform 组与继承成员、demo 演示仓（README 即引导）、两
条目录时间线子树、三个合并请求（可合/冲突/已合并）、main 的缺省规则与
release 的 merge-request-only 规则、alice 个人分支；仓库的 owner 记在 admin 名下
（2026-12-08 起）。种子全部走服务层 API（CreateCommit/ref
CAS/OpenMR/EnsureTimeline——锚定首推同款），幂等重跑为无操作。

**管理员重置与必须改密栅栏**（2026-11-21）：`POST /api/v1/auth/
reset-password {user}`（admin）把一个表账号的密码换成**新随机值——响应
里明文只出现这一次**，旧密码立即失效（缓存即刻清，自助改密同款），
`must_change_password` 起立。CLI 面：`banyan user reset-password <name>`
（凭据取自 `banyan login` 的会话，需 admin）。栅栏语义：

- web 层 `/api/session` 折进 `GET /api/v1/auth/whoami` 的 mustChange 位
  （管理员重置会落在**已登录浏览器**的下一次会话刷新上）；登录响应同带；
- 控制台把一切路由重定向到 Settings → Profile 的密码表单（带说明横
  幅），直到自助改密成功——token 与 SSH Keys 页也在拦下之列；
- **持久凭据铸造面在服务端同拦**：must-change 状态下 mint PAT 与加
  SSH key 答 403 `PASSWORD_CHANGE_REQUIRED`（随机密码不得铸造比自己
  活得久的东西）；git push 与 CLI 短时会话照常——那是随机密码自身的
  延伸，不是更长命的东西；
- 用户自助改密（`current` = 随机密码）即付清栅栏并清除标志，admin 旗
  标不动。

### 2b. 空仓的首笔提交（2026-12-05）

这一节记的例外已随部署级清单一起退役（2026-12-08，docs/design/branch-protection.md
§7，T169）。`auth.protected_branches` 从策略里删掉，分支名在策略层不再受保护：空仓
的首笔与之后的每一笔一样，谁被策略放行谁就能推，main 与别的名字同待。要保护一个
分支就给它建规则（`banyan branch rule set`，§8f）。配置解析是严格的，这个键在配置
里留了一个只用于报错的位置：启动时发现它非空就拒绝，错误里指向那条命令。升级不让
保护出现空窗——先在旧版本上给要保护的分支建规则，再去掉配置键。演示配置去掉了
清单，演示种子在 demo 仓的 main 上建缺省规则。

下面是退役前的样子，留作记录。`protected_branches` 是部署级的清单：列在里面的
分支名在每个仓库里都只有管理员能推，与仓库成员无关。开发者自己建了仓，首笔提交
却得等管理员来做——而仓库还没有任何提交时，这条规则没有东西可保护。static 策略自
2026-12-05 起在判定受保护分支时多看一眼元数据面（`meta.RepoStateReader`，banyand 接
线）：仓库一条时间线都还没有、推的又是它的默认分支（`repos.default_branch`，
缺省 `main`），任何已经走到这一步的写者都可以推；首笔落下之后分支照旧
仅管理员。

- 只放开默认分支那一个名字：清单里的别的名字（如 `release`）在空仓里
  也仅管理员；
- "空"指该仓没有任何时间线：先推了别的分支再推 main，不算首笔；
- 判定在策略层直接读元数据面，没有缓存窗口；读不到一律按仅管理员处理
  ——仓不存在、元数据面出错、没有接线都是。集群网关走策略快照
  （`RemotePolicy`），快照里没有仓库状态，那里的受保护分支语义不变；
- git push、`POST /api/v1/commit`、ref CAS 与 MR 合并走同一条
  `CanPush`，规则一处生效。令牌域与成员门的叠加不变：read 域令牌、
  受管仓的非成员照旧推不进。

受保护分支"谁能推"在各拓扑下当时并不一致——console 快照拓扑是 owner+，
static 拓扑是仅 admin（加上这一条例外）。2026-12-05 核对后没有把 static
改成 owner 模型，见 §5。分支保护重设计之后两处都只剩规则（§8f）：static
拓扑由规则回答，console 快照的项目保护清单同日退役（第 10 片，T170），
残留的清单在 console 启动时转成缺省规则。

## 3. 个人分支命名空间：monorepo 分支过多解法

约定 `refs/heads/<user>/<name>`（首段命中用户表即为个人分支）：

- **可见性**：仅本人 + admin 出现在广告（v1/v2）、Web 分支列表与 JSON 面的
  引用/时间线清单里（§2c）——
  千人 monorepo 里每个人的 WIP 分支只污染自己的视图，而分支本身
  是一等公民（同一 push/fetch/织入路径，无任何降级）；
- **不可绕过**：他人按裸 OID fetch 隐藏分支的对象被 want 覆盖检查
  拒绝（不止是广告过滤）；往他人命名空间 push 被 per-ref 门禁拒绝；
  JSON 面上按名字读答 404、按提交 id 读做祖先检查（§2c；按 blob/树对象 id
  直接读的那一档不检查，见那里）；
- admin 全可见是刻意的运维设计（巡检/恢复需要）。

## 4. 集群形态（gateway 抽象控制层）

策略源 = refs 服务（`/internal/authz/policy` 快照端点，集群内部面，网关
带 `internal_token` 来取，§0）；
网关 `auth.remote: true` 接线 `RemotePolicy`：**同一抽象 + 同步的
状态**（10s 缓存；同步失败保旧快照；从未同步 = fail closed 全
401）。规则永不复制到网关。一体化 demo 直接进程内 StaticPolicy
（`auth:` 配置节）。

快照里没有密码（2026-12-27，T250）：配置表的用户以 bcrypt 校验子的形式过线，不以
明文。明文只属于写下它的那份配置；refs 在第一次被取快照时按用户各算一次校验子，
之后复用；网关照账号表的办法校验——验过的凭据进同一张短 TTL 缓存，刷新快照时带
过去，每个凭据一次 bcrypt，不是每个请求一次。进程内的 StaticPolicy（一体化）仍
持有明文、常量时间比较，行为不变。

分支规则不在这份快照里，也不复制：网关角色的元数据面是
`RemoteMeta`，四个执法点每次写入经 refs 的内部 RPC 现读规则，规则只
存在 refs 服务自己的存储里（docs/design/branch-protection.md §1，
2026-12-08 补齐——此前网关角色上规则接口答 501，读不到规则）。
console 前置的无状态网关（`auth.upstream` + `RemoteMeta`）走同一条路。

规则读不到的时候（refs 是没有规则接口的旧版本，或者够不着）执法点不放行，读出来的
是一个错误而不是空集：git 面对分支写入答 `branch rules unavailable`，JSON 的提交与
改引用答 500；服务管理员在 git 面照旧（2026-12-14，T222，升级次序见
docs/design/branch-protection.md §7）。

管理员问题也在这份快照里（2026-12-09，T212）：`RemotePolicy.CanAdmin` 读快照的
`Admins`，网关上改规则、设 owner、改名、删仓这些门与一体化是同一副样子——快照
里的管理员才过得了管理面，库 owner 只过得了自己的那几样，快照没到之前谁也不是
管理员。此前 `RemotePolicy` 不答这个问题，三道门一见答不出就放行，任何有写权限
的认证身份都能在网关上改规则、把自己设成 owner、删仓（本机真二进制上量过）。
三道门的缺省同时翻过来了：答不出管理员问题的策略过不了管理员的门，不再放行。

console 前置的部署里，管理 API 经 console 的透传到达网关（docs/web/console.md
§5、§6，2026-12-10，T216）：透传带调用者自己的签名身份，没带凭据的不签任何人，
上面的门照常判；调用者读不到的项目在 console 就答 404，不发往网关。两者
之间的两个内部调用——网关取快照、console 踢刷新——各带共享密钥的签名，对面
只认这一种（T218）。

## 5. 边界与后续（诚实清单）

- ~~RPC 层只做认证~~ **已细粒度化**（2026-11-06，§8b）：管理端点走
  `auth.AdminChecker` 扩展缝（管理员/token admin scope），内容写
  （`/api/v1/commit`、`POST /refs`、建仓）走与 git wire 同一条
  CanPush；~~只读端点维持认证门~~ 读端点自 2026-12-10 起问 CanFetch 与
  VisibleRefs（§2c，T213）；
- 密码表现明存储于配置（demo 定位）；~~token 认证为 M5 下一项~~
  **已落地**（§8：元数据面 PAT，read/write/admin scope）；
- ~~受保护分支在 static 拓扑下不认 owner~~ 部署级清单已退役（2026-12-08，
  §2b）：static 拓扑下谁能推一个分支由仓库的规则回答，库 owner 的来法见 §8f。
  2026-12-05 核对时取舍过——让 owner 可推、并把建仓者记为 owner 会使新建的仓
  自动成为受管仓——当时只放开了空仓的首笔提交，owner 模型未采纳；分支保护
  重设计之后仓库记录上有了 owner 字段，归规则判定用。console 快照拓扑的
  项目保护清单也退役了（T170：启动时转成规则）；
- 仓级分支规则自 2026-12-07 起走统一判定（§8f，docs/design/branch-protection.md
  §4，T163/T164）：`protected` 是缺省规则——库 owner 直推、其他人经 merge
  request、没人能删，审批数对所有规则生效；规则是库 owner 或服务管理员的
  读写；
- Web 会话为进程内存（重启即登出）；生产需持久会话存储。

## 6. Web 演示（web/，TypeScript 零运行时依赖）

登录（凭证经 `/api/v1/auth/login` 单源校验，Web 不存密码表，会话
HttpOnly cookie）→ 仓库列表/建仓 → 仓库页**分支列表 = 登录者视角**
（个人分支可见性最直观的演示）→ 路径面包屑文件浏览 + blob 预览
（直接解析 git tree 对象格式；ref 列表来自与 git 客户端同一份
过滤广告）。所有请求携带会话用户凭证 → 服务端规则与 git 客户端
完全一致。`docker compose up -d`：Web 8101 / git 8100（compose 内
挂载 demo/auth-demo.yaml：alice/bob/admin，密码 demo）。
端到端走查手册（命令即脚本）见 [docker-demo.md](../operations/docker-demo.md)。

测试：T38（wire 全矩阵，真实 git 客户端 v0+v2）+ TestAuthorizationRPC
（认证门/login/建仓）；Web 端到端为实测验证（见提交记录）。

## 7. SSH 公钥身份（git-over-SSH，2026-10-25）

`IdentifyKey(user, keyBlob)` 加入 Service 缝——SSH 传输的公钥认证
（authorized_keys 行的 base64 载荷）与 Basic 认证同源解析为 Identity，
此后**走完全相同的四决策**：广告过滤、CanFetch、CanPush 对 ssh:// 会话
与 HTTP 会话逐字节同义。demo 策略 `auth.keys` 按用户配置公钥行；集群
网关经 refs 策略快照解析（快照携带 keys，fail-closed 语义不变）。传输
细节（会话形态/协商轮次）见 docs/gateway/git-compat.md §7b，T39 钉住。边界：SSH 传输要求
auth 必须开启（无钥匙表可认证任何人——拒绝启动而非裸监听）。

### 7a. 用户自管 SSH 密钥（2026-11-21，docs/design/data-model.md §17）

§7 的钥匙表原只有配置文件一源（demo 策略 `auth.keys`）；自此元数据面多一张
**用户密钥表** `ssh_keys`——控制台自助增删，与配置钥匙共存。识别顺序：密钥表先答
（`auth.KeyPolicy` 装饰器，SubtreeRulePolicy/MemberPolicy 同缝），命中即认证为密钥
**属主**——SSH 连接声明的用户名只是参考（hosted-git 惯例：URL 写 git@ 或 alice@，
密钥单独定账号）；未命中（含表查询出错）回落内层策略——配置钥匙照常工作，坏表
退化为内层裁决而非报错放行。一把密钥只属一个账号（fingerprint 主键全局唯一，
第二处注册 400）；SSH 密钥是**无 scope**凭证，故添加走 write-rank 门（read PAT
不得给自己铸造全权钥匙——token 铸造同款门）。内层规则（scope 上限、保护分支、
成员门）对密钥认证的身份照常叠加；AdminChecker 转发但密钥表从不放大管理面。

**API**（internal/rpc/sshkeys.go）：`GET /api/v1/auth/ssh-keys`（自己的密钥，新者
在前，不回显密钥材料）；`POST`（body `{key}`——恰好一行 authorized_keys，
x/crypto 解析并指纹化）；`DELETE ?fingerprint=`——指纹走查询参数而非路径段：
它是 base64 载荷、可能含 `/`（tokens 的十六进制哈希没有这个麻烦）。banyand 的
static 与 token-fronted 分支装配 KeyPolicy 于最外层；remote/upstream 拓扑维持
快照同步钥匙。`banyan-auth` exec（§6a）随之对控制台用户生效——密钥换短时会话，
CLI 登录不再需要配置钥匙。

## 8. Token 认证与可扩展性缝（2026-11-06，docs/project/roadmap.md M5）

**PAT（personal access token）**：`banyan_` 前缀随机明文（crypto/rand，
32B base64url），落库只存 sha256（`storage.TokenRegistry`——元数据面的
一张 `tokens` 表，四后端 conformance 同矩阵）。明文只在铸造应答里出现
一次。HTTP Basic(user, token) 即 git 客户端唯一需要的形态；非空用户名
必须匹配 token 属主（与 console 约定一致，docs/web/console.md §4）。过期与吊销在
**读取时**判定——吊销即刻生效，无缓存窗口。

### 8a. CLI 短时会话（2026-11-15，docs/client/cli.md §4.5）

薄 CLI **登录不走永久 PAT**：登录只换 **12h、write 域** 的会话凭证——同一张
tokens 表（`name="cli-session[:<device>]"`、`expires` 必填），读取时过期/吊销
语义复用；**每次铸造惰性清扫过期行**（会话随每次续签增行，不清扫即无限
增长）。会话的铸造只有两条程序化路径（下面的 SSH exec 与 web 批准），登录
不会顺手铸出永久凭证；PAT 是显式的一步——`banyan token create`
（docs/client/cli.md §5b）或直接调 `POST /api/v1/auth/tokens`，默认不过期，
明文只在应答里出现一次，`BANYAN_TOKEN` 把它交给 CLI 与 git。**铸造本身是
write 级行为**——read 域凭证在所有铸造端点一律 403，PAT 铸造的 scope 还
不得高于调用方自身（read 铸 write/admin、普通用户铸 admin 全被拒；凭证只
收窄、永不放大）：

1. **SSH 公钥**：gitwire SSH 传输新增 `banyan-auth [<label>]` exec——握手期的
   IdentifyKey 已完成认证，服务端就地铸造（`auth.MintSession`），stdout 一行
   JSON；label 命名设备（服务端消毒为 `[A-Za-z0-9._-]`，≤32 字符），管理员
   可按机器吊销。CLI 端 TOFU 钉主机指纹，会话过期后 401 → **经 SSH 静默
   续签**；
2. **web 控制台批准**：`POST /api/v1/auth/cli-session`（登录身份 → 为**自己**
   铸会话，scope 上限 write，body 可带 `label`）。web 层 `/cli-auth` 页
   （GitHub/GitLab OAuth 或本地登录后批准）以登录用户凭证调用它，会话经
   web 库 `web_cli_grants` 一次性中继（5 分钟窗、领取即焚）回到 CLI 轮询
   ——**握手 id 是中统能力本身，走 POST body**（请求行含查询串会进反代/
   访问日志，日志读者可抢先领取；GET 查询形态仅留一代兼容）。

`banyan logout` 在删本地凭证前 **best-effort 自吊销**（明文在手，
`DELETE /api/v1/auth/tokens/<sha256>` 本户端点；网络失败不阻塞本地登出）。
服务器经 `/api/v1/proto` 广播 `ssh`（`ssh.advertise`）与 `web`（`web_url`）
地址——两个都是可选配置，未广告即该路径不可用；`banyan merge-request open`
打印的链接落在广播的 `web` 上，没广播时落在所连服务器的源上（demo 的
`auth-demo.yaml` 配了这一项：网关与 web 控制台是两个源）。CLI 另接受克隆 URL 的
userinfo 作为 Basic 凭证（静态表/既有 PAT 形态）。

**scope 是上限不是旁路**：`Identity.Scope`（read < write < admin）由
凭证携带；TokenPolicy 装饰器在任何决策前先压 scope 上限（read 永不能
push，write 永不能管理），其余规则全部委托内层策略（静态密码表/上游
快照/远端快照）——**token 从不绕过内层规则，只收窄**。可扩展性即组合：

```go
svc := &auth.TokenPolicy{Inner: staticOrUpstream, Tokens: meta}
gw.Auth, api.Auth = svc, svc      // wire 层只见 auth.Service，零改动
```

装配（cmd/banyand）：all-in-one 在持有元数据时自动包裹 static 策略；
upstream console 形态不包裹（console 自有 PAT 体系，网关验签名，docs/web/console.md）；
纯网关角色无本地元数据，无 token 面（TokenRegistry 是可选接口，
远端 meta 不实现也不破坏编译）。

**token 生命周期 RPC**：`POST /api/v1/auth/tokens`（登录用户铸造，
应答唯一一次明文；scope 缺省 write，`expires_days` 可选）、
`GET /api/v1/auth/tokens`（本户清单；`?all=1` 需管理员——只回哈希，
永不回明文）、`DELETE /api/v1/auth/tokens/<hash>`（自吊销；管理员可
吊销任何人的；没发行过的哈希答 404 `NOT_FOUND`，2026-12-05 前是 500）。

## 8b. RPC 细粒度授权（同一扩展缝）

管理端点（repack、rename、repo delete、force-push 开关、placement、hooks、
`cluster/nodes`、`meta/backup`）经 `auth.AdminChecker`——**可选接口**，
策略实现它才生效，不实现维持原认证门（远端快照网关向后兼容）：
StaticPolicy=管理员表；UpstreamPolicy=console 快照 Admins；
TokenPolicy=admin scope 或内层管理员。内容写走 git wire 同一条
CanPush（`/api/v1/commit` 按解析后的默认分支判定保护分支；`POST /api/v1/refs` 同）。
其中 force-push 开关与 placement 的 GET 是例外：仓库的成员读得到（`requireStake`，
与 size、members 等管理读同一道门），改仍是管理员的事（2027-01-01，T277）。
建仓走**写权限级门**（认证 + scope≥write）：待建仓对 per-repo 策略
天然未知，upstream 快照下 CanPush 会 fail-closed 整个 console 两跳
建仓流——console 在自己侧做完产品级授权后以服务身份转发，网关的
AdminChecker 由此把快照里的服务主体 "console" 列为隐式管理员
（policy.go BuildSnapshot）。只读端点（log/diff/blame/objects/
fetch-trees/resolve）维持认证门。测试：T79（token E2E：read 可取不可
推、write 推过、吊销即刻 401、属主错配拒绝、明文只现一次）、T80
（RPC 分级：开发者 403 / 管理员 200 / admin token 管理 / read token
不能建仓不能动 ref）。

## 8c. 运行时子树访问规则 + GitLab SSO（2026-11-08，docs/integration/gitlab-integration.md 子树管理控制面）

**运行时规则**：`auth.subtree_access`（§2 的 YAML 种子）只在启动时读；
运行态规则住在元数据面——`storage.SubtreeRuleStore`（可选接口，
TokenRegistry 先例：memory + SQL 四后端同 conformance，表
`subtree_rules(repo, path, users)`，随 rename/delete 同事务迁移清理）。
`SubtreeRulePolicy` 装饰任意策略：**最浅覆盖规则管辖**（`/src` 的规则
同时管住 `/src/lib`——子树视图闭包向下包含，docs/web/console.md"在浅锚收紧"）；
**fetch 与 push 同门**；无覆盖规则的路径完全委托内层（从未管理规则的
部署逐字节不变）；规则面不可达=拒绝（fail-closed，与 /allowed 门同姿
态）；内层管理员恒过（管理员管理规则，锁死自己即锁死管理面）。反向
不可行是登记边界：`/src/lib` 的规则**不能**遮住 `/src`——浅锚服务整个
闭包（与 GitLab workhorse 仓库级授权同一结构性事实）。

**管理 RPC**：`GET/PUT/DELETE /api/v1/repos/<repo>/subtree-access`
（admin 门；PUT body `{path, users[]}`，path 为锚形 `/` 或 `/a/b`，
users 空数组=拒绝——开放靠删规则）。清单面
`GET /api/v1/subtrees?repo=`（认证门）：过滤 `/.woven` 内部族与
aux ref、按锚分组、每支线 head 带最近提交（subject/author/when）、
`projected` 标记默认支顶层目录的投影 ref 集。

**GitLabSSO 策略**（`auth.gitlab_sso: <url>` 配置才活，与 users 表/
upstream console 互斥）：HTTP Basic 密码位或 Bearer 头携带 GitLab 签发
token（OAuth2/PAT 同形），验证=一次 `GET <url>/api/v4/user`（按 token
sha256 缓存含负缓存，TTL 缺省 60s；GitLab 不可达=匿名 fail-closed）；
身份=GitLab 用户名，实例管理员（is_admin）应答 CanAdmin——即规则面
的管理者。SSH 缝保持匿名（GitLab 拓扑里 git-over-SSH 终结在
gitlab-shell）；分支可见性直通（GitLab 语义：项目成员见全部分支）。
装配：banyand 组合 `SubtreeRules(GitLabSSO)`；static+token 栈同样可包
（YAML 种子之外补运行态）。测试：T89（清单：过滤/分组/projected/
最近提交）、T90（GitLabSSO 假 GitLab + 规则栈：admin 设规则→bob 子树
clone 拒/过根 clone（边界断言）/push 同门/删规则恢复/非管理员 403）。

## 8d. 多 OAuth provider（2026-11-14，docs/web/web-layer.md）

GitLabSSO 的姿态推广到**多个同时受信的 token 发行方**：`auth.oauth`
列表（GitLab 实例、github.com 或 GitHub Enterprise 主机）。凭证形态不变
——Basic 的密码位（git 的 `oauth2:` / `x-access-token:` 约定）或 Bearer。

- **验证**：逐 provider 顺序探测（GitLab `GET <url>/api/v4/user`、GitHub
  `GET <api>/user`，GHE 走 `<url>/api/v3`），首个命中者生效；结果按
  (provider, token hash) 缓存 TTL 60s，**负结果同缓存**——GitLab token
  每 TTL 至多浪费一次 GitHub 探测，绝不每请求一探。一切失败=匿名，
  fail-closed。单测见 `internal/auth/multisso_test.go`（假 GitLab +
  假 GitHub：跨 provider 误探、缓存命中计数、三来源管理员）。
- **管理员三来源**：GitLab `is_admin` ∥ provider 级 `admins` 名单 ∥
  部署级 `auth.admins`（GitHub 的 /user 无管理员位，名单是唯一来源）。
- **配置**：`kind: gitlab` 必须给 `url`；`kind: github` 缺 url=
  github.com；id 缺省取 kind、重复 id 报错；与 users/upstream/remote
  互斥。legacy `auth.gitlab_sso: <url>` 归一为 `{id: gitlab}`，单实例
  部署仍走原 GitLabSSO 策略（行为逐字节不变）。示例见
  banyan.example.yaml。
- **web 层配套**（docs/web/web-layer.md）：web 层做多 provider 的
  authorization-code 登录与凭证代持，授权判定仍在 gateway 本节策略。

## 8e. 成员账本（2026-11-21，docs/design/data-model.md §16）

`auth.MemberPolicy`——SubtreeRulePolicy 同缝的装饰器，包在策略栈**最外层**
（banyand 的 static 与 SSO 分支装配；upstream 快照分支不包，该拓扑策略由
console 同步）。数据源是 meta 面的 `MemberStore`（组员表 + 仓库直接成员表，
0010 迁移）：

- **受管判定**：仓库有任一直接成员行、或其组（§15 标签）的组员表非空 =
  受管。受管仓库 download 需 viewer+、commit 需 developer+；部署 admin
  （内层 AdminChecker）凌驾。**未受管仓库原样透传内层策略**——从不管理
  成员的部署行为零变化。账本查询出错 fail-closed（受管且无 rank，静默拒）。
- **读门也归它**（2026-12-10，§2c，T213）：账本此前只管 git 面的两个决定，
  JSON 面上任何认证用户都读得到受管仓的内容。现在 `/api/v1` 的内容读问
  `CanFetch`——受管仓的非成员答 403，viewer 档读得到、写不进；仓库自己的管理
  读另放行库 owner 与管理员；没受管的仓照旧对每个认证用户开放。
- **适用范围**：账本挂在进程内的元数据存储上，一体化与独立部署才有。集群网关
  （§4，`auth.remote`）的元数据面是 `RemoteMeta`，不实现它——那里没有受管仓，
  读门在网关上只管 `subtree_access` 与个人分支。
- **只收窄不放宽的原则在此反转半步**：成员门决定"准入"，准入者仍完整走
  内层规则（scope 上限、保护分支、个人分支空间照常叠加）——与 SubtreeRule
  的叠加方向一致：外层定生死，内层定形状。
- 语义与表结构、继承解析（有效 rank=max(直接,继承)、直接授权必须严格高于
  继承）、API 面见 data-model §16；测试 T116/T117/T118。
- **成员表的写门槛**（2026-12-06 起，docs/design/branch-protection.md §1，T162）：
  仓库成员表与仓库的组标签归库 owner 或服务管理员，组员表归组的创建者或
  服务管理员——owner 档能保护分支，不能再让任何开发者随手授予。执法点不翻
  账本：`auth.OwnerChecker` 是策略栈的第二个可选问题（AdminChecker 先例），
  装饰器向内透传，MemberPolicy 读账本的 owner 档（直系或经组继承）再读仓库
  记录上的 owner，StaticPolicy 只读记录，UpstreamPolicy 读快照根锚点的
  owner 角色，RemotePolicy 问 refs 服务。门槛要两个问题都在：答得出管理员、
  答不出 owner 的策略下只有管理员能动仓库成员表；答得出 owner、答不出管理员
  的策略下只有 owner 能动（2026-12-09 起，T212——此前是不设门、认证即可写，
  集群网关的 RemotePolicy 就是这个形状；现在它从快照答管理员问题，两个都答
  得上；两个都答不出的策略下谁也过不了）。令牌域上限在门前。**删组
  走组员表这道门**（2026-12-09，T209）：`DELETE /api/v1/groups/<name>` 归组的
  创建者或服务管理员——它连带清掉成员表与仓库标签，只靠该组治理的仓库从此
  不受治理，任何开发者都能借此打开一个私有仓；此前它只要写权限级。

**导入 API 的授权**（同一扩展缝）：`POST /api/v1/imports` 走
`requireWriteRank`（建仓同级门）；目标仓必须不存在（409，导入只落新名）；
`source_authorization` 只在请求体里存在——用于那次 fetch，不落任何记录、
不进日志、不回显。任务状态机在 web 层的库里（gateway 面保持无状态）。

## 8f. 分支规则与库 owner（2026-12-07，docs/design/branch-protection.md §4、§6）

规则是仓级数据（`branch_rules`，键带锚点），执法点每次写入现读，不走快照。判定
是一份纯函数 `meta.BranchRule.Judge`：输入规则、动作（推进 / 回滚 / 删除）与写入
者的档位，输出放行或拒绝的原因。git 面的 receive-pack（根仓、子仓 clone、投影
引用 `refs/banyan/tree/<dir>`）、`POST /api/v1/refs`、`POST /api/v1/commit`、
`POST /api/v1/sync` 都调它；merge request 的合并由服务层数目标规则的审批数，
档位是任何开发者。

写入者的档位由 `auth.WriteRank` 从策略栈回答：策略层先裁（`CanPush`——令牌域、
成员门、个人命名空间、子树规则都在那一处），放行的写者是 developer；
`OwnerChecker`（§8e）说是库 owner 就是 owner；`AdminChecker` 说是服务管理员就不受
规则约束。dev 面没有策略也没有身份，人人都是 developer，规则照常生效——与此前
merge-request-only 的做法一致。规则只能更严，不能放宽策略层。

删除多问一句（2026-12-10，T220，那份设计的 §2）：分支删掉之后可以用任何历史重建，
所以 `force_push` 为假时，`delete` 与 `direct_push` 都放进来的开发者不能删
（`delete-rewrites`）——否则删一次再推一次，就是 `force_push` 那一行拒绝的那次改写。
库 owner 与服务管理员照规则删，直推不进这条分支的开发者也照规则删。

规则按锚点链叠加（那份设计的 §3，T166）：写 (锚点 A, 分支 X) 这条时间线时，生效的
是 X 在 A 以及 A 的各级祖先锚点上的规则，逐字段取严——`direct_push` 与 `delete`
取更窄的圈，`force_push` 要都允许，`approvals` 取最大（`meta.RuleSet.Effective`）。
根的规则管到每一级目录的同名分支：根仓的视图是把各级目录时间线织进来的结果，保护
停在根上就是空的。目录自己的规则只管这个目录及其下级，根的同名分支不受影响，它也
放宽不了祖先定下的规矩。子仓 clone 的推送、投影引用、带 `sub` 的 commit 与 sync
都按链判。

git 面一律拒绝删除默认分支，管理员也一样——wire 上表达不了 force，消息指向
`banyan branch delete --force`；API 面上删默认分支照旧要 `force`。规则的写归库
owner 与服务管理员（`requireRepoOwner`），读要在这座仓里有份（§2c）。

规则在 JSON 面上就是契约的 `BranchRule`（2026-12-08，T167）：四个设置加锚点都在
答句里，`level` 留作派生标签与 PUT 的两档简写；PUT 写整条规则，没给的字段取缺省
（库 owner 直推、禁删、禁改写、一个审批），PATCH 只改点名的字段，查询串 `sub` 选
时间线。写错的规则答 400 `INVALID_ARG`；非根锚点上的 `direct_push: none`
算写错（2026-12-10，T215）——目录时间线没有 merge request 当第二条路。规则拒绝一次
写入时 API 面答 403 `BRANCH_PROTECTED`，`data` 带
`{repo, ref, anchor, reason}`——`POST /api/v1/refs`、`POST /api/v1/commit`、
`POST /api/v1/sync` 三个入口同一个信封。

库 owner 自己是一个资源：`GET /api/v1/repos/{repo}/owner` 答记录上的 owner 与调用者
的档位（`viewer_rank`：developer、owner、admin），读同样要在这座仓里有份（§2c）；
`PUT` 转让，
现任 owner（记录上的，或 owner 档的成员）或服务管理员可做，没有 owner 的仓只有
服务管理员能指定第一个（答不出管理员的策略下这道门谁也过不了，T212）。名字
照单全收，不核对用户表——哪些名字登得进来是策略层的事。

回滚是规则的第三行（`force_push`）：根分支上的回滚按纯祖先判定——广告头不是新头
的祖先，`view.Service.Rewinds` 回答——再交给规则那一行。缺省规则下库 owner 也回滚
不了（git 面 `non-fast-forward: update would rewind the timeline`）；规则开了
`force_push`，库 owner 回滚得；服务管理员不受规则约束。带规则分支上的回滚落地后
网关重置这棵分支的织入家族，视图跟着新历史走。API 面上带规则分支的改写与删除，
谁来都要 `force`（400 `FORCE_REQUIRED`，管理员也在内），没有规则的分支照旧。

子仓时间线上的回滚守卫仍是内容前向闸（[git-compat.md](git-compat.md) §6a，`sync`
与 rebase 恢复靠它放行内容保持的重写），过得去过不去归链上的规则：链上有规则时
规则独自决定——`force_push` 放行，服务管理员不受约束——仓库级 force-push 开关不再
被问；没有规则的子树分支仍由开关管。放行的回滚落地后重置织入家族，与开关同一条
路。测试 T163（判定函数，表驱动）、T164（真 git 与 API 上的推进与删除）、T165
（回滚）与 T166（沿链叠加，含子仓的回滚）。

## 8g. 外部身份登录：飞书（2027-01-02，docs/design/data-model.md §19）

GitLab/GitHub 那一套是 token 透传——网关拿凭证回提供方问"是谁"。飞书的用户
token 两小时过期、长 1~2 KB，装不进会话的凭证位，也不该存。所以这一类登录换
骨架：**提供方担保的人 → 账号表里的账号 → 网关签发的 banyan 会话令牌**。调用方
只代持这个令牌，`/cli-auth`、PAT、git 通道零改动。

- **配置**：`auth.sso` 列表，每项一个应用——`kind: feishu`、`app_id`、
  `app_secret` 必填；`base_url` 缺省 open.feishu.cn，Lark 租户填
  open.larksuite.com；`label`、`scopes`、`auto_register`、`username_from`
  可选。id 缺省取 kind、重复拒绝。只在一体化角色生效（集群网关没有账号表可
  绑），与 remote/upstream/gitlab_sso/oauth 互斥，可与 `auth.users` 并存。
  配置了它，进程就落在账号表那条分支上——哪怕 `-dev` 下没有配置用户。
  `Describe()` 只报 provider 个数。
- **换人**：`internal/sso`。调用方把浏览器送到提供方授权页后拿回 code，调
  `POST /api/v1/auth/sso/session`；网关以 code 换用户 token、读一次用户信息，
  token 随即丢弃。人的稳定标识取 union_id（同一开发者名下各应用相同；没有
  就退到 open_id），open_id 另存——消息发给它，卡片回调带回来的也是它。
- **三条出路**：已绑定 → 签会话（绑定挪到本次的地址与名字）；未绑定且
  `auto_register` → 用档案里的名字建号再签会话；其余 → 答一张 10 分钟的
  **票据**（HMAC，密钥是应用的 app_secret，内容是提供方担保的人）与建议
  用户名，调用方据此出「关联账号」页。建号时撞上已有账号不建、换下一个候选，
  绝不合进已有账号。
- **建号**：`users` 表的 insert-only 门 `CreateUser`——同一瞬间两个人挑了
  同一个名字，后来者 409 `CONFLICT_SSO_NAME`，绝不共享账号。新账号的密码是
  随机值、明文即弃：本人经提供方登录，要密码走管理员重置（§2a）。用户名
  候选依次是 user_id、邮箱与企业邮箱 `@` 前的部分、ASCII 名字与 en_name、
  open_id（`username_from` 可把 email 或 name 提到最前）；配置文件里的账号名
  与已有的账号名都算被占。本人在页上挑的名字走同一条规则：小写字母、数字、
  点、下划线、短横线，首尾不加点或短横线、没有连续的点——名字是自己起的，
  不能把聊天客户端会当成标记的字符带进去。
- **绑定与解绑**：`POST /api/v1/auth/sso/identities {provider, ticket, user,
  password}` 匿名可调，要证明对账号的控制——密码对，或带着已是该用户且
  **write 域**的会话（它要签一张会话，read 凭证不是证明，与 `/cli-session`
  同一条规矩）。绑定趟从个人页发起时，web 层把 code 交给 `POST …/session`
  带 `link: true`：网关只答票据，`auto_register` 不在这一趟建号——否则人会
  得到一个自己的新账号，发起的那个账号反而永远绑不上。人已绑到别的账号、或该账号已持有同一提供方的身份，答 409
  `CONFLICT_SSO_LINKED`。`DELETE /api/v1/auth/sso/identities/{provider}` 解
  自己的绑定（同样 write 域），没有答 404。
- **会话**：`auth.MintSessionAs`（`MintSession` 是它 write 域的薄封装），名字
  `web-session:<provider>`，域跟随账号——`is_admin` 的账号与配置文件
  `auth.admins` 点名的账号拿到 admin 域（与密码登录同一判法），其余 write；
  12 小时，令牌表里可按名吊销。`whoami` 自此带 `identities[]`。
- **卡片回调里的人**：通知卡片的「批准」按钮点下去，长连接带回的只有 `open_id`——
  它在该应用内指回一条绑定（§19），绑定指回账号。这一步没有任何凭证，靠的是连接
  本身：应用凭据换来的 websocket，由本进程拨出（service-api.md §3.5）。随后的门与
  `POST …/approve` 相同——请求所在目录的 push 权限，分支规则与成员治理照常判——
  再走同一个 `ApproveMergeRequest`，作者不能批准自己的票。
- **码表**：`SSO_DENIED`（401，提供方拒了 code、没说出人，或档案里的标识长过
  了账号面的列）、`SSO_UNAVAILABLE`（502，提供方没答或限流，可重试）、
  `SSO_TICKET`（400，票据无效、过期或不是这个 provider 的）、
  `CONFLICT_SSO_NAME` 与 `CONFLICT_SSO_LINKED`（409，CLI 退出码 1）、`NO_SSO`
  （501，没配或元数据面缺表）；其余是 500 `INTERNAL` 的一句话，存储失败的
  原文只进日志（这些调用匿名可打）。`GET /api/v1/auth/sso/providers` 匿名
  列 provider（id、kind、授权页地址、client_id、scopes），不含密钥。CLI 面
  `banyan user sso ls | link | unlink`（docs/client/cli.md §5b）：`link` 打印
  控制台的绑定页地址，在已登录的浏览器里打开才绑得上。测试 T280–T286。

## 8h. 外部身份登录：企业微信（2027-01-02，docs/integration/wecom-integration.md）

同一个骨架（§8g），换一类提供方：企业微信不是 OAuth 应用，是"企业 + 自建应用"。
浏览器带回来的 code 由网关以应用的凭据换成 `userid`——它是企业内对人的稳定标识，
也是应用消息的收件地址，所以绑定键与地址是同一个值。

- **配置**：`auth.sso` 里一项——`kind: wecom`、`corp_id`、`corp_secret` 必填，
  `agent_id` 要是正整数；`label`、`auto_register`、`username_from`
  （`userid | alias | name`）可选。与飞书的项可以并列。
- **换人**：`internal/sso` 的连接器接口——飞书与企业微信各一个，服务只认它交出的
  人（绑定键、地址、名字、候选用户名的来源）。企业微信以 code 调 `auth/getuserinfo`
  换成员，再读一次通讯录拿显示名；code 只用一次、5 分钟即废。扫的是企业外的人时
  只回 openid、没有 userid，答 `SSO_DENIED`，不建号。
- **应用凭据**：`access_token` 由 corp_id 与 corp_secret 换来，7200 秒，按应用缓存在
  进程里，不落库；被企业微信判作废（42001、40014）时丢缓存换新重发一次。
- **两个客户端一副骨架**：`internal/feishu` 与 `internal/wecom` 各留自己那家的事——
  端点、回包字段名、错误码；请求怎么发、失败时地址怎么从错误里抹掉、应用凭据怎么
  缓存与换新、拒绝怎么读成「可重试」或「凭据作废」，都在 `internal/imclient` 写一遍。
- **三条出路、建号、绑定与解绑、会话**：与 §8g 同一套状态机，`provider` 是这一项
  的 id。用户名候选依次是 userid、alias、ASCII 名字，都折成小写。
- **卡片上没有回调**：企业微信应用的按钮要回调到服务端，得有一个对它可达的回调
  地址——那是入站。所以「批准」是一条链接（请求页 `?approve=1`）：控制台打开
  这张请求、问一次、再调 `POST …/approve`——门与 §8g 的卡片动作相同，只是人带着
  自己的会话（service-api.md §3.4）。
- **码表**：与 §8g 相同（`SSO_DENIED`、`SSO_UNAVAILABLE`、`SSO_TICKET`、
  `CONFLICT_SSO_NAME`、`CONFLICT_SSO_LINKED`、`NO_SSO`）。`GET
  /api/v1/auth/sso/providers` 对企业微信多带 `agent_id`（其余 kind 为空串），
  `authorize_url` 是它的扫码登录页；客户端内免扫码的另一条地址由 web 层按 UA 选
  （web-layer.md §2a）。CLI 面 `banyan user sso ls | link | unlink` 不分 kind。
  测试 T294–T296。
