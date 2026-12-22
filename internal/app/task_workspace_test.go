package app

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	nethttp "github.com/wuuduf/applemusic-telegram-bot/utils/nethttp"
	"github.com/wuuduf/applemusic-telegram-bot/utils/task"
)

// localPaths lists everything below the download folders of env, except the
// save folders themselves.
func (env *e2eEnv) localPaths() []string {
	root := filepath.Join(env.dir, "downloads")
	paths := []string{}
	_ = filepath.WalkDir(root, func(path string, _ fs.DirEntry, err error) error {
		if err == nil && path != root && filepath.Dir(path) != root {
			paths = append(paths, path)
		}
		return nil
	})
	return paths
}

// saveTracks downloads the named tracks like a real task: into the folder the
// session was given.
func saveTracks(size int, ids ...string) func(*DownloadSession) error {
	return func(session *DownloadSession) error {
		dir := filepath.Join(session.Config.AlacSaveFolder, "Artist", "Album")
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(filepath.Join(dir, "cover.jpg"), []byte("cover"), 0o600); err != nil {
			return err
		}
		for _, id := range ids {
			path := filepath.Join(dir, id+".m4a")
			if err := os.WriteFile(path, []byte(strings.Repeat("a", size)), 0o600); err != nil {
				return err
			}
			session.recordDownloadedFile(path, AudioMeta{TrackID: id, Title: id, Performer: "Artist", AlbumName: "Album", GenreNames: []string{"Pop"}, DurationMillis: 1000, Format: telegramFormatAlac})
		}
		return nil
	}
}

func TestDownloadedFilesAreDeletedAfterTheTask(t *testing.T) {
	failing := func(session *DownloadSession) error {
		if err := saveTracks(10, "11")(session); err != nil {
			return err
		}
		return errors.New("wrapper unavailable")
	}
	panicking := func(session *DownloadSession) error {
		_ = saveTracks(10, "11")(session)
		panic("broken task")
	}
	for _, scenario := range []struct {
		name     string
		keep     bool
		mode     string
		download func(*DownloadSession) error
		want     bool // delivered
	}{
		{"song files", false, transferModeOneByOne, saveTracks(10, "11"), true},
		{"ZIP", false, transferModeZip, saveTracks(10, "11", "12"), true},
		{"failed download", false, transferModeZip, failing, false},
		{"panic", false, transferModeZip, panicking, false},
		{"kept by configuration", true, transferModeZip, saveTracks(10, "11"), true},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			env := newE2EEnv(t, func() { Config.TelegramKeepLocalFiles = scenario.keep })
			bot := env.start().bot
			mediaType := mediaTypeAlbum
			if scenario.mode == transferModeOneByOne {
				mediaType = mediaTypeSong
			}
			sent := bot.runDownloadWithContextResult(context.Background(), e2eChatID, scenario.download, mediaType == mediaTypeSong, false, 0, embeddedAlac, scenario.mode, mediaType, "123", "us")
			if sent != scenario.want {
				t.Fatalf("delivered = %t, want %t", sent, scenario.want)
			}
			paths := env.localPaths()
			if scenario.keep {
				if !strings.Contains(strings.Join(paths, "\n"), filepath.Join("ALAC", "Artist", "Album", "11.m4a")) {
					t.Fatalf("the files were not kept in the save folder: %v", paths)
				}
				return
			}
			if len(paths) != 0 {
				t.Fatalf("files left behind: %v", paths)
			}
			if len(bot.cleanupTracker.files) != 0 || bot.cleanupTracker.total != 0 || len(bot.cleanupTracker.activeTasks) != 0 {
				t.Fatalf("the cleanup still tracks the task: files=%v total=%d tasks=%v", bot.cleanupTracker.files, bot.cleanupTracker.total, bot.cleanupTracker.activeTasks)
			}
		})
	}
}

