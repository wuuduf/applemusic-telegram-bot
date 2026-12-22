package app

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	nethttp "github.com/wuuduf/applemusic-telegram-bot/utils/nethttp"
	"github.com/wuuduf/applemusic-telegram-bot/utils/task"
)

// failTimes makes the first n calls of method fail.
func (f *fakeTelegram) failTimes(method string, n int32, code int, description string) {
	var failed atomic.Int32
	f.mu.Lock()
	defer f.mu.Unlock()
	f.fail = func(call fakeTelegramCall) (int, string) {
		if call.Method == method && failed.Add(1) <= n {
			return code, description
		}
		return 0, ""
	}
}

// sentFiles describes the files that went to the chats: "upload <name>" or
// "file_id" after the method.
func (f *fakeTelegram) sentFiles(methods ...string) []string {
	calls, _, _ := f.snapshot()
	sent := []string{}
	for _, call := range calls {
		for _, method := range methods {
			if call.Method != method {
				continue
			}
			if call.File != nil {
				sent = append(sent, "upload "+call.FileName)
			} else {
				sent = append(sent, "file_id")
			}
		}
	}
	return sent
}

// serveApple replaces the Apple Music API of env.
func (env *e2eEnv) serveApple(handler http.HandlerFunc) {
	server := httptest.NewServer(handler)
	env.t.Cleanup(server.Close)
	nethttp.Client().Transport = hostRewriteTransport{target: server.URL}
}

func albumZipRequest(chatID int64, fn func(*DownloadSession) error) *downloadRequest {
	return &downloadRequest{chatID: chatID, mediaType: mediaTypeAlbum, mediaID: "123", storefront: "us", settings: embeddedAlac, transferMode: transferModeZip, fn: fn}
}

func TestZipUploadIsRepeatedInsteadOfDownloadedAgain(t *testing.T) {
	for _, scenario := range []struct {
		name string
		code int
		text string
		want bool
	}{
		{"bad gateway", 502, "Bad Gateway", true},
		{"internal error", 500, "Internal Server Error", true},
		{"rejected", 400, "Bad Request: chat not found", false},
	} {
		for _, artist := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s artist=%t", scenario.name, artist), func(t *testing.T) {
				env := newE2EEnv(t, nil)
				bot := env.start().bot
				env.telegram.failTimes("sendDocument", 1, scenario.code, scenario.text)
				downloads := 0
				download := func(session *DownloadSession) error {
					downloads++
					return saveTracks(10, "11", "12")(session)
				}
				send := func() bool { return bot.runDownloadRequest(context.Background(), albumZipRequest(e2eChatID, download)) }
				if artist {
					previous := botRipAlbum
					t.Cleanup(func() { botRipAlbum = previous })
					botRipAlbum = func(session *DownloadSession, _, _, _, _, _ string) error { return download(session) }
					send = func() bool {
						delivery, err := bot.runArtistLPAlbumTransferWithContext(context.Background(), e2eChatID, 0, false, embeddedAlac, transferModeZip, "123", "us", nil, "", func(string, int64, int64) {})
						return err == nil && delivery.sentAny()
					}
				}
				if sent := send(); sent != scenario.want {
					t.Fatalf("delivered = %t, want %t", sent, scenario.want)
				}
				if !scenario.want {
					return
				}
				if !send() || downloads != 1 {
					t.Fatalf("%d downloads, want 1", downloads)
				}
				if sent := env.telegram.sentFiles("sendDocument"); len(sent) != 3 || sent[2] != "file_id" {
					t.Fatalf("documents sent: %v, want two uploads and one file_id", sent)
				}
			})
		}
	}
}

// partialAtmosAlbum has one song in Atmos and two that Apple only offers in
// other formats; failures more could not be loaded.
func partialAtmosAlbum(failures int) func(*DownloadSession) error {
	return func(session *DownloadSession) error {
		if err := saveTracks(10, "11")(session); err != nil {
			return err
		}
		for _, id := range []string{"12", "13"} {
			track := &task.Track{ID: id, Type: "songs"}
			track.Resp.Attributes.ReleaseDate = "2020-01-01"
			ripTrack(session, track, "token", "")
		}
		session.Counter.Error += failures
		return nil
	}
}

