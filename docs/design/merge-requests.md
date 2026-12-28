# Merge Requests 与分支保护

轻量 merge request（merge request）：open → approve → 服务端合并，加一档新的分支保护级别
**merge-request-only**——受保护分支的唯一进入路径是 merge request 合并。归属 **gateway 面**（`/api/v1`，
物理 repo 名）：SPA 经 web 层通用代理直接可见，console 拓扑经 `repos/{g}/{p}/… →
repos/{uid}/…` 重写自动可达；merge 执行与保护执法都在 gateway 进程内，规则读 meta
本面，无快照同步。

## 1. 状态机与并发

```
open ──merge──► merged（终态，记录 merge_commit 与 merged_by）
 │ ▲
 │ └── reopen（closed → open；IID 永不复用）
 └──close──► closed
```

- **IID**：每仓单调分配、永不复用——merged/closed 的 merge request 链接永久有效。
- **合并采用预留-落地-定稿序**：`TransitionMR(open→merged)` 是排他预留（两个并发
  合并只有一个能过），任何失败（冲突/目标移动/审批不足）回滚回 open，台账永不谎称
  未落地的合并。落地 CAS 以目标 raw 头为期望，`ErrNonFastForward` = 目标已移动（可
  重试）。
- **审批**：`merge_request_approvals(repo, iid, username)`；**作者不可自批**（ApproveMR 直接拒
  绝）；审批不因 source 分支后续推进而重置（诚实记录——合并取当时 tip，详情页的
  mergeable 是活算的）。

## 2. 服务端合并（gitaly applyMerge 的 service 化）

raw 时间线头为双亲与 CAS 基（客户端期待是 advertised 值；合并与 CAS 用 raw）；merge
base = 双向父链拓扑游走的**首个公共祖先**（单基近似，5 万提交帽——merge.Trees 只吃
一个 base，递归虚拟基不在范围内，无 rename 检测）；`merge.Trees` 三方合并（复用
service/sync.go 的 store 适配器）；双亲 `AnchoredCommit`（author=merge request 作者、
committer=合并人）；`FlushSynthBatch` 持久化门 → 目标时间线 CAS。

**织入事实（e2e 钉死）**：root 织入视图把多亲提交**重线性化**为折叠合成——raw 双亲
合并提交留在时间线与对象库，但 clone 解析到的是 advertised 折叠。因此 **merge request 记录
advertised OID 为 merge_commit**（可分享链接必须在 fresh clone 里可解析）。这与子树
收养（AdoptSubtreePush）走同一织入机制；`--merges` 结构对 clone 不可见是已知边界，
织入引擎若将来支持多亲直通，此处只改记录值。

**子树的 merge request**（2026-12-28，T157，[subtree-parity.md](subtree-parity.md) §4）：
`merge_requests` 多一列 `anchor`，缺省 `/`，存量行回填为根；IID 仍按仓分配。带 `sub`
开的请求，源与目标都读在这个目录上：目录时间线不在时取视图尖（纯投影），合并就是这条
时间线的首笔，照首推先落锚、再 CAS。合并提交的编码不变——合并后的树作为根树（这里
是目录的树），不带锚点头，两个亲是两条时间线的原始头。记录的 `merge_commit` 是该目录
视图的广告尖，与根仓记 `RootTip` 同一个理由；主仓的视图把它折成单亲。目标分支的规则
按 `(repo, anchor, target)` 查，根上按分支名查到的规则不漏到目录来。

## 3. 分支保护三档

`branch_rules(repo, anchor, branch, direct_push, delete_rank, force_push, approvals)`：读要在这座仓里有份（authorization.md §2c），写归库 owner 或服务管理员（`GET/PUT/PATCH/DELETE /api/v1/repos/{repo}/branch-rules[/{branch}][?sub=/dir]`——branch 段可含 `/`，路径尾段整体即分支名，如 `release/v2`；匹配按分支全名精确。2026-12-08 起契约齐全，T167：PUT 写整条规则，没给的字段取缺省——库 owner 直推、禁删、禁改写、一个审批；PATCH 只改点名的字段；查询串 `sub` 选时间线）。两档在这张表之上是简写：`merge-request-only` 即 `direct_push: none`，`protected` 即四个缺省值。

执法自 2026-12-07 起走统一判定（[branch-protection.md](branch-protection.md) §4，`meta.BranchRule.Judge`，各执法点都调它），两档在判定下的含义：

| level | 直推与删除 | merge request 合并 |
|---|---|---|
| （无规则） | 按策略（developer+） | 分支感知 CanPush（同直推语义；个人分支归其主人） |
| `protected` | 库 owner 直推，其他人拒；没人能删，owner 也不行；也没人能回滚 | developer+，且 approvals 达标（规则写几是几，没写是 0） |
| `merge-request-only` | 谁都不能直推，库 owner 也在内；也不能删 | developer+，且 approvals 达标（不填是 1） |

