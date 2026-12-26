# 路线图

## 生产可用主轴（2026-11-05 修订）

产品方向定为**生产可用**：主轴从"能力扩展"转为"敢托付"——安全默认、
故障行为、可观测、可运维四条判定。原 M 系里程碑保留为能力索引，优先级
按此重排：

- **P0 · 上线 blocker**（2026-11-05 完成）：
  - [x] **安全默认**：`dev: true` 显式开发模式；生产（缺省）下面向客户端
    的角色无认证配置拒绝启动、gitaly 前端无 token 拒绝启动——开放的服务
    必须是决策而非事故（`TestProductionRequiresAuth` 姿态矩阵）。
    **元数据同姿态**（2026-11-05 补）：持有元数据的角色（all-in-one/refs）
    生产缺省 `meta: postgres`（mysql 并列、sqlite 单机显式选择），内存
    `mem` 仅 dev 合法（`TestMetaPostureDefaults`）——重启丢元数据同样
    必须是决策而非事故
  - [x] **优雅停机**：SIGINT/SIGTERM → drain——新连接即拒、在途 pack 流
    15s 窗口内跑完（HTTP 四角色 + gitaly GracefulStop 降级硬停 + SSH
    listener 关闭；`TestServeHTTPDrainsInFlight` 契约测试）
  - [x] **可观测地基**：`/metrics`（Prometheus 文本，零依赖自研
    internal/metrics）——git 请求率/延迟/在途（http+ssh 双传输）、ingest
    计数与字节、CAS 冲突（计数在两实现源头，双拓扑成立）、副本校验回退
    （评审 E 的可观测面）、reconciler/sweep 进度（`TestMetrics*` 差值
    断言）
- **P1 · 运维闭环**（下一步）：sweep 周期化已落地（`sweep_interval_sec`，
  2026-12-25，docs/storage/ha.md §8.7）；剩运营 CLI（repo
  rename/delete/sweep/backup）+ 备份策略与**恢复演练** runbook +
  磁盘水位/心跳告警语义
- **P2 · 生产纵深**：HA-2 备份到对象存储 sink（机房级灾难恢复）；位图/
  commit-graph/M4.4 bench 从"blocker"降级为**容量规划数字**
- **P3 · 架构演进**（规模化后）：收编 merge 方案 C（组装移读路径，高并发
  写热点消除）

## M0 · 设计 + 骨架（本次交付）

- [x] 设计文档 6 篇（数据模型 / 存储 / 兼容层 / 派生数据 / CLI / 路线图）
- [x] Go 代码骨架：模型层类型与算法签名、存储层接口（shard 完整实现）、gitwire/rpc/derived 接口占位
- [x] `go build` / `go vet` 通过

## M1 · 单机端到端（核心链路已达成，2026-10-17）

目标：`git clone` / `git push` 对根仓库与虚拟子树仓库全链路可用。

- [x] smart HTTP v1 端点（info/refs / upload-pack / receive-pack）
- [x] 单机存储（ShardStore 本地盘 + MetaStore 内存实现；**进程内态，重启即失**——持久化在 M2）
- [x] AnchoredCommit 编解码（含 banyan-anchor header）
- [x] receive-pack：pack 入库 → 锚定 → head CAS（新建/更新/删除 ref 全支持；未广告能力不谎报）
- [x] upload-pack：投影 → 闭包 → NAK + 在线合成 pack（流式裸 pack 应答）
- [x] subtree split 投影（**DAG 版**：全父遍历、合并提交保留双 parent 边；经真实仓库验证）
- [x] push 自动建仓（demo 便利；M2 收紧为 ACL）
- [x] 目录锚点 push 的向上组装（AssembleRoot 已接线：子树 push → synthetic commit 入根时间线，三层可见性实测 522/1019/4044）
- [x] `banyan clone` / `banyan fetch-objects`（CLI 侧；服务端 /api/v1/objects RPC 已就绪）
- [x] have 减除（2026-10-18 关闭 docs/gateway/git-compat.md §10 偏离 #1，见 M3/T19；此条为 M1 遗留记录）
- [x] **薄工作区 CLI 首批命令**（2026-10-23，超越原 M1 设定）：clone（最小化下载，无 .git/无历史闭包）/ status（离线）/ commit（服务端 changeset 组装，docs/client/cli.md §4.2）/ pull（服务端 tree-diff 增量）/ log / cat / fetch-objects / branch/tag / repo ls；T22/T22b 以真 git 客户端交叉验证

**已验证的端到端链路**（样本：go-git 仓库，4043 提交 / 28649 对象 / 11MiB pack）：

