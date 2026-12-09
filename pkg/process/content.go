package process

import (
	"context"
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"
	"unicode"

	"github.com/PuerkitoBio/goquery"
	"gopkg.in/yaml.v3"

	"github.com/Sriram-PR/doc-scraper/v2/pkg/config"
	"github.com/Sriram-PR/doc-scraper/v2/pkg/detect"
	"github.com/Sriram-PR/doc-scraper/v2/pkg/parse"
	"github.com/Sriram-PR/doc-scraper/v2/pkg/utils"
)

// ContentProcessor handles content extraction, image/link processing, Markdown conversion, and saving.
type ContentProcessor struct {
	imgProcessor         *ImageProcessor
	log                  *slog.Logger
	appCfg               *config.AppConfig
	detector             *detect.ContentDetector
	readabilityExtractor *detect.ReadabilityExtractor
}

func NewContentProcessor(imgProcessor *ImageProcessor, appCfg *config.AppConfig, log *slog.Logger) *ContentProcessor {
	return &ContentProcessor{
		imgProcessor:         imgProcessor,
		appCfg:               appCfg,
		log:                  log,
		detector:             detect.NewContentDetector(log),
		readabilityExtractor: detect.NewReadabilityExtractor(),
	}
}

const defaultPageTitle = "Untitled Page"

type pageFrontmatter struct {
	Title       string `yaml:"title"`
	URL         string `yaml:"url"`
	CrawledAt   string `yaml:"crawled_at"`
	ContentHash string `yaml:"content_hash"`
	Depth       int    `yaml:"depth"`
}

// buildPageFrontmatter returns a YAML frontmatter block (--- delimited) carrying page
// metadata for downstream RAG/LLM consumers. The content hash matches the JSONL
// content_hash since both hash the same markdown body. Returns "" if marshaling fails.
func buildPageFrontmatter(title, pageURL, body string, depth int) string {
	fm := pageFrontmatter{
		Title:     title,
		URL:       pageURL,
		CrawledAt: time.Now().UTC().Format(time.RFC3339),
		Depth:     depth,
	}
	if len(body) > 0 {
		fm.ContentHash = utils.CalculateStringSHA256(body)
	}

	out, err := yaml.Marshal(fm)
	if err != nil {
		return ""
	}
	return "---\n" + string(out) + "---\n\n"
}

// SelectMainContent resolves the page title and extracts the main content selection
// using the configured selector, framework auto-detection, or the readability
// fallback, with breadcrumb trails removed. It performs no image processing,
// conversion, or writing, so callers can hash the returned selection before
// deciding whether to process the page.
func (cp *ContentProcessor) SelectMainContent(
	doc *goquery.Document,
	finalURL *url.URL,
	siteCfg *config.SiteConfig,
	taskLog *slog.Logger,
) (mainContent *goquery.Selection, pageTitle string, err error) {
	pageTitle = strings.TrimSpace(doc.Find("title").First().Text())
	if pageTitle == "" {
		pageTitle = defaultPageTitle
	}
	taskLog = taskLog.With("page_title", pageTitle)

	var actualSelector string

	if detect.IsAutoSelector(siteCfg.ContentSelector) {
		result := cp.detector.Detect(doc, finalURL)

		if result.Fallback {
			taskLog.Debug("Using readability extraction for content")
			extractedContent, extractedTitle, extractErr := cp.extractReadable(doc, finalURL, taskLog)
			if extractErr != nil {
				err = fmt.Errorf("%w: readability failed for '%s': %v", utils.ErrContentSelector, finalURL.String(), extractErr) //nolint:errorlint // extractErr is supplemental
				taskLog.Warn(err.Error())
				return nil, pageTitle, err
			}
			mainContent = extractedContent
			if trimmedTitle := strings.TrimSpace(extractedTitle); trimmedTitle != "" {
				pageTitle = trimmedTitle
				taskLog = taskLog.With("page_title", pageTitle)
			}
			taskLog.Debug(fmt.Sprintf("Extracted content using readability (framework: %s)", result.Framework))
		} else {
			actualSelector = result.Selector
			taskLog.Debug(fmt.Sprintf("Auto-detected selector for %s: %s", result.Framework, actualSelector))

			mainContentSelection := detect.SelectByPriority(doc, actualSelector)
			candidate := mainContentSelection.Clone()
			if result.Exclude != "" {
				candidate.Find(result.Exclude).Remove()
			}
			stripped := stripBreadcrumbs(candidate)
			if !hasExtractableContent(candidate) {
				taskLog.Warn(fmt.Sprintf(
					"Detected selector '%s' yielded no content (%d element(s) matched), falling back to readability",
					actualSelector, mainContentSelection.Length()))
				extractedContent, extractedTitle, extractErr := cp.extractReadable(doc, finalURL, taskLog)
				if extractErr != nil {
					err = fmt.Errorf(
						"%w: selector '%s' yielded no content and readability failed for '%s': %v",
						utils.ErrContentSelector, actualSelector, finalURL.String(), extractErr, //nolint:errorlint // extractErr is supplemental
					)
					taskLog.Warn(err.Error())
					return nil, pageTitle, err
				}
				mainContent = extractedContent
				if trimmedTitle := strings.TrimSpace(extractedTitle); trimmedTitle != "" {
					pageTitle = trimmedTitle
				}
			} else {
				mainContent = candidate
				logStrippedBreadcrumbs(taskLog, stripped)
			}
		}
	} else {
		mainContentSelection := detect.SelectByPriority(doc, siteCfg.ContentSelector)
		mainContent = mainContentSelection.Clone()
		stripped := stripBreadcrumbs(mainContent)
		if !hasExtractableContent(mainContent) {
			err = fmt.Errorf("%w: selector '%s' yielded no content on page '%s' (%d element(s) matched)",
				utils.ErrContentSelector, siteCfg.ContentSelector, finalURL.String(), mainContentSelection.Length())
			taskLog.Warn(err.Error())
			return nil, pageTitle, err
		}
		logStrippedBreadcrumbs(taskLog, stripped)
		taskLog.Debug(fmt.Sprintf("Found main content using selector '%s'", siteCfg.ContentSelector))
	}

	return mainContent, pageTitle, nil
}

