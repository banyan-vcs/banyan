# 分支保护

> 2026-12-05 设计稿。参考 GitHub 的分支保护，取代 [merge-requests.md](merge-requests.md) §3
> 的"分支保护三档"。设计对过三轮，取舍已定（§10）；实现按 §11 的切片逐个
> 进行，已落地：第 1 片（T160）、第 2 片（T161）、第 3 片（T162）、第 4 片（T163、
> T164）、第 5 片（T165）、第 6 片（T166）、第 7 片（T167）、第 8 片（T168）、
> 第 9 片（T169）、第 10 片（T170）——十片都已落地。子仓的分支面与 merge
> request 见 [subtree-parity.md](subtree-parity.md)。

merge request 落地时带进来的分支保护只有两档：`protected` 是一条记录，没有执法点；
`merge-request-only` 才真拦人。部署级清单 `auth.protected_branches` 又在策略层另行
保护一批分支名，两边的语义并不一致（[authorization.md](../gateway/authorization.md)
§5）。这份设计把保护收拢到一个模型上：规则是唯一的机制，谁可以改、谁可以删、能不能
改写历史各自独立配置，新仓库默认没有规则。

归属 gateway 面（`/api/v1`），与 merge request 同一处执法：规则读 meta 本面，不走快照
同步。

## 0. 目标

- 新建仓库默认不加保护。
- 给分支加上保护之后，缺省是库 owner 可以直接改，但不能移除 commits；其他人经
  merge request 合入。
- 子项独立可配：删除可以放开给库 owner 或开发者，直推可以放开给开发者（两者同时放开
  给开发者时，不许改写的分支开发者删不了，见 §2）。

不在本轮范围内的见 §12。

## 1. 档位

规则里出现的"谁"只有三档：

| 档位 | 是谁 |
|---|---|
| 服务管理员 | 部署管理员：`auth.admins`、账号表的 admin 旗标、console 快照的 Admins。超级权限，不受任何规则约束，可以改任何仓的规则 |
| 库 owner | 成员账本里 rank 为 owner 的成员，直系或经组继承（[data-model.md](data-model.md) §16），加上仓库记录上的 owner，也就是建仓时记下的那个人（§6） |
| 开发者 | rank 为 developer 及以上。没有成员行的仓库不受管，策略放行的写者都算开发者 |

"developer 可…"包含库 owner，"owner 可…"只有库 owner。

档位里只有"是不是库 owner"需要新东西，由策略栈回答，执法点不自己去翻账本：成员
账本在 MemberPolicy 手里，console 拓扑的角色在 UpstreamPolicy 的快照里，两者不是
一回事。做法是给 `auth.Service` 加一个可选接口，回答某身份是不是某仓的库 owner，
各装饰器透传。"是不是开发者"沿用策略层在该锚点的放行（`CanPush`，分支名传空），
令牌域、成员门、子树访问规则都在那一处裁过。集群网关的元数据面是 `RemoteMeta`，
今天不实现 `MemberStore`，要补一个按仓问 owner 的 RPC。规则本身在每次写入时现读。

三条后果要一起处理：

- 成员表与组员表的写门槛现在是写权限级（data-model.md §16："写走 write-rank"），
  任何开发者都能把任何人写成任何仓的 owner。库 owner 一旦有了改规则、直推受保护
  分支的权力，这道门必须收紧为库 owner 或服务管理员；没有 owner 的仓只有服务管理员
  能动。
- 服务管理员穿过 `merge-request-only`。现状是连 admin 也拦；新模型下它是
  `direct_push: none`，管理员照例放行。演示种子的 README 有一句"试着推 release，看
  规则怎么拦你"，要跟着改。
- 没有成员行的仓库今天没有库 owner，缺省规则下只有服务管理员能改、能设规则，建仓者
  自己也保护不了自己的仓。所以仓库记录上加一个 owner 字段，见 §6。

## 2. 规则模型

规则键从 `(repo, branch)` 变为 `(repo, anchor, branch)`，anchor 是根 `/` 或子树路径
`/src`。一行是一条规则，四个字段各自独立：