```
git push → 根仓库 clone（4043 提交，HEAD 逐字节一致，755 文件）
        → 子目录 clone /tree/plumbing/format/packfile
          （521 提交 = git --full-history 语义，合并拓扑保留，
           git log / git show / git fsck 全部通过，工作树即子目录内容）
        → 增量 push 二次提交 → 子树仓库 pull 到新提交（历史连续）
```

已知语义差异（记录在案）：子树投影采用 `--full-history` 口径（含合并点全部变更边），比 `git log -- <path>` 的默认简化历史更全；路径被整段删除的提交（子树不存在）暂不投影。

## M2 · 分布式与元数据落地

- [x] MetaStore 持久化（SQLite：接口四角色分权 docs/storage/storage.md §2.1、双后端一致性测试、重启持久化 T17；MySQL/PG 为生产接替路径）
- [ ] ShardStore 远端实现（HTTP 节点间协议）+ rendezvous 放置 + R 副本（→ 由 HA-1 吸收，见 [ha.md](../storage/ha.md)）
- [ ] commit-graph + merge-base（generation number）
- [x] log RPC（/api/v1/log，路径过滤 + hash 一致视图）
- [x] 服务层抽取（internal/service，2026-10-23：rpc 全量薄化为适配层、fetch-trees/commit/refs/objects 扩展/resolve/repos 落地、log 下沉共享实现；gitwire 发布路径迁移至 CommitService 留待 Gitaly 前端，docs/gateway/service-api.md §6）
- [x] 路径历史 / diff RPC（2026-11-06：路径历史=log RPC 既有 path 过滤；diff RPC
      字节对 git diff，引擎与 gitaly 前端同源，T81）
- [x] 全局对象索引批量定位 + pack cache（内存层 M1 已落地；CommitGraph/TreeMemo 派生索引见 docs/storage/storage.md §1.3）

## M3 · 派生数据与下载优化

- [x] blame RPC（2026-11-06：递归首父归因引擎 + --line-porcelain 字节对齐 git
      blame——boundary/previous 头、同源行分组规则一并钉死，T81）
- [ ] 可达性位图（upload-pack 闭包加速）
- [ ] 服务端 filter 完整规格（blob:none / tree:0 / sparse:oid / subtree:<path>）
- [x] 热路径整 pack 直传（已提前实现，docs/storage/storage.md §1.3：闭包=整 pack 时字节直传，serve 2.77s→24ms）
- [x] repack（碎片合并 + delta 化，2026-10-18：合并 pack 注册先行→旧分片元数据/文件/缓存清理；sqlite 对象行 UPSERT 重指向；rpc /api/v1/repack + Repacker 阈值触发；T21/T21b 钉住——对象保全、字节收缩、重启存活）
- [x] 浅克隆支持（2026-10-18 提前实现，docs/gateway/git-compat.md §3a：deepen N / 加深 / unshallow / 客户端边界裁剪，对照 http-backend 参考流，T15/T16 钉住）

## M4 · 高并发工作流

设计 v2 定稿见 [workflow.md](../design/workflow.md)（2026-10-25：网关本地
批队列 + 一次 CAS 批追加 + 收敛 merge train + OCC 环；refs 零改动）。

- [x] M4.1 重放原语（internal/merge 纯 Go 三方合并，git merge-file oracle；2026-10-25）；treeKnown 索引仍未做
- [x] M4.2 网关 per-timeline 队列 + merge train（2026-10-25；一次 CAS 批追加留 M4.4）
- [x] M4.3 收敛：路径级合并 + 同文件 diff3 + 冲突隔离 + OCC 环（2026-10-25；workflow.convergence auto 默认/reject 可关）
- [ ] M4.4 指标 + agent-burst bench 场景 + SLO 门 + 一次 CAS 批追加 + treeKnown 索引
- [x] 快照式本地状态：`banyan snapshot`（checkpoint/restore 时间机语义，2026-11-08，T91；status 既有）
- [x] 栈式变更：`banyan stack`（本地变更队列 + 路径分片 + 逐条落台，2026-11-08，T92）
- [x] `banyan sync`（子树→根显式重放对齐：服务端三方重放 + Base 推进 + /.woven 重置，2026-11-08，T93）

## 风险登记

| 风险 | 影响 | 缓解 |
|---|---|---|
| 投影 SHA 稳定性被算法演进破坏 | 客户端缓存/协商失效 | 投影算法版本化（trailer 带 algo-ver），新版本=新缓存空间 |
| 组装风暴（多目录高频 push） | 根时间线写热点 | M1 同步简单正确；M4 合并队列批量组装 |
| go-git 协议边界 bug | wire 兼容性 | 协议层薄封装，可换自研解析（pkt-line 解析工作量可控） |
| subtree split 历史膨胀 | 大仓库虚拟 clone 变慢 | split 缓存 + 深度截断 + 懒 split（按需展开历史窗口） |

