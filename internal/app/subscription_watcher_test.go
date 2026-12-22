package app

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"path"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	apputils "github.com/wuuduf/applemusic-telegram-bot/utils"
	"github.com/wuuduf/applemusic-telegram-bot/utils/nethttp"
)

func releasedOn(id, date string) apputils.SearchResultItem {
	return apputils.SearchResultItem{ID: id, Name: "Album " + id, Artist: "Artist", Detail: date}
}

func albumIDs(albums []apputils.SearchResultItem) string {
	ids := []string{}
	for _, album := range albums {
		ids = append(ids, album.ID)
	}
	return strings.Join(ids, ",")
}

func onDay(date string) time.Time {
	day, _ := time.Parse(time.DateOnly, date)
	return day.Add(12 * time.Hour)
}

func TestSubscriptionFindsEveryNewAlbumOnce(t *testing.T) {
	old := releasedOn("100", "2025-01-01")
	subscription := telegramSubscription{Since: "2026-12-01"}
	for _, step := range []struct {
		name, today string
		listed      []apputils.SearchResultItem
		want        string
	}{
		{"nothing new", "2026-12-10", []apputils.SearchResultItem{old}, ""},
		{"two albums in one interval", "2026-12-18", []apputils.SearchResultItem{releasedOn("202", "2026-12-18"), releasedOn("201", "2026-12-17"), old}, "201,202"},
		{"the same list again", "2026-12-19", []apputils.SearchResultItem{releasedOn("202", "2026-12-18"), releasedOn("201", "2026-12-17"), old}, ""},
		{"newest albums taken down", "2026-12-19", []apputils.SearchResultItem{old}, ""},
		{"an album listed again", "2026-12-20", []apputils.SearchResultItem{releasedOn("202", "2026-12-18"), old}, ""},
		{"announced for a later date", "2026-12-20", []apputils.SearchResultItem{releasedOn("300", "2027-03-01"), old}, ""},
		{"release day of the announced album", "2027-03-01", []apputils.SearchResultItem{releasedOn("300", "2027-03-01"), old}, "300"},
		{"no full date", "2027-03-02", []apputils.SearchResultItem{releasedOn("400", "2027")}, ""},
	} {
		if got := albumIDs(subscription.observeAlbums(step.listed, onDay(step.today))); got != step.want {
			t.Errorf("%s: new albums %q, want %q", step.name, got, step.want)
		}
	}
}

func TestSubscriptionOfOlderVersionContinues(t *testing.T) {
	listed := []apputils.SearchResultItem{
		releasedOn("300", "2026-12-18"), releasedOn("201", "2026-12-10"), releasedOn("200", "2026-12-10"), releasedOn("100", "2025-01-01"),
	}
	for _, scenario := range []struct {
		name string
		old  telegramSubscription
		want string
	}{
		{"last album still listed", telegramSubscription{LastSeenAlbum: "200", LastCheckAt: onDay("2026-12-15")}, "300"},
		{"album released on the day of the last check", telegramSubscription{LastSeenAlbum: "100", LastCheckAt: onDay("2026-12-18")}, "300"},
		{"last album taken down", telegramSubscription{LastSeenAlbum: "999", LastCheckAt: onDay("2026-12-15")}, "300"},
		{"up to date", telegramSubscription{LastSeenAlbum: "300", LastCheckAt: onDay("2026-12-18")}, ""},
		{"never checked", telegramSubscription{CreatedAt: onDay("2026-12-15")}, "300"},
	} {
		if got := albumIDs(scenario.old.observeAlbums(listed, onDay("2026-12-21"))); got != scenario.want {
			t.Errorf("%s: new albums %q, want %q", scenario.name, got, scenario.want)
		}
	}
}

// subscriptionEnv is a running bot with one subscription. Its fake catalog
// does not know the albums while fail is set; otherwise each has one track,
// which the bot delivers from its file_id cache.
type subscriptionEnv struct {
	*e2eEnv
	bot *TelegramBot

	mu        sync.Mutex
	fail      bool
	requested []string
}

func newSubscriptionEnv(t *testing.T) *subscriptionEnv {
	env := &subscriptionEnv{e2eEnv: newE2EEnv(t, nil)}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		env.mu.Lock()
		defer env.mu.Unlock()
		id := path.Base(r.URL.Path)
		if path.Base(path.Dir(r.URL.Path)) != "albums" {
			http.NotFound(w, r)
			return
		}
		env.requested = append(env.requested, id)
		if env.fail {
			http.NotFound(w, r)
			return
		}
		fmt.Fprintf(w, `{"data":[{"id":%q,"type":"albums","attributes":{"name":"Album","artistName":"Artist","releaseDate":"2026-12-18"},
			"relationships":{"tracks":{"data":[{"id":"9%s","type":"songs","attributes":{"name":"Song","artistName":"Artist"}}]}}}]}`, id, id)
	}))
	t.Cleanup(server.Close)
	nethttp.Client().Transport = hostRewriteTransport{target: server.URL}

	env.bot = env.start().bot
	settings := normalizeChatSettings(env.bot.getChatSettings(e2eChatID))
	for _, id := range []string{"201", "202"} {
		env.bot.storeCachedAudio("9"+id, CachedAudio{FileID: "file-" + id, FileSize: 10, Format: settings.Format, AACType: settings.AACType, CreatedAt: time.Now()})
	}
	env.bot.subscriptionMu.Lock()
	defer env.bot.subscriptionMu.Unlock()
	env.bot.subscriptions = map[string]telegramSubscription{"s1": {
		ID: "s1", Kind: telegramSubscriptionKindArtist, TargetID: "9", Storefront: "us", Enabled: true,
		DeliveryChatID: e2eChatID, Since: "2026-01-01",
	}}
	return env
}

