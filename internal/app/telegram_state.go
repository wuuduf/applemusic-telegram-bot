package app

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"time"

	apputils "github.com/wuuduf/applemusic-telegram-bot/utils"
)

const (
	telegramStateVersion             = 1
	defaultTelegramStateSaveDebounce = 300 * time.Millisecond
)

type telegramPersistedRequest struct {
	RequestID    string               `json:"request_id"`
	ChatID       int64                `json:"chat_id"`
	ReplyToID    int                  `json:"reply_to_id"`
	Single       bool                 `json:"single"`
	ForceRefresh bool                 `json:"force_refresh,omitempty"`
	TaskType     string               `json:"task_type,omitempty"`
	Settings     ChatDownloadSettings `json:"settings"`
	TransferMode string               `json:"transfer_mode"`
	MediaType    string               `json:"media_type"`
	MediaID      string               `json:"media_id"`
	MVVariantKey string               `json:"mv_variant_key,omitempty"`
	MVVariantURL string               `json:"mv_variant_url,omitempty"`
	MVVariantTag string               `json:"mv_variant_tag,omitempty"`
	Storefront   string               `json:"storefront"`
	InflightKey  string               `json:"inflight_key"`
	ReleaseID    string               `json:"release_id,omitempty"`
	State        string               `json:"state"`
	// Attempts counts how many times the request started running. A request
	// that keeps taking the process down is dropped on recovery instead of
	// being retried forever.
	Attempts  int       `json:"attempts,omitempty"`
	UpdatedAt time.Time `json:"updated_at"`
}

// maxRecoveredRequestAttempts is how many times a request may have been
// running when the process died before recovery stops re-queueing it.
const maxRecoveredRequestAttempts = 2

type telegramPersistedAutoDelete struct {
	ChatID    int64     `json:"chat_id"`
	MessageID int       `json:"message_id"`
	Sticky    bool      `json:"sticky,omitempty"`
	DeleteAt  time.Time `json:"delete_at"`
}

type telegramPersistedState struct {
	GuessAccessOverrides map[int64]bool                      `json:"guess_access_overrides,omitempty"`
	GuessScores          map[int64]guessScores               `json:"guess_scores,omitempty"`
	Version              int                                 `json:"version"`
	SavedAt              time.Time                           `json:"saved_at"`
	Pending              map[int64]map[int]PendingSelection  `json:"pending,omitempty"`
	PendingTransfers     map[int64]map[int]PendingTransfer   `json:"pending_transfers,omitempty"`
	PendingMVStreams     map[int64]map[int]PendingMVStream   `json:"pending_mv_streams,omitempty"`
	PendingArtistModes   map[int64]map[int]PendingArtistMode `json:"pending_artist_modes,omitempty"`
	Subscriptions        map[string]telegramSubscription     `json:"subscriptions,omitempty"`
	TemporaryReleases    map[string]telegramTemporaryRelease `json:"temporary_releases,omitempty"`
	Requests             []telegramPersistedRequest          `json:"requests,omitempty"`
	InflightKeys         []string                            `json:"inflight_keys,omitempty"`
	AutoDelete           []telegramPersistedAutoDelete       `json:"auto_delete,omitempty"`
	ChatSettings         map[int64]ChatDownloadSettings      `json:"chat_settings,omitempty"`
	SearchMeta           map[string]AudioMeta                `json:"search_meta,omitempty"`
	UserWhitelistEnabled *bool                               `json:"user_whitelist_enabled,omitempty"`
	UserWhitelist        []int64                             `json:"user_whitelist,omitempty"`
	UserBlacklist        []int64                             `json:"user_blacklist,omitempty"`
	ForwardEnabled       *bool                               `json:"forward_enabled,omitempty"`
}

func resolveTelegramStateFile(cacheFile string) string {
	if raw := strings.TrimSpace(Config.TelegramStateFile); raw != "" {
		return filepath.Clean(raw)
	}
	cacheFile = strings.TrimSpace(cacheFile)
	if cacheFile != "" {
		base := strings.TrimSuffix(cacheFile, filepath.Ext(cacheFile))
		if strings.TrimSpace(base) != "" {
			return filepath.Clean(base + ".state.json")
		}
	}
	return defaultTelegramStateFile
}