func TestZipWithoutUnavailableTracksIsReused(t *testing.T) {
	env := newE2EEnv(t, nil)
	bot := env.start().bot
	downloads, failures := 0, 1
	request := albumZipRequest(e2eChatID, func(session *DownloadSession) error {
		downloads++
		return partialAtmosAlbum(failures)(session)
	})
	request.settings = ChatDownloadSettings{Format: telegramFormatAtmos, EmbedInited: true, EmbedLyrics: true, EmbedCover: true}
	notices := func() []string {
		calls, _, _ := env.telegram.snapshot()
		texts := []string{}
		for _, call := range calls {
			if strings.HasPrefix(call.Fields["text"], "Incomplete") {
				texts = append(texts, call.Fields["text"])
			}
		}
		return texts
	}
	send := func(wantDownloads int, wantNotice string) {
		t.Helper()
		before := len(notices())
		if !bot.runDownloadRequest(context.Background(), request) {
			t.Fatal("the ZIP was not delivered")
		}
		if downloads != wantDownloads {
			t.Fatalf("%d downloads, want %d", downloads, wantDownloads)
		}
		if texts := notices()[before:]; len(texts) != 1 || texts[0] != wantNotice {
			t.Fatalf("notices = %q, want %q", texts, wantNotice)
		}
	}
	const complete = "Incomplete: 1 of 3 tracks succeeded, 2 not available in this format."
	send(1, "Incomplete: 1 of 4 tracks succeeded, 1 failed, 2 not available in this format. Send the link again later to get the rest.")
	failures = 0
	send(2, complete)
	send(2, complete)

	delivery, err := bot.runArtistLPAlbumTransferWithContext(context.Background(), e2eChatID, 0, false, request.settings, transferModeZip, "123", "us", nil, "", func(string, int64, int64) {})
	if err != nil || delivery != (collectionDelivery{Sent: 1, Missing: 2, NotOffered: 2}) {
		t.Fatalf("an artist request got %+v, %v", delivery, err)
	}

	key := bot.bundleZipCacheKey(mediaTypeAlbum, "123", request.settings)
	bot.cacheMu.Lock()
	entry := bot.docCache[key]
	entry.UpdatedAt = time.Now().Add(-zipNoteTTL - time.Hour)
	bot.docCache[key] = entry
	bot.cacheMu.Unlock()
	send(3, complete) // Apple may offer the tracks by now
}

func TestOnlyReleasedTracksCountAsNotOffered(t *testing.T) {
	day := func(offset int) string { return time.Now().AddDate(0, 0, offset).Format(time.DateOnly) }
	for _, scenario := range []struct {
		date       string
		notOffered bool
		want       int
	}{
		{"2020-01-01", true, 1},
		{"2020", true, 1},
		{day(-7), true, 1},
		{day(0), true, 0},
		{day(7), true, 0},
		{"", true, 0},
		{"2020-01-01", false, 0},
	} {
		session := &DownloadSession{}
		track := &task.Track{}
		track.Resp.Attributes.ReleaseDate = scenario.date
		session.countUnavailable(track, scenario.notOffered)
		if session.Counter.Unavailable != 1 || session.NotOffered != scenario.want {
			t.Errorf("%+v: unavailable=%d notOffered=%d", scenario, session.Counter.Unavailable, session.NotOffered)
		}
	}
}

func TestManifestErrorsAreNotMistakenForAMissingFormat(t *testing.T) {
	env := newE2EEnv(t, nil)
	env.serveApple(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/broken" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_, _ = io.WriteString(w, "#EXTM3U\n#EXT-X-STREAM-INF:AVERAGE-BANDWIDTH=256000,BANDWIDTH=256000,CODECS=\"mp4a.40.2\",AUDIO=\"audio-stereo-256\"\nstereo.m3u8\n")
	})
	session := &DownloadSession{Config: Config, DlAtmos: true}
	if _, _, err := extractMedia(session, "https://apple.test/stereo-only", false); !errors.Is(err, errNoCodecFound) {
		t.Errorf("a stereo song in Atmos: %v", err)
	}
	if _, _, err := extractMedia(session, "https://apple.test/broken", false); err == nil || errors.Is(err, errNoCodecFound) {
		t.Errorf("a manifest that cannot be loaded: %v", err)
	}
}

