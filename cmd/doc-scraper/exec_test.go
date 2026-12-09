package main

import (
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/Sriram-PR/doc-scraper/v2/pkg/config"
	pkglog "github.com/Sriram-PR/doc-scraper/v2/pkg/log"
	"github.com/Sriram-PR/doc-scraper/v2/pkg/orchestrate"
	"github.com/Sriram-PR/doc-scraper/v2/pkg/sitelock"
	"github.com/Sriram-PR/doc-scraper/v2/pkg/taskspec"
)

func hostOnly(srvURL string) string {
	u, _ := url.Parse(srvURL)
	return u.Hostname()
}

func crawlFixtureServer(t *testing.T) *httptest.Server {
	t.Helper()
	page := func(title, body, links string) string {
		return fmt.Sprintf(`<!DOCTYPE html><html><head><title>%s</title></head>
<body><nav><a href="/">home</a></nav><main><h1>%s</h1><p>%s</p>%s</main></body></html>`, title, title, body, links)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		switch strings.TrimSuffix(r.URL.Path, "/") {
		case "":
			fmt.Fprint(w, page("Home", "Welcome to the test docs corpus with enough words to matter.",
				`<a href="/guide/">guide</a> <a href="/api/">api</a>`))
		case "/guide":
			fmt.Fprint(w, page("Guide", "The guide page explains everything about the fixture site.", ""))
		case "/api":
			fmt.Fprint(w, page("API", "The api page lists the fixture endpoints in loving detail.", ""))
		default:
			http.NotFound(w, r)
		}
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

func writeCrawlConfig(t *testing.T, srvURL string, extraSites string) (cfgPath, outDir, stateDir string) {
	t.Helper()
	tmp := t.TempDir()
	outDir = filepath.Join(tmp, "out")
	stateDir = filepath.Join(tmp, "state")
	cfgPath = filepath.Join(tmp, "config.yaml")
	host := hostOnly(srvURL)
	content := fmt.Sprintf(`
state_dir: '%s'
output_base_dir: '%s'
num_workers: 2
max_retries: 1
initial_retry_delay: 10ms
max_retry_delay: 20ms
enable_jsonl_output: true
http_client_settings:
  allow_private_networks: true
sites:
  fixture:
    start_urls: ["%s/"]
    allowed_domain: "%s"
    content_selector: "main"
    max_depth: 2
%s`, filepath.ToSlash(stateDir), filepath.ToSlash(outDir), srvURL, host, extraSites)
	require.NoError(t, os.WriteFile(cfgPath, []byte(content), 0o644))
	return cfgPath, outDir, stateDir
}

func countFiles(t *testing.T, root, pattern string) int {
	t.Helper()
	n := 0
	_ = filepath.Walk(root, func(path string, info os.FileInfo, err error) error {
		if err == nil && !info.IsDir() {
			if ok, _ := filepath.Match(pattern, filepath.Base(path)); ok {
				n++
			}
		}
		return nil
	})
	return n
}

func TestExecuteCrawl_EndToEnd(t *testing.T) {
	srv := crawlFixtureServer(t)
	cfgPath, outDir, stateDir := writeCrawlConfig(t, srv.URL, "")

	code := executeCrawl(cfgPath, "fixture", "error", pkglog.FormatText, "", false, false, false, false)
	require.Equal(t, 0, code)

	assert.GreaterOrEqual(t, countFiles(t, outDir, "*.md"), 3, "all three pages saved as markdown")
	assert.GreaterOrEqual(t, countFiles(t, outDir, "*.jsonl"), 1, "JSONL corpus written")
	_, err := os.Stat(filepath.Join(stateDir, "index.db"))
	require.NoError(t, err, "crawl-history index created")

	code = executeCrawl(cfgPath, "fixture", "error", pkglog.FormatText, "", true, true, false, false)
	assert.Equal(t, 0, code, "incremental follow-up crawl succeeds")
}

func TestExecuteCrawl_UnreachableSiteFails(t *testing.T) {
	srv := crawlFixtureServer(t)
	cfgPath, _, _ := writeCrawlConfig(t, srv.URL, "")
	srv.Close()

	// Nothing could be fetched: the crawl is kept back (exit 3) rather than
	// swapping in an empty corpus.
	code := executeCrawl(cfgPath, "fixture", "error", pkglog.FormatText, "", false, false, false, false)
	assert.Equal(t, exitKeptBack, code)
}

func TestExecuteParallelCrawl_EndToEnd(t *testing.T) {
	srv := crawlFixtureServer(t)
	extra := fmt.Sprintf(`  second:
    start_urls: ["%s/guide/"]
    allowed_domain: "%s"
    content_selector: "main"
    max_depth: 1
`, srv.URL, hostOnly(srv.URL))
	cfgPath, outDir, _ := writeCrawlConfig(t, srv.URL, extra)

	code := executeParallelCrawl(cfgPath, []string{"fixture", "second"}, false, "error", pkglog.FormatText, "", false, false, false, false)
	require.Equal(t, 0, code)
	assert.DirExists(t, filepath.Join(outDir, "fixture"))
	assert.DirExists(t, filepath.Join(outDir, "second"))
}

func goroutinesIn(fn string) int {
	buf := make([]byte, 1<<20)
	for {
		n := runtime.Stack(buf, true)
		if n < len(buf) {
			return strings.Count(string(buf[:n]), "doc-scraper."+fn+".func")
		}
		buf = make([]byte, 2*len(buf))
	}
}

func TestExecuteCrawl_SignalGoroutinesStopOnReturn(t *testing.T) {
	srv := crawlFixtureServer(t)
	cfgPath, _, _ := writeCrawlConfig(t, srv.URL, "")

	for _, tc := range []struct {
		fn  string
		run func() int
	}{
		{"executeCrawl", func() int {
			return executeCrawl(cfgPath, "fixture", "error", pkglog.FormatText, "", false, false, false, false)
		}},
		{"executeParallelCrawl", func() int {
			return executeParallelCrawl(cfgPath, []string{"fixture"}, false, "error", pkglog.FormatText, "", false, false, false, false)
		}},
	} {
		t.Run(tc.fn, func(t *testing.T) {
			before := goroutinesIn(tc.fn)
			require.Equal(t, 0, tc.run())
			assert.Eventually(t, func() bool { return goroutinesIn(tc.fn) <= before },
				2*time.Second, 10*time.Millisecond, "signal goroutine outlived %s", tc.fn)
		})
	}
}

func TestDispatchTaskSpec_Crawl(t *testing.T) {
	srv := crawlFixtureServer(t)
	cfgPath, outDir, _ := writeCrawlConfig(t, srv.URL, "")

	spec := &taskspec.TaskSpec{Command: taskspec.CommandCrawl, Config: cfgPath, Site: "fixture", Loglevel: "error"}
	require.NoError(t, spec.Validate())
	code := dispatchTaskSpec(spec)
	assert.Equal(t, 0, code)
	assert.DirExists(t, filepath.Join(outDir, "fixture"))
}

func TestResolveSiteKeys(t *testing.T) {
	keys, warning, ok := resolveSiteKeys("a", "", false)
	assert.True(t, ok)
	assert.Equal(t, []string{"a"}, keys)
	assert.Empty(t, warning)

	keys, warning, ok = resolveSiteKeys("a", "b, c ,", false)
	assert.True(t, ok)
	assert.Equal(t, []string{"b", "c"}, keys)
	assert.Contains(t, warning, "-sites")

	keys, warning, ok = resolveSiteKeys("a", "", true)
	assert.True(t, ok)
	assert.Nil(t, keys)
	assert.Contains(t, warning, "all-sites")

	_, _, ok = resolveSiteKeys("", "", false)
	assert.False(t, ok)

	// A -sites list with no keys selects nothing, so it is not a selector.
	for _, sites := range []string{",", " , ,", " "} {
		_, _, ok = resolveSiteKeys("", sites, false)
		assert.False(t, ok, "-sites %q", sites)
	}

	keys, warning, ok = resolveSiteKeys("a", ",", false)
	assert.True(t, ok)
	assert.Equal(t, []string{"a"}, keys)
	assert.Equal(t, "-sites has no site keys; using -site", warning)
}

func TestLogHelpers(t *testing.T) {
	assert.Equal(t, pkglog.FormatJSON, logFormatFor(true))
	assert.Equal(t, pkglog.FormatText, logFormatFor(false))

	log := setupLogger("debug", pkglog.FormatText)
	assert.True(t, log.Enabled(t.Context(), slog.LevelDebug))
	log = setupLogger("not-a-level", pkglog.FormatText)
	assert.False(t, log.Enabled(t.Context(), slog.LevelDebug), "invalid level falls back to info")

	logAppConfig(&config.AppConfig{}, slog.New(slog.NewTextHandler(io.Discard, nil)))
}

func TestApplyIncrementalOverride(t *testing.T) {
	log := slog.New(slog.NewTextHandler(io.Discard, nil))

	cfg := &config.AppConfig{}
	applyIncrementalOverride(cfg, true, false, log)
	assert.True(t, cfg.EnableIncremental)

	cfg = &config.AppConfig{EnableIncremental: true}
	applyIncrementalOverride(cfg, true, true, log)
	assert.False(t, cfg.EnableIncremental, "-full wins over -incremental")
}

func TestLoadAndValidateConfig(t *testing.T) {
	srv := crawlFixtureServer(t)
	cfgPath, _, _ := writeCrawlConfig(t, srv.URL, "")
	log := slog.New(slog.NewTextHandler(io.Discard, nil))

	cfg := loadAndValidateConfig(cfgPath, log)
	require.NotNil(t, cfg)
	assert.Equal(t, 2, cfg.NumWorkers)
	assert.NotEmpty(t, cfg.OutputBaseDir)

	validateSiteConfigs(cfg, []string{"fixture"}, log)
}

func TestParallelExitCode(t *testing.T) {
	ok := orchestrate.SiteResult{Success: true}
	refused := orchestrate.SiteResult{Refused: true, Error: errors.New("kept back")}
	failed := orchestrate.SiteResult{Error: errors.New("boom")}
	cases := []struct {
		name        string
		results     []orchestrate.SiteResult
		interrupted bool
		want        int
	}{
		{"all ok", []orchestrate.SiteResult{ok, ok}, false, 0},
		{"one refused", []orchestrate.SiteResult{ok, refused}, false, exitKeptBack},
		{"refused then failed", []orchestrate.SiteResult{refused, failed}, false, 1},
		{"failed then refused", []orchestrate.SiteResult{failed, refused}, false, 1},
		{"interrupted wins", []orchestrate.SiteResult{refused, failed}, true, exitInterrupted},
		{"busy counts as failure", []orchestrate.SiteResult{ok, {Busy: true, Error: sitelock.ErrBusy}}, false, 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, parallelExitCode(tc.results, tc.interrupted))
		})
	}
}

