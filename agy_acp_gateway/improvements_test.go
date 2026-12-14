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
	img := "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAIAAACQd1PeAAAADElEQVR4nGP4z8AAAAMBAQDJ/pLvAAAAAElFTkSuQmCC"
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

func TestDormantSessionLoadAndFallback(t *testing.T) {
	c := defaults()
	c.maxSessions = 1
	c.metrics = true
	f := fixtureFor(t, c)
	tools := specs("weather")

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

	// 1) Turn 1 with tools, then idle-reap into dormant index.
	hdr := http.Header{"X-Conversation-Id": {"dormant-conv"}}
	r1 := post("responses", obj{"input": []any{user("hello")}, "tools": tools}, hdr)
	f.g.mu.Lock()
	var origID string
	for _, s := range f.g.sessions {
		origID = s.id
		s.last = time.Now().Add(-2 * c.idle)
	}
	f.g.mu.Unlock()
	f.g.reap()
	f.g.mu.Lock()
	if len(f.g.sessions) != 0 || f.g.dormantTotal != 1 {
		f.g.mu.Unlock()
		t.Fatalf("expected 0 live and 1 dormant session after reap, got live=%d dormant=%d", len(f.g.sessions), f.g.dormantTotal)
	}
	f.g.mu.Unlock()

	// 2) Turn 2 wakes via session/resume (preferred over session/load when advertised), rebinds MCP token, and sends only delta prompt.
	beforeNew := len(f.framesFor("session/new"))
	turn2In := withOutput([]any{user("hello")}, r1, user("tools: wake"))
	r2 := post("responses", obj{"input": turn2In, "tools": tools}, hdr)
	calls := responseCalls(r2)
	if len(calls) != 1 || str(calls[0]["name"]) != "weather" {
		t.Fatalf("expected tool call after session/resume MCP rebind, got %v", r2)
	}
	resumes := f.framesFor("session/resume")
	if len(resumes) != 1 || str(resumes[0].Params["sessionId"]) != origID || len(f.framesFor("session/new")) != beforeNew {
		t.Fatalf("expected session/resume(%s) without session/new, resumes=%v news=%d", origID, resumes, len(f.framesFor("session/new")))
	}
	prompts := f.framesFor("session/prompt")
	lastPrompt := enc(prompts[len(prompts)-1].Params["prompt"])
	if strings.Contains(lastPrompt, "Conversation history follows") || !strings.Contains(lastPrompt, "tools: wake") {
		t.Fatalf("expected incremental prompt after session/resume, got %s", lastPrompt)
	}
	// Finish tool turn so session becomes idle again.
	r2Done := post("responses", obj{"input": withOutput(turn2In, r2, callResult(calls[0]["call_id"], "sunny")), "tools": tools}, hdr)
	if !strings.Contains(responseText(r2Done), "sunny") {
		t.Fatalf("tool resume after session/resume failed: %v", r2Done)
	}

	// 3) Disable resume capability (v1.5.14 mode), evict via maxSessions=1, then wake via session/load (verifies replay suppression + close->load order).
	f.g.worker.canResume = false
	post("responses", obj{"input": "other conversation"}, http.Header{"X-Conversation-Id": {"other-conv"}})
	turn3In := withOutput(withOutput(turn2In, r2, callResult(calls[0]["call_id"], "sunny")), r2Done, user("after eviction"))
	r3 := post("responses", obj{"input": turn3In, "tools": tools}, hdr)
	if responseText(r3) != "echo: after eviction" || len(f.framesFor("session/load")) != 1 || strings.Contains(enc(r3), "historical-replay-must-be-ignored") {
		t.Fatalf("expected session/load after eviction without replay leak, text=%q loads=%d", responseText(r3), len(f.framesFor("session/load")))
	}

	stats := f.g.telemetry.dashboard()
	if stats["session_reloaded"] != uint64(2) {
		t.Fatalf("expected session_reloaded=2, got %v", stats["session_reloaded"])
	}
	metricsRes := invoke(context.Background(), f.g, "GET", "/metrics", "", nil)
	if !strings.Contains(metricsRes.Body.String(), "agy_gateway_session_reloaded_total 2\n") {
		t.Fatalf("missing reloaded metric:\n%s", metricsRes.Body.String())
	}

	// 4) Fallback to session/new + replayBlocks on -32601/-32002, and do NOT mask -32000 auth errors.
	fFail := fixtureWithACP(t, defaults(), func(p *peer, fr frame) bool {
		if fr.Method == "session/resume" {
			p.reject(fr.ID)
			return true
		}
		return false
	})
	hdrFail := http.Header{"X-Conversation-Id": {"fallback-conv"}}
	a1 := assistant(postJSONWithHeaders(t, fFail.g, "chat/completions", chat(user("first")), hdrFail, 200))
	fFail.g.mu.Lock()
	for _, s := range fFail.g.sessions {
		s.last = time.Now().Add(-2 * time.Hour)
	}
	fFail.g.mu.Unlock()
	fFail.g.reap()
	a2 := assistant(postJSONWithHeaders(t, fFail.g, "chat/completions", chat(user("first"), a1, user("second")), hdrFail, 200))
	if str(a2["content"]) != "echo: second" || len(fFail.framesFor("session/resume")) != 1 || len(fFail.framesFor("session/new")) != 2 {
		t.Fatalf("fallback from failed session/resume failed: a2=%v resumes=%d news=%d", a2, len(fFail.framesFor("session/resume")), len(fFail.framesFor("session/new")))
	}

	// 5) 429 capacity rejection must NOT consume dormant session.
	cCap := defaults()
	cCap.maxSessions = 1
	cCap.maxTurns = 1
	fCap := fixtureFor(t, cCap)
	hdrCap := http.Header{"X-Conversation-Id": {"cap-conv"}}
	ca1 := assistant(postJSONWithHeaders(t, fCap.g, "chat/completions", chat(user("hello cap")), hdrCap, 200))
	fCap.g.mu.Lock()
	for _, s := range fCap.g.sessions {
		s.last = time.Now().Add(-2 * time.Hour)
	}
	fCap.g.mu.Unlock()
	fCap.g.reap()
	// Hold the single turn slot busy with a waiting prompt.
	waitCtx, cancelWait := context.WithCancel(context.Background())
	waitDone := make(chan struct{})
	go func() {
		invoke(waitCtx, fCap.g, "POST", "/v1/chat/completions", enc(chat(user("wait: busy"))), http.Header{"X-Conversation-Id": {"busy-conv"}})
		close(waitDone)
	}()
	until(t, func() bool { return len(fCap.framesFor("session/prompt")) >= 2 })
	postJSONWithHeaders(t, fCap.g, "chat/completions", chat(user("hello cap"), ca1, user("retry after 429")), hdrCap, 429)
	cancelWait()
	<-waitDone
	until(t, func() bool { fCap.g.mu.Lock(); defer fCap.g.mu.Unlock(); return fCap.g.activeLocked() == 0 })
	// Dormant session must still be intact and wake via session/resume!
	ca2 := assistant(postJSONWithHeaders(t, fCap.g, "chat/completions", chat(user("hello cap"), ca1, user("retry after 429")), hdrCap, 200))
	if str(ca2["content"]) != "echo: retry after 429" || len(fCap.framesFor("session/resume")) != 1 {
		t.Fatalf("dormant session lost after 429: ca2=%v resumes=%d", ca2, len(fCap.framesFor("session/resume")))
	}

	// 6) Uncertain session/close failure must skip session/resume and safely fall back to session/new.
	fBadClose := fixtureWithACP(t, defaults(), func(p *peer, fr frame) bool {
		if fr.Method == "session/close" {
			_ = p.send(obj{"jsonrpc": "2.0", "id": fr.ID, "error": obj{"code": -32603, "message": "close failed"}})
			return true
		}
		return false
	})
	hdrBC := http.Header{"X-Conversation-Id": {"bad-close"}}
	ba1 := assistant(postJSONWithHeaders(t, fBadClose.g, "chat/completions", chat(user("bc1")), hdrBC, 200))
	fBadClose.g.mu.Lock()
	for _, s := range fBadClose.g.sessions {
		s.last = time.Now().Add(-2 * time.Hour)
	}
	fBadClose.g.mu.Unlock()
	fBadClose.g.reap()
	postJSONWithHeaders(t, fBadClose.g, "chat/completions", chat(user("bc1"), ba1, user("bc2")), hdrBC, 200)
	if len(fBadClose.framesFor("session/resume")) != 0 || len(fBadClose.framesFor("session/new")) != 2 {
		t.Fatalf("uncertain close should skip session/resume: resumes=%d news=%d", len(fBadClose.framesFor("session/resume")), len(fBadClose.framesFor("session/new")))
	}

	// 7) -32000 auth error on session/resume must surface 503 (not masked by session/new) and clear ALL dormant sessions.
	fAuth := fixtureWithACP(t, defaults(), func(p *peer, fr frame) bool {
		if fr.Method == "session/resume" {
			_ = p.send(obj{"jsonrpc": "2.0", "id": fr.ID, "error": obj{"code": -32000, "message": "Authentication required"}})
			return true
		}
		return false
	})
	hdrAuth := http.Header{"X-Conversation-Id": {"auth-conv"}}
	aa1 := assistant(postJSONWithHeaders(t, fAuth.g, "chat/completions", chat(user("auth1")), hdrAuth, 200))
	postJSONWithHeaders(t, fAuth.g, "chat/completions", chat(user("auth-other")), http.Header{"X-Conversation-Id": {"auth-other"}}, 200)
	fAuth.g.mu.Lock()
	for _, s := range fAuth.g.sessions {
		s.last = time.Now().Add(-2 * time.Hour)
	}
	fAuth.g.mu.Unlock()
	fAuth.g.reap()
	postJSONWithHeaders(t, fAuth.g, "chat/completions", chat(user("auth1"), aa1, user("auth2")), hdrAuth, 503)
	fAuth.g.mu.Lock()
	dormantLeft := fAuth.g.dormantTotal
	fAuth.g.mu.Unlock()
	if len(fAuth.framesFor("session/new")) != 2 || dormantLeft != 0 {
		t.Fatalf("auth error should not fall back to session/new and must clear all dormant sessions: news=%d dormant=%d", len(fAuth.framesFor("session/new")), dormantLeft)
	}
	// Startup probe returning acp_auth_required must also clear any dormant sessions archived on prior worker exit.
	fProbe := fixtureFor(t, defaults())
	postJSONWithHeaders(t, fProbe.g, "chat/completions", chat(user("probe-dormant")), http.Header{"X-Conversation-Id": {"probe-conv"}}, 200)
	fProbe.g.mu.Lock()
	for _, s := range fProbe.g.sessions {
		s.last = time.Now().Add(-2 * time.Hour)
	}
	fProbe.g.mu.Unlock()
	fProbe.g.reap()
	fProbe.g.mu.Lock()
	fProbe.g.recordProbeFailureLocked(problem(503, "acp_auth_required", "auth required"), true)
	probeDormant := fProbe.g.dormantTotal
	fProbe.g.mu.Unlock()
	if probeDormant != 0 {
		t.Fatalf("recordProbeFailureLocked(acp_auth_required) must clear dormant sessions, got %d", probeDormant)
	}

	// 8) Empty {} session/resume response skips redundant set_model and preserves configOptions for effort.
	var emptyID string
	fEmpty := fixtureWithACP(t, defaults(), func(p *peer, fr frame) bool {
		if fr.Method == "session/resume" {
			emptyID = str(fr.Params["sessionId"])
			p.reply(fr.ID, obj{})
			return true
		}
		if fr.Method == "session/prompt" && str(fr.Params["sessionId"]) == emptyID {
			p.notify("session/update", obj{"sessionId": emptyID, "update": obj{"sessionUpdate": "agent_message_chunk", "content": obj{"type": "text", "text": "empty-resume-ok"}}})
			p.reply(fr.ID, obj{"stopReason": "end_turn"})
			return true
		}
		return false
	})
	hdrE := http.Header{"X-Conversation-Id": {"empty-resume"}}
	ea1 := assistant(postJSONWithHeaders(t, fEmpty.g, "chat/completions", obj{"model": "mock-alt", "messages": []obj{user("e1")}}, hdrE, 200))
	fEmpty.g.mu.Lock()
	for _, s := range fEmpty.g.sessions {
		s.last = time.Now().Add(-2 * time.Hour)
	}
	fEmpty.g.mu.Unlock()
	fEmpty.g.reap()
	beforeSetModel := len(fEmpty.framesFor("session/set_model"))
	ea2 := assistant(postJSONWithHeaders(t, fEmpty.g, "chat/completions", obj{"model": "mock-alt", "reasoning_effort": "high", "messages": []obj{user("e1"), ea1, user("e2")}}, hdrE, 200))
	if str(ea2["content"]) != "empty-resume-ok" || len(fEmpty.framesFor("session/set_model")) != beforeSetModel || len(fEmpty.framesFor("session/set_config_option")) != 1 {
		t.Fatalf("empty resume response handling failed: ea2=%v set_model=%d set_opt=%d", ea2, len(fEmpty.framesFor("session/set_model"))-beforeSetModel, len(fEmpty.framesFor("session/set_config_option")))
	}
}

