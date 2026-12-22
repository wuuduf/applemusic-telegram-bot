package app

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/wuuduf/applemusic-telegram-bot/utils/ampapi"
	"github.com/wuuduf/applemusic-telegram-bot/utils/task"
)

func cloneCachedAudioMap(items map[string]CachedAudio) map[string]CachedAudio {
	if len(items) == 0 {
		return nil
	}
	cloned := make(map[string]CachedAudio, len(items))
	for key, entry := range items {
		entry.GenreNames = append([]string(nil), entry.GenreNames...)
		cloned[key] = entry
	}
	return cloned
}

func cloneCachedDocumentMap(items map[string]CachedDocument) map[string]CachedDocument {
	if len(items) == 0 {
		return nil
	}
	cloned := make(map[string]CachedDocument, len(items))
	for key, entry := range items {
		cloned[key] = entry
	}
	return cloned
}

func cloneCachedVideoMap(items map[string]CachedVideo) map[string]CachedVideo {
	if len(items) == 0 {
		return nil
	}
	cloned := make(map[string]CachedVideo, len(items))
	for key, entry := range items {
		cloned[key] = entry
	}
	return cloned
}

const (
	oversizedZipSuffix = "|oversized"
	// zipNoteTTL limits how long a ZIP is taken to be oversized, or tracks
	// missing from it are taken to be unavailable, before trying again.
	zipNoteTTL = 7 * 24 * time.Hour
)

const (
	telegramCacheDirPerm  = 0o700
	telegramCacheFilePerm = 0o600
)

func cacheProfileKey(settings ChatDownloadSettings) string {
	normalized := normalizeChatSettings(settings)
	return fmt.Sprintf("%s|aac:%s|mv:%s|lyr:%s|emb:%t-%t|auto:%t-%t-%t",
		normalized.Format,
		normalized.AACType,
		normalized.MVAudioType,
		normalized.LyricsFormat,
		normalized.EmbedLyrics,
		normalized.EmbedCover,
		normalized.AutoLyrics,
		normalized.AutoCover,
		normalized.AutoAnimated,
	)
}

func (b *TelegramBot) cacheKey(trackID, format string, compressed bool) string {
	normalized := normalizeTelegramFormat(format)
	if normalized == "" {
		normalized = defaultTelegramFormat
	}
	return fmt.Sprintf("%s|%s|%t", trackID, normalized, compressed)
}

// audioCacheKey is where entry is stored. AAC entries carry their type in the
// key; those of older versions do not know it and keep the plain key.
func (b *TelegramBot) audioCacheKey(trackID string, entry CachedAudio) string {
	key := b.cacheKey(trackID, entry.Format, entry.Compressed)
	if aacType := normalizeTelegramAACType(entry.AACType); aacType != "" && normalizeTelegramFormat(entry.Format) == telegramFormatAac {
		key += "|" + aacType
	}
	if entry.NoLyrics {
		key += "|nolyrics"
	}
	if entry.NoCover {
		key += "|nocover"
	}
	if entry.RequestedFor != "" {
		key += "|for:" + entry.RequestedFor
	}
	return key
}

// standard reports an entry any request may get: lyrics and cover embedded,
// in the format it is stored under.
func (entry CachedAudio) standard() bool {
	return !entry.NoLyrics && !entry.NoCover && entry.RequestedFor == ""
}

func (b *TelegramBot) bundleZipCacheKey(mediaType, mediaID string, settings ChatDownloadSettings) string {
	if normalizeTelegramFormat(settings.Format) != telegramFormatAac {
		settings.AACType = "" // no influence on the files
	}
	return fmt.Sprintf("%s:%s|%s|zip", mediaType, mediaID, cacheProfileKey(settings))
}

// wantedAudio describes the file that a request with settings asks for.
func wantedAudio(settings ChatDownloadSettings) CachedAudio {
	normalized := normalizeChatSettings(settings)
	return CachedAudio{
		Format:   normalized.Format,
		AACType:  normalized.AACType,
		NoLyrics: !normalized.EmbedLyrics,
		NoCover:  !normalized.EmbedCover,
	}
}

// songDocumentCacheKey is where a song is stored that Telegram only took as a
// document. It is named after the request, not after the file that came out.
func (b *TelegramBot) songDocumentCacheKey(trackID string, settings ChatDownloadSettings) string {
	return mediaTypeSong + ":" + b.audioCacheKey(trackID, wantedAudio(settings)) + "|document"
}

func chatCacheKeySuffix(chatID int64) string { return fmt.Sprintf("|chat:%d", chatID) }

// deliveryKey names the file a song or music video request ends in. Tasks
// that produce the same file wait for each other.
func (b *TelegramBot) deliveryKey(mediaType, mediaID string, settings ChatDownloadSettings, mvVariantKey string) string {
	if mediaID == "" {
		return ""
	}
	if mediaType == mediaTypeMusicVideo {
		return b.mvCacheKey(mediaID, settings, mvVariantKey, "video")
	}
	return b.songDocumentCacheKey(mediaID, settings)
}

