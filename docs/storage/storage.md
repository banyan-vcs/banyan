# 分布式 pack 存储

## 设计约束（用户原话锚定）

> 采用 **packfile + idx 存储，而非松散对象**。packfile 采用**分布式存储方案**，并能通过 **idx 索引实现分布式检索、打包**。

三条硬约束：

1. 服务端不产生松散对象——push 进来的 pack 本身就是存储单元；
2. pack 分布式放置于多存储节点；
3. idx 是跨节点定位对象、以及后台重打包的基础。

## 1. 分片模型

### 1.1 pack 即不可变分片

```
Shard ::= {
  pack_oid   OID        // pack 内容哈希（pack trailer checksum），全局唯一
  bytes      []byte     // 标准 git packfile（v2）
  idx        IdxV2      // 标准 git idx v2：oid → (pack 内 offset)
  origin     enum { push, projection, repack }   // 来源
  repo       RepoID
}
```

- **不可变**：pack 写入后永不修改（repack 产生新 pack，旧 pack 延迟 GC）。
- **来源三类**：
  - `push`：receive-pack 收到的客户端 pack，解包校验后**原样入库**（不解散成松散对象——这正是与 git 服务端的根本差异）；
  - `projection`：虚拟子树仓库的投影对象在线合成出的 pack；
  - `repack`：后台碎片合并 + delta 化产物。

### 1.2 放置：rendezvous hashing

现行放置与副本的规则见 [distribution.md](distribution.md) §1、§2：从健康节点
里随机取 R 个，登记即事实（[ha.md](ha.md) §3）。

标题里的 rendezvous hashing 是骨架期的方案，已被随机放置取代。它的长处是
节点增减时少搬数据；pack 不可变、按块登记之后，读路径不再依赖放置函数，
这个长处用不上。

### 1.3 双 idx 体系

| 层 | 内容 | 位置 |
|---|---|---|
| **pack 局部 idx** | oid → pack 内 offset，git idx v2 格式（兼容 git 工具链） | 随 pack 存于分片节点 |
| **全局对象索引** | oid → (pack_oid, node_id[, offset]) | 中心元数据服务 |
| **内存派生索引** | CommitGraph（oid→tree/parents/when）+ TreeMemo（oid→解析条目） | ObjectService，push 时构建（`internal/storage/index.go`） |

**实现状态（2026-10-17，M1 已落地）**：

- 磁盘层：push pack 原样落盘为 `pack-<oid>.pack` + `pack-<oid>.idx`（idx v2，真实 offset 与 crc32，均来自 Parser Observer 回调——按位配对在 delta pack 上会错位，P1-1 单对象解压时被击落）；
- 内存层：CommitGraph/TreeMemo 在 IngestPack 时零额外 IO 构建；闭包计算与投影遍历全部走索引——**28,649 对象的闭包 88ms**（此前为逐对象解码的主导开销）；
- **热路径整 pack 直传**（原 M3 项提前实现）：闭包恰等于某已存 pack 的对象集时直接流式回传 pack 字节（`ExactPackHit`），跳过重哈希+重压缩——根仓库 clone 的 serve 阶段从 2.77s 降到 **24ms**，端到端 4.4s → 1.7s。

- 全局索引是"分布式检索"的入口：任何 banyand 进程拿到 wants 后，一次批量查询即得到每个对象所在 pack 与节点。
- offset 冗余存于全局索引是 M2 优化（省一次 idx 往返）；M1 可只存 (pack_oid, node_id)，读时用 pack idx 解析 offset。
- **删除是元数据层的**：repack 后旧 pack 的对象条目被新 pack 条目替换（版本化批量事务），旧 pack 等引用计数归零后物理删除。

## 2. 元数据服务（MetaStore）

中心元数据是唯一串行点，承载：

```
MetaStore
├── Repos            仓库注册表
├── PackRegistry     pack_oid → {nodes, size, idx 摘要, origin, 状态}
├── ObjectIndex      oid → (pack_oid, node_id)         ← 全局对象索引
├── Timelines        (repo, anchor, name) → {head OID, base marker, 版本}
├── WAL              每 repo 一条线性化日志（append-only）
└── RepackPlan       后台重打包任务队列
```

