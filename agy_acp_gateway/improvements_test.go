package main

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestResponsesTranscriptReuse(t *testing.T) {
	for _, stateless := range []bool{false, true} {
		name := "stored"
		if stateless {
			name = "stateless with cache"
		}
		t.Run(name, func(t *testing.T) {
			c := defaults()
			c.cacheStateless = stateless
			f := fixtureFor(t, c)
			h := []any{user("tools: weather and clock")}
			tools := specs("weather", "clock")
			first := postJSON(t, f.g, "responses", obj{"input": h, "tools": tools, "store": !stateless}, 200)
			calls := responseCalls(first)
			if len(calls) != 2 {
				t.Fatal(first)
			}
			input := withOutput(h, first, callResult(calls[1]["call_id"], "cloudy"), callResult(calls[0]["call_id"], "18:00"))
			for i, raw := range input {
				if item := asObj(raw); item["type"] == "function_call" {
					clone := obj{}
					for k, v := range item {
						clone[k] = v
					}
					clone["arguments"] = "  " + str(item["arguments"]) + "  "
					input[i] = clone
				}
			}
			next := postJSON(t, f.g, "responses", obj{"input": input, "tools": tools, "store": !stateless}, 200)
			if !strings.Contains(responseText(next), "cloudy") || len(f.framesFor("session/prompt")) != 1 {
				t.Fatal("did not resume the original tool calls", next)
			}
			last := postJSON(t, f.g, "responses", obj{"input": withOutput(input, next, user("next turn")), "tools": tools, "store": !stateless}, 200)
			if responseText(last) != "echo: next turn" || len(f.framesFor("session/new")) != 1 {
				t.Fatal("did not reuse the ACP session", last, f.framesFor("session/new"))
			}
			stats := f.g.telemetry.dashboard()
			if stats["session_reused"] != uint64(1) || stats["session_rebuilt"] != uint64(1) || stats["tool_resumed"] != uint64(1) {
				t.Fatal(stats)
			}
			postJSON(t, f.g, "responses", obj{"previous_response_id": first["id"], "input": "obsolete"}, 400)
			if stateless {
				postJSON(t, f.g, "responses", obj{"previous_response_id": last["id"], "input": "private"}, 400)
			}
		})
	}
}

func TestChatConcurrentTranscriptBranches(t *testing.T) {
	for _, explicit := range []bool{false, true} {
		f := fixtureFor(t, defaults())
		request := func(messages ...obj) obj {
			q := chat(messages...)
			q["user"] = "same-account"
			if explicit {
				q["prompt_cache_key"] = "same-explicit-key"
			}
			return q
		}
		first := user("same first turn")
		base := assistant(postJSON(t, f.g, "chat/completions", request(first), 200))
		branches := []obj{user("left"), user("right")}
		var answers []obj
		for _, branch := range branches {
			answers = append(answers, assistant(postJSON(t, f.g, "chat/completions", request(first, base, branch), 200)))
		}
		for i, branch := range branches {
			postJSON(t, f.g, "chat/completions", request(first, base, branch, answers[i], user("continue")), 200)
		}
		prompts := f.framesFor("session/prompt")
		if len(f.framesFor("session/new")) != 2 || prompts[1].Params["sessionId"] != prompts[3].Params["sessionId"] ||
			prompts[2].Params["sessionId"] != prompts[4].Params["sessionId"] {
			t.Fatal("conversation branches were not independently reused")
		}
	}
}