// SavedPage is what ProcessAndSaveContent wrote. Links and Images are the
// page's Markdown link and image targets as absolute URLs.
type SavedPage struct {
	Path       string
	Markdown   []byte
	ImageCount int
	Links      []string
	Images     []string
}

// ProcessAndSaveContent processes images and internal links on the already-selected
// main content, converts it to Markdown, prepends YAML frontmatter, and writes the
// file to a path derived from finalURL and siteOutputDir.
func (cp *ContentProcessor) ProcessAndSaveContent(
	mainContent *goquery.Selection,
	pageTitle string,
	finalURL *url.URL,
	siteCfg *config.SiteConfig,
	siteOutputDir string,
	currentDepth int,
	taskLog *slog.Logger,
	ctx context.Context,
) (page SavedPage, err error) {
	taskLog = taskLog.With("page_title", pageTitle)

	currentPageFullOutputPath, pageInScope := cp.OutputPathForURL(finalURL, siteCfg, siteOutputDir)
	if !pageInScope {
		err = fmt.Errorf("%w: output path calculation failed unexpectedly for in-scope URL '%s'", utils.ErrScopeViolation, finalURL.String())
		taskLog.Error(err.Error())
		return SavedPage{}, err
	}

	currentPageOutputDir := filepath.Dir(currentPageFullOutputPath)
	// localRefs maps each rewritten link and image path back to its source URL.
	localRefs := map[string]string{}

	imageMap, _ := cp.imgProcessor.ProcessImages(mainContent, finalURL, siteCfg, siteOutputDir, taskLog, ctx)

	imgRewriteCount, imgRemoveCount, imgSkippedCount := 0, 0, 0
	mainContent.Find("img").Each(func(i int, element *goquery.Selection) {
		status, _ := element.Attr("data-crawl-status")
		originalSrc, srcExists := element.Attr("src")
		element.RemoveAttr("data-crawl-status")

		switch status {
		case "success", "pending-download": // Check map for actual result
			if !srcExists { // Should not happen if status was set
				element.Remove()
				imgRemoveCount++
				taskLog.Warn(fmt.Sprintf("Image status '%s' but missing src. Removing.", status))
				return
			}
			absImgURL, resolveErr := finalURL.Parse(originalSrc)
			if resolveErr != nil { // Should not happen if parsed before
				element.Remove()
				imgRemoveCount++
				taskLog.Warn(fmt.Sprintf("Could not re-parse original src '%s'. Removing tag. Error: %v", originalSrc, resolveErr))
				return
			}

			if imgData, ok := imageMap[absImgURL.String()]; ok && imgData.LocalPath != "" {
				absoluteImagePath := filepath.Join(siteOutputDir, imgData.LocalPath)
				relativeImagePath, relErr := filepath.Rel(currentPageOutputDir, absoluteImagePath)
				if relErr != nil {
					taskLog.Warn(fmt.Sprintf("Could not calculate relative image path from '%s' to '%s' for src '%s': %v. Removing image tag.", currentPageOutputDir, absoluteImagePath, originalSrc, relErr))
					element.Remove()
					imgRemoveCount++
					return
				}

				finalImageSrc := filepath.ToSlash(relativeImagePath)
				element.SetAttr("src", finalImageSrc)
				localRefs[finalImageSrc] = absImgURL.String()
				if imgData.Caption != "" {
					element.SetAttr("alt", imgData.Caption)
				} else {
					element.RemoveAttr("alt")
				}
				imgRewriteCount++
			} else {
				element.Remove()
				imgRemoveCount++
				taskLog.Debug(fmt.Sprintf("Removing image tag for failed download/lookup: src='%s' (Status: %s)", originalSrc, status))
			}
		case "error-parse", "error-normalize", "error-db", "error-filesystem":
			element.Remove()
			imgRemoveCount++
			taskLog.Debug(fmt.Sprintf("Removing image tag due to fatal error: src='%s' (Status: %s)", originalSrc, status))
		case "skipped-config", "skipped-empty-src", "skipped-data-uri", "skipped-scheme", "skipped-domain", "skipped-robots":
			imgSkippedCount++
			if absImgURL, err := finalURL.Parse(originalSrc); srcExists && err == nil && (absImgURL.Scheme == "http" || absImgURL.Scheme == "https") {
				element.SetAttr("src", absImgURL.String())
			}
			taskLog.Debug(fmt.Sprintf("Leaving skipped image tag: src='%s' (Status: %s)", originalSrc, status))
		default:
			imgSkippedCount++
			taskLog.Warn(fmt.Sprintf("Image tag with unexpected status '%s': src='%s'. Leaving tag.", status, originalSrc))
		}
	})
	taskLog.Debug(fmt.Sprintf("Image handling complete: Rewrote %d, Removed %d, Left Skipped %d.", imgRewriteCount, imgRemoveCount, imgSkippedCount))

	_, linkRewriteErr := cp.rewriteInternalLinks(mainContent, finalURL, currentPageFullOutputPath, siteCfg, siteOutputDir, localRefs, taskLog)
	if linkRewriteErr != nil {
		taskLog.Warn(fmt.Sprintf("Non-fatal error during internal link rewriting: %v", linkRewriteErr))
	}

	cp.CleanupHTML(mainContent)

	markdownContent, convErr := ToMarkdown(mainContent)
	if convErr != nil {
		err = fmt.Errorf("%w: %w", utils.ErrParsing, convErr)
		taskLog.Error(err.Error())
		return SavedPage{}, err
	}
	markdownContent = EnsureTitleHeading(markdownContent, pageTitle)

	outputDirForFile := filepath.Dir(currentPageFullOutputPath)
	if mkdirErr := os.MkdirAll(outputDirForFile, 0755); mkdirErr != nil {
		err = fmt.Errorf("%w: creating output directory '%s': %w", utils.ErrFilesystem, outputDirForFile, mkdirErr)
		taskLog.Error(err.Error())
		return SavedPage{}, err
	}

	fileContent := buildPageFrontmatter(pageTitle, finalURL.String(), markdownContent, currentDepth) + markdownContent
	writeErr := os.WriteFile(currentPageFullOutputPath, []byte(fileContent), 0644)
	if writeErr != nil {
		err = fmt.Errorf("%w: saving markdown '%s': %w", utils.ErrFilesystem, currentPageFullOutputPath, writeErr)
		taskLog.Error(err.Error())
		return SavedPage{}, err
	}

	taskLog.Info(fmt.Sprintf("Saved Markdown (%d bytes): %s", len(fileContent), currentPageFullOutputPath))
	taskLog.Debug("Content extraction, processing, and saving complete.")
	links, images := AbsoluteRefs(markdownContent, finalURL, localRefs)
	return SavedPage{
		Path:       currentPageFullOutputPath,
		Markdown:   []byte(markdownContent),
		ImageCount: imgRewriteCount,
		Links:      links,
		Images:     images,
	}, nil
}

