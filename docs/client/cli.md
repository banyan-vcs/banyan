# banyan CLI 命令设计

> 参考 git 常用命令面梳理，是命令面的设计说明。实现（`internal/cli`、`cmd/banyan`）的完整命令参考是生成的
> [skills/banyan/references/cli.md](../../skills/banyan/references/cli.md)，有测试盯着它与命令树同步；本文讲为什么这样设计。核心立场（用户决策）：**不默认 clone 全仓，最小化下载；
> 读操作（log/blame 等）经常性走 API，由服务端完成**。

## 1. 设计原则

| 原则 | banyan 映射 | 现状 |
|---|---|---|
| 客户端永远在线，按需取对象 | CLI 无离线承诺；默认只下载工作区所需 | 已落地（§7） |
| 客户端-服务端不对称：历史/合并服务端算，客户端只有工作区 + 有界缓存 | log/blame/diff 全走 RPC；commit 服务端组装 | log/objects RPC 已有 |
| 版本控制即 API：CI/工具可完全没有本地仓 | 所有读操作均有 RPC 形态，检出可选 | 部分 |
| 提交廉价、增量、无锁；ref 移动与变更创建解耦 | 目录时间线追加即发布，head 单点 CAS；根视图读时装配 | **v5 写路径已同构** |
| 工作区按读付费（sparse/virtualized） | 子树即仓库（`/tree/<path>`）；仓内再稀疏化 | 子树已有 |

关键取舍：banyan 对象模型仍是 git（blob/tree/commit）。thin CLI 走
API 直取内容寻址对象；git 客户端走 wire pack——**同一服务端双协议面**，不另造对象格式。

## 2. 客户端形态：薄工作区（默认）

```
.banyan/
  config        # server URL / repo / scope(子树路径) / token 引用
  manifest      # 检出基准 {commit OID, tree OID, 文件→OID 清单}
  cache/objects # 内容寻址 blob 缓存（LRU 上界，可随时清）
工作区 = 普通目录，无 .git，无本地历史

2026-10-25 review 复核（T22c）：状态模型确认**无全局仓库配置**——一切工作区状态在 `.banyan/`（config.json + manifest.json + 可清缓存；磁盘足迹 KB 级，比 .git 轻一个量级），全局仅有登录凭证表（`~/conf/banyan.yaml`：多主机 + 默认主机，§4.5a——工作区之外的唯一状态），`BANYAN_SERVER` 是临时覆盖、default_host 是链尾回退。补齐 .git 同款语义：**向上工作区发现**——任意子目录调用命令都会沿目录树向上找到 `.banyan/config.json` 锚点，子目录 status/commit 作用于整个工作区（与 git 子目录行为一致）；工作区之外报明确错误（exit 2）。
```

- 薄工作区天然无历史：log/blame/diff/show 永远问服务端，从不下载提交闭包；
- `--git` 姿态退回完整本地 git 仓（promisor 指向 banyan，见 §6），给离线/IDE 深度场景留后门；
- `--depth` / `--filter` 等减量选项只属于 git 姿态——薄工作区本身就不取历史。

## 3. 命令面（对照 git 常用命令）

### 3.1 取码与同步

| git | banyan | 网络/执行 |
|---|---|---|
| `git clone <url>` | `banyan clone <url>[/tree/<dir>]` | 默认最小化：HEAD 根树 + 检出文件 blob；`--sparse <dirs>` 只物化指定目录；`--git` 全量本地仓 |
| `git fetch` | `banyan fetch` | 服务端 tree-diff → 只取变更 blob，更新 manifest，不动工作区 |
| `git pull` | `banyan pull` | fetch + 快进物化；基线落后提示 `--rebase`（服务端重放，§4.3） |
| ——（partial 补取） | `banyan fetch-objects <oid>...` | 批量对象 RPC（懒回填内部命令；restore/cat 兜底） |

clone 协商差异（对照 git 的 have/want pack 协商）：native CLI 不做协商，按树递归
请求不可变对象——可断点续传、任意 HTTP 缓存可服务。
pack 协商留给 git 协议面（含 have 减除，docs/storage/indexing-packing.md §3.1）。

### 3.2 本地与提交

| git | banyan | 说明 |
|---|---|---|
| `git status` | `banyan status` | manifest vs 工作区，离线可算（树嵌在 manifest） |
| `git add` | ——（取消） | 快照式：commit 时全量扫描工作区，无暂存区 |
| `git commit` | `banyan commit -m` | 网络提交，服务端组装（§4.2）；目录级时间线 ⇒ 零跨目录锁 |
| `git push` | `banyan push` | 仅 `--git` 姿态（wire receive-pack）；薄工作区 commit 即发布 |
| `git restore` | `banyan restore [<path>]` | 回 manifest 状态；缓存被逐则回填 |
| `git checkout/switch` | `banyan switch <branch\|tag\|oid>` | 换 manifest 基准 + 增量物化（detached OID 允许） |

### 3.3 历史与阅读（全部远端，零下载）

| git | banyan | 服务端 |
|---|---|---|
| `git log [<path>]` | `banyan log [path] [-n N] [--rev <branch>]` | `/api/v1/log`；path 是文件时答改过它的提交（T138） |
| `git diff` | `banyan diff <from>..<to>` / `<from> <to>` / `[<rev>] [--path <p>]` | `/api/v1/diff`，字节即 `git diff` 的输出；单个 revision 对它的第一父 |
| `git show` | `banyan show [<rev>]` | commit 对象（objects）+ 对第一父的 diff；`--json` 是拼装的结构。rev 是注释标签时先打标签（tagger、时间、说明），再打它指向的提交 |
| `git blame` | `banyan blame <path> [--rev <branch>] [--raw]` | `/api/v1/blame`（`--line-porcelain`，CLI 排版，`--json` 逐行成数组） |
| `git log --follow` | ——（未建） | `log <path>` 只认路径本身，不跟改名；`/api/v1/file-history` 仍待建 |
| `git show <rev>:<file>` | `banyan cat [rev:]<path>` | 工作区内 HEAD 走本地缓存；其余走 `/api/v1/repos/<repo>/raw/<path>` |

这一节的命令带 `-R` 时不要求工作区（§5b）；在工作区里不带 `-R` 照旧读工作区的仓库与分支。`--rev` 与各处 revision 收分支名、标签名或提交 id：读某个发布标签或历史提交时的文件、目录与日志，服务端原先只认分支，答出来是“仓库是空的”（T142）。

### 3.4 refs 与仓库

| git | banyan | 服务端 |
|---|---|---|
| `git branch` | `banyan branch`（裸=ls）· `create`/`delete`/`rename` | `/api/v1/refs`；写走引用 CAS（§5b） |
| `git tag` | `banyan tag`（裸=ls）· `create [-m]`/`delete` | 同上；带 `-m` 是注释标签，对象经 `objects/content` 上传 |
| 远端建仓 | `banyan repo`（裸=ls）· `create`/`show`/`edit`/`delete`/`rename`/`members`/`force-push`/`placement` | `/api/v1/repos` 及子资源 |
| —— | `banyan group`· `ls`/`create`/`delete`/`members` | `/api/v1/groups` 及成员 |

