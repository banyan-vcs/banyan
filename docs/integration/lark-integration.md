# 飞书 / Lark 集成指南（登录、通知、卡片上的批准）

> 定位：**面向接入者的操作手册**——把飞书（国内版）或 Lark（国际版）接进 banyan：
> 用飞书账号登录、合并请求的通知发进飞书、在群里的卡片上直接批准。只讲"怎么配、
> 怎么验、坏了怎么查"；设计与契约在
> [docs/gateway/authorization.md §8g](../gateway/authorization.md)、
> [docs/gateway/service-api.md §3.4 与 §3.5](../gateway/service-api.md)、
> [docs/web/web-layer.md §2a](../web/web-layer.md)、
> [docs/design/data-model.md §19 与 §20](../design/data-model.md)，本文不重复。

## 0. 形态与边界

```
浏览器 ─▶ 飞书授权页 ─code─▶ banyand web 回调 ─▶ 网关：code 换人 → 绑定表 → 账号 → banyan 会话
                                        └─ 还没有绑定时：/link-account 页（绑已有账号 / 建新账号）
合并请求事件 ─▶ notify_outbox ─▶ worker ─▶ 应用机器人（卡片、私聊）+ 群自定义机器人（文本）
群里卡片的「批准」 ══ 长连接 ══▶ banyand ─▶ 与 API 的批准同一道门
```

- **只要出站**：banyand 主动连飞书（`accounts.feishu.cn`、`open.feishu.cn` 的 443），
  回跳是浏览器连 banyand，卡片的点击走 banyand 自己拨出的 websocket——不开任何入站
  端口，内网部署可用。服务器完全不能出网才用不了；HTTP 调用认 `HTTPS_PROXY` 这类
  标准环境变量，经代理出网不用改代码。
- **一体化角色专属**：`banyand` 的一体化进程里同时有账号表、绑定表与通知队列；
  gateway/refs/storage 角色的元数据面没有这几张表，配了会拒绝启动。
- **一个应用身兼两职**：登录用的飞书应用就是发消息的机器人。私聊按 `open_id` 发，
  而 `open_id` 只在一个应用内有效，所以 `notify` 里的 `provider` 必须就是人们登录时
  绑定的那个应用。
- **不存飞书的 token**：换 code 后读一次用户信息，token 随即丢弃。会话是网关签发的
  banyan 令牌（12 小时，令牌表里可吊销），git 通道、CLI 登录照旧。
- **谁能进来**：飞书应用的可用范围内、能完成授权的人。首次登录时若还没有绑定，
  「关联账号」页上既能绑定已有账号（要输密码），也能新建账号——`auto_register`
  开或不开都是如此，开的只是省掉这一页。要收窄入口，在飞书后台设应用的可用范围。

## 1. 飞书后台要配的

| 项 | 在哪 | 填什么 |
|---|---|---|
| 企业自建应用 | 开发者后台 → 创建企业自建应用 | 记下 **App ID** 与 **App Secret** |
| 机器人能力 | 应用能力 → 机器人 | 添加；通知与卡片批准都要它 |
| 权限 | 权限管理 | `im:message:send_as_bot`（以应用身份发消息）。想让新账号的用户名取工号（`user_id`）再加 `contact:user.employee_id:readonly`，并写进配置的 `scopes` |
| 重定向 URL | 安全设置 → 重定向 URL | `https://<控制台地址>/auth/callback`。控制台地址是 `banyand web` 对外的源；带反向代理前缀（`-base-path`）时一并带上。所有 provider 共用这一个地址 |
| 事件与回调 | 事件与回调 → 订阅方式 | 选「使用长连接接收事件」。**保存前 banyand 要已经启动**——先起服务再去保存（只在要卡片批准时需要） |
| 版本与可用范围 | 版本管理与发布 | 发布一个版本，设可用范围。可用范围就是能登录的人群 |
| IP 白名单 | 安全设置 | 开了就把 banyand 的出口 IP 加进去；不开不用管 |

## 2. banyand 配置

```yaml
web_url: https://git.example.com        # 控制台的对外地址：卡片上的「查看」开它下面的页面

auth:
  sso:
    - id: feishu                        # 缺省取 kind；下面 notify 的 provider 引用它
      kind: feishu
      app_id: "cli_xxx"
      app_secret: "<App Secret>"
      # label: "飞书登录"               # 登录按钮上的名字，缺省 "Feishu · 飞书"
      # scopes: [contact:user.employee_id:readonly]
      # auto_register: false            # true = 首登直接建号，跳过「关联账号」页
      # username_from: user_id          # 新账号的用户名先取哪个字段：user_id | name | email
      # base_url: https://open.larksuite.com   # Lark 租户填这个；缺省 open.feishu.cn

notify:
  sinks:
    - kind: feishu_app                  # 应用机器人：卡片；私聊发给人绑定时的 open_id
      provider: feishu
      chat_id: oc_xxx                   # 打开/合并的卡片发到这个群；不填只私聊
    - kind: feishu_webhook              # 群自定义机器人：纯文本
      url: https://open.feishu.cn/open-apis/bot/v2/hook/xxx
      secret: "..."                     # 机器人开了签名校验时填
  card_actions: true                    # 新建卡片带「批准」按钮，并起长连接（§4）
  poll_interval_sec: 2                  # 缺省 2
```

