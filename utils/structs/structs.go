package structs

import "strings"

// FFmpegPathOrDefault is the configured ffmpeg-path, or "ffmpeg" from PATH.
func (c ConfigSet) FFmpegPathOrDefault() string {
	if path := strings.TrimSpace(c.FFmpegPath); path != "" {
		return path
	}
	return "ffmpeg"
}

type GuessPlaylist struct {
	Name string `yaml:"name"`
	URL  string `yaml:"url"`
}

type ConfigSet struct {
	Storefront                           string  `yaml:"storefront"`
	MetadataStorefront                   string  `yaml:"metadata-storefront"`
	MediaUserToken                       string  `yaml:"media-user-token"`
	AuthorizationToken                   string  `yaml:"authorization-token"`
	Language                             string  `yaml:"language"`
	SaveLrcFile                          bool    `yaml:"save-lrc-file"`
	LrcType                              string  `yaml:"lrc-type"`
	LrcFormat                            string  `yaml:"lrc-format"`
	SaveAnimatedArtwork                  bool    `yaml:"save-animated-artwork"`
	EmbyAnimatedArtwork                  bool    `yaml:"emby-animated-artwork"`
	EmbedLrc                             bool    `yaml:"embed-lrc"`
	EmbedCover                           bool    `yaml:"embed-cover"`
	SaveArtistCover                      bool    `yaml:"save-artist-cover"`
	CoverSize                            string  `yaml:"cover-size"`
	CoverFormat                          string  `yaml:"cover-format"`
	AlacSaveFolder                       string  `yaml:"alac-save-folder"`
	AtmosSaveFolder                      string  `yaml:"atmos-save-folder"`
	AacSaveFolder                        string  `yaml:"aac-save-folder"`
	AlbumFolderFormat                    string  `yaml:"album-folder-format"`
	PlaylistFolderFormat                 string  `yaml:"playlist-folder-format"`
	ArtistFolderFormat                   string  `yaml:"artist-folder-format"`
	SongFileFormat                       string  `yaml:"song-file-format"`
	ExplicitChoice                       string  `yaml:"explicit-choice"`
	CleanChoice                          string  `yaml:"clean-choice"`
	AppleMasterChoice                    string  `yaml:"apple-master-choice"`
	MaxMemoryLimit                       int     `yaml:"max-memory-limit"`
	DecryptM3u8Port                      string  `yaml:"decrypt-m3u8-port"`
	GetM3u8Port                          string  `yaml:"get-m3u8-port"`
	GetM3u8Mode                          string  `yaml:"get-m3u8-mode"`
	GetM3u8FromDevice                    bool    `yaml:"get-m3u8-from-device"`
	AacType                              string  `yaml:"aac-type"`
	AlacMax                              int     `yaml:"alac-max"`
	AtmosMax                             int     `yaml:"atmos-max"`
	LimitMax                             int     `yaml:"limit-max"`
	UseSongInfoForPlaylist               bool    `yaml:"use-songinfo-for-playlist"`
	DlAlbumcoverForPlaylist              bool    `yaml:"dl-albumcover-for-playlist"`
	MVAudioType                          string  `yaml:"mv-audio-type"`
	MVMax                                int     `yaml:"mv-max"`
	ConvertAfterDownload                 bool    `yaml:"convert-after-download"`
	ConvertFormat                        string  `yaml:"convert-format"`
	ConvertKeepOriginal                  bool    `yaml:"convert-keep-original"`
	ConvertSkipIfSourceMatch             bool    `yaml:"convert-skip-if-source-matches"`
	FFmpegPath                           string  `yaml:"ffmpeg-path"`
	ConvertExtraArgs                     string  `yaml:"convert-extra-args"`
	ConvertWarnLossyToLossless           bool    `yaml:"convert-warn-lossy-to-lossless"`
	ConvertSkipLossyToLossless           bool    `yaml:"convert-skip-lossy-to-lossless"`
	TelegramBotToken                     string  `yaml:"telegram-bot-token"`
	LastFMAPIKey                         string  `yaml:"lastfm-api-key"`
	TelegramAdminUserIDs                 []int64 `yaml:"telegram-admin-user-ids"`
	TelegramUserWhitelistEnabled         bool    `yaml:"telegram-user-whitelist-enabled"`
	TelegramForwardChatID                int64   `yaml:"telegram-forward-chat-id"`
	TelegramForwardEnabled               bool    `yaml:"telegram-forward-enabled"`
	TelegramAllowedChatIDs               []int64 `yaml:"telegram-allowed-chat-ids"`
	TelegramSearchLimit                  int     `yaml:"telegram-search-limit"`
	TelegramSearchLanguage               string  `yaml:"telegram-search-language"`
	TelegramMaxFileMB                    int     `yaml:"telegram-max-file-mb"`
	TelegramDownloadFolder               string  `yaml:"telegram-download-folder"`
	TelegramKeepLocalFiles               bool    `yaml:"telegram-keep-local-files"`
	TelegramCacheFile                    string  `yaml:"telegram-cache-file"`
	TelegramStateFile                    string  `yaml:"telegram-state-file"`
	TelegramAPIURL                       string  `yaml:"telegram-api-url"`
	TelegramHTTPTimeoutSec               int     `yaml:"telegram-http-timeout-sec"`
	TelegramPollTimeoutSec               int     `yaml:"telegram-poll-timeout-sec"`
	TelegramDailyRestartEnabled          *bool   `yaml:"telegram-daily-restart-enabled"`
	TelegramProxyURL                     string  `yaml:"telegram-proxy-url"`
	TelegramNoProxy                      bool    `yaml:"telegram-no-proxy"`
	TelegramMetricsIntervalSec           int     `yaml:"telegram-metrics-interval-sec"`
	TelegramMetricsListenAddr            string  `yaml:"telegram-metrics-listen-addr"`
	TelegramSubscriptionCheckIntervalSec int     `yaml:"telegram-subscription-check-interval-sec"`
	TelegramResourceCheckIntervalSec     int     `yaml:"telegram-resource-check-interval-sec"`
	TelegramMinFreeDiskMB                int     `yaml:"telegram-min-free-disk-mb"`
	TelegramMinFreeTmpMB                 int     `yaml:"telegram-min-free-tmp-mb"`
	TelegramMaxMemoryMB                  int     `yaml:"telegram-max-memory-mb"`
	TelegramDownloadMaxGB                int     `yaml:"telegram-download-max-gb"`
	TelegramCleanupIntervalSec           int     `yaml:"telegram-cleanup-interval-sec"`
	TelegramCleanupScanIntervalSec       int     `yaml:"telegram-cleanup-scan-interval-sec"`
	TelegramCleanupProtectSec            int     `yaml:"telegram-cleanup-protect-sec"`

	// Per-user rate limiting / anti-abuse. Admins are always exempt.
	TelegramRateLimitEnabled            *bool `yaml:"telegram-rate-limit-enabled"`
	TelegramRateLimitPerUserIntervalSec int   `yaml:"telegram-rate-limit-per-user-interval-sec"`
	TelegramRateLimitPerUserBurst       int   `yaml:"telegram-rate-limit-per-user-burst"`
	TelegramRateLimitPerUserDailyQuota  int   `yaml:"telegram-rate-limit-per-user-daily-quota"`

	// Per-chat download history.
	TelegramHistoryEnabled      *bool  `yaml:"telegram-history-enabled"`
	TelegramHistoryPerChatLimit int    `yaml:"telegram-history-per-chat-limit"`
	TelegramHistoryFile         string `yaml:"telegram-history-file"`

	// External command (mp4decrypt/MP4Box/ffmpeg) transient-failure retries.
	TelegramCmdMaxRetries     int `yaml:"telegram-cmd-max-retries"`
	TelegramCmdRetryBackoffMS int `yaml:"telegram-cmd-retry-backoff-ms"`

	// Persistence backend for cache/state/history: "sqlite" (default) or
	// "json" (legacy per-file JSON). TelegramDBFile overrides the database path.
	TelegramStorageBackend string   `yaml:"telegram-storage-backend"`
	TelegramMiniAppURL     string   `yaml:"telegram-miniapp-url"`
	TelegramMiniAppListen  string   `yaml:"telegram-miniapp-listen"`
	TelegramMiniAppAlbums  []string `yaml:"telegram-miniapp-allowed-albums"`
	TelegramDBFile         string   `yaml:"telegram-db-file"`

	TelegramGuessEnabled                 *bool           `yaml:"telegram-guess-enabled"`
	TelegramGuessPrivateWhitelistEnabled *bool           `yaml:"telegram-guess-private-whitelist-enabled"`
	TelegramGuessGroupWhitelistEnabled   *bool           `yaml:"telegram-guess-group-whitelist-enabled"`
	TelegramGuessPrivateUserIDs          []int64         `yaml:"telegram-guess-private-user-ids"`
	TelegramGuessGroupChatIDs            []int64         `yaml:"telegram-guess-group-chat-ids"`
	TelegramGuessStorefronts             []string        `yaml:"telegram-guess-storefronts"`
	TelegramGuessPlaylists               []GuessPlaylist `yaml:"telegram-guess-playlists"`
	TelegramGuessAudioDir                string          `yaml:"telegram-guess-audio-dir"`
	TelegramGuessLocalDir                string          `yaml:"telegram-guess-local-dir"`

	// Publish the /help command list as the Telegram "/" menu on startup
	// (setMyCommands). Off by default because it replaces BotFather's menu.
	TelegramSyncCommandMenu bool `yaml:"telegram-sync-command-menu"`

	// Drop file_id cache entries not written for this many days when the bot
	// starts. 0 (default) keeps them forever.
	TelegramCacheMaxAgeDays int `yaml:"telegram-cache-max-age-days"`

	// How many downloads may run in the download core at once. 1 (default)
	// keeps downloads strictly serial; uploads always run per worker.
	TelegramDownloadConcurrency int `yaml:"telegram-download-concurrency"`

	// Last line of media captions. Empty signs with the bot's own username
	// ("via @<username>", read from getMe); "-" disables the line.
	TelegramCaptionSignature string `yaml:"telegram-caption-signature"`

	// Max Telegram update handlers running at once across chats (updates from
	// the same chat stay in order).
	TelegramUpdateConcurrency         int   `yaml:"telegram-update-concurrency"`
	TelegramDropPendingUpdatesOnStart *bool `yaml:"telegram-drop-pending-updates-on-start"`

	// Optional bearer token protecting the metrics/health HTTP endpoints.
	TelegramMetricsAuthToken string `yaml:"telegram-metrics-auth-token"`
}
