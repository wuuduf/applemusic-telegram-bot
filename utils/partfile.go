package utils

import (
	"crypto/rand"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// partialFilePrefix marks media files that are still being written. Later
// requests reuse any non-empty file they find under its final name, so an
// unfinished file must never carry that name.
const partialFilePrefix = ".amdl-part-"

// NewPartialPath returns a fresh path next to finalPath to write to until the
// file is complete. It keeps the extension because ffmpeg and MP4Box choose
// the container from it. The file itself is not created.
func NewPartialPath(finalPath string) string {
	return filepath.Join(filepath.Dir(finalPath), partialFilePrefix+rand.Text()+filepath.Ext(finalPath))
}

// IsPartialPath reports whether path was made by NewPartialPath.
func IsPartialPath(path string) bool {
	return strings.HasPrefix(filepath.Base(path), partialFilePrefix)
}

// CommitPartialFile moves a completed partial file to its final name,
// replacing whatever is there.
func CommitPartialFile(partialPath string, finalPath string) error {
	info, err := os.Stat(partialPath)
	if err != nil {
		return err
	}
	if info.Size() == 0 {
		return fmt.Errorf("output file is empty: %s", filepath.Base(finalPath))
	}
	return os.Rename(partialPath, finalPath)
}
