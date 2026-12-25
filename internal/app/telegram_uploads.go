package app

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptrace"
	"net/textproto"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

var ffmpegDurationRe = regexp.MustCompile(`Duration:\s+(\d+):(\d+):(\d+(?:\.\d+)?)`)

const (
	downloadStatusErrorLogInterval = 30 * time.Second
	downloadStatusMinEditInterval  = 30 * time.Second
)

// Wording of failed sends. Tests and the retry/fallback paths match on it.
var (
	sendMessageErrorText = telegramErrorText(
		func(e *telegramAPIError) string {
			return telegramAPIHTTPErrorText("telegram sendMessage", e.Status, e.Body)
		},
		telegramErrorWithParameters("telegram sendMessage"),
	)
	sendDocumentErrorText = telegramErrorText(
		telegramFailedBody("telegram sendDocument"),
		telegramErrorDescription("telegram sendDocument"),
	)
	sendVideoErrorText = telegramErrorText(
		telegramFailedBody("telegram sendVideo"),
		telegramErrorDescription("telegram sendVideo"),
	)
	sendAudioErrorText = telegramErrorText(
		telegramFailedBody("telegram sendAudio"),
		telegramErrorWithParameters("telegram sendAudio"),
	)
	// A streamed upload that fails without a body reports the HTTP status.
	sendAudioUploadErrorText = telegramErrorText(
		func(e *telegramAPIError) string {
			if e.Body == "" {
				return "telegram sendAudio failed: " + e.Status
			}
			return "telegram sendAudio failed: " + e.Body
		},
		telegramErrorWithParameters("telegram sendAudio"),
	)
)

func combineStreamingRequestError(reqErr error, writeErr error) error {
	if reqErr == nil {
		return writeErr
	}
	if writeErr == nil || isPipeClosedError(writeErr) {
		return reqErr
	}
	return fmt.Errorf("%v (body-writer error: %v)", reqErr, writeErr)
}

func closeHTTPIdleConnections(client *http.Client) {
	if client == nil {
		return
	}
	if tr, ok := client.Transport.(*http.Transport); ok && tr != nil {
		tr.CloseIdleConnections()
	}
}

// newUploadWatchdog returns a context that is canceled when no progress is
// reported for timeout. stop ends the watching only (the request may still be
// reading its response); release also cancels the context and must be called
// once the request is completely finished so the context is not left
// registered on its long-lived parent.
func newUploadWatchdog(parent context.Context, timeout time.Duration) (ctx context.Context, touch func(), stop func(), stalledFn func() bool, release func()) {
	if parent == nil {
		parent = context.Background()
	}
	ctx, cancel := context.WithCancel(parent)
	release = func() {
		stop()
		cancel()
	}
	var mu sync.Mutex
	lastProgress := time.Now()
	stalled := atomic.Bool{}
	doneCh := make(chan struct{})
	var doneOnce sync.Once

	touch = func() {
		mu.Lock()
		lastProgress = time.Now()
		mu.Unlock()
	}
	stop = func() {
		doneOnce.Do(func() {
			close(doneCh)
		})
	}

	go func() {
		runWithRecovery("telegram upload watchdog", nil, func() {
			ticker := time.NewTicker(uploadWatchdogInterval)
			defer ticker.Stop()
			for {
				select {
				case <-doneCh:
					return
				case <-ctx.Done():
					return
				case <-ticker.C:
					mu.Lock()
					idle := time.Since(lastProgress)
					mu.Unlock()
					if idle > timeout {
						stalled.Store(true)
						cancel()
						return
					}
				}
			}
		})
	}()

	return ctx, touch, stop, stalled.Load, release
}

func copyWithUploadProgress(dst io.Writer, src io.Reader, total int64, status *DownloadStatus, phase string, onProgress func()) (int64, error) {
	_ = status
	_ = phase
	buf := make([]byte, uploadProgressBufferSize)
	var written int64
	for {
		nr, er := src.Read(buf)
		if nr > 0 {
			nw, ew := dst.Write(buf[:nr])
			if nw > 0 {
				written += int64(nw)
				if onProgress != nil {
					onProgress()
				}
			}
			if ew != nil {
				return written, ew
			}
			if nw != nr {
				return written, io.ErrShortWrite
			}
		}
		if er == io.EOF {
			return written, nil
		}
		if er != nil {
			return written, er
		}
	}
}

type multipartField struct {
	name  string
	value string
}

type uploadProgressReader struct {
	reader     io.Reader
	onProgress func()
}

func (r *uploadProgressReader) Read(p []byte) (int, error) {
	if r == nil || r.reader == nil {
		return 0, io.EOF
	}
	n, err := r.reader.Read(p)
	if n > 0 && r.onProgress != nil {
		r.onProgress()
	}
	return n, err
}

func buildMultipartSingleFileEnvelope(fields []multipartField, fileField string, fileName string) (contentType string, prefix []byte, suffix []byte, err error) {
	var envelope bytes.Buffer
	writer := multipart.NewWriter(&envelope)
	for _, field := range fields {
		if strings.TrimSpace(field.name) == "" {
			continue
		}
		if err := writer.WriteField(field.name, field.value); err != nil {
			return "", nil, nil, err
		}
	}
	if fileField == "voice" {
		_, err = writer.CreatePart(textproto.MIMEHeader{
			"Content-Disposition": {multipart.FileContentDisposition(fileField, fileName)},
			"Content-Type":        {"audio/mp4"},
		})
	} else {
		_, err = writer.CreateFormFile(fileField, fileName)
	}
	if err != nil {
		return "", nil, nil, err
	}
	prefixLen := envelope.Len()
	if err := writer.Close(); err != nil {
		return "", nil, nil, err
	}
	raw := envelope.Bytes()
	prefix = append(prefix, raw[:prefixLen]...)
	suffix = append(suffix, raw[prefixLen:]...)
	return writer.FormDataContentType(), prefix, suffix, nil
}

func annotateFilePartsInvalidError(err error, fileSize int64, maxFileBytes int64) error {
	if err == nil {
		return nil
	}
	if !strings.Contains(strings.ToLower(err.Error()), "file_parts_invalid") {
		return err
	}
	sizeMB := float64(fileSize) / 1024 / 1024
	limitMB := float64(maxFileBytes) / 1024 / 1024
	return fmt.Errorf("%w (file_size=%.2fMB, telegram_max_file=%.0fMB; FILE_PARTS_INVALID usually indicates empty file, file too large for current Bot API mode, or bot-api upload part failure)", err, sizeMB, limitMB)
}