func (b *TelegramBot) startStateSaver() {
	if b == nil || strings.TrimSpace(b.stateFile) == "" {
		return
	}
	if b.stateSave != nil {
		return
	}
	saveCh := make(chan struct{}, 1)
	stopCh := make(chan struct{})
	b.stateSave = saveCh
	b.stateStop = stopCh
	b.stateWG.Add(1)
	go func() {
		defer b.stateWG.Done()
		runWithRecovery("telegram state saver", nil, func() {
			for {
				select {
				case <-saveCh:
					// Message sends, auto-delete timers and task transitions
					// arrive in bursts; coalesce them into one snapshot.
					// stopStateSaver writes the final one.
					select {
					case <-time.After(defaultTelegramStateSaveDebounce):
					case <-stopCh:
						return
					}
					select {
					case <-saveCh:
					default:
					}
					runWithRecovery("telegram saveRuntimeStateNow", nil, func() {
						if err := b.saveRuntimeStateNow(); err != nil {
							logErrorf("telegram runtime state save failed (%s): %v", strings.TrimSpace(b.stateFile), err)
						}
					})
				case <-stopCh:
					return
				}
			}
		})
	}()
}

func (b *TelegramBot) stopStateSaver() {
	if b == nil || b.stateStop == nil {
		return
	}
	if err := b.saveRuntimeStateNow(); err != nil {
		logErrorf("telegram runtime state save failed (%s): %v", strings.TrimSpace(b.stateFile), err)
	}
	stopCh := b.stateStop
	close(stopCh)
	b.stateWG.Wait()
	b.stateStop = nil
	b.stateSave = nil
}

func (b *TelegramBot) requestStateSave() {
	if b == nil || b.stateSave == nil {
		return
	}
	select {
	case b.stateSave <- struct{}{}:
	default:
	}
}

func (b *TelegramBot) nextRequestID() string {
	if b == nil {
		return ""
	}
	seq := b.requestSeq.Add(1)
	return fmt.Sprintf("tg-%d-%d", time.Now().UnixNano(), seq)
}

func (b *TelegramBot) trackQueuedRequest(req *downloadRequest) {
	if b == nil || req == nil {
		return
	}
	if strings.TrimSpace(req.requestID) == "" {
		req.requestID = b.nextRequestID()
	}
	record := telegramPersistedRequest{
		RequestID:    req.requestID,
		ChatID:       req.chatID,
		ReplyToID:    req.replyToID,
		Single:       req.single,
		ForceRefresh: req.forceRefresh,
		TaskType:     normalizeTelegramTaskType(req.taskType),
		Settings:     normalizeChatSettings(req.settings),
		TransferMode: req.transferMode,
		MediaType:    req.mediaType,
		MediaID:      req.mediaID,
		MVVariantKey: strings.TrimSpace(req.mvVariantKey),
		MVVariantURL: strings.TrimSpace(req.mvVariantURL),
		MVVariantTag: strings.TrimSpace(req.mvVariantTag),
		Storefront:   req.storefront,
		InflightKey:  req.inflightKey,
		ReleaseID:    req.releaseID,
		State:        "queued",
		UpdatedAt:    time.Now(),
	}
	b.requestStateMu.Lock()
	if b.activeRequests == nil {
		b.activeRequests = make(map[string]telegramPersistedRequest)
	}
	b.activeRequests[record.RequestID] = record
	b.requestStateMu.Unlock()
	appRuntimeMetrics.recordTaskQueued(record.TaskType)
	b.requestStateSave()
}

func (b *TelegramBot) beginQueuedRequest(requestID string, cancel context.CancelFunc) bool {
	b.requestStateMu.Lock()
	if _, canceled := b.canceledRequestIDs[requestID]; canceled {
		delete(b.canceledRequestIDs, requestID)
		delete(b.activeRequests, requestID)
		b.requestStateMu.Unlock()
		return false
	}
	if b.isShuttingDown() {
		b.requestStateMu.Unlock()
		return false
	}
	record, ok := b.activeRequests[requestID]
	if ok {
		if b.runningRequestCtx == nil {
			b.runningRequestCtx = make(map[string]context.CancelFunc)
		}
		b.runningRequestCtx[requestID] = cancel
		record.State = "running"
		record.Attempts++
		record.UpdatedAt = time.Now()
		b.activeRequests[requestID] = record
	}
	b.requestStateMu.Unlock()
	if ok {
		appRuntimeMetrics.recordTaskStarted(record.TaskType)
		b.requestStateSave()
	}
	return true
}

