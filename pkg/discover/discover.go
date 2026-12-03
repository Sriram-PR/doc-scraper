// Package discover probes a documentation site with a handful of polite HTTP
// requests and derives a draft crawl configuration: framework and content
// selector, crawl scope, corpus size, and version/locale duplication warnings.
package discover

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"

	"github.com/PuerkitoBio/goquery"

	"github.com/Sriram-PR/doc-scraper/v2/pkg/detect"
	"github.com/Sriram-PR/doc-scraper/v2/pkg/fetch"
	"github.com/Sriram-PR/doc-scraper/v2/pkg/pagebudget"
	"github.com/Sriram-PR/doc-scraper/v2/pkg/parse"
)

const maxFetchBytes = 8 << 20

// Report holds everything learned about a site from the discovery fetches.
type Report struct {
	SeedURL   string
	FinalURL  *url.URL
	CrossHost bool
	PageTitle string
	Doc       *goquery.Document
	Detection detect.DetectionResult
	Locale    LocaleInfo
	Version   VersionInfo
	Robots    RobotsInfo
	Sitemap   SitemapInfo
	LlmsTxt   LlmsTxtInfo
	Scope     ScopeInfo
	// Sample is the docs page the content selector was validated on when the
	// seed page failed validation; nil when the seed validated or no sample did.
	Sample *SamplePage
	// SampleNote says why a sample page did not confirm the selector.
	SampleNote string
	Warnings   []string
}

// Discoverer performs the discovery fetches. Client should come from
// fetch.NewClient so SSRF guarding and timeouts match crawl behavior.
type Discoverer struct {
	Client    *http.Client
	UserAgent string
	Log       *slog.Logger
	// pages is the reservation this call's pages are parsed from; set by
	// withPageBudget.
	pages *pagebudget.Budget
}

// Run probes rawURL and assembles a Report. Request budget: robots.txt, the
// seed page, llms.txt, every sitemap robots.txt lists plus up to nine
// conventional locations, at most two sitemap-index children, and up to two
// sample pages when the seed's selector fails validation.
func (d *Discoverer) Run(ctx context.Context, rawURL string) (*Report, error) {
	seed, err := parseHTTPURL(rawURL)
	if err != nil {
		return nil, err
	}
	d, release, err := d.withPageBudget(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	r := &Report{SeedURL: seed.String()}

	r.Robots = d.fetchRobots(ctx, seed)
	if r.Robots.SeedDisallowed {
		return nil, fmt.Errorf("robots.txt at %s://%s disallows crawling %s; refusing to add this site", seed.Scheme, seed.Host, seed.Path)
	}

	doc, finalURL, err := d.fetchPage(ctx, seed)
	if err != nil {
		return nil, err
	}
	r.Doc = doc
	r.FinalURL = finalURL
	r.CrossHost = !parse.SameHost(finalURL.Hostname(), seed.Hostname())
	if r.CrossHost {
		r.Warnings = append(r.Warnings, fmt.Sprintf("%s redirected to %s; the draft is anchored on the final host", seed.Hostname(), finalURL.Hostname()))
		r.Robots = d.fetchRobots(ctx, finalURL)
		if r.Robots.SeedDisallowed {
			return nil, fmt.Errorf("robots.txt on %s disallows crawling %s; refusing to add this site", finalURL.Hostname(), finalURL.Path)
		}
	}

	analyzeSeedPage(r)
	r.LlmsTxt = d.fetchLlmsTxt(ctx, r.FinalURL)
	r.Sitemap = d.fetchSitemap(ctx, r.FinalURL, r.Robots.Sitemaps)
	analyzeScope(r)
	d.confirmOnSample(ctx, r)
	return r, nil
}

// withPageBudget returns a copy of d whose pages are parsed from one
// reservation on the shared page budget. Discovery keeps several documents
// alive at once (seed, samples, preview), so a per-page share could wait on
// itself. release returns the reservation.
func (d *Discoverer) withPageBudget(ctx context.Context) (*Discoverer, func(), error) {
	if d.pages != nil {
		return d, func() {}, nil
	}
	pages, release, err := pagebudget.Shared.Reserve(ctx, pagebudget.MaxPageUnits)
	if err != nil {
		return nil, nil, err
	}
	dd := *d
	dd.pages = pages
	return &dd, release, nil
}

func (d *Discoverer) get(ctx context.Context, u string) ([]byte, int, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, 0, err
	}
	if d.UserAgent != "" {
		req.Header.Set("User-Agent", d.UserAgent)
	}
	resp, err := d.Client.Do(req)
	if err != nil {
		return nil, 0, err
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxFetchBytes))
	if err != nil {
		return nil, resp.StatusCode, err
	}
	return body, resp.StatusCode, nil
}

func (d *Discoverer) fetchPage(ctx context.Context, seed *url.URL) (*goquery.Document, *url.URL, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, seed.String(), nil)
	if err != nil {
		return nil, nil, err
	}
	if d.UserAgent != "" {
		req.Header.Set("User-Agent", d.UserAgent)
	}
	req.Header.Set("Accept", "text/html,application/xhtml+xml")
	resp, err := d.Client.Do(req)
	if err != nil {
		return nil, nil, fmt.Errorf("fetching %s: %w", seed, err)
	}
	defer func() { _ = resp.Body.Close() }()
	switch {
	case resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusTooManyRequests:
		return nil, nil, fmt.Errorf("%s returned HTTP %d: the site is blocking automated requests (bot protection), not a configuration problem", seed, resp.StatusCode)
	case resp.StatusCode != http.StatusOK:
		return nil, nil, fmt.Errorf("%s returned HTTP %d", seed, resp.StatusCode)
	}
	br := bufio.NewReader(resp.Body)
	head, _ := br.Peek(512)
	if ct := fetch.NonHTMLContentType(resp.Header.Get("Content-Type"), head); ct != "" {
		return nil, nil, fmt.Errorf("%s is %s, not an HTML page", seed, ct)
	}
	body, err := io.ReadAll(io.LimitReader(br, maxFetchBytes))
	if err != nil {
		return nil, nil, fmt.Errorf("reading %s: %w", seed, err)
	}
	pages := d.pages
	if pages == nil {
		pages = pagebudget.Shared
	}
	body = fetch.DecodeHTML(body, resp.Header.Get("Content-Type"))
	doc, release, err := pages.Parse(ctx, body)
	if err == nil && d.pages == nil {
		// Outside a reservation the document is not tracked once parsed.
		release()
	}
	if err != nil {
		return nil, nil, fmt.Errorf("parsing %s: %w", seed, err)
	}
	finalURL := seed
	if resp.Request != nil && resp.Request.URL != nil {
		finalURL = resp.Request.URL
	}
	return doc, finalURL, nil
}
