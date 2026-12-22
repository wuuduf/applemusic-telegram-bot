package app

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	sharedstorage "github.com/wuuduf/applemusic-telegram-bot/internal/storage"
	apputils "github.com/wuuduf/applemusic-telegram-bot/utils"
	"github.com/wuuduf/applemusic-telegram-bot/utils/task"
)

// fakeFFmpeg returns a program that writes to its last argument and exits
// with the given code.
func fakeFFmpeg(t *testing.T, exitCode string) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("needs a POSIX shell")
	}
	path := filepath.Join(t.TempDir(), "ffmpeg")
	script := "#!/bin/sh\nfor out; do :; done\nprintf data > \"$out\"\nexit " + exitCode + "\n"
	if err := os.WriteFile(path, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	return path
}

func dirNames(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	names := []string{}
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	return names
}

func TestWriteFFmpegOutputOnlyLeavesCompleteFiles(t *testing.T) {
	dir := t.TempDir()
	output := filepath.Join(dir, "01. Song.flac")
	if err := writeFFmpegOutput(context.Background(), fakeFFmpeg(t, "1"), output, "-i", "in"); err == nil {
		t.Fatal("expected the failure of ffmpeg to be returned")
	}
	if names := dirNames(t, dir); len(names) != 0 {
		t.Fatalf("a failed run left %v", names)
	}
	if err := writeFFmpegOutput(context.Background(), fakeFFmpeg(t, "0"), output, "-i", "in"); err != nil {
		t.Fatal(err)
	}
	if names := dirNames(t, dir); len(names) != 1 || names[0] != "01. Song.flac" {
		t.Fatalf("unexpected files after a successful run: %v", names)
	}
}

// A conversion that fails must not leave a file the next request would reuse.
func TestFailedConversionIsNotReused(t *testing.T) {
	dir := t.TempDir()
	source := filepath.Join(dir, "01. Song.m4a")
	if err := os.WriteFile(source, []byte("alac"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := Config
	cfg.FFmpegPath = fakeFFmpeg(t, "1")
	cfg.ConvertAfterDownload = true
	cfg.ConvertFormat = "flac"
	cfg.ConvertKeepOriginal = false
	session := newDownloadSession(cfg)
	convertIfNeeded(session, &task.Track{ID: "1", SaveDir: dir, SaveName: "01. Song.m4a", SavePath: source, PreID: "a", TaskNum: 1}, "")
	if names := dirNames(t, dir); len(names) != 1 || names[0] != "01. Song.m4a" {
		t.Fatalf("unexpected files after a failed conversion: %v", names)
	}
}

func TestCleanupScanRemovesStalePartialFiles(t *testing.T) {
	dir := t.TempDir()
	stale := apputils.NewPartialPath(filepath.Join(dir, "a.m4a"))
	running := apputils.NewPartialPath(filepath.Join(dir, "b.m4a"))
	finished := filepath.Join(dir, "c.m4a")
	old := time.Now().Add(-2 * stalePartialFileAge)
	for path, modified := range map[string]time.Time{stale: old, running: time.Now(), finished: old} {
		if err := os.WriteFile(path, []byte("data"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(path, modified, modified); err != nil {
			t.Fatal(err)
		}
	}
	roots := []sharedstorage.CleanupRoot{{Path: dir}}
	tracker := newTelegramCleanupTracker(roots, "", 1<<30, time.Hour, time.Hour, time.Minute)
	tracker.rebuildFromScan(time.Now())
	if fileExistsForTest(stale) || !fileExistsForTest(running) || !fileExistsForTest(finished) {
		t.Fatalf("unexpected files after the scan: %v", dirNames(t, dir))
	}
}

func fileExistsForTest(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}