func TestModelDirectoryAndTelemetry(t *testing.T) {
	c := defaults()
	c.key, c.metrics = "fixture", true
	c.models = map[string]string{"fast": "mock", "obsolete": "missing"}
	c.usageFile = filepath.Join(t.TempDir(), "usage.json")
	g := fixtureFor(t, c).g
	g.modelDetails = map[string]modelInfo{"mock": {Name: "Native display name", ReasoningEffort: []string{"low", "high"}}}
	h := http.Header{"Authorization": {"Bearer fixture"}}
	get := func(path string, headers http.Header, status int) string {
		t.Helper()
		res := invoke(context.Background(), g, "GET", path, "", headers)
		if res.Code != status {
			t.Fatalf("%s: HTTP %d, want %d", path, res.Code, status)
		}
		return res.Body.String()
	}
	get("/v1/models/fast", nil, 401)
	var m modelInfo
	if err := json.Unmarshal([]byte(get("/v1/models/fast", h, 200)), &m); err != nil ||
		m.ID != "fast" || m.Name != "Native display name" || m.CanonicalID != "mock" || len(m.ReasoningEffort) != 2 {
		t.Fatal(m, err)
	}
	get("/v1/models/obsolete", h, 404)
	get("/metrics", nil, 401)
	secret := "private-transcript-marker"
	w := invoke(context.Background(), g, "POST", "/v1/responses", enc(obj{"model": "fast", "input": secret}), h)
	if w.Code != 200 {
		t.Fatal(w.Body.String())
	}
	retry := int64(7)
	for i := 0; i < 22; i++ {
		f := problem(429, "upstream_rate_limited", secret)
		f.upstream, f.retryAfter = obj{"provider_http_status": 429}, &retry
		g.recordRequest(time.Now(), "/v1/responses", "req_fixture", m.CanonicalID, f, nil, lease{})
	}
	if err := g.saveUsage(); err != nil {
		t.Fatal(err)
	}
	reloaded := newGateway(context.Background(), c)
	if err := reloaded.loadUsage(); err != nil {
		t.Fatal(err)
	}
	if reloaded.usage.total.Load() != 23 || reloaded.usage.failed.Load() != 22 {
		t.Fatal(reloaded.usage.snapshot())
	}
	if data, err := os.ReadFile(c.usageFile); err != nil || strings.Contains(string(data), secret) || strings.Contains(string(data), "req_fixture") {
		t.Fatal("unexpected data in persisted usage")
	}
	summary := get("/admin/api/status", h, 200)
	if strings.Contains(summary, secret) || strings.Count(summary, `"request_id":"req_fixture"`) != 20 ||
		!strings.Contains(summary, `"cooldown_until"`) {
		t.Fatal(summary)
	}
	metrics := get("/metrics", h, 200)
	if !strings.Contains(metrics, "agy_gateway_requests_total 23\n") || !strings.Contains(metrics, "agy_gateway_request_duration_seconds_count 23\n") {
		t.Fatal(metrics)
	}
	h.Set("Content-Type", "application/json")
	res := invoke(context.Background(), g, "POST", "/admin/api/usage/reset", "{}", h)
	if res.Code != 200 || reloaded.loadUsage() != nil || reloaded.usage.total.Load() != 0 {
		t.Fatal(res.Code, reloaded.usage.snapshot())
	}
}

