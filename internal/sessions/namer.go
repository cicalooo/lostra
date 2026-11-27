package sessions

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"net/url"
	"path"
	"regexp"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// TitleInput supplies a single conversation turn snippet for session naming.
type TitleInput struct {
	Role string // "user" or "assistant"
	Text string
}

const (
	maxTitleRunes = 48
	maxTitleWords = 7
)

var (
	pinnedBlockRe  = regexp.MustCompile(`(?is)<pinned_file\b[^>]*>.*?</pinned_file>`)
	handoffBlockRe = regexp.MustCompile(`(?is)<session_handoff>.*?</session_handoff>`)
	fencedCodeRe   = regexp.MustCompile("(?s)```[a-zA-Z0-9_-]*\\n(.*?)```")
	urlRe          = regexp.MustCompile(`https?://[^\s<>"'\)]+`)
	mentionPathRe  = regexp.MustCompile(`@([^\s,;:"'()]+)`)
	fillerPrefixes = []string{
		"hey can you please ",
		"hi can you please ",
		"hello can you please ",
		"could you please ",
		"would you please ",
		"can you please ",
		"i would like to ",
		"i'd like to ",
		"i want you to ",
		"i need you to ",
		"i want to ",
		"i need to ",
		"go ahead and ",
		"take a look at ",
		"help me with ",
		"help me ",
		"can you ",
		"could you ",
		"would you ",
		"will you ",
		"check out ",
		"let's ",
		"lets ",
		"please ",
		"hello, ",
		"hello ",
		"hey, ",
		"hey ",
		"hi, ",
		"hi ",
		"okay, ",
		"okay ",
		"ok, ",
		"ok ",
		"got a ",
		"getting a ",
		"i'm getting a ",
		"im getting a ",
		"there is a ",
		"there's a ",
	}
	minorTitleWords = map[string]bool{
		"a": true, "an": true, "the": true, "and": true, "or": true,
		"in": true, "on": true, "of": true, "to": true, "for": true,
		"with": true, "by": true, "at": true, "from": true, "via": true,
		"as": true, "into": true, "onto": true, "using": true,
	}
	genericSkipWords = map[string]bool{
		"this": true, "that": true, "it": true, "something": true,
		"issue": true, "problem": true, "help": true, "please": true,
		"now": true, "here": true, "there": true, "some": true,
	}
	canonicalTokens = map[string]string{
		"vram": "VRAM", "ram": "RAM", "tui": "TUI", "sse": "SSE",
		"kv": "KV", "mcp": "MCP", "lsp": "LSP", "api": "API",
		"cli": "CLI", "gpu": "GPU", "cpu": "CPU", "cuda": "CUDA",
		"json": "JSON", "yaml": "YAML", "ndjson": "NDJSON",
		"http": "HTTP", "https": "HTTPS", "sql": "SQL", "url": "URL",
		"id": "ID", "esc": "Esc", "oom": "OOM", "mtp": "MTP",
		"uuid": "UUID", "aes": "AES", "gcm": "GCM", "gguf": "GGUF",
		"ui": "UI", "cwd": "CWD", "eof": "EOF", "ast": "AST",
		"unbiasedstrata": "UnbiasedStrata", "ninfer": "NInfer",
		"openai": "OpenAI", "llama.cpp": "llama.cpp", "lostra": "lostra",
	}
)

// NewSessionID generates a human-sortable UTC timestamped session ID
// (`ses_YYYYMMDD_HHMMSS_<8-hex>`).
func NewSessionID(now time.Time) string {
	if now.IsZero() {
		now = time.Now().UTC()
	} else {
		now = now.UTC()
	}
	var rnd [4]byte
	_, _ = rand.Read(rnd[:])
	return fmt.Sprintf("ses_%s_%s", now.Format("20060102_150405"), hex.EncodeToString(rnd[:]))
}

