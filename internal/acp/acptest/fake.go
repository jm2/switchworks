// SPDX-License-Identifier: GPL-3.0-or-later

// Package acptest provides a scripted ACP agent for deterministic tests of
// the ACP adapter. Message shapes follow the ACP v1 schema and traffic
// recorded from goose 1.54.0 (string permission request ids, goose _meta,
// usage on the prompt response).
//
// Tests run it by re-executing the test binary:
//
//	func TestMain(m *testing.M) {
//	    if acptest.MaybeRun() { return }
//	    os.Exit(m.Run())
//	}
//
// and pointing the adapter at os.Args[0] with acptest.Env(stateDir).
//
// Turn behavior is driven by the prompt text:
//   - "APPROVE": a shell tool call that asks permission first; reports the
//     outcome ("approved <optionId>", "declined") or stops cancelled
//   - "EDIT":    an edit tool call with a diff
//   - "MCP":     a goose-style MCP tool call (swk__fleet_list)
//   - "THINK":   a thought chunk, then the reply
//   - "PLAN":    a plan update, then the reply
//   - "SLOW":    waits for session/cancel, then stops "cancelled"
//   - "STUCK":   ignores session/cancel
//   - "CRASH":   exits mid-turn
//   - "REFUSE":  stops with "refusal"
//   - "FAIL":    answers session/prompt with an error
//   - "GOOSEERR": streams an error, then fails with goose's turn_failed data
//   - "LATEPERM": ends the turn, then asks permission with no turn running;
//     the answer is kept in the session's LatePerm
//   - with image blocks: replies "echo: <prompt>" plus each image's type,
//     size and SHA-256, or the vision probe's code (codextest.SeeImages)
//   - otherwise: replies "echo: <prompt>" in three chunks
//
// Every session's prompts, mode, config and MCP servers are kept in
// <stateDir>/<sessionId>.json, so session/load works across fake restarts
// and tests can inspect what the adapter sent.
package acptest

import (
	"bufio"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jm2/switchworks/internal/attach"
	"github.com/jm2/switchworks/internal/codex/codextest"
)

const (
	envFlag  = "SWK_FAKE_ACP"
	envState = "SWK_FAKE_ACP_STATE"
	// EnvNoLoad makes the fake advertise neither session/load nor resume.
	EnvNoLoad = "SWK_FAKE_ACP_NOLOAD"
	// EnvResumeOnly makes the fake offer session/resume instead of load.
	EnvResumeOnly = "SWK_FAKE_ACP_RESUMEONLY"
	// EnvSlowNew delays session/new by this many milliseconds.
	EnvSlowNew = "SWK_FAKE_ACP_SLOWNEW"
	// EnvPidFile makes the fake append its pid to this file at start.
	EnvPidFile = "SWK_FAKE_ACP_PIDFILE"
	// EnvNoImages makes the fake advertise promptCapabilities.image false
	// (and reject image blocks).
	EnvNoImages = "SWK_FAKE_ACP_NOIMAGES"
	// EnvGooseUsage makes the fake act like goose 1.55 for a client that
	// opts in to goose's custom notifications: each turn adds 1000 input
	// and 50 output tokens to the session's accumulated usage, sent in a
	// _goose/unstable/session/update usage_update after session/new,
	// session/load and each turn ("FAIL" counts as a model request made
	// before the error, and sends it before failing).
	EnvGooseUsage = "SWK_FAKE_ACP_GOOSEUSAGE"
	// EnvBothLoadResume makes the fake advertise both loadSession: true and
	// sessionCapabilities.resume: {}.
	EnvBothLoadResume = "SWK_FAKE_ACP_BOTH_LOAD_RESUME"
	// EnvAgy makes the fake emulate agy 1.6.4 (`Antigravity ACP Server`):
	// both load and resume, default/accept-edits/auto/plan modes (starting
	// in auto), thought_level config option, allow_once/reject_once-only
	// permission prompts, per-turn PromptResponse usage, and _meta.antigravity
	// autoReview/turnUsage metadata.
	EnvAgy = "SWK_FAKE_ACP_AGY"
	// EnvAgyNoAuto omits the "auto" mode in EnvAgy mode (emulating an
	// account/host where Auto is unavailable).
	EnvAgyNoAuto = "SWK_FAKE_ACP_AGY_NOAUTO"
	// EnvAgyRejectAuto advertises "auto" in EnvAgy mode but rejects setting
	// it at runtime (emulating an account-tier rejection).
	EnvAgyRejectAuto = "SWK_FAKE_ACP_AGY_REJECTAUTO"
	// EnvAgyAuthErr makes session/new fail with "Authentication required"
	// in EnvAgy mode.
	EnvAgyAuthErr = "SWK_FAKE_ACP_AGY_AUTHERR"
	// EnvSteer enables agy-style concurrent session/prompt steering even
	// outside EnvAgy mode.
	EnvSteer = "SWK_FAKE_ACP_STEER"
)

// Env returns environment overrides that make a re-executed test binary act
// as the fake agent with state under stateDir.
func Env(stateDir string) map[string]string {
	return map[string]string{envFlag: "1", envState: stateDir}
}

// MaybeRun runs the fake agent if this process was started as one.
func MaybeRun() bool {
	if os.Getenv(envFlag) != "1" {
		return false
	}
	Run(os.Stdin, os.Stdout, os.Getenv(envState))
	os.Exit(0)
	return true
}