func TestStartupDeletesOnlyLeftoversOfThisBot(t *testing.T) {
	env := newE2EEnv(t, nil)
	tempDir := t.TempDir()
	t.Setenv("AMDL_TMPDIR", tempDir)
	folder := Config.AlacSaveFolder
	for _, name := range []string{".amdl-task-123456-1", ".amdl-task-1234567-1", "Artist"} {
		if err := os.MkdirAll(filepath.Join(folder, name), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(folder, name, "song.m4a"), []byte("audio"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	archive, _, err := (&TelegramBot{token: e2eBotToken}).createZipFromPaths([]string{filepath.Join(folder, "Artist", "song.m4a")})
	if err != nil || filepath.Dir(archive) != tempDir {
		t.Fatalf("ZIP = %s, %v; want it in %s", archive, err, tempDir)
	}
	other := filepath.Join(tempDir, "amdl-other.zip")
	if err := os.WriteFile(other, []byte("zip"), 0o600); err != nil {
		t.Fatal(err)
	}
	env.start()
	if fileExistsRegular(archive) {
		t.Error("the ZIP of a killed task is still there")
	}
	if !fileExistsRegular(other) {
		t.Error("a file of another program was deleted")
	}
	for name, want := range map[string]bool{".amdl-task-123456-1": false, ".amdl-task-1234567-1": true, "Artist": true} {
		if _, err := os.Stat(filepath.Join(folder, name, "song.m4a")); (err == nil) != want {
			t.Errorf("%s kept = %t, want %t", name, err == nil, want)
		}
	}
}

// One by one, each song is deleted before the next one is downloaded.
func TestArtistSongsDoNotPileUp(t *testing.T) {
	env := newE2EEnv(t, nil)
	apple := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/artists/55/songs") {
			env.apple.serve(w, r)
			return
		}
		_, _ = io.WriteString(w, `{"data":[{"id":"1","type":"songs"},{"id":"2","type":"songs"},{"id":"3","type":"songs"}]}`)
	}))
	defer apple.Close()
	nethttp.Client().Transport = hostRewriteTransport{target: apple.URL}
	ripSong := botRipSong
	botRipSong = func(session *DownloadSession, id, token, storefront, userToken string) error {
		for _, path := range env.localPaths() {
			if strings.HasSuffix(path, ".m4a") {
				t.Errorf("%s is still there when song %s starts", path, id)
			}
		}
		return ripSong(session, id, token, storefront, userToken)
	}
	bot := env.start().bot
	if !bot.runDownloadWithContextResult(context.Background(), e2eChatID, nil, false, false, 0, embeddedAlac, transferModeOneByOne, mediaTypeArtistSongs, "55", "us") {
		t.Fatal("the songs were not delivered")
	}
	calls, _, _ := env.telegram.snapshot()
	if uploads := uploadedAudio(calls); len(uploads) != 3 {
		t.Fatalf("%d songs uploaded, want 3", len(uploads))
	}
	if paths := env.localPaths(); len(paths) != 0 {
		t.Fatalf("files left behind: %v", paths)
	}
}

// A second chat asks for the song while the first download is running.
func TestQueuedRequestUsesTheFileIDOfTheOneBeforeIt(t *testing.T) {
	env := newE2EEnv(t, nil)
	rt := env.start()
	const songID, otherChat = "1440000001", int64(43)
	env.downloads.hold(songID)
	t.Cleanup(env.downloads.releaseAll)
	for _, chatID := range []int64{e2eChatID, otherChat} {
		rt.bot.enqueueSongDownload(chatID, songID, "us", 0, transferModeOneByOne, false)
	}
	env.downloads.releaseAll()
	rt.waitIdle(t, env.telegram)
	calls, _, _ := env.telegram.snapshot()
	chats := []string{}
	for _, call := range calls {
		if call.Method == "sendAudio" {
			chats = append(chats, call.Fields["chat_id"])
		}
	}
	if strings.Join(chats, ",") != "42,43" || len(uploadedAudio(calls)) != 1 {
		t.Fatalf("songs sent to %v with %d uploads, want one upload and one file_id", chats, len(uploadedAudio(calls)))
	}
	if history := rt.bot.history.Entries(otherChat); len(history) != 1 || !history[0].Success {
		t.Fatalf("history of the second chat = %+v", history)
	}
}

func TestOversizedZipIsNotDownloadedTwice(t *testing.T) {
	env := newE2EEnv(t, nil)
	bot := env.start().bot
	bot.maxFileBytes = 1500
	mode := func(refresh bool) string {
		request := &downloadRequest{mediaType: mediaTypeAlbum, mediaID: "123", settings: embeddedAlac, forceRefresh: refresh}
		return bot.deliverableTransferMode(context.Background(), request, transferModeZip)
	}
	if mode(false) != transferModeZip {
		t.Fatal("an album nobody asked for yet is not sent as ZIP")
	}
	if !bot.runDownloadWithContextResult(context.Background(), e2eChatID, saveTracks(1000, "11", "12"), false, false, 0, embeddedAlac, transferModeZip, mediaTypeAlbum, "123", "us") {
		t.Fatal("the songs were not delivered one by one")
	}
	if mode(false) != transferModeOneByOne {
		t.Fatal("the next request would build the oversized ZIP again")
	}
	if mode(true) != transferModeZip {
		t.Fatal("a refresh must try the ZIP again")
	}
	for _, id := range []string{"11", "12"} {
		if _, ok := bot.getCachedAudio(id, bot.maxFileBytes, telegramFormatAlac, ""); !ok {
			t.Errorf("song %s has no file_id for the next request", id)
		}
	}
	bot.maxFileBytes = 1 << 20
	if mode(false) != transferModeZip {
		t.Fatal("a higher limit must allow the ZIP again")
	}
	bot.maxFileBytes = 1500
	bot.purgeTargetCaches(&AppleURLTarget{MediaType: mediaTypeAlbum, ID: "123"})
	if mode(false) != transferModeZip {
		t.Fatal("a purge must forget the size")
	}
}

