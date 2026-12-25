package app

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func testMiniApp(test *testing.T, capacity int) *miniApp {
	test.Helper()
	bot := newChargeTestBot(test, capacity)
	bot.maxFileBytes = 1 << 20
	store, err := openTelegramStore(filepath.Join(test.TempDir(), "telegram.db"))
	if err != nil {
		test.Fatal(err)
	}
	test.Cleanup(func() { store.Close() })
	bot.store = store
	if err := bot.userLimiter.restoreQuota(store, ""); err != nil {
		test.Fatal(err)
	}
	app := newMiniApp(bot, "https://mini.example.org")
	app.album = func(_ context.Context, store, id string) (miniAlbum, error) {
		return miniAlbum{miniCard: miniCard{Kind: "album", ID: id, Storefront: store, Name: "专辑"},
			Revision: "v1", Tracks: []miniTrack{
				{ID: "101", Name: "第一首", Available: true},
				{ID: "102", Name: "第二首", Available: true},
				{ID: "103", Name: "不可用"},
			}}, nil
	}
	test.Setenv("AMDL_TMPDIR", test.TempDir())
	app.prepare = func(_ context.Context, _ miniSource, _ miniOptions, id, dir string) (string, error) {
		path := filepath.Join(dir, "track.m4a")
		return path, os.WriteFile(path, []byte(id), 0600)
	}
	return app
}

func signedMiniData(owner int64, date time.Time, kind string) string {
	fields := url.Values{
		"user":      {fmt.Sprintf(`{"id":%d,"first_name":"测试 / & +"}`, owner)},
		"auth_date": {strconv.FormatInt(date.Unix(), 10)},
		"chat_type": {kind},
		"query_id":  {strconv.FormatInt(time.Now().UnixNano(), 10)},
		"signature": {"test-signature"},
	}
	var lines []string
	for _, name := range []string{"auth_date", "chat_type", "query_id", "signature", "user"} {
		lines = append(lines, name+"="+fields.Get(name))
	}
	secret := hmac.New(sha256.New, []byte("WebAppData"))
	secret.Write([]byte("test-token"))
	check := hmac.New(sha256.New, secret.Sum(nil))
	check.Write([]byte(strings.Join(lines, "\n")))
	fields.Set("hash", hex.EncodeToString(check.Sum(nil)))
	return fields.Encode()
}

func miniRequest(handler http.Handler, token, method, path, key string, body any) *httptest.ResponseRecorder {
	data, err := json.Marshal(body)
	if err != nil {
		panic(err)
	}
	req := httptest.NewRequest(method, "/api/v1/"+path, bytes.NewReader(data))
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Idempotency-Key", key)
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, req)
	return recorder
}

func miniResponse[Result any](test *testing.T, response *httptest.ResponseRecorder, want int) Result {
	test.Helper()
	var result Result
	if response.Code != want || json.Unmarshal(response.Body.Bytes(), &result) != nil {
		test.Fatalf("expected status %d, got %d: %s", want, response.Code, response.Body)
	}
	return result
}

func miniLogin(test *testing.T, app *miniApp, owner int64) string {
	test.Helper()
	if app.privateButton("private", owner, owner) == nil {
		test.Fatal("missing private button")
	}
	body := map[string]string{"initData": signedMiniData(owner, time.Now(), "private")}
	response := miniRequest(app.handler(), "", "POST", "session", "", body)
	return miniResponse[map[string]string](test, response, 200)["token"]
}

func testSelection(ids ...string) miniSelection {
	return miniSelection{Source: miniSource{Kind: "album", ID: "123", Storefront: "us", Revision: "v1"},
		TrackIDs: ids, Options: miniOptions{Format: "aac", Delivery: "individual"}}
}

