package archive

import (
	"regexp"
	"strings"
	"unicode/utf8"

	"golang.org/x/text/cases"
	"golang.org/x/text/language"
)

// JavaScript's locale-independent toLowerCase includes final sigma and the
// unconditional expansion of capital dotted I. The common path needs neither.
func contextLower(text string) string {
	if strings.ContainsAny(text, "Σİ") {
		return cases.Lower(language.Und).String(text)
	}
	return strings.ToLower(text)
}

var latinWord = regexp.MustCompile(`[a-z][a-z0-9_]*[a-z0-9]|[a-z0-9]`)

func stemWord(w string) string {
	if len(w) <= 3 {
		return w
	}
	switch {
	case strings.HasSuffix(w, "ies"):
		w = w[:len(w)-3] + "y"
	case strings.HasSuffix(w, "ses"), strings.HasSuffix(w, "xes"), strings.HasSuffix(w, "zes"), strings.HasSuffix(w, "ches"), strings.HasSuffix(w, "shes"):
		w = w[:len(w)-2]
	case strings.HasSuffix(w, "s") && !strings.HasSuffix(w, "ss"):
		w = w[:len(w)-1]
	}
	if len(w) > 5 {
		w = strings.TrimSuffix(w, "ing")
	}
	if len(w) > 4 {
		w = strings.TrimSuffix(w, "ed")
	}
	switch {
	case len(w) > 6 && strings.HasSuffix(w, "ation"):
		w = w[:len(w)-3]
	case len(w) > 5 && strings.HasSuffix(w, "tion"):
		w = w[:len(w)-4] + "t"
	case len(w) > 4:
		w = strings.TrimSuffix(w, "ion")
	}
	if len(w) > 6 {
		w = strings.TrimSuffix(w, "ment")
	}
	if len(w) > 6 {
		w = strings.TrimSuffix(w, "ness")
	}
	if len(w) > 4 {
		w = strings.TrimSuffix(w, "ly")
	}
	return w
}

func isContextCJK(r rune) bool {
	return r >= 0x3400 && r <= 0x9fff || r >= 0xf900 && r <= 0xfaff || r >= 0x3040 && r <= 0x30ff || r >= 0xac00 && r <= 0xd7af
}

// Match the branch's zh word segmenter. A run with any dictionary word
// emits its multicharacter words. An all-singleton run also emits bigrams.
func contextTokens(lower string) ([]string, error) {
	var tokens []string
	for _, w := range latinWord.FindAllString(lower, -1) {
		if len(w) >= 2 {
			tokens = append(tokens, stemWord(w))
		}
	}
	if strings.IndexFunc(lower, isContextCJK) < 0 {
		return tokens, nil
	}
	ends, err := wordEnds(lower)
	if err != nil {
		return nil, err
	}
	var run []string
	flush := func() {
		words := false
		for _, segment := range run {
			first, size := utf8.DecodeRuneInString(segment)
			if size < len(segment) || first > 0xffff {
				tokens = append(tokens, segment)
				words = true
			}
		}
		if !words {
			for i := 1; i < len(run); i++ {
				tokens = append(tokens, run[i-1]+run[i])
			}
			tokens = append(tokens, run...)
		}
		run = run[:0]
	}
	start := 0
	for _, boundary := range ends {
		end := int(boundary)
		segment := lower[start:end]
		if strings.IndexFunc(segment, isContextCJK) >= 0 {
			run = append(run, segment)
		} else if len(run) > 0 {
			flush()
		}
		start = end
	}
	flush()
	return tokens, nil
}