// OutputPathForURL maps a crawled URL to its Markdown file under siteOutputDir,
// or ("", false) when the URL is out of scope. Distinct URL paths map to
// distinct files (letter case aside); see utils.SafeSegment.
func (cp *ContentProcessor) OutputPathForURL(targetURL *url.URL, siteCfg *config.SiteConfig, siteOutputDir string) (string, bool) {
	if (targetURL.Scheme != "http" && targetURL.Scheme != "https") ||
		!parse.SameHost(targetURL.Hostname(), siteCfg.AllowedDomain) {
		return "", false
	}
	targetPath := targetURL.Path
	if targetPath == "" {
		targetPath = "/"
	}
	if !strings.HasPrefix(targetPath, siteCfg.AllowedPathPrefix) {
		return "", false
	}

	outputFilename := "index.md"
	outputSubDir := siteOutputDir

	normalizedPath := strings.TrimSuffix(targetPath, "/")
	if normalizedPath == "" {
		normalizedPath = "/"
	}
	// normalizedPath has lost its trailing slash, so the prefix must too, or
	// the prefix root itself ("/docs/" -> "/docs") would keep its full path.
	relativePath := strings.TrimPrefix(normalizedPath, strings.TrimSuffix(siteCfg.AllowedPathPrefix, "/"))
	relativePath = strings.TrimPrefix(relativePath, "/")

	if parts := strings.FieldsFunc(relativePath, func(r rune) bool { return r == '/' }); len(parts) > 0 {
		last := parts[len(parts)-1]
		if ext := path.Ext(last); pageExtensions[strings.ToLower(ext)] && len(last) > len(ext) {
			outputFilename = cp.entryName(strings.TrimSuffix(last, ext), ".md", len(parts) == 1, siteCfg)
			parts = parts[:len(parts)-1]
		}
		dirs := make([]string, len(parts))
		for i, part := range parts {
			dirs[i] = cp.entryName(part, "", i == 0, siteCfg)
		}
		if len(dirs) > 0 {
			outputSubDir = filepath.Join(siteOutputDir, filepath.Join(dirs...))
		}
	}

	fullPath := filepath.Join(outputSubDir, outputFilename)

	// Defense in depth: even if upstream sanitization is bypassed, ensure the
	// resolved path stays under siteOutputDir. This blocks any URL whose path
	// segments resolve (via filepath.Join) outside the site's output tree.
	if !utils.IsWithinDir(siteOutputDir, fullPath) {
		return "", false
	}
	return fullPath, true
}