func TestMiniSession(t *testing.T) {
	app := testMiniApp(t, 2)
	handler := app.handler()
	now := time.Now()
	data := signedMiniData(7, now, "private")
	login := func(raw string, want int) string {
		response := miniRequest(handler, "", "POST", "session", "", map[string]string{"initData": raw})
		return miniResponse[map[string]string](t, response, want)["token"]
	}
	if app.privateButton("group", 7, 7) != nil || app.privateButton("private", 9, 7) != nil {
		t.Fatal("entry allowed outside user's private chat")
	}
	login(data, 403)
	app.privateButton("private", 7, 7)
	login(signedMiniData(7, now.Add(-6*time.Minute), "private"), 401)
	login(signedMiniData(7, now.Add(time.Minute), "private"), 401)
	login(signedMiniData(7, now, "supergroup"), 403)
	login(strings.Replace(data, "private", "sender", 1), 401)
	login(data+"&user=7", 401)
	token := login(data, 200)
	login(data, 401)
	miniResponse[any](t, miniRequest(handler, token, "GET", "me", "", nil), 200)
	req := httptest.NewRequest("GET", "/api/v1/me", nil)
	req.Header.Set("Origin", "https://other.example.org")
	req.Header.Set("Authorization", "Bearer "+token)
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, req)
	miniResponse[any](t, response, 403)
	app.bot.userBlacklist = map[int64]bool{7: true}
	denied := miniResponse[map[string]string](t, miniRequest(handler, token, "GET", "me", "", nil), 403)
	if denied["code"] != "access_denied" {
		t.Fatal("missing access revocation signal")
	}
	if _, err := app.db.Exec("UPDATE mini_sessions SET expires=0"); err != nil {
		t.Fatal(err)
	}
	miniResponse[any](t, miniRequest(handler, token, "GET", "me", "", nil), 401)
}

func TestMiniLibrary(t *testing.T) {
	app := testMiniApp(t, 1)
	handler := app.handler()
	user, other := miniLogin(t, app, 7), miniLogin(t, app, 8)
	favorite := "favorites/123?storefront=us"
	for range 2 {
		miniResponse[any](t, miniRequest(handler, user, "PUT", favorite, "", nil), 200)
	}
	for token, count := range map[string]int{user: 1, other: 0} {
		list := miniResponse[struct{ Items []miniCard }](t, miniRequest(handler, token, "GET", "favorites", "", nil), 200)
		album := miniResponse[miniAlbum](t, miniRequest(handler, token, "GET", "albums/123?storefront=us", "", nil), 200)
		if len(list.Items) != count || album.Saved != (count > 0) {
			t.Fatalf("inconsistent favorites: %+v %+v", list, album)
		}
	}
	miniResponse[any](t, miniRequest(handler, user, "DELETE", favorite, "", nil), 200)
	options := miniOptions{Format: "flac", Delivery: "zip", EmbedCover: true}
	miniResponse[any](t, miniRequest(handler, user, "PATCH", "me/preferences", "", options), 200)
	for _, token := range []string{user, other} {
		me := miniResponse[struct{ Preferences miniOptions }](t, miniRequest(handler, token, "GET", "me", "", nil), 200)
		if (me.Preferences == options) != (user == token) {
			t.Fatalf("unexpected preferences: %+v", me)
		}
	}
	card := miniResponse[miniCard](t, miniRequest(handler, user, "POST", "resolve", "", map[string]string{"url": "https://music.apple.com/us/album/name/123?i=101"}), 200)
	if card.ID != "101" || card.Kind != "song" || card.Storefront != "us" {
		t.Fatalf("invalid resolved song: %+v", card)
	}
}

