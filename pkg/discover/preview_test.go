package discover

import (
	"io"
	"log/slog"
	"net/url"
	"strings"
	"testing"

	"github.com/PuerkitoBio/goquery"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/Sriram-PR/doc-scraper/v2/pkg/config"
)

func TestExtractPreview(t *testing.T) {
	html := `<html><body><nav><a href="/a">A</a></nav><article><h1>Install</h1><p>` +
		strings.Repeat("Real documentation prose about installing the tool. ", 5) +
		`</p><pre><code>pip install demo</code></pre></article><pre>outside</pre></body></html>`
	doc, err := goquery.NewDocumentFromReader(strings.NewReader(html))
	require.NoError(t, err)
	u, _ := url.Parse("https://docs.example.com/install/")

	p := ExtractPreview(doc, u, &config.SiteConfig{ContentSelector: "article"}, slog.New(slog.NewTextHandler(io.Discard, nil)))

	assert.Empty(t, p.Err)
	assert.Equal(t, "https://docs.example.com/install/", p.URL)
	assert.Contains(t, p.Markdown, "pip install demo")
	assert.Equal(t, len(p.Markdown), p.Chars)
	assert.Equal(t, 1, p.CodeBlocksKept)
	assert.Equal(t, 2, p.CodeBlocksSeen)
	assert.Equal(t, 1, p.Headings)
	assert.False(t, p.NavLeak)
	assert.Greater(t, p.PageTextRatio, 0.5)
	assert.Less(t, p.PageTextRatio, 1.0)
}

func TestExtractPreview_SelectorMatchesNothing(t *testing.T) {
	doc, err := goquery.NewDocumentFromReader(strings.NewReader(`<html><body><main><p>text</p></main></body></html>`))
	require.NoError(t, err)
	u, _ := url.Parse("https://docs.example.com/")
	p := ExtractPreview(doc, u, &config.SiteConfig{ContentSelector: "#nope"}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	assert.Contains(t, p.Err, "yielded no content")
	assert.Empty(t, p.Markdown)
}

func TestFirstLines(t *testing.T) {
	assert.Equal(t, "a\nb", FirstLines("a\nb", 2))
	assert.Equal(t, "a\nb\n... (2 more lines)\n", FirstLines("a\nb\nc\nd", 2))
}

func TestHasNavResidue(t *testing.T) {
	prose := strings.Repeat("Real explanatory prose about the feature. ", 4)
	cases := []struct {
		name string
		html string
		want bool
	}{
		{"content callout with a link", `<aside class="note">Note: ` + prose + `<a href="/x">see this</a></aside>`, false},
		{"starlight tip", `<aside class="starlight-aside starlight-aside--tip"><p>Tip</p>` + prose + `</aside>`, false},
		{"nav element", `<nav><a href="/a">A</a><a href="/b">B</a></nav>`, true},
		{"role navigation", `<div role="navigation"><a href="/a">A</a></div>`, true},
		{"link-list sidebar", `<div class="sidebar"><a href="/a">Install</a> <a href="/b">Configure</a> <a href="/c">Deploy</a></div>`, true},
		{"aside wrapping a nav", `<aside class="md-source-file">2025-11-07 <nav><a href="/u">+9</a></nav></aside>`, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			doc, err := goquery.NewDocumentFromReader(strings.NewReader("<html><body><main><p>" + prose + "</p>" + tc.html + "</main></body></html>"))
			require.NoError(t, err)
			assert.Equal(t, tc.want, hasNavResidue(doc.Find("main")))
		})
	}
}

func TestExtractPreview_ReadabilityPathHasNoBreadcrumb(t *testing.T) {
	page := `<html><head><title>Effective Go</title></head><body><main><article class="Doc"><ol class="SiteBreadcrumb"><li><a href="/doc/">Documentation</a></li><li><a href="/doc/effective_go">Effective Go</a></li></ol>` +
		`<h1>Effective Go</h1><p>` + strings.Repeat("Go is a new language that borrows ideas from existing languages but has unusual properties. ", 12) + `</p></article></main></body></html>`
	doc, err := goquery.NewDocumentFromReader(strings.NewReader(page))
	require.NoError(t, err)
	u, _ := url.Parse("https://go.dev/doc/effective_go")

	p := ExtractPreview(doc, u, &config.SiteConfig{ContentSelector: "auto"}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	require.Empty(t, p.Err)
	assert.NotContains(t, p.Markdown, "Documentation")
	assert.Contains(t, p.Markdown, "unusual properties")
}

func TestExtractPreview_PrependsTitleWhenH1OutsideSelector(t *testing.T) {
	html := `<html><head><title>Getting Started</title></head><body>` +
		`<header><h1>Getting Started</h1></header>` +
		`<article><h2>Install</h2><p>` +
		strings.Repeat("Real documentation prose about installing the tool. ", 5) +
		`</p></article></body></html>`
	doc, err := goquery.NewDocumentFromReader(strings.NewReader(html))
	require.NoError(t, err)
	u, err := url.Parse("https://docs.example.com/install/")
	require.NoError(t, err)

	p := ExtractPreview(doc, u, &config.SiteConfig{ContentSelector: "article"}, slog.New(slog.NewTextHandler(io.Discard, nil)))

	require.Empty(t, p.Err)
	assert.True(t, strings.HasPrefix(p.Markdown, "# Getting Started\n\n"), "preview markdown should start with prepended title, got:\n%s", p.Markdown)
	assert.Contains(t, p.Markdown, "## Install")
	assert.Equal(t, len(p.Markdown), p.Chars)
}

func TestExtractPreview_RemovesPermalinksLikeTheCrawl(t *testing.T) {
	html := `<html><body><article><h1>Install<a class="headerlink" href="#install">¶</a></h1>` +
		`<h2 id="usage">Usage<a href="#usage">#</a></h2><p>Body text.</p></article></body></html>`
	doc, err := goquery.NewDocumentFromReader(strings.NewReader(html))
	require.NoError(t, err)
	u, _ := url.Parse("https://docs.example.com/install/")
	p := ExtractPreview(doc, u, &config.SiteConfig{ContentSelector: "article"}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	require.Empty(t, p.Err)
	assert.NotContains(t, p.Markdown, "¶")
	assert.NotContains(t, p.Markdown, "](#usage)")
	assert.Contains(t, p.Markdown, "## Usage")
}

func TestExtractPreview_PageTextIgnoresScripts(t *testing.T) {
	html := `<html><head><style>` + strings.Repeat("body{color:red}", 200) + `</style></head><body>` +
		`<script>` + strings.Repeat("var x = 1;", 500) + `</script><noscript>Enable JS</noscript>` +
		`<article><h1>Install</h1><p>` + strings.Repeat("Real prose. ", 20) + `</p></article><footer>Footer</footer></body></html>`
	doc, err := goquery.NewDocumentFromReader(strings.NewReader(html))
	require.NoError(t, err)
	u, _ := url.Parse("https://docs.example.com/install/")
	p := ExtractPreview(doc, u, &config.SiteConfig{ContentSelector: "article"}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	require.Empty(t, p.Err)
	assert.Greater(t, p.PageTextRatio, 0.9, "inline scripts and styles aren't page text")
	assert.Less(t, p.PageTextRatio, 1.0)
	assert.Contains(t, doc.Find("script").Text(), "var x", "the page itself is left intact")
}
