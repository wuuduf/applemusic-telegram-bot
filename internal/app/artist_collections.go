package app

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	sharedcatalog "github.com/wuuduf/applemusic-telegram-bot/internal/catalog"
	"github.com/wuuduf/applemusic-telegram-bot/utils/task"
)

func (b *TelegramBot) catalogService() *sharedcatalog.Service {
	return &sharedcatalog.Service{
		AppleToken:     b.currentAppleToken(),
		MediaUserToken: Config.MediaUserToken,
		Language:       Config.Language,
		// Apple requests use the general client, not the Telegram one: the
		// Telegram proxy settings must not apply to them.
		HTTPClient: b.appleHTTPClient(),
		UserAgent:  "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/91.0.4472.124 Safari/537.36",
		OpPrefix:   "main.telegram",
	}
}

// appleHTTPClient is the client for Apple Music and other non-Telegram
// services. Tests may point it at a stub through appleClient.
func (b *TelegramBot) appleHTTPClient() *http.Client {
	if b != nil && b.appleClient != nil {
		return b.appleClient
	}
	return networkHTTPClient
}

func (b *TelegramBot) fetchArtistProfile(storefront string, artistID string) (string, string, error) {
	return b.catalogService().FetchArtistProfile(storefront, artistID)
}

func collectUniqueArtistSongIDs(items []sharedcatalog.ArtistRelationshipItem) []string {
	if len(items) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(items))
	ids := make([]string, 0, len(items))
	for _, item := range items {
		trackID := strings.TrimSpace(item.ID)
		if trackID == "" {
			continue
		}
		if _, ok := seen[trackID]; ok {
			continue
		}
		seen[trackID] = struct{}{}
		ids = append(ids, trackID)
	}
	return ids
}

func collectUniqueArtistCollectionItems(items []sharedcatalog.ArtistRelationshipItem) []sharedcatalog.ArtistRelationshipItem {
	if len(items) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(items))
	filtered := make([]sharedcatalog.ArtistRelationshipItem, 0, len(items))
	for _, item := range items {
		id := strings.TrimSpace(item.ID)
		if id == "" {
			continue
		}
		if _, ok := seen[id]; ok {
			continue
		}
		seen[id] = struct{}{}
		filtered = append(filtered, item)
	}
	return filtered
}

func (b *TelegramBot) fetchArtistSongIDs(storefront string, artistID string) ([]string, error) {
	artistID = strings.TrimSpace(artistID)
	if artistID == "" {
		return nil, fmt.Errorf("artist id is empty")
	}
	if storefront == "" {
		storefront = Config.Storefront
	}
	related, err := b.catalogService().FetchArtistRelationshipAll(storefront, artistID, "songs")
	if err != nil {
		return nil, err
	}
	return collectUniqueArtistSongIDs(related), nil
}

func (b *TelegramBot) fetchArtistLPAlbums(storefront string, artistID string) ([]sharedcatalog.ArtistRelationshipItem, error) {
	artistID = strings.TrimSpace(artistID)
	if artistID == "" {
		return nil, fmt.Errorf("artist id is empty")
	}
	if storefront == "" {
		storefront = Config.Storefront
	}
	service := b.catalogService()
	service.Language = b.searchLanguage()
	related, err := service.FetchArtistViewAll(storefront, artistID, "full-albums")
	if err != nil {
		return nil, err
	}
	return collectUniqueArtistCollectionItems(related), nil
}

func collectUniqueCuratorAlbumItems(items []sharedcatalog.CuratorAlbumItem) []sharedcatalog.CuratorAlbumItem {
	if len(items) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(items))
	filtered := make([]sharedcatalog.CuratorAlbumItem, 0, len(items))
	for _, item := range items {
		id := strings.TrimSpace(item.ID)
		if id == "" {
			continue
		}
		if _, ok := seen[id]; ok {
			continue
		}
		seen[id] = struct{}{}
		filtered = append(filtered, item)
	}
	return filtered
}