// Session is the persisted state of one fake session.
type Session struct {
	ID          string            `json:"id"`
	Cwd         string            `json:"cwd"`
	Mode        string            `json:"mode"`
	Config      map[string]string `json:"config"`
	McpServers  json.RawMessage   `json:"mcp_servers"`
	SessionMeta json.RawMessage   `json:"session_meta,omitempty"`
	History     [][2]string       `json:"history"` // prompt, reply
	Loads       int               `json:"loads"`
	Resumes     int               `json:"resumes,omitempty"`
	Closed      bool              `json:"closed"`
	Images      []ImageRec        `json:"images,omitempty"` // image blocks received
	AccIn       int64             `json:"acc_in,omitempty"` // accumulated usage (EnvGooseUsage)
	AccOut      int64             `json:"acc_out,omitempty"`
	// LatePerm is the answer to LATEPERM's request: "cancelled",
	// "selected <optionId>", or "unanswered" after 5 seconds.
	LatePerm string `json:"late_perm,omitempty"`
}

// ImageRec records an image block the fake received.
type ImageRec struct {
	MIME   string `json:"mime"`
	Size   int    `json:"size"`
	SHA256 string `json:"sha256"`
}

// ReadSession loads a session's state for test assertions.
func ReadSession(stateDir, id string) (*Session, error) {
	b, err := os.ReadFile(filepath.Join(stateDir, id+".json"))
	if err != nil {
		return nil, err
	}
	var s Session
	return &s, json.Unmarshal(b, &s)
}

type steerMsg struct {
	id     json.RawMessage
	text   string
	images [][]byte
}

type activeTurn struct {
	cancel      chan struct{}
	steers      chan steerMsg
	waitingPerm bool
	cancelled   bool
}

type agent struct {
	out      io.Writer
	wmu      sync.Mutex
	stateDir string

	mu       sync.Mutex
	sessions map[string]*Session
	active   map[string]*activeTurn          // active turn per session
	waiting  map[string]chan json.RawMessage // permission requests by id
	nextReq  int
	usage    int64
	goose    bool // the client opted in to goose's custom notifications
}

func (a *agent) send(v any) {
	b, _ := json.Marshal(v)
	a.wmu.Lock()
	defer a.wmu.Unlock()
	fmt.Fprintf(a.out, "%s\n", b)
}

func (a *agent) reply(id json.RawMessage, result any) {
	a.send(map[string]any{"jsonrpc": "2.0", "id": id, "result": result})
}

func (a *agent) fail(id json.RawMessage, code int, msg string) {
	a.send(map[string]any{"jsonrpc": "2.0", "id": id, "error": map[string]any{"code": code, "message": msg}})
}

func (a *agent) update(sid string, u map[string]any) {
	a.send(map[string]any{"jsonrpc": "2.0", "method": "session/update", "params": map[string]any{"sessionId": sid, "update": u}})
	time.Sleep(5 * time.Millisecond)
}

// gooseUsage sends s's accumulated usage the way goose does, if the client
// asked for it.
func (a *agent) gooseUsage(s *Session) {
	if !a.goose {
		return
	}
	a.send(map[string]any{"jsonrpc": "2.0", "method": "_goose/unstable/session/update", "params": map[string]any{
		"sessionId": s.ID, "update": map[string]any{"sessionUpdate": "usage_update", "used": 10, "contextLimit": 128000,
			"accumulatedInputTokens": s.AccIn, "accumulatedOutputTokens": s.AccOut}}})
}

func (a *agent) save(s *Session) {
	b, _ := json.MarshalIndent(s, "", "  ")
	_ = os.WriteFile(filepath.Join(a.stateDir, s.ID+".json"), b, 0o600)
}

func (a *agent) load(id string) *Session {
	if s := a.sessions[id]; s != nil {
		return s
	}
	s, err := ReadSession(a.stateDir, id)
	if err != nil {
		return nil
	}
	a.sessions[id] = s
	return s
}

// Run serves the fake agent on in/out.
func Run(in io.Reader, out io.Writer, stateDir string) {
	if stateDir == "" {
		stateDir = os.TempDir()
	}
	_ = os.MkdirAll(stateDir, 0o700)
	if pf := os.Getenv(EnvPidFile); pf != "" {
		if f, err := os.OpenFile(pf, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600); err == nil {
			fmt.Fprintf(f, "%d\n", os.Getpid())
			f.Close()
		}
	}
	a := &agent{out: out, stateDir: stateDir, sessions: map[string]*Session{},
		active: map[string]*activeTurn{}, waiting: map[string]chan json.RawMessage{}}
	br := bufio.NewReaderSize(in, 1<<20)
	for {
		line, err := br.ReadBytes('\n')
		if len(strings.TrimSpace(string(line))) > 0 {
			a.handle(line)
		}
		if err != nil {
			return
		}
	}
}

func isAgy() bool         { return os.Getenv(EnvAgy) == "1" }
func supportsSteer() bool { return isAgy() || os.Getenv(EnvSteer) == "1" }

func agyModes() []string {
	if os.Getenv(EnvAgyNoAuto) == "1" {
		return []string{"default", "accept-edits", "plan"}
	}
	return []string{"default", "accept-edits", "auto", "plan"}
}