func (b *TelegramBot) untrackRequest(requestID string) {
	b.finishRequest(requestID, false)
}

func (b *TelegramBot) finishRequest(requestID string, keepForRecovery bool) {
	if b == nil || strings.TrimSpace(requestID) == "" {
		return
	}
	b.requestStateMu.Lock()
	delete(b.runningRequestCtx, requestID)
	delete(b.canceledRequestIDs, requestID)
	record, existed := b.activeRequests[requestID]
	if !keepForRecovery {
		delete(b.activeRequests, requestID)
	} else if existed && b.apiLost.Load() && record.Attempts > 0 {
		// The runtime went down with the Bot API connection, which says
		// nothing about the task itself.
		record.Attempts--
		b.activeRequests[requestID] = record
	}
	b.requestStateMu.Unlock()
	if existed && !keepForRecovery {
		b.requestStateSave()
	}
}

func (b *TelegramBot) saveRuntimeStateNow() error {
	if b == nil || strings.TrimSpace(b.stateFile) == "" {
		return nil
	}
	// Snapshot and write under stateMu so an older snapshot can never be
	// renamed over a newer one.
	b.stateMu.Lock()
	defer b.stateMu.Unlock()
	return b.writeRuntimeState(b.buildRuntimeStateSnapshot())
}

func (b *TelegramBot) writeRuntimeState(snapshot telegramPersistedState) error {
	payload, err := json.Marshal(snapshot)
	if err != nil {
		return err
	}
	if b.store != nil {
		return b.store.saveRuntimeState(payload)
	}
	return atomicWriteTelegramCacheFile(filepath.Clean(b.stateFile), payload)
}

