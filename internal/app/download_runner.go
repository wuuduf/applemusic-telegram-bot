package app

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/wuuduf/applemusic-telegram-bot/utils/task"
)

const cachedSendAttempts = 3

// cachedSendHandlerWait limits a cached send made by an update handler, which
// holds up the later messages of its chat. The request is queued after that.
var cachedSendHandlerWait = 15 * time.Second

func (b *TelegramBot) cachedSendHandlerContext() (context.Context, context.CancelFunc) {
	return context.WithTimeout(b.operationContext(), cachedSendHandlerWait)
}

// sendCached sends a file by its cached file_id and reports whether it
// arrived. Rate limits and network failures are retried until ctx ends and
// leave the cache alone; forget is only called when Telegram no longer knows
// the file.
func (b *TelegramBot) sendCached(ctx context.Context, label string, send func() error, forget func()) bool {
	err := b.sendWithRetry(ctx, nil, label, cachedSendAttempts, send)
	if err == nil {
		return true
	}
	if apiErr, ok := asTelegramAPIError(err); ok && apiErr.invalidFileID() {
		forget()
	}
	return false
}

func (b *TelegramBot) trySendCachedTrack(ctx context.Context, chatID int64, replyToID int, trackID string, settings ChatDownloadSettings) bool {
	if entry, ok := b.findCachedAudio(trackID, b.maxFileBytes, wantedAudio(settings)); ok && b.sendCached(ctx, "Cached audio send", func() error {
		return b.sendAudioByFileID(ctx, chatID, entry, replyToID, trackID)
	}, func() {
		b.deleteCachedAudio(trackID, entry)
	}) {
		return true
	}
	// Telegram, or only this chat, may have refused the song as audio.
	documentKey := b.songDocumentCacheKey(trackID, settings)
	for _, key := range []string{documentKey, documentKey + chatCacheKeySuffix(chatID)} {
		if document, ok := b.getCachedDocument(key); ok && b.sendCached(ctx, "Cached song document send", func() error {
			return b.sendDocumentByFileID(ctx, chatID, document, replyToID)
		}, func() {
			b.deleteCachedDocument(key)
		}) {
			return true
		}
	}
	return false
}

func (b *TelegramBot) trySendCachedBundleZip(ctx context.Context, chatID int64, mediaType string, mediaID string, replyToID int, settings ChatDownloadSettings) bool {
	delivery, sent := b.sendCachedBundleZip(ctx, chatID, mediaType, mediaID, replyToID, settings)
	if sent {
		b.notifyIncompleteCollection(chatID, replyToID, delivery)
	}
	return sent
}

// sendCachedBundleZip leaves it to the caller to report the missing tracks.
func (b *TelegramBot) sendCachedBundleZip(ctx context.Context, chatID int64, mediaType string, mediaID string, replyToID int, settings ChatDownloadSettings) (collectionDelivery, bool) {
	if mediaID == "" || mediaType == "" {
		return collectionDelivery{}, false
	}
	key := b.bundleZipCacheKey(mediaType, mediaID, settings)
	entry, ok := b.getCachedDocument(key)
	if !ok || (entry.Missing > 0 && time.Since(entry.UpdatedAt) > zipNoteTTL) {
		return collectionDelivery{}, false
	}
	sent := b.sendCached(ctx, "Cached ZIP send", func() error {
		return b.sendDocumentByFileID(ctx, chatID, entry, replyToID)
	}, func() {
		b.deleteCachedDocument(key)
	})
	return collectionDelivery{Sent: max(entry.Sent, 1), Missing: entry.Missing, NotOffered: entry.Missing}, sent
}

func (b *TelegramBot) trySendCachedMusicVideo(ctx context.Context, chatID int64, replyToID int, mvID string, settings ChatDownloadSettings, variantKey string) bool {
	if mvID == "" {
		return false
	}
	videoKey := b.mvCacheKey(mvID, settings, variantKey, "video")
	if entry, ok := b.getCachedVideo(videoKey); ok {
		if b.sendCached(ctx, "Cached video send", func() error {
			return b.sendVideoByFileID(ctx, chatID, entry, replyToID)
		}, func() {
			b.deleteCachedVideo(videoKey)
		}) {
			return true
		}
	}
	documentKey := b.mvCacheKey(mvID, settings, variantKey, "document")
	if entry, ok := b.getCachedDocument(documentKey); ok {
		return b.sendCached(ctx, "Cached video document send", func() error {
			return b.sendDocumentByFileID(ctx, chatID, entry, replyToID)
		}, func() {
			b.deleteCachedDocument(documentKey)
		})
	}
	return false
}

