package app

import (
	"context"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/wuuduf/applemusic-telegram-bot/utils/ampapi"
	"github.com/wuuduf/applemusic-telegram-bot/utils/cmdrunner"
)

// currentAppleToken returns the Apple web token to use for a request. When the
// token was obtained automatically it comes from the shared ampapi cache, which
// replaces it as it ages or expires, so every caller (lyrics and playback
// requests included) follows a refresh instead of keeping the startup token.
// A configured authorization-token is used as given.
func (b *TelegramBot) currentAppleToken() string {
	if b == nil {
		return ""
	}
	if !b.appleTokenAuto {
		return b.appleToken
	}
	b.appleTokenMu.Lock()
	defer b.appleTokenMu.Unlock()
	now := time.Now()
	if now.Before(b.appleTokenRetryAt) {
		return b.appleToken
	}
	ctx, cancel := context.WithTimeout(b.operationContext(), appleTokenRefreshTimeout)
	defer cancel()
	fresh, err := ampapi.GetTokenWithContext(ctx)
	if err != nil || strings.TrimSpace(fresh) == "" {
		// Keep the last good token and do not retry on every request.
		b.appleTokenRetryAt = now.Add(appleTokenRetryInterval)
		return b.appleToken
	}
	b.appleToken = fresh
	return fresh
}

const (
	appleTokenRefreshTimeout = 20 * time.Second
	appleTokenRetryInterval  = time.Minute
)