func (b *TelegramBot) buildRuntimeStateSnapshot() telegramPersistedState {
	state := telegramPersistedState{
		GuessAccessOverrides: b.guess.snapshotAccess(),
		GuessScores:          b.guess.snapshotScores(),
		Version:              telegramStateVersion,
		SavedAt:              time.Now(),
		Pending:              make(map[int64]map[int]PendingSelection),
		PendingTransfers:     make(map[int64]map[int]PendingTransfer),
		PendingMVStreams:     make(map[int64]map[int]PendingMVStream),
		PendingArtistModes:   make(map[int64]map[int]PendingArtistMode),
		Subscriptions:        make(map[string]telegramSubscription),
		TemporaryReleases:    make(map[string]telegramTemporaryRelease),
		Requests:             []telegramPersistedRequest{},
		InflightKeys:         []string{},
		AutoDelete:           []telegramPersistedAutoDelete{},
		ChatSettings:         make(map[int64]ChatDownloadSettings),
		SearchMeta:           make(map[string]AudioMeta),
	}

	b.pendingMu.Lock()
	for chatID, pendingMap := range b.pending {
		if len(pendingMap) == 0 {
			continue
		}
		cloned := make(map[int]PendingSelection, len(pendingMap))
		for messageID, pending := range pendingMap {
			if pending == nil {
				continue
			}
			value := *pending
			value.Items = append([]apputils.SearchResultItem{}, pending.Items...)
			cloned[messageID] = value
		}
		if len(cloned) > 0 {
			state.Pending[chatID] = cloned
		}
	}
	b.pendingMu.Unlock()

	b.transferMu.Lock()
	for chatID, pendingMap := range b.pendingTransfers {
		if len(pendingMap) == 0 {
			continue
		}
		cloned := make(map[int]PendingTransfer, len(pendingMap))
		for messageID, pending := range pendingMap {
			if pending == nil {
				continue
			}
			cloned[messageID] = *pending
		}
		if len(cloned) > 0 {
			state.PendingTransfers[chatID] = cloned
		}
	}
	b.transferMu.Unlock()

	b.mvStreamMu.Lock()
	for chatID, pendingMap := range b.pendingMVStreams {
		if len(pendingMap) == 0 {
			continue
		}
		cloned := make(map[int]PendingMVStream, len(pendingMap))
		for messageID, pending := range pendingMap {
			if pending == nil {
				continue
			}
			value := *pending
			value.Options = append([]MusicVideoStreamOption{}, pending.Options...)
			cloned[messageID] = value
		}
		if len(cloned) > 0 {
			state.PendingMVStreams[chatID] = cloned
		}
	}
	b.mvStreamMu.Unlock()

	b.artistModeMu.Lock()
	for chatID, pendingMap := range b.pendingArtistModes {
		if len(pendingMap) == 0 {
			continue
		}
		cloned := make(map[int]PendingArtistMode, len(pendingMap))
		for messageID, pending := range pendingMap {
			if pending == nil {
				continue
			}
			cloned[messageID] = *pending
		}
		if len(cloned) > 0 {
			state.PendingArtistModes[chatID] = cloned
		}
	}
	b.artistModeMu.Unlock()

	for id, item := range b.snapshotSubscriptions() {
		state.Subscriptions[id] = item
	}
	for id, item := range b.snapshotTemporaryReleases() {
		state.TemporaryReleases[id] = item
	}

	b.requestStateMu.Lock()
	inflightKeys := make(map[string]struct{})
	for _, request := range b.activeRequests {
		state.Requests = append(state.Requests, request)
		if key := strings.TrimSpace(request.InflightKey); key != "" {
			inflightKeys[key] = struct{}{}
		}
	}
	b.requestStateMu.Unlock()

	for key := range inflightKeys {
		state.InflightKeys = append(state.InflightKeys, key)
	}

	b.autoDeleteMu.Lock()
	for key, deleteAt := range b.autoDeleteDeadline {
		if deleteAt.IsZero() {
			continue
		}
		chatID, messageID, ok := parseAutoDeleteKey(key)
		if !ok {
			continue
		}
		state.AutoDelete = append(state.AutoDelete, telegramPersistedAutoDelete{
			ChatID:    chatID,
			MessageID: messageID,
			Sticky:    b.autoDeleteSticky[key],
			DeleteAt:  deleteAt,
		})
	}
	b.autoDeleteMu.Unlock()

	b.settingsMu.Lock()
	for chatID, settings := range b.chatSettings {
		state.ChatSettings[chatID] = settings
	}
	b.settingsMu.Unlock()

	b.accessMu.RLock()
	state.UserWhitelistEnabled = boolPtr(b.userWhitelistEnabled)
	state.UserWhitelist = snapshotIDSet(b.userWhitelist)
	state.UserBlacklist = snapshotIDSet(b.userBlacklist)
	state.ForwardEnabled = boolPtr(b.forwardEnabled)
	b.accessMu.RUnlock()

	searchMetaMu.Lock()
	for trackID, meta := range searchMetaByID {
		state.SearchMeta[trackID] = meta
	}
	searchMetaMu.Unlock()

	if len(state.Pending) == 0 {
		state.Pending = nil
	}
	if len(state.PendingTransfers) == 0 {
		state.PendingTransfers = nil
	}
	if len(state.PendingMVStreams) == 0 {
		state.PendingMVStreams = nil
	}
	if len(state.PendingArtistModes) == 0 {
		state.PendingArtistModes = nil
	}
	if len(state.Subscriptions) == 0 {
		state.Subscriptions = nil
	}
	if len(state.TemporaryReleases) == 0 {
		state.TemporaryReleases = nil
	}
	if len(state.Requests) == 0 {
		state.Requests = nil
	}
	if len(state.InflightKeys) == 0 {
		state.InflightKeys = nil
	}
	if len(state.AutoDelete) == 0 {
		state.AutoDelete = nil
	}
	if len(state.ChatSettings) == 0 {
		state.ChatSettings = nil
	}
	if len(state.SearchMeta) == 0 {
		state.SearchMeta = nil
	}
	if len(state.UserWhitelist) == 0 {
		state.UserWhitelist = nil
	}
	if len(state.UserBlacklist) == 0 {
		state.UserBlacklist = nil
	}
	return state
}

