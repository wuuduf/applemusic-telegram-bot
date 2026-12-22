package app

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// A bot download writes to a folder of its own, which is deleted once the
// files have been sent (or the task failed): repeated requests are answered
// with the Telegram file_id, so nothing reads the local files again.
// telegram-keep-local-files turns this off.
const taskWorkspacePrefix = ".amdl-task-"

// workspacePrefix names the folders, ZIPs and other large temporary files of
// this bot. The number in front of the token's colon is the public bot ID; it
// keeps two bots that share a download folder from deleting each other's
// running tasks at startup.
func (b *TelegramBot) workspacePrefix() string {
	id, _, _ := strings.Cut(b.token, ":")
	if !mediaIDNumericRe.MatchString(id) {
		id = "bot"
	}
	return taskWorkspacePrefix + id + "-"
}

// openTaskWorkspace points session at a new folder inside the save folder it
// would otherwise use. Pair it with discardTaskWorkspace.
func (b *TelegramBot) openTaskWorkspace(session *DownloadSession) error {
	if Config.TelegramKeepLocalFiles {
		return nil
	}
	cfg := &session.Config
	root := cfg.AlacSaveFolder
	if session.DlAtmos {
		root = cfg.AtmosSaveFolder
	}
	if session.DlAac {
		root = cfg.AacSaveFolder
	}
	root = filepath.Clean(root)
	if err := os.MkdirAll(root, 0o755); err != nil {
		return fmt.Errorf("create download folder: %w", err)
	}
	workspace, err := os.MkdirTemp(root, b.workspacePrefix())
	if err != nil {
		return fmt.Errorf("create download folder: %w", err)
	}
	session.workspace = workspace
	// Quota cleanup must not take files of a running task.
	session.releaseWorkspace = b.cleanupTracker.beginTask()
	// Keep the folder's own name: ZIP files can be named after it.
	folder := filepath.Join(workspace, filepath.Base(root))
	cfg.AlacSaveFolder, cfg.AtmosSaveFolder, cfg.AacSaveFolder = folder, folder, folder
	return nil
}

// discardTaskWorkspace deletes the folder of session with everything in it.
func (b *TelegramBot) discardTaskWorkspace(session *DownloadSession) {
	if session == nil || session.workspace == "" {
		return
	}
	b.removeWorkspaceFiles(session, session.workspace)
	session.releaseWorkspace()
	session.workspace = ""
}

// removeWorkspaceFiles deletes files or folders that session no longer needs.
// It does nothing for a session that keeps its files.
func (b *TelegramBot) removeWorkspaceFiles(session *DownloadSession, paths ...string) {
	if session == nil || session.workspace == "" {
		return
	}
	for _, path := range paths {
		if !isParentDir(session.workspace, path) {
			continue
		}
		if err := os.RemoveAll(path); err != nil {
			logWarnf("telegram task files not deleted (%s): %v", path, err)
			continue
		}
		b.cleanupTracker.forget(path)
	}
}

// removeStaleWorkspaces deletes what a killed process left behind. Call it
// before any download starts.
func (b *TelegramBot) removeStaleWorkspaces() {
	prefix := b.workspacePrefix()
	seen := make(map[string]bool)
	for _, root := range []string{Config.AlacSaveFolder, Config.AtmosSaveFolder, Config.AacSaveFolder, os.Getenv("AMDL_TMPDIR"), os.TempDir()} {
		root = filepath.Clean(root)
		if seen[root] {
			continue
		}
		seen[root] = true
		entries, err := os.ReadDir(root)
		if err != nil {
			continue
		}
		for _, entry := range entries {
			if !strings.HasPrefix(entry.Name(), prefix) {
				continue
			}
			path := filepath.Join(root, entry.Name())
			if err := os.RemoveAll(path); err != nil {
				logWarnf("telegram leftover task files not deleted (%s): %v", path, err)
				continue
			}
			logInfof("telegram leftover task files deleted: %s", path)
		}
	}
}
