package nethttp

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestStreamIsLimitedByIdleTimeNotTotalTime(t *testing.T) {
	t.Parallel()
	const idle = 400 * time.Millisecond
	stall := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Together the chunks take about twice the idle timeout.
		for range 10 {
			_, _ = w.Write(make([]byte, 1000))
			w.(http.Flusher).Flush()
			time.Sleep(idle / 5)
		}
		if r.URL.Path == "/stall" {
			<-stall
		}
	}))
	defer server.Close()
	defer close(stall)

	for path, want := range map[string]error{"/steady": nil, "/stall": ErrIdleTimeout} {
		resp, err := getStream(context.Background(), server.URL+path, idle)
		if err != nil {
			t.Fatal(err)
		}
		body, err := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if !errors.Is(err, want) || len(body) != 10_000 {
			t.Errorf("%s: read %d bytes, err=%v, want 10000 bytes, err=%v", path, len(body), err, want)
		}
	}
}

func TestStreamTimesOutWaitingForTheResponse(t *testing.T) {
	t.Parallel()
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { <-release }))
	defer server.Close()
	defer close(release)
	if _, err := getStream(context.Background(), server.URL, 50*time.Millisecond); !errors.Is(err, ErrIdleTimeout) {
		t.Fatalf("err = %v, want ErrIdleTimeout", err)
	}
}

func TestStreamFollowsTheCallersContext(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(context.Background())
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("start"))
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}))
	defer server.Close()
	resp, err := getStream(ctx, server.URL, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	cancel()
	if _, err := io.ReadAll(resp.Body); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
}