// Two chats ask for the same thing at the same time: one task downloads it,
// the other one waits and gets the file_id.
func TestSimultaneousRequestsDownloadOnce(t *testing.T) {
	const otherChat = int64(43)
	for _, name := range []string{"song", "album ZIP", "artist album ZIP", "artist songs"} {
		t.Run(name, func(t *testing.T) {
			env := newE2EEnv(t, func() { Config.TelegramDownloadConcurrency = 2 })
			env.serveApple(func(w http.ResponseWriter, _ *http.Request) {
				_, _ = io.WriteString(w, `{"data":[{"id":"11","type":"songs"}]}`)
			})
			bot := env.start().bot
			var downloads atomic.Int32
			started, finish := make(chan struct{}, 9), make(chan struct{})
			download := func(session *DownloadSession) error {
				downloads.Add(1)
				started <- struct{}{}
				<-finish
				return saveTracks(10, "11")(session)
			}
			botRipSong = func(session *DownloadSession, _, _, _, _ string) error { return download(session) }
			previous := botRipAlbum
			t.Cleanup(func() { botRipAlbum = previous })
			botRipAlbum = func(session *DownloadSession, _, _, _, _, _ string) error { return download(session) }

			method := "sendDocument"
			send := func(chatID int64) bool {
				request := albumZipRequest(chatID, download)
				switch name {
				case "song":
					request.mediaType, request.mediaID, request.single = mediaTypeSong, "11", true
					request.transferMode = transferModeOneByOne
				case "artist songs":
					request.mediaType, request.mediaID, request.transferMode = mediaTypeArtistSongs, "55", transferModeOneByOne
				case "artist album ZIP":
					delivery, err := bot.runArtistLPAlbumTransferWithContext(context.Background(), chatID, 0, false, embeddedAlac, transferModeZip, "123", "us", nil, "", func(string, int64, int64) {})
					return err == nil && delivery.sentAny()
				}
				return bot.runDownloadRequest(context.Background(), request)
			}
			if name == "song" || name == "artist songs" {
				method = "sendAudio"
			}
			results := make(chan bool, 2)
			go func() { results <- send(e2eChatID) }()
			<-started
			go func() { results <- send(otherChat) }()
			deadline := time.Now().Add(e2eWaitTimeout)
			for waiting := false; !waiting; time.Sleep(time.Millisecond) {
				if time.Now().After(deadline) {
					t.Fatal("the second task does not wait for the first one")
				}
				bot.deliveries.mu.Lock()
				for _, entry := range bot.deliveries.keys {
					waiting = waiting || entry.waiters == 2
				}
				bot.deliveries.mu.Unlock()
			}
			close(finish)
			if first, second := <-results, <-results; !first || !second {
				t.Fatal("a chat got nothing")
			}
			if sent := env.telegram.sentFiles(method); downloads.Load() != 1 || len(sent) != 2 || sent[0] == "file_id" || sent[1] != "file_id" {
				t.Fatalf("%d downloads, sent %v; want one upload and one file_id", downloads.Load(), sent)
			}
			if len(bot.deliveries.keys) != 0 {
				t.Fatalf("locks left behind: %v", bot.deliveries.keys)
			}
		})
	}
}

func TestWaitingForAnotherTaskEndsWithTheContext(t *testing.T) {
	var locks keyLocks
	release, err := locks.lock(context.Background(), "a", nil)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	if _, err := locks.lock(ctx, "a", cancel); !errors.Is(err, context.Canceled) {
		t.Fatalf("lock = %v, want a cancellation", err)
	}
	release()
	release()
	if release, err = locks.lock(context.Background(), "a", func() { t.Error("waited for a free lock") }); err != nil {
		t.Fatal(err)
	}
	release()
	if len(locks.keys) != 0 {
		t.Fatalf("locks left behind: %v", locks.keys)
	}
}

func TestCancelingAWaitingRequestIsReported(t *testing.T) {
	env := newE2EEnv(t, nil)
	bot := env.start().bot
	request := albumZipRequest(e2eChatID, func(*DownloadSession) error {
		t.Error("the canceled request was downloaded")
		return nil
	})
	_, release, err := bot.lockDelivery(context.Background(), request, request.transferMode, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		defer cancel()
		for deadline := time.Now().Add(e2eWaitTimeout); time.Now().Before(deadline); time.Sleep(time.Millisecond) {
			if calls, _, _ := env.telegram.snapshot(); strings.Contains(describeCalls(calls), "Another task") {
				return
			}
		}
	}()
	if bot.runDownloadRequest(ctx, request) {
		t.Fatal("reported as delivered")
	}
	calls, _, _ := env.telegram.snapshot()
	if last := calls[len(calls)-1]; last.Fields["text"] != "Canceled." {
		t.Fatalf("last message = %q", last.Fields["text"])
	}
	if history := bot.history.Entries(e2eChatID); len(history) != 1 || history[0].Result != "canceled" {
		t.Fatalf("history = %+v", history)
	}
}

const (
	testMotionMaster = "#EXTM3U\n#EXT-X-STREAM-INF:AVERAGE-BANDWIDTH=900,BANDWIDTH=900,RESOLUTION=1080x1080,CODECS=\"avc1.640028\"\nvideo.m3u8\n"
	testLyrics       = `<tt xmlns="http://www.w3.org/ns/ttml"><body><div><p begin="1.0" end="2.0">line</p></div></body></tt>`
)

