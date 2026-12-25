# 声屿 · Telegram Mini App 设计与接口

用户手里已有单曲链接时，直接发给 Bot 最快。遇到同名专辑、需要挑几首歌，或想订阅艺人新发行时，可以打开「声屿」。两个入口共用 Bot 的权限、处理队列和用户额度。「任务」合并本人从 Mini App 创建的任务和 Bot 私聊历史，支持按来源筛选。

[启用与回滚](MINIAPP-DEPLOY.zh-CN.md) · [项目审查](PROJECT-REVIEW.zh-CN.md) · [榜单](miniapp-previews/browse.png) · [手机选曲](miniapp-previews/mobile.png) · [确认任务](miniapp-previews/confirm.png) · [统一历史](miniapp-previews/history.png) · [管理看板](miniapp-previews/dashboard.png)

![正式界面的桌面截图，左侧浏览发行版本，右侧选择曲目](miniapp-previews/desktop.png)

截图来自正式前端与本地模拟服务的联测，示例内容和任务结果均为测试数据。[离线原型](miniapp-prototype/index.html)只演示第一阶段的选曲和发送流程。原型无需登录，刷新会还原示例数据，不会向 Telegram 发送文件。

## 1. 从私聊到任务结果

1. 在 Bot 私聊发送 `/start`、`/help` 或 `/h`。启用 Mini App 后，获准用户会看到「打开声屿」。普通浏览器直接打开站点只显示登录指引。
2. 在「找音乐」浏览专辑榜和歌曲榜，按专辑、歌曲或艺人搜索，也可以粘贴对应的 Apple Music 链接。进入艺人页可以浏览专辑、订阅或取消新发行提醒。打开歌曲时会进入所属专辑并预选可用的目标曲目。
3. 通过封面、艺人、年份、曲数、时长和地区辨认发行版本。也可以收藏、订阅和跳转到 Apple Music。
4. 每张专辑都可以选曲和发送。一次任务限一张专辑，可以多选或全选可用曲目。页面按专辑曲序提交，跨碟时同时显示碟号和曲号。
5. 点击「下一步」核对所选数量、格式、发送方式、歌词和封面。确认面板中的调整仅用于本次任务。可以在「我的」保存后续任务的默认设置，已有任务保留原选项。
6. 关闭页面后服务端继续处理。在「任务」按来源筛选记录。Bot 私聊历史仅供查看，Mini App 任务可查看每首的结果、取消未完成的工作或重试明确失败的曲目。处理结束后，Bot 会尝试发送带「查看任务」按钮的私聊消息。
7. 在「我的」查看可用额度和恢复时间，进入「艺人订阅」管理提醒。管理员还可打开「管理看板」查看近 7 天任务和当前队列。

**手机布局。** 底部导航切换「找音乐」「任务」「我的」。打开专辑后以单栏展示曲目，底部保留已选数量和下一步。Telegram 返回键优先关闭弹窗，再从专辑返回列表。浅色和深色跟随 Telegram。

**桌面布局。** 左侧搜索和浏览，右侧查看详情。按 `/` 聚焦搜索，回车打开首项，空格切换已聚焦的复选框，Esc 关闭弹窗或返回。页面在本次打开期间按地区、专辑 ID 和曲目版本保存选择。重新从单曲进入会改为预选该曲。刷新或关闭页面会丢失未提交的选择。

## 2. 架构与权限

```text
Telegram 私聊                            Telegram WebView
    │                                         │
    │                              HTTPS 反向代理，只转发页面和 API
    │                                         │
Bot 消息和回调                        内嵌前端、会话与用户 API
    │                                         │
    ├────── 访问策略、额度、队列和 Worker ────────┤
    │                    │                    │
原有聊天状态           私聊交付             Mini App 个人记录
    └──────────────── SQLite ─────────────────┘
```

