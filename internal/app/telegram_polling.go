package app

import (
	"context"
	"fmt"
	"net/http"
	"time"
)

// telegramReady reports whether the Bot API has answered since the runtime
// started.
func (b *TelegramBot) telegramReady() bool {
	if b.apiReady == nil {
		return true
	}
	select {
	case <-b.apiReady:
		return true
	default:
		return false
	}
}

func (b *TelegramBot) waitTelegramReady(ctx context.Context) error {
	if b.apiReady == nil {
		return nil
	}
	select {
	case <-b.apiReady:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// markTelegramReady lets the queued tasks start.
func (b *TelegramBot) markTelegramReady() {
	if b.apiReady == nil {
		return
	}
	b.apiReadyOnce.Do(func() {
		close(b.apiReady)
		b.queueMu.Lock()
		if b.queueCond != nil {
			b.queueCond.Broadcast()
		}
		b.queueMu.Unlock()
	})
}

// pollingStale reports that no getUpdates call has succeeded for so long that
// the bot cannot be receiving messages.
func (b *TelegramBot) pollingStale(now time.Time) bool {
	last := b.lastPollAt.Load()
	if last == 0 {
		return false
	}
	pollTimeout := defaultTelegramPollTimeout
	if b.pollClient != nil {
		pollTimeout = max(pollTimeout, b.pollClient.Timeout)
	}
	// Two long polls may end in a timeout.
	return now.Sub(time.Unix(0, last)) > 2*pollTimeout+30*time.Second
}

// clearWebhookOnStart removes the webhook and, if configured, the updates that
// piled up while the bot was offline. Polling must not start before that drop
// has worked, so it is retried; otherwise one failed attempt is enough, since
// polling reports a leftover webhook itself. It reports whether to poll.
func (b *TelegramBot) clearWebhookOnStart() bool {
	for attempt := 1; ; attempt++ {
		err := b.deleteWebhookOnStart()
		if err == nil {
			b.markTelegramReady()
			return true
		}
		if b.isShuttingDown() {
			return false
		}
		logErrorf("startup deleteWebhook failed (attempt %d): %v", attempt, err)
		if !dropPendingUpdatesOnStart() {
			return true
		}
		if attempt >= b.getUpdatesRestartThreshold() {
			b.apiLost.Store(true)
			return false
		}
		wait := b.getUpdatesErrorSleep()
		if retryAfter, ok := parseTelegramRetryAfter(err); ok {
			wait = retryAfter
		}
		if sleepWithContext(b.shutdownContext(), wait) != nil {
			return false
		}
	}
}

func (b *TelegramBot) loop() {
	b.lastPollAt.Store(time.Now().UnixNano())
	if !b.clearWebhookOnStart() {
		return
	}
	offset := 0
	lastConflictHint := time.Time{}
	consecutiveErrors := 0
	dispatcher := newUpdateDispatcher(b.shutdownContext(), telegramUpdateConcurrency(), b.dispatchUpdateSafely)
	defer func() {
		if !dispatcher.Close(defaultTelegramUpdateDrainWait) {
			logErrorf("telegram update handlers did not finish before shutdown deadline")
		}
	}()
	for {
		if b.isShuttingDown() {
			return
		}
		updates, err := b.getUpdates(offset)
		if err != nil {
			if b.isShuttingDown() {
				return
			}
			consecutiveErrors++
			logErrorf("getUpdates error (consecutive=%d): %v", consecutiveErrors, err)
			if threshold := b.getUpdatesRestartThreshold(); threshold > 0 && consecutiveErrors >= threshold {
				logErrorf("getUpdates hit %d consecutive errors; restarting bot runtime", consecutiveErrors)
				b.apiLost.Store(true)
				return
			}
			backoff, reason := b.getUpdatesBackoff(err)
			if reason == "conflict" {
				if lastConflictHint.IsZero() || time.Since(lastConflictHint) > 30*time.Second {
					logWarnf("Hint: 409 Conflict means another getUpdates consumer is active (another bot process) or webhook is set. Keep only one bot instance and clear webhook if needed.")
					lastConflictHint = time.Now()
				}
			} else if reason == "retry_after" {
				logErrorf("getUpdates rate limited; retry after %s", backoff.Round(time.Second))
			}
			if backoff <= 0 {
				backoff = b.getUpdatesErrorSleep()
			}
			if err := sleepWithContext(b.shutdownContext(), backoff); err != nil {
				return
			}
			continue
		}
		consecutiveErrors = 0
		b.lastPollAt.Store(time.Now().UnixNano())
		b.markTelegramReady()
		next, accepted := dispatcher.submitPolled(updates, offset)
		if !accepted {
			return
		}
		offset = next
	}
}

func (d *updateDispatcher) submitPolled(updates []Update, offset int) (int, bool) {
	if len(updates) == 0 {
		return offset, true
	}
	d.metrics.updatesReceived.Add(uint64(len(updates)))
	next := offset
	seen := make(map[int]bool, len(updates))
	fresh := updates[:0]
	for _, update := range updates {
		if update.UpdateID < offset || seen[update.UpdateID] {
			continue
		}
		seen[update.UpdateID] = true
		fresh = append(fresh, update)
		next = max(next, update.UpdateID+1)
	}
	d.metrics.updatesDuplicate.Add(uint64(len(updates) - len(fresh)))
	if !d.SubmitBatch(fresh) {
		return offset, false
	}
	return next, true
}

func updateReplyContext(upd Update) (int64, int) {
	if upd.Message != nil {
		return upd.Message.Chat.ID, upd.Message.MessageID
	}
	if upd.CallbackQuery != nil && upd.CallbackQuery.Message != nil {
		return upd.CallbackQuery.Message.Chat.ID, upd.CallbackQuery.Message.MessageID
	}
	return 0, 0
}

func (b *TelegramBot) dispatchUpdate(upd Update) {
	if upd.Message != nil {
		b.handleMessage(upd.Message)
		return
	}
	if upd.CallbackQuery != nil {
		b.handleCallback(upd.CallbackQuery)
		return
	}
	if upd.InlineQuery != nil {
		b.handleInlineQuery(upd.InlineQuery)
	}
}

func (b *TelegramBot) dispatchUpdateSafely(upd Update) {
	scope := fmt.Sprintf("telegram update handler update_id=%d", upd.UpdateID)
	runWithRecovery(scope, func(_ error) {
		chatID, replyToID := updateReplyContext(upd)
		if chatID != 0 {
			_ = b.sendMessageWithReply(chatID, "任务异常已记录，已自动跳过并继续后续任务。", nil, replyToID)
		}
	}, func() {
		b.dispatchUpdate(upd)
	})
}

var deleteWebhookErrorText = telegramErrorText(
	telegramFailedBody("deleteWebhook"),
	telegramErrorDescription("deleteWebhook"),
)

func dropPendingUpdatesOnStart() bool {
	option := Config.TelegramDropPendingUpdatesOnStart
	return option == nil || *option
}

func (b *TelegramBot) deleteWebhookOnStart() error {
	payload := map[string]any{
		"drop_pending_updates": dropPendingUpdatesOnStart(),
	}
	_, err := callTelegramJSON[telegramNoResult](b.operationContext(), b, "deleteWebhook", payload, deleteWebhookErrorText)
	if apiErr, ok := asTelegramAPIError(err); ok && apiErr.StatusCode == http.StatusOK && !apiErr.Decoded {
		// An HTTP 200 without a Bot API envelope counts as success.
		return nil
	}
	return err
}
