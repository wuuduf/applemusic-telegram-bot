# Apple Music Telegram Bot (Go)

[English](README.md) · 简体中文

面向 Telegram 场景的 Apple Music 下载机器人，支持歌曲、专辑、播放列表、电台、MV、艺人和策展人页面，并提供任务队列、缓存复用、运行时恢复、用户权限与订阅监控。

示例 Bot：[@jellyamdl_bot](https://t.me/jellyamdl_bot)

## Telegram Mini App「声屿」

在私聊发送 `/start` 或 `/help`，点击「打开声屿」，即可搜索歌曲、专辑和艺人，收藏专辑，按曲目创建任务并查看发送结果。已有链接也可以直接发给 Bot。

[启用与回滚](docs/MINIAPP-DEPLOY.zh-CN.md) · [页面与接口](docs/MINIAPP-DESIGN.zh-CN.md) · [项目审查](docs/PROJECT-REVIEW.zh-CN.md) · [桌面截图](docs/miniapp-previews/desktop.png) · [手机截图](docs/miniapp-previews/mobile.png) · [离线原型](docs/miniapp-prototype/index.html)

Mini App 默认关闭，启用需要 SQLite 和独立 HTTPS 域名。获准用户可浏览目录、收藏专辑、订阅艺人新发行，在[任务页](docs/miniapp-previews/history.png)按来源查看 Mini App 任务和本人 Bot 私聊记录。新发行提醒仅发送 Apple Music 链接。管理员可在「我的」查看[近七天看板](docs/miniapp-previews/dashboard.png)，并通过 `telegram-miniapp-allowed-albums` 指定 Mini App 允许在私聊发送的专辑。

**升级前请先停机，备份整个运行目录和配置。** 使用 SQLite 的 Bot 启动时会把数据库升到版本 4，新增独立的猜歌积分表。回滚旧程序需要恢复升级前的数据库。Compose 用户还需将 Telegram API 凭据迁移到环境变量。

## 项目关系

当前仓库：[`wuuduf/applemusic-telegram-bot`](https://github.com/wuuduf/applemusic-telegram-bot)

继承链：

1. `alacleaker/apple-music-alac-downloader`
2. `zhaarey/apple-music-downloader`
3. `moeleak/apple-music-downloader-bot`
4. `wuuduf/applemusic-telegram-bot`（本仓库）

本仓库在上游基础上继续演进，重点是 Telegram 运行时稳定性、队列恢复、管理能力，以及 Mini App 私聊体验。仓库自带的 Compose 使用单账号 `wrapper`，多账号组件需独立部署。

## 核心能力

- 下载类型：`song` / `album` / `playlist` / `station` / `music-video`
- 艺人处理：全部专辑、全部歌曲、MV、主页图、专辑封面和动态封面
- 策展人处理：展开策展页面中的专辑列表
- 音频格式：ALAC、Atmos、AAC 及可选的 FFmpeg 后处理
- 扩展输出：静态封面、动态封面、LRC/TTML 歌词、歌曲赏析
- Telegram 发送：逐个发送或 ZIP，文件超限时自动回退
- Telegram `file_id` 缓存：音频、视频和 ZIP 可直接复用
- 任务系统：1～4 Worker、队列查询、单任务取消、状态快照恢复
- 稳定性：`retry_after` 全局背压、资源守卫、目录配额清理、错误日志轮转、每日自动重启
- 权限系统：chat 白名单、管理员、用户白名单模式和黑名单
- 归档系统：歌曲实时归档、缓存音频批量转存
- 艺人订阅：检测新专辑、临时发行记录及正式刷新下载
- 听歌猜名：私聊挑战或群聊抢答，支持热门榜、指定歌单和按聊天保存的累计榜
- Wrapper 后端：支持旧单账号 `wrapper`，也支持多账号 `wrapper-manager + wrapper-shim`

## 运行依赖

### 源码运行

- Go `1.26.0`，推荐使用 `go.mod` 指定的 toolchain `1.26.12`（本地 Go 版本较低时，`go` 命令会自动下载该版本）
- [wrapper](https://github.com/WorldObservationLog/wrapper)，或 [wrapper-manager](https://github.com/WorldObservationLog/wrapper-manager) + 本仓库的 `wrapper-shim`
- [MP4Box / GPAC](https://gpac.io/downloads/gpac-nightly-builds/)
- [mp4decrypt / Bento4](https://www.bento4.com/downloads/)（MV）；非 amd64 Docker 镜像会使用仓库内置 Go fallback
- `ffmpeg`（猜歌、FLAC、动态封面及可选转码），建议同时安装 `ffprobe` 用于检查音频时长

### Docker Compose

Docker 镜像已经安装 Bot 所需的 GPAC、FFmpeg 和解密工具；宿主机主要需要：

- Docker Engine / Docker Desktop
- Docker Compose v2（`docker compose`）
- `make`（仅 `wrapper-manager` 账号管理快捷命令需要）

## 快速开始（源码运行）

### 1. 准备配置

```bash
test -e config.yaml || cp config.example.yaml config.yaml
```

至少设置：

- `telegram-bot-token`，或环境变量 `TELEGRAM_BOT_TOKEN`
- `media-user-token`（歌词、AAC-LC、Station、MV 等功能需要）
- 可访问的 `decrypt-m3u8-port` 与 `get-m3u8-port`

`authorization-token` 通常无需填写，程序会自动从 Apple Music Web 获取并缓存临时 Token。

常用可选配置：

- `storefront`：默认搜索区，例如 `us` / `jp`
- `telegram-allowed-chat-ids`：允许使用 Bot 的 chat（留空 = 所有人）
- `telegram-admin-user-ids`：管理员 user ID
- `telegram-forward-chat-id`：归档群 chat ID
- `telegram-proxy-url` / `telegram-no-proxy`：Telegram API 网络策略

完整字段见 [`config.example.yaml`](./config.example.yaml)。

#### 独立获取中文元数据和歌词（可选）

```yaml
storefront: "tr"           # 音频下载/搜索所用区保持不变
metadata-storefront: "cn"  # 优先尝试中文标签和歌词；留空默认关闭
```

启用后依次尝试配置区、`cn`、`tw`、`hk`、`us`（去重），歌词最终回退到原下载区。相同歌曲 ID 的 ISRC 不得冲突；跨区 ID 不同时要求精确 ISRC、有效时长且相差不超过 2 秒，匹配不唯一或搜索结果仍有分页时不采用。只使用目录实际提供的中文字段；原字段已含汉字时保留原值（包括实际写入的流派和专辑歌手），不翻译或猜测。找不到匹配时保留原标签和可用歌词。

元数据不会修改音频下载区、原始曲目或文件命名；每首歌的辅助查询共享最多 8 秒预算，并为原区歌词回退预留时间。已有本地文件和 Telegram `file_id` 缓存不会自动重写标签，需要强制重新下载才能应用新设置。该选项仅影响歌曲下载时写入的标签及关联歌词，不改变独立 `/ly` 歌词导出和搜索结果。

### 2. 启动 Telegram Bot

先单独启动并登录 `wrapper` 或 `wrapper-manager`，然后运行：

```bash
go run . --bot
```

### 3. CLI 模式

```bash
# 下载专辑
go run . 'https://music.apple.com/us/album/.../1234567890'

# 下载单曲
go run . --song 'https://music.apple.com/us/song/.../1234567890'

# 搜索
go run . --search song 'Taylor Swift'
```

可用 CLI 参数以源码注册为准：

```bash
go run . --help
```

## Telegram 命令

### 常用命令

- `/start`、`/help`、`/h`：帮助，启用 Mini App 后在获准的私聊显示入口
- `/i`：查看当前 `chat_id`；也可按资源 ID 下载
- `/sg <关键词>`：搜索歌曲
- `/dg <歌名或 歌手 - 歌名>`：点歌，直接下载第一个匹配歌曲（无需选择面板）
- `/sa <关键词>`：搜索专辑
- `/sr <关键词>`：搜索艺人
- `/s <song|album|artist> <关键词>`：统一搜索
- `/u <Apple Music 链接...>`：解析并下载一个或多个链接
- `/rf <Apple Music 链接>`：清除缓存并强制重新下载、上传
- `/ap <artist-url|artist-id>`：导出艺人主页图、专辑封面和动态封面
- `/cv <url|type id>`：仅下载静态封面
- `/ac <url|type id>`：仅下载动态封面
- `/ly <song|album target>`：导出歌词文件
- `/status`：查看全局队列、Worker 和运行指标
- `/queue`：查看当前 chat 的排队与运行任务
- `/history [n]`（别名 `/hist`）在私聊中合并本人已结束的 Bot 和 Mini App 任务，在群内仅列出本群记录。
- `/quota`：查看自己的下载额度（可连续发起的次数、最近 24 小时已用/上限、恢复时间）
- `/cancel <request_id>`：取消当前 chat 的指定任务
- `/st [value]`：查看或修改格式、歌词、语言、ZIP、Worker、自动附件和歌曲赏析设置
- `/amwhoami`：查看当前 `user_id / chat_id`
- `/guess` 打开猜歌面板，`/guess 5` 直接开始 5 轮，`/guess rank` 查看当前聊天累计榜

### 听歌猜名

**私聊和群聊猜歌白名单默认都开启，旧配置省略这两项时也会开启。** 名单为空时无人能玩。Bot 管理员可先发 `/guess allow private` 开通自己的私聊，在目标群发 `/guess allow group` 开通该群。详见[管理猜歌白名单](#管理猜歌白名单)。

在已获准的聊天里发送 `/guess` 选择题库、模式和轮数，或用 `/guess 5` 直接试玩。默认从中国大陆、香港、台湾的 Apple Music 热门歌曲中抽 10 题，每题随机播 15 秒。还可以选单区榜单、管理员配置的歌单、本地题库或 5 秒困难模式。每个聊天同时进行一局。

**回复当题语音**，输入 `周杰伦 - 晴天` 或 `周杰倫／晴天`。60 秒内首位答对者得 1 分，答错可重试。歌手和歌名都要匹配，支持繁简转换，忽略大小写、空格和常见标点。歌名末尾的 `(Live)`、`（现场版）`、`[2011 Remaster]`、`(feat. Guest)` 等说明可以省略，正式副标题仍须答对。私聊中只猜对一项时，Bot 会指出猜对了哪项。

| 想做什么 | 操作 |
| --- | --- |
| 查进度、找回语音 | 局中再发 `/guess`，查看题号和剩余时间 |
| 求提示 | 点语音下方的「提示」。开局提示歌手首字和歌名长度，20 秒后显示部分歌名，40 秒后显示歌手。提示和「本局榜」仅点击者可见 |
| 固定轮数 | `/guess 1` 到 `/guess 20`。揭晓后 5 秒自动继续，本局不重复出题，题库不足时提前结算 |
| 逐题决定是否继续 | 发送 `/guess free`，发起人每题揭晓后选择下一题或结束。等待 110 秒无操作自动结算。题库有至少两首可用歌曲时，全部出完后打乱重排 |
| 控制游戏 | 发起人或 Bot 管理员可以用按钮或 `/guess skip` 跳题、`/guess next` 继续、`/guess stop` 结束 |
| 看排名 | `/guess rank` 显示本聊天累计前十，同分按最快用时排序。点「我的成绩」私下查看自己的排名、积分和最快用时 |
| 回顾和重开 | 结算时显示最快答题和最高连对。点「本场歌单」在原消息翻页查看已揭晓歌曲，最多保留最近 20 题。发起人或 Bot 管理员可点「原设置再来」 |

固定局会在有空闲资源时提前准备下一题。重新开局优先避开本聊天最近 20 题。猜歌不消耗下载额度，也不会把题目放进下载队列或归档群。积分随 SQLite 或旧版 JSON 保存。对局、回顾和近期出题记录只保存在内存中，重启后需要重新开局。结算面板沿用 Bot 的 2 分钟无操作自动清理规则。

#### 管理猜歌白名单

Bot 先检查全局聊天和用户权限，再检查猜歌名单。私聊按用户 ID 放行，普通群和超级群按群 ID 放行。获准群里的成员只需符合 Bot 全局权限就能参与。两份名单相互独立，只影响猜歌。频道不支持猜歌。

将管理员的用户 ID 填入 `telegram-admin-user-ids` 后，管理员即使没有猜歌权限也能管理名单。用 `/amwhoami` 查看用户和聊天 ID。以下数字是示例，建议在管理员私聊中指定其他用户或群的 ID。

| 操作 | 管理员命令 |
| --- | --- |
| 查看两份名单的开关和数量 | `/guess access` |
| 开通私聊 | `/guess allow private 123456789` |
| 开通群聊 | `/guess allow group -1001234567890` |
| 查询是否在名单内 | `/guess access private 123456789` 或 `/guess access group -1001234567890` |
| 移出名单 | `/guess remove private 123456789` 或 `/guess remove group -1001234567890` |

管理自己的私聊或所在群时可省略 ID。命令在保存成功后立即生效，随 SQLite 或旧版 JSON 保存。移出名单会停止对应的受限对局，旧按钮也会重新校验权限。全局的 `/amwladd` 和 `/amwloff` 不修改猜歌名单。

也可以在 `config.yaml` 预设名单，修改后重启 Bot。私聊填正数，群聊填负数。某一项开关明确设为 `false` 时，该类聊天只检查 Bot 全局权限。

```yaml
telegram-guess-private-whitelist-enabled: true
telegram-guess-private-user-ids: []
telegram-guess-group-whitelist-enabled: true
telegram-guess-group-chat-ids: []
```

命令不会改写配置文件。与配置不同的授权或撤销记录优先生效。例如从命令移除配置中的群后，重启仍会拒绝该群。用相反命令让权限与配置一致，即可清除对应的覆盖记录。

#### 配置题库

可在 `config.yaml` 中配置题库，修改后重启 Bot。歌单需替换为 Apple Music 可访问的公开歌单链接。Bot 最多从 6 个地区的[热门榜单](https://developer.apple.com/documentation/applemusicapi/charts)各取前 50 首，也可配置 8 个歌单，每个歌单最多读取 5 页[曲目](https://developer.apple.com/documentation/applemusicapi/fetch-a-relationship-on-this-resource-by-name-707nb)。题库信息缓存 10 分钟。

```yaml
telegram-guess-enabled: true
telegram-guess-storefronts: [cn, hk, tw]
telegram-guess-playlists:
  - name: "华语经典"
    url: "https://music.apple.com/cn/playlist/your-playlist/pl.replace-me"
telegram-guess-audio-dir: ""
telegram-guess-local-dir: ""
```

仅使用有权截取和发送的音源。两种本地目录可分别配置，都支持整曲随机截取和前奏模式。

- 榜单和歌单默认使用 **Apple Music 试听片段**，随机范围受试听长度限制。
- 如需**独立本地题库**，设置 `telegram-guess-local-dir`，放入 `歌手 - 歌名.m4a` 这样的文件，分隔符两侧各留一个空格。仅扫描目录顶层，忽略隐藏文件、子目录和符号链接。在面板中选「本地题库」，或发送 `/guess local 5`、`/guess local free`。此题库无需查询 Apple Music。`/guess local` 默认 10 题。
- 如需**用本地音频播放榜单或歌单**，将 `telegram-guess-audio-dir` 设为包含 `123456789.m4a` 等文件的目录，文件名使用 Apple Music 歌曲 ID。只从榜单或歌单与本地文件的交集中抽题，不回退到在线试听。

本地音频支持 `.m4a`、`.mp3`、`.flac` 和 `.wav`。请使用下载清理目录以外的专用目录，Docker 用户可只读挂载到 `/music-quiz` 并在配置中使用容器内路径。所有获准猜歌的聊天都能选择配置好的题库。

音频需要够长。片段音量过低或检测到的静音累计占一半以上时，随机和困难模式会换个位置再试一次，前奏模式直接换歌。Bot 去掉原始标签和封面，以单声道 AAC-LC、24 kHz、目标码率 32 kbps 编码，通过 Telegram 的 [sendVoice](https://core.telegram.org/bots/api#sendvoice) 发送 M4A 语音。转码后清理临时文件。Telegram 明确限流且返回等待时间时，Bot 最多重试一次。若没有题目，请检查题库、音源时长、FFmpeg 和群内语音发送权限。设置 `telegram-guess-enabled: false` 可以关闭猜歌。

### ID 与批量下载

- `/songid`
- `/albumid`
- `/playlistid`
- `/stationid`
- `/mvid`
- `/artistid`
- `/id <song|album|playlist|station|mv|artist|curator> <id...>`

支持在一条消息中发送多个 Apple Music 链接；多个 ID 可使用空格、英文/中文逗号或英文/中文分号分隔。

```text
/songid 123 456 789
/albumid 111,222,333
/id curator 1702073195

https://music.apple.com/us/album/.../123
https://music.apple.com/us/playlist/.../pl.xxxxx
https://music.apple.com/us/curator/100-best-albums/1702073195
```

### 管理员与订阅命令

- `/amadmin`：管理员面板
- 用 `/guess access` 查看和[管理猜歌白名单](#管理猜歌白名单)
- `/amwlon` / `/amwloff`：开启/关闭用户白名单模式
- `/amwladd <user_id>` / `/amwldel <user_id>`：添加/移除白名单用户
- `/amban <user_id>` / `/amunban <user_id>`：封禁/解封用户
- `/amcachepush`：将音频缓存按顺序转存到归档群
- `/sub artist <artist-url|artist-id>`：订阅艺人新专辑
- `/sub list [enabled|paused]`：查看订阅
- `/sub pause|resume|del <subscription_id>`：暂停、恢复或删除订阅
  - 上次检查后发行的专辑都会在发行当天投递。投递失败会在 1、2、4、8、16 小时后重试。暂停期间发行的专辑不会补发。
- `/subtemp [list|pending|ready|refreshed|artist <关键词>|album <关键词>]`：查看临时发行记录
- `/subrefresh <temporary_release_id>`：正式刷新单个临时发行
- `/subrefreshall`：刷新所有已到期临时发行

`/amwladd`、`/amwldel`、`/amban`、`/amunban` 也支持回复目标用户消息后不带 `user_id` 执行。

权限顺序：

1. `telegram-allowed-chat-ids` 进行 chat 级准入
2. 管理员始终通过用户级校验
3. 黑名单优先于普通白名单
4. 白名单模式开启时，仅管理员和白名单用户可用
5. Inline Query 没有 chat 上下文，只执行用户级权限校验
6. 猜歌还会独立校验私聊用户或群聊的白名单，管理员参与游戏也需通过

## 关键运行配置

### Telegram 与权限

- `telegram-bot-token`
- `telegram-api-url`
- `telegram-proxy-url` / `telegram-no-proxy`
- `telegram-allowed-chat-ids`
- `telegram-admin-user-ids`
- `telegram-user-whitelist-enabled`
- `telegram-forward-chat-id` / `telegram-forward-enabled`
- `lastfm-api-key`：启用歌曲赏析来源

### 缓存、恢复和监控

- `telegram-drop-pending-updates-on-start: false` 补收 Telegram 在停机期间保留的消息，旧命令也可能执行。示例配置选择补收；设为 `true` 或不配置时沿用旧行为，每次启动清空积压。这不影响已保存的下载任务。
- 消息分发队列满时等待，不再因单个聊天拥堵而丢弃消息。同一聊天按接收顺序处理，同批其他聊天可先处理；整批进入内存后才推进轮询偏移量。去重只在本轮运行内有效，进程中断仍可能丢失或重复处理消息。下载队列满时仍会拒绝新任务。
- Bot 重启时优先恢复运行中被打断的任务，再按入队时间恢复等待中的任务。Bot 和 Mini App 等待下载槽位或相同资源时均可取消。已取消的 Bot 任务不会随正常关停快照重新排队。
- `/metrics` 的 `amdl_telegram_updates_{received,duplicate,completed,skipped}_total` 分别统计收到、重复、处理结束和关停时跳过的更新，不含启动时在 Telegram 端清空的消息。`amdl_telegram_update_batches_blocked_total` 统计因队列满而等待的批次数。
- `telegram-storage-backend` 默认为 `sqlite`。`telegram-db-file` 留空时，在 `telegram-cache-file` 同目录创建 `telegram.db`，持久化权限状态、任务、缓存与历史。
- `telegram-cache-file` 和 `telegram-state-file` 指向首次迁移的旧缓存与状态文件。显式使用 `json` 时仍读写这些文件，无法启用 Mini App。
- 首次导入旧数据后，程序会尝试将源文件改名为 `*.migrated`。SQLite 打不开、权限状态导入失败或已有权限状态无法读取时，Bot 停止初始化。请先排查路径、权限和磁盘，避免用空目录或过期 JSON 覆盖当前状态。
- 使用本地磁盘并挂载整个运行目录。旧 JSON 模式也要挂载目录，以便原子替换文件。备份、迁移与回滚见[操作说明](docs/MINIAPP-DEPLOY.zh-CN.md)。
- `telegram-metrics-interval-sec` 和 `telegram-metrics-listen-addr` 控制监控，`telegram-subscription-check-interval-sec` 控制订阅检查频率。
- Bot 与 Mini App 共用每人短时限流和滚动 24 小时额度。SQLite 或旧版 JSON 存储会保存用量，手动和定时重启后继续计数。可通过 `/quota` 或「我的」查看。

### 资源与清理

本地文件默认不保留。以下情况没有可用的 `file_id`，会重新下载：第一次请求某个格式或发送方式（逐首和 ZIP 分别记录，ZIP 无法用单曲的 `file_id` 拼出来）、有曲目下载失败的 ZIP、发送失败的文件、`/rf` 强制刷新，以及 Mini App 的 ZIP。旧版本留在下载目录里的文件不再使用，只在超过容量上限时才会被清理，确认不需要后可手动删除。

Apple 没有提供所选格式的曲目不算下载失败：这样的 ZIP 会在 7 天内复用，每次都会提示缺几首。如果 ZIP 已完整上传但没有收到 Telegram 的回复，Bot 不会重复上传，而是提示先查看聊天。两个任务同时需要同一个文件时只下载一次，后一个任务会等待，然后用 `file_id` 发送。

- `telegram-keep-local-files`（默认 `false`）：文件发送完就从本地删除，失败或取消的任务也一样。同一链接再次请求时直接用 Telegram `file_id` 发送，不重新下载。设为 `true` 则保留在下载目录，由下面的容量上限清理
- `telegram-download-max-gb`
- `telegram-cleanup-interval-sec`
- `telegram-cleanup-scan-interval-sec`
- `telegram-cleanup-protect-sec`
- `telegram-resource-check-interval-sec`
- `telegram-min-free-disk-mb`
- `telegram-min-free-tmp-mb`
- `telegram-max-memory-mb`

## Docker Compose 部署

默认启动 `wrapper-2`、`telegram-bot-api-2`、`bot-2`。仅首次登录用的 `wrapper-init-2` 属于 `init` profile。已有实例先按[升级与备份步骤](docs/MINIAPP-DEPLOY.zh-CN.md)核对数据路径。

### 1. 准备配置和凭据

```sh
git clone https://github.com/wuuduf/applemusic-telegram-bot.git
cd applemusic-telegram-bot
umask 077
test -e config.yaml || cp config.example.yaml config.yaml
test -e .env || cp .env.example .env
mkdir -p rootfs/data data/telegram-bot-api downloads bot-runtime
```

Bot 容器以普通用户运行（默认 UID/GID 1000），不再使用 root。如果宿主机当前用户不是 1000，在 `.env` 里把 `APP_UID`、`APP_GID` 改成 `id -u`、`id -g` 的输出，让容器能读 `config.yaml`、写 `downloads` 和 `bot-runtime`。

**从旧版（root 运行）升级时**，旧容器写入的文件属于 root，需要执行一次：

```sh
docker compose stop bot-2
sudo chown -R "$(id -u):$(id -g)" downloads bot-runtime
docker compose up -d --build bot-2
```

自定义了下载或运行目录的实例，对实际挂载的目录执行同样的 `chown`。

在 `.env` 填写 `TELEGRAM_API_ID`、`TELEGRAM_API_HASH` 和 `TELEGRAM_BOT_TOKEN`。已有 `config.yaml` 中的非空 `telegram-bot-token` 优先。首次登录 Wrapper 还需 `APPLE_ID` 和 `APPLE_PASSWORD`，登录成功后可从 `.env` 移除这两项。不要分享 `.env`、初始化日志或完整的 `docker compose config` 输出。

修改 `config.yaml` 中对应字段。已有实例保留原有存储位置。以下示例使用默认容器服务名和挂载路径。

```yaml
telegram-api-url: "http://telegram-bot-api-2:8081"
decrypt-m3u8-port: "wrapper-2:10020"
get-m3u8-port: "wrapper-2:20020"
alac-save-folder: "/downloads/alac"
aac-save-folder: "/downloads/aac"
atmos-save-folder: "/downloads/atmos"
telegram-storage-backend: "sqlite"
telegram-cache-file: "/app/runtime/telegram-cache.json"
telegram-db-file: "/app/runtime/telegram.db"
```

### 2. 初始化并启动

Wrapper 默认使用 AMD64。ARM64 主机请先按[部署指南](docs/MINIAPP-DEPLOY.zh-CN.md)调整两个 Wrapper 服务的镜像与平台。已有可用登录状态时跳过 `wrapper-init-2`。

```sh
docker compose config --quiet
docker compose --profile init run --rm wrapper-init-2
```

完成登录后，普通 Bot 使用以下命令启动。若同时启用 Mini App，请改用[部署指南中的双文件命令](docs/MINIAPP-DEPLOY.zh-CN.md)，通过宿主机反向代理提供 HTTPS。

```sh
docker compose up -d --build
docker compose ps
docker compose logs -f bot-2
```

仅重建普通 Bot 可执行 `docker compose up -d --build --no-deps bot-2`。单独部署多账号组件时，参见 [wrapper-shim](wrapper-shim/README.md) 和 [wrapper-manager 管理 CLI](tools/wrapper-manager-cli/README.md)。

`telegram-bot-api-2` 固定使用 `aiogram/telegram-bot-api` 的指定版本，避免上游新版本意外改变现有部署。升级时修改 `docker-compose.yml` 中的标签，再执行 `docker compose pull telegram-bot-api-2 && docker compose up -d telegram-bot-api-2`。

## Docker 单容器模式（可选）

下面只启动 Bot；Wrapper 和 Telegram API 必须已经可从容器访问：

```bash
docker build -t applemusic-telegram-bot \
  --build-arg APP_UID="$(id -u)" --build-arg APP_GID="$(id -g)" .

docker run --rm -it \
  --network host \
  -v "$PWD/config.yaml":/app/config.yaml:ro \
  -v "$PWD/downloads":/downloads \
  -v "$PWD/bot-runtime":/app/runtime \
  -e TELEGRAM_BOT_TOKEN=your_bot_token \
  applemusic-telegram-bot --bot
```

## 项目结构

```text
applemusic-telegram-bot/
├── main.go                         # 根 CLI/Bot 入口
├── cmd/
│   ├── applemusic-telegram-bot/    # 可独立构建的应用入口
│   └── mp4decrypt-fallback/        # 非 amd64 Docker 解密 fallback
├── internal/
│   ├── app/                        # Telegram、任务队列、下载流水线
│   │   └── miniapp/               # 随 Go 程序嵌入的 HTML、CSS 和 JavaScript
│   ├── catalog/                    # Apple Music Catalog/艺人/策展人访问
│   ├── cli/                        # CLI 会话与运行逻辑
│   └── storage/                    # 缓存与持久化辅助
├── utils/                          # Apple API、歌词、媒体处理等
├── wrapper-shim/                   # wrapper TCP 到 manager gRPC 的兼容层
├── tools/wrapper-manager-cli/      # manager 登录/登出/状态 CLI
├── docker-compose.yml
├── docker-compose.miniapp.yml      # 可选的本机端口映射
├── config.example.yaml
├── Makefile
└── Dockerfile
```

## 开发与验证

```bash
# Go 主项目
go test ./...
go build .

# wrapper-shim（go.sum 已提交）
cd wrapper-shim
go test ./...
go build ./cmd/wrapper-shim

# wrapper-manager 管理 CLI 状态机测试
cd ..
make wmcli-test
```

## 安全提示

- 不要提交 `.env`、`config.yaml`、`media-user-token`、Telegram Bot Token、Apple ID 密码或 `accounts.tsv`
- 独立部署 `wrapper-manager` 时，将管理端口限制在回环地址或受信网络
- `wrapper-shim` 不提供认证或 TLS，应只运行在受信任的 Docker 网络
- 本地 Telegram Bot API 使用 HTTP 时，只应通过受信任的容器网络访问

## 致谢

- [moeleak/apple-music-downloader-bot](https://github.com/moeleak/apple-music-downloader-bot)
- [zhaarey/apple-music-downloader](https://github.com/zhaarey/apple-music-downloader)
- [WorldObservationLog/wrapper](https://github.com/WorldObservationLog/wrapper)
- [WorldObservationLog/wrapper-manager](https://github.com/WorldObservationLog/wrapper-manager)