## HA · 高可用与集群部署（[ha.md](../storage/ha.md)；HA-1 核心已实施 2026-10-24）

- [x] **HA-1 核心**（T23-T26 全绿）：三角色拆分（`banyand -role all-in-one|gateway|refs|storage`，
      同一二进制）+ pack 散布随机多副本写（W=quorum 确认）+ refs 服务
      （RemoteMeta/RefsClient 内部 RPC、CommitPush 两步语义保留——孤儿无害）+
      节点健康状态机（healthy/suspect/dead/maintenance）+ reconciler
      （欠副本补齐/超副本剪枝/校验和验证）+ 仓库级动态 placement API +
      `GET /api/v1/cluster/nodes` + Docker 集群 demo（compose + 走查脚本）
- [ ] HA-2：refs 后端 MySQL/PG 与内嵌 raft、节点间直连扇出写（当前复制经 refs
      进程）、节点回归的影子转正与校验扫描（当前简化为心跳重注册+超副本剪枝）、
      备份与恢复工具
- [ ] HA-3：机架/可用区感知放置、跨集群异步复制（容灾）、S3 类对象存储后端
- [ ] 分布模型收口（[distribution.md](../storage/distribution.md)）：五条
      不变量的现状修复（§5）；入库切块与持有者建 idx（§4.2，设计稿）

v1 实施偏差（docs/storage/ha.md §0 记录）：refs 后端仅 SQLite（重启 RPO=0 已钉住，T26）；
CommitPush 单事务未做（保持 PutPack+CASHead 两步，崩溃窗口=无害孤儿 pack）。

## perf · 性能优化（规划 2026-10-24，[performance.md](../operations/performance.md)；perf-1/perf-2 主体已落地 2026-10-25）

- [x] perf-1（P0）：定位批量+LRU 缓存（含 repack 失效与跨网关陈旧重试）+
      织入物化批量化（pre-CAS flush 保登记即事实）——集群读/写主路径（T31）
- [x] perf-2（P1）主体：idx 单对象解压（/internal/object，修 idx 配对错位
      + 补 crc）、fetch-trees 二进制帧（T33）、性能 SLO 基准门
      （`banyand bench`：git http-backend 对等基线 + 三口径 + 20% 红线，
      实测数字 docs/operations/performance.md §3）、**增量 fetch 字节效率**（serve 路径 delta 化 +
      filter/allow-reachable 广告，T14/T29）、**protocol v2**（ls-refs/fetch
      命令面，T30；push 按语义恒 v0）
- [x] perf-3（P2）主体（2026-10-25）：网关磁盘 pack cache（cache.pack_dir +
      读放大翻转，T36）、闭包响应包缓存（T35）、push 后预热织入（T34）、
      **真 thin pack**（自研 diff-delta + thin 写出器 + 同路径基选择，T37；
      bench 增量 fetch 1.66x → **0.87x** 反超 git，docs/operations/performance.md §3）
- [ ] 残余：写路径扇出下沉（P2-4，归 HA-2）、同目录写队列（P2-5，归 M4）
- 同目录写队列（P2-5）并入 M4（参照 tekeburak land worker 投机流水线）

## M5 · 平台集成（企业代码托管兼容）

详见 [big-picture.md](../design/big-picture.md)：协议层已就绪（L1），镜像拓扑靠
GitLab 侧配置即可起步（L2）；banyan 侧待建（L3）——