func TestMiniSubmission(t *testing.T) {
	app := testMiniApp(t, 2)
	handler := app.handler()
	user, other := miniLogin(t, app, 7), miniLogin(t, app, 8)
	create := func(key string, body miniSelection) *httptest.ResponseRecorder {
		return miniRequest(handler, user, "POST", "tasks", key, body)
	}
	selection := testSelection("102", "101")
	miniResponse[any](t, create("", selection), 400)
	for _, invalid := range []miniSelection{testSelection(), testSelection("104"), testSelection("103"), testSelection("101", "101")} {
		miniResponse[any](t, create("key", invalid), 400)
	}
	changed := selection
	changed.Source.Revision = "old"
	miniResponse[any](t, create("key", changed), 409)
	responses := make([]*httptest.ResponseRecorder, 6)
	var group sync.WaitGroup
	for index := range responses {
		group.Go(func() { responses[index] = create("key", selection) })
	}
	group.Wait()
	task := miniResponse[miniTask](t, responses[0], 200)
	for _, response := range responses {
		if duplicate := miniResponse[miniTask](t, response, 200); duplicate.ID != task.ID {
			t.Fatal("duplicate submission created new task")
		}
	}
	if task.Items[0].ID != "102" || len(app.bot.downloadQueue) != 1 {
		t.Fatal("selection order or queue count incorrect")
	}
	miniResponse[any](t, create("key", testSelection("101")), 409)
	miniResponse[any](t, create("second", selection), 429)
	for token, count := range map[string]int{user: 1, other: 0} {
		batch := miniResponse[[]miniTask](t, miniRequest(handler, token, "GET", "tasks?id="+task.ID+"&id=missing", "", nil), 200)
		if len(batch) != count {
			t.Fatalf("batch read returned %d tasks, want %d", len(batch), count)
		}
	}
	for _, suffix := range []string{"", "/cancel", "/retry-failed"} {
		method := "POST"
		if suffix == "" {
			method = "GET"
		}
		miniResponse[any](t, miniRequest(handler, other, method, "tasks/"+task.ID+suffix, "key", struct{}{}), 404)
	}
	miniResponse[any](t, miniRequest(handler, user, "POST", "tasks/"+task.ID+"/cancel", "", nil), 200)
	miniResponse[any](t, miniRequest(handler, user, "POST", "tasks/"+task.ID+"/retry-failed", "retry", struct{}{}), 409)
	runMiniQueue(t, app)
	if result, err := app.readTask(7, task.ID); err != nil || result.Status != "cancelled" {
		t.Fatalf("cancelled task executed: %+v %v", result, err)
	}
}

func runMiniQueue(test *testing.T, app *miniApp) {
	test.Helper()
	select {
	case request := <-app.bot.downloadQueue:
		if err := request.run(app.bot, context.Background()); err != nil {
			test.Fatal(err)
		}
	default:
		test.Fatal("no worker queued")
	}
}

func TestMiniQueueRefund(t *testing.T) {
	app := testMiniApp(t, 0)
	token := miniLogin(t, app, 7)
	miniResponse[any](t, miniRequest(app.handler(), token, "POST", "tasks", "new", testSelection("101")), 503)
	status := app.bot.userLimiter.Status(7)
	var count int
	if err := app.db.QueryRow("SELECT (SELECT count(*) FROM mini_tasks)+(SELECT count(*) FROM user_quota)").Scan(&count); err != nil || count != 0 || status.Available != 1 {
		t.Fatalf("failed to roll back: rows=%d available=%d err=%v", count, status.Available, err)
	}
}

func TestMiniDelivery(t *testing.T) {
	for _, scenario := range []struct {
		name, delivery, failure, status string
		uploads, retry                  int
	}{
		{"individual", "individual", "", "succeeded", 2, 0},
		{"partial", "individual", "prepare", "partial", 1, 1},
		{"archive", "zip", "", "succeeded", 1, 0},
		{"incomplete", "zip", "prepare", "failed", 0, 2},
		{"ambiguous", "individual", "receipt", "needs_confirmation", 2, 0},
		{"rejected", "individual", "rejection", "failed", 2, 2},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			app := testMiniApp(t, 2)
			app.bot.userLimiter = newUserRateLimiter(true, 3600, 2, 2)
			var uploads atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, req *http.Request) {
				if strings.HasSuffix(req.URL.Path, "/sendDocument") {
					uploads.Add(1)
					if req.FormValue("chat_id") != "7" {
						t.Error("wrong recipient")
					}
					if scenario.delivery == "zip" {
						checkMiniZip(t, req)
					}
					switch scenario.failure {
					case "receipt":
						writer.WriteHeader(502)
						return
					case "rejection":
						writer.WriteHeader(400)
						fmt.Fprint(writer, `{"ok":false,"error_code":400,"description":"bad request"}`)
						return
					}
				}
				fmt.Fprint(writer, `{"ok":true,"result":{"message_id":1234}}`)
			}))
			defer server.Close()
			app.bot.apiBase = server.URL
			prepare := app.prepare
			app.prepare = func(ctx context.Context, source miniSource, options miniOptions, id, dir string) (string, error) {
				if scenario.failure == "prepare" && id == "102" {
					return "", errors.New("unavailable")
				}
				return prepare(ctx, source, options, id, dir)
			}
			token := miniLogin(t, app, 7)
			selection := testSelection("101", "102")
			selection.Options.Delivery = scenario.delivery
			handler := app.handler()
			task := miniResponse[miniTask](t, miniRequest(handler, token, "POST", "tasks", "new", selection), 200)
			runMiniQueue(t, app)
			if entries, err := os.ReadDir(os.Getenv("AMDL_TMPDIR")); err != nil || len(entries) != 0 {
				t.Fatalf("task files not cleaned: %v %v", entries, err)
			}
			path := "tasks/" + task.ID
			result := miniResponse[miniTask](t, miniRequest(handler, token, "GET", path, "", nil), 200)
			if result.Status != scenario.status || int(uploads.Load()) != scenario.uploads {
				t.Fatalf("unexpected result: %+v, uploads=%d", result, uploads.Load())
			}
			for _, item := range result.Items {
				if item.Status == "succeeded" && item.MessageID != 1234 {
					t.Fatal("missing receipt")
				}
			}
			response := miniRequest(handler, token, "POST", path+"/retry-failed", "retry", struct{}{})
			if scenario.retry == 0 {
				if response.Code != 409 || len(app.bot.downloadQueue) != 0 {
					t.Fatalf("unexpected retry: %d %s", response.Code, response.Body)
				}
			} else {
				retry := miniResponse[miniTask](t, response, 200)
				if len(retry.Items) != scenario.retry || retry.Parent != task.ID || retry.Items[scenario.retry-1].ID != "102" {
					t.Fatalf("invalid retry: %+v", retry)
				}
			}
		})
	}
}

