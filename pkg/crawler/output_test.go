package crawler

import (
	"bufio"
	"encoding/json"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"log/slog"

	"github.com/Sriram-PR/doc-scraper/v2/pkg/config"
	"github.com/Sriram-PR/doc-scraper/v2/pkg/models"
)

// silentLogger returns a *slog.Logger that discards all output.
func silentLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

func TestFinalizeJSONL_DedupesAndSortsByURL(t *testing.T) {
	tmpDir := t.TempDir()
	jsonlPath := filepath.Join(tmpDir, "pages.jsonl")
	f, err := os.OpenFile(jsonlPath, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0644)
	require.NoError(t, err)

	om := &OutputManager{
		log:            silentLogger(),
		siteCfg:        &config.SiteConfig{AllowedDomain: "example.com"},
		resolved:       &config.ResolvedSiteConfig{},
		siteOutputDir:  tmpDir,
		jsonlFile:      f,
		jsonlFilePath:  jsonlPath,
		crawlStartTime: time.Now(),
	}
	// Stream out of URL order, with a duplicate URL: the last write must win.
	om.recordJSONL(models.PageJSONL{RecordType: models.RecordTypePage, URL: "https://example.com/zeta", Title: "Z"}, silentLogger())
	om.recordJSONL(models.PageJSONL{RecordType: models.RecordTypePage, URL: "https://example.com/alpha", Title: "A-old"}, silentLogger())
	om.recordJSONL(models.PageJSONL{RecordType: models.RecordTypePage, URL: "https://example.com/mu", Title: "M"}, silentLogger())
	om.recordJSONL(models.PageJSONL{RecordType: models.RecordTypePage, URL: "https://example.com/alpha", Title: "A-new"}, silentLogger())

	om.closeJSONLFile()
	om.finalizeJSONL()

	lines := readJSONLLines(t, jsonlPath)
	require.Len(t, lines, 4, "3 unique page records (alpha deduped) plus one crawl_meta")

	var pages []models.PageJSONL
	for _, l := range lines {
		var p models.PageJSONL
		require.NoError(t, json.Unmarshal([]byte(l), &p))
		if p.RecordType == models.RecordTypePage {
			pages = append(pages, p)
		}
	}
	require.Len(t, pages, 3)
	assert.Equal(t, []string{
		"https://example.com/alpha",
		"https://example.com/mu",
		"https://example.com/zeta",
	}, []string{pages[0].URL, pages[1].URL, pages[2].URL}, "page records must be written in URL order")
	assert.Equal(t, "A-new", pages[0].Title, "last write for a duplicate URL must win")
}

func TestRecordJSONL_StreamsToDisk(t *testing.T) {
	// Records must go straight to disk as they are produced, not accumulate in
	// memory, regardless of fresh vs resume mode.
	tmpDir := t.TempDir()
	jsonlPath := filepath.Join(tmpDir, "pages.jsonl")
	f, err := os.Create(jsonlPath)
	require.NoError(t, err)

	om := &OutputManager{
		log:           silentLogger(),
		jsonlFile:     f,
		jsonlFilePath: jsonlPath,
	}
	om.recordJSONL(models.PageJSONL{RecordType: models.RecordTypePage, URL: "https://example.com/a", Title: "A"}, silentLogger())
	om.recordJSONL(models.PageJSONL{RecordType: models.RecordTypePage, URL: "https://example.com/b", Title: "B"}, silentLogger())
	require.NoError(t, f.Close())

	got := readJSONLURLs(t, jsonlPath)
	assert.Len(t, got, 2, "both records should have been streamed to disk")
}