// trySendCachedCollectionItem sends a song or music video of an album or
// playlist by its file_id.
func (b *TelegramBot) trySendCachedCollectionItem(ctx context.Context, chatID int64, replyToID int, track *task.Track, settings ChatDownloadSettings) bool {
	id := strings.TrimSpace(track.ID)
	if track.Type == "music-videos" {
		key := b.mvCacheKey(id, settings, "", "video")
		if entry, ok := b.getCachedVideo(key); ok && entry.Title == "" {
			// Older versions did not store what the caption needs.
			entry.Title, entry.Performer = track.Resp.Attributes.Name, track.Resp.Attributes.ArtistName
			b.storeCachedVideo(key, entry)
		}
		return b.trySendCachedMusicVideo(ctx, chatID, replyToID, id, settings, "")
	}
	return b.trySendCachedTrack(ctx, chatID, replyToID, id, settings)
}

// lockDelivery waits until no other task downloads and sends the same file,
// so that this one can use its file_id. The lock is held until release is
// called, after the upload. onWait is called first when there is a task to
// wait for. The returned transfer mode replaces ZIP with one by one when the
// ZIP is known to be too large. Collections that are sent item by item lock
// each item instead of the collection.
func (b *TelegramBot) lockDelivery(ctx context.Context, req *downloadRequest, transferMode string, onWait func()) (mode string, release func(), err error) {
	for {
		mode = b.deliverableTransferMode(ctx, req, transferMode)
		key := ""
		switch {
		case req.mediaType == mediaTypeMusicVideo:
			key = b.deliveryKey(req.mediaType, req.mediaID, req.settings, req.mvVariantKey)
		case req.mediaType == mediaTypeArtistLPs || req.mediaType == mediaTypeCuratorLPs:
		case mode == transferModeZip:
			key = b.bundleZipCacheKey(req.mediaType, req.mediaID, req.settings)
		case req.mediaType == mediaTypeSong:
			key = b.deliveryKey(req.mediaType, req.mediaID, req.settings, "")
		}
		waited := false
		release, err = b.deliveries.lock(ctx, key, func() {
			waited = true
			if onWait != nil {
				onWait()
			}
		})
		if err != nil || !waited || b.deliverableTransferMode(ctx, req, mode) == mode {
			return mode, release, err
		}
		release() // the other task found the ZIP to be too large
	}
}

// sendCachedRequest answers a queued request with a cached file_id. Another
// request may have delivered the same item while this one was waiting.
func (b *TelegramBot) sendCachedRequest(ctx context.Context, req *downloadRequest, transferMode string) bool {
	if req.forceRefresh {
		return false
	}
	startedAt := time.Now()
	sent := false
	switch {
	case req.mediaType == mediaTypeMusicVideo:
		sent = b.trySendCachedMusicVideo(ctx, req.chatID, req.replyToID, req.mediaID, req.settings, req.mvVariantKey)
	case transferMode == transferModeZip:
		sent = b.trySendCachedBundleZip(ctx, req.chatID, req.mediaType, req.mediaID, req.replyToID, req.settings)
	case req.mediaType == mediaTypeSong:
		sent = b.trySendCachedTrack(ctx, req.chatID, req.replyToID, req.mediaID, req.settings)
		if sent {
			b.sendCachedSongAutoExtras(req.chatID, req.replyToID, req.mediaID, req.storefront, req.settings)
		}
	}
	if sent && b.history != nil {
		b.history.Record(req.chatID, downloadHistoryEntry{
			MediaType:  req.mediaType,
			MediaID:    req.mediaID,
			Result:     "success(cached)",
			Success:    true,
			DurationMS: time.Since(startedAt).Milliseconds(),
			At:         time.Now(),
		})
	}
	return sent
}

// deliverableTransferMode replaces ZIP with one by one when an earlier request
// found the ZIP to be too large for Telegram.
func (b *TelegramBot) deliverableTransferMode(ctx context.Context, req *downloadRequest, transferMode string) string {
	if transferMode == transferModeZip && !req.forceRefresh && b.zipKnownOversized(ctx, req.mediaType, req.mediaID, req.storefront, req.settings) {
		return transferModeOneByOne
	}
	return transferMode
}