| 字段 | 取值 | 缺省 | 对应的 GitHub 设置 |
|---|---|---|---|
| `direct_push` | `owner` / `developer` / `none` | `owner` | Require a pull request before merging，连同 Do not allow bypassing |
| `delete` | `none` / `owner` / `developer` | `none` | Allow deletions（这里多一档） |
| `force_push` | 是否允许非快进更新 | `false` | Allow force pushes |
| `approvals` | 合入该分支所需的审批数，0–9 | `1` | Required approvals |

缺省值合起来就是 §0 的第二条：owner 直推、禁删、禁改写、合入要一个审批。作者不能批
自己的 merge request（服务端已经拦），所以缺省下一个 merge request 至少要有第二个人
批过。

`approvals` 对所有合入该分支的 merge request 生效，与 `direct_push` 无关。分支名按
全名精确匹配，没有通配。

四个字段各自独立，只有删除多问一句（2026-12-10，T220）。分支删掉之后可以用任何历史
重建，删一次再推一次，就是 `force_push` 那一行拒绝的那次改写。所以 `force_push` 为假时，
`delete` 与 `direct_push` 都放进来的开发者不能删：能删又直推得回来的人，不必有改写的许可
也能换掉这条分支的历史。库 owner 不在此列——规则是 owner 的，改写在 owner 手里本来就有；
`force_push` 为真时照常，那时删除只是规则已经允许的事情里更小的一件。

非根锚点的规则按设计四个字段都有效：子仓有自己的分支、删除和 merge request
（[subtree-parity.md](subtree-parity.md)）。其中 `delete` 只管子仓的本地分支，
共享分支本来就不能从子仓删。子仓的 merge request 落地之前有一条例外：`direct_push`
取 `none` 的规则只在根上，存储层拒收非根锚点上的这种规则（API 答 400
`INVALID_ARG`，T215）。

旧两档迁移时这样对应：`merge-request-only` 变成 `none` / `none` / `false` / 原有的
N；`protected` 变成四个缺省值。`level` 列回填后删除。

## 3. 主子仓

主仓是根仓库，子仓是 `/tree/<dir>` 子树虚拟仓库，各有自己的分支，也就是锚点上的
时间线。

写 (锚点 A, 分支 X) 这条时间线时，生效的是 X 在 A 以及 A 的各级祖先锚点上的规则：

- 只有子仓设了：只管这个目录及其下级，主仓的 X 不受影响。
- 主仓设了：向下管到每一级子仓的 X。
- 两边都设了：逐字段取严。`direct_push` 与 `delete` 取低一档，`force_push` 要都允许，
  `approvals` 取最大。主仓的保护不会被子仓的规则放宽。

向下生效不是可选项。根仓库的视图是把各级目录时间线织进来的结果，往 `/tree/src` 的
main 上推一笔，根仓 main 在 clone 里看到的内容就变了；主仓的规则若不管到子仓，保护
就是空的。

子仓有两处与根仓不同：

- 子仓的分支面与 merge request 已按 [subtree-parity.md](subtree-parity.md) 补齐
  （2026-12-28）。`direct_push: none` 的规则仍只在根上，是沿用中的限制：存储层照旧
  拒收目录上的这类规则（T215），放开要同这份文档一起改口径——校验、CLI 的
  `branch rule set` 与这里的措辞。
- 回滚闸今天就在：子树时间线的内容前向闸，加仓库级开关
  （[git-compat.md](../gateway/git-compat.md) §6a）。

## 4. 判定

策略层先裁（令牌域、成员门、个人命名空间、子树访问规则），规则在其后，只能更严。
对一条时间线的一次写入：

| 动作 | 允许条件 |
|---|---|
| 建分支、快进更新 | 写入者的档位不低于 `direct_push` |
| 非快进更新 | 上一行成立，且 `force_push` 为真 |
| 删除 | 写入者的档位不低于 `delete`；开发者另须直推不进这条分支，或规则允许改写（§2）；删的是默认分支时另需 `force` |
| merge request 合入 | 开发者及以上，且 `approvals` 达标 |

