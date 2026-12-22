package nethttp

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"strconv"
	"sync"
	"time"
)

const (
	defaultTimeoutSec = 45
	minTimeoutSec     = 5
)

var (
	once   sync.Once
	client *http.Client

	streamOnce   sync.Once
	streamClient *http.Client
)

// ErrIdleTimeout is returned by a stream that stopped delivering data.
var ErrIdleTimeout = errors.New("no data received before the idle timeout")

func timeoutFromEnv() time.Duration {
	raw := os.Getenv("AMDL_HTTP_TIMEOUT_SEC")
	if raw == "" {
		return defaultTimeoutSec * time.Second
	}
	v, err := strconv.Atoi(raw)
	if err != nil || v < minTimeoutSec {
		return defaultTimeoutSec * time.Second
	}
	return time.Duration(v) * time.Second
}

func Client() *http.Client {
	once.Do(func() {
		client = &http.Client{
			Timeout:   timeoutFromEnv(),
			Transport: newTransport(),
		}
	})
	return client
}

func newTransport() *http.Transport {
	return &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		DialContext:           (&net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          100,
		MaxIdleConnsPerHost:   20,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
	}
}

// GetStream requests a file whose download may take longer than the timeout
// of Client: AMDL_HTTP_TIMEOUT_SEC limits the time without any new data here,
// not the whole transfer. The caller must close the response body.
func GetStream(ctx context.Context, rawurl string) (*http.Response, error) {
	return getStream(ctx, rawurl, timeoutFromEnv())
}

func getStream(ctx context.Context, rawurl string, idle time.Duration) (*http.Response, error) {
	streamOnce.Do(func() {
		streamClient = &http.Client{Transport: newTransport()}
	})
	if ctx == nil {
		ctx = context.Background()
	}
	ctx, cancel := context.WithCancelCause(ctx)
	timer := time.AfterFunc(idle, func() { cancel(ErrIdleTimeout) })
	stop := func() {
		timer.Stop()
		cancel(nil)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawurl, nil)
	if err != nil {
		stop()
		return nil, err
	}
	resp, err := streamClient.Do(req)
	if err != nil {
		err = idleCause(ctx, err)
		stop()
		return nil, err
	}
	resp.Body = &idleBody{ReadCloser: resp.Body, ctx: ctx, timer: timer, idle: idle, stop: stop}
	return resp, nil
}

func idleCause(ctx context.Context, err error) error {
	if errors.Is(context.Cause(ctx), ErrIdleTimeout) {
		return ErrIdleTimeout
	}
	return err
}

type idleBody struct {
	io.ReadCloser
	ctx   context.Context
	timer *time.Timer
	idle  time.Duration
	stop  func()
}

func (b *idleBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if n > 0 {
		b.timer.Reset(b.idle)
	}
	if err != nil && err != io.EOF {
		err = idleCause(b.ctx, err)
	}
	return n, err
}

func (b *idleBody) Close() error {
	b.stop()
	return b.ReadCloser.Close()
}

func Do(req *http.Request) (*http.Response, error) {
	return Client().Do(req)
}

func Get(rawurl string) (*http.Response, error) {
	return Client().Get(rawurl)
}

func GetWithContext(ctx context.Context, rawurl string) (*http.Response, error) {
	if ctx == nil {
		return Get(rawurl)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawurl, nil)
	if err != nil {
		return nil, err
	}
	return Do(req)
}
