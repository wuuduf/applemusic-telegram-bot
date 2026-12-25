package app

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

//go:embed miniapp/*
var miniAssets embed.FS

type webAppInfo struct {
	URL string `json:"url"`
}

const (
	miniRequestTimeout = 25 * time.Second

	miniChartTTL   = 10 * time.Minute
	miniChartLimit = 128
	miniAlbumTTL   = 2 * time.Minute
	miniAlbumLimit = 128
)

type miniApp struct {
	bot        *TelegramBot
	db         *sql.DB
	publicURL  string
	server     *http.Server
	apiLimiter *userRateLimiter
	album      func(context.Context, string, string) (miniAlbum, error)
	artist     func(context.Context, string, string) (miniCard, error)
	releases   func(context.Context, string, string) ([]miniCard, error)
	notify     func(int64, string, any) error
	prepare    func(context.Context, miniSource, miniOptions, string, string) (string, error)
	charts     *expiringCache[miniPage]
	albums     *expiringCache[miniAlbum]
	mu         sync.Mutex
	running    map[string]context.CancelFunc
}

func newMiniApp(bot *TelegramBot, publicURL string) *miniApp {
	app := &miniApp{bot: bot, db: bot.store.db, publicURL: publicURL,
		apiLimiter: newUserRateLimiter(true, 1, 24, 0), running: make(map[string]context.CancelFunc)}
	// An empty chart is more likely a hiccup than the truth.
	app.charts = newExpiringCache(miniChartTTL, miniChartLimit, func(page miniPage) bool { return len(page.Items) > 0 })
	app.albums = newExpiringCache[miniAlbum](miniAlbumTTL, miniAlbumLimit, nil)
	app.album = app.fetchAlbum
	app.artist = app.fetchArtist
	app.releases = app.fetchReleases
	app.notify = bot.sendMessage
	app.prepare = app.prepareSong
	return app
}

func (bot *TelegramBot) startMiniApp() {
	raw := strings.TrimRight(strings.TrimSpace(Config.TelegramMiniAppURL), "/")
	if raw == "" {
		return
	}
	address, err := url.Parse(raw)
	if err != nil || address.Scheme != "https" || address.Hostname() == "" || address.User != nil || address.Path != "" || address.RawQuery != "" || address.ForceQuery || address.Fragment != "" || bot.store == nil {
		fmt.Println("Mini App disabled: configure SQLite and a dedicated HTTPS origin")
		return
	}
	listen := strings.TrimSpace(Config.TelegramMiniAppListen)
	if listen == "" {
		listen = "127.0.0.1:8090"
	}
	listener, err := net.Listen("tcp", listen)
	if err != nil {
		fmt.Printf("Mini App disabled: %v\n", err)
		return
	}
	app := newMiniApp(bot, raw)
	app.server = &http.Server{Handler: app.handler(), ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 10 * time.Second,
		WriteTimeout: 35 * time.Second, IdleTimeout: 45 * time.Second, MaxHeaderBytes: 16384,
		BaseContext: func(net.Listener) context.Context { return bot.shutdownContext() }}
	bot.miniApp = app
	app.restore()
	fmt.Printf("Mini App listening on %s\n", listener.Addr())
	go func() {
		if err := app.server.Serve(listener); err != nil && !errors.Is(err, http.ErrServerClosed) {
			fmt.Printf("Mini App stopped: %v\n", err)
		}
	}()
}

func (app *miniApp) stop() {
	if app == nil || app.server == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if app.server.Shutdown(ctx) != nil {
		_ = app.server.Close()
	}
}

func (app *miniApp) permitted(owner int64) bool {
	return owner > 0 && app.bot.isAllowedChat(owner) && app.bot.isAllowedUser(owner)
}

func (app *miniApp) privateButton(chatType string, chatID, userID int64) any {
	if app == nil || chatType != "private" || chatID != userID || !app.permitted(userID) {
		return nil
	}
	if _, err := app.db.Exec("INSERT OR IGNORE INTO mini_users(owner) VALUES(?)", userID); err != nil {
		return nil
	}
	return app.button("打开声屿", "")
}