- **密钥**：`app_secret`、webhook 的 `secret` 与 url 只放不入库的本地配置文件。启动日志
  与 `banyan notify ls` 里都不出现——应用机器人的 sink 名是 provider，webhook 的 sink 名
  是 url 的短摘要。
- **校验**（配错即拒启）：`kind` 只认 `feishu`；`app_id` 与 `app_secret` 必填；id 重复拒；
  与 `auth.remote`、`auth.upstream`、`auth.gitlab_sso`、`auth.oauth` 互斥；可与
  `auth.users` 并存——配置文件里的账号照样能登录、也能被绑定，但新建的账号不会取它们的
  名字。`notify` 与 `auth.sso` 都只在一体化角色生效；`card_actions` 要至少一个
  `feishu_app` sink；一个 provider 至多一个应用 sink，一个 url 至多一个 webhook。
- **只登录，或只要群里的文本**：不写 `notify` 就是只登录。应用机器人 sink 必须引用
  `auth.sso` 里的一个 provider——配了它，登录按钮就在登录页上；只想要群消息而不开
  登录，用 `feishu_webhook`（它不需要 `auth.sso`）。

## 3. 登录

浏览器点登录页上的「飞书登录」→ 飞书授权页（带 PKCE 与 state）→ 回调把 code 交给网关
→ 网关以 code 换人。之后三条出路：

| 情形 | 结果 |
|---|---|
| 这个人已绑定某个账号 | 直接进控制台，会话给这个账号 |
| 没有绑定，且 `auto_register: true` | 新建账号并绑定，直接进控制台 |
| 其余 | 落到「关联账号」页：绑定已有账号（输它的密码）或新建账号（取建议的用户名，或自己起一个） |

- **用户名**：候选依次是 `user_id`、邮箱 `@` 前的部分、ASCII 写的名字、`en_name`、
  `open_id`（`username_from` 可把 email 或 name 提前），清洗成小写字母、数字与 `._-`。
  已有账号与配置账号的名字都算被占：撞上就换下一个候选，绝不并进已有账号；全被占时
  页面只给「绑定已有账号」一条路。自己起的名字走同一条规则：小写字母、数字、点、
  下划线、短横线，首尾不加点或短横线。
- **会话**：12 小时，域跟随账号——管理员的账号拿到 admin 域，其余 write。
- **新账号没有可用密码**：密码是随机值、本人不知道。要走密码（git over HTTP 等）由
  管理员 `banyan user reset-password <name>`（authorization.md §2a）。
- **绑定与解绑**：控制台个人设置页的「关联账号」区；或命令行
  `banyan user sso link <provider>`（打印一个地址，在已登录的浏览器里打开才绑得上）、
  `banyan user sso ls`、`banyan user sso unlink <provider>`。一个账号在一个 provider 上
  只有一条绑定。绑定这一趟不会被 `auto_register` 建号——网关只答票据，绑到发起的
  账号上。

## 4. 通知

合并请求的六件事在处理器写完之后排进 `notify_outbox`，同进程的 worker 投递。消息在
入队时渲染定稿。

| 事件 | 群（`chat_id`，webhook 也收） | 私聊（应用机器人） |
|---|---|---|
| 打开 `mr.created` | 卡片 | — |
| 批准 `mr.approved` | — | 作者 |
| 评审 `mr.reviewed` | — | 作者 |
| 评论 `mr.commented` | — | 作者；回复一条评论时再给被回复的人 |
| 合并 `mr.merged` | 卡片 | 作者 |
| 关闭 `mr.closed` | — | 作者 |

操作者本人不收；没绑定这个应用的人收不到私聊（找不到他的 `open_id`），群消息照发。

- **卡片**：标题 `!<iid> 标题`（目录里的请求是 `/<目录>!<iid>`，与控制台列表同一叫法），
  正文是谁做了什么、仓库与分支、引用的评论或评审，按钮「查看」开 `web_url` 下的合并
  请求页。群自定义机器人只收纯文本，中英各一句里取中文那句。
- **投递**：worker 每 `poll_interval_sec` 取一次到期行，同一收件人两条消息间隔 ≥250ms。
  飞书答瞬态（网络、5xx、限频码）按 30s 起倍增退避、封顶 10 分钟，入队满一天仍失败才
  `dead`（`last_error` 写明）；答永久错误立刻 `dead`；一个 sink 在一轮里没应答，它余下的行
  不再逐个去叫、也不计尝试。应用机器人带
  行 id 当 `uuid`，飞书一小时内去重——重复投递不会发两遍；webhook 没有去重。终态行
  留一周供查看。
