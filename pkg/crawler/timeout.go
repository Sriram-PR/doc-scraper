package crawler

import (
	"context"
	"errors"
	"fmt"
	"time"
)

// WithCrawlTimeout bounds one site's crawl by global_crawl_timeout; 0 means no limit.
func WithCrawlTimeout(parent context.Context, timeout time.Duration) (context.Context, context.CancelFunc) {
	if timeout > 0 {
		return context.WithTimeout(parent, timeout)
	}
	return context.WithCancel(parent)
}

// TimeoutError names the setting that stopped a crawl that ran out of time.
func TimeoutError(err error, timeout time.Duration) error {
	if timeout > 0 && errors.Is(err, context.DeadlineExceeded) {
		return fmt.Errorf("crawl timed out after %v (global_crawl_timeout): %w", timeout, err)
	}
	return err
}