// zipContent describes what decides the size of a ZIP besides its cache key:
// the quality limits, and the tracks of a playlist, which can change. It is
// empty when that cannot be told, as for stations, which play something else
// every time.
func (b *TelegramBot) zipContent(ctx context.Context, mediaType, mediaID, storefront string) string {
	content := fmt.Sprintf("%d-%d-%d", Config.AlacMax, Config.AtmosMax, Config.MVMax)
	switch mediaType {
	case mediaTypeStation:
		return ""
	case mediaTypePlaylist:
		playlist := task.NewPlaylist(firstNonEmpty(storefront, Config.Storefront), mediaID)
		playlist.Context = ctx
		if err := playlist.GetResp(b.currentAppleToken(), Config.Language); err != nil {
			logWarnf("tracks of playlist %s not loaded: %v", mediaID, err)
			return ""
		}
		hash := sha256.New()
		for _, track := range playlist.Tracks {
			fmt.Fprintln(hash, track.ID)
		}
		content += fmt.Sprintf("|%x", hash.Sum(nil)[:8])
	}
	return content
}

// rememberOversizedZip notes that a ZIP does not fit into a Telegram message,
// so that the next request does not download everything to find out.
func (b *TelegramBot) rememberOversizedZip(ctx context.Context, mediaType, mediaID, storefront string, settings ChatDownloadSettings, zipPath string) {
	info, err := os.Stat(zipPath)
	if err != nil || info.Size() <= b.maxFileBytes {
		return
	}
	content := b.zipContent(ctx, mediaType, mediaID, storefront)
	if content == "" {
		return
	}
	key := b.bundleZipCacheKey(mediaType, mediaID, settings) + oversizedZipSuffix
	b.cacheMu.Lock()
	defer b.cacheMu.Unlock()
	if b.docCache == nil {
		b.docCache = make(map[string]CachedDocument)
	}
	b.docCache[key] = CachedDocument{FileSize: info.Size(), Content: content, UpdatedAt: time.Now()}
	b.markCacheDirtyLocked(cacheKindDocument, key)
	b.requestCacheSave()
}

func (b *TelegramBot) zipKnownOversized(ctx context.Context, mediaType, mediaID, storefront string, settings ChatDownloadSettings) bool {
	entry, ok := b.getCachedDocument(b.bundleZipCacheKey(mediaType, mediaID, settings) + oversizedZipSuffix)
	return ok && entry.FileSize > b.maxFileBytes && time.Since(entry.UpdatedAt) < zipNoteTTL &&
		entry.Content != "" && entry.Content == b.zipContent(ctx, mediaType, mediaID, storefront)
}

func (b *TelegramBot) mvCacheKey(mvID string, settings ChatDownloadSettings, variantKey string, mode string) string {
	selector := strings.TrimSpace(variantKey)
	if selector == "" {
		selector = "auto"
	}
	// The settings for songs do not change a video. The rest of the profile
	// keeps its default values, so entries of older versions are still found.
	profile := cacheProfileKey(ChatDownloadSettings{MVAudioType: settings.MVAudioType})
	return fmt.Sprintf("%s:%s|vk:%s|%s|%s", mediaTypeMusicVideo, mvID, selector, profile, mode)
}

func (b *TelegramBot) loadCache() {
	b.cacheMu.Lock()
	defer b.cacheMu.Unlock()
	b.cache = make(map[string]CachedAudio)
	b.docCache = make(map[string]CachedDocument)
	b.videoCache = make(map[string]CachedVideo)
	if b.store != nil {
		audio, docs, videos, err := b.store.loadCache()
		if err != nil {
			logErrorf("telegram cache load failed (%s): %v", b.store.path, err)
		}
		b.cache, b.docCache, b.videoCache = audio, docs, videos
		b.pruneExpiredCacheOnLoadLocked()
		return
	}
	target := strings.TrimSpace(b.cacheFile)
	if target == "" {
		return
	}
	audio, docs, videos, rewrite, ok := b.readLegacyCacheFile(target)
	if !ok {
		return
	}
	b.cache, b.docCache, b.videoCache = audio, docs, videos
	if b.pruneExpiredCacheOnLoadLocked() == 0 && rewrite {
		b.saveCacheLocked()
	}
}

// telegramCacheMaxAge is how long an unused file_id cache entry is kept;
// zero keeps entries forever (the default).
func telegramCacheMaxAge() time.Duration {
	days := Config.TelegramCacheMaxAgeDays
	if days <= 0 {
		return 0
	}
	return time.Duration(days) * 24 * time.Hour
}

// pruneExpiredCacheOnLoadLocked applies telegram-cache-max-age-days and
// persists the result. Caller holds cacheMu.
func (b *TelegramBot) pruneExpiredCacheOnLoadLocked() int {
	removed := b.pruneExpiredCacheLocked(telegramCacheMaxAge(), time.Now())
	if removed > 0 {
		logInfof("telegram cache: dropped %d entries older than %d days", removed, Config.TelegramCacheMaxAgeDays)
		b.saveCacheLocked()
	}
	return removed
}