func TestClose_WritesSortedPagesAndCrawlMeta(t *testing.T) {
	tmpDir := t.TempDir()
	jsonlPath := filepath.Join(tmpDir, "pages.jsonl")
	f, err := os.OpenFile(jsonlPath, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0644)
	require.NoError(t, err)

	om := &OutputManager{
		log:            silentLogger(),
		siteKey:        "example",
		siteCfg:        &config.SiteConfig{AllowedDomain: "example.com"},
		resolved:       &config.ResolvedSiteConfig{},
		siteOutputDir:  tmpDir,
		jsonlFile:      f,
		jsonlFilePath:  jsonlPath,
		crawlStartTime: time.Now(),
	}
	// Streamed out of URL order; Close must dedupe/sort and set total_pages.
	om.recordJSONL(models.PageJSONL{RecordType: models.RecordTypePage, URL: "https://example.com/b"}, silentLogger())
	om.recordJSONL(models.PageJSONL{RecordType: models.RecordTypePage, URL: "https://example.com/a"}, silentLogger())

	require.NoError(t, om.Close())

	lines := readJSONLLines(t, jsonlPath)
	require.Len(t, lines, 3, "two page records plus one crawl_meta record")

	// First two lines are page records, sorted by URL.
	for i, wantURL := range []string{"https://example.com/a", "https://example.com/b"} {
		var page models.PageJSONL
		require.NoError(t, json.Unmarshal([]byte(lines[i]), &page))
		assert.Equal(t, models.RecordTypePage, page.RecordType)
		assert.Equal(t, wantURL, page.URL)
	}

	// Final line is the crawl_meta summary.
	var meta models.CrawlMetaJSONL
	require.NoError(t, json.Unmarshal([]byte(lines[2]), &meta))
	assert.Equal(t, models.RecordTypeCrawlMeta, meta.RecordType)
	assert.Equal(t, "example", meta.SiteKey)
	assert.Equal(t, "example.com", meta.AllowedDomain)
	assert.Equal(t, 2, meta.TotalPages)
	assert.NotEmpty(t, meta.CrawlStartedAt)
	assert.NotEmpty(t, meta.CrawlEndedAt)
}

// readJSONLLines returns the non-empty lines of a JSONL file in file order.
func readJSONLLines(t *testing.T, path string) []string {
	t.Helper()
	f, err := os.Open(path)
	require.NoError(t, err)
	defer f.Close()

	var lines []string
	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		if line := scanner.Text(); line != "" {
			lines = append(lines, line)
		}
	}
	require.NoError(t, scanner.Err())
	return lines
}

// readJSONLURLs returns the URL field of each JSONL line.
func readJSONLURLs(t *testing.T, path string) []string {
	t.Helper()
	f, err := os.Open(path)
	require.NoError(t, err)
	defer f.Close()

	var urls []string
	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		var page struct {
			URL string `json:"url"`
		}
		require.NoError(t, json.Unmarshal(scanner.Bytes(), &page))
		urls = append(urls, page.URL)
	}
	require.NoError(t, scanner.Err())
	return urls
}

func newOpenOutputManager(t *testing.T, jsonl bool) (*OutputManager, string) {
	t.Helper()
	dir := t.TempDir()
	appCfg := &config.AppConfig{JSONLOutputFilename: "pages.jsonl"}
	siteCfg := &config.SiteConfig{EnableJSONLOutput: &jsonl}
	om := NewOutputManager(silentLogger(), config.NewResolvedSiteConfig(siteCfg, appCfg), siteCfg, "s", dir)
	om.OpenFiles(false)
	t.Cleanup(om.closeJSONLFile)
	return om, dir
}

func TestOutputManager_UniquePages(t *testing.T) {
	om, _ := newOpenOutputManager(t, true)
	log := silentLogger()
	om.RecordPageOutput("http://h/docs/a.html", []byte("# A"), nil, nil, "A", 0, log)
	om.RecordPageOutput("http://h/docs/b.html", []byte("# B"), nil, nil, "B", 1, log)
	om.RecordPageOutput("http://h/docs/a.html", []byte("# A2"), nil, nil, "A", 0, log)
	gone, err := url.Parse("http://h/docs/b.html")
	require.NoError(t, err)

	assert.Equal(t, 2, om.UniquePages(nil), "a page recorded twice counts once")
	assert.Equal(t, 1, om.UniquePages([]*url.URL{gone}))
}

