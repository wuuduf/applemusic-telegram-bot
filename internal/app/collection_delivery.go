package app

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/wuuduf/applemusic-telegram-bot/utils/task"
)

const maxIncompleteAlbumsListed = 10

// collectionDelivery counts the tracks of an album, playlist or other
// collection that reached the chat and the ones that did not.
type collectionDelivery struct {
	Sent    int
	Missing int
	// NotOffered is the part of Missing that Apple does not offer in the
	// requested format, so asking again would not help.
	NotOffered int
}

func (d collectionDelivery) total() int { return d.Sent + d.Missing }

// failed is the number of tracks that a new request may still deliver.
func (d collectionDelivery) failed() int { return d.Missing - d.NotOffered }

func (d collectionDelivery) sentAny() bool { return d.Sent > 0 }

// incomplete reports a delivery that sent something but not everything.
func (d collectionDelivery) incomplete() bool { return d.Sent > 0 && d.Missing > 0 }

// taskResult is the outcome stored in the logs and the download history.
func (d collectionDelivery) taskResult(mode string) string {
	if d.incomplete() {
		return fmt.Sprintf("partial(%s): %d/%d", mode, d.Sent, d.total())
	}
	return fmt.Sprintf("success(%s)", mode)
}

// missingTracks is the number of tracks this session tried and failed to
// download. The rip functions only count such failures and still return nil,
// so callers that need the whole collection have to ask for it. Music videos
// that this setup cannot download do not count: trying again would not help.
func (s *DownloadSession) missingTracks() int {
	if s == nil {
		return 0
	}
	return s.Counter.Error + s.Counter.Unavailable - s.SkippedVideos
}

// countUnavailable counts a track without a file to download. notOffered tells
// that Apple said so, as opposed to a request that failed. A song that is not
// out yet, or just came out, may still follow.
func (s *DownloadSession) countUnavailable(track *task.Track, notOffered bool) {
	s.Counter.Unavailable++
	date := strings.TrimSpace(track.Resp.Attributes.ReleaseDate)
	released, err := time.Parse(time.DateOnly, date)
	if notOffered && date != "" && (err != nil || time.Since(released) > 48*time.Hour) {
		s.NotOffered++
	}
}

func (b *TelegramBot) notifyIncompleteCollection(chatID int64, replyToID int, delivery collectionDelivery) {
	if !delivery.incomplete() {
		return
	}
	english := b.getChatLanguage(chatID) == telegramLanguageEn
	text := fmt.Sprintf("未全部完成：成功 %d/%d 首", delivery.Sent, delivery.total())
	if english {
		text = fmt.Sprintf("Incomplete: %d of %d tracks succeeded", delivery.Sent, delivery.total())
	}
	if delivery.failed() > 0 {
		if english {
			text += fmt.Sprintf(", %d failed", delivery.failed())
		} else {
			text += fmt.Sprintf("，%d 首失败", delivery.failed())
		}
	}
	if delivery.NotOffered > 0 {
		if english {
			text += fmt.Sprintf(", %d not available in this format", delivery.NotOffered)
		} else {
			text += fmt.Sprintf("，%d 首没有所选格式的可用版本", delivery.NotOffered)
		}
	}
	switch {
	case delivery.failed() > 0 && english:
		text += ". Send the link again later to get the rest."
	case delivery.failed() > 0:
		text += "。可稍后重新发送链接补齐。"
	case english:
		text += "."
	default:
		text += "。"
	}
	_ = b.sendMessageWithReply(chatID, text, nil, replyToID)
}

const (
	zipUploadAttempts  = 3
	zipUnconfirmedText = "Telegram did not confirm the ZIP. Check the chat first and send the link again only if it is missing."
)

// sendBundleZip uploads a ZIP and stores its file_id for later requests,
// unless it lacks tracks that a new download may still get. The files are
// deleted after the task, so a failed upload is repeated here: later it would
// take a complete download. A ZIP that may have arrived is not sent again; the
// error is errUploadUnconfirmed then.
func (b *TelegramBot) sendBundleZip(ctx context.Context, chatID int64, replyToID int, status *DownloadStatus, zipPath string, displayName string, cacheKey string, delivery collectionDelivery) error {
	var receipt documentReceipt
	err := b.sendWithRetry(ctx, status, "ZIP upload", zipUploadAttempts, func() error {
		receipt = documentReceipt{}
		err := b.sendDocumentWithReceipt(ctx, chatID, zipPath, displayName, replyToID, status, "", &receipt)
		if ctx.Err() == nil && receipt.unanswered(err) {
			// Without %w for err: a timeout of this upload does not end the
			// task, as the end of ctx does.
			return fmt.Errorf("%w: %v", errUploadUnconfirmed, err)
		}
		return err
	})
	if err != nil {
		return err
	}
	if delivery.failed() == 0 {
		entry := CachedDocument{FileID: receipt.document.FileID, FileSize: receipt.document.FileSize}
		if delivery.Missing > 0 {
			entry.Sent, entry.Missing = delivery.Sent, delivery.Missing
		}
		b.storeCachedDocument(cacheKey, entry)
	}
	return nil
}

type albumCollectionDownloadResult struct {
	Total      int
	Succeeded  int
	Failed     int
	SentAny    bool
	Incomplete []string // albums sent with tracks missing, e.g. "Name (9/10)"
	// Unconfirmed are the failed albums that may have arrived nevertheless.
	Unconfirmed []string
}

func (r *albumCollectionDownloadResult) addFailure(name string, err error) {
	r.Failed++
	if errors.Is(err, errUploadUnconfirmed) {
		r.Unconfirmed = append(r.Unconfirmed, name)
	}
}

func (r *albumCollectionDownloadResult) addAlbum(name string, delivery collectionDelivery) {
	r.SentAny = true
	r.Succeeded++
	if delivery.incomplete() {
		r.Incomplete = append(r.Incomplete, fmt.Sprintf("%s (%d/%d)", name, delivery.Sent, delivery.total()))
	}
}

func (r albumCollectionDownloadResult) partial() bool {
	return r.SentAny && (r.Failed > 0 || len(r.Incomplete) > 0)
}

func (r albumCollectionDownloadResult) taskResult(mode string) string {
	if r.partial() {
		return fmt.Sprintf("partial(%s): success=%d/%d incomplete=%d", mode, r.Succeeded, r.Total, len(r.Incomplete))
	}
	return fmt.Sprintf("success(%s)", mode)
}

// summary describes what is missing; it is empty when everything was sent.
func (r albumCollectionDownloadResult) summary(title string) string {
	if r.Failed == 0 && len(r.Incomplete) == 0 {
		return ""
	}
	text := fmt.Sprintf("%s finished: success=%d/%d, failed=%d.", title, r.Succeeded, r.Total, r.Failed)
	return text + albumList("Albums with missing tracks", r.Incomplete) +
		albumList("Not confirmed by Telegram, check the chat before you send the link again", r.Unconfirmed)
}

func albumList(title string, albums []string) string {
	if len(albums) == 0 {
		return ""
	}
	listed := albums[:min(len(albums), maxIncompleteAlbumsListed)]
	text := fmt.Sprintf("\n%s (%d):\n%s", title, len(albums), strings.Join(listed, "\n"))
	if more := len(albums) - len(listed); more > 0 {
		text += fmt.Sprintf("\n... and %d more", more)
	}
	return text
}
