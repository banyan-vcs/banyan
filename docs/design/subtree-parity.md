# 子仓与主仓对齐

> 2026-12-05 设计稿。第 0 片（§3 的先行修复）、第 1 片（§2）、第 2 片（§5 的 refs）、
> 第 3 片的 API 半边（§4）与第 4 片（§5 的读面）已于 2026-12-27、2026-12-28 落地，其余
> 未实现。它补的是 [branch-protection.md](branch-protection.md) §12
> 记下的缺口：那份设计让主仓的规则向下生效到子仓之后，开发者推不了子仓的 main，而
> 子仓没有 merge request。实现切片在 §9，与分支保护的先后也在那里。

子仓是一个目录作为独立仓库的样子：git 线上的 `/r/<repo>.git/tree/<dir>`，API 里带
`sub` 的那几个接口。第 1 片落地之前，它离独立仓库差三样：只有一个分支，没有 merge
request，Web 上没有页面。分支这一样已经补上，其余两样在这份设计里；规则的部分仍在
branch-protection.md。

## 0. 目标与范围

目标是子仓的功能与主仓对齐，并且有 merge request。

在范围内的：

- 子仓的分支面：clone 里看得到所有分支，能新建，能删除。
- 子树 merge request：源和目标是同一个目录下的分支。
- 配套的 API、契约、CLI 与 Web 页面。

不在范围内的见 §10。

## 1. 现状

下表盘点自代码（2026-12-05，next 659e55b）。

| 能力 | 主仓 | 子仓 |
|---|---|---|
| git 面的分支 | 全部分支与 tag，可建可删 | 只广告 `HEAD` 和默认分支；推别的分支要求根上有同名分支，否则拒；删除一律拒 |
| `POST /api/v1/refs` | 建、改、删 | 不支持：请求没有 `sub`，从子仓工作区发起的删除答 409 |
| `GET /api/v1/refs` | 全部 ref | 带 `sub` 时只列默认分支 |
| `POST /api/v1/commit` | 支持 | 支持（`sub`） |
| `POST /api/v1/sync` | 不适用 | 子仓独有 |
| merge request | 有 | 没有：取分支头、合并提交、落地 CAS、记账用的广告尖，四处都写死根锚点 |
| 分支规则 | 键是 `(repo, branch)` | 没有锚点维度；git 面对子仓推送不查规则，commit API 却按根分支名查同一张表 |
| 读面 | `log`、`tree`、`raw`、`diff`、`blame`、`resolve` | `tree`、`raw`、`resolve`、`fetch-trees` 带 `sub`；`log` 与 `blame` 只认根视图；`diff` 按两个提交算，不限锚点 |
| Web | 文件、历史、分支、merge request、设置 | 没有子仓页面。`/r/<repo>/tree/<path>` 是根视图里的目录浏览，只有 `/r/<repo>/subtrees` 管理页 |
| hooks | git push 触发 | 同样触发，载荷的 `directory` 是目录路径 |

表之外还有两条事实，后面的设计都建立在它们上面。

分支名在仓库内是全局的。时间线 `(repo, X, B)` 是分支 B 在目录 X 的本地段。X 上
分支 B 的视图由三部分叠出来：根上 B 的历史在 X 的投影、本地段、追加在后面的合成
条目（根侧后来动过 X 的提交、更深层目录的本地提交）。盘点时视图函数在根上没有 B
时直接判空（`view.SubtreeHead`），子仓的分支都必须先在根上存在；第 1 片改了这一处
判定（§2）。

hooks 只在 git push 路径触发。JSON 写面（commit、sync、refs）与 merge request 的
合并都不触发，主仓与子仓一样。

## 2. 子仓的分支

分支名全局，所以子仓里的分支分两类。

- 共享分支：根上有同名分支。今天的子仓分支全是这一类。根上该分支动到这个目录的
  提交自动下来，追加在视图后段；子仓在这个分支上的提交自动织进根上该分支的视图。
- 子仓本地分支：根上没有同名分支。视图只由它自己的时间线决定，再加上更深层目录的
  嫁接。它不出现在主仓。

几条规则：

- 新建。在子仓 clone 里推一个根上没有的分支名，就是新建子仓本地分支：建
  `(repo, X, N)` 时间线，头是推上来的链，不做快进校验，因为没有可回滚的内容。
  时间线的 Base 记当时子仓默认分支的根本地头，它只是织入时本地段的边界。根上已有
  同名分支的，走原来的路径：首推在视图尖上落锚，之后是 CAS 与回滚闸
  （[git-compat.md](../gateway/git-compat.md) §6a）。收敛模式下是同一个入口。
