package fetch

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/Sriram-PR/doc-scraper/v2/pkg/config"
	"github.com/Sriram-PR/doc-scraper/v2/pkg/utils"
)

// testConfig returns an AppConfig with fast retry delays for testing
func testConfig(maxRetries int) *config.AppConfig {
	return &config.AppConfig{
		MaxRetries:        maxRetries,
		InitialRetryDelay: 10 * time.Millisecond,
		MaxRetryDelay:     50 * time.Millisecond,
	}
}

// testLogger returns a logger that discards output
func testLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

// testClient returns an http.Client suitable for testing
func testClient() *http.Client {
	return &http.Client{
		Timeout: 30 * time.Second, // Generous timeout for tests
		Transport: &http.Transport{
			MaxIdleConns:        100,
			MaxIdleConnsPerHost: 100,
			IdleConnTimeout:     90 * time.Second,
		},
	}
}

// mockServer creates an httptest.Server that returns status codes in sequence.
// Returns the server and an atomic counter tracking request attempts.
func mockServer(t *testing.T, statusCodes []int) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	attemptCount := &atomic.Int32{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		idx := int(attemptCount.Add(1)) - 1
		if idx >= len(statusCodes) {
			idx = len(statusCodes) - 1 // repeat last status
		}
		w.WriteHeader(statusCodes[idx])
	}))
	t.Cleanup(server.Close)
	return server, attemptCount
}

func TestFetchWithRetry_Success(t *testing.T) {
	tests := []struct {
		name       string
		statusCode int
	}{
		{"200 OK", http.StatusOK},
		{"201 Created", http.StatusCreated},
		{"204 No Content", http.StatusNoContent},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server, attempts := mockServer(t, []int{tt.statusCode})

			fetcher := NewFetcher(testClient(), testConfig(3), testLogger())
			req, _ := http.NewRequest(http.MethodGet, server.URL, nil)

			resp, err := fetcher.FetchWithRetry(req, context.Background())

			require.NoError(t, err)
			require.NotNil(t, resp)
			defer resp.Body.Close()

			assert.Equal(t, tt.statusCode, resp.StatusCode)
			assert.Equal(t, int32(1), attempts.Load())
		})
	}
}

func TestFetchWithRetry_ServerError_RetrySuccess(t *testing.T) {
	// 500 → 500 → 200 (succeeds on 3rd attempt)
	server, attempts := mockServer(t, []int{500, 500, 200})

	fetcher := NewFetcher(testClient(), testConfig(3), testLogger())
	req, _ := http.NewRequest(http.MethodGet, server.URL, nil)

	resp, err := fetcher.FetchWithRetry(req, context.Background())

	require.NoError(t, err)
	require.NotNil(t, resp)
	defer resp.Body.Close()

	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Equal(t, int32(3), attempts.Load())
}

func TestFetchWithRetry_ServerError_AllRetriesFail(t *testing.T) {
	// 500 × 4 (initial + 3 retries = 4 attempts)
	server, attempts := mockServer(t, []int{500, 500, 500, 500})

	fetcher := NewFetcher(testClient(), testConfig(3), testLogger())
	req, _ := http.NewRequest(http.MethodGet, server.URL, nil)

	resp, err := fetcher.FetchWithRetry(req, context.Background())

	require.Error(t, err)
	if resp != nil {
		resp.Body.Close()
	}
	assert.Nil(t, resp)
	require.ErrorIs(t, err, utils.ErrRetryFailed)
	require.ErrorIs(t, err, utils.ErrServerHTTPError)
	assert.Equal(t, int32(4), attempts.Load())
}

func TestFetchWithRetry_RateLimit_RetrySuccess(t *testing.T) {
	// 429 → 200 (succeeds on 2nd attempt)
	server, attempts := mockServer(t, []int{429, 200})

	fetcher := NewFetcher(testClient(), testConfig(3), testLogger())
	req, _ := http.NewRequest(http.MethodGet, server.URL, nil)

	resp, err := fetcher.FetchWithRetry(req, context.Background())

	require.NoError(t, err)
	require.NotNil(t, resp)
	defer resp.Body.Close()

	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Equal(t, int32(2), attempts.Load())
}