// pruneExpiredCacheLocked removes entries last written more than maxAge ago.
// Entries without a timestamp (written by old versions) are kept. Caller
// holds cacheMu.
func (b *TelegramBot) pruneExpiredCacheLocked(maxAge time.Duration, now time.Time) int {
	if maxAge <= 0 {
		return 0
	}
	cutoff := now.Add(-maxAge)
	expired := func(stamps ...time.Time) bool {
		var latest time.Time
		for _, stamp := range stamps {
			if stamp.After(latest) {
				latest = stamp
			}
		}
		return !latest.IsZero() && latest.Before(cutoff)
	}
	removed := 0
	for key, entry := range b.cache {
		if expired(entry.UpdatedAt, entry.CreatedAt) {
			delete(b.cache, key)
			b.markCacheDirtyLocked(cacheKindAudio, key)
			removed++
		}
	}
	for key, entry := range b.docCache {
		if expired(entry.UpdatedAt) {
			delete(b.docCache, key)
			b.markCacheDirtyLocked(cacheKindDocument, key)
			removed++
		}
	}
	for key, entry := range b.videoCache {
		if expired(entry.UpdatedAt) {
			delete(b.videoCache, key)
			b.markCacheDirtyLocked(cacheKindVideo, key)
			removed++
		}
	}
	return removed
}

// readLegacyCacheFile parses a JSON cache file, upgrading older layouts. It
// reports whether the content was upgraded and should be written back.
func (b *TelegramBot) readLegacyCacheFile(target string) (map[string]CachedAudio, map[string]CachedDocument, map[string]CachedVideo, bool, bool) {
	audio := make(map[string]CachedAudio)
	docs := make(map[string]CachedDocument)
	videos := make(map[string]CachedVideo)
	target = filepath.Clean(target)
	if err := ensureNonSymlinkRegularFile(target); err != nil {
		return audio, docs, videos, false, false
	}
	data, err := os.ReadFile(target)
	if err != nil {
		return audio, docs, videos, false, false
	}
	var payload telegramCacheFile
	if err := json.Unmarshal(data, &payload); err != nil {
		return audio, docs, videos, false, false
	}
	if payload.Documents != nil {
		docs = payload.Documents
	}
	if payload.Videos != nil {
		videos = payload.Videos
	}
	if payload.Items == nil {
		return audio, docs, videos, payload.Version > 0 && payload.Version < 4, true
	}
	if payload.Version < 2 {
		migrated := make(map[string]CachedAudio)
		for key, entry := range payload.Items {
			parts := strings.Split(key, "|")
			if len(parts) == 2 {
				trackID := parts[0]
				compressed, err := strconv.ParseBool(parts[1])
				if err != nil {
					continue
				}
				entry.Compressed = compressed
				if entry.Format == "" {
					entry.Format = defaultTelegramFormat
				}
				migrated[b.cacheKey(trackID, entry.Format, entry.Compressed)] = entry
				continue
			}
			if len(parts) >= 3 {
				trackID := parts[0]
				format := normalizeTelegramFormat(parts[1])
				compressed, err := strconv.ParseBool(parts[2])
				if err != nil {
					continue
				}
				if format == "" {
					format = defaultTelegramFormat
				}
				entry.Compressed = compressed
				if entry.Format == "" {
					entry.Format = format
				}
				migrated[b.cacheKey(trackID, format, entry.Compressed)] = entry
			}
		}
		return migrated, docs, videos, true, true
	}
	audio = payload.Items
	for key, entry := range audio {
		if entry.Format == "" {
			parts := strings.Split(key, "|")
			if len(parts) >= 2 {
				entry.Format = normalizeTelegramFormat(parts[1])
			}
			if entry.Format == "" {
				entry.Format = defaultTelegramFormat
			}
			audio[key] = entry
		}
	}
	return audio, docs, videos, payload.Version < 4, true
}

// saveCacheLocked writes the cache synchronously. The caller must hold
// cacheMu; prefer saveCacheNow on hot paths so readers are not blocked by
// marshalling and disk I/O.
func (b *TelegramBot) saveCacheLocked() {
	if b.store != nil {
		changes := b.takeCacheChangesLocked()
		b.cacheWriteMu.Lock()
		err := b.store.applyCacheChanges(changes)
		b.cacheWriteMu.Unlock()
		if err != nil {
			b.restoreCacheChangesLocked(changes)
			b.logCacheStoreError(err)
		}
		return
	}
	if strings.TrimSpace(b.cacheFile) == "" {
		return
	}
	payload, seq := b.snapshotCacheLocked()
	b.writeCacheSnapshot(payload, seq)
}

