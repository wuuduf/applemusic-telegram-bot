package ampapi

import (
	"context"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestCatalogPages(t *testing.T) {
	resetAMPAPITestState(t)
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		query := request.URL.Query()
		if query.Get("offset") != "20" || query.Get("limit") != "20" || query.Get("l") != "en-US" {
			t.Errorf("unexpected pagination: %v", query)
		}
		switch request.URL.Path {
		case "/v1/catalog/us/artists/456/albums":
			fmt.Fprint(writer, `{"next":"next-albums","data":[{"id":"123"}]}`)
		case "/v1/catalog/us/charts":
			if query.Get("chart") != "most-played" {
				t.Error("wrong chart")
			}
			fmt.Fprintf(writer, `{"results":{"%s":[{"next":"next-chart","data":[{"id":"101"}]}]}}`, query.Get("types"))
		default:
			t.Errorf("unexpected path: %s", request.URL.Path)
			http.NotFound(writer, request)
		}
	}))
	defer server.Close()
	ampAPIBaseURL = server.URL
	artist, err := ArtistAlbumsPage(t.Context(), "us", "456", "en-US", "test-token", 20, 20)
	if err != nil || artist.Next != "next-albums" || len(artist.Data) != 1 || artist.Data[0].ID != "123" {
		t.Fatalf("unexpected artist albums: %+v %v", artist, err)
	}
	for _, kind := range []string{"albums", "songs"} {
		result, err := ChartsPage(t.Context(), "us", kind, "en-US", "test-token", 20, 20)
		if err != nil || kind == "albums" && (result.Albums == nil || len(result.Albums.Data) != 1 || result.Albums.Next != "next-chart") ||
			kind == "songs" && (result.Songs == nil || len(result.Songs.Data) != 1 || result.Songs.Next != "next-chart") {
			t.Fatalf("unexpected chart: %+v %v", result, err)
		}
	}
}

func TestGetSongRespWithContextRetriesOnServerError(t *testing.T) {
	resetAMPAPITestState(t)

	var mu sync.Mutex
	attempts := 0
	apiServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		attempts++
		if attempts == 1 {
			w.WriteHeader(http.StatusBadGateway)
			_, _ = w.Write([]byte(`{"error":"temporary"}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":[]}`))
	}))
	defer apiServer.Close()

	ampAPIBaseURL = apiServer.URL
	retrySleep = func(ctx context.Context, d time.Duration) error { return nil }

	resp, err := GetSongRespWithContext(context.Background(), "us", "123", "en-US", "test-token")
	if err != nil {
		t.Fatalf("GetSongRespWithContext returned error: %v", err)
	}
	if resp == nil {
		t.Fatal("expected response")
	}
	if attempts != 2 {
		t.Fatalf("expected 2 attempts, got %d", attempts)
	}
}

func TestGetSongRespWithContextRefreshesTokenOnUnauthorized(t *testing.T) {
	resetAMPAPITestState(t)
	freshToken := tokenFixture(`{"typ":"JWT","alg":"ES256"}`, time.Now().Add(time.Hour))

	webServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/":
			_, _ = w.Write([]byte(`<html><script src="/assets/index~abc.js"></script></html>`))
		case "/assets/index~abc.js":
			_, _ = fmt.Fprintf(w, `window.__TOKEN__=%q;`, freshToken)
		default:
			http.NotFound(w, r)
		}
	}))
	defer webServer.Close()

	var mu sync.Mutex
	var authHeaders []string
	apiServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		authHeaders = append(authHeaders, r.Header.Get("Authorization"))
		mu.Unlock()
		if r.Header.Get("Authorization") != "Bearer "+freshToken {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":"stale token"}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":[]}`))
	}))
	defer apiServer.Close()

	appleMusicWebBaseURL = webServer.URL
	ampAPIBaseURL = apiServer.URL
	retrySleep = func(ctx context.Context, d time.Duration) error { return nil }

	resp, err := GetSongRespWithContext(context.Background(), "us", "123", "en-US", "stale-token")
	if err != nil {
		t.Fatalf("GetSongRespWithContext returned error: %v", err)
	}
	if resp == nil {
		t.Fatal("expected response")
	}
	if len(authHeaders) != 2 {
		t.Fatalf("expected 2 api attempts, got %d", len(authHeaders))
	}
	if authHeaders[0] != "Bearer stale-token" {
		t.Fatalf("unexpected first authorization header: %q", authHeaders[0])
	}
	if authHeaders[1] != "Bearer "+freshToken {
		t.Fatalf("unexpected refreshed authorization header: %q", authHeaders[1])
	}
}

func TestGetSongRespWithContextHonorsRetryAfter(t *testing.T) {
	resetAMPAPITestState(t)

	attempts := 0
	apiServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts++
		if attempts == 1 {
			w.Header().Set("Retry-After", "1")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"error":"rate limited"}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":[]}`))
	}))
	defer apiServer.Close()

	ampAPIBaseURL = apiServer.URL
	var gotDelay time.Duration
	retrySleep = func(ctx context.Context, d time.Duration) error {
		gotDelay = d
		return nil
	}

	resp, err := GetSongRespWithContext(context.Background(), "us", "123", "en-US", "test-token")
	if err != nil {
		t.Fatalf("GetSongRespWithContext returned error: %v", err)
	}
	if resp == nil {
		t.Fatal("expected response")
	}
	if attempts != 2 {
		t.Fatalf("expected 2 attempts, got %d", attempts)
	}
	if gotDelay != time.Second {
		t.Fatalf("expected retry-after delay 1s, got %s", gotDelay)
	}
}

