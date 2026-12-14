package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os/exec"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

type config struct {
	dashboard                                   bool
	mode, agent, credentialMode, credentialHome string
	loginCommand                                func() *exec.Cmd
	authKeepalive                               time.Duration
	nativeACP                                   *command
	cwd, bridgeURL, key, cors                   string
	maxSessions, maxTurns                       int
	idle, toolTimeout, turnTimeout, batch       time.Duration
	bodyLimit                                   int64
	models                                      map[string]string
	sensitiveWords                              []string
	systemPromptReplaces                        map[string]string
	sessionHeaders                              []string
	softBlockResidualTools, cacheStateless      bool
	metrics                                     bool
	usageFile                                   string
}

func defaults() config {
	return config{authKeepalive: 30 * time.Minute, dashboard: true, credentialMode: "managed", mode: "mock", agent: cleanAgentName, maxSessions: 64, maxTurns: 8, idle: 20 * time.Minute, toolTimeout: 5 * time.Minute, turnTimeout: 15 * time.Minute, batch: 40 * time.Millisecond, bodyLimit: 32 << 20, sensitiveWords: slices.Clone(defaultSensitiveWords), softBlockResidualTools: true}
}

// Exact unprefixed built-in tool names that agy v1.5.14 still injects even under
// gateway-clean (excludeDefaultComponents: true):
//   - manage_task: always injected by core.addFundamentalComponents.
//   - list_resources, read_resource: injected by tools.GetDiscoveredMcpTools whenever
//     at least one MCP tool is registered. Client tools are exposed under mcp_vbridge_*,
//     so naming these exact unprefixed built-in tools avoids conflating them with any
//     similarly named client tool.
const (
	softBlockNoToolsPrompt   = "The built-in tool with exact name `manage_task` is disabled and unavailable in this environment; never call `manage_task`."
	softBlockWithToolsPrompt = "The built-in tools with exact names `manage_task`, `list_resources`, and `read_resource` are disabled and unavailable in this environment; never call those exact tool names."
)

func effectiveSystemPrompt(clientSystem string, hasTools, softBlock bool) string {
	if !softBlock {
		return clientSystem
	}
	guard := softBlockNoToolsPrompt
	if hasTools {
		guard = softBlockWithToolsPrompt
	}
	if clientSystem == "" {
		return guard
	}
	return clientSystem + "\n\n" + guard
}

type gateway struct {
	auth                          *authManager
	usage                         counters
	telemetry                     telemetry
	wake                          chan struct{}
	paused                        bool
	runCancel                     context.CancelFunc
	runDone                       chan struct{}
	defaultModel                  string
	version, tier                 string
	observerMode, lastObservation string
	modelDetails                  map[string]modelInfo
	denied                        atomic.Uint64
	cfg                           config
	sensitiveRE                   *regexp.Regexp
	systemReplacer                *strings.Replacer
	ctx                           context.Context
	mu                            sync.Mutex
	worker                        *peer
	authError                     *failure
	hadLogin, retryingAuth        bool
	lastModelUse                  time.Time
	lastAuthCheck                 time.Time
	authCheckError                string
	catalog                       []string
	sessions                      map[string]*session // MCP capability token -> session
	keys                          map[string]map[*session]struct{}
	tips, ids                     map[string]*session
	dormant                       map[string]map[*dormantSession]struct{}
	dormantTotal                  int
	started                       time.Time
}
type dormantSession struct {
	id, key, model, system, toolsDigest string
	summary                             []msgSummary
	options                             []any
	turns                               int
	last, archivedAt                    time.Time
	closed                              <-chan error
}
type session struct {
	key, token, mcpID, id, tip, model, system, effort, toolsDigest string
	tools                                                          []tool
	options                                                        []any
	peer                                                           *peer
	busy                                                           bool // owned by one HTTP handler; released when a tool batch is published
	forking                                                        int  // active in-flight session/fork calls pinning this idle parent
	turns                                                          int
	last                                                           time.Time
	history                                                        []message
	summary                                                        []msgSummary
	turn                                                           *turn
}
type event struct {
	kind, text string
	call       *pending
	result     obj
	err        error
}
type pending struct {
	id, name, args string
	reply          chan []obj
}
type turn struct {
	timeoutCounted atomic.Bool
	ctx            context.Context
	cancel         context.CancelFunc
	abort          context.CancelCauseFunc
	events         chan event
	published      map[string]*pending
}