- **线性化保证**：每 repo 的 WAL 由单写者顺序消费（M1：进程内互斥锁 + 内存态；M2：独立元数据服务，DB 事务；生产选型见 §6）。对象 CAS 写入不进 WAL（幂等），只有 head 前进与索引提交进 WAL。
- **head CAS**：`UPDATE timelines SET head=:new WHERE repo=:r AND anchor=:a AND name=:n AND head=:expected`——乐观锁，失败即非 fast-forward。
- **接口即抽象**：Go 接口 `storage.MetaStore`，M1 内存实现 / M2 落地实现可替换，上层（model/gitwire）不感知。

### 2.1 接口分权（M2 落地，2026-10-18）

`MetaStore` 拆为四个角色接口的组合——每块数据形态与访问模式不同，未来可按块更换后端而 gitwire 不感知：

```go
type RepoRegistry   interface { CreateRepo, GetRepo }                  // repo registry
type PackRegistry   interface { PutPack, GetPack, ListPacks }          // central packs: pack → replica nodes
type ObjectIndex    interface { LocateObjects }                        // object lookup: oid → (pack, node[, offset])
type TimelineStore  interface { Timeline, CASHead, EnsureTimeline, ListTimelines }  // branch ref-map
type MetaStore      interface { 上述全部 }                              // composite (consumers keep the whole)
```

- **分支 ref-map**：`(repo, anchor, name)` 即 ref 的唯一键——根 anchor 下 name=分支；子树 anchor 下 = 目录时间线。`ListTimelines(repo, anchor)` 服务广告（每次 clone/fetch 都要），是唯一范围扫描。
- **中央 pack**：`PutPack` 幂等注册（pack 不可变 ⇒ INSERT-ONLY）；`GetPack/ListPacks` 服务跨节点取包与 repack 枚举。
- **对象检索**：`LocateObjects` 批量点查（wants → pack 集）。**offset 列冗余**（省一次 idx 往返）为 schema 预留、M3 填充。

### 2.2 关系型 vs KV：M2 落地选型

按数据人口与访问模式逐表分析（选型的第一性依据）：

| 表 | 行数（大仓目标） | 可变性 | 主要访问 |
|---|---|---|---|
| repos | 10^0–2 | 极少 | 点查 |
| timelines（ref-map） | 10^1–4 / repo | **CAS 头更新（热）** | 点查 + **前缀枚举（广告）** |
| packs | 10^2–5 / repo | insert-only | 点查 + 枚举 |
| objects（对象索引） | 10^6–9+ | **insert-only，永不变**（pack CAS ⇒ 映射不可变） | 批量点查 |

- **CAS（RMW 线性化）**：ref-map 头推进是读-比-写，天然要事务。关系库一行 `BEGIN IMMEDIATE … UPDATE … WHERE head=:expected` 即得；KV 需单键事务或客户端 CAS 循环拼装，各库方言不一。
- **枚举/范围扫描**：广告路径 `ListTimelines(repo, anchor)` 是前缀扫描——关系库 `WHERE repo=? AND anchor=?` 直达；KV 要靠键编码（repo+anchor 作前缀）自建，且失去运维期 ad-hoc 查询能力（排障成本）。
- **规模压力只有一张表**：objects 的"insert-only + 纯点查"正是 LSM/KV 的教科书负载；B-tree 关系库在 10^9 行量级写放大 ~3–5×。但 M2 单机区间（≤10^8）SQLite 批量插入 + `WITHOUT ROWID` 聚簇主键完全胜任，且该表已隔离为 `ObjectIndex` 独立接口——亿级以上时**单独**毕业到 KV/LSM（Pebble/RocksDB 类），控制面（ref-map/pack/事务）留在关系库。
- **运维形态**：SQLite = 单文件 + WAL + 复制即备份，与"单写者元数据"（§2 线性化设计）一一对应；MySQL/PG 是多进程同型（§6 生产路径不变）。

**结论：M2 选关系型（SQLite 起步，MySQL/PG 平滑接替）；KV 不作整体首选**——其优势区（亿级 insert-only 点查）目前仅 objects 一张表，且已通过接口隔离预留迁移路径；把 ref-map 的 CAS 与枚举塞进 KV 是用短板换长板。

### 2.3 SQL 后端实现要点（SQLite 单机 / MySQL、PostgreSQL 集群）