func TestExecuteCrawl_BusySiteFailsWithoutTouchingStaging(t *testing.T) {
	srv := crawlFixtureServer(t)
	cfgPath, outDir, stateDir := writeCrawlConfig(t, srv.URL, "")

	held, err := sitelock.TryLock(stateDir, "fixture", nil)
	require.NoError(t, err)
	defer func() { _ = held.Unlock() }()

	markers := []string{
		filepath.Join(outDir, "fixture.staging", "marker"),
		filepath.Join(stateDir, "fixture_visited_db.staging", "marker"),
	}
	for _, m := range markers {
		require.NoError(t, os.MkdirAll(filepath.Dir(m), 0o755))
		require.NoError(t, os.WriteFile(m, []byte("running crawl"), 0o644))
	}

	code := executeCrawl(cfgPath, "fixture", "error", pkglog.FormatText, "", false, false, false, false)
	assert.Equal(t, 1, code)
	for _, m := range markers {
		assert.FileExists(t, m, "a busy crawl must not discard the running crawl's staging")
	}
}

func TestExecuteCrawl_Latin1PageIsSavedAsUTF8(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=iso-8859-1")
		_, _ = w.Write([]byte("<html><head><title>caf\xe9</title></head><body><main><h1>caf\xe9 na\xefve</h1><p>r\xe9sum\xe9 of the page</p></main></body></html>"))
	}))
	t.Cleanup(srv.Close)
	cfgPath, outDir, _ := writeCrawlConfig(t, srv.URL, "")

	require.Equal(t, 0, executeCrawl(cfgPath, "fixture", "error", pkglog.FormatText, "", false, false, false, false))

	var md []byte
	_ = filepath.Walk(outDir, func(path string, info os.FileInfo, err error) error {
		if err == nil && strings.HasSuffix(path, ".md") {
			md, _ = os.ReadFile(path)
		}
		return nil
	})
	require.NotEmpty(t, md)
	assert.True(t, utf8.Valid(md), "%q", md)
	assert.Contains(t, string(md), "title: café\n")
	assert.Contains(t, string(md), "# café naïve")
	assert.Contains(t, string(md), "résumé of the page")

	jsonl, err := os.ReadFile(filepath.Join(outDir, "fixture", "pages.jsonl"))
	require.NoError(t, err)
	assert.Contains(t, string(jsonl), "café naïve")
	assert.NotContains(t, string(jsonl), "�")
}