档位从低到高是 `none`、`owner`、`developer`：`direct_push: none` 谁都不能直推，
`owner` 要库 owner，`developer` 任何开发者都可以。

服务管理员不受这张表约束。API 面上有一处例外：改写或删除带规则的分支要带 `force`，
否则答 400 `FORCE_REQUIRED`，与默认分支同一个码。这是防误操作，不是权限；git 面表达
不了 force，照常放行。没有规则时行为与今天相同：根分支可以 force push，子树时间线仍
受内容前向闸管。

几个细节：

- 快进的判据在根仓是纯祖先：新头等于旧头，或者旧头是新头的祖先
  （`view.Service.Descends`，按 generation 剪枝）。撤销内容走 revert。子仓沿用现有的
  内容前向闸，不改成纯祖先：`POST /api/v1/sync` 与 rebase 恢复都靠它放行"内容保持的
  重写"。判不了的时候不判：广告的头读不出来，这次写直接拒，git 面答
  `ng branch tip unavailable`，JSON 面答错误（T245）。读不出头还照样写过去，回滚就没人
  拦，织入视图也不知道该跟着重置。
- 开发者的删除多问一句（§2，T220）：`direct_push` 也放他进来、而 `force_push` 为假时拒，
  理由是 `delete-rewrites`。owner 与服务管理员照 `delete` 那一档删；直推不进这条分支的开发者
  也照档删——名字回不到他手里。owner 删过的分支，名字重新敞开，谁按 `direct_push` 推得进来
  谁就能重建它。dev 面上人人都是开发者、没有管理员，这样的规则下谁也删不了：先放开
  `force_push`，或撤掉规则。
- 根仓今天的 force push 是落地的，但织入视图单调，被回滚的提交在 clone 里照样可见
  （T43）。所以规则下的 `force_push` 两头都要做实：为假时拒绝并给出明确的消息，不再
  悄悄吞掉；为真时回滚落地并重置该分支的织入家族，让视图跟上新的历史，做法与仓库级
  开关相同（T44）。后半截是根仓今天没有的能力，T165 钉住。
- 规则里的 `force_push` 为真，是该分支在这一档上的显式放行，不再要求仓库级开关。
  没有规则的子树分支仍由开关管。
- 默认分支的 `force`（service 的 `ErrForceRequired`）不是规则，是防 HEAD 悬空的显式
  声明，对服务管理员一样有效。git 面今天可以直接删默认分支；wire 上表达不了 force，
  所以改成一律拒绝，消息指向 `banyan branch delete --force`。
- 子仓的写入口（子仓 clone 的推送、新建与删除本地分支、子树 merge request 的合并）
  都过这张表，规则按目录及其各级祖先锚点叠加（§3）。共享分支不能从子仓删是结构性
  的，与规则无关。
- dev 模式没开鉴权，没有身份：写入者一律按开发者算，规则照常生效，与今天
  merge-request-only 的做法一致。
- 进程内的系统写不经判定：`UpdateRef`、导入、种子、gitaly 的操作。

## 5. 执法点

| 位置 | 做什么 |
|---|---|
| git receive-pack（根仓与子仓 clone），含 SSH 与 `refs/banyan/tree/<dir>` 投影推送 | 每条 ref 过判定：新建、快进与否、删除与否 |
| `POST /api/v1/refs`，含子仓的建分支与删分支 | `UpdateRefChecked` 过同一判定 |
| `POST /api/v1/commit`、`POST /api/v1/sync` | 只查"谁可以直推"：commit 只会快进，sync 在子仓 |
| `POST …/merge-requests/{iid}/merge`，根仓与子仓 | 门槛是开发者档位加 `approvals`，对所有规则生效 |

判定函数是一份纯函数，放在 `meta` 的 `BranchRule` 旁：输入是叠加后的规则、动作和
写入者的档位，输出是放行或拒绝的原因。四个执法点都调它。今天 `mergeRequestOnly` 在
gitwire 与 rpc 各有一份拷贝，一并收拢。一次 push 里的规则按仓读一次，在内存里按锚点
和分支名匹配。