- 删除。子仓本地分支删它的时间线。共享分支不能从子仓删：它是整个仓库的分支，
  git 面答 `ng`，API 答 409 `SHARED_BRANCH`。在根上删除时连带删除各级目录上的
  同名时间线，并重置该分支的织入家族（§3）。默认分支同今天，要 `force`。
- 根上后来出现同名分支。两者从此是同一个分支，既有的规则接着生效：根上该分支
  动到 X 的提交追加到子仓视图后段，子仓的本地段织进根上该分支的视图。不拒绝，
  也不搬时间线。反过来，根上删除这个分支时子仓那一份一并删除。
- 广告。子仓 clone 的 ref 列表是每个根分支在 X 的视图，加上每个子仓本地分支；
  视图为空的分支不列，这个路径在该分支的历史里不存在。`HEAD` 指向默认分支。
  个人分支的可见性过滤照常套在上面。
- 默认分支。沿用仓库的默认分支名，子仓不单独设。

实现上只改一处判定：`SubtreeHead` 在根上没有这个分支时不再判空，根侧的投影与
增量跳过，视图由本地段决定。

已落地（2026-12-28，T251）：`view.SubtreeHead` 改了那一处判定；子仓的广告
（gitwire 的 `resolveSubtreeRefs`）读一次时间线，根分支与目录自己的分支都列。没有
时间线折叠进来的根分支，视图就是它的投影，直接取共享推导的投影头——先看
`/.woven/proj` 快照行，缺行的分支的历史并作一次走查（§8）；其余的走作用域织入。
视图织不出来的分支让整份广告答 `ERR`，与根仓同一条规则。

新建（2026-12-28，T252）：子仓 clone 里推一个根上没有的分支名，gitwire 原先答
`subtree view … unavailable`——视图拿根上这个分支的本地头来判，判成空。现在建
`(repo, X, N)` 时间线，头是推上来的链，不查快进；收敛模式下是同一个入口。两次
首推撞在一个名字上，后到的答 non-fast-forward：`EnsureTimeline` 不动已有的时间线，
建完回读，头不是自己推的那个，这个名字就是别人的了。

删除（2026-12-28，T253）：子仓 clone 里的删除原先一律答 `deletion in subtree view
not supported`。现在根上有同名分支的答 ng `shared branch: delete it in the root
repository`，其余的删目录的时间线，并重置这个名字的织入家族（§3）；在根上删除时，
各级目录上的同名时间线一并删掉（`view.ForgetRootBranch`），git 面与 JSON 面是同一个
入口。API 对子仓删除答 409 `SHARED_BRANCH`，要等第 2 片给 refs API 带上 `sub`。

## 3. 删分支要重置织入家族

这里有一个根仓现成的缺陷，先修，子仓的删除沿用同一条纪律。

分支删除只删时间线行，该分支的织入家族（`/.woven` 下的锚与标记）留着。同名分支
重建后，根织入从旧锚接着走。2026-12-05 的探针：b1 上有 c2，删掉 b1，再在 main 上
重建 b1。JSON 的 `GET /api/v1/refs` 答的是新头，git 面拉到的历史却是删除前的
`c2 → c1`，同一个仓两个面的答案不一样。根织入对追加锚没有陈旧检查，作用域织入
有（`weave_scoped.go` 的 `markersHonored`）。

修法：删除分支的三个入口（git 面、`POST /api/v1/refs`、gitaly 的删除路径）都调用
`ResetWoven(repo, branch)`。它同时清掉内存里的视图缓存。gitaly 的 `casRef` 在
非快进移动时已经这么做了，删除路径实现时一并核对。

已落地（2026-12-27，T248）：git 面在删除的 CAS 之后重置；JSON 面与 gitaly 的删除
路径都经 `service.UpdateRef`，重置放在它里面，两个入口一起覆盖。删除用的是
`view.ForgetBranch`：家族照删，只清这一棵分支的视图缓存——别的分支的视图不依赖被删
的那棵，清掉它们只会让它们重织一遍，答案还可能变；回滚用的 `ResetWoven` 仍清整个仓。

子仓删掉 `(repo, X, N)` 之后也重置 N 的织入家族，否则该目录视图的锚还指着一条
已经不存在的链，下次出现同名分支时接错。

## 4. 子树 merge request

