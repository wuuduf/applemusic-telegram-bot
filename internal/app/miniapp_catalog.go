package app

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/wuuduf/applemusic-telegram-bot/utils/ampapi"
)

var (
	miniID    = regexp.MustCompile(`^[1-9][0-9]{0,18}$`)
	miniStore = regexp.MustCompile(`^[a-z]{2}$`)
)

const miniPageSize = 20

type miniCard struct {
	Kind       string `json:"kind"`
	ID         string `json:"id"`
	Storefront string `json:"storefront"`
	Name       string `json:"name"`
	Artist     string `json:"artist"`
	Cover      string `json:"cover"`
	Date       string `json:"date,omitempty"`
	Count      int    `json:"count,omitempty"`
}

type miniPage struct {
	Items []miniCard `json:"items"`
	More  bool       `json:"more"`
}

type miniTrack struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	Artist    string `json:"artist"`
	Duration  int    `json:"duration"`
	Disc      int    `json:"disc"`
	Number    int    `json:"number"`
	Available bool   `json:"available"`
}

type miniAlbum struct {
	miniCard
	Tracks   []miniTrack `json:"tracks"`
	Revision string      `json:"revision"`
	Saved    bool        `json:"saved"`
	Selected string      `json:"selected,omitempty"`
}

type miniOptions struct {
	Format      string `json:"format"`
	Delivery    string `json:"delivery"`
	EmbedLyrics bool   `json:"embedLyrics"`
	EmbedCover  bool   `json:"embedCover"`
}

func (options miniOptions) valid() bool {
	return (options.Format == telegramFormatAac || options.Format == telegramFormatAlac || options.Format == telegramFormatFlac) &&
		(options.Delivery == "individual" || options.Delivery == "zip")
}

func (app *miniApp) me(_ *http.Request, owner int64) (any, error) {
	var data sql.NullString
	if err := app.db.QueryRow("SELECT preferences FROM mini_users WHERE owner=?", owner).Scan(&data); err != nil {
		return nil, err
	}
	options := miniOptions{Format: "aac", Delivery: "individual", EmbedLyrics: true, EmbedCover: true}
	if data.Valid {
		if err := json.Unmarshal([]byte(data.String), &options); err != nil {
			return nil, err
		}
	}
	store := strings.ToLower(strings.TrimSpace(Config.Storefront))
	if !miniStore.MatchString(store) {
		store = "us"
	}
	status := app.bot.userLimiter.Status(owner)
	admin := app.bot.isAdminUser(owner)
	return map[string]any{"storefront": store, "preferences": options,
		"admin": admin, "botHistoryEnabled": app.botHistoryEnabled(),
		"limited": status.Enabled && !admin, "available": status.Available,
		"nextIn": math.Ceil(status.NextIn.Seconds()), "dailyResetIn": math.Ceil(status.DailyResetIn.Seconds()),
		"dailyQuota": status.DailyQuota, "dailyUsed": status.DailyUsed}, nil
}

func (app *miniApp) preferences(request *http.Request, owner int64) (any, error) {
	var options miniOptions
	if miniDecode(request, &options) != nil || !options.valid() {
		return nil, miniInvalid
	}
	value, err := json.Marshal(options)
	if err != nil {
		return nil, err
	}
	_, err = app.db.Exec("UPDATE mini_users SET preferences=? WHERE owner=?", string(value), owner)
	return options, err
}

func miniArtwork(raw string) string {
	raw = strings.NewReplacer("{w}", "480", "{h}", "480", "{f}", "jpg", "{c}", "bb").Replace(raw)
	address, err := url.Parse(raw)
	if err != nil || address.Scheme != "https" || address.User != nil || !strings.HasSuffix(address.Host, ".mzstatic.com") {
		return ""
	}
	return raw
}

func miniAlbumCard(store string, data ampapi.AlbumRespData) miniCard {
	attr := data.Attributes
	return miniCard{Kind: "album", ID: data.ID, Storefront: store, Name: attr.Name, Artist: attr.ArtistName, Cover: miniArtwork(attr.Artwork.URL), Date: attr.ReleaseDate, Count: attr.TrackCount}
}

func miniOffset(request *http.Request) (int, error) {
	value := request.URL.Query().Get("offset")
	if value == "" {
		return 0, nil
	}
	offset, err := strconv.Atoi(value)
	if err != nil || offset < 0 || offset > 100000 {
		return 0, miniInvalid
	}
	return offset, nil
}