// pageExtensions are stripped from a URL's last segment; any other dotted name
// ("v1.2", "fastapi.HTTPException") is a page of its own, saved as a directory.
var pageExtensions = map[string]bool{
	".html": true, ".htm": true, ".xhtml": true, ".shtml": true,
	".php": true, ".asp": true, ".aspx": true, ".jsp": true, ".md": true,
}

// nonPageExtensions mark links to files the crawler never saves as pages, so a
// rewritten .md link to them would point at nothing.
var nonPageExtensions = map[string]bool{
	".pdf": true, ".zip": true, ".gz": true, ".tgz": true, ".tar": true, ".bz2": true, ".xz": true, ".7z": true,
	".whl": true, ".jar": true, ".exe": true, ".dmg": true, ".msi": true, ".deb": true, ".rpm": true,
	".png": true, ".jpg": true, ".jpeg": true, ".gif": true, ".svg": true, ".webp": true, ".ico": true,
	".mp3": true, ".mp4": true, ".webm": true, ".mov": true,
	".csv": true, ".json": true, ".xml": true, ".txt": true, ".epub": true,
}

// entryName is the on-disk name for one URL path segment plus suffix. In the
// site root it must not take the name of a file the crawler writes there.
func (cp *ContentProcessor) entryName(seg, suffix string, inRoot bool, siteCfg *config.SiteConfig) string {
	name := utils.SafeSegment(seg) + suffix
	if inRoot && cp.isGeneratedRootFile(name, siteCfg) {
		name = utils.HashedSegment(seg) + suffix
	}
	return name
}