### 3.5 工作流与运维（后续里程碑）

| 命令 | 对标 | 里程碑 |
|---|---|---|
| `banyan snapshot` | `git stash`（快照式本地状态） | M4 ·**已落地**（§3.7，T91） |
| `banyan stack` | 栈式变更（stacked changes） | M4 ·**已落地**（§3.8，T92） |
| `banyan sync` / `merge` / `rebase` | 服务端合并/重放（子树对根对齐） | sync **已落地**（§3.9，T93）；merge/rebase 待建 |
| `banyan auth login` | token（PAT / CI job token） | M5 |
| `banyan admin`· `nodes`/`timelines`/`subtrees`/`repack`/`backup` | 运维面（巡检/对账/快照；拓扑建立与镜像待建） | M5 ·**已落地**（§5b，T271） |

不设 grep/search——搜索属派生索引范畴，随派生数据机制远期评估。

## 4. 关键协议

### 4.1 clone / pull：树递归 + tree-diff 增量

```
POST /api/v1/fetch-trees {repo, sub?, rev|tree, have_tree?, paths?}
→ {trees: {oid: raw}, blobs: [oid|内联内容]}   # 小 blob 内联，大 blob 走 objects 分批
```

- clone：无 `have_tree`，自根树递归；
- pull：`have_tree` = 本地 manifest 树，服务端只返回 diff 路径上的新树与新 blob——
  **下载量 = 两次检出的差异**，与历史深度无关；
- 全部内容寻址不可变 ⇒ 断点续传 + CDN/代理可缓存。

### 4.2 commit：服务端组装（changeset 语义，git 对象落地）

```
banyan commit:
1. 扫描工作区 vs manifest → 变更清单 [{path, blob|删除}]
2. POST /api/v1/objects（带 payload）上传新 blob     # 只传新内容
3. POST /api/v1/commit {repo, sub?, base, message, changes[], author?}
   服务端：载 base 树 → 仅沿变更路径重建子树 → 新 commit 锚入目录时间线
→ {head, root_view}    # root_view = 织入后根视图 OID（CI/webhook 定位用，docs/design/big-picture.md §3.2）
```

changeset 语义（"相对首父的变更清单 + 内容寻址指针"）直接落地为标准 git
树/提交——git 客户端与镜像拓扑完全无感。同目录并发冲突：base ≠ 服务端 head →
拒绝，提示 `banyan pull --rebase`（服务端按变更清单重放到新 head）；真冲突则
返回双方内容，CLI 物化冲突标记，解决后重新 commit。

### 4.3 RPC 契约汇总（HTTPS + JSON）

| 端点 | 状态 |
|---|---|
| `/api/v1/objects` `/api/v1/timelines` `/api/v1/log` `/api/v1/repack` | **已有** |
| `/api/v1/fetch-trees` `/api/v1/commit` `/api/v1/objects/content`（上传）/ `GET /api/v1/objects`（单取）/ `/api/v1/refs`（GET ls + POST CAS）/ `/api/v1/resolve` / `GET /api/v1/repos` | **已落地**（2026-10-23，T22 钉住） |
| `/api/v1/objects/batch`（blob 批量下行）/ `/api/v1/proto`（能力广播） | **已落地**（2026-11-15，§4.4） |
| `/api/v1/diff` `/api/v1/file-history` | M2 |
| `/api/v1/blame` | M3 |

选 JSON 而非 gRPC：联调成本低；M3 blame 大文件若需流式再升级。所有读响应带
`ETag: <视图 head OID>`——不可变 ⇒ 浏览器/CDN/Agent 工具链可缓存。
端点 schema 与服务层归属（httpd / Gitaly 双前端共核心）详见
[service-api.md](../gateway/service-api.md)。

### 4.4 CLI 原生协议（cliproto，2026-11-15 落地）与多版本兼容契约

CLI 是 banyan 自己的客户端，走**专用 API 车道**（`internal/cliproto` 双端共享
编解码），不受 git 兼容协议语义约束——git 面仍是通用 git 客户端的边界，两者
互不污染。已落地的 proto-2 特性：

- **fetch-trees v2 帧**（`"format":"binz"`）：记录级 zlib（文本负载 ~1/3-1/5
  原始字节）+ `d` 差量记录——pull 时 ≥64KiB 的变更 blob 对客户端持有的旧版出
  REF_DELTA 式差量（客户端 `gitdelta.Apply` 后**再过一次内容哈希**，失配即整只回取）；
- **帧头报总量**（2026-12-31）：fetch-trees 的二进制帧头带两个可选字段——`counts`
  （树、blob、delta 各自的记录数）与 `bytes`（解压后的字节数，delta 记一条算整个
  帧体），客户端据此把进度写成 x/y（§5c）。JSON 面不带它们：帧格式不在契约内，
  老服务器不带字段时客户端只报已收，老客户端忽略这两个字段；
- **上行二进制帧**（`Content-Type: application/x-banyan-objects-1`）：commit
  上传去 base64 去 JSON，记录级 zlib，>64MiB 自动分批；
- **objects/batch 下行**：pending 大 blob（>256KiB 内联线）按 256 oid/批 × 4
  并发连接回填，替代逐 oid 串行 GET；
- **传输层**：流式请求（fetch-trees/对象取）无整体墙钟超时（拨号/TLS/响应头
  仍有界）——慢链路上的大 clone 不再 60s 中途夭折；物化写盘走有界 worker 池；
- **本地**：manifest 携带 size+mtime stat 缓存（status/commit 扫描从
  O(总字节) 降为 O(文件数)，git index 同款）；cache 按 oid 前两位分片（读时
  自动迁移旧平铺条目）、mtime 顺序淘汰到 1GiB 上限（`banyan gc -max-mb N` 显
  式清扫，clone 完成时自动过线即清）。

**多版本兼容契约**（三层，全部自动降级、无锁步升级要求）：

1. **能力广播**：`GET /api/v1/proto` → `{"proto":2,"features":[...],"ssh":...,"web":...}`；
   无此端点的老服务器 = proto 1。客户端把答案缓存在 `.banyan/server.json`（24h TTL），
   proto-2 快路径先查缓存再启用——老服务器永远不付试错往返（大 clone 也不会
   被降级成 1.33x 的 JSON 框架两次）；
2. **帧内版本魔数**：每条线格式自带版本（`banyan-fetch-2` 等），解析器按魔数
   自适应——新客户端对老服务器拿到 v1/JSON 照常解析；
3. **失配自愈**：被缓存背书的快路径失败（如上行 400）→ 丢弃缓存、就地降级
   （JSON 重试/逐 oid 取），下次命令重新发现能力。

服务端兼容窗：JSON 框架与 v1 帧无限期保留；proto-2 特性按 features 列表增
量广播，客户端必须把未知 feature 视为可忽略。

### 4.5 认证：登录换短时会话，PAT 显式铸造（2026-11-15 落地）

**登录不换永久 PAT。** CLI 登录只换取**12 小时、write 域、可吊销**的会话凭证
（docs/gateway/authorization.md §6a），按服务器能力广播（`/api/v1/proto` 的
`ssh`/`web` 地址）择路：