// markCacheDirtyLocked records that an entry changed. Caller holds cacheMu.
func (b *TelegramBot) markCacheDirtyLocked(kind, key string) {
	if b.store == nil {
		return
	}
	if b.cacheDirty == nil {
		b.cacheDirty = make(map[cacheEntryRef]struct{})
	}
	b.cacheDirty[cacheEntryRef{kind: kind, key: key}] = struct{}{}
}

// takeCacheChangesLocked drains the dirty set into writes carrying each
// entry's current value (nil when it was deleted). Caller holds cacheMu.
func (b *TelegramBot) takeCacheChangesLocked() []cacheChange {
	if len(b.cacheDirty) == 0 {
		return nil
	}
	changes := make([]cacheChange, 0, len(b.cacheDirty))
	for ref := range b.cacheDirty {
		change := cacheChange{ref: ref}
		switch ref.kind {
		case cacheKindAudio:
			if entry, ok := b.cache[ref.key]; ok {
				entry.GenreNames = append([]string(nil), entry.GenreNames...)
				change.value = entry
			}
		case cacheKindDocument:
			if entry, ok := b.docCache[ref.key]; ok {
				change.value = entry
			}
		case cacheKindVideo:
			if entry, ok := b.videoCache[ref.key]; ok {
				change.value = entry
			}
		}
		changes = append(changes, change)
	}
	b.cacheDirty = nil
	return changes
}

// restoreCacheChangesLocked re-marks entries whose write failed so the next
// flush retries them. Caller holds cacheMu.
func (b *TelegramBot) restoreCacheChangesLocked(changes []cacheChange) {
	for _, change := range changes {
		b.markCacheDirtyLocked(change.ref.kind, change.ref.key)
	}
}

func (b *TelegramBot) logCacheStoreError(err error) {
	logErrorf("telegram cache save failed (%s, sqlite): %v", b.store.path, err)
}

// snapshotCacheLocked copies the cache for persistence. Caller holds cacheMu.
func (b *TelegramBot) snapshotCacheLocked() (telegramCacheFile, uint64) {
	b.cacheSnapSeq++
	return telegramCacheFile{
		Version:   4,
		Items:     cloneCachedAudioMap(b.cache),
		Documents: cloneCachedDocumentMap(b.docCache),
		Videos:    cloneCachedVideoMap(b.videoCache),
	}, b.cacheSnapSeq
}

// writeCacheSnapshot persists a snapshot unless a newer one was already
// written. Lock order: cacheMu (optional) before cacheWriteMu.
func (b *TelegramBot) writeCacheSnapshot(payload telegramCacheFile, seq uint64) {
	b.cacheWriteMu.Lock()
	defer b.cacheWriteMu.Unlock()
	if seq <= b.cacheWrittenSeq {
		return
	}
	target := filepath.Clean(strings.TrimSpace(b.cacheFile))
	data, err := json.Marshal(payload)
	if err != nil {
		logErrorf("telegram cache save failed (%s, marshal): %v", target, err)
		return
	}
	if err := atomicWriteTelegramCacheFile(target, data); err != nil {
		logErrorf("telegram cache save failed (%s, atomic write): %v", target, err)
		return
	}
	b.cacheWrittenSeq = seq
}

func (b *TelegramBot) saveCacheNow() {
	if b == nil {
		return
	}
	if b.store != nil {
		b.cacheMu.Lock()
		changes := b.takeCacheChangesLocked()
		b.cacheMu.Unlock()
		b.cacheWriteMu.Lock()
		err := b.store.applyCacheChanges(changes)
		b.cacheWriteMu.Unlock()
		if err != nil {
			b.cacheMu.Lock()
			b.restoreCacheChangesLocked(changes)
			b.cacheMu.Unlock()
			b.logCacheStoreError(err)
		}
		return
	}
	if strings.TrimSpace(b.cacheFile) == "" {
		return
	}
	b.cacheMu.Lock()
	payload, seq := b.snapshotCacheLocked()
	b.cacheMu.Unlock()
	b.writeCacheSnapshot(payload, seq)
}

func (b *TelegramBot) startCacheSaver() {
	if b == nil || strings.TrimSpace(b.cacheFile) == "" {
		return
	}
	if b.cacheSave != nil {
		return
	}
	saveCh := make(chan struct{}, 1)
	stopCh := make(chan struct{})
	b.cacheSave = saveCh
	b.cacheStop = stopCh
	b.cacheWG.Add(1)
	go func() {
		defer b.cacheWG.Done()
		runWithRecovery("telegram cache saver", nil, func() {
			var (
				timer  *time.Timer
				timerC <-chan time.Time
				dirty  bool
			)
			stopTimer := func() {
				if timer == nil {
					return
				}
				if !timer.Stop() {
					select {
					case <-timer.C:
					default:
					}
				}
				timer = nil
				timerC = nil
			}
			resetTimer := func() {
				if timer == nil {
					timer = time.NewTimer(defaultTelegramCacheSaveDebounce)
				} else {
					if !timer.Stop() {
						select {
						case <-timer.C:
						default:
						}
					}
					timer.Reset(defaultTelegramCacheSaveDebounce)
				}
				timerC = timer.C
			}
			flush := func() {
				if !dirty {
					return
				}
				b.saveCacheNow()
				dirty = false
			}
			defer stopTimer()
			for {
				select {
				case <-saveCh:
					dirty = true
					resetTimer()
				case <-timerC:
					flush()
					stopTimer()
				case <-stopCh:
					for {
						select {
						case <-saveCh:
							dirty = true
						default:
							flush()
							return
						}
					}
				}
			}
		})
	}()
}

