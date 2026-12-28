package watch

import (
	"bytes"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/Sriram-PR/doc-scraper/v2/pkg/config"
	"github.com/Sriram-PR/doc-scraper/v2/pkg/orchestrate"
	"github.com/Sriram-PR/doc-scraper/v2/pkg/sitelock"
)

func mustHostname(srvURL string) string {
	u, _ := url.Parse(srvURL)
	return u.Hostname()
}

func discardLog() *slog.Logger {
	return slog.New(slog.NewTextHandler(bytes.NewBuffer(nil), nil))
}

func schedulerConfig(t *testing.T, srvURL string) *config.AppConfig {
	t.Helper()
	tmp := t.TempDir()
	cfg := &config.AppConfig{
		StateDir:      filepath.Join(tmp, "state"),
		OutputBaseDir: filepath.Join(tmp, "out"),
		Sites: map[string]*config.SiteConfig{
			"fixture": {
				StartURLs:       []string{srvURL + "/"},
				AllowedDomain:   mustHostname(srvURL),
				ContentSelector: "main",
				MaxDepth:        1,
			},
		},
		HTTPClientSettings: config.HTTPClientConfig{AllowPrivateNetworks: true},
		EnableIncremental:  true,
	}
	_, err := cfg.Validate()
	require.NoError(t, err)
	return cfg
}

func TestCalculateTickInterval(t *testing.T) {
	for interval, want := range map[time.Duration]time.Duration{
		30 * time.Minute:  3 * time.Minute,
		5 * time.Minute:   time.Minute,
		24 * time.Hour:    10 * time.Minute,
		100 * time.Minute: 10 * time.Minute,
	} {
		s := &Scheduler{interval: interval}
		assert.Equal(t, want, s.calculateTickInterval(), interval.String())
	}
}

func TestGetDueSites(t *testing.T) {
	cfg := &config.AppConfig{StateDir: t.TempDir()}
	s := NewScheduler(cfg, []string{"fresh", "recent", "stale"}, time.Hour, discardLog())

	require.NoError(t, s.stateManager.Record("recent", true, PageCounts{Saved: 5}, ""))
	require.NoError(t, s.stateManager.Record("stale", true, PageCounts{Saved: 5}, ""))
	backdate(t, s.stateManager, "stale", 2*time.Hour)

	due := s.getDueSites()
	assert.ElementsMatch(t, []string{"fresh", "stale"}, due, "never-run and overdue sites are due; recent is not")
}

func TestSchedulerRunAndStop(t *testing.T) {
	cfg := &config.AppConfig{StateDir: t.TempDir()}
	s := NewScheduler(cfg, []string{"quiet"}, time.Hour, discardLog()).WithIndex(nil)
	require.NoError(t, s.stateManager.Record("quiet", true, PageCounts{Saved: 1}, ""))

	done := make(chan error, 1)
	go func() { done <- s.Run() }()
	time.Sleep(100 * time.Millisecond)
	s.Stop()

	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("scheduler did not stop")
	}
}

func TestRunDueSites_CrawlsAndPersistsState(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `<html><head><title>W</title></head><body><main><h1>Watched</h1><p>Content for the watch scheduler crawl test.</p></main></body></html>`)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	cfg := schedulerConfig(t, srv.URL)
	s := NewScheduler(cfg, []string{"fixture"}, time.Hour, discardLog())
	require.NoError(t, s.stateManager.Load())

	s.runDueSites()
	s.wg.Wait()

	state, ok := s.stateManager.GetSiteState("fixture")
	require.True(t, ok, "site state recorded after scheduled crawl")
	assert.True(t, state.LastRunSuccess)
	assert.Positive(t, state.PagesSaved)

	_, err := os.Stat(filepath.Join(cfg.StateDir, siteStateDirName, "fixture.json"))
	require.NoError(t, err, "watch state persisted to disk")

	assert.Empty(t, s.getDueSites(), "freshly crawled site is no longer due")
}

func TestRunDueSites_DeadSiteRecordedAsFailure(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	t.Cleanup(srv.Close)

	s := NewScheduler(schedulerConfig(t, srv.URL), []string{"fixture"}, time.Hour, discardLog())
	require.NoError(t, s.stateManager.Load())

	s.runDueSites()
	s.wg.Wait()

	state, ok := s.stateManager.GetSiteState("fixture")
	require.True(t, ok)
	assert.False(t, state.LastRunSuccess, "nothing could be fetched")
	assert.Contains(t, state.ErrorMessage, "zero successful pages")
	assert.Contains(t, state.ErrorMessage, "crawl kept back")
	assert.Zero(t, state.PagesSaved)
	assert.EqualValues(t, 1, state.PagesFailed)
}