func (b *TelegramBot) readRuntimeState() (*telegramPersistedState, error) {
	if b.store != nil {
		state, found, err := b.store.loadRuntimeState()
		if err != nil || !found {
			return nil, err
		}
		return &state, nil
	}
	state, err := loadRuntimeStateFromFile(b.stateFile)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &state, nil
}

func (b *TelegramBot) applyRuntimeState(state *telegramPersistedState) {
	b.guess.mu.Lock()
	b.guess.access.overrides = maps.Clone(state.GuessAccessOverrides)
	if b.store == nil {
		b.guess.scores = state.GuessScores
	}
	b.guess.mu.Unlock()
	b.pendingMu.Lock()
	b.pending = make(map[int64]map[int]*PendingSelection)
	for chatID, pendingMap := range state.Pending {
		if len(pendingMap) == 0 {
			continue
		}
		target := make(map[int]*PendingSelection, len(pendingMap))
		for messageID, pending := range pendingMap {
			value := pending
			value.Items = append([]apputils.SearchResultItem{}, pending.Items...)
			target[messageID] = &value
		}
		if len(target) > 0 {
			b.pending[chatID] = target
		}
	}
	b.pendingMu.Unlock()

	b.transferMu.Lock()
	b.pendingTransfers = make(map[int64]map[int]*PendingTransfer)
	for chatID, pendingMap := range state.PendingTransfers {
		if len(pendingMap) == 0 {
			continue
		}
		target := make(map[int]*PendingTransfer, len(pendingMap))
		for messageID, pending := range pendingMap {
			value := pending
			target[messageID] = &value
		}
		if len(target) > 0 {
			b.pendingTransfers[chatID] = target
		}
	}
	b.transferMu.Unlock()

	b.mvStreamMu.Lock()
	b.pendingMVStreams = make(map[int64]map[int]*PendingMVStream)
	for chatID, pendingMap := range state.PendingMVStreams {
		if len(pendingMap) == 0 {
			continue
		}
		target := make(map[int]*PendingMVStream, len(pendingMap))
		for messageID, pending := range pendingMap {
			value := pending
			value.Options = append([]MusicVideoStreamOption{}, pending.Options...)
			target[messageID] = &value
		}
		if len(target) > 0 {
			b.pendingMVStreams[chatID] = target
		}
	}
	b.mvStreamMu.Unlock()

	b.artistModeMu.Lock()
	b.pendingArtistModes = make(map[int64]map[int]*PendingArtistMode)
	for chatID, pendingMap := range state.PendingArtistModes {
		if len(pendingMap) == 0 {
			continue
		}
		target := make(map[int]*PendingArtistMode, len(pendingMap))
		for messageID, pending := range pendingMap {
			value := pending
			target[messageID] = &value
		}
		if len(target) > 0 {
			b.pendingArtistModes[chatID] = target
		}
	}
	b.artistModeMu.Unlock()

	b.restoreSubscriptions(state.Subscriptions, state.TemporaryReleases)

	b.clearAllAutoDeleteMessages()
	recoveredAutoDelete := 0
	for _, entry := range state.AutoDelete {
		if entry.ChatID == 0 || entry.MessageID <= 0 {
			continue
		}
		deleteAt := entry.DeleteAt
		if deleteAt.IsZero() {
			deleteAt = time.Now().Add(telegramAutoDeleteAfter)
		}
		b.scheduleAutoDeleteMessageAt(entry.ChatID, entry.MessageID, entry.Sticky, deleteAt)
		recoveredAutoDelete++
	}

	b.settingsMu.Lock()
	if b.chatSettings == nil {
		b.chatSettings = make(map[int64]ChatDownloadSettings)
	}
	for chatID, settings := range state.ChatSettings {
		b.chatSettings[chatID] = normalizeChatSettings(settings)
	}
	b.settingsMu.Unlock()

	b.accessMu.Lock()
	if b.userWhitelist == nil {
		b.userWhitelist = make(map[int64]bool)
	} else {
		for userID := range b.userWhitelist {
			delete(b.userWhitelist, userID)
		}
	}
	if b.userBlacklist == nil {
		b.userBlacklist = make(map[int64]bool)
	} else {
		for userID := range b.userBlacklist {
			delete(b.userBlacklist, userID)
		}
	}
	if state.UserWhitelistEnabled != nil {
		b.userWhitelistEnabled = *state.UserWhitelistEnabled
	}
	if state.ForwardEnabled != nil {
		b.forwardEnabled = *state.ForwardEnabled
	}
	for _, userID := range state.UserWhitelist {
		if userID != 0 {
			b.userWhitelist[userID] = true
		}
	}
	for _, userID := range state.UserBlacklist {
		if userID != 0 {
			b.userBlacklist[userID] = true
		}
	}
	b.accessMu.Unlock()

	searchMetaMu.Lock()
	// Persisted entries carry no timestamp; age them from load time.
	loadedAt := time.Now()
	for trackID, meta := range state.SearchMeta {
		if strings.TrimSpace(trackID) == "" {
			continue
		}
		storeSearchMetaLocked(trackID, meta, loadedAt)
	}
	searchMetaMu.Unlock()

	b.inflightMu.Lock()
	if b.inflightDownloads == nil {
		b.inflightDownloads = make(map[string]struct{})
	}
	for key := range b.inflightDownloads {
		delete(b.inflightDownloads, key)
	}
	b.inflightMu.Unlock()

	sortTrackedRequests(state.Requests)
	b.requestStateMu.Lock()
	b.activeRequests = make(map[string]telegramPersistedRequest)
	requestInflightKeys := make([]string, 0, len(state.Requests))
	for _, request := range state.Requests {
		if strings.TrimSpace(request.RequestID) == "" {
			continue
		}
		request.State = "queued"
		b.activeRequests[request.RequestID] = request
		if strings.TrimSpace(request.InflightKey) != "" {
			requestInflightKeys = append(requestInflightKeys, strings.TrimSpace(request.InflightKey))
		}
	}
	b.requestStateMu.Unlock()
	if len(requestInflightKeys) > 0 {
		b.inflightMu.Lock()
		for _, key := range requestInflightKeys {
			b.inflightDownloads[key] = struct{}{}
		}
		b.inflightMu.Unlock()
	}

	recovered := 0
	dropped := 0
	abandoned := []telegramPersistedRequest{}
	for _, request := range state.Requests {
		if strings.TrimSpace(request.State) == "running" && request.Attempts >= maxRecoveredRequestAttempts {
			dropped++
			b.releaseInflightDownload(request.InflightKey)
			b.untrackRequest(request.RequestID)
			logErrorf("telegram runtime recovery: dropping request %s (%s:%s) after %d interrupted attempts", request.RequestID, request.MediaType, request.MediaID, request.Attempts)
			if request.ChatID != 0 {
				abandoned = append(abandoned, request)
			}
			continue
		}
		req, err := b.buildRecoveredDownloadRequest(request)
		if err != nil {
			dropped++
			b.releaseInflightDownload(request.InflightKey)
			b.untrackRequest(request.RequestID)
			continue
		}
		if b.tryQueueDownloadRequest(req, recoveryQueueSize) {
			recovered++
		} else {
			dropped++
			b.releaseInflightDownload(request.InflightKey)
			b.untrackRequest(request.RequestID)
		}
	}
	b.requeueLostReleaseDeliveries()
	if len(abandoned) > 0 {
		b.launchBackgroundTask("telegram recovery notice", func(ctx context.Context) {
			if b.waitTelegramReady(ctx) != nil {
				return
			}
			for _, request := range abandoned {
				_ = b.sendMessageWithReply(request.ChatID, "任务多次在运行中被中断，已停止自动重试，请稍后手动重新发起。", nil, request.ReplyToID)
			}
		})
	}
	if recovered > 0 || dropped > 0 || recoveredAutoDelete > 0 {
		logInfof("telegram runtime recovery: queued=%d dropped=%d auto_delete=%d", recovered, dropped, recoveredAutoDelete)
	}
	b.requestStateSave()
}