func (app *miniApp) button(text, suffix string) InlineKeyboardMarkup {
	return InlineKeyboardMarkup{InlineKeyboard: [][]InlineKeyboardButton{{{Text: text, WebApp: &webAppInfo{URL: app.publicURL + "/" + suffix}}}}}
}

type miniError struct {
	code    int
	message string
	retry   int
}

func (failure miniError) Error() string { return failure.message }

var (
	miniInvalid      = miniError{400, "请求内容无效，请检查后重试。", 0}
	miniUnauthorized = miniError{401, "登录已失效，请从 Telegram 私聊重新打开。", 0}
	miniForbidden    = miniError{403, "请先在 Bot 私聊发送 /start，并确认有使用权限。", 0}
	miniNotFound     = miniError{404, "找不到这条记录。", 0}
	miniBusy         = miniError{503, "服务繁忙，请稍后重试。", 5}
	miniCatalogError = miniError{502, "暂时无法读取该地区的音乐目录，请稍后重试。", 0}
)

type miniEndpoint func(*http.Request, int64) (any, error)

func (app *miniApp) handler() http.Handler {
	mux := http.NewServeMux()
	for route, asset := range miniStaticAssets() {
		mux.Handle(route, asset)
	}
	for route, endpoint := range map[string]miniEndpoint{
		"POST /api/v1/session": app.login, "GET /api/v1/me": app.me,
		"PATCH /api/v1/me/preferences": app.preferences,
		"GET /api/v1/search":           app.search, "POST /api/v1/resolve": app.resolve,
		"GET /api/v1/artists/{id}/albums": app.search, "GET /api/v1/albums/{id}": app.detail,
		"GET /api/v1/songs/{id}": app.song,
		"GET /api/v1/favorites":  app.favorites, "PUT /api/v1/favorites/{id}": app.favorite,
		"DELETE /api/v1/favorites/{id}":     app.favorite,
		"GET /api/v1/subscriptions":         app.subscriptions,
		"GET /api/v1/subscriptions/{id}":    app.subscription,
		"PUT /api/v1/subscriptions/{id}":    app.subscription,
		"DELETE /api/v1/subscriptions/{id}": app.subscription,
		"GET /api/v1/admin/dashboard":       app.dashboard,
		"POST /api/v1/tasks":                app.create, "GET /api/v1/tasks": app.tasks, "GET /api/v1/tasks/{id}": app.task,
		"POST /api/v1/tasks/{id}/cancel": app.cancelTask, "POST /api/v1/tasks/{id}/retry-failed": app.create,
	} {
		mux.HandleFunc(route, func(writer http.ResponseWriter, request *http.Request) {
			writer.Header().Set("Content-Type", "application/json; charset=utf-8")
			ctx, cancel := context.WithTimeout(request.Context(), miniRequestTimeout)
			defer cancel()
			request.Body = http.MaxBytesReader(writer, request.Body, 32<<10)
			var owner int64
			var result any
			var err error
			if origin := request.Header.Get("Origin"); origin != "" && origin != app.publicURL {
				err = miniForbidden
			} else if route != "POST /api/v1/session" {
				owner, err = app.authenticate(request)
			}
			if err == nil {
				result, err = endpoint(request.WithContext(ctx), owner)
			}
			if err != nil {
				var failure miniError
				if !errors.As(err, &failure) {
					appendRuntimeErrorLogf("Mini App storage error on %s: %v", route, err)
					failure = miniBusy
				}
				if failure.retry > 0 {
					writer.Header().Set("Retry-After", strconv.Itoa(failure.retry))
				}
				writer.WriteHeader(failure.code)
				body := map[string]string{"error": failure.message}
				if failure == miniForbidden {
					body["code"] = "access_denied"
				}
				result = body
			}
			_ = json.NewEncoder(writer).Encode(result)
		})
	}
	return http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		writer.Header().Set("Cache-Control", "no-store")
		writer.Header().Set("X-Content-Type-Options", "nosniff")
		writer.Header().Set("Referrer-Policy", "no-referrer")
		writer.Header().Set("Content-Security-Policy", "default-src 'self'; script-src 'self' https://telegram.org; style-src 'self' 'unsafe-inline'; img-src 'self' https://*.mzstatic.com; object-src 'none'; base-uri 'none'; frame-ancestors https://web.telegram.org https://*.telegram.org")
		mux.ServeHTTP(writer, request)
	})
}