1. **SSH（首选）**：`banyan login <server> -u <user>` 用 agent（Unix socket
   或 Windows OpenSSH 命名管到）或默认钥匙（`BANYAN_SSH_KEY` 可指定）连
   服务器广告的 SSH 地址执行 `banyan-auth <主机名>` exec——公钥完成认证，
   服务端就地铸造**带设备标签**的会话（`cli-session:<host>`，管理员可按机器
   吊销）。passphrase 保护的钥匙在终端解锁一次（回显关闭；非交互用
   `BANYAN_SSH_PASSPHRASE`）。主机指纹 TOFU 钉在配置的 `ssh_host_keys`，
   **变更即拒**。会话过期/被吊销后的下一次请求 401 → **经 SSH 静默续签**，
   用户零感知；
2. **web/GitLab OAuth（无 SSH 时）**：服务器广告 web 控制台地址时，
   `banyan login` 打印 `<web>/cli-auth#<一次性握手 id>`（并尝试打开默认
   浏览器，`BANYAN_NO_BROWSER` 关闭）并以 2s 周期轮询——用户在控制台用既有
   会话或 GitHub/GitLab OAuth 登录后点批准，短时会话经一次性授予中继回 CLI
   （5 分钟窗口、领取即焚；**握手 id 走 POST body**——查询串会进访问日志，
   而它就是领取凭证的全部能力）。此路径**不刷新**：过期重跑 `login`（401
   报错自带该提示）。

凭证存多主机配置 `~/conf/banyan.yaml`（0600，见 §4.5a）；每个请求
带 `Authorization: Basic <user>:banyan_…`；`login --status [--json]` 逐台
**并发探活**（valid / rejected / EXPIRED / unreachable）；`logout` 先
**best-effort 自吊销**服务端会话再删本地凭证（网络不可达不阻塞）。另：克隆
URL 的 userinfo（`http://alice:demo@host/…`）现在直接作为 Basic 凭证生效
（原先被丢弃）。

本节说的是登录与配置存储。agent / CI 的非交互通道另有一途——`BANYAN_TOKEN`
经环境变量携带个人访问令牌，优先于已存会话，永不写进配置；令牌本身由
`banyan token create` 显式铸造，明文只输出一次，默认不过期（§5b）。

### 4.5a. 多主机与默认主机（gh 式，2026-11-15 落地）

私有化部署没有公网统一登录——每台 banyan 服务器是一座孤岛，凭证按**主机**
记录在同一个 YAML（docker login 模型），其中一个被标记为默认：

```yaml
# ~/conf/banyan.yaml（--config <file> / BANYAN_CONFIG 可改路径；0600）
default_host: http://banyan.corp:8080
hosts:
  http://banyan.corp:8080:
    user: alice
    token: banyan_…          # 12h 会话——永非永久 PAT
    expires: 1763000000
    method: ssh              # ssh 会话 401 静默续签
    ssh: banyan.corp:8022
  http://banyan.example.io: {user: bob, method: web}
ssh_host_keys:               # SSH TOFU 主机指纹钉扎（变更即拒）
  banyan.corp:8022: c3NoLWVkMjU1MTk…
```

- **server 解析链**：`参数 > 工作区 .banyan/config > BANYAN_SERVER > default_host`
  ——`repo ls` 等无工作区命令走同一条链的尾部两级（`repo ls` 输出项目树：子项目按 `parent` 缩进两级空格、多级叠加，docs/design/data-model.md §14）；
- **`banyan user reset-password <name>`**（2026-11-21，服务端管理命令）：
  admin 凭据重置一个账号的密码——**新随机密码只在终端打印一次**，账号
  下次登录 web 时必须自助改密（must-change 栅栏：控制台只放行
  Settings → Profile，PAT/SSH-key 铸造面 403，docs/gateway/
  authorization.md §2a）。server 解析走 `BANYAN_SERVER > default_host`
  （无工作区语义——这是对服务器的操作，不是对克隆的）。
- 首次 login 的主机自动成为 `default_host`（gh 同义）；切换显式走
  `banyan host use <server>`，**无参时是编号菜单**（终端从多站点中选择，
  空值/EOF 退化为提示语）；
- `banyan host ls [--json]`：全部主机一览——默认 `*` 标记、user/method/
  过期时刻/时钟状态；`login --status` 是它的探活版：逐台真发一次认证请求
  （valid / rejected / EXPIRED / unreachable），显式给 server 时只报该台、
  缺凭证 exit 1；
- `logout` 无参且多主机时先选目标；被删的是默认主机则 default 置空
  （**不静默改指**——下一次默认由用户显式 `host use`）；
- 上一代 `~/.banyan/credentials.json` + `known_hosts.json` 首次加载自动
  迁移（旧文件留置原地，其 12h 会话自行过期）。

与 gh 的对照（语义对齐、命名对齐）：

| gh | banyan |
|---|---|
| `gh auth login` | `banyan login [server]`（无参=已知主机菜单＋新地址项） |
| `gh auth status` | `banyan login --status`（逐台网络探活） |
| `gh auth switch` | `banyan host use [server]`（切换默认主机） |
| `~/.config/gh/hosts.yml` | `~/conf/banyan.yaml`（`--config` / `BANYAN_CONFIG`） |
| `GH_HOST` | `BANYAN_SERVER`（链位更高——临时覆盖，不改配置） |

## 5. 输出约定（Agent 友好）

- 全命令 `--json` 机读输出，默认人读；字段名稳定；
- 非交互默认（无提示式向导），只读命令幂等；
- 退出码：`0` 成功 / `1` 冲突 / `2` 服务端错误 / `3` 网络错误——脚本可分支。

### 5a. 命令分发（spf13/cobra，2026-11-28 落地）

命令树由 spf13/cobra 构建（internal/cli）：`banyan --help` /
`banyan help <command>` 生成帮助，`banyan completion <shell>` 出补全脚本。
行为契约不变：`Run(argv, stdout, stderr) int` 接缝、退出码语义、
"error:" 前缀诊断都保留；单横线长旗标（`banyan gc -max-mb 64` 这类
历史拼法）与双横线等价解析；全局 `-C` / `--config` 现在可出现在
子命令之后（旧解析器只认前置）。`merge-request` 是规范拼写，
`mergeRequest` 作为别名保留（初版分发词）。

### 5b. API 通道：无工作区直连契约（2026-12-04 落地）

契约在 `/api/v1/openapi.json`（api/README.md），CLI 的类型化客户端由它
生成：`internal/apitypes` 是 `go generate ./api` 的末步产物（oapi-codegen），
每个组件 schema 一个 Go 结构体，JSON tag 即线上字段名——契约里改了字段，
CLI 这里是编译错误，不是悄悄发出空字段。传输层是
`client.call(method, path, in, out)`：任意方法任意路径，应答原样保留——
`--json` 打印的就是服务端写的字节（`json.Indent` 只加空白，64 位 id 与
浮点数字位不动）；非 2xx 一律是带 envelope code 的 `*apiError`，于是 409
仍是退出码 1、其余 2。鉴权 fence 的纯文本 401 原文进 message。

全局旗标（根命令的持久旗标，可出现在子命令之后）：