// GenerateTitle deterministically distills a concise, readable session title
// (<= 48 runes) from the first 1-3 user messages (and assistant fallback if needed).
func GenerateTitle(inputs []TitleInput) string {
	var userTexts []string
	var assistantTexts []string
	for _, in := range inputs {
		txt := strings.TrimSpace(in.Text)
		if txt == "" {
			continue
		}
		if in.Role == "assistant" {
			assistantTexts = append(assistantTexts, txt)
			continue
		}
		userTexts = append(userTexts, txt)
		if len(userTexts) >= 3 {
			break
		}
	}

	if len(userTexts) == 0 {
		for _, a := range assistantTexts {
			if words := extractTitleWords(a); len(words) > 0 {
				return formatTitleWords(words, maxTitleWords, maxTitleRunes)
			}
		}
		return "Untitled Session"
	}

	firstWords := extractTitleWords(userTexts[0])
	// Count meaningful (non-stop, non-generic) tokens in the opening prompt.
	meaningfulFirst := countMeaningfulWords(firstWords)

	if len(userTexts) == 1 {
		if len(firstWords) > 0 {
			return formatTitleWords(firstWords, maxTitleWords, maxTitleRunes)
		}
		for _, a := range assistantTexts {
			if words := extractTitleWords(a); len(words) > 0 {
				return formatTitleWords(words, maxTitleWords, maxTitleRunes)
			}
		}
		return "Untitled Session"
	}

	// Multiple user messages (2-3): progressively refine vague/short openings or
	// fold in a key new entity/component introduced right after.
	combined := append([]string(nil), firstWords...)
	seen := make(map[string]bool, len(combined)*2)
	for _, w := range combined {
		seen[strings.ToLower(w)] = true
	}

	if meaningfulFirst < 3 {
		// If the opening prompt was purely generic filler ("help", "hey"), lead with turn 2.
		if meaningfulFirst == 0 || (len(firstWords) <= 2 && allGeneric(firstWords)) {
			combined = nil
			seen = make(map[string]bool)
		}
		for _, ut := range userTexts[1:] {
			for _, w := range extractTitleWords(ut) {
				lw := strings.ToLower(w)
				if seen[lw] {
					continue
				}
				seen[lw] = true
				combined = append(combined, w)
				if len(combined) >= maxTitleWords {
					break
				}
			}
			if len(combined) >= maxTitleWords {
				break
			}
		}
	} else {
		// Opening prompt is already descriptive; incorporate prominent new
		// technical entities from turns 2-3 if space remains.
		var anchors []string
		for _, ut := range userTexts[1:] {
			for _, w := range extractTitleWords(ut) {
				lw := strings.ToLower(w)
				if seen[lw] || minorTitleWords[lw] || !isAnchorToken(w) {
					continue
				}
				seen[lw] = true
				anchors = append(anchors, w)
			}
		}
		if len(anchors) > 0 && len(combined)+len(anchors)+1 <= maxTitleWords {
			tentative := append(append([]string(nil), combined...), "—")
			tentative = append(tentative, anchors...)
			if rendered := formatTitleWords(tentative, maxTitleWords+1, maxTitleRunes); utf8.RuneCountInString(rendered) <= maxTitleRunes {
				return rendered
			}
		}
	}

	if len(combined) == 0 {
		for _, a := range assistantTexts {
			if words := extractTitleWords(a); len(words) > 0 {
				return formatTitleWords(words, maxTitleWords, maxTitleRunes)
			}
		}
		return "Untitled Session"
	}
	return formatTitleWords(combined, maxTitleWords, maxTitleRunes)
}

// IsWeakTitle reports whether a generated title is still generic or too sparse
// and could benefit from multi-message refinement on subsequent turns.
func IsWeakTitle(title string) bool {
	trimmed := strings.TrimSpace(title)
	if trimmed == "" || strings.EqualFold(trimmed, "Untitled Session") {
		return true
	}
	return countMeaningfulWords(strings.Fields(trimmed)) < 3
}

