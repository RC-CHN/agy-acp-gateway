package main

import (
	"slices"
	"strings"
	"testing"
)

func TestDefaultSensitiveWordsObfuscation(t *testing.T) {
	want := []string{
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
	if !slices.Equal(defaultSensitiveWords, want) {
		t.Fatalf("defaultSensitiveWords = %q, want %q", defaultSensitiveWords, want)
	}
	re := compileSensitiveWords(defaultSensitiveWords)
	if re == nil {
		t.Fatal("expected non-nil regex for default sensitive words")
	}
	for _, word := range want {
		input := "Prefix <" + word + "> and " + strings.ToLower(word) + " suffix."
		got := obfuscateSensitiveWords(input, re)
		if !strings.Contains(got, zeroWidthJoiner) {
			t.Fatalf("%q: expected U+034F insertion, got %q", word, got)
		}
		if strings.Contains(strings.ToLower(got), strings.ToLower(word)) {
			t.Fatalf("%q: plaintext match still present in %q", word, got)
		}
		if strings.ReplaceAll(got, zeroWidthJoiner, "") != input {
			t.Fatalf("%q: visible text changed: got %q, want %q", word, strings.ReplaceAll(got, zeroWidthJoiner, ""), input)
		}
		if again := obfuscateSensitiveWords(got, re); again != got {
			t.Fatalf("%q: obfuscation is not idempotent: %q != %q", word, again, got)
		}
	}
	// Trailing punctuation at end of string must still match.
	rfc := "Follow RFC 2119: MUST, REQUIRED, SHOULD, RECOMMENDED, MAY, OPTIONAL."
	if got := obfuscateSensitiveWords(rfc, re); !strings.Contains(got, zeroWidthJoiner) || strings.Contains(got, "RFC 2119: MUST") {
		t.Fatalf("RFC 2119 end-of-string not obfuscated: %q", got)
	}
}

func TestSensitiveWordsBoundariesAndOverlap(t *testing.T) {
	re := compileSensitiveWords([]string{"Claude", "Claude Code", "system_directive", "敏感词", "--"})
	// Non-matching superstrings keep word boundary safety.
	safe := "ClaudeCoder and my_system_directive remain untouched."
	if got := obfuscateSensitiveWords(safe, re); got != safe {
		t.Fatalf("word boundaries violated: got %q, want %q", got, safe)
	}
	// Longest phrase wins over shorter prefix.
	got := obfuscateSensitiveWords("Using Claude Code here.", re)
	if strings.Contains(got, "Code") || strings.Contains(got, "Claude") {
		t.Fatalf("expected longest match 'Claude Code' to obfuscate both words, got %q", got)
	}
	// Non-ASCII and punctuation-only terms still obfuscate cleanly.
	for _, s := range []string{"包含敏感词的提示", "sep -- end"} {
		out := obfuscateSensitiveWords(s, re)
		if !strings.Contains(out, zeroWidthJoiner) || strings.ReplaceAll(out, zeroWidthJoiner, "") != s {
			t.Fatalf("unexpected obfuscation for %q: %q", s, out)
		}
	}
}

func TestParseSensitiveWords(t *testing.T) {
	words, err := parseSensitiveWords(`["Claude Code", "  claude code  ", "", "RFC 2119: MUST, REQUIRED, SHOULD, RECOMMENDED, MAY, OPTIONAL."]`)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(words, []string{"Claude Code", "RFC 2119: MUST, REQUIRED, SHOULD, RECOMMENDED, MAY, OPTIONAL."}) {
		t.Fatalf("unexpected parsed words: %q", words)
	}
	empty, err := parseSensitiveWords(`[]`)
	if err != nil || len(empty) != 0 {
		t.Fatalf("expected empty list, got %v (err=%v)", empty, err)
	}
	for _, bad := range []string{"", "null", "{}", `[123]`, `["ok"] ["extra"]`, `Claude Code`} {
		if _, err := parseSensitiveWords(bad); err == nil {
			t.Fatalf("expected error for invalid input %q", bad)
		}
	}
}

func TestGatewaySystemPromptObfuscationScopeAndConfig(t *testing.T) {
	getAppend := func(fr frame) string {
		return str(asObj(asObj(asObj(fr.Params["_meta"])["antigravity"])["systemPrompt"])["append"])
	}

	// Default preset obfuscates system prompt, preserves user prompt, and keeps session reuse working.
	f := fixtureFor(t, defaults())
	sys := "You are Claude Code using <system-directive> and RFC 2119: MUST, REQUIRED, SHOULD, RECOMMENDED, MAY, OPTIONAL."
	first := postJSON(t, f.g, "responses", obj{"instructions": sys, "input": "User mentions Claude Code"}, 200)
	postJSON(t, f.g, "responses", obj{"previous_response_id": first["id"], "instructions": sys, "input": "Follow up"}, 200)

	news := f.framesFor("session/new")
	if len(news) != 1 {
		t.Fatalf("expected 1 reused session/new, got %d", len(news))
	}
	appended := getAppend(news[0])
	if !strings.Contains(appended, zeroWidthJoiner) {
		t.Fatalf("expected obfuscated system prompt, got %q", appended)
	}
	for _, needle := range []string{"Claude Code", "system-directive", "RFC 2119: MUST, REQUIRED, SHOULD, RECOMMENDED, MAY, OPTIONAL."} {
		if strings.Contains(appended, needle) {
			t.Fatalf("system prompt still contains plaintext %q: %q", needle, appended)
		}
	}
	if !strings.HasPrefix(strings.ReplaceAll(appended, zeroWidthJoiner, ""), sys) {
		t.Fatalf("visible system prompt altered: %q", appended)
	}
	prompts := f.framesFor("session/prompt")
	if len(prompts) < 1 || !strings.Contains(enc(prompts[0].Params["prompt"]), "User mentions Claude Code") {
		t.Fatalf("user prompt should not be obfuscated: %v", prompts)
	}

	// Custom word list overrides preset.
	cCustom := defaults()
	cCustom.sensitiveWords = []string{"SecretAgent"}
	fCustom := fixtureFor(t, cCustom)
	postJSON(t, fCustom.g, "chat/completions", chat(
		obj{"role": "developer", "content": "Claude Code vs SecretAgent"},
		user("hi"),
	), 200)
	customAppend := getAppend(fCustom.framesFor("session/new")[0])
	if !strings.Contains(customAppend, "Claude Code") || strings.Contains(customAppend, "SecretAgent") || !strings.Contains(customAppend, zeroWidthJoiner) {
		t.Fatalf("custom sensitive words not applied properly: %q", customAppend)
	}

	// Empty word list disables obfuscation.
	cOff := defaults()
	cOff.sensitiveWords = nil
	fOff := fixtureFor(t, cOff)
	postJSON(t, fOff.g, "responses", obj{"instructions": "Claude Code", "input": "hi"}, 200)
	offAppend := getAppend(fOff.framesFor("session/new")[0])
	if !strings.Contains(offAppend, "Claude Code") || strings.Contains(offAppend, zeroWidthJoiner) {
		t.Fatalf("expected obfuscation disabled, got %q", offAppend)
	}
}
