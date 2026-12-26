# Docker demo 走查

> 定位：一条命令起栈，把 docs/gateway/authorization.md 的授权模型**用真实 git 客户端走一遍**。
> 本文命令全部 copy-paste 可用，即测试脚本（2026-10-25 Docker 29.x 实测；
> 协议矩阵另有 T38/T38b 进程内钉住，见 docs/operations/testing.md）。

## 0. 三套 demo 栈

| 栈 | compose 文件 | 演示 | 端口 |
|---|---|---|---|
| 授权 + Web（本文） | `docker-compose.yml` | 权限三粒度、个人分支可见性、Web 管理页（三层：`banyand web` → gateway → 存储，web 与 gateway 共用 sqlite） | 8100 / 8101 |
| HA 集群 | `docker-compose.cluster.yml` | 散布多副本、杀节点恢复、动态 R（docs/storage/ha.md，`bash demo/cluster-demo.sh`） | 8100 + 内部 |
| **GitLab-CE 存储替身** | `demo/gitlab/docker-compose.yml` | 真 GitLab-CE 全功能跑在 banyan 存储上 + `/-/banyan/` 子树管理控制面（GitLab SSO，docs/integration/gitlab-integration.md §7b；`bash demo/gitlab/provision.sh`） | 8180 / 8170 |

前两栈都占 8100，**不能同时跑**——切换前先 `docker compose down -v`；
GitLab 栈端口独立，可与任一并存（内存 ~4 GiB 起，gitlab.rb 已裁剪）。
GitLab 栈的一键走查：起栈后 `demo/gitlab/provision.sh`（种子 root、铸
PAT、建项目、push、读面核对），T83 是其 Go 形态。

认证姿态（docs/gateway/authorization.md §0 安全默认）：单体栈挂 `demo/auth-demo.yaml` 走
**正路**（auth.users 在）；集群 demo 的 gateway 无用户表，以 `-dev`
显式开发模式启动——生产缺省下无认证且无持久 meta 的客户端面角色会
**拒绝启动**（持久 meta / demo:true 以账号表为用户源，见 §0b 与 §2a），
demo 与生产的差别就在这一个旗标上，不是隐式放行。

### 0b. 一键演示（demo: true，2026-11-21）

比挂 auth-demo.yaml 更快的一条路：任意一体机配置加一行 `demo: true`
首启即种子整套演示世界，无需 auth.users、无需外部种子脚本——
admin/alice/bob 三账号（密码 `demo`，终端与引导文档都写明）、platform
组与继承成员、demo 演示仓（**README 即引导文档**：账号表与五站导览，
另落 `<root>/demo-guide.md`）、`/src` `/docs` 两条目录时间线子树、三个
合并请求（可合带审批 / 真冲突 / 已合并双亲提交）、release 的 merge-request-only
规则、alice 个人分支。种子全走服务层写路径（CreateCommit / ref CAS /
OpenMR / EnsureTimeline——锚定首推同款），幂等重跑无操作；T125 钉住
全貌。生产不设 demo：无 auth.users 的首启由后端建 `admin`——**随机密
码只在终端打印一次**（落库仅 bcrypt 哈希），首登后 Settings → Profile
自助改密（配置文件账号则会收到"不在此管理"的原委答复）。

## 1. 启动

```bash
docker compose up -d        # 首次构建约 1-2 分钟
# 受限网络走镜像：
#   docker compose build --build-arg GOPROXY=https://mirrors.aliyun.com/goproxy/
#   NPM_REGISTRY=https://registry.npmmirror.com docker compose up -d --build
# 集群 demo 的走查脚本自己 --build，镜像源从环境变量给：
#   GOPROXY=https://mirrors.aliyun.com/goproxy/ bash demo/cluster-demo.sh
```

| 服务 | 端口 | 说明 |
|---|---|---|
| `banyan` | 8100 / 8102 | git smart HTTP（8100）+ **git over SSH**（8102，demo 密钥 `demo/ssh/`）；授权开启（只读挂载 `demo/auth-demo.yaml`）；SQLite 元数据与 pack 分片持久化在 `banyan-data` 卷 |
| `banyan-web` | 8101 | 仓库管理与文件浏览（web/，零运行时依赖）；经 `BANYAN_URL` 内网调 banyan |

探活：`curl -u alice:demo http://localhost:8100/api/v1/repos`（匿名 401 即授权生效）。

## 2. demo 策略（demo/auth-demo.yaml）

用户 `alice` / `bob`（开发者）、`admin`（管理员），密码均为 `demo`：

