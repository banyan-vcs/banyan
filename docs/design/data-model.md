# 核心数据模型：目录锚定时间线（Anchored Timeline）

## 设计意图（用户原话锚定）

> 不同于 Git 基于 root tree 建立 commits history，希望将 **tree、blob 存储与 commit 存储分离**，可以**基于任意 tree 创建 commit**，commit 之间**基于 tree 目录关系，建立额外的 commit timeline**。

git 的隐含约束是：commit → root tree → 整个仓库快照，历史只能挂在根上，于是"子目录的历史"只能是派生视图（`git log -- <path>` 或 `git subtree split`）。banyan 把这个约束拆掉：

1. **对象层与提交层分离**：blob/tree 是不可变内容寻址对象（与 git 编码完全一致），commit 是引用它们的独立记录。
2. **commit 锚定任意 tree**：每条 commit 带 `anchor_path`，其 `tree_oid` 是**该路径处的 tree**，不要求是根。
3. **目录关系生成额外时间线**：每个目录可有自己的一条或多条 commit timeline；目录嵌套关系通过**组装算法**自底向上把子目录状态合成为父目录（乃至根）的新 tree 版本。

## 1. 对象层（与 git 同构）

```
Blob  ::= content bytes                     oid = H("blob <size>\0" || content)
Tree  ::= [(name, mode, target_oid)]        oid = H("tree <size>\0" || entries)
```

- 哈希与编码规则与 git 完全一致（默认 SHA-1，可选 SHA-256 `object-format`）。
- 不可变、内容寻址、可全局去重——这是分片 CAS 存储的地基（见 [storage.md](../storage/storage.md)）。
- **树不要求出现在任何根树下**：`/src/foo` 处的 tree 是一等公民，独立存在、独立被 commit 引用。

## 2. 提交层：AnchoredCommit

```go
type AnchoredCommit struct {
    OID        OID        // 内容寻址（序列化体含 anchor_path，见下）
    AnchorPath string     // 锚定目录："/"、"/src"、"/src/foo"（规范路径）
    TreeOID    OID        // anchor_path 处的 tree（任意 tree，不限根）
    Parents    []OID      // 父 commit，须同 AnchorPath（跨锚点关系见 §4）
    Author, Committer Identity
    Message    string
    Synthetic  bool       // 由组装算法生成的标记（git trailer: banyan-synthetic）
}
```

要点：

- **git commit 是特例**：`AnchorPath == "/"` 且 `TreeOID` 为根树时，序列化结果与 git commit 逐字节一致（`tree <oid>\nparent ...\nauthor ...\n...`）。anchor_path 不为 `/` 时，序列化体附加 header `banyan-anchor <path>\n`（放在 tree 行之后），因此 OID 空间与 git 天然区分、不冲突。
- **Timeline**：同一 `(repo, anchor_path, name)` 下按 parent 关系串联的 AnchoredCommit 序列。
  - 根时间线（`anchor="/"`）语义等同 git branch；
  - 目录时间线（`anchor="/src/foo"`）就是"该子目录作为独立仓库"的历史。
- `name` 即 branch 名：timeline 标识三元组 `(repo, anchor, name)`。git 客户端在虚拟仓库 `/r/repo/tree/src/foo` 看到的 `refs/heads/main`，就是 `(repo, "/src/foo", "main")` 的投影（见 §5）。

## 3. 时间线与目录关系的两种基本方向

模型中信息流有两个无环方向，理解它们是理解整个模型的关键：

```
        ┌─────────────────────────────────────────────┐
        │ 组装方向（上行，写路径）                        │
        │   子目录本地 commits ──合成──▶ 父目录新 tree    │
        │   ──合成──▶ 根 synthetic commit 入根时间线      │
        └─────────────────────────────────────────────┘
        ┌─────────────────────────────────────────────┐
        │ 投影方向（下行，读路径）                        │
        │   根时间线某 commit 的 root tree               │
        │   ──截取──▶ 任意子目录在历史某刻的快照           │
        │   ──重写──▶ 该子目录时间线的 git 投影            │
        └─────────────────────────────────────────────┘
```

两个方向都以**已存在的不可变对象**为输入，因此无环、可缓存、可增量计算（派生数据引擎的活，见 [derived-data.md](derived-data.md)）。

## 4. 组装算法（Assembly，上行）

### 4.1 状态定义

任一时刻，目录 D 的**当前树** `CurrentTree(D)`：

```
CurrentTree(D) = base(D) ⊕ replace-children(D)

  base(D)      = D 本地时间线 head 的 TreeOID（若 D 无本地提交，取根投影，见 §5.2）
  replace-children(D) = 对每个子目录 C ⊂ D：
                        把 base(D) 中 C 名下的条目替换为 CurrentTree(C)
```

自底向上递归，叶目录无子目录时 `CurrentTree(D) = base(D)`。纯函数、确定性。

### 4.2 子目录提交的向上传播

当 push/commit 落在目录时间线 `(repo, "/src/foo", "main")` 上时：

```
1. 该 timeline head 前进：head = C_new（anchor=/src/foo，tree=客户端提交的根树）
2. 组装触发（默认同步模式；异步模式走合并队列，见 §7）：
   root_new = ReplaceSubtree(CurrentTree("/"), "/src/foo", C_new.TreeOID)
3. 生成 synthetic commit 入根时间线：
   S = { anchor="/", tree=root_new, parents=[根时间线原 head],
         message="banyan: assemble /src/foo@<C_new.OID>", synthetic=true }
4. 根时间线 head 前进到 S
```

`ReplaceSubtree(root, path, subtree)` 是对不可变树的纯函数改写：拷贝路径上每一层的 tree 条目，产生新 OID——与 git 的 tree 改写语义一致。

**自洽性**：组装完成后，`CurrentTree("/")` 中 `/src/foo` 处的子树与 `/src/foo` 时间线 head 的树逐字节一致（因为第 2 步刚替换过）；此时根时间线最新 commit 的 root tree 又成为其他目录投影的新输入——上行与下行在不可变对象上汇合，没有循环定义。

### 4.3 并发与冲突