- 驱动 `github.com/glebarez/go-sqlite`（modernc 引擎 fork，纯 Go、无 cgo——OS 无关，见 AGENTS.md；单一驱动注册，与 GORM 的 glebarez/sqlite 同源）。
- 数据访问层（2026-11-15 起 GORM）：所有数据操作走 `internal/meta/gormstore.go`——GORM 以 Conn 挂载在**同一个连接池**上（DSN 的 PRAGMA 与 `_txlock=immediate` 对两层同时生效）；方言分歧收进 OnConflict 子句（INSERT IGNORE / ON DUPLICATE KEY / ON CONFLICT 由 GORM 按方言渲染）、TranslateError（唯一冲突统一 `gorm.ErrDuplicatedKey`）与 clause.Locking（MVCC 的 SELECT...FOR UPDATE）。**schema 仍显式**：AutoMigrate 表达不了 WITHOUT ROWID 与 InnoDB VARCHAR 字宽限制，DDL 继续由 applySchema/migrateColumn 直管；布尔列一律以 int 建模（PG 的 INTEGER 列不接受 bool 字面量）。同一挂载纪律经导出的 `meta.GormOpen` 复用到 web 层与 console（web_sessions/web_imports 等与产品库 users/nodes/members 全部行模型化，自制 rebind/placeholders 退役）——全仓数据操作仅剩 GORM，raw 仅存 schema 管理。两个已登记的命名坑：模型字段 `OID` 蛇形化为 `o_id`（非 `oid`）、复用 gorm 链会累积 Where 条件——显式列标签 + 每语句起新链。
- **GORM 隐式约定纪律**（对照 bytebase 的"约定外置成文档+测试"模式，2026-11-15 起）：①**模型↔schema 一致性由测试钉死**——三店各有 TestRowModelsMatchSchema（ddl.AssertModelColumns）：每个行模型字段经命名策略解析出的列名必须存在于真实表，缩写字段（OID/ID/URL…）错位在此失败而非查询期；②**CreatedAt 是魔法名**——GORM 对零值的 CreatedAt（int/unix）自动填创建时间；行模型必须总是显式赋值（现状即如此），禁止依赖自动填充（它会掩盖忘赋值 bug）；③**禁止 gorm.DeletedAt**——引入即全局改写全部查询（soft delete），banyan 无此语义；④**错误词汇双轨是已知税**——Take/First 返回 gorm.ErrRecordNotFound、Raw+Row().Scan 返回 sql.ErrNoRows，新代码按调用形态就近选择、不要混判。
- 方言层（2026-10-27，HA-2，GORM 迁移后仅存 schema 面）：DDL 类型与索引长度/占位符 rebind（?→$N，迁移语句用）/hasColumn 探测；CAS 在 MVCC 后端为 SELECT...FOR UPDATE + 插入竞态按 PK 冲突归 ErrNonFastForward（SQLite 靠 DSN `_txlock=immediate` 使每个事务 BEGIN 即持写锁）；conformance 矩阵四后端同一套（env 门控 BANYAN_TEST_{MYSQL,POSTGRES}_DSN）——GORM 迁移即以它为等价性门禁。
- PRAGMA：`journal_mode=WAL`、`synchronous=NORMAL`、`busy_timeout=5000`。
- `objects` 表 `WITHOUT ROWID`（主键聚簇，点查即索引扫描）；插入按 500 行/事务分块。
- CAS：`BEGIN IMMEDIATE` 内 SELECT-比-UPDATE/DELETE，失败回滚映射 `ErrNonFastForward`（与 git push 语义一致，docs/design/data-model.md §4.3）。
- 幂等：packs/objects 一律 `INSERT OR IGNORE`（首写者胜；pack 不可变 ⇒ 无冲突语义）。

### 2.4 DDL 初始化与增量迁移（2026-11-15，internal/ddl）

三个 SQL 店（meta / web 层 / console）共用有序迁移 runner：**步进表 + 账本**（店各自命名——meta_migrations / web_migrations / console_migrations，web 层与 gateway 共用 sqlite 文件也不撞表）。四条契约：