func resetAMPAPITestState(t *testing.T) {
	t.Helper()
	ampAPIBaseURL = "https://amp-api.music.apple.com"
	appleMusicWebBaseURL = "https://music.apple.com"
	retrySleep = sleepWithContext
	nowFunc = time.Now
	appleMusicTokenCache.mu.Lock()
	appleMusicTokenCache.token = ""
	appleMusicTokenCache.fetchedAt = time.Time{}
	appleMusicTokenCache.inflight = nil
	appleMusicTokenCache.mu.Unlock()
	if t != nil {
		t.Cleanup(func() {
			ampAPIBaseURL = "https://amp-api.music.apple.com"
			appleMusicWebBaseURL = "https://music.apple.com"
			retrySleep = sleepWithContext
			nowFunc = time.Now
			appleMusicTokenCache.mu.Lock()
			appleMusicTokenCache.token = ""
			appleMusicTokenCache.fetchedAt = time.Time{}
			appleMusicTokenCache.inflight = nil
			appleMusicTokenCache.mu.Unlock()
		})
	}
}

func TestAPIErrorIncludesRetryAfter(t *testing.T) {
	err := (&APIError{Status: "429 Too Many Requests", RetryAfter: 2 * time.Second, Body: "busy"}).Error()
	want := `apple music api error: status=429 Too Many Requests retry_after=2s body="busy"`
	if err != want {
		t.Fatalf("unexpected APIError string: got %q want %q", err, want)
	}
}

func TestParseRetryAfterHeaderHTTPDate(t *testing.T) {
	future := time.Now().Add(1500 * time.Millisecond).UTC().Format(http.TimeFormat)
	if d := parseRetryAfterHeader(future); d <= 0 {
		t.Fatalf("expected positive duration from retry-after date, got %s", d)
	}
}

func ExampleAPIError() {
	fmt.Println((&APIError{Status: "500 Internal Server Error", Body: "oops"}).Error())
	// Output: apple music api error: status=500 Internal Server Error body="oops"
}

func TestGetTokenWithContextSharesInflightFetch(t *testing.T) {
	resetAMPAPITestState(t)
	freshToken := tokenFixture(`{"alg":"ES256","typ":"JWT"}`, time.Now().Add(time.Hour))

	var fetchCount int32
	fetchSignal := make(chan struct{})
	fetchHold := make(chan struct{})

	webServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/":
			// Only the leader's first homepage hit should arrive here while the
			// hold channel is open. Followers must join the inflight fetch
			// instead of issuing their own HTTP request.
			if atomic.AddInt32(&fetchCount, 1) == 1 {
				close(fetchSignal)
				<-fetchHold
			}
			_, _ = w.Write([]byte(`<html><script src="/assets/index~abc.js"></script></html>`))
		case "/assets/index~abc.js":
			_, _ = fmt.Fprintf(w, `window.__TOKEN__=%q;`, freshToken)
		default:
			http.NotFound(w, r)
		}
	}))
	defer webServer.Close()

	appleMusicWebBaseURL = webServer.URL

	const callers = 8
	var (
		wg      sync.WaitGroup
		results = make([]string, callers)
		errs    = make([]error, callers)
	)
	wg.Add(callers)
	for i := 0; i < callers; i++ {
		go func(idx int) {
			defer wg.Done()
			tok, err := getTokenWithContext(context.Background(), false)
			results[idx] = tok
			errs[idx] = err
		}(i)
	}

	// Wait until the leader's request lands at the server, then give the
	// follower goroutines a moment to enter the inflight-join branch.
	select {
	case <-fetchSignal:
	case <-time.After(2 * time.Second):
		t.Fatalf("first token fetch did not arrive at server")
	}
	time.Sleep(100 * time.Millisecond)
	close(fetchHold)

	wg.Wait()

	for i, err := range errs {
		if err != nil {
			t.Fatalf("caller %d returned error: %v", i, err)
		}
		if results[i] != freshToken {
			t.Fatalf("caller %d got token %q, want shared singleflight token", i, results[i])
		}
	}
	if got := atomic.LoadInt32(&fetchCount); got != 1 {
		t.Fatalf("expected exactly 1 homepage fetch under inflight join, got %d", got)
	}
}

func TestInterruptedResponsesAreRetried(t *testing.T) {
	for _, failure := range []string{"reset", "truncated", "invalid"} {
		t.Run(failure, func(t *testing.T) {
			resetAMPAPITestState(t)
			retrySleep = func(context.Context, time.Duration) error { return nil }
			var requests atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				if requests.Add(1) > 1 {
					_, _ = w.Write([]byte(`{"b":2}`))
					return
				}
				switch failure {
				case "invalid":
					_, _ = w.Write([]byte(`{"a":1`))
					return
				case "truncated":
					w.Header().Set("Content-Length", "100")
					_, _ = w.Write([]byte(`{"a":1,`))
				}
				connection, _, _ := w.(http.Hijacker).Hijack()
				_ = connection.Close()
			}))
			defer server.Close()
			var out map[string]any
			err := doJSONWithRetry(context.Background(), "token", &out, func(string) (*http.Request, error) {
				// POST, because net/http itself repeats a GET on some resets.
				return http.NewRequest(http.MethodPost, server.URL, nil)
			})
			if err != nil || requests.Load() != 2 || len(out) != 1 || out["b"] == nil {
				t.Fatalf("requests=%d out=%v err=%v", requests.Load(), out, err)
			}
		})
	}
}

func TestRejectedCertificateIsNotRetried(t *testing.T) {
	resetAMPAPITestState(t)
	server := httptest.NewUnstartedServer(http.NotFoundHandler())
	server.Config.ErrorLog = log.New(io.Discard, "", 0)
	server.StartTLS()
	defer server.Close()
	_, err := http.Get(server.URL)
	if err == nil || shouldRetryError(context.Background(), err) {
		t.Fatalf("err = %v, want a certificate error that is not retried", err)
	}
}
