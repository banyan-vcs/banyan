# 企业微信集成指南（登录、通知、卡片上的批准入口）

> 定位：**面向接入者的操作手册**——把企业微信接进 banyan：用企业微信账号登录、
> 合并请求的通知发进企业微信、从卡片上的链接批准。只讲"怎么配、怎么验、坏了怎么查"；
> 设计与契约在
> [docs/gateway/authorization.md §8h](../gateway/authorization.md)、
> [docs/gateway/service-api.md §3.4](../gateway/service-api.md)、
> [docs/web/web-layer.md §2a](../web/web-layer.md)、
> [docs/design/data-model.md §19 与 §20](../design/data-model.md)，本文不重复。

## 0. 形态与边界

```
浏览器 ─▶ 企业微信登录页（扫码 / 桌面端快速登录）─code─▶ banyand web 回调 ─▶ 网关：code 换成员 → 绑定表 → 账号 → banyan 会话
企业微信内置浏览器 ─▶ 网页授权（免扫码）─────────────────┘                └─ 还没有绑定时：/link-account 页（绑已有账号 / 建新账号）
合并请求事件 ─▶ notify_outbox ─▶ worker ─▶ 应用消息（模板卡片，私聊）+ 群机器人 webhook（markdown）
群消息里的「批准」 ─▶ 打开控制台的请求页（?approve=1）─▶ 读者确认一下 ─▶ 与页面上同一个批准
```

- **只要出站**：banyand 主动连企业微信（`qyapi.weixin.qq.com`、`login.work.weixin.qq.com`、
  `open.weixin.qq.com` 的 443）；回跳是读者的浏览器连 banyand；卡片上的按钮与群消息里
  的链接都是读者的浏览器打开的网页——**不开任何入站端口**。HTTP 调用认 `HTTPS_PROXY`
  这类标准环境变量，经代理出网不用改代码。
- **两处与企业微信侧有关的前提**（§1）：控制台要有一个**域名**（可信域名不能是 IP），
  以及 banyand 的**出口公网 IP 要固定**（企业可信 IP）。
- **一体化角色专属**：`banyand` 的一体化进程里同时有账号表、绑定表与通知队列；
  gateway/refs/storage 角色的元数据面没有这几张表，配了会拒绝启动。
- **一个自建应用身兼两职**：登录用的应用就是发应用消息的那个。私聊按 `userid` 发，
  所以 `notify` 里的 `provider` 必须就是人们登录时绑定的那个应用；应用的可见范围
  决定谁能收到消息。
- **不存企业微信的 token**：换 code 时读一次成员，应用凭证只在进程里缓存两小时。
  会话是网关签发的 banyan 令牌（12 小时，令牌表里可吊销），git 通道、CLI 登录照旧。
- **谁能进来**：企业里能完成登录的成员。首次登录时若还没有绑定，「关联账号」页上既能
  绑定已有账号（要输密码），也能新建账号——`auto_register` 开或不开都是如此，开的
  只是省掉这一页。要收窄入口，在企业微信后台设应用的可见范围。
- **卡片上的批准是链接，不是回调**：企业微信应用的按钮要回调到服务端，必须有一个
  企业微信服务器能访问到的回调地址——那是入站。banyand 不走这条路：「批准」链接打开
  控制台的请求页，读者确认一下即批准，用的还是他自己的会话与权限。

## 1. 企业微信后台要配的

| 项 | 在哪 | 填什么 |
|---|---|---|
| 自建应用 | 管理后台 → 应用管理 → 自建 → 创建应用 | 记下 **AgentId** 与 **Secret**；企业的 **CorpID** 在「我的企业」页 |
| 可见范围 | 应用 → 可见范围 | 能收应用消息的成员与部门。不在可见范围的人收不到私聊（§6 的 `invaliduser`） |
| 企业可信 IP | 应用 → 开发者接口 → 企业可信 IP | banyand 的**出口公网 IP**（经 NAT/代理出去的就是那个出口），要固定。新自建应用必配，不配所有接口都答 60020 |
| 可信域名 | 应用 → 开发者接口 → 网页授权及 JS-SDK（登录的授权回调域也以它为准） | 控制台的**域名**（不带协议头；带端口时一并写）。**保存时企业微信要能取到 `https://<域名>/WW_verify_xxx.txt`**：把这个文件放到控制台的根路径下，让公网访问到一次，通过后可以撤掉。之后登录只校验域名匹配 |
| 群机器人 | 群设置 → 群机器人（「消息推送」）→ 添加 | 记下 webhook 地址（`https://qyapi.weixin.qq.com/cgi-bin/webhook/send?key=…`）。它就是凭据，别外传 |
| 客户端内免扫码 | — | 不用配：在企业微信的内置浏览器里打开控制台，登录自动走网页授权 |

