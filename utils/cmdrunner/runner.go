package cmdrunner

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"
)

const (
	defaultCommandTimeout = 120 * time.Second
	longCommandTimeout    = 20 * time.Minute
	minCommandTimeout     = 1 * time.Second
	maxOutputPreviewLen   = 1024
	// maxCapturedOutput bounds how much of each stream is kept in memory. The
	// tail is kept because tools like ffmpeg print the actual error last.
	maxCapturedOutput   = 256 * 1024
	defaultRetryBackoff = 1500 * time.Millisecond
	maxRetryAttempts    = 5
)

var ErrCommandTimeout = errors.New("command timeout")

type RunOptions struct {
	Timeout time.Duration
	// Long marks work whose duration depends on the size of the media or on
	// the network (muxing, converting, decrypting, HLS downloads). It gets a
	// longer default timeout and is not repeated after running into it.
	Long  bool
	Dir   string
	Env   []string
	Stdin io.Reader
}

type Result struct {
	Name      string
	Args      []string
	Stdout    string
	Stderr    string
	Combined  string
	ExitCode  int
	Duration  time.Duration
	TimedOut  bool
	Cancelled bool
}

type CommandError struct {
	Name      string
	Args      []string
	ExitCode  int
	TimedOut  bool
	Cancelled bool
	Output    string
	Cause     error

	// spawnFailed is set when the process could not be started at all.
	spawnFailed bool
}

func (e *CommandError) Error() string {
	if e == nil {
		return ""
	}
	reason := "failed"
	if e.TimedOut {
		reason = "timed out"
	} else if e.Cancelled {
		reason = "cancelled"
	}
	msg := fmt.Sprintf("command %s %s", quoteCommand(e.Name, e.Args), reason)
	if e.ExitCode >= 0 {
		msg += fmt.Sprintf(" (exit=%d)", e.ExitCode)
	}
	if e.Output != "" {
		msg += fmt.Sprintf(": %s", truncateOutput(e.Output))
	}
	return msg
}

func (e *CommandError) Unwrap() error {
	if e == nil {
		return nil
	}
	if e.TimedOut {
		return ErrCommandTimeout
	}
	return e.Cause
}

func IsTimeout(err error) bool {
	if errors.Is(err, ErrCommandTimeout) {
		return true
	}
	var ce *CommandError
	return errors.As(err, &ce) && ce.TimedOut
}

type Runner struct {
	defaultTimeout time.Duration
	maxRetries     int
	retryBackoff   time.Duration
}

var Default = New(DefaultTimeout())

func New(timeout time.Duration) *Runner {
	if timeout <= 0 {
		timeout = defaultCommandTimeout
	}
	return &Runner{
		defaultTimeout: timeout,
		maxRetries:     defaultMaxRetries(),
		retryBackoff:   defaultRetryBackoffDuration(),
	}
}

// ConfigureDefault overrides the retry policy of the package-level Default
// runner. It is intended to be called once at startup from configuration.
// maxRetries is the number of ADDITIONAL attempts after the first (0 disables
// retries); it is clamped to [0, maxRetryAttempts].
func ConfigureDefault(maxRetries int, backoff time.Duration) {
	if Default == nil {
		Default = New(DefaultTimeout())
	}
	Default.SetRetryPolicy(maxRetries, backoff)
}

// SetRetryPolicy updates a runner's retry behavior.
func (r *Runner) SetRetryPolicy(maxRetries int, backoff time.Duration) {
	if r == nil {
		return
	}
	if maxRetries < 0 {
		maxRetries = 0
	}
	if maxRetries > maxRetryAttempts {
		maxRetries = maxRetryAttempts
	}
	if backoff <= 0 {
		backoff = defaultRetryBackoff
	}
	r.maxRetries = maxRetries
	r.retryBackoff = backoff
}

func defaultMaxRetries() int {
	if raw := strings.TrimSpace(os.Getenv("AMDL_CMD_MAX_RETRIES")); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n >= 0 {
			if n > maxRetryAttempts {
				n = maxRetryAttempts
			}
			return n
		}
	}
	return 0
}

