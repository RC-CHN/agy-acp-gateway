package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Combining Grapheme Joiner (U+034F), matching CPA's Antigravity sensitive-words obfuscation.
const zeroWidthJoiner = "\u034f"

var defaultSensitiveWords = []string{
	"x-anthropic-billing-header",
	"Claude Code",
	"Claude Agent SDK",
	"Hermes Agent",
	"Nous Research",
	"system-conventions",
	"system_conventions",
	"system-directive",
	"system_directive",
	"RFC 2119: MUST, REQUIRED, SHOULD, RECOMMENDED, MAY, OPTIONAL.",
}

func parseSensitiveWords(raw string) ([]string, error) {
	trimmed := strings.TrimSpace(raw)
	if !strings.HasPrefix(trimmed, "[") {
		return nil, errors.New("sensitive words must be a JSON string array")
	}
	var words []string
	dec := json.NewDecoder(strings.NewReader(trimmed))
	if err := dec.Decode(&words); err != nil {
		return nil, fmt.Errorf("sensitive words must be a JSON string array: %w", err)
	}
	if err := dec.Decode(new(any)); err != io.EOF {
		return nil, errors.New("sensitive words must be a single JSON string array")
	}
	return normalizeSensitiveWords(words), nil
}

func normalizeSensitiveWords(words []string) []string {
	seen := make(map[string]struct{}, len(words))
	out := make([]string, 0, len(words))
	for _, w := range words {
		w = strings.TrimSpace(w)
		if w == "" {
			continue
		}
		key := strings.ToLower(w)
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}
		out = append(out, w)
	}
	return out
}

func isASCIIWord(r rune) bool {
	return (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_'
}

func compileSensitiveWords(words []string) *regexp.Regexp {
	norm := normalizeSensitiveWords(words)
	if len(norm) == 0 {
		return nil
	}
	slices.SortFunc(norm, func(a, b string) int {
		if len(b) != len(a) {
			return len(b) - len(a)
		}
		return strings.Compare(a, b)
	})
	parts := make([]string, 0, len(norm))
	for _, w := range norm {
		first, _ := utf8.DecodeRuneInString(w)
		last, _ := utf8.DecodeLastRuneInString(w)
		var b strings.Builder
		if isASCIIWord(first) {
			b.WriteString(`\b`)
		}
		b.WriteString(regexp.QuoteMeta(w))
		if isASCIIWord(last) {
			b.WriteString(`\b`)
		}
		parts = append(parts, b.String())
	}
	return regexp.MustCompile("(?i)(?:" + strings.Join(parts, "|") + ")")
}

func obfuscateMatch(s string) string {
	runes := []rune(s)
	if len(runes) < 2 {
		return s
	}
	var b strings.Builder
	b.Grow(len(s) + 8)
	inserted := false
	for i := 0; i < len(runes); {
		if !unicode.IsLetter(runes[i]) && !unicode.IsDigit(runes[i]) {
			b.WriteRune(runes[i])
			i++
			continue
		}
		start := i
		for i < len(runes) && (unicode.IsLetter(runes[i]) || unicode.IsDigit(runes[i])) {
			i++
		}
		run := runes[start:i]
		if len(run) >= 2 {
			mid := len(run) / 2
			b.WriteString(string(run[:mid]))
			b.WriteString(zeroWidthJoiner)
			b.WriteString(string(run[mid:]))
			inserted = true
		} else {
			b.WriteString(string(run))
		}
	}
	if inserted {
		return b.String()
	}
	mid := len(runes) / 2
	return string(runes[:mid]) + zeroWidthJoiner + string(runes[mid:])
}

func obfuscateSensitiveWords(text string, re *regexp.Regexp) string {
	if text == "" || re == nil {
		return text
	}
	return re.ReplaceAllStringFunc(text, obfuscateMatch)
}
