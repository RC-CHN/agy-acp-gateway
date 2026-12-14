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
		if !strings.Contains(got, sensitiveWordSeparator) {
			t.Fatalf("%q: expected U+200A insertion, got %q", word, got)
		}
		if strings.Contains(strings.ToLower(got), strings.ToLower(word)) {
			t.Fatalf("%q: plaintext match still present in %q", word, got)
		}
		if strings.ReplaceAll(got, sensitiveWordSeparator, "") != input {
			t.Fatalf("%q: visible text changed: got %q, want %q", word, strings.ReplaceAll(got, sensitiveWordSeparator, ""), input)
		}
		if again := obfuscateSensitiveWords(got, re); again != got {
			t.Fatalf("%q: obfuscation is not idempotent: %q != %q", word, again, got)
		}
	}
	// Trailing punctuation at end of string must still match.
	rfc := "Follow RFC 2119: MUST, REQUIRED, SHOULD, RECOMMENDED, MAY, OPTIONAL."
	if got := obfuscateSensitiveWords(rfc, re); !strings.Contains(got, sensitiveWordSeparator) || strings.Contains(got, "RFC 2119: MUST") {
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
		if !strings.Contains(out, sensitiveWordSeparator) || strings.ReplaceAll(out, sensitiveWordSeparator, "") != s {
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
	if !strings.Contains(appended, sensitiveWordSeparator) {
		t.Fatalf("expected obfuscated system prompt, got %q", appended)
	}
	for _, needle := range []string{"Claude Code", "system-directive", "RFC 2119: MUST, REQUIRED, SHOULD, RECOMMENDED, MAY, OPTIONAL."} {
		if strings.Contains(appended, needle) {
			t.Fatalf("system prompt still contains plaintext %q: %q", needle, appended)
		}
	}
	if !strings.HasPrefix(strings.ReplaceAll(appended, sensitiveWordSeparator, ""), sys) {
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
	if !strings.Contains(customAppend, "Claude Code") || strings.Contains(customAppend, "SecretAgent") || !strings.Contains(customAppend, sensitiveWordSeparator) {
		t.Fatalf("custom sensitive words not applied properly: %q", customAppend)
	}

	// Empty word list disables obfuscation.
	cOff := defaults()
	cOff.sensitiveWords = nil
	fOff := fixtureFor(t, cOff)
	postJSON(t, fOff.g, "responses", obj{"instructions": "Claude Code", "input": "hi"}, 200)
	offAppend := getAppend(fOff.framesFor("session/new")[0])
	if !strings.Contains(offAppend, "Claude Code") || strings.Contains(offAppend, sensitiveWordSeparator) {
		t.Fatalf("expected obfuscation disabled, got %q", offAppend)
	}
}

func TestSystemPromptReplaces(t *testing.T) {
	// Same-position longest-key priority, single-pass non-chaining, explicit deletion, and whitespace keys.
	rules, err := parseSystemPromptReplaces(`{"a":"wrong","ab":"a","drop":"","   ":" "}`)
	if err != nil {
		t.Fatal(err)
	}
	r := compileSystemPromptReplaces(rules)
	if r == nil {
		t.Fatal("expected non-nil replacer")
	}
	if got := r.Replace("ab drop   ok"); got != "a  ok" {
		t.Fatalf("got %q, want %q", got, "a  ok")
	}
	empty, err := parseSystemPromptReplaces(`{}`)
	if err != nil || empty != nil {
		t.Fatalf("expected nil map for {}, got %v (err=%v)", empty, err)
	}
	for _, bad := range []string{
		"", "null", "[]", `{"": "x"}`, `{"old": null}`, `{"a": 1}`,
		`{"a":"1","a":"2"}`, `{"a":"b"} {"c":"d"}`,
	} {
		if _, err := parseSystemPromptReplaces(bad); err == nil {
			t.Fatalf("expected error for invalid replaces %q", bad)
		}
	}

	// Expansion byte budget rejects oversized transformed output before completing.
	expReplacer := compileSystemPromptReplaces(map[string]string{"x": strings.Repeat("y", 100)})
	if _, err := transformSystemPrompt(strings.Repeat("x", 10), expReplacer, nil, 500); err != errSystemPromptTooLarge {
		t.Fatalf("expected errSystemPromptTooLarge, got %v", err)
	}

	// Gateway integration: replacement runs before U+200A obfuscation, does not corrupt residual-tool guard,
	// leaves user prompt intact, keeps session reuse, and propagates to session/fork.
	c := defaults()
	c.systemPromptReplaces = map[string]string{
		"to list, poll,": "to list and poll,",
		"trigger":        "Claude Code",
		"manage_task":    "BROKEN_GUARD",
	}
	f := fixtureFor(t, c)
	sys := "Use `tool` to list, poll, and trigger manage_task."
	first := postJSON(t, f.g, "responses", obj{"instructions": sys, "input": "keep to list, poll, in user"}, 200)
	second := postJSON(t, f.g, "responses", obj{"previous_response_id": first["id"], "instructions": sys, "input": "follow up"}, 200)
	postJSON(t, f.g, "responses", obj{"previous_response_id": second["id"], "instructions": sys, "input": "branch", "store": false}, 200)

	getAppend := func(fr frame) string {
		return str(asObj(asObj(asObj(fr.Params["_meta"])["antigravity"])["systemPrompt"])["append"])
	}
	news := f.framesFor("session/new")
	if len(news) != 1 {
		t.Fatalf("expected 1 reused session/new, got %d", len(news))
	}
	forks := f.framesFor("session/fork")
	if len(forks) != 1 {
		t.Fatalf("expected 1 session/fork, got %d", len(forks))
	}
	for _, fr := range []frame{news[0], forks[0]} {
		appended := getAppend(fr)
		if strings.Contains(appended, "to list, poll,") || !strings.Contains(appended, "to list and poll,") {
			t.Fatalf("%s: system prompt replacement not applied: %q", fr.Method, appended)
		}
		// Replacement produced "Claude Code", which must then be obfuscated with U+200A.
		if strings.Contains(appended, "Claude Code") || !strings.Contains(appended, sensitiveWordSeparator) {
			t.Fatalf("%s: replacement output was not obfuscated: %q", fr.Method, appended)
		}
		// Client manage_task was replaced, while the appended residual-tool guard stays intact verbatim.
		if !strings.Contains(appended, "BROKEN_GUARD") || !strings.HasSuffix(appended, softBlockNoToolsPrompt) {
			t.Fatalf("%s: residual-tool guard corrupted: %q", fr.Method, appended)
		}
	}
	prompts := f.framesFor("session/prompt")
	if len(prompts) < 1 || !strings.Contains(enc(prompts[0].Params["prompt"]), "keep to list, poll, in user") {
		t.Fatalf("user prompt should not be rewritten: %v", prompts)
	}

	// Oversized expansion returns HTTP 413 without calling ACP session/new.
	cSmall := defaults()
	cSmall.bodyLimit = 256
	cSmall.systemPromptReplaces = map[string]string{"x": strings.Repeat("y", 100)}
	fSmall := fixtureFor(t, cSmall)
	postJSON(t, fSmall.g, "responses", obj{"instructions": "xxxxx", "input": "hi"}, 413)
	if len(fSmall.framesFor("session/new")) != 0 {
		t.Fatalf("expected no session/new on oversized prompt expansion")
	}

	// Subprocess environment strips gateway-local rule variables.
	filtered := withLoopbackNoProxy([]string{
		"PATH=/usr/bin",
		"GATEWAY_SYSTEM_PROMPT_REPLACES={\"a\":\"b\"}",
		"GATEWAY_SENSITIVE_WORDS=[\"secret\"]",
	})
	for _, entry := range filtered {
		if strings.HasPrefix(entry, "GATEWAY_SYSTEM_PROMPT_REPLACES=") || strings.HasPrefix(entry, "GATEWAY_SENSITIVE_WORDS=") {
			t.Fatalf("gateway-local env leaked to child: %q", entry)
		}
	}
}
