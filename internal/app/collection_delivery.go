package app

import (
	"fmt"
	"strings"
)

const maxIncompleteAlbumsListed = 10

// collectionDelivery counts the tracks of an album, playlist or other
// collection that reached the chat and the ones that did not.
type collectionDelivery struct {
	Sent    int
	Missing int
}

func (d collectionDelivery) total() int { return d.Sent + d.Missing }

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

func (b *TelegramBot) notifyIncompleteCollection(chatID int64, replyToID int, delivery collectionDelivery) {
	if !delivery.incomplete() {
		return
	}
	text := fmt.Sprintf("未全部完成：成功 %d/%d 首，%d 首失败。可稍后重新发送链接补齐。", delivery.Sent, delivery.total(), delivery.Missing)
	if b.getChatLanguage(chatID) == telegramLanguageEn {
		text = fmt.Sprintf("Incomplete: %d of %d tracks succeeded, %d failed. Send the link again later to get the rest.", delivery.Sent, delivery.total(), delivery.Missing)
	}
	_ = b.sendMessageWithReply(chatID, text, nil, replyToID)
}

type albumCollectionDownloadResult struct {
	Total      int
	Succeeded  int
	Failed     int
	SentAny    bool
	Incomplete []string // albums sent with tracks missing, e.g. "Name (9/10)"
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
	if len(r.Incomplete) > 0 {
		listed := r.Incomplete[:min(len(r.Incomplete), maxIncompleteAlbumsListed)]
		text += fmt.Sprintf("\nAlbums with missing tracks (%d):\n%s", len(r.Incomplete), strings.Join(listed, "\n"))
		if more := len(r.Incomplete) - len(listed); more > 0 {
			text += fmt.Sprintf("\n... and %d more", more)
		}
	}
	return text
}