// newExtrasEnv has an artist with one album of two songs, which comes with a
// cover, animated artwork and lyrics. It returns how often the animated
// artwork was downloaded.
func newExtrasEnv(t *testing.T) (*e2eEnv, func() int) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("needs a shell script as ffmpeg")
	}
	dir := t.TempDir()
	log, ffmpeg := filepath.Join(dir, "log"), filepath.Join(dir, "ffmpeg")
	script := "#!/bin/sh\ncase \"$*\" in *video.test*) echo run >> '" + log + "';; esac\nfor last; do :; done\necho video > \"$last\"\n"
	if err := os.WriteFile(ffmpeg, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	env := newE2EEnv(t, func() {
		Config.FFmpegPath = ffmpeg
		Config.MediaUserToken = strings.Repeat("u", 60)
		Config.CoverFormat, Config.CoverSize = "jpg", "600x600"
		Config.AlbumFolderFormat, Config.ArtistFolderFormat = "{AlbumName}", "{ArtistName}"
		Config.SongFileFormat = "{SongName}"
		Config.MetadataStorefront = ""
		Config.GetM3u8Mode = ""
		Config.LrcType = "lyrics"
	})
	const albumFields = `"id":"123","type":"albums","attributes":{"name":"Album","artistName":"Artist","releaseDate":"2020-01-01","trackCount":2,
		"artwork":{"url":"https://img.test/{w}x{h}.jpg"},"editorialVideo":{"motionDetailSquare":{"video":"https://video.test/motion.m3u8"}}}`
	song := func(id string) string {
		return fmt.Sprintf(`{"id":%q,"type":"songs","href":"/v1/catalog/us/songs/%s","attributes":{"name":"Song %s","artistName":"Artist","releaseDate":"2020-01-01"},"relationships":{"albums":{"data":[{"id":"123"}]}}}`, id, id, id)
	}
	env.serveApple(func(w http.ResponseWriter, r *http.Request) {
		path := r.URL.Path
		id := filepath.Base(path)
		switch {
		case strings.HasSuffix(path, ".jpg"):
			_, _ = io.WriteString(w, "cover")
		case strings.HasSuffix(path, "motion.m3u8"):
			_, _ = io.WriteString(w, testMotionMaster)
		case strings.HasSuffix(path, "/artists/55/songs"):
			_, _ = io.WriteString(w, `{"data":[`+song("11")+`,`+song("12")+`]}`)
		case strings.HasSuffix(path, "yrics"):
			_, _ = fmt.Fprintf(w, `{"data":[{"id":"1","attributes":{"ttml":%q}}]}`, testLyrics)
		case strings.HasSuffix(path, "/albums/123"), strings.HasSuffix(path, "/albums"):
			_, _ = io.WriteString(w, `{"data":[{`+albumFields+`,"relationships":{"tracks":{"data":[`+song("11")+`,`+song("12")+`]}}}]}`)
		case strings.Contains(path, "/songs/"):
			_, _ = io.WriteString(w, `{"data":[`+song(id)+`]}`)
		default:
			http.NotFound(w, r)
		}
	})
	// Everything around the download is real, only the audio is not.
	botRipSong = func(session *DownloadSession, id, token, storefront, userToken string) error {
		song, err := resolveSongMediaStage(session, id, token, storefront, userToken)
		if err != nil {
			return err
		}
		prepareSongWorkspaceStage(song)
		ctx, ok := resolveTrackDownloadContextStage(session, &song.track, token, userToken)
		if !ok {
			return errors.New("track not resolved")
		}
		song.track.SavePath = ctx.trackPath
		session.recordDownloadedTrack(&song.track, telegramFormatAlac)
		return os.WriteFile(ctx.trackPath, []byte("audio"), 0o600)
	}
	return env, func() int {
		data, _ := os.ReadFile(log)
		return strings.Count(string(data), "run")
	}
}

// Extra files come with every delivery, whether a song is downloaded or sent
// by its file_id. Artwork is loaded and sent once per album.
func TestExtraFilesComeWithEveryDelivery(t *testing.T) {
	settings := ChatDownloadSettings{Format: telegramFormatAlac, LyricsFormat: "lrc", EmbedInited: true, SettingsInited: true, AutoLyrics: true, AutoCover: true, AutoAnimated: true}
	for _, scenario := range []struct {
		name, mediaType, mediaID string
		cached                   []string
		refresh                  bool
	}{
		{"artist songs downloaded", mediaTypeArtistSongs, "55", nil, false},
		{"artist songs refreshed", mediaTypeArtistSongs, "55", nil, true},
		{"artist songs, one cached", mediaTypeArtistSongs, "55", []string{"11"}, false},
		{"artist songs cached", mediaTypeArtistSongs, "55", []string{"11", "12"}, false},
		{"album cached", mediaTypeAlbum, "123", []string{"11", "12"}, false},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			env, motionDownloads := newExtrasEnv(t)
			bot := env.start().bot
			for _, id := range scenario.cached {
				entry := wantedAudio(settings)
				entry.FileID, entry.FileSize, entry.CreatedAt = "F"+id, 10, time.Now()
				bot.storeCachedAudio(id, entry)
			}
			if !bot.runDownloadWithContextResult(context.Background(), e2eChatID, nil, false, scenario.refresh, 0, settings, transferModeOneByOne, scenario.mediaType, scenario.mediaID, "us") {
				t.Fatal("nothing was delivered")
			}
			documents := strings.Join(env.telegram.sentFiles("sendDocument"), ",")
			if want := "upload cover.jpg,upload Song 11.lrc,upload Song 12.lrc"; documents != want {
				t.Errorf("documents = %q, want %q", documents, want)
			}
			if videos := env.telegram.sentFiles("sendVideo"); len(videos) != 1 {
				t.Errorf("animated artwork sent %d times, want once", len(videos))
			}
			if n := motionDownloads(); n != 1 {
				t.Errorf("animated artwork downloaded %d times, want once", n)
			}
			calls, _, _ := env.telegram.snapshot()
			if uploads := len(uploadedAudio(calls)); uploads != 2-len(scenario.cached) {
				t.Errorf("%d songs uploaded with %d cached", uploads, len(scenario.cached))
			}
			if paths := env.localPaths(); len(paths) != 0 {
				t.Errorf("files left behind: %v", paths)
			}
		})
	}
}

