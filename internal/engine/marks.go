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
	patterns := termPatterns(terms)
	if len(patterns) == 0 {
		return []TextSpan{{Text: text}}
	}
	var intervals [][2]int
	for _, re := range patterns {
		for offset := 0; offset < len(text); {
			loc := re.FindStringIndex(text[offset:])
			if loc == nil {
				break
			}
			start := offset + loc[0]
			end := offset + loc[1]
			if end > start {
				intervals = append(intervals, [2]int{start, end})
			}
			_, w := utf8.DecodeRuneInString(text[start:])
			if w <= 0 {
				break
			}
			offset = start + w
		}
	}
	if len(intervals) == 0 {
		return []TextSpan{{Text: text}}
	}
	slices.SortFunc(intervals, func(a, b [2]int) int {
		if a[0] != b[0] {
			return a[0] - b[0]
		}
		return a[1] - b[1]
	})
	var merged [][2]int
	for _, m := range intervals {
		if n := len(merged); n > 0 && m[0] <= merged[n-1][1] {
			merged[n-1][1] = max(merged[n-1][1], m[1])
			continue
		}
		merged = append(merged, m)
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

// termPatterns compiles cleaned, deduplicated terms into individual
// case-insensitive literal matchers so overlapping matches across terms and
// within a single term can be collected and merged without dropping trailing
// characters.
func termPatterns(terms []string) []*regexp.Regexp {
	seen := map[string]bool{}
	var out []*regexp.Regexp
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
		re, err := regexp.Compile(`(?i)` + regexp.QuoteMeta(t))
		if err != nil {
			continue
		}
		out = append(out, re)
		if len(out) == maxMarkTerms {
			break
		}
	}
	return out
}