// TestRunDueSites_ShutdownIsNotRecorded: a crawl cut short by watch stopping
// is not a site failure. Recording it would schedule the next run a full
// interval out and leave a first crawl's partial corpus in place until then.
func TestRunDueSites_ShutdownIsNotRecorded(t *testing.T) {
	started := make(chan struct{}, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" {
			http.NotFound(w, r)
			return
		}
		select {
		case started <- struct{}{}:
		default:
		}
		<-r.Context().Done()
	}))
	t.Cleanup(srv.Close)

	quick := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `<html><head><title>Q</title></head><body><main><p>Quick page.</p></main></body></html>`)
	}))
	t.Cleanup(quick.Close)

	cfg := schedulerConfig(t, srv.URL)
	cfg.Sites["quick"] = &config.SiteConfig{
		StartURLs:       []string{quick.URL + "/"},
		AllowedDomain:   mustHostname(quick.URL),
		ContentSelector: "main",
		MaxDepth:        1,
	}
	s := NewScheduler(cfg, []string{"fixture", "quick"}, time.Hour, discardLog())
	require.NoError(t, s.stateManager.Load())

	s.runDueSites()
	select {
	case <-started:
	case <-time.After(10 * time.Second):
		t.Fatal("crawl never fetched the start page")
	}
	// Let the quick site finish before stopping, so only fixture is interrupted.
	require.Eventually(t, func() bool {
		b, err := os.ReadFile(filepath.Join(cfg.OutputBaseDir, "quick", "pages.jsonl"))
		return err == nil && strings.Contains(string(b), `"crawl_meta"`)
	}, 10*time.Second, 10*time.Millisecond)
	s.Stop()
	s.wg.Wait()

	_, ok := s.stateManager.GetSiteState("fixture")
	assert.False(t, ok, "an interrupted run leaves no state, so the next start runs the site at once")
	quickState, ok := s.stateManager.GetSiteState("quick")
	require.True(t, ok, "a site that finished before the shutdown is still recorded")
	assert.True(t, quickState.LastRunSuccess)
	assert.Equal(t, []string{"fixture"}, s.getDueSites())
}

func TestRunDueSites_RecordsUnchangedPages(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `<html><head><title>W</title></head><body><main><h1>Watched</h1><p>Content for the watch scheduler crawl test.</p></main></body></html>`)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	cfg := schedulerConfig(t, srv.URL)
	cfg.EnableIncremental = true
	s := NewScheduler(cfg, []string{"fixture"}, time.Hour, discardLog())
	require.NoError(t, s.stateManager.Load())

	s.runDueSites()
	s.wg.Wait()
	s.interval = 0 // due again immediately
	s.runDueSites()
	s.wg.Wait()

	state, ok := s.stateManager.GetSiteState("fixture")
	require.True(t, ok)
	assert.EqualValues(t, 0, state.PagesSaved, "second run changed nothing")
	assert.EqualValues(t, 1, state.PagesUnchanged, "second run re-checked the page")
}

func TestLogScheduleAndNextRun(t *testing.T) {
	var buf bytes.Buffer
	log := slog.New(slog.NewTextHandler(&buf, nil))
	cfg := &config.AppConfig{StateDir: t.TempDir()}
	s := NewScheduler(cfg, []string{"seen", "unseen"}, time.Hour, log)
	require.NoError(t, s.stateManager.Record("seen", false, PageCounts{Saved: 3}, "boom"))

	s.logSchedule()
	out := buf.String()
	assert.Contains(t, out, "seen")
	assert.Contains(t, out, "failed")
	assert.Contains(t, out, "will run immediately")

	buf.Reset()
	s.logNextRun()
	assert.Contains(t, buf.String(), "Next crawl:")
}

func TestGetDueSites_SkipsInFlightSites(t *testing.T) {
	cfg := &config.AppConfig{StateDir: t.TempDir()}
	s := NewScheduler(cfg, []string{"a", "b"}, time.Hour, discardLog())
	s.setInFlight([]string{"a"}, true)
	assert.Equal(t, []string{"b"}, s.getDueSites())
	s.setInFlight([]string{"a"}, false)
	assert.ElementsMatch(t, []string{"a", "b"}, s.getDueSites())
}

func TestRunDueSites_SavesEachSiteWhenItFinishes(t *testing.T) {
	release := make(chan struct{})
	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-release:
		case <-r.Context().Done():
		}
		fmt.Fprint(w, `<html><head><title>S</title></head><body><main><p>Slow page.</p></main></body></html>`)
	}))
	t.Cleanup(slow.Close)
	quick := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `<html><head><title>Q</title></head><body><main><p>Quick page.</p></main></body></html>`)
	}))
	t.Cleanup(quick.Close)

	cfg := schedulerConfig(t, slow.URL)
	cfg.Sites["quick"] = &config.SiteConfig{
		StartURLs:       []string{quick.URL + "/"},
		AllowedDomain:   mustHostname(quick.URL),
		ContentSelector: "main",
		MaxDepth:        1,
	}
	s := NewScheduler(cfg, []string{"fixture", "quick"}, time.Hour, discardLog())
	require.NoError(t, s.stateManager.Load())

	s.runDueSites()
	require.Eventually(t, func() bool {
		_, err := os.Stat(filepath.Join(cfg.StateDir, siteStateDirName, "quick.json"))
		return err == nil
	}, 10*time.Second, 10*time.Millisecond, "quick's state is saved while fixture still runs")
	assert.Empty(t, s.getDueSites(), "fixture is in flight and quick was just recorded")

	close(release)
	s.wg.Wait()
	st, ok := s.stateManager.GetSiteState("fixture")
	require.True(t, ok)
	assert.True(t, st.LastRunSuccess)
}