func (cp *ContentProcessor) isGeneratedRootFile(name string, siteCfg *config.SiteConfig) bool {
	appCfg := cp.appCfg
	if appCfg == nil {
		appCfg = &config.AppConfig{}
	}
	for _, f := range []string{config.LLMsTxtFilename, config.LLMsFullTxtFilename, config.GetEffectiveJSONLOutputFilename(siteCfg, appCfg)} {
		if strings.EqualFold(name, f) {
			return true
		}
	}
	return false
}

// visibleText trims whitespace and zero-width characters, so anchors that
// render as nothing (Docusaurus hash-links use U+200B) compare equal to "".
func visibleText(s *goquery.Selection) string {
	return strings.TrimFunc(s.Text(), func(r rune) bool {
		switch r {
		case '\u200b', '\u200c', '\u200d', '\ufeff':
			return true
		}
		return unicode.IsSpace(r)
	})
}

// hasExtractableContent reports whether a selection is worth saving. Matching
// an element is not enough: a site can render some pages through a different
// template that leaves the content container present but empty (MkDocs
// Material's own landing page is literally "<article class=md-content__inner> </article>"),
// which would otherwise be written out as a blank page. Embedded media counts,
// so a page whose content region is only a diagram or table is not discarded.
func hasExtractableContent(s *goquery.Selection) bool {
	if visibleText(s) != "" {
		return true
	}
	return s.Find("img, picture, video, audio, svg, iframe, table, pre").Length() > 0
}

const (
	breadcrumbMarkers    = "[class*='breadcrumb' i], [id*='breadcrumb' i], [aria-label*='breadcrumb' i], [itemtype*='BreadcrumbList']"
	breadcrumbContainers = "nav, ol, ul, div"
	maxBreadcrumbText    = 200
	// Headings under these aren't page headings; readability's scope is the whole
	// body. header is left out: themes put the page's own h1 in an article header.
	headingChrome = "nav, aside, footer, template"
)

// stripBreadcrumbs removes short marked containers that come before the first
// page heading; component docs put their breadcrumb demos after one.
func stripBreadcrumbs(scope *goquery.Selection) int {
	isPageHeading := func(h *goquery.Selection) bool {
		return h.ParentsUntilSelection(scope).Filter(headingChrome).Length() == 0
	}
	var picked []*goquery.Selection
	scope.Find("*").EachWithBreak(func(_ int, s *goquery.Selection) bool {
		if s.Is("h1, h2, h3") && isPageHeading(s) {
			return false
		}
		if !s.Is(breadcrumbContainers) || !s.Is(breadcrumbMarkers) {
			return true
		}
		if s.Find("h1, h2, h3").FilterFunction(func(_ int, h *goquery.Selection) bool { return isPageHeading(h) }).Length() > 0 {
			return true
		}
		for _, p := range picked {
			if p.Contains(s.Get(0)) {
				return true
			}
		}
		if len(strings.Join(strings.Fields(s.Text()), " ")) <= maxBreadcrumbText {
			picked = append(picked, s)
		}
		return true
	})
	for _, s := range picked {
		s.Remove()
	}
	return len(picked)
}

func logStrippedBreadcrumbs(log *slog.Logger, n int) {
	if n > 0 {
		log.Debug(fmt.Sprintf("Removed %d breadcrumb element(s)", n))
	}
}

// extractReadable strips breadcrumbs from a copy of doc first, since readability's
// output drops the class and aria markers; doc stays intact for link following.
func (cp *ContentProcessor) extractReadable(doc *goquery.Document, pageURL *url.URL, log *slog.Logger) (*goquery.Selection, string, error) {
	if doc.Find("body").Find(breadcrumbMarkers).Length() == 0 {
		return cp.readabilityExtractor.Extract(doc, pageURL)
	}
	clean := goquery.CloneDocument(doc)
	logStrippedBreadcrumbs(log, stripBreadcrumbs(clean.Find("body")))
	return cp.readabilityExtractor.Extract(clean, pageURL)
}