func configOptions(s *Session) []any {
	sel := func(id string, values ...string) map[string]any {
		opts := make([]any, 0, len(values))
		for _, v := range values {
			opts = append(opts, map[string]any{"value": v, "name": v})
		}
		return map[string]any{"id": id, "name": id, "type": "select", "currentValue": s.Config[id], "options": opts}
	}
	if isAgy() {
		return []any{
			sel("mode", agyModes()...),
			sel("model", "gemini-3-pro", "gemini-3-flash"),
			sel("thought_level", "None", "Low", "Medium", "High", "Extra", "Max"),
		}
	}
	return []any{
		sel("provider", "goose", "anthropic", "deepseek"),
		sel("mode", "auto", "approve", "smart_approve", "chat"),
		sel("model", "mock-small", "mock-large"),
	}
}

func setup(s *Session) map[string]any {
	if isAgy() {
		ms := agyModes()
		avail := make([]any, 0, len(ms))
		for _, m := range ms {
			avail = append(avail, map[string]any{"id": m, "name": m})
		}
		return map[string]any{
			"modes":         map[string]any{"currentModeId": s.Config["mode"], "availableModes": avail},
			"configOptions": configOptions(s),
		}
	}
	return map[string]any{
		"modes": map[string]any{"currentModeId": s.Config["mode"], "availableModes": []any{
			map[string]any{"id": "auto", "name": "auto"}, map[string]any{"id": "approve", "name": "approve"},
			map[string]any{"id": "smart_approve", "name": "smart_approve"}, map[string]any{"id": "chat", "name": "chat"},
		}},
		"configOptions": configOptions(s),
	}
}

