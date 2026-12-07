package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"html"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"lostra/internal/event"
)

// WebConfig configures web tools.
type WebConfig struct {
	FirecrawlURL string
	SearchURL    string
	Timeout      time.Duration
	MaxBytes     int
}

// WebFetch fetches a URL as readable text (via Firecrawl when configured).
type WebFetch struct{ Cfg WebConfig }

func (WebFetch) Name() string   { return "web_fetch" }
func (WebFetch) ReadOnly() bool { return true }
func (WebFetch) Description() string {
	return "Fetch a web page and return its main content as Markdown/text. Use for documentation and references."
}
func (WebFetch) Schema() json.RawMessage { return schema(`"url":{"type":"string"}`, "url") }

func (w WebFetch) Run(ctx context.Context, env *Env, args json.RawMessage) (Result, error) {
	var a struct {
		URL string `json:"url"`
	}
	if err := decode(args, &a); err != nil {
		return Errorf("%v", err), nil
	}
	u, err := url.Parse(a.URL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") {
		return Errorf("need an http(s) URL"), nil
	}
	ctx, cancel := context.WithTimeout(ctx, w.Cfg.Timeout)
	defer cancel()
	var text string
	if w.Cfg.FirecrawlURL != "" {
		text, err = firecrawlScrape(ctx, w.Cfg.FirecrawlURL, a.URL)
	}
	if w.Cfg.FirecrawlURL == "" || err != nil {
		text, err = plainFetch(ctx, a.URL, w.Cfg.MaxBytes)
	}
	if err != nil {
		return Errorf("%v", err), nil
	}
	return Result{Output: env.Limit(text)}, nil
}