// CleanupHTML removes framework-specific noise before markdown conversion
// (Sphinx headerlinks, RTD edit links, generic permalink anchors).
func (cp *ContentProcessor) CleanupHTML(content *goquery.Selection) {
	content.Find("a.headerlink").Remove()
	content.Find("a.edit-on-github").Remove()
	content.Find("a.permalink").Remove()
	content.Find("a[title='Permalink to this heading']").Remove()
	content.Find("a[title='Link to this heading']").Remove()

	content.Find("a").Each(func(i int, s *goquery.Selection) {
		text := visibleText(s)
		href, _ := s.Attr("href")
		if text == "¶" || text == "#" || (text == "" && strings.HasPrefix(href, "#")) {
			s.Remove()
		}
	})

	// mdBook, Docker, and Sphinx toc-backrefs wrap the whole heading in a
	// same-page anchor, which would otherwise render as "# [Title](\#title)".
	// Matched on text rather than href because Sphinx points these at a
	// generated id ("#id2") that never matches the heading's own id. Anchors
	// pointing off-page are left alone, so headings that are genuine links
	// (changelog entries linking to a diff) survive.
	content.Find("h1, h2, h3, h4, h5, h6").Each(func(i int, heading *goquery.Selection) {
		headingText := visibleText(heading)
		if headingText == "" {
			return
		}
		heading.Find("a").Each(func(j int, a *goquery.Selection) {
			if href, ok := a.Attr("href"); !ok || !strings.HasPrefix(href, "#") {
				return
			}
			if visibleText(a) == headingText {
				a.Contents().Unwrap()
			}
		})
	})
}

// rewriteInternalLinks converts in-scope hrefs to relative filesystem paths and makes the
// remaining relative hrefs absolute.
// Returns the number of links rewritten and the first non-fatal error.
func (cp *ContentProcessor) rewriteInternalLinks(
	mainContent *goquery.Selection,
	finalURL *url.URL,
	currentPageFullOutputPath string,
	siteCfg *config.SiteConfig,
	siteOutputDir string,
	localRefs map[string]string,
	taskLog *slog.Logger,
) (rewriteCount int, err error) {
	taskLog.Debug("Rewriting internal links...")
	var firstError error

	currentPageOutputDir := filepath.Dir(currentPageFullOutputPath)

	mainContent.Find("a[href]").Each(func(index int, element *goquery.Selection) {
		href, exists := element.Attr("href")
		if !exists || href == "" {
			return
		}

		if strings.HasPrefix(href, "#") {
			return
		}
		// Skip non-HTTP URIs; a scheme only appears before the first slash, so
		// colons in paths like /foo:bar are safe.
		if colonIdx := strings.Index(href, ":"); colonIdx >= 0 {
			slashIdx := strings.Index(href, "/")
			scheme := strings.ToLower(href[:colonIdx])
			if (slashIdx < 0 || colonIdx < slashIdx) && scheme != "http" && scheme != "https" {
				return
			}
		}

		linkURL, parseErr := finalURL.Parse(href)
		if parseErr != nil {
			taskLog.Warn(fmt.Sprintf("Skipping rewrite for unparseable link href '%s': %v", href, parseErr))
			if firstError == nil {
				firstError = parseErr
			}
			return
		}

		// The saved page is the query-less one, so it can't show what a query selects.
		if nonPageExtensions[strings.ToLower(path.Ext(linkURL.Path))] || linkURL.RawQuery != "" {
			element.SetAttr("href", linkURL.String())
			return
		}

		targetOutputPath, isInScope := cp.OutputPathForURL(linkURL, siteCfg, siteOutputDir)
		if !isInScope {
			// A relative href to a page outside the crawl resolves nowhere in the saved output.
			element.SetAttr("href", linkURL.String())
			return
		}

		relativePath, relErr := filepath.Rel(currentPageOutputDir, targetOutputPath)
		if relErr != nil {
			taskLog.Warn(fmt.Sprintf("Could not calculate relative path from '%s' to '%s' for link '%s': %v. Keeping original.", currentPageOutputDir, targetOutputPath, href, relErr))
			if firstError == nil {
				firstError = relErr
			}
			return
		}

		relativePath = filepath.ToSlash(relativePath)
		if _, seen := localRefs[relativePath]; !seen {
			target := *linkURL
			target.Fragment, target.RawFragment = "", ""
			localRefs[relativePath] = target.String()
		}
		if linkURL.Fragment != "" {
			relativePath += "#" + linkURL.Fragment
		}

		element.SetAttr("href", relativePath)
		rewriteCount++
	})

	taskLog.Debug(fmt.Sprintf("Rewrote %d internal links.", rewriteCount))
	return rewriteCount, firstError
}