部署使用一个 Go 进程、一个 Telegram 更新消费者和本地 SQLite。[前端资源](../internal/app/miniapp)随 Go 程序嵌入，无需 Node 构建服务。用户 API 和内部监控使用不同监听地址。`telegram-miniapp-url` 为空时，Bot 不启动 Mini App 监听，也不展示入口。

- [登录与路由](../internal/app/miniapp.go)只为本人私聊登记入口。页面提交 Telegram 原始 `initData`，服务端验证 HMAC、用户、启动上下文及 `auth_date`。有效窗口为 5 分钟，最多允许时钟快 30 秒。同一份签名只能兑换一次。
- 服务端签发 30 分钟的随机 Bearer 令牌，数据库保存令牌与启动签名的摘要。令牌只保留在页面内存中。登录过期或刷新后无法重新兑换时，从 Bot 私聊重新打开。
- 已登录请求会重新检查聊天和用户访问策略，并独立限制 API 频率。请求带有 `Origin` 时必须匹配配置的 HTTPS 来源。请求体上限为 32 KiB。反向代理应限制公网请求频率，并避免记录认证头、请求体及敏感查询参数。
- [目录接口](../internal/app/miniapp_catalog.go)返回每首曲目是否可用。[任务服务](../internal/app/miniapp_tasks.go)在创建时重新检查用户权限、目录版本和每个曲目 ID。客户端不能指定接收聊天、用户身份和文件路径。`?task=` 仅定位任务，每次读写都按当前用户限定范围。
- Mini App 不单独限制专辑，访问名单和额度与 Bot 共用。Bot 原有命令、群聊、歌单、MV 和管理员功能沿用原有入口。公开使用前需分别确认目录、封面、歌词及媒体交付的授权范围。

## 3. API 速查

下表省略共同前缀 `/api/v1`。除登录外，所有接口要求 `Authorization: Bearer <token>`。请求体和响应使用 JSON。地区 `storefront` 使用两个小写字母，目录 ID 使用数字字符串。列表以 `offset` 分页，每页最多 20 项，响应包含 `items` 和 `more`。

| 方法与路径 | 输入与行为 |
| --- | --- |
| `POST /session` | 发送 `{"initData":"…"}`，成功返回 `{"token":"…"}` |
| `GET /me` | 默认地区、偏好、Bot 历史开关、管理员身份、当前额度和恢复等待秒数 |
| `PATCH /me/preferences` | 提交完整的 `format`、`delivery`、`embedLyrics`、`embedCover` |
| `GET /search?storefront=us&kind=album&q=...&offset=0` | `kind` 可为 `album`、`song`、`artist`。前两类空关键词返回榜单，搜索词最多 120 个字符 |
| `POST /resolve` | 发送 `{"url":"…"}`，解析受支持的专辑、歌曲或艺人链接 |
| `GET /artists/{id}/albums?storefront=us` | 艺人发行列表，支持 `offset` |
| `GET /albums/{id}?storefront=us`、`GET /songs/{id}?storefront=us` | 返回专辑、曲目、版本与收藏状态。歌曲入口额外返回 `selected` |
| `GET /favorites` | 本人的专辑收藏，支持 `offset` |
| `PUT /favorites/{id}?storefront=us`、`DELETE /favorites/{id}?storefront=us` | 按地区与专辑 ID 收藏或取消收藏 |
| `GET /subscriptions` | 分页读取本人已订阅的艺人和地区 |
| `GET /subscriptions/{id}?storefront=us`、`PUT /subscriptions/{id}?storefront=us`、`DELETE /subscriptions/{id}?storefront=us` | 按艺人 ID 和地区查询、订阅或退订，返回 `subscribed` |
| `GET /admin/dashboard` | 仅管理员可读，返回近 7 天任务统计和当前运行数据 |
| `POST /tasks` | 创建任务，需要 `Idempotency-Key` |
| `GET /tasks?source=all&offset=0` | 本人的统一历史，`source` 可选 `all`、`mini`、`bot`，每项的 `origin` 标明来源 |
| `GET /tasks/{id}`、`GET /tasks?id=A&id=B` | 本人的 Mini App 任务详情。批量查询最多 100 个 ID，直接返回数组 |
| `POST /tasks/{id}/cancel` | 请求取消，重复调用返回当前状态 |
| `POST /tasks/{id}/retry-failed` | 发送 `{}` 并附新的 `Idempotency-Key`，服务端从原任务选出明确失败的曲目 |