func (b *TelegramBot) fetchCuratorAlbums(storefront string, curatorID string) ([]sharedcatalog.CuratorAlbumItem, error) {
	curatorID = strings.TrimSpace(curatorID)
	if curatorID == "" {
		return nil, fmt.Errorf("curator id is empty")
	}
	if storefront == "" {
		storefront = Config.Storefront
	}
	service := b.catalogService()
	service.Language = b.searchLanguage()
	albums, err := service.FetchCuratorAlbums(storefront, curatorID)
	if err != nil {
		return nil, err
	}
	return collectUniqueCuratorAlbumItems(albums), nil
}

func buildArtistSongTrackStubs(trackIDs []string) []task.Track {
	if len(trackIDs) == 0 {
		return nil
	}
	total := len(trackIDs)
	tracks := make([]task.Track, 0, total)
	for idx, trackID := range trackIDs {
		tracks = append(tracks, task.Track{
			ID:        trackID,
			TaskNum:   idx + 1,
			TaskTotal: total,
		})
	}
	return tracks
}

func (b *TelegramBot) stageArtistLPAlbumsCollection(session *DownloadSession, artistID string, storefront string) error {
	if session == nil {
		return fmt.Errorf("download session is nil")
	}
	if storefront == "" {
		storefront = Config.Storefront
	}
	albums, err := b.fetchArtistLPAlbums(storefront, artistID)
	if err != nil {
		return err
	}
	for _, album := range albums {
		if err := session.downloadContext().Err(); err != nil {
			return err
		}
		albumID := strings.TrimSpace(album.ID)
		if albumID == "" {
			continue
		}
		if err := botRipAlbum(session, albumID, b.currentAppleToken(), storefront, session.Config.MediaUserToken, ""); err != nil {
			if ctxErr := session.downloadContext().Err(); ctxErr != nil {
				return ctxErr
			}
			fmt.Printf("Failed to rip artist LP album %s: %v\n", albumID, err)
			session.Counter.Error++
		}
	}
	return nil
}

func (b *TelegramBot) stageCuratorAlbumsCollection(session *DownloadSession, curatorID string, storefront string) error {
	if session == nil {
		return fmt.Errorf("download session is nil")
	}
	if storefront == "" {
		storefront = Config.Storefront
	}
	albums, err := b.fetchCuratorAlbums(storefront, curatorID)
	if err != nil {
		return err
	}
	for _, album := range albums {
		if err := session.downloadContext().Err(); err != nil {
			return err
		}
		albumID := strings.TrimSpace(album.ID)
		if albumID == "" {
			continue
		}
		if err := botRipAlbum(session, albumID, b.currentAppleToken(), storefront, session.Config.MediaUserToken, ""); err != nil {
			if ctxErr := session.downloadContext().Err(); ctxErr != nil {
				return ctxErr
			}
			fmt.Printf("Failed to rip curator album %s: %v\n", albumID, err)
			session.Counter.Error++
		}
	}
	return nil
}

func (b *TelegramBot) downloadArtistSongsCollection(session *DownloadSession, artistID string, storefront string) error {
	if session == nil {
		return fmt.Errorf("download session is nil")
	}
	if storefront == "" {
		storefront = Config.Storefront
	}
	trackIDs, err := b.fetchArtistSongIDs(storefront, artistID)
	if err != nil {
		return err
	}
	for _, trackID := range trackIDs {
		if err := session.downloadContext().Err(); err != nil {
			return err
		}
		if err := botRipSong(session, trackID, b.currentAppleToken(), storefront, session.Config.MediaUserToken); err != nil {
			if ctxErr := session.downloadContext().Err(); ctxErr != nil {
				return ctxErr
			}
			fmt.Printf("Failed to rip artist song %s: %v\n", trackID, err)
			session.Counter.Error++
		}
	}
	return nil
}

func formatArtistLPAlbumProgress(index int, total int, album sharedcatalog.ArtistRelationshipItem) string {
	albumName := strings.TrimSpace(album.Name)
	if albumName == "" {
		albumName = "album " + strings.TrimSpace(album.ID)
	}
	return fmt.Sprintf("Album %d/%d · %s", index+1, total, albumName)
}