- **步进可重放**：IF NOT EXISTS 建表、hasColumn 守卫的 ALTER、存在性探针守卫的索引（MySQL 无 CREATE INDEX IF NOT EXISTS）。老库重放历史步全 no-op 后追平新尾巴——不需要 baseline 戳记；失败步不入账、下次 boot 重试，重放安全性就是恢复契约。
- **步进只增不改**：历史步（storage_id 回填、force_push、fence.done、repos.parent）原样保留，新增能力=追加步。**双轨（LATEST.sql 姿态，bytebase 借鉴）**：fresh 环境（哨兵表缺失且无账本）由 Baseline 快照一次性建全量（表+索引）并给全史盖章——零历史重放；legacy 环境（哨兵在、账本无）保持重放路径——快照的 IF NOT EXISTS 改不了旧形状，两条轨共享步闭包并由 TestBaselineEqualsIncremental 钉死等价（加步不并入快照，该测试先红）。
- **事务边界**：sqlite/pg 的 DDL 可回滚（步进包在事务里）；MySQL DDL 自动提交，步中失败可能留半步——靠重放而非事务恢复。并发 boot 良性收敛：步重放 + 账本插入 ignore-duplicate。
- **当前步表**：meta 0001 表集 / 0002–0005 历史列 / 0006 索引；web 0001 web_ 表 / 0002 imports 索引；console 0001 产品库（schemaV1 原样）。

**索引是查询驱动的**（三级走查：热路径全部被主键前缀覆盖——objects(repo,oid) 服务 LocateObjects 的 IN 探测、pack_nodes/timelines/hooks 的 (repo,…) 复合主键即查询前缀；缺口补三枚）：

| 索引 | 服务的查询 |
|---|---|
| objects(repo, pack_oid)（既有） | DropPack/PackObjects 的 pack 侧删除与枚举 |
| repo_pools(pool) | DeletePoolRecords 与 DeleteRepo 的 pool 侧删除（原全表扫） |
| tokens(owner, created_at) | ListTokens(user) 过滤 + 排序 |
| web_imports(initiator, started_at) | ListImports 过滤 + 逆序 |

**刻意不索引**（表有界、扫不涨）：rename_fence（admin 节奏、常驻行个位数；dst 侧删除走小扫）、web_sessions/web_oauth_states/web_cli_grants 的过期清扫（登录在飞规模，boot/惰性扫一次）；console 既有四枚（idx_tokens_user、idx_nodes_identity 唯一、idx_nodes_parent、idx_members_user）已覆盖其全部查询面。升级语义见 T：legacy 形状（无 storage_id 的 repos、无 done 的 fence）重放路径有测试钉住（TestLegacyShapeUpgradesOnOpen）。

## 3. 读路径（服务一次 fetch，2026-10-25 起窗口化）

```
wants = 客户端协商所得对象集合
  ⓪ clone 形态快路径（无 haves/depth/filter/shallow）：
       枚举闭包——只收集 OID，类型导向遍历（commit/tree 走元数据
       索引；tree entry 按 mode 分类：目录→子树、160000→外部仓提交
       （本仓不持有，跳过）、其余→blob 叶，**blob 字节永不触碰**；
       want tip 用零 IO 类型探针（synth 表 + commit/tree 索引），
       未命中才一次 Raw（annotated tag 剥皮））
       → ExactPackHit：对象集 == 某存储 pack 的对象集时
         该 pack 流式直传（节点盘 → 网络 → 响应，256KiB 窗口；
         网关磁盘缓存命中则盘 → 响应，未命中边流边写穿缓存）
       ——闭包（对象字节驻留）完全跳过
  ⓪' 多 pack clone 形态（精确命中 miss，docs/storage/storage.md §3a 流式编码）：
       响应缓存前置（同 wants 重复克隆免走查——旧路径命中缓存
       仍要付全量 closure 计算）→ 类型化枚举（⓪ 同款）→
       Placements 按 pack 分组（组内/组间排序定序，合成对象居首）
       → StreamEncodePack 逐条目写（边哈希边 zlib，delta-free），
       对象经读取梯子逐个窗口读——除当前对象外零驻留；
       pack 组总字节 < 32MiB 的小仓回退 ⑤（保响应缓存收益）
  ⓪'' deepen 形态（depth>0 或携带 shallow：shallow clone / deepen /
       unshallow，2026-10-27）：同一流式 rung，枚举带上深度边界
       （shallowCut 裁剪：边界提交含其树、父链止步）、客户端嫁接点
       （穿透排除提交继续走）与 have 排除（haveClosure，与 ⑤ ladder
       集合等价、单测钉死）；浅化段是协议层、早已上线（v1
       writeShallowSection / v2 shallow-info），rung 只产 pack。
  ① 快路径未命中 → 全局索引批量定位：oid → (pack_oid, node_id)
  ② 本地 pack cache（LRU，按 pack_oid 键）命中检查
  ③ 未命中的对象：单对象区间读取（idx 偏移 + 文件窗口解压，
     O(对象) 内存；delta 链递归同样窗口化）
  ④ 整包拉取 + 解码 memoize 仅接管 ≤32MiB 的 pack
     （PackSize 探测：网关缓存索引 / 节点 HEAD；大小不可变故缓存）
     ——大包永不整包驻留网关内存；单对象读的"8 次翻转整包"
     仅集群线（PrefersWholePack：每次单对象读是 RPC），本地后端
     永不翻转（抽取即文件读；T50 复盘，见 docs/web/console.md §7）
  ⑤ 在线合成响应 pack（含响应缓存 / thin；走 closure，小仓主路径）
  ⑥ side-band 流式回写
```