以下为创建请求的结构示例。实际使用时从详情响应取得 `id`、`storefront`、`revision` 和可用曲目 ID。`format` 可选 `aac`、`alac`、`flac`，`delivery` 可选 `individual`、`zip`。最终处理能力取决于服务器配置和账号。

```json
{
  "source": {
    "kind": "album",
    "id": "123456789",
    "storefront": "us",
    "revision": "<详情返回的 revision>"
  },
  "trackIds": ["123456790", "123456792"],
  "options": {
    "format": "aac",
    "delivery": "individual",
    "embedLyrics": true,
    "embedCover": true
  }
}
```

一次确认生成一个幂等键，网络错误后在当前页面重试相同请求会沿用该键。服务端对同一用户、同一键和同一内容返回已有任务。内容不同或目录版本已变返回 `409`。若页面在收到响应前关闭，先查任务列表，再决定是否重新提交。

登录失效返回 `401`，访问受限返回 `403`，任务不存在或属于他人返回 `404`。频率或额度不足返回 `429`，目录服务出错返回 `502`，队列满等暂时不可用的情况返回 `503`。遇到 `Retry-After` 时按建议的秒数等待。

## 4. 状态、回执与恢复

正常任务从 `queued` 进入 `running`。发送期间为 `delivering`，逐首模式按曲目重复处理和发送。打包前已准备的曲目为 `prepared`。进度以收到 Telegram 消息 ID 的曲目数计算。

| 状态 | 用户看到的结果和可用操作 |
| --- | --- |
| `succeeded` | 所有曲目都有交付回执，ZIP 内曲目共用一条回执 |
| `partial`、`failed` | 部分或全部失败。仅重试明确失败的项，创建关联原任务的新记录 |
| `cancel_requested`、`cancelled` | 正在取消或已取消。保留已确认的交付，不能撤回已发送的文件 |
| `needs_confirmation` | 已尝试发送但回执不确定。提示核对私聊，重试按钮跳过待确认项 |

例如四首中两首送达、一首明确失败、一首没有回执，页面显示「待确认」，重试只会新建包含明确失败那一首的任务。ZIP 里有任何曲目准备失败时，整包不发，重试会重新生成完整包。

任务页每 4 秒刷新当前筛选下已加载的活动 Mini App 任务，其他页面每 15 秒刷新。没有活动任务或页面进入后台时暂停轮询。恢复到前台会重新读取任务列表。

[SQLite 版本 3](../internal/app/sqlite_store.go)新增 `user_quota` 和 `mini_subscriptions`，保留原有四张表。`mini_users` 保存私聊登记及偏好，`mini_sessions` 保存会话摘要和到期时间，`mini_favorites` 按用户、地区和专辑保存收藏。`mini_tasks` 保存任务选项、曲目、状态和回执快照，对 `(owner, request_key)` 建立唯一约束。

重启后，仍获授权且排队中的任务会尝试重新入队。无法重新入队时记录为失败。处理中断后保留已确认结果，发送中且结果未知的项进入待确认，未发出的项按中断或取消处理。不会自动重发可能已送达的文件。

**额度**。受限用户每次创建或重试任务计一次，管理员豁免。Mini App 在同一事务中保存任务和额度，队列满时回滚。Bot 与 Mini App 共用短时额度和滚动 24 小时用量，重启后从 [SQLite 或 JSON 快照](../internal/app/quota_store.go)恢复。使用 JSON 的 Bot 将快照保存在状态文件旁的 `.quota.json` 文件中。旧版本只保存在内存里的用量无法补录。API 请求频率另行限制。

