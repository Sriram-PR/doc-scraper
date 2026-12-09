package fetch

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"mime"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/Sriram-PR/doc-scraper/v2/pkg/config"
	"github.com/Sriram-PR/doc-scraper/v2/pkg/utils"
)

// HTTPFetcher is the interface for performing HTTP requests with retry logic.
type HTTPFetcher interface {
	FetchWithRetry(req *http.Request, ctx context.Context) (*http.Response, error)
}

// Fetcher makes HTTP requests with exponential-backoff retries that honor Retry-After.
type Fetcher struct {
	client *http.Client
	cfg    *config.AppConfig
	log    *slog.Logger
	hosts  *RateLimiter // paused on Retry-After; nil pauses only this request
}

// WithRateLimiter lets a server's Retry-After pause every request to its host.
func (f *Fetcher) WithRateLimiter(rl *RateLimiter) *Fetcher {
	f.hosts = rl
	return f
}

func NewFetcher(client *http.Client, cfg *config.AppConfig, log *slog.Logger) *Fetcher {
	return &Fetcher{
		client: client,
		cfg:    cfg,
		log:    log,
	}
}

// NewStack builds the fetcher and per-host rate limiter every crawl entry point
// needs, so the CLI, the orchestrator, and the MCP server cannot drift apart in
// how they configure the HTTP layer. The fetcher pauses hosts in that limiter.
func NewStack(cfg *config.AppConfig, log *slog.Logger) (*Fetcher, *RateLimiter) {
	rl := NewRateLimiter(cfg.DefaultDelayPerHost, log)
	return NewFetcher(NewClient(cfg.HTTPClientSettings, log), cfg, log).WithRateLimiter(rl), rl
}

// retryAfter reads a Retry-After header as delta-seconds or an HTTP date; 0
// when absent, unparsable or not in the future.
func retryAfter(h http.Header, now time.Time) time.Duration {
	v := strings.TrimSpace(h.Get("Retry-After"))
	if v == "" {
		return 0
	}
	if secs, err := strconv.ParseInt(v, 10, 64); err == nil {
		if secs <= 0 {
			return 0
		}
		return time.Duration(min(secs, 24*3600)) * time.Second
	}
	if t, err := http.ParseTime(v); err == nil {
		return max(t.Sub(now), 0)
	}
	return 0
}

// retryAfterPause returns how long a 429 or 503 asks to wait, capped at
// limit, and pauses the response's host for that long.
func (f *Fetcher) retryAfterPause(req *http.Request, resp *http.Response, limit time.Duration) time.Duration {
	wait := min(retryAfter(resp.Header, time.Now()), limit)
	if wait <= 0 {
		return 0
	}
	if f.hosts != nil {
		f.hosts.PauseHost(req.URL.Hostname(), time.Now().Add(wait))
	}
	return wait
}

// FetchWithRetry performs the request, retrying network errors, timeouts, 5xx
// and 429 with exponential backoff, or longer when Retry-After asks.
func (f *Fetcher) FetchWithRetry(req *http.Request, ctx context.Context) (*http.Response, error) {
	resp, _, err := f.do(req, ctx, nil)
	return resp, err
}

// errNotRetryable marks a FetchPage read error that a retry can't fix.
var errNotRetryable = errors.New("not retryable")

// noRetryError adds errNotRetryable to an error's chain without changing its text.
type noRetryError struct{}

func (noRetryError) Error() string        { return "" }
func (noRetryError) Is(target error) bool { return target == errNotRetryable }

// PageFetcher fetches HTML pages, reading the body inside the retry loop.
type PageFetcher interface {
	HTTPFetcher
	FetchPage(req *http.Request, ctx context.Context, maxBytes int64, accept func(*http.Response) error) (*http.Response, []byte, error)
}

