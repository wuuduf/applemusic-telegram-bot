package app

import (
	"net/http"
	"time"
)

type miniDashboardDay struct {
	Date string `json:"date"`
	Mini int    `json:"mini"`
	Bot  int    `json:"bot"`
}

type miniDashboard struct {
	AsOf              time.Time           `json:"asOf"`
	Days              [7]miniDashboardDay `json:"days"`
	MiniStatus        map[string]int      `json:"miniStatus"`
	BotStatus         map[string]int      `json:"botStatus"`
	BotHistoryEnabled bool                `json:"botHistoryEnabled"`
	Queued            int                 `json:"queued"`
	Active            int                 `json:"active"`
	Workers           int                 `json:"workers"`
	Subscribers       int                 `json:"subscribers"`
	Subscriptions     int                 `json:"subscriptions"`
	Artists           int                 `json:"artists"`
	MiniUsers         int                 `json:"miniUsers"`
}

func (app *miniApp) dashboard(request *http.Request, owner int64) (any, error) {
	if !app.bot.isAdminUser(owner) {
		return nil, miniError{403, "仅管理员可查看。", 0}
	}
	ctx := request.Context()
	stats := miniDashboard{AsOf: time.Now().UTC(), BotHistoryEnabled: app.botHistoryEnabled(),
		MiniStatus: make(map[string]int), BotStatus: make(map[string]int)}
	stats.Queued, stats.Active, stats.Workers = app.bot.queueStats()
	start := stats.AsOf.Truncate(24*time.Hour).AddDate(0, 0, 1-len(stats.Days))
	byDate := make(map[string]*miniDashboardDay)
	for index := range stats.Days {
		day := &stats.Days[index]
		day.Date = start.AddDate(0, 0, index).Format(time.DateOnly)
		byDate[day.Date] = day
	}
	err := app.db.QueryRowContext(ctx, `SELECT count(*),count(DISTINCT owner),
		(SELECT count(*) FROM (SELECT DISTINCT storefront,artist FROM mini_subscriptions)),
		(SELECT count(*) FROM mini_users) FROM mini_subscriptions`).
		Scan(&stats.Subscriptions, &stats.Subscribers, &stats.Artists, &stats.MiniUsers)
	if err != nil {
		return nil, err
	}
	query := `SELECT 'mini',date(json_extract(value,'$.created')),status,count(*) FROM mini_tasks
		WHERE julianday(json_extract(value,'$.created')) BETWEEN julianday(?) AND julianday(?) GROUP BY 2,3`
	args := []any{start.Format(time.RFC3339), stats.AsOf.Format(time.RFC3339Nano)}
	if stats.BotHistoryEnabled {
		query += ` UNION ALL SELECT 'bot',date(at,'unixepoch'),CASE
			WHEN json_extract(value,'$.success') AND json_extract(value,'$.partial') THEN 'partial'
			WHEN json_extract(value,'$.success') THEN 'succeeded'
			WHEN json_extract(value,'$.result') GLOB 'canceled*'
				OR json_extract(value,'$.result') GLOB 'cancelled*' THEN 'cancelled'
			ELSE 'failed' END,count(*) FROM download_history WHERE at BETWEEN ? AND ? GROUP BY 2,3`
		args = append(args, start.Unix(), stats.AsOf.Unix())
	}
	rows, err := app.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var origin, date, status string
		var count int
		if err := rows.Scan(&origin, &date, &status, &count); err != nil {
			return nil, err
		}
		day := byDate[date]
		if day == nil {
			continue
		}
		switch status {
		case "queued", "running", "delivering", "cancel_requested", "succeeded", "failed", "partial", "needs_confirmation", "cancelled":
		default:
			status = "unknown"
		}
		if origin == "mini" {
			day.Mini += count
			stats.MiniStatus[status] += count
		} else {
			day.Bot += count
			stats.BotStatus[status] += count
		}
	}
	return stats, rows.Err()
}