- 对象写入（blob/tree/commit 进 CAS）**无锁**：内容寻址，天然幂等。
- 唯一串行点：**timeline head 的 CAS 更新**（元数据服务内每 repo 一条线性化日志，见 [storage.md](../storage/storage.md#元数据服务)）。
- 同锚点并发提交：后到者在 CAS 上失败，走标准 git 语义——非 fast-forward 拒绝，客户端 rebase/merge 后重推。
- **跨锚点无冲突**：`/src/foo` 与 `/docs` 的提交互不阻塞（这是相对 git 单根历史的核心并发收益）；只有当两者的组装都指向同一个根 head 时，第二次组装基于第一次的结果重算（CAS 重试一次即可，ReplaceSubtree 幂等）。

## 5. git 投影（Projection，下行）

投影回答两个问题：git 客户端 clone 根仓库时看到什么？clone 虚拟子树仓库时看到什么？

### 5.1 根投影（trivial）

`anchor="/"` 的非 synthetic commit 序列 **原样就是** git commit 链（§2 的特例保证逐字节兼容）。synthetic commit 投影为普通 git commit（带 `banyan-synthetic` trailer，合法且对 git 透明）。

**因此 `/r/{repo}` 的 clone/fetch 是零翻译成本的。**

### 5.2 子树投影（subtree projection）

对路径 P，`ProjectTimeline(repo, P, name)` 输出一条 git commit 链：

```
完整历史 = split(根时间线, P) ⊕ P 本地 commits

  split(根时间线, P)：沿根时间线做 subtree split——对每个根 commit，
      取 root tree 中 P 处的子树提升为根树，重写为投影 commit。
      纯函数：输入 commit OID 确定 ⇒ 输出确定 ⇒ SHA 稳定 ⇒ 可缓存可增量。
  P 本地 commits：客户端在虚拟仓库里 push 上来的 commit，其根树
      天然就是"P 处的子树"形态（git 客户端在 /r/repo/tree/src/foo 视角下
      构建的 commit 根树就是 src/foo 的内容），原样接在 split 历史之后。
  汇合点：P 本地时间线的 base marker 记录分叉自根时间线的哪个 commit
      （即 split 历史的末端），之后根时间线再前进时 P 历史默认不自动
      跟随（显式 rebase 语义，见 §7 同步策略）。
```

投影 commit 的元数据规则固定（message 保留、committer 追加 `banyan-projected-from: <原 commit OID>` trailer），保证同版本算法下 SHA 稳定，派生缓存永不错效。

### 5.3 虚拟仓库视图

gitwire 层为每个 `(repo, P)` 暴露一个虚拟仓库 `/r/{repo}//{P}`：

| git 客户端操作 | banyan 服务侧行为 |
|---|---|
| `GET /info/refs?service=git-upload-pack` | 列出各 timeline 的投影 head 作为 refs |
| `POST /git-upload-pack`（fetch/clone） | 按协商 wants 构造投影对象集 → 在线合成 pack |
| `POST /git-receive-pack`（push） | 解包 → 对象入 CAS → commits 锚定 P → 触发组装（§4.2） |

## 6. ref 映射

| banyan 概念 | git 可见形态 |
|---|---|
| 根时间线 `(repo, "/", "main")` | `/r/repo` 的 `refs/heads/main` |
| 目录时间线 `(repo, "/src/foo", "main")` | `/r/repo/tree/src/foo` 的 `refs/heads/main` |
| 目录时间线（服务端内部视角） | `refs/banyan/<anchor>/<name>`（仅 banyan CLI/rpc 暴露） |
| 分叉标记 base marker | 投影 commit 的 `banyan-projected-from` trailer |

git 客户端永远只看到 `refs/heads/*`；目录时间线的内部命名不泄漏到 wire 协议。

## 7. 设计取舍记录

| 决策 | 选择 | 理由 | 备选 |
|---|---|---|---|
| 组装时机 | push 时同步组装 | 一致性即时，git 客户端立刻能在根看到子目录提交 | 异步合并队列（M4 引入：组装进队列，测试通过才合成） |
| 子目录历史跟随 | 显式 rebase（快照分叉） | SHA 稳定、可控，用户心智与 git rebase 对齐 | auto-follow（每次根前进自动延长 split 历史，写放大且 SHA 不稳） |
| anchor 序列化 | git 兼容体 + `banyan-anchor` header | `/` 锚点逐字节兼容 git；非 `/` 锚点 OID 空间隔离，永不与 git 对象混淆 | 独立 commit 编码（失去零翻译收益） |
| 跨锚点 parents | 禁止（Parents 须同锚点） | 防止模型出现跨目录环；跨目录关系由组装/投影表达 | 允许跨锚点 merge commit（git 侧无对应语义，暂不需要） |
| synthetic commit 可见性 | 投影为普通 git commit | git 客户端无感，历史完整 | 隐藏（破坏 clone 一致性） |

## 8. 工作示例

```
初始：repo demo，根时间线 main：
  R1 {anchor:/, tree:T0}

开发者 A 直接 push 到 /r/demo（标准 git push）：
  R2 {anchor:/, tree:T1, parents:[R1]}          ← 根投影零翻译

开发者 B 在 /r/demo/tree/src/lib 工作（虚拟仓库，git 视角就是普通仓库）：
  本地 commit L1 {root tree: S1(即 src/lib 的内容)}
  push 后锚定存储：
  L1' {anchor:/src/lib, tree:S1, parents:[]}    ← B 的根树被原样锚定
  组装触发：
  T2 = ReplaceSubtree(T1, /src/lib, S1)
  R3 {anchor:/, tree:T2, parents:[R2], synthetic:true}

开发者 C 现在 clone /r/demo/tree/src/lib：
  split(R1..R3, /src/lib) = [S1@R1? 无则空, ...] ⊕ [L1']
  → 得到以 S1 为根的独立历史，git 完全可用：
    git log / git blame / 再 push L2' 均为标准语义

开发者 D clone /r/demo：
  看到 R1 → R2 → R3（R3 带 banyan-synthetic trailer），src/lib 的演进包含在内
```

## 9. 模型收益汇总

1. **子目录即仓库**是数据模型的一等能力，不是客户端技巧（partial clone/sparse 只是下载优化，见 [git-compat.md](../gateway/git-compat.md#服务端-filter)）。
2. **提交并发域按目录分片**：不同目录的提交互不阻塞，天然适配"无锁合并"方向。
3. **O(变更大小) 的提交成本**：子目录 push 只处理子树 + 路径上的 tree 改写，不遍历整仓库。
4. **git 兼容零成本路径**：根投影逐字节兼容；子树投影是纯函数派生数据，可缓存可增量。

## 10. 统一 DAG 提交历史（设计 v2，2026-10-17）

§5 的 split 投影在实测中暴露与三条硬要求的根本冲突：**git 的 commit hash
绑定 (root tree, parents, 签名, message)**，因此"同一变更跨子树/父视图
同 hash" ⇔ "两视图共享同一批 commit 对象" ⇔ **统一 DAG**。任何重写历史
（split 投影、`git subtree split` 同理）必然换 hash——这是不可能三角。

### 三条要求 → 三个原语（internal/model/unified.go）

| 要求 | 原语 | 机制 |
|---|---|---|
| ① hash 兼容 git 设计 | 全部对象纯 git 规范编码 | 新路径不写任何 `banyan-*` 私有头（旧投影头弃用） |
| ② 子树与父树 hash 一致 | **SubtreeTip**（视图 tip） | tree=根提交在 X 处的子树、parent=根提交本身；确定性（签名固定、时间取根提交 committer 时间）⇒ 同 (rootOID, X) 恒同 hash。祖先即统一 DAG，**父树历史以原始 hash 进入子树** |
| ③ 子树提交并入父历史 | **AdoptSubtreePush**（收编式组装） | 规范 subtree-merge commit：tree=ReplaceSubtree(根树, X, C.tree)、parents=[根head, **C 原样**]——C 的 hash 在两个视图中完全一致 |

"仅父树修改到子树的提交才展示在子树中"由**服务端 log RPC** 承担
（`/api/v1/log?path=X`，rpc/log.go）：X 视角归一（树不含路径首段 ⇒ 该树
即 X 视角根树，处理子树侧提交的混合作用域）后按"相对任一父变化"过滤——
hash 与视图完全一致，过滤只是查询语义（查询即 RPC）。

### 权衡记录

| 维度 | v1 split 投影（弃用于读路径） | v2 统一 DAG |
|---|---|---|
| 跨视图 hash | ✗ 重写换 hash | ✓ 同一批对象 |
| 子树 push 在父视图 | synthetic 包装（换 hash） | C 本尊为 merge 第二父 |
| 子树内展示过滤 | 天然（历史即过滤后） | 服务端 log RPC / 文件级 pathspec |
| 子树 clone 带宽 | 小（仅 X 对象闭包） | 全历史（M3 服务端 subtree filter + promisor 解决） |
| 子树仓 `git log -- .` | 有效过滤 | 不过滤（祖先树是全仓，路径空间不匹配）——已记录 |

SplitHistory/AssembleRoot 保留为派生分析用途，不再服务读写路径。

## 11. 轻量提交与 Message 对象（设计 v3，2026-10-17）

commit 的源信息一分为二：**信封**（tree 行之外的一切：parents、签名、
gpgsig/mergetag 等多行头、消息正文）存为独立内容寻址的 **bmsg 对象**
（git 哈希方案、类型标签 `bmsg`，与 git 对象空间天然隔离、永不进 wire）；
提交退化为轻量记录 **(tree 边, bmsg 引用)**——两个定长指针。

### 运行时渲染（git 兼容场景）

git commit 对象成为渲染产物：`render(tree, envelope) = "tree <oid>\n" + envelope`，
分三个层次：

| 层次 | 机制 | hash 保证 |
|---|---|---|
| push 收编的 commit | 信封原样保存，渲染＝还原 | **字节级恒等**（实测 go-git 4043/4043 还原成功，含 gpgsig 多行头，render-fails 0） |
| banyan 原生 commit | 确定性渲染（签名/时间源自不可变输入） | §10 既有模式（视图 tip / 收编 merge 本就是运行时生成），本设计将其推广为普适机制 |
| M3 选项：pack 剥离 | 只存 tree/blob + 轻量记录，fetch 时渲染 | 省去 commit 字节存储，但丧失 ExactPackHit 整包直传——评估后再定 |

### 收益与实测

- 提交记录变定长边——CommitGraph 的原生形态，O(1) 结构查询不解码变长对象；
- bmsg 内容寻址去重：机器人/模板化 merge 消息在 monorepo 中大量重复
  （实测 go-git 4043 提交去重率 0%——每条时间戳唯一所致；去重在
  bot 批量提交/视图 tip 等场景兑现）；
- metadata-only 修改（amend/rebase 元数据编辑）只新增 bmsg，不动结构边；
- 与统一 DAG（§10）正交叠加：hash 一致性由"信封原样 + 确定性渲染"继承。

### 不变式（测试锁定，internal/model/message_test.go）

`Decompose ∘ Render = 恒等`（字节级，真实夹具含 gpgsig/双亲 merge/无父根
提交）；非 tree 首行拒绝；同信封不同 tree ⇒ 同一 bmsg、不同 git commit。

## 12. 提交历史设计 v4：时间线优先（2026-10-18，需求校准）

### 需求校准（推翻 §10 的 hash 同一性约束）

**核心问题重述**：大规模场景下，各子树由不同人/团队**互不干扰地并行迭代**，
每个子树的持续集成（clone/log/diff/构建）只应承担**自己路径的规模**。
严格的单根统一 DAG（v2）让每次子树 clone 拉全仓历史（实测 packfile
目录 12KB 内容拉 40MB/28649 对象），并行度越高浪费越大——与核心目标
背道而驰。

**一致性重新定义**：跨视图 SHA 同一（同 message 允许不同 sha）不再是
要求；一致性 = **clone 出的仓库在后续 pull/push 反复迭代中的收敛性**：

1. 子树 pull 拿到自己路径的最新状态（含根侧/他侧合入到该路径的变更）；
2. 子树 push 不丢失他人变更（内容级校验），连续 push/pull 无伪冲突；
3. 迭代可无限重复，历史只增不改（已发布的提交 SHA 稳定）。

### 架构：子树时间线优先 + 身份映射收编

- **子树视图 = 子树时间线**：`(repo, X, branch)` 的提交链，全部 X 作用域
  （树以 X 为根）。clone 只下载该链闭包——**子树规模的历史**。
- **根侧变更自动下投（auto-follow）**：服务根 head 的 `SplitHistory(X)`
  投影——根提交触碰 X 则在 X 的投影链上追加一个 X 作用域投影提交
  （不同视图不同 SHA，允许）。**收编 merge 身份映射**：AdoptSubtreePush
  生成的 M=[rootPrev, C]（C 为 X 作用域、树等价）在投影时直接映射为
  C 本尊（零新提交、零重复）——自己 push 的变更回来仍是自己的 SHA。
- **合头规则（后裔规则）**：
  - 无本地时间线 → 投影链头；
  - 投影链头是本地头的后裔（根侧有 X 新变更，常态）→ 投影链头
    （客户端 pull = **fast-forward**，根侧变更自动流下）；
  - 本地头是投影链头的后裔 → 本地头；
  - 真分叉（两侧各有新提交）→ 本地头优先（保守：root 侧等待显式
    sync；服务端不做内容合并——冲突必须由 git 三方合并显式解决）。
    （显式 sync 已落地：`POST /api/v1/sync` 服务端逐提交三方重放到
    投影尖 + Base 推进 + /.woven 重置，2026-11-08，docs/client/cli.md §3.9/T93；
    真冲突仍须显式解决——409 具名路径。）
- **子树 push**：内容级校验（sameXView 竞态防护不变）→ 时间线 CAS →
  收编进根（AdoptSubtreePush 保留，C 原样第二父）。
- 根视图 = 根时间线原生服务（不变）；父级视图 = 同机制（父级时间线，
  闭包含其子树内容，层级递归）。

### 与 v2 的对照

| 维度 | v2 统一 DAG | v4 时间线优先 |
|---|---|---|
| 子树 clone 闭包 | 全仓（28649 对象 @go-git） | 子树规模（~1541 对象 @packfile） |
| 跨视图 SHA | 同一 | 允许不同（收编提交在根中仍以原 SHA 为第二父） |
| pull 迭代 | FF/合并（链式 tip 修复后） | FF 为主（后裔规则）；真分叉显式 sync |
| 根侧 X 变更下投 | 天然（同 DAG） | 投影链 auto-follow |
| 伪冲突 | 需链式 tip 规避 | 天然无（时间线全 X 作用域，merge-base 即 X 作用域） |

v2 的全部协议修复（协商终态 ACK、delete-refs、ng 行格式、竞态防护、
连续 push）在 v4 中原样保留；v2 的 resolveViewTip/链式 tip 退役。

**子仓的两类分支**（2026-12-28 增补，[subtree-parity.md](subtree-parity.md) §2）：分支名
在仓库内是全局的，子仓里的分支因此分两类。共享分支是根上有同名分支的，就是上面
这套规则：根上该分支动到这个目录的提交自动下来，子仓在这个分支上的提交织进根上
该分支的视图。子仓本地分支是根上没有的名字：视图只由 `(repo, X, N)` 的本地段决定，
再加上更深层目录的嫁接，主仓里没有它。`view.SubtreeHead` 在根上没有这个分支时不再
判空，根侧的投影与增量跳过。子仓 clone 的 ref 列表是每个根分支在 X 的视图加每个
本地分支，视图为空的分支不列。本地分支由首推新建：建 `(repo, X, N)` 时间线，头是
推上来的链，不查快进——没有可回滚的内容；Base 记当时默认分支的根本地头，只是织入
时本地段的边界。

## 13. v5：写路径时间线化 + 读路径线性织入（assembly-on-read，2026-10-18）

针对三条硬性要求（A/B 目录并行零锁竞争；仅同目录并发出现 git 式提交锁；根历史收敛整洁）：

**写路径**：唯一持久化可变状态 = 各时间线 head（根本地 + 每目录一条）。子树 push 只做本目录时间线 CAS（sameXView 双侧守卫：组合头 X 内容 + 根本地投影包含性）；根 push 的客户端链**原样落地**（其边界父 = 广告的织入 tip，已由 `/.woven` 时间线持久化）。无收编 merge、无根 head 全局争抢——①②由构造满足。

**读路径**（`internal/view`）：根视图 = **线性织入**——全部源提交（根本地链 + 各子树时间线本地链）按 (时间, 锚点, oid) 拓扑序折叠为单亲历史；子树条目经 `ReplaceSubtree` 嫁接进根树；未被打断的根本地提交 OID 原样复用（无子树活动的仓库根历史字节稳定）。**增量锚**：每分支（及每个作用域视图）的织入 tip 持久化为 `/.woven[<scope>]` 内部时间线——新条目只追加其后（到达序=因果序、前缀稳定、重启安全）。作用域视图 = 稳定前缀（投影+本地，身份 OID）+ 追加段（祖先作用域投影 kind2 / 投影增量 kind0 / 后代嫁接 kind1）。

**稳定性（2026-10-18 增补，c484dfc/14bfdff）**：惰性织入最初以 `/.woven` 祖先（重写空间）做增量排除，但源条目在源空间收集——嫁接源的原 OID 永不入重写祖先，每次物化都重复折叠（subject 重复、视图 tip 漂移、伪 fetch-first）。现以**每源织入标记** `/.woven<view>@<src>`（源空间 OID）排除，标记随折叠推进、陈旧（非当前 head 祖先）即忽略重折；作用域追加锚失效（前缀长过它）时标记随之重置。折叠期另有三重去重：kindFull 条目已在 `/.woven` 祖先（客户端链回流的重写体）跳过；嫁接条目结果树 == 当前树 / 已在织入祖先（treeKnown）/ **本批已产出**（batchTrees——同秒提交的时间并列可令旧副本后折，其 ReplaceSubtree 会内容回退）跳过。kind2 祖先条目的 no-op 判据 = 相对**自己父提交**的 X-diff（而非 xtree==cur，后者误判本地侧已前进的分叉并回滚 X）。投影侧 push 守卫的包含性测试第三形态：投影 tip 的树已记录于客户端链历史（TreeKnown）——rebase 恢复后的客户端持有投影的跨视图重写体（OID 不同）+ 更新内容，是**领先**而非陈旧。

**溯源头（2026-11-07 增补，ResetWoven 重复织入正解）**：嫁接/追加合成物携带 `banyan-woven-from <oid>` 头（提交编码级）——声明本合成物是源提交 `<oid>`（源空间）的织入折叠；kindFull 重折**保留**条目自身溯源（脊柱内嵌合成物逐字节复现的关键），`SubtreeSplit` 把源提交的溯源带进投影（根侧果纳的织入体在子树视图仍可识别）；普通客户端提交不写头、字节不变。**重建恢复**：srcMarker 是源空间唯一排除，ResetWoven 连它一起抹掉——但客户端在织入 tip 上提交，根局部脊柱**内嵌织入自身的合成物**：收集期从全部已访问链（根本地链 → 各子树源，锚点序）累计 `embedded = {woven-from 值}`，候选条目命中**两条款**即跳过——①条目本身被认领（`embedded[oid]`：某已访问链是它的折叠）；②条目是某已嵌入源的折叠（`embedded[wovenFrom]`——fold 输出对父的 diff 恰为其源变更，再折只会重复 subject 或回退新快照）。跳过评估先于自身 claim 收集（防自引用击落脊柱条目）；被跳过的候选仍上缴自身溯源（链式果纳：子树视图的嫁接输出被果纳回本时间线后，其 woven-from 供更深层源跳过）。效果：重建从脊柱恢复各源折叠进度——subject 恰一次、脊柱逐字复现、广告 tip 字节稳定（T78 ②）；链式果纳形态（lib 客户端果纳含 nested 织入的 lib 视图后推回 lib 时间线）同规（T88）。仅保留 marker 的修法仍拒：标记假设已折叠前缀活在 /.woven 输出链，reset 恰好抹掉输出锚——保留会让未回退源静默丢失（T44）。

**批内次序（2026-12-16 增补，T227–T229）**：一批之内有两处原先会盖掉同一批里更早折进去的改动。其一，不延续织入链的根本地提交（父提交不是刚折完的那个）原先仍落自己的整棵树，现在按改动折叠——新增 `model.FoldChange`，把提交相对其父提交的改动以三方合并叠到当前树上：只有一方改过的条目取那一方，同一目录双方都改了就逐条目合并，同一个条目改得不一样以后折的为准（与下文"同 X 分歧按 last-writer-wins 呈现"同一口径）。触发形态：客户端先在子目录提交，再在还不含这次改动的根视图上提交，两个 ref 同一次 receive-pack 推上来，或两次推送落在预热的窗口里。未被打断的提交 OID 仍原样复用，合并提交仍落整棵树——它的树是两边的裁决，不是相对某一个父提交的改动。其二，目录条目等它分叉自的那个根提交（时间线的 `base`）折完再折：提交者时间不知道这层先后，目录里的提交日期早于根的首个提交时，从头重建会把它排到最前、往空树上嫁接。`ReplaceSubtree` 另容忍不存在的空树（git 不会主动存它）。视图织不出来时，广告答 `ERR` 而不是略去这个分支——略去会把一个有内容的仓库说成空的。

**删除分支**（2026-12-27 增补，T248）：分支删除原先只删时间线行，`/.woven` 下的锚与标记留着；同名分支重建后根织入从旧锚接着走，JSON 面答新头，git 面拉到的却是删除前的历史。现在删除分支的入口都调用 `view.ForgetBranch`：git 面在删除的 CAS 之后，JSON 的 `POST /api/v1/refs` 与 gitaly 的删除路径在服务层同一个写入（`service.UpdateRef`）之后。它删掉这棵分支的织入家族，并清掉缓存里这一棵分支的视图——只清这一棵，别的分支的视图不依赖它，清掉只会让它们重织一遍，答案还可能变（系统写回滚之后视图停在旧织入尖，缓存在时答的是缓存里旧的那份）。子仓删本地分支沿用同一条纪律（[subtree-parity.md](subtree-parity.md) §3）。在根上删除时连带删除各级目录上的同名时间线（`view.ForgetRootBranch`，T253）：留在目录上的那一条从此就是目录自己的分支，而根上刚刚删掉这个名字；目录行逐条 CAS，输给一次刚好落地的子仓推送的那一条记日志留下。

**作用域织入的同一规则**（2026-12-27 增补，T249）：子树视图在稳定前缀之后追加的三族条目里，投影增量（kind 0）与祖先作用域条目（kind 2）原先各落自己的整棵作用域树。根提交与目录自己的提交并排落地时——目录先提交，根在还不含这次改动的视图上提交——目录视图里的投影把目录自己的改动盖掉，更深一层目录已折进去的改动也一起盖掉，而根视图留着。现在这两族条目按相对第一亲的改动折叠（`FoldChange`），与根织入的规则一致；合并提交与读不到父提交的条目仍落整棵树。已落盘的织入尖不迁移：增量追加照旧接在后面，重置家族后的重建按新规则来。

**已验证**：根历史零 merge（T5）；A/B 非干扰 + 路径内互斥（T8/T8b）；重启持久化含织入（T17）；RPC/log 走织入视图（T11）；多用户五轮同文件协作全通过（T10，v5 断言：subject 恰一次、线性、blob 一致）；顺序多作用域到达零重复、tip 不漂移、X 外变更不阻塞（T18，含冲突恢复后继续推送）；ResetWoven 全量重建 subject 恰一次 + tip 字节稳定（T78 ②/T88，含链式果纳）。

### 开放项（收窄后）

- **真并发同 X 分歧**：两个客户端同时改同一目录文件（同秒、各自基于旧 tip）——时间线 CAS 保证恰一者落地，但后到者内容被前者遮蔽（线性历史可见，视图取后者嫁接树）。需要 git 式内容合并或显式拒绝语义，当前按 last-writer-wins 呈现。push 时推进织入（原开放项的修复方向）对顺序流已非必需，保留为真并发场景的候选方案。
- **treeKnown/批内树集合为线性扫描**（上限 10 万提交）：热点仓库需要树→提交索引。
- 既有 v4 状态升级（/.woven 无标记）首折会全量重织：早期阶段直接重建库。


## 14. 项目层级（父子项目，2026-11-15）

仓库注册表带**组织性**层级链接：`repos.parent`（父仓库名，空 = 根）。它只是注册表元数据——仓库名仍是单段、clone URL 与 refname 不受树影响（与 GitLab 的命名空间路径模型刻意不同：banyan 的层级是视图组织，不是名字空间）。

- **创建**：`POST /api/v1/repos` 带可选 `parent`（write-rank 门）；link 失败（父不存在/超深）回滚建仓——创建要么全有要么全无。自引用前置拒绝。
- **改挂**：`GET/PUT /api/v1/repos/<repo>/parent`（admin 门，与其余仓库管理行一致）；PUT body `{parent}`，空串摘根。
- **校验**（存储层拥有，`ValidateReparent`）：父必须存在；不得自引用；不得挂到自己后代（环）；链深 ≤ `MaxRepoDepth`=16。SQL 实现里祖先链读持有行锁——两个反向 link 竞态以死锁告败而非提交出环。错误映射 INVALID_ARG（400）。
- **结构不变量**：rename 时子项目跟随（链接按名键控、同事务改写）；delete 时孤儿子项目**上提一级**挂到被删者的父（目录语义，树保持连通、不产生指向消失名字的根）。父缺失的行按根渲染（缓存陈旧防御，web/CLI 同规）。
- **表面**：web 仓库页渲染可折叠树 + 建仓父选择器（全路径标签）；仓库首页带祖先面包屑与 sub-projects 区（直达子项目 + 内嵌建子项目表单，createRepos 档位门控——gitlab 档不显示）；`banyan repo ls` 输出缩进树。层级对 git 面（fetch/push/子树规则）零影响。

## 15. 仓库分组（groups，2026-11-21）

层级链接（§14）把项目挂进项目树；**组**补上另一维：不占名字的纯容器。组只是仓库列表的文件夹——不持代码、不改仓库物理名与 `/api/v1/repos/<name>` 寻址（与 §14 同一条纪律：组织元数据永不进名字空间）。它自己不带权限语义，但成员账本（§16）落地后，打了标签的仓库继承它的成员表——删组、改组员表都会改变那些仓库谁能进。

- **数据**：meta 面两张表——`repo_groups(name, description, created_by, created_at)` 与 `repo_group_labels(repo, group_name)`（一仓至多一个标签；表名列名全部拼全——`GROUPS` 是 MySQL 8+ 保留字、`GROUP` 历来如此）。自然键、无自增，三方言同构；GroupStore 走 MergeRequestStore 先例（不在 MetaStore 复合接口里，消费方 type-assert，remote-meta 网关零改动编译）。
- **API**：`GET/POST /api/v1/groups`（列表连带 assignments 表；创建记 created_by）；`DELETE /api/v1/groups/<name>`（删除同刻清空其 assignments 与成员表——仓库永不指向消失的组；2026-12-09 起归组的创建者或服务管理员，T209：只靠这个组治理的仓库会就此失去治理，不能是任何开发者的一个请求）；`GET/PUT /api/v1/repos/<repo>/group`（PUT body `{group}`，空串摘标签）。建组走 **write-rank**（与建仓同门）；移动标签自 2026-12-06 起是**库 owner 或服务管理员**的事（[branch-protection.md](branch-protection.md) §1）：标签决定仓库继承谁的成员，实质是一次成员写入。它仍不 join parent 所在的 admin 管理行——改挂重塑策略引擎行走的层级，贴标签永不触及。`POST /api/v1/repos` 带可选 `group`，link 失败同样回滚建仓（全有或全无）。重复建组答 409 CONFLICT_GROUP；坏名/未知组按 INVALID_ARG/NOT_FOUND。
- **防御性读取**：客户端把指向已删组的陈旧标签按未分组渲染（服务端已清，陈旧缓存未必知道——partitionByGroup 纯函数钉死，vitest）。
- **表面**：web 仓库列表组先渲染为文件夹（可折叠、计数、描述），组内各自渲染 §14 层级树；建仓表单（/new 页）带组选择；仓库设置页带组标签区。`groups` 档位进 /api/mode（standalone 有、gitlab 档无）。
- **删除仓库**：repo_groups 行可能悬空（DeleteRepo 不在 GroupStore 域）——不可见且无害，下次贴标签覆盖。

**二级路径（2026-11-21 晚增补）**：控制台把有组仓库的页面地址升为 `/r/<group>/<project>`（GitHub 形）——project 段即物理名，API 与 git wire 寻址不变；无组仓库保留一级 `/r/<name>` 旧形（react-router 静态段优先级天然消歧，两种形态并存）。创建侧组为必选（新仓生于 `/<group>/<name>`）；既有仓库经设置页贴组即获新地址。`repos.description`（0009 列）是纯展示一行文，列表按列宽截断；`updatedAt` 不落库——ListRepos 活算默认分支头提交的 committer 时间（best-effort，空仓/解不出答 0）。

## 16. 成员与权限继承（members，2026-11-21）

组（§15）自此携带权限语义：**成员账本**。两级三档——组员表（组内所有打标签仓库**继承**的授权）与仓库直接成员表（只能**高于**继承的追加授权）。

- **rank 三档**：`viewer`（读，fetch 面）< `developer`（读写，push 面）< `owner`。部署管理员（策略层 admin）凌驾一切——他们拥有编辑这些表的管理面，把自己锁在外面会瘫掉管理面。
- **数据**：meta 面两张表——`repo_group_members(group_name, username, rank, added_by, added_at)` 与 `repo_members(repo, username, ...)`（0010 迁移；列名 username——`USER` 在 PostgreSQL 是保留字，tokens 表的 owner 列同一次规避）。复合主键即查询路径，无额外索引（小表惯例）。MemberStore 照 GroupStore/MergeRequestStore 先例：独立接口、消费方 type-assert。
- **继承解析**：仓库有效成员 = 直接表 ∪ 组员表（继承行带 `viaGroup` 标记，UI 显示"继承自 <组>"）；有效 rank = max(直接, 继承)。**守卫**：仓库直接授权必须**严格高于**该用户自组继承的 rank——等于冗余、低于是静默收窄，双双 400（ErrMemberRank→INVALID_ARG）；无继承时任意档可加。移除直接成员即回落继承 rank；删组同刻清组员与继承授权（assignments 先例），直接授权存活。
- **受管判定**：仓库有任一直接成员行、或其组的组员表非空 = **受管**；受管仓库只放行成员（viewer 起可 fetch、developer 起可 push）与部署 admin。未受管仓库行为与从前完全一致（SubtreeRulePolicy 哲学：从不管理成员的部署零变化）。账本查询出错 fail-closed。
- **执行链**：`auth.MemberPolicy`（SubtreeRulePolicy 同缝装饰器）包住策略栈最外层——先过成员门，再走内层规则（scope 上限、保护分支、个人分支空间全部照常叠加）。banyand 的 static 与 SSO 分支装配；console-fronted（upstream 快照）分支不包——该拓扑的策略由 console 快照同步。
- **列表问法**（2026-12-10，T214）：一张清单要问「这个人能 fetch 这几个仓里的哪些」时不逐仓问。`auth.FetchAll`（`CanFetchAll`）由装饰器栈逐层转发（AdminChecker 的做法），成员账本走可选的 `meta.MemberRankBatch.MemberRanks`——三条例句：这些仓的直接行、它们的组标签、相关组的组员行，按 `sqlChunk` 分块；没有批量读的存储回落到逐仓问，答案相同。仓库列表、工作区级合并请求列表、组 assignments 表用它。
- **API**：`GET/PUT /api/v1/groups/<name>/members`（PUT body `{user, rank}`，rank 空串=移除）与 `GET/PUT /api/v1/repos/<repo>/members`（GET 答有效视图 `members`+继承标记与直接表 `direct` 双数组）。读要在仓里有份——取得到、是库 owner、或是管理员（2026-12-10 起，[authorization](../gateway/authorization.md) §2c，T213；此前任何认证成员都读得到）。写门槛自 2026-12-06 起收紧（[branch-protection.md](branch-protection.md) §1，T162）：仓库成员表与仓库的组标签归**库 owner 或服务管理员**，组员表归**组的创建者或服务管理员**；没有 owner 的仓、没有创建者的组只有服务管理员能动。门槛靠策略栈的两个可选问题作答（`auth.OwnerChecker`，AdminChecker 先例），令牌域上限在前。答得出管理员、答不出 owner 的策略下只有管理员能写仓库成员表；答得出 owner、答不出管理员的策略下只有 owner 能动（集群网关的 RemotePolicy 自 2026-12-09 起两个问题都答得上，T212——此前它不设此门、认证即可写；两个都答不出的策略下谁也过不了）。
- **表面**：组详情页 `/groups/<name>`（成员表+添加表单+组内仓库列表，组列表行与仓库面包屑组段均链入）；仓库成员页 `/r/<repo>/members`（一级导航——有效表：继承行带标记不可移除、直接行可移除；添加表单的提权校验由服务端执行、错误即显）。

## 17. 用户 SSH 密钥（ssh_keys，2026-11-21）

git-over-SSH 传输（docs/gateway/git-compat.md §7b）的公钥自此有第二来源：
元数据面一张 **用户密钥表**——控制台 Settings → SSH Keys 自助增删，与
demo 策略 `auth.keys` 的配置钥匙共存（docs/gateway/authorization.md §7a）。

- **数据**：`ssh_keys(fingerprint, username, key_type, key_blob, key_comment, added_at)`（0011 迁移）。fingerprint（SHA256 指纹）为主键——**一把密钥只属一个账号**，第二处注册即 ErrSSHKeyExists（400）；key_blob 存 authorized_keys 行的 base64 载荷，即 SSH 握手交给 `IdentifyKey` 的线上形态。username 列名随成员表（§16）；小表惯例无额外索引。SSHKeyStore 照 MemberStore 先例：独立接口、消费方 type-assert，remote-meta 网关零改动编译。
- **识别**：`auth.KeyPolicy`（策略栈最外层装饰器）先查密钥表——命中即认证为**属主**，SSH 连接声明的用户名只是参考（hosted-git 惯例）；未命中或表出错回落内层策略，配置钥匙照常工作。删除按 (username, fingerprint) 属主限定——删不掉别人的钥匙；删除后指纹即刻可被他人注册。
- **API 与门**：`GET /api/v1/auth/ssh-keys`（自己的，新者在前）、`POST {key}`（恰好一行 authorized_keys，服务端解析指纹化）、`DELETE ?fingerprint=`（查询参数——指纹是 base64 载荷可能含 `/`）。添加走 write-rank 门：SSH 密钥是**无 scope** 凭证，read PAT 不得铸造全权钥匙。密钥材料永不回显，指纹即名。

## 18. 账号表（users，2026-11-21）

服务端管理的账号与 bcrypt 密码哈希（docs/gateway/authorization.md §2a）：
控制台的密码自助、banyand 的首启引导、demo 种子的账号底座。

- **数据**：`users(username, password_hash, is_admin, must_change_password, created_at)`（0012 迁移 + 0013 加列）。is_admin 与 must_change_password 走 INTEGER+int 行字段（PG 布尔坑，tokens 表 revoked 同款）；password_hash 存 bcrypt（x/crypto，加密归 auth 包，store 只见 opaque 串）。UserStore 照 MemberStore 先例：独立接口 type-assert、无删除路径——写者只有引导、自助改密与管理员重置，不做用户管理面。upsert by name：改密是原地重写，admin 旗标随行；must_change_password 由管理员重置起立（随机密码须在下一次登录换成自选的，PAT/SSH-key 铸造面在此之前 403），自助改密付清。
- **识别次序**：表先答、配置表兜底；表内名字配错密码即匿名（不落到同名配置条目）；已验凭证对 60s TTL 缓存（bcrypt ~100ms，web 层每代理调用重发 Basic 头），改密经 CredentialInvalidator 链立即清缓存。
- **首启**：生产（无配置用户）建 admin + 随机密码只在终端打印一次；`demo: true` 由 internal/demoseed 种 admin/alice/bob（密码 demo）与整套演示世界（§16 组成员、§13 目录时间线两条、merge request 三态、merge-request-only 规则），README 即引导文档，幂等。
- **名字规则**：`ValidUserName`——非空、无空白、至多 64 字节；谁来写都过这一条（引导、自助、登录建号）。登录时由人自选的名字是它的子集（小写字母、数字、点、下划线、短横线、无连续点，docs/gateway/authorization.md §8g），所以登录不会提出元数据面会拒的名字；配置文件与控制台的账号系统各有自己的规则，不在此列。

## 19. 外部身份（identities，2027-01-02）

飞书这类身份提供方的登录不把对方的令牌交给网关（用户令牌两小时即失效，且很长），而是把"提供方里的人"绑定到 banyan 账号，再由网关签发自己的会话令牌。绑定点就是这张表。

- **数据**：`identities(provider, external_id, username, open_id, display_name, created_at, updated_at)`（0022 迁移），主键 (provider, external_id)。external_id 取提供方对"人"的稳定标识（飞书为 union_id：同一个人在该开发者名下所有应用同一个值）；open_id 是应用内的寻址标识——消息发给它，卡片回调带回来的也是它，所以两处都存。企业微信两列是同一个值：userid 既是企业内对人的稳定标识，也是应用消息的收件地址（都折成小写）。display_name 是上次登录时提供方给的名字。索引 `idx_identities_user(username)`（个人设置页列绑定）、`idx_identities_open(provider, open_id)`（回调寻址）、唯一索引 `idx_identities_account(provider, username)`（一个账号在一个 provider 上只有一条绑定）。
- **读写**：`IdentityStore`，照 UserStore 先例独立接口、消费方 type-assert。Put 是 upsert：再次登录把绑定挪到本次登录的账号与地址，created_at 不动；open_id 变更后旧地址即无人认领（`IdentityByOpenID` 答 ErrIdentityUnknown），空地址对任何查询都不命中。删除幂等，按 (provider, external_id)。绑定本身是插入不是 upsert：`CreateIdentity` 要求两端都是新的——人未绑、账号未持有同 provider 的身份——否则 `ErrIdentityTaken`；`CreateBoundUser` 把建号与第一次绑定写成一次，撞名答 `ErrUserExists`、绑定被占答 `ErrIdentityTaken`，一个失败不留下另一个。唯一索引是这条规则在并发下的保证：两个请求同时过了服务层的检查（票据是无状态的，两个标签页各用一个），表只收一个。
- **不存什么**：提供方的 access_token、refresh_token 一律不落库——换 code、取用户信息都在一次请求内完成，会话用的是网关签的 banyan 令牌。账号是否存在由 users 表说话，这张表只记绑定。

建号走 §18 账号表的另一道门 `CreateUser`（2027-01-02，docs/gateway/authorization.md §8g）：insert-only，撞名答 `ErrUserExists`。`PutUser` 是 upsert——引导与改密要它原地重写；建号不能用它，两个同时挑了同一个名字的人会落到同一行，所以建号只走 insert-only 的门，撞名的后来者换下一个候选。登录建号时这一步与第一次绑定是同一次写（`CreateBoundUser`），撞名的后来者同样换下一个候选。

## 20. 通知发件箱（notify_outbox，2027-01-02）

合并请求的事件在请求里发生，消息要发给飞书或企业微信——两次调用之间不能让请求等。处理器改完状态后把"告诉谁、说什么"写进发件箱，同进程的 worker 取走投递。

- **数据**：`notify_outbox(id, event, repo, iid, sink, receive_id, msg_type, payload, attempts, next_attempt, created_at, sent_at, status, last_error)`（0023 迁移）。id 是调用方给的随机串，兼作发送侧的去重键（飞书的 uuid 去重一小时，企业微信的 task_id 重复检查 30 分钟）；repo 让行跟着仓库改名与删除走（repoKeyedTables）；payload 是投递形态的消息（卡片的 JSON 串），入队时渲染定稿——之后改模板不会改写已在队列里的消息。索引 `idx_notify_outbox_due(status, next_attempt)` 是 worker 扫到期行的路。
- **状态**：pending（等下一次尝试）→ sent（送达）/ dead（提供方永久拒绝，或入队满一天仍在瞬态失败上打转）。attempts 每试一次加一——sink 没应答而没试的结算不加；next_attempt 是下一次到期的 unix 秒，0 即立刻；sent_at 在终态时记下结束时刻。last_error 截到 512 字节——不拆开一个字符，杂字节不落库，否则 MySQL/PostgreSQL 会拒掉那次结算、行永远结不了账。dead 不是终局：原因修好后管理员把它放回队列，那一行立刻到期、attempts 清零、created_at 改成重排时刻——worker 给一行的那一天从头算。
- **读写**：`OutboxStore`——PutOutbox 入队（清掉调用方副本里的旧账，一律 pending）、DueOutbox 按到期时间取一页、FinishOutbox 结算一次尝试（行已不在答 ErrOutboxUnknown）、PurgeOutbox 清掉截止时刻之前的终态行（worker 每小时清一次七天前的，首轮即清）、RecentOutbox 任何状态都列、新到旧、有界（`GET /api/v1/notify`，管理员）、RequeueOutbox 把 dead 行放回 pending——点名的一批，或不点名即全部（`POST /api/v1/notify/requeue`，管理员；只动 dead 行，答回去的行数）。没有租约：一个部署只有一个 worker。