// FetchPage fetches req like FetchWithRetry and reads up to maxBytes of a 2xx
// body inside the retry loop, so a connection dropped mid-body is retried.
// accept, if set, checks each 2xx response before its body is read; its error
// comes back at once with a nil response. The returned response's body is
// closed; a non-2xx response comes back as FetchWithRetry returns it.
func (f *Fetcher) FetchPage(req *http.Request, ctx context.Context, maxBytes int64, accept func(*http.Response) error) (*http.Response, []byte, error) {
	return f.do(req, ctx, func(resp *http.Response) ([]byte, error) {
		if accept != nil {
			if err := accept(resp); err != nil {
				return nil, fmt.Errorf("%w%w", err, noRetryError{})
			}
		}
		u := resp.Request.URL.String()
		body, err := io.ReadAll(io.LimitReader(resp.Body, maxBytes+1))
		if err != nil {
			return nil, fmt.Errorf("%w: reading body from '%s': %w", utils.ErrResponseBodyRead, u, err)
		}
		if int64(len(body)) > maxBytes {
			return nil, fmt.Errorf("%w: %w: '%s' (%d > %d bytes)%w", utils.ErrResponseBodyRead, utils.ErrPageTooLarge, u, len(body), maxBytes, noRetryError{})
		}
		return body, nil
	})
}