func sleepWithContext(ctx context.Context, duration time.Duration) error {
	if duration <= 0 {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	timer := time.NewTimer(duration)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func (b *TelegramBot) sendWithRetry(ctx context.Context, status *DownloadStatus, label string, maxAttempts int, fn func() error) error {
	if maxAttempts <= 0 {
		maxAttempts = 1
	}
	if ctx == nil {
		ctx = b.operationContext()
	}
	label = strings.TrimSpace(label)
	if label == "" {
		label = "Telegram send"
	}
	var lastErr error
	for attempt := 1; attempt <= maxAttempts; attempt++ {
		if err := ctx.Err(); err != nil {
			logWarnf("%s canceled before attempt %d/%d: %v", label, attempt, maxAttempts, err)
			return err
		}
		lastErr = fn()
		if lastErr == nil {
			if attempt > 1 {
				logInfof("%s succeeded on retry %d/%d", label, attempt, maxAttempts)
			}
			return nil
		}
		retryAfter, hasRetryAfter := parseTelegramRetryAfter(lastErr)
		if hasRetryAfter {
			b.applyTelegramRetryAfter(retryAfter)
			logWarnf("%s attempt %d/%d hit retry_after=%s: %v", label, attempt, maxAttempts, retryAfter.Round(time.Second), lastErr)
		} else {
			logWarnf("%s attempt %d/%d failed: %v", label, attempt, maxAttempts, lastErr)
		}
		if attempt == maxAttempts || (!isRetryableUploadError(lastErr) && !hasRetryAfter) {
			b.noteTelegramRateLimit(lastErr)
			logWarnf("%s giving up after attempt %d/%d: %v", label, attempt, maxAttempts, lastErr)
			return lastErr
		}
		if status != nil {
			var phase string
			if hasRetryAfter {
				phase = fmt.Sprintf("%s rate limited, retry after %ds (%d/%d)", label, int(retryAfter.Seconds()), attempt+1, maxAttempts)
			} else {
				phase = fmt.Sprintf("%s interrupted, retrying (%d/%d)", label, attempt+1, maxAttempts)
			}
			status.Update(phase, 0, 0)
		}
		closeHTTPIdleConnections(b.client)
		closeHTTPIdleConnections(b.pollClient)
		if hasRetryAfter {
			logInfof("%s waiting %s before retry %d/%d", label, retryAfter.Round(time.Second), attempt+1, maxAttempts)
			if err := sleepWithContext(ctx, retryAfter); err != nil {
				logWarnf("%s retry wait canceled: %v", label, err)
				return err
			}
		} else {
			wait := time.Duration(attempt) * time.Second
			logInfof("%s waiting %s before retry %d/%d", label, wait, attempt+1, maxAttempts)
			if err := sleepWithContext(ctx, wait); err != nil {
				logWarnf("%s retry wait canceled: %v", label, err)
				return err
			}
		}
	}
	return lastErr
}

func (b *TelegramBot) sendDownloadedPathWithRetry(session *DownloadSession, chatID int64, filePath string, replyToID int, status *DownloadStatus, settings ChatDownloadSettings) error {
	startedAt := time.Now()
	sizeLabel := "unknown"
	if info, err := os.Stat(filePath); err == nil && info != nil {
		sizeLabel = formatBytes(info.Size())
	}
	logInfof("telegram send file start chat=%d path=%s size=%s", chatID, filePath, sizeLabel)
	var finalErr error
	uploadCtx := b.uploadContext(session)
	ext := strings.ToLower(filepath.Ext(filePath))
	switch ext {
	case ".m4a", ".flac", ".mp3", ".aac", ".wav", ".opus":
		if session != nil {
			session.beginCompressedUploadReuse(filePath)
			defer session.endCompressedUploadReuse(filePath)
		}
		audioErr := b.sendWithRetry(uploadCtx, status, "Audio upload", 2, func() error {
			return b.sendAudioFile(session, chatID, filePath, replyToID, status, settings.Format)
		})
		if audioErr == nil {
			finalErr = nil
			break
		}
		if status != nil {
			status.Update("Audio upload failed, trying document fallback", 0, 0)
		}
		cacheKey := ""
		if meta, ok := session.getDownloadedMeta(filePath); ok && meta.TrackID != "" && !isTelegramUnavailableError(audioErr) && !errors.Is(audioErr, errUploadStalled) {
			// Telegram does not take this song as audio, so later requests
			// get the document, too. After an outage they try audio again.
			cacheKey = b.songDocumentCacheKey(meta.TrackID, settings)
			if reason := strings.ToLower(audioErr.Error()); strings.Contains(reason, "not enough rights") || strings.Contains(reason, "forbidden") {
				cacheKey += chatCacheKeySuffix(chatID) // only this chat refuses audio
			}
		}
		docErr := b.sendWithRetry(uploadCtx, status, "Document upload", 1, func() error {
			return b.sendDocumentFileWithContext(uploadCtx, chatID, filePath, filepath.Base(filePath), replyToID, status, cacheKey)
		})
		if docErr == nil {
			finalErr = nil
			break
		}
		finalErr = fmt.Errorf("sendAudio failed: %s; sendDocument fallback failed: %s", b.sanitizeTelegramErr(audioErr), b.sanitizeTelegramErr(docErr))
	case ".mp4", ".m4v", ".mov":
		finalErr = b.sendWithRetry(uploadCtx, status, "Video upload", 2, func() error {
			return b.sendMusicVideoFile(session, chatID, filePath, replyToID, status, settings)
		})
	default:
		finalErr = b.sendWithRetry(uploadCtx, status, "Document upload", 2, func() error {
			return b.sendDocumentFileWithContext(uploadCtx, chatID, filePath, filepath.Base(filePath), replyToID, status, "")
		})
	}
	if finalErr != nil {
		appRuntimeMetrics.recordUploadFailure()
		logWarnf("telegram send file failed chat=%d path=%s elapsed=%s err=%v", chatID, filePath, time.Since(startedAt).Round(time.Millisecond), finalErr)
	} else {
		appRuntimeMetrics.recordUploadSuccess()
		logInfof("telegram send file finished chat=%d path=%s elapsed=%s", chatID, filePath, time.Since(startedAt).Round(time.Millisecond))
	}
	return finalErr
}

func formatMVCaption(meta AudioMeta, sizeBytes int64) string {
	sizeMB := float64(sizeBytes) / (1024.0 * 1024.0)
	title := strings.TrimSpace(meta.Title)
	performer := strings.TrimSpace(meta.Performer)
	if title == "" && performer == "" {
		return withCaptionSignature(fmt.Sprintf("#AppleMusic #mv %.2fMB", sizeMB))
	}
	if performer != "" && title != "" {
		return withCaptionSignature(fmt.Sprintf("%s - %s\n#AppleMusic #mv %.2fMB", performer, title, sizeMB))
	}
	if title != "" {
		return withCaptionSignature(fmt.Sprintf("%s\n#AppleMusic #mv %.2fMB", title, sizeMB))
	}
	return withCaptionSignature(fmt.Sprintf("%s\n#AppleMusic #mv %.2fMB", performer, sizeMB))
}

func (b *TelegramBot) sendMusicVideoFile(session *DownloadSession, chatID int64, filePath string, replyToID int, status *DownloadStatus, settings ChatDownloadSettings) error {
	if session == nil {
		session = b.newBotDownloadSession(Config)
	}
	uploadCtx := b.uploadContext(session)
	info, err := os.Stat(filePath)
	if err != nil {
		return err
	}
	if info.Size() > b.maxFileBytes {
		return fmt.Errorf("video exceeds Telegram limit (%dMB). Lower mv-max or use smaller source", b.maxFileBytes/1024/1024)
	}
	meta, _ := session.getDownloadedMeta(filePath)
	videoCacheKey := ""
	documentCacheKey := ""
	if meta.TrackID != "" {
		videoCacheKey = b.mvCacheKey(meta.TrackID, settings, meta.VariantKey, "video")
		documentCacheKey = b.mvCacheKey(meta.TrackID, settings, meta.VariantKey, "document")
	}
	if status != nil {
		status.Update("Uploading video", 0, 0)
	}
	caption := formatMVCaption(meta, info.Size())
	if video, err := b.sendVideoFileWithContext(uploadCtx, chatID, filePath, replyToID, caption, status); err == nil {
		b.storeCachedVideo(videoCacheKey, CachedVideo{
			FileID:    video.FileID,
			FileSize:  info.Size(),
			Title:     strings.TrimSpace(meta.Title),
			Performer: strings.TrimSpace(meta.Performer),
		})
		return nil
	} else {
		if videoCacheKey != "" {
			b.deleteCachedVideo(videoCacheKey)
		}
		if status != nil {
			status.Update("Video upload failed, trying document fallback", 0, 0)
		}
		if docErr := b.sendDocumentFileWithContext(uploadCtx, chatID, filePath, filepath.Base(filePath), replyToID, status, documentCacheKey); docErr == nil {
			return nil
		} else {
			return fmt.Errorf("sendVideo failed: %s; sendDocument fallback failed: %s", b.sanitizeTelegramErr(err), b.sanitizeTelegramErr(docErr))
		}
	}
}

func (b *TelegramBot) sendAudioFile(session *DownloadSession, chatID int64, filePath string, replyToID int, status *DownloadStatus, format string) error {
	if session == nil {
		session = b.newBotDownloadSession(Config)
	}
	uploadCtx := b.uploadContext(session)
	if err := b.waitTelegramSend(uploadCtx, chatID); err != nil {
		return err
	}
	meta, hasMeta := session.getDownloadedMeta(filePath)
	format = normalizeTelegramFormat(format)
	if format == "" {
		format = defaultTelegramFormat
	}
	requestedFormat := format
	if hasMeta {
		meta = b.enrichAudioMeta(meta)
		if actual := normalizeTelegramFormat(meta.Format); actual != "" {
			format = actual
		}
	}
	ext := strings.ToLower(filepath.Ext(filePath))
	switch format {
	case telegramFormatFlac:
		if ext != ".flac" {
			return fmt.Errorf("output is not FLAC: %s", filepath.Base(filePath))
		}
	case telegramFormatAlac, telegramFormatAac, telegramFormatAtmos:
		if ext != ".m4a" && ext != ".mp4" {
			return fmt.Errorf("output is not M4A/MP4: %s", filepath.Base(filePath))
		}
	}
	sendPath := filePath
	displayName := filepath.Base(filePath)
	compressedPath := ""
	compressed := false
	// compressedRetained: the session keeps the compressed copy so an upload
	// retry does not run the FLAC compression again.
	compressedRetained := false
	cleanup := func() {
		if compressedPath != "" && !compressedRetained {
			_ = os.Remove(compressedPath)
		}
	}
	defer cleanup()

	info, err := os.Stat(sendPath)
	if err != nil {
		return err
	}
	if info.Size() > b.maxFileBytes {
		if format != telegramFormatFlac {
			return fmt.Errorf("%s file exceeds Telegram limit (%dMB). Use /settings flac, lower quality, or raise telegram-max-file-mb", strings.ToUpper(format), b.maxFileBytes/1024/1024)
		}
		if status != nil {
			status.Update("Compressing", 0, 0)
		}
		if reused := session.reusableCompressedUpload(filePath); reused != "" {
			compressedPath = reused
			compressedRetained = true
		} else {
			compressedPath, err = b.compressFlacToSize(uploadCtx, sendPath, b.maxFileBytes)
			if err != nil {
				return err
			}
			compressedRetained = session.retainCompressedUpload(filePath, compressedPath)
		}
		sendPath = compressedPath
		compressed = true
		info, err = os.Stat(sendPath)
		if err != nil {
			return err
		}
		if info.Size() > b.maxFileBytes {
			return fmt.Errorf("compressed file still too large: %s", filepath.Base(sendPath))
		}
	}
	file, err := os.Open(sendPath)
	if err != nil {
		return err
	}
	defer file.Close()

	sizeBytes := info.Size()
	durationMillis := int64(0)
	if hasMeta {
		durationMillis = meta.DurationMillis
	}
	bitrateKbps := calcBitrateKbps(sizeBytes, durationMillis)
	if bitrateKbps <= 0 {
		if seconds, err := getAudioDurationSeconds(uploadCtx, sendPath); err == nil && seconds > 0 {
			durationMillis = int64(seconds * 1000.0)
			bitrateKbps = calcBitrateKbps(sizeBytes, durationMillis)
		}
	}
	caption := formatTelegramCaption(sizeBytes, bitrateKbps, format)
	if hasMeta {
		caption = formatTelegramAudioCaption(sizeBytes, bitrateKbps, format, meta)
		if chatID == b.forwardChatID {
			caption = appendArchiveAudioCaption(caption, meta.TrackID, format, session.cacheAACType(format), meta.Storefront)
		}
	}
	if status != nil {
		status.Update("Uploading audio", 0, sizeBytes)
	}
	var thumb []byte // stays empty when there is no usable cover
	if coverPath := findCoverFile(filepath.Dir(filePath)); coverPath != "" {
		thumb, _ = session.coverThumb(uploadCtx, coverPath)
	}

	pr, pw := io.Pipe()
	writer := multipart.NewWriter(pw)
	contentType := writer.FormDataContentType()
	writeErrCh := make(chan error, 1)
	ctx, touchProgress, stopWatchdog, watchdogStalled, releaseWatchdog := newUploadWatchdog(uploadCtx, uploadNoProgressTimeout)
	defer releaseWatchdog()

	req, err := http.NewRequestWithContext(ctx, "POST", b.apiURL("sendAudio"), pr)
	if err != nil {
		_ = pw.CloseWithError(err)
		return err
	}
	req.Header.Set("Content-Type", contentType)
	go func() {
		defer stopWatchdog()
		defer func() {
			if rec := recover(); rec != nil {
				panicErr := logRecoveredPanic("telegram sendAudio multipart writer", rec)
				_ = pw.CloseWithError(panicErr)
				writeErrCh <- panicErr
			}
		}()
		err := func() error {
			if err := writer.WriteField("chat_id", strconv.FormatInt(chatID, 10)); err != nil {
				return err
			}
			if replyToID > 0 {
				if err := writer.WriteField("reply_to_message_id", strconv.Itoa(replyToID)); err != nil {
					return err
				}
			}
			if caption != "" {
				if err := writer.WriteField("caption", caption); err != nil {
					return err
				}
			}
			if hasMeta {
				if meta.Title != "" {
					if err := writer.WriteField("title", meta.Title); err != nil {
						return err
					}
				}
				if meta.Performer != "" {
					if err := writer.WriteField("performer", meta.Performer); err != nil {
						return err
					}
				}
			}
			part, err := writer.CreateFormFile("audio", displayName)
			if err != nil {
				return err
			}
			if _, err := copyWithUploadProgress(part, file, sizeBytes, status, "Uploading audio", touchProgress); err != nil {
				return err
			}
			if len(thumb) > 0 {
				thumbPart, err := writer.CreateFormFile("thumbnail", "thumbnail.jpg")
				if err != nil {
					return err
				}
				if _, err := thumbPart.Write(thumb); err != nil {
					return err
				}
			}
			return writer.Close()
		}()
		if err != nil {
			_ = pw.CloseWithError(err)
		} else {
			_ = pw.Close()
		}
		writeErrCh <- err
	}()
	resp, err := b.client.Do(req)
	if err != nil {
		_ = pw.CloseWithError(err)
		writeErr := <-writeErrCh
		if watchdogStalled() {
			return fmt.Errorf("audio %w: no progress for %s", errUploadStalled, uploadNoProgressTimeout)
		}
		return combineStreamingRequestError(err, writeErr)
	}
	defer resp.Body.Close()
	writeErr := <-writeErrCh
	if writeErr != nil {
		return writeErr
	}
	responseBody, _ := io.ReadAll(resp.Body)
	sent, err := decodeTelegramResponse[AudioMessage](b, "sendAudio", resp.StatusCode, resp.Status, responseBody, sendAudioUploadErrorText)
	if err != nil {
		return annotateFilePartsInvalidError(err, sizeBytes, b.maxFileBytes)
	}
	if hasMeta && meta.TrackID != "" && sent.Audio.FileID != "" {
		entry := CachedAudio{
			FileID:         sent.Audio.FileID,
			FileSize:       sent.Audio.FileSize,
			Compressed:     compressed,
			Format:         format,
			AACType:        session.cacheAACType(format),
			NoLyrics:       !session.Config.EmbedLrc,
			NoCover:        !session.Config.EmbedCover,
			SizeBytes:      sizeBytes,
			BitrateKbps:    bitrateKbps,
			DurationMillis: durationMillis,
			Title:          meta.Title,
			Performer:      meta.Performer,
			AlbumName:      meta.AlbumName,
			GenreNames:     append([]string(nil), meta.GenreNames...),
			Storefront:     meta.Storefront,
			CreatedAt:      time.Now(),
		}
		b.storeCachedAudio(meta.TrackID, entry)
		if requestedFormat == telegramFormatAlac && format == telegramFormatAac {
			// Without a lossless version this is what the next ALAC request
			// gets, too.
			substitute := entry
			substitute.RequestedFor = requestedFormat
			b.storeCachedAudio(meta.TrackID, substitute)
		}
		b.forwardSongAudioToArchiveAsync(chatID, meta.TrackID, cloneCachedAudioEntry(entry))
	}
	if hasMeta {
		b.maybeSendSongCommentAfterAudio(chatID, sent.MessageID, meta)
	}
	return nil
}

func (b *TelegramBot) sendDocumentFile(chatID int64, filePath string, displayName string, replyToID int, status *DownloadStatus, cacheKey string) error {
	return b.sendDocumentFileWithContext(b.operationContext(), chatID, filePath, displayName, replyToID, status, cacheKey)
}

// zipSendFailureNeedsFallback 判断 ZIP 上传失败是否应降级为 one-by-one 传输。
// 除了超过 TG 大小上限外，上传卡死（stalled, no progress）也应降级，
// 避免整张已下载的专辑因 ZIP 发送失败而整批丢失、只能靠配额清理后重下。
func zipSendFailureNeedsFallback(err error) bool {
	if err == nil {
		return false
	}
	return errors.Is(err, errTelegramFileTooLarge) || errors.Is(err, errUploadStalled)
}

// fileTooLargeError keeps the user-facing size message while matching
// errTelegramFileTooLarge with errors.Is.
type fileTooLargeError struct{ msg string }

func (e fileTooLargeError) Error() string { return e.msg }

func (e fileTooLargeError) Is(target error) bool { return target == errTelegramFileTooLarge }

func (b *TelegramBot) sendDocumentFileWithContext(ctx context.Context, chatID int64, filePath string, displayName string, replyToID int, status *DownloadStatus, cacheKey string) error {
	return b.sendDocumentWithReceipt(ctx, chatID, filePath, displayName, replyToID, status, cacheKey, nil)
}

type documentReceipt struct {
	attempted bool
	written   bool // the complete file went out
	messageID int
	document  Document
}

// unanswered reports that Telegram may have the file although the upload ended
// with err: the file went out completely, but no answer tells what became of it.
func (r *documentReceipt) unanswered(err error) bool {
	if err == nil || !r.written || errors.Is(err, errUploadStalled) {
		return false
	}
	apiErr, answered := asTelegramAPIError(err)
	return !answered || apiErr.StatusCode == http.StatusGatewayTimeout || apiErr.StatusCode == http.StatusOK && !apiErr.Decoded
}

func (b *TelegramBot) sendDocumentWithReceipt(ctx context.Context, chatID int64, filePath string, displayName string, replyToID int, status *DownloadStatus, cacheKey string, receipt *documentReceipt) error {
	if displayName == "" {
		displayName = filepath.Base(filePath)
	}
	if ctx == nil {
		ctx = b.operationContext()
	}
	if err := b.waitTelegramSend(ctx, chatID); err != nil {
		return err
	}
	info, err := os.Stat(filePath)
	if err != nil {
		return err
	}
	if info.Size() <= 0 {
		return fmt.Errorf("document is empty: %s", filepath.Base(filePath))
	}
	if info.Size() > b.maxFileBytes {
		if strings.HasSuffix(strings.ToLower(displayName), ".zip") {
			return fileTooLargeError{fmt.Sprintf("ZIP exceeds Telegram limit (%dMB)", b.maxFileBytes/1024/1024)}
		}
		return fileTooLargeError{fmt.Sprintf("file exceeds Telegram limit (%dMB)", b.maxFileBytes/1024/1024)}
	}
	uploadPhase := "Uploading document"
	if status != nil {
		if strings.HasSuffix(strings.ToLower(displayName), ".zip") {
			uploadPhase = "Uploading ZIP"
		}
		status.Update(uploadPhase, 0, info.Size())
	}

	reqCtx, touchProgress, _, watchdogStalled, releaseWatchdog := newUploadWatchdog(ctx, uploadNoProgressTimeout)
	defer releaseWatchdog()

	fields := []multipartField{{name: "chat_id", value: strconv.FormatInt(chatID, 10)}}
	if replyToID > 0 {
		fields = append(fields, multipartField{name: "reply_to_message_id", value: strconv.Itoa(replyToID)})
	}
	contentType, prefix, suffix, err := buildMultipartSingleFileEnvelope(fields, "document", displayName)
	if err != nil {
		return err
	}
	contentLength := int64(len(prefix)) + info.Size() + int64(len(suffix))
	file, err := os.Open(filePath)
	if err != nil {
		return err
	}
	defer file.Close()
	body := io.MultiReader(
		bytes.NewReader(prefix),
		&uploadProgressReader{reader: file, onProgress: touchProgress},
		bytes.NewReader(suffix),
	)
	req, err := http.NewRequestWithContext(reqCtx, "POST", b.apiURL("sendDocument"), body)
	if err != nil {
		return err
	}
	req.ContentLength = contentLength
	req.Header.Set("Content-Type", contentType)
	if err := ctx.Err(); err != nil {
		return err
	}
	var written atomic.Bool
	if receipt != nil {
		receipt.attempted = true
		defer func() { receipt.written = written.Load() }()
		req = req.WithContext(httptrace.WithClientTrace(reqCtx, &httptrace.ClientTrace{
			WroteRequest: func(info httptrace.WroteRequestInfo) { written.Store(info.Err == nil) },
		}))
	}
	resp, err := b.client.Do(req)
	if err != nil {
		if watchdogStalled() {
			return fmt.Errorf("document %w: no progress for %s", errUploadStalled, uploadNoProgressTimeout)
		}
		return err
	}
	defer resp.Body.Close()
	responseBody, _ := io.ReadAll(resp.Body)
	sent, err := decodeTelegramResponse[DocumentMessage](b, "sendDocument", resp.StatusCode, resp.Status, responseBody, sendDocumentErrorText)
	if err != nil {
		return annotateFilePartsInvalidError(err, info.Size(), b.maxFileBytes)
	}
	if receipt != nil {
		receipt.messageID, receipt.document = sent.MessageID, sent.Document
	}
	if cacheKey != "" && sent.Document.FileID != "" {
		b.storeCachedDocument(cacheKey, CachedDocument{
			FileID:   sent.Document.FileID,
			FileSize: sent.Document.FileSize,
		})
	}
	return nil
}

func (b *TelegramBot) sendDocumentByFileID(ctx context.Context, chatID int64, entry CachedDocument, replyToID int) error {
	return b.sendDocumentByFileIDWithReceipt(ctx, chatID, entry, replyToID, nil)
}

// errCachedFileGone means Telegram does not know a cached file_id anymore.
var errCachedFileGone = errors.New("cached Telegram file is gone")

func (b *TelegramBot) sendDocumentByFileIDWithReceipt(ctx context.Context, chatID int64, entry CachedDocument, replyToID int, receipt *documentReceipt) error {
	if entry.FileID == "" {
		return fmt.Errorf("document file_id is empty")
	}
	if err := b.waitTelegramSend(ctx, chatID); err != nil {
		return err
	}
	payload := map[string]any{
		"chat_id":  chatID,
		"document": entry.FileID,
	}
	if replyToID > 0 {
		payload["reply_to_message_id"] = replyToID
	}
	if receipt == nil {
		receipt = &documentReceipt{}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	receipt.attempted = true
	sent, err := callTelegramJSON[DocumentMessage](ctx, b, "sendDocument", payload, sendDocumentErrorText)
	if apiErr, ok := asTelegramAPIError(err); ok && apiErr.invalidFileID() {
		return fmt.Errorf("%w: %w", errCachedFileGone, err)
	}
	receipt.messageID = sent.MessageID
	return err
}

func (b *TelegramBot) sendVideoFile(chatID int64, filePath string, replyToID int, caption string, status *DownloadStatus) error {
	_, err := b.sendVideoFileWithContext(b.operationContext(), chatID, filePath, replyToID, caption, status)
	return err
}

func (b *TelegramBot) sendVideoFileWithContext(ctx context.Context, chatID int64, filePath string, replyToID int, caption string, status *DownloadStatus) (Video, error) {
	if ctx == nil {
		ctx = b.operationContext()
	}
	if err := b.waitTelegramSend(ctx, chatID); err != nil {
		return Video{}, err
	}
	info, err := os.Stat(filePath)
	if err != nil {
		return Video{}, err
	}
	if info.Size() <= 0 {
		return Video{}, fmt.Errorf("video is empty: %s", filepath.Base(filePath))
	}
	if info.Size() > b.maxFileBytes {
		return Video{}, fmt.Errorf("video exceeds Telegram limit (%dMB)", b.maxFileBytes/1024/1024)
	}
	if status != nil {
		status.Update("Uploading video", 0, info.Size())
	}

	reqCtx, touchProgress, _, watchdogStalled, releaseWatchdog := newUploadWatchdog(ctx, uploadNoProgressTimeout)
	defer releaseWatchdog()

	fields := []multipartField{
		{name: "chat_id", value: strconv.FormatInt(chatID, 10)},
		{name: "supports_streaming", value: "true"},
	}
	if replyToID > 0 {
		fields = append(fields, multipartField{name: "reply_to_message_id", value: strconv.Itoa(replyToID)})
	}
	if caption != "" {
		fields = append(fields, multipartField{name: "caption", value: caption})
	}
	contentType, prefix, suffix, err := buildMultipartSingleFileEnvelope(fields, "video", filepath.Base(filePath))
	if err != nil {
		return Video{}, err
	}
	contentLength := int64(len(prefix)) + info.Size() + int64(len(suffix))
	file, err := os.Open(filePath)
	if err != nil {
		return Video{}, err
	}
	defer file.Close()
	body := io.MultiReader(
		bytes.NewReader(prefix),
		&uploadProgressReader{reader: file, onProgress: touchProgress},
		bytes.NewReader(suffix),
	)
	req, err := http.NewRequestWithContext(reqCtx, "POST", b.apiURL("sendVideo"), body)
	if err != nil {
		return Video{}, err
	}
	req.ContentLength = contentLength
	req.Header.Set("Content-Type", contentType)
	resp, err := b.client.Do(req)
	if err != nil {
		if watchdogStalled() {
			return Video{}, fmt.Errorf("video %w: no progress for %s", errUploadStalled, uploadNoProgressTimeout)
		}
		return Video{}, err
	}
	defer resp.Body.Close()
	responseBody, _ := io.ReadAll(resp.Body)
	sent, err := decodeTelegramResponse[VideoMessage](b, "sendVideo", resp.StatusCode, resp.Status, responseBody, sendVideoErrorText)
	if err != nil {
		return Video{}, annotateFilePartsInvalidError(err, info.Size(), b.maxFileBytes)
	}
	return sent.Video, nil
}

func (b *TelegramBot) sendVideoByFileID(ctx context.Context, chatID int64, entry CachedVideo, replyToID int) error {
	if entry.FileID == "" {
		return fmt.Errorf("video file_id is empty")
	}
	if err := b.waitTelegramSend(ctx, chatID); err != nil {
		return err
	}
	payload := map[string]any{
		"chat_id": chatID,
		"video":   entry.FileID,
	}
	if entry.Title != "" || entry.Performer != "" {
		payload["caption"] = formatMVCaption(AudioMeta{Title: entry.Title, Performer: entry.Performer}, entry.FileSize)
	}
	if replyToID > 0 {
		payload["reply_to_message_id"] = replyToID
	}
	_, err := callTelegramJSON[telegramNoResult](ctx, b, "sendVideo", payload, sendVideoErrorText)
	return err
}

type DownloadStatus struct {
	bot         *TelegramBot
	chatID      int64
	messageID   int
	disabled    bool
	muted       bool
	lastPhase   string
	lastPercent int
	lastText    string
	lastUpdate  time.Time
	mu          sync.Mutex
	latestPhase string
	latestDone  int64
	latestTotal int64
	dirty       bool
	lastErrText string
	lastErrLog  time.Time
	updateCh    chan struct{}
	stopCh      chan struct{}
	stopOnce    sync.Once
}

func newDownloadStatus(bot *TelegramBot, chatID int64, replyToID int) (*DownloadStatus, error) {
	messageID, err := bot.sendMessageWithReplyReturn(chatID, "Starting download...", nil, replyToID)
	if err != nil {
		if isTelegramUnavailableError(err) {
			logErrorf("telegram status create deferred chat=%d: %v; continuing without status message", chatID, err)
			return newDisabledDownloadStatus(bot, chatID), nil
		}
		return nil, err
	}
	// 进度消息在任务进行中不走自动删除计时。
	// 成功由调用方显式删除；失败再挂回 2 分钟自动删除。
	bot.clearAutoDeleteMessage(chatID, messageID)
	status := &DownloadStatus{
		bot:        bot,
		chatID:     chatID,
		messageID:  messageID,
		lastUpdate: time.Now(),
		updateCh:   make(chan struct{}, 1),
		stopCh:     make(chan struct{}),
	}
	go func() {
		runWithRecovery("telegram download status loop", nil, func() {
			status.loop()
		})
	}()
	return status, nil
}

func newDisabledDownloadStatus(bot *TelegramBot, chatID int64) *DownloadStatus {
	return &DownloadStatus{
		bot:      bot,
		chatID:   chatID,
		disabled: true,
		updateCh: make(chan struct{}, 1),
		stopCh:   make(chan struct{}),
	}
}

func (s *DownloadStatus) Stop() {
	if s == nil || s.bot == nil {
		return
	}
	if s.stopCh == nil {
		return
	}
	s.stopOnce.Do(func() {
		close(s.stopCh)
	})
}

func (s *DownloadStatus) finishSuccess() {
	if s == nil || s.bot == nil {
		return
	}
	s.Stop()
	if s.disabled || s.messageID == 0 {
		return
	}
	if !s.isMuted() {
		if err := s.bot.editMessageTextBestEffort(s.chatID, s.messageID, "Completed.", nil); err == nil {
			s.bot.scheduleAutoDeleteMessage(s.chatID, s.messageID, false)
			return
		}
	}
	s.bot.scheduleAutoDeleteMessage(s.chatID, s.messageID, false)
}

func (s *DownloadStatus) finishFailure() {
	if s == nil || s.bot == nil {
		return
	}
	s.Stop()
	if s.disabled || s.messageID == 0 {
		return
	}
	// 失败消息保留更久（10 分钟），让用户能看到明确的失败原因，
	// 避免"发了链接没响应"的误判；成功后消息仍按常规 2 分钟清理。
	s.bot.scheduleAutoDeleteMessageAt(s.chatID, s.messageID, false, time.Now().Add(telegramFailureAutoDeleteAfter))
}

func (s *DownloadStatus) Update(phase string, done, total int64) {
	if s == nil || s.bot == nil || s.disabled || s.isMuted() {
		return
	}
	s.mu.Lock()
	s.setLatestLocked(phase, done, total)
	s.mu.Unlock()
	select {
	case s.updateCh <- struct{}{}:
	default:
	}
}

func (s *DownloadStatus) UpdateSync(phase string, done, total int64) {
	if s == nil || s.bot == nil || s.disabled || s.isMuted() {
		return
	}
	s.mu.Lock()
	s.setLatestLocked(phase, done, total)
	s.mu.Unlock()
	s.flush(true)
}

func (s *DownloadStatus) setLatestLocked(phase string, done, total int64) {
	normalizedPhase := strings.TrimSpace(phase)
	if normalizedPhase == "" {
		normalizedPhase = "Working"
	}
	s.latestPhase = normalizedPhase
	s.latestDone = done
	s.latestTotal = total
	s.dirty = true
}

func (s *DownloadStatus) loop() {
	ticker := time.NewTicker(1500 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-s.updateCh:
			s.flush(false)
		case <-ticker.C:
			s.flush(false)
		case <-s.stopCh:
			return
		}
	}
}

func (s *DownloadStatus) flush(force bool) {
	if s == nil || s.bot == nil || s.disabled || s.isMuted() {
		return
	}
	s.mu.Lock()
	if !s.dirty && !force {
		s.mu.Unlock()
		return
	}
	phase := s.latestPhase
	done := s.latestDone
	total := s.latestTotal
	s.dirty = false
	lastText := s.lastText
	lastUpdate := s.lastUpdate
	s.mu.Unlock()

	percent := -1
	if total > 0 {
		percent = int(float64(done) / float64(total) * 100)
		if percent < 0 {
			percent = 0
		}
		if percent > 100 {
			percent = 100
		}
	}

	text := formatProgressText(phase, done, total, percent)
	now := time.Now()
	if !force {
		if text == lastText {
			return
		}
		if !lastUpdate.IsZero() && now.Sub(lastUpdate) < downloadStatusMinEditInterval {
			s.mu.Lock()
			s.dirty = true
			s.mu.Unlock()
			return
		}
	}

	if err := s.bot.editMessageTextBestEffort(s.chatID, s.messageID, text, nil); err != nil {
		if errors.Is(err, errTelegramSendDeferred) {
			s.mu.Lock()
			s.dirty = true
			s.mu.Unlock()
			return
		}
		if s.muteOnRateLimit(err) {
			return
		}
		s.logUpdateError(err)
		s.mu.Lock()
		s.dirty = true
		s.mu.Unlock()
		return
	}
	s.mu.Lock()
	s.lastPhase = phase
	s.lastPercent = percent
	s.lastText = text
	s.lastUpdate = now
	s.mu.Unlock()
}

func (s *DownloadStatus) logUpdateError(err error) {
	if s == nil || s.bot == nil || err == nil {
		return
	}
	now := time.Now()
	sanitized := sanitizeTelegramError(err, s.bot.token)
	shouldLog := false
	s.mu.Lock()
	if sanitized != s.lastErrText || now.Sub(s.lastErrLog) >= downloadStatusErrorLogInterval {
		s.lastErrText = sanitized
		s.lastErrLog = now
		shouldLog = true
	}
	s.mu.Unlock()
	if !shouldLog {
		return
	}
	logErrorf("telegram status update failed chat=%d message=%d: %s", s.chatID, s.messageID, sanitized)
}

func (s *DownloadStatus) isMuted() bool {
	if s == nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.muted
}

func (s *DownloadStatus) muteOnRateLimit(err error) bool {
	if s == nil || s.bot == nil || err == nil {
		return false
	}
	if _, ok := parseTelegramRetryAfter(err); !ok {
		lower := strings.ToLower(err.Error())
		if !(strings.Contains(lower, "429") && strings.Contains(lower, "too many requests")) {
			return false
		}
	}
	shouldLog := false
	s.mu.Lock()
	if !s.muted {
		s.muted = true
		shouldLog = true
	}
	s.dirty = false
	s.mu.Unlock()
	if shouldLog {
		logErrorf("telegram status muted chat=%d message=%d due to rate limit: %v", s.chatID, s.messageID, err)
	}
	return true
}

func formatProgressText(phase string, done, total int64, percent int) string {
	if total > 0 {
		if percent < 0 {
			percent = 0
		}
		return fmt.Sprintf("%s: %s / %s (%d%%)", phase, formatBytes(done), formatBytes(total), percent)
	}
	if done > 0 {
		return fmt.Sprintf("%s: %s", phase, formatBytes(done))
	}
	return phase
}

func formatBytes(value int64) string {
	if value < 1024 {
		return fmt.Sprintf("%dB", value)
	}
	units := []string{"B", "KB", "MB", "GB", "TB"}
	size := float64(value)
	unitIndex := 0
	for size >= 1024 && unitIndex < len(units)-1 {
		size /= 1024
		unitIndex++
	}
	precision := 1
	if unitIndex >= 2 {
		precision = 2
	}
	return fmt.Sprintf("%.*f%s", precision, size, units[unitIndex])
}

func calcBitrateKbps(sizeBytes int64, durationMillis int64) float64 {
	if sizeBytes <= 0 || durationMillis <= 0 {
		return 0
	}
	seconds := float64(durationMillis) / 1000.0
	if seconds <= 0 {
		return 0
	}
	return (float64(sizeBytes) * 8.0) / (seconds * 1000.0)
}

func formatTelegramCaption(sizeBytes int64, bitrateKbps float64, format string) string {
	sizeMB := float64(sizeBytes) / (1024.0 * 1024.0)
	if sizeMB < 0 {
		sizeMB = 0
	}
	if bitrateKbps < 0 {
		bitrateKbps = 0
	}
	tag := normalizeTelegramFormat(format)
	if tag == "" {
		tag = defaultTelegramFormat
	}
	return withCaptionSignature(fmt.Sprintf("#AppleMusic #%s 文件大小%.2fMB %.2fkbps", tag, sizeMB, bitrateKbps))
}

func formatTelegramAudioCaption(sizeBytes int64, bitrateKbps float64, format string, meta AudioMeta) string {
	sizeMB := float64(sizeBytes) / (1024.0 * 1024.0)
	if sizeMB < 0 {
		sizeMB = 0
	}
	if bitrateKbps < 0 {
		bitrateKbps = 0
	}
	tag := normalizeTelegramFormat(format)
	if tag == "" {
		tag = defaultTelegramFormat
	}
	lines := []string{fmt.Sprintf("#AppleMusic #%s 文件大小%.2fMB %.2fkbps", tag, sizeMB, bitrateKbps)}
	performer := strings.TrimSpace(meta.Performer)
	if performer != "" {
		lines = append(lines, "歌手："+performer)
	}
	albumName := strings.TrimSpace(meta.AlbumName)
	if albumName != "" {
		lines = append(lines, "专辑："+albumName)
	}
	filteredGenres := compactTelegramGenreNames(meta.GenreNames)
	if len(filteredGenres) > 0 {
		lines = append(lines, "风格："+strings.Join(filteredGenres, " / "))
	}
	return withCaptionSignature(strings.Join(lines, "\n"))
}

func extractInlineTrackID(query string) string {
	trimmed := strings.TrimSpace(query)
	if trimmed == "" {
		return ""
	}
	lower := strings.ToLower(trimmed)
	if strings.HasPrefix(lower, "/songid") {
		fields := strings.Fields(trimmed)
		if len(fields) >= 2 {
			return strings.TrimSpace(fields[1])
		}
		return ""
	}
	if strings.HasPrefix(lower, "songid") {
		fields := strings.Fields(trimmed)
		if len(fields) >= 2 {
			return strings.TrimSpace(fields[1])
		}
		return ""
	}
	if strings.HasPrefix(lower, "song:") {
		return strings.TrimSpace(trimmed[5:])
	}
	return strings.TrimSpace(trimmed)
}

func findCoverFile(dir string) string {
	candidates := []string{
		"cover.jpg",
		"cover.png",
		"folder.jpg",
		"folder.png",
	}
	for _, name := range candidates {
		path := filepath.Join(dir, name)
		if info, err := os.Stat(path); err == nil && !info.IsDir() {
			return path
		}
	}
	return ""
}

// coverThumbKey identifies a cover file. Albums with the same name share a
// folder, so the file at one path can change during a task.
type coverThumbKey struct {
	path     string
	size     int64
	modified int64
}

// coverThumb returns the Telegram thumbnail of a cover file. It is made once
// for all songs of an album: decoding a cover of 5000x5000 pixels takes about
// 145 MB of memory.
func (s *DownloadSession) coverThumb(ctx context.Context, coverPath string) ([]byte, error) {
	info, err := os.Stat(coverPath)
	if err != nil {
		return nil, err
	}
	key := coverThumbKey{path: coverPath, size: info.Size(), modified: info.ModTime().UnixNano()}
	s.coverThumbMu.Lock()
	defer s.coverThumbMu.Unlock()
	if thumb, ok := s.coverThumbs[key]; ok {
		return thumb, nil
	}
	thumb, err := makeTelegramThumb(ctx, coverPath)
	if err != nil {
		return nil, err
	}
	if s.coverThumbs == nil {
		s.coverThumbs = make(map[coverThumbKey][]byte)
	}
	s.coverThumbs[key] = thumb
	return thumb, nil
}

func makeTelegramThumb(ctx context.Context, coverPath string) ([]byte, error) {
	tmp, err := os.CreateTemp("", "amdl-thumb-*.jpg")
	if err != nil {
		return nil, err
	}
	tmpPath := tmp.Name()
	defer os.Remove(tmpPath)
	if err := tmp.Close(); err != nil {
		return nil, err
	}
	args := []string{
		"-y", "-i", coverPath,
		"-vf", "scale=320:320:force_original_aspect_ratio=decrease",
		"-frames:v", "1",
		"-q:v", "5",
		tmpPath,
	}
	outputResult, err := runExternalCommand(ctx, Config.FFmpegPath, args...)
	if err != nil {
		return nil, fmt.Errorf("ffmpeg thumb failed: %v: %s", err, strings.TrimSpace(outputResult.Combined))
	}
	thumb, err := os.ReadFile(tmpPath)
	if err != nil {
		return nil, err
	}
	if len(thumb) == 0 || len(thumb) > 200*1024 {
		return nil, fmt.Errorf("unusable thumb size: %d bytes", len(thumb))
	}
	return thumb, nil
}

func (b *TelegramBot) compressFlacToSize(ctx context.Context, srcPath string, maxBytes int64) (string, error) {
	outPath, err := b.makeTempFlacPath()
	if err != nil {
		return "", err
	}
	coverPath := findCoverFile(filepath.Dir(srcPath))
	if err := runFlacCompress(ctx, srcPath, outPath, 0, 0, false, coverPath); err != nil {
		_ = os.Remove(outPath)
		return "", err
	}
	info, err := os.Stat(outPath)
	if err != nil {
		_ = os.Remove(outPath)
		return "", err
	}
	if info.Size() <= maxBytes {
		return outPath, nil
	}

	duration, err := getAudioDurationSeconds(ctx, srcPath)
	if err != nil {
		_ = os.Remove(outPath)
		return "", err
	}
	if duration <= 0 {
		_ = os.Remove(outPath)
		return "", fmt.Errorf("invalid duration for %s", filepath.Base(srcPath))
	}

	targetBitsPerSec := (float64(maxBytes) * 8.0 / duration) * 0.95
	sampleRate, channels := chooseResamplePlan(targetBitsPerSec)
	if err := runFlacCompress(ctx, srcPath, outPath, sampleRate, channels, true, coverPath); err != nil {
		_ = os.Remove(outPath)
		return "", err
	}

	info, err = os.Stat(outPath)
	if err != nil {
		_ = os.Remove(outPath)
		return "", err
	}
	if info.Size() > maxBytes {
		_ = os.Remove(outPath)
		return "", fmt.Errorf("cannot compress below %dMB", maxBytes/1024/1024)
	}
	return outPath, nil
}

func runFlacCompress(ctx context.Context, srcPath, outPath string, sampleRate int, channels int, force16 bool, coverPath string) error {
	args := []string{"-y", "-i", srcPath}
	if coverPath != "" {
		args = append(args, "-i", coverPath)
		args = append(args,
			"-map", "0:a",
			"-map", "1:v",
			"-c:v", "mjpeg",
			"-disposition:v", "attached_pic",
		)
	} else {
		args = append(args, "-map", "0:a", "-map", "0:v?")
	}
	args = append(args,
		"-c:a", "flac",
		"-compression_level", "12",
	)
	if force16 {
		args = append(args, "-sample_fmt", "s16")
	}
	if sampleRate > 0 {
		args = append(args, "-ar", strconv.Itoa(sampleRate))
	}
	if channels > 0 {
		args = append(args, "-ac", strconv.Itoa(channels))
	}
	args = append(args, outPath)
	outputResult, err := runLongExternalCommand(ctx, Config.FFmpegPath, args...)
	if err != nil {
		return fmt.Errorf("ffmpeg compress failed: %v: %s", err, strings.TrimSpace(outputResult.Combined))
	}
	return nil
}

func chooseResamplePlan(targetBitsPerSec float64) (int, int) {
	channels := 2
	targetRate := targetBitsPerSec / float64(16*channels)
	if targetRate < 12000 {
		channels = 1
		targetRate = targetBitsPerSec / float64(16*channels)
	}
	return pickSampleRate(targetRate), channels
}

func pickSampleRate(target float64) int {
	rates := []int{48000, 44100, 32000, 24000, 22050, 16000, 12000, 11025, 8000}
	for _, rate := range rates {
		if float64(rate) <= target {
			return rate
		}
	}
	return rates[len(rates)-1]
}

func (b *TelegramBot) makeTempFlacPath() (string, error) {
	tmp, err := os.CreateTemp("", b.workspacePrefix()+"*.flac")
	if err != nil {
		return "", err
	}
	path := tmp.Name()
	if err := tmp.Close(); err != nil {
		_ = os.Remove(path)
		return "", err
	}
	return path, nil
}

func getAudioDurationSeconds(ctx context.Context, path string) (float64, error) {
	if _, err := exec.LookPath("ffprobe"); err == nil {
		result, err := runExternalCommand(ctx, "ffprobe", "-v", "error", "-protocol_whitelist", "file", "-show_entries", "format=duration", "-of", "default=noprint_wrappers=1:nokey=1", path)
		if err == nil {
			value := strings.TrimSpace(result.Stdout)
			if value != "" {
				if secs, err := strconv.ParseFloat(value, 64); err == nil && secs > 0 {
					return secs, nil
				}
			}
		}
	}

	outResult, _ := runExternalCommand(ctx, ffmpegBinary(), "-protocol_whitelist", "file", "-i", path)
	match := ffmpegDurationRe.FindStringSubmatch(outResult.Combined)
	if len(match) != 4 {
		return 0, fmt.Errorf("failed to read duration from ffmpeg output")
	}
	hours, _ := strconv.ParseFloat(match[1], 64)
	minutes, _ := strconv.ParseFloat(match[2], 64)
	seconds, _ := strconv.ParseFloat(match[3], 64)
	return hours*3600 + minutes*60 + seconds, nil
}

func (b *TelegramBot) sendMessage(chatID int64, text string, markup any) error {
	return b.sendMessageWithReply(chatID, text, markup, 0)
}

func (b *TelegramBot) sendMessageWithReply(chatID int64, text string, markup any, replyToID int) error {
	_, err := b.sendMessageWithReplyReturn(chatID, text, markup, replyToID)
	return err
}

func (b *TelegramBot) sendMessageWithReplyReturn(chatID int64, text string, markup any, replyToID int) (int, error) {
	return b.sendMessageWithReplyContext(b.operationContext(), chatID, text, markup, replyToID)
}

func (b *TelegramBot) sendMessageWithReplyContext(ctx context.Context, chatID int64, text string, markup any, replyToID int) (int, error) {
	if err := b.waitTelegramSend(ctx, chatID); err != nil {
		return 0, err
	}
	text = b.localizeOutgoingText(chatID, text)
	payload := map[string]any{
		"chat_id": chatID,
		"text":    text,
	}
	if markup != nil {
		payload["reply_markup"] = markup
	}
	if replyToID > 0 {
		payload["reply_to_message_id"] = replyToID
	}
	sent, err := callTelegramJSON[Message](ctx, b, "sendMessage", payload, sendMessageErrorText)
	if err != nil {
		return 0, err
	}
	b.scheduleAutoDeleteMessage(chatID, sent.MessageID, b.shouldMarkAutoDeleteSticky(markup))
	return sent.MessageID, nil
}

func (b *TelegramBot) sendAudioByFileID(ctx context.Context, chatID int64, entry CachedAudio, replyToID int, trackID string) error {
	return b.sendAudioByFileIDWithOptions(ctx, chatID, entry, replyToID, trackID, true, true)
}

func (b *TelegramBot) sendAudioByFileIDWithoutSongComment(chatID int64, entry CachedAudio, replyToID int, trackID string) error {
	return b.sendAudioByFileIDWithOptions(b.operationContext(), chatID, entry, replyToID, trackID, false, false)
}

func cloneCachedAudioEntry(entry CachedAudio) CachedAudio {
	entry.GenreNames = append([]string(nil), entry.GenreNames...)
	return entry
}

func (b *TelegramBot) shouldForwardSongAudio(sourceChatID int64) bool {
	if b == nil || sourceChatID == 0 {
		return false
	}
	targetChatID := b.forwardChatID
	if targetChatID == 0 || sourceChatID == targetChatID {
		return false
	}
	return b.isForwardEnabled()
}

func (b *TelegramBot) forwardSongAudioToArchiveAsync(sourceChatID int64, trackID string, entry CachedAudio) {
	if !b.shouldForwardSongAudio(sourceChatID) {
		return
	}
	targetChatID := b.forwardChatID
	if targetChatID == 0 || strings.TrimSpace(entry.FileID) == "" {
		return
	}
	forwardEntry := cloneCachedAudioEntry(entry)
	trackID = strings.TrimSpace(trackID)
	_ = b.launchBackgroundTask("telegram archive forward", func(ctx context.Context) {
		if ctx.Err() != nil {
			return
		}
		if err := b.sendAudioByFileIDWithoutSongComment(targetChatID, forwardEntry, 0, trackID); err != nil {
			logErrorf("telegram archive forward failed source=%d target=%d track=%s err=%v", sourceChatID, targetChatID, trackID, err)
		}
	})
}

func (b *TelegramBot) sendAudioByFileIDWithOptions(ctx context.Context, chatID int64, entry CachedAudio, replyToID int, trackID string, enableSongComment bool, enableArchiveForward bool) error {
	entry = b.enrichCachedAudio(trackID, entry)
	if err := b.waitTelegramSend(ctx, chatID); err != nil {
		return err
	}
	sizeBytes := entry.SizeBytes
	if sizeBytes <= 0 {
		sizeBytes = entry.FileSize
	}
	bitrateKbps := entry.BitrateKbps
	format := normalizeTelegramFormat(entry.Format)
	if format == "" {
		format = defaultTelegramFormat
	}
	caption := formatTelegramAudioCaption(sizeBytes, bitrateKbps, format, AudioMeta{
		TrackID:        strings.TrimSpace(trackID),
		Title:          strings.TrimSpace(entry.Title),
		Performer:      strings.TrimSpace(entry.Performer),
		DurationMillis: entry.DurationMillis,
		AlbumName:      strings.TrimSpace(entry.AlbumName),
		GenreNames:     append([]string(nil), entry.GenreNames...),
		Storefront:     strings.TrimSpace(entry.Storefront),
		Format:         format,
	})
	if chatID == b.forwardChatID {
		caption = appendArchiveAudioCaption(caption, trackID, format, entry.AACType, entry.Storefront)
	}
	payload := map[string]any{
		"chat_id": chatID,
		"audio":   entry.FileID,
		"caption": caption,
	}
	if entry.Title != "" {
		payload["title"] = entry.Title
	}
	if entry.Performer != "" {
		payload["performer"] = entry.Performer
	}
	if replyToID > 0 {
		payload["reply_to_message_id"] = replyToID
	}
	sent, err := callTelegramJSON[AudioMessage](ctx, b, "sendAudio", payload, sendAudioErrorText)
	if err != nil {
		return err
	}
	if enableArchiveForward {
		forwardEntry := cloneCachedAudioEntry(entry)
		if strings.TrimSpace(sent.Audio.FileID) != "" {
			forwardEntry.FileID = strings.TrimSpace(sent.Audio.FileID)
		}
		if sent.Audio.FileSize > 0 {
			forwardEntry.FileSize = sent.Audio.FileSize
			if forwardEntry.SizeBytes <= 0 {
				forwardEntry.SizeBytes = sent.Audio.FileSize
			}
		}
		if forwardEntry.CreatedAt.IsZero() {
			forwardEntry.CreatedAt = time.Now()
		}
		b.forwardSongAudioToArchiveAsync(chatID, trackID, forwardEntry)
	}
	if enableSongComment {
		b.maybeSendSongCommentAfterAudio(chatID, sent.MessageID, AudioMeta{
			TrackID:   strings.TrimSpace(trackID),
			Title:     strings.TrimSpace(entry.Title),
			Performer: strings.TrimSpace(entry.Performer),
			Format:    format,
		})
	}
	return nil
}