func TestFetchWithRetry_RateLimit_AllRetriesFail(t *testing.T) {
	// 429 × 4 (all retries exhausted)
	server, attempts := mockServer(t, []int{429, 429, 429, 429})

	fetcher := NewFetcher(testClient(), testConfig(3), testLogger())
	req, _ := http.NewRequest(http.MethodGet, server.URL, nil)

	resp, err := fetcher.FetchWithRetry(req, context.Background())

	require.Error(t, err)
	if resp != nil {
		resp.Body.Close()
	}
	assert.Nil(t, resp)
	require.ErrorIs(t, err, utils.ErrRetryFailed)
	assert.Equal(t, int32(4), attempts.Load())
}

func TestFetchWithRetry_ClientError_NoRetry(t *testing.T) {
	tests := []struct {
		name       string
		statusCode int
	}{
		{"404 Not Found", http.StatusNotFound},
		{"403 Forbidden", http.StatusForbidden},
		{"401 Unauthorized", http.StatusUnauthorized},
		{"400 Bad Request", http.StatusBadRequest},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server, attempts := mockServer(t, []int{tt.statusCode})

			fetcher := NewFetcher(testClient(), testConfig(3), testLogger())
			req, _ := http.NewRequest(http.MethodGet, server.URL, nil)

			resp, err := fetcher.FetchWithRetry(req, context.Background())

			// 4xx errors return both response AND error (caller may need response)
			require.ErrorIs(t, err, utils.ErrClientHTTPError)
			require.NotNil(t, resp)
			defer resp.Body.Close()

			assert.Equal(t, tt.statusCode, resp.StatusCode)
			// No retry for 4xx (except 429)
			assert.Equal(t, int32(1), attempts.Load())
		})
	}
}

func TestFetchWithRetry_OtherStatus(t *testing.T) {
	// Test 3xx and other non-2xx statuses (assuming redirects are disabled)
	server, attempts := mockServer(t, []int{301})

	fetcher := NewFetcher(testClient(), testConfig(3), testLogger())
	req, _ := http.NewRequest(http.MethodGet, server.URL, nil)

	resp, err := fetcher.FetchWithRetry(req, context.Background())

	require.ErrorIs(t, err, utils.ErrOtherHTTPError)
	require.NotNil(t, resp)
	defer resp.Body.Close()

	assert.Equal(t, int32(1), attempts.Load())
}

func TestFetchWithRetry_ContextCancelled_BeforeAttempt(t *testing.T) {
	server, attempts := mockServer(t, []int{200})

	fetcher := NewFetcher(testClient(), testConfig(3), testLogger())
	req, _ := http.NewRequest(http.MethodGet, server.URL, nil)

	// Cancel context before calling FetchWithRetry
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	resp, err := fetcher.FetchWithRetry(req, ctx)

	require.ErrorIs(t, err, context.Canceled)
	if resp != nil {
		resp.Body.Close()
	}
	assert.Nil(t, resp)
	assert.Equal(t, int32(0), attempts.Load())
}

func TestFetchWithRetry_ContextTimeout_DuringBackoff(t *testing.T) {
	// First request returns 500, triggering retry with long backoff
	// Context times out during the backoff wait
	attemptCount := &atomic.Int32{}

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attemptCount.Add(1)
		w.WriteHeader(http.StatusInternalServerError) // Always return 500
	}))
	t.Cleanup(server.Close)

	cfg := testConfig(3)
	cfg.InitialRetryDelay = 10 * time.Second // Very long backoff
	cfg.MaxRetryDelay = 10 * time.Second

	fetcher := NewFetcher(testClient(), cfg, testLogger())
	req, _ := http.NewRequest(http.MethodGet, server.URL, nil)

	// Context times out after 200ms (during first backoff)
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()

	resp, err := fetcher.FetchWithRetry(req, ctx)

	require.Error(t, err)
	if resp != nil {
		resp.Body.Close()
	}
	assert.Nil(t, resp)
	// Should have made exactly 1 attempt before timeout during backoff
	assert.Equal(t, int32(1), attemptCount.Load())
}