func TestSongsWithoutEmbeddingHaveTheirOwnFileID(t *testing.T) {
	env := newE2EEnv(t, nil)
	bot := env.start().bot
	plain := ChatDownloadSettings{Format: telegramFormatAlac, EmbedInited: true, EmbedCover: true}
	if !bot.runDownloadWithContextResult(context.Background(), e2eChatID, saveTracks(10, "11"), true, false, 0, plain, transferModeOneByOne, mediaTypeSong, "11", "us") {
		t.Fatal("the song was not delivered")
	}
	if !bot.trySendCachedTrack(context.Background(), e2eChatID, 0, "11", plain) {
		t.Fatal("the same request does not find the file_id")
	}
	neither := plain
	neither.EmbedCover = false
	for name, settings := range map[string]ChatDownloadSettings{"embedded": {Format: telegramFormatAlac, EmbedInited: true, EmbedLyrics: true, EmbedCover: true}, "no cover either": neither} {
		if bot.trySendCachedTrack(context.Background(), e2eChatID, 0, "11", settings) {
			t.Errorf("%s: got the file without lyrics", name)
		}
	}
	if _, ok := bot.getCachedAudio("11", bot.maxFileBytes, "", ""); ok {
		t.Error("inline results offer the file without lyrics")
	}
	if items := bot.listCachedAudioItems(); len(items) != 0 {
		t.Errorf("the archive push includes the file without lyrics: %+v", items)
	}
}

func TestVideosOfAnAlbumUseTheirFileID(t *testing.T) {
	env := newE2EEnv(t, nil)
	bot := env.start().bot
	video := &task.Track{ID: "77", Type: "music-videos"}
	if bot.trySendCachedCollectionItem(context.Background(), e2eChatID, 0, video, embeddedAlac) {
		t.Fatal("sent a video nobody downloaded")
	}
	download := func(session *DownloadSession) error {
		if err := os.MkdirAll(session.Config.AlacSaveFolder, 0o755); err != nil {
			return err
		}
		path := filepath.Join(session.Config.AlacSaveFolder, "02. Video.mp4")
		session.recordDownloadedFile(path, AudioMeta{TrackID: "77", Title: "Video"})
		return os.WriteFile(path, []byte("video"), 0o600)
	}
	if !bot.runDownloadWithContextResult(context.Background(), e2eChatID, download, true, false, 0, embeddedAlac, transferModeOneByOne, mediaTypeMusicVideo, "77", "us") {
		t.Fatal("the video was not delivered")
	}
	if !bot.trySendCachedCollectionItem(context.Background(), e2eChatID, 0, video, embeddedAlac) {
		t.Fatal("the video would be downloaded again")
	}
}

func TestCacheKeysIgnoreSettingsWithoutInfluence(t *testing.T) {
	bot := &TelegramBot{}
	base := normalizeChatSettings(ChatDownloadSettings{Format: telegramFormatAlac})
	other := base
	other.AACType = "aac-binaural"
	if bot.bundleZipCacheKey(mediaTypeAlbum, "1", base) != bot.bundleZipCacheKey(mediaTypeAlbum, "1", other) {
		t.Error("the AAC type changes the key of an ALAC ZIP")
	}
	base.Format, other.Format = telegramFormatAac, telegramFormatAac
	if bot.bundleZipCacheKey(mediaTypeAlbum, "1", base) == bot.bundleZipCacheKey(mediaTypeAlbum, "1", other) {
		t.Error("ZIPs of different AAC types share a key")
	}
	other.EmbedLyrics, other.AutoCover = false, true
	if bot.mvCacheKey("1", base, "v", "video") != bot.mvCacheKey("1", other, "v", "video") {
		t.Error("song settings change the key of a video")
	}
	other.MVAudioType = "aac"
	if bot.mvCacheKey("1", base, "v", "video") == bot.mvCacheKey("1", other, "v", "video") {
		t.Error("videos with different audio share a key")
	}
}
