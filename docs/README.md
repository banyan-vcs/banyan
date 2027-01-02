# banyan 文档

文档按目录分八类，路径即语义。第一次来，先读
[design/overview.md](design/overview.md)；之后按"你要做什么"找，每篇一句话
说明它回答什么问题。

| 目录 | 放什么 |
|---|---|
| `design/` | 数据模型与协作机制的设计和取舍 |
| `storage/` | 对象存储与集群 |
| `gateway/` | git 协议兼容、服务层、认证与授权 |
| `web/` | web 层与控制面 |
| `client/` | 命令行 |
| `integration/` | GitLab、gitaly、飞书 / Lark、企业微信的集成 |
| `operations/` | demo、性能、测试 |
| `project/` | 路线图 |

## 理解设计

| 文档 | 回答什么 |
|---|---|
| [design/overview.md](design/overview.md) | banyan 是什么、为什么这样做：要解决的问题、两条设计主线、六条设计判断、总体架构 |
| [design/big-picture.md](design/big-picture.md) | 它站在哪一层（存储层，不是平台），怎样与 GitLab 这类企业平台共存 |
| [design/data-model.md](design/data-model.md) | 提交怎样与目录绑定：锚定提交、时间线、读时织入（v5，现行模型）；以及项目树、分组、成员、账号各表 |
| [design/workflow.md](design/workflow.md) | 同一目录里多个 Agent 分钟级并行时怎样不打架：快照、栈、同步 |
| [design/derived-data.md](design/derived-data.md) | log、blame 这类"从对象与时间线推出来的答案"怎样定义、何时计算 |
| [storage/storage.md](storage/storage.md) | 对象存在哪、怎样读写：分片 pack、元数据服务、一次 push 与一次 fetch 的路径、repack 与导入 |
| [storage/indexing-packing.md](storage/indexing-packing.md) | 对象怎样找得快、传得少：三层索引与打包 |
| [storage/distribution.md](storage/distribution.md) | pack 作为存储块怎样分布到集群、副本属于谁：大仓各访问形态的取舍，一次推送怎样进入集群、要往哪改 |
| [gateway/git-compat.md](gateway/git-compat.md) | 标准 git 客户端能直接用到什么程度：端点、能力协商、服务端 filter、SSH、已知限制 |
| [gateway/service-api.md](gateway/service-api.md) | 服务层怎样分层与装配：核心接口、`/api/v1`、gitaly 兼容前端、`banyand` 配置 |

## 协作与保护

| 文档 | 回答什么 |
|---|---|
| [design/merge-requests.md](design/merge-requests.md) | 合并请求的流程，以及只经合并请求进入受保护分支的 merge-request-only 档 |
| [design/branch-protection.md](design/branch-protection.md) | 一个分支谁能直推、谁能删、谁能改写、要不要审批，规则怎样沿目录向下生效 |
| [design/subtree-parity.md](design/subtree-parity.md) | 子仓怎样获得与主仓对齐的分支与合并请求：六片的设计与取舍（2026-12-28 落地） |

## 部署与运维

| 文档 | 回答什么 |
|---|---|
| [operations/docker-demo.md](operations/docker-demo.md) | 十分钟跑起来：单机 demo 栈、集群走查、常见坑 |
| [storage/ha.md](storage/ha.md) | 多机怎样组成集群：三个角色、多副本与仲裁写、节点故障与恢复、配置形态 |
| [gateway/authorization.md](gateway/authorization.md) | 谁能访问什么：认证方式、个人分支命名空间、token、SSO 与多 OAuth provider、成员账本 |
| [operations/performance.md](operations/performance.md) | 有多快、怎么量的：参照数据、基准实测、容量估算 |
| [project/roadmap.md](project/roadmap.md) | 做到哪一步、下一步做什么 |

## 接入与使用

| 文档 | 回答什么 |
|---|---|
| [client/cli.md](client/cli.md) | `banyan` 命令行的设计：薄工作区、命令面、协议与输出约定。完整命令参考是生成的 [skills/banyan/references/cli.md](../skills/banyan/references/cli.md) |
| [skills/README.md](../skills/README.md) | 编码代理用的 skill：装法与自检 |
| [api/README.md](../api/README.md) | HTTP 契约怎么改：protobuf IDL 是真源，OpenAPI 3.1 由它生成 |
| [web/web-layer.md](web/web-layer.md) | `banyand web` 独立站：会话库、登录、仓库导入、两种档位 |
| [web/README.md](../web/README.md) | Web 控制台前端与服务端：构建、开发、页面 |
| [web/console.md](web/console.md) | `banyand console` 控制面：逻辑仓库树、继承式成员权限、控制面 API |
| [integration/gitlab-integration.md](integration/gitlab-integration.md) | 把现有 GitLab 的存储换成 banyan：接入、验证、排查 |
| [integration/gitaly-compat.md](integration/gitaly-compat.md) | gitaly 协议逐个 RPC 的覆盖账本、语义差异与活体实测 |
| [integration/lark-integration.md](integration/lark-integration.md) | 把飞书 / Lark 接进 banyan：登录、合并请求通知、卡片上的批准——飞书后台清单、配置、验证、排错 |
| [integration/wecom-integration.md](integration/wecom-integration.md) | 把企业微信接进 banyan：登录、合并请求通知、消息链接上的批准——企业微信后台清单、配置、验证、排错 |

## 参与开发

| 文档 | 回答什么 |
|---|---|
| [operations/testing.md](operations/testing.md) | 测试地图：每个用例钉住哪次回归、怎么跑、新功能怎样登记 |
| [AGENTS.md](../AGENTS.md) | 仓库工作规则：以 git 源码为行为基准、提交分层、契约改动流程 |
| [enterprise/README.md](../enterprise/README.md) | 商业版模块：独立的 Go module 与许可证，依赖只能单向 |

## 引用约定

正文用仓库相对路径引用，如 `docs/gateway/authorization.md §8`。章节号是
引用锚点，重排内容时不要动它。架构图在 [assets/](assets/)。
