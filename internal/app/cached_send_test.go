package app

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

var embeddedAlac = ChatDownloadSettings{Format: telegramFormatAlac, EmbedLyrics: true, EmbedCover: true}

func newCachedSendBot(t *testing.T, handler http.HandlerFunc) *TelegramBot {
	t.Helper()
	bot := newAPICallTestBot(t, handler)
	bot.cache = map[string]CachedAudio{}
	bot.docCache = map[string]CachedDocument{}
	bot.maxFileBytes = 1 << 30
	return bot
}

func TestCachedSendKeepsTheCacheUnlessTheFileIsGone(t *testing.T) {
	const rejected = `{"ok":false,"error_code":%d,"description":%q,"parameters":{"retry_after":1}}`
	for _, scenario := range []struct {
		name               string
		failures           int32
		status             int
		body               string
		wantSent, wantKept bool
	}{
		{"rate limited once", 1, 429, fmt.Sprintf(rejected, 429, "Too Many Requests: retry after 1"), true, true},
		{"server error once", 1, 502, "bad gateway", true, true},
		{"chat not found", 99, 400, fmt.Sprintf(rejected, 400, "Bad Request: chat not found"), false, true},
		{"file gone", 99, 400, fmt.Sprintf(rejected, 400, "Bad Request: wrong file identifier/HTTP URL specified"), false, false},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			t.Parallel()
			var calls atomic.Int32
			bot := newCachedSendBot(t, func(w http.ResponseWriter, _ *http.Request) {
				if calls.Add(1) <= scenario.failures {
					w.WriteHeader(scenario.status)
					fmt.Fprint(w, scenario.body)
					return
				}
				writeFakeTelegramResult(w, map[string]any{"message_id": 7})
			})
			bot.storeCachedAudio("77", CachedAudio{FileID: "F", FileSize: 10, Format: telegramFormatAlac, CreatedAt: time.Now()})
			sent := bot.trySendCachedTrack(context.Background(), 1, 0, "77", embeddedAlac)
			_, kept := bot.getCachedAudio("77", bot.maxFileBytes, telegramFormatAlac, "")
			if sent != scenario.wantSent || kept != scenario.wantKept {
				t.Fatalf("sent=%t kept=%t after %d calls, want sent=%t kept=%t", sent, kept, calls.Load(), scenario.wantSent, scenario.wantKept)
			}
		})
	}
}

func TestCachedSendStopsWaitingWithItsContext(t *testing.T) {
	bot := newCachedSendBot(t, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusTooManyRequests)
		fmt.Fprint(w, `{"ok":false,"error_code":429,"description":"Too Many Requests: retry after 60","parameters":{"retry_after":60}}`)
	})
	bot.storeCachedAudio("77", CachedAudio{FileID: "F", FileSize: 10, Format: telegramFormatAlac, CreatedAt: time.Now()})
	previous := cachedSendHandlerWait
	cachedSendHandlerWait = 50 * time.Millisecond
	t.Cleanup(func() { cachedSendHandlerWait = previous })
	ctx, cancel := bot.cachedSendHandlerContext()
	defer cancel()
	started := time.Now()
	if bot.trySendCachedTrack(ctx, 1, 0, "77", embeddedAlac) {
		t.Fatal("reported as sent")
	}
	if elapsed := time.Since(started); elapsed > 10*time.Second {
		t.Fatalf("waited %s", elapsed)
	}
	if _, kept := bot.getCachedAudio("77", bot.maxFileBytes, telegramFormatAlac, ""); !kept {
		t.Fatal("the cached file was forgotten")
	}
}

func TestAACTypesAreCachedSeparately(t *testing.T) {
	withConfigForTest(t, func() { Config.AacType = "aac-lc" })
	bot := newCachedSendBot(t, func(http.ResponseWriter, *http.Request) {})
	fileID := func(aacType string) string {
		entry, _ := bot.getCachedAudio("77", bot.maxFileBytes, telegramFormatAac, aacType)
		return entry.FileID
	}
	bot.storeCachedAudio("77", CachedAudio{FileID: "legacy", FileSize: 10, Format: telegramFormatAac})
	if fileID("aac-lc") != "legacy" || fileID("aac-binaural") != "" {
		t.Fatalf("legacy entry: aac-lc=%q aac-binaural=%q", fileID("aac-lc"), fileID("aac-binaural"))
	}
	bot.storeCachedAudio("77", CachedAudio{FileID: "binaural", FileSize: 10, Format: telegramFormatAac, AACType: "aac-binaural"})
	if fileID("aac-lc") != "legacy" || fileID("aac-binaural") != "binaural" || fileID("aac-downmix") != "" {
		t.Fatal("the AAC types are mixed up")
	}
	bot.deleteCachedAudio("77", CachedAudio{Format: telegramFormatAac, AACType: "aac-binaural"})
	if fileID("aac-lc") != "legacy" || fileID("aac-binaural") != "" {
		t.Fatal("deleting one AAC type affected another")
	}
}

func TestArchiveCaptionKeepsTheAACType(t *testing.T) {
	caption := appendArchiveAudioCaption("Song", "77", telegramFormatAac, "aac-binaural", "us")
	if meta, ok := parseArchiveAudioCaption(caption); !ok || meta.AACType != "aac-binaural" || meta.TrackID != "77" {
		t.Fatalf("parsed %+v from %q", meta, caption)
	}
	if caption := appendArchiveAudioCaption("Song", "77", telegramFormatAlac, "aac-lc", "us"); strings.Contains(caption, "aac=") {
		t.Fatalf("an AAC type on a file of another format: %q", caption)
	}
}

func TestOriginalCoverWithoutArtworkIsAnError(t *testing.T) {
	cfg := Config
	cfg.CoverFormat = "original"
	if _, err := writeCoverWithConfig(t.TempDir(), "cover", "", &cfg); err == nil {
		t.Fatal("expected an error")
	}
}