**历史范围**。[统一历史](../internal/app/miniapp_history.go)按 Mini App 创建时间和 Bot 完成时间倒序分页。页面将已加载的活动任务置顶。Bot 仅展示本人私聊中仍保留的记录，不包含群聊、其他用户的任务或原始错误信息。启用历史后，私聊 `/history` 同时列出 Mini App 已结束的任务，群聊仍只显示本群历史。关闭 `telegram-history-enabled` 后，Mini App 仍可查看自己的 Mini App 任务。

**艺人新发行**。[订阅服务](../internal/app/miniapp_subscriptions.go)按艺人和地区读取目录前 50 条专辑。订阅时记录已有发行，按 UTC 日期判断未来发行何时到期，按专辑 ID 去重。服务启动时检查一次，之后按 `telegram-subscription-check-interval-sec` 轮询。同一轮中相同艺人和地区共用一次查询。私聊仅发送 Apple Music 链接，不自动下载，也不占用发送额度。管理员 `/sub` 保持独立。

待发提醒随订阅保存。每次发送前重新核对权限和订阅版本，失败后在后续轮次重试，退订再订会建立新基线。若进程在送达后、写回前退出，可能重复提醒。目录前 50 条之外或日期异常的发行可能漏报。

**管理看板**。[服务端](../internal/app/miniapp_dashboard.go)每次请求都核验管理员权限，只返回汇总数据。近 7 个 UTC 自然日含今天，Mini App 按创建时间统计，Bot 按完成时间统计，包含仍保留的群聊历史。关闭 Bot 历史后不统计该来源。队列、工作线程、登记用户及订阅数量反映查询时的状态。

## 5. 验证与后续方向

- [Go 测试](../internal/app/miniapp_test.go)覆盖登录、访问控制、收藏、重复提交、限额、取消、发送回执、失败重试、存储异常和重启恢复。可在仓库根目录运行 `go test -count=1 -run '^TestMini' ./internal/app`。
- [第二阶段测试](../internal/app/miniapp_phase2_test.go)和[额度测试](../internal/app/quota_store_test.go)覆盖历史隔离与分页、订阅去重和重试、管理员权限与汇总、额度恢复及存储迁移。运行 `go test -race -count=1 ./...` 检查全部包。
- 本地 Chrome 使用正式 Go 路由和 SQLite，模拟 Telegram SDK、发送服务与 Apple 目录。检查了 1280 像素桌面、390 像素手机和 320 × 568 小屏，以及搜索、选曲、确认、部分失败重试、游客和会话过期。
- 第二阶段在 1280 × 900、390 × 844、320 × 844 三种尺寸下检查了历史筛选、额度恢复时间、订阅和退订、看板权限、键盘操作及浅色和深色显示。
- 尚未连接真实 Telegram、Apple 账号和生产 HTTPS 域名。试点前按[部署验收步骤](MINIAPP-DEPLOY.zh-CN.md)验证真机返回键、键盘遮挡、后台恢复、真实回执和账号隔离。升级前停机备份整个运行目录及配置，回滚旧程序需要恢复旧数据库。

建议先观察选错版本的次数、完成多选的时间、失败后是否能独立恢复，以及是否出现重复交付或重复提醒。下一步可评估个人记录清理、订阅静音和定时摘要。

### 官方参考

- [Telegram Mini Apps](https://core.telegram.org/bots/webapps) · 菜单入口、启动数据校验、主题、安全区和返回按钮。
- [Telegram Bot API](https://core.telegram.org/bots/api) · 私聊菜单、更新确认和消息交付。
- [Apple MusicKit](https://developer.apple.com/musickit/) · 目录、用户授权与官方播放能力。
- [Apple Developer Program License Agreement](https://developer.apple.com/support/terms/apple-developer-program-license-agreement/) · 第 3.3.6(D) 节 MusicKit，具体使用以适用协议和授权为准。