func (app *miniApp) search(request *http.Request, _ int64) (any, error) {
	query := request.URL.Query()
	store, kind, term := query.Get("storefront"), query.Get("kind"), strings.TrimSpace(query.Get("q"))
	offset, err := miniOffset(request)
	if err != nil || offset > 1000 || !miniStore.MatchString(store) {
		return nil, miniInvalid
	}
	var result ampapi.SearchResults
	if artist := request.PathValue("id"); artist != "" {
		if !miniID.MatchString(artist) {
			return nil, miniInvalid
		}
		result.Albums, err = ampapi.ArtistAlbumsPage(request.Context(), store, artist, app.bot.searchLanguage(), app.bot.currentAppleToken(), miniPageSize, offset)
		if err != nil {
			return nil, miniCatalogError
		}
	} else if term == "" && (kind == "album" || kind == "song") {
		return app.chart(request.Context(), store, kind, offset)
	} else {
		if term == "" || utf8.RuneCountInString(term) > 120 || (kind != "album" && kind != "song" && kind != "artist") {
			return nil, miniInvalid
		}
		response, err := ampapi.SearchWithContext(request.Context(), store, term, kind+"s", app.bot.searchLanguage(), app.bot.currentAppleToken(), miniPageSize, offset)
		if err != nil {
			return nil, miniCatalogError
		}
		result = response.Results
	}
	return newMiniPage(store, result, offset), nil
}

// sharedRequest is the context of an Apple Music request whose result goes to
// several users: it does not end when the user who caused it closes the page.
func (app *miniApp) sharedRequest() (context.Context, context.CancelFunc) {
	return context.WithTimeout(app.bot.shutdownContext(), miniRequestTimeout)
}

// chart returns a page of the charts, which are the same for every user and
// the first thing the Mini App shows.
func (app *miniApp) chart(ctx context.Context, store, kind string, offset int) (any, error) {
	language := app.bot.searchLanguage()
	page, err := app.charts.get(ctx, fmt.Sprintf("%s|%s|%d|%s", store, kind, offset, language), func() (miniPage, error) {
		ctx, cancel := app.sharedRequest()
		defer cancel()
		result, err := ampapi.ChartsPage(ctx, store, kind+"s", language, app.bot.currentAppleToken(), miniPageSize, offset)
		return newMiniPage(store, result, offset), err
	})
	if err != nil {
		return nil, miniCatalogError
	}
	return page, nil
}

func newMiniPage(store string, result ampapi.SearchResults, offset int) miniPage {
	items := []miniCard{}
	var more bool
	if albums := result.Albums; albums != nil {
		more = albums.Next != ""
		for _, data := range albums.Data {
			items = append(items, miniAlbumCard(store, data))
		}
	}
	if songs := result.Songs; songs != nil {
		more = songs.Next != ""
		for _, data := range songs.Data {
			attr := data.Attributes
			items = append(items, miniCard{Kind: "song", ID: data.ID, Storefront: store, Name: attr.Name, Artist: attr.ArtistName, Cover: miniArtwork(attr.Artwork.URL)})
		}
	}
	if artists := result.Artists; artists != nil {
		more = artists.Next != ""
		for _, data := range artists.Data {
			attr := data.Attributes
			items = append(items, miniCard{Kind: "artist", ID: data.ID, Storefront: store, Name: attr.Name, Artist: strings.Join(attr.GenreNames, " · "), Cover: miniArtwork(attr.Artwork.URL)})
		}
	}
	return miniPage{Items: items, More: more && len(items) > 0 && offset+len(items) <= 1000}
}

func (app *miniApp) resolve(request *http.Request, _ int64) (any, error) {
	var body struct {
		URL string `json:"url"`
	}
	if miniDecode(request, &body) != nil || len(body.URL) > 2048 {
		return nil, miniInvalid
	}
	target, err := parseAppleMusicURL(body.URL)
	if err != nil || !miniStore.MatchString(target.Storefront) || !miniID.MatchString(target.ID) ||
		(target.MediaType != mediaTypeAlbum && target.MediaType != mediaTypeArtist && target.MediaType != mediaTypeSong) {
		return nil, miniError{400, "请粘贴 Apple Music 的专辑、歌曲或艺人链接。", 0}
	}
	return miniCard{Kind: target.MediaType, ID: target.ID, Storefront: target.Storefront}, nil
}

func (app *miniApp) fetchAlbum(ctx context.Context, store, id string) (miniAlbum, error) {
	response, err := ampapi.GetAlbumRespWithContext(ctx, store, id, app.bot.searchLanguage(), app.bot.currentAppleToken())
	if err != nil || len(response.Data) == 0 || response.Data[0].ID != id {
		return miniAlbum{}, miniCatalogError
	}
	data := response.Data[0]
	album := miniAlbum{miniCard: miniAlbumCard(store, data), Tracks: []miniTrack{}}
	for _, item := range data.Relationships.Tracks.Data {
		attr := item.Attributes
		album.Tracks = append(album.Tracks, miniTrack{ID: item.ID, Name: attr.Name, Artist: attr.ArtistName, Duration: attr.DurationInMillis, Disc: attr.DiscNumber, Number: attr.TrackNumber,
			Available: item.Type == "songs" && miniID.MatchString(item.ID) && attr.PlayParams.ID == item.ID})
	}
	encoded, err := json.Marshal(album.Tracks)
	album.Revision = miniDigest(string(encoded))
	return album, err
}