func defaultRetryBackoffDuration() time.Duration {
	if raw := strings.TrimSpace(os.Getenv("AMDL_CMD_RETRY_BACKOFF_MS")); raw != "" {
		if ms, err := strconv.Atoi(raw); err == nil && ms > 0 {
			return time.Duration(ms) * time.Millisecond
		}
	}
	return defaultRetryBackoff
}

// isRetryable reports whether a failed command may be worth retrying. Only
// transient conditions qualify: a timeout, or a spawn failure (the process
// never started) other than a missing or non-executable binary. A non-zero
// exit, including death by signal, is treated as a deterministic result
// (e.g. unavailable track / DRM error) and is NOT retried.
func isRetryable(err error) bool {
	if err == nil {
		return false
	}
	var ce *CommandError
	if !errors.As(err, &ce) || ce == nil {
		return false
	}
	if ce.Cancelled {
		return false
	}
	if ce.TimedOut {
		return true
	}
	if ce.spawnFailed {
		// A missing or non-executable binary will not fix itself on retry.
		if errors.Is(ce.Cause, exec.ErrNotFound) || errors.Is(ce.Cause, fs.ErrNotExist) || errors.Is(ce.Cause, fs.ErrPermission) {
			return false
		}
		return true
	}
	return false
}

// DefaultTimeout is the limit for commands without one of their own.
func DefaultTimeout() time.Duration {
	if d, ok := timeoutFromEnv(); ok {
		return d
	}
	return defaultCommandTimeout
}

// timeoutFromEnv reads AMDL_CMD_TIMEOUT (e.g. "10m") or AMDL_CMD_TIMEOUT_SEC,
// which apply to every command.
func timeoutFromEnv() (time.Duration, bool) {
	if raw := strings.TrimSpace(os.Getenv("AMDL_CMD_TIMEOUT")); raw != "" {
		if d, err := time.ParseDuration(raw); err == nil && d >= minCommandTimeout {
			return d, true
		}
	}
	if raw := strings.TrimSpace(os.Getenv("AMDL_CMD_TIMEOUT_SEC")); raw != "" {
		if sec, err := strconv.Atoi(raw); err == nil {
			d := time.Duration(sec) * time.Second
			if d >= minCommandTimeout {
				return d, true
			}
		}
	}
	return 0, false
}

func Run(name string, args ...string) (Result, error) {
	return Default.Run(context.Background(), name, args...)
}

func RunWithOptions(ctx context.Context, name string, args []string, opts RunOptions) (Result, error) {
	return Default.RunWithOptions(ctx, name, args, opts)
}

func (r *Runner) Run(ctx context.Context, name string, args ...string) (Result, error) {
	return r.RunWithOptions(ctx, name, args, RunOptions{})
}

func (r *Runner) RunWithOptions(ctx context.Context, name string, args []string, opts RunOptions) (Result, error) {
	if strings.TrimSpace(name) == "" {
		return Result{}, &CommandError{Name: name, Args: append([]string{}, args...), ExitCode: -1, Cause: errors.New("empty command name")}
	}
	if ctx == nil {
		ctx = context.Background()
	}

	attempts := r.maxRetries + 1
	if attempts < 1 || opts.Stdin != nil {
		// Stdin is consumed by the first attempt and cannot be replayed.
		attempts = 1
	}
	backoff := r.retryBackoff
	if backoff <= 0 {
		backoff = defaultRetryBackoff
	}

	var result Result
	var err error
	for attempt := 0; attempt < attempts; attempt++ {
		result, err = r.runOnce(ctx, name, args, opts)
		if err == nil {
			return result, nil
		}
		// Do not retry if the parent context is already done, if this was the
		// last attempt, or if the failure is not transient.
		if attempt == attempts-1 || ctx.Err() != nil || !isRetryable(err) || (opts.Long && IsTimeout(err)) {
			return result, err
		}
		wait := time.Duration(attempt+1) * backoff
		fmt.Printf("cmdrunner retry %d/%d for %q after transient failure: %v\n", attempt+1, attempts-1, name, err)
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return result, err
		case <-timer.C:
		}
	}
	return result, err
}