func TestFetchWithRetry_ContextTimeout_DuringRequest(t *testing.T) {
	// Server delays response longer than context timeout
	slowServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(500 * time.Millisecond)
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(slowServer.Close)

	fetcher := NewFetcher(testClient(), testConfig(3), testLogger())
	req, _ := http.NewRequest(http.MethodGet, slowServer.URL, nil)

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()

	resp, err := fetcher.FetchWithRetry(req, ctx)

	require.Error(t, err)
	if resp != nil {
		resp.Body.Close()
	}
	assert.Nil(t, resp)
	// Context timeout should be detected
	require.ErrorIs(t, err, context.DeadlineExceeded)
}

func TestFetchWithRetry_NetworkError_RetrySuccess(t *testing.T) {
	attemptCount := &atomic.Int32{}

	// Handler that fails first request, succeeds on second
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempt := attemptCount.Add(1)
		if attempt == 1 {
			// Close connection to simulate network error
			hj, ok := w.(http.Hijacker)
			if !assert.True(t, ok, "server doesn't support hijacking") {
				return
			}
			conn, _, _ := hj.Hijack()
			conn.Close()
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(server.Close)

	fetcher := NewFetcher(testClient(), testConfig(3), testLogger())
	req, _ := http.NewRequest(http.MethodGet, server.URL, nil)

	resp, err := fetcher.FetchWithRetry(req, context.Background())

	require.NoError(t, err)
	require.NotNil(t, resp)
	defer resp.Body.Close()

	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Equal(t, int32(2), attemptCount.Load())
}

func TestFetchWithRetry_MixedErrors(t *testing.T) {
	// 500 → 429 → 500 → 200 (mixed retryable errors, then success)
	server, attempts := mockServer(t, []int{500, 429, 500, 200})

	fetcher := NewFetcher(testClient(), testConfig(3), testLogger())
	req, _ := http.NewRequest(http.MethodGet, server.URL, nil)

	resp, err := fetcher.FetchWithRetry(req, context.Background())

	require.NoError(t, err)
	require.NotNil(t, resp)
	defer resp.Body.Close()

	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Equal(t, int32(4), attempts.Load())
}

func TestFetchWithRetry_ZeroRetries(t *testing.T) {
	// With maxRetries=0, only initial attempt should be made
	server, attempts := mockServer(t, []int{500})

	fetcher := NewFetcher(testClient(), testConfig(0), testLogger())
	req, _ := http.NewRequest(http.MethodGet, server.URL, nil)

	resp, err := fetcher.FetchWithRetry(req, context.Background())

	require.Error(t, err)
	if resp != nil {
		resp.Body.Close()
	}
	require.ErrorIs(t, err, utils.ErrRetryFailed)
	assert.Equal(t, int32(1), attempts.Load())
}

type errTransport struct {
	calls atomic.Int32
	err   error
}

func (e *errTransport) RoundTrip(*http.Request) (*http.Response, error) {
	e.calls.Add(1)
	return nil, e.err
}

func TestFetchWithRetry_DNSNotFound_FailsFast(t *testing.T) {
	tr := &errTransport{err: &net.DNSError{Err: "no such host", Name: "nope.invalid", IsNotFound: true}}
	fetcher := NewFetcher(&http.Client{Transport: tr}, testConfig(3), testLogger())
	req, _ := http.NewRequest(http.MethodGet, "http://nope.invalid/", nil)

	resp, err := fetcher.FetchWithRetry(req, context.Background())
	if resp != nil {
		resp.Body.Close()
	}
	var dnsErr *net.DNSError
	require.ErrorAs(t, err, &dnsErr)
	assert.True(t, dnsErr.IsNotFound)
	assert.Equal(t, int32(1), tr.calls.Load())
}

func TestFetchWithRetry_DNSTemporary_Retries(t *testing.T) {
	tr := &errTransport{err: &net.DNSError{Err: "server misbehaving", Name: "flaky.test", IsTemporary: true}}
	fetcher := NewFetcher(&http.Client{Transport: tr}, testConfig(2), testLogger())
	req, _ := http.NewRequest(http.MethodGet, "http://flaky.test/", nil)

	resp, err := fetcher.FetchWithRetry(req, context.Background())
	if resp != nil {
		resp.Body.Close()
	}
	require.ErrorIs(t, err, utils.ErrRetryFailed)
	assert.Equal(t, int32(3), tr.calls.Load())
}

// bigBody stands in for a response body that never ends; it counts what is read.
type bigBody struct {
	left, read int64
	closed     bool
}

func (b *bigBody) Read(p []byte) (int, error) {
	if b.closed {
		return 0, errors.New("read on closed response body")
	}
	if b.left <= 0 {
		return 0, io.EOF
	}
	n := min(int64(len(p)), b.left)
	b.left -= n
	b.read += n
	return int(n), nil
}

func (b *bigBody) Close() error { b.closed = true; return nil }

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestFetchWithRetry_DiscardsAtMostALittleOfAnErrorBody(t *testing.T) {
	var bodies []*bigBody
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		b := &bigBody{left: 8 << 20}
		bodies = append(bodies, b)
		return &http.Response{StatusCode: http.StatusInternalServerError, Status: "500", Header: http.Header{}, Body: b, Request: r}, nil
	})}
	fetcher := NewFetcher(client, testConfig(2), testLogger())
	req, _ := http.NewRequest(http.MethodGet, "http://example.test/", nil)

	resp, err := fetcher.FetchWithRetry(req, context.Background())

	require.ErrorIs(t, err, utils.ErrServerHTTPError)
	assert.Nil(t, resp)
	require.Len(t, bodies, 3)
	for i, b := range bodies {
		assert.LessOrEqual(t, b.read, int64(64<<10), "attempt %d read %d bytes of a body it discards", i, b.read)
		assert.True(t, b.closed, "attempt %d body not closed", i)
	}
}