func checkMiniZip(test *testing.T, request *http.Request) {
	test.Helper()
	file, header, err := request.FormFile("document")
	if err != nil {
		test.Error(err)
		return
	}
	defer file.Close()
	archive, err := zip.NewReader(file, header.Size)
	if err != nil || header.Filename != "专辑.zip" || len(archive.File) != 2 {
		test.Errorf("unexpected archive %s: %v", header.Filename, err)
		return
	}
	for index, name := range []string{"001 - 第一首.m4a", "002 - 第二首.m4a"} {
		entry := archive.File[index]
		reader, err := entry.Open()
		if err != nil {
			test.Error(err)
			continue
		}
		value, err := io.ReadAll(reader)
		reader.Close()
		if err != nil || entry.Name != name || string(value) != strconv.Itoa(101+index) {
			test.Errorf("unexpected ZIP member %s: %q %v", entry.Name, value, err)
		}
	}
}

func TestMiniWorkerFailure(t *testing.T) {
	for _, scenario := range []string{"panic", "checkpoint"} {
		t.Run(scenario, func(t *testing.T) {
			app := testMiniApp(t, 1)
			token := miniLogin(t, app, 7)
			task := miniResponse[miniTask](t, miniRequest(app.handler(), token, "POST", "tasks", "new", testSelection("101")), 200)
			if scenario == "panic" {
				app.prepare = func(context.Context, miniSource, miniOptions, string, string) (string, error) {
					panic("interrupted")
				}
				func() {
					defer func() {
						if recover() != "interrupted" {
							t.Fatal("worker panic did not reach supervisor")
						}
					}()
					runMiniQueue(t, app)
				}()
			} else {
				if _, err := app.db.Exec(`CREATE TRIGGER reject_delivery BEFORE UPDATE ON mini_tasks
					WHEN NEW.status='delivering' BEGIN SELECT RAISE(ABORT, 'checkpoint failed'); END`); err != nil {
					t.Fatal(err)
				}
				if err := app.execute(context.Background(), 7, task.ID); err == nil {
					t.Fatal("expected checkpoint failure")
				}
			}
			result, err := app.readTask(7, task.ID)
			if err != nil || result.Status != "failed" || result.Items[0].Status != "failed" || len(app.running) != 0 {
				t.Fatalf("unexpected failure handling: %+v %v", result, err)
			}
			if entries, err := os.ReadDir(os.Getenv("AMDL_TMPDIR")); err != nil || len(entries) > 0 {
				t.Fatalf("work files left after failure: %v %v", entries, err)
			}
		})
	}
}