func newGateway(ctx context.Context, c config) *gateway {
	g := &gateway{wake: make(chan struct{}, 1), ctx: ctx, cfg: c, sensitiveRE: compileSensitiveWords(c.sensitiveWords), systemReplacer: compileSystemPromptReplaces(c.systemPromptReplaces), sessions: map[string]*session{}, keys: map[string]map[*session]struct{}{}, tips: map[string]*session{}, ids: map[string]*session{}, dormant: map[string]map[*dormantSession]struct{}{}, started: time.Now()}
	g.auth = newAuthManager(g)
	g.telemetry.history = usageHistory{Version: 1, Models: map[string]usageTotals{}}
	g.telemetry.cooldowns = map[string]cooldown{}
	return g
}
func (g *gateway) activeLocked() int {
	n := 0
	for _, s := range g.sessions {
		if s.busy || s.turn != nil {
			n++
		}
	}
	return n
}
func (g *gateway) forgetLocked(s *session) {
	delete(g.sessions, s.token)
	delete(g.keys[s.key], s)
	if len(g.keys[s.key]) == 0 {
		delete(g.keys, s.key)
	}
	delete(g.tips, s.tip)
	delete(g.ids, s.id)
}

func (g *gateway) removeLocked(s *session) <-chan error {
	if g.sessions[s.token] != s {
		return nil
	}
	g.forgetLocked(s)
	if s.turn != nil {
		s.turn.cancel()
	}
	if s.id != "" {
		id := s.id
		active := s.turn != nil
		done := make(chan error, 1)
		go func() {
			if active {
				s.peer.notify("session/cancel", obj{"sessionId": id})
			}
			done <- closeSession(s.peer, id)
			close(done)
		}()
		return done
	}
	return nil
}
func closeConfirmed(err error, id string) bool {
	if err == nil {
		return true
	}
	var rf *rpcFailure
	if errors.As(err, &rf) && rf.wire != nil && rf.wire.Code != nil {
		code := *rf.wire.Code
		if code == -32002 {
			return true
		}
		if code == -32602 && rf.wire.Message != nil {
			msg := *rf.wire.Message
			return msg == "Session not found" || msg == "Session not found: "+id
		}
	}
	return false
}
func isAuthRPCError(err error) bool {
	var rf *rpcFailure
	return errors.As(err, &rf) && rf.wire != nil && rf.wire.Code != nil && *rf.wire.Code == -32000
}
func canFallbackFromLoad(err error, id string) bool {
	var rf *rpcFailure
	if !errors.As(err, &rf) || rf.wire == nil || rf.wire.Code == nil {
		return false
	}
	msg := ""
	if rf.wire.Message != nil {
		msg = strings.ToLower(*rf.wire.Message)
	}
	switch *rf.wire.Code {
	case -32601, -32002:
		return true
	case -32602:
		return msg == "session not found" || msg == strings.ToLower("Session not found: "+id) || strings.Contains(msg, "not found")
	case -32603:
		return strings.Contains(msg, "not found")
	default:
		return false
	}
}
func (g *gateway) archiveLocked(s *session, closed <-chan error) {
	if s == nil || s.busy || s.turn != nil || s.id == "" || s.key == "" || len(s.summary) == 0 {
		return
	}
	if bucket := g.dormant[s.key]; bucket != nil {
		for existing := range bucket {
			if existing.id == s.id {
				delete(bucket, existing)
				g.dormantTotal--
			}
		}
	}
	limit := max(256, 4*g.cfg.maxSessions)
	if g.dormantTotal >= limit {
		var victim *dormantSession
		for _, bucket := range g.dormant {
			for x := range bucket {
				if victim == nil {
					victim = x
					continue
				}
				xShort, vShort := x.turns <= 1, victim.turns <= 1
				if (xShort && !vShort) || (xShort == vShort && x.last.Before(victim.last)) {
					victim = x
				}
			}
		}
		if victim != nil {
			g.forgetDormantLocked(victim)
		}
	}
	d := &dormantSession{
		id:          s.id,
		key:         s.key,
		model:       s.model,
		system:      s.system,
		toolsDigest: s.toolsDigest,
		summary:     slices.Clone(s.summary),
		options:     slices.Clone(s.options),
		turns:       s.turns,
		last:        s.last,
		archivedAt:  time.Now(),
		closed:      closed,
	}
	if g.dormant[d.key] == nil {
		g.dormant[d.key] = map[*dormantSession]struct{}{}
	}
	g.dormant[d.key][d] = struct{}{}
	g.dormantTotal++
}
func (g *gateway) forgetDormantLocked(d *dormantSession) {
	bucket := g.dormant[d.key]
	if _, ok := bucket[d]; !ok {
		return
	}
	delete(bucket, d)
	if len(bucket) == 0 {
		delete(g.dormant, d.key)
	}
	g.dormantTotal--
}
func (g *gateway) clearDormantLocked() {
	g.dormant = map[string]map[*dormantSession]struct{}{}
	g.dormantTotal = 0
}
func (g *gateway) matchDormantLocked(q request) *dormantSession {
	var best *dormantSession
	bestExact := false
	for d := range g.dormant[q.key] {
		if q.model != d.model || q.system != d.system || q.toolsDigest != d.toolsDigest {
			continue
		}
		if len(q.summary) <= len(d.summary) {
			continue
		}
		ok, ex := prefixSummaryMatch(q.summary, d.summary)
		if !ok {
			continue
		}
		if slices.ContainsFunc(q.history[len(d.summary):], func(m message) bool { return m.Role != "user" }) {
			continue
		}
		if best == nil || len(d.summary) > len(best.summary) ||
			(len(d.summary) == len(best.summary) && ((ex && !bestExact) || (ex == bestExact && d.last.After(best.last)))) {
			best = d
			bestExact = ex
		}
	}
	return best
}
func closeSession(p *peer, id string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_, err := p.call(ctx, "session/close", obj{"sessionId": id})
	return err
}
func (g *gateway) reap() {
	g.mu.Lock()
	defer g.mu.Unlock()
	for _, s := range g.sessions {
		if !s.busy && s.turn == nil && s.forking == 0 && time.Since(s.last) >= g.cfg.idle {
			closed := g.removeLocked(s)
			g.archiveLocked(s, closed)
		}
	}
	dormantTTL := max(6*g.cfg.idle, 2*time.Hour)
	for _, bucket := range g.dormant {
		for d := range bucket {
			if time.Since(d.archivedAt) >= dormantTTL {
				g.forgetDormantLocked(d)
			}
		}
	}
}
func (g *gateway) incoming(p *peer, f frame) {
	id := str(f.Params["sessionId"])
	g.mu.Lock()
	s := g.ids[id]
	if s != nil && s.peer != p {
		s = nil
	}
	if f.Method == "session/update" && s != nil && s.turn != nil {
		u := asObj(f.Params["update"])
		kind := str(u["sessionUpdate"])
		if kind == "config_option_update" {
			if options := arr(u["configOptions"]); options != nil {
				s.options = options
				g.updateThoughtLevelsLocked(s.model, options)
			}
		}
		if kind == "agent_thought_chunk" || kind == "agent_message_chunk" {
			e := event{kind: kind, text: str(asObj(u["content"])["text"])}
			select {
			case s.turn.events <- e:
			default:
				s.turn.abort(protocolFailure)
			}
		}
	}
	if len(f.ID) == 0 {
		g.mu.Unlock()
		return
	}
	if f.Method != "session/request_permission" {
		g.mu.Unlock()
		go p.reject(f.ID)
		return
	}
	// The ACP worker supplies the resolved tool name. Arguments and display titles are model controlled.
	tc := asObj(f.Params["toolCall"])
	allow := false
	if s != nil && s.turn != nil && str(tc["toolCallId"]) != "" && tc["kind"] == "other" {
		for _, t := range s.tools {
			if str(tc["name"]) == "mcp_vbridge_"+wireName(t.Name) {
				allow = true
				break
			}
		}
	}
	g.mu.Unlock()
	if !allow {
		g.denied.Add(1)
	}
	kind := "reject_once"
	if allow {
		kind = "allow_once"
	}
	out := obj{"outcome": "cancelled"}
	for _, raw := range arr(f.Params["options"]) {
		o := asObj(raw)
		if str(o["kind"]) == kind && str(o["optionId"]) != "" {
			out = obj{"outcome": "selected", "optionId": o["optionId"]}
			break
		}
	}
	go p.reply(f.ID, obj{"outcome": out})
}
func (g *gateway) setup(ctx context.Context, s *session, clientModel bool, l *lease) (loaded, forked bool, err error) {
	parentPinned := l.forkParent != nil
	unpinParent := func() {
		if !parentPinned {
			return
		}
		parentPinned = false
		g.mu.Lock()
		l.forkParent.forking--
		g.mu.Unlock()
	}
	defer unpinParent()
	servers := []obj{}
	if len(s.tools) > 0 {
		servers = append(servers, obj{"type": "http", "name": "vbridge", "url": g.cfg.bridgeURL + "/mcp/" + s.token, "headers": []any{}})
	}
	meta := obj{"disableBuiltInTools": true}
	transformedSys, err := transformSystemPrompt(s.system, g.systemReplacer, g.sensitiveRE, int(g.cfg.bodyLimit))
	if err != nil {
		return false, false, problem(413, "system_prompt_too_large", "The transformed system prompt exceeds the gateway size limit.")
	}
	if sys := effectiveSystemPrompt(transformedSys, len(s.tools) > 0, g.cfg.softBlockResidualTools); sys != "" {
		meta["antigravity"] = obj{"systemPrompt": obj{"append": sys}}
	}
	// A disconnected HTTP client cannot cancel session/new by ID yet. Keep its
	// capacity reserved until ACP returns the ID so the new worker can be closed.
	setupCtx, cancel := context.WithTimeout(g.ctx, min(45*time.Second, g.cfg.turnTimeout))
	defer cancel()
	var v obj
	var id string
	if l.forkParent != nil && s.peer.canFork {
		v, err = s.peer.call(setupCtx, "session/fork", obj{"sessionId": l.forkParent.id, "cwd": g.cfg.cwd, "mcpServers": servers, "_meta": meta})
		unpinParent()
		if err == nil {
			id = str(v["sessionId"])
			if id == "" || id == l.forkParent.id {
				return false, false, protocolFailure
			}
			forked = true
		} else if setupCtx.Err() != nil || ctx.Err() != nil || !canFallbackFromLoad(err, l.forkParent.id) {
			if setupCtx.Err() == context.DeadlineExceeded {
				s.peer.stop()
			}
			return false, false, err
		}
	} else if l.loadID != "" && (s.peer.canResume || s.peer.canLoad) {
		canLoadID := true
		if l.loadClosed != nil {
			select {
			case closeErr := <-l.loadClosed:
				if isAuthRPCError(closeErr) {
					return false, false, closeErr
				}
				canLoadID = closeConfirmed(closeErr, l.loadID)
			case <-setupCtx.Done():
				return false, false, setupCtx.Err()
			}
		}
		if canLoadID {
			method := "session/load"
			if s.peer.canResume {
				method = "session/resume"
			}
			v, err = s.peer.call(setupCtx, method, obj{"sessionId": l.loadID, "cwd": g.cfg.cwd, "mcpServers": servers, "_meta": meta})
			if err == nil {
				loaded = true
				id = l.loadID
			} else if setupCtx.Err() != nil || ctx.Err() != nil || !canFallbackFromLoad(err, l.loadID) {
				if setupCtx.Err() == context.DeadlineExceeded {
					s.peer.stop()
				}
				return false, false, err
			}
		}
	}
	if !loaded && !forked {
		v, err = s.peer.call(setupCtx, "session/new", obj{"cwd": g.cfg.cwd, "mcpServers": servers, "_meta": meta})
		if err != nil {
			if setupCtx.Err() == context.DeadlineExceeded {
				s.peer.stop()
			}
			return false, false, err
		}
		id = str(v["sessionId"])
		if id == "" {
			return false, false, protocolFailure
		}
	}
	g.mu.Lock()
	if existing := g.ids[id]; existing != nil && existing != s {
		g.mu.Unlock()
		return false, false, protocolFailure
	}
	if g.sessions[s.token] != s {
		g.mu.Unlock()
		go closeSession(s.peer, id)
		return false, false, workerLost
	}
	if err := ctx.Err(); err != nil {
		g.mu.Unlock()
		go closeSession(s.peer, id)
		return false, false, err
	}
	s.id = id
	g.ids[id] = s
	if options := arr(v["configOptions"]); options != nil {
		s.options = options
	} else if (loaded || forked) && len(l.loadOptions) > 0 {
		s.options = l.loadOptions
	}
	models := asObj(v["models"])
	currentModel := str(models["currentModelId"])
	g.updateThoughtLevelsLocked(currentModel, s.options)
	g.mu.Unlock()
	needSetModel := s.model != "" && currentModel != s.model && (!(loaded || forked) || currentModel != "")
	if needSetModel {
		var available []string
		for _, x := range arr(models["availableModels"]) {
			available = append(available, str(asObj(x)["modelId"]))
		}
		if len(available) > 0 && !slices.Contains(available, s.model) {
			if !clientModel {
				return false, false, protocolFailure
			}
			return false, false, modelUnavailable
		}
		result, e := s.peer.call(ctx, "session/set_model", obj{"sessionId": id, "modelId": s.model})
		if e != nil {
			return false, false, e
		}
		if options := arr(result["configOptions"]); options != nil {
			g.mu.Lock()
			s.options = options
			if g.worker == s.peer {
				g.updateThoughtLevelsLocked(s.model, options)
			}
			g.mu.Unlock()
		}
	}
	return loaded, forked, nil
}
func optionValue(raw []any, want string) string {
	for _, x := range raw {
		o := asObj(x)
		v := str(o["value"])
		if v != "" && (strings.EqualFold(v, want) || strings.EqualFold(str(o["name"]), want)) {
			return v
		}
		if sub := optionValue(arr(o["options"]), want); sub != "" {
			return sub
		}
	}
	return ""
}
func (g *gateway) setEffort(ctx context.Context, s *session, q request) error {
	effort := q.effort
	if effort == "" || s.effort == effort {
		return nil
	}
	g.mu.Lock()
	options := s.options
	g.mu.Unlock()
	for _, raw := range options {
		o := asObj(raw)
		id := str(o["id"])
		if id != "thought_level" && str(o["category"]) != "thought_level" {
			continue
		}
		val := optionValue(arr(o["options"]), effort)
		if val == "" {
			break
		}
		_, err := s.peer.call(ctx, "session/set_config_option", obj{"sessionId": s.id, "configId": id, "value": val})
		if err == nil {
			s.effort = effort
		}
		return err
	}
	return q.effortError()
}
func toolSuffix(history []message) ([]message, []message) {
	i := len(history)
	for i > 0 && history[i-1].Role == "tool" {
		i--
	}
	return history[:i], history[i:]
}

