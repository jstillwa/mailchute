package engine

import (
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"
)

// Highlighter bounds: matched_terms come from user rules and model output.
const (
	maxMarkTerms     = 32
	maxMarkTermRunes = 256
)

// TextSpan is a run of text that templates render as-is or inside <mark>.
// Text is always valid UTF-8 and is never HTML; html/template escapes it.
type TextSpan struct {
	Text   string
	Marked bool
}

// BuildMarkedText splits text into spans, marking case-insensitive
// occurrences of terms. Empty and whitespace-only terms are dropped (they
// would match everywhere), overlapping and adjacent matches merge, and every
// span boundary falls on a rune boundary of the UTF-8-sanitized text.
func BuildMarkedText(text string, terms []string) []TextSpan {
	text = strings.ToValidUTF8(text, "\uFFFD")
	if text == "" {
		return nil
	}
	re := termPattern(terms)
	if re == nil {
		return []TextSpan{{Text: text}}
	}
	matches := re.FindAllStringIndex(text, -1)
	var merged [][2]int
	for _, m := range matches {
		if m[1] <= m[0] {
			continue
		}
		if n := len(merged); n > 0 && m[0] <= merged[n-1][1] {
			merged[n-1][1] = max(merged[n-1][1], m[1])
			continue
		}
		merged = append(merged, [2]int{m[0], m[1]})
	}
	var spans []TextSpan
	pos := 0
	for _, m := range merged {
		if m[0] > pos {
			spans = append(spans, TextSpan{Text: text[pos:m[0]]})
		}
		spans = append(spans, TextSpan{Text: text[m[0]:m[1]], Marked: true})
		pos = m[1]
	}
	if pos < len(text) {
		spans = append(spans, TextSpan{Text: text[pos:]})
	}
	return spans
}

// termPattern compiles terms into one case-insensitive literal alternation,
// longest first so a longer term wins over its own prefix.
func termPattern(terms []string) *regexp.Regexp {
	seen := map[string]bool{}
	var clean []string
	for _, t := range terms {
		t = strings.TrimSpace(strings.ToValidUTF8(t, ""))
		if t == "" || utf8.RuneCountInString(t) > maxMarkTermRunes {
			continue
		}
		key := strings.ToLower(t)
		if seen[key] {
			continue
		}
		seen[key] = true
		clean = append(clean, t)
		if len(clean) == maxMarkTerms {
			break
		}
	}
	if len(clean) == 0 {
		return nil
	}
	slices.SortStableFunc(clean, func(a, b string) int {
		return utf8.RuneCountInString(b) - utf8.RuneCountInString(a)
	})
	quoted := make([]string, len(clean))
	for i, t := range clean {
		quoted[i] = regexp.QuoteMeta(t)
	}
	re, err := regexp.Compile(`(?i)(?:` + strings.Join(quoted, "|") + `)`)
	if err != nil {
		return nil
	}
	return re
}