服务管理员不受规则约束，直推、删除、回滚、改规则都放行（合并路径上的审批数照数；API 面上带规则分支的回滚与删除照旧要 `force`）。写入者的档位由策略栈回答：策略层先裁（令牌域、成员门、个人命名空间、子树规则），放行的写者算开发者，库 owner 的三种来法（仓库记录上的人、直系 owner 档、经组继承的 owner 档）升到 owner；dev 面没有身份，人人都是开发者。规则按锚点链叠加（2026-12-08）：写一条目录时间线时，生效的是该分支在这一级锚点及其各级祖先上的规则，逐字段取严——根的规则管到每一级目录的同名分支，目录的规则只管自己与下级、放宽不了根的；子仓 clone 的推送、`refs/banyan/tree/<dir>` 投影推送、带 `sub` 的 commit 与 sync 都按链判定。

git 面拒绝时答 `ng <ref>` 加一句原因：`protected branch: open a merge request`、`protected branch: deletion is blocked`；API 面答 403 `BRANCH_PROTECTED`，消息是同一句，`data` 带 `{repo, ref, anchor, reason}`。git 面一律拒绝删除默认分支，管理员也一样，消息指向 `banyan branch delete --force`；API 面上删默认分支照旧要 `force`。回滚同样过判定（2026-12-08）：分支带规则时，广告头不是新头的祖先就是回滚，规则的 `force_push` 行没开就拒（`non-fast-forward: update would rewind the timeline`），库 owner 也不行；开了才回滚得，落地后视图跟着新历史走；服务管理员不受规则约束，回滚也放行（API 面上带规则分支的改写与删除照旧要 `force`，400 `FORCE_REQUIRED`）。子仓时间线上的回滚守卫还是内容前向闸，放不放过归链上的规则：链上有规则时 `force_push` 开了才落地，仓库级开关不再被问。

删除是同一次改写的另一半（2026-12-10，T220）：分支删掉之后可以用任何历史重建，所以规则不许回滚时，删得掉又直推得回来的开发者不能删（`delete-rewrites`，消息 `protected branch: deleting it would let its history be replaced`），git 面与 API 面同一个答案；库 owner 与服务管理员照规则删，直推不进这条分支的开发者也照规则删。

分支保护的重设计见 [branch-protection.md](branch-protection.md)：规则取代这两档，连带库 owner、主子仓与旧清单的退役。那份设计按它 §11 的切片在实现。

## 4. API 与 URL

- `GET|POST /api/v1/repos/{repo}/merge-requests[?state=]`；`GET …/{iid}`（活算
  mergeable/conflicts/merge_base/approvals/rule/**blocking**）；`POST|DELETE …/{iid}/approve`；
  `POST …/{iid}/merge`（409：CONFLICT_MR——冲突路径/目标移动/审批不足/**请求修改未解除**/状态）；
  `POST …/{iid}/close|reopen`。
- **讨论与评审**（§4a）：`GET|POST …/{iid}/comments`（GET = 时间线数据集：ledger +
  带时间戳审批事件；POST = 评论/回复/锚定评论，push 权限）；`POST
  …/{iid}/comments/{id}/resolve`；`POST …/{iid}/review {verdict, body}`。
- **头像**：`PUT /api/v1/me/avatar {avatarUrl}`（data:image/ 或 https://，上限 4000
  字符，空串清除）；`GET /api/v1/users/{name}/avatar`（控制台按名取）。
- **Web URL**：`/r/{repo}/-/merge_requests/{iid}`——`/-/` 是项目保留段约定（gitlab 档
  SPA 挂在 `/-/banyan`）；子视图走查询参数（`?tab=overview|diff`、
  `?view=split|unified`，view 另存 localStorage、URL 优先）——粘贴链接落在分享时的
  视图；未知 IID 页内 not found。history 的 ref 同轮改为 `?ref=`（`:ref` 路径参数永
  远匹配不到带 `/` 的分支名，旧链接 301 到查询参数形态）。
- **CLI**：`banyan merge-request ls|open|show|approve|unapprove|merge|close|reopen|comments|comment|review|resolve|unresolve|diff`（`-R` 指仓库，或工作区 repo；docs/client/cli.md §5b）；分支保护是 `banyan branch rule ls|set|delete`。

## 4a. 评审机制（讨论、锚、结论）

一张表 `merge_request_comments(repo, iid, id, parent_id, author, body, kind, verdict, path,
line, side, anchor_oid, resolved, resolved_by, created_at)`——ID 每 merge request 单调（MAX+1
锁序分配，`merge_requests` 的 IID 协议缩小重演），复合键即时间线顺序。