func TestFetchWithRetry_RetriesARequestTimeout(t *testing.T) {
	var attempts atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if attempts.Add(1) == 1 {
			select {
			case <-time.After(2 * time.Second):
			case <-r.Context().Done():
			}
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(server.Close)

	fetcher := NewFetcher(&http.Client{Timeout: 200 * time.Millisecond}, testConfig(2), testLogger())
	req, _ := http.NewRequest(http.MethodGet, server.URL, nil)
	resp, err := fetcher.FetchWithRetry(req, context.Background())
	require.NoError(t, err)
	resp.Body.Close()
	assert.Equal(t, int32(2), attempts.Load())
}

func TestFetchWithRetry_TimeoutsThatNeverEndFailAsRetryFailed(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-r.Context().Done()
	}))
	t.Cleanup(server.Close)

	fetcher := NewFetcher(&http.Client{Timeout: 100 * time.Millisecond}, testConfig(1), testLogger())
	req, _ := http.NewRequest(http.MethodGet, server.URL, nil)
	_, err := fetcher.FetchWithRetry(req, context.Background())
	require.ErrorIs(t, err, utils.ErrRetryFailed)
	require.ErrorIs(t, err, context.DeadlineExceeded)
}

func TestFetchWithRetry_CallerDeadlineStopsAtOnce(t *testing.T) {
	var attempts atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts.Add(1)
		<-r.Context().Done()
	}))
	t.Cleanup(server.Close)

	fetcher := NewFetcher(testClient(), testConfig(3), testLogger())
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	req, _ := http.NewRequest(http.MethodGet, server.URL, nil)
	_, err := fetcher.FetchWithRetry(req, ctx)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.NotErrorIs(t, err, utils.ErrRetryFailed)
	assert.Equal(t, int32(1), attempts.Load())
}