## 2. banyand 配置

```yaml
web_url: https://git.example.com        # 控制台的对外地址：卡片与群消息里的链接开它下面的页面

auth:
  sso:
    - id: wecom                        # 缺省取 kind；下面 notify 的 provider 引用它
      kind: wecom
      corp_id: "ww_xxx"
      corp_secret: "<应用的 Secret>"
      agent_id: 1000002                # 应用的 AgentId，正整数
      # label: "企业微信登录"           # 登录按钮上的名字，缺省 "WeCom · 企业微信"
      # auto_register: false           # true = 首登直接建号，跳过「关联账号」页
      # username_from: userid          # 新账号的用户名先取哪个字段：userid | alias | name

notify:
  sinks:
    - kind: wecom_app                  # 应用消息：模板卡片，私聊发给人绑定时的 userid
      provider: wecom
    - kind: wecom_webhook              # 群机器人：markdown
      url: https://qyapi.weixin.qq.com/cgi-bin/webhook/send?key=xxx
  poll_interval_sec: 2                 # 缺省 2
```

- **密钥**：`corp_secret` 与 webhook 的 url 只放不入库的本地配置文件。启动日志与
  `banyan notify ls` 里都不出现——应用消息的 sink 名是 provider，webhook 的 sink 名是
  url 的短摘要。
- **校验**（配错即拒启）：`kind` 只认 `wecom`；`corp_id`、`corp_secret` 必填，
  `agent_id` 要是正整数；id 重复拒；与 `auth.remote`、`auth.upstream`、
  `auth.gitlab_sso`、`auth.oauth` 互斥；可与 `auth.users` 并存。`notify` 与 `auth.sso`
  都只在一体化角色生效；应用 sink 的 `provider` 必须是一个 `kind: wecom` 的
  `auth.sso` provider；`wecom_webhook` 不带 `secret`（企业微信的群机器人没有签名校验，
  url 就是凭据）；一个 provider 至多一个应用 sink，一个 url 至多一个 webhook。
- **只登录，或只要群里的消息**：不写 `notify` 就是只登录。只想要群消息而不开登录，用
  `wecom_webhook`（它不需要 `auth.sso`）。`card_actions` 是飞书的开关，与企业微信无关。

## 3. 登录

浏览器点登录页上的「企业微信登录」→ 企业微信的登录页（`login_type=CorpApp`、企业的
CorpID、应用的 AgentId、回调地址与一个 state）→ 回调把 code 交给网关 → 网关以 code
换成员（`auth/getuserinfo` 的 `userid`），再读一次通讯录拿显示名。在企业微信的内置
浏览器里打开的，改走网页授权（`snsapi_base`），不扫码。之后三条出路：

| 情形 | 结果 |
|---|---|
| 这个人已绑定某个账号 | 直接进控制台，会话给这个账号 |
| 没有绑定，且 `auto_register: true` | 新建账号并绑定，直接进控制台 |
| 其余 | 落到「关联账号」页：绑定已有账号（输它的密码）或新建账号（取建议的用户名，或自己起一个） |

- **用户名**：候选依次是 `userid`（折成小写）、别名 `alias`、ASCII 写的名字
  （`username_from` 可把 alias 或 name 提前），清洗成小写字母、数字与 `._-`。已有账号与
  配置账号的名字都算被占：撞上就换下一个候选，绝不并进已有账号；全被占时页面只给
  「绑定已有账号」一条路。自己起的名字走同一条规则：小写字母、数字、点、下划线、
  短横线，首尾不加点或短横线。