func TestEphemeralUserBlocksAndCustomSessionHeaders(t *testing.T) {
	c := defaults()
	c.cors = "https://app.example"
	c.sessionHeaders = parseHeaderNames("x-custom-conv-id, X-Other-Id, x-custom-conv-id")
	f := fixtureFor(t, c)

	// CORS preflight advertises configured custom session headers.
	pre := invoke(context.Background(), f.g, "OPTIONS", "/v1/chat/completions", "", http.Header{"Origin": {"https://app.example"}})
	if pre.Code != 204 || !strings.Contains(pre.Header().Get("Access-Control-Allow-Headers"), "X-Custom-Conv-Id") {
		t.Fatalf("preflight headers: code=%d allow=%q", pre.Code, pre.Header().Get("Access-Control-Allow-Headers"))
	}

	postWith := func(headers http.Header, body obj) obj {
		t.Helper()
		w := invoke(context.Background(), f.g, "POST", "/v1/chat/completions", enc(body), headers)
		if w.Code != 200 {
			t.Fatalf("HTTP %d: %s", w.Code, w.Body.String())
		}
		var out obj
		if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
			t.Fatal(err)
		}
		return out
	}

	// Turn 1 includes ephemeral text blocks (middle + trailing) that the client strips before Turn 2.
	turn1Full := obj{"role": "user", "content": []obj{
		{"type": "text", "text": "hello world"},
		{"type": "text", "text": "<ephemeral-mention>"},
		{"type": "text", "text": "<persistent-time>"},
		{"type": "text", "text": "<ephemeral-rag>"},
	}}
	turn1Persisted := obj{"role": "user", "content": []obj{
		{"type": "text", "text": "hello world"},
		{"type": "text", "text": "<persistent-time>"},
	}}

	// Works both with a custom session header and with implicit transcript key.
	for _, headers := range []http.Header{{"X-Custom-Conv-Id": {"conv-1"}}, nil} {
		beforeNew := len(f.framesFor("session/new"))
		a1 := assistant(postWith(headers, chat(turn1Full)))
		a2 := assistant(postWith(headers, chat(turn1Persisted, a1, user("follow up"))))
		if str(a2["content"]) != "echo: follow up" {
			t.Fatalf("unexpected reply: %v", a2)
		}
		if got := len(f.framesFor("session/new")) - beforeNew; got != 1 {
			t.Fatalf("expected 1 reused session for headers=%v, got %d session/new", headers, got)
		}
	}

	// Editing the primary user block must NOT reuse the existing session.
	hdr := http.Header{"X-Custom-Conv-Id": {"conv-edit"}}
	a1 := assistant(postWith(hdr, chat(turn1Full)))
	beforeNew := len(f.framesFor("session/new"))
	postWith(hdr, chat(user("edited prompt"), a1, user("next")))
	if len(f.framesFor("session/new")) != beforeNew+1 {
		t.Fatalf("expected rebuild when primary user block changed")
	}

	// Removing an image block must NOT be treated as an ephemeral text strip.
	img := "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mP8/x8AAusB9Wl7p2QAAAAASUVORK5CYII="
	imgTurn := obj{"role": "user", "content": []obj{
		{"type": "text", "text": "describe image"},
		{"type": "image_url", "image_url": obj{"url": "data:image/png;base64," + img}},
	}}
	hdrImg := http.Header{"X-Custom-Conv-Id": {"conv-img"}}
	aImg := assistant(postWith(hdrImg, chat(imgTurn)))
	beforeImg := len(f.framesFor("session/new"))
	postWith(hdrImg, chat(user("describe image"), aImg, user("again")))
	if len(f.framesFor("session/new")) != beforeImg+1 {
		t.Fatalf("expected rebuild when image block was dropped")
	}
}