| 旗标 | 含义 |
|---|---|
| `-R, --repo` | 仓库名；或克隆 URL `http://[user:pass@]host/r/<repo>[/tree/<dir>]`——同时给出服务器、子树和凭证 |
| `--server` | 服务器 URL |
| `--subtree` | 仓库的子树视图（Git Bash 下带 `MSYS_NO_PATHCONV=1`，否则 `/dir` 会被改写，见 §5b 访问规则一条） |
| `--json` | 打印服务端应答（缩进），不打人读文本 |
| `--jq <expr>` | 用 jq 表达式过滤应答：字符串裸打印，每个结果一行 |
| `--progress` | 慢命令的进度行写 stderr：`auto`、`always` 或 `never`（缺省 auto；未给时读 `BANYAN_PROGRESS`），见 §5c |

解析链：`--server` → `-R` URL 自带的服务器 → 所在工作区 → `BANYAN_SERVER`
→ 配置默认主机。仓库与子树只在工作区属于解析出的那台服务器时才跟随
（`--server` 指向别处不带仓库名过去）；`-R` 换仓库丢工作区子树、同名保留；
`-R` URL 与显式 `--server` 必须同名。`--jq` 在发请求之前编译——写操作不会
"已发出但打不出来"。

`BANYAN_TOKEN`（可选 `BANYAN_USER`）是免登录的凭证通道，面向 agent 与
CI：按 Basic 发送，优先级在已存会话之上、克隆 URL 的 userinfo 之下；永不
写进 `~/conf/banyan.yaml`，401 不续签，提示指向变量本身。用户名可省——
令牌在注册表里自带属主（docs/gateway/authorization.md §8：只有非空用户名
才须匹配属主；`basicAuth` 此前在解析层就拒绝空用户名，该条款实际不可达，
这次改为只在密码路径拒绝，空用户名配密码仍是匿名）。配置文件里的 token
照旧只存 12h 会话，PAT 只经环境变量走。

命令：

- `banyan api <endpoint> [-X <method>] [-f k=v] [-F k=v] [--input <file>|-]
  [-H 'Name: value'] [-i]`：裸 REST，类 `gh api`。endpoint 不带前导斜杠时
  相对 `/api/v1`；默认 GET，带 fields 或 `--input` 时 POST，并在 stderr 上说一声
  ——同一条路径上 GET 与 POST 常是两个操作（`objects` 就是），方法选错了应答也
  像模像样；`-f` 是字符串、`-F` 类型化（JSON 值或 `@file`）；GET/HEAD 上 fields
  走查询串，其余走 JSON 体；`-i` 先打状态行与头（CRLF 原样）；文本与二进制应答
  原样透传。端点拼错或不存在是 404 信封 `NOT_FOUND`、退出码 2：服务端对 `/api/v1/`
  下没有操作认领的路径统一这么答（此前 banyand 的根横幅把它们答成 200，命令跟着
  退出 0）。
- `banyan whoami`：当前凭证的账号；`--json` 原样应答。
- `banyan version` / `banyan --version`：客户端构建（模块版本，或 go build
  盖进来的 commit 与时间）；能解析到服务器时附带 `/api/v1/proto` 的协议
  广播。服务器不可达是 stderr 上的一行备注，仍是退出码 0。
- `banyan branch`（裸=ls）| `ls` | `create <name> [--from <branch>]` |
  `delete <name> [--force]` | `rename <old> <new>`：读走引用列表，写走引用
  CAS——`old` 取刚列出的广告头，期间头动了是 409（退出码 1），不是静默覆盖。
  `--from` 也接受 tag 名、对象 id 或至少 4 位的缩写 id；名字可以带斜杠（`feature/x`、
  `release/v2`，与 git 面一致，每一节按 git 的 ref 规则判）。`rename` 是
  两笔写（先建新再删旧）；分支带规则时规则跟着走——先设到新名下、建好新分支，再从旧名
  下撤掉规则、删旧分支，缺省的禁删才不会把第二笔写拦下。带规则的分支因此只有库
  owner 和服务管理员能改名，CLI 在动手之前就判（开发者退出码 2，什么都没动）。哪一笔
  失败了，消息说明留下了什么。默认分支的
  删除要 `--force`——服务端把关，没开鉴权服务的服务器也一样，不带答 400
  `FORCE_REQUIRED`（退出码 2）。带规则的分支，回滚与删除同样要 `--force`，谁来
  都一样，服务管理员也不例外。默认分支也不能 `rename`：它的名字就是仓库的
  HEAD，CLI 在建新分支之前就拒绝。新名字已经带着自己的规则时也拒绝——带过去的
  那条会把它盖掉，而名字可以先于分支有规则；先删掉那条，或者换一个名字。
  带 `--subtree /dir`——或在子仓工作区里，取工作区的 `sub`——这四个动词落在该目录的
  分支上：每个根分支在目录上的视图，加目录自己的分支（docs/design/subtree-parity.md
  §5）。根上有的名字目录里也列，但归根上去建、改名、删：服务端答 `SHARED_BRANCH`
  （退出码 2），`rename` 与 `delete` 的消息说去根仓；tag 只在根上。`file commit -b
  <新分支>` 在子仓里建的也是目录自己的分支，基在默认分支的视图上。
  `rule ls [--sub /dir]` | `rule set <branch> [--sub /dir] [--direct-push owner|developer|none]
  [--delete none|owner|developer] [--force-push] [--approvals N] [--level protected|merge-request-only]` |
  `rule edit <branch> [--sub /dir] [同上四个旗标]` | `rule delete <branch> [--sub /dir]` 是分支保护
  （docs/design/branch-protection.md）：规则是四个设置——谁能直推、谁能删、能不能回滚、
  合入要几个审批。`set` 写整条规则，没给的旗标取缺省：库 owner 直推、没人能删、不能
  回滚、一个审批（`--approvals 0` 是明确不要审批门）。`--level` 是 `--direct-push` 的两档
  简写，`protected` 即缺省规则，`merge-request-only` 即谁都不能直推。`edit` 只改点名的
  旗标，其余不动（`--force-push=false` 也算改，把回滚重新禁掉）。`--sub` 把规则设在
  某个目录自己的时间线上；根上的规则管到每一级目录的同名分支，目录的规则只能加严。
  `--sub` 配 `--direct-push none`（即 `--level merge-request-only`）是用法错误：目录
  时间线没有 merge request 当第二条路，这道门只在根上。规则之下变更经 MR 且审批达标，
  服务管理员不受规则约束。删除是改写的另一半：不能回滚的分支上，`--delete` 与
  `--direct-push` 都放进来的开发者删不了（403 `BRANCH_PROTECTED`，reason
  `delete-rewrites`），库 owner 和服务管理员照规则删。一行输出是
  `锚点 分支 direct push … delete … force push … approvals …`。读是成员的事，写要
  库 owner 或服务管理员，由服务端判；这里的分支名可以带斜杠。
- `banyan tag`（裸=ls）| `ls` | `create <name> [-m <message>] [--at <rev>]` |
  `delete <name>`：带 `-m` 是注释标签——tag 对象在本地按仓库算法哈希、经
  `objects/content` 上传，引用指向 tag 对象，git 广告照常剥离（`^{}`）。