func TestRunDueSites_BusySiteLeavesStateUntouched(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `<html><head><title>B</title></head><body><main><p>Busy page.</p></main></body></html>`)
	}))
	t.Cleanup(srv.Close)
	cfg := schedulerConfig(t, srv.URL)
	held, err := sitelock.TryLock(cfg.StateDir, "fixture", nil)
	require.NoError(t, err)
	defer func() { _ = held.Unlock() }()

	s := NewScheduler(cfg, []string{"fixture"}, time.Hour, discardLog())
	require.NoError(t, s.stateManager.Load())
	s.runDueSites()
	s.wg.Wait()

	_, ok := s.stateManager.GetSiteState("fixture")
	assert.False(t, ok, "a busy site records no run, so it is not delayed")
	assert.Equal(t, []string{"fixture"}, s.getDueSites(), "and it is due again on the next tick")
}

func TestLogNextRun_SkipsInFlightSites(t *testing.T) {
	var buf bytes.Buffer
	log := slog.New(slog.NewTextHandler(&buf, nil))
	cfg := &config.AppConfig{StateDir: t.TempDir()}
	s := NewScheduler(cfg, []string{"busy", "idle"}, time.Hour, log)
	require.NoError(t, s.stateManager.Record("idle", true, PageCounts{Saved: 1}, ""))
	s.setInFlight([]string{"busy"}, true)

	s.logNextRun()
	out := buf.String()
	assert.Contains(t, out, "Next crawl: idle in ")
	assert.NotContains(t, out, "Next crawl: busy")

	buf.Reset()
	s.setInFlight([]string{"idle"}, true)
	s.logNextRun()
	assert.Contains(t, buf.String(), "Waiting for running crawls: [busy idle]")
	assert.NotContains(t, buf.String(), "Next crawl:")
}

func TestSiteDone_ReportsTheFinishedSiteAsNext(t *testing.T) {
	var buf bytes.Buffer
	log := slog.New(slog.NewTextHandler(&buf, nil))
	cfg := &config.AppConfig{StateDir: t.TempDir()}
	s := NewScheduler(cfg, []string{"a"}, time.Hour, log)
	s.setInFlight([]string{"a"}, true)

	s.siteDone(orchestrate.SiteResult{SiteKey: "a", Success: true})
	assert.Contains(t, buf.String(), "Next crawl: a in ")
	assert.Equal(t, []string(nil), s.getDueSites())
}

func TestNotDue_SeesARunRecordedByAnotherProcess(t *testing.T) {
	cfg := &config.AppConfig{StateDir: t.TempDir()}
	s := NewScheduler(cfg, []string{"x"}, time.Hour, discardLog())
	assert.False(t, s.notDue("x"))

	other := NewStateManager(cfg.StateDir, discardLog())
	require.NoError(t, other.Record("x", true, PageCounts{Saved: 1}, ""))
	assert.True(t, s.notDue("x"))
}

func TestSiteDone_SkippedSiteLeavesStateUntouched(t *testing.T) {
	var buf bytes.Buffer
	cfg := &config.AppConfig{StateDir: t.TempDir()}
	s := NewScheduler(cfg, []string{"x"}, time.Hour, slog.New(slog.NewTextHandler(&buf, nil)))
	s.setInFlight([]string{"x"}, true)

	s.siteDone(orchestrate.SiteResult{SiteKey: "x", Skipped: true})

	_, ok := s.stateManager.GetSiteState("x")
	assert.False(t, ok, "a skipped site records nothing")
	assert.False(t, s.isInFlight("x"))
	assert.Contains(t, buf.String(), "Skipping x: another process just crawled it")
}

func TestCrawl_SiteRecordedSinceItWasPickedIsSkipped(t *testing.T) {
	var hits atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		fmt.Fprint(w, `<html><head><title>R</title></head><body><main><p>Recheck page.</p></main></body></html>`)
	}))
	t.Cleanup(srv.Close)
	cfg := schedulerConfig(t, srv.URL)
	s := NewScheduler(cfg, []string{"fixture"}, time.Hour, discardLog())

	other := NewStateManager(cfg.StateDir, discardLog())
	require.NoError(t, other.Record("fixture", true, PageCounts{Saved: 7}, ""))

	s.crawl([]string{"fixture"})
	s.wg.Wait()

	assert.Zero(t, hits.Load(), "a site another process recorded after it was picked is not crawled")
	st, ok := s.stateManager.GetSiteState("fixture")
	require.True(t, ok)
	assert.Equal(t, int64(7), st.PagesSaved, "the other process's record is left as it was")
}