- **评论与线程**：顶层为线程头，回复（parent_id）只挂头、继承头的锚；resolve 只翻
  头（任何 push 权限成员可翻，v1）。merged/closed 的 merge request 仍可评论——时间线即记录。
- **行内锚**：`(path, line, side, anchor_oid)` 全有或全无；**anchor_oid 由服务端盖章**
  （发表时的 source 活 tip——`AddMRComment` 的签名根本不收客户端锚，欺骗在构造上不可
  能）。源分支推进后，锚 OID 落后于活 tip 的线程在概览时间线打**虚线"已过时"章钉在
  原处**，不静默挪动；行内 widget 只渲染锚等于当前 tip 的线程（按锚重算位置的升级
  记为 follow-up——需要 diff-between-anchors 计算，v1 用"新鲜才内联"的诚实简化）。
- **评审结论**：`kind=review` 携带 verdict `approve|request-changes|comment`；**approve
  同时记一笔审批**（一个动作两个效果）；**request-changes 与 approve 都拒绝作者**
  （comment 结论作者可用）。**阻塞语义**：每位评审人的**最新一条** review 为
  request-changes 即阻塞合并（merge 409 点名，MergeRequestDetail 的 `blocking` 列表供合并盒红
  条）——同一评审人再提交任一非阻塞结论即解锁；**源分支推进永不解除结论**（与审批
  不重置同一家族：评审的钥匙只在评审人手里）。
- **头像**：`users.avatar_url`（data:image/ 或 https://，4000 字符上限——MySQL 列是有
  尺寸 VARCHAR，TEXT 不能带 DEFAULT）；空 = 控制台渲染**名字首字符**（中文首字、拉丁
  首字母保留大小写，墨色于浅底——**绝不按用户生成彩色 identicon**，色彩预算四类封
  顶的明文规则）；加载失败回退首字符；审批态 = 头像绿描边（状态绿，非新色）。

## 5. 展示组件

- **diff review**：`@git-diff-view/react`（GitHub 风格 split/unified、lowlight/
  highlight.js 语法高亮——与 Blob 渲染同引擎、无 WASM、全量打包可离线；Shiki 引擎可
  后续平替）。适配层把 /api/v1/diff 的 unified 文本逐文件转 hunk 块 + 语言 id，
  vitest 钉死；diff 引擎 chunk（~1.1MB）懒加载在 changes 页签后。
- **代码展示/在线编辑**：Monaco（OpenSumi 的编辑器内核）直接 ESM + Vite 打包 worker
  （无 loader CDN）；只注册 Monarch 基础语言（无 TS 语言服务）；编辑提交走薄 CLI 同
  款服务端装配（objects/content + commit），保护围栏原样生效；Monaco chunk 懒加载在
  editor view/edit 之后。**merge request 页内联编辑**：changes 视图每个 source 侧文件带 edit
  入口（删除/二进制不参与），编辑器打开 source tip 的 blob、提交 CAS 该 tip——落地
  后 diff/mergeability/审批即时活算重取（页内解决冲突即此路径）；OpenSumi 完整
  workbench 经再评估仍不引入：lite 纯前端面不含 SCM/diff 视图（本功能恰是其缺项），
  且 workbench+扩展机器与 web 层零 Node 运行时冲突，Monaco 已是其编辑器内核。

## 6. 边界与诚实清单（v1）

- 源与目标须同在一个锚点：跨目录的 merge request 不做
  （[subtree-parity.md](subtree-parity.md) §10）；目录上的请求与列表见 §2，按 IID
  寻址的路由不变。
- 审批不因 source 前进重置；合并取当时 source tip；评审结论同族（§4a）。
- 无 labels/CI 状态；评审人分档（必审/可选+推荐）记 follow-up——阻塞语义由
  request-changes 结论承担，不需要必审名单也成立。
- 过时锚不按锚重算位置（新鲜才内联 + 原位过时章，见 §4a）。
- 合并记录 advertised OID（§2 织入事实）。
- merge-request-only 规则不参与快照 v2——执法点即数据点，都在 gateway。
- `protected` 档自 2026-12-07 起有自己的执法点（§3，T164）：直推、删除、合并都
  按规则的四个设置判。static 的全局清单（仅 admin，空仓首笔除外）2026-12-08
  退役（T169，docs/gateway/authorization.md §2b），console 快照的 per-repo 清单
  （项目设置里的保护分支，owner+）同日退役（T170）：残留的清单在 console
  启动时转成缺省规则，规则是唯一机制。
- 预留-定稿间进程崩溃会留下 state=merged 而 merge_commit 为空的 merge request（诚实窗口，
  文档记录；恢复=手工 reopen）。