func (a *agent) handle(line []byte) {
	var m struct {
		ID     json.RawMessage `json:"id"`
		Method string          `json:"method"`
		Params json.RawMessage `json:"params"`
		Result json.RawMessage `json:"result"`
	}
	if json.Unmarshal(line, &m) != nil {
		return
	}
	if m.Method == "" { // a response to our permission request
		var id string
		_ = json.Unmarshal(m.ID, &id)
		a.mu.Lock()
		ch := a.waiting[id]
		delete(a.waiting, id)
		a.mu.Unlock()
		if ch != nil {
			ch <- m.Result
		}
		return
	}
	var p struct {
		ClientCapabilities struct {
			Meta struct {
				Goose struct {
					CustomNotifications bool `json:"customNotifications"`
				} `json:"goose"`
			} `json:"_meta"`
		} `json:"clientCapabilities"`
		SessionID  string          `json:"sessionId"`
		Cwd        string          `json:"cwd"`
		McpServers json.RawMessage `json:"mcpServers"`
		Meta       json.RawMessage `json:"_meta"`
		ModeID     string          `json:"modeId"`
		ConfigID   string          `json:"configId"`
		Value      string          `json:"value"`
		Prompt     []struct {
			Type     string `json:"type"`
			Text     string `json:"text"`
			Data     string `json:"data"`
			MimeType string `json:"mimeType"`
		} `json:"prompt"`
	}
	_ = json.Unmarshal(m.Params, &p)
	a.mu.Lock()
	defer a.mu.Unlock()
	switch m.Method {
	case "initialize":
		caps := map[string]any{"loadSession": true, "sessionCapabilities": map[string]any{"close": map[string]any{}},
			"mcpCapabilities": map[string]any{"http": false, "sse": false}}
		info := map[string]any{"name": "fake-acp", "version": "0.1"}
		if os.Getenv(EnvBothLoadResume) == "1" {
			caps["sessionCapabilities"] = map[string]any{"close": map[string]any{}, "resume": map[string]any{}}
		}
		if isAgy() {
			caps = map[string]any{
				"loadSession": true,
				"sessionCapabilities": map[string]any{
					"resume": map[string]any{}, "close": map[string]any{}, "load": map[string]any{},
					"list": map[string]any{}, "additionalDirectories": map[string]any{}, "fork": map[string]any{},
				},
				"mcpCapabilities": map[string]any{"http": true},
				"_meta": map[string]any{"antigravity": map[string]any{
					"tier": true, "systemPrompt": map[string]any{"append": true},
					"autoReview": true, "turnUsage": true,
				}},
			}
			info = map[string]any{"name": "Antigravity ACP Server", "version": "1.6.4"}
		}
		if os.Getenv(EnvNoLoad) == "1" {
			caps = map[string]any{"loadSession": false}
		}
		if os.Getenv(EnvResumeOnly) == "1" {
			caps = map[string]any{"loadSession": false, "sessionCapabilities": map[string]any{"resume": map[string]any{}}}
		}
		// Like goose 1.54 and agy 1.6.4: images and embedded context.
		caps["promptCapabilities"] = map[string]any{"image": os.Getenv(EnvNoImages) != "1", "audio": isAgy(), "embeddedContext": true}
		a.goose = os.Getenv(EnvGooseUsage) == "1" && p.ClientCapabilities.Meta.Goose.CustomNotifications
		a.reply(m.ID, map[string]any{"protocolVersion": 1, "agentCapabilities": caps,
			"authMethods": []any{}, "agentInfo": info})
	case "session/new":
		if isAgy() && os.Getenv(EnvAgyAuthErr) == "1" {
			a.fail(m.ID, -32000, "Authentication required")
			return
		}
		if ms, _ := strconv.Atoi(os.Getenv(EnvSlowNew)); ms > 0 {
			a.mu.Unlock()
			time.Sleep(time.Duration(ms) * time.Millisecond)
			a.mu.Lock()
		}
		id := fmt.Sprintf("fake_%d", time.Now().UnixNano())
		cfg := map[string]string{"mode": "smart_approve", "model": "mock-small", "provider": "goose"}
		if isAgy() {
			startMode := "auto"
			if os.Getenv(EnvAgyNoAuto) == "1" || os.Getenv(EnvAgyRejectAuto) == "1" {
				startMode = "default"
			}
			cfg = map[string]string{"mode": startMode, "model": "gemini-3-pro", "thought_level": "Medium"}
		}
		s := &Session{ID: id, Cwd: p.Cwd, Mode: cfg["mode"], McpServers: p.McpServers, SessionMeta: p.Meta, Config: cfg}
		a.sessions[id] = s
		a.save(s)
		r := setup(s)
		r["sessionId"] = id
		a.reply(m.ID, r)
		a.gooseUsage(s)
	case "session/load", "session/resume":
		s := a.load(p.SessionID)
		if s == nil {
			a.fail(m.ID, -32002, "session not found: "+p.SessionID)
			return
		}
		if m.Method == "session/resume" {
			s.Resumes++
		} else {
			s.Loads++
		}
		s.McpServers = p.McpServers
		s.SessionMeta = p.Meta
		a.save(s)
		if m.Method == "session/load" {
			for _, turn := range s.History {
				a.update(s.ID, map[string]any{"sessionUpdate": "user_message_chunk", "content": map[string]any{"type": "text", "text": turn[0]}})
				a.update(s.ID, map[string]any{"sessionUpdate": "agent_message_chunk", "content": map[string]any{"type": "text", "text": turn[1]}})
			}
		}
		a.reply(m.ID, setup(s))
		a.gooseUsage(s)
	case "session/set_mode":
		if isAgy() && p.ModeID == "auto" && os.Getenv(EnvAgyRejectAuto) == "1" {
			a.fail(m.ID, -32602, "auto mode is not available for this account")
			return
		}
		if s := a.load(p.SessionID); s != nil {
			s.Config["mode"] = p.ModeID
			s.Mode = p.ModeID
			a.save(s)
		}
		a.reply(m.ID, map[string]any{})
	case "session/set_config_option":
		s := a.load(p.SessionID)
		if s == nil {
			a.fail(m.ID, -32002, "no session")
			return
		}
		if isAgy() && p.ConfigID == "mode" && p.Value == "auto" && os.Getenv(EnvAgyRejectAuto) == "1" {
			a.fail(m.ID, -32602, "auto mode is not available for this account")
			return
		}
		valid := false
		for _, o := range configOptions(s) {
			om := o.(map[string]any)
			if om["id"] != p.ConfigID {
				continue
			}
			for _, v := range om["options"].([]any) {
				if v.(map[string]any)["value"] == p.Value {
					valid = true
				}
			}
		}
		if !valid {
			a.fail(m.ID, -32602, fmt.Sprintf("invalid value %q for %s", p.Value, p.ConfigID))
			return
		}
		s.Config[p.ConfigID] = p.Value
		if p.ConfigID == "mode" {
			s.Mode = p.Value
		}
		a.save(s)
		a.reply(m.ID, map[string]any{"configOptions": configOptions(s)})
	case "session/close":
		if s := a.load(p.SessionID); s != nil {
			s.Closed = true
			a.save(s)
		}
		a.reply(m.ID, map[string]any{})
	case "session/cancel":
		if at := a.active[p.SessionID]; at != nil && !at.cancelled {
			at.cancelled = true
			close(at.cancel)
		}
	case "session/prompt":
		s := a.load(p.SessionID)
		if s == nil {
			a.fail(m.ID, -32002, "no session")
			return
		}
		text := ""
		var images [][]byte
		for _, b := range p.Prompt {
			switch b.Type {
			case "text":
				text += b.Text
			case "image":
				data, err := base64.StdEncoding.DecodeString(b.Data)
				if err != nil || os.Getenv(EnvNoImages) == "1" {
					a.fail(m.ID, -32602, "invalid image block")
					return
				}
				images = append(images, data)
				s.Images = append(s.Images, ImageRec{MIME: b.MimeType, Size: len(data), SHA256: attach.SHA256(data)})
			}
		}
		if len(images) > 0 {
			a.save(s)
		}
		if supportsSteer() {
			if at := a.active[s.ID]; at != nil {
				if at.waitingPerm || strings.Contains(text, "REJECTSTEER") {
					a.fail(m.ID, -32603, fmt.Sprintf("Can't add this prompt to session %s: the running prompt is waiting for a permission or question answer; answer it or send session/cancel, then send this prompt again.", s.ID))
					return
				}
				if strings.Contains(text, "LATEWAITERR") {
					reqID := append(json.RawMessage(nil), m.ID...)
					sid := s.ID
					go func() {
						time.Sleep(120 * time.Millisecond)
						a.fail(reqID, -32603, fmt.Sprintf("Can't add this prompt to session %s: the running prompt is waiting for a permission or question answer; answer it or send session/cancel, then send this prompt again.", sid))
					}()
					return
				}
				at.steers <- steerMsg{id: append(json.RawMessage(nil), m.ID...), text: text, images: images}
				return
			}
		}
		at := &activeTurn{cancel: make(chan struct{}), steers: make(chan steerMsg, 16)}
		a.active[s.ID] = at
		go a.turn(m.ID, s, text, images, at)
	default:
		if len(m.ID) > 0 {
			a.fail(m.ID, -32601, "method not found: "+m.Method)
		}
	}
}