func firecrawlScrape(ctx context.Context, base, target string) (string, error) {
	body, _ := json.Marshal(map[string]any{"url": target, "formats": []string{"markdown"}, "onlyMainContent": true})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(base, "/")+"/v1/scrape", bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	if k := os.Getenv("FIRECRAWL_API_KEY"); k != "" {
		req.Header.Set("Authorization", "Bearer "+k)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	var out struct {
		Success bool `json:"success"`
		Data    struct {
			Markdown string `json:"markdown"`
		} `json:"data"`
		Error string `json:"error"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 16<<20)).Decode(&out); err != nil {
		return "", err
	}
	if !out.Success || out.Data.Markdown == "" {
		return "", fmt.Errorf("firecrawl: %s", out.Error)
	}
	return out.Data.Markdown, nil
}

var (
	reDrop  = regexp.MustCompile(`(?is)<(script|style|noscript|svg|head|nav|footer)[^>]*>.*?</(script|style|noscript|svg|head|nav|footer)>`)
	reBlock = regexp.MustCompile(`(?i)</?(p|div|br|li|tr|h[1-6]|section|article|pre|table|ul|ol)[^>]*>`)
	reTag   = regexp.MustCompile(`<[^>]+>`)
	reSpace = regexp.MustCompile(`[ \t]+`)
	reLines = regexp.MustCompile(`\n\s*\n\s*\n+`)
)

func plainFetch(ctx context.Context, target string, maxBytes int) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("User-Agent", "lostra-web-reader")
	req.Header.Set("Accept", "text/html,text/plain,text/markdown,application/json;q=0.9,*/*;q=0.5")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		return "", fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	if maxBytes <= 0 {
		maxBytes = 256 << 10
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, int64(maxBytes)*4))
	if err != nil {
		return "", err
	}
	ct := resp.Header.Get("Content-Type")
	s := string(b)
	if strings.Contains(ct, "html") || strings.Contains(strings.ToLower(s[:min(len(s), 512)]), "<html") {
		s = reDrop.ReplaceAllString(s, "")
		s = reBlock.ReplaceAllString(s, "\n")
		s = reTag.ReplaceAllString(s, "")
		s = html.UnescapeString(s)
		s = reSpace.ReplaceAllString(s, " ")
		s = reLines.ReplaceAllString(s, "\n\n")
	}
	s = strings.TrimSpace(s)
	if len(s) > maxBytes {
		s = s[:maxBytes] + "\n… [truncated]"
	}
	return s, nil
}

// WebSearch queries a SearXNG-compatible endpoint or Firecrawl search.
type WebSearch struct{ Cfg WebConfig }

func (WebSearch) Name() string   { return "web_search" }
func (WebSearch) ReadOnly() bool { return true }
func (WebSearch) Description() string {
	return "Search the web; returns titles, URLs and snippets. Follow up with web_fetch for details."
}
func (WebSearch) Schema() json.RawMessage {
	return schema(`"query":{"type":"string"},"limit":{"type":"integer"}`, "query")
}

func (w WebSearch) Run(ctx context.Context, env *Env, args json.RawMessage) (Result, error) {
	var a struct {
		Query string `json:"query"`
		Limit int    `json:"limit"`
	}
	if err := decode(args, &a); err != nil {
		return Errorf("%v", err), nil
	}
	if a.Limit <= 0 || a.Limit > 20 {
		a.Limit = 8
	}
	ctx, cancel := context.WithTimeout(ctx, w.Cfg.Timeout)
	defer cancel()
	type hit struct{ Title, URL, Snippet string }
	var hits []hit
	switch {
	case w.Cfg.SearchURL != "":
		u := w.Cfg.SearchURL
		sep := "?"
		if strings.Contains(u, "?") {
			sep = "&"
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, u+sep+"format=json&q="+url.QueryEscape(a.Query), nil)
		if err != nil {
			return Errorf("%v", err), nil
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			return Errorf("%v", err), nil
		}
		defer resp.Body.Close()
		var out struct {
			Results []struct {
				Title, URL, Content string
			} `json:"results"`
		}
		if err := json.NewDecoder(io.LimitReader(resp.Body, 8<<20)).Decode(&out); err != nil {
			return Errorf("search: %v", err), nil
		}
		for _, r := range out.Results {
			hits = append(hits, hit{r.Title, r.URL, r.Content})
		}
	case w.Cfg.FirecrawlURL != "":
		body, _ := json.Marshal(map[string]any{"query": a.Query, "limit": a.Limit})
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(w.Cfg.FirecrawlURL, "/")+"/v1/search", bytes.NewReader(body))
		if err != nil {
			return Errorf("%v", err), nil
		}
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			return Errorf("%v", err), nil
		}
		defer resp.Body.Close()
		var out struct {
			Data []struct {
				Title, URL, Description string
			} `json:"data"`
		}
		if err := json.NewDecoder(io.LimitReader(resp.Body, 8<<20)).Decode(&out); err != nil {
			return Errorf("search: %v", err), nil
		}
		for _, r := range out.Data {
			hits = append(hits, hit{r.Title, r.URL, r.Description})
		}
	default:
		return Errorf("no search backend configured (web.search_url or web.firecrawl_url)"), nil
	}
	if len(hits) == 0 {
		return Result{Output: "no results"}, nil
	}
	var b strings.Builder
	for i, h := range hits {
		if i == a.Limit {
			break
		}
		fmt.Fprintf(&b, "%d. %s\n   %s\n   %s\n", i+1, h.Title, h.URL, strings.TrimSpace(h.Snippet))
	}
	return Result{Output: b.String()}, nil
}

// ViewMedia lets the model look at an image or video file.
type ViewMedia struct{}

func (ViewMedia) Name() string   { return "view_media" }
func (ViewMedia) ReadOnly() bool { return true }
func (ViewMedia) Description() string {
	return "Look at an image (png, jpg, webp, gif) or a video (mp4, mkv, webm, mov) file. For videos, fps and max_frames control sampling."
}
func (ViewMedia) Schema() json.RawMessage {
	return schema(`"path":{"type":"string"},"fps":{"type":"number"},"max_frames":{"type":"integer"}`, "path")
}

var mediaTypes = map[string]string{
	".png": "image/png", ".jpg": "image/jpeg", ".jpeg": "image/jpeg", ".webp": "image/webp", ".gif": "image/gif", ".bmp": "image/bmp",
	".mp4": "video/mp4", ".mkv": "video/x-matroska", ".webm": "video/webm", ".mov": "video/quicktime",
}

func (ViewMedia) Run(ctx context.Context, env *Env, args json.RawMessage) (Result, error) {
	var a struct {
		Path      string  `json:"path"`
		FPS       float64 `json:"fps"`
		MaxFrames int     `json:"max_frames"`
	}
	if err := decode(args, &a); err != nil {
		return Errorf("%v", err), nil
	}
	abs, rel, err := env.Resolve(a.Path)
	if err != nil {
		return Errorf("%v", err), nil
	}
	mime := mediaTypes[strings.ToLower(filepath.Ext(abs))]
	if mime == "" {
		return Errorf("%s is not a supported image or video type", rel), nil
	}
	kind := "image"
	if strings.HasPrefix(mime, "video/") {
		kind = "video"
	}
	if env.Accepts != nil && !env.Accepts(kind) {
		return Errorf("the model does not accept %s input", kind), nil
	}
	if env.SaveMedia == nil {
		return Errorf("media unavailable here"), nil
	}
	data, err := os.ReadFile(abs)
	if err != nil {
		return Errorf("%v", err), nil
	}
	if len(data) > 64<<20 {
		return Errorf("%s is larger than 64 MiB", rel), nil
	}
	att, err := env.SaveMedia(filepath.Base(abs), mime, data)
	if err != nil {
		return Errorf("%v", err), nil
	}
	att.FPS, att.MaxFrames = a.FPS, a.MaxFrames
	return Result{Output: fmt.Sprintf("%s %s attached (%d KiB); it follows this result.", kind, rel, len(data)/1024),
		Media: []event.Attachment{att}, Paths: []string{rel}}, nil
}

// ASTSearch runs ast-grep structural search.
type ASTSearch struct{ Bin string }

// FindASTGrep returns the ast-grep binary path, if installed.
func FindASTGrep() string {
	for _, n := range []string{"ast-grep", "sg"} {
		if p, err := exec.LookPath(n); err == nil {
			if n == "sg" {
				// sg may be shadow-utils' setgroups tool; check it is ast-grep
				out, _ := exec.Command(p, "--version").Output()
				if !strings.Contains(string(out), "ast-grep") {
					continue
				}
			}
			return p
		}
	}
	return ""
}

func (ASTSearch) Name() string   { return "ast_search" }
func (ASTSearch) ReadOnly() bool { return true }
func (ASTSearch) Description() string {
	return "Structural code search with ast-grep patterns, e.g. `func $NAME($$$) error` (lang: go), `console.log($A)` (lang: ts)."
}
func (ASTSearch) Schema() json.RawMessage {
	return schema(`"pattern":{"type":"string"},"lang":{"type":"string"},"path":{"type":"string"}`, "pattern", "lang")
}

func (s ASTSearch) Run(ctx context.Context, env *Env, args json.RawMessage) (Result, error) {
	var a struct {
		Pattern, Lang, Path string
	}
	if err := decode(args, &a); err != nil {
		return Errorf("%v", err), nil
	}
	target := "."
	if a.Path != "" {
		abs, _, err := env.Resolve(a.Path)
		if err != nil {
			return Errorf("%v", err), nil
		}
		target = abs
	}
	cmd := exec.CommandContext(ctx, s.Bin, "run", "--pattern", a.Pattern, "--lang", a.Lang, "--json=compact", target)
	cmd.Dir = env.Workspace
	out, err := cmd.Output()
	if err != nil && len(out) == 0 {
		msg := err.Error()
		if ee, ok := err.(*exec.ExitError); ok && len(ee.Stderr) > 0 {
			msg = strings.TrimSpace(string(ee.Stderr))
		}
		return Errorf("ast-grep: %s", msg), nil
	}
	var matches []struct {
		File  string `json:"file"`
		Lines string `json:"lines"`
		Range struct {
			Start struct{ Line int } `json:"start"`
		} `json:"range"`
	}
	if err := json.Unmarshal(out, &matches); err != nil {
		return Errorf("ast-grep output: %v", err), nil
	}
	if len(matches) == 0 {
		return Result{Output: "no matches"}, nil
	}
	var b strings.Builder
	for i, m := range matches {
		if i == 200 {
			fmt.Fprintf(&b, "… %d more\n", len(matches)-200)
			break
		}
		fmt.Fprintf(&b, "%s:%d: %s\n", m.File, m.Range.Start.Line+1, strings.TrimSpace(strings.SplitN(m.Lines, "\n", 2)[0]))
	}
	return Result{Output: env.Limit(b.String())}, nil
}