- **会话**：12 小时，域跟随账号——管理员的账号拿到 admin 域，其余 write。
- **新账号没有可用密码**：密码是随机值、本人不知道。要走密码（git over HTTP 等）由
  管理员 `banyan user reset-password <name>`（authorization.md §2a）。
- **绑定与解绑**：控制台个人设置页的「关联账号」区；或命令行
  `banyan user sso link wecom`（打印一个地址，在已登录的浏览器里打开才绑得上）、
  `banyan user sso ls`、`banyan user sso unlink wecom`。一个账号在一个 provider 上只有
  一条绑定。绑定这一趟不会被 `auto_register` 建号——网关只答票据，绑到发起的账号上。
- **不是企业成员的人**：扫码的是企业外的人时，企业微信只回一个 openid、没有 userid，
  登录被拒（`SSO_DENIED`），不会建号。

## 4. 通知

合并请求的六件事在处理器写完之后排进 `notify_outbox`，同进程的 worker 投递。消息在
入队时渲染定稿。

| 事件 | 群（`wecom_webhook`，markdown） | 私聊（`wecom_app`，模板卡片） |
|---|---|---|
| 打开 `mr.created` | 带 «查看» 与 «批准» 两个链接 | — |
| 批准 `mr.approved` | — | 作者 |
| 评审 `mr.reviewed` | — | 作者 |
| 评论 `mr.commented` | — | 作者；回复一条评论时再给被回复的人 |
| 合并 `mr.merged` | 带 «查看» 链接 | 作者 |
| 关闭 `mr.closed` | — | 作者 |

操作者本人不收；没绑定这个应用的人收不到私聊，群消息照发。

- **卡片**（应用消息，`button_interaction`）：标题 `!<iid> 标题`（目录里的请求是
  `/<目录>!<iid>`，与控制台列表同一叫法），第二行是谁做了什么，再往下是仓库与分支、
  引用的评论或评审；按钮 «查看» 与整张卡片都开 `web_url` 下的合并请求页。
- **群消息**：markdown——加粗的标题、谁做了什么、仓库与分支、引用的评论，末尾是链接。
  打开事件的文案多一个 «批准»：它是 `<请求页>?approve=1`。
- **卡片链接上的批准**：读者点 «批准»，控制台打开这张请求并问一次"批准 ！<iid>？"，
  确认即走页面上原有的批准（作者的票不能自批、已关闭的票、已批准过的都只打开页面）。
  读者要有控制台的会话——没有就先登录，登录后回到这张请求；权限与 `POST …/approve`
  完全相同。
- **投递**：worker 每 `poll_interval_sec` 取一次到期行，同一收件人两条消息间隔 ≥250ms。
  企业微信答瞬态（网络、5xx、-1 系统繁忙、45009 频率限制）按 30s 起倍增退避、封顶
  10 分钟，入队满一天仍失败才 `dead`（`last_error` 写明）；答永久错误立刻 `dead`。应用
  消息带行 id 当 `task_id` 并开重复
  检查（30 分钟内同一行只发一次，重试不会发两遍）；回包 `invaliduser` 或
  `unlicenseduser` 点名收件人（不在可见范围、已离职、没有接口许可）算永久失败。一个
  sink 在一轮里没应答，它余下的行不再逐个去叫、也不计尝试。应用凭证被企业微信判作废
  （42001、40014）时丢缓存换新重发一次。终态行留一周供查看。
- **企业微信那头的限额**：每个成员每分钟 30 条、每小时 1000 条，超了**静默丢弃不报错**；
  群机器人每分钟 20 条，超了答 45009。

## 5. 验证

1. 起服务，日志里找这两行：`auth: sso providers wecom (…)`、
   `notify: sinks wecom:wecom, webhook:…`。
2. 控制台登录页出现「企业微信登录」按钮。浏览器里点它，到企业微信的扫码页（桌面端
   登录着企业微信时可直接快速登录），回来已登录——或者落到「关联账号」页，绑定或建号
   后进控制台。在企业微信的内置浏览器里打开，不扫码直接回来。