// ask sends a permission request and waits for the answer or a cancel.
func (a *agent) ask(sid string, toolCall map[string]any, at *activeTurn) (outcome, optionID string) {
	a.mu.Lock()
	at.waitingPerm = true
	a.mu.Unlock()
	defer func() {
		a.mu.Lock()
		at.waitingPerm = false
		a.mu.Unlock()
	}()
	ch := a.requestPermission(sid, toolCall)
	select {
	case r := <-ch:
		return permOutcome(r)
	case <-at.cancel:
		// The client must still answer "cancelled"; wait briefly for it.
		select {
		case <-ch:
		case <-time.After(2 * time.Second):
		}
		return "cancelled", ""
	}
}

func permOutcome(r json.RawMessage) (outcome, optionID string) {
	var resp struct {
		Outcome struct {
			Outcome  string `json:"outcome"`
			OptionID string `json:"optionId"`
		} `json:"outcome"`
	}
	_ = json.Unmarshal(r, &resp)
	return resp.Outcome.Outcome, resp.Outcome.OptionID
}

// requestPermission sends a permission request; its answer arrives on the
// returned channel.
func (a *agent) requestPermission(sid string, toolCall map[string]any) chan json.RawMessage {
	a.mu.Lock()
	a.nextReq++
	id := fmt.Sprintf("perm-%d-%d", os.Getpid(), a.nextReq)
	ch := make(chan json.RawMessage, 1)
	a.waiting[id] = ch
	a.mu.Unlock()
	opts := []any{
		map[string]any{"optionId": "allow_always", "name": "Always", "kind": "allow_always"},
		map[string]any{"optionId": "allow_once", "name": "Once", "kind": "allow_once"},
		map[string]any{"optionId": "reject_once", "name": "No", "kind": "reject_once"},
		map[string]any{"optionId": "reject_always", "name": "Never", "kind": "reject_always"},
	}
	if isAgy() {
		// agy 1.6.4 offers allow_once and reject_once only.
		opts = []any{
			map[string]any{"optionId": "allow_once", "name": "Allow once", "kind": "allow_once"},
			map[string]any{"optionId": "reject_once", "name": "Reject", "kind": "reject_once"},
		}
	}
	a.send(map[string]any{"jsonrpc": "2.0", "id": id, "method": "session/request_permission", "params": map[string]any{
		"sessionId": sid, "toolCall": toolCall, "options": opts}})
	return ch
}