// runDownloadRequest sends what req asks for, by file_id if possible, and
// reports whether something arrived.
func (b *TelegramBot) runDownloadRequest(ctx context.Context, req *downloadRequest) bool {
	notify := func(chinese, english string) {
		if b.getChatLanguage(req.chatID) == telegramLanguageEn {
			chinese = english
		}
		_ = b.sendMessageWithReply(req.chatID, chinese, nil, req.replyToID)
	}
	startedAt := time.Now()
	transferMode, release, err := b.lockDelivery(ctx, req, req.transferMode, func() {
		notify("另一个任务正在下载相同内容，完成后会直接发送。", "Another task is downloading the same item. It will be sent when that is done.")
	})
	if err != nil { // canceled while waiting
		if !b.isShuttingDown() {
			notify("已取消。", "Canceled.")
			if b.history != nil {
				b.history.Record(req.chatID, downloadHistoryEntry{
					MediaType:  req.mediaType,
					MediaID:    req.mediaID,
					Result:     "canceled",
					DurationMS: time.Since(startedAt).Milliseconds(),
					At:         time.Now(),
				})
			}
		}
		return false
	}
	defer release()
	if transferMode != req.transferMode {
		notify("ZIP 超过 Telegram 大小限制，改为逐个发送。", "The ZIP exceeds the Telegram size limit; sending the files one by one.")
	}
	return b.sendCachedRequest(ctx, req, transferMode) ||
		b.runDownloadWithContextResult(ctx, req.chatID, req.fn, req.single, req.forceRefresh, req.replyToID, req.settings, transferMode, req.mediaType, req.mediaID, req.storefront)
}

func shouldUseTelegramCollectionSequentialOneByOne(single bool, transferMode string, mediaType string) bool {
	if single || transferMode != transferModeOneByOne {
		return false
	}
	switch mediaType {
	case mediaTypeAlbum, mediaTypePlaylist, mediaTypeStation, mediaTypeArtistSongs:
		return true
	default:
		return false
	}
}

func (b *TelegramBot) prepareTelegramDownloadSessionWithContext(ctx context.Context, single bool, forceRefresh bool, settings ChatDownloadSettings, mediaType string, progress func(phase string, done, total int64)) (*DownloadSession, error) {
	session := b.newBotDownloadSession(Config)
	if ctx != nil {
		session.Context = ctx
	}
	session.resetState()
	session.DlSelect = false
	session.ForceRedownload = forceRefresh
	if single {
		session.DlSong = true
	}
	session.Config.AacType = settings.AACType
	session.Config.MVAudioType = settings.MVAudioType
	applyTelegramAudioEmbeddingPolicy(session, settings, mediaType)

	switch settings.Format {
	case telegramFormatAtmos:
		session.DlAtmos = true
	case telegramFormatAac:
		session.DlAac = true
	}

	session.Config.ConvertAfterDownload = false
	if settings.Format == telegramFormatFlac {
		session.Config.ConvertAfterDownload = true
		session.Config.ConvertFormat = telegramFormatFlac
		session.Config.ConvertKeepOriginal = false
		session.Config.ConvertSkipLossyToLossless = false
		if _, err := exec.LookPath(session.Config.FFmpegPath); err != nil {
			return nil, fmt.Errorf("ffmpeg not found at '%s'", session.Config.FFmpegPath)
		}
	} else {
		session.Config.ConvertFormat = ""
	}

	session.ActiveProgress = progress
	return session, nil
}

func (b *TelegramBot) resolveCollectionTracksForSequential(session *DownloadSession, mediaType string, mediaID string, storefront string) ([]task.Track, bool, error) {
	if session == nil {
		return nil, false, fmt.Errorf("download session is nil")
	}
	if storefront == "" {
		storefront = Config.Storefront
	}
	switch mediaType {
	case mediaTypeAlbum:
		ctx, err := resolveAlbumMediaStage(session, mediaID, b.currentAppleToken(), storefront, session.Config.MediaUserToken, "")
		if err != nil {
			return nil, false, err
		}
		prepareAlbumWorkspaceStage(ctx)
		if ctx == nil || ctx.album == nil {
			return nil, false, nil
		}
		return ctx.album.Tracks, false, nil
	case mediaTypePlaylist:
		ctx, err := resolvePlaylistMediaStage(session, mediaID, b.currentAppleToken(), storefront, session.Config.MediaUserToken)
		if err != nil {
			return nil, false, err
		}
		preparePlaylistWorkspaceStage(ctx)
		if ctx == nil || ctx.playlist == nil {
			return nil, false, nil
		}
		return ctx.playlist.Tracks, false, nil
	case mediaTypeStation:
		ctx, err := resolveStationMediaStage(session, mediaID, b.currentAppleToken(), storefront, session.Config.MediaUserToken)
		if err != nil {
			return nil, false, err
		}
		if ctx != nil && ctx.station != nil && ctx.station.Type == "stream" {
			return nil, true, nil
		}
		prepareStationWorkspaceStage(ctx)
		if ctx == nil || ctx.station == nil {
			return nil, false, nil
		}
		return ctx.station.Tracks, false, nil
	case mediaTypeArtistSongs:
		trackIDs, err := b.fetchArtistSongIDs(storefront, mediaID)
		if err != nil {
			return nil, false, err
		}
		return buildArtistSongTrackStubs(trackIDs), false, nil
	default:
		return nil, false, fmt.Errorf("unsupported collection type for sequential handling: %s", mediaType)
	}
}

