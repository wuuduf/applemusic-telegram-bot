package app

import (
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	sharedstorage "github.com/wuuduf/applemusic-telegram-bot/internal/storage"
	apputils "github.com/wuuduf/applemusic-telegram-bot/utils"
)

type telegramCleanupTracker struct {
	roots      []sharedstorage.CleanupRoot
	cacheFile  string
	maxBytes   int64
	interval   time.Duration
	scanEvery  time.Duration
	protectAge time.Duration

	mu       sync.Mutex
	files    map[string]downloadFileEntry
	total    int64
	lastScan time.Time
	scanRuns int

	// Files a running task still needs: pinned holds explicit paths with a
	// reference count, activeTasks the start time of every task whose fresh
	// output (anything modified since it started) must survive until upload.
	pinned      map[string]int
	activeTasks map[uint64]time.Time
	taskSeq     uint64

	nowFn      func() time.Time
	scanFolder func(root string, cacheFile string) (int64, []downloadFileEntry, error)
	removeFile func(path string) error
	onDelete   func(path string, size int64)

	stopCh chan struct{}
	wg     sync.WaitGroup
}

// stalePartialFileAge is how long an unfinished media file may go unmodified
// before the scan treats it as abandoned.
const stalePartialFileAge = 6 * time.Hour

func newTelegramCleanupTracker(roots []sharedstorage.CleanupRoot, cacheFile string, maxBytes int64, interval time.Duration, scanEvery time.Duration, protectAge time.Duration) *telegramCleanupTracker {
	return &telegramCleanupTracker{
		roots:      append([]sharedstorage.CleanupRoot{}, roots...),
		cacheFile:  cacheFile,
		maxBytes:   maxBytes,
		interval:   interval,
		scanEvery:  scanEvery,
		protectAge: protectAge,
		files:      make(map[string]downloadFileEntry),
		nowFn:      time.Now,
		scanFolder: scanDownloadFolder,
		removeFile: os.Remove,
	}
}

func telegramCleanupInterval() time.Duration {
	sec := Config.TelegramCleanupIntervalSec
	if sec <= 0 {
		return defaultTelegramCleanupInterval
	}
	return time.Duration(sec) * time.Second
}

func telegramCleanupScanInterval() time.Duration {
	sec := Config.TelegramCleanupScanIntervalSec
	if sec <= 0 {
		sec = int(defaultTelegramCleanupScanInterval / time.Second)
	}
	switch strings.ToLower(strings.TrimSpace(os.Getenv("AMDL_TELEGRAM_CLEANUP_ENABLE_SCAN"))) {
	case "0", "false", "no", "off":
		return 0
	case "1", "true", "yes", "on":
		return time.Duration(sec) * time.Second
	default:
		return time.Duration(sec) * time.Second
	}
}

func telegramCleanupProtectAge() time.Duration {
	sec := Config.TelegramCleanupProtectSec
	if sec <= 0 {
		return defaultTelegramCleanupProtectAge
	}
	return time.Duration(sec) * time.Second
}

func (t *telegramCleanupTracker) start() {
	if t == nil || len(t.roots) == 0 || t.maxBytes <= 0 || t.interval <= 0 {
		return
	}
	t.mu.Lock()
	if t.stopCh != nil {
		t.mu.Unlock()
		return
	}
	stop := make(chan struct{})
	t.stopCh = stop
	t.wg.Add(1)
	t.mu.Unlock()

	go func() {
		defer t.wg.Done()
		runWithRecovery("telegram cleanup tracker", nil, func() {
			runWithRecovery("telegram cleanup startup scan", nil, func() {
				t.cleanupOnceWithReason(true, "startup")
			})
			ticker := time.NewTicker(t.interval)
			defer ticker.Stop()
			for {
				select {
				case <-ticker.C:
					runWithRecovery("telegram cleanup tick", nil, func() {
						t.cleanupOnceWithReason(false, "tick")
					})
				case <-stop:
					return
				}
			}
		})
	}()
}

func (t *telegramCleanupTracker) stop() {
	if t == nil {
		return
	}
	t.mu.Lock()
	stop := t.stopCh
	if stop != nil {
		close(stop)
		t.stopCh = nil
	}
	t.mu.Unlock()
	if stop != nil {
		t.wg.Wait()
	}
}

