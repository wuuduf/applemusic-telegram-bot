package app

import (
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
	"sort"
	"strings"
	"time"
)

var miniPlaylistID = regexp.MustCompile(`^pl\.[A-Za-z0-9_-]{1,80}$`)

type miniBotRecord struct {
	ID         string    `json:"id"`
	Origin     string    `json:"origin"`
	Created    time.Time `json:"created"`
	Status     string    `json:"status"`
	MediaType  string    `json:"mediaType"`
	MediaID    string    `json:"mediaId"`
	DurationMS int64     `json:"durationMs"`
}

func botHistoryStatus(entry downloadHistoryEntry) string {
	if entry.Success && entry.Partial {
		return "partial"
	}
	if entry.Success {
		return "succeeded"
	}
	if strings.HasPrefix(entry.Result, "canceled") || strings.HasPrefix(entry.Result, "cancelled") {
		return "cancelled"
	}
	return "failed"
}

func (app *miniApp) botHistoryEnabled() bool {
	return app.bot.history != nil && app.bot.history.enabled
}

func (app *miniApp) historyPage(request *http.Request, owner int64, offset int) (any, error) {
	source := request.URL.Query().Get("source")
	if source != "" && source != "all" && source != "mini" && source != "bot" {
		return nil, miniInvalid
	}
	botLimit := 0
	if app.botHistoryEnabled() && source != "mini" {
		botLimit = app.bot.history.perChatCap
	}
	rows, err := app.db.QueryContext(request.Context(), `WITH recent_bot AS (
		SELECT id,value FROM download_history WHERE chat_id=? ORDER BY id DESC LIMIT ?
	) SELECT 'mini' AS origin,rowid AS seq,value,julianday(json_extract(value,'$.created')) AS stamp
		FROM mini_tasks WHERE owner=? AND ?
		UNION ALL SELECT 'bot',id,value,julianday(json_extract(value,'$.at')) FROM recent_bot
		ORDER BY stamp DESC,origin DESC,seq DESC LIMIT ? OFFSET ?`, owner, botLimit, owner, source != "bot", miniPageSize+1, offset)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := []any{}
	for rows.Next() {
		var origin string
		var sequence int64
		var value []byte
		var stamp float64
		if err := rows.Scan(&origin, &sequence, &value, &stamp); err != nil {
			return nil, err
		}
		if origin == "mini" {
			var task miniTask
			if err := json.Unmarshal(value, &task); err != nil {
				return nil, err
			}
			items = append(items, struct {
				Origin string `json:"origin"`
				miniTask
			}{origin, task})
			continue
		}
		var entry downloadHistoryEntry
		if err := json.Unmarshal(value, &entry); err != nil {
			return nil, err
		}
		record := miniBotRecord{ID: fmt.Sprintf("bot-%d", sequence), Origin: origin, Created: entry.At,
			Status: botHistoryStatus(entry), DurationMS: entry.DurationMS}
		switch entry.MediaType {
		case mediaTypeSong, mediaTypeAlbum, mediaTypeArtist, mediaTypeMusicVideo, mediaTypePlaylist, mediaTypeStation:
			record.MediaType = entry.MediaType
			if miniID.MatchString(entry.MediaID) || (entry.MediaType == mediaTypePlaylist && miniPlaylistID.MatchString(entry.MediaID)) {
				record.MediaID = entry.MediaID
			}
		}
		items = append(items, record)
	}
	return map[string]any{"items": items[:min(len(items), miniPageSize)], "more": len(items) > miniPageSize}, rows.Err()
}

type chatHistoryRecord struct {
	downloadHistoryEntry
	origin string
	status string
}

func (bot *TelegramBot) chatHistory(chatID int64) []chatHistoryRecord {
	var records []chatHistoryRecord
	for _, entry := range bot.history.Entries(chatID) {
		records = append(records, chatHistoryRecord{entry, "Bot", botHistoryStatus(entry)})
	}
	if chatID <= 0 || bot.store == nil {
		return records
	}
	tasks, err := miniRows[miniTask](bot.store.db, `SELECT value FROM mini_tasks WHERE owner=?
		AND status IN ('succeeded','partial','failed','cancelled','needs_confirmation')
		ORDER BY julianday(json_extract(value,'$.created')) DESC,rowid DESC LIMIT ?`, chatID, bot.history.perChatCap)
	if err != nil {
		logErrorf("read mini task history: %v", err)
		return records
	}
	for _, task := range tasks {
		entry := downloadHistoryEntry{MediaType: task.Source.Kind, MediaID: task.Source.ID, At: task.Created, Result: task.Status, Success: task.Status == "succeeded"}
		records = append(records, chatHistoryRecord{entry, "Mini App", task.Status})
	}
	sort.SliceStable(records, func(left, right int) bool { return records[left].At.After(records[right].At) })
	return records[:min(len(records), bot.history.perChatCap)]
}
