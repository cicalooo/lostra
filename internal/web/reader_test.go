package web

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"lostra/internal/config"
)

func TestReaderFreeProvidersAndFirecrawlLocal(t *testing.T) {
	// 1. Direct Markdown negotiation.
	mdSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/markdown; charset=utf-8")
		_, _ = w.Write([]byte("# Direct Doc\n\nClean markdown directly served."))
	}))
	defer mdSrv.Close()

	r := NewReader(config.WebConfig{Enabled: true, FreeOnly: true, TimeoutMs: 5000})
	res, err := r.Fetch(context.Background(), mdSrv.URL)
	if err != nil || res.Provider != "direct-md" || !strings.Contains(res.Markdown, "Clean markdown") {
		t.Fatalf("direct-md failed: res=%+v err=%v", res, err)
	}

	// 2. Local HTML-to-Markdown extractor.
	htmlSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		_, _ = w.Write([]byte(`<!doctype html><html><head><title>Test Article</title></head><body><nav>menu</nav><main><h1>Section</h1><p>` +
			strings.Repeat("Readable local article content. ", 12) +
			`<a href="https://example.com">link</a></p></main></body></html>`))
	}))
	defer htmlSrv.Close()

	res, err = r.Fetch(context.Background(), htmlSrv.URL)
	if err != nil || res.Provider != "local-extractor" || !strings.Contains(res.Markdown, "[link](https://example.com)") {
		t.Fatalf("local-extractor failed: res=%+v err=%v", res, err)
	}

	// 3. Keyless r.jina.ai fallback when local HTML is an SPA shell.
	spaSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		_, _ = w.Write([]byte(`<html><body><div id="root">Enable JavaScript to view this app.</div></body></html>`))
	}))
	defer spaSrv.Close()

	jinaSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("# Rendered SPA\n\nFull content from jina."))
	}))
	defer jinaSrv.Close()
	r.jinaBase = jinaSrv.URL + "/"

	res, err = r.Fetch(context.Background(), spaSrv.URL)
	if err != nil || res.Provider != "jina-reader" || !strings.Contains(res.Markdown, "Rendered SPA") {
		t.Fatalf("jina-reader fallback failed: res=%+v err=%v", res, err)
	}

	// 4. Firecrawl Local priority when configured and healthy.
	fcSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer secret-tok" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		switch r.URL.Path {
		case "/health":
			_, _ = w.Write([]byte(`{"ok":true}`))
		case "/v2/scrape":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"success": true,
				"data": map[string]any{
					"markdown": "# Firecrawl Page\n\nScraped from NAS.",
					"metadata": map[string]any{"title": "FC Title"},
				},
			})
		case "/v2/search":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"success": true,
				"data": map[string]any{
					"web": []map[string]any{
						{"title": "Hit 1", "url": "https://example.org", "description": "Snippet 1", "position": 1},
					},
				},
			})
		}
	}))
	defer fcSrv.Close()

	ok, _, err := ProbeFirecrawlHealth(context.Background(), fcSrv.URL, "secret-tok")
	if !ok || err != nil {
		t.Fatalf("ProbeFirecrawlHealth failed: ok=%v err=%v", ok, err)
	}

	rFC := NewReader(config.WebConfig{Enabled: true, FreeOnly: true, FirecrawlURL: fcSrv.URL, FirecrawlToken: "secret-tok", TimeoutMs: 5000})
	res, err = rFC.Fetch(context.Background(), htmlSrv.URL)
	if err != nil || res.Provider != "firecrawl-local" || !strings.Contains(res.Markdown, "Scraped from NAS") {
		t.Fatalf("firecrawl-local fetch failed: res=%+v err=%v", res, err)
	}

	hits, prov, err := rFC.Search(context.Background(), "lostra", 3)
	if err != nil || prov != "firecrawl-local" || len(hits) != 1 {
		t.Fatalf("firecrawl-local search failed: hits=%+v prov=%s err=%v", hits, prov, err)
	}
}