func TestExecuteCrawl_RecoversFromTimeoutsResetsAndRateLimits(t *testing.T) {
	var slowHits, resetHits, rlHits atomic.Int32
	page := func(title string) string {
		return fmt.Sprintf(`<html><head><title>%s</title></head><body><main><h1>%s</h1><p>Recovered page %s with enough words to save.</p></main></body></html>`, title, title, title)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" {
			http.NotFound(w, r)
			return
		}
		fmt.Fprint(w, `<html><head><title>Home</title></head><body><main><h1>Home</h1><p>Links to the flaky pages.</p><a href="/slow">s</a> <a href="/reset">r</a> <a href="/rl">l</a></main></body></html>`)
	})
	mux.HandleFunc("/slow", func(w http.ResponseWriter, r *http.Request) {
		if slowHits.Add(1) == 1 {
			select {
			case <-time.After(3 * time.Second):
			case <-r.Context().Done():
			}
			return
		}
		fmt.Fprint(w, page("Slow"))
	})
	mux.HandleFunc("/reset", func(w http.ResponseWriter, r *http.Request) {
		body := page("Reset")
		if resetHits.Add(1) == 1 {
			conn, buf, _ := w.(http.Hijacker).Hijack()
			fmt.Fprintf(buf, "HTTP/1.1 200 OK\r\nContent-Type: text/html\r\nContent-Length: %d\r\n\r\n%s", len(body), body[:len(body)/2])
			_ = buf.Flush()
			_ = conn.Close()
			return
		}
		fmt.Fprint(w, body)
	})
	mux.HandleFunc("/rl", func(w http.ResponseWriter, r *http.Request) {
		if rlHits.Add(1) == 1 {
			w.Header().Set("Retry-After", "1")
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		fmt.Fprint(w, page("Limited"))
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	tmp := t.TempDir()
	outDir := filepath.Join(tmp, "out")
	cfgPath := filepath.Join(tmp, "config.yaml")
	require.NoError(t, os.WriteFile(cfgPath, []byte(fmt.Sprintf(`
state_dir: '%s'
output_base_dir: '%s'
num_workers: 2
max_retries: 2
initial_retry_delay: 10ms
max_retry_delay: 3s
enable_jsonl_output: true
http_client_settings:
  allow_private_networks: true
  timeout: 500ms
sites:
  fixture:
    start_urls: ["%s/"]
    allowed_domain: "%s"
    content_selector: "main"
    max_depth: 2
`, filepath.ToSlash(filepath.Join(tmp, "state")), filepath.ToSlash(outDir), srv.URL, hostOnly(srv.URL))), 0o644))

	require.Equal(t, 0, executeCrawl(cfgPath, "fixture", "error", pkglog.FormatText, "", false, false, false, false))

	jsonl, err := os.ReadFile(filepath.Join(outDir, "fixture", "pages.jsonl"))
	require.NoError(t, err)
	for _, want := range []string{"Recovered page Slow", "Recovered page Reset", "Recovered page Limited"} {
		assert.Contains(t, string(jsonl), want)
	}
	assert.Equal(t, int32(2), slowHits.Load())
	assert.Equal(t, int32(2), resetHits.Load())
	assert.Equal(t, int32(2), rlHits.Load())
}