// SlugifyTitle returns a lowercase ASCII hyphenated slug (max 48 bytes) for a title.
func SlugifyTitle(title string) string {
	var b strings.Builder
	prevDash := false
	for _, r := range strings.ToLower(strings.TrimSpace(title)) {
		switch {
		case (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9'):
			b.WriteRune(r)
			prevDash = false
		case !prevDash && b.Len() > 0:
			b.WriteByte('-')
			prevDash = true
		}
		if b.Len() >= 48 {
			break
		}
	}
	return strings.Trim(b.String(), "-")
}

func extractTitleWords(raw string) []string {
	cleaned := preprocessPromptText(raw)
	if cleaned == "" {
		return nil
	}

	clause := firstMeaningfulClause(cleaned)
	clause = stripFillerPrefix(clause)
	if clause == "" {
		clause = cleaned
	}

	rawTokens := strings.Fields(clause)
	words := make([]string, 0, len(rawTokens))
	for _, tok := range rawTokens {
		tok = trimTokenPunct(tok)
		if tok == "" {
			continue
		}
		if strings.HasPrefix(tok, "/") && len(tok) > 1 && !strings.Contains(tok[1:], "/") {
			// Skip bare slash commands if no extra path info.
			continue
		}
		words = append(words, tok)
	}
	return words
}

func preprocessPromptText(raw string) string {
	s := pinnedBlockRe.ReplaceAllString(raw, " ")
	s = handoffBlockRe.ReplaceAllString(s, " ")

	var codeHint string
	s = fencedCodeRe.ReplaceAllStringFunc(s, func(block string) string {
		if codeHint == "" {
			lines := strings.Split(block, "\n")
			if len(lines) > 1 {
				for _, l := range lines[1:] {
					l = strings.TrimSpace(l)
					if l != "" && !strings.HasPrefix(l, "```") {
						codeHint = l
						break
					}
				}
			}
		}
		return " "
	})

	s = urlRe.ReplaceAllStringFunc(s, shortenURLToken)
	s = mentionPathRe.ReplaceAllStringFunc(s, func(m string) string {
		ref := strings.TrimPrefix(m, "@")
		if strings.Contains(ref, "/") {
			base := path.Base(ref)
			if base != "" && base != "." && base != "/" {
				return base
			}
		}
		return ref
	})

	s = strings.Join(strings.Fields(s), " ")
	if s == "" && codeHint != "" {
		s = strings.Join(strings.Fields(codeHint), " ")
	}
	return s
}

func shortenURLToken(rawURL string) string {
	rawURL = strings.TrimRight(rawURL, ".,;:!?")
	u, err := url.Parse(rawURL)
	if err != nil {
		return ""
	}
	parts := strings.Split(strings.Trim(u.Path, "/"), "/")
	for i := len(parts) - 1; i >= 0; i-- {
		seg := strings.TrimSpace(parts[i])
		if seg == "" || seg == "main" || seg == "master" || seg == "tree" || seg == "blob" {
			continue
		}
		return strings.TrimSuffix(seg, ".git")
	}
	return u.Host
}

func firstMeaningfulClause(s string) string {
	lines := strings.Split(s, "\n")
	var first string
	for _, line := range lines {
		line = strings.TrimSpace(line)
		if line != "" {
			first = line
			break
		}
	}
	if first == "" {
		return ""
	}
	// Split on sentence boundaries without breaking filenames or numbers like v1.2 or main.go.
	for _, sep := range []string{". ", "? ", "! ", "; ", " -- "} {
		if idx := strings.Index(first, sep); idx > 0 {
			candidate := strings.TrimSpace(first[:idx])
			if countMeaningfulWords(strings.Fields(candidate)) >= 2 {
				first = candidate
				break
			}
		}
	}
	return strings.TrimRight(strings.TrimSpace(first), ".?!;:")
}

func stripFillerPrefix(s string) string {
	cur := strings.TrimSpace(s)
	for {
		lower := strings.ToLower(cur)
		matched := false
		for _, pref := range fillerPrefixes {
			if strings.HasPrefix(lower, pref) {
				cur = strings.TrimSpace(cur[len(pref):])
				matched = true
				break
			}
		}
		if !matched {
			break
		}
	}
	return cur
}

func formatTitleWords(words []string, maxWords, maxRunes int) string {
	if len(words) == 0 {
		return "Untitled Session"
	}

	// If a clause has more than 4 words, trim filler articles ("a", "an", "the")
	// to make room for high-signal domain nouns.
	if len(words) > 4 {
		pruned := make([]string, 0, len(words))
		for i, w := range words {
			lw := strings.ToLower(w)
			if i > 0 && (lw == "the" || lw == "a" || lw == "an") {
				continue
			}
			pruned = append(pruned, w)
		}
		if len(pruned) > 0 {
			words = pruned
		}
	}

	// When exceeding maxWords, preserve leading words + prominent trailing
	// technical anchors (model names, filenames, CamelCase/uppercase terms).
	if len(words) > maxWords {
		headCap := maxWords
		var anchors []string
		seenAnchor := make(map[string]bool)
		for _, w := range words[:min(len(words), maxWords-1)] {
			seenAnchor[strings.ToLower(w)] = true
		}
		for _, w := range words[max(0, maxWords-2):] {
			lw := strings.ToLower(w)
			if isAnchorToken(w) && !seenAnchor[lw] {
				seenAnchor[lw] = true
				anchors = append(anchors, w)
			}
		}
		if len(anchors) > 0 {
			if len(anchors) > 2 {
				anchors = anchors[:2]
			}
			headCap = max(2, maxWords-len(anchors))
			words = append(append([]string(nil), words[:headCap]...), anchors...)
		} else {
			words = words[:maxWords]
		}
	}

	// Avoid ending on a dangling connector ("using", "with", "on", "for").
	for len(words) > 2 && minorTitleWords[strings.ToLower(words[len(words)-1])] {
		words = words[:len(words)-1]
	}

	formatted := make([]string, 0, len(words))
	for i, w := range words {
		if w == "—" || w == "-" {
			if len(formatted) > 0 && i < len(words)-1 {
				formatted = append(formatted, "—")
			}
			continue
		}
		formatted = append(formatted, formatTitleWord(w, i == 0 || i == len(words)-1))
	}

	for len(formatted) > 1 {
		joined := strings.Join(formatted, " ")
		if utf8.RuneCountInString(joined) <= maxRunes {
			return strings.TrimSuffix(joined, " —")
		}
		formatted = formatted[:len(formatted)-1]
		for len(formatted) > 1 && minorTitleWords[strings.ToLower(formatted[len(formatted)-1])] {
			formatted = formatted[:len(formatted)-1]
		}
	}

	single := strings.TrimSuffix(strings.Join(formatted, " "), " —")
	if single == "" {
		return "Untitled Session"
	}
	if utf8.RuneCountInString(single) > maxRunes {
		r := []rune(single)
		return strings.TrimSpace(string(r[:maxRunes-1])) + "…"
	}
	return single
}

func formatTitleWord(word string, boundary bool) string {
	lower := strings.ToLower(word)
	if canon, ok := canonicalTokens[lower]; ok {
		return canon
	}
	if preserveRawCase(word) {
		return word
	}
	if !boundary && minorTitleWords[lower] {
		return lower
	}
	runes := []rune(lower)
	if len(runes) == 0 {
		return word
	}
	runes[0] = unicode.ToUpper(runes[0])
	return string(runes)
}

func preserveRawCase(word string) bool {
	if strings.ContainsAny(word, "._/") {
		return true
	}
	hasUpper := false
	hasLower := false
	hasDigit := false
	for i, r := range word {
		if unicode.IsUpper(r) {
			if i > 0 {
				return true // CamelCase or acronym inside token
			}
			hasUpper = true
		} else if unicode.IsLower(r) {
			hasLower = true
		} else if unicode.IsDigit(r) {
			hasDigit = true
		}
	}
	if hasUpper && !hasLower && utf8.RuneCountInString(word) <= 6 {
		return true // Keep acronyms like VRAM, SSE, KV
	}
	return hasDigit && (hasUpper || strings.Contains(word, "-"))
}

func isAnchorToken(word string) bool {
	if canon, ok := canonicalTokens[strings.ToLower(word)]; ok {
		return canon == strings.ToUpper(canon) || strings.ContainsAny(canon, "ABCDEFGHIJKLMNOPQRSTUVWXYZ.")
	}
	return preserveRawCase(word)
}

func countMeaningfulWords(words []string) int {
	n := 0
	for _, w := range words {
		lw := strings.ToLower(trimTokenPunct(w))
		if lw == "" || minorTitleWords[lw] || genericSkipWords[lw] {
			continue
		}
		n++
	}
	return n
}

func allGeneric(words []string) bool {
	for _, w := range words {
		lw := strings.ToLower(trimTokenPunct(w))
		if lw == "" || minorTitleWords[lw] || genericSkipWords[lw] {
			continue
		}
		return false
	}
	return true
}

func trimTokenPunct(s string) string {
	return strings.Trim(s, ",;:?\"'()[]{}<>`")
}
