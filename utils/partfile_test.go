package utils

import (
	"os"
	"path/filepath"
	"testing"
)

func TestPartialFileIsCommittedOnlyWithContent(t *testing.T) {
	final := filepath.Join(t.TempDir(), "01. Song.m4a")
	partial := NewPartialPath(final)
	if partial == NewPartialPath(final) || !IsPartialPath(partial) || IsPartialPath(final) ||
		filepath.Dir(partial) != filepath.Dir(final) || filepath.Ext(partial) != ".m4a" {
		t.Fatalf("unexpected partial path %q", partial)
	}
	if err := CommitPartialFile(partial, final); err == nil {
		t.Fatal("a missing file was committed")
	}
	if err := os.WriteFile(partial, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := CommitPartialFile(partial, final); err == nil {
		t.Fatal("an empty file was committed")
	}
	for path, content := range map[string]string{final: "old", partial: "new"} {
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := CommitPartialFile(partial, final); err != nil {
		t.Fatal(err)
	}
	if content, err := os.ReadFile(final); err != nil || string(content) != "new" {
		t.Fatalf("final file = %q, %v", content, err)
	}
}