func miniDecode(request *http.Request, target any) error {
	decoder := json.NewDecoder(request.Body)
	decoder.DisallowUnknownFields()
	if decoder.Decode(target) != nil || decoder.Decode(new(any)) != io.EOF {
		return miniInvalid
	}
	return nil
}

func miniDigest(value string) string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte(value)))
}

func verifyMiniLogin(raw, token string, now time.Time) (int64, string, error) {
	fields, err := url.ParseQuery(raw)
	if err != nil || token == "" {
		return 0, "", miniUnauthorized
	}
	signature, err := hex.DecodeString(fields.Get("hash"))
	if err != nil || len(signature) != sha256.Size {
		return 0, "", miniUnauthorized
	}
	var lines []string
	for key, values := range fields {
		if len(values) != 1 || strings.ContainsAny(key, "=\r\n") || strings.ContainsAny(values[0], "\r\n") {
			return 0, "", miniUnauthorized
		}
		if key != "hash" {
			lines = append(lines, key+"="+values[0])
		}
	}
	sort.Strings(lines)
	secret := hmac.New(sha256.New, []byte("WebAppData"))
	secret.Write([]byte(token))
	check := hmac.New(sha256.New, secret.Sum(nil))
	check.Write([]byte(strings.Join(lines, "\n")))
	date, err := strconv.ParseInt(fields.Get("auth_date"), 10, 64)
	if !hmac.Equal(signature, check.Sum(nil)) || err != nil || date < now.Unix()-300 || date > now.Unix()+30 {
		return 0, "", miniUnauthorized
	}
	var user struct {
		ID  int64 `json:"id"`
		Bot bool  `json:"is_bot"`
	}
	if json.Unmarshal([]byte(fields.Get("user")), &user) != nil || user.ID <= 0 || user.Bot {
		return 0, "", miniUnauthorized
	}
	if kind := fields.Get("chat_type"); (kind != "" && kind != "private" && kind != "sender") || fields.Has("chat") || fields.Has("receiver") || fields.Has("chat_join_request_query_id") {
		return 0, "", miniForbidden
	}
	return user.ID, miniDigest(string(signature)), nil
}

func (app *miniApp) login(request *http.Request, _ int64) (any, error) {
	var body struct {
		InitData string `json:"initData"`
	}
	if err := miniDecode(request, &body); err != nil {
		return nil, err
	}
	now := time.Now()
	owner, signature, err := verifyMiniLogin(body.InitData, app.bot.token, now)
	if err != nil {
		return nil, err
	}
	if !app.permitted(owner) {
		return nil, miniForbidden
	}
	var known int
	if err := app.db.QueryRow("SELECT count(*) FROM mini_users WHERE owner=?", owner).Scan(&known); err != nil {
		return nil, err
	}
	if known == 0 {
		return nil, miniForbidden
	}
	if _, err := app.db.Exec("DELETE FROM mini_sessions WHERE expires <= ?", now.Unix()); err != nil {
		return nil, err
	}
	token := rand.Text()
	result, err := app.db.Exec("INSERT INTO mini_sessions(signature,token,owner,expires) VALUES(?,?,?,?) ON CONFLICT(signature) DO NOTHING", signature, miniDigest(token), owner, now.Add(30*time.Minute).Unix())
	if err != nil {
		return nil, err
	}
	if count, _ := result.RowsAffected(); count != 1 {
		return nil, miniUnauthorized
	}
	return map[string]string{"token": token}, nil
}

func (app *miniApp) authenticate(request *http.Request) (int64, error) {
	value, ok := strings.CutPrefix(request.Header.Get("Authorization"), "Bearer ")
	if !ok || value == "" {
		return 0, miniUnauthorized
	}
	var owner int64
	err := app.db.QueryRow("SELECT owner FROM mini_sessions WHERE token=? AND expires>?", miniDigest(value), time.Now().Unix()).Scan(&owner)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, miniUnauthorized
	}
	if err != nil {
		return 0, err
	}
	if !app.permitted(owner) {
		return 0, miniForbidden
	}
	if ok, _, _ := app.apiLimiter.Allow(owner); !ok {
		return 0, miniError{429, "操作太快，请稍后重试。", 1}
	}
	return owner, nil
}