缓存三层同构：同一套「定位 → 拉取 → 编码」逻辑运行在 banyand 进程内 cache、独立的 cache 层、存储节点上——pack 不可变 ⇒ 缓存键即 pack_oid ⇒ 无失效问题。

### 3.1 全链路内存预算（T46 钉住）

小内存可用性是设计约束而非副产物：`integration/memory_chain_test.go`
以 64MiB 软内存限制（GOMEMLIMIT 语义）+ 堆峰值采样，验证 150MiB
不可压缩仓库经 git → 网关 → 3 存储节点的 push/clone（v2+v0）全链路：

| 方向 | 修复前峰值 | 现峰值 |
|---|---|---|
| push（150MiB 包 ×3 副本） | 783 MiB | **13.5 MiB** |
| clone v2 | 611 MiB | **12.4 MiB**（11.3s → 2.4s） |
| clone v0 | 512 MiB | **9.9 MiB** |

修复前的三层整包驻留：节点 PUT `io.ReadAll`（×3 副本并发）、
节点 GET 整包读出 + 单对象提取整包 ReadFile（每次对象读都整包！
alloc profile 占 93.8%）、网关 `GetPack` 整包拉取 + closure 全图驻留。
窗口化后各环节内存 ∝ 窗口（64KiB~256KiB）+ 对象数元数据，与包大小无关。

### 3a. 多 pack clone 形态流式编码（2026-10-27，T55）——"进得去、出不来"关闭

分批流式导入（§4）天然产多 pack 大仓，其完整 clone 的闭包不等于任何
单 pack——精确命中必 miss，旧路径落进 closure() 的 O(闭包) 对象图
（72MiB 仓在 64MiB 软限制下不可能完成）。三段流水线修复（§3 ⓪'）：
**类型化枚举**（OID+类型，元数据索引，零对象字节）→ **按 pack 分组**
（Placements 批量定位；组内组间排序定序输出，合成对象居首——集群线
上 LRU 连续性防解码缓存抖动，本地线上即页缓存友好）→ **逐条目流式
写出**（StreamEncodePack：pack 头带对象数故先枚举后写体；边哈希边
zlib；delta-free——用 wire 尺寸换内存纪律，增量收益归 thin/在线
delta 路径）。响应缓存前置：同 wants 重复克隆连枚举都免（旧路径
命中缓存仍付全量 closure 计算）。实测 T55：**72MiB / 3 pack 完整
clone 在 64MiB 软限制下完成，峰值堆 12.3MiB**（0.17×仓）。

仍为 O(闭包/段) 的已知路径（开放项，2026-10-27 再收窄）：**带 haves
的增量 fetch** 走 closure 阶梯（结果集 = 增量、通常天然有界；极端
形态——客户端无公共提交——等价全量 clone 且不受预算闸门保护，闸门
只认 clone 形态）。deepen/unshallow 已流式化（⓪''，T58：54MiB 三
pack 仓 unshallow 峰值 12.2MiB）。已窗口化的配套路径（2026-10-25
二轮审查）：reconciler 副本修复（源流式校验 + 目标各自流式拉取，
节点落地二次校验）、repack 合并（组输入字节上限 256MiB + spool
编码 + 流式入册，不再双重解码）、decoded-pack memoize（总量 LRU
上限 256MiB，单包 32MiB 闸门之上再封顶）、repack 丢弃路径的存储键
修正（hashed 寻址下旧分片此前删不到）。

## 4. 写路径（服务一次 push，2026-10-25 起流式化）

