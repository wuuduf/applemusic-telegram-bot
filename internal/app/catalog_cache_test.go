package app

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	nethttp "github.com/wuuduf/applemusic-telegram-bot/utils/nethttp"
)

// stubAppleMusic answers all Apple Music requests of the test with handler and
// returns their number.
func stubAppleMusic(t *testing.T, handler http.HandlerFunc) *atomic.Int32 {
	t.Helper()
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		w.Header().Set("Content-Type", "application/json")
		handler(w, r)
	}))
	t.Cleanup(server.Close)
	client := nethttp.Client()
	previous := client.Transport
	client.Transport = hostRewriteTransport{target: server.URL}
	t.Cleanup(func() { client.Transport = previous })
	return &requests
}

func TestMiniChartsAreShared(t *testing.T) {
	var empty atomic.Bool
	empty.Store(true)
	requests := stubAppleMusic(t, func(w http.ResponseWriter, r *http.Request) {
		if empty.Load() {
			_, _ = io.WriteString(w, `{"results":{}}`)
			return
		}
		kind := r.URL.Query().Get("types")
		fmt.Fprintf(w, `{"results":{%q:[{"next":"/more","data":[{"id":"1","type":%q,"attributes":{"name":"%s %s"}}]}]}}`, kind, kind, r.URL.Path, kind)
	})
	app := testMiniApp(t, 1)
	app.bot.appleToken = "test-token"
	handler := app.handler()
	first, second := miniLogin(t, app, 7), miniLogin(t, app, 8)
	load := func(token, path string) miniPage {
		return miniResponse[miniPage](t, miniRequest(handler, token, "GET", path, "", nil), 200)
	}
	const albums = "search?storefront=us&offset=0&q=&kind=album"
	if page := load(first, albums); len(page.Items) != 0 || page.Items == nil {
		t.Fatalf("unexpected empty chart: %+v", page)
	}
	empty.Store(false)
	page := load(first, albums) // the empty answer must not stick
	if len(page.Items) != 1 || !page.More || requests.Load() != 2 {
		t.Fatalf("after %d requests: %+v", requests.Load(), page)
	}
	if again := load(second, albums); again.Items[0] != page.Items[0] || again.More != page.More || requests.Load() != 2 {
		t.Fatalf("second user caused request %d and got %+v", requests.Load(), again)
	}
	for index, path := range []string{"search?storefront=jp&q=&kind=album", "search?storefront=us&q=&kind=song", "search?storefront=us&q=&kind=album&offset=20"} {
		if other := load(first, path); other.Items[0] == page.Items[0] && index < 2 {
			t.Fatalf("%s got the wrong chart: %+v", path, other)
		}
		if got := requests.Load(); got != int32(3+index) {
			t.Fatalf("%s: %d requests, want its own", path, got)
		}
	}
	app.charts.now = func() time.Time { return time.Now().Add(miniChartTTL + time.Second) }
	if load(first, albums); requests.Load() != 6 {
		t.Fatalf("expired chart was not requested again (%d requests)", requests.Load())
	}
}

