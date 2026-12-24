# 在 Telegram 私聊中启用「声屿」

Mini App 随 Go 程序一起构建。已有 Bot 的用户只需配置 SQLite、独立 HTTPS 域名和监听地址。第一次安装可以按下文的 Compose 步骤准备环境。想先看界面可打开[手机选曲预览](miniapp-previews/mobile.png)或[离线交互原型](miniapp-prototype/index.html)。

## 1. 升级前保护现有数据

**即使不启用 Mini App 和猜歌，新版 Bot 启动时也会把 SQLite 数据库升级到版本 4。** 先让正在发送的任务完成，停止旧 Bot，备份实际使用的整个运行目录和配置。使用默认 Compose 挂载时，宿主机目录是 `./bot-runtime`。自定义路径的实例还要备份对应目录，保留数据库旁的 `-wal`、`-shm`、`-journal` 文件。备份应放在构建目录外，并限制访问。

版本 3 保留已有任务、收藏、会话和用户数据，新增额度和个人订阅存储。升级前只保存在内存中的额度用量无法恢复。升级后短时额度和滚动 24 小时用量会跨重启保留。仍使用 JSON 的 Bot 应同时备份状态文件及其 `.quota.json` 快照。

版本 4 在原有数据基础上新增 `guess_scores`，按聊天和用户保存猜歌累计积分、显示名及最快答题时间。游戏不依赖 Mini App，临时题目和答案不会写入积分表。

使用本地磁盘，保持原有路径和挂载。切换到空目录会创建新库，原有白名单和任务将不可见。首次迁移会导入旧 JSON，成功后尝试改名为 `*.migrated`。该文件仅记录迁移时刻的数据。SQLite 打不开、权限状态导入失败或已存状态无法解析时，Bot 会停止初始化。此时检查路径、磁盘、权限和备份，避免直接删除数据库或切换到过期的 JSON。

## 2. 准备 Compose 环境

从仓库根目录执行。已有配置会保留。

```sh
umask 077
test -e config.yaml || cp config.example.yaml config.yaml
test -e .env || cp .env.example .env
mkdir -p rootfs/data data/telegram-bot-api downloads bot-runtime
```