func loadRuntimeStateFromFile(path string) (telegramPersistedState, error) {
	state := telegramPersistedState{}
	target := filepath.Clean(strings.TrimSpace(path))
	if target == "" {
		return state, fmt.Errorf("state file path is empty")
	}
	payload, err := os.ReadFile(target)
	if err != nil {
		return state, err
	}
	return decodeRuntimeState(payload)
}

func decodeRuntimeState(payload []byte) (telegramPersistedState, error) {
	var state *telegramPersistedState
	if err := json.Unmarshal(payload, &state); err != nil {
		return telegramPersistedState{}, err
	}
	if state == nil {
		return telegramPersistedState{}, fmt.Errorf("runtime state is null")
	}
	return *state, nil
}

func (b *TelegramBot) buildRecoveredDownloadRequest(request telegramPersistedRequest) (*downloadRequest, error) {
	mediaType := strings.TrimSpace(request.MediaType)
	mediaID := strings.TrimSpace(request.MediaID)
	if mediaType == "" || mediaID == "" {
		return nil, fmt.Errorf("invalid request: missing media type/id")
	}
	storefront := strings.TrimSpace(request.Storefront)
	if storefront == "" {
		storefront = Config.Storefront
	}
	settings := normalizeChatSettings(request.Settings)
	req := &downloadRequest{
		chatID:       request.ChatID,
		replyToID:    request.ReplyToID,
		single:       request.Single,
		forceRefresh: request.ForceRefresh,
		taskType:     normalizeTelegramTaskType(request.TaskType),
		settings:     settings,
		transferMode: request.TransferMode,
		mediaType:    mediaType,
		mediaID:      mediaID,
		mvVariantKey: strings.TrimSpace(request.MVVariantKey),
		mvVariantURL: strings.TrimSpace(request.MVVariantURL),
		mvVariantTag: strings.TrimSpace(request.MVVariantTag),
		storefront:   storefront,
		inflightKey:  strings.TrimSpace(request.InflightKey),
		requestID:    strings.TrimSpace(request.RequestID),
		releaseID:    strings.TrimSpace(request.ReleaseID),
	}
	if req.requestID == "" {
		req.requestID = b.nextRequestID()
	}
	if err := b.buildQueuedRequestRunner(req); err != nil {
		return nil, err
	}
	return req, nil
}

