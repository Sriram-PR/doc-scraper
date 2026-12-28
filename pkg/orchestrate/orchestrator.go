package orchestrate

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"golang.org/x/sync/semaphore"
	"log/slog"

	"github.com/Sriram-PR/doc-scraper/v2/pkg/config"
	"github.com/Sriram-PR/doc-scraper/v2/pkg/crawler"
	"github.com/Sriram-PR/doc-scraper/v2/pkg/fetch"
	"github.com/Sriram-PR/doc-scraper/v2/pkg/sitelock"
	"github.com/Sriram-PR/doc-scraper/v2/pkg/storage/index"
)

// SiteResult contains the result of crawling a single site.
type SiteResult struct {
	SiteKey        string
	Success        bool
	Error          error
	Refused        bool // finished but kept back; Error is a *crawler.LossyCrawlError
	Busy           bool // another crawl holds the site's lock; Error is a *sitelock.BusyError
	Skipped        bool // no longer due once its lock was taken (SkipIf); not crawled
	Failures       crawler.Failures
	PagesSaved     int64
	PagesUnchanged int64
	PagesFailed    int64
	Duration       time.Duration
}

// Orchestrator manages parallel crawling of multiple sites.
type Orchestrator struct {
	appCfg          *config.AppConfig
	log             *slog.Logger
	siteKeys        []string
	resume          bool
	httpClient      fetch.PageFetcher
	rateLimiter     *fetch.RateLimiter
	globalSemaphore *semaphore.Weighted
	results         []SiteResult
	resultsMu       sync.Mutex
	ctx             context.Context
	cancel          context.CancelFunc
	idx             *index.Index
	allowShrink     bool
	onSiteDone      func(SiteResult)
	skipIf          func(string) bool
}

// WithIndex attaches a crawl-history index shared across every per-site
// crawler this orchestrator runs. nil is safe and disables history capture.
func (o *Orchestrator) WithIndex(idx *index.Index) *Orchestrator {
	o.idx = idx
	return o
}

// WithAllowShrink publishes crawls that would otherwise be kept back for losing pages.
func (o *Orchestrator) WithAllowShrink(allow bool) *Orchestrator {
	o.allowShrink = allow
	return o
}

// OnSiteDone registers fn to run once per site as its crawl ends, before Run
// returns and, when the site's lock was taken, before it is released. Calls
// for different sites may overlap.
func (o *Orchestrator) OnSiteDone(fn func(SiteResult)) *Orchestrator {
	o.onSiteDone = fn
	return o
}

// SkipIf registers fn to run once each site's lock is held; if it returns true
// the site is not crawled and its result is Skipped.
func (o *Orchestrator) SkipIf(fn func(siteKey string) bool) *Orchestrator {
	o.skipIf = fn
	return o
}

func (o *Orchestrator) notify(r SiteResult) {
	if o.onSiteDone != nil {
		o.onSiteDone(r)
	}
}

// NewOrchestrator creates a new orchestrator for parallel site crawling. The
// orchestrator's context derives from parent, so cancelling parent (e.g. the
// watch scheduler's context on shutdown) aborts every in-flight crawl.
func NewOrchestrator(parent context.Context, appCfg *config.AppConfig, siteKeys []string, resume bool, log *slog.Logger) *Orchestrator {
	ctx, cancel := context.WithCancel(parent)

	fetcher, rateLimiter := fetch.NewStack(appCfg, log)
	globalSemaphore := semaphore.NewWeighted(int64(appCfg.MaxRequests))

	return &Orchestrator{
		appCfg:          appCfg,
		log:             log,
		siteKeys:        siteKeys,
		resume:          resume,
		httpClient:      fetcher,
		rateLimiter:     rateLimiter,
		globalSemaphore: globalSemaphore,
		results:         make([]SiteResult, 0, len(siteKeys)),
		ctx:             ctx,
		cancel:          cancel,
	}
}

// Run starts parallel crawling of all sites and blocks until all finish.
func (o *Orchestrator) Run() []SiteResult {
	startTime := time.Now()
	o.log.Info(fmt.Sprintf("Starting parallel crawl of %d sites: %v", len(o.siteKeys), o.siteKeys))

	var wg sync.WaitGroup

	for _, siteKey := range o.siteKeys {
		wg.Add(1)
		go func(key string) {
			defer wg.Done()
			result := o.crawlSite(key)
			o.resultsMu.Lock()
			o.results = append(o.results, result)
			o.resultsMu.Unlock()
		}(siteKey)
	}

	wg.Wait()

	totalDuration := time.Since(startTime)
	o.logSummary(totalDuration)

	return o.results
}