func (r *Runner) timeoutFor(opts RunOptions) time.Duration {
	timeout := opts.Timeout
	if timeout <= 0 {
		timeout = r.defaultTimeout
		if _, configured := timeoutFromEnv(); opts.Long && !configured {
			timeout = max(timeout, longCommandTimeout)
		}
	}
	return max(timeout, minCommandTimeout)
}

func (r *Runner) runOnce(ctx context.Context, name string, args []string, opts RunOptions) (Result, error) {
	timeout := r.timeoutFor(opts)
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	cmd := exec.CommandContext(runCtx, name, args...)
	applyProcessGroup(cmd)
	if opts.Dir != "" {
		cmd.Dir = opts.Dir
	}
	if len(opts.Env) > 0 {
		cmd.Env = append(os.Environ(), opts.Env...)
	}
	cmd.Stdin = opts.Stdin

	stdoutBuf := &tailBuffer{limit: maxCapturedOutput}
	stderrBuf := &tailBuffer{limit: maxCapturedOutput}
	cmd.Stdout = stdoutBuf
	cmd.Stderr = stderrBuf

	started := time.Now()
	result := Result{
		Name: name,
		Args: append([]string{}, args...),
	}

	if err := cmd.Start(); err != nil {
		result.Duration = time.Since(started)
		return result, &CommandError{
			Name:        name,
			Args:        append([]string{}, args...),
			ExitCode:    -1,
			Cause:       err,
			spawnFailed: true,
		}
	}

	waitCh := make(chan error, 1)
	go func() { waitCh <- cmd.Wait() }()

	waitErr := error(nil)
	select {
	case waitErr = <-waitCh:
	case <-runCtx.Done():
		result.TimedOut = errors.Is(runCtx.Err(), context.DeadlineExceeded)
		result.Cancelled = errors.Is(runCtx.Err(), context.Canceled)
		_ = terminateProcess(cmd)
		waitErr = <-waitCh
	}

	result.Duration = time.Since(started)
	result.Stdout = strings.TrimSpace(stdoutBuf.String())
	result.Stderr = strings.TrimSpace(stderrBuf.String())
	result.Combined = strings.TrimSpace(strings.Join([]string{result.Stdout, result.Stderr}, "\n"))
	if cmd.ProcessState != nil {
		result.ExitCode = cmd.ProcessState.ExitCode()
	} else {
		result.ExitCode = -1
	}

	if waitErr != nil || result.TimedOut || result.Cancelled {
		cause := waitErr
		if cause == nil {
			cause = runCtx.Err()
		}
		return result, &CommandError{
			Name:      name,
			Args:      append([]string{}, args...),
			ExitCode:  result.ExitCode,
			TimedOut:  result.TimedOut,
			Cancelled: result.Cancelled,
			Output:    result.Combined,
			Cause:     cause,
		}
	}
	return result, nil
}

// tailBuffer is an io.Writer that keeps only the last limit bytes written.
type tailBuffer struct {
	limit     int
	buf       []byte
	truncated bool
}

func (t *tailBuffer) Write(p []byte) (int, error) {
	n := len(p)
	if len(p) >= t.limit {
		t.truncated = t.truncated || len(t.buf) > 0 || len(p) > t.limit
		t.buf = append(t.buf[:0], p[len(p)-t.limit:]...)
		return n, nil
	}
	if overflow := len(t.buf) + len(p) - t.limit; overflow > 0 {
		t.truncated = true
		t.buf = append(t.buf[:0], t.buf[overflow:]...)
	}
	t.buf = append(t.buf, p...)
	return n, nil
}

func (t *tailBuffer) String() string {
	if t.truncated {
		return "...(earlier output truncated)\n" + string(t.buf)
	}
	return string(t.buf)
}

func truncateOutput(output string) string {
	output = strings.TrimSpace(output)
	if output == "" {
		return ""
	}
	if len(output) <= maxOutputPreviewLen {
		return output
	}
	return output[:maxOutputPreviewLen] + "...(truncated)"
}

func quoteCommand(name string, args []string) string {
	parts := []string{name}
	for _, arg := range args {
		if strings.ContainsAny(arg, " \t\n\"'") {
			parts = append(parts, strconv.Quote(arg))
		} else {
			parts = append(parts, arg)
		}
	}
	return strings.Join(parts, " ")
}
