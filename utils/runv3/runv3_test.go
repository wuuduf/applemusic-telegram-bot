package runv3

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestExtractKidBase64RejectsMalformedKeyURI(t *testing.T) {
	t.Parallel()
	playlist := "#EXTM3U\n" +
		"#EXT-X-VERSION:7\n" +
		"#EXT-X-TARGETDURATION:4\n" +
		"#EXT-X-MAP:URI=\"init.mp4\"\n" +
		"#EXT-X-KEY:METHOD=SAMPLE-AES,URI=\"skd://itunes.apple.com/P000000000/s1/e1\"\n" +
		"#EXTINF:4,\n" +
		"seg1.m4s\n" +
		"#EXT-X-ENDLIST\n"

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(playlist))
	}))
	defer srv.Close()

	_, _, _, err := extractKidBase64(srv.URL+"/index.m3u8", false)
	if err == nil {
		t.Fatalf("expected malformed key uri to return error")
	}
}

type failingWriter struct{}

func (f *failingWriter) Write(p []byte) (int, error) {
	return 0, errors.New("forced write failure")
}

func TestFileWriterReturnsWriteError(t *testing.T) {
	t.Parallel()
	segmentsChan := make(chan Segment, 1)
	segmentsChan <- Segment{Index: 0, Data: []byte("segment")}
	close(segmentsChan)

	errCh := make(chan error, 1)
	var wg sync.WaitGroup
	wg.Add(1)
	fileWriter(&wg, segmentsChan, &failingWriter{}, 1, errCh)
	wg.Wait()

	err := <-errCh
	if err == nil {
		t.Fatalf("expected fileWriter to return write error")
	}
	got := err.Error()
	if got == "" {
		t.Fatalf("expected non-empty error message")
	}
	if want := "写入分段"; got != "" && !containsText(got, want) {
		t.Fatalf("expected error to contain %q, got %q", want, got)
	}
}

func containsText(haystack, needle string) bool {
	return strings.Contains(haystack, needle)
}

func TestDownloadSegmentStopsRetryingWhenCanceled(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer server.Close()

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	var wg sync.WaitGroup
	wg.Add(1)
	limiter := make(chan struct{}, 1)
	limiter <- struct{}{}
	stats := newSegmentStats(1)
	started := time.Now()
	downloadSegment(ctx, server.URL, 0, &wg, make(chan Segment, 1), server.Client(), limiter, stats)
	if elapsed := time.Since(started); elapsed > 400*time.Millisecond {
		t.Fatalf("canceled segment kept retrying for %s", elapsed)
	}
	if !stats.hasFailure() {
		t.Fatalf("canceled segment must be recorded as failed")
	}
}

func TestFileWriterReportsInOrderProgress(t *testing.T) {
	var wg sync.WaitGroup
	wg.Add(1)
	ch := make(chan Segment, 3)
	ch <- Segment{Index: 1, Data: []byte("b")}
	ch <- Segment{Index: 0, Data: []byte("a")}
	ch <- Segment{Index: 2, Data: []byte("c")}
	close(ch)
	var out bytes.Buffer
	errCh := make(chan error, 1)
	var progress []int
	fileWriterWithProgress(&wg, ch, &out, 3, errCh, func(next int) { progress = append(progress, next) })
	if err := <-errCh; err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if out.String() != "abc" {
		t.Fatalf("segments written out of order: %q", out.String())
	}
	if len(progress) != 3 || progress[2] != 3 {
		t.Fatalf("unexpected progress reports: %v", progress)
	}
}

func TestSongDownloadStartsOverAfterAnInterruption(t *testing.T) {
	previous := songRetryDelay
	songRetryDelay = time.Millisecond
	t.Cleanup(func() { songRetryDelay = previous })
	content := bytes.Repeat([]byte("audio"), 2000)
	for _, scenario := range []struct {
		name         string
		failures     int32
		status       int // 0 breaks the connection off mid-body
		wantRequests int32
		wantErr      bool
	}{
		{"interrupted once", 1, 0, 2, false},
		{"always interrupted", 99, 0, songDownloadAttempts, true},
		{"server error once", 1, http.StatusServiceUnavailable, 2, false},
		{"not found", 99, http.StatusNotFound, 1, true},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			var requests atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				if requests.Add(1) > scenario.failures {
					_, _ = w.Write(content)
					return
				}
				if scenario.status != 0 {
					w.WriteHeader(scenario.status)
					return
				}
				w.Header().Set("Content-Length", strconv.Itoa(len(content)))
				_, _ = w.Write(content[:len(content)/2])
				panic(http.ErrAbortHandler)
			}))
			defer server.Close()
			buffer, err := extsongWithContext(context.Background(), server.URL, func(string, int64, int64) {})
			if (err != nil) != scenario.wantErr || requests.Load() != scenario.wantRequests {
				t.Fatalf("requests=%d err=%v, want %d requests, error=%t", requests.Load(), err, scenario.wantRequests, scenario.wantErr)
			}
			if err == nil && !bytes.Equal(buffer.Bytes(), content) {
				t.Fatalf("got %d bytes, want the %d bytes of one complete download", buffer.Len(), len(content))
			}
		})
	}
}