func TestOutputManager_UniquePagesWithoutJSONL(t *testing.T) {
	om, _ := newOpenOutputManager(t, false)
	om.RecordPageOutput("http://h/docs/a.html", []byte("# A"), nil, nil, "A", 0, silentLogger())
	assert.Equal(t, 1, om.UniquePages(nil))
}

func TestOutputManager_AppendRaw(t *testing.T) {
	om, _ := newOpenOutputManager(t, true)
	line := []byte(`{"record_type":"page","url":"http://h/docs/c.html","title":"C","content":"# C"}`)

	require.True(t, om.appendRaw(line))
	assert.Equal(t, 1, om.UniquePages(nil))
	assert.Equal(t, 1, om.PagesSaved())

	off, _ := newOpenOutputManager(t, false)
	assert.False(t, off.appendRaw(line))
}

func TestFinalizeJSONL_DedupesEquivalentURLs(t *testing.T) {
	tmpDir := t.TempDir()
	jsonlPath := filepath.Join(tmpDir, "pages.jsonl")
	f, err := os.OpenFile(jsonlPath, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0644)
	require.NoError(t, err)
	om := &OutputManager{
		log:            silentLogger(),
		siteCfg:        &config.SiteConfig{AllowedDomain: "example.com"},
		resolved:       &config.ResolvedSiteConfig{},
		siteOutputDir:  tmpDir,
		jsonlFile:      f,
		jsonlFilePath:  jsonlPath,
		crawlStartTime: time.Now(),
	}
	om.recordJSONL(models.PageJSONL{RecordType: models.RecordTypePage, URL: "https://example.com/book/index.html", Title: "old"}, silentLogger())
	om.recordJSONL(models.PageJSONL{RecordType: models.RecordTypePage, URL: "https://example.com/zz", Title: "Z"}, silentLogger())
	om.recordJSONL(models.PageJSONL{RecordType: models.RecordTypePage, URL: "https://example.com/book/", Title: "new"}, silentLogger())

	om.closeJSONLFile()
	om.finalizeJSONL()

	var pages []models.PageJSONL
	for _, l := range readJSONLLines(t, jsonlPath) {
		var p models.PageJSONL
		require.NoError(t, json.Unmarshal([]byte(l), &p))
		if p.RecordType == models.RecordTypePage {
			pages = append(pages, p)
		}
	}
	require.Len(t, pages, 2)
	assert.Equal(t, "https://example.com/book/", pages[0].URL, "the later record wins and keeps its own URL")
	assert.Equal(t, "new", pages[0].Title)
	assert.Equal(t, "https://example.com/zz", pages[1].URL)
}

func TestRecordPageOutput_HeadingsFollowTheChunker(t *testing.T) {
	om, _ := newOpenOutputManager(t, true)
	md := "#\n\nIntro\n=====\n\n> ## Note\n\n~~~sh\n# comment\n~~~\n\n### [Installing Go](https://go.dev/doc/install)\n"
	om.RecordPageOutput("http://h/docs/a.html", []byte(md), nil, nil, "A", 0, silentLogger())
	om.RecordPageOutput("http://h/docs/b.html", []byte("No headings here."), nil, nil, "B", 0, silentLogger())

	lines := readJSONLLines(t, om.jsonlFilePath)
	require.Len(t, lines, 2)
	var a struct {
		Headings []string `json:"headings"`
	}
	require.NoError(t, json.Unmarshal([]byte(lines[0]), &a))
	assert.Equal(t, []string{"Intro", "Note", "Installing Go"}, a.Headings)
	var b map[string]json.RawMessage
	require.NoError(t, json.Unmarshal([]byte(lines[1]), &b))
	assert.Equal(t, "null", string(b["headings"]))
}