- `banyan repo`（裸=ls，原先报错）| `ls` | `create <name> [-d <text>]
  [--parent <repo>] [--group <name>]` | `show [repo]` | `edit [repo]` |
  `delete [repo]` | `rename <old> <new>` | `members [repo]` | `member add|remove [repo] <user>`：
  `edit` 给了哪个旗标就发哪次 PUT（`--description`/`--group`/`--parent`/`--owner`），
  空值即清除。`--description` 有写权限级即可；`--group` 与 `--owner` 要库 owner 或服务
  管理员（标签决定仓库继承谁的成员，别人是 403），没有 owner 的仓只有服务管理员能指定
  第一个，`--parent` 要管理员——几次 PUT 依次
  落地，被拒那次之前的已经生效。`member add|remove` 同样要库 owner（建仓的人，
  或 owner 档的成员）或服务管理员，`members` 任何成员都能读。`show` 列出仓库的
  owner；`--owner <user>` 转让库 owner，名字照单全收，不核对用户表。
  `create --import <url> [name]` 换一条路建仓：服务端去取一个 http(s) 远端
  （docs/gateway/authorization.md §8d），远端的 HEAD 成为默认分支；名字可省，取 URL 的
  最后一段。`--authorization <header>` 是服务端带给远端的 Authorization 头，`-` 从 stdin
  读一行，密钥不进命令行；它只用于这一次抓取，服务端不记。这条路上 `-d`、`--parent`、
  `--group` 不收（用法错误，什么都没发），导入后用 `repo edit`。结果行回显的 URL 不带
  userinfo。导入多久取决于远端，命令等着（没有超时的客户端）。本地仓库要搬上来走
  `banyan import`（§3.6），不是这个。
  `create` 撞上已有的名字、`rename` 落到已被占用的名字，是服务端
  的 409 `CONFLICT_REPO_NAME`，退出码 1。`delete` 走 `DELETE /api/v1/repos/<repo>`，
  不可撤销——仓库连同它的 MR、分支规则、成员、钩子和存储对象一起删；管理员
  才能调（403），不存在的名字答 404，和 `group delete` 一样不问确认。
  `force-push [repo] [--on | --off]` 是仓库级的回滚开关（docs/gateway/git-compat.md
  §6a）：缺省关，子树回滚守卫在；`--on` 放行回滚形态的子树推送并重建织入视图，
  `--off` 收回，不带旗标只打印现状（`force push off`）。分支规则里的 `--force-push`
  是一条分支的设置，这个是整个仓库的。`placement [repo] [--replicas <n>]` 是副本
  目标（docs/storage/ha.md §6）：不带旗标打印现状，0 即集群缺省；`--replicas` 改
  目标。两个开关的读只要仓库的读权限（仓库成员看得到），改要服务管理员。
- `banyan group`（裸=ls）| `ls` | `create` | `delete` | `members` | `member add|remove`：组的成员表
  被打了该组标签的仓库继承（`repo members` 里标 `via group`）。`member add|remove`
  要组的创建者或服务管理员（403），`members` 任何成员都能读。`delete` 同门：它连带
  清掉成员表与标签，只靠这个组治理的仓库会就此失去治理，所以也只有组的创建者或
  服务管理员能调（T209）。它不问确认——非交互是本 CLI 的约定。
- `banyan hook`（裸=报用法）| `ls [repo]` | `set [repo] <id> --url <url> [--event <名>[,<名>]]
  [--dir <dir>] [--secret <s>] [--timeout-ms <n>]` | `delete [repo] <id>`：仓库的接收钩子
  （docs/gateway/git-compat.md §7）。`set` 按 id 登记、同 id 整个替换；`--event` 取
  pre-receive/update/post-receive，缺省只有 pre-receive；`--dir` 限到一个目录，不给就是
  整个仓库。文本行是 `id、目录、事件、回调`，密钥不打（`--json` 是服务端的原样应答）。
  id、URL、事件、目录在本地先判，不对就不发。`delete` 走 `?id=`。两个位置参数时第一个
  是仓库，一个时仓库来自 `-R` 或工作区（同 `repo member add`）。
- `banyan access`（裸=报用法）| `ls [repo]` | `set [repo] <path> <user> [<user>…]` |
  `delete [repo] <path>`：目录访问规则（docs/gateway/authorization.md §8）——把一个目录及其
  下层限定给列出的用户抓取与推送。path 是锚点形式 `/` 或 `/lib/nested`，裸目录名会被
  补上斜杠；`set` 整条覆盖，用户重复或不空在本地就拒；`delete` 删掉规则即重新放开。
  Git Bash 会把 `/src` 这样的参数改写成 `C:/Program Files/Git/src` 再交给 banyan（MSYS
  对原生程序的行为），以盘符开头的路径在本地就拒并说明原因——带上 `MSYS_NO_PATHCONV=1`
  即可；`hook set --dir` 与 `--subtree` 是同一道门。
- `banyan admin`（裸=报用法）| `nodes` | `timelines [repo]` | `subtrees [repo]` |
  `repack [repo] [--min-packs <n>]` | `backup <path>`：运维面。`nodes` 是存储节点的
  健康表（id、地址、状态），单机部署答一行 `single-node deployment: no storage nodes
  to list`。`timelines` 是诊断视图：仓库存的每条时间线一行——锚点、名字、头、广告的
  ref，目录的分支不背 ref。`subtrees` 是管理面的目录清单（docs/gateway/authorization.md
  §8）：目录一行，其下每条分支的头、作者与最后一条提交，带 `(projected)` 的是
  `refs/banyan/tree/` 投影服务的目录。`repack` 合并包分片（docs/storage/indexing-packing.md
  §3.2），答一行前后的包数、对象数与字节数；`--min-packs` 是包数下限，低于它的仓库
  不动，不给即服务端缺省（契约里这个字段叫 `threshold`，数的是包）。`backup` 把 SQLite
  元数据面在线快照到服务端上的路径（docs/storage/ha.md 卷首的实施状态注）：已存在的
  路径答 409 `CONFLICT_BACKUP_PATH`（退出码 1），快照从不覆盖；MySQL/PostgreSQL 部署与
  集群网关同样答 409，备份归数据库自己的工具。`nodes`、`repack`、`backup` 要服务管理员，
  两个清单要
  仓库的读权限。`repack` 与 `backup` 等服务端做完才回，大部署上是分钟级：两个都走
  没有超时的客户端，stderr 的等待行写明 `no timeout`。