func (t *telegramCleanupTracker) RecordPaths(paths []string) {
	if t == nil {
		return
	}
	now := t.nowFn()
	t.mu.Lock()
	defer t.mu.Unlock()
	for _, path := range paths {
		cleanPath := filepath.Clean(strings.TrimSpace(path))
		root, ok := t.cleanupRootForPathLocked(cleanPath)
		if cleanPath == "" || !ok {
			continue
		}
		info, err := os.Stat(cleanPath)
		if err != nil || info.IsDir() || !info.Mode().IsRegular() {
			continue
		}
		if prev, ok := t.files[cleanPath]; ok {
			t.total -= prev.size
		}
		entry := downloadFileEntry{
			path:    cleanPath,
			size:    info.Size(),
			modTime: info.ModTime(),
			owner:   string(root.Owner),
			mode:    string(root.Mode),
		}
		if entry.modTime.IsZero() {
			entry.modTime = now
		}
		t.files[cleanPath] = entry
		t.total += entry.size
	}
}

// forget drops a deleted file, or everything under a deleted folder.
func (t *telegramCleanupTracker) forget(path string) {
	if t == nil {
		return
	}
	path = filepath.Clean(path)
	t.mu.Lock()
	defer t.mu.Unlock()
	for name, entry := range t.files {
		if isParentDir(path, name) {
			t.total -= entry.size
			delete(t.files, name)
		}
	}
}

// beginTask protects every file modified from now on until the returned
// release func is called. Use it for tasks that download everything before
// uploading (ZIP and bundle transfers), where quota cleanup could otherwise
// delete early tracks before they are sent.
func (t *telegramCleanupTracker) beginTask() func() {
	if t == nil {
		return func() {}
	}
	t.mu.Lock()
	if t.activeTasks == nil {
		t.activeTasks = make(map[uint64]time.Time)
	}
	t.taskSeq++
	id := t.taskSeq
	t.activeTasks[id] = t.nowFn()
	t.mu.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			t.mu.Lock()
			delete(t.activeTasks, id)
			t.mu.Unlock()
		})
	}
}

// pinPaths protects specific files (for example reused, older downloads that
// are about to be uploaded) until the returned release func is called.
func (t *telegramCleanupTracker) pinPaths(paths []string) func() {
	if t == nil || len(paths) == 0 {
		return func() {}
	}
	cleaned := make([]string, 0, len(paths))
	for _, path := range paths {
		if trimmed := strings.TrimSpace(path); trimmed != "" {
			cleaned = append(cleaned, filepath.Clean(trimmed))
		}
	}
	t.mu.Lock()
	if t.pinned == nil {
		t.pinned = make(map[string]int)
	}
	for _, path := range cleaned {
		t.pinned[path]++
	}
	t.mu.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			t.mu.Lock()
			for _, path := range cleaned {
				if t.pinned[path] <= 1 {
					delete(t.pinned, path)
				} else {
					t.pinned[path]--
				}
			}
			t.mu.Unlock()
		})
	}
}

// earliestActiveTaskLocked returns the start time of the oldest running
// protected task. Caller holds t.mu.
func (t *telegramCleanupTracker) earliestActiveTaskLocked() (time.Time, bool) {
	var earliest time.Time
	found := false
	for _, startedAt := range t.activeTasks {
		if !found || startedAt.Before(earliest) {
			earliest = startedAt
			found = true
		}
	}
	return earliest, found
}

func (t *telegramCleanupTracker) cleanupOnce(forceScan bool) {
	t.cleanupOnceWithReason(forceScan, "manual")
}