func formatCuratorAlbumProgress(index int, total int, album sharedcatalog.CuratorAlbumItem) string {
	albumName := strings.TrimSpace(album.Name)
	if albumName == "" {
		albumName = "album " + strings.TrimSpace(album.ID)
	}
	return fmt.Sprintf("Album %d/%d · %s", index+1, total, albumName)
}

func isContextCancellationError(err error) bool {
	return errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)
}

// sendPreparedDownloadPaths sends the media files followed by the extra files
// (lyrics, covers) and returns how many of the primaryCount media files arrived.
func (b *TelegramBot) sendPreparedDownloadPaths(session *DownloadSession, chatID int64, replyToID int, status *DownloadStatus, settings ChatDownloadSettings, paths []string, primaryCount int) int {
	sentPrimary := 0
	for idx, path := range paths {
		if idx >= primaryCount && sentPrimary == 0 {
			if status != nil {
				status.UpdateSync("Primary media upload failed. Skip extra files (lyrics/cover/animated).", 0, 0)
			}
			break
		}
		if err := b.sendDownloadedPathWithRetry(session, chatID, path, replyToID, status, settings); err != nil {
			sanitized := sanitizeTelegramError(err, b.token)
			fmt.Printf("send file error (%s): %s\n", path, sanitized)
			appendRuntimeErrorLogf("send file error (%s): %s", path, sanitized)
			if status != nil {
				status.Update(fmt.Sprintf("Failed to send %s: %s", filepath.Base(path), b.sanitizeTelegramErr(err)), 0, 0)
			}
			continue
		}
		if idx < primaryCount {
			sentPrimary++
		}
	}
	return sentPrimary
}

func (b *TelegramBot) runArtistLPAlbumZipTransferWithContext(ctx context.Context, chatID int64, replyToID int, forceRefresh bool, settings ChatDownloadSettings, albumID string, storefront string, status *DownloadStatus, progress func(phase string, done, total int64)) (collectionDelivery, error) {
	if !forceRefresh {
		if delivery, sent := b.sendCachedBundleZip(ctx, chatID, mediaTypeAlbum, albumID, replyToID, settings); sent {
			return delivery, nil
		}
	}

	// The album is downloaded completely before it is zipped and sent, so
	// keep quota cleanup away from its files until then.
	releaseTaskFiles := b.cleanupTracker.beginTask()
	defer releaseTaskFiles()

	var (
		session      *DownloadSession
		paths        []string
		primaryCount int
		missing      int
	)
	defer func() { b.discardTaskWorkspace(session) }()
	coreErr := func() error {
		releaseCore, err := b.acquireDownloadCore(ctx, mediaTypeAlbum, albumID)
		if err != nil {
			return err
		}
		defer releaseCore()

		session, err = b.prepareTelegramDownloadSessionWithContext(ctx, false, forceRefresh, settings, mediaTypeAlbum, progress)
		if err != nil {
			return err
		}
		if err := b.openTaskWorkspace(session); err != nil {
			return err
		}
		if status != nil {
			status.Update("Downloading", 0, 0)
		}
		if err := botRipAlbum(session, albumID, b.currentAppleToken(), storefront, session.Config.MediaUserToken, ""); err != nil {
			return err
		}

		paths = append([]string{}, session.LastDownloadedPaths...)
		primaryCount = len(paths)
		missing = session.missingTracks()
		if primaryCount == 0 {
			return errNoFilesDownloaded
		}
		paths = b.augmentDownloadedPaths(paths, settings)
		fmt.Printf("telegram artist LP album ready chat=%d album=%s primary=%d missing=%d total=%d transfer=%s\n", chatID, albumID, primaryCount, missing, len(paths), transferModeZip)
		return nil
	}()
	if coreErr != nil {
		return collectionDelivery{}, coreErr
	}
	if forceRefresh && primaryCount > 0 {
		b.purgeTargetCaches(&AppleURLTarget{MediaType: mediaTypeAlbum, ID: albumID})
		b.purgeSongDocuments(session.downloadedTrackIDs()...)
	}
	if b.cleanupTracker != nil {
		b.cleanupTracker.RecordPaths(paths)
	}
	unpinPaths := b.cleanupTracker.pinPaths(paths)
	defer unpinPaths()

	if status != nil {
		status.Update("Zipping", 0, 0)
	}
	zipPath, displayName, err := b.createZipFromPaths(paths)
	if err != nil {
		return collectionDelivery{}, err
	}
	defer os.Remove(zipPath)

	delivery := collectionDelivery{Sent: primaryCount, Missing: missing, NotOffered: session.NotOffered}
	cacheKey := b.bundleZipCacheKey(mediaTypeAlbum, albumID, settings)
	if err := b.sendBundleZip(session.downloadContext(), chatID, replyToID, status, zipPath, displayName, cacheKey, delivery); err != nil {
		sanitized := sanitizeTelegramError(err, b.token)
		fmt.Printf("send artist LP ZIP error (album:%s): %s\n", albumID, sanitized)
		appendRuntimeErrorLogf("send artist LP ZIP error (album:%s): %s", albumID, sanitized)
		if zipSendFailureNeedsFallback(err) {
			b.rememberOversizedZip(session.downloadContext(), mediaTypeAlbum, albumID, storefront, settings, zipPath)
			if status != nil {
				status.UpdateSync("ZIP exceeds Telegram limit or upload stalled, fallback to one-by-one transfer.", 0, 0)
			}
			sent := b.sendPreparedDownloadPaths(session, chatID, replyToID, status, settings, paths, primaryCount)
			return collectionDelivery{Sent: sent, Missing: missing + primaryCount - sent, NotOffered: session.NotOffered}, nil
		}
		return collectionDelivery{}, err
	}
	return delivery, nil
}

