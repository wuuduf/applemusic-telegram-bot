package app

import (
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

// interruptable lets a test take the fake Bot API down.
func (f *fakeTelegram) interruptable() *atomic.Bool {
	down := &atomic.Bool{}
	serve := f.server.Config.Handler
	f.server.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if down.Load() {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		serve.ServeHTTP(w, r)
	})
	return down
}

// Compose starts the bot and its Bot API server together, so the first
// requests of a runtime often fail.
func TestRecoveredTaskWaitsForTheBotAPI(t *testing.T) {
	for _, dropPending := range []bool{true, false} {
		name := "keep pending updates"
		if dropPending {
			name = "drop pending updates"
		}
		t.Run(name, func(t *testing.T) {
			env := newE2EEnv(t, func() { Config.TelegramDropPendingUpdatesOnStart = &dropPending })
			const songID = "1440000001"
			env.downloads.hold(songID)
			first := env.start()
			env.telegram.sendText(e2eUserID, e2eSongURL(songID))
			env.downloads.waitFor(t, "the download to start", func(started []string, _ map[string][]error) bool {
				return countOf(started, songID) == 1
			})
			first.stop()
			env.downloads.releaseAll()

			down := env.telegram.interruptable()
			// More failed starts than a task may be interrupted.
			for range maxRecoveredRequestAttempts + 1 {
				down.Store(true)
				bot := newTelegramBot(e2eBotToken, "apple-test-token", false)
				loopDone := bot.startRuntimeLoop()
				time.Sleep(100 * time.Millisecond)
				if bot.telegramReady() || bot.trackedRequestCount() != 1 {
					t.Fatalf("while the API is down: ready=%t tracked=%d, want the task to wait", bot.telegramReady(), bot.trackedRequestCount())
				}
				bot.shutdownRuntime(loopDone)
			}
			if started, _, _ := env.downloads.snapshot(); countOf(started, songID) != 1 {
				t.Fatalf("the task ran without a Bot API: %v", started)
			}

			down.Store(false)
			second := env.start()
			second.waitIdle(t, env.telegram)
			calls, _, _ := env.telegram.snapshot()
			if uploads := uploadedAudio(calls); len(uploads) != 1 {
				t.Fatalf("the recovered task was not delivered:\n%s", describeCalls(calls))
			}
		})
	}
}

func TestLostBotAPIDoesNotUseUpRecoveryAttempts(t *testing.T) {
	bot := &TelegramBot{activeRequests: map[string]telegramPersistedRequest{
		"a": {RequestID: "a", State: "running", Attempts: 2},
		"b": {RequestID: "b", State: "running", Attempts: 2},
	}}
	bot.finishRequest("a", true)
	bot.apiLost.Store(true)
	bot.finishRequest("b", true)
	if a, b := bot.activeRequests["a"].Attempts, bot.activeRequests["b"].Attempts; a != 2 || b != 1 {
		t.Fatalf("attempts = %d and %d, want 2 (crash) and 1 (API lost)", a, b)
	}
}

func TestHealthzReportsStalePolling(t *testing.T) {
	bot := &TelegramBot{pollClient: &http.Client{Timeout: 75 * time.Second}}
	for _, scenario := range []struct {
		lastPoll time.Duration
		want     int
	}{
		{time.Minute, http.StatusOK},
		{10 * time.Minute, http.StatusServiceUnavailable},
	} {
		bot.lastPollAt.Store(time.Now().Add(-scenario.lastPoll).UnixNano())
		recorder := httptest.NewRecorder()
		bot.serveHealthzHTTP(recorder, httptest.NewRequest(http.MethodGet, "/healthz", nil))
		if recorder.Code != scenario.want {
			t.Errorf("last poll %s ago: status %d, want %d", scenario.lastPoll, recorder.Code, scenario.want)
		}
	}
}

func TestUnauthorizedRepliesDoNotFloodGroups(t *testing.T) {
	var replies atomic.Int32
	bot := newAPICallTestBot(t, func(w http.ResponseWriter, _ *http.Request) {
		replies.Add(1)
		writeFakeTelegramResult(w, map[string]any{"message_id": 1})
	})
	withConfigForTest(t, func() { Config.TelegramAllowedChatIDs = []int64{-100777} })
	bot.allowedChats = map[int64]bool{-100777: true}
	for _, scenario := range []struct {
		chatType, text string
		want           int32
	}{
		{"supergroup", "good morning", 0},
		{"supergroup", e2eSongURL("1440000001"), 1},
		{"private", "good morning", 1},
	} {
		replies.Store(0)
		bot.handleMessage(&Message{MessageID: 1, From: &User{ID: 5}, Chat: Chat{ID: 5, Type: scenario.chatType}, Text: scenario.text})
		if got := replies.Load(); got != scenario.want {
			t.Errorf("%s %q: %d replies, want %d", scenario.chatType, scenario.text, got, scenario.want)
		}
	}
}
