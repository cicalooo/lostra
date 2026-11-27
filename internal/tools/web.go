package tools

import (
	"context"
	"fmt"
	"strings"

	"lostra/internal/web"
)

// WebFetchTool retrieves a URL as clean Markdown via free-only providers and
// optional Firecrawl Local.
type WebFetchTool struct{}

func (t *WebFetchTool) Name() string   { return "web_fetch" }
func (t *WebFetchTool) ReadOnly() bool { return true }
func (t *WebFetchTool) Description() string {
	return "Fetch any HTTP/HTTPS URL as clean Markdown using Firecrawl Local (if configured) or free zero-key extractors."
}
func (t *WebFetchTool) Parameters() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"url": map[string]any{"type": "string", "description": "HTTP or HTTPS URL to fetch"},
		},
		"required": []string{"url"},
	}
}

func (t *WebFetchTool) Execute(ctx context.Context, ec ExecContext, args map[string]any) (Result, error) {
	rawURL := strings.TrimSpace(argString(args, "url"))
	if rawURL == "" {
		return Result{OK: false, Summary: "web_fetch: missing url", Output: "url argument is required"}, nil
	}
	if !ec.Config.Web.Enabled && len(ec.Config.Providers) > 0 {
		return Result{OK: false, Summary: "web_fetch disabled", Output: "web access is disabled in config"}, nil
	}
	if ok, reason, pErr := checkPermission(ctx, ec, t.Name(), rawURL, true); pErr != nil {
		return Result{OK: false, Summary: "web_fetch cancelled", Output: reason}, pErr
	} else if !ok {
		return Result{OK: false, Summary: "web_fetch denied", Output: reason}, nil
	}

	reader := web.NewReader(ec.Config.Web)
	res, err := reader.Fetch(ctx, rawURL)
	if err != nil {
		return Result{OK: false, Summary: "web_fetch failed: " + rawURL, Output: err.Error()}, nil
	}

	out := res.Markdown
	truncated := false
	const maxWebChars = 32000
	if len(out) > maxWebChars {
		out = out[:maxWebChars] + "\n\n...[truncated]"
		truncated = true
	}
	header := fmt.Sprintf("URL: %s\nProvider: %s", res.URL, res.Provider)
	if res.Title != "" {
		header += "\nTitle: " + res.Title
	}
	if res.RateLimited {
		header += "\nNotice: r.jina.ai keyless 20 RPM rate limit reached; returned local extraction."
	}
	return Result{
		OK:        true,
		Summary:   fmt.Sprintf("Fetched %s via %s (%d chars)", rawURL, res.Provider, len(res.Markdown)),
		Output:    header + "\n\n" + out,
		Truncated: truncated,
	}, nil
}

// WebSearchTool searches the web using Firecrawl Local /v2/search (if
// configured) with keyless DuckDuckGo HTML fallback.
type WebSearchTool struct{}

func (t *WebSearchTool) Name() string   { return "web_search" }
func (t *WebSearchTool) ReadOnly() bool { return true }
func (t *WebSearchTool) Description() string {
	return "Search the web using Firecrawl Local (if configured) or keyless free search."
}
func (t *WebSearchTool) Parameters() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"query": map[string]any{"type": "string", "description": "Search query string"},
			"limit": map[string]any{"type": "integer", "description": "Max results (default 5)"},
		},
		"required": []string{"query"},
	}
}

func (t *WebSearchTool) Execute(ctx context.Context, ec ExecContext, args map[string]any) (Result, error) {
	query := strings.TrimSpace(argString(args, "query"))
	if query == "" {
		return Result{OK: false, Summary: "web_search: missing query", Output: "query argument is required"}, nil
	}
	if !ec.Config.Web.Enabled && len(ec.Config.Providers) > 0 {
		return Result{OK: false, Summary: "web_search disabled", Output: "web access is disabled in config"}, nil
	}
	if ok, reason, pErr := checkPermission(ctx, ec, t.Name(), query, true); pErr != nil {
		return Result{OK: false, Summary: "web_search cancelled", Output: reason}, pErr
	} else if !ok {
		return Result{OK: false, Summary: "web_search denied", Output: reason}, nil
	}

	limit := argInt(args, "limit", 5)
	reader := web.NewReader(ec.Config.Web)
	hits, provider, err := reader.Search(ctx, query, limit)
	if err != nil {
		return Result{OK: false, Summary: "web_search failed", Output: err.Error()}, nil
	}
	if len(hits) == 0 {
		return Result{OK: true, Summary: fmt.Sprintf("Search %q via %s (0 results)", query, provider), Output: "No results found."}, nil
	}

	var b strings.Builder
	fmt.Fprintf(&b, "Search: %q (provider: %s)\n\n", query, provider)
	for i, h := range hits {
		fmt.Fprintf(&b, "%d. %s\n   URL: %s\n", i+1, h.Title, h.URL)
		if h.Snippet != "" {
			fmt.Fprintf(&b, "   %s\n", h.Snippet)
		}
	}
	return Result{
		OK:      true,
		Summary: fmt.Sprintf("Search %q via %s (%d results)", query, provider, len(hits)),
		Output:  strings.TrimSpace(b.String()),
	}, nil
}