// do runs the retry loop; with read set it reads a 2xx body inside the loop.
func (f *Fetcher) do(req *http.Request, ctx context.Context, read func(*http.Response) ([]byte, error)) (*http.Response, []byte, error) { //nolint:gocyclo // retry logic with multiple error paths
	var lastErr error
	var currentResp *http.Response
	var pause time.Duration

	reqLog := f.log.With("url", req.URL.String())

	maxRetries := f.cfg.MaxRetries
	initialRetryDelay := f.cfg.InitialRetryDelay
	maxRetryDelay := f.cfg.MaxRetryDelay

	for attempt := 0; attempt <= maxRetries; attempt++ {

		select {
		case <-ctx.Done():
			reqLog.Warn(fmt.Sprintf("Context cancelled before attempt %d: %v", attempt, ctx.Err()))
			if lastErr != nil {
				return nil, nil, fmt.Errorf("context cancelled (%v) during retry backoff after error: %w", ctx.Err(), lastErr) //nolint:errorlint // ctx.Err() is diagnostic info, lastErr is the wrapped error
			}
			return nil, nil, fmt.Errorf("context cancelled before first attempt: %w", ctx.Err())
		default:
		}

		if attempt > 0 {
			backoff := float64(initialRetryDelay) * math.Pow(2, float64(attempt-1))
			delay := time.Duration(backoff)
			if delay <= 0 || delay > maxRetryDelay {
				delay = maxRetryDelay
			}

			finalDelay := max(withJitter(delay), pause)
			pause = 0

			reqLog.Warn("Retrying request...", "attempt", attempt, "max_retries", maxRetries, "delay", finalDelay)

			select {
			case <-time.After(finalDelay):
			case <-ctx.Done():
				reqLog.Warn(fmt.Sprintf("Context cancelled during retry sleep: %v", ctx.Err()))
				if lastErr != nil {
					return nil, nil, fmt.Errorf("context cancelled (%v) during retry delay after error: %w", ctx.Err(), lastErr) //nolint:errorlint // ctx.Err() is diagnostic info, lastErr is the wrapped error
				}
				return nil, nil, fmt.Errorf("context cancelled during retry delay: %w", ctx.Err())
			}
		}

		reqWithCtx := req.WithContext(ctx)
		currentResp, lastErr = f.client.Do(reqWithCtx)

		if lastErr != nil {
			// A request's own timeout is retried; only the caller giving up stops here.
			if ctx.Err() != nil {
				reqLog.Warn(fmt.Sprintf("Context cancelled/timed out during HTTP request execution: %v", lastErr))
				DrainAndClose(currentResp)
				return nil, nil, lastErr
			}

			// A blocked address (SSRF guard) can never succeed; fail fast instead
			// of burning the whole retry/backoff schedule on it.
			if errors.Is(lastErr, utils.ErrBlockedAddress) {
				reqLog.Warn(fmt.Sprintf("Address blocked by SSRF guard, not retrying: %v", lastErr))
				DrainAndClose(currentResp)
				return nil, nil, lastErr
			}

			// NXDOMAIN will not resolve on a retry either; temporary and
			// timeout DNS failures still fall through to the backoff schedule.
			var dnsErr *net.DNSError
			if errors.As(lastErr, &dnsErr) && dnsErr.IsNotFound && !dnsErr.IsTemporary && !dnsErr.IsTimeout {
				reqLog.Warn(fmt.Sprintf("Host does not resolve, not retrying: %v", lastErr))
				DrainAndClose(currentResp)
				return nil, nil, lastErr
			}

			reqLog.Error(fmt.Sprintf("Network error: %v", lastErr), "attempt", attempt)
			DrainAndClose(currentResp)
			continue
		}

		statusCode := currentResp.StatusCode
		resLog := reqLog.With("status_code", statusCode, "status", currentResp.Status, "attempt", attempt)

		switch {
		case statusCode >= 200 && statusCode < 300:
			resLog.Debug("Successfully fetched")
			if read == nil {
				return currentResp, nil, nil
			}
			body, readErr := read(currentResp)
			DrainAndClose(currentResp)
			switch {
			case readErr == nil:
				return currentResp, body, nil
			case ctx.Err() != nil, errors.Is(readErr, errNotRetryable):
				return nil, nil, readErr
			}
			resLog.Warn(fmt.Sprintf("Reading body failed, retrying: %v", readErr))
			lastErr = readErr
			continue

		case statusCode >= 500:
			if statusCode == http.StatusServiceUnavailable {
				pause = f.retryAfterPause(req, currentResp, maxRetryDelay)
			}
			resLog.Warn("Server error, retrying...", "retry_after", pause)
			lastErr = fmt.Errorf("%w: status %d %s", utils.ErrServerHTTPError, statusCode, currentResp.Status)
			DrainAndClose(currentResp)
			continue

		case statusCode == http.StatusTooManyRequests:
			pause = f.retryAfterPause(req, currentResp, maxRetryDelay)
			resLog.Warn("Received 429 Too Many Requests, retrying...", "retry_after", pause)
			lastErr = fmt.Errorf("%w: status %d %s", utils.ErrClientHTTPError, statusCode, currentResp.Status)
			DrainAndClose(currentResp)
			continue

		case statusCode >= 400 && statusCode < 500:
			// 4xx (except 429) are not retryable; caller must close body.
			// Logged at debug because every caller reports the returned error
			// with its own context, and robots.txt deliberately reports a 404
			// at info level.
			resLog.Debug("Client error (4xx), not retrying")
			return currentResp, nil, fmt.Errorf("%w: status %d %s", utils.ErrClientHTTPError, statusCode, currentResp.Status)

		default:
			// Non-2xx, non-retryable; caller must close body.
			resLog.Debug(fmt.Sprintf("Non-retryable/unexpected status: %d", statusCode))
			return currentResp, nil, fmt.Errorf("%w: status %d %s", utils.ErrOtherHTTPError, statusCode, currentResp.Status)
		}
	}

	reqLog.Error(fmt.Sprintf("All %d fetch retries failed. Last error: %v", maxRetries+1, lastErr))
	DrainAndClose(currentResp)

	if lastErr != nil {
		if ctx.Err() != nil {
			return nil, nil, lastErr
		}
		return nil, nil, fmt.Errorf("%w: %w", utils.ErrRetryFailed, lastErr)
	}

	return nil, nil, utils.ErrRetryFailed
}

// NonHTMLContentType returns "" for an HTML response, or else the content type
// to report, sniffing head when the server sent none.
func NonHTMLContentType(header string, head []byte) string {
	ct := header
	if ct == "" {
		ct = http.DetectContentType(head)
	}
	mediaType, _, err := mime.ParseMediaType(ct)
	if err == nil && (mediaType == "text/html" || mediaType == "application/xhtml+xml") {
		return ""
	}
	return ct
}

// maxDrainBytes caps how much of a discarded body is read so its connection
// can be reused; past it, closing the body drops the connection instead.
const maxDrainBytes = 64 << 10

// Drain reads and discards at most maxDrainBytes of r.
func Drain(r io.Reader) error {
	_, err := io.CopyN(io.Discard, r, maxDrainBytes)
	if errors.Is(err, io.EOF) {
		return nil
	}
	return err
}

// DrainAndClose drains and closes a response body. Safe to call with a nil response.
func DrainAndClose(resp *http.Response) {
	if resp != nil {
		_ = Drain(resp.Body)
		resp.Body.Close()
	}
}