拒绝时 git 面答 `ng <ref>` 加一句原因，API 面答 403 `BRANCH_PROTECTED`，`data` 带
`{repo, ref, reason}`：

| reason | git 面的消息 |
|---|---|
| `merge-request-required` | protected branch: open a merge request |
| `force-push-blocked` | non-fast-forward: update would rewind the timeline |
| `delete-blocked` | protected branch: deletion is blocked |
| `delete-rewrites` | protected branch: deleting it would let its history be replaced (allow force pushes, or keep deletion to the owner) |

现有 merge-request-only 的 403 并入 `merge-request-required`。

## 6. 库 owner 与规则的管理权

库 owner 是两类的并集：成员账本里 rank 为 owner 的成员（直系，或经仓库的组标签
继承），以及仓库记录上的 owner。owner 字段管的是管理权，不改变访问：受管仓的读写仍看
成员账本，不受管的仓照旧人人可读写。

- 记 owner 的路径：`POST /api/v1/repos`、`POST /api/v1/imports`、HTTP 与 SSH 的首推
  自动建仓，都记下操作的人。web 层的建仓经会话身份走网关的同一个接口，不用另记。
- 不记的：gitaly 与恢复路径建的仓，dev 模式（没有身份），console 拓扑（以服务身份
  转发，那里的档位来自快照角色）。演示种子把 demo 仓的 owner 记为 admin。
- 转让：`PUT /api/v1/repos/{repo}/owner`，现任 owner 与服务管理员可做。没有 owner 的仓
  只有服务管理员能指定第一个。
- 存量仓升级后 owner 为空，行为与今天一致：规则由服务管理员管，或者由成员账本里的
  owner 管。

增删改规则的人是库 owner 与服务管理员；读维持现状，任何认证用户可读。仓库级
force-push 开关、改名、删仓、钩子这些管理面不动，仍是服务管理员。

## 7. 旧机制退役

- `auth.protected_branches` 从 StaticPolicy 删除，T152 的空仓首笔例外一并删除，它是
  为这份清单才有的。配置解析是严格的（`KnownFields(true)`），所以这个键要留一个只用于
  报错的位置：启动时发现它非空就拒绝，并指向 `banyan branch rule set`。策略快照里的
  同名字段随之消失。
- 升级不让保护出现空窗：先在旧版本上给要保护的分支建规则，再去掉配置键升级。旧版本
  认 `--level protected` 这条简写，迁移会把它变成缺省规则；清单在旧版本上仍然生效，
  规则在升级之后接着生效。
- 集群里 refs 先于网关升。网关每次写入从 refs 读规则；refs 是没有规则接口的旧版本时读
  不到，网关对分支写入一律拒（`branch rules unavailable`），不当作没有规则放行，服务
  管理员在 git 面照旧，JSON 的提交与改引用这时答 500。旧网关带着自己的清单照常拦，
  所以这个次序不开空窗。令牌引入之后的次序另见 docs/gateway/service-api.md §5b。
- `demo/auth-demo.yaml` 去掉清单。演示种子在 demo 仓的 main 上建一条缺省规则，
  `release` 的 merge-request-only 迁成新值。
- console 的项目保护清单（`protected` 列，默认 `["main"]`）：console 启动时把每个项目
  清单里的名字转成该仓的缺省规则，然后清空这一列。靠"转完即空"保证幂等，重启不会把
  owner 特意删掉的规则又建回来。快照 v2 的 `protected_branches` 与 `UpstreamPolicy` 里
  对应的 owner+ 判定随后删除。实现时定下两处（2026-12-08，T170）：新建的项目不再带
  缺省清单，与 §0 的"新仓库默认不加保护"一致；转换以 `console` 服务身份写规则，网关
  拒写时该项目保留清单、启动后重试，已经带规则的名字不重写。

## 8. 契约、CLI 与 Web

契约是向后兼容的加法，不开 v2：