type lease struct {
	s                               *session
	t                               *turn
	metricModel                     string
	fresh, resume, reloaded, forked bool
	rebuild                         rebuildReason
	loadID                          string
	loadClosed                      <-chan error
	loadOptions                     []any
	loadTurns                       int
	forkParent                      *session
	input, delta                    []message
}

func transcriptKey(q request) string {
	scope := "chat/"
	if q.responses {
		scope = "responses/"
		if q.cache {
			scope = "stateless/"
		}
	}
	if q.key != "" {
		return scope + "explicit/" + q.key
	}
	if q.leadDigest != "" {
		return scope + digest([]any{q.user, q.model, q.system, q.toolsDigest, q.leadDigest})
	}
	return ""
}

func matchesConfig(q request, s *session) bool {
	return q.model == s.model && q.system == s.system && q.toolsDigest == s.toolsDigest
}

func (g *gateway) matchTranscript(q request) *session {
	before, outputs := toolSuffix(q.history)
	beforeSummary := q.summary[:len(before)]
	var best *session
	bestExact := false
	for s := range g.keys[q.key] {
		if !matchesConfig(q, s) {
			continue
		}
		if s.busy || s.forking > 0 {
			if s.busy {
				if ok, ex := prefixSummaryMatch(q.summary, s.summary); ok && ex && len(q.summary) == len(s.summary) {
					return s
				}
			}
			continue
		}
		var ok, ex bool
		if s.turn != nil {
			if len(outputs) == 0 || len(s.turn.published) == 0 || len(beforeSummary) != len(s.summary) ||
				(q.effort != "" && q.effort != s.effort) {
				continue
			}
			ok, ex = prefixSummaryMatch(beforeSummary, s.summary)
			if !ok {
				continue
			}
		} else {
			if len(q.summary) <= len(s.summary) {
				continue
			}
			ok, ex = prefixSummaryMatch(q.summary, s.summary)
			if !ok {
				continue
			}
			if slices.ContainsFunc(q.history[len(s.summary):], func(m message) bool { return m.Role != "user" }) {
				continue
			}
		}
		if best == nil || len(s.summary) > len(best.summary) ||
			(len(s.summary) == len(best.summary) && ((ex && !bestExact) || (ex == bestExact && s.last.After(best.last)))) {
			best = s
			bestExact = ex
		}
	}
	return best
}

