// Package web provides a zero-cost ($0) web-to-markdown and search pipeline
// supporting direct Markdown negotiation, pure-Go local HTML extraction,
// keyless r.jina.ai fallback, keyless DuckDuckGo HTML search, and optional
// self-hosted Firecrawl Local (optional).
package web

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"lostra/internal/config"
)

const defaultUserAgent = "Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36 (KHTML, like Gecko) lostra/0.5"

// FetchResult holds extracted Markdown and provider provenance for a fetched URL.
type FetchResult struct {
	URL         string `json:"url"`
	Title       string `json:"title,omitempty"`
	Markdown    string `json:"markdown"`
	Provider    string `json:"provider"` // firecrawl-local | direct-md | local-extractor | jina-reader
	RateLimited bool   `json:"rate_limited,omitempty"`
}

// SearchResult represents a single web search hit.
type SearchResult struct {
	Title   string `json:"title"`
	URL     string `json:"url"`
	Snippet string `json:"snippet,omitempty"`
}

// Reader executes free-only web fetches and searches with optional Firecrawl Local priority.
type Reader struct {
	cfg        config.WebConfig
	httpClient *http.Client
	jinaBase   string
	ddgBase    string
}

// NewReader creates a Reader configured from cfg.
func NewReader(cfg config.WebConfig) *Reader {
	timeout := time.Duration(cfg.TimeoutMs) * time.Millisecond
	if timeout <= 0 {
		timeout = 20 * time.Second
	}
	return &Reader{
		cfg:        cfg,
		httpClient: &http.Client{Timeout: timeout},
		jinaBase:   "https://r.jina.ai/",
		ddgBase:    "https://html.duckduckgo.com/html/",
	}
}

// ProbeFirecrawlHealth checks GET <baseURL>/health and auth status.
func ProbeFirecrawlHealth(ctx context.Context, baseURL, token string) (bool, string, error) {
	base := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if base == "" {
		return false, "no firecrawl_url configured", errors.New("firecrawl_url is empty")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"/health", nil)
	if err != nil {
		return false, err.Error(), err
	}
	if strings.TrimSpace(token) != "" {
		req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(token))
	}
	client := &http.Client{Timeout: 5 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return false, fmt.Sprintf("unreachable (%v)", err), err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 2048))
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return false, fmt.Sprintf("HTTP %d (bearer token required or invalid)", resp.StatusCode), fmt.Errorf("unauthorized HTTP %d", resp.StatusCode)
	}
	if resp.StatusCode != http.StatusOK {
		return false, fmt.Sprintf("HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body))), fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	return true, fmt.Sprintf("online (%s)", strings.TrimSpace(string(body))), nil
}

// Fetch retrieves rawURL as clean Markdown using Firecrawl Local (if configured
// and healthy) followed by direct-md -> local-extractor -> keyless jina-reader.
func (r *Reader) Fetch(ctx context.Context, rawURL string) (FetchResult, error) {
	if !r.cfg.Enabled {
		return FetchResult{}, errors.New("web access is disabled in config")
	}
	parsed, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") {
		return FetchResult{}, fmt.Errorf("invalid http/https URL: %q", rawURL)
	}
	if ctx == nil {
		ctx = context.Background()
	}

	// 0. Firecrawl Local (self-hosted NAS / LAN) if configured.
	if strings.TrimSpace(r.cfg.FirecrawlURL) != "" {
		if fcRes, fcErr := r.fetchViaFirecrawlLocal(ctx, rawURL); fcErr == nil && strings.TrimSpace(fcRes.Markdown) != "" {
			return fcRes, nil
		}
	}

	// 1 & 2. Direct Markdown negotiation or local HTML-to-Markdown extraction.
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return FetchResult{}, err
	}
	req.Header.Set("User-Agent", defaultUserAgent)
	req.Header.Set("Accept", "text/markdown, text/plain;q=0.9, text/html;q=0.8")

	var localRes FetchResult
	var localErr error
	resp, err := r.httpClient.Do(req)
	if err != nil {
		localErr = err
	} else {
		defer resp.Body.Close()
		bodyBytes, readErr := io.ReadAll(io.LimitReader(resp.Body, 4*1024*1024))
		if readErr != nil {
			localErr = readErr
		} else if resp.StatusCode >= 400 {
			localErr = fmt.Errorf("HTTP %d", resp.StatusCode)
		} else {
			ct := strings.ToLower(resp.Header.Get("Content-Type"))
			body := string(bodyBytes)
			if isDirectMarkdown(ct, rawURL, body) {
				return FetchResult{
					URL:      rawURL,
					Title:    extractMarkdownTitle(body),
					Markdown: strings.TrimSpace(body),
					Provider: "direct-md",
				}, nil
			}
			title, md := htmlToMarkdown(body)
			localRes = FetchResult{
				URL:      rawURL,
				Title:    title,
				Markdown: md,
				Provider: "local-extractor",
			}
			if passesQualityGate(md) {
				return localRes, nil
			}
		}
	}

	// 3. Keyless r.jina.ai fallback for JS-rendered SPAs or blocked direct fetches.
	jinaRes, jinaErr := r.fetchViaJina(ctx, rawURL)
	if jinaErr == nil && strings.TrimSpace(jinaRes.Markdown) != "" {
		return jinaRes, nil
	}
	if jinaRes.RateLimited {
		if strings.TrimSpace(localRes.Markdown) != "" {
			localRes.RateLimited = true
			return localRes, nil
		}
		return jinaRes, jinaErr
	}
	if strings.TrimSpace(localRes.Markdown) != "" {
		return localRes, nil
	}
	if jinaErr != nil {
		return FetchResult{}, jinaErr
	}
	if localErr != nil {
		return FetchResult{}, localErr
	}
	return FetchResult{}, errors.New("failed to extract readable markdown from URL")
}