func (t *telegramCleanupTracker) cleanupOnceWithReason(forceScan bool, reason string) {
	if t == nil {
		return
	}
	now := t.nowFn()
	scanned := false
	if forceScan || t.shouldScan(now) {
		t.rebuildFromScan(now)
		scanned = true
	}

	t.mu.Lock()
	deletedCount := 0
	var deletedBytes int64
	if t.total <= t.maxBytes {
		total := t.total
		tracked := len(t.files)
		scanRuns := t.scanRuns
		t.mu.Unlock()
		t.logCleanupStatus(reason, scanned, deletedCount, deletedBytes, total, tracked, scanRuns)
		return
	}
	entries := make([]downloadFileEntry, 0, len(t.files))
	for _, entry := range t.files {
		entries = append(entries, entry)
	}
	sort.Slice(entries, func(i, j int) bool {
		if entries[i].modTime.Equal(entries[j].modTime) {
			return entries[i].path < entries[j].path
		}
		return entries[i].modTime.Before(entries[j].modTime)
	})
	taskStartedAt, taskActive := t.earliestActiveTaskLocked()
	for _, entry := range entries {
		if t.total <= t.maxBytes {
			break
		}
		if t.protectAge > 0 && now.Sub(entry.modTime) < t.protectAge {
			continue
		}
		if t.pinned[filepath.Clean(entry.path)] > 0 {
			continue
		}
		if taskActive && !entry.modTime.Before(taskStartedAt) {
			continue
		}
		err := t.removeFile(entry.path)
		if err != nil {
			if os.IsNotExist(err) {
				t.total -= entry.size
				delete(t.files, entry.path)
				deletedCount++
				deletedBytes += entry.size
				if t.onDelete != nil {
					t.onDelete(entry.path, entry.size)
				}
			}
			continue
		}
		t.total -= entry.size
		delete(t.files, entry.path)
		deletedCount++
		deletedBytes += entry.size
		if t.onDelete != nil {
			t.onDelete(entry.path, entry.size)
		}
	}
	if t.total < 0 {
		t.total = 0
	}
	total := t.total
	tracked := len(t.files)
	scanRuns := t.scanRuns
	t.mu.Unlock()
	t.logCleanupStatus(reason, scanned, deletedCount, deletedBytes, total, tracked, scanRuns)
}

func (t *telegramCleanupTracker) shouldScan(now time.Time) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.scanEvery <= 0 {
		return false
	}
	if t.lastScan.IsZero() {
		return true
	}
	if len(t.files) == 0 {
		return true
	}
	return now.Sub(t.lastScan) >= t.scanEvery
}

func (t *telegramCleanupTracker) rebuildFromScan(now time.Time) {
	files := make(map[string]downloadFileEntry)
	var scanRuns int
	for _, root := range t.roots {
		_, entries, err := t.scanFolder(root.Path, t.cacheFile)
		if err != nil {
			continue
		}
		scanRuns++
		for _, entry := range entries {
			if apputils.IsPartialPath(entry.path) && now.Sub(entry.modTime) > stalePartialFileAge {
				// Left behind by a process that was killed mid-download.
				if err := t.removeFile(entry.path); err == nil || os.IsNotExist(err) {
					continue
				}
			}
			entry.owner = string(root.Owner)
			entry.mode = string(root.Mode)
			files[entry.path] = entry
		}
	}
	var total int64
	for _, entry := range files {
		total += entry.size
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if scanRuns > 0 {
		t.files = files
		t.total = total
		t.lastScan = now
		t.scanRuns += scanRuns
	}
}

func (t *telegramCleanupTracker) logCleanupStatus(reason string, scanned bool, deletedCount int, deletedBytes int64, total int64, tracked int, scanRuns int) {
	if t == nil {
		return
	}
	rootPaths := make([]string, 0, len(t.roots))
	for _, root := range t.roots {
		if strings.TrimSpace(root.Path) == "" {
			continue
		}
		rootPaths = append(rootPaths, root.Path)
	}
	logInfof(
		"telegram cleanup status reason=%s total=%s max=%s tracked=%d scanned=%t scan_runs=%d deleted=%d reclaimed=%s roots=%s",
		strings.TrimSpace(reason),
		formatBytes(total),
		formatBytes(t.maxBytes),
		tracked,
		scanned,
		scanRuns,
		deletedCount,
		formatBytes(deletedBytes),
		strings.Join(rootPaths, ","),
	)
}

func (t *telegramCleanupTracker) cleanupRootForPathLocked(path string) (sharedstorage.CleanupRoot, bool) {
	dir := filepath.Dir(path)
	for _, root := range t.roots {
		if isParentDir(root.Path, dir) {
			return root, true
		}
	}
	return sharedstorage.CleanupRoot{}, false
}