```
receive-pack 收到 (ref 命令行, pack 流)
  ① spool：请求体流式落盘临时文件（64KiB 窗口），滑动窗口哈希
     边流边校验 pack trailer——内存与 pack 大小无关
  ② 包的身份：读 spool 文件的头尾（2026-12-26，T237）——头部的对象数
     说它是不是空包，尾部的校验和就是它的 OID。网关不扫包
     包超过切块阈值（默认 2 GiB）时先切开（T240）：在 spool 上切成
     自包含的块，一块走一遍下面的 ④，登记时各块记下来源包与次序
     （docs/storage/distribution.md §4.2）；切不了的包整包走 ④
  ③ 校验：head 对象存在性（全局索引）、锚点合法性
  ④ pack 流式写入分片：每副本独立打开 spool 文件（io.Copy，
     不解算不驻内存；随机 R 副本）；节点侧同样窗口化——
     PUT 请求体直接流式落盘（临时文件 + 滑动窗口哈希校验 trailer
     + OID 同一性 + Content-Length 核对，原子 rename）   ← 不解散！
     落地之后节点用盘上的字节建自己的 idx（解 delta、算对象哈希、
     收集偏移与 crc，R 份并行），应答带回一份，网关照它登记对象
     位置。节点是建 idx 之前的版本时，网关照旧扫一遍 spool、自己写
     idx 再送过去（docs/storage/distribution.md §4.1）
     落地后暂存（docs/storage/distribution.md §5）：登记持有者与
     对象位置（仓库已定位的对象不动），不登记 pack 行——策略门与
     钩子读得到新对象，repack、补副本、裁剪看不见它
  ⑤ 元数据事务（WAL 单写者）：
       Timelines head CAS 前进
     暂存的包在首个引用落地之前转正：补 pack 行，对象行里指向暂存
     包的转过来，指向已有 pack 的不动。策略门拒绝、或没有一个引用
     落地，就收回：删登记、删文件
  ⑥ commit/tree 索引惰性回填：首次读取时从 idx 偏移按需解压
     （CommitInfo/TreeEntries 的 miss→解包→回填路径）；
     整包解码缓存不预热——大仓导入的常驻内存 ∝ 对象数元数据
  ⑦ report-status 回写客户端，spool 删除
```

空 pack（0 对象）是合法 wire 形态（客户端推服务端已有对象）——直接
跳过落库。步骤 ④⑥ 并行；串行点只有 ⑤ 的 head CAS。

**存量大仓分批导入**（`banyan import`，2026-10-27，docs/client/cli.md §3.6）：客户端
编排工具把源仓按拓扑序切成字节预算内的段逐段 push——每段走一遍上述流式
写路径，内存 ∝ 段大小；段间碎片一等公民（repack 前 ExactPackHit/流式
编码器照常服务）。断点续传=重跑从远端 tip 起算。

**删仓不与写入并行**（2026-12-27，T247）：一次 push 在引用落地之后就应答，它触发的
视图预热还在后台落合成对象的 pack。紧接着删仓，`RemoveAll` 走到一半又被写进一个
文件，Linux 上报 `directory not empty`，这次删除就失败了。本地分片存储现在每个存储
键一把读写锁（`LocalShardStore`）：写入——落 pack、落 idx、建 idx、删 pack、清 tmp——
持读锁，删仓与改名持写锁，目录只在两次写入之间被整个拿走。删除之后才开始的写入会把
目录建回来，这些字节没有登记，由 sweep 回收（docs/storage/ha.md §8.7）。

## 5. 后台 repack（几何打包，2026-10-25 起）

push pack 通常小而碎（一次 push 一个 pack），长期累积会拖垮读路径。
repack 采用 **git 几何打包策略**（`--geometric=2`，builtin/repack.c 的
分组语义）：

```
触发：packs(repo) ≥ 阈值（默认 64）
分组：pack 按对象数升序；相邻比 p[i+1] < 2×p[i] 的连续段为一组
      （相邻比而非累计——累计判据会滚雪球吞掉大 pack）
      组输入字节超上限（默认 256MiB）再拆——等尺寸大包不会组团
      突破合并内存预算（对象数判据对字节不设防）
合并：仅组内 >1 的组——每组合成一个 delta pack；编码直写 spool 文件
      + 流式入册（无整包输出缓冲、无二次解码）；单元素组不动——
      大 pack 永不重打，合并成本 ∝ 碎片段而非仓库
协议：注册先行（对象位置重指向）→ 删旧分片（存储键而非仓库名——
      hashed 寻址）；中断任意点最多超副本
```

