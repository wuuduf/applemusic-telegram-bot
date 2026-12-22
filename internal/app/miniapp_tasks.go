package app

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
)

type miniSource struct {
	Kind       string `json:"kind"`
	ID         string `json:"id"`
	Storefront string `json:"storefront"`
	Revision   string `json:"revision"`
}

type miniSelection struct {
	Source   miniSource  `json:"source"`
	TrackIDs []string    `json:"trackIds"`
	Options  miniOptions `json:"options"`
}

type miniItem struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	Status    string `json:"status"`
	Reason    string `json:"reason,omitempty"`
	MessageID int    `json:"messageId,omitempty"`
}

type miniTask struct {
	ID      string      `json:"id"`
	Parent  string      `json:"parent,omitempty"`
	Created time.Time   `json:"created"`
	Album   miniCard    `json:"album"`
	Source  miniSource  `json:"source"`
	Options miniOptions `json:"options"`
	Status  string      `json:"status"`
	Items   []miniItem  `json:"items"`
}

func (app *miniApp) readTask(owner int64, id string) (miniTask, error) {
	var result miniTask
	var value []byte
	err := app.db.QueryRow("SELECT value FROM mini_tasks WHERE owner=? AND id=?", owner, id).Scan(&value)
	if errors.Is(err, sql.ErrNoRows) {
		return result, miniNotFound
	}
	if err != nil {
		return result, err
	}
	err = json.Unmarshal(value, &result)
	return result, err
}

func (app *miniApp) task(request *http.Request, owner int64) (any, error) {
	return app.readTask(owner, request.PathValue("id"))
}

func (app *miniApp) tasks(request *http.Request, owner int64) (any, error) {
	if ids := request.URL.Query()["id"]; len(ids) > 0 {
		if len(ids) > 100 {
			return nil, miniInvalid
		}
		encoded, err := json.Marshal(ids)
		if err != nil {
			return nil, err
		}
		return miniRows[miniTask](app.db, `SELECT value FROM mini_tasks WHERE owner=? AND id IN (SELECT value FROM json_each(?))`, owner, string(encoded))
	}
	offset, err := miniOffset(request)
	if err != nil {
		return nil, err
	}
	return app.historyPage(request, owner, offset)
}

func (app *miniApp) existing(owner int64, key, digest string) (*miniTask, error) {
	var prior string
	var data []byte
	err := app.db.QueryRow("SELECT digest,value FROM mini_tasks WHERE owner=? AND request_key=?", owner, key).Scan(&prior, &data)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if prior != digest {
		return nil, miniError{409, "此请求已用于其他任务。请重新确认选曲。", 0}
	}
	var task miniTask
	err = json.Unmarshal(data, &task)
	return &task, err
}

