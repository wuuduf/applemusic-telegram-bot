package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
)

func seedMiniHistory(test *testing.T, app *miniApp, owner int64, id, status string, at time.Time) {
	test.Helper()
	task := miniTask{ID: id, Created: at, Status: status, Source: miniSource{Kind: "album", ID: "123"}}
	data, err := json.Marshal(task)
	if err != nil {
		test.Fatal(err)
	}
	if _, err := app.db.Exec(`INSERT INTO mini_tasks(id,owner,request_key,digest,status,value) VALUES(?,?,?,?,?,?)`,
		id, owner, id, "hash", status, string(data)); err != nil {
		test.Fatal(err)
	}
}

func TestMiniUnifiedHistory(t *testing.T) {
	app := testMiniApp(t, 1)
	app.bot.history = newDownloadHistoryWithStore(true, 30, "", app.bot.store)
	handler := app.handler()
	token := miniLogin(t, app, 7)
	now := time.Now().UTC()
	seedMiniHistory(t, app, 8, "private", "succeeded", now)
	seedMiniHistory(t, app, 7, "current", "queued", now)
	seedMiniHistory(t, app, 7, "past", "partial", now.Add(-2*time.Minute))
	for _, owner := range []int64{8, -7} {
		app.bot.history.Record(owner, downloadHistoryEntry{At: now, MediaType: "song", MediaID: "900", Success: true})
	}
	app.bot.history.Record(7, downloadHistoryEntry{At: now.Add(-time.Minute), MediaType: "song", MediaID: "unsafe/path", Result: "internal secret"})
	app.bot.history.Record(7, downloadHistoryEntry{At: now.Add(-3 * time.Minute), MediaType: "song", MediaID: "101", Result: "canceled"})
	type historyPage struct {
		Items []miniBotRecord `json:"items"`
		More  bool            `json:"more"`
	}
	read := func(params string) historyPage {
		response := miniRequest(handler, token, "GET", "tasks?"+params, "", nil)
		for _, forbidden := range []string{"unsafe/path", "internal secret", `"900"`, `"private"`} {
			if strings.Contains(response.Body.String(), forbidden) {
				t.Fatal("unsafe history", response.Body)
			}
		}
		return miniResponse[historyPage](t, response, 200)
	}
	items := read("source=all").Items
	if len(items) != 4 || items[0].ID != "current" || items[1].Origin != "bot" || items[1].MediaID != "" ||
		items[2].ID != "past" || items[3].Status != "cancelled" || items[3].MediaID != "101" {
		t.Fatalf("unexpected timeline: %+v", items)
	}
	if len(read("source=mini").Items) != 2 || len(read("source=bot").Items) != 2 {
		t.Fatal("source filters ignored")
	}
	miniResponse[any](t, miniRequest(handler, token, "GET", "tasks?source=other", "", nil), 400)
	private := app.bot.formatHistoryText(7, nil)
	group := app.bot.formatHistoryText(-7, nil)
	if !strings.Contains(private, "[Mini App] album:123") || !strings.Contains(private, "[Bot] song:101") ||
		strings.Contains(private, "internal secret") || strings.Contains(group, "[Mini App]") || !strings.Contains(group, "song:900") {
		t.Fatal(private, group)
	}
	for index := range miniPageSize {
		seedMiniHistory(t, app, 7, fmt.Sprintf("item-%d", index), "failed", now.Add(-time.Hour))
	}
	first, second := read(""), read(fmt.Sprintf("offset=%d", miniPageSize))
	seen := map[string]bool{}
	for _, item := range append(first.Items, second.Items...) {
		seen[item.ID] = true
	}
	if !first.More || second.More || len(second.Items) != 4 || len(seen) != miniPageSize+4 {
		t.Fatal("unstable pagination")
	}
	app.bot.history.enabled = false
	if len(read("source=bot").Items) != 0 || read("").Items[1].ID != "past" {
		t.Fatal("disabled history exposed Bot entries")
	}
}