与旧全量合并的差异：300GB 仓不再触发 300GB 重打（旧策略在阈值之上
不可行）；碎片合并与 delta 化的成本被几何序列约束在最小段。

## 6. 存储寻址模式与 rename（2026-10-25，T40）

仓库名 → 存储键的两种映射（`storage.mode`，gateway/refs 须一致；存储
节点无感知——它只是键的仓库）：

| | named（默认） | hashed |
|---|---|---|
| 磁盘/网络键 | 仓库名（目录可读） | `@hashed/<xx>/<yy>/<sha256(storage_id)>` |
| rename/组迁移 | 集群动作：先在全部持有节点移动目录（幂等，可重跑），后翻转注册表 | 仅注册表翻转，存储层零动作 |
| 名字可读性 | 保留在存储层 | 存储层移除——映射在**网关**（ObjectService 经 refs 注册表解析名字→键） |
| 适用 | 小集群/调试友好 | 大集群推荐（GitLab @hashed 同构）：rename/迁移零成本 |

**不变 storage id**：每仓库在 CreateRepo 时铸造（crypto/rand，落
SQLite，老库打开时自动 ALTER+回填）；hashed 键 = 它的哈希 fanout，
因此 **rename 后键不变**，新旧名共享同一存储树。元数据行（timelines/
packs/objects/placement…）仍按名字键控，rename 为单事务全表改名。
2026-12-05 起这张表收拢成一份清单 `repoKeyedTables`，改名与删除都走它；
此前合并请求及其评论、审批、分支保护规则、组标签、成员表六张不在清单上，
改名后留在旧名下——仓库改一次名，`main` 的保护规则失效、MR 列表清空。
清单由测试对着 live schema 守住（T147）。

**rename 语义**（`POST /api/v1/repos/<repo>/rename`，docs/gateway/authorization.md §5 认证门）：
- hashed：refs 注册表一次翻转；
- named：网关向健康视图内**所有**节点发 `POST /internal/pack/rename`
  （缺源目录=OK 幂等），全部确认后才翻转注册表——数据始终先于名字。
  **边界（诚实）**：改名瞬间存在短暂不可读窗口；不在健康视图内的节点
  保留旧目录，节点回归后重跑同一 rename 补齐（reconciler 自动补齐为
  HA-2 项）；目标名已存在则拒绝（不做合并）。

## 6a. 生产选型（设计层面，M2+）

| 组件 | 选型 | 说明 |
|---|---|---|
| 元数据服务 | 独立 ref 服务承载前序判断（[ha.md](ha.md) §0 v0.3 定稿：与 pack 存储分离；后端 MySQL/PG 或内嵌 raft） | WAL 与 CAS 需要线性化；pack 大流量不经串行点 |
| 存储节点 | 无状态 HTTP 服务，底层对象存储（S3 类）或本地盘 | pack 不可变，S3 语义天然契合 |
| 副本策略 | 随机放置 × R（[distribution.md](distribution.md) §2），或对象存储自带 EC | pack 大且不可变，纠删码收益高 |
| 缓存层 | 独立 cache 进程（LRU by pack_oid） | 三层同构，见 §3 |

## 6b. rename 写屏障：两段式围栏 + 墓碑（2026-11-04，一致性评审 F 项）

§6 的顺序纪律（数据先于名字）解决了**读**侧，但 **写**侧曾留一扇窗：
rename 移动期间并发 push——字节落旧名、注册/CAS 也落旧名，翻转后这条
**已确认的写在任何名字下都不可见**。散布式进程锁封不住它（多网关拓扑
下 push 与 rename 不共进程），唯一的公共串行点是**元数据权威**。

**两段式协议**（`ObjectService.RenameRepo` 驱动，memory/SQL/RemoteMeta
三实现同语义）：

```
1. BeginRename(from,to)   安装围栏（rename_fence 行 / memory map）
   └─ 之后所有触碰 from/to 的变更（PutPack/CASHead/EnsureTimeline/
      CreateRepo/DeleteRepo/hooks/placement/pool…）拒绝 ErrRepoRenaming
      ——并发 push 干净失败，客户端在落定后的名字下重试
2. 字节移动（named：全部节点幂等改目录；hashed：零动作）
3. RenameRepo 翻转        单事务全表改名 + 围栏转墓碑
```