func TestRecoveryFullSharedQueue(test *testing.T) {
	app := testMiniApp(test, defaultQueueSize+downloadWorkerPoolSize)
	token := miniLogin(test, app, 7)
	task := miniResponse[miniTask](test, miniRequest(app.handler(), token, "POST", "tasks", "recover", testSelection("101")), 200)
	<-app.bot.downloadQueue
	state := &telegramPersistedState{}
	for index := range defaultQueueSize + downloadWorkerPoolSize - 1 {
		id := strconv.Itoa(index + 1)
		state.Requests = append(state.Requests, telegramPersistedRequest{
			RequestID: id, ChatID: 42, TaskType: telegramTaskCover, MediaType: mediaTypeAlbum, MediaID: id, State: "queued",
		})
	}
	app.bot.applyRuntimeState(state)
	if app.bot.trySendDownloadRequest(&downloadRequest{}) {
		test.Fatal("normal submission used capacity reserved for recovery")
	}
	if err := app.restoreTasks(); err != nil {
		test.Fatal(err)
	}
	stored, err := app.readTask(7, task.ID)
	if err != nil || stored.Status != "queued" || len(app.bot.downloadQueue) != defaultQueueSize+downloadWorkerPoolSize {
		test.Fatalf("lost queued work during recovery: status=%q queue=%d err=%v", stored.Status, len(app.bot.downloadQueue), err)
	}
	for len(app.bot.downloadQueue) > defaultQueueSize {
		<-app.bot.downloadQueue
	}
	if app.bot.trySendDownloadRequest(&downloadRequest{}) {
		test.Fatal("full queue accepted new work after recovery")
	}
	<-app.bot.downloadQueue
	if !app.bot.trySendDownloadRequest(&downloadRequest{}) {
		test.Fatal("normal submission did not resume once space became available")
	}
}

func TestMiniInterrupt(t *testing.T) {
	app := testMiniApp(t, 2)
	token := miniLogin(t, app, 7)
	handler := app.handler()
	task := miniResponse[miniTask](t, miniRequest(handler, token, "POST", "tasks", "new", testSelection("101", "102")), 200)
	<-app.bot.downloadQueue
	if err := app.restoreTasks(); err != nil || len(app.bot.downloadQueue) != 1 {
		t.Fatalf("queue recovery failed: %v", err)
	}
	started := make(chan struct{})
	done := make(chan error, 1)
	app.prepare = func(ctx context.Context, source miniSource, options miniOptions, id, dir string) (string, error) {
		close(started)
		<-ctx.Done()
		return "", ctx.Err()
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	go func() { done <- (<-app.bot.downloadQueue).run(app.bot, ctx) }()
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal("worker did not start")
	}
	miniResponse[any](t, miniRequest(handler, token, "POST", "tasks/"+task.ID+"/cancel", "", nil), 200)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	result, err := app.readTask(7, task.ID)
	if err != nil || result.Status != "cancelled" || result.Items[0].Status != "cancelled" {
		t.Fatalf("cancellation failed: %+v %v", result, err)
	}
	task.Status = "delivering"
	task.Items[0].Status, task.Items[0].MessageID = "succeeded", 42
	task.Items[1].Status = "delivering"
	if err := app.save(7, &task); err != nil {
		t.Fatal(err)
	}
	if err := app.restoreTasks(); err != nil {
		t.Fatal(err)
	}
	result, err = app.readTask(7, task.ID)
	if err != nil || result.Status != "needs_confirmation" || result.Items[0].MessageID != 42 || result.Items[1].Status != "needs_confirmation" || len(app.bot.downloadQueue) != 0 {
		t.Fatalf("invalid interrupted delivery handling: %+v %v", result, err)
	}
}

// Everyone who may use the bot may send any album, without a list of them.
func TestMiniAppSendsAnyAlbum(t *testing.T) {
	app := testMiniApp(t, 3)
	handler := app.handler()
	for index, source := range []miniSource{
		{Kind: "album", ID: "123", Storefront: "us", Revision: "v1"},
		{Kind: "album", ID: "987654321", Storefront: "us", Revision: "v1"},
		{Kind: "album", ID: "123", Storefront: "cn", Revision: "v1"},
	} {
		selection := testSelection("101")
		selection.Source = source
		user := miniLogin(t, app, int64(7+index)) // one each: quotas still apply
		task := miniResponse[miniTask](t, miniRequest(handler, user, "POST", "tasks", "key", selection), 200)
		if task.Status != "queued" || task.Source != source {
			t.Fatalf("album %+v was not queued: %+v", source, task)
		}
	}
}