func TestMiniChartFailureIsNotKept(t *testing.T) {
	var broken atomic.Bool
	broken.Store(true)
	stubAppleMusic(t, func(w http.ResponseWriter, _ *http.Request) {
		if broken.Load() {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		_, _ = io.WriteString(w, `{"results":{"albums":[{"data":[{"id":"1","type":"albums"}]}]}}`)
	})
	app := testMiniApp(t, 1)
	app.bot.appleToken = "test-token"
	token := miniLogin(t, app, 7)
	const path = "search?storefront=us&q=&kind=album"
	miniResponse[any](t, miniRequest(app.handler(), token, "GET", path, "", nil), 502)
	broken.Store(false)
	miniResponse[any](t, miniRequest(app.handler(), token, "GET", path, "", nil), 200)
}

func TestMiniAlbumIsReusedButCheckedOnSubmission(t *testing.T) {
	app := testMiniApp(t, 2)
	handler := app.handler()
	user, other := miniLogin(t, app, 7), miniLogin(t, app, 8)
	var loads atomic.Int32
	var revision atomic.Value
	revision.Store("v1")
	current := app.album
	app.album = func(ctx context.Context, store, id string) (miniAlbum, error) {
		loads.Add(1)
		album, err := current(ctx, store, id)
		album.Revision = revision.Load().(string)
		return album, err
	}
	show := func(token string) miniAlbum {
		return miniResponse[miniAlbum](t, miniRequest(handler, token, "GET", "albums/123?storefront=us", "", nil), 200)
	}
	show(user)
	miniResponse[any](t, miniRequest(handler, user, "PUT", "favorites/123?storefront=us", "", nil), 200)
	if !show(user).Saved || show(other).Saved {
		t.Fatal("the shared album must not carry the favorite of one user to another")
	}
	if loads.Load() != 1 {
		t.Fatalf("showing and saving one album took %d requests", loads.Load())
	}

	// The album changes while the user picks songs. The submission notices,
	// and the album it asks the user to reopen has to be the new one.
	revision.Store("v2")
	miniResponse[any](t, miniRequest(handler, user, "POST", "tasks", "first", testSelection("101")), 409)
	reopened := show(user)
	if reopened.Revision != "v2" || loads.Load() != 2 {
		t.Fatalf("reopened album has revision %s after %d requests", reopened.Revision, loads.Load())
	}
	selection := testSelection("101")
	selection.Source.Revision = reopened.Revision
	miniResponse[miniTask](t, miniRequest(handler, user, "POST", "tasks", "second", selection), 200)
	if loads.Load() != 3 {
		t.Fatalf("the submission must check the current album (%d requests)", loads.Load())
	}
}

func TestMiniSharedRequestOutlivesItsUser(t *testing.T) {
	app := testMiniApp(t, 1)
	started, release := make(chan struct{}), make(chan struct{})
	current := app.album
	app.album = func(ctx context.Context, store, id string) (miniAlbum, error) {
		close(started)
		<-release
		if ctx.Err() != nil {
			return miniAlbum{}, ctx.Err()
		}
		return current(ctx, store, id)
	}
	leaving, leave := context.WithCancel(context.Background())
	var group sync.WaitGroup
	group.Go(func() { _, _ = app.cachedAlbum(leaving, "us", "123") })
	<-started
	group.Go(func() {
		if album, err := app.cachedAlbum(context.Background(), "us", "123"); err != nil || album.ID != "123" {
			t.Errorf("waiting user got %+v, %v", album, err)
		}
	})
	leave()
	close(release)
	group.Wait()
}

func TestArtistPagesComeFromOneList(t *testing.T) {
	const total = 250
	requests := stubAppleMusic(t, func(w http.ResponseWriter, r *http.Request) {
		offset, _ := strconv.Atoi(r.URL.Query().Get("offset"))
		limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
		kind := r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]
		var page struct {
			Next string           `json:"next,omitempty"`
			Data []map[string]any `json:"data"`
		}
		for index := offset; index < min(offset+limit, total); index++ {
			date := time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC).AddDate(0, 0, index).Format(time.DateOnly)
			page.Data = append(page.Data, map[string]any{"id": fmt.Sprint(1000 + index), "type": kind,
				"attributes": map[string]any{"name": fmt.Sprintf("%s %d", kind, index), "releaseDate": date, "url": "https://music.apple.com/us/album/x/1"}})
		}
		if offset+limit < total {
			page.Next = fmt.Sprintf("%s?offset=%d", r.URL.Path, offset+limit)
		}
		_ = json.NewEncoder(w).Encode(page)
	})
	bot := newChargeTestBot(t, 1)
	bot.searchLimit = 8
	bot.artistItems = newArtistItemsCache()
	bot.pending = make(map[int64]map[int]*PendingSelection)
	bot.pendingArtistModes = make(map[int64]map[int]*PendingArtistMode)

	bot.setPendingArtistMode(42, "77", "Artist", "us", 0, 300)
	bot.handleArtistModeSelection(42, 300, "albums")
	shown := func() string {
		pending := bot.pending[42][1]
		if pending == nil {
			t.Fatal("no selection panel")
		}
		var ids []string
		for _, item := range pending.Items {
			ids = append(ids, item.ID)
		}
		return strings.Join(ids, " ")
	}
	if got := shown(); got != "1249 1248 1247 1246 1245 1244 1243 1242" {
		t.Fatalf("first page: %s", got)
	}
	perList := requests.Load()
	for range 4 {
		bot.handlePage(42, 1, 1)
	}
	if got := shown(); got != "1217 1216 1215 1214 1213 1212 1211 1210" {
		t.Fatalf("fifth page: %s", got)
	}
	bot.handlePage(42, 1, -1)
	if got := shown(); got != "1225 1224 1223 1222 1221 1220 1219 1218" {
		t.Fatalf("back on the fourth page: %s", got)
	}
	if perList != 3 || requests.Load() != perList {
		t.Fatalf("turning pages took %d more requests (first page: %d)", requests.Load()-perList, perList)
	}

	// Callers own their page: changing it must not reach the shared list.
	page, more, err := bot.artistPage("artist_album", "us", "77", 0)
	if err != nil || !more {
		t.Fatalf("page: %v, more=%v", err, more)
	}
	page[0].ID = "changed"
	_ = append(page, page[0])
	for offset, want := range map[int]string{0: "1249", 8: "1241"} {
		if fresh, _, _ := bot.artistPage("artist_album", "us", "77", offset); fresh[0].ID != want {
			t.Fatalf("offset %d starts with %s, want %s", offset, fresh[0].ID, want)
		}
	}
	if last, more, _ := bot.artistPage("artist_album", "us", "77", 248); len(last) != 2 || more {
		t.Fatalf("last page has %d items, more=%v", len(last), more)
	}
	if videos, _, err := bot.artistPage("artist_mv", "us", "77", 0); err != nil || !strings.HasPrefix(videos[0].Name, "music-videos") || requests.Load() != 2*perList {
		t.Fatalf("music videos need their own list: %+v, %v (%d requests)", videos, err, requests.Load())
	}
	// The complete list must stay out of the saved runtime state.
	if state, err := json.Marshal(bot.pending); err != nil || strings.Contains(string(state), `"1249"`) {
		t.Fatalf("saved selection holds more than its page (%v)", err)
	}
}