func TestOversizedNoteExpires(t *testing.T) {
	env := newE2EEnv(t, nil)
	var tracks atomic.Value
	tracks.Store(`{"id":"1","type":"songs"},{"id":"2","type":"songs"}`)
	env.serveApple(func(w http.ResponseWriter, r *http.Request) {
		if !strings.Contains(r.URL.Path, "/playlists/") {
			http.NotFound(w, r)
			return
		}
		_, _ = fmt.Fprintf(w, `{"data":[{"id":"pl.1","type":"playlists","attributes":{"name":"P"},"relationships":{"tracks":{"data":[%s]}}}]}`, tracks.Load())
	})
	bot := env.start().bot
	bot.maxFileBytes = 5
	archive := filepath.Join(t.TempDir(), "a.zip")
	if err := os.WriteFile(archive, []byte("too large"), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	remember := func(mediaType, id string) {
		bot.rememberOversizedZip(ctx, mediaType, id, "us", embeddedAlac, archive)
	}
	known := func(mediaType, id string) bool {
		return bot.zipKnownOversized(ctx, mediaType, id, "us", embeddedAlac)
	}

	remember(mediaTypePlaylist, "pl.1")
	if !known(mediaTypePlaylist, "pl.1") {
		t.Fatal("an unchanged playlist would be zipped again")
	}
	tracks.Store(`{"id":"1","type":"songs"}`)
	if known(mediaTypePlaylist, "pl.1") {
		t.Fatal("a shortened playlist is still taken to be too large")
	}
	remember(mediaTypeStation, "ra.1")
	if known(mediaTypeStation, "ra.1") {
		t.Fatal("a station plays something else every time")
	}

	remember(mediaTypeAlbum, "1")
	if !known(mediaTypeAlbum, "1") {
		t.Fatal("the album is not known to be too large")
	}
	Config.AlacMax--
	if known(mediaTypeAlbum, "1") {
		t.Fatal("a lower quality limit must allow the ZIP again")
	}
	Config.AlacMax++
	key := bot.bundleZipCacheKey(mediaTypeAlbum, "1", embeddedAlac) + oversizedZipSuffix
	bot.cacheMu.Lock()
	entry := bot.docCache[key]
	entry.UpdatedAt = time.Now().Add(-zipNoteTTL - time.Hour)
	bot.docCache[key] = entry
	bot.cacheMu.Unlock()
	if known(mediaTypeAlbum, "1") {
		t.Fatal("the note does not expire")
	}
}

func TestSongSentAsDocumentIsReused(t *testing.T) {
	for _, scenario := range []struct {
		name        string
		code        int
		description string
		here, there bool // reused in the same chat, in another one
	}{
		{"audio rejected", 400, "Bad Request: wrong type of the audio", true, true},
		{"audio forbidden in this chat", 400, "Bad Request: not enough rights to send audios to the chat", true, false},
		{"outage", 502, "Bad Gateway", false, false},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			env := newE2EEnv(t, nil)
			bot := env.start().bot
			env.telegram.failTimes("sendAudio", 99, scenario.code, scenario.description)
			if !bot.runDownloadWithContextResult(context.Background(), e2eChatID, saveTracks(10, "11"), true, false, 0, embeddedAlac, transferModeOneByOne, mediaTypeSong, "11", "us") {
				t.Fatal("the song was not delivered")
			}
			if here := bot.trySendCachedTrack(context.Background(), e2eChatID, 0, "11", embeddedAlac); here != scenario.here {
				t.Errorf("reused in the same chat = %t, want %t", here, scenario.here)
			}
			if there := bot.trySendCachedTrack(context.Background(), 43, 0, "11", embeddedAlac); there != scenario.there {
				t.Errorf("reused in another chat = %t, want %t", there, scenario.there)
			}
			other := embeddedAlac
			other.Format = telegramFormatAac
			if bot.trySendCachedTrack(context.Background(), e2eChatID, 0, "11", other) {
				t.Error("a request for another format got the document")
			}
			bot.purgeTargetCaches(&AppleURLTarget{MediaType: mediaTypeSong, ID: "11"})
			if bot.trySendCachedTrack(context.Background(), e2eChatID, 0, "11", embeddedAlac) {
				t.Error("the document survived a purge of the song")
			}
		})
	}
}