记录。`merge_requests` 加一列 `anchor`，缺省 `/`，源和目标都在这个锚点上。IID
仍按仓分配，所有锚点共用一个序号：链接 `/r/<repo>/-/merge_requests/<iid>` 保持
唯一，全仓列表里用 `anchor` 标出它属于哪个目录。评论、审批、评审都挂在
`(repo, iid)` 上，不用改；行内锚的路径相对于 merge request 的锚点。存量行回填 `/`。

合并。服务层把写死根锚点的四处换成 merge request 的锚点：

- 取头：读 `(repo, anchor, branch)` 的原始头。目录时间线还不存在时取视图尖，
  这时视图是纯投影，合并就是这条时间线的首笔，照首推的姿势先落锚。
- 合并提交：与时间线上的其他提交同一种编码，目录树作为根树，不带锚点头；两个
  亲是两条时间线的原始头。
- 落地：CAS 在 `(repo, anchor, target)` 上。合并提交以旧头为第一亲，是前向
  移动，不重置织入家族。
- 记账：记该目录视图的广告尖（`SubtreeHead`），与根仓记 `RootTip` 是同一个
  理由。

三方合并、merge base、冲突判定都不用改，两条时间线上的提交树就是目录树。
审批与 request-changes 的门槛也照旧。

已落地（2026-12-28，T157）：列与步进迁移 `0021-merge-request-anchor`（`ADD COLUMN … NOT
NULL DEFAULT '/'`，缺省值就是存量行的回填）；服务层四处按请求的锚点走——取头
（`branchHead` 带锚点，目录时间线不在时取视图尖）、落地（`mergeAt` 在
`(repo, anchor, target)` 上 CAS，时间线不在时先 `EnsureTimeline` 落锚，基是目标分支的
根本地头）、记账（目录记 `SubtreeHead`）、规则（`BranchRuleOf(repo, anchor, target)`，
审批门与详情都按它查）。`POST …/merge-requests?sub=/dir` 在该目录开；`GET …?sub=/dir`
只列该目录的，不带 `sub` 列全仓的、每条带 `anchor`，`sub=/` 只列根上的。评论、审批、
评审与合并这些写入口的推送权限按请求的锚点判。目录规则仍不能写 `direct_push: none`
——那道门的措辞在分支保护文档里，等它改口径再放开（§10）。

织入结果。子仓 clone 里合并提交在稳定前缀里，按原样出现，带两个亲。主仓的视图
把它折成单亲，与其他多亲提交同一待遇
（[merge-requests.md](merge-requests.md) §2）。

规则。规则带上锚点之前（分支保护 §11 第 6 片），子仓的 merge request 不套用
任何规则，与今天 git 面对子仓推送的做法一致；不能让根上按分支名查到的规则漏到
子仓来。带上之后，目标分支的规则按 `(repo, anchor, target)` 查，审批数对所有
规则生效。

限制。源与目标必须同在一个锚点，否则 400。子仓分支提到主仓分支没有意义：目录
时间线的提交进主仓靠织入，不靠合并。

## 5. 契约、API 与 CLI

契约是加法，不开 v2。公开 HTTP 面先改 `api/proto` 再重生成（AGENTS.md）。

| 操作 | 变化 |
|---|---|
| `POST /api/v1/refs` | `UpdateRefRequest` 加 `sub`：建、删子仓的分支。`old` 是子仓视图的广告尖 |
| `GET /api/v1/refs?sub=` | 列出该目录的全部分支，不再只有默认分支 |
| `GET /api/v1/repos/{repo}/merge-requests?sub=/dir` | 只列该目录的 |
| `POST /api/v1/repos/{repo}/merge-requests?sub=/dir` | 在该目录开；不带 `sub` 即根 |
| `MergeRequestInfo` | 加 `anchor` |
| `GET /api/v1/log?sub=&rev=`、`GET /api/v1/blame?sub=` | 按目录视图走历史、解析修订名 |

按 IID 寻址的路由不变，锚点从记录里读。

已落地（2026-12-28，T254）：`refs` 的两行。`POST /api/v1/refs` 带 `sub` 建、删子仓自己的
分支，根上有同名分支的答 409 `SHARED_BRANCH`；子仓分支的头只靠 push 与 commit 移动，这个
入口不移动它。`GET /api/v1/refs?sub=` 列出该目录的全部分支，与 git 面的广告读同一段推导
（`view.SubtreeNames`、`view.SubtreeHeads`）。