| 操作 | 说明 |
|---|---|
| `GET /api/v1/repos/{repo}/branch-rules[?sub=/dir]` | 不带 `sub` 列出所有锚点的规则，每条带 `anchor` |
| `PUT …/branch-rules/{branch=**}?sub=/dir` | 整体替换，没给的字段取缺省 |
| `PATCH …/branch-rules/{branch=**}?sub=/dir` | 新增，只改点名的字段 |
| `DELETE …/branch-rules/{branch=**}?sub=/dir` | 删除 |
| `PUT /api/v1/repos/{repo}/owner` | 新增，转让库 owner（§6），与 `description`、`parent` 同一种逐字段的写法 |

`BranchRule` 加 `anchor` 与三个字段。`level` 保留为只读的派生标签，`direct_push` 为
`none` 时读作 `merge-request-only`，否则 `protected`，并作为 `PUT` 的简写继续接受。
`MergeRequestView` 在 `rule_level` 旁加上目标分支的规则字段。仓库摘要带 `owner` 与
查看者的档位，Web 据此决定显示哪些控件。

CLI：

```
banyan branch rule ls    [--sub /dir]
banyan branch rule set   <branch> [--sub /dir] [--direct-push owner|developer|none]
                                    [--delete none|owner|developer] [--force-push] [--approvals N]
banyan branch rule edit  <branch> [同上的旗标]      # 只改点名的项，走 PATCH
banyan branch rule delete <branch> [--sub /dir]
banyan repo edit --owner <user>                      # 转让库 owner
```

`branch rename` 把旧分支在各级锚点上的规则带到新名下，再删旧分支。否则缺省的禁删会
让第二笔写失败，留下两个分支。带规则的分支因此只有库 owner 和服务管理员能改名，
CLI 在动手之前就判。子仓的分支命令（`--sub`）在 subtree-parity.md §5。

Web 的分支保护页：加规则按缺省建；规则表每行四个独立的控件，保存时整体 `PUT`；
仓库级 force-push 开关那一段注明它管的是没有规则的子树分支。merge request 页把目标
规则显示成四个字段。在受保护分支上提交的非 owner，提交框默认走"新分支 + merge
request"。仓库设置页显示 owner；转让先走 CLI 或 API。

## 9. 存储与迁移

`branch_rules` 加 `anchor` 列（缺省 `/`）与三个字段列，主键变三元。步进迁移新开一步，
回填按 §2 的对应，内存存储同步改。四个 SQL 后端的一致性测试都要过，mysql 与 postgres
先在本机容器上跑。

规则的缺省只有一处（`meta.DefaultBranchRule`，2026-12-27，T246）。存储层给没给的
`direct_push`、`delete` 补缺省，`approvals` 不补：0 本身是一个取值，分不出没给与给了 0。
所以审批数由 `DefaultBranchRule` 带上，写规则的地方都从它起笔（JSON 面、演示种子）；
表的列缺省与两档回填取同一个常量。

## 10. 评审记录与已定的取舍

评审时核出来、已经并进上面各节的几点：

- 根仓 force push 的真实行为是"落地但视图不动"，规则下的放行必须重织（§4）。
- 子仓的快进判据不能改成纯祖先，否则 `sync` 走不通（§4）。
- 向下生效是必需的，否则根仓的保护可以经子仓绕开（§3）。
- 一次 push 读一次规则，不做逐 ref 的元数据面往返（§5）。
- console 清单的转换要靠"转完即空"幂等，否则重启会建回被特意删掉的规则（§7）。
- 子仓上 `delete` 与 `approvals` 无事可管，不留空转的旋钮（§2）。
- 退役要配一条升级步骤，先建规则再去掉配置键，保护不出现空窗（§7）。

设计评审末尾的四个取舍，按建议定下：

| 编号 | 问题 | 决定 |
|---|---|---|
| D1 | 库 owner 从哪来 | 建仓者记在仓库记录上，不进成员账本（§6）。新仓照旧人人可读写，建仓者又能自己给仓库加保护 |
| D2 | `auth.protected_branches` 的读法 | 旧机制整个退役，规则是唯一机制（§7） |
| D3 | 服务管理员的超级权限 | 规则不约束服务管理员；API 面上改写或删除带规则的分支要带 `force`，git 面放行（§4） |
| D4 | git 面删默认分支 | 一律拒绝，提示走 `banyan branch delete --force`（§4） |