- `banyan file ls [path] [--rev <branch>]` | `cat <path> [--rev <branch>]` |
  `put <path>=<local>... -m <message>` | `rm <path>... -m <message>` |
  `mv <from>=<to>... -m <message>` | `commit -m <message> [--put <path>=<local>]
  [--rm <path>] [--mv <from>=<to>]`：没有工作树的读写。写是一笔提交：blob 先经
  `objects/content` 上传（本地按仓库的哈希算法算 id），再一笔 changeset，`base`
  取分支刚广告的头——期间头动了是 409 `CONFLICT_BASE_MOVED`（退出码 1，stderr
  提示重读再试），不会盖掉别人的提交。`-b` 指向还不存在的分支时先在默认分支的
  头上把它建出来（stderr 一行 `note:`）；仓库还没有提交时 `-b` 让位给默认分支
  （第一笔提交只能是它的），也不去建分支。`-m` 必填，没有任何变更同样是用法
  错误。`mv` 是 blob 在新路径再放一份加旧路径删除，所以只能搬文件——目录是树
  对象，提交操作只收 blob。`put --mode 100755` 标可执行。作者由 `--name`/`--email`
  逐项盖写；不带时取凭证所属的账号（`<账号>@banyan.local`）——经 API 落的提交
  就是那个账号的提交，而不是键盘前那个人的，服务器说不出账号时才退到 `$USER`。
  注释标签的 tagger 同理。`cat` 的字节原样输出；`ls` 一行一项：mode、类型、
  对象 id、大小（目录是 `-`）、名字。带 `--subtree` 时路径都从那个目录算起。
  删除指向基里没有的路径是服务端的 400 `INVALID_ARG`（`change <path>: no such
  path`，退出码 2），不再落一笔空提交。
- `banyan log [path] [-n N] [--rev <branch>]`、`banyan show [<rev>]`、
  `banyan diff <from>..<to> | <from> <to> | <rev> [--path <p>]`、
  `banyan blame <path> [--rev <branch>] [--raw]`、`banyan cat [rev:]<path>`：
  历史读命令走同一条通道，带 `-R` 就不需要工作区。revision 可以是分支名、
  标签名、对象 id，或至少 4 位的缩写 id（要在默认分支日志最新的 1000 条里唯一）。
  `--rev` 直接送服务端，标签名与提交 id 都认（T142）。
  带 `--subtree /dir`（或在子仓工作区里）`log` 与 `blame` 读的是目录视图的历史：提交与
  `/tree/<dir>` 克隆里的相同，`path` 相对目录写（`log a.txt`）。此前子仓里的 `log` 走的是
  根视图按目录路径过滤的历史，提交 id 与子仓克隆里的对不上。
  `show` 的文本像 `git show`，`--json` 是 commit 对象的字段加对第一父的 diff；
  rev 是注释标签时先打标签（`--json` 多一个 `tag` 对象），轻量标签就是提交本身。
  `diff --path` 是变更自己的路径：文件写 `lib/a.txt`，目录靠结尾斜杠
  （`lib/`），行首斜杠忽略。`diff`、`cat` 与 `blame --raw` 是字节透传，
  `--json` 不改它们；`--jq` 把整段字节当一个字符串处理。
  `log <path>` 现在文件、目录都答得对：服务端原先把文件路径当目录走，答
  出来正好取反（T138）。
- `banyan merge-request ls [state]` | `open <source> <target> <title...> [-d <text>]` |
  `show <iid>` | `approve|unapprove <iid>` | `merge <iid> [-m <message>]` |
  `close|reopen <iid>` | `comments <iid>` | `comment <iid> <body...>` |
  `review <iid> <approve|request-changes|comment> [body...]` |
  `resolve|unresolve <iid> <id>` | `diff <iid> [--path <p>]`：原先只认工作区，
  现在走同一条通道。`ls` 不带 `-R` 时列所有仓库，行首多一个仓名（序号是按仓库
  发的）。`comment` 可以锚到文件（`--path` 要配 `--side old|new` 和 `--line`）
  或回复线程（`--reply <线程头 id>`）；正文是位置参数，单独一个 `-` 读 stdin。
  `review request-changes` 会挡住合并，直到同一位评审人再批；`resolve` 只对线程头
  生效，回复不是线程头。`diff` 是合并基到源分支头的补丁，与网页上看到的一致。
  带 `--subtree /dir`（或在子仓工作区里）`ls` 与 `open` 落在该目录上：`open` 的两个
  分支都读在那儿，`ls` 只列该目录的；不带目录列全仓的，子仓的请求前面是它的目录。
  退出码：合并门没过是 409（1），其余服务端拒绝是 2。
- `banyan token ls [--all]` | `create <name> [--scope read|write|admin]
  [--expires-days N]` | `revoke <hash>`：自己的个人访问令牌。`create` 的
  stdout 只有令牌明文这一行（`export BANYAN_TOKEN=$(banyan token create ci)`
  就能接住），名称、域、到期日和哈希在 stderr；明文只出现这一次，清单里只有
  哈希。scope 缺省 write，0 天即不过期；铸造是 write 级行为，且不得高过调用方
  自己的域，这两条都由服务端判。`revoke` 收完整哈希，也收清单里唯一的前缀
  （多个匹配会点名拒绝）。`--all` 列所有人的，要管理员。
- `banyan ssh-key ls` | `add [key]` | `rm <fingerprint>`：自己的 SSH 公钥。
  `add` 的参数是一条 authorized_keys 行，`-` 或不带参数则读 stdin；公钥不带
  域，等于账号的全权，所以添加要 write 级凭证。清单只回 SHA256 指纹，不回
  钥匙材料；`rm` 收完整指纹，也收唯一前缀（带不带 `SHA256:` 都行）。
- `banyan user password` | `user reset-password <name>`：改自己的密码要
  再报一遍当前密码（服务端复核，不信任会话）；`--current`/`--next` 缺哪个
  就在终端提示哪个，没有终端时两个都必须给。`reset-password` 是管理员的事，
  随机密码只显示一次，账号下次登录须自选。这两个命令原先只认 `BANYAN_SERVER`
  与默认主机，现在与其他命令同一条解析链，也接 `--json`。`user avatar [name]` 读
  一个账号的头像 URL（`data:image/` 或 `https://`；空即名字首字母的缺省图），不带
  名字是自己的——先问 whoami，`--json` 仍只打头像那一条应答。`user avatar set [url]`
  改自己的：不带 URL 即清回缺省，`-` 从 stdin 读一行（data: URL 很长，走管道比写在
  命令行上顺手）。URL 的形状与长度上限（4000）在本地先判。只有账号表里有行的账号
  有头像：配置文件里的账号两个方向都是 404。
- `banyan user sso ls | link <provider> | unlink <provider>`（2027-01-02，
  docs/gateway/authorization.md §8g）：外部身份登录的 CLI 面。`ls` 一行一个
  provider——`id<TAB>kind<TAB>label<TAB>已绑定的名字`，没绑是 `-`（绑定状态读
  whoami，读不到就是命令失败；`--json` 只打 provider 列表那一条应答）；`link` 打印要去的地方——
  `/api/v1/proto` 广播的控制台地址（没广播就是服务器自己）加
  `/api/auth/<id>/link`，在已登录的浏览器里打开才绑得上（提供方的担保才是
  凭证，CLI 不代劳），`--json` 答 `{provider, url}`；未配置的 provider 在本地就拒
  （退出码 2，列出已配置的）。`unlink` 走 `DELETE /api/v1/auth/sso/identities/
  {provider}`，没绑过是 404（退出码 2）。
