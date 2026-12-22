package app

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/wuuduf/applemusic-telegram-bot/utils/task"
)

// albumDownload runs the real track stage over three tracks. Only the ones in
// present are already on disk; the others have no manifest and fail.
func albumDownload(t *testing.T, dir string, present ...string) func(*DownloadSession) error {
	t.Helper()
	return func(session *DownloadSession) error {
		session.Config.SongFileFormat = "{SongNumer}"
		session.Config.EmbedLrc = false
		session.Config.SaveLrcFile = false
		for _, name := range present {
			if err := os.WriteFile(filepath.Join(dir, name), []byte("audio"), 0o600); err != nil {
				return err
			}
		}
		tracks := []task.Track{}
		for index, id := range []string{"11", "12", "13"} {
			tracks = append(tracks, task.Track{ID: id, PreID: "123", TaskNum: index + 1, SaveDir: dir})
		}
		downloadSelectedTracksStage(session, tracks, "123", []int{1, 2, 3}, "token", "")
		return nil
	}
}

func TestIncompleteZipIsReportedAndNotCached(t *testing.T) {
	settings := ChatDownloadSettings{Format: telegramFormatAlac, EmbedLyrics: true, EmbedCover: true}
	for _, scenario := range []struct {
		name    string
		present []string
		partial bool
		notice  string
	}{
		{"complete", []string{"01.m4a", "02.m4a", "03.m4a"}, false, ""},
		{"incomplete", []string{"01.m4a"}, true, "Incomplete: 1 of 3 tracks succeeded, 2 failed."},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			env := newE2EEnv(t, nil)
			bot := env.start().bot
			download := albumDownload(t, t.TempDir(), scenario.present...)
			if !bot.runDownloadWithContextResult(context.Background(), e2eChatID, download, false, false, 0, settings, transferModeZip, mediaTypeAlbum, "123", "us") {
				t.Fatal("the ZIP was not delivered")
			}
			history := bot.history.Entries(e2eChatID)
			if len(history) != 1 || !history[0].Success || history[0].Partial != scenario.partial {
				t.Fatalf("history = %+v, want partial=%t", history, scenario.partial)
			}
			wantStatus := "succeeded"
			if scenario.partial {
				wantStatus = "partial"
			}
			if status := botHistoryStatus(history[0]); status != wantStatus {
				t.Fatalf("history status = %q, want %q", status, wantStatus)
			}
			_, cached := bot.getCachedDocument(bot.bundleZipCacheKey(mediaTypeAlbum, "123", settings))
			if cached == scenario.partial {
				t.Fatalf("ZIP cached = %t with partial=%t", cached, scenario.partial)
			}
			calls, _, _ := env.telegram.snapshot()
			if texts := describeCalls(calls); strings.Contains(texts, "Incomplete") != scenario.partial || !strings.Contains(texts, scenario.notice) {
				t.Fatalf("unexpected notice, want %q in:\n%s", scenario.notice, texts)
			}
		})
	}
}

// Without a media-user-token the bot can never download music videos, so an
// album with one is complete once its songs have arrived.
func TestVideosThatCannotBeDownloadedAreNotMissing(t *testing.T) {
	settings := ChatDownloadSettings{Format: telegramFormatAlac, EmbedLyrics: true, EmbedCover: true}
	env := newE2EEnv(t, nil)
	bot := env.start().bot
	dir := t.TempDir()
	songs := albumDownload(t, dir, "01.m4a", "02.m4a", "03.m4a")
	download := func(session *DownloadSession) error {
		if err := songs(session); err != nil {
			return err
		}
		ripTrack(session, &task.Track{ID: "14", PreID: "123", Type: "music-videos", TaskNum: 4, SaveDir: dir}, "token", "")
		if session.Counter.Error != 1 {
			t.Errorf("the video was not counted as an error: %+v", session.Counter)
		}
		return nil
	}
	if !bot.runDownloadWithContextResult(context.Background(), e2eChatID, download, false, false, 0, settings, transferModeZip, mediaTypeAlbum, "123", "us") {
		t.Fatal("the ZIP was not delivered")
	}
	if history := bot.history.Entries(e2eChatID); len(history) != 1 || history[0].Partial {
		t.Fatalf("history = %+v, want a complete delivery", history)
	}
	if _, cached := bot.getCachedDocument(bot.bundleZipCacheKey(mediaTypeAlbum, "123", settings)); !cached {
		t.Fatal("the ZIP was not cached")
	}
}

func TestAlbumRefreshDropsTheDocumentsOfItsSongs(t *testing.T) {
	settings := ChatDownloadSettings{Format: telegramFormatAlac, EmbedLyrics: true, EmbedCover: true}
	env := newE2EEnv(t, nil)
	bot := env.start().bot
	options := miniOptions{Format: telegramFormatAlac, EmbedLyrics: true, EmbedCover: true}
	for _, id := range []string{"11", "99"} {
		bot.storeCachedDocument(miniDocumentKey(options, id), CachedDocument{FileID: "old", FileSize: 1})
	}
	dir := t.TempDir()
	download := func(session *DownloadSession) error {
		path := filepath.Join(dir, "01.m4a")
		if err := os.WriteFile(path, []byte("audio"), 0o600); err != nil {
			return err
		}
		session.recordDownloadedFile(path, AudioMeta{TrackID: "11", Format: telegramFormatAlac})
		return nil
	}
	if !bot.runDownloadWithContextResult(context.Background(), e2eChatID, download, false, true, 0, settings, transferModeZip, mediaTypeAlbum, "123", "us") {
		t.Fatal("the ZIP was not delivered")
	}
	if _, ok := bot.getCachedDocument(miniDocumentKey(options, "11")); ok {
		t.Fatal("the old document of a refreshed song is still cached")
	}
	if _, ok := bot.getCachedDocument(miniDocumentKey(options, "99")); !ok {
		t.Fatal("the document of another song was dropped")
	}
}

func TestAlbumCollectionSummaryNamesIncompleteAlbums(t *testing.T) {
	complete := albumCollectionDownloadResult{Total: 1}
	complete.addAlbum("Whole", collectionDelivery{Sent: 3})
	if complete.summary("All LPs") != "" || complete.partial() || complete.taskResult("lp") != "success(lp)" {
		t.Fatalf("a complete collection is reported as incomplete: %+v", complete)
	}

	result := albumCollectionDownloadResult{Total: 14, Failed: 1}
	result.addAlbum("Whole", collectionDelivery{Sent: 3})
	for range 12 {
		result.addAlbum("Broken", collectionDelivery{Sent: 9, Missing: 1})
	}
	summary := result.summary("All LPs")
	for _, want := range []string{"success=13/14, failed=1", "missing tracks (12)", "Broken (9/10)", "... and 2 more"} {
		if !strings.Contains(summary, want) {
			t.Errorf("summary lacks %q:\n%s", want, summary)
		}
	}
	if strings.Contains(summary, "Whole") || !result.partial() {
		t.Errorf("unexpected summary:\n%s", summary)
	}
}