func (o *Orchestrator) crawlSite(siteKey string) SiteResult {
	startTime := time.Now()
	result := SiteResult{
		SiteKey: siteKey,
	}

	siteCfg, exists := o.appCfg.Sites[siteKey]
	if !exists {
		result.Error = fmt.Errorf("site '%s' not found in configuration", siteKey)
		result.Success = false
		o.log.Error(fmt.Sprintf("Site '%s' not found in configuration", siteKey))
		o.notify(result)
		return result
	}

	lock, err := sitelock.TryLock(o.appCfg.StateDir, siteKey, o.log)
	if err != nil {
		result.Error = err
		if errors.Is(err, sitelock.ErrBusy) {
			result.Busy = true
			o.log.Warn(fmt.Sprintf("Skipping site '%s': %v", siteKey, err))
		} else {
			o.log.Error(fmt.Sprintf("Failed to lock site '%s': %v", siteKey, err))
		}
		result.Duration = time.Since(startTime)
		o.notify(result)
		return result
	}
	defer func() { _ = lock.Unlock() }()

	if o.skipIf != nil && o.skipIf(siteKey) {
		result.Skipped = true
		result.Duration = time.Since(startTime)
		o.log.Info(fmt.Sprintf("Skipping site '%s': it is no longer due", siteKey))
	} else {
		result = o.crawlLocked(siteKey, siteCfg, lock, startTime)
	}
	// Before the deferred Unlock, so a process that takes the lock next sees
	// what this run recorded.
	o.notify(result)
	return result
}

// crawlLocked crawls siteKey while the caller holds its lock. Its deferred
// closes run before the caller's OnSiteDone and Unlock.
func (o *Orchestrator) crawlLocked(siteKey string, siteCfg *config.SiteConfig, lock *sitelock.Lock, startTime time.Time) SiteResult {
	result := SiteResult{
		SiteKey: siteKey,
	}

	siteCtx, siteCancel := crawler.WithCrawlTimeout(o.ctx, o.appCfg.GlobalCrawlTimeout)
	defer siteCancel()

	stage, store, err := crawler.OpenStagedStore(siteCtx, o.appCfg, lock, o.resume, o.log)
	if err != nil {
		result.Error = fmt.Errorf("failed to create store for '%s': %w", siteKey, err)
		result.Success = false
		o.log.Error(fmt.Sprintf("Failed to create store for site '%s': %v", siteKey, err))
		return result
	}
	defer func() { _ = store.Close() }()
	go store.RunGC(siteCtx, 0)

	opts := &crawler.CrawlerOptions{
		SharedSemaphore: o.globalSemaphore,
		Index:           o.idx,
		Stage:           stage,
		AllowShrink:     o.allowShrink,
	}

	c, err := crawler.NewCrawlerWithOptions(
		o.appCfg,
		siteCfg,
		siteKey,
		o.log,
		store,
		o.httpClient,
		o.rateLimiter,
		siteCtx,
		siteCancel,
		o.resume,
		opts,
	)
	if err != nil {
		result.Error = fmt.Errorf("failed to create crawler for '%s': %w", siteKey, err)
		result.Success = false
		o.log.Error(fmt.Sprintf("Failed to create crawler for site '%s': %v", siteKey, err))
		return result
	}

	o.log.Info(fmt.Sprintf("Starting crawl for site '%s'", siteKey))
	if err := c.Run(o.resume); err != nil {
		result.Error = crawler.TimeoutError(err, o.appCfg.GlobalCrawlTimeout)
		result.Success = false
		var lossy *crawler.LossyCrawlError
		if errors.As(err, &lossy) {
			result.Refused = true
			o.log.Error(fmt.Sprintf("Crawl kept back for site '%s': %v. %s", siteKey, err, lossy.Hint("cli")))
		} else {
			o.log.Error(fmt.Sprintf("Crawl failed for site '%s': %v", siteKey, err))
		}
	} else {
		result.Success = true
		o.log.Info(fmt.Sprintf("Crawl completed for site '%s'", siteKey))
	}

	progress := c.GetProgress()
	result.PagesSaved = progress.PagesSaved
	result.PagesUnchanged = progress.PagesUnchanged
	result.PagesFailed = progress.PagesFailed
	result.Failures = progress.Failures
	result.Duration = time.Since(startTime)

	return result
}

func (o *Orchestrator) Cancel() {
	o.log.Info("Cancelling all crawls...")
	o.cancel()
}

func (o *Orchestrator) logSummary(totalDuration time.Duration) {
	o.log.Info("============================================")
	o.log.Info(fmt.Sprintf("Parallel crawl completed in %v", totalDuration))
	o.log.Info("Site Results:")

	var totalSaved, totalUnchanged, totalFailed int64
	successCount := 0
	failCount := 0

	for _, r := range o.results {
		status := "SUCCESS"
		if !r.Success {
			status = "FAILED"
			if r.Refused {
				status = "KEPT BACK"
			}
			if r.Busy {
				status = "BUSY"
			}
			if r.Skipped {
				status = "SKIPPED"
			}
			failCount++
		} else {
			successCount++
		}
		totalSaved += r.PagesSaved
		totalUnchanged += r.PagesUnchanged
		totalFailed += r.PagesFailed

		o.log.Info(fmt.Sprintf("  %s: %s - %d pages saved, %d unchanged, %d failed, in %v",
			r.SiteKey, status, r.PagesSaved, r.PagesUnchanged, r.PagesFailed, r.Duration))
		if r.Error != nil {
			o.log.Info(fmt.Sprintf("    Error: %v", r.Error))
		}
	}

	o.log.Info("--------------------------------------------")
	o.log.Info(fmt.Sprintf("Total: %d sites (%d success, %d failed), %d pages saved, %d unchanged, %d failed",
		len(o.results), successCount, failCount, totalSaved, totalUnchanged, totalFailed))
	o.log.Info("============================================")
}