func (b *TelegramBot) stopCacheSaver() {
	if b == nil || b.cacheStop == nil {
		return
	}
	close(b.cacheStop)
	b.cacheWG.Wait()
	b.cacheStop = nil
	b.cacheSave = nil
}

func (b *TelegramBot) requestCacheSave() {
	if b == nil {
		return
	}
	if b.cacheSave == nil {
		b.saveCacheLocked()
		return
	}
	select {
	case b.cacheSave <- struct{}{}:
	default:
	}
}

func ensureNonSymlinkRegularFile(path string) error {
	info, err := os.Lstat(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("refusing symlink path: %s", path)
	}
	if info.IsDir() || !info.Mode().IsRegular() {
		return fmt.Errorf("refusing non-regular cache file: %s", path)
	}
	return nil
}

func ensureCacheDirectory(path string) (string, error) {
	dir := filepath.Clean(filepath.Dir(path))
	if dir == "" {
		return "", fmt.Errorf("invalid cache directory")
	}
	if dir != "." {
		if info, err := os.Lstat(dir); err == nil {
			if info.Mode()&os.ModeSymlink != 0 {
				return "", fmt.Errorf("refusing symlink cache directory: %s", dir)
			}
			if !info.IsDir() {
				return "", fmt.Errorf("cache directory is not a directory: %s", dir)
			}
		} else if os.IsNotExist(err) {
			if err := os.MkdirAll(dir, telegramCacheDirPerm); err != nil {
				return "", err
			}
		} else {
			return "", err
		}
		if err := os.Chmod(dir, telegramCacheDirPerm); err != nil && !os.IsPermission(err) {
			return "", err
		}
	}
	return dir, nil
}

func atomicWriteTelegramCacheFile(target string, data []byte) error {
	if err := ensureNonSymlinkRegularFile(target); err != nil {
		return err
	}
	dir, err := ensureCacheDirectory(target)
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".telegram-cache-*.tmp")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	fail := func(writeErr error) error {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		return writeErr
	}
	if err := tmp.Chmod(telegramCacheFilePerm); err != nil && !os.IsPermission(err) {
		return fail(err)
	}
	if _, err := tmp.Write(data); err != nil {
		return fail(err)
	}
	if err := tmp.Sync(); err != nil {
		return fail(err)
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	if err := ensureNonSymlinkRegularFile(target); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	if err := os.Rename(tmpPath, target); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	if err := os.Chmod(target, telegramCacheFilePerm); err != nil && !os.IsPermission(err) {
		return err
	}
	return nil
}

func (b *TelegramBot) fetchTrackMeta(trackID string) (AudioMeta, error) {
	return b.fetchTrackMetaWithStorefront(trackID, "")
}

func (b *TelegramBot) fetchTrackMetaWithStorefront(trackID string, storefront string) (AudioMeta, error) {
	if trackID == "" {
		return AudioMeta{}, fmt.Errorf("empty track id")
	}
	storefront = normalizeSongCommentStorefront(storefront)
	resp, err := ampapi.GetSongResp(storefront, trackID, b.searchLanguage(), b.currentAppleToken())
	if err != nil || resp == nil {
		if err != nil {
			return AudioMeta{}, err
		}
		return AudioMeta{}, fmt.Errorf("empty song response")
	}
	data, err := firstSongData("main.telegram.fetchTrackMeta", resp)
	if err != nil {
		return AudioMeta{}, err
	}
	return AudioMeta{
		TrackID:        trackID,
		Title:          strings.TrimSpace(data.Attributes.Name),
		Performer:      strings.TrimSpace(data.Attributes.ArtistName),
		DurationMillis: int64(data.Attributes.DurationInMillis),
		AlbumName:      strings.TrimSpace(data.Attributes.AlbumName),
		GenreNames:     compactTelegramGenreNames(data.Attributes.GenreNames),
		Storefront:     storefront,
	}, nil
}

func equalStringSlices(left []string, right []string) bool {
	if len(left) != len(right) {
		return false
	}
	for idx := range left {
		if left[idx] != right[idx] {
			return false
		}
	}
	return true
}