读面（2026-12-28，T256）：`log` 与 `blame` 带 `sub` 读目录视图。修订名先解析成目录上的
视图头（`service.SubtreeRev`；没有同名分支的视图时退到标签与提交 id），`log` 从那里走，
`path` 相对目录；`blame` 把这个头当普通提交交给引擎。CLI 的 `log` 在子仓里不再把目录
前缀拼进 `path`。

授权不变：`CanPush` 本来就带目录参数，子树的访问规则（`subtree-access`）照常
套在子仓的写入口上。

CLI：

```
banyan branch ls|create|delete|rename --subtree /dir
banyan merge-request ls|open --subtree /dir
```

在子仓工作区里 `--subtree` 可省，取工作区清单里的 `sub`。`rename` 仍是建新名、删
旧名两步；旧名是共享分支时第二步删不掉，CLI 在动手之前就拒。

已落地（2026-12-28，T255）：branch 一行。旗标是 CLI 既有的 `--subtree`（文件、日志那
几个命令用的是同一个），设计稿初稿写的 `--sub` 是它的简写。子仓里 `file commit -b
<新分支>` 建的分支也是目录自己的，基在默认分支的视图上。

## 6. Web

子仓的页面挂在 `/r/<repo>/-/subtrees/<路径>` 下，后面的段与主仓一致：

| 页面 | 地址 |
|---|---|
| 文件 | `…/-/subtrees/<路径>/tree/<子路径>` |
| 历史 | `…/-/subtrees/<路径>/history` |
| 分支 | `…/-/subtrees/<路径>/branches` |
| merge request | `…/-/subtrees/<路径>/merge_requests[/<iid>]` |

`/-/` 是项目保留段，与 merge request 的地址同一个约定。`/r/<repo>/tree/<path>`
留给根视图的目录浏览。`useRepoBase` 带上目录前缀，页面里的链接都从它拼。

入口有两个：根视图的目录浏览加"作为子仓查看"的链接，`/r/<repo>/subtrees` 管理
页的每一行加同一个链接。

页面复用主仓的组件，数据面换成带 `sub` 的接口：

- 文件：`tree`、`raw`、`resolve`，都已支持 `sub`。
- 历史：`log` 带 `sub`（§5）。
- 分支：子仓地址的 ref 广告，web 层已经代理 `/r/*/info/refs`。
- merge request：列表带 `sub`，详情按 IID；diff 按两个提交算，不用改；行内
  编辑走 `POST /api/v1/commit`，带上 `sub`，接口已支持。

子仓的设置页不在本轮：成员、钩子、改名、删仓都是仓库级的事，不按目录分。子仓的
分支保护页随分支保护 §11 第 8 片一起做，规则带 `sub`。

## 7. 取舍

| 编号 | 问题 | 决定 |
|---|---|---|
| S1 | 子仓的分支是不是独立的命名空间 | 不是。分支名全局，沿用既有模型；子仓本地分支是根上没有的名字 |
| S2 | 子树 merge request 的 IID 按仓还是按目录 | 按仓，所有锚点共用一个序号 |
| S3 | 共享分支能不能从子仓删 | 不能；在根上删，连带删各级目录的同名时间线 |
| S4 | 子仓页面挂在哪 | `/r/<repo>/-/subtrees/<路径>` |
| S5 | 与分支保护的先后 | 对齐先做，见 §9 |

S1 的理由：视图引擎建立在"同名分支跨目录联动"上，根侧的提交下投、目录的提交
上行织入都靠它，`main` 的行为就是这样。独立的命名空间要另立一套联动规则。代价
是一条边界：子仓建了本地分支，根上后来又用同一个名字建分支，两者从此是一个
分支，根上再删它时子仓那一份也没了。常见名字（`develop`、`release`）容易碰上，
记在 §10。

S2 的理由：按目录分配的话 `!3` 在根与各个子仓之间有歧义，每条链接都要带目录。

## 8. 风险

多分支广告的成本。子仓 clone 列 ref 时，每个分支要做一次作用域织入，冷进程下
是分支数乘以一次历史走查。今天的子仓只广告默认分支，没有这笔开销。第 1 片要用
大仓语料量一次广告耗时；超了红线，就把各分支的目录视图尖持久化，做法同默认分支
的 `/.woven/proj` 快照。