- **卡片上的批准**（`card_actions: true`）：群里的新建卡片多一个「批准」按钮。点下去，
  回调经长连接回到 banyand：点的人 → 他在这个应用上的绑定 → 账号；过与
  `POST …/approve` 相同的门（请求所在目录的 push 权限；作者不能批准自己的票），再走
  同一个批准；结果是卡片上的 toast——成功，或是拒绝的理由。没开 `card_actions` 就
  不拨长连接、按钮不出现。长连接每个应用 sink 一条，日志记 up / dropped / reconnected
  / closed。

## 5. 验证

1. 起服务，日志里找这几行：
   `auth: sso providers feishu (…)`、`notify: sinks feishu:feishu, webhook:…`
   （开了 `card_actions` 还有 `notify: feishu's long link is up (…)`）。
2. 控制台登录页出现「飞书登录」按钮；点它，到飞书的授权页，回来已登录——或者落到
   「关联账号」页，绑定或建号后进控制台。
3. `banyan user sso ls`：一行 `feishu  feishu  <label>  <你的飞书名字>`。
4. `banyan notify test` 答 `queued 1`，飞书里收到测试卡片；`banyan notify ls`（管理员）
   里那一行是 `sent`。
5. 开一张合并请求，群里收到卡片；在别人的票下评论，作者收到私聊。
6. 点卡片上的「批准」，toast 说「已批准 <repo>!<iid>」，票上多一个批准。

## 6. 排错

| 现象 | 多半是 | 怎么办 |
|---|---|---|
| 登录页没有飞书按钮 | 配置没生效，或进程不是一体化角色 | 看 `/api/mode` 的 `providers`；看启动日志有没有 `auth: sso providers` |
| 飞书说 redirect_uri 不合法 | 安全设置里没加白，或回调地址与加白的不一致（反向代理改写了 Host / 协议） | 加白 `https://<控制台地址>/auth/callback`；代理要透传原 Host 与 `X-Forwarded-Proto`，或 `banyand web -public-url https://<控制台地址>` 把回调地址钉死 |
| 回到登录页，说提供方没应答 | 出网被挡、`base_url` 填错 | 从服务器 `curl https://open.feishu.cn`；Lark 租户填 `https://open.larksuite.com` |
| 回到登录页，说提供方拒了 | `app_secret` 不对、code 过期或被复用 | 核对 App Secret（后台重置过就要换新值并重启） |
| 「关联账号」页说过期了 | 停留超过 10 分钟 | 重新登录一次 |
| `notify ls` 里 `dead`，带 230013 | 收件人不在机器人的可用范围 | 后台把人加进可用范围，`banyan notify requeue <id>` 把这行放回队列（`--all` 放回全部 dead 行） |
| `dead`，带 230027 或 99991672 | 应用缺 `im:message:send_as_bot` | 权限管理里开通并发布版本，再 `requeue` |
| `dead`，带 230029 | 收件人已离职 | 无需处理 |
| `dead`，带 99991401 | 应用开了 IP 白名单，banyand 的出口 IP 不在其中 | 加白出口 IP，再 `requeue` |
| 一直 `pending` | 飞书限频或网络不通 | 看 `last_error`；应用凭证被判作废（99991663、99991665）时客户端会自动换新重发一次，仍不行就核对 `app_secret`。入队满一天还没送到的行转 `dead`，修好后 `requeue` |
| 日志一直 `long link dropped; reconnecting` | 长连接拨不出去：出网被挡、应用凭据不对，或后台还没保存「长连接」 | SDK 每 2 分钟重试；核对凭据与出网；保存设置时服务要先在线 |
| 点卡片上的按钮没反应 | `card_actions` 没开、长连接没起来，或后台的订阅方式不是长连接 | 看 §1 的「事件与回调」与启动日志 |
| toast 说「先绑定账号再点」 | 点的人没绑这个应用 | `banyan user sso link feishu` |

## 7. Lark 国际版

同一个应用模型，域名不同：`base_url: https://open.larksuite.com`（换 token 与授权页
自动落到 `accounts.larksuite.com`），`label` 写清是 Lark。其余配置与流程一字不差。

## 8. 范围

- **没在真实租户上验过**：卡片的 JSON 形状、按钮的 url、长连接的握手是照官方文档与
  SDK 源码写的，在本地桩上走通了往返；飞书真渲染没看过。第一次真机接入请把 §5 走
  一遍。
- **集群角色不支持**：见 §0。
- **通知只覆盖合并请求的六件事**；受保护分支的被拒推送、成员变更等不发。
- **企业微信另有一篇**：[wecom-integration.md](wecom-integration.md)——同一套骨架（绑定表 +
  队列），登录入口与消息面不同，卡片上的「批准」在它那里是群消息里的一条链接。