func (g *gateway) acquire(q *request) (lease, error) {
	q.ensurePrepared()
	g.mu.Lock()
	defer g.mu.Unlock()
	var l lease
	if g.worker == nil || g.authError != nil {
		return l, g.unavailableLocked()
	}
	if mapped, ok := g.cfg.models[q.model]; ok {
		q.model = mapped
	}
	var parent, forkParent, s *session
	var forkDelta []message
	var dormant *dormantSession
	var rebuild rebuildReason
	byID := q.responses && q.previous != ""
	q.cache = q.responses && !q.store && g.cfg.cacheStateless && !byID
	if byID {
		s = g.tips[q.previous]
		if s == nil {
			return l, previousUnavailable
		}
		if q.model == "" {
			q.model = s.model
		}
		if !q.hasTools {
			q.tools = s.tools
			q.toolsDigest = s.toolsDigest
		}
	}
	if q.model == "" && len(g.catalog) > 0 {
		q.model = g.defaultModel
		if q.model == "" {
			q.model = g.catalog[0]
		}
	}
	metricModel := ""
	if slices.Contains(g.catalog, q.model) {
		metricModel = q.model
	}
	if !byID && (!q.responses || q.store || q.cache) {
		q.key = transcriptKey(*q)
		s = g.matchTranscript(*q)
		if s == nil {
			if g.worker.canResume || g.worker.canLoad {
				dormant = g.matchDormantLocked(*q)
			}
			if dormant != nil {
				rebuild = rebuildNoSession
			} else if len(q.history) == 1 && q.history[0].Role == "user" {
				rebuild = rebuildNew
			} else if len(g.keys[q.key]) == 0 {
				rebuild = rebuildNoSession
			} else {
				rebuild = rebuildConfigChanged
				for cand := range g.keys[q.key] {
					if matchesConfig(*q, cand) {
						rebuild = rebuildPrefixMismatch
						break
					}
				}
			}
		}
	} else {
		q.key = ""
		if !byID {
			if len(q.history) == 1 && q.history[0].Role == "user" {
				rebuild = rebuildNew
			} else {
				rebuild = rebuildStateless
			}
		}
	}
	if s != nil && (s.busy || (s.forking > 0 && !(byID && !q.store))) {
		return l, problem(429, "session_busy", "Wait for the current turn to finish.")
	}
	if byID {
		// Validate against the committed parent before resuming or rebuilding.
		full := slices.Concat(s.history, q.history)
		if err := validateReplay(full); err != nil {
			return l, err
		}
		if !q.store {
			// A non-stored child has its own ACP turn. The stored tip remains
			// available for a later continuation under the normal TTL/LRU policy.
			parent = s
			if g.worker.canFork && !parent.busy && parent.turn == nil && parent.id != "" && parent.peer == g.worker &&
				matchesConfig(*q, parent) && !slices.ContainsFunc(q.history, func(m message) bool { return m.Role != "user" }) {
				forkParent = parent
				forkDelta = q.history
			}
			q.history = full
			q.summary = slices.Concat(s.summary, q.summary)
			q.key = ""
			s = nil
			rebuild = rebuildStateless
		} else {
			q.key = s.key
		}
	}
	before, outputs := toolSuffix(q.history)
	compatible := s != nil && matchesConfig(*q, s)
	fullResume := !byID && s != nil && s.turn != nil
	if len(outputs) > 0 && (fullResume || (byID && s != nil && len(before) == 0)) {
		if s == nil || s.turn == nil || len(s.turn.published) == 0 {
			return l, toolHistory("no pending tool calls")
		}
		if byID && q.system == "" {
			q.system = s.system
			compatible = q.model == s.model && q.toolsDigest == s.toolsDigest
		}
		if !compatible || (q.effort != "" && q.effort != s.effort) {
			return l, toolHistory("tool results do not match the pending turn")
		}
		seen := map[string]bool{}
		for _, m := range outputs {
			if seen[m.ID] || s.turn.published[m.ID] == nil {
				return l, toolHistory("duplicate or unknown tool call ID")
			}
			seen[m.ID] = true
		}
		if len(seen) != len(s.turn.published) {
			return l, toolHistory("missing tool call results")
		}
		select {
		case <-s.turn.ctx.Done():
			g.removeLocked(s)
			if byID {
				return l, previousUnavailable
			}
			// A complete transcript can rebuild after a pending tool times out.
			s = nil
			rebuild = rebuildNoSession
		default:
			s.busy = true
			s.history = append(s.history, outputs...)
			s.summary = append(s.summary, q.summary[len(before):]...)
			for _, m := range outputs {
				s.turn.published[m.ID].reply <- m.Blocks
			}
			s.turn.published = nil
			g.lastModelUse = time.Now()
			return lease{s: s, t: s.turn, resume: true, metricModel: metricModel}, nil
		}
	}
	if !q.responses {
		if len(outputs) == 0 && q.history[len(q.history)-1].Role != "user" {
			return l, invalid("last message must be a user message or tool output")
		}
	}
	if s == nil && !q.responses && strings.HasPrefix(q.key, "chat/explicit/") && len(g.keys[q.key]) == 1 {
		// Starting over on an explicitly named chat can abandon its sole
		// published tool turn. Other transcript branches remain reusable.
		for held := range g.keys[q.key] {
			if !held.busy && held.turn != nil {
				g.removeLocked(held)
			}
		}
	}
	input := q.history
	if s != nil {
		if byID {
			q.history = append(slices.Clone(s.history), q.history...)
			q.summary = append(slices.Clone(s.summary), q.summary...)
		}
		ok, _ := prefixSummaryMatch(q.summary, s.summary)
		if compatible && s.turn == nil && ok && len(q.summary) > len(s.summary) {
			input = q.history[len(s.summary):]
			for _, m := range input {
				if m.Role != "user" {
					compatible = false
					break
				}
			}
		} else {
			compatible = false
		}
		if !compatible {
			if s.turn == nil && g.activeLocked() >= g.cfg.maxTurns {
				return l, capacityExceeded
			}
			if !matchesConfig(*q, s) {
				rebuild = rebuildConfigChanged
			} else {
				rebuild = rebuildPrefixMismatch
			}
			input = q.history
			g.removeLocked(s)
			s = nil
		}
	}
	if g.activeLocked() >= g.cfg.maxTurns {
		return l, capacityExceeded
	}
	if s == nil {
		if len(g.sessions) >= g.cfg.maxSessions {
			var victim *session
			for _, x := range g.sessions {
				if x == parent || x.busy || x.turn != nil || x.forking > 0 {
					continue
				}
				if victim == nil {
					victim = x
					continue
				}
				// Prefer evicting single-turn sessions before multi-turn cached conversations.
				xShort, vShort := x.turns <= 1, victim.turns <= 1
				if (xShort && !vShort) || (xShort == vShort && x.last.Before(victim.last)) {
					victim = x
				}
			}
			if victim == nil {
				return l, capacityExceeded
			}
			// Claim the woken dormant entry before archiving the victim so a full
			// dormant pool performs a clean 1-for-1 swap instead of evicting an extra entry.
			if dormant != nil {
				g.forgetDormantLocked(dormant)
			}
			closed := g.removeLocked(victim)
			g.archiveLocked(victim, closed)
		}
		s = &session{key: q.key, token: uid(""), mcpID: uid(""), peer: g.worker, model: q.model, system: q.system, toolsDigest: q.toolsDigest, tools: q.tools}
		g.sessions[s.token] = s
		if s.key != "" {
			if g.keys[s.key] == nil {
				g.keys[s.key] = map[*session]struct{}{}
			}
			g.keys[s.key][s] = struct{}{}
		}
		l.fresh = true
		if forkParent != nil {
			forkParent.forking++
			l.forkParent = forkParent
			l.loadOptions = slices.Clone(forkParent.options)
			l.delta = forkDelta
		} else if dormant != nil {
			g.forgetDormantLocked(dormant)
			l.loadID = dormant.id
			l.loadClosed = dormant.closed
			l.loadOptions = dormant.options
			l.loadTurns = dormant.turns
			l.delta = q.history[len(dormant.summary):]
		}
		if rebuild == rebuildNone {
			rebuild = rebuildNew
		}
		l.rebuild = rebuild
	}
	s.busy = true
	s.history = slices.Clone(q.history)
	s.summary = slices.Clone(q.summary)
	deadline, stop := context.WithTimeout(g.ctx, g.cfg.turnTimeout)
	ctx, abort := context.WithCancelCause(deadline)
	s.turn = &turn{ctx: ctx, abort: abort, cancel: func() { abort(context.Canceled); stop() }, events: make(chan event, 256)}
	l.s = s
	l.t = s.turn
	l.input = input
	l.metricModel = metricModel
	g.lastModelUse = time.Now()
	return l, nil
}
func (g *gateway) dropTurn(s *session, t *turn, reason error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.sessions[s.token] == s && s.turn == t {
		select {
		case <-s.peer.done:
			// The pending prompt RPC will deliver the terminal worker error.
			return
		default:
		}
		if reason == toolWaitTimeout {
			g.telemetry.mu.Lock()
			g.telemetry.toolTimeout++
			g.telemetry.mu.Unlock()
		}
		if t.ctx.Err() == context.DeadlineExceeded && !t.timeoutCounted.Swap(true) {
			g.telemetry.mu.Lock()
			g.telemetry.turnTimeout++
			g.telemetry.mu.Unlock()
		}
		t.abort(reason)
		g.removeLocked(s)
	}
}