func TestTipForkStatelessChild(t *testing.T) {
	c := defaults()
	c.metrics = true
	f := fixtureFor(t, c)
	tools := specs("weather")

	// 1) Stored parent with instructions + tools, then stateless child forks from parent tip.
	parent := postJSON(t, f.g, "responses", obj{"instructions": "fork-sys", "input": "parent turn", "tools": tools}, 200)
	beforeNew := len(f.framesFor("session/new"))
	child := postJSON(t, f.g, "responses", obj{"previous_response_id": parent["id"], "store": false, "instructions": "fork-sys", "input": "tools: child"}, 200)
	calls := responseCalls(child)
	if len(calls) != 1 || str(calls[0]["name"]) != "weather" {
		t.Fatalf("expected child tool call after tip fork, got %v", child)
	}
	if len(f.framesFor("session/fork")) != 1 || len(f.framesFor("session/new")) != beforeNew {
		t.Fatalf("expected session/fork without session/new: forks=%d news=%d", len(f.framesFor("session/fork")), len(f.framesFor("session/new")))
	}
	prompts := f.framesFor("session/prompt")
	if got := enc(prompts[len(prompts)-1].Params["prompt"]); strings.Contains(got, "Conversation history follows") || !strings.Contains(got, "tools: child") {
		t.Fatalf("expected delta-only prompt after tip fork, got %s", got)
	}
	// Child ID stays non-addressable.
	postJSON(t, f.g, "responses", obj{"previous_response_id": child["id"], "input": "orphan"}, 400)
	// Parent stays intact and completes its own tool turn independently.
	p2 := postJSON(t, f.g, "responses", obj{"previous_response_id": parent["id"], "instructions": "fork-sys", "input": "tools: parent2"}, 200)
	pCalls := responseCalls(p2)
	if len(pCalls) != 1 {
		t.Fatalf("parent tool turn failed after child fork: %v", p2)
	}
	p2Done := postJSON(t, f.g, "responses", obj{"previous_response_id": p2["id"], "instructions": "fork-sys", "input": []any{callResult(pCalls[0]["call_id"], "windy")}}, 200)
	if !strings.Contains(responseText(p2Done), "windy") {
		t.Fatalf("parent tool resume failed: %v", p2Done)
	}
	// Child omitting instructions when parent had instructions must NOT fork (no old instruction leak).
	beforeForks := len(f.framesFor("session/fork"))
	postJSON(t, f.g, "responses", obj{"previous_response_id": p2Done["id"], "store": false, "input": "no instructions"}, 200)
	if len(f.framesFor("session/fork")) != beforeForks {
		t.Fatalf("child with mismatched/omitted instructions should not fork parent")
	}

	stats := f.g.telemetry.dashboard()
	if stats["session_forked"] != uint64(1) {
		t.Fatalf("expected session_forked=1, got %v", stats["session_forked"])
	}
	if metricsBody := invoke(context.Background(), f.g, "GET", "/metrics", "", nil).Body.String(); !strings.Contains(metricsBody, "agy_gateway_session_forked_total 1\n") {
		t.Fatalf("missing forked metric:\n%s", metricsBody)
	}

	// 2) Fallback to session/new + replayBlocks on -32601, and release parent.forking.
	fFail := fixtureWithACP(t, defaults(), func(p *peer, fr frame) bool {
		if fr.Method == "session/fork" {
			p.reject(fr.ID)
			return true
		}
		return false
	})
	fp := postJSON(t, fFail.g, "responses", obj{"input": "parent"}, 200)
	fc := postJSON(t, fFail.g, "responses", obj{"previous_response_id": fp["id"], "store": false, "input": "child"}, 200)
	if responseText(fc) != "echo: child" || len(fFail.framesFor("session/fork")) != 1 || len(fFail.framesFor("session/new")) != 2 {
		t.Fatalf("fork fallback failed: fc=%v forks=%d news=%d", fc, len(fFail.framesFor("session/fork")), len(fFail.framesFor("session/new")))
	}
	// Parent must be unlocked (forking==0) and reusable.
	fp2 := postJSON(t, fFail.g, "responses", obj{"previous_response_id": fp["id"], "input": "parent2"}, 200)
	if responseText(fp2) != "echo: parent2" {
		t.Fatalf("parent unusable after fork fallback: %v", fp2)
	}

	// 3) -32000 auth error on session/fork must surface 503 (not masked) and release parent.forking.
	fAuth := fixtureWithACP(t, defaults(), func(p *peer, fr frame) bool {
		if fr.Method == "session/fork" {
			_ = p.send(obj{"jsonrpc": "2.0", "id": fr.ID, "error": obj{"code": -32000, "message": "Authentication required"}})
			return true
		}
		return false
	})
	ap := postJSON(t, fAuth.g, "responses", obj{"input": "parent"}, 200)
	postJSON(t, fAuth.g, "responses", obj{"previous_response_id": ap["id"], "store": false, "input": "child"}, 503)
	if len(fAuth.framesFor("session/new")) != 1 {
		t.Fatalf("auth error on fork should not fall back to session/new")
	}

	// 4) In-flight fork pins parent against mutating continuation (429 session_busy).
	forkStarted := make(chan struct{}, 1)
	releaseFork := make(chan struct{})
	fPin := fixtureWithACP(t, defaults(), func(p *peer, fr frame) bool {
		if fr.Method == "session/fork" {
			select {
			case forkStarted <- struct{}{}:
			default:
			}
			<-releaseFork
		}
		return false
	})
	pp := postJSON(t, fPin.g, "responses", obj{"input": "pin parent"}, 200)
	done := make(chan obj, 1)
	go func() {
		done <- postJSON(t, fPin.g, "responses", obj{"previous_response_id": pp["id"], "store": false, "input": "pin child"}, 200)
	}()
	<-forkStarted
	postJSON(t, fPin.g, "responses", obj{"previous_response_id": pp["id"], "input": "blocked mutate"}, 429)
	close(releaseFork)
	if responseText(<-done) != "echo: pin child" {
		t.Fatal("forked child did not complete")
	}
	if responseText(postJSON(t, fPin.g, "responses", obj{"previous_response_id": pp["id"], "input": "unblocked"}, 200)) != "echo: unblocked" {
		t.Fatal("parent remained pinned after fork finished")
	}

	// 5) Prompt session-not-found on a forked child must return 502 (not 400 previous_response_unavailable).
	var lostChildID string
	fLostChild := fixtureWithACP(t, defaults(), func(p *peer, fr frame) bool {
		if fr.Method == "session/fork" {
			lostChildID = uid("lost_child_")
			p.reply(fr.ID, obj{"sessionId": lostChildID})
			return true
		}
		if fr.Method == "session/prompt" && str(fr.Params["sessionId"]) == lostChildID {
			_ = p.send(obj{"jsonrpc": "2.0", "id": fr.ID, "error": obj{"code": -32002, "message": "Session not found"}})
			return true
		}
		return false
	})
	lp := postJSON(t, fLostChild.g, "responses", obj{"input": "parent ok"}, 200)
	postJSON(t, fLostChild.g, "responses", obj{"previous_response_id": lp["id"], "store": false, "input": "child lost"}, 502)
	// Parent remains valid after child prompt failure.
	if responseText(postJSON(t, fLostChild.g, "responses", obj{"previous_response_id": lp["id"], "input": "still valid"}, 200)) != "echo: still valid" {
		t.Fatal("parent invalidated after forked child failure")
	}
}

func postJSONWithHeaders(t *testing.T, g *gateway, path string, b obj, headers http.Header, code int) obj {
	t.Helper()
	w := invoke(context.Background(), g, "POST", "/v1/"+path, enc(b), headers)
	if w.Code != code {
		t.Fatalf("%s: HTTP %d (want %d) %s", path, w.Code, code, w.Body.String())
	}
	var v obj
	if err := json.Unmarshal(w.Body.Bytes(), &v); err != nil {
		t.Fatal(err)
	}
	return v
}