**耗时**（2026-12-28 实测）：语料是 git.git（86,834 个提交），本机单进程，冷进程列
一次 `/tree/t`。按分支各走一遍历史是最直接的做法：单个分支 217 秒（同进程再列
0.12 秒），分支数乘上去——十个分支半小时以上，六十个三个多小时，超了红线。所以
持久化落地了：没有时间线折叠进来的根分支取共享推导的投影头，记在
`/.woven/proj/<目录>` 行里，目录可以是顶层名，也可以是更深的路径；缺行的分支并作
一次历史走查（`model.ProjectionHeadsMany`，一个提交的投影只取决于提交与目录，
各分支共有的历史只走一遍）。"没有"也记一行（基是分支的头，没有头），否则冷进程
还得为缺这个目录的分支再走一遍。六十个分支（master、九个上游分支、五十个从
master 不同位置分出的分支）：`/tree/t` 首次推导 122 秒，一次走查连同全部顶层
目录的投影链落盘（106 MB），之后冷进程 0.26 秒列 59 条，同进程 0.13 秒。更深一
层的 `/tree/t/helper`，六十个分支里二十一个的历史没有它：首次推导 380 秒（深层
路径要在每个不同的根树下再读两棵树），"没有"记下行之后冷进程 0.23 秒列 39 条。
代价是独立站从此也会物化投影链，与 gitaly 档推送后做的一样。

## 9. 实现切片

每一片独立可构建、测试通过。测试号暂定，落到 `docs/operations/testing.md`。

| 片 | 内容 | 改动面 | 验收 |
|---|---|---|---|
| 0 | 先行修复：删分支重置织入家族（§3） | gitwire、service、gitaly | T248（原拟 T153）：删后同名重建，git 面与 JSON 面是同一个新头。已落地，2026-12-27 |
| 1 | 子仓的分支面：`SubtreeHead` 不再要求根分支，广告全部分支，本地分支首推，删除语义，根上删除连带（§2） | view、gitwire | T154 分支面；T155 删除与同名重建；§8 的耗时数字。已落地，2026-12-28（T251–T253） |
| 2 | refs API 与 CLI 带 `sub`（§5） | api、internal/apitypes、service、rpc、cli | T156，CI 的 api job。已落地，2026-12-28（T254、T255） |
| 3 | 子树 merge request：`anchor` 列与回填、服务四处、契约与 CLI（§4） | meta、service、rpc、api、cli | T157：真 git 推源分支，API 开、批、合，子仓 clone 与主仓 clone 各自核对。API 半边已落地，2026-12-28（T157） |
| 4 | 读面：`log`、`blame` 带 `sub` | service、rpc、api | T158。已落地，2026-12-28（T256） |
| 5 | Web 子仓页面（§6） | web | T159 |

每片都改 `docs/operations/testing.md`；第 2、3、4 片另改 service-api.md、cli.md、
git-compat.md 与 skill 的 SKILL.md；第 1 片改
[data-model.md](data-model.md) §12，把分支的两类写进去。

与分支保护的先后：建议对齐先做。分支保护第 4 片换上的统一判定要覆盖子仓的写
入口（子仓 clone 的推送、新建与删除本地分支、子树 merge request 的合并），入口
先存在，判定只写一次；第 6 片（主子仓）排在对齐之后。反过来先做分支保护也可行，
只是第 4 片要补一次子仓入口。按建议的顺序，分支保护的测试号是 T160–T170。

## 10. 边界与后续

- S1 的边界：子仓的本地分支与后来根上的同名分支成为一个分支，根上删除时一并删。
- 子仓的 tag：辅助 ref 只在根上。
- 每个子仓自己的默认分支名。
- 跨目录的 merge request：子仓分支提到主仓分支，或者 `/a` 提到 `/a/b`。
- gitaly 面对子仓的写操作。gitaly 的操作都落在根锚点；GitLab 接入里子仓经
  `/tree/<dir>` 的 git 地址或投影 ref 访问
  （[gitlab-integration.md](../integration/gitlab-integration.md) §7）。
- merge request 的合并不触发 hooks，JSON 写面也一样，主仓与子仓相同。
- `POST /api/v1/refs` 给子仓建分支时不校验头的编码：传一个根上的提交进来，目录
  内容就是错的。调用方用子仓自己的提交。
- `sync` 对子仓本地分支无事可做，它要根上有同名分支。
- 目录规则仍不能写 `direct_push: none`：[branch-protection.md](branch-protection.md) 的
  理由是"目录时间线没有 merge request 当第二条路"，这条理由自第 3 片起不成立了，放开要
  那份文档改口径（元数据校验、CLI 的 `branch rule set` 与文档三处）。