- `banyan notify test | ls | requeue`（2027-01-02，docs/gateway/service-api.md §3.4）：
  合并请求通知的 CLI 面。`test` 给自己排一条测试卡片——账号绑定过的每个应用机器人
  一条，打「queued N」，投递是服务端 worker 的事，没绑定打「queued 0」并指路
  `user sso link`，`--json` 答 `{queued}`；`ls`（管理员）一行
  `id<TAB>event<TAB>sink<TAB>receiver<TAB>status`——新到旧，pending 带下次重试
  时间、sent 带送达时间、错误的行带上原因——`--limit 1..500` 缺省 50，`--json`
  是列表原样。`requeue`（管理员）把 `ls` 里 `dead` 的行放回队列：点名行 id，或
  `--all` 放回全部 dead 行，两者给一个；没 dead 的行不动，打「requeued N」，一个
  都没有时说明没有 dead 行，`--json` 答 `{requeued}`。没配通知的服务端三个命令
  都是 501 `NO_NOTIFY`。

带 `[repo]` 的子命令把仓库名放位置参数；不带时取 `-R` 或所在工作区。
`--json` 在命令恰好对应一次调用时打印服务端应答原样；做了筛选或拼接的
（如 `branch ls`）打印由契约类型拼成的 JSON。

### 5c. 过程展示：慢操作看得见（2026-12-31 落地）

stdout 只放结果，进度一律写 stderr：`--json`、`--jq` 和读输出的脚本看到的
与以前一样。模式是 `--progress=auto|always|never`，环境变量 `BANYAN_PROGRESS`
同值、旗标优先，缺省 auto。

- auto：stderr 是终端时一行实时刷新，阶段结束就清掉；是管道、CI 日志或
  agent 时，阶段开始打一行，之后每 5 秒重复一行当心跳。
- always：不论 stderr 去向，每个阶段一开始就打一行。never：静默。
- 快操作安静：阶段不足 500 ms 不显示；等服务器应答的宽限是 2 s，因为
  几乎每个请求都立刻返回。
- 行格式 `<命令>: <阶段> <数字> · <已用时间>`，三种量：计数
  （`receiving objects 456 of 1,234 objects (36%) · 4.5 MB · 921.6 KB/s · 5s`）、
  字节（`uploading 1.0 MB of 4.0 MB (25%) · 2.1 MB/s · 6s`，总量未公布时
  只报已传）、等待（`waiting for the server · POST /api/v1/commit · 3s of 1:00`；
  没有超时写 `no timeout`；审批窗口倒计时 `4:32 left of 5:00`）。
- 阶段结束：非终端补一行收尾（`clone: received 1,234 objects · 40.0 MB in 18s`），
  终端不留行。
- 出错：显示过的阶段失败时，错误前多一行 `note: stopped while <阶段>
  (<当时的数字>)`；错误类型与退出码不变。

`clone` 与 `pull` 报五个阶段：`receiving objects`（帧头到达后带总量——记录数与
解压后字节数，老服务器不带字段时只报已收）、`resolving deltas`（只有 pull 收到
差量时）、`fetching large blobs`（有待回填的大 blob 时）、`walking tree`、
`writing files`；`fetch-objects` 报 `fetching objects`。阶段挂在干活的地方——帧
解析器、目录遍历、写盘的 worker 池——所以凡是物化一棵树的命令都按同一套报。
结果行只在行尾追加 `— <收到的字节> in <全程用时>`；`pull` 没有可收时仍是
`Already up to date.`，`--progress=never` 时结果行也一字不追加。

`commit` 与 `file commit --put` 报两个阶段：`reading changes`（改动的文件逐个读，
x/y，行上的字节是本机读到的量）、`uploading`（对象分块上传：每块的帧先在内存里
编完再发，总量随块累加，数字是传输层真正送走的字节）。结果行行尾追加
`— <送出的字节> in <用时>`；只删不改的提交、没带 `--put` 的 `file commit` 不上传，
两个阶段都不开，结果行也一字不追加。

任何请求都可能慢。在途超过 2 s（always 下立即）报一行
`waiting for the server · <方法> <路径> · <已等> of <上限>`：上限是 HTTP 客户端的 60 秒
超时，流式的 raw 客户端没有超时，写 `no timeout`；应答头一到就收，没有收尾行。已有
阶段占着行时（收帧、上传）它不另起。401 后的静默续签是一个自己的等待：
`renewing the session · over SSH`。

`login` 的两个长等待也在行上。SSH 交换是 `connecting over SSH · <地址> · <已用> of 15s`：
连接、握手、`banyan-auth` 合用一个 15 秒的期限（`ssh.Dial` 自己的超时只管 TCP 连接，
此前一个接过连接却不说话的服务器能让登录无限挂）。网页审批打印 URL 后报
`waiting for approval · 4:32 left of 5:00`；轮询失败写在行上
（`server unreachable — retrying`、`server answered 503 … — retrying`）并继续轮询，
同一句只写一次；超时的错误带窗口时长（`approval window timed out after 5m0s`）。

`import` 的规划与逐段 push 也在行上。规划按已覆盖的提交计数，细节是已切出的段数
（`planning segments 120 of 800 commits (15%) · 3 segments so far`）；每段 push 是一个步骤
`pushing segment i of N`，细节是 git 自己的最后一行进度——push 带 `--progress`，stderr 按
回车与换行切成件、边到边喂给细节，写行时每秒至多刷一次；段推完补一行
`pushed segment i of N in <用时>`。失败的段落仍整段打印 git 的输出。结果行行尾追加
`— <总用时>`：字节走的是 git 的线，客户端不计量。

## 6. 与 git 客户端的关系（`--git` 姿态，保留原案）

```
banyan clone --git http://srv/r/demo/tree/src/lib
  = git clone --filter=blob:none http://srv/r/demo/tree/src/lib
  + 配置 promisor remote + 对象缺失时调 banyan fetch-objects 回填
```

banyan 不隐藏 git：`--git` 仓内 `git status` / IDE 全部可用；薄工作区则是给
"只要改代码 + 问服务端"的日常/Agent 场景的默认形态。

## 7. 分期

| 阶段 | 命令组 | 服务端前置 |
|---|---|---|
| M2 | clone / fetch / pull / status / commit / log / cat / fetch-objects | fetch-trees + commit RPC |
| M3 | diff / blame / file-history / pull --rebase | diff/blame/file-history RPC |
| M4 | snapshot / stack / sync / merge | 服务端合并与重放 |
| M5 | auth / repo / admin（repack、mirror） | token 认证 + 建仓收紧 |

**进度（2026-10-23）**：M2 组除 `fetch`（独立命令，pull 已覆盖网络半程）外全部
落地——`clone/status/commit/pull/log/cat/fetch-objects/branch/tag/repo ls`，
`internal/cli` + `cmd/banyan`，T22/T22b 以真 git 客户端交叉验证（fresh clone +
fsck + 逐字节内容断言）。薄工作区语义即 §2/§4 设计原样：无 .git、无历史下载、
commit 即发布（changeset 服务端组装 + 目录时间线 CAS）、冲突退出码 1。

### 3.6 批量导入（2026-10-27 落地，T59）

```
banyan import <local-repo> <url> [--branch main] [--segment-bytes 3G] [--dry-run]
```