func TestVideosSentByFileIDKeepTheirCaption(t *testing.T) {
	env := newE2EEnv(t, nil)
	bot := env.start().bot
	path := filepath.Join(t.TempDir(), "video.mp4")
	if err := os.WriteFile(path, []byte("video"), 0o600); err != nil {
		t.Fatal(err)
	}
	session := bot.newBotDownloadSession(Config)
	session.recordDownloadedFile(path, AudioMeta{TrackID: "77", Title: "Video", Performer: "Artist"})
	if err := bot.sendMusicVideoFile(session, e2eChatID, path, 0, nil, embeddedAlac); err != nil {
		t.Fatal(err)
	}
	// An entry of an older version has no title.
	bot.storeCachedVideo(bot.mvCacheKey("78", embeddedAlac, "", "video"), CachedVideo{FileID: "old", FileSize: 5})
	for _, id := range []string{"77", "78"} {
		video := &task.Track{ID: id, Type: "music-videos"}
		video.Resp.Attributes.Name, video.Resp.Attributes.ArtistName = "Video", "Artist"
		if !bot.trySendCachedCollectionItem(context.Background(), e2eChatID, 0, video, embeddedAlac) {
			t.Fatalf("video %s is not cached", id)
		}
	}
	calls, _, _ := env.telegram.snapshot()
	captions := []string{}
	for _, call := range calls {
		if call.Method == "sendVideo" {
			captions = append(captions, call.Fields["caption"])
		}
	}
	if len(captions) != 3 || !strings.HasPrefix(captions[0], "Artist - Video\n") || captions[1] != captions[0] || captions[2] != captions[0] {
		t.Fatalf("captions = %q, want the same one three times", captions)
	}
}

// Albums with the same name share a folder, but not their artwork.
func TestSameNamedAlbumsKeepTheirOwnArtwork(t *testing.T) {
	settings := ChatDownloadSettings{Format: telegramFormatAlac, EmbedInited: true, SettingsInited: true, AutoCover: true, AutoAnimated: true}
	albums := map[string]string{"11": "blue", "12": "green", "13": "blue"}
	for _, mode := range []string{transferModeOneByOne, transferModeZip} {
		t.Run(mode, func(t *testing.T) {
			env, motionDownloads := newExtrasEnv(t)
			song := func(id string) string {
				return fmt.Sprintf(`{"id":%q,"type":"songs","href":"/v1/catalog/us/songs/%s","attributes":{"name":"Song %s","artistName":"Artist","releaseDate":"2020-01-01"},"relationships":{"albums":{"data":[{"id":%q}]}}}`, id, id, id, albums[id])
			}
			env.serveApple(func(w http.ResponseWriter, r *http.Request) {
				path := r.URL.Path
				id := filepath.Base(path)
				switch {
				case strings.HasSuffix(path, ".jpg"):
					_, _ = io.WriteString(w, path)
				case strings.HasSuffix(path, "motion.m3u8"):
					_, _ = io.WriteString(w, testMotionMaster)
				case strings.HasSuffix(path, "/artists/55/songs"):
					_, _ = io.WriteString(w, `{"data":[`+song("11")+`,`+song("12")+`,`+song("13")+`]}`)
				case strings.Contains(path, "/albums"):
					if id == "albums" { // of a song
						id = albums[filepath.Base(filepath.Dir(path))]
					}
					_, _ = fmt.Fprintf(w, `{"data":[{"id":%q,"type":"albums","attributes":{"name":"Album","artistName":"Artist","releaseDate":"2020-01-01","trackCount":1,
						"artwork":{"url":"https://img.test/%s/{w}x{h}.jpg"},"editorialVideo":{"motionDetailSquare":{"video":"https://video.test/%s/motion.m3u8"}}}}]}`, id, id, id)
				case strings.Contains(path, "/songs/"):
					_, _ = io.WriteString(w, `{"data":[`+song(id)+`]}`)
				default:
					http.NotFound(w, r)
				}
			})
			ripSong := botRipSong
			botRipSong = func(session *DownloadSession, id, token, storefront, userToken string) error {
				if err := ripSong(session, id, token, storefront, userToken); err != nil {
					return err
				}
				paths := session.LastDownloadedPaths
				cover, err := os.ReadFile(findCoverFile(filepath.Dir(paths[len(paths)-1])))
				if want := "/" + albums[id] + "/600x600.jpg"; err != nil || string(cover) != want {
					t.Errorf("song %s gets cover %q, %v; want %q", id, cover, err, want)
				}
				return nil
			}
			bot := env.start().bot
			download, err := bot.buildDownloadWorkerFn(mediaTypeArtistSongs, "55", "us", mode, "", "", "")
			if err != nil {
				t.Fatal(err)
			}
			if !bot.runDownloadWithContextResult(context.Background(), e2eChatID, download, false, false, 0, settings, mode, mediaTypeArtistSongs, "55", "us") {
				t.Fatal("nothing was delivered")
			}
			if n := motionDownloads(); n != 2 {
				t.Errorf("animated artwork downloaded %d times, want once per album", n)
			}
			if mode == transferModeZip {
				return
			}
			calls, _, _ := env.telegram.snapshot()
			covers := []string{}
			for _, call := range calls {
				if call.Method == "sendDocument" {
					covers = append(covers, string(call.File))
				}
			}
			if got := strings.Join(covers, ","); got != "/blue/600x600.jpg,/green/600x600.jpg" {
				t.Errorf("covers sent = %q, want each one once", got)
			}
			if videos := env.telegram.sentFiles("sendVideo"); len(videos) != 2 {
				t.Errorf("animated artwork sent %d times, want once per album", len(videos))
			}
		})
	}
}