func shouldReportCollectionTrackProgress(index int, total int) bool {
	if total <= 0 || index < 0 {
		return false
	}
	completed := index + 1
	if completed <= 1 || completed >= total {
		return true
	}
	return completed%downloadStatusTrackStep == 0
}

func (b *TelegramBot) sendArtistSongsProgressUpdate(chatID int64, replyToID int, mediaType string, completed int, total int) {
	if b == nil || b.client == nil {
		return
	}
	if mediaType != mediaTypeArtistSongs || completed <= 0 || total <= 0 {
		return
	}
	if completed%artistSongsProgressNotifyStep != 0 {
		return
	}
	_ = b.sendMessageWithReply(chatID, fmt.Sprintf("%d/%d", completed, total), nil, replyToID)
}

func (b *TelegramBot) runCollectionOneByOneSequentialWithContext(ctx context.Context, chatID int64, replyToID int, forceRefresh bool, settings ChatDownloadSettings, mediaType string, mediaID string, storefront string, status *DownloadStatus, statusLabelPrefix string, progress func(phase string, done, total int64)) (handled bool, delivery collectionDelivery, err error) {
	if !shouldUseTelegramCollectionSequentialOneByOne(false, transferModeOneByOne, mediaType) {
		return false, delivery, nil
	}
	if storefront == "" {
		storefront = Config.Storefront
	}

	var session *DownloadSession
	var tracks []task.Track
	stationStream := false
	defer func() { b.discardTaskWorkspace(session) }()
	resolveErr := func() error {
		// The download core is limited to avoid heavy external tool contention.
		releaseCore, err := b.acquireDownloadCore(ctx, mediaType, mediaID)
		if err != nil {
			return err
		}
		defer releaseCore()

		session, err = b.prepareTelegramDownloadSessionWithContext(ctx, false, forceRefresh, settings, mediaType, progress)
		if err != nil {
			return err
		}
		if err := b.openTaskWorkspace(session); err != nil {
			return err
		}
		tracks, stationStream, err = b.resolveCollectionTracksForSequential(session, mediaType, mediaID, storefront)
		return err
	}()
	if resolveErr != nil {
		return true, delivery, resolveErr
	}
	if stationStream {
		// Stream station should keep legacy behavior.
		return false, delivery, nil
	}
	if len(tracks) == 0 {
		return true, delivery, errNoFilesDownloaded
	}

	downloadedAny := false
	sentExtraFiles := make(map[string]struct{})
	totalTracks := len(tracks)
	delivery.Missing = totalTracks
	markTrackSent := func() {
		delivery.Sent++
		delivery.Missing--
	}
	// sendExtraFiles sends lyrics and artwork. Artwork belongs to an album and
	// is sent once, however many of its songs come along.
	sendExtraFiles := func(paths []string) {
		if b.cleanupTracker != nil {
			b.cleanupTracker.RecordPaths(paths)
		}
		defer b.cleanupTracker.pinPaths(paths)()
		for _, path := range paths {
			id := session.artworkID(path)
			if _, sent := sentExtraFiles[id]; sent {
				continue
			}
			if err := b.sendDownloadedPathWithRetry(session, chatID, path, replyToID, status, settings); err != nil {
				logErrorf("send file error (%s): %v", path, err)
				continue
			}
			sentExtraFiles[id] = struct{}{}
			if path == findCoverFile(filepath.Dir(path)) {
				continue // embedded into the other songs of the album
			}
			b.removeWorkspaceFiles(session, path)
		}
	}

	deliverTrack := func(idx int) (err error) {
		if err := session.downloadContext().Err(); err != nil {
			return err
		}
		track := &tracks[idx]
		trackLabel := fmt.Sprintf("Track %d/%d", idx+1, totalTracks)
		if strings.TrimSpace(statusLabelPrefix) != "" {
			trackLabel = strings.TrimSpace(statusLabelPrefix) + " · " + trackLabel
		}
		reportTrackProgress := shouldReportCollectionTrackProgress(idx, totalTracks)
		if status != nil && reportTrackProgress {
			status.Update(trackLabel, int64(idx), int64(totalTracks))
		}
		outcome := ""
		defer func() {
			if err != nil {
				return // canceled
			}
			if status != nil && reportTrackProgress {
				status.Update(trackLabel+outcome, int64(idx+1), int64(totalTracks))
			}
			b.sendArtistSongsProgressUpdate(chatID, replyToID, mediaType, idx+1, totalTracks)
		}()

		trackID := strings.TrimSpace(track.ID)
		itemType := mediaTypeSong
		if track.Type == "music-videos" {
			itemType = mediaTypeMusicVideo
		}
		// Held until the upload is done, so that another task that wants the
		// same item gets its file_id instead of downloading it, too.
		release, err := b.deliveries.lock(session.downloadContext(), b.deliveryKey(itemType, trackID, settings, ""), func() {
			if status != nil {
				status.Update(trackLabel+" (waiting for another task)", int64(idx), int64(totalTracks))
			}
		})
		if err != nil {
			return err
		}
		defer release()

		if !forceRefresh && trackID != "" && b.trySendCachedCollectionItem(session.downloadContext(), chatID, replyToID, track, settings) {
			markTrackSent()
			outcome = " (cached)"
			extraPaths, extraErr := b.trackExtraPaths(session, track, mediaType, storefront, settings)
			if ctxErr := session.downloadContext().Err(); ctxErr != nil {
				return ctxErr
			}
			if extraErr != nil {
				logWarnf("extra files of cached track %s skipped: %v", trackID, extraErr)
			}
			sendExtraFiles(extraPaths)
			return nil
		}

		skippedVideos, notOffered := session.SkippedVideos, session.NotOffered
		// The download core is limited to avoid heavy external tool contention.
		downloadErr := func() error {
			releaseCore, err := b.acquireDownloadCore(session.downloadContext(), mediaTypeSong, trackID)
			if err != nil {
				return err
			}
			defer releaseCore()
			session.clearDownloadState()
			if mediaType == mediaTypeArtistSongs {
				if err := botRipSong(session, trackID, b.currentAppleToken(), storefront, session.Config.MediaUserToken); err != nil {
					if ctxErr := session.downloadContext().Err(); ctxErr != nil {
						return ctxErr
					}
					logWarnf("Failed to rip artist song %s: %v", trackID, err)
					session.Counter.Error++
				}
			} else {
				ripTrack(session, track, b.currentAppleToken(), session.Config.MediaUserToken)
			}
			return session.downloadContext().Err()
		}()
		if downloadErr != nil {
			return downloadErr
		}

		downloadedPaths := append([]string{}, session.LastDownloadedPaths...)
		if session.SkippedVideos > skippedVideos {
			delivery.Missing--
		}
		delivery.NotOffered += session.NotOffered - notOffered
		if len(downloadedPaths) == 0 {
			outcome = " (no output)"
			return nil
		}
		downloadedAny = true
		if forceRefresh {
			b.purgeSongDocuments(trackID)
		}

		var extraPaths []string
		if mediaType == mediaTypeAlbum || mediaType == mediaTypeArtistSongs {
			extraPaths = b.augmentDownloadedPaths(downloadedPaths, settings)[len(downloadedPaths):]
		}
		if b.cleanupTracker != nil {
			b.cleanupTracker.RecordPaths(downloadedPaths)
		}
		unpinTrackPaths := b.cleanupTracker.pinPaths(append(downloadedPaths[:len(downloadedPaths):len(downloadedPaths)], extraPaths...))
		defer unpinTrackPaths()

		sentPrimary := false
		for _, path := range downloadedPaths {
			if err := b.sendDownloadedPathWithRetry(session, chatID, path, replyToID, status, settings); err != nil {
				logErrorf("send file error (%s): %v", path, err)
				if status != nil && reportTrackProgress {
					status.Update(fmt.Sprintf("Failed to send %s: %s", filepath.Base(path), b.sanitizeTelegramErr(err)), 0, 0)
				}
				continue
			}
			sentPrimary = true
		}
		if sentPrimary {
			markTrackSent()
			sendExtraFiles(extraPaths)
		} else if len(extraPaths) > 0 && status != nil {
			status.UpdateSync("Primary media upload failed. Skip extra files (lyrics/cover/animated).", 0, 0)
		}
		// Artwork stays: other songs of the same album need it.
		b.removeWorkspaceFiles(session, downloadedPaths...)
		return nil
	}
	for idx := range tracks {
		if err := deliverTrack(idx); err != nil {
			return true, delivery, err
		}
	}

	if forceRefresh && downloadedAny && mediaType != "" && mediaID != "" {
		// Refresh should only drop stale Telegram file_id caches after fresh output exists.
		b.purgeTargetCaches(&AppleURLTarget{MediaType: mediaType, ID: mediaID})
	}
	if !delivery.sentAny() && !downloadedAny {
		return true, delivery, errNoFilesDownloaded
	}
	return true, delivery, nil
}

