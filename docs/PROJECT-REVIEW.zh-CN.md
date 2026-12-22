# Apple Music Telegram Bot 全仓审查

审查日期为 2026 年 12 月 11 日。基线为 [wuuduf/applemusic-telegram-bot 的 main 分支，提交 4a2af71](https://github.com/wuuduf/applemusic-telegram-bot/tree/4a2af7164fac1de1f6afa89ca1e1171b3e62eaca)。文内行号均指这个版本。

**已保留 Bot 的原有入口，并实现私聊 Mini App「声屿」。** 已有链接的用户仍可以直接发给 Bot。想比较专辑版本、挑选几首歌或重试失败项时，可以在私聊发送 `/start` 打开声屿。该入口默认关闭，需配置 SQLite 和独立 HTTPS 域名。启用后可以浏览、收藏、跳转至 Apple Music，也可以把任意专辑发送到自己的私聊。

[启用与回滚](MINIAPP-DEPLOY.zh-CN.md) · [设计与接口](MINIAPP-DESIGN.zh-CN.md) · [桌面预览](miniapp-previews/desktop.png) · [手机选曲](miniapp-previews/mobile.png) · [任务页](miniapp-previews/tasks.png) · [离线原型](miniapp-prototype/index.html)

## 实施进度

| 范围 | 本次完成 | 仍需处理 |
| --- | --- | --- |
| 部署 | Compose 从环境读取 Telegram API 凭据，排除敏感构建文件，修正服务名和初始化步骤 | 维护者核查历史凭据和发布产物，在目标主机验证 HTTPS 和真实账号 |
| 运行时状态 | SQLite 打不开、首次权限状态导入失败或已有状态无法解析时，Bot 停止初始化 | 升级前停机备份整个运行目录及配置。启动新版 Bot 会将 SQLite 升至版本 4，回滚需要升级前的数据库 |
| 结果与额度 | 修正新生成 ZIP 的成功统计，退款关联原操作。Bot 和 Mini App 共用短时额度和滚动 24 小时用量，支持 SQLite 和 JSON 持久化 | 升级前的内存用量无法补录。旧 Bot 的集合任务仍需区分部分成功和全部成功 |
| 私聊任务 | 保存选曲、偏好、收藏和交付回执，支持去重、取消、失败重试及中断恢复。任务页合并本人 Bot 私聊历史，私聊 `/history` 展示已结束的 Mini App 任务 | Bot 记录仅供查看，个人历史不含群聊。回执不确定时需核对私聊，系统不会自动重发 |
| 艺人订阅 | 按用户、艺人和地区保存新发行提醒，支持退订、去重和失败重试，仅发送官方链接 | 检查目录前 50 条专辑。若送达后、保存前进程退出，可能重复提醒 |
| 管理看板 | 管理员可查看近 7 天任务量、状态、队列及订阅汇总，接口逐次校验权限 | Mini App 按创建时间统计，Bot 按完成时间统计，包含保留的群聊历史 |
| 消息处理 | `telegram-drop-pending-updates-on-start: false` 可补收积压；旧配置仍清空。单聊天或全局队列满时等待，同批其他聊天可先行，增加去重、完成、跳过和拥堵指标 | 轮询偏移量在整批进入内存后推进。进程中断仍可能重复或漏处理，启用补收前需评估过期命令 |
| 取消与恢复 | Bot 和 Mini App 可取消下载槽位及同资源等待。Bot 消除取消与开工之间的竞态，正常关停后不再恢复已取消任务。共享队列为重启前已出队的任务预留恢复空间 | 普通提交仍受原队列上限约束；Mini App 交付中断时继续要求核对回执，不自动重发 |

全量 Go 测试、竞态检测、静态检查、构建和 Compose 配置解析已通过。桌面及移动尺寸的 Chrome 联测使用正式页面、Go 接口和 SQLite，模拟 Telegram 与 Apple 上游。尚未部署到生产环境，未验证真实账号、真机 WebView 和真实文件交付。

下一轮建议验证不同区服、AAC 子类型和嵌入选项的缓存隔离，并评估持久化消息收件箱与跨重启幂等处理，再按实测瓶颈拆分状态快照。产品上可评估个人历史清理、订阅静音和定时摘要。

**第 1 至 5 节保留原始审查结果与当时的优先级。** 其中「当前」指 `4a2af71`，实际进度以上表和附录复测为准。

## 1. 基线优先级

| 次序 | 要做的事 | 为什么优先 | 完成的标志 |
| --- | --- | --- | --- |
| P0 · 部署前 | 清理 Compose 固定凭据，校准部署文档和构建上下文 | 新部署可能使用仓库中的固定配置，文档里的服务也无法按预期启动 | 空白环境按文档能解析出正确服务，缺少必要变量时明确报错 |
| P0 · 开放访问前 | 确定 SQLite 故障时的权限与恢复策略 | JSON 已迁移，回退后不一定有可用的权限和任务记录 | 数据库打不开时拒绝接新任务，恢复后原有策略和队列仍在 |
| P1 · 第一批修复 | 修正 ZIP 统计，统一整批与逐首结果 | 历史记录会直接误导用户和运营人员 | 历史、Bot、任务页面以及统计对同一结果给出相同判断 |
| P1 · 开启配额前 | 统一 24 小时配额定义并持久化 | 当前计数在窗口边界和重启时与用户看到的规则不一致 | 边界、重启、并发、退款测试均通过 |
| P1 · Mini App 写入前 | 区分发起人和接收聊天，持久化选曲，按请求去重 | 同一聊天的串行假设不适用于并发 HTTP 请求 | 两个用户互不影响，同一次点击重发只产生一个任务 |
| P2 · 按数据推进 | 减少整份状态写入，优化排队、取消、缓存和维护成本 | 仅凭代码行数和并发参数无法判断真实瓶颈 | 有可重复的基准，能解释延迟、失败原因和回滚方式 |

P0 表示对应场景上线前应完成，P1 表示下一阶段的正确性工作，P2 可以在有数据后分批推进。这里没有假设已发生线上事故。

## 2. 基线架构与功能

本次基线有 191 个受 Git 跟踪的文件，其中 39 个是 Go 测试文件。主仓以 Go 为主，另有独立适配模块和管理 CLI。仓库原有 HTTP 服务提供健康检查和指标，尚无面向普通用户的 Web 应用。

```text
Telegram 消息 / 回调 / 行内查询                 命令行
             ↓                                  ↓
     轮询 → 按聊天分发                     internal/cli
             ↓                                  ↓
     权限、频率、搜索与选择 ←→ internal/catalog、utils/ampapi
             ↓
     请求去重、队列、Worker、资源检查
             ↓
     缓存命中或媒体处理 → 逐首发送 / ZIP → Telegram
             ↓
     历史、运行时快照、缓存索引 → SQLite 或旧版 JSON
```

| 模块 | 已有能力 | 后续边界 |
| --- | --- | --- |
| [入口](../main.go)、[internal/cli](../internal/cli) | 命令行和 Bot 启动 | 保留现有命令，测试配置解析和缺失依赖的提示 |
| [internal/app](../internal/app) | 消息、权限、任务、媒体处理、发送、订阅、缓存和恢复 | 把任务创建、查询和取消提取成两个入口共用的 Go 方法 |
| [internal/catalog](../internal/catalog)、[搜索交互](https://github.com/wuuduf/applemusic-telegram-bot/blob/4a2af7164fac1de1f6afa89ca1e1171b3e62eaca/internal/app/search_selection.go#L111) | 目录查询、搜索、结果选择 | 让搜索返回结构化结果，Telegram 按钮和网页分别渲染 |
| [internal/storage](../internal/storage)、[SQLite 实现](../internal/app/sqlite_store.go) | 存储辅助逻辑、缓存和历史的逐条读写、运行时快照 | 保留 SQLite，逐步分离任务与权限数据 |
| [utils](../utils) | Apple API、歌词、命令执行、网络和媒体处理 | 对超时、取消、格式选择和错误归类补测试 |
| [wrapper-shim](../wrapper-shim)、[管理 CLI](../tools/wrapper-manager-cli) | 独立 Go 适配模块、Python 账号管理工具 | 保持管理面独立，不向用户 API 暴露账号与底层服务 |
| [监控](https://github.com/wuuduf/applemusic-telegram-bot/blob/4a2af7164fac1de1f6afa89ca1e1171b3e62eaca/internal/app/metrics_http.go#L216)、[CI](../.github/workflows) | `/metrics`、`/healthz`、构建、测试、竞态检查和基础凭据检查 | 新增面向用户结果的指标，检查文档里的部署命令 |

### 已经有的功能

- 支持歌曲、专辑、歌单、电台、MV、艺人、策展人等入口，已有 ALAC、AAC、Atmos、FLAC 相关处理和配置。
- 已有歌词、静态与动态封面、歌曲赏析、逐首或 ZIP 发送、Telegram `file_id` 复用、跨区中文元数据。
- 已有请求跟踪、取消、历史、配额、黑白名单、归档、管理员艺人订阅。新机会在于普通用户的个人关注、偏好和失败恢复。
- 已有重试、资源保护、崩溃后恢复次数上限、模拟服务端到端测试。继续使用这些能力，比另起一套独立队列更容易保持行为一致。

## 3. 逐项审查

下文的「复现」来自本地可重复测试，「配置核对」来自跟踪文件和 Compose 解析，「代码观察」描述实际控制流。涉及用户损失、性能和误命中的影响，除特别说明外均需在隔离环境验证。

### P0 · 部署配置和凭据

**配置核对。** [中文 README 第 228 行](https://github.com/wuuduf/applemusic-telegram-bot/blob/4a2af7164fac1de1f6afa89ca1e1171b3e62eaca/README-CN.md#L228)列出 `wrapper` 和 `manager` 两套 profile。基线 Compose 解析出的默认服务是 `wrapper-2`、`telegram-bot-api-2`、`bot-2`，仅有 `init` profile，没有文档承诺的 manager 和 shim 服务。直接照抄 `logs -f bot` 等命令会找不到对应服务。

基线 `docker-compose.yml` 包含固定的 Telegram API ID 和 API HASH。这里不展示值，也未尝试验证其有效性。它们与 Bot Token 属于不同配置。[安全检查](../.github/workflows/security.yml)主要覆盖示例默认值和 Bot Token 格式。基线的 [.dockerignore](https://github.com/wuuduf/applemusic-telegram-bot/blob/4a2af7164fac1de1f6afa89ca1e1171b3e62eaca/.dockerignore) 尚未显式排除 `.env`、管理 CLI 的真实账号表、运行时账号目录和数据库等。它们存在进入构建上下文的风险，无法据此认定已进入发布镜像。

**建议**

1. 移除仓库中的固定值，改用部署环境注入。确认凭据归属与历史曝光范围，若仍有效，按提供方支持的方式更换或撤销。检查构建日志与已发布产物，避免在工单、日志和示例中二次传播。
2. 把通用单账号部署设为可复现的基线。若继续支持多账号，提供实际可解析的独立覆盖文件或 profile。明确主机名、数据卷、配置路径与备份范围。
3. CI 用占位变量执行 `docker compose config --profiles` 和 `docker compose config --services`，逐个断言文档承诺的服务存在。扩展凭据检查范围，输出文件位置即可。
4. 更新 [CONTRIBUTING.md 第 6 行](https://github.com/wuuduf/applemusic-telegram-bot/blob/4a2af7164fac1de1f6afa89ca1e1171b3e62eaca/CONTRIBUTING.md#L6)的 Go 1.23+。当前 [go.mod](https://github.com/wuuduf/applemusic-telegram-bot/blob/4a2af7164fac1de1f6afa89ca1e1171b3e62eaca/go.mod#L3) 要求 Go 1.26.0，指定工具链 1.26.11。补齐 SQLite 的默认行为、备份和迁移失败处理。

### P0 · SQLite 故障时可能丢失运行时权限视图

**代码观察。** [迁移逻辑](https://github.com/wuuduf/applemusic-telegram-bot/blob/4a2af7164fac1de1f6afa89ca1e1171b3e62eaca/internal/app/sqlite_import.go#L12)会为已导入的旧 JSON 加上 `.migrated` 后缀。[打开数据库失败](https://github.com/wuuduf/applemusic-telegram-bot/blob/4a2af7164fac1de1f6afa89ca1e1171b3e62eaca/internal/app/sqlite_import.go#L129)时会记录日志并继续使用 JSON。[启动流程](https://github.com/wuuduf/applemusic-telegram-bot/blob/4a2af7164fac1de1f6afa89ca1e1171b3e62eaca/internal/app/telegram_bot.go#L102)和[状态恢复](https://github.com/wuuduf/applemusic-telegram-bot/blob/4a2af7164fac1de1f6afa89ca1e1171b3e62eaca/internal/app/telegram_state.go#L444)还要读取运行时白名单开关、黑白名单和任务。此时原始 JSON 可能已经不存在或落后于数据库。实际访问范围还取决于静态配置，未验证发生过权限放宽。

**建议。** 明确指定 SQLite 的部署，在打开数据库或读取关键权限状态失败时暂停接单并标记未就绪。只有显式选择旧后端时才使用 JSON。把恢复流程写成可演练步骤，涉及权限的数据优先于缓存恢复。

**验收。** 用测试数据完成迁移，修改运行时名单，加入待处理任务，再模拟数据库不可用。服务应拒绝新任务并报告原因。恢复数据库后，名单和任务与故障前一致，且不会重复交付。

### P1 · ZIP 已发出，历史却统计失败

**已复现。** 本地样例文件走真实打包和模拟 Telegram 发送流程，收到一次 `sendDocument`，调用返回 `true`，历史保存了 `Result=success(zip)` 和 `Success=false`，总计 1、成功 0、失败 1。

[执行入口](https://github.com/wuuduf/applemusic-telegram-bot/blob/4a2af7164fac1de1f6afa89ca1e1171b3e62eaca/internal/app/download_runner.go#L382)初始化独立的成功标记，[延迟收尾](https://github.com/wuuduf/applemusic-telegram-bot/blob/4a2af7164fac1de1f6afa89ca1e1171b3e62eaca/internal/app/download_runner.go#L403)读取它。[新生成 ZIP 成功分支](https://github.com/wuuduf/applemusic-telegram-bot/blob/4a2af7164fac1de1f6afa89ca1e1171b3e62eaca/internal/app/download_runner.go#L615)更新文本结果并直接返回，未同步该标记。[历史统计](https://github.com/wuuduf/applemusic-telegram-bot/blob/4a2af7164fac1de1f6afa89ca1e1171b3e62eaca/internal/app/download_history.go#L182)和[请求收尾](https://github.com/wuuduf/applemusic-telegram-bot/blob/4a2af7164fac1de1f6afa89ca1e1171b3e62eaca/internal/app/request_tracking.go#L270)依赖这一结果。该复现针对新生成 ZIP，不能推广到所有缓存路径。

**小修复**可以先补齐成功标记并加入回归测试。**长期方案**是让执行函数只返回一个结构化结果，包含选中数、确认交付数、失败项、取消项和交付未知项。历史、消息和指标从这个对象生成。

另一个需回归的分支是[集合逐首发送](https://github.com/wuuduf/applemusic-telegram-bot/blob/4a2af7164fac1de1f6afa89ca1e1171b3e62eaca/internal/app/download_runner.go#L511)。当前 `sentAny` 表示至少发送了一项，无法单独表达整批成功。[Worker 收尾](https://github.com/wuuduf/applemusic-telegram-bot/blob/4a2af7164fac1de1f6afa89ca1e1171b3e62eaca/internal/app/download_workers.go#L59)也不能直接作为业务交付成功率。用「3 首中 2 首成功、1 首失败」「归档生成成功但发送失败」「缓存命中」「取消时已有交付」四组数据覆盖。

### P1 · 日配额与“过去 24 小时”含义不同

**已复现。** [配置说明](https://github.com/wuuduf/applemusic-telegram-bot/blob/4a2af7164fac1de1f6afa89ca1e1171b3e62eaca/config.example.yaml#L103)和[用户提示](https://github.com/wuuduf/applemusic-telegram-bot/blob/4a2af7164fac1de1f6afa89ca1e1171b3e62eaca/internal/app/action_charge.go#L68)描述滚动 24 小时。[实际实现](https://github.com/wuuduf/applemusic-telegram-bot/blob/4a2af7164fac1de1f6afa89ca1e1171b3e62eaca/internal/app/rate_limiter.go#L72)从窗口起点计数，满 24 小时后整桶重置。将配额设为 2、频率设为每秒 1 次、突发容量设为 4，结果如下。

| 相对首次操作的时刻 | 真实滚动窗口应否接受 | 当前结果 |
| --- | --- | --- |
| 0 小时 | 接受 | 接受 |
| 23 小时 | 接受 | 接受 |
| 24 小时 1 秒 | 接受，首次操作已过期 | 接受 |
| 24 小时 2 秒 | 拒绝，最近 24 小时已有两次 | 接受 |

默认日配额为 `0`，代表不限次数。独立的短时令牌桶仍可生效。[Bot 初始化](https://github.com/wuuduf/applemusic-telegram-bot/blob/4a2af7164fac1de1f6afa89ca1e1171b3e62eaca/internal/app/telegram_bot.go#L130)会新建内存计数器，[运行时](https://github.com/wuuduf/applemusic-telegram-bot/blob/4a2af7164fac1de1f6afa89ca1e1171b3e62eaca/internal/app/telegram_bot_runtime.go#L29)支持默认开启的每日重启。计数跨重启不保留的判断来自代码，未做生产重启实验。

**建议。** 若继续承诺滚动 24 小时，按用户和动作记录已接受的时间戳，查询时排除过期记录，退款关联原动作，短时限流留在内存。若产品本意是固定窗口，则应同步修改配置、帮助和 `/quota` 文案，并持久化窗口边界。明确一次多选算一次请求还是按曲目计费，再单独限制单批规模。

### P1 · 用户归属、去重与权限

**代码观察。** [持久化请求](https://github.com/wuuduf/applemusic-telegram-bot/blob/4a2af7164fac1de1f6afa89ca1e1171b3e62eaca/internal/app/telegram_state.go#L20)有 `ChatID`，缺少独立发起人和任意曲目子集。[取消命令](https://github.com/wuuduf/applemusic-telegram-bot/blob/4a2af7164fac1de1f6afa89ca1e1171b3e62eaca/internal/app/telegram_commands.go#L29)和[取消实现](https://github.com/wuuduf/applemusic-telegram-bot/blob/4a2af7164fac1de1f6afa89ca1e1171b3e62eaca/internal/app/request_tracking.go#L297)按聊天和请求号查找。群内已获准成员共享操作范围，这与 README 中的聊天语义一致，但个人任务中心需要更窄的范围。

[动作扣额](https://github.com/wuuduf/applemusic-telegram-bot/blob/4a2af7164fac1de1f6afa89ca1e1171b3e62eaca/internal/app/action_charge.go#L20)按聊天暂存一次消息的结果，依赖当前分发器的同聊天串行特性。并发 HTTP、重试和两个设备同时提交时，这个前提不成立。

**建议。** 新任务保存发起用户、实际接收聊天、来源、选中的有序曲目 ID、版本和选项快照。写入时以用户和幂等键建立唯一约束，把扣额、任务记录和待执行状态放进同一个事务。旧群聊记录无法确定发起人时，保留旧 Bot 的访问方式，不自动归属给当前打开网页的人。第一版只支持已建立私聊的本人接收任务。

### P1 · 启动和拥堵时的消息处理

**代码观察。** [启动轮询](https://github.com/wuuduf/applemusic-telegram-bot/blob/4a2af7164fac1de1f6afa89ca1e1171b3e62eaca/internal/app/telegram_polling.go#L10)先清除待处理更新，随后跳过积压。正常轮询在更新本地 offset 后调用 `Submit`，没有检查返回值。[分发器](https://github.com/wuuduf/applemusic-telegram-bot/blob/4a2af7164fac1de1f6afa89ca1e1171b3e62eaca/internal/app/update_dispatcher.go#L98)对单聊天和全局容量的处理不同，单聊天达到 50 条会拒绝并记录日志，全局上限 1000 会等待。下一次携带更大 offset 拉取时，被拒绝的更新可能已无法重取。

**建议。** 把启动丢弃策略做成显式选项，并记录按原因分类的计数。需要可靠接收时，在推进确认位置前持久化 `update_id` 和必要的请求信息，按 ID 去重。容量不足要有可见反馈，避免用户反复重发。保留同一聊天顺序，不要让单一聊天长期占住全局。

**验收。** 在模拟服务下分别覆盖重启前积压、单聊天超过容量、多个聊天并发、处理异常和重新投递。记录接收、拒绝、去重、完成数量，检查是否每条都有去向。

### P2 · 可取消的等待与资源调度

[并发闸门](https://github.com/wuuduf/applemusic-telegram-bot/blob/4a2af7164fac1de1f6afa89ca1e1171b3e62eaca/internal/app/download_core_gate.go#L42)先按资源加锁，再等待全局槽位。等待阶段没有接收取消信号。默认核心并发 1、上限 4，外层还有 Worker 限制。仅增加 Worker 数量可能只增加等待者。

让两段等待都能响应 `context` 取消，释放已取得的资源，清理等待者计数。先记录排队、同资源等待、核心处理、发送四段耗时，再根据 CPU、磁盘和外部限流决定是否加并发。验证同一资源串行、不同资源受上限保护、等待时取消不会占用后续槽位。

### P2 · 文件缓存与进行中任务的匹配条件

**待验证风险。** [缓存规则](https://github.com/wuuduf/applemusic-telegram-bot/blob/4a2af7164fac1de1f6afa89ca1e1171b3e62eaca/internal/app/telegram_cache.go#L54)中 ZIP、MV 保存了较丰富的选项，音频键主要由曲目 ID、格式和压缩标记组成。[复用条件](https://github.com/wuuduf/applemusic-telegram-bot/blob/4a2af7164fac1de1f6afa89ca1e1171b3e62eaca/internal/app/download_runner.go#L16)已排除部分非默认嵌入选项，但 AAC 子类型、区服和元数据策略仍需测试。[进行中请求键](https://github.com/wuuduf/applemusic-telegram-bot/blob/4a2af7164fac1de1f6afa89ca1e1171b3e62eaca/internal/app/download_enqueue.go#L18)也未完整表达嵌入差异。当前没有真实错发样本。

将三个问题分开处理。幂等键判断同一次提交，进行中请求键判断能否共享一次处理，产物键判断文件内容能否复用。对所有会改变文件字节或标签的有效配置生成版本化摘要。专辑 ZIP 额外包含所选曲目及顺序。新旧键分代，旧条目无法判断时重新生成。对照测试同曲不同 AAC 配置、中文标签、区服、嵌入开关和不同选曲组合。

### P2 · 状态写入和模块边界

[运行状态](https://github.com/wuuduf/applemusic-telegram-bot/blob/4a2af7164fac1de1f6afa89ca1e1171b3e62eaca/internal/app/telegram_state.go#L55)包含待选项、订阅、请求、偏好、搜索元数据和权限等。[保存逻辑](https://github.com/wuuduf/applemusic-telegram-bot/blob/4a2af7164fac1de1f6afa89ca1e1171b3e62eaca/internal/app/telegram_state.go#L232)仍会生成整份快照，SQLite 的 [runtime_state](https://github.com/wuuduf/applemusic-telegram-bot/blob/4a2af7164fac1de1f6afa89ca1e1171b3e62eaca/internal/app/sqlite_store.go#L131) 也存成一条记录。缓存和历史已按条写入。[单连接](https://github.com/wuuduf/applemusic-telegram-bot/blob/4a2af7164fac1de1f6afa89ca1e1171b3e62eaca/internal/app/sqlite_store.go#L99)有助于简化并发写入，是否导致延迟需测量。

优先迁出需要按用户查询和原子更新的任务、子任务、配额与权限。短期待选面板可继续使用快照。记录快照大小、保存耗时、数据库等待、恢复耗时，先测真实数据规模再考虑更换数据库。

`internal/app` 约 3.1 万行，包含测试。发送、订阅、缓存、赏析四个文件分别约为 1605、1194、1016、954 行。建议从新增业务需要调用的边界拆起，先分离目录查询和任务服务，再抽出交付与订阅逻辑。每次移动保留原有端到端测试，避免同时重写所有模块。

## 4. 扩展方向

| 功能 | 用户收益 | 已有基础 | 建议阶段与主要成本 |
| --- | --- | --- | --- |
| 区分同名发行版、原版与豪华版 | 减少选错专辑的概率 | 目录、搜索、艺人和区服信息 | 首版，展示年份、曲数、版本与区服，缺失字段不猜测 |
| 专辑内任意多选，保存选曲草稿 | 不必逐个发送链接 | 集合任务、发送设置 | 首版，需要在队列、缓存、恢复三个环节保留完全相同的子集 |
| 个人任务中心与只重试失败项 | 不翻聊天记录，也不重复接收成功项 | 请求跟踪、历史和取消 | 首版，需要先完成逐项状态与归属 |
| 收藏、最近访问、默认设置 | 常用内容能快速回到原位置 | 聊天偏好、历史 | 第二阶段，按用户存储，提供清除入口 |
| 个人艺人关注与新发行摘要 | 有主动回访的理由 | 已有管理员订阅与发行检查 | 第二阶段，检测结果复用，通知按人去重，可退订和静音 |
| 跨区版本和中文标签预览 | 提交前看清最终使用的元数据 | 已有跨区中文元数据 | 第二阶段，显示来源和缺失字段，验证缓存隔离 |
| 运营故障摘要 | 区分排队、处理、发送和外部接口问题 | 健康检查、指标、历史 | 随后端改造进行，限制管理员访问，不记录完整搜索词或凭据 |
| 网页播放器、社交动态、公开群任务、支付 | 需求与授权条件都不明确 | 当前项目主要围绕 Bot 交付 | 暂缓，分别验证真实使用需求、权限和平台条款 |

面向公众时，先确认所用目录、封面、歌词、媒体和交付方式的授权。使用 MusicKit 时应单独核对 [Apple 开发者协议第 3.3.6(D) 节](https://developer.apple.com/support/terms/apple-developer-program-license-agreement/)。仅凭用户能访问某条目，无法推导出可以再分发相关文件。

## 5. 验证记录

本地环境为 macOS ARM64、Go 1.26.11。以下是原仓库检查，与附录中额外设计的两项失败用例分开记录。

| 检查 | 结果 |
| --- | --- |
| `go test -count=1 -cover ./...` | 通过 |
| `go vet ./...`、`go build -o /dev/null .` | 通过 |
| `go test -race -count=1 ./...` | 通过 |
| `wrapper-shim` 独立模块的竞态测试、静态检查与构建 | 通过 |
| `make wmcli-test` | 8 项通过 |
| Compose 静态解析 | 解析成功，服务与文档不一致 |
| 下方两项诊断测试 | 在当前基线按预期失败，分别复现 ZIP 统计和配额边界问题 |

主要包的语句覆盖率如下。结果来自基线测试，覆盖率高低不能直接换算成故障概率。

| 包 | 覆盖率 | 包 | 覆盖率 |
| --- | ---: | --- | ---: |
| `internal/app` | 47.7% | `internal/catalog` | 64.6% |
| `internal/cli` | 37.5% | `internal/storage` | 88.0% |
| `utils/ampapi` | 34.0% | `utils/cmdrunner` | 72.6% |
| `utils/lyrics` | 57.0% | `utils/runv2` | 63.2% |
| `utils/runv3` | 17.5% | `utils/task` | 7.6% |

下一批测试优先覆盖真实交付结果、重启恢复、并发提交、取消和缓存隔离。没有启动真实 Apple Music、Telegram 或 Wrapper 服务，没有验证账号、生产吞吐量、真实文件发送、长时间稳定性及跨区结果。竞态测试通过只说明本次执行覆盖的路径未报告竞态。

## 附录 · 无需修改业务文件的复现方法

在仓库根目录运行以下命令。Go 的 `-overlay` 会把[两个诊断用例](review-probes/outcome_test.go.txt)临时映射为 `internal/app` 下的测试文件。它们复用现有模拟服务和可注入时钟，不要求真实凭据。

```sh
go test -overlay=docs/review-probes/overlay.json \
  -run '^TestReview(ZipOutcome|QuotaWindow)$' -count=1 -v ./internal/app
```

在基线版本上，ZIP 成功标记和滚动窗口限额两条断言均失败。本次修复后用同一命令复测，两项均通过。

- ZIP 交付返回 `Success=true`，总数 1、成功 1、失败 0。
- 限额设为每 24 小时 2 次时，第 0 小时、第 23 小时、第 24 小时零 1 秒的请求均获准，第 24 小时零 2 秒的请求被拒绝。此时只有第一笔用量已过期。