func compactTelegramGenreNames(genres []string) []string {
	cleaned := sanitizeTagList(genres)
	if len(cleaned) == 0 {
		return nil
	}
	filtered := make([]string, 0, len(cleaned))
	for _, genre := range cleaned {
		switch strings.ToLower(strings.TrimSpace(genre)) {
		case "", "music", "音乐":
			continue
		default:
			filtered = append(filtered, genre)
		}
	}
	if len(filtered) == 0 {
		return nil
	}
	return filtered
}

func (b *TelegramBot) enrichAudioMeta(meta AudioMeta) AudioMeta {
	meta = normalizeSongCommentMeta(meta)
	meta.GenreNames = compactTelegramGenreNames(meta.GenreNames)
	if b == nil || strings.TrimSpace(meta.TrackID) == "" {
		return meta
	}
	needsMeta := meta.DurationMillis <= 0 ||
		strings.TrimSpace(meta.Title) == "" ||
		strings.TrimSpace(meta.Performer) == "" ||
		strings.TrimSpace(meta.AlbumName) == "" ||
		len(meta.GenreNames) == 0
	if !needsMeta {
		return meta
	}
	fetched, err := b.fetchTrackMetaWithStorefront(meta.TrackID, meta.Storefront)
	if err != nil {
		return meta
	}
	if meta.DurationMillis <= 0 && fetched.DurationMillis > 0 {
		meta.DurationMillis = fetched.DurationMillis
	}
	if meta.Title == "" && fetched.Title != "" {
		meta.Title = fetched.Title
	}
	if meta.Performer == "" && fetched.Performer != "" {
		meta.Performer = fetched.Performer
	}
	if meta.AlbumName == "" && fetched.AlbumName != "" {
		meta.AlbumName = fetched.AlbumName
	}
	if len(meta.GenreNames) == 0 && len(fetched.GenreNames) > 0 {
		meta.GenreNames = append([]string(nil), fetched.GenreNames...)
	}
	if meta.Storefront == "" && fetched.Storefront != "" {
		meta.Storefront = fetched.Storefront
	}
	meta = normalizeSongCommentMeta(meta)
	meta.GenreNames = compactTelegramGenreNames(meta.GenreNames)
	return meta
}

func (b *TelegramBot) enrichCachedAudio(trackID string, entry CachedAudio) CachedAudio {
	updated := false
	sizeBytes := entry.SizeBytes
	if sizeBytes <= 0 {
		sizeBytes = entry.FileSize
		if sizeBytes > 0 {
			entry.SizeBytes = sizeBytes
			updated = true
		}
	}
	entry.Title = strings.TrimSpace(entry.Title)
	entry.Performer = strings.TrimSpace(entry.Performer)
	entry.AlbumName = strings.TrimSpace(entry.AlbumName)
	entry.GenreNames = compactTelegramGenreNames(entry.GenreNames)
	if strings.TrimSpace(entry.Storefront) != "" {
		entry.Storefront = normalizeSongCommentStorefront(entry.Storefront)
	}
	if trackID != "" {
		meta := b.enrichAudioMeta(AudioMeta{
			TrackID:        trackID,
			Title:          entry.Title,
			Performer:      entry.Performer,
			DurationMillis: entry.DurationMillis,
			AlbumName:      entry.AlbumName,
			GenreNames:     append([]string(nil), entry.GenreNames...),
			Storefront:     entry.Storefront,
		})
		if entry.DurationMillis != meta.DurationMillis && meta.DurationMillis > 0 {
			entry.DurationMillis = meta.DurationMillis
			updated = true
		}
		if entry.Title != meta.Title && meta.Title != "" {
			entry.Title = meta.Title
			updated = true
		}
		if entry.Performer != meta.Performer && meta.Performer != "" {
			entry.Performer = meta.Performer
			updated = true
		}
		if entry.AlbumName != meta.AlbumName && meta.AlbumName != "" {
			entry.AlbumName = meta.AlbumName
			updated = true
		}
		if !equalStringSlices(entry.GenreNames, meta.GenreNames) && len(meta.GenreNames) > 0 {
			entry.GenreNames = append([]string(nil), meta.GenreNames...)
			updated = true
		}
		if entry.Storefront != meta.Storefront && meta.Storefront != "" {
			entry.Storefront = meta.Storefront
			updated = true
		}
	}
	if entry.BitrateKbps <= 0 && sizeBytes > 0 && entry.DurationMillis > 0 {
		entry.BitrateKbps = calcBitrateKbps(sizeBytes, entry.DurationMillis)
		updated = true
	}
	if updated && trackID != "" {
		b.storeCachedAudio(trackID, entry)
	}
	return entry
}