// Only a song that Apple lists without the format is missing for good. Any
// other answer without a file may be temporary, so the ZIP is not reused.
func TestRefusedPlaybackIsNotAMissingFormat(t *testing.T) {
	for _, scenario := range []struct {
		name, response string
		notOffered     bool
	}{
		{"refused", `{"dialog":{"message":"Try again"},"failureType":"2002","customerMessage":"Try again","status":-1}`, false},
		{"refused with a number", `{"failureType":2002,"songList":[{"assets":[{"flavor":"30:cbcp256"}]}]}`, false},
		{"empty answer", `{}`, false},
		{"no song", `{"songList":[],"status":0}`, false},
		{"no assets", `{"songList":[{"assets":[]}],"status":0}`, false},
		{"other formats only", `{"songList":[{"assets":[{"flavor":"30:cbcp256","URL":"https://apple.test/other"}]}],"status":0}`, true},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			env := newE2EEnv(t, func() {
				Config.MediaUserToken = strings.Repeat("u", 60)
				Config.SongFileFormat = "{SongName}"
			})
			env.serveApple(func(w http.ResponseWriter, r *http.Request) {
				if !strings.HasSuffix(r.URL.Path, "/webPlayback") {
					http.NotFound(w, r)
					return
				}
				_, _ = io.WriteString(w, scenario.response)
			})
			bot := env.start().bot
			downloads := 0
			request := albumZipRequest(e2eChatID, func(session *DownloadSession) error {
				downloads++
				if err := saveTracks(10, "11")(session); err != nil {
					return err
				}
				track := &task.Track{ID: "12", Type: "songs", Name: "12", SaveDir: session.Config.AlacSaveFolder}
				track.Resp.Attributes.ReleaseDate = "2020-01-01"
				ripTrack(session, track, "token", session.Config.MediaUserToken)
				return nil
			})
			request.settings = ChatDownloadSettings{Format: telegramFormatAac, AACType: "aac-lc", EmbedInited: true}
			for range 2 {
				if !bot.runDownloadRequest(context.Background(), request) {
					t.Fatal("the ZIP was not delivered")
				}
			}
			wantDownloads, wantNotice := 2, "Incomplete: 1 of 2 tracks succeeded, 1 failed. Send the link again later to get the rest."
			if scenario.notOffered {
				wantDownloads, wantNotice = 1, "Incomplete: 1 of 2 tracks succeeded, 1 not available in this format."
			}
			if downloads != wantDownloads {
				t.Errorf("%d downloads for two requests, want %d", downloads, wantDownloads)
			}
			calls, _, _ := env.telegram.snapshot()
			notices := 0
			for _, call := range calls {
				if text := call.Fields["text"]; strings.HasPrefix(text, "Incomplete") {
					notices++
					if text != wantNotice {
						t.Errorf("notice = %q, want %q", text, wantNotice)
					}
				}
			}
			if notices != 2 {
				t.Errorf("%d notices, want 2", notices)
			}
		})
	}
}

// loseAnswer lets Telegram receive the first n calls of method completely. It
// then answers with code, or closes the connection when code is 0.
func (f *fakeTelegram) loseAnswer(method string, n int32, code int) {
	var lost atomic.Int32
	f.mu.Lock()
	defer f.mu.Unlock()
	f.fail = func(call fakeTelegramCall) (int, string) {
		if call.Method != method || lost.Add(1) > n {
			return 0, ""
		}
		time.Sleep(10 * time.Millisecond) // the send limiter would skip the next status update
		if code == 0 {
			panic(http.ErrAbortHandler)
		}
		return code, http.StatusText(code)
	}
}