- **翻转即解围栏**：同一事务里 `done=1`——`to` 名下的写在翻转提交瞬间
  合法。SQL 侧围栏探测用锁定读（MVCC 后端 `FOR UPDATE`，SQLite 全库单
  写者天然串行），与翻转的 DELETE 构成同锁序（fence-last），无死锁环。
- **幂等重装**：崩溃在两段之间，围栏留存——仓库拒绝写入直到重跑
  rename（同 (from,to) 的 BeginRename 幂等重装）或 AbortRename。
  活性交给运维，绝不静默劈叉。
- **墓碑（tombstone）**：翻转不删围栏行，转为 `done=1` 墓碑——被改名
  离开的名字**拒绝再创建**（`ErrRepoRenamedAway`）。没有它，翻转后到达
  旧名的 push 会触发 auto-create 复活死名，确认写落进一个与任何名字
  都断连的空仓库（竞态测试击落过的真实形态）。墓碑链随再改名重定向
  （t1→t2→t3 后 t1 的墓碑指向 t3）；`DeleteRepo` 清除指向自己的墓碑，
  名字回收。
- **围栏不挡读**：可见性不受影响，rename 期间的读窗口语义与 §6 相同。

回归：`TestRenameFenceRejectsMutations`（双实现全拒绝面 + 幂等 + 墓碑
回收）、`TestHARenameWriteBarrier`（确定性交错：围栏期 push 被拒且注册
表零残留，生产路径完成 rename 后旧数据新名完整可读）、
`TestHARenameVsPushRace`（5 轮并发不变量：ACK 的 push 必在新名下完整
可见，被拒的 push 不留痕）。

## 7. 骨架对应

两个包分守两平面（2026-11-08 拆分）：`internal/meta` 承载 §2 的元数据面
（MetaStore 家族：接口/内存/SQL 三方言/RemoteMeta/refs 客户端/PAT/子树
规则/寻址映射），`internal/storage` 收窄为对象面（shard/pack/索引/repack）。
依赖单向：storage → meta（ObjectService 持有 MetaStore 字段），无环。

| 本文档概念 | 代码位置 |
|---|---|
| 副本放置（随机取 R、R 路并行扇出） | `internal/storage/scattered.go`；骨架期的 `PickNodes` 留在 `internal/storage/shard.go`，无调用方 |
| ShardBackend 接口 + 本地后端 | `internal/storage/backend.go` |
| ObjectService 编排 | `internal/storage/shardstore.go` |
| ObjectService 分出去的几块（解码包缓存与包序 / 合成对象与批持久化 / 位置缓存与读放大 / 合笼调度 / 响应包缓存；2026-12-09） | `internal/storage/packcache.go` / `synth.go` / `loccache.go` / `consolidator.go` / `respcache.go` |
| 本地盘分片存储（LocalShardStore） | `internal/storage/localstore.go` |
| pack/idx 读写封装 | `internal/storage/packfile.go` |
| MetaStore 接口（四角色组合）、各角色的类型与哨兵错误 | `internal/meta/metastore.go` |
| 内存实现 | `internal/meta/memorystore.go` |
| MetaStore SQL 三方言（含 SQLite WAL + IMMEDIATE CAS） | `internal/meta/metastore_sql.go` / `internal/meta/metastore_sqlite.go` |
| 元数据 schema（三方言的基线表、增量迁移建的表、列宽拼写；2026-12-09 自 SQL 存储拆出） | `internal/meta/schema.go` |
| MetaStore GORM 数据访问层（行模型/挂载/fence 探针，2026-11-15） | `internal/meta/gormstore.go` |
| 元数据 RPC 端点表（refs 服务与网关客户端共用：路径、请求与应答的形状、错误码表，2026-12-09） | `internal/meta/wire.go` |
| 元数据远端（refs 角色客户端） | `internal/meta/refsclient.go` |
| 仓库寻址（named/hashed 映射） | `internal/meta/addressing.go` |
| repack 骨架 | `internal/storage/repack.go` |
| merge.Store 适配（对象平面给三方树合并的存取口：树走 TreeStore、blob 落合成对象层，2026-12-09） | `internal/storage/mergestore.go` |
| 按字节记账的 LRU（磁盘包缓存、解码包缓存、响应包缓存、解码 idx 缓存四处共用；2026-12-09） | `internal/storage/bytelru.go` |
