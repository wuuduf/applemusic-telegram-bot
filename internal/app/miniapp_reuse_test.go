package app

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestMiniReusesSentDocuments(t *testing.T) {
	app := testMiniApp(t, 4)
	app.bot.userLimiter = newUserRateLimiter(true, 3600, 9, 9)
	var requests []string // "upload" or the file_id that was sent
	gone := false
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/sendDocument") {
			writeFakeTelegramResult(w, map[string]any{"message_id": 1})
			return
		}
		sent := "upload"
		if strings.HasPrefix(r.Header.Get("Content-Type"), "application/json") {
			sent = "file_id"
			if gone {
				w.WriteHeader(http.StatusBadRequest)
				fmt.Fprint(w, `{"ok":false,"error_code":400,"description":"Bad Request: wrong file identifier/HTTP URL specified"}`)
				requests = append(requests, "gone")
				return
			}
		}
		requests = append(requests, sent)
		writeFakeTelegramResult(w, map[string]any{"message_id": 50 + len(requests), "document": map[string]any{"file_id": "F", "file_size": 3}})
	}))
	defer server.Close()
	app.bot.apiBase = server.URL
	token := miniLogin(t, app, 7)
	prepared := 0
	prepare := app.prepare
	app.prepare = func(ctx context.Context, source miniSource, options miniOptions, id, dir string) (string, error) {
		prepared++
		return prepare(ctx, source, options, id, dir)
	}
	for index, step := range []struct {
		gone     bool
		delivery string
		want     string
		prepared int
	}{
		{false, "individual", "upload", 1},
		{false, "individual", "file_id", 1},
		{true, "individual", "gone,upload", 2},
		{false, "individual", "file_id", 2},
		{false, "zip", "upload", 3},
	} {
		requests, gone = nil, step.gone
		selection := testSelection("101")
		selection.Options.Delivery = step.delivery
		task := miniResponse[miniTask](t, miniRequest(app.handler(), token, "POST", "tasks", fmt.Sprint("key", index), selection), 200)
		runMiniQueue(t, app)
		result, err := app.readTask(7, task.ID)
		if err != nil || result.Status != "succeeded" || result.Items[0].MessageID == 0 {
			t.Fatalf("step %d: %+v %v", index, result, err)
		}
		if got := strings.Join(requests, ","); got != step.want || prepared != step.prepared {
			t.Fatalf("step %d: requests %q, prepared %d; want %q, %d", index, got, prepared, step.want, step.prepared)
		}
	}
}

func TestMiniTaskRetention(t *testing.T) {
	app := testMiniApp(t, 1)
	now := time.Now()
	old := now.Add(-miniTaskRetention - time.Hour)
	seedMiniHistory(t, app, 7, "old", "succeeded", old)
	seedMiniHistory(t, app, 7, "old-running", "running", old)
	seedMiniHistory(t, app, 7, "recent", "failed", now.Add(-miniTaskRetention+time.Hour))
	if err := app.pruneTasks(now); err != nil {
		t.Fatal(err)
	}
	var left string
	if err := app.db.QueryRow("SELECT group_concat(id) FROM (SELECT id FROM mini_tasks ORDER BY id)").Scan(&left); err != nil || left != "old-running,recent" {
		t.Fatalf("tasks left: %q %v", left, err)
	}
}