func (a *agent) turn(id json.RawMessage, s *Session, text string, images [][]byte, at *activeTurn) {
	sid := s.ID
	msgN := 0
	msg := func(t string) {
		msgN++
		mid := fmt.Sprintf("m-%d-%d", msgN, len(t))
		third := len(t) / 3
		for _, part := range []string{t[:third], t[third : 2*third], t[2*third:]} {
			a.update(sid, map[string]any{"sessionUpdate": "agent_message_chunk", "messageId": mid,
				"content": map[string]any{"type": "text", "text": part}})
		}
	}
	clearActive := func() {
		a.mu.Lock()
		if a.active[sid] == at {
			delete(a.active, sid)
		}
		a.mu.Unlock()
	}
	finish := func(stop, replyText string) {
		a.mu.Lock()
		if a.active[sid] == at {
			delete(a.active, sid)
		}
		if stop == "end_turn" {
			s.History = append(s.History, [2]string{text, replyText})
			a.save(s)
		}
		a.usage += 100
		u := a.usage
		s.AccIn += 1000
		s.AccOut += 50
		a.save(s)
		a.gooseUsage(s)
		a.mu.Unlock()
		if isAgy() {
			// Per-turn usage where each turn can be larger than the last.
			in := u * 10
			out := u
			cached := in / 2
			thought := u / 2
			a.reply(id, map[string]any{"stopReason": stop, "usage": map[string]any{
				"totalTokens": in + out + thought, "inputTokens": in, "outputTokens": out,
				"cachedReadTokens": cached, "thoughtTokens": thought}})
			return
		}
		a.reply(id, map[string]any{"stopReason": stop, "usage": map[string]any{
			"totalTokens": u, "inputTokens": u - u/10, "outputTokens": u / 10, "cachedReadTokens": u / 4}})
	}
	a.update(sid, map[string]any{"sessionUpdate": "usage_update", "used": 10, "size": 128000})
	seen, withImages := codextest.SeeImages(text, images)
	switch {
	case withImages:
		r := "echo: " + text + seen
		if strings.Contains(strings.ToLower(text), "code in this image") {
			r = seen
		}
		msg(r)
		finish("end_turn", r)
	case strings.Contains(text, "TURNUSAGEFAIL"):
		clearActive()
		a.update(sid, map[string]any{
			"sessionUpdate": "usage_update", "used": 500, "size": 1000000,
			"_meta": map[string]any{"antigravity": map[string]any{
				"turnUsage": map[string]any{"inputTokens": 400, "cachedReadTokens": 100, "outputTokens": 60, "thoughtTokens": 20, "totalTokens": 480},
			}},
		})
		a.send(map[string]any{"jsonrpc": "2.0", "id": id, "error": map[string]any{"code": -32603, "message": "provider failed mid-turn"}})
	case strings.Contains(text, "GOOSEERR"):
		// Like goose 1.57 and later: the error text streams, then the
		// prompt fails with {"reason":"turn_failed"} as its data.
		clearActive()
		msg("model request failed: rate limited")
		a.send(map[string]any{"jsonrpc": "2.0", "id": id, "error": map[string]any{"code": -32603,
			"message": "model request failed: rate limited", "data": map[string]any{"reason": "turn_failed"}}})
	case strings.Contains(text, "FAIL"):
		a.mu.Lock()
		if a.active[sid] == at {
			delete(a.active, sid)
		}
		if a.goose {
			s.AccIn += 1000
			s.AccOut += 50
			a.save(s)
			a.gooseUsage(s)
		}
		a.mu.Unlock()
		a.send(map[string]any{"jsonrpc": "2.0", "id": id, "error": map[string]any{"code": -32603, "message": "provider error", "data": "no API key"}})
	case strings.Contains(text, "CRASH"):
		msg("about to crash")
		os.Exit(3)
	case strings.Contains(text, "LATEPERM"):
		msg("done")
		finish("end_turn", "done")
		time.Sleep(100 * time.Millisecond)
		ch := a.requestPermission(sid, map[string]any{"toolCallId": "tc-late", "title": "shell · touch late",
			"kind": "execute", "status": "pending", "rawInput": map[string]any{"command": "touch late"}})
		late := "unanswered"
		select {
		case r := <-ch:
			outcome, opt := permOutcome(r)
			late = strings.TrimSpace(outcome + " " + opt)
		case <-time.After(5 * time.Second):
		}
		a.mu.Lock()
		s.LatePerm = late
		a.save(s)
		a.mu.Unlock()
	case strings.Contains(text, "REFUSE"):
		finish("refusal", "")
	case strings.Contains(text, "SLOW"):
		msg("working")
		if !supportsSteer() {
			<-at.cancel
			finish("cancelled", "")
			return
		}
		var pending []steerMsg
		p1Settled := false
		for {
			select {
			case <-at.cancel:
				clearActive()
				if !p1Settled {
					a.reply(id, map[string]any{"stopReason": "cancelled"})
				}
				for _, pm := range pending {
					a.reply(pm.id, map[string]any{"stopReason": "cancelled"})
				}
				return
			case sm := <-at.steers:
				if strings.Contains(sm.text, "WAITCANCEL") {
					msg("steered: " + sm.text)
					pending = append(pending, sm)
					continue
				}
				if strings.Contains(sm.text, "MORE") {
					if !p1Settled {
						p1Settled = true
						a.reply(id, map[string]any{"stopReason": "end_turn", "usage": map[string]any{
							"totalTokens": 500, "inputTokens": 400, "outputTokens": 100,
						}})
					}
					msg("steered: " + sm.text)
					pending = append(pending, sm)
					continue
				}
				if strings.Contains(sm.text, "STEERFAIL") {
					clearActive()
					if !p1Settled {
						a.reply(id, map[string]any{"stopReason": "end_turn"})
					}
					for _, pm := range pending {
						a.reply(pm.id, map[string]any{"stopReason": "end_turn"})
					}
					a.fail(sm.id, -32603, "steer provider failed")
					return
				}
				if strings.Contains(sm.text, "LATEFAIL") {
					if !p1Settled {
						p1Settled = true
						a.reply(id, map[string]any{"stopReason": "end_turn"})
					}
					time.Sleep(120 * time.Millisecond)
					clearActive()
					for _, pm := range pending {
						a.reply(pm.id, map[string]any{"stopReason": "end_turn"})
					}
					a.fail(sm.id, -32603, "late steer provider failed")
					return
				}
				if strings.Contains(sm.text, "SEPARATEUSAGE") {
					clearActive()
					if !p1Settled {
						a.reply(id, map[string]any{"stopReason": "end_turn", "usage": map[string]any{
							"totalTokens": 440, "inputTokens": 400, "outputTokens": 40,
						}})
					}
					reply := "steered: " + sm.text
					msg(reply)
					for _, pm := range pending {
						a.reply(pm.id, map[string]any{"stopReason": "end_turn"})
					}
					a.reply(sm.id, map[string]any{"stopReason": "end_turn", "usage": map[string]any{
						"totalTokens": 330, "inputTokens": 300, "outputTokens": 30,
					}})
					return
				}
				if !p1Settled {
					p1Settled = true
					partUsage := map[string]any{
						"inputTokens": 1000, "cachedReadTokens": 500, "outputTokens": 100, "thoughtTokens": 50, "totalTokens": 1150,
					}
					a.update(sid, map[string]any{
						"sessionUpdate": "usage_update", "used": 1150, "size": 1000000,
						"_meta": map[string]any{"antigravity": map[string]any{"turnUsage": partUsage}},
					})
					a.reply(id, map[string]any{"stopReason": "end_turn", "usage": partUsage})
				}
				reply := "steered: " + sm.text
				if steerSeen, hasImg := codextest.SeeImages(sm.text, sm.images); hasImg {
					reply += steerSeen
				}
				msg(reply)
				finalUsage := map[string]any{
					"inputTokens": 1800, "cachedReadTokens": 900, "outputTokens": 180, "thoughtTokens": 90, "totalTokens": 2070,
				}
				a.update(sid, map[string]any{
					"sessionUpdate": "usage_update", "used": 2070, "size": 1000000,
					"_meta": map[string]any{"antigravity": map[string]any{"turnUsage": finalUsage}},
				})
				a.mu.Lock()
				if a.active[sid] == at {
					delete(a.active, sid)
				}
				s.History = append(s.History, [2]string{text + " + " + sm.text, reply})
				a.save(s)
				a.mu.Unlock()
				for _, pm := range pending {
					a.reply(pm.id, map[string]any{"stopReason": "end_turn", "usage": finalUsage})
				}
				a.reply(sm.id, map[string]any{"stopReason": "end_turn", "usage": finalUsage})
				return
			}
		}
	case strings.Contains(text, "STUCK"):
		msg("stuck")
		<-at.cancel
		select {} // ignore the cancel forever
	case strings.Contains(text, "AUTOREVIEW"):
		meta := map[string]any{"antigravity": map[string]any{"autoReview": map[string]any{
			"decision": "ask", "mode": "auto", "reason": "command touches outside workspace",
			"trigger": map[string]any{"type": "default_fallback"},
		}}}
		tc := map[string]any{"toolCallId": "tc-ar", "name": "run_command", "title": "run_command · rm /tmp/x",
			"kind": "execute", "status": "pending", "rawInput": map[string]any{"CommandLine": "rm /tmp/x"}, "_meta": meta}
		a.update(sid, map[string]any{"sessionUpdate": "tool_call", "toolCallId": "tc-ar", "name": "run_command",
			"title": "run_command · rm /tmp/x", "kind": "execute", "status": "pending",
			"rawInput": map[string]any{"CommandLine": "rm /tmp/x"}, "_meta": meta})
		outcome, opt := a.ask(sid, tc, at)
		if outcome == "selected" && strings.HasPrefix(opt, "allow") {
			a.update(sid, map[string]any{"sessionUpdate": "tool_call_update", "toolCallId": "tc-ar", "status": "completed"})
			msg("approved " + opt)
			finish("end_turn", "approved "+opt)
		} else {
			a.update(sid, map[string]any{"sessionUpdate": "tool_call_update", "toolCallId": "tc-ar", "status": "failed"})
			msg("declined")
			finish("end_turn", "declined")
		}
	case strings.Contains(text, "WRITEPERM"):
		tc := map[string]any{"toolCallId": "tc-wr", "name": "write_to_file", "title": "write_to_file",
			"kind": "edit", "status": "pending", "rawInput": map[string]any{"TargetFile": "/w/out.txt"}}
		a.update(sid, map[string]any{"sessionUpdate": "tool_call", "toolCallId": "tc-wr", "name": "write_to_file",
			"title": "write_to_file", "kind": "edit", "status": "pending", "rawInput": map[string]any{"TargetFile": "/w/out.txt"}})
		outcome, opt := a.ask(sid, tc, at)
		if outcome == "selected" && strings.HasPrefix(opt, "allow") {
			a.update(sid, map[string]any{"sessionUpdate": "tool_call_update", "toolCallId": "tc-wr", "status": "completed"})
			msg("wrote")
			finish("end_turn", "wrote")
		} else {
			a.update(sid, map[string]any{"sessionUpdate": "tool_call_update", "toolCallId": "tc-wr", "status": "failed"})
			msg("write denied")
			finish("end_turn", "write denied")
		}
	case strings.Contains(text, "READPERM"):
		tc := map[string]any{"toolCallId": "tc-rd", "name": "view_file", "title": "view_file /etc/hosts",
			"kind": "read", "status": "pending", "rawInput": map[string]any{"AbsolutePath": "/etc/hosts"}}
		a.update(sid, map[string]any{"sessionUpdate": "tool_call", "toolCallId": "tc-rd", "name": "view_file",
			"title": "view_file /etc/hosts", "kind": "read", "status": "pending", "rawInput": map[string]any{"AbsolutePath": "/etc/hosts"}})
		outcome, opt := a.ask(sid, tc, at)
		if outcome == "selected" && strings.HasPrefix(opt, "allow") {
			a.update(sid, map[string]any{"sessionUpdate": "tool_call_update", "toolCallId": "tc-rd", "status": "completed"})
			msg("read allowed")
			finish("end_turn", "read allowed")
		} else {
			a.update(sid, map[string]any{"sessionUpdate": "tool_call_update", "toolCallId": "tc-rd", "status": "failed"})
			msg("read denied")
			finish("end_turn", "read denied")
		}
	case strings.Contains(text, "LAZYMCP"):
		rawIn := map[string]any{"ServerName": "swk", "ToolName": "fleet_list", "Arguments": map[string]any{"host": "devbox"}}
		tc := map[string]any{"toolCallId": "tc-lmcp", "name": "call_mcp_tool", "title": "call_mcp_tool",
			"kind": "other", "status": "pending", "rawInput": rawIn}
		a.update(sid, map[string]any{"sessionUpdate": "tool_call", "toolCallId": "tc-lmcp", "name": "call_mcp_tool",
			"title": "call_mcp_tool", "kind": "other", "status": "pending", "rawInput": rawIn})
		outcome, opt := a.ask(sid, tc, at)
		if outcome != "selected" || !strings.HasPrefix(opt, "allow") {
			a.update(sid, map[string]any{"sessionUpdate": "tool_call_update", "toolCallId": "tc-lmcp", "status": "failed"})
			finish("cancelled", "")
			return
		}
		a.update(sid, map[string]any{"sessionUpdate": "tool_call_update", "toolCallId": "tc-lmcp", "status": "completed",
			"content": []any{map[string]any{"type": "content", "content": map[string]any{"type": "text", "text": "2 sessions"}}}})
		msg("lazy mcp " + opt)
		finish("end_turn", "lazy mcp "+opt)
	case strings.Contains(text, "EAGERMCP"):
		rawIn := map[string]any{"to": "devbox/b", "text": "hi"}
		tc := map[string]any{"toolCallId": "tc-emcp", "name": "mcp_swk_fleet_send", "title": "mcp_swk_fleet_send",
			"kind": "other", "status": "pending", "rawInput": rawIn}
		a.update(sid, map[string]any{"sessionUpdate": "tool_call", "toolCallId": "tc-emcp", "name": "mcp_swk_fleet_send",
			"title": "mcp_swk_fleet_send", "kind": "other", "status": "pending", "rawInput": rawIn})
		outcome, opt := a.ask(sid, tc, at)
		if outcome != "selected" || !strings.HasPrefix(opt, "allow") {
			a.update(sid, map[string]any{"sessionUpdate": "tool_call_update", "toolCallId": "tc-emcp", "status": "failed"})
			finish("cancelled", "")
			return
		}
		a.update(sid, map[string]any{"sessionUpdate": "tool_call_update", "toolCallId": "tc-emcp", "status": "completed",
			"content": []any{map[string]any{"type": "content", "content": map[string]any{"type": "text", "text": "sent"}}}})
		msg("eager mcp " + opt)
		finish("end_turn", "eager mcp "+opt)
	case strings.Contains(text, "APPROVE"):
		tc := map[string]any{"toolCallId": "tc-run", "title": "shell · touch x", "kind": "execute", "status": "pending",
			"rawInput": map[string]any{"command": "touch x"}}
		a.update(sid, map[string]any{"sessionUpdate": "tool_call", "toolCallId": "tc-run", "title": "shell · touch x",
			"kind": "execute", "status": "pending", "rawInput": map[string]any{"command": "touch x"}})
		outcome, opt := a.ask(sid, tc, at)
		switch {
		case outcome == "cancelled":
			a.update(sid, map[string]any{"sessionUpdate": "tool_call_update", "toolCallId": "tc-run", "status": "failed"})
			finish("cancelled", "")
		case strings.HasPrefix(opt, "allow"):
			a.update(sid, map[string]any{"sessionUpdate": "tool_call_update", "toolCallId": "tc-run", "status": "in_progress"})
			a.update(sid, map[string]any{"sessionUpdate": "tool_call_update", "toolCallId": "tc-run", "status": "completed",
				"content":   []any{map[string]any{"type": "content", "content": map[string]any{"type": "text", "text": "ran"}}},
				"rawOutput": map[string]any{"stdout": "ran", "stderr": "", "exit_code": 0}})
			msg("approved " + opt)
			finish("end_turn", "approved "+opt)
		default:
			a.update(sid, map[string]any{"sessionUpdate": "tool_call_update", "toolCallId": "tc-run", "status": "failed",
				"content": []any{map[string]any{"type": "content", "content": map[string]any{"type": "text", "text": "denied"}}}})
			msg("declined")
			finish("end_turn", "declined")
		}
	case strings.Contains(text, "EDIT"):
		a.update(sid, map[string]any{"sessionUpdate": "tool_call", "toolCallId": "tc-edit", "title": "edit main.go",
			"kind": "edit", "status": "in_progress", "locations": []any{map[string]any{"path": "/w/main.go"}}})
		a.update(sid, map[string]any{"sessionUpdate": "tool_call_update", "toolCallId": "tc-edit", "status": "completed",
			"content": []any{map[string]any{"type": "diff", "path": "/w/main.go",
				"oldText": "package main\n\nfunc main() {\n\tprintln(\"a\")\n}\n",
				"newText": "package main\n\nfunc main() {\n\tprintln(\"b\")\n}\n"}}})
		msg("edited")
		finish("end_turn", "edited")
	case strings.Contains(text, "FLEETPERM"):
		meta := map[string]any{"goose": map[string]any{"toolCall": map[string]any{"toolName": "swk__fleet_reply", "extensionName": "swk"}}}
		a.update(sid, map[string]any{"sessionUpdate": "tool_call", "toolCallId": "tc-fp", "title": "swk: fleet reply",
			"rawInput": map[string]any{}, "_meta": meta})
		outcome, opt := a.ask(sid, map[string]any{"toolCallId": "tc-fp", "title": "swk: fleet reply", "_meta": meta}, at)
		if outcome != "selected" || !strings.HasPrefix(opt, "allow") {
			finish("cancelled", "")
			return
		}
		a.update(sid, map[string]any{"sessionUpdate": "tool_call_update", "toolCallId": "tc-fp", "status": "completed"})
		msg("fleet tool " + opt)
		finish("end_turn", "fleet tool "+opt)
	case strings.Contains(text, "MCP"):
		a.update(sid, map[string]any{"sessionUpdate": "tool_call", "toolCallId": "tc-mcp", "title": "swk: fleet list",
			"rawInput": map[string]any{}, "_meta": map[string]any{"goose": map[string]any{
				"toolCall": map[string]any{"toolName": "swk__fleet_list", "extensionName": "swk"}}}})
		a.update(sid, map[string]any{"sessionUpdate": "tool_call_update", "toolCallId": "tc-mcp", "status": "completed",
			"content": []any{map[string]any{"type": "content", "content": map[string]any{"type": "text", "text": "2 sessions"}}}})
		msg("listed")
		finish("end_turn", "listed")
	case strings.Contains(text, "THINK"):
		a.update(sid, map[string]any{"sessionUpdate": "agent_thought_chunk", "content": map[string]any{"type": "text", "text": "hmm"}})
		msg("thought")
		finish("end_turn", "thought")
	case strings.Contains(text, "PLAN"):
		a.update(sid, map[string]any{"sessionUpdate": "plan", "entries": []any{
			map[string]any{"content": "step one", "priority": "high", "status": "pending"}}})
		msg("planned")
		finish("end_turn", "planned")
	default:
		r := "echo: " + text
		msg(r)
		finish("end_turn", r)
	}
}