| 规则 | 配置 | 效果 |
|---|---|---|
| 匿名一律拒绝 | — | git 面 401 + Basic challenge；RPC 面 401 |
| demo 的 `main`、`release` 带分支规则 | 演示种子建的规则，不在配置里（`banyan rule ls -R demo` 可见） | `main` 是缺省规则：库 owner（alice 经 `platform` 组、admin）直推，别的开发者经 merge request、合入要一个审批，谁都不能删；`release` 仅 merge request，直推一律拒（管理员除外），push 收 `ng` 加一句 `protected branch: open a merge request`（docs/design/branch-protection.md） |
| `/secret` 子树仅 admin 可进 | `subtree_access` | 其他人 clone/fetch 被拒（upload-pack permission denied）；`ls-remote` 与 push 同样被拒（403 permission denied，docs/gateway/authorization.md §2d） |
| `refs/heads/<user>/*` 个人分支 | 约定（docs/gateway/authorization.md §3） | 仅本人 + admin 可见/可推 |
| 其余 | — | 认证用户可读可推；首次 push 自动建仓（门禁 = push 权） |

## 3. 走查：git 面（8100）

```bash
U=localhost:8100/r/demo.git          # host+path，不带 scheme，便于内嵌凭证

# ① 匿名被拒（credential.helper= 防止宿主机缓存凭证静默补位，见 §6）
git -c credential.helper= ls-remote http://$U          # → 401 / 认证提示

# ② admin 直推 main（demo 的 main 带缺省规则，管理员在规则之上；alice 是
#    platform 组的 owner，也直推得）。release 仅 merge request，alice 被规则拦下
git init -b main demo && cd demo && echo hello > README.md
git add . && git commit -m init
git push http://admin:demo@$U main
git push http://alice:demo@$U main:release              # → ! [remote rejected] main -> release (protected branch: open a merge request)

# ③ 个人分支可见性 —— monorepo 分支过多的解法
git checkout -b alice/feat && echo wip >> README.md
git commit -am wip && git push http://alice:demo@$U alice/feat
git ls-remote http://alice:demo@$U                     # main + alice/feat
git ls-remote http://bob:demo@$U                       # 只有 main
git ls-remote http://admin:demo@$U                     # admin 全可见（运维巡检设计）

# bob 视角：从干净克隆验证（对象不在本地，请求才是真的）
cd .. && git clone http://bob:demo@$U bob && cd bob
git fetch http://bob:demo@$U $(git -C ../demo rev-parse alice/feat)
                                                       # → not our ref：裸 OID 也取不走
git checkout -b alice/evil && git commit --allow-empty -m x
git push http://bob:demo@$U alice/evil                 # → 冒名推他人命名空间被拒
cd ../demo

# ④ 目录粒度 + 子树即仓库（docs/gateway/git-compat.md）
git checkout main && mkdir secret && echo key > secret/key
git add . && git commit -m secret && git push http://admin:demo@$U main
cd .. && git clone http://admin:demo@$U/tree/secret && cd secret
git log --oneline | head -3 && git fsck                # 子树投影 = 独立完整仓库
cd .. && git clone http://bob:demo@$U/tree/secret      # → permission denied（/secret 仅 admin）
```

要点：可见性过滤发生在**广告**（v1 info/refs 与 v2 ls-refs 同一份过滤），但
不依赖广告防绕过——fetch 的 want 覆盖检查对**可见 tips** 计算，他人个人分支
可达的对象按裸 OID 也取不走；push 逐 ref 检查，越权请求不改动任何 ref。

### 3b. 走查：SSH 面（8102，公钥认证）

demo 自带一次性密钥（`demo/ssh/<user>`，公钥已配进 `auth.keys`；勿复用）。
命令在 banyan 仓库根目录执行（密钥相对路径 `demo/ssh/`），沿用 §3 的 demo 仓库：

```bash
SU=localhost:8102/r/demo.git      # SSH 面：ssh://user@host/path
KEY() { echo "ssh -i demo/ssh/$1 -o IdentitiesOnly=yes -o StrictHostKeyChecking=accept-new"; }

# 认证即身份：同一人 HTTP 与 SSH 看到的完全一致
git -c core.sshCommand="$(KEY alice)" ls-remote ssh://alice@$SU   # main + alice/feat
git -c core.sshCommand="$(KEY bob)"   ls-remote ssh://bob@$SU     # 只有 main

# 克隆（v0）→ bob 先有一份旧 main → admin 推进 → bob fetch（多轮 have 协商）
git -c core.sshCommand="$(KEY bob)" clone -q ssh://bob@$SU sshc
echo via-ssh >> sshc/README.md && git -C sshc commit -qam via-ssh
git -C sshc -c core.sshCommand="$(KEY admin)" push -q ssh://admin@$SU main   # 管理员在规则之上（注意换 admin@ URL）
git -C sshc -c core.sshCommand="$(KEY bob)" fetch -q && \
  git -C sshc log --oneline origin/main | head -2

# v2 命令会话（GIT_PROTOCOL env 协商入口）
git -c protocol.version=2 -c core.sshCommand="$(KEY alice)" ls-remote ssh://alice@$SU

# 越权：bob 把自己的提交推进 alice 的命名空间
git -C sshc -c core.sshCommand="$(KEY bob)" push ssh://bob@$SU main:alice/evil
                                                                   # → ! [remote rejected] (permission denied)

# 未授权密钥在握手层即被拒（identity 解不出 → 连接拒绝）
ssh-keygen -q -t ed25519 -N "" -f /tmp/stray
git -c core.sshCommand="ssh -i /tmp/stray -o IdentitiesOnly=yes -o StrictHostKeyChecking=no" \
  ls-remote ssh://alice@$SU                                       # → Permission denied (publickey)
```