在 `.env` 中填写个人凭据。`TELEGRAM_API_ID` 和 `TELEGRAM_API_HASH` 供本地 Telegram Bot API 服务使用，`TELEGRAM_BOT_TOKEN` 供 Bot 使用。创建应用凭据可参考 [Telegram 官方说明](https://core.telegram.org/api/obtaining_api_id)。已有 `config.yaml` 中的非空 `telegram-bot-token` 优先。请勿公开 `.env`、配置、完整的 `docker compose config` 输出或初始化日志。仓库历史可能保留旧版的固定凭据，维护者应按 Telegram 官方渠道处理可能的泄露。

首次初始化 Wrapper 时还需设置 `APPLE_ID` 和 `APPLE_PASSWORD`。包含 `$`、`#` 等字符的值可在 `.env` 中用单引号包裹。默认 Wrapper 为 AMD64，ARM64 主机可将 `wrapper-init-2` 和 `wrapper-2` 的 `image` 都改为 `jelly714love/wrapper:arm64`，`platform` 都改为 `linux/arm64`。

```sh
docker compose --profile init run --rm wrapper-init-2
```

按提示完成登录，确认 `rootfs/data` 已持久化后，移除 `.env` 中不再需要的 Apple 登录凭据。已有可用登录状态的实例可跳过初始化。保护 `rootfs/data`，仅允许受信任的容器访问 Wrapper 和本地 Telegram Bot API。

## 3. 配置 Bot

在 `config.yaml` 中修改对应键，避免重复定义。以下路径适用于仓库自带的 Compose。已有实例应沿用原数据位置。

```yaml
telegram-bot-token: ""
telegram-api-url: "http://telegram-bot-api-2:8081"
decrypt-m3u8-port: "wrapper-2:10020"
get-m3u8-port: "wrapper-2:20020"
alac-save-folder: "/downloads/alac"
aac-save-folder: "/downloads/aac"
atmos-save-folder: "/downloads/atmos"
telegram-storage-backend: "sqlite"
telegram-cache-file: "/app/runtime/telegram-cache.json"
telegram-db-file: "/app/runtime/telegram.db"
telegram-miniapp-url: "https://music.example.org"
telegram-miniapp-listen: "0.0.0.0:8090"
telegram-subscription-check-interval-sec: 1800
```

- 将 `music.example.org` 换成自己的独立 HTTPS 域名。使用域名根路径，不能带 `/miniapp`、查询参数或片段。`telegram-miniapp-url` 留空时不监听，也不显示入口。
- 直接在宿主机运行时，设置 `telegram-miniapp-listen: "127.0.0.1:8090"`，沿用本机可达的服务地址和本机存储路径。通过 `go run . --bot` 启动。源码运行不会由 Compose 读取 `.env`，请通过进程环境或 `config.yaml` 配置 Token。
- 建议先限制 `telegram-allowed-chat-ids` 为测试者的私聊 ID，确认用户白名单和黑名单符合预期。启用后，获准的用户可以浏览目录、收藏专辑、订阅艺人、跳转至 Apple Music，以及把任意专辑发送到自己的私聊。服务器须能访问 Apple Music 目录，客户端须能加载 Telegram SDK 和封面。
- 个人新发行提醒和管理员 `/sub` 共用检查间隔，默认每 30 分钟检查一次。个人提醒只发送 Apple Music 链接。`telegram-history-enabled` 控制是否显示 Bot 历史，`telegram-admin-user-ids` 指定可查看管理看板的用户。
- Mini App 与 Bot 使用同一套访问名单和额度，不单独限制专辑。旧配置里的 `telegram-miniapp-allowed-albums` 不再生效，可以删除。请仅处理和发送有权使用的内容。AAC、歌词等功能仍取决于 Bot 的媒体配置和账号可用性。

## 4. 启动并配置 HTTPS

```sh
docker compose -f docker-compose.yml -f docker-compose.miniapp.yml config --quiet
docker compose -f docker-compose.yml -f docker-compose.miniapp.yml up -d --build
docker compose -f docker-compose.yml -f docker-compose.miniapp.yml logs -f bot-2
```

看到 `Mini App listening on` 后，在宿主机运行 `curl -I http://127.0.0.1:8090/` 应返回 200。可选的 [Compose 覆盖文件](../docker-compose.miniapp.yml) 只在宿主机回环地址发布端口。不要直接把 HTTP 端口暴露在公网。保持单个 Bot 实例消费更新和处理任务。

将域名解析至反向代理主机。使用同一宿主机上的 [Caddy](https://caddyserver.com/docs/quick-starts/reverse-proxy) 时，可在 Caddyfile 中加入以下站点并重新加载。

```caddyfile
music.example.org {
    encode zstd gzip
    reverse_proxy 127.0.0.1:8090
}
```

`encode` 用于压缩 API 返回的 JSON。页面文件由 Bot 自行压缩并设置缓存时间，代理无需另外配置。

确保使用有效证书，域名与配置完全一致，代理转发 `Authorization`、`Origin` 和 `Idempotency-Key`。代理只需转发 Mini App 的页面和 API，勿暴露指标服务、Wrapper 或 Telegram Bot API。不要缓存用户响应、记录请求体或认证头。对公网入口设置合理的请求频率限制。

## 5. 验收与排错

1. 从外网访问 `https://music.example.org/` 应能看到登录提示。未登录访问 `/api/v1/me` 应返回 401。
2. 在 Telegram **私聊**向 Bot 发送 `/start` 或 `/help`，点击「打开声屿」。这会登记私聊用户，无需额外配置 BotFather 菜单。登录过期时关闭页面，从私聊重新打开。
3. 测试搜索、收藏、关闭重开后恢复和官方跳转。若没有按钮，检查日志里的 `Mini App disabled`、SQLite、监听端口和访问策略。若目录报错，检查地区、网络和 Apple 目录凭据。
4. 用测试专辑验证选曲顺序、逐首发送、ZIP、取消和失败重试。收到「待确认」时先核对私聊，避免重复发送。再用另一账号确认看不到前一账号的记录。
5. 使用受限的普通账号提交一次任务，对比「我的」与 `/quota` 的滚动 24 小时用量。在该次用量到期前重启 Bot，确认用量继续保留、短时额度随时间恢复。
6. 开启 Bot 历史，在私聊和群聊分别完成任务。确认「任务」可按来源筛选，本人私聊记录可见，群聊和他人记录不可见。私聊 `/history` 应能看到已结束的 Mini App 任务。
7. 在艺人页订阅，再到「我的」打开「艺人订阅」。确认重启后订阅仍在，已有发行不会集中补发。待目录出现符合条件的新发行后，核对私聊链接、用量不变和退订效果。
8. 用管理员账号打开「我的」中的「管理看板」，核对近 7 个 UTC 自然日的任务量、队列与订阅数。Bot 统计包含保留的群聊记录。普通账号没有入口，直接请求 `/api/v1/admin/dashboard` 应返回 403。
9. 在 Telegram iOS、Android 和桌面端分别验证键盘、安全区、返回键和后台恢复。当前浏览器验证使用模拟的 Telegram 和 Apple 上游，无法替代这一步。

## 6. 关闭与回滚

先等待任务完成或取消。关闭整个 Mini App 时，清空 `telegram-miniapp-url`，使用 `docker compose up -d --force-recreate bot-2` 恢复基础配置，撤下站点反向代理。个人新发行提醒随之暂停，SQLite 里的订阅、收藏、任务和额度仍会保留。

回滚旧二进制前，先停机并另存新版本运行目录。旧版无法读取版本 4 的库，必须先恢复升级前的完整备份和匹配的旧配置，再启动旧版。恢复备份会丢弃备份之后的更改，重新处理旧队列前请先核对已交付的消息。

更多信息见[设计与接口](MINIAPP-DESIGN.zh-CN.md)和[项目审查](PROJECT-REVIEW.zh-CN.md)。