存量大仓迁移工具（docs/storage/storage.md §5 分批导入的编排层）：把本地 git 仓库按拓扑序
切成字节预算内的段、逐段 `git push` 到 banyan——每段一次快进，服务端流式
摄入、内存 ∝ 段大小而非仓大小；碎片在多 pack 模型下是一等公民（不 repack）。
断点续传天然成立：重跑从远端已有 tip 起算（分叉则明确拒绝）；远端不存在
即全新导入（首推自动建仓）。段规划用 `rev-list --objects | cat-file
--batch-check` 度量排他对象字节、指数探测扩张（实现细节：batch-check 不带
`%(rest)` 时整行即对象名，树/blob 行须裁到首字段）。源仓只读不改。

反向的一条路是服务端导入（`POST /api/v1/imports`，T95）：`banyan repo create --import <url>`
让 banyan 自己去抓一个 http(s) 远端建仓，本机不必有仓库副本（§5b）。

### 3.7 快照 checkpoint/restore（2026-11-08 落地，T91）

```
banyan snapshot [save] [-m msg] [-n name]     # 存档当前工作态（默认名 snap-<N>）
banyan snapshot ls | apply <name> [--force] | drop <name>
```

语义是**时间机**而非 stash-apply：save 把脏集（M/D/??）字节原样拷进
`.banyan/snapshots/<name>/files/`（`snapshot.json` 同时记录当时的 manifest 全量
拷贝），工作树不动——不隐含回退；apply 把工作区**逐字节还原到快照时刻**：脏
文件取镜像字节、快照时干净的文件按 OID 从内容寻址缓存取（缓存被清则向服务端
回填），快照之后才 tracked 的文件本地消失（服务端仍持有），apply 从不销毁快
照外的 untracked 字节。脏树上 apply 拒绝（exit 1，`--force` 覆盖）。基漂移
（快照后发生过 commit/pull）时 apply 会把 manifest 指针拨回旧视图并提示：还原
态必须先 commit 才能 pull 保住——要把旧改动**叠加**到新头，用 stack（§3.8）。

与 git stash 的偏差（有意）：不自动回退工作树、apply 不做三方合并、untracked
默认捕获。纯本地离线（仅"缓存被清后的干净文件回填"一条路径需网络）。

### 3.8 栈式变更 stack（2026-11-08 落地，T92）

```
banyan stack push -m <msg> [path...]     # 捕获选中脏路径为一个变更集条目并本地回退
banyan stack ls | pop | drop <id>        # 检视 / 顶条写回工作树 / 弃条
banyan stack commit [<id>]               # 逐条落台（默认全部，oldest-first）
```

本地变更队列 + 按路径分片：push 把选中的脏路径（精确匹配或目录前缀；无参数
= 全部，含 untracked——banyan 无 ignore 清单，与 status/snapshot 同口径）存为
一条 changeset（字节进 `.banyan/stack-blobs/` 内容寻址库，独立于可清缓存），
**并把这些路径本地回退**（tracked 从 manifest OID 物化，untracked 删除——字节
已在栈里）。commit 经普通 `/api/v1/commit` 逐条落台并**把内容写回工作树**
（checkout 与 manifest 一起前进，runCommit 同款契约）；changeset 是路径级重
放，服务端在当前头上重组——基被动过时首条即 `CONFLICT_BASE_MOVED`（exit 1，
未落地条目原样保留），`pull` 后重试即在新基上全部落地，无需 rebase。同伴已经
删掉的路径不再重放：队列里的删除在当前 manifest 里找不到就不发（服务端拒收
指向不存在路径的删除），一条只剩这种删除的条目直接出栈（stdout 一行 `spent`）。

顺带补齐了"部分提交"：`stack push -m x -- path` 即按路径分片暂存，落台时机自
选。边界：pop 在受影响路径当前有改动时拒绝（exit 1）；无 ignore 机制（见
上）；条目不跨工作区（`.banyan/` 局部状态，docs/client/cli.md §2 立场）。

### 3.9 子树→根显式对齐 sync（2026-11-08 落地，T93）

```
banyan sync        # 仅子树工作区；服务端重放 + 自动 pull
```

docs/design/data-model.md §12 的"真分叉 → root 侧等待显式 sync"落地：薄客户端没有历史对象，
rebase 只能在服务端做——`POST /api/v1/sync`（与 commit 同推送授权门）把子树
时间线的**本地段**（自头回溯至投影祖先=合流点；仅线性链）逐提交三方重放
（internal/merge，与收敛列车同引擎）到根当前投影尖，先推进 Base（织入本地带
收窄到重放段）再 CAS 时间线头，并重置 /.woven 标记族——换头=回退形，分歧期
已折入 /.woven 的旧折痕若不清，重放 subject 会被重复折入。重放后的链正是
push 守卫第三形态（docs/design/data-model.md §13"rebase 恢复后持投影跨视图重写"）。CLI 随后走
普通 pull 物化。

判定（后裔规则同源）：本地含投影（ahead）或投影含本地（落后——pull 即 FF）
→ `uptodate`；变更已经由 peer 的 pull 吸收进根本地链（吸收孪生）→ treeKnown
复用 → `uptodate`。

**语义边界**：真分歧冲突 = 409 `CONFLICT_SYNC_CONFLICT`（具名提交+路径，
exit 1），v1 无半程续传（`--continue` 形态登记 v2）；人工路径 = git 克隆根仓
库、为冲突路径推一个使本地 diff 可净应用的和解读提交（或改写本地侧），再
sync。本地段含 merge 提交 → 400 `SYNC_UNSUPPORTED`（exit 2）。根工作区 →
exit 2。**何时遇到真分歧**：所有顺序入口都有守卫（thin commit 的
base-moved、子树 push 的投影守卫、root push 的织入尖守卫）——该状态只产生
于守卫过检后、CAS 落地前的并发窗口；sync 即该窗口的收口工具。
### 3.10 merge requests（2026-11-20 落地，T105；2026-12-04 上 API 通道，T139）

`banyan merge-request ls [state]` / `merge-request open <source> <target> <title...> [-d <text>]` /
`merge-request show <iid>` / `approve|unapprove <iid>` / `merge <iid> [-m <message>]` /
`close|reopen <iid>` / `comments <iid>` / `comment <iid> <body...>` /
`review <iid> <approve|request-changes|comment> [body...]` / `resolve|unresolve <iid> <id>` /
`diff <iid> [--path <p>]`——仓库取 `-R` 的或所在工作区的，不需要工作区（§5b）。
`open` 打印 `!<iid> <url>`：链接落在服务端广播的 web 控制台地址上（配置
`web_url`，经 `/api/v1/proto`），没广播时落在所连服务器的源上。
带 `--subtree /dir` 时请求是该目录的，两个分支都读在那儿，`ls` 同（T258）；按 IID
寻址的动词不需要旗标，锚点从记录里读。
合并完全在服务端：三方合并 raw 时间线头、审批门计数（作者不可自批）、保护档执法
（merge-request-only 分支直推任何人都被拒）。merge 默认消息服务端生成；
409 = 冲突/目标移动/审批不足/评审人请求变更，`merge-request show` 看冲突路径、
审批数和谁在阻塞。

