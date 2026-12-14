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

// Hair Space (U+200A) is outside Unicode Default_Ignorable_Code_Point so it is
// not stripped by upstream normalizers, and even NFKC folds it to a space
// instead of reassembling the original token.
const sensitiveWordSeparator = "\u200a"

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
			b.WriteString(sensitiveWordSeparator)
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
	return string(runes[:mid]) + sensitiveWordSeparator + string(runes[mid:])
}

func obfuscateSensitiveWords(text string, re *regexp.Regexp) string {
	if text == "" || re == nil {
		return text
	}
	return re.ReplaceAllStringFunc(text, obfuscateMatch)
}

var errSystemPromptTooLarge = errors.New("transformed system prompt exceeds size limit")

type limitedBuilder struct {
	b   strings.Builder
	max int
}

func (l *limitedBuilder) Write(p []byte) (int, error) {
	if l.max > 0 && l.b.Len()+len(p) > l.max {
		return 0, errSystemPromptTooLarge
	}
	return l.b.Write(p)
}

func (l *limitedBuilder) WriteString(s string) (int, error) {
	if l.max > 0 && l.b.Len()+len(s) > l.max {
		return 0, errSystemPromptTooLarge
	}
	return l.b.WriteString(s)
}

func parseSystemPromptReplaces(raw string) (map[string]string, error) {
	trimmed := strings.TrimSpace(raw)
	dec := json.NewDecoder(strings.NewReader(trimmed))
	tok, err := dec.Token()
	if err != nil {
		return nil, fmt.Errorf("system prompt replaces must be a JSON string map: %w", err)
	}
	if delim, ok := tok.(json.Delim); !ok || delim != '{' {
		return nil, errors.New("system prompt replaces must be a JSON string map")
	}
	rules := map[string]string{}
	for dec.More() {
		ktok, err := dec.Token()
		if err != nil {
			return nil, fmt.Errorf("system prompt replaces must be a JSON string map: %w", err)
		}
		k, ok := ktok.(string)
		if !ok {
			return nil, errors.New("system prompt replaces keys must be strings")
		}
		if k == "" {
			return nil, errors.New("system prompt replace key must not be empty")
		}
		if _, dup := rules[k]; dup {
			return nil, fmt.Errorf("duplicate system prompt replace key %q", k)
		}
		vtok, err := dec.Token()
		if err != nil {
			return nil, fmt.Errorf("system prompt replaces must be a JSON string map: %w", err)
		}
		v, ok := vtok.(string)
		if !ok {
			return nil, fmt.Errorf("system prompt replace value for %q must be a string", k)
		}
		rules[k] = v
	}
	endTok, err := dec.Token()
	if err != nil {
		return nil, fmt.Errorf("system prompt replaces must be a JSON string map: %w", err)
	}
	if delim, ok := endTok.(json.Delim); !ok || delim != '}' {
		return nil, errors.New("system prompt replaces must be a JSON string map")
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, errors.New("system prompt replaces must be a single JSON string map")
	}
	if len(rules) == 0 {
		return nil, nil
	}
	return rules, nil
}

func compileSystemPromptReplaces(rules map[string]string) *strings.Replacer {
	if len(rules) == 0 {
		return nil
	}
	keys := make([]string, 0, len(rules))
	for k := range rules {
		if k != "" {
			keys = append(keys, k)
		}
	}
	if len(keys) == 0 {
		return nil
	}
	slices.SortFunc(keys, func(a, b string) int {
		if len(b) != len(a) {
			return len(b) - len(a)
		}
		return strings.Compare(a, b)
	})
	pairs := make([]string, 0, len(keys)*2)
	for _, k := range keys {
		pairs = append(pairs, k, rules[k])
	}
	return strings.NewReplacer(pairs...)
}

func transformSystemPrompt(text string, replacer *strings.Replacer, re *regexp.Regexp, maxBytes int) (string, error) {
	if text == "" {
		return "", nil
	}
	if replacer != nil {
		var lb limitedBuilder
		lb.max = maxBytes
		if _, err := replacer.WriteString(&lb, text); err != nil {
			return "", err
		}
		text = lb.b.String()
	}
	text = obfuscateSensitiveWords(text, re)
	if maxBytes > 0 && len(text) > maxBytes {
		return "", errSystemPromptTooLarge
	}
	return text, nil
}