func (b *TelegramBot) runArtistLPAlbumTransferWithContext(ctx context.Context, chatID int64, replyToID int, forceRefresh bool, settings ChatDownloadSettings, transferMode string, albumID string, storefront string, status *DownloadStatus, statusLabelPrefix string, progress func(phase string, done, total int64)) (collectionDelivery, error) {
	request := &downloadRequest{mediaType: mediaTypeAlbum, mediaID: albumID, storefront: storefront, settings: settings, forceRefresh: forceRefresh}
	transferMode, release, err := b.lockDelivery(ctx, request, transferMode, func() {
		progress("Waiting for another task", 0, 0)
	})
	if err != nil {
		return collectionDelivery{}, err
	}
	defer release()
	switch transferMode {
	case transferModeZip:
		return b.runArtistLPAlbumZipTransferWithContext(ctx, chatID, replyToID, forceRefresh, settings, albumID, storefront, status, progress)
	default:
		handled, delivery, err := b.runCollectionOneByOneSequentialWithContext(ctx, chatID, replyToID, forceRefresh, settings, mediaTypeAlbum, albumID, storefront, status, statusLabelPrefix, progress)
		if !handled {
			return delivery, fmt.Errorf("album one-by-one handler unavailable")
		}
		return delivery, err
	}
}

func (b *TelegramBot) downloadArtistLPAlbumsCollectionWithContext(ctx context.Context, chatID int64, replyToID int, forceRefresh bool, settings ChatDownloadSettings, artistID string, storefront string, transferMode string, status *DownloadStatus) (albumCollectionDownloadResult, error) {
	result := albumCollectionDownloadResult{}
	if storefront == "" {
		storefront = Config.Storefront
	}
	albums, err := b.fetchArtistLPAlbums(storefront, artistID)
	if err != nil {
		return result, err
	}
	result.Total = len(albums)
	if len(albums) == 0 {
		return result, errNoFilesDownloaded
	}

	for idx, album := range albums {
		if err := ctx.Err(); err != nil {
			return result, err
		}
		albumID := strings.TrimSpace(album.ID)
		if albumID == "" {
			result.Failed++
			continue
		}
		albumProgressLabel := formatArtistLPAlbumProgress(idx, len(albums), album)
		if status != nil {
			status.UpdateSync(albumProgressLabel, int64(idx), int64(len(albums)))
		}
		albumProgress := func(phase string, done, total int64) {
			if status == nil {
				return
			}
			phase = strings.TrimSpace(phase)
			if phase == "" {
				phase = "Working"
			}
			status.Update(albumProgressLabel+" · "+phase, done, total)
		}
		delivery, albumErr := b.runArtistLPAlbumTransferWithContext(ctx, chatID, replyToID, forceRefresh, settings, transferMode, albumID, storefront, status, albumProgressLabel, albumProgress)
		if albumErr != nil {
			if isContextCancellationError(albumErr) {
				return result, albumErr
			}
			result.addFailure(firstNonEmpty(strings.TrimSpace(album.Name), albumID), albumErr)
			sanitized := sanitizeTelegramError(albumErr, b.token)
			fmt.Printf("artist LP album failed artist=%s album=%s transfer=%s: %s\n", artistID, albumID, transferMode, sanitized)
			appendRuntimeErrorLogf("artist LP album failed artist=%s album=%s transfer=%s: %s", artistID, albumID, transferMode, sanitized)
			if status != nil {
				status.UpdateSync(fmt.Sprintf("%s failed: %s", albumProgressLabel, sanitized), int64(idx+1), int64(len(albums)))
			}
			continue
		}
		if delivery.sentAny() {
			result.addAlbum(firstNonEmpty(strings.TrimSpace(album.Name), albumID), delivery)
		} else {
			result.Failed++
			if status != nil {
				status.UpdateSync(albumProgressLabel+" (no upload success)", int64(idx+1), int64(len(albums)))
			}
			continue
		}
		if status != nil {
			status.UpdateSync(albumProgressLabel, int64(idx+1), int64(len(albums)))
		}
	}
	return result, nil
}