// A ZIP that may have arrived is not uploaded again.
func TestUnconfirmedZipIsSentOnce(t *testing.T) {
	for name, code := range map[string]int{"connection closed": 0, "gateway timeout": http.StatusGatewayTimeout} {
		t.Run(name, func(t *testing.T) {
			env := newE2EEnv(t, nil)
			bot := env.start().bot
			env.telegram.loseAnswer("sendDocument", 99, code)
			if bot.runDownloadRequest(context.Background(), albumZipRequest(e2eChatID, saveTracks(10, "11", "12"))) {
				t.Fatal("reported as delivered")
			}
			if sent := env.telegram.sentFiles("sendDocument", "sendAudio"); len(sent) != 1 {
				t.Fatalf("sent %v, want the ZIP once", sent)
			}
			calls, _, _ := env.telegram.snapshot()
			if texts := describeCalls(calls); !strings.Contains(texts, zipUnconfirmedText) {
				t.Errorf("the chat is not told what to do:\n%s", texts)
			}
			if history := bot.history.Entries(e2eChatID); len(history) != 1 || history[0].Success || !strings.HasPrefix(history[0].Result, "zip-unconfirmed") {
				t.Errorf("history = %+v", history)
			}
		})
	}
}

func TestUnconfirmedAlbumDoesNotStopTheOthers(t *testing.T) {
	env := newE2EEnv(t, nil)
	env.serveApple(func(w http.ResponseWriter, r *http.Request) {
		if !strings.Contains(r.URL.Path, "/artists/55/") {
			http.NotFound(w, r)
			return
		}
		_, _ = io.WriteString(w, `{"data":[{"id":"1","type":"albums","attributes":{"name":"First"}},{"id":"2","type":"albums","attributes":{"name":"Second"}}]}`)
	})
	previous := botRipAlbum
	t.Cleanup(func() { botRipAlbum = previous })
	botRipAlbum = func(session *DownloadSession, id, _, _, _, _ string) error { return saveTracks(10, id)(session) }
	bot := env.start().bot
	env.telegram.loseAnswer("sendDocument", 1, 0)
	if !bot.runDownloadWithContextResult(context.Background(), e2eChatID, nil, false, false, 0, embeddedAlac, transferModeZip, mediaTypeArtistLPs, "55", "us") {
		t.Fatal("the second album was not delivered")
	}
	if sent := env.telegram.sentFiles("sendDocument"); len(sent) != 2 {
		t.Fatalf("sent %v, want each album once", sent)
	}
	calls, _, _ := env.telegram.snapshot()
	if texts := describeCalls(calls); !strings.Contains(texts, `success=1/2, failed=1.\nNot confirmed by Telegram, check the chat before you send the link again (1):\nFirst`) {
		t.Fatalf("the summary does not name the album:\n%s", texts)
	} else if !strings.Contains(texts, "failed: upload not confirmed") || strings.Contains(texts, e2eBotToken) {
		t.Fatalf("want the reason without the bot token:\n%s", texts)
	}
}

// An upload that breaks off cannot have arrived, so it is worth repeating.
func TestInterruptedUploadIsRepeatable(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) }))
	defer server.Close()
	path := filepath.Join(t.TempDir(), "large.zip")
	file, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	const size = 64 << 20 // more than the connection buffers
	if err := errors.Join(file.Truncate(size), file.Close()); err != nil {
		t.Fatal(err)
	}
	bot := &TelegramBot{token: e2eBotToken, apiBase: server.URL, client: server.Client(), maxFileBytes: 2 * size}
	var receipt documentReceipt
	err = bot.sendDocumentWithReceipt(context.Background(), e2eChatID, path, "", 0, nil, "", &receipt)
	if err == nil || !receipt.attempted || receipt.unanswered(err) || !isRetryableUploadError(err) {
		t.Fatalf("receipt = %+v, error = %v; want an error worth a retry", receipt, err)
	}
}

func TestWhichUploadsAreUnanswered(t *testing.T) {
	cutOff := &telegramAPIError{StatusCode: http.StatusOK, cause: io.ErrUnexpectedEOF}
	for _, scenario := range []struct {
		name    string
		err     error
		written bool
		want    bool
	}{
		{"timeout", context.DeadlineExceeded, true, true},
		{"timeout during the upload", context.DeadlineExceeded, false, false},
		{"answer cut off", cutOff, true, true},
		{"rejected", &telegramAPIError{StatusCode: http.StatusBadRequest, Decoded: true}, true, false},
		{"rate limited", &telegramAPIError{StatusCode: http.StatusTooManyRequests, Decoded: true}, true, false},
		{"bad gateway", &telegramAPIError{StatusCode: http.StatusBadGateway}, true, false},
		{"stalled", fmt.Errorf("document %w", errUploadStalled), true, false},
		{"delivered", nil, true, false},
	} {
		receipt := documentReceipt{written: scenario.written}
		if got := receipt.unanswered(scenario.err); got != scenario.want {
			t.Errorf("%s: unanswered = %t, want %t", scenario.name, got, scenario.want)
		}
	}
	if isRetryableUploadError(fmt.Errorf("%w: %v", errUploadUnconfirmed, context.DeadlineExceeded)) {
		t.Error("an unconfirmed upload would be repeated")
	}
}