// Search performs a free web search using Firecrawl Local /v2/search (if
// configured and healthy) with automatic keyless DuckDuckGo HTML fallback.
func (r *Reader) Search(ctx context.Context, query string, limit int) ([]SearchResult, string, error) {
	if !r.cfg.Enabled {
		return nil, "", errors.New("web access is disabled in config")
	}
	q := strings.TrimSpace(query)
	if q == "" {
		return nil, "", errors.New("search query is required")
	}
	if limit <= 0 {
		limit = 5
	}
	if limit > 15 {
		limit = 15
	}
	if ctx == nil {
		ctx = context.Background()
	}

	if strings.TrimSpace(r.cfg.FirecrawlURL) != "" {
		if hits, err := r.searchViaFirecrawlLocal(ctx, q, limit); err == nil && len(hits) > 0 {
			return hits, "firecrawl-local", nil
		}
	}

	hits, err := r.searchViaDuckDuckGo(ctx, q, limit)
	if err != nil {
		return nil, "duckduckgo-html", err
	}
	return hits, "duckduckgo-html", nil
}

func (r *Reader) fetchViaFirecrawlLocal(ctx context.Context, targetURL string) (FetchResult, error) {
	base := strings.TrimRight(strings.TrimSpace(r.cfg.FirecrawlURL), "/")
	payload, _ := json.Marshal(map[string]any{
		"url":     targetURL,
		"formats": []string{"markdown"},
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, base+"/v2/scrape", bytes.NewReader(payload))
	if err != nil {
		return FetchResult{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	if tok := strings.TrimSpace(r.cfg.FirecrawlToken); tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	resp, err := r.httpClient.Do(req)
	if err != nil {
		return FetchResult{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return FetchResult{}, fmt.Errorf("firecrawl-local HTTP %d", resp.StatusCode)
	}
	var parsed struct {
		Success bool `json:"success"`
		Data    struct {
			Markdown string `json:"markdown"`
			Metadata struct {
				Title string `json:"title"`
			} `json:"metadata"`
		} `json:"data"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 4*1024*1024)).Decode(&parsed); err != nil {
		return FetchResult{}, err
	}
	md := strings.TrimSpace(parsed.Data.Markdown)
	if md == "" {
		return FetchResult{}, errors.New("firecrawl-local returned empty markdown")
	}
	return FetchResult{
		URL:      targetURL,
		Title:    strings.TrimSpace(parsed.Data.Metadata.Title),
		Markdown: md,
		Provider: "firecrawl-local",
	}, nil
}

func (r *Reader) searchViaFirecrawlLocal(ctx context.Context, query string, limit int) ([]SearchResult, error) {
	base := strings.TrimRight(strings.TrimSpace(r.cfg.FirecrawlURL), "/")
	payload, _ := json.Marshal(map[string]any{
		"query": query,
		"limit": limit,
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, base+"/v2/search", bytes.NewReader(payload))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	if tok := strings.TrimSpace(r.cfg.FirecrawlToken); tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	resp, err := r.httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("firecrawl-local search HTTP %d", resp.StatusCode)
	}
	type fcSearchItem struct {
		Title       string `json:"title"`
		URL         string `json:"url"`
		Description string `json:"description"`
		Markdown    string `json:"markdown"`
	}
	var rawResp struct {
		Data json.RawMessage `json:"data"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 2*1024*1024)).Decode(&rawResp); err != nil {
		return nil, err
	}
	var items []fcSearchItem
	if len(rawResp.Data) > 0 {
		trimmed := strings.TrimSpace(string(rawResp.Data))
		if strings.HasPrefix(trimmed, "[") {
			if err := json.Unmarshal(rawResp.Data, &items); err != nil {
				return nil, err
			}
		} else if strings.HasPrefix(trimmed, "{") {
			var obj struct {
				Web []fcSearchItem `json:"web"`
			}
			if err := json.Unmarshal(rawResp.Data, &obj); err != nil {
				return nil, err
			}
			items = obj.Web
		}
	}
	var hits []SearchResult
	for _, item := range items {
		if item.URL == "" {
			continue
		}
		snip := strings.TrimSpace(item.Description)
		if snip == "" && item.Markdown != "" {
			snip = strings.TrimSpace(item.Markdown)
			if len(snip) > 220 {
				snip = snip[:220] + "..."
			}
		}
		hits = append(hits, SearchResult{
			Title:   strings.TrimSpace(item.Title),
			URL:     strings.TrimSpace(item.URL),
			Snippet: snip,
		})
		if len(hits) >= limit {
			break
		}
	}
	return hits, nil
}

func (r *Reader) fetchViaJina(ctx context.Context, targetURL string) (FetchResult, error) {
	jCtx, cancel := context.WithTimeout(ctx, 12*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(jCtx, http.MethodGet, r.jinaBase+targetURL, nil)
	if err != nil {
		return FetchResult{}, err
	}
	req.Header.Set("User-Agent", defaultUserAgent)
	req.Header.Set("Accept", "text/markdown, text/plain")
	resp, err := r.httpClient.Do(req)
	if err != nil {
		return FetchResult{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusTooManyRequests {
		return FetchResult{URL: targetURL, Provider: "jina-reader", RateLimited: true},
			errors.New("r.jina.ai keyless rate limit hit (HTTP 429; 20 RPM per IP)")
	}
	if resp.StatusCode >= 400 {
		return FetchResult{}, fmt.Errorf("jina-reader HTTP %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 4*1024*1024))
	if err != nil {
		return FetchResult{}, err
	}
	md := strings.TrimSpace(string(body))
	return FetchResult{
		URL:      targetURL,
		Title:    extractMarkdownTitle(md),
		Markdown: md,
		Provider: "jina-reader",
	}, nil
}

func (r *Reader) searchViaDuckDuckGo(ctx context.Context, query string, limit int) ([]SearchResult, error) {
	target := r.ddgBase + "?q=" + url.QueryEscape(query)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", defaultUserAgent)
	resp, err := r.httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		return nil, fmt.Errorf("duckduckgo search HTTP %d", resp.StatusCode)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 2*1024*1024))
	if err != nil {
		return nil, err
	}
	return parseDuckDuckGoHTML(string(raw), limit), nil
}

func isDirectMarkdown(contentType, rawURL, body string) bool {
	if strings.Contains(contentType, "text/markdown") {
		return true
	}
	lowerBody := strings.ToLower(strings.TrimSpace(body))
	looksHTML := strings.HasPrefix(lowerBody, "<!doctype html") || strings.HasPrefix(lowerBody, "<html")
	if looksHTML {
		return false
	}
	if strings.Contains(contentType, "text/plain") {
		return true
	}
	lowerURL := strings.ToLower(rawURL)
	return strings.HasSuffix(lowerURL, ".md") || strings.HasSuffix(lowerURL, "/llms.txt")
}

func passesQualityGate(md string) bool {
	trimmed := strings.TrimSpace(md)
	if len(trimmed) < 200 {
		return false
	}
	lower := strings.ToLower(trimmed)
	for _, marker := range []string{
		"enable javascript",
		"please turn javascript on",
		"checking your browser",
		"just a moment...",
		"you need to enable javascript to run this app",
	} {
		if strings.Contains(lower, marker) {
			return false
		}
	}
	return true
}

func extractMarkdownTitle(md string) string {
	for _, line := range strings.Split(md, "\n") {
		t := strings.TrimSpace(line)
		if strings.HasPrefix(t, "# ") {
			return strings.TrimSpace(strings.TrimPrefix(t, "# "))
		}
		if strings.HasPrefix(t, "Title:") {
			return strings.TrimSpace(strings.TrimPrefix(t, "Title:"))
		}
	}
	return ""
}

var (
	reTitle        = regexp.MustCompile(`(?is)<title[^>]*>(.*?)</title>`)
	reNoiseBlock   = regexp.MustCompile(`(?is)<(script|style|noscript|svg|nav|footer|header|aside|iframe)[^>]*>.*?</(script|style|noscript|svg|nav|footer|header|aside|iframe)>`)
	reMainBlock    = regexp.MustCompile(`(?is)<(article|main)[^>]*>(.*?)</(article|main)>`)
	rePreBlock     = regexp.MustCompile(`(?is)<pre[^>]*>(.*?)</pre>`)
	reHeading      = regexp.MustCompile(`(?is)<h([1-6])[^>]*>(.*?)</h[1-6]>`)
	reLink         = regexp.MustCompile(`(?is)<a[^>]*href=["']([^"']+)["'][^>]*>(.*?)</a>`)
	reListItem     = regexp.MustCompile(`(?is)<li[^>]*>(.*?)</li>`)
	reBlockquote   = regexp.MustCompile(`(?is)<blockquote[^>]*>(.*?)</blockquote>`)
	reStrong       = regexp.MustCompile(`(?is)<(strong|b)[^>]*>(.*?)</(strong|b)>`)
	reEm           = regexp.MustCompile(`(?is)<(em|i)[^>]*>(.*?)</(em|i)>`)
	reInlineCode   = regexp.MustCompile(`(?is)<code[^>]*>(.*?)</code>`)
	reBreak        = regexp.MustCompile(`(?is)<br\s*/?>`)
	reHR           = regexp.MustCompile(`(?is)<hr\s*/?>`)
	reBlockTag     = regexp.MustCompile(`(?is)</?(p|div|section|tr|table|thead|tbody|ul|ol|dl|dt|dd)[^>]*>`)
	reCellEnd      = regexp.MustCompile(`(?is)</t[dh]>`)
	reAllTags      = regexp.MustCompile(`(?is)<[^>]+>`)
	reMultiBlank   = regexp.MustCompile(`\n{3,}`)
	reDDGResult    = regexp.MustCompile(`(?is)<a[^>]*class=["'][^"']*result__a[^"']*["'][^>]*href=["']([^"']+)["'][^>]*>(.*?)</a>`)
	reDDGSnippet   = regexp.MustCompile(`(?is)<a[^>]*class=["'][^"']*result__snippet[^"']*["'][^>]*>(.*?)</a>`)
)

func htmlToMarkdown(raw string) (title, md string) {
	if m := reTitle.FindStringSubmatch(raw); len(m) >= 2 {
		title = strings.TrimSpace(html.UnescapeString(reAllTags.ReplaceAllString(m[1], "")))
	}

	body := raw
	if m := reMainBlock.FindStringSubmatch(raw); len(m) >= 3 && len(strings.TrimSpace(m[2])) > 120 {
		body = m[2]
	}
	body = reNoiseBlock.ReplaceAllString(body, "\n")

	body = rePreBlock.ReplaceAllStringFunc(body, func(s string) string {
		m := rePreBlock.FindStringSubmatch(s)
		if len(m) < 2 {
			return s
		}
		code := html.UnescapeString(reAllTags.ReplaceAllString(m[1], ""))
		return "\n```\n" + strings.TrimSpace(code) + "\n```\n"
	})
	body = reHeading.ReplaceAllStringFunc(body, func(s string) string {
		m := reHeading.FindStringSubmatch(s)
		if len(m) < 3 {
			return s
		}
		lvl := int(m[1][0] - '0')
		if lvl < 1 || lvl > 6 {
			lvl = 2
		}
		txt := cleanInlineText(m[2])
		if txt == "" {
			return ""
		}
		return "\n" + strings.Repeat("#", lvl) + " " + txt + "\n\n"
	})
	body = reLink.ReplaceAllStringFunc(body, func(s string) string {
		m := reLink.FindStringSubmatch(s)
		if len(m) < 3 {
			return s
		}
		label := cleanInlineText(m[2])
		href := strings.TrimSpace(html.UnescapeString(m[1]))
		if label == "" {
			return href
		}
		if href == "" || strings.HasPrefix(href, "#") || strings.HasPrefix(strings.ToLower(href), "javascript:") {
			return label
		}
		return fmt.Sprintf("[%s](%s)", label, href)
	})
	body = reStrong.ReplaceAllStringFunc(body, func(s string) string {
		m := reStrong.FindStringSubmatch(s)
		if len(m) < 3 {
			return s
		}
		return "**" + cleanInlineText(m[2]) + "**"
	})
	body = reEm.ReplaceAllStringFunc(body, func(s string) string {
		m := reEm.FindStringSubmatch(s)
		if len(m) < 3 {
			return s
		}
		return "*" + cleanInlineText(m[2]) + "*"
	})
	body = reInlineCode.ReplaceAllStringFunc(body, func(s string) string {
		m := reInlineCode.FindStringSubmatch(s)
		if len(m) < 2 {
			return s
		}
		return "`" + cleanInlineText(m[1]) + "`"
	})
	body = reBlockquote.ReplaceAllStringFunc(body, func(s string) string {
		m := reBlockquote.FindStringSubmatch(s)
		if len(m) < 2 {
			return s
		}
		txt := cleanInlineText(m[1])
		if txt == "" {
			return ""
		}
		return "\n> " + txt + "\n\n"
	})
	body = reListItem.ReplaceAllStringFunc(body, func(s string) string {
		m := reListItem.FindStringSubmatch(s)
		if len(m) < 2 {
			return s
		}
		txt := cleanInlineText(m[1])
		if txt == "" {
			return ""
		}
		return "\n- " + txt
	})

	body = reBreak.ReplaceAllString(body, "\n")
	body = reHR.ReplaceAllString(body, "\n---\n")
	body = reCellEnd.ReplaceAllString(body, " | ")
	body = reBlockTag.ReplaceAllString(body, "\n")
	body = reAllTags.ReplaceAllString(body, "")
	body = html.UnescapeString(body)

	lines := strings.Split(body, "\n")
	cleaned := make([]string, 0, len(lines))
	for _, line := range lines {
		t := strings.TrimSpace(line)
		cleaned = append(cleaned, t)
	}
	md = strings.TrimSpace(reMultiBlank.ReplaceAllString(strings.Join(cleaned, "\n"), "\n\n"))
	if title != "" && !strings.HasPrefix(md, "# ") {
		md = "# " + title + "\n\n" + md
	}
	return title, strings.TrimSpace(md)
}

func cleanInlineText(s string) string {
	stripped := reAllTags.ReplaceAllString(s, "")
	unescaped := html.UnescapeString(stripped)
	return strings.Join(strings.Fields(unescaped), " ")
}

func parseDuckDuckGoHTML(raw string, limit int) []SearchResult {
	links := reDDGResult.FindAllStringSubmatch(raw, -1)
	snippets := reDDGSnippet.FindAllStringSubmatch(raw, -1)
	var out []SearchResult
	for i, m := range links {
		if len(m) < 3 {
			continue
		}
		rawHref := html.UnescapeString(m[1])
		resolved := resolveDDGRedirect(rawHref)
		title := cleanInlineText(m[2])
		snip := ""
		if i < len(snippets) && len(snippets[i]) >= 2 {
			snip = cleanInlineText(snippets[i][1])
		}
		if resolved == "" || title == "" {
			continue
		}
		out = append(out, SearchResult{
			Title:   title,
			URL:     resolved,
			Snippet: snip,
		})
		if len(out) >= limit {
			break
		}
	}
	return out
}

func resolveDDGRedirect(href string) string {
	if strings.HasPrefix(href, "//") {
		href = "https:" + href
	}
	u, err := url.Parse(href)
	if err != nil {
		return href
	}
	if uddg := u.Query().Get("uddg"); uddg != "" {
		return uddg
	}
	return href
}