func TestMiniArtistReleases(t *testing.T) {
	app := testMiniApp(t, 1)
	handler := app.handler()
	first, second := miniLogin(t, app, 7), miniLogin(t, app, 8)
	today := time.Now().UTC().Format(time.DateOnly)
	initial := miniCard{ID: "100", Name: "已有", Date: today}
	upcoming := miniCard{ID: "101", Name: "预售", Date: "2999-12-31"}
	albums := []miniCard{initial, upcoming}
	fetches := 0
	app.artist = func(_ context.Context, store, id string) (miniCard, error) {
		return miniCard{Kind: "artist", ID: id, Storefront: store, Name: "测试艺人"}, nil
	}
	app.releases = func(context.Context, string, string) ([]miniCard, error) {
		fetches++
		return albums, nil
	}
	path := "subscriptions/42?storefront=us"
	change := func(token, method string, want bool) {
		result := miniResponse[map[string]bool](t, miniRequest(handler, token, method, path, "", nil), 200)
		if result["subscribed"] != want {
			t.Fatal(method, result)
		}
	}
	change(first, "GET", false)
	change(first, "PUT", true)
	change(first, "PUT", true)
	change(second, "GET", false)
	change(second, "PUT", true)
	miniResponse[any](t, miniRequest(handler, first, "PUT", "subscriptions/bad?storefront=us", "", nil), 400)
	if fetches != 2 {
		t.Fatal("duplicate subscription reset baseline")
	}
	messages := map[int64][]string{}
	failing := true
	app.notify = func(owner int64, text string, _ any) error {
		if owner == 7 && failing {
			return errors.New("offline")
		}
		messages[owner] = append(messages[owner], text)
		return nil
	}
	check := func() {
		if err := app.checkReleases(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	check()
	if len(messages) != 0 || fetches != 3 {
		t.Fatal("baseline notification or duplicate catalog lookup")
	}
	release := miniCard{ID: "102", Date: today, Name: "新作"}
	albums = []miniCard{upcoming, release, initial, release, {ID: "103", Date: today}, {ID: "104", Date: "2000-01-01"}}
	check()
	if len(messages[7]) != 0 || len(messages[8]) != 2 || !strings.Contains(messages[8][0], "/us/album/102") {
		t.Fatal(messages)
	}
	restarted := newMiniApp(app.bot, app.publicURL)
	restarted.artist, restarted.releases, restarted.notify = app.artist, app.releases, app.notify
	app = restarted
	failing, albums = false, nil
	check()
	check()
	if len(messages[7]) != 2 || len(messages[8]) != 2 || app.bot.userLimiter.Status(7).Available != 1 || len(app.bot.downloadQueue) != 0 {
		t.Fatal("incorrect retry, quota or delivery", messages)
	}
	groups, err := app.releaseGroups(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	change(first, "DELETE", false)
	change(first, "PUT", true)
	app.bot.userBlacklist = map[int64]bool{8: true}
	for _, sub := range groups[[2]string{"us", "42"}] {
		sub.state.Pending = []miniCard{release}
		if err := app.deliverReleases(t.Context(), sub); err != nil {
			t.Fatal(err)
		}
	}
	if len(messages[7]) != 2 || len(messages[8]) != 2 {
		t.Fatal("delivered to stale subscription or revoked user")
	}
	change(first, "DELETE", false)
	list := miniResponse[struct{ Items []miniCard }](t, miniRequest(handler, first, "GET", "subscriptions", "", nil), 200)
	if len(list.Items) != 0 {
		t.Fatal("subscription leaked across users")
	}
}

func TestMiniAdminDashboard(t *testing.T) {
	app := testMiniApp(t, 1)
	app.bot.history = newDownloadHistoryWithStore(true, 30, "", app.bot.store)
	token := miniLogin(t, app, 7)
	handler := app.handler()
	read := func(want int) miniDashboard {
		response := miniRequest(handler, token, "GET", "admin/dashboard", "", nil)
		if strings.Contains(response.Body.String(), "secret") || strings.Contains(response.Body.String(), "access_denied") {
			t.Fatal(response.Body)
		}
		return miniResponse[miniDashboard](t, response, want)
	}
	read(403)
	app.bot.adminUsers = map[int64]bool{7: true}
	start := time.Now().UTC().Truncate(24*time.Hour).AddDate(0, 0, -6)
	seedMiniHistory(t, app, 8, "secret", "partial", start)
	seedMiniHistory(t, app, 9, "old", "failed", start.Add(-time.Second))
	app.bot.history.Record(-8, downloadHistoryEntry{At: start, Success: true})
	app.bot.history.Record(8, downloadHistoryEntry{At: time.Now(), Result: "secret"})
	app.bot.history.Record(8, downloadHistoryEntry{At: time.Now(), Result: "canceled by user"})
	app.bot.history.Record(8, downloadHistoryEntry{At: time.Now(), Result: "cancel request failed"})
	app.bot.history.Record(8, downloadHistoryEntry{At: start.Add(-time.Second), Result: "cancelled"})
	if _, err := app.db.Exec(`INSERT INTO mini_subscriptions VALUES
		(7,'us','42','a','{}','{}'),(8,'us','42','b','{}','{}'),(8,'jp','42','c','{}','{}')`); err != nil {
		t.Fatal(err)
	}
	stats := read(200)
	if stats.Days[0].Mini != 1 || stats.Days[0].Bot != 1 || stats.Days[6].Bot != 3 || stats.MiniStatus["partial"] != 1 ||
		stats.MiniStatus["failed"] != 0 || stats.BotStatus["cancelled"] != 1 || stats.BotStatus["failed"] != 2 ||
		stats.MiniUsers != 1 || stats.Subscribers != 2 || stats.Subscriptions != 3 || stats.Artists != 2 {
		t.Fatalf("incorrect dashboard: %+v", stats)
	}
	app.bot.history.enabled = false
	if stats := read(200); stats.BotHistoryEnabled || len(stats.BotStatus) != 0 || stats.Days[0].Bot != 0 {
		t.Fatal("disabled history counted")
	}
	delete(app.bot.adminUsers, 7)
	read(403)
	miniResponse[any](t, miniRequest(handler, token, "GET", "me", "", nil), 200)
}