func (g *gateway) drop(s *session) { g.mu.Lock(); defer g.mu.Unlock(); g.removeLocked(s) }
func (g *gateway) begin(ctx context.Context, l *lease, q request) error {
	if l.resume {
		return nil
	}
	if l.fresh {
		loaded, forked, err := g.setup(ctx, l.s, q.clientModel, l)
		if err != nil {
			return err
		}
		if loaded {
			g.mu.Lock()
			l.s.turns = l.loadTurns
			g.mu.Unlock()
			l.reloaded = true
			l.fresh = false
		} else if forked {
			l.forked = true
			l.fresh = false
		}
	}
	if err := g.setEffort(ctx, l.s, q); err != nil {
		return err
	}
	go func() {
		var blocks []obj
		if l.reloaded || l.forked {
			blocks = promptBlocks(l.delta)
		} else if l.fresh {
			blocks = replayBlocks(l.input)
		} else {
			blocks = promptBlocks(l.input)
		}
		v, err := l.s.peer.call(l.t.ctx, "session/prompt", obj{"sessionId": l.s.id, "prompt": blocks})
		if err == nil {
			switch str(v["stopReason"]) {
			case "cancelled":
				err = turnCancelled
			case "end_turn", "max_tokens", "max_turn_requests", "refusal":
				if l.s.peer.observeStatus {
					err = observedError(v)
					if source := str(v["gateway_observed_source"]); source == "frida" || source == "trajectory_store" {
						g.mu.Lock()
						if g.worker == l.s.peer {
							g.lastObservation = source
						}
						g.mu.Unlock()
					}
				}
			default:
				err = protocolFailure
			}
		}
		select {
		case l.t.events <- event{kind: "end", result: v, err: err}:
		case <-l.t.ctx.Done():
		}
	}()
	return nil
}
func (g *gateway) finish(l lease, q request, id string, output []message, calls []*pending) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	s := l.s
	if g.sessions[s.token] != s {
		return workerLost
	}
	if err := l.t.ctx.Err(); err != nil {
		return err
	}
	if q.responses && !q.store && !q.cache {
		if len(calls) == 0 {
			l.t.cancel()
			s.turn = nil
		}
		g.removeLocked(s)
		return nil
	}
	s.history = append(s.history, output...)
	s.summary = append(s.summary, summarizeMessages(output)...)
	if q.responses && q.store {
		delete(g.tips, s.tip)
		s.tip = id
		g.tips[id] = s
	}
	if len(calls) == 0 {
		l.t.cancel()
		s.turn = nil
		s.turns++
	} else {
		s.turn.published = map[string]*pending{}
		for _, c := range calls {
			s.turn.published[c.id] = c
		}
	}
	s.busy = false
	s.last = time.Now()
	return nil
}
func (g *gateway) modelsList() []string {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.modelsLocked()
}
func (g *gateway) modelsLocked() []string {
	a := append([]string{}, g.catalog...)
	for alias, target := range g.cfg.models {
		if slices.Contains(g.catalog, target) && !slices.Contains(a, alias) {
			a = append(a, alias)
		}
	}
	slices.Sort(a)
	return a
}
func writeJSON(w http.ResponseWriter, status int, v any) error {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	return json.NewEncoder(w).Encode(v)
}
