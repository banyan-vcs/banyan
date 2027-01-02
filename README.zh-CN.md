<p align="center"><img src="docs/assets/avatar.png" width="120" alt="banyan" /></p>

# Banyan（榕树）

[English](README.md) | **简体中文**

一个为大型 monorepo 设计的 git 服务端。客户端照旧用标准 git，banyan 换掉的是协议背后的服务端，并让每个目录拥有自己的历史。

> 名字取意"独木成林"：主干是根时间线，气生根是目录时间线——每一根都独立成仓，又同属一棵树。

## 它解决什么问题

仓库一大，git 有三件事变得难办：

- 大仓库克隆代价高。Android 级的 monorepo 有几十 GB、几百万个对象；shallow、sparse、partial clone 只是缓解，底下"可达即要克隆"的规则没有变。
- 权限只到仓库这一层。monorepo 需要按目录控制访问：团队边界、合规隔离、外包可见性。git 没有这个概念，把目录拆成多个仓库又丢掉了 monorepo 的意义。
- 写的人在同一个 ref 上排队。AI Agent 几分钟就推一次，git 集中式的 ref 只能靠 push 锁、全量协商和 force push 级联来应付。

## 设计

三个决定分别应对它们：

1. 每个目录有自己的**时间线**。提交归属于一个目录，于是任意子目录都是一个完整的仓库，权限边界就是时间线边界。
2. 一次 push 只写一条时间线。不同目录的写入者互不阻塞；根仓库**读时织入**，历史线性拼出，写的时候从不合并。
3. pack 分片不可变，元数据集中。分片按内容寻址，在多个存储节点上留有副本；**refs 服务**是唯一的串行点。字节数据不需要共识协议，存储靠加节点扩展。

<p align="center">
  <img src="docs/assets/architecture-simple.zh.svg" width="800" alt="banyan 简化架构：浏览器接入无状态 web 层（banyand web——登录、导入、能力档位）；git、GitLab 与薄 CLI 客户端直达无状态网关；refs 服务为唯一串行点，旁边是散布 pack 存储；目录时间线读时织入根仓库" />
</p>

薄前端都架在同一个协议无关的核心之上：git Smart HTTP v1/v2、SSH、gitaly gRPC 协议和 JSON API。设计理由见
[docs/design/overview.md](docs/design/overview.md) 与
[docs/design/data-model.md](docs/design/data-model.md)；banyan 在现有平台之间站在哪一层，见
[docs/design/big-picture.md](docs/design/big-picture.md)。

## 你能得到什么

| 方面 | 内容 |
|---|---|
| [git 客户端](docs/gateway/git-compat.md) | Smart HTTP v1 与 v2、SSH 上的 `clone / fetch / push`；partial clone 与浅克隆；push options |
| [目录时间线](docs/design/data-model.md) | 任意目录都能作为完整仓库克隆，`/r/{repo}/tree/{subdir}`，带完整历史 |
| [GitLab 跑在 banyan 存储上](docs/integration/gitaly-compat.md) | gitaly gRPC 协议，163 个 RPC 全部实现；经真 GitLab-CE 19.5 验证 |
| [评审](docs/design/merge-requests.md)与[分支规则](docs/design/branch-protection.md) | 合并请求：审批、讨论、行内编辑；按分支设直推、删除、force push 与审批规则 |
| [访问控制](docs/gateway/authorization.md) | 仓库、目录、分支三个粒度；密码、令牌、SSH 密钥、OAuth 登录、GitLab SSO、飞书与企业微信登录 |
| [集群](docs/storage/ha.md) | 无状态网关、一个 refs 服务、带仓库级副本的存储节点；挂掉一个存储节点，读写照常 |
| [web 层](docs/web/web-layer.md)与[控制台](docs/web/console.md) | 代码浏览、历史、diff 与 blame、合并请求、分支规则、成员、令牌、仓库导入 |
| [CLI](docs/client/cli.md)、[契约](api/README.md)与[智能体 skill](skills/README.md) | 薄工作区 CLI `banyan`（没有 `.git`，历史留在服务端）；`/api/v1/openapi.json` 上的 OpenAPI 契约；教编码智能体使用它的 skill |
| [Agent 工作流](docs/design/workflow.md) | `banyan snapshot / stack / sync`：发往同一目录的一批提交不会互相拒绝 |