func TestRetryAfter(t *testing.T) {
	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		value string
		want  time.Duration
	}{
		{"", 0},
		{"8", 8 * time.Second},
		{" 2 ", 2 * time.Second},
		{"0", 0},
		{"-5", 0},
		{"soon", 0},
		{now.Add(90 * time.Second).Format(http.TimeFormat), 90 * time.Second},
		{now.Add(-time.Minute).Format(http.TimeFormat), 0},
	} {
		h := http.Header{}
		if tc.value != "" {
			h.Set("Retry-After", tc.value)
		}
		assert.Equal(t, tc.want, retryAfter(h, now), "Retry-After %q", tc.value)
	}
}

func retryAfterServer(t *testing.T, status int, value string) (*httptest.Server, *atomic.Int32, chan struct{}) {
	t.Helper()
	var attempts atomic.Int32
	limited := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if attempts.Add(1) == 1 {
			w.Header().Set("Retry-After", value)
			w.WriteHeader(status)
			close(limited)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(server.Close)
	return server, &attempts, limited
}

func retryAfterConfig(maxDelay time.Duration) *config.AppConfig {
	return &config.AppConfig{MaxRetries: 2, InitialRetryDelay: 10 * time.Millisecond, MaxRetryDelay: maxDelay}
}

func TestFetchWithRetry_WaitsForRetryAfter(t *testing.T) {
	for _, status := range []int{http.StatusTooManyRequests, http.StatusServiceUnavailable} {
		t.Run(strconv.Itoa(status), func(t *testing.T) {
			server, attempts, _ := retryAfterServer(t, status, "1")
			fetcher := NewFetcher(testClient(), retryAfterConfig(5*time.Second), testLogger())
			req, _ := http.NewRequest(http.MethodGet, server.URL, nil)
			start := time.Now()
			resp, err := fetcher.FetchWithRetry(req, context.Background())
			require.NoError(t, err)
			resp.Body.Close()
			assert.GreaterOrEqual(t, time.Since(start), 950*time.Millisecond)
			assert.Equal(t, int32(2), attempts.Load())
		})
	}
}

func TestFetchWithRetry_RetryAfterIsCappedAtMaxRetryDelay(t *testing.T) {
	server, _, _ := retryAfterServer(t, http.StatusTooManyRequests, "100")
	fetcher := NewFetcher(testClient(), retryAfterConfig(300*time.Millisecond), testLogger())
	req, _ := http.NewRequest(http.MethodGet, server.URL, nil)
	start := time.Now()
	resp, err := fetcher.FetchWithRetry(req, context.Background())
	require.NoError(t, err)
	resp.Body.Close()
	elapsed := time.Since(start)
	assert.GreaterOrEqual(t, elapsed, 250*time.Millisecond)
	assert.Less(t, elapsed, 2*time.Second)
}

func TestFetchWithRetry_RetryAfterPausesTheHost(t *testing.T) {
	server, _, limited := retryAfterServer(t, http.StatusTooManyRequests, "1")
	rl := NewRateLimiter(0, testLogger())
	fetcher := NewFetcher(testClient(), retryAfterConfig(5*time.Second), testLogger()).WithRateLimiter(rl)
	req, _ := http.NewRequest(http.MethodGet, server.URL, nil)

	done := make(chan error, 1)
	go func() {
		resp, err := fetcher.FetchWithRetry(req, context.Background())
		if resp != nil {
			resp.Body.Close()
		}
		done <- err
	}()
	<-limited
	time.Sleep(50 * time.Millisecond)
	start := time.Now()
	rl.ApplyDelay(context.Background(), req.URL.Hostname(), 0)
	assert.GreaterOrEqual(t, time.Since(start), 800*time.Millisecond, "another worker waits out the host's Retry-After")
	require.NoError(t, <-done)
}

// resetOnceServer drops the connection halfway through the body on the first request.
func resetOnceServer(t *testing.T, body string) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var attempts atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if attempts.Add(1) == 1 {
			conn, buf, err := w.(http.Hijacker).Hijack()
			if err != nil {
				t.Errorf("hijack: %v", err)
				return
			}
			fmt.Fprintf(buf, "HTTP/1.1 200 OK\r\nContent-Type: text/html\r\nContent-Length: %d\r\n\r\n%s", len(body), body[:len(body)/2])
			_ = buf.Flush()
			_ = conn.Close()
			return
		}
		w.Header().Set("Content-Type", "text/html")
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(server.Close)
	return server, &attempts
}