func (b *TelegramBot) buildDownloadWorkerFn(mediaType string, mediaID string, storefront string, transferMode string, mvVariantURL string, mvVariantKey string, mvVariantTag string) (func(session *DownloadSession) error, error) {
	switch mediaType {
	case mediaTypeSong:
		return func(session *DownloadSession) error {
			return botRipSong(session, mediaID, b.currentAppleToken(), storefront, session.Config.MediaUserToken)
		}, nil
	case mediaTypeAlbum:
		return func(session *DownloadSession) error {
			return botRipAlbum(session, mediaID, b.currentAppleToken(), storefront, session.Config.MediaUserToken, "")
		}, nil
	case mediaTypePlaylist:
		return func(session *DownloadSession) error {
			return ripPlaylist(session, mediaID, b.currentAppleToken(), storefront, session.Config.MediaUserToken)
		}, nil
	case mediaTypeStation:
		return func(session *DownloadSession) error {
			return ripStation(session, mediaID, b.currentAppleToken(), storefront, session.Config.MediaUserToken)
		}, nil
	case mediaTypeArtistSongs:
		return func(session *DownloadSession) error {
			return b.downloadArtistSongsCollection(session, mediaID, storefront)
		}, nil
	case mediaTypeArtistLPs:
		return func(session *DownloadSession) error {
			return b.stageArtistLPAlbumsCollection(session, mediaID, storefront)
		}, nil
	case mediaTypeCuratorLPs:
		return func(session *DownloadSession) error {
			return b.stageCuratorAlbumsCollection(session, mediaID, storefront)
		}, nil
	case mediaTypeMusicVideo:
		return func(session *DownloadSession) error {
			saveDir := strings.TrimSpace(session.Config.AlacSaveFolder)
			if saveDir == "" {
				saveDir = "AM-DL downloads"
			}
			return mvDownloader(session, mediaID, saveDir, b.currentAppleToken(), storefront, session.Config.MediaUserToken, nil, mvVariantURL, mvVariantKey, mvVariantTag)
		}, nil
	default:
		return nil, fmt.Errorf("unsupported media type: %s", mediaType)
	}
}