## 实测对比 git

同一台机器上对真 `git http-backend`，直接在 git.git 上实测
（8.5 万提交、2,031 refs、324 MiB packs）。方法与全表见
[docs/operations/performance.md](docs/operations/performance.md) §3b。

| | banyan 对 git |
|---|---|
| 全量克隆 | 字节 1.13×，耗时持平（0.99×） |
| 浅克隆 | 耗时 0.61×，字节 1.08× |
| 2,031 refs 的广告 | 字节 0.99× |
| 真实仓上的子树克隆 | 全量克隆字节的 35%，git 没有的形态 |
| 内存 | 旗舰克隆在 6 GB 软限下峰值堆 2.4 GB；包服务窗口有界（72 MiB 三包克隆峰值 12.3 MiB，在 64 MiB 软限下有集成测试） |

全量克隆把合笼后的单个包原样流出：不枚举，不重编码。

## 快速开始

一条命令启动 demo 栈，自带三个演示账号；数据持久化在 `banyan-data` 卷。

```bash
docker compose up -d
# Web 界面  http://localhost:8101  （alice / bob / admin，密码 demo）

git remote add banyan http://admin:demo@localhost:8100/r/demo.git   # 首次 push 自动建仓
git push banyan main

git clone http://alice:demo@localhost:8100/r/demo.git               # 整个仓库
git clone http://alice:demo@localhost:8100/r/demo.git/tree/<dir>    # 其中一个目录
```

git over SSH 在 8102 端口，一次性演示密钥在
[demo/ssh/](demo/ssh/)。受限网络可走镜像构建：
`docker compose build --build-arg GOPROXY=https://mirrors.aliyun.com/goproxy/`。
逐步走查与常见坑见
[docs/operations/docker-demo.md](docs/operations/docker-demo.md)。

### 集群

一个 refs 服务、四个存储节点、一个无状态网关。pack 散布在各节点上，各三副本；杀掉一个节点，读写继续，reconciler 把副本数补回目标。

```bash
bash demo/cluster-demo.sh   # 推送、杀节点、恢复、调整副本数
```

也可以手动：`docker compose -f docker-compose.cluster.yml up -d`。它与单机栈共用 8100 端口，两者一次只跑一个。设计见
[docs/storage/ha.md](docs/storage/ha.md)。

### GitLab 跑在 banyan 存储上

一台真 GitLab，唯一的 gitaly 存储节点是 banyan。

```bash
docker compose -f demo/gitlab/docker-compose.yml up -d   # GitLab-CE 19.5 + banyan（约 4 GiB）
demo/gitlab/provision.sh                                  # 种子、推送、读回
# GitLab 界面 http://localhost:8180：每个 git 字节都落在 banyan
```

接入已有的 GitLab-CE 见
[docs/integration/gitlab-integration.md](docs/integration/gitlab-integration.md)。

### 源码构建

```bash
go build ./... && go vet ./... && go test ./...   # 集成测试需要 PATH 中有 git
go run ./cmd/banyand -dev -listen 127.0.0.1:8097 -root ./banyan-data -meta sqlite

git remote add banyan http://127.0.0.1:8097/r/myrepo.git   # 首次 push 自动建仓
git push banyan main
git clone http://127.0.0.1:8097/r/myrepo.git/tree/<dir>

go run ./cmd/banyan clone http://127.0.0.1:8097/r/myrepo.git   # 薄工作区：没有 .git，历史留在服务端
```

`-dev` 是免认证的本地模式。不带它时，面向客户端的服务端在配好认证之前拒绝启动
（[banyan.example.yaml](banyan.example.yaml)、
docs/gateway/authorization.md §0）。

## 现状

13 个包里的 190 个集成测试函数以真 git CLI 钉住这些能力
（[docs/operations/testing.md](docs/operations/testing.md)）；GitLab 相关各项另经真 GitLab-CE 验证
（[docs/integration/gitaly-compat.md](docs/integration/gitaly-compat.md) §8）。

还没有的：

- push 恒走协议 v0；git 自己从未为 receive-pack 定义 v2。fetch 侧原生支持 v2
  （docs/gateway/git-compat.md §9b）。