func (b *TelegramBot) storeCachedAudio(trackID string, entry CachedAudio) {
	if trackID == "" || entry.FileID == "" {
		return
	}
	b.cacheMu.Lock()
	defer b.cacheMu.Unlock()
	if b.cache == nil {
		b.cache = make(map[string]CachedAudio)
	}
	entry.Format = normalizeTelegramFormat(entry.Format)
	if entry.Format == "" {
		entry.Format = defaultTelegramFormat
	}
	entry.Title = strings.TrimSpace(entry.Title)
	entry.Performer = strings.TrimSpace(entry.Performer)
	entry.AlbumName = strings.TrimSpace(entry.AlbumName)
	entry.GenreNames = compactTelegramGenreNames(entry.GenreNames)
	entry.Storefront = strings.TrimSpace(strings.ToLower(entry.Storefront))
	cacheKey := b.audioCacheKey(trackID, entry)
	now := time.Now()
	if existing, ok := b.cache[cacheKey]; ok {
		switch {
		case !entry.CreatedAt.IsZero():
		case !existing.CreatedAt.IsZero():
			entry.CreatedAt = existing.CreatedAt
		case !existing.UpdatedAt.IsZero():
			entry.CreatedAt = existing.UpdatedAt
		default:
			entry.CreatedAt = now
		}
	} else if entry.CreatedAt.IsZero() {
		entry.CreatedAt = now
	}
	entry.UpdatedAt = now
	b.cache[cacheKey] = entry
	b.markCacheDirtyLocked(cacheKindAudio, cacheKey)
	b.requestCacheSave()
}

func (b *TelegramBot) deleteCachedAudio(trackID string, entry CachedAudio) {
	if trackID == "" {
		return
	}
	b.cacheMu.Lock()
	defer b.cacheMu.Unlock()
	if b.cache == nil {
		return
	}
	key := b.audioCacheKey(trackID, entry)
	delete(b.cache, key)
	b.markCacheDirtyLocked(cacheKindAudio, key)
	b.requestCacheSave()
}

func (b *TelegramBot) storeCachedDocument(key string, entry CachedDocument) {
	if key == "" || entry.FileID == "" {
		return
	}
	b.cacheMu.Lock()
	defer b.cacheMu.Unlock()
	if b.docCache == nil {
		b.docCache = make(map[string]CachedDocument)
	}
	entry.UpdatedAt = time.Now()
	b.docCache[key] = entry
	b.markCacheDirtyLocked(cacheKindDocument, key)
	b.requestCacheSave()
}

func (b *TelegramBot) getCachedDocument(key string) (CachedDocument, bool) {
	if key == "" {
		return CachedDocument{}, false
	}
	b.cacheMu.Lock()
	defer b.cacheMu.Unlock()
	if b.docCache == nil {
		return CachedDocument{}, false
	}
	entry, ok := b.docCache[key]
	return entry, ok
}

func (b *TelegramBot) deleteCachedDocument(key string) {
	if key == "" {
		return
	}
	b.cacheMu.Lock()
	defer b.cacheMu.Unlock()
	if b.docCache == nil {
		return
	}
	delete(b.docCache, key)
	b.markCacheDirtyLocked(cacheKindDocument, key)
	b.requestCacheSave()
}

func (b *TelegramBot) storeCachedVideo(key string, entry CachedVideo) {
	if key == "" || entry.FileID == "" {
		return
	}
	b.cacheMu.Lock()
	defer b.cacheMu.Unlock()
	if b.videoCache == nil {
		b.videoCache = make(map[string]CachedVideo)
	}
	entry.UpdatedAt = time.Now()
	b.videoCache[key] = entry
	b.markCacheDirtyLocked(cacheKindVideo, key)
	b.requestCacheSave()
}

func (b *TelegramBot) getCachedVideo(key string) (CachedVideo, bool) {
	if key == "" {
		return CachedVideo{}, false
	}
	b.cacheMu.Lock()
	defer b.cacheMu.Unlock()
	if b.videoCache == nil {
		return CachedVideo{}, false
	}
	entry, ok := b.videoCache[key]
	return entry, ok
}

func (b *TelegramBot) deleteCachedVideo(key string) {
	if key == "" {
		return
	}
	b.cacheMu.Lock()
	defer b.cacheMu.Unlock()
	if b.videoCache == nil {
		return
	}
	delete(b.videoCache, key)
	b.markCacheDirtyLocked(cacheKindVideo, key)
	b.requestCacheSave()
}

func deleteCacheEntriesWithPrefix[T any](items map[string]T, prefix string, onDelete func(key string)) int {
	if len(items) == 0 || strings.TrimSpace(prefix) == "" {
		return 0
	}
	removed := 0
	for key := range items {
		if strings.HasPrefix(key, prefix) {
			delete(items, key)
			if onDelete != nil {
				onDelete(key)
			}
			removed++
		}
	}
	return removed
}