首次连接会提示未知 host key（`accept-new` 自动接受；指纹在
`docker logs banyan | grep "host key"`）。协议语义与 HTTP 的差异仅在
v0 协商应答轮次（docs/gateway/git-compat.md §7b）。

## 4. 走查：Web（8101）

- 登录（alice / bob / admin，密码 demo）——凭证经 `/api/v1/auth/login`
  单源校验，Web 自身不存密码表；
- 仓库列表 + 建仓表单（POST `/api/v1/repos`，走同一认证门）；
- 仓库页**分支列表 = 登录者视角**：alice 登录见 `alice/feat`，bob 登录不见
  ——与 git 客户端拿到的是同一份过滤广告（个人分支可见性最直观的演示）；
- 路径面包屑文件浏览 + blob 预览，`?ref=` 切分支；
- 边界（诚实清单，docs/gateway/authorization.md §5）：**分支**可见性在 Web 上是强制的（分支
  列表来自过滤广告）；**目录**级限制只在 git wire（clone `/tree/secret`
  → 403）——Web 文件浏览走 RPC 读面（仅认证门），demo 里 alice 页面上
  仍能看到 `/secret` 列表，这正是已登记的 M5 后续项；
- **web 层 = `banyand web`（Go，docs/web/web-layer.md）**：会话存数据库（表前缀
  `web_`），demo 里**与 gateway 共用同一个 sqlite**（`/var/lib/banyan/banyan.db`，
  WAL 多进程共用）——重启 web 容器会话与导入历史都在；
- **仓库导入**（侧栏 imports）：填源 URL（github.com / gitlab.com / 私有 GitLab
  或任意 git http URL）+ token，gateway 服务端 fetch。自举演示：先在
  tokens 页铸一个 write 级 PAT，再导入 `http://banyan:8080/r/<repo>.git` 到新名
  ——任务表会依次留下 409（重名）、401（凭证形态）、成功等真实历史；
- OAuth 登录（GitHub / GitLab 多实例）默认不开：给 web 容器配
  `BANYAN_OAUTH_PROVIDERS` 或挂 `/config/oauth-providers.json`，同时 gateway 侧
  换 `auth.oauth`（docs/gateway/authorization.md §8d）。

## 5. 数据持久化与清理

```bash
docker compose down        # 卷保留：再 up 数据还在（换策略文件也复用同一卷）
docker compose down -v     # 连 banyan-data 一起删 = 完全重置
```

## 6. 常见坑（实测记录）

| 症状 | 原因与处置 |
|---|---|
| 测匿名 401 却克隆成功 | 宿主机全局 `credential.helper=manager`（Windows 常见）静默补缓存凭证——命令加 `-c credential.helper=` |
| URL 不带凭证时命令"挂住" | git 交互式询问用户名密码——脚本场景加 `GIT_TERMINAL_PROMPT=0` |
| 首次 build 失败于 `go mod download` / `npm ci` | 默认源被墙——`--build-arg GOPROXY=…` / `NPM_REGISTRY=…`（§1）；集群 demo 的走查脚本自己 `--build`，构建参数传不进去，改用环境变量 `GOPROXY=… bash demo/cluster-demo.sh` |
| 8100 探测到"别的 banyan" | 集群 demo 等旧容器未清——`docker ps` 核对，`docker compose -f docker-compose.cluster.yml down -v` 后重试 |
| 改了 web 代码要重建 | `docker compose build --build-arg NPM_REGISTRY=… web && docker compose up -d web`——直接 `up -d --build web` 会连带重建 banyan（又需要 GOPROXY 镜像）；web 会话在内存，重建即全员登出 |

## 7. 本地开发（不经 Docker）

```bash
# 服务端：显式 flag 覆盖 YAML（默认 < -config < flags），root 落本地目录。
# 挂 demo 策略即有认证（正路）；裸跑无认证必须 -dev（docs/gateway/authorization.md §0：
# 生产缺省下无认证拒启，-dev 是显式开发模式）
go run ./cmd/banyand -config demo/auth-demo.yaml -listen 127.0.0.1:8097 -root ./demo-data
# 或免认证本地跑：
#   go run ./cmd/banyand -dev -listen 127.0.0.1:8097 -root ./demo-data

# Web：React SPA（vite 构建）+ 零依赖 Node 会话/代理 BFF
cd web && npm install && npm run build
BANYAN_URL=http://127.0.0.1:8097 PORT=3000 npm run bff
```