- 不提供 `--shallow-since` 与 `--shallow-exclude`；从浅克隆推送会被拒绝
  （docs/gateway/git-compat.md §8）。
- 改写子树历史的 force push 会被拒绝，除非仓库显式放开或分支规则允许。
- refs 服务是单实例，存储节点经它复制副本。元数据在 SQLite、MySQL 或 PostgreSQL 里，pack 在本地盘上。
- 没有 praefect 复制协议：GitLab 看到的是单节点集群，复制走 banyan 自己的机制
  （docs/storage/storage.md）。
- banyan 是存储层，不是 DevOps 平台。它有写入所需的东西（合并请求、分支规则、Web 控制台），CI、议题等留给 GitLab 这类平台，而它们可以跑在 banyan 存储上。

里程碑与下一步见
[docs/project/roadmap.md](docs/project/roadmap.md)。

## 文档

[docs/README.md](docs/README.md) 按"你想做什么"给全部文档建了索引。上文没有链接到的几篇：

| 文档 | 读它为了 |
|---|---|
| [docs/gateway/service-api.md](docs/gateway/service-api.md) | 服务层，以及 `banyand` 如何装配各角色 |
| [docs/storage/storage.md](docs/storage/storage.md) · [docs/storage/indexing-packing.md](docs/storage/indexing-packing.md) | pack 如何存储、索引与 repack |
| [docs/storage/distribution.md](docs/storage/distribution.md) | pack 作为存储块怎样分布到集群、副本属于谁；大仓的访问取舍；推送怎样进入集群 |
| [docs/design/derived-data.md](docs/design/derived-data.md) | log、blame 这类答案怎样推出来 |
| [docs/operations/performance.md](docs/operations/performance.md) | 基准、方法与容量估算 |
| [docs/integration/gitaly-compat.md](docs/integration/gitaly-compat.md) | gitaly 协议逐个 RPC 的覆盖情况 |
| [docs/integration/lark-integration.md](docs/integration/lark-integration.md) | 飞书 / Lark 接入：登录、合并请求通知、卡片上的批准——后台清单、配置、验证与排错 |
| [docs/integration/wecom-integration.md](docs/integration/wecom-integration.md) | 企业微信接入：登录、合并请求通知、消息链接上的批准——后台清单、配置、验证与排错 |

## 代码结构

```
cmd/banyand/        服务端守护进程：四个服务角色，加 web / console / bench 子命令
cmd/banyan/         薄工作区 CLI
internal/model/     数据模型：锚定提交、时间线、组装、投影
internal/meta/      元数据：memory / SQLite / MySQL / PostgreSQL、refs 客户端、令牌、规则
internal/storage/   对象面：分片 pack 与索引、repack
internal/view/      读时视图引擎：织入、子树视图
internal/gitwire/   git Smart HTTP：upload-pack 与 receive-pack
internal/gitaly/    gitaly gRPC 前端（协议库存档在 internal/gitalypb/）
internal/service/   协议无关的服务层，所有前端共用
internal/rpc/       JSON API（/api/v1）
internal/importer/  服务端从另一个 git 服务端抓取：仓库导入、gitaly FetchRemote
internal/webapp/    `banyand web` 背后的 web 层
internal/console/   `banyand console` 背后的控制面
web/                React 控制台
internal/cli/       CLI 的实现
internal/config/    分层配置：默认值、YAML、命令行标志
```

## 参与开发

规则在 [AGENTS.md](AGENTS.md)。要点：git 源码是行为基准；每个提交独立可构建、测试通过；新能力配一个集成用例并登记到
[docs/operations/testing.md](docs/operations/testing.md)。

Go，不用 cgo。[go-git](https://github.com/go-git/go-git) 在这里只是个库：解 pack，以及在 banyan 连接另一个 git 服务端时充当客户端。服务路径是 banyan 自己写的。

## 许可

核心为 **MIT**（[LICENSE](LICENSE)），覆盖
[enterprise/](enterprise/) 之外的一切。企业能力是独立 Go module，按
[enterprise/LICENSE.enterprise](enterprise/LICENSE.enterprise) 授权：
开发与测试免费，生产使用需订阅。核心永不 import enterprise，只有
enterprise 引用核心。