func TestSongsOfAnAlbumShareTheThumbnail(t *testing.T) {
	dir, temp := t.TempDir(), t.TempDir()
	t.Setenv("TMPDIR", temp)
	runs, fail := filepath.Join(dir, "runs"), filepath.Join(dir, "fail")
	ffmpeg := filepath.Join(dir, "ffmpeg")
	script := fmt.Sprintf("#!/bin/sh\necho run >> %q\n[ -e %q ] && exit 1\nfor last; do :; done\ncp \"$3\" \"$last\"\n", runs, fail)
	if err := os.WriteFile(ffmpeg, []byte(script), 0755); err != nil {
		t.Fatal(err)
	}
	withConfigForTest(t, func() { Config.FFmpegPath = ffmpeg })

	var thumbs []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		thumb := ""
		if file, _, err := r.FormFile("thumbnail"); err == nil {
			data, _ := io.ReadAll(file)
			thumb = string(data)
		}
		thumbs = append(thumbs, thumb)
		_, _ = io.WriteString(w, `{"ok":true,"result":{"message_id":1,"audio":{"file_id":"audio"}}}`)
	}))
	defer server.Close()
	bot := &TelegramBot{token: "test-token", apiBase: server.URL, client: server.Client(), maxFileBytes: 1 << 20}
	session := newDownloadSession(Config)
	cover := filepath.Join(dir, "cover.jpg")
	setCover := func(content string) {
		if err := os.WriteFile(cover, []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
	send := func(name string) {
		song := filepath.Join(dir, name+".m4a")
		if err := os.WriteFile(song, []byte("audio"), 0600); err != nil {
			t.Fatal(err)
		}
		session.recordDownloadedFile(song, AudioMeta{Title: name, DurationMillis: 1000})
		if err := bot.sendAudioFile(session, 42, song, 0, nil, telegramFormatAac); err != nil {
			t.Fatal(err)
		}
	}
	check := func(what string, wantRuns int, wantThumb string) {
		t.Helper()
		data, _ := os.ReadFile(runs)
		if got := strings.Count(string(data), "run"); got != wantRuns {
			t.Fatalf("%s: ffmpeg ran %d times, want %d", what, got, wantRuns)
		}
		if got := thumbs[len(thumbs)-1]; got != wantThumb {
			t.Fatalf("%s: sent thumbnail %q, want %q", what, got, wantThumb)
		}
	}

	setCover("first cover")
	for index := range 12 {
		send(fmt.Sprint(index))
		check("song of the same album", 1, "first cover")
	}
	// Another album with the same name replaces the file in the shared folder.
	setCover("cover of the other album")
	send("other")
	check("song of another album", 2, "cover of the other album")

	// Without a thumbnail the song still goes out, and the next one tries again.
	if err := os.WriteFile(fail, nil, 0600); err != nil {
		t.Fatal(err)
	}
	setCover("third")
	send("failed")
	check("ffmpeg failure", 3, "")
	if err := os.Remove(fail); err != nil {
		t.Fatal(err)
	}
	send("again")
	check("after the failure", 4, "third")
	if left, _ := filepath.Glob(filepath.Join(temp, "amdl-thumb-*")); len(left) > 0 {
		t.Fatalf("temporary thumbnails were left behind: %v", left)
	}
}