func (app *miniApp) create(request *http.Request, owner int64) (any, error) {
	key := strings.TrimSpace(request.Header.Get("Idempotency-Key"))
	if key == "" || len(key) > 128 {
		return nil, miniInvalid
	}
	parent := request.PathValue("id")
	var selection miniSelection
	if parent == "" {
		if miniDecode(request, &selection) != nil {
			return nil, miniInvalid
		}
	} else {
		if request.ContentLength != 0 && miniDecode(request, &struct{}{}) != nil {
			return nil, miniInvalid
		}
		prior, err := app.readTask(owner, parent)
		if err != nil {
			return nil, err
		}
		if prior.Status != "partial" && prior.Status != "failed" && prior.Status != "needs_confirmation" {
			return nil, miniError{409, "当前任务没有可以重试的失败项。", 0}
		}
		selection.Source, selection.Options = prior.Source, prior.Options
		for _, item := range prior.Items {
			if item.Status == "failed" {
				selection.TrackIDs = append(selection.TrackIDs, item.ID)
			}
		}
		if len(selection.TrackIDs) == 0 {
			return nil, miniError{409, "当前任务没有可以重试的失败项。", 0}
		}
	}
	source := selection.Source
	if source.Kind != "album" || !miniStore.MatchString(source.Storefront) || !miniID.MatchString(source.ID) || !selection.Options.valid() || len(selection.TrackIDs) == 0 {
		return nil, miniInvalid
	}
	encoded, err := json.Marshal(selection)
	if err != nil {
		return nil, err
	}
	digest := miniDigest(parent + ":" + string(encoded))
	if existing, err := app.existing(owner, key, digest); err != nil || existing != nil {
		return existing, err
	}
	if !app.allowed[source.Storefront+":"+source.ID] {
		return nil, miniError{403, "这张专辑未开放私聊交付。", 0}
	}
	album, err := app.album(request.Context(), source.Storefront, source.ID)
	if err != nil {
		return nil, err
	}
	if album.Revision != source.Revision {
		return nil, miniError{409, "专辑内容有变化，请重新打开专辑后选曲。", 0}
	}
	available := make(map[string]miniTrack)
	for _, track := range album.Tracks {
		if track.Available {
			available[track.ID] = track
		}
	}
	task := miniTask{ID: rand.Text(), Parent: parent, Created: time.Now().UTC(), Album: album.miniCard, Source: source, Options: selection.Options, Status: "queued"}
	for _, id := range selection.TrackIDs {
		track, ok := available[id]
		if !ok {
			return nil, miniInvalid
		}
		delete(available, id)
		task.Items = append(task.Items, miniItem{ID: id, Name: track.Name, Status: "queued"})
	}
	app.mu.Lock()
	defer app.mu.Unlock()
	if existing, err := app.existing(owner, key, digest); err != nil || existing != nil {
		return existing, err
	}
	if !app.permitted(owner) {
		return nil, miniForbidden
	}
	if ok, _ := app.bot.resourceGuard.allow(); !ok {
		return nil, miniBusy
	}
	value, err := json.Marshal(task)
	if err != nil {
		return nil, err
	}
	limiter := app.bot.userLimiter
	var next *userBucket
	if limiter != nil && limiter.enabled && !app.bot.isAdminUser(owner) {
		limiter.mu.Lock()
		defer limiter.mu.Unlock()
		var wait time.Duration
		next, wait, _ = limiter.nextChargeLocked(owner)
		if next == nil {
			return nil, miniError{429, "当前额度不足，请稍后重试。", max(1, int(math.Ceil(wait.Seconds())))}
		}
	}
	tx, err := app.db.BeginTx(request.Context(), nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if _, err = tx.Exec(`INSERT INTO mini_tasks(id,owner,request_key,digest,status,value) VALUES(?,?,?,?,?,?)`, task.ID, owner, key, digest, task.Status, string(value)); err != nil {
		return nil, err
	}
	if next != nil {
		if err := limiter.saveBucketLocked(tx, owner, next); err != nil {
			return nil, err
		}
	}
	if !app.bot.trySendDownloadRequest(app.taskRequest(owner, task)) {
		return nil, miniBusy
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	if next != nil {
		limiter.buckets[owner] = next
	}
	return task, nil
}

func (app *miniApp) taskRequest(owner int64, task miniTask) *downloadRequest {
	return &downloadRequest{
		chatID: owner, mediaType: mediaTypeAlbum, mediaID: task.Source.ID, storefront: task.Source.Storefront, taskType: telegramTaskDownload,
		run: func(_ *TelegramBot, ctx context.Context) error {
			if err := app.execute(ctx, owner, task.ID); err != nil {
				appendRuntimeErrorLogf("Mini App task %s: %v", task.ID, err)
			}
			return nil
		},
	}
}

func (app *miniApp) save(owner int64, task *miniTask) error {
	value, err := json.Marshal(task)
	if err != nil {
		return err
	}
	_, err = app.db.Exec("UPDATE mini_tasks SET status=?,value=? WHERE id=? AND owner=?", task.Status, string(value), task.ID, owner)
	return err
}

func (app *miniApp) cancelTask(request *http.Request, owner int64) (any, error) {
	app.mu.Lock()
	defer app.mu.Unlock()
	task, err := app.readTask(owner, request.PathValue("id"))
	if err != nil {
		return nil, err
	}
	switch task.Status {
	case "queued":
		task.finish(true)
	case "running", "delivering":
		task.Status = "cancel_requested"
		if cancel := app.running[task.ID]; cancel != nil {
			cancel()
		}
	default:
		return task, nil
	}
	return task, app.save(owner, &task)
}

func (task *miniTask) finish(cancelled bool) {
	var sent, unknown int
	for index := range task.Items {
		item := &task.Items[index]
		switch item.Status {
		case "succeeded":
			sent++
		case "needs_confirmation", "delivering":
			item.Status = "needs_confirmation"
			item.Reason = "未收到明确回执，请先检查 Bot 私聊。"
			unknown++
		case "failed", "cancelled":
		default:
			if cancelled {
				item.Status = "cancelled"
			} else {
				item.Status = "failed"
				item.Reason = "处理已中断，文件未发送。"
			}
		}
	}
	switch {
	case unknown > 0:
		task.Status = "needs_confirmation"
	case sent == len(task.Items):
		task.Status = "succeeded"
	case cancelled:
		task.Status = "cancelled"
	case sent > 0:
		task.Status = "partial"
	default:
		task.Status = "failed"
	}
}

// miniTaskRetention is how long finished tasks stay in the history.
const miniTaskRetention = 180 * 24 * time.Hour

func (app *miniApp) pruneTasks(now time.Time) error {
	_, err := app.db.Exec(`DELETE FROM mini_tasks
		WHERE status IN ('succeeded','partial','failed','cancelled','needs_confirmation')
		AND julianday(json_extract(value,'$.created')) < julianday(?)`, now.Add(-miniTaskRetention).UTC().Format(time.RFC3339))
	return err
}

func (app *miniApp) restore() {
	if err := app.pruneTasks(time.Now()); err != nil {
		appendRuntimeErrorLogf("Mini App history cleanup: %v", err)
	}
	if err := app.restoreTasks(); err != nil {
		appendRuntimeErrorLogf("Mini App recovery: %v", err)
	}
}

func (app *miniApp) restoreTasks() error {
	rows, err := app.db.Query(`SELECT owner,id FROM mini_tasks WHERE status IN ('queued','running','delivering','cancel_requested') ORDER BY rowid`)
	if err != nil {
		return err
	}
	type pending struct {
		owner int64
		id    string
	}
	var tasks []pending
	for rows.Next() {
		var entry pending
		if err := rows.Scan(&entry.owner, &entry.id); err != nil {
			rows.Close()
			return err
		}
		tasks = append(tasks, entry)
	}
	if err := rows.Close(); err != nil {
		return err
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for _, entry := range tasks {
		task, err := app.readTask(entry.owner, entry.id)
		if err != nil {
			return err
		}
		if task.Status == "queued" && app.permitted(entry.owner) && app.allowed[task.Source.Storefront+":"+task.Source.ID] {
			if app.bot.tryQueueDownloadRequest(app.taskRequest(entry.owner, task), recoveryQueueSize) {
				continue
			}
		}
		task.finish(task.Status == "cancel_requested")
		if err := app.save(entry.owner, &task); err != nil {
			return err
		}
	}
	return nil
}

func (app *miniApp) execute(parent context.Context, owner int64, id string) error {
	app.mu.Lock()
	task, err := app.readTask(owner, id)
	if err != nil || task.Status != "queued" {
		app.mu.Unlock()
		return err
	}
	ctx, cancel := context.WithCancel(parent)
	app.running[id] = cancel
	task.Status = "running"
	err = app.save(owner, &task)
	app.mu.Unlock()
	defer func() {
		cancel()
		app.mu.Lock()
		delete(app.running, id)
		app.mu.Unlock()
	}()
	if err != nil {
		return err
	}
	defer func() {
		if failure := recover(); failure != nil {
			task.finish(ctx.Err() != nil)
			_ = app.save(owner, &task)
			panic(failure)
		}
	}()
	if app.permitted(owner) && app.allowed[task.Source.Storefront+":"+task.Source.ID] {
		err = app.process(ctx, owner, &task)
	}
	app.mu.Lock()
	task.finish(ctx.Err() != nil && parent.Err() == nil)
	saveErr := app.save(owner, &task)
	app.mu.Unlock()
	if saveErr != nil {
		return saveErr
	}
	if parent.Err() == nil && app.permitted(owner) {
		summary := map[string]string{"succeeded": "已发送到私聊", "partial": "部分曲目发送失败", "failed": "发送失败", "cancelled": "已取消", "needs_confirmation": "未收到回执，请检查私聊"}
		_ = app.bot.sendMessageWithReply(owner, "声屿 · "+summary[task.Status], app.button("查看任务", "?task="+id), 0)
	}
	return err
}

func (options miniOptions) downloadSettings() ChatDownloadSettings {
	return normalizeChatSettings(ChatDownloadSettings{Format: options.Format, EmbedLyrics: options.EmbedLyrics, EmbedCover: options.EmbedCover, EmbedInited: true, SettingsInited: true})
}

// miniDocumentKey is the cache key of a song sent as a document. The bot's own
// song cache holds audio messages, whose file_id cannot be sent as a document.
func miniDocumentKey(options miniOptions, songID string) string {
	return fmt.Sprintf("%s:%s|%s|mini", mediaTypeSong, songID, cacheProfileKey(options.downloadSettings()))
}

func (app *miniApp) prepareSong(ctx context.Context, source miniSource, options miniOptions, id, dir string) (string, error) {
	release, err := app.bot.acquireDownloadCore(ctx, mediaTypeSong, id)
	if err != nil {
		return "", err
	}
	defer release()
	settings := options.downloadSettings()
	session, err := app.bot.prepareTelegramDownloadSessionWithContext(ctx, true, true, settings, mediaTypeSong, nil)
	if err != nil {
		return "", err
	}
	session.Config.AlacSaveFolder = dir
	session.Config.AtmosSaveFolder = dir
	session.Config.AacSaveFolder = dir
	worker, err := app.bot.buildDownloadWorkerFn(mediaTypeSong, id, source.Storefront, transferModeOneByOne, "", "", "")
	if err != nil {
		return "", err
	}
	if err = worker(session); err != nil {
		return "", err
	}
	if len(session.LastDownloadedPaths) != 1 {
		return "", errNoFilesDownloaded
	}
	return session.LastDownloadedPaths[0], nil
}

func (app *miniApp) checkpoint(ctx context.Context, owner int64, task *miniTask, status string) error {
	app.mu.Lock()
	defer app.mu.Unlock()
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if !app.permitted(owner) {
		return miniForbidden
	}
	task.Status = status
	return app.save(owner, task)
}

func (app *miniApp) process(ctx context.Context, owner int64, task *miniTask) error {
	defer app.bot.cleanupTracker.beginTask()()
	workspace, err := os.MkdirTemp(os.Getenv("AMDL_TMPDIR"), app.bot.workspacePrefix())
	if err != nil {
		return err
	}
	defer os.RemoveAll(workspace)
	zipped := task.Options.Delivery == "zip"
	var paths []string
	for index := range task.Items {
		item := &task.Items[index]
		item.Status = "running"
		if err := app.checkpoint(ctx, owner, task, "running"); err != nil {
			return err
		}
		cacheKey := miniDocumentKey(task.Options, item.ID)
		if !zipped {
			if entry, ok := app.bot.getCachedDocument(cacheKey); ok {
				err := app.deliver(ctx, owner, task, task.Items[index:index+1], func(receipt *documentReceipt) error {
					return app.bot.sendDocumentByFileIDWithReceipt(ctx, owner, entry, 0, receipt)
				})
				if !errors.Is(err, errCachedFileGone) {
					if err != nil {
						return err
					}
					continue
				}
				app.bot.deleteCachedDocument(cacheKey)
			}
		}
		dir := filepath.Join(workspace, item.ID)
		if err := os.Mkdir(dir, 0700); err != nil {
			return err
		}
		path, err := app.prepare(ctx, task.Source, task.Options, item.ID, dir)
		if ctx.Err() != nil {
			return nil
		}
		relative, pathErr := filepath.Rel(dir, path)
		if err != nil || pathErr != nil || !filepath.IsLocal(relative) || relative == "." {
			item.Status, item.Reason = "failed", "曲目准备失败，请检查格式和可用性。"
			continue
		}
		if zipped {
			entry := filepath.Join(workspace, fmt.Sprintf("%03d - %s%s", index+1, sanitizeFileBaseName(item.Name), filepath.Ext(path)))
			if err := os.Rename(path, entry); err != nil {
				return err
			}
			paths = append(paths, entry)
			item.Status = "prepared"
			continue
		}
		if err := app.deliverFile(ctx, owner, task, task.Items[index:index+1], path, "", cacheKey); err != nil {
			return err
		}
		_ = os.RemoveAll(dir)
	}
	if !zipped || ctx.Err() != nil {
		return nil
	}
	if len(paths) == len(task.Items) {
		path, _, err := app.bot.createZipFromPaths(paths)
		if err == nil {
			defer os.Remove(path)
			return app.deliverFile(ctx, owner, task, task.Items, path, sanitizeFileBaseName(task.Album.Name)+".zip", "")
		}
	}
	for index := range task.Items {
		if task.Items[index].Status == "prepared" {
			task.Items[index].Status, task.Items[index].Reason = "failed", "未生成完整 ZIP，整包未发送。"
		}
	}
	return nil
}

func (app *miniApp) deliverFile(ctx context.Context, owner int64, task *miniTask, items []miniItem, path, name, cacheKey string) error {
	return app.deliver(ctx, owner, task, items, func(receipt *documentReceipt) error {
		return app.bot.sendDocumentWithReceipt(ctx, owner, path, name, 0, nil, cacheKey, receipt)
	})
}

// deliver sends one message and records the outcome for items. It returns
// errCachedFileGone, with the items back in progress, when send does.
func (app *miniApp) deliver(ctx context.Context, owner int64, task *miniTask, items []miniItem, send func(*documentReceipt) error) error {
	for index := range items {
		items[index].Status = "delivering"
	}
	if err := app.checkpoint(ctx, owner, task, "delivering"); err != nil {
		for index := range items {
			items[index].Status = "prepared"
		}
		return err
	}
	var receipt documentReceipt
	err := send(&receipt)
	if errors.Is(err, errCachedFileGone) {
		for index := range items {
			items[index].Status = "running"
		}
		return errCachedFileGone
	}
	rejection, decoded := asTelegramAPIError(err)
	rejected := decoded && rejection.Decoded && rejection.ErrorCode >= 400 && rejection.ErrorCode < 500
	for index := range items {
		item := &items[index]
		switch {
		case err == nil && receipt.messageID > 0:
			item.Status, item.MessageID = "succeeded", receipt.messageID
		case receipt.attempted && !rejected:
			item.Status = "needs_confirmation"
			item.Reason = "未收到明确回执，请先检查 Bot 私聊。"
		case ctx.Err() != nil:
			item.Status = "cancelled"
		case errors.Is(err, errTelegramFileTooLarge):
			item.Status, item.Reason = "failed", "文件超出大小限制，请减少曲目或更换格式。"
		default:
			item.Status, item.Reason = "failed", "发送失败，请确认可以接收 Bot 私聊。"
		}
	}
	return app.checkpoint(ctx, owner, task, "running")
}