func (b *TelegramBot) runDownload(chatID int64, fn func(session *DownloadSession) error, single bool, forceRefresh bool, replyToID int, settings ChatDownloadSettings, transferMode string, mediaType string, mediaID string, storefront string) {
	b.runDownloadWithContext(b.operationContext(), chatID, fn, single, forceRefresh, replyToID, settings, transferMode, mediaType, mediaID, storefront)
}

func (b *TelegramBot) runDownloadWithContext(ctx context.Context, chatID int64, fn func(session *DownloadSession) error, single bool, forceRefresh bool, replyToID int, settings ChatDownloadSettings, transferMode string, mediaType string, mediaID string, storefront string) {
	_ = b.runDownloadWithContextResult(ctx, chatID, fn, single, forceRefresh, replyToID, settings, transferMode, mediaType, mediaID, storefront)
}

func (b *TelegramBot) runDownloadWithContextResult(ctx context.Context, chatID int64, fn func(session *DownloadSession) error, single bool, forceRefresh bool, replyToID int, settings ChatDownloadSettings, transferMode string, mediaType string, mediaID string, storefront string) bool {
	if ctx == nil {
		ctx = b.operationContext()
	}
	var status *DownloadStatus
	startedAt := time.Now()
	taskResult := "unknown"
	success := false
	partial := false // something was sent, but tracks are missing
	logInfof("telegram task start chat=%d media=%s:%s storefront=%s transfer=%s single=%t refresh=%t", chatID, mediaType, mediaID, storefront, transferMode, single, forceRefresh)
	defer func() {
		if rec := recover(); rec != nil {
			taskResult = "panic"
			scope := fmt.Sprintf("telegram runDownload chat=%d media=%s:%s", chatID, mediaType, mediaID)
			_ = logRecoveredPanic(scope, rec)
			if status != nil {
				status.UpdateSync("任务异常已记录，已自动跳过当前任务。", 0, 0)
				status.Stop()
			} else {
				_ = b.sendMessageWithReply(chatID, "任务异常已记录，已自动跳过当前任务。", nil, replyToID)
			}
		}
		elapsed := time.Since(startedAt)
		logInfof("telegram task end chat=%d media=%s:%s result=%s elapsed=%s", chatID, mediaType, mediaID, taskResult, elapsed.Round(time.Millisecond))
		if b.history != nil {
			b.history.Record(chatID, downloadHistoryEntry{
				MediaType:  mediaType,
				MediaID:    mediaID,
				Result:     taskResult,
				Success:    success,
				Partial:    partial,
				DurationMS: elapsed.Milliseconds(),
				At:         time.Now(),
			})
		}
	}()

	settings = normalizeChatSettings(settings)
	transferMode = normalizeTransferModeForMedia(transferMode, mediaType, single)

	var err error
	status, err = newDownloadStatus(b, chatID, replyToID)
	if err != nil {
		taskResult = fmt.Sprintf("status-create-failed: %v", err)
		_ = b.sendMessageWithReply(chatID, fmt.Sprintf("Failed to create status message: %s", b.sanitizeTelegramErr(err)), nil, replyToID)
		return false
	}
	completed := false
	defer func() {
		if completed {
			return
		}
		status.finishFailure()
	}()

	progress := func(phase string, done, total int64) {
		status.Update(phase, done, total)
	}
	if mediaType == mediaTypeArtistLPs {
		result, lpErr := b.downloadArtistLPAlbumsCollectionWithContext(ctx, chatID, replyToID, forceRefresh, settings, mediaID, storefront, transferMode, status)
		if lpErr != nil {
			if isContextCancellationError(lpErr) {
				taskResult = "canceled(lp)"
				status.UpdateSync("Canceled.", 0, 0)
				return false
			}
			if errors.Is(lpErr, errNoFilesDownloaded) {
				taskResult = "no-files(lp)"
				status.UpdateSync("No files were downloaded.", 0, 0)
				return false
			}
			taskResult = fmt.Sprintf("failed(lp): %s", sanitizeTelegramError(lpErr, b.token))
			status.UpdateSync(fmt.Sprintf("Failed: %s", b.sanitizeTelegramErr(lpErr)), 0, 0)
			return false
		}
		if summary := result.summary("All LPs"); summary != "" {
			_ = b.sendMessageWithReply(chatID, summary, nil, replyToID)
		}
		if result.SentAny {
			taskResult = result.taskResult("lp")
			partial = result.partial()
			completed = true
			status.finishSuccess()
			success = true
		} else {
			taskResult = "no-upload-success(lp)"
			status.UpdateSync("No LP was uploaded successfully.", 0, 0)
		}
		return success
	}
	if mediaType == mediaTypeCuratorLPs {
		result, curatorErr := b.downloadCuratorAlbumsCollectionWithContext(ctx, chatID, replyToID, forceRefresh, settings, mediaID, storefront, transferMode, status)
		if curatorErr != nil {
			if isContextCancellationError(curatorErr) {
				taskResult = "canceled(curator)"
				status.UpdateSync("Canceled.", 0, 0)
				return false
			}
			if errors.Is(curatorErr, errNoFilesDownloaded) {
				taskResult = "no-files(curator)"
				status.UpdateSync("No files were downloaded.", 0, 0)
				return false
			}
			taskResult = fmt.Sprintf("failed(curator): %s", sanitizeTelegramError(curatorErr, b.token))
			status.UpdateSync(fmt.Sprintf("Failed: %s", b.sanitizeTelegramErr(curatorErr)), 0, 0)
			return false
		}
		if summary := result.summary("Curator albums"); summary != "" {
			_ = b.sendMessageWithReply(chatID, summary, nil, replyToID)
		}
		if result.SentAny {
			taskResult = result.taskResult("curator")
			partial = result.partial()
			completed = true
			status.finishSuccess()
			success = true
		} else {
			taskResult = "no-upload-success(curator)"
			status.UpdateSync("No curator album was uploaded successfully.", 0, 0)
		}
		return success
	}
	if shouldUseTelegramCollectionSequentialOneByOne(single, transferMode, mediaType) {
		handled, delivery, seqErr := b.runCollectionOneByOneSequentialWithContext(ctx, chatID, replyToID, forceRefresh, settings, mediaType, mediaID, storefront, status, "", progress)
		if handled {
			if seqErr != nil {
				if isContextCancellationError(seqErr) {
					taskResult = "canceled(seq)"
					status.UpdateSync("Canceled.", 0, 0)
					return false
				}
				if errors.Is(seqErr, errNoFilesDownloaded) {
					taskResult = "no-files(seq)"
					status.UpdateSync("No files were downloaded.", 0, 0)
					return false
				}
				taskResult = fmt.Sprintf("failed(seq): %s", sanitizeTelegramError(seqErr, b.token))
				status.UpdateSync(fmt.Sprintf("Failed: %s", b.sanitizeTelegramErr(seqErr)), 0, 0)
				return false
			}
			if delivery.sentAny() {
				taskResult = delivery.taskResult("seq")
				partial = delivery.incomplete()
				completed = true
				status.finishSuccess()
				b.notifyIncompleteCollection(chatID, replyToID, delivery)
				success = true
			} else {
				taskResult = "no-upload-success(seq)"
			}
			return success
		}
	}

	// Everything is downloaded before anything is uploaded on this path, so
	// keep quota cleanup away from this task's output until it is done.
	releaseTaskFiles := b.cleanupTracker.beginTask()
	defer releaseTaskFiles()

	paths := []string{}
	primaryCount := 0
	missing := 0
	var session *DownloadSession
	defer func() { b.discardTaskWorkspace(session) }()
	coreErr := func() error {
		// The download core is limited to avoid heavy external tool contention.
		releaseCore, err := b.acquireDownloadCore(ctx, mediaType, mediaID)
		if err != nil {
			return err
		}
		defer releaseCore()

		session, err = b.prepareTelegramDownloadSessionWithContext(ctx, single, forceRefresh, settings, mediaType, progress)
		if err != nil {
			return err
		}
		if err := b.openTaskWorkspace(session); err != nil {
			return err
		}

		status.Update("Downloading", 0, 0)
		if err := fn(session); err != nil {
			return err
		}

		paths = append([]string{}, session.LastDownloadedPaths...)
		primaryCount = len(paths)
		missing = session.missingTracks()
		if len(paths) == 0 {
			return errNoFilesDownloaded
		}
		if mediaType == mediaTypeSong || mediaType == mediaTypeAlbum || mediaType == mediaTypeArtistSongs {
			paths = b.augmentDownloadedPaths(paths, settings)
		}
		logInfof("telegram task ready chat=%d media=%s:%s primary=%d missing=%d total=%d transfer=%s", chatID, mediaType, mediaID, primaryCount, missing, len(paths), transferMode)
		return nil
	}()
	if coreErr != nil {
		if isContextCancellationError(coreErr) {
			taskResult = "canceled"
			status.UpdateSync("Canceled.", 0, 0)
			return false
		}
		if errors.Is(coreErr, errNoFilesDownloaded) {
			taskResult = "no-files"
			status.UpdateSync("No files were downloaded.", 0, 0)
			return false
		}
		taskResult = fmt.Sprintf("failed: %s", sanitizeTelegramError(coreErr, b.token))
		status.UpdateSync(fmt.Sprintf("Failed: %s", b.sanitizeTelegramErr(coreErr)), 0, 0)
		return false
	}
	if forceRefresh && mediaType != "" && mediaID != "" {
		// Refresh should only drop stale Telegram file_id caches after fresh output exists.
		b.purgeTargetCaches(&AppleURLTarget{MediaType: mediaType, ID: mediaID})
		b.purgeSongDocuments(session.downloadedTrackIDs()...)
	}
	if b.cleanupTracker != nil {
		b.cleanupTracker.RecordPaths(paths)
	}
	// Reused local files are older than this task; pin them explicitly.
	unpinPaths := b.cleanupTracker.pinPaths(paths)
	defer unpinPaths()

	if transferMode == transferModeZip {
		if status != nil {
			status.Update("Zipping", 0, 0)
		}
		zipPath, displayName, err := b.createZipFromPaths(paths)
		if err != nil {
			taskResult = fmt.Sprintf("zip-create-failed: %v", err)
			status.UpdateSync(fmt.Sprintf("Failed to create ZIP: %v", err), 0, 0)
			return false
		}
		defer os.Remove(zipPath)
		cacheKey := ""
		if mediaID != "" && mediaType != "" {
			cacheKey = b.bundleZipCacheKey(mediaType, mediaID, settings)
		}
		delivery := collectionDelivery{Sent: primaryCount, Missing: missing, NotOffered: session.NotOffered}
		if err := b.sendBundleZip(ctx, chatID, replyToID, status, zipPath, displayName, cacheKey, delivery); err != nil {
			if ctx.Err() != nil {
				taskResult = "canceled(zip)"
				status.UpdateSync("Canceled.", 0, 0)
				return false
			}
			sanitized := sanitizeTelegramError(err, b.token)
			logErrorf("send ZIP error (%s:%s): %s", mediaType, mediaID, sanitized)
			if errors.Is(err, errUploadUnconfirmed) {
				taskResult = fmt.Sprintf("zip-unconfirmed: %s", sanitized)
				status.UpdateSync(zipUnconfirmedText, 0, 0)
				return false
			}
			if zipSendFailureNeedsFallback(err) {
				b.rememberOversizedZip(ctx, mediaType, mediaID, storefront, settings, zipPath)
				logWarnf("telegram zip fallback chat=%d media=%s:%s reason=%s", chatID, mediaType, mediaID, sanitized)
				status.UpdateSync("ZIP exceeds Telegram limit or upload stalled, fallback to one-by-one transfer.", 0, 0)
			} else {
				taskResult = fmt.Sprintf("zip-send-failed: %s", sanitized)
				status.UpdateSync(fmt.Sprintf("Failed to send ZIP: %s", b.sanitizeTelegramErr(err)), 0, 0)
				return false
			}
		} else {
			taskResult = delivery.taskResult("zip")
			partial = delivery.incomplete()
			success = true
			completed = true
			status.finishSuccess()
			b.notifyIncompleteCollection(chatID, replyToID, delivery)
			return true
		}
	}
	sent := b.sendPreparedDownloadPaths(session, chatID, replyToID, status, settings, paths, primaryCount)
	delivery := collectionDelivery{Sent: sent, Missing: missing + primaryCount - sent, NotOffered: session.NotOffered}
	if delivery.sentAny() {
		taskResult = "success"
		if delivery.incomplete() {
			taskResult = delivery.taskResult("files")
			partial = true
		}
		completed = true
		status.finishSuccess()
		b.notifyIncompleteCollection(chatID, replyToID, delivery)
		success = true
	} else if taskResult == "unknown" {
		taskResult = "no-upload-success"
	}
	return success
}
