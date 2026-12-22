package main

import (
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestParseArgs(t *testing.T) {
	for _, args := range []string{"--key 1:aa in.mp4 out.mp4", "--key=1:aa in.mp4 out.mp4", "in.mp4 out.mp4 -k 1:aa"} {
		in, out, key, err := parseArgs(strings.Fields(args))
		if err != nil || in != "in.mp4" || out != "out.mp4" || key != "1:aa" {
			t.Errorf("%q: %q %q %q %v", args, in, out, key, err)
		}
	}
	for _, args := range []string{"", "in.mp4 out.mp4", "--key", "--key 1:aa in.mp4", "--key 1:aa a b c", "--show-progress --key 1:aa a b", "--help"} {
		if _, _, _, err := parseArgs(strings.Fields(args)); err == nil {
			t.Errorf("%q: expected an error", args)
		}
	}
}

func TestParseKey(t *testing.T) {
	const want = "00112233445566778899aabbccddeeff"
	for _, spec := range []string{want, "1:" + want, "ffeeddccbbaa99887766554433221100:" + want, "0x" + want, "00112233-4455-6677-8899-aabbccddeeff"} {
		if key, err := parseKey(spec); err != nil || hex.EncodeToString(key) != want {
			t.Errorf("%q: %x %v", spec, key, err)
		}
	}
	for _, spec := range []string{"", "1:", "1:nothex"} {
		if _, err := parseKey(spec); err == nil {
			t.Errorf("%q: expected an error", spec)
		}
	}
}

func TestRunReportsInvalidInput(t *testing.T) {
	dir := t.TempDir()
	in := filepath.Join(dir, "in.mp4")
	key := "1:00112233445566778899aabbccddeeff"
	if err := run([]string{"--key", key, in, filepath.Join(dir, "out.mp4")}); err == nil {
		t.Error("a missing input file was accepted")
	}
	if err := os.WriteFile(in, []byte("this is not an MP4 file"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := run([]string{"--key", key, in, filepath.Join(dir, "out.mp4")}); err == nil {
		t.Error("an input that is not an MP4 file was accepted")
	}
}