func (b *TelegramBot) downloadCuratorAlbumsCollectionWithContext(ctx context.Context, chatID int64, replyToID int, forceRefresh bool, settings ChatDownloadSettings, curatorID string, storefront string, transferMode string, status *DownloadStatus) (albumCollectionDownloadResult, error) {
	result := albumCollectionDownloadResult{}
	if storefront == "" {
		storefront = Config.Storefront
	}
	albums, err := b.fetchCuratorAlbums(storefront, curatorID)
	if err != nil {
		return result, err
	}
	result.Total = len(albums)
	if len(albums) == 0 {
		return result, errNoFilesDownloaded
	}

	for idx, album := range albums {
		if err := ctx.Err(); err != nil {
			return result, err
		}
		albumID := strings.TrimSpace(album.ID)
		if albumID == "" {
			result.Failed++
			continue
		}
		albumProgressLabel := formatCuratorAlbumProgress(idx, len(albums), album)
		if status != nil {
			status.UpdateSync(albumProgressLabel, int64(idx), int64(len(albums)))
		}
		albumProgress := func(phase string, done, total int64) {
			if status == nil {
				return
			}
			phase = strings.TrimSpace(phase)
			if phase == "" {
				phase = "Working"
			}
			status.Update(albumProgressLabel+" · "+phase, done, total)
		}
		delivery, albumErr := b.runArtistLPAlbumTransferWithContext(ctx, chatID, replyToID, forceRefresh, settings, transferMode, albumID, storefront, status, albumProgressLabel, albumProgress)
		if albumErr != nil {
			if isContextCancellationError(albumErr) {
				return result, albumErr
			}
			result.addFailure(firstNonEmpty(strings.TrimSpace(album.Name), albumID), albumErr)
			sanitized := sanitizeTelegramError(albumErr, b.token)
			fmt.Printf("curator album failed curator=%s album=%s transfer=%s: %s\n", curatorID, albumID, transferMode, sanitized)
			appendRuntimeErrorLogf("curator album failed curator=%s album=%s transfer=%s: %s", curatorID, albumID, transferMode, sanitized)
			if status != nil {
				status.UpdateSync(fmt.Sprintf("%s failed: %s", albumProgressLabel, sanitized), int64(idx+1), int64(len(albums)))
			}
			continue
		}
		if delivery.sentAny() {
			result.addAlbum(firstNonEmpty(strings.TrimSpace(album.Name), albumID), delivery)
		} else {
			result.Failed++
			if status != nil {
				status.UpdateSync(albumProgressLabel+" (no upload success)", int64(idx+1), int64(len(albums)))
			}
			continue
		}
		if status != nil {
			status.UpdateSync(albumProgressLabel, int64(idx+1), int64(len(albums)))
		}
	}
	return result, nil
}