- [x] tags 与任意 refs/<ns> 命名空间（2026-10-18：辅助 ref 全名存储/原样广告/tag 对象入包闭包剥离；T20 钉住——annotated/lightweight/删除/自定义命名空间/浅克隆 tag）
- [x] 授权抽象 + demo 策略 + 个人分支可见性（2026-10-25，docs/gateway/authorization.md：仓库/目录/分支 × 下载/提交
      三粒度门禁全部上 wire（v1+v2）；refs/heads/<user>/* 个人分支仅本人（+admin）可见——
      monorepo 分支过多解法；gateway 经 refs 策略快照走同一抽象；TS Web 管理面 + 文件浏览；
      T38/T38b。认证为 demo 级 Basic，token 认证仍待建）
- [x] git-over-SSH 传输（2026-10-25，docs/gateway/git-compat.md §7b：`ssh://` 直连 + 公钥认证（IdentifyKey
      身份缝，docs/gateway/authorization.md §7）+ v0 有状态协商/v2 命令会话/receive-pack；同一授权矩阵；T39）
- [x] 存储寻址双模式 + rename（2026-10-25，docs/storage/storage.md §6：named 可读目录 vs hashed
      @hashed 不透明键——映射在网关解析、rename 零存储动作；不变 storage_id；
      T40。reconciler 自动补齐 named 改名残留归 HA-2）
- [x] token 认证 + RPC 层细粒度授权（2026-11-06，docs/gateway/authorization.md §8/§8b）：元数据面 PAT
      （sha256 落库四后端矩阵、明文只现一次、过期/吊销读取时判定）；scope
      read<write<admin 是上限不是旁路——TokenPolicy 装饰任何 Service（static/upstream），
      wire 层零改动；RPC 管理端点走 auth.AdminChecker 可选扩展缝、内容写与 wire 同一条
      CanPush；自动建仓收紧此前已内建（wire 与 RPC 建仓同门）。T79/T80。CI job
      token=按用户铸造的 PAT（属主必须匹配，docs/web/console.md §4 约定）
- [x] Gitaly gRPC 兼容前端 P1（163/163 RPC 全落地后，2026-11-07 以
      **真 GitLab-CE 活体验收**收官：`demo/gitlab` 一键栈 + provision
      走查 + T83 opt-in e2e；活体揪出六处模拟器测不出的协议缝并修齐
      ——v2 HMAC bearer/默认支全限定名/ListRefs 前缀语义/tree path "."/
      FindTag 结构化错/archive LFS 门（docs/integration/gitaly-compat.md §8）。开放缺口登记：
      post-receive→Rails internal API 回调链）
- [x] 子树投影 ref（2026-11-07，T84：默认分支顶层目录以
      `refs/banyan/tree/<dir>` 投影进父项目 ref 空间——GitLab 等整仓
      前端用一条 URL/一套凭证取推子树，推送向上装配；docs/integration/gitlab-integration.md §7，
      经 GitLab URL 活体验收）
- [x] post-receive → GitLab internal API 适配（2026-11-07，T85：接收路径
      以 gitlab-shell 同形契约——JWT（HS256/iss=gitlab-shell）签名的
      `Gitlab-Shell-Api-Request` 头——调 `/internal/{pre,post}_receive`；
      身份免费来自 gRPC 请求自带的 GlId/GlRepository（workhorse/gitlab-shell
      填）。live 实证：经 GitLab 的 push 后**零干预**读面即刻刷新、
      PostReceiveWorker 跑完（事件/pipeline/merge request-from-push/缓存过期全通））
- [x] pre-receive 的 `/allowed` 策略门（2026-11-07，T86：ref 级推送策略
      ——保护分支为首——在 Rails，workhorse 前门看不见 pack 里的 ref；
      banyan 在 ref 移动前同形调 `/internal/allowed`，拒绝消息（401+
      `{status:false,message}`，Rails 特意选 401 让消息上屏）原样透传，
      fail-closed 与上游一致。活体揪出第八缝一对：changes 行零侧须渲染
      全零 OID（空字段使 Rails 字段左移→新建分支必 500）、
      ListBlobs/ListLFSPointers 的 revisions 是 rev-list 参数语法
      （LfsCheck 传 `[newrev, "--not", "--all"]`）——双修后 live 矩阵全过：
      developer→保护分支拒、developer→新分支过、root→保护分支过）
- [x] GitLab 集成收尾三件（2026-11-07 深夜，T87：① **push options 端到端**
      ——receive-pack 广告+解析 `push-options` 选项段，经
      `post_receive.push_options` 上报，`-o merge_request.create` 活体实开
      merge request；② **receive.maxInputSize 强制**——/allowed verdict 的
      git_config_options 下发 GitLab "Maximum push size" 设置，门对照
      spool 尺寸拒超限包（live：1MB 设 2MB 包拒）；③ **第九缝**——
      SSHUploadPackWithSidechannel 的 sidechannel 会话输出须包 pkt-line
      sideband 帧（band1=stdout、关流 EOF 终结；git 协议整体是 band1
      载荷），修后 SSH fetch/clone 全净。附带：计数对泄漏修复（本地钩子
      decline 不再 INCR）。**GitLab 模式功能面至此完整收官**）
- [ ] webhook 派发（push event → 平台 trigger）
- [ ] 镜像管理工具（banyan CLI：拓扑 A/B 的建立/巡检/对账）
- [ ] 命名空间映射（平台 group/project ↔ banyan repo）