同样属于设计的两项：主仓与子仓对同一分支都设了规则时取严（§3）；成员与组员表的写
门槛收紧（§1）。子仓的分支面与 merge request 另成一份设计（subtree-parity.md），
非根锚点的 `delete` 与 `approvals` 因它而有效；子仓的 merge request 落地之前，非根
锚点收不了 `direct_push: none` 的规则（§3，T215）。

## 11. 实现切片

每一片独立可构建、测试通过，按序进行。测试号暂定，落到
`docs/operations/testing.md`；号从 T160 起，前面 T153–T159 留给子仓对齐
（subtree-parity.md §9）。

子仓对齐建议先做：第 4 片的统一判定要覆盖子仓的写入口，入口先存在，判定只写
一次；第 6 片排在对齐之后。先做分支保护也可行，第 4 片补一次子仓入口。

| 片 | 内容 | 主要改动面 | 验收 |
|---|---|---|---|
| 1 | 规则模型与存储：字段、锚点键、迁移与回填、内存存储 | internal/meta | T160：四后端一致性，迁移前后等价 |
| 2 | 档位：仓库记录的 owner 字段与各建仓路径，策略栈的"是不是库 owner"接口，`RemoteMeta` 的 RPC | internal/meta、internal/auth、internal/rpc、internal/gitwire、cmd/banyand | T161：三种拓扑下的档位矩阵 |
| 3 | 成员与组员写门槛收紧 | internal/rpc、CLI、Web 成员页 | T162 |
| 4 | 判定函数与"谁可以推"：各执法点换上统一判定（含子仓的写入口），`approvals` 对所有规则生效，git 面拒删默认分支 | internal/meta、gitwire、rpc、service | T163 判定函数表驱动；T164 真 git 与 API |
| 5 | `force_push`：根仓的快进判定与拒绝，放行时的回滚落地与视图重织，API 面上服务管理员要带 `force` | gitwire、rpc、view | T165；动手前先验证根仓回滚后重织可行，不行则退回"落地、视图不动"并写明 |
| 6 | 主子仓：锚点级规则、叠加，子仓的回滚归规则 | gitwire、rpc | T166 |
| 7 | 契约与 CLI：proto、`PATCH`、`BRANCH_PROTECTED`、`rule set/edit/ls`、`rename` 带规则、`repo edit --owner`、skill 引用重生成 | api、internal/apitypes、internal/cli、skills | T167，CI 的 api job |
| 8 | Web：分支保护页、merge request 页、提交框，设置页显示 owner | web | T168 |
| 9 | 退役：`protected_branches`、T152 例外、演示配置与种子、文档 | internal/auth、internal/config、demo、docs | T169，演示栈实测 |
| 10 | console 清单转换与快照清理 | internal/console、internal/auth | T170 |

依赖：1 → 4 → 5 → 6；2、3 在 4 之前；7、8 在 4 之后；9 在 4 与 7 之后，先有规则和
CLI 再撤旧清单，演示仓的保护不出现空窗；10 最后。按建议的顺序，第 4 片在子仓
对齐之后。

每片都改 `docs/operations/testing.md`；7、8、9 另改 service-api.md、cli.md、
authorization.md、git-compat.md、merge-requests.md §3 与 skill 的 SKILL.md。

## 12. 边界与后续

- 通配模式与"所有分支"；tag 规则。
- 状态检查、必须线性历史、签名提交：仓库里还没有 CI。
- 组级默认规则（GitHub 的 organization ruleset），以及部署级的默认。
- 按人授权（GitHub 的 Restrict who can push）。
- 规则变更的审计：现在只在服务端日志里记一行，没有审计表。
- 仓库的其他管理面（force-push 开关、改名、删仓、钩子）仍归服务管理员，没有随
  "管理员指库 owner"一起调整。