func TestSystemWhitespaceAndRebuildReasons(t *testing.T) {
	c := defaults()
	c.metrics = true
	f := fixtureFor(t, c)

	post := func(path string, body obj, headers http.Header) obj {
		t.Helper()
		w := invoke(context.Background(), f.g, "POST", "/v1/"+path, enc(body), headers)
		if w.Code != 200 {
			t.Fatalf("%s HTTP %d: %s", path, w.Code, w.Body.String())
		}
		var out obj
		if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
			t.Fatal(err)
		}
		return out
	}

	// 1) new + whitespace-normalized system prompt reuse (no rebuild on trailing newline)
	hdr := http.Header{"X-Conversation-Id": {"conv-reasons"}}
	a1 := assistant(post("chat/completions", chat(obj{"role": "system", "content": "Be concise."}, user("turn 1")), hdr))
	a2 := assistant(post("chat/completions", chat(obj{"role": "system", "content": "\nBe concise.  \n"}, user("turn 1"), a1, user("turn 2")), hdr))
	if len(f.framesFor("session/new")) != 1 {
		t.Fatalf("expected system prompt whitespace diff to reuse session, got %d session/new", len(f.framesFor("session/new")))
	}

	// 2) config_changed: explicit key exists, system prompt meaningfully changed
	post("chat/completions", chat(obj{"role": "system", "content": "Be verbose."}, user("turn 1"), a1, user("turn 2"), a2, user("turn 3")), hdr)

	// 3) prefix_mismatch: explicit key + matching config, but history was edited
	post("chat/completions", chat(obj{"role": "system", "content": "Be concise."}, user("edited turn 1"), a1, user("turn 2")), hdr)

	// 4) stateless: store:false multi-turn replay with -cache-stateless-responses=false
	r1 := post("responses", obj{"store": false, "input": "stateless 1"}, nil)
	post("responses", obj{"store": false, "input": withOutput([]any{user("stateless 1")}, r1, user("stateless 2"))}, nil)

	// 5) no_session: multi-turn replay under a key with no live session
	post("chat/completions", chat(user("old turn"), obj{"role": "assistant", "content": "old reply"}, user("resumed after restart")), http.Header{"X-Conversation-Id": {"conv-cold-replay"}})

	stats := f.g.telemetry.dashboard()
	reasons := asObj(stats["session_rebuilt_reasons"])
	want := map[string]uint64{
		"new":             2, // conv-reasons turn 1 + stateless turn 1
		"stateless":       1, // stateless turn 2
		"config_changed":  1, // Be verbose
		"prefix_mismatch": 1, // edited turn 1
		"no_session":      1, // conv-cold-replay
	}
	var sum uint64
	for k, w := range want {
		got, _ := reasons[k].(uint64)
		if got != w {
			t.Fatalf("rebuild reason %q = %d, want %d (all=%v)", k, got, w, reasons)
		}
		sum += got
	}
	if stats["session_rebuilt"] != sum || stats["session_reused"] != uint64(1) {
		t.Fatalf("unexpected totals: rebuilt=%v reused=%v reasons=%v", stats["session_rebuilt"], stats["session_reused"], reasons)
	}

	metricsRes := invoke(context.Background(), f.g, "GET", "/metrics", "", nil)
	if metricsRes.Code != 200 {
		t.Fatalf("/metrics HTTP %d", metricsRes.Code)
	}
	metricsBody := metricsRes.Body.String()
	for k, w := range want {
		line := `agy_gateway_session_rebuilt_reason_total{reason="` + k + `"} ` + string(rune('0'+w)) + "\n"
		if !strings.Contains(metricsBody, line) {
			t.Fatalf("missing metric line %q in:\n%s", line, metricsBody)
		}
	}
}

func TestEvictionPrefersSingleTurnOverMultiTurn(t *testing.T) {
	c := defaults()
	c.maxSessions = 2
	f := fixtureFor(t, c)

	post := func(id string, msgs ...obj) obj {
		t.Helper()
		w := invoke(context.Background(), f.g, "POST", "/v1/chat/completions", enc(chat(msgs...)), http.Header{"X-Conversation-Id": {id}})
		if w.Code != 200 {
			t.Fatalf("%s HTTP %d: %s", id, w.Code, w.Body.String())
		}
		var out obj
		if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
			t.Fatal(err)
		}
		return out
	}

	// Build a multi-turn session first (older last-used timestamp).
	a1 := assistant(post("long", user("l1")))
	a2 := assistant(post("long", user("l1"), a1, user("l2")))
	// Then a newer single-turn session.
	post("short", user("s1"))
	// A third session forces eviction: should evict "short", keeping "long" alive!
	post("third", user("t1"))

	beforeNew := len(f.framesFor("session/new"))
	post("long", user("l1"), a1, user("l2"), a2, user("l3"))
	if len(f.framesFor("session/new")) != beforeNew {
		t.Fatalf("expected multi-turn session 'long' to survive eviction of single-turn session 'short'")
	}
}
