# Apple Music Telegram Bot (Go)

English · [简体中文](README-CN.md)

An Apple Music download bot built for Telegram. It handles songs, albums, playlists, stations, music videos, artist pages and curator pages, and adds a task queue, cache reuse, recovery after restarts, user permissions and subscription monitoring.

Demo bot: [@jellyamdl_bot](https://t.me/jellyamdl_bot)

## Telegram Mini App "声屿"

Send `/start` or `/help` in a private chat and tap "打开声屿" (Open 声屿) to search songs, albums and artists, save albums, create tasks track by track and see what was sent. You can also send an existing link straight to the bot.

[Enabling and rolling back](docs/MINIAPP-DEPLOY.zh-CN.md) · [Pages and API](docs/MINIAPP-DESIGN.zh-CN.md) · [Project review](docs/PROJECT-REVIEW.zh-CN.md) · [Desktop screenshot](docs/miniapp-previews/desktop.png) · [Mobile screenshot](docs/miniapp-previews/mobile.png) · [Offline prototype](docs/miniapp-prototype/index.html) (these documents are in Chinese)

The Mini App is off by default. It needs SQLite and its own HTTPS domain. Allowed users can browse the catalog, save albums, subscribe to new releases from artists, and see their Mini App tasks and their own bot private-chat history by source on the [tasks page](docs/miniapp-previews/history.png). New-release alerts only send the Apple Music link. Admins can open a [seven-day dashboard](docs/miniapp-previews/dashboard.png) under "我的" (Me), and use `telegram-miniapp-allowed-albums` to choose which albums the Mini App may send in private chats.

**Stop the bot and back up the whole runtime folder and config before upgrading.** On startup the bot upgrades SQLite databases to version 4 and adds a table for game scores, even when the game and Mini App are disabled. Rolling back to an old build needs the database from before the upgrade. Compose users also need to move their Telegram API credentials into environment variables.

## Project lineage

This repository: [`wuuduf/applemusic-telegram-bot`](https://github.com/wuuduf/applemusic-telegram-bot)

Forked from, in order:

1. `alacleaker/apple-music-alac-downloader`
2. `zhaarey/apple-music-downloader`
3. `moeleak/apple-music-downloader-bot`
4. `wuuduf/applemusic-telegram-bot` (this repository)

This repository keeps building on upstream, focusing on Telegram runtime stability, queue recovery, admin tools and the Mini App private-chat experience. The bundled Compose file uses a single-account `wrapper`. Multi-account components are deployed separately.

## Features

- Download types: `song` / `album` / `playlist` / `station` / `music-video`
- Artists: all albums, all songs, music videos, profile image, album covers and animated covers
- Curators: expands the album list on a curator page
- Audio formats: ALAC, Atmos, AAC, with optional FFmpeg post-processing
- Extra outputs: static covers, animated covers, LRC/TTML lyrics, song notes
- Sending to Telegram: one by one or as a ZIP, with automatic fallback when a file is too large
- Telegram `file_id` cache: audio, video and ZIP files are reused directly
- Task system: 1 to 4 workers, queue lookup, cancelling a single task, state snapshot recovery
- Stability: global `retry_after` backpressure, resource guard, folder quota cleanup, error log rotation, daily automatic restart
- Permissions: chat allow-list, admins, user allow-list mode and block list
- Archiving: live song archiving, bulk forwarding of cached audio
- Artist subscriptions: detects new albums, keeps temporary release records and runs the final refresh download
- [Guess the song](#guess-the-song) lets you play solo or with friends using charts, playlists or local tracks. Each chat has its own leaderboard.
- Wrapper backend: the classic single-account `wrapper`, or multi-account `wrapper-manager + wrapper-shim`

## Requirements

### Running from source

- Go `1.26.0`; the toolchain `1.26.12` set in `go.mod` is recommended (with an older local Go, the `go` command downloads it automatically)
- [wrapper](https://github.com/WorldObservationLog/wrapper), or [wrapper-manager](https://github.com/WorldObservationLog/wrapper-manager) plus this repository's `wrapper-shim`
- [MP4Box / GPAC](https://gpac.io/downloads/gpac-nightly-builds/)
- [mp4decrypt / Bento4](https://www.bento4.com/downloads/) (music videos); non-amd64 Docker images use the built-in Go fallback
- `ffmpeg` for the guessing game, FLAC, animated covers and optional transcoding. Install `ffprobe` as well to check clip duration.

### Docker Compose

The Docker image already includes GPAC, FFmpeg and the decryption tools the bot needs. The host mainly needs:

- Docker Engine / Docker Desktop
- Docker Compose v2 (`docker compose`)
- `make` (only for the `wrapper-manager` account shortcuts)

## Quick start (from source)

### 1. Prepare the config

```bash
test -e config.yaml || cp config.example.yaml config.yaml
```

Set at least:

- `telegram-bot-token`, or the `TELEGRAM_BOT_TOKEN` environment variable
- `media-user-token` (needed for lyrics, AAC-LC, stations, music videos and more)
- reachable `decrypt-m3u8-port` and `get-m3u8-port`

You usually don't need `authorization-token`: the program fetches a temporary token from Apple Music Web and caches it.

Common optional settings:

- `storefront`: default search storefront, such as `us` / `jp`
- `telegram-allowed-chat-ids`: chats allowed to use the bot (empty = everyone)
- `telegram-admin-user-ids`: admin user IDs
- `telegram-forward-chat-id`: archive group chat ID
- `telegram-proxy-url` / `telegram-no-proxy`: network policy for the Telegram API

See [`config.example.yaml`](./config.example.yaml) for every field.

#### Chinese metadata and lyrics from another storefront (optional)

```yaml
storefront: "tr"           # the storefront used for audio downloads and search stays the same
metadata-storefront: "cn"  # try Chinese tags and lyrics first; empty means off
```

When enabled, the bot tries the configured storefront, then `cn`, `tw`, `hk` and `us` (without repeats), and lyrics finally fall back to the download storefront. The ISRC of the same song ID must not conflict. When the IDs differ across storefronts, it needs an exact ISRC match and a valid duration no more than 2 seconds apart, and it skips the match if it isn't unique or the search results still have more pages. It only uses Chinese fields the catalog actually provides. If the original field already contains Chinese characters, it keeps the original value (including the genre and album artist actually written), and it never translates or guesses. Without a match, the original tags and any available lyrics are kept.

Metadata never changes the audio download storefront, the original track or file names. The extra lookups for each song share a budget of at most 8 seconds and leave time for the lyrics fallback to the original storefront. Existing local files and the Telegram `file_id` cache are not retagged automatically; force a new download to apply new settings. This option only affects the tags and lyrics written while downloading songs. It doesn't change the standalone `/ly` lyrics export or search results.

### 2. Start the Telegram bot

Start and sign in to `wrapper` or `wrapper-manager` on its own first, then run:

```bash
go run . --bot
```

### 3. CLI mode

```bash
# Download an album
go run . 'https://music.apple.com/us/album/.../1234567890'

# Download a single song
go run . --song 'https://music.apple.com/us/song/.../1234567890'

# Search
go run . --search song 'Taylor Swift'
```

The source code is the reference for the available CLI flags:

```bash
go run . --help
```

## Telegram commands

### Everyday commands

- `/start`, `/help`, `/h`: help; with the Mini App enabled, also shows its entry in allowed private chats
- `/i`: shows the current `chat_id`; can also download by resource ID
- `/sg <keywords>`: search songs
- `/dg <song name or artist - song name>`: request a song; downloads the first match directly (no selection panel)
- `/sa <keywords>`: search albums
- `/sr <keywords>`: search artists
- `/s <song|album|artist> <keywords>`: combined search
- `/u <Apple Music link...>`: parse and download one or more links
- `/rf <Apple Music link>`: clear the cache and force a new download and upload
- `/ap <artist-url|artist-id>`: export an artist's profile image, album covers and animated covers
- `/cv <url|type id>`: download only the static cover
- `/ac <url|type id>`: download only the animated cover
- `/ly <song|album target>`: export lyrics files
- `/status`: global queue, workers and runtime metrics
- `/queue`: queued and running tasks for the current chat
- `/history [n]` (alias `/hist`): in a private chat, merges your finished bot and Mini App tasks; in a group, lists only that group's records
- `/quota`: your download quota (how many you can start in a row, used/limit over the last 24 hours, and when it resets)
- `/cancel <request_id>`: cancel a task in the current chat
- `/st [value]`: view or change format, lyrics, language, ZIP, worker, automatic attachment and song note settings
- `/amwhoami`: shows your `user_id / chat_id`
- `/guess` opens the game menu. Send `/guess 5` for five rounds or `/guess rank` for the chat leaderboard.

### Guess the song

**Private and group game allowlists are both on by default, including on upgrades that omit these settings.** Empty lists block play. Bot admins can send `/guess allow private` in their own private chat or `/guess allow group` in the target group. See [Manage game access](#manage-game-access).

Send `/guess` in an approved chat to choose a song pool, clip mode and number of rounds. The default game draws ten songs from Apple Music charts in mainland China, Hong Kong and Taiwan. Each voice message contains a random 15-second clip. Hard mode uses five seconds. Each chat can host one game at a time.

**Reply directly to the current voice message** with `Artist - Title` or `Artist / Title`. The first correct reply within 60 seconds earns one point. You can try again without a penalty. Both parts must match. The bot ignores case, whitespace and common punctuation, and accepts simplified and traditional Chinese. You can omit trailing notes such as `(Live)`, `[2011 Remaster]` and `(feat. Guest)`. Other subtitles still count. In private chats, the bot tells you when you have one part right.

| Action | How it works |
| --- | --- |
| Find the current clip | Send `/guess` during a game to check the round and time remaining. |
| Get a hint | Tap **Hint** for the artist's initial and title length. After 20 seconds you can see part of the title. After 40 seconds you can see the artist. Only you see hints and the **Scores** popup. |
| Play a fixed number of rounds | Use `/guess 1` through `/guess 20`. The next song starts five seconds after the reveal. The game ends early if it runs out of distinct songs. |
| Decide after each song | Use `/guess free`. The host chooses whether to continue after each reveal. The game ends after 110 seconds of inactivity between songs. Pools with at least two playable tracks reshuffle when exhausted. |
| Control the game | The host or a bot admin can use the buttons or send `/guess skip`, `/guess next` or `/guess stop`. |
| Check your rank | `/guess rank` shows the chat's top ten by points, with fastest time breaking ties. Tap **My stats** for a private view of your rank, points and best time. |
| Review or replay | Results show the fastest correct reply and any winning streak. Tap **Track list** to browse up to 20 revealed songs. The host or a bot admin can tap **Play again** to reuse the settings. |

Fixed games prepare the next clip when resources are available. New games favor songs outside the chat's last 20 rounds. Clips bypass the download queue and archive and use no download quota. Scores persist in SQLite or legacy JSON storage. Active games, recaps and recent song lists stay in memory and clear on restart. The results panel expires after two minutes of inactivity.

#### Manage game access

The bot checks its global chat and user permissions first. The game then checks the sender's user ID in private chats or the chat ID in groups and supergroups. Members who pass the global checks can play in approved groups without private approval. Both lists apply only to the game. Channels cannot play.

Admins configured in `telegram-admin-user-ids` can manage both lists before they have permission to play. Use `/amwhoami` to find IDs. Replace the sample IDs below and use a private chat when specifying other users or groups.

| Action | Bot admin command |
| --- | --- |
| Show both switches and counts | `/guess access` |
| Approve a private user | `/guess allow private 123456789` |
| Approve a group | `/guess allow group -1001234567890` |
| Check a specific entry | `/guess access private 123456789` or `/guess access group -1001234567890` |
| Revoke access | `/guess remove private 123456789` or `/guess remove group -1001234567890` |

Omit the ID for your own private chat or the current group. Changes apply once saved to SQLite or legacy JSON. Revoking access ends the affected game when its allowlist is on. Old buttons check access again. Global commands such as `/amwladd` and `/amwloff` leave the game lists unchanged.

You can also seed the lists in `config.yaml` and restart. Use positive private user IDs and negative group chat IDs. Explicitly setting either switch to `false` leaves only global bot permissions in effect for that chat type.

```yaml
telegram-guess-private-whitelist-enabled: true
telegram-guess-private-user-ids: []
telegram-guess-group-whitelist-enabled: true
telegram-guess-group-chat-ids: []
```

Commands leave the config file intact. Saved grants and revocations take precedence over the config. For example, a group removed by command stays blocked after restart even if listed in the file. Restoring the configured permission by command clears that override.

#### Configure song pools

Edit `config.yaml` and restart the bot. Replace the example URL with a public Apple Music playlist. The bot loads up to 50 songs from each of six regional [charts](https://developer.apple.com/documentation/applemusicapi/charts) and up to five pages of [tracks](https://developer.apple.com/documentation/applemusicapi/fetch-a-relationship-on-this-resource-by-name-707nb) for each of eight configured playlists. It caches catalog data for ten minutes.

```yaml
telegram-guess-enabled: true
telegram-guess-storefronts: [cn, hk, tw]
telegram-guess-playlists:
  - name: "Favorites"
    url: "https://music.apple.com/us/playlist/your-playlist/pl.replace-me"
telegram-guess-audio-dir: ""
telegram-guess-local-dir: ""
```

Use only audio you have permission to clip and share. Charts and playlists use Apple Music previews by default, so the random start time falls within the preview. Both local options support random excerpts from full tracks and a 15-second intro mode.

- Set `telegram-guess-local-dir` to a folder of files named `Artist - Title.m4a`, with spaces around the hyphen. This pool skips hidden files, subfolders and symbolic links and makes no Apple Music lookup. Choose **Local songs**, send `/guess local` for ten rounds, or use `/guess local 5` or `/guess local free`.
- Set `telegram-guess-audio-dir` to a separate folder of files named by Apple Music song ID, such as `123456789.m4a`. Charts and playlists then use only tracks with matching local files. There is no fallback to previews.

Both folders support `.m4a`, `.mp3`, `.flac` and `.wav`. Keep them outside download cleanup paths. In Docker, mount them read-only and configure the in-container paths. All chats approved for the game can select the configured pools.

The bot skips short tracks. If a clip is too quiet or at least half silent, random and hard modes try another position once. Intro mode moves to another song. The bot strips source tags and artwork, encodes mono AAC-LC at 24 kHz and a target of 32 kbps, and sends the M4A via Telegram's [sendVoice](https://core.telegram.org/bots/api#sendvoice). Temporary audio files are removed after encoding. If Telegram returns a rate limit with a retry delay, the bot retries the voice upload once. Check the pool, track duration, FFmpeg and voice permissions if no clips arrive. Set `telegram-guess-enabled: false` to disable the game.

### IDs and batch downloads

- `/songid`
- `/albumid`
- `/playlistid`
- `/stationid`
- `/mvid`
- `/artistid`
- `/id <song|album|playlist|station|mv|artist|curator> <id...>`

You can send several Apple Music links in one message. Separate multiple IDs with spaces, commas or semicolons (ASCII or full-width).

```text
/songid 123 456 789
/albumid 111,222,333
/id curator 1702073195

https://music.apple.com/us/album/.../123
https://music.apple.com/us/playlist/.../pl.xxxxx
https://music.apple.com/us/curator/100-best-albums/1702073195
```

### Admin and subscription commands

- `/amadmin`: admin panel
- Use `/guess access` to [manage game access](#manage-game-access)
- `/amwlon` / `/amwloff`: turn user allow-list mode on or off
- `/amwladd <user_id>` / `/amwldel <user_id>`: add or remove an allow-listed user
- `/amban <user_id>` / `/amunban <user_id>`: block or unblock a user
- `/amcachepush`: forward cached audio to the archive group in order
- `/sub artist <artist-url|artist-id>`: subscribe to an artist's new albums
- `/sub list [enabled|paused]`: list subscriptions
- `/sub pause|resume|del <subscription_id>`: pause, resume or delete a subscription
  - Every album released since the last check is delivered, on its release date. A failed delivery is retried after 1, 2, 4, 8 and 16 hours. Albums released while a subscription is paused are skipped.
- `/subtemp [list|pending|ready|refreshed|artist <keywords>|album <keywords>]`: view temporary release records
- `/subrefresh <temporary_release_id>`: run the final refresh for one temporary release
- `/subrefreshall`: refresh every temporary release that is due

`/amwladd`, `/amwldel`, `/amban` and `/amunban` also work without a `user_id` when sent as a reply to the target user's message.

Permission order:

1. `telegram-allowed-chat-ids` admits chats
2. Admins always pass the user-level check
3. The block list wins over the normal allow-list
4. With allow-list mode on, only admins and allow-listed users can use the bot
5. Inline queries have no chat context, so only the user-level check runs
6. The song game also checks its private or group allowlist for all players, including admins

## Key runtime settings

### Telegram and permissions

- `telegram-bot-token`
- `telegram-api-url`
- `telegram-proxy-url` / `telegram-no-proxy`
- `telegram-allowed-chat-ids`
- `telegram-admin-user-ids`
- `telegram-user-whitelist-enabled`
- `telegram-forward-chat-id` / `telegram-forward-enabled`
- `lastfm-api-key`: enables the song notes source

### Cache, recovery and monitoring

- `telegram-drop-pending-updates-on-start: false` picks up the messages Telegram kept while the bot was down, so old commands may also run. The example config picks them up. Setting it to `true`, or leaving it out, keeps the old behavior of clearing the backlog on every start. Saved download tasks are not affected.
- When the message dispatch queue is full, the bot waits instead of dropping messages because one chat is busy. Each chat is handled in the order received, and other chats in the same batch can go first. The polling offset only moves once the whole batch is in memory. Duplicate detection only lasts for the current run, so a process crash can still lose or repeat messages. New tasks are still refused when the download queue is full.
- On restart, the bot first resumes tasks that were interrupted while running, then resumes waiting tasks in the order they were queued. Both bot and Mini App tasks can be cancelled while waiting for a download slot or the same resource. Cancelled bot tasks are not requeued by a normal shutdown snapshot.
- In `/metrics`, `amdl_telegram_updates_{received,duplicate,completed,skipped}_total` count updates received, duplicated, finished and skipped at shutdown, not counting messages cleared on Telegram's side at start. `amdl_telegram_update_batches_blocked_total` counts batches that waited because the queue was full.
- `telegram-storage-backend` defaults to `sqlite`. With `telegram-db-file` empty, `telegram.db` is created next to `telegram-cache-file` and stores permission state, tasks, cache and history.
- `telegram-cache-file` and `telegram-state-file` point to the old cache and state files imported on the first migration. With `json` set explicitly, the bot still reads and writes those files, and the Mini App can't be enabled.
- After the first import, the program tries to rename the source files to `*.migrated`. If SQLite can't open, the permission state import fails, or the existing permission state can't be read, the bot stops starting up. Check the paths, permissions and disk first, so an empty folder or stale JSON doesn't overwrite the current state.
- Use a local disk and mount the whole runtime folder. The legacy JSON mode also needs the folder mounted so files can be replaced atomically. See the [operations guide](docs/MINIAPP-DEPLOY.zh-CN.md) for backup, migration and rollback.
- `telegram-metrics-interval-sec` and `telegram-metrics-listen-addr` control monitoring, and `telegram-subscription-check-interval-sec` controls how often subscriptions are checked.
- The bot and Mini App share a short-term rate limit and a rolling 24-hour quota per person. SQLite or the legacy JSON storage saves usage, so counts carry on after manual and scheduled restarts. Check it with `/quota` or under "我的" (Me).

### Resources and cleanup

Local files are not kept by default. A new download is needed when there is no usable `file_id`: the first request for a format or transfer method (one by one and ZIP are cached separately, because a ZIP can't be assembled from the `file_id`s of songs), a ZIP with tracks that failed to download, files that could not be sent, a forced refresh with `/rf`, and ZIPs from the Mini App. Files that older versions left in the save folders are no longer used. They are only removed when the size limit is exceeded, so delete them by hand if you don't need them.

Tracks that Apple does not offer in the chosen format don't count as failed: such a ZIP is reused for 7 days, and the bot says each time how many tracks are missing. If Telegram received a whole ZIP but its answer got lost, the bot does not upload it again and asks you to check the chat first. When two tasks want the same file at the same time, the second one waits and gets the `file_id`.

- `telegram-keep-local-files` (default `false`): files are deleted from disk as soon as they are sent, also when a task fails or is canceled. The same link is then answered with the Telegram `file_id` instead of a new download. With `true` they stay in the save folders until the size limit below removes them
- `telegram-download-max-gb`
- `telegram-cleanup-interval-sec`
- `telegram-cleanup-scan-interval-sec`
- `telegram-cleanup-protect-sec`
- `telegram-resource-check-interval-sec`
- `telegram-min-free-disk-mb`
- `telegram-min-free-tmp-mb`
- `telegram-max-memory-mb`

## Docker Compose deployment

By default this starts `wrapper-2`, `telegram-bot-api-2` and `bot-2`. `wrapper-init-2`, used only for the first sign-in, belongs to the `init` profile. For an existing setup, check the data paths with the [upgrade and backup steps](docs/MINIAPP-DEPLOY.zh-CN.md) first.

### 1. Prepare the config and credentials

```sh
git clone https://github.com/wuuduf/applemusic-telegram-bot.git
cd applemusic-telegram-bot
umask 077
test -e config.yaml || cp config.example.yaml config.yaml
test -e .env || cp .env.example .env
mkdir -p rootfs/data data/telegram-bot-api downloads bot-runtime
```

The bot container runs as a regular user (UID/GID 1000 by default), not as root. If your host user isn't 1000, set `APP_UID` and `APP_GID` in `.env` to the output of `id -u` and `id -g`, so the container can read `config.yaml` and write to `downloads` and `bot-runtime`.

**When upgrading from an older version that ran as root**, files written by the old container belong to root. Run this once:

```sh
docker compose stop bot-2
sudo chown -R "$(id -u):$(id -g)" downloads bot-runtime
docker compose up -d --build bot-2
```

If you changed the download or runtime folders, run the same `chown` on the folders you actually mount.

Fill in `TELEGRAM_API_ID`, `TELEGRAM_API_HASH` and `TELEGRAM_BOT_TOKEN` in `.env`. A non-empty `telegram-bot-token` in an existing `config.yaml` takes priority. The first Wrapper sign-in also needs `APPLE_ID` and `APPLE_PASSWORD`; you can remove both from `.env` once it succeeds. Don't share `.env`, the init logs or the full `docker compose config` output.

Change the matching fields in `config.yaml`. Existing setups keep their current storage locations. The example below uses the default service names and mount paths.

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

### 2. Initialize and start

Wrapper uses AMD64 by default. On an ARM64 host, first change the image and platform of both Wrapper services as the [deployment guide](docs/MINIAPP-DEPLOY.zh-CN.md) describes. Skip `wrapper-init-2` if you already have a working sign-in.

```sh
docker compose config --quiet
docker compose --profile init run --rm wrapper-init-2
```

After signing in, start the regular bot with the commands below. If you also enable the Mini App, use the [two-file command from the deployment guide](docs/MINIAPP-DEPLOY.zh-CN.md) instead and serve HTTPS through a reverse proxy on the host.

```sh
docker compose up -d --build
docker compose ps
docker compose logs -f bot-2
```

To rebuild only the regular bot, run `docker compose up -d --build --no-deps bot-2`. To deploy the multi-account components separately, see [wrapper-shim](wrapper-shim/README.md) and the [wrapper-manager CLI](tools/wrapper-manager-cli/README.md).

`telegram-bot-api-2` is pinned to a fixed `aiogram/telegram-bot-api` version, so a new upstream release can't change your setup unexpectedly. To upgrade, change the tag in `docker-compose.yml`, then run `docker compose pull telegram-bot-api-2 && docker compose up -d telegram-bot-api-2`.

## Single-container Docker (optional)

This starts only the bot. Wrapper and the Telegram API must already be reachable from the container:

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

## Project layout

```text
applemusic-telegram-bot/
├── main.go                         # root CLI/bot entry point
├── cmd/
│   ├── applemusic-telegram-bot/    # app entry point that builds on its own
│   └── mp4decrypt-fallback/        # decryption fallback for non-amd64 Docker
├── internal/
│   ├── app/                        # Telegram, task queue, download pipeline
│   │   └── miniapp/               # HTML, CSS and JavaScript embedded in the Go binary
│   ├── catalog/                    # Apple Music catalog, artist and curator access
│   ├── cli/                        # CLI session and run logic
│   └── storage/                    # cache and persistence helpers
├── utils/                          # Apple API, lyrics, media processing and more
├── wrapper-shim/                   # compatibility layer from wrapper TCP to manager gRPC
├── tools/wrapper-manager-cli/      # manager login/logout/status CLI
├── docker-compose.yml
├── docker-compose.miniapp.yml      # optional local port mapping
├── config.example.yaml
├── Makefile
└── Dockerfile
```

## Development and checks

```bash
# Main Go project
go test ./...
go build .

# wrapper-shim (its go.sum is checked in)
cd wrapper-shim
go test ./...
go build ./cmd/wrapper-shim

# wrapper-manager CLI state machine tests
cd ..
make wmcli-test
```

## Security notes

- Don't commit `.env`, `config.yaml`, `media-user-token`, the Telegram bot token, your Apple ID password or `accounts.tsv`
- When deploying `wrapper-manager` on its own, limit its management port to loopback or a trusted network
- `wrapper-shim` has no authentication or TLS and should only run on a trusted Docker network
- When the local Telegram Bot API uses HTTP, only reach it over a trusted container network

## Credits

- [moeleak/apple-music-downloader-bot](https://github.com/moeleak/apple-music-downloader-bot)
- [zhaarey/apple-music-downloader](https://github.com/zhaarey/apple-music-downloader)
- [WorldObservationLog/wrapper](https://github.com/WorldObservationLog/wrapper)
- [WorldObservationLog/wrapper-manager](https://github.com/WorldObservationLog/wrapper-manager)