func newTelegramBot(token, appleToken string, appleTokenAuto bool) *TelegramBot {
	allowed := buildIDSet(Config.TelegramAllowedChatIDs)
	admins := buildIDSet(Config.TelegramAdminUserIDs)
	searchLimit := Config.TelegramSearchLimit
	if searchLimit <= 0 {
		searchLimit = defaultSearchLimit
	}
	maxFileBytes := int64(Config.TelegramMaxFileMB) * 1024 * 1024
	if maxFileBytes <= 0 {
		maxFileBytes = 50 * 1024 * 1024
	}
	cacheFile := strings.TrimSpace(Config.TelegramCacheFile)
	if cacheFile == "" {
		cacheFile = "telegram-cache.json"
	}
	stateFile := resolveTelegramStateFile(cacheFile)
	apiBase := normalizeTelegramAPIBase(Config.TelegramAPIURL)
	warnInsecureTelegramAPIBase(apiBase)
	apiTimeout := time.Duration(Config.TelegramHTTPTimeoutSec) * time.Second
	if apiTimeout <= 0 {
		apiTimeout = defaultTelegramHTTPTimeout
	}
	pollTimeout := time.Duration(Config.TelegramPollTimeoutSec) * time.Second
	if pollTimeout <= 0 {
		pollTimeout = defaultTelegramPollTimeout
	}
	if pollTimeout < minTelegramPollTimeout {
		pollTimeout = minTelegramPollTimeout
	}
	proxyFunc, proxyInfo := resolveTelegramProxy()
	shutdownCtx, shutdownCancel := context.WithCancel(context.Background())
	registerLogSecret(token)
	bot := &TelegramBot{
		guess:                   guessManager{access: newGuessAccess(Config)},
		token:                   token,
		apiBase:                 apiBase,
		proxyInfo:               proxyInfo,
		appleToken:              appleToken,
		appleTokenAuto:          appleTokenAuto,
		client:                  newTelegramHTTPClient(apiTimeout, proxyFunc),
		pollClient:              newTelegramHTTPClient(pollTimeout, proxyFunc),
		allowedChats:            allowed,
		adminUsers:              admins,
		forwardChatID:           Config.TelegramForwardChatID,
		searchLimit:             searchLimit,
		maxFileBytes:            maxFileBytes,
		errorLogFile:            resolveTelegramErrorLogFile(cacheFile, stateFile),
		getUpdatesErrorDelay:    defaultTelegramGetUpdatesErrorSleep,
		getUpdatesConflictDelay: defaultTelegramGetUpdatesConflictSleep,
		getUpdatesRestartAfter:  defaultTelegramGetUpdatesRestartThreshold,
		userWhitelistEnabled:    Config.TelegramUserWhitelistEnabled,
		userWhitelist:           make(map[int64]bool),
		userBlacklist:           make(map[int64]bool),
		forwardEnabled:          Config.TelegramForwardEnabled,
		chatSettings:            make(map[int64]ChatDownloadSettings),
		pending:                 make(map[int64]map[int]*PendingSelection),
		pendingTransfers:        make(map[int64]map[int]*PendingTransfer),
		pendingMVStreams:        make(map[int64]map[int]*PendingMVStream),
		pendingArtistModes:      make(map[int64]map[int]*PendingArtistMode),
		downloadQueue:           make(chan *downloadRequest, recoveryQueueSize),
		workerLimit:             defaultTaskWorkerLimit,
		downloadCore:            newDownloadCoreGate(telegramDownloadConcurrency()),
		cacheFile:               cacheFile,
		stateFile:               stateFile,
		cache:                   make(map[string]CachedAudio),
		docCache:                make(map[string]CachedDocument),
		videoCache:              make(map[string]CachedVideo),
		inflightDownloads:       make(map[string]struct{}),
		activeRequests:          make(map[string]telegramPersistedRequest),
		subscriptions:           make(map[string]telegramSubscription),
		temporaryReleases:       make(map[string]telegramTemporaryRelease),
		runningRequestCtx:       make(map[string]context.CancelFunc),
		canceledRequestIDs:      make(map[string]struct{}),
		autoDeleteMessages:      make(map[string]*time.Timer),
		autoDeleteSticky:        make(map[string]bool),
		autoDeleteDeadline:      make(map[string]time.Time),
		artistItems:             newArtistItemsCache(),
		songCommentCache:        make(map[string]songCommentCacheEntry),
		sendLimiter:             newTelegramSendLimiter(telegramSendGlobalInterval(), telegramSendChatInterval()),
		userLimiter:             newUserRateLimiter(telegramRateLimitEnabled(), Config.TelegramRateLimitPerUserIntervalSec, Config.TelegramRateLimitPerUserBurst, Config.TelegramRateLimitPerUserDailyQuota),
		shutdownCtx:             shutdownCtx,
		shutdownCancel:          shutdownCancel,
		apiReady:                make(chan struct{}),
	}
	configureExternalCommandRetries()
	historyFile := resolveTelegramHistoryFile(cacheFile, stateFile)
	bot.openStore(historyFile)
	if telegramStorageBackend() == storageBackendSQLite && bot.store == nil {
		shutdownCancel()
		return nil
	}
	if err := bot.userLimiter.restoreQuota(bot.store, stateFile); err != nil {
		logErrorf("telegram quota load failed: %v", err)
		shutdownCancel()
		bot.closeStore()
		return nil
	}
	state, err := bot.readRuntimeState()
	if err != nil {
		logErrorf("telegram runtime state load failed: %v", err)
		shutdownCancel()
		bot.closeStore()
		return nil
	}
	bot.history = newDownloadHistoryWithStore(telegramHistoryEnabled(), Config.TelegramHistoryPerChatLimit, historyFile, bot.store)
	bot.queueCond = sync.NewCond(&bot.queueMu)
	bot.ensureBackgroundTaskControl()
	bot.loadCache()
	bot.startCacheSaver()
	bot.startStateSaver()
	bot.resourceGuard = newTelegramResourceGuard(telegramCleanupRootPaths())
	if bot.resourceGuard != nil {
		bot.resourceGuard.start()
	}
	bot.cleanupTracker = newTelegramCleanupTracker(
		telegramCleanupRoots(),
		cacheFile,
		telegramDownloadMaxBytes(),
		telegramCleanupInterval(),
		telegramCleanupScanInterval(),
		telegramCleanupProtectAge(),
	)
	bot.cleanupTracker.onDelete = func(path string, size int64) {
		appRuntimeMetrics.recordCleanupRemoval(size)
	}
	bot.configureCaptionSignature()
	if state != nil {
		bot.applyRuntimeState(state)
	}
	bot.removeStaleWorkspaces()
	bot.startDownloadWorker()
	bot.startMetricsReporter()
	bot.cleanupTracker.start()
	bot.requestStateSave()
	bot.startMetricsHTTPServer()
	bot.startMiniApp()
	bot.startSubscriptionWatcher()
	if Config.TelegramSyncCommandMenu {
		bot.launchBackgroundTask("telegram command menu sync", bot.syncTelegramCommandMenu)
	}
	return bot
}

func telegramRateLimitEnabled() bool {
	if Config.TelegramRateLimitEnabled != nil {
		return *Config.TelegramRateLimitEnabled
	}
	return true
}

func telegramHistoryEnabled() bool {
	if Config.TelegramHistoryEnabled != nil {
		return *Config.TelegramHistoryEnabled
	}
	return true
}

func resolveTelegramHistoryFile(cacheFile, stateFile string) string {
	if raw := strings.TrimSpace(Config.TelegramHistoryFile); raw != "" {
		return filepath.Clean(raw)
	}
	base := strings.TrimSpace(stateFile)
	if base == "" {
		base = strings.TrimSpace(cacheFile)
	}
	if base != "" {
		trimmed := strings.TrimSuffix(base, filepath.Ext(base))
		trimmed = strings.TrimSuffix(trimmed, ".state")
		if strings.TrimSpace(trimmed) != "" {
			return filepath.Clean(trimmed + ".history.json")
		}
	}
	return downloadHistoryFileFallback
}

func configureExternalCommandRetries() {
	backoff := time.Duration(Config.TelegramCmdRetryBackoffMS) * time.Millisecond
	cmdrunner.ConfigureDefault(Config.TelegramCmdMaxRetries, backoff)
}