func (app *miniApp) albumKey(store, id string) string {
	return store + "|" + id + "|" + app.bot.searchLanguage()
}

// cachedAlbum is for showing an album, which may be a little old. Submitting a
// task checks the current one instead.
func (app *miniApp) cachedAlbum(ctx context.Context, store, id string) (miniAlbum, error) {
	album, err := app.albums.get(ctx, app.albumKey(store, id), func() (miniAlbum, error) {
		ctx, cancel := app.sharedRequest()
		defer cancel()
		return app.album(ctx, store, id)
	})
	if err != nil {
		return miniAlbum{}, miniCatalogError
	}
	return album, nil
}

func (app *miniApp) detail(request *http.Request, owner int64) (any, error) {
	return app.albumForUser(request.Context(), owner, request.URL.Query().Get("storefront"), request.PathValue("id"), "")
}

func (app *miniApp) albumForUser(ctx context.Context, owner int64, store, id, selected string) (any, error) {
	if !miniStore.MatchString(store) || !miniID.MatchString(id) {
		return nil, miniInvalid
	}
	album, err := app.cachedAlbum(ctx, store, id)
	if err != nil {
		return nil, err
	}
	album.Selected = selected
	err = app.db.QueryRow("SELECT EXISTS(SELECT 1 FROM mini_favorites WHERE owner=? AND storefront=? AND album=?)", owner, store, id).Scan(&album.Saved)
	return album, err
}

func (app *miniApp) song(request *http.Request, owner int64) (any, error) {
	store, id := request.URL.Query().Get("storefront"), request.PathValue("id")
	if !miniStore.MatchString(store) || !miniID.MatchString(id) {
		return nil, miniInvalid
	}
	response, err := ampapi.GetSongRespWithContext(request.Context(), store, id, app.bot.searchLanguage(), app.bot.currentAppleToken())
	if err != nil || len(response.Data) == 0 || len(response.Data[0].Relationships.Albums.Data) == 0 {
		return nil, miniCatalogError
	}
	return app.albumForUser(request.Context(), owner, store, response.Data[0].Relationships.Albums.Data[0].ID, id)
}

func miniList[Item any](db *sql.DB, query string, owner int64, offset int) (any, error) {
	items, err := miniRows[Item](db, query, owner, miniPageSize+1, offset)
	if err != nil {
		return nil, err
	}
	return map[string]any{"items": items[:min(len(items), miniPageSize)], "more": len(items) > miniPageSize}, nil
}

func miniRows[Item any](db *sql.DB, query string, args ...any) ([]Item, error) {
	rows, err := db.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := []Item{}
	for rows.Next() {
		var value []byte
		var item Item
		if err := rows.Scan(&value); err != nil {
			return nil, err
		}
		if err := json.Unmarshal(value, &item); err != nil {
			return nil, err
		}
		items = append(items, item)
	}
	return items, rows.Err()
}

func (app *miniApp) favorites(request *http.Request, owner int64) (any, error) {
	offset, err := miniOffset(request)
	if err != nil {
		return nil, err
	}
	return miniList[miniCard](app.db, "SELECT value FROM mini_favorites WHERE owner=? ORDER BY rowid DESC LIMIT ? OFFSET ?", owner, offset)
}

func (app *miniApp) favorite(request *http.Request, owner int64) (any, error) {
	store, id := request.URL.Query().Get("storefront"), request.PathValue("id")
	if !miniStore.MatchString(store) || !miniID.MatchString(id) {
		return nil, miniInvalid
	}
	if request.Method == http.MethodDelete {
		_, err := app.db.Exec("DELETE FROM mini_favorites WHERE owner=? AND storefront=? AND album=?", owner, store, id)
		return map[string]bool{"saved": false}, err
	}
	album, err := app.cachedAlbum(request.Context(), store, id)
	if err != nil {
		return nil, err
	}
	value, err := json.Marshal(album.miniCard)
	if err != nil {
		return nil, err
	}
	_, err = app.db.Exec(`INSERT INTO mini_favorites(owner,storefront,album,value) VALUES(?,?,?,?)
		ON CONFLICT(owner,storefront,album) DO UPDATE SET value=excluded.value`, owner, store, id, string(value))
	return map[string]bool{"saved": true}, err
}