// check lets the watcher look for releases as if it were the given time, and
// returns the albums it tried to download.
func (env *subscriptionEnv) check(t *testing.T, now time.Time, albums []apputils.SearchResultItem, fail bool) string {
	t.Helper()
	env.mu.Lock()
	env.fail, env.requested = fail, nil
	env.mu.Unlock()
	env.bot.recordArtistAlbums("s1", albums, now)
	env.bot.deliverSubscriptionReleases("s1", now)
	(&e2eRuntime{bot: env.bot}).waitIdle(t, env.telegram)
	env.mu.Lock()
	defer env.mu.Unlock()
	slices.Sort(env.requested)
	return strings.Join(slices.Compact(env.requested), ",")
}

func (env *subscriptionEnv) deliveries() string {
	out := []string{}
	for _, release := range env.bot.listTemporaryReleases() {
		for _, delivery := range release.Deliveries {
			out = append(out, fmt.Sprintf("%s:%d", release.AlbumID, delivery.Failures))
		}
	}
	slices.Sort(out)
	return strings.Join(out, ",")
}

func TestSubscriptionRetriesFailedDeliveries(t *testing.T) {
	env := newSubscriptionEnv(t)
	now := time.Now()
	today := now.UTC().Format(time.DateOnly)
	albums := []apputils.SearchResultItem{releasedOn("202", today), releasedOn("201", today)}
	if got := env.check(t, now, albums, true); got != "201,202" || env.deliveries() != "201:1,202:1" {
		t.Fatalf("first check downloaded %q, open deliveries %q", got, env.deliveries())
	}
	if got := env.check(t, now.Add(30*time.Minute), albums, true); got != "" {
		t.Fatalf("a failed delivery was repeated too early: %q", got)
	}
	if got := env.check(t, now.Add(2*time.Hour), albums, false); got != "201,202" || env.deliveries() != "" {
		t.Fatalf("retry downloaded %q, open deliveries %q", got, env.deliveries())
	}
	if got := env.check(t, now.Add(3*time.Hour), albums, false); got != "" {
		t.Fatalf("a delivered album was sent again: %q", got)
	}
}

func TestSubscriptionGivesUpAfterTheLastRetry(t *testing.T) {
	env := newSubscriptionEnv(t)
	now := time.Now()
	albums := []apputils.SearchResultItem{releasedOn("201", now.UTC().Format(time.DateOnly))}
	attempts := 0
	for hour := range 24 * 7 {
		if env.check(t, now.Add(time.Duration(hour)*time.Hour), albums, true) != "" {
			attempts++
		}
	}
	if attempts != 1+maxSubscriptionDeliveryRetries || env.deliveries() != "" {
		t.Fatalf("%d attempts, open deliveries %q", attempts, env.deliveries())
	}
}

func TestSubscriptionDeliveryLostInARestartIsRepeated(t *testing.T) {
	bot := newChargeTestBot(t, 1)
	bot.temporaryReleases = map[string]telegramTemporaryRelease{"r1": {
		ID: "r1", SubscriptionID: "s1", AlbumID: "201",
		Deliveries: []telegramReleaseDelivery{{ChatID: 1, Queued: true}, {ChatID: 2, Queued: true}},
	}}
	bot.activeRequests = map[string]telegramPersistedRequest{"q": {RequestID: "q", ChatID: 2, ReleaseID: "r1"}}
	bot.requeueLostReleaseDeliveries()
	deliveries := bot.temporaryReleases["r1"].Deliveries
	if deliveries[0].Queued || deliveries[0].Failures != 1 || !deliveries[1].Queued {
		t.Fatalf("unexpected deliveries: %+v", deliveries)
	}
}

func TestResumedSubscriptionSkipsThePause(t *testing.T) {
	bot := newChargeTestBot(t, 1)
	bot.subscriptions = map[string]telegramSubscription{"s1": {ID: "s1", Since: "2026-01-01"}}
	resumed, changed, ok := bot.setSubscriptionEnabled("s1", true)
	if !ok || !changed || resumed.Since != time.Now().UTC().Format(time.DateOnly) {
		t.Fatalf("unexpected subscription: %+v", resumed)
	}
}