3. `banyan user sso ls`：一行 `wecom  wecom  <label>  <你的企业微信名字>`。
4. `banyan notify test` 答 `queued 1`，企业微信里收到应用的测试卡片；`banyan notify ls`
   （管理员）里那一行是 `sent`。
5. 开一张合并请求，群里收到 markdown；在别人的票下评论，作者收到一张卡片。
6. 点群消息里的 «批准»：控制台打开这张请求、问一次，确认后票上多一个批准。

## 6. 排错

| 现象 | 多半是 | 怎么办 |
|---|---|---|
| 登录页没有企业微信按钮 | 配置没生效，或进程不是一体化角色 | 看 `/api/mode` 的 `providers`；看启动日志有没有 `auth: sso providers` |
| 企业微信登录页说域名不一致（-31020、-31039） | 可信域名没配，或与控制台地址不一致（端口也算） | 配可信域名；反向代理要透传原 Host 与 `X-Forwarded-Proto`，或 `banyand web -public-url https://<控制台地址>` 把回调地址钉死 |
| 配可信域名时校验文件取不到 | `WW_verify_xxx.txt` 不在域名根下，或公网访问不到 | 临时把那一个文件暴露出去，通过后撤掉 |
| 所有接口都答 60020 | 「企业可信 IP」没配，或出口 IP 变了 | 配固定的出口 IP |
| 回到登录页，说提供方拒了 | `corp_secret`、`agent_id` 不对，code 过期或被复用，或登录的不是企业成员 | 核对 Secret 与 AgentId（后台重置过 Secret 就要换新值并重启）；日志里有企业微信的码 |
| 回到登录页，说提供方没应答 | 出网被挡，或企业微信繁忙 | 从服务器 `curl https://qyapi.weixin.qq.com`；稍后再试 |
| 「关联账号」页说过期了 | 停留超过 10 分钟 | 重新登录一次 |
| `notify ls` 里 `dead`，带 81013、invaliduser 或 unlicenseduser | 收件人不在应用的可见范围、已离职，或没有接口许可 | 后台把人加进可见范围、给他许可，`banyan notify requeue <id>` 把这行放回队列（`--all` 放回全部 dead 行） |
| `dead`，带 60011、48002 或 301002 | 应用缺接口权限，或凭证不是这个应用的 | 核对应用与权限，再 `requeue` |
| 改过帐号的成员再登录落到「关联账号」页，发给他的私聊 `dead`（60111） | 企业微信那头改了他的帐号（userid），绑定表记的是旧值 | 他用原账号登录，个人页解绑后重新关联；`dead` 的行 `banyan notify requeue <id>` |
| 一直 `pending` | 企业微信限流（45009）或系统繁忙（-1） | 看 `last_error`；应用凭证被作废（42001、40014）时客户端会自动换新重发一次，仍不行就核对 Secret。入队满一天还没送到的行转 `dead`，修好后 `requeue` |
| 群消息少了几条，没有报错 | 超过群机器人每分钟 20 条，或成员每分钟 30 条 | 企业微信静默丢弃，降频 |
| 点 «批准» 只打开了页面 | 请求已关闭、你已批准过、是自己的票，或当时没登录（登录后回到请求页再点一次） | — |

## 7. 范围

- **没在真实企业上验过**：卡片的 JSON 形状、markdown 的子集、登录页的参数是照官方文档
  写的，在本地桩上走通了往返；企业微信真渲染没看过。第一次真机接入请把 §5 走一遍。
- **卡片内直接批准没做**：企业微信应用的按钮回调需要一个对它可达的回调地址（入站）；
  能暴露一条路径的部署可以后续再加。「智能机器人」的长连接不走的缘故是它要求用户先
  给机器人发过消息才能主动推送，不适合通知。
- **客户端内的敏感信息授权没做**：`snsapi_privateinfo`（成员确认后给邮箱、手机）没接；
  新建的自建应用从通讯录也读不到邮箱，所以新账号的用户名只从 userid、alias、name 里取。
- **群消息只走 webhook**：应用群聊会话（`appchat`）没接。
- **集群角色不支持**：见 §0。
- **通知只覆盖合并请求的六件事**；受保护分支的被拒推送、成员变更等不发。