func (b *TelegramBot) purgeTargetCaches(target *AppleURLTarget) int {
	if b == nil || target == nil {
		return 0
	}
	mediaType := strings.TrimSpace(target.MediaType)
	mediaID := strings.TrimSpace(target.ID)
	if mediaType == "" || mediaID == "" {
		return 0
	}

	b.cacheMu.Lock()
	defer b.cacheMu.Unlock()

	markAudio := func(key string) { b.markCacheDirtyLocked(cacheKindAudio, key) }
	markDocument := func(key string) { b.markCacheDirtyLocked(cacheKindDocument, key) }
	markVideo := func(key string) { b.markCacheDirtyLocked(cacheKindVideo, key) }
	removed := 0
	switch mediaType {
	case mediaTypeSong:
		removed += deleteCacheEntriesWithPrefix(b.cache, mediaID+"|", markAudio)
		removed += deleteCacheEntriesWithPrefix(b.docCache, mediaTypeSong+":"+mediaID+"|", markDocument)
	case mediaTypeAlbum, mediaTypePlaylist, mediaTypeStation, mediaTypeArtistSongs:
		removed += deleteCacheEntriesWithPrefix(b.docCache, mediaType+":"+mediaID+"|", markDocument)
	case mediaTypeMusicVideo:
		prefix := mediaTypeMusicVideo + ":" + mediaID + "|"
		removed += deleteCacheEntriesWithPrefix(b.docCache, prefix, markDocument)
		removed += deleteCacheEntriesWithPrefix(b.videoCache, prefix, markVideo)
	}
	if removed > 0 {
		b.requestCacheSave()
	}
	return removed
}

// purgeSongDocuments drops the documents of songs that a refresh of their
// album or playlist downloaded again: the ones the Mini App sent and song ZIPs.
// Their audio entries are replaced by the upload.
func (b *TelegramBot) purgeSongDocuments(trackIDs ...string) {
	b.cacheMu.Lock()
	defer b.cacheMu.Unlock()
	removed := 0
	for _, trackID := range trackIDs {
		if trackID == "" {
			continue
		}
		removed += deleteCacheEntriesWithPrefix(b.docCache, mediaTypeSong+":"+trackID+"|", func(key string) { b.markCacheDirtyLocked(cacheKindDocument, key) })
	}
	if removed > 0 {
		b.requestCacheSave()
	}
}

// getCachedAudio finds the best cached file of a track with embedded lyrics
// and cover. An empty format means any; aacType only matters for AAC.
func (b *TelegramBot) getCachedAudio(trackID string, maxBytes int64, format string, aacType string) (CachedAudio, bool) {
	return b.findCachedAudio(trackID, maxBytes, CachedAudio{Format: format, AACType: aacType})
}

// findCachedAudio looks for a file like want: its format, AAC type and
// embedding.
func (b *TelegramBot) findCachedAudio(trackID string, maxBytes int64, want CachedAudio) (CachedAudio, bool) {
	if trackID == "" {
		return CachedAudio{}, false
	}
	b.cacheMu.Lock()
	defer b.cacheMu.Unlock()
	if b.cache == nil {
		return CachedAudio{}, false
	}
	var candidates []CachedAudio
	normalized := normalizeTelegramFormat(want.Format)
	if normalized != "" {
		lookup := func(wanted CachedAudio) {
			for _, compressed := range []bool{false, true} {
				wanted.Compressed = compressed
				if entry, ok := b.cache[b.audioCacheKey(trackID, wanted)]; ok {
					if entry.Format == "" {
						entry.Format = normalized
					}
					candidates = append(candidates, entry)
				}
			}
		}
		want.Format, want.AACType = normalized, normalizeTelegramAACType(want.AACType)
		lookup(want)
		switch {
		case len(candidates) > 0:
		case normalized == telegramFormatAac && want.AACType == configuredAACType():
			// Older versions did not store the type; most of their AAC
			// files were made with the configured default.
			want.AACType = ""
			lookup(want)
		case normalized == telegramFormatAlac:
			// Songs without a lossless version are sent as AAC.
			want.RequestedFor = normalized
			want.Format, want.AACType = telegramFormatAac, defaultTelegramAACType
			lookup(want)
		}
	} else {
		prefix := trackID + "|"
		for key, entry := range b.cache {
			if !strings.HasPrefix(key, prefix) || !entry.standard() {
				continue
			}
			if entry.Format == "" {
				parts := strings.Split(key, "|")
				if len(parts) >= 3 {
					entry.Format = normalizeTelegramFormat(parts[1])
				}
				if entry.Format == "" {
					entry.Format = defaultTelegramFormat
				}
			}
			candidates = append(candidates, entry)
		}
	}
	var best *CachedAudio
	for _, entry := range candidates {
		entrySize := entry.SizeBytes
		if entrySize <= 0 {
			entrySize = entry.FileSize
		}
		if maxBytes > 0 && entrySize > 0 && entrySize > maxBytes {
			continue
		}
		if best == nil {
			copyEntry := entry
			best = &copyEntry
			continue
		}
		if best.Compressed && !entry.Compressed {
			copyEntry := entry
			best = &copyEntry
			continue
		}
		bestSize := best.SizeBytes
		if bestSize <= 0 {
			bestSize = best.FileSize
		}
		if best.Compressed == entry.Compressed && entrySize > bestSize {
			copyEntry := entry
			best = &copyEntry
		}
	}
	if best == nil {
		return CachedAudio{}, false
	}
	return *best, true
}