func TestFetchPage_RetriesABodyCutShort(t *testing.T) {
	const body = "<html><body><p>the whole page, every byte of it</p></body></html>"
	server, attempts := resetOnceServer(t, body)
	fetcher := NewFetcher(testClient(), testConfig(2), testLogger())
	req, _ := http.NewRequest(http.MethodGet, server.URL, nil)

	resp, got, err := fetcher.FetchPage(req, context.Background(), 1<<20, nil)
	require.NoError(t, err)
	assert.Equal(t, body, string(got))
	assert.Equal(t, "text/html", resp.Header.Get("Content-Type"))
	assert.Equal(t, int32(2), attempts.Load())
}

func TestFetchPage_OversizedBodyIsNotRetried(t *testing.T) {
	var attempts atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts.Add(1)
		_, _ = io.WriteString(w, strings.Repeat("x", 100))
	}))
	t.Cleanup(server.Close)
	fetcher := NewFetcher(testClient(), testConfig(2), testLogger())
	req, _ := http.NewRequest(http.MethodGet, server.URL, nil)

	_, _, err := fetcher.FetchPage(req, context.Background(), 10, nil)
	require.ErrorIs(t, err, utils.ErrPageTooLarge)
	require.ErrorIs(t, err, utils.ErrResponseBodyRead)
	assert.Contains(t, err.Error(), "(11 > 10 bytes)", "reports what it read, as the crawler did")
	assert.Equal(t, int32(1), attempts.Load())
}

func TestFetchPage_RejectedResponseIsNotReadOrRetried(t *testing.T) {
	var attempts atomic.Int32
	var served atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts.Add(1)
		w.Header().Set("Content-Type", "application/pdf")
		n, _ := io.WriteString(w, strings.Repeat("x", 4<<20))
		served.Add(int64(n))
	}))
	t.Cleanup(server.Close)
	fetcher := NewFetcher(testClient(), testConfig(2), testLogger())
	req, _ := http.NewRequest(http.MethodGet, server.URL, nil)
	refused := errors.New("not html")

	resp, body, err := fetcher.FetchPage(req, context.Background(), 8<<20, func(r *http.Response) error {
		if r.Header.Get("Content-Type") == "application/pdf" {
			return refused
		}
		return nil
	})
	require.ErrorIs(t, err, refused)
	assert.Equal(t, "not html", err.Error())
	assert.Nil(t, resp)
	assert.Nil(t, body)
	assert.Equal(t, int32(1), attempts.Load())
}

func TestFetchPage_NotFoundComesBackWithItsStatus(t *testing.T) {
	server, _ := mockServer(t, []int{http.StatusNotFound})
	fetcher := NewFetcher(testClient(), testConfig(2), testLogger())
	req, _ := http.NewRequest(http.MethodGet, server.URL, nil)

	resp, body, err := fetcher.FetchPage(req, context.Background(), 1<<20, nil)
	require.ErrorIs(t, err, utils.ErrClientHTTPError)
	require.NotNil(t, resp)
	assert.Equal(t, http.StatusNotFound, resp.StatusCode)
	assert.Nil(t, body)
}
