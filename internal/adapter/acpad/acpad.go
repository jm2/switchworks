// SPDX-License-Identifier: GPL-3.0-or-later

// Package acpad adapts Agent Client Protocol agents to the adapter
// interface. Goose (`goose acp`) is the built-in agent; any other ACP agent
// (Crush, opencode, ...) can be configured by name in node.json.
//
// Each session runs its own agent process, so a crash or a stuck turn only
// affects that session, and per-session environment (model provider keys)
// stays separate. Turns are session/prompt calls; tool permission requests
// become Switchworks approvals; Interrupt is session/cancel. After a node
// restart or an agent crash the session is reopened with session/resume
// when offered, or session/load (history replay is discarded: the
// coordinator already has it).
//
// The fleet tools are attached per session through session/new's
// mcpServers, the same way Codex gets them.
//
// Standard ACP has no separate steer method, so Steer is off by default and
// the node queues messages for the next turn. Agents that accept a second
// concurrent session/prompt on an active session (such as agy acp 1.5.0+)
// opt in with Config.SteerWithPrompt.
package acpad

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/jm2/switchworks/internal/acp"
	"github.com/jm2/switchworks/internal/adapter"
	"github.com/jm2/switchworks/internal/jsonrpc"
	"github.com/jm2/switchworks/internal/model"
	"github.com/jm2/switchworks/internal/proc"
	"github.com/jm2/switchworks/internal/ulid"
)

// Goose is the built-in ACP agent's harness name.
const Goose = "goose"

// PermissionAction is a Config.PermissionCheck verdict on an ACP
// permission request before it is shown to a person.
type PermissionAction int

const (
	PermissionAsk PermissionAction = iota
	PermissionAllow
	PermissionDeny
)

// ToolInfo summarizes a classified tool call for Config.PermissionCheck.
type ToolInfo struct {
	ItemType string // commandExecution | fileChange | mcpToolCall | toolCall
	Kind     string // ACP tool kind (read, edit, execute, ...)
	Name     string
	Title    string
	Server   string // mcpToolCall
	Tool     string // mcpToolCall
	Command  string // commandExecution
	Paths    []string
}

// Config configures one ACP agent.
type Config struct {
	Harness string            // harness name, e.g. "goose"
	Bin     string            // agent binary
	Args    []string          // e.g. ["acp"]
	Env     map[string]string // environment overrides (provider keys, GOOSE_PROVIDER, ...)

	// Modes maps a Switchworks approval policy (never, on-request,
	// untrusted) to the agent's session mode id. Unset policies fall back
	// to well-known mode names (see defaultModes).
	Modes map[string]string

	// ConfigOptions are extra session/set_config_option values applied at
	// start and reopen (e.g. {"thought_level": "High"}).
	ConfigOptions map[string]string

	// SteerWithPrompt enables mid-turn steering (Caps.Steer) by sending a
	// second concurrent session/prompt on the active session while a turn
	// is already running (as supported by agy acp 1.5.0+).
	SteerWithPrompt bool

	// ArgsFor, if set, returns the argv, environment overrides, and any
	// startup warnings for one session's agent process, replacing Args
	// when non-nil. Returning an error refuses to start the session.
	ArgsFor func(spec adapter.StartSpec) (args []string, env map[string]string, warns []string, err error)

	// ModesFor, if set, returns the candidate session mode ids for a
	// session and approval policy in preference order, and whether runtime
	// policy switches (SetApprovalPolicy) are allowed.
	ModesFor func(spec adapter.StartSpec, policy string) (candidates []string, allowSwitch bool)

	// PolicyStrict, if set, reports whether a missing or rejected mode for
	// policy must fail session startup. When nil, every non-empty policy
	// other than "never" is strict.
	PolicyStrict func(spec adapter.StartSpec, policy string) bool

	// PermissionCheck, if set, inspects permission requests after fleet
	// tool auto-approval and may allow or deny them automatically.
	PermissionCheck func(spec adapter.StartSpec, tool ToolInfo) (PermissionAction, string)

	// SessionMeta, if set, returns optional _meta JSON attached to
	// session/new, session/resume and session/load requests.
	SessionMeta func(spec adapter.StartSpec) json.RawMessage

	Stderr io.Writer
	Tap    jsonrpc.Tap
	Logf   func(format string, args ...any)
}

// GooseConfig is the built-in configuration for `goose acp`.
func GooseConfig() Config {
	return Config{Harness: Goose, Bin: "goose", Args: []string{"acp"}, Env: GooseEnv()}
}

// GooseEnv is the environment goose gets unless node.json says otherwise.
// Prompts come from the fleet as well as from people, so one that starts
// with "/" reaches the model as text instead of running one of goose's
// slash commands, recipes or skills (goose 1.60 and later read this).
func GooseEnv() map[string]string {
	return map[string]string{"GOOSE_SLASH_COMMANDS_ENABLED": "false"}
}

// errData renders a JSON-RPC error's data for a failed turn: a string as
// it is, nothing for goose's {"reason":"turn_failed"} (goose 1.57 and later
// send it after streaming the error text, which is the message), anything
// else as JSON.
func errData(raw json.RawMessage) string {
	if len(raw) == 0 || string(raw) == "null" {
		return ""
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	var r map[string]any
	if json.Unmarshal(raw, &r) == nil && len(r) == 1 && r["reason"] == "turn_failed" {
		return ""
	}
	return string(raw)
}

// defaultModes lists candidate mode ids per approval policy, in order of
// preference. Goose: auto, smart_approve, approve. Claude-style agents:
// bypassPermissions, default.
var defaultModes = map[string][]string{
	"never":      {"auto", "bypassPermissions", "yolo", "full-access", "full_access"},
	"on-request": {"smart_approve", "default", "ask"},
	"on-failure": {"smart_approve", "default", "ask"},
	"untrusted":  {"approve", "default", "ask"},
}

// cancelGrace is how long an agent may take to honor session/cancel before
// it is killed (and the session reopened).
var cancelGrace = 20 * time.Second

// steerRejectWindow is how long DeliverSteer waits for an immediate RPC
// rejection (for example agy acp's -32603 while paused on a permission or
// question) before treating the concurrent session/prompt as accepted.
var steerRejectWindow = 50 * time.Millisecond

// Adapter runs ACP sessions.
type Adapter struct {
	cfg Config

	mu     sync.Mutex
	hs     map[*handle]bool
	closed bool
}

// New returns an adapter.
func New(cfg Config) *Adapter {
	if cfg.Logf == nil {
		cfg.Logf = func(string, ...any) {}
	}
	if cfg.Harness == "" {
		cfg.Harness = Goose
	}
	return &Adapter{cfg: cfg, hs: map[*handle]bool{}}
}

func (a *Adapter) Name() string { return a.cfg.Harness }

// Close stops every agent process.
func (a *Adapter) Close() error {
	a.mu.Lock()
	a.closed = true
	hs := make([]*handle, 0, len(a.hs))
	for h := range a.hs {
		hs = append(hs, h)
	}
	a.mu.Unlock()
	for _, h := range hs {
		h.shutdown(false) // node shutdown: keep sessions open for resume
	}
	return nil
}

func (a *Adapter) add(h *handle) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.closed {
		return adapter.ErrClosed
	}
	a.hs[h] = true
	return nil
}

func (a *Adapter) remove(h *handle) {
	a.mu.Lock()
	delete(a.hs, h)
	a.mu.Unlock()
}

func (a *Adapter) newHandle(spec adapter.StartSpec, sink adapter.Sink) (*handle, error) {
	if _, err := proc.LookPath(a.cfg.Bin); err != nil {
		return nil, err
	}
	cwd := spec.Cwd
	if cwd == "" {
		cwd = "."
	}
	abs, err := filepath.Abs(cwd)
	if err != nil {
		return nil, err
	}
	spec.Cwd = abs // ACP requires an absolute cwd
	h := &handle{a: a, spec: spec, sink: sink, status: model.StatusStarting,
		approvals: map[string]*pendingPerm{}, tools: map[string]*toolState{}}
	if err := a.add(h); err != nil {
		return nil, err
	}
	return h, nil
}

// Start creates a new session.
func (a *Adapter) Start(ctx context.Context, spec adapter.StartSpec, sink adapter.Sink) (adapter.Handle, error) {
	h, err := a.newHandle(spec, sink)
	if err != nil {
		return nil, err
	}
	if err := h.open(ctx, ""); err != nil {
		a.remove(h)
		return nil, err
	}
	return h, nil
}

// Resume reopens an existing session in a new agent process.
func (a *Adapter) Resume(ctx context.Context, ref model.NativeRef, spec adapter.StartSpec, sink adapter.Sink) (adapter.Handle, error) {
	if ref.Harness != "" && ref.Harness != a.cfg.Harness {
		return nil, fmt.Errorf("%s adapter cannot resume %s session", a.cfg.Harness, ref.Harness)
	}
	if ref.ID == "" {
		return nil, errors.New("no session id to resume")
	}
	h, err := a.newHandle(spec, sink)
	if err != nil {
		return nil, err
	}
	if err := h.open(ctx, ref.ID); err != nil {
		a.remove(h)
		return nil, err
	}
	return h, nil
}

// --- handle ---

type pendingPerm struct {
	rpcID     json.RawMessage
	turnID    string
	byDecided map[string]string // decision name -> optionId
}

// turnTrack tracks one Switchworks turn, which may span multiple overlapping
// ACP session/prompt RPCs when Config.SteerWithPrompt is enabled.
type turnTrack struct {
	id         string
	start      time.Time
	started    bool // initial session/prompt has been written to the wire
	inFlight   int
	steerSeq   int
	cancelling bool
	ending     bool // finalization started; no new steers may attach

	hasResult     bool
	anyOK         bool
	status        string
	errText       string
	harnessExited bool
	promptUsages  []*acp.Usage
}

type handle struct {
	a    *Adapter
	spec adapter.StartSpec
	sink adapter.Sink

	// wireMu orders session/prompt steer writes against session/cancel so an
	// interrupt cannot emit session/cancel before an admitted steer writes its
	// prompt. Always acquire wireMu before mu; never hold wireMu across emit.
	wireMu sync.Mutex

	mu           sync.Mutex
	c            *acp.Client
	sessionID    string
	modelName    string
	provider     string
	status       string
	turn         *turnTrack // active turn
	replaying    bool
	closed       bool
	approvals    map[string]*pendingPerm
	tools        map[string]*toolState // by toolCallId, for the active turn
	msg          *textItem             // agent message being streamed
	thought      *textItem             // reasoning being streamed
	diffs        []string              // unified diffs of this turn's edits
	steerHolding int                   // steers waiting in steerRejectWindow
	heldUpdates  []acp.SessionNotification
	ctxWindow    int64
	lastRep      *model.Usage // last usage the agent reported
	total        model.Usage
	// gooseAcc is goose's accumulated session usage from its custom
	// usage_update, and gooseSent the figure the last usage event was
	// based on (or the first one seen, if none was sent yet).
	gooseAcc  *model.Usage
	gooseSent *model.Usage
	// turnUsage is the latest per-turn usage streamed in usage_update's
	// _meta.antigravity.turnUsage during the active turn.
	turnUsage *acp.Usage
	// images: the agent's initialize response advertised
	// promptCapabilities.image (kept across restarts of the agent).
	images    bool
	agentName string
	// setup is the agent's session setup (its modes and config options),
	// for SetApprovalPolicy.
	setup *acp.SessionSetup

	// beforeSteerPrompt is an optional test hook run in deliverSteer after
	// reserving a slot on h.turn and before acquiring wireMu to send c.Prompt.
	beforeSteerPrompt func()
}

func (h *handle) turnIDLocked() string {
	if h.turn == nil {
		return ""
	}
	return h.turn.id
}

type textItem struct {
	id     string
	acpID  string // the agent's messageId, when given
	text   strings.Builder
	turnID string
}

func (h *handle) emit(kind string, p any) { h.sink(adapter.Event{Kind: kind, Payload: p}) }

func (h *handle) Ref() model.NativeRef {
	h.mu.Lock()
	defer h.mu.Unlock()
	return model.NativeRef{Harness: h.a.cfg.Harness, ID: h.sessionID}
}

func (h *handle) Caps() model.Caps {
	h.mu.Lock()
	defer h.mu.Unlock()
	policy := h.setup != nil && (h.setup.Modes != nil || h.setup.Option("mode") != nil)
	if policy && h.a.cfg.ModesFor != nil {
		_, allow := h.a.cfg.ModesFor(h.spec, h.spec.ApprovalPolicy)
		policy = allow
	}
	return model.Caps{
		Message:   true,
		Steer:     h.a.cfg.SteerWithPrompt,
		Interrupt: true,
		Stop:      true,
		Approve:   true,
		Images:    h.images,
		Policy:    policy,
	}
}

func (h *handle) Status() string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.status
}

func (h *handle) setStatus(s, detail string) {
	h.mu.Lock()
	if h.status == s && detail == "" {
		h.mu.Unlock()
		return
	}
	h.status = s
	h.mu.Unlock()
	h.emit(model.KindSessionStatus, model.SessionStatus{Status: s, Detail: detail})
}

func (h *handle) env() map[string]string {
	return h.envWith(nil)
}

func (h *handle) envWith(extra map[string]string) map[string]string {
	env := map[string]string{}
	for k, v := range h.a.cfg.Env {
		env[k] = v
	}
	for k, v := range extra {
		env[k] = v
	}
	for k, v := range h.spec.Env {
		env[k] = v
	}
	return env
}

func (h *handle) mcpServers() []acp.McpServerStdio {
	m := h.spec.MCP
	if m == nil {
		return []acp.McpServerStdio{}
	}
	args := m.Args
	if args == nil {
		args = []string{}
	}
	keys := make([]string, 0, len(m.Env))
	for k := range m.Env {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	env := make([]acp.EnvVariable, 0, len(keys))
	for _, k := range keys {
		env = append(env, acp.EnvVariable{Name: k, Value: m.Env[k]})
	}
	cmd := m.Command
	if abs, err := proc.LookPath(cmd); err == nil {
		cmd = abs // ACP wants an absolute path
	}
	return []acp.McpServerStdio{{Name: m.Name, Command: cmd, Args: args, Env: env}}
}

// open starts an agent process and creates (sessionID == "") or reopens a
// session in it, then registers.
func (h *handle) open(ctx context.Context, sessionID string) error {
	if err := proc.CheckPinned(h.spec.CwdRoot, h.spec.Cwd); err != nil {
		return err
	}
	args := h.a.cfg.Args
	env := h.env()
	var startWarns []string
	if h.a.cfg.ArgsFor != nil {
		var extraEnv map[string]string
		var err error
		args, extraEnv, startWarns, err = h.a.cfg.ArgsFor(h.spec)
		if err != nil {
			return err
		}
		if len(extraEnv) > 0 {
			env = h.envWith(extraEnv)
		}
	}
	c, err := acp.Start(ctx, acp.Options{
		Bin: h.a.cfg.Bin, Args: args, Dir: h.spec.Cwd, Env: env,
		Stderr: h.a.cfg.Stderr, Tap: h.a.cfg.Tap,
	}, h)
	if err != nil {
		return err
	}
	var setup *acp.SessionSetup
	var meta json.RawMessage
	if h.a.cfg.SessionMeta != nil {
		meta = h.a.cfg.SessionMeta(h.spec)
	}
	resumed := sessionID != ""
	switch {
	case !resumed:
		setup, err = c.NewSession(ctx, acp.NewSessionRequest{Cwd: h.spec.Cwd, McpServers: h.mcpServers(), Meta: meta})
	case c.Info.CanResume():
		// Prefer session/resume over session/load when the agent supports
		// both: Switchworks already keeps the history, so replaying it
		// only to discard it wastes work.
		setup, err = c.ResumeSession(ctx, acp.LoadSessionRequest{SessionID: sessionID, Cwd: h.spec.Cwd, McpServers: h.mcpServers(), Meta: meta})
	case c.Info.AgentCapabilities.LoadSession:
		h.mu.Lock()
		h.replaying = true
		h.mu.Unlock()
		setup, err = c.LoadSession(ctx, acp.LoadSessionRequest{SessionID: sessionID, Cwd: h.spec.Cwd, McpServers: h.mcpServers(), Meta: meta})
		h.mu.Lock()
		h.replaying = false
		h.mu.Unlock()
	default:
		err = fmt.Errorf("%s cannot reopen sessions (no session/load or session/resume)", c.Info.AgentName())
	}
	if err != nil {
		_ = c.Kill()
		if resumed {
			return fmt.Errorf("reopen %s session %s: %w", h.a.cfg.Harness, sessionID, err)
		}
		return fmt.Errorf("%s session/new: %w", h.a.cfg.Harness, err)
	}
	if err := h.configure(ctx, c, setup); err != nil {
		_ = c.Kill()
		return err
	}
	h.mu.Lock()
	if h.closed {
		// Stopped (or the node shut down) while the agent was starting:
		// shutdown found no client to stop, so stop this one here.
		h.mu.Unlock()
		_ = c.Kill()
		return adapter.ErrClosed
	}
	h.c = c
	h.sessionID = setup.SessionID
	h.images = c.Info.AgentCapabilities.PromptCapabilities.Image
	h.agentName = c.Info.AgentName()
	h.setup = setup
	h.mu.Unlock()
	for _, w := range startWarns {
		h.a.cfg.Logf("%s: %s", h.a.cfg.Harness, w)
		h.emit(model.KindWarning, model.ErrorEvent{Message: w})
	}
	h.a.cfg.Logf("%s: session %s %s (pid %d, %s)", h.a.cfg.Harness, setup.SessionID,
		map[bool]string{true: "reopened", false: "started"}[resumed], c.Pid(), c.Info.AgentName())
	h.emit(model.KindSessionRegistered, model.SessionRegistered{
		NativeRef: h.Ref(), Cwd: h.spec.Cwd, Model: h.modelName, Provider: h.provider, Caps: h.Caps(), Resumed: resumed,
	})
	h.setStatus(model.StatusIdle, "")
	go h.watch(c)
	return nil
}

// configure applies provider, model, extra config options and approval mode to
// a new or reopened session. Provider, model and extra config failures are
// warnings: the session still works with the agent's own defaults. An approval
// policy stricter than never must hold, since the agent's default mode may run
// tools without asking: when it cannot be applied the session is refused. The
// one exception is a person's spawn on an agent with no session modes at all,
// where the agent's own configuration decides and the session gets a warning;
// a session an agent spawned (it has a cwd root, or ByAgent) is refused even
// then, as the child must not run with fewer approvals than its parent asked
// for.
func (h *handle) configure(ctx context.Context, c *acp.Client, s *acp.SessionSetup) error {
	var modeErr error
	warn := func(format string, args ...any) {
		msg := fmt.Sprintf(format, args...)
		h.a.cfg.Logf("%s: %s", h.a.cfg.Harness, msg)
		h.emit(model.KindWarning, model.ErrorEvent{Message: msg})
	}
	set := func(id, value string) {
		opts, err := c.SetConfigOption(ctx, s.SessionID, id, value)
		if err != nil {
			warn("could not set %s to %q: %v", id, value, err)
			return
		}
		if len(opts) > 0 {
			s.ConfigOptions = opts
		}
	}
	if h.spec.Provider != "" {
		if o := s.Option("provider"); o != nil {
			if o.Current() != h.spec.Provider {
				set("provider", h.spec.Provider)
			}
		} else {
			warn("%s has no provider option; set its provider in its own config or env", h.a.cfg.Harness)
		}
	}
	if h.spec.Model != "" {
		if o := s.Option("model"); o != nil {
			if o.Current() != h.spec.Model {
				set("model", h.spec.Model)
			}
		} else {
			warn("%s has no model option; set its model in its own config or env", h.a.cfg.Harness)
		}
	}
	if len(h.a.cfg.ConfigOptions) > 0 {
		keys := make([]string, 0, len(h.a.cfg.ConfigOptions))
		for k := range h.a.cfg.ConfigOptions {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			v := h.a.cfg.ConfigOptions[k]
			if v == "" {
				continue
			}
			if o := s.Option(k); o != nil {
				if o.Current() != v {
					set(k, v)
				}
			} else {
				warn("%s has no %s option", h.a.cfg.Harness, k)
			}
		}
	}
	h.mu.Lock()
	policy := h.spec.ApprovalPolicy // SetApprovalPolicy may change it
	h.mu.Unlock()
	hasModes := s.Modes != nil && len(s.Modes.AvailableModes) > 0 || s.Option("mode") != nil
	reqModes, available := h.modeCandidates(s, policy)
	if len(available) > 0 {
		applied, firstErr := h.applyModeCandidates(ctx, c, s, available)
		if applied == "" {
			modeErr = firstErr
		} else if h.a.cfg.ModesFor != nil && len(reqModes) > 0 && applied != reqModes[0] {
			if firstErr != nil {
				warn("could not set mode %q (%v); using %q", reqModes[0], firstErr, applied)
			} else {
				warn("mode %q is not available for this session; using %q", reqModes[0], applied)
			}
		}
	} else if len(reqModes) > 0 {
		modeErr = fmt.Errorf("no session mode matches approval policy %q", policy)
		if !hasModes {
			modeErr = fmt.Errorf("%s offers no session modes to apply approval policy %q with", h.a.cfg.Harness, policy)
		}
	}
	stricter := policy != "" && policy != "never"
	if h.a.cfg.PolicyStrict != nil {
		stricter = h.a.cfg.PolicyStrict(h.spec, policy)
	}
	switch {
	case modeErr == nil:
	case stricter && (h.spec.ByAgent || h.spec.CwdRoot != ""):
		return fmt.Errorf("%s: cannot apply approval policy %q to a session spawned by an agent: %w", h.a.cfg.Harness, policy, modeErr)
	case stricter && hasModes:
		return fmt.Errorf("%s: cannot apply approval policy %q (map it to one of the agent's modes with \"modes\" in node.json): %w",
			h.a.cfg.Harness, policy, modeErr)
	case stricter || hasModes:
		warn("%v; using the agent's default", modeErr)
	}
	if o := s.Option("model"); o != nil {
		h.modelName = o.Current()
	} else {
		h.modelName = h.spec.Model
	}
	if o := s.Option("provider"); o != nil {
		h.provider = o.Current()
	} else {
		h.provider = h.spec.Provider
	}
	return nil
}

// applyModeCandidates tries each candidate mode in order until one succeeds.
// It returns the applied mode id (and any error from an earlier rejected
// candidate) or ("", err) when none succeeded.
func (h *handle) applyModeCandidates(ctx context.Context, c *acp.Client, s *acp.SessionSetup, candidates []string) (string, error) {
	var firstErr error
	for _, mode := range candidates {
		if o := s.Option("mode"); o != nil {
			if o.Current() == mode {
				return mode, firstErr
			}
			opts, err := c.SetConfigOption(ctx, s.SessionID, "mode", mode)
			if err != nil {
				if firstErr == nil {
					firstErr = fmt.Errorf("could not set mode to %q: %w", mode, err)
				}
				continue
			}
			if len(opts) > 0 {
				s.ConfigOptions = opts
			}
			return mode, firstErr
		}
		if s.Modes != nil && s.Modes.CurrentModeID == mode {
			return mode, firstErr
		}
		if err := c.SetMode(ctx, s.SessionID, mode); err != nil {
			if firstErr == nil {
				firstErr = fmt.Errorf("could not set mode %q: %w", mode, err)
			}
			continue
		}
		if s.Modes != nil {
			s.Modes.CurrentModeID = mode
		}
		return mode, firstErr
	}
	return "", firstErr
}

// modeCandidates returns the requested candidate mode ids for policy p and the
// subset advertised by s, both in preference order.
func (h *handle) modeCandidates(s *acp.SessionSetup, p string) (requested, available []string) {
	has := func(id string) bool {
		if s.HasMode(id) {
			return true
		}
		if o := s.Option("mode"); o != nil {
			return o.Has(id)
		}
		return false
	}
	if h.a.cfg.ModesFor != nil {
		requested, _ = h.a.cfg.ModesFor(h.spec, p)
	} else if p != "" {
		if m, ok := h.a.cfg.Modes[p]; ok {
			requested = []string{m}
		} else {
			requested = defaultModes[p]
			if len(requested) == 0 {
				// Preserve error reporting for unknown policies.
				return []string{""}, nil
			}
		}
	}
	for _, m := range requested {
		if m != "" && has(m) {
			available = append(available, m)
		}
	}
	return requested, available
}

// modeFor picks the agent's mode for approval policy p.
func (h *handle) modeFor(s *acp.SessionSetup, p string) string {
	_, available := h.modeCandidates(s, p)
	if len(available) == 0 {
		return ""
	}
	return available[0]
}

// SetApprovalPolicy switches the session to the agent's mode for policy.
// With the agent not running, the policy applies when it next starts.
func (h *handle) SetApprovalPolicy(ctx context.Context, policy string) error {
	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		return adapter.ErrClosed
	}
	if h.a.cfg.ModesFor != nil {
		if _, allow := h.a.cfg.ModesFor(h.spec, policy); !allow {
			sb := h.spec.Sandbox
			h.mu.Unlock()
			if sb == "" {
				sb = "this"
			}
			return fmt.Errorf("%s: cannot change approval policy on a %s session", h.a.cfg.Harness, sb)
		}
	}
	c, sid, setup := h.c, h.sessionID, h.setup
	if c == nil || setup == nil {
		h.spec.ApprovalPolicy = policy
		h.mu.Unlock()
		return nil
	}
	reqModes, available := h.modeCandidates(setup, policy)
	useOption := setup.Option("mode") != nil
	h.mu.Unlock()
	if len(available) == 0 {
		return fmt.Errorf("%s has no session mode for approval policy %q", h.a.cfg.Harness, policy)
	}
	var applied string
	var opts []acp.ConfigOption
	var firstErr error
	for _, mode := range available {
		var err error
		if useOption {
			opts, err = c.SetConfigOption(ctx, sid, "mode", mode)
		} else {
			err = c.SetMode(ctx, sid, mode)
		}
		if err != nil {
			if firstErr == nil {
				firstErr = fmt.Errorf("%s: setting mode %q: %w", h.a.cfg.Harness, mode, err)
			}
			continue
		}
		applied = mode
		break
	}
	if applied == "" {
		return firstErr
	}
	if h.a.cfg.ModesFor != nil && len(reqModes) > 0 && applied != reqModes[0] {
		msg := fmt.Sprintf("mode %q is not available for this session; using %q", reqModes[0], applied)
		if firstErr != nil {
			msg = fmt.Sprintf("could not set mode %q (%v); using %q", reqModes[0], firstErr, applied)
		}
		h.a.cfg.Logf("%s: %s", h.a.cfg.Harness, msg)
		h.emit(model.KindWarning, model.ErrorEvent{Message: msg})
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	h.spec.ApprovalPolicy = policy
	if len(opts) > 0 {
		setup.ConfigOptions = opts
	} else if setup.Modes != nil {
		setup.Modes.CurrentModeID = applied
	}
	return nil
}

// watch handles the agent process exiting.
func (h *handle) watch(c *acp.Client) {
	<-c.Done()
	_ = c.Kill() // reap it if stdout closed first
	h.mu.Lock()
	if h.c != c {
		h.mu.Unlock()
		return
	}
	h.c = nil
	closed := h.closed
	sid := h.sessionID
	h.mu.Unlock()
	if closed {
		return
	}
	// A turn in flight fails through its own Prompt call returning.
	h.a.cfg.Logf("%s: agent for session %s exited; reopening", h.a.cfg.Harness, sid)
	h.setStatus(model.StatusError, h.a.cfg.Harness+" exited; reopening the session")
	backoff := time.Second
	for attempt := 0; attempt < 6; attempt++ {
		h.mu.Lock()
		closed = h.closed
		h.mu.Unlock()
		if closed {
			return
		}
		time.Sleep(backoff)
		ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
		err := h.open(ctx, sid)
		cancel()
		if err == nil {
			return
		}
		h.a.cfg.Logf("%s: reopen %s failed: %v", h.a.cfg.Harness, sid, err)
		if backoff < 30*time.Second {
			backoff *= 2
		}
	}
	h.setStatus(model.StatusError, h.a.cfg.Harness+" could not be restarted")
}

func (h *handle) client() (*acp.Client, string, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		return nil, "", adapter.ErrClosed
	}
	if h.c == nil {
		return nil, "", fmt.Errorf("%s is restarting", h.a.cfg.Harness)
	}
	return h.c, h.sessionID, nil
}

func imageBlocks(images []model.Attachment) []acp.ContentBlock {
	if len(images) == 0 {
		return nil
	}
	blocks := make([]acp.ContentBlock, 0, len(images))
	for _, im := range images {
		blocks = append(blocks, acp.ContentBlock{
			Type:     "image",
			Data:     base64.StdEncoding.EncodeToString(im.Data),
			MimeType: im.MIME,
		})
	}
	return blocks
}

// Deliver starts a turn, or steers an active turn when Config.SteerWithPrompt
// is enabled.
func (h *handle) Deliver(ctx context.Context, in adapter.Input, mode adapter.DeliveryMode) error {
	if mode == adapter.DeliverSteer {
		return h.deliverSteer(ctx, in)
	}
	if err := proc.CheckPinned(h.spec.CwdRoot, h.spec.Cwd); err != nil {
		return err
	}
	c, sid, err := h.client()
	if err != nil {
		return err
	}
	h.mu.Lock()
	if len(in.Images) > 0 && !h.images {
		name := h.agentName
		h.mu.Unlock()
		if name == "" {
			name = h.a.cfg.Harness
		}
		return fmt.Errorf("%w: %s does not advertise image prompts (promptCapabilities.image) in its ACP initialize response",
			adapter.ErrNoImages, name)
	}
	if h.turn != nil {
		h.mu.Unlock()
		return adapter.ErrBusy
	}
	t := &turnTrack{id: ulid.New(), start: time.Now(), inFlight: 1}
	h.turn = t
	h.tools = map[string]*toolState{}
	h.diffs = nil
	h.turnUsage = nil
	h.mu.Unlock()

	userItem := model.Item{TurnID: t.id, ItemID: t.id + "-user", ItemType: "userMessage",
		Raw: model.Marshal(map[string]any{"type": "userMessage", "content": adapter.UserContent(in)})}
	blocks := imageBlocks(in.Images)
	h.emit(model.KindTurnStarted, model.TurnStarted{TurnID: t.id})
	h.emit(model.KindItemStarted, userItem)
	h.emit(model.KindItemCompleted, userItem)
	h.setStatus(model.StatusActive, "")
	turn, err := c.Prompt(sid, in.Text, blocks...)
	if err != nil {
		h.mu.Lock()
		if h.turn == t {
			h.turn = nil
		}
		h.mu.Unlock()
		h.emit(model.KindTurnCompleted, model.TurnCompleted{TurnID: t.id, Status: "failed", Error: "send prompt: " + err.Error()})
		return fmt.Errorf("%s: %w", h.a.cfg.Harness, err) // the node keeps the message queued
	}
	h.mu.Lock()
	t.started = true
	h.mu.Unlock()
	go h.runPrompt(c, t, turn, false)
	return nil
}

// deliverSteer steers a running turn by sending a second concurrent
// session/prompt on the same session (as supported by agy acp 1.5.0+).
func (h *handle) deliverSteer(ctx context.Context, in adapter.Input) error {
	if !h.a.cfg.SteerWithPrompt {
		return adapter.ErrNotSupported
	}
	if err := proc.CheckPinned(h.spec.CwdRoot, h.spec.Cwd); err != nil {
		return err
	}
	c, sid, err := h.client()
	if err != nil {
		return err
	}
	h.mu.Lock()
	if len(in.Images) > 0 && !h.images {
		name := h.agentName
		h.mu.Unlock()
		if name == "" {
			name = h.a.cfg.Harness
		}
		return fmt.Errorf("%w: %s does not advertise image prompts (promptCapabilities.image) in its ACP initialize response",
			adapter.ErrNoImages, name)
	}
	t := h.turn
	if t == nil || !t.started || t.cancelling || t.ending {
		h.mu.Unlock()
		return adapter.ErrNotActive
	}
	// agy acp rejects concurrent prompts while paused on a permission or
	// question; return ErrBusy up front so the node queues cleanly without
	// disturbing the pending approval prompt.
	if len(h.approvals) > 0 || h.status == model.StatusWaitingApproval {
		h.mu.Unlock()
		return fmt.Errorf("%w: %s is waiting for an approval", adapter.ErrBusy, h.a.cfg.Harness)
	}
	t.inFlight++
	h.steerHolding++
	hook := h.beforeSteerPrompt
	h.mu.Unlock()

	if hook != nil {
		hook()
	}

	// Re-check turn state under wireMu -> mu so an Interrupt/shutdown/cancel
	// cannot send session/cancel before this prompt hits the wire.
	h.wireMu.Lock()
	h.mu.Lock()
	if h.closed || h.c != c || h.turn != t || t.cancelling || t.ending {
		closed := h.closed
		h.mu.Unlock()
		h.wireMu.Unlock()
		h.releaseSteerHold()
		h.dropSteer(c, t, false)
		if closed {
			return adapter.ErrClosed
		}
		return adapter.ErrNotActive
	}
	if len(h.approvals) > 0 || h.status == model.StatusWaitingApproval {
		h.mu.Unlock()
		h.wireMu.Unlock()
		h.releaseSteerHold()
		h.dropSteer(c, t, false)
		return fmt.Errorf("%w: %s is waiting for an approval", adapter.ErrBusy, h.a.cfg.Harness)
	}
	h.mu.Unlock()
	steerTurn, err := c.Prompt(sid, in.Text, imageBlocks(in.Images)...)
	h.wireMu.Unlock()
	if err != nil {
		h.releaseSteerHold()
		h.dropSteer(c, t, false)
		return fmt.Errorf("%s: %w", h.a.cfg.Harness, err)
	}

	type promptResult struct {
		resp *acp.PromptResponse
		err  error
	}
	resCh := make(chan promptResult, 1)
	go func() {
		resp, err := steerTurn.Wait(context.Background())
		resCh <- promptResult{resp: resp, err: err}
	}()

	timer := time.NewTimer(steerRejectWindow)
	defer timer.Stop()
	select {
	case r := <-resCh:
		if r.err != nil {
			h.releaseSteerHold()
			cancelling := h.dropSteer(c, t, true)
			if cancelling {
				return adapter.ErrNotActive
			}
			return fmt.Errorf("%s: %w", h.a.cfg.Harness, r.err)
		}
		h.emitSteerItem(t, in)
		h.releaseSteerHold()
		go h.finishPrompt(c, t, r.resp, nil, true)
		return nil
	case <-timer.C:
		h.emitSteerItem(t, in)
		h.releaseSteerHold()
		go func() {
			r := <-resCh
			h.finishPrompt(c, t, r.resp, r.err, true)
		}()
		return nil
	case <-ctx.Done():
		// The prompt is already on the wire and was not rejected: record it
		// on the turn and track its completion, while returning ctx.Err() so
		// the node treats delivery as unknown instead of sending it twice.
		h.emitSteerItem(t, in)
		h.releaseSteerHold()
		go func() {
			r := <-resCh
			h.finishPrompt(c, t, r.resp, r.err, true)
		}()
		return ctx.Err()
	}
}

// flushPreSteerHeld processes leading held updates that continue an
// already-streaming message or thought (matching messageId) so the steered
// userMessage does not split an in-flight sentence mid-word.
func (h *handle) flushPreSteerHeld() {
	for {
		h.mu.Lock()
		if len(h.heldUpdates) == 0 {
			h.mu.Unlock()
			return
		}
		var msgID, thoughtID string
		if h.msg != nil {
			msgID = h.msg.acpID
		}
		if h.thought != nil {
			thoughtID = h.thought.acpID
		}
		if msgID == "" && thoughtID == "" {
			h.mu.Unlock()
			return
		}
		var u acp.Update
		if json.Unmarshal(h.heldUpdates[0].Update, &u) != nil {
			h.mu.Unlock()
			return
		}
		match := (u.SessionUpdate == acp.UpdateAgentMessageChunk && msgID != "" && u.MessageID == msgID) ||
			(u.SessionUpdate == acp.UpdateAgentThoughtChunk && thoughtID != "" && u.MessageID == thoughtID)
		if !match {
			h.mu.Unlock()
			return
		}
		n := h.heldUpdates[0]
		h.heldUpdates = h.heldUpdates[1:]
		h.mu.Unlock()
		h.processUpdate(n)
	}
}

// emitSteerItem flushes any pre-steer streamed text and records the steered
// userMessage item on the active turn.
func (h *handle) emitSteerItem(t *turnTrack, in adapter.Input) {
	h.flushPreSteerHeld()
	h.flushText()
	h.mu.Lock()
	t.steerSeq++
	seq := t.steerSeq
	h.mu.Unlock()
	item := model.Item{
		TurnID:   t.id,
		ItemID:   fmt.Sprintf("%s-steer-%d", t.id, seq),
		ItemType: "userMessage",
		Raw:      model.Marshal(map[string]any{"type": "userMessage", "content": adapter.UserContent(in)}),
	}
	h.emit(model.KindItemStarted, item)
	h.emit(model.KindItemCompleted, item)
}

// releaseSteerHold releases one steer's update hold and, when no other steer
// is still inside steerRejectWindow, drains buffered session/update events in
// arrival order before returning.
func (h *handle) releaseSteerHold() {
	for {
		h.mu.Lock()
		if h.steerHolding > 1 {
			h.steerHolding--
			h.mu.Unlock()
			return
		}
		if len(h.heldUpdates) == 0 {
			if h.steerHolding > 0 {
				h.steerHolding--
			}
			h.mu.Unlock()
			return
		}
		batch := h.heldUpdates
		h.heldUpdates = nil
		h.mu.Unlock()
		for _, n := range batch {
			h.processUpdate(n)
		}
	}
}

// dropSteer releases the slot reserved for a rejected steer without tainting
// the active turn's status. When markInterrupted is true and the turn is being
// cancelled (the prompt had already been written before cancel), the turn's
// status is raised to "interrupted". If the initial prompt already finished
// while the steer was being rejected, it finalizes the turn now.
func (h *handle) dropSteer(c *acp.Client, t *turnTrack, markInterrupted bool) bool {
	h.mu.Lock()
	cancelling := t.cancelling
	if markInterrupted && cancelling && (!t.hasResult || statusRank("interrupted") > statusRank(t.status)) {
		t.hasResult = true
		t.status = "interrupted"
		t.errText = ""
	}
	t.inFlight--
	done := t.inFlight == 0 && !t.ending
	if done {
		t.ending = true
	}
	h.mu.Unlock()
	if done {
		h.finalizeTurn(c, t)
	}
	return cancelling
}

func (h *handle) runPrompt(c *acp.Client, t *turnTrack, turn *acp.Turn, isSteer bool) {
	resp, err := turn.Wait(context.Background())
	h.finishPrompt(c, t, resp, err, isSteer)
}

func (h *handle) finishPrompt(c *acp.Client, t *turnTrack, resp *acp.PromptResponse, err error, isSteer bool) {
	if err != nil && isSteer && isSteerWaitErr(err) {
		h.mu.Lock()
		keepGoing := t.inFlight > 1 || t.hasResult
		if keepGoing {
			t.inFlight--
			done := t.inFlight == 0 && !t.ending
			if done {
				t.ending = true
			}
			h.mu.Unlock()
			h.emit(model.KindWarning, model.ErrorEvent{
				TurnID:  t.id,
				Message: "steered message was rejected while waiting for an approval or question: " + formatPromptErr(err),
			})
			if done {
				h.finalizeTurn(c, t)
			}
			return
		}
		h.mu.Unlock()
	}

	var status, errText string
	var harnessExited bool
	var u *acp.Usage

	h.mu.Lock()
	cancelling := t.cancelling
	switch {
	case err != nil && cancelling:
		status = "interrupted"
	case errors.Is(err, jsonrpc.ErrClosed):
		status, errText, harnessExited = "failed", h.a.cfg.Harness+" exited during the turn", true
	case err != nil:
		status, errText = "failed", formatPromptErr(err)
	case resp != nil:
		t.anyOK = true
		status, errText = mapStop(resp.StopReason)
		u = resp.Usage
		if u == nil {
			u = antigravityTurnUsage(resp.Meta)
		}
	default:
		t.anyOK = true
		status = "completed"
	}

	if !t.hasResult || statusRank(status) > statusRank(t.status) {
		t.hasResult = true
		t.status = status
		t.errText = errText
		t.harnessExited = harnessExited
	} else if status == "failed" && harnessExited && !t.harnessExited {
		t.harnessExited = true
		if t.errText == "" {
			t.errText = errText
		}
	}
	if u != nil {
		t.promptUsages = append(t.promptUsages, cloneACPUsage(u))
	}
	t.inFlight--
	done := t.inFlight == 0 && !t.ending
	if done {
		t.ending = true
	}
	h.mu.Unlock()
	if done {
		h.finalizeTurn(c, t)
	}
}

func (h *handle) finalizeTurn(c *acp.Client, t *turnTrack) {
	h.flushText()
	h.finishTools(t.id)
	h.clearApprovals(c, "cleared")

	h.mu.Lock()
	diffs := h.diffs
	h.diffs = nil
	streamedUsage := h.turnUsage
	h.turnUsage = nil
	status := t.status
	errText := t.errText
	harnessExited := t.harnessExited
	anyOK := t.anyOK
	promptUsages := t.promptUsages
	t.promptUsages = nil
	h.mu.Unlock()

	if status == "" {
		status = "completed"
	}
	if len(diffs) > 0 {
		h.emit(model.KindTurnDiff, model.TurnDiff{TurnID: t.id, Diff: strings.Join(diffs, "")})
	}
	tc := model.TurnCompleted{
		TurnID:        t.id,
		Status:        status,
		Error:         errText,
		HarnessExited: harnessExited,
		DurationMs:    time.Since(t.start).Milliseconds(),
	}
	usage := resolveTurnUsage(promptUsages, streamedUsage)
	switch {
	case usage != nil:
		h.usage(t.id, usage)
	case anyOK:
		h.usage(t.id, streamedUsage)
	default:
		// A failed or interrupted turn used tokens too; goose's accumulated
		// usage, or Antigravity's streamed turnUsage, has them.
		h.mu.Lock()
		grew := h.gooseAcc != nil && (h.gooseSent == nil || *h.gooseAcc != *h.gooseSent)
		h.mu.Unlock()
		if grew {
			h.usage(t.id, nil)
		} else if streamedUsage != nil {
			h.usage(t.id, streamedUsage)
		}
	}
	h.mu.Lock()
	if h.turn == t {
		h.turn = nil
	}
	closed := h.closed
	h.mu.Unlock()
	alive := true
	select {
	case <-c.Done():
		alive = false // watch reports the exit and reopens the session
	default:
	}
	h.emit(model.KindTurnCompleted, tc)
	if !closed && alive {
		h.setStatus(model.StatusIdle, "")
	}
}

func formatPromptErr(err error) string {
	var rpcErr *jsonrpc.Error
	if errors.As(err, &rpcErr) {
		msg := rpcErr.Message
		if d := errData(rpcErr.Data); d != "" {
			msg += ": " + d
		}
		return msg
	}
	return err.Error()
}

// isSteerWaitErr reports whether err is agy acp's rejection of a concurrent
// prompt while the running prompt is paused on a permission or question.
func isSteerWaitErr(err error) bool {
	var rpcErr *jsonrpc.Error
	if !errors.As(err, &rpcErr) {
		return false
	}
	msg := strings.ToLower(rpcErr.Message)
	return strings.Contains(msg, "waiting for a permission") ||
		strings.Contains(msg, "waiting for a question") ||
		(strings.Contains(msg, "can't add this prompt") && strings.Contains(msg, "waiting"))
}

func statusRank(s string) int {
	switch s {
	case "failed":
		return 3
	case "interrupted":
		return 2
	case "completed":
		return 1
	default:
		return 0
	}
}

func cloneACPUsage(u *acp.Usage) *acp.Usage {
	if u == nil {
		return nil
	}
	cp := *u
	if u.ThoughtTokens != nil {
		v := *u.ThoughtTokens
		cp.ThoughtTokens = &v
	}
	if u.CachedReadTokens != nil {
		v := *u.CachedReadTokens
		cp.CachedReadTokens = &v
	}
	return &cp
}

func sameInt64Ptr(a, b *int64) bool {
	if a == nil && b == nil {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	return *a == *b
}

func sameACPUsage(a, b *acp.Usage) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.TotalTokens == b.TotalTokens && a.InputTokens == b.InputTokens && a.OutputTokens == b.OutputTokens &&
		sameInt64Ptr(a.ThoughtTokens, b.ThoughtTokens) && sameInt64Ptr(a.CachedReadTokens, b.CachedReadTokens)
}

func acpTotalTokens(u *acp.Usage) int64 {
	if u == nil {
		return 0
	}
	if u.TotalTokens != 0 {
		return u.TotalTokens
	}
	return u.InputTokens + u.OutputTokens
}

func acpToModelUsage(u *acp.Usage) model.Usage {
	if u == nil {
		return model.Usage{}
	}
	rep := model.Usage{InputTokens: u.InputTokens, OutputTokens: u.OutputTokens, TotalTokens: acpTotalTokens(u)}
	if u.CachedReadTokens != nil {
		rep.CachedInputTokens = *u.CachedReadTokens
	}
	if u.ThoughtTokens != nil {
		rep.ReasoningTokens = *u.ThoughtTokens
	}
	return rep
}

func addInt64Ptr(a, b *int64) *int64 {
	if a == nil && b == nil {
		return nil
	}
	var sum int64
	if a != nil {
		sum += *a
	}
	if b != nil {
		sum += *b
	}
	return &sum
}

func addACPUsage(a, b *acp.Usage) *acp.Usage {
	if a == nil {
		return cloneACPUsage(b)
	}
	if b == nil {
		return cloneACPUsage(a)
	}
	return &acp.Usage{
		TotalTokens:      acpTotalTokens(a) + acpTotalTokens(b),
		InputTokens:      a.InputTokens + b.InputTokens,
		OutputTokens:     a.OutputTokens + b.OutputTokens,
		ThoughtTokens:    addInt64Ptr(a.ThoughtTokens, b.ThoughtTokens),
		CachedReadTokens: addInt64Ptr(a.CachedReadTokens, b.CachedReadTokens),
	}
}

// resolveTurnUsage combines usage reports from overlapping session/prompt RPCs
// within one steered turn once all prompts and updates have settled, avoiding
// double-counting duplicate or cumulative turnUsage reports.
func resolveTurnUsage(reports []*acp.Usage, streamed *acp.Usage) *acp.Usage {
	if streamed != nil && len(reports) > 0 {
		sm := acpToModelUsage(streamed)
		allCovered := true
		for _, r := range reports {
			if r != nil && !covers(sm, acpToModelUsage(r)) {
				allCovered = false
				break
			}
		}
		if allCovered {
			return cloneACPUsage(streamed)
		}
	}
	var total *acp.Usage
	var seen []*acp.Usage
	for _, r := range reports {
		if r == nil {
			continue
		}
		dup := false
		for _, s := range seen {
			if sameACPUsage(s, r) {
				dup = true
				break
			}
		}
		if dup {
			continue
		}
		seen = append(seen, r)
		total = addACPUsage(total, r)
	}
	return total
}

func mapStop(r string) (status, errText string) {
	switch r {
	case acp.StopEndTurn, "":
		return "completed", ""
	case acp.StopCancelled:
		return "interrupted", ""
	case acp.StopMaxTokens:
		return "failed", "the model hit its output token limit"
	case acp.StopMaxTurnRequests:
		return "failed", "the agent hit its limit of model requests for one turn"
	case acp.StopRefusal:
		return "failed", "the model refused to continue"
	}
	return "failed", "stop reason " + r
}

// antigravityTurnUsage extracts _meta.antigravity.turnUsage, which agy acp
// 1.6+ streams in usage_update notifications (and may attach to prompt
// responses) using the ACP Usage schema.
func antigravityTurnUsage(meta json.RawMessage) *acp.Usage {
	if len(meta) == 0 {
		return nil
	}
	var m struct {
		Antigravity struct {
			TurnUsage *acp.Usage `json:"turnUsage"`
		} `json:"antigravity"`
	}
	if json.Unmarshal(meta, &m) != nil || m.Antigravity.TurnUsage == nil {
		return nil
	}
	u := m.Antigravity.TurnUsage
	if u.TotalTokens == 0 && u.InputTokens == 0 && u.OutputTokens == 0 {
		return nil
	}
	return u
}

// usage turns the agent's report into a Switchworks usage event. The spec
// says the figures are cumulative for the session; some agents report
// something else. Goose 1.55 reports its last model request (the context
// in use), not the turn's sum; its accumulated session usage comes in its
// _goose/unstable/session/update notification (OnGooseUpdate), which is
// used whenever goose sends it. Without it, goose's report is taken as is
// and a multi-request turn counts only its final request. Antigravity ACP
// Server reports per-turn usage (not cumulative across turns), so it is
// also taken as is. For other agents a report is taken as cumulative (the
// previous one subtracted) only when no field shrank; otherwise it is this
// turn's own. Total counts from this agent process only (it restarts from
// zero when the session is reopened); the coordinator keeps the session's
// running sum.
func (h *handle) usage(turnID string, u *acp.Usage) {
	var rep model.Usage
	if u != nil {
		rep = acpToModelUsage(u)
	}
	h.mu.Lock()
	// goose may leave the prompt response's usage out; its accumulated
	// figures still count.
	if acc := h.gooseAcc; acc != nil {
		// goose's accumulated usage: the whole session's, all requests.
		// Total continues across reopens, which the coordinator expects
		// of a Total that only grows.
		last := rep
		if sent := h.gooseSent; sent != nil && covers(*acc, *sent) {
			last = model.Usage{InputTokens: acc.InputTokens - sent.InputTokens,
				OutputTokens: acc.OutputTokens - sent.OutputTokens, TotalTokens: acc.TotalTokens - sent.TotalTokens}
		}
		cur := *acc
		h.gooseSent = &cur
		if u != nil {
			h.lastRep = &rep
		}
		h.total = cur
		ev := model.UsageEvent{TurnID: turnID, Model: h.modelName, Provider: h.provider, Last: last, Total: cur, ContextWindow: h.ctxWindow}
		h.mu.Unlock()
		h.emit(model.KindUsage, ev)
		return
	}
	if u == nil {
		h.mu.Unlock()
		return
	}
	last := rep
	if p := h.lastRep; p != nil && !reportsPerTurn(h.agentName) {
		// A field the agent left out this time is unknown, not zero: as a
		// cumulative report it keeps its last value, so leaving it out
		// cannot make the report look like a reset.
		cum := rep
		if u.CachedReadTokens == nil {
			cum.CachedInputTokens = p.CachedInputTokens
		}
		if u.ThoughtTokens == nil {
			cum.ReasoningTokens = p.ReasoningTokens
		}
		if cum.TotalTokens > p.TotalTokens && covers(cum, *p) {
			last = model.Usage{
				InputTokens: cum.InputTokens - p.InputTokens, CachedInputTokens: cum.CachedInputTokens - p.CachedInputTokens,
				OutputTokens: cum.OutputTokens - p.OutputTokens, ReasoningTokens: cum.ReasoningTokens - p.ReasoningTokens,
				TotalTokens: cum.TotalTokens - p.TotalTokens,
			}
			rep = cum
		}
	}
	h.lastRep = &rep
	restarted := h.total == (model.Usage{}) // this handle's first report
	h.total.InputTokens += last.InputTokens
	h.total.CachedInputTokens += last.CachedInputTokens
	h.total.OutputTokens += last.OutputTokens
	h.total.ReasoningTokens += last.ReasoningTokens
	h.total.TotalTokens += last.TotalTokens
	ev := model.UsageEvent{TurnID: turnID, Model: h.modelName, Provider: h.provider, Last: last, Total: h.total,
		ContextWindow: h.ctxWindow, Restarted: restarted}
	h.mu.Unlock()
	h.emit(model.KindUsage, ev)
}

// OnGooseUpdate reads goose's accumulated session usage, sent after
// session/new and session/load, after each model request and at the end of
// each turn.
func (h *handle) OnGooseUpdate(n acp.GooseSessionNotification) {
	var u acp.GooseUsageUpdate
	if json.Unmarshal(n.Update, &u) != nil || u.SessionUpdate != acp.GooseUpdateUsage {
		return
	}
	acc := model.Usage{InputTokens: u.AccumulatedInputTokens, OutputTokens: u.AccumulatedOutputTokens,
		TotalTokens: u.AccumulatedInputTokens + u.AccumulatedOutputTokens}
	h.mu.Lock()
	defer h.mu.Unlock()
	if n.SessionID != h.sessionID && h.sessionID != "" {
		return
	}
	h.gooseAcc = &acc
	if h.gooseSent == nil {
		base := acc
		h.gooseSent = &base
	}
	if u.ContextLimit > 0 {
		h.ctxWindow = u.ContextLimit
	}
}

// reportsPerTurn reports whether the agent's PromptResponse usage is scoped
// to the single prompt/request (never cumulative across turns), so it must
// not be differenced against the previous turn: goose (last model request)
// and Antigravity ACP Server (per-prompt total).
func reportsPerTurn(agentName string) bool {
	name, _, _ := strings.Cut(strings.ToLower(agentName), " ")
	return name == "goose" || name == "antigravity"
}

// covers reports whether every field of a is at least b's: only then can a
// be a later cumulative report than b.
func covers(a, b model.Usage) bool {
	return a.InputTokens >= b.InputTokens && a.CachedInputTokens >= b.CachedInputTokens &&
		a.OutputTokens >= b.OutputTokens && a.ReasoningTokens >= b.ReasoningTokens &&
		a.TotalTokens >= b.TotalTokens
}

// Interrupt cancels the running turn. Pending permission prompts are
// answered "cancelled", as the protocol requires. An agent that does not
// end the turn within cancelGrace is killed and the session reopened.
func (h *handle) Interrupt(ctx context.Context) error {
	h.wireMu.Lock()
	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		h.wireMu.Unlock()
		return adapter.ErrClosed
	}
	c, sid := h.c, h.sessionID
	if c == nil {
		h.mu.Unlock()
		h.wireMu.Unlock()
		return fmt.Errorf("%s is restarting", h.a.cfg.Harness)
	}
	t := h.turn
	if t != nil && !t.ending {
		t.cancelling = true
	} else {
		t = nil
	}
	h.mu.Unlock()
	if t == nil {
		h.wireMu.Unlock()
		return adapter.ErrNotActive
	}
	cleared := h.cancelApprovals(c)
	err := c.Cancel(sid)
	h.wireMu.Unlock()
	for _, aid := range cleared {
		h.emit(model.KindApprovalResolved, model.ApprovalResolved{ApprovalID: aid, Decision: "cancel"})
	}
	if err != nil {
		return err
	}
	grace := cancelGrace
	go func() {
		time.Sleep(grace)
		h.mu.Lock()
		stuck := h.turn == t && h.c == c
		h.mu.Unlock()
		if stuck {
			h.a.cfg.Logf("%s: session %s ignored session/cancel; restarting the agent", h.a.cfg.Harness, sid)
			_ = c.Kill()
		}
	}()
	return nil
}

// Stop ends management: cancels any turn, closes the session if the agent
// supports it, and stops the agent process. The agent keeps its history.
func (h *handle) Stop(ctx context.Context) error {
	h.shutdown(true)
	return nil
}

// shutdown stops the agent. stop (a user's Stop) also closes the session
// and reports it stopped; a node shutdown leaves it to be reopened.
func (h *handle) shutdown(stop bool) {
	h.wireMu.Lock()
	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		h.wireMu.Unlock()
		return
	}
	h.closed = true
	c, sid, active := h.c, h.sessionID, h.turn != nil
	if h.turn != nil {
		h.turn.cancelling = true
	}
	h.mu.Unlock()
	var cleared []string
	if c != nil {
		cleared = h.cancelApprovals(c)
		if active {
			_ = c.Cancel(sid)
		}
	}
	h.wireMu.Unlock()
	for _, aid := range cleared {
		h.emit(model.KindApprovalResolved, model.ApprovalResolved{ApprovalID: aid, Decision: "cancel"})
	}
	if c != nil {
		if stop && c.Info.CanClose() {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			_ = c.CloseSession(ctx, sid)
			cancel()
		}
		_ = c.Close()
	}
	h.a.remove(h)
	if stop {
		h.setStatus(model.StatusStopped, "")
	}
}

// --- approvals ---

// Decision names map onto ACP permission option kinds, keeping Codex's
// vocabulary where it fits so the UI and CLI need no special cases.
var decisionForKind = map[string]string{
	acp.AllowOnce:    "accept",
	acp.AllowAlways:  "acceptForSession",
	acp.RejectOnce:   "decline",
	acp.RejectAlways: "declineAlways",
}

// DecisionCancel declines and cancels the whole turn.
const DecisionCancel = "cancel"

func (h *handle) OnPermission(id json.RawMessage, req acp.RequestPermissionRequest) {
	h.mu.Lock()
	c := h.c
	t := h.turn
	if t == nil || t.cancelling || t.ending {
		// No turn to ask for (it ended, or is being cancelled and its
		// prompts were already answered): nobody would see this request,
		// and the agent would wait on it, so answer it now.
		h.mu.Unlock()
		if c != nil {
			_ = c.Permit(id, acp.PermissionOutcome{Outcome: "cancelled"})
		}
		return
	}
	turnID := t.id
	ts := h.toolLocked(req.ToolCall.ToolCallID, turnID)
	ts.merge(req.ToolCall.ToolCallFields, req.ToolCall.ToolContent())
	ts.mergeMeta(req.ToolCall.Meta)
	ts.mergeMeta(req.Meta)
	cl := ts.classify()
	info := ts.info(cl)
	reviewReason := ts.reviewReason
	startItem := !ts.started
	ts.started = true
	item := ts.item()
	h.mu.Unlock()
	if c == nil {
		return
	}
	if startItem {
		h.emit(model.KindItemStarted, item)
	}
	pickOption := func(kinds ...string) (string, bool) {
		for _, kind := range kinds {
			for _, o := range req.Options {
				if o.Kind == kind {
					return o.OptionID, true
				}
			}
		}
		return "", false
	}
	// The fleet tools are approved automatically, as for Codex: Switchworks
	// applies its own guards to fleet operations, and an agent waiting on
	// a person to approve fleet_reply would stall agent-to-agent traffic.
	if m := h.spec.MCP; m != nil && cl.itemType == "mcpToolCall" && cl.server == m.Name {
		if optID, ok := pickOption(acp.AllowOnce, acp.AllowAlways); ok {
			_ = c.Permit(id, acp.PermissionOutcome{Outcome: "selected", OptionID: optID})
			return
		}
	}
	if h.a.cfg.PermissionCheck != nil {
		action, reason := h.a.cfg.PermissionCheck(h.spec, info)
		switch action {
		case PermissionAllow:
			if optID, ok := pickOption(acp.AllowOnce, acp.AllowAlways); ok {
				_ = c.Permit(id, acp.PermissionOutcome{Outcome: "selected", OptionID: optID})
				return
			}
		case PermissionDeny:
			if optID, ok := pickOption(acp.RejectOnce, acp.RejectAlways); ok {
				_ = c.Permit(id, acp.PermissionOutcome{Outcome: "selected", OptionID: optID})
			} else {
				_ = c.Permit(id, acp.PermissionOutcome{Outcome: "cancelled"})
			}
			if reason != "" {
				h.emit(model.KindWarning, model.ErrorEvent{TurnID: turnID, Message: reason})
			}
			return
		}
	}
	aid := ulid.New()
	decisions, byDecided := decisionsFor(req.Options)
	p := &pendingPerm{rpcID: append(json.RawMessage(nil), id...), turnID: turnID, byDecided: byDecided}
	ar := model.ApprovalRequested{ApprovalID: aid, TurnID: turnID, ItemID: ts.itemID, Decisions: decisions, Cwd: h.spec.Cwd}
	switch cl.itemType {
	case "commandExecution":
		ar.Kind, ar.Command, ar.Reason = "command", cl.command, reviewReason
	case "fileChange":
		ar.Kind, ar.Command = "file_change", ts.title
		quoted := make([]string, len(cl.paths))
		for i, p := range cl.paths {
			quoted[i] = printable(p) // the model picks paths; keep them on one line
		}
		ar.Reason = strings.Join(quoted, ", ")
		if reviewReason != "" {
			if ar.Reason != "" {
				ar.Reason += " — " + reviewReason
			} else {
				ar.Reason = reviewReason
			}
		}
	default:
		ar.Kind, ar.Command, ar.Reason = "tool", ts.title, reviewReason
	}
	if ar.Command == "" {
		ar.Command = ts.title
	}
	h.mu.Lock()
	if h.turn != t || t.cancelling || t.ending {
		// The turn ended or was cancelled meanwhile, and its prompts
		// were answered without this one.
		h.mu.Unlock()
		_ = c.Permit(id, acp.PermissionOutcome{Outcome: "cancelled"})
		return
	}
	h.approvals[aid] = p
	waiting := h.status != model.StatusWaitingApproval
	h.status = model.StatusWaitingApproval
	h.mu.Unlock()
	h.emit(model.KindApprovalRequested, ar)
	if waiting {
		h.emit(model.KindSessionStatus, model.SessionStatus{Status: model.StatusWaitingApproval})
	}
}

// decisionsFor names the decisions a permission request offers, with the
// option each selects, then cancel. An option of an unknown kind, or a
// second one of a kind, is offered as "option:<its id>", so no option id
// can pose as accept, decline or cancel, nor two options share a name.
func decisionsFor(options []acp.PermissionOption) ([]string, map[string]string) {
	byDecided := map[string]string{}
	var decisions []string
	for _, o := range options {
		d := decisionForKind[o.Kind]
		if _, taken := byDecided[d]; d == "" || taken {
			d = "option:" + printable(o.OptionID)
			for n := 2; ; n++ {
				if _, taken := byDecided[d]; !taken {
					break
				}
				d = fmt.Sprintf("option:%s#%d", printable(o.OptionID), n)
			}
		}
		byDecided[d] = o.OptionID
		decisions = append(decisions, d)
	}
	return append(decisions, DecisionCancel), byDecided
}

// Resolve answers a pending permission request.
func (h *handle) Resolve(ctx context.Context, approvalID, decision string) error {
	if decision == DecisionCancel {
		h.wireMu.Lock()
	}
	c, sid, err := h.client()
	if err != nil {
		if decision == DecisionCancel {
			h.wireMu.Unlock()
		}
		return err
	}
	h.mu.Lock()
	p, ok := h.approvals[approvalID]
	if !ok {
		h.mu.Unlock()
		if decision == DecisionCancel {
			h.wireMu.Unlock()
		}
		return adapter.ErrUnknown
	}
	optionID := p.byDecided[decision]
	if decision != DecisionCancel && optionID == "" {
		offered := make([]string, 0, len(p.byDecided)+1)
		for d := range p.byDecided {
			offered = append(offered, d)
		}
		sort.Strings(offered)
		h.mu.Unlock()
		return fmt.Errorf("decision %q not offered for this prompt (offered: %v, cancel)", decision, offered)
	}
	delete(h.approvals, approvalID)
	if decision == DecisionCancel && h.turn != nil && h.turn.id == p.turnID {
		h.turn.cancelling = true
	}
	h.mu.Unlock()

	if decision == DecisionCancel {
		err = c.Permit(p.rpcID, acp.PermissionOutcome{Outcome: "cancelled"})
		cleared := h.cancelApprovals(c)
		_ = c.Cancel(sid)
		h.wireMu.Unlock()
		for _, aid := range cleared {
			h.emit(model.KindApprovalResolved, model.ApprovalResolved{ApprovalID: aid, Decision: "cancel"})
		}
	} else {
		err = c.Permit(p.rpcID, acp.PermissionOutcome{Outcome: "selected", OptionID: optionID})
	}
	if err != nil {
		return err
	}
	h.emit(model.KindApprovalResolved, model.ApprovalResolved{ApprovalID: approvalID, Decision: decision})
	// Back to active once nothing is left to answer, checked and set under
	// one lock: a turn that has ended meanwhile has set idle, which stays.
	// A cancelled turn stays waiting until it ends.
	h.mu.Lock()
	resume := decision != DecisionCancel && len(h.approvals) == 0 && h.turn != nil &&
		!h.turn.cancelling && !h.turn.ending && h.status == model.StatusWaitingApproval
	if resume {
		h.status = model.StatusActive
	}
	h.mu.Unlock()
	if resume {
		h.emit(model.KindSessionStatus, model.SessionStatus{Status: model.StatusActive})
	}
	return nil
}

// cancelApprovals drains every pending permission request and replies
// "cancelled" to the agent, returning their ids so callers can emit
// KindApprovalResolved after releasing any locks.
func (h *handle) cancelApprovals(c *acp.Client) []string {
	h.mu.Lock()
	ps := h.approvals
	h.approvals = map[string]*pendingPerm{}
	h.mu.Unlock()
	ids := make([]string, 0, len(ps))
	for aid := range ps {
		ids = append(ids, aid)
	}
	sort.Strings(ids)
	for _, aid := range ids {
		if c != nil {
			_ = c.Permit(ps[aid].rpcID, acp.PermissionOutcome{Outcome: "cancelled"})
		}
	}
	return ids
}

// clearApprovals answers every pending permission request "cancelled".
func (h *handle) clearApprovals(c *acp.Client, decision string) {
	for _, aid := range h.cancelApprovals(c) {
		h.emit(model.KindApprovalResolved, model.ApprovalResolved{ApprovalID: aid, Decision: decision})
	}
}

// --- session/update ---

func (h *handle) OnUpdate(n acp.SessionNotification) {
	h.mu.Lock()
	if h.replaying {
		h.mu.Unlock()
		return
	}
	if h.steerHolding > 0 {
		h.heldUpdates = append(h.heldUpdates, n)
		h.mu.Unlock()
		return
	}
	h.mu.Unlock()
	h.processUpdate(n)
}

func (h *handle) processUpdate(n acp.SessionNotification) {
	var u acp.Update
	if err := json.Unmarshal(n.Update, &u); err != nil {
		return
	}
	h.mu.Lock()
	if h.replaying {
		h.mu.Unlock()
		return
	}
	turnID := h.turnIDLocked()
	h.mu.Unlock()

	switch u.SessionUpdate {
	case acp.UpdateAgentMessageChunk:
		h.chunk(&h.msg, "agentMessage", turnID, u.MessageID, u.Text(), true)
	case acp.UpdateAgentThoughtChunk:
		h.chunk(&h.thought, "reasoning", turnID, u.MessageID, u.Text(), false)
	case acp.UpdateToolCall, acp.UpdateToolCallUpdate:
		h.flushText()
		h.tool(turnID, u)
	case acp.UpdatePlan:
		h.flushText()
		entries := u.Entries
		if entries == nil {
			entries = []acp.PlanEntry{}
		}
		h.emit(model.KindItemCompleted, model.Item{TurnID: turnID, ItemID: ulid.New(), ItemType: "plan",
			Raw: model.Marshal(map[string]any{"type": "plan", "entries": entries})})
	case acp.UpdateUsage:
		tu := antigravityTurnUsage(u.Meta)
		if u.Size != nil || tu != nil {
			h.mu.Lock()
			if u.Size != nil {
				h.ctxWindow = *u.Size
			}
			if tu != nil {
				h.turnUsage = tu
			}
			h.mu.Unlock()
		}
	case acp.UpdateNotice:
		msg := u.Title
		text := ""
		if msg != nil {
			text = *msg
		}
		if u.Description != "" {
			text += ": " + u.Description
		}
		kind := model.KindWarning
		if u.Severity == "error" {
			kind = model.KindError
		}
		h.emit(kind, model.ErrorEvent{TurnID: turnID, Message: text})
	case acp.UpdateCompaction:
		h.emit(model.KindWarning, model.ErrorEvent{TurnID: turnID, Message: h.a.cfg.Harness + " compacted the conversation context"})
	}
}

// chunk appends streamed text to the current message or thought item,
// starting a new item when the agent's message id changes.
func (h *handle) chunk(slot **textItem, itemType, turnID, acpID, text string, stream bool) {
	if text == "" {
		return
	}
	h.mu.Lock()
	cur := *slot
	var done *textItem
	if cur != nil && acpID != "" && cur.acpID != "" && cur.acpID != acpID {
		done, cur = cur, nil
	}
	started := false
	if cur == nil {
		cur = &textItem{id: ulid.New(), acpID: acpID, turnID: turnID}
		*slot = cur
		started = true
	}
	cur.text.WriteString(text)
	h.mu.Unlock()
	if done != nil {
		h.completeText(done, itemType)
	}
	if started {
		h.emit(model.KindItemStarted, model.Item{TurnID: turnID, ItemID: cur.id, ItemType: itemType})
	}
	if stream {
		h.emit(model.KindItemDelta, model.ItemDelta{TurnID: turnID, ItemID: cur.id, Text: text})
	}
}

func (h *handle) completeText(t *textItem, itemType string) {
	text := t.text.String()
	h.emit(model.KindItemCompleted, model.Item{TurnID: t.turnID, ItemID: t.id, ItemType: itemType, Text: text,
		Raw: model.Marshal(map[string]any{"type": itemType, "text": text})})
}

// flushText completes the streamed message and thought items.
func (h *handle) flushText() {
	h.mu.Lock()
	m, t := h.msg, h.thought
	h.msg, h.thought = nil, nil
	h.mu.Unlock()
	if t != nil {
		h.completeText(t, "reasoning")
	}
	if m != nil {
		h.completeText(m, "agentMessage")
	}
}

func (h *handle) toolLocked(id, turnID string) *toolState {
	ts := h.tools[id]
	if ts == nil {
		fleet := ""
		if h.spec.MCP != nil {
			fleet = h.spec.MCP.Name
		}
		ts = &toolState{id: id, itemID: "tool-" + id, turnID: turnID, fleetServer: fleet}
		if id == "" {
			ts.itemID = ulid.New()
		}
		h.tools[id] = ts
	}
	return ts
}

func (h *handle) tool(turnID string, u acp.Update) {
	h.mu.Lock()
	ts := h.toolLocked(u.ToolCallID, turnID)
	var content []acp.ToolCallContent
	if len(u.Content) > 0 {
		content = u.ToolContent()
	}
	ts.merge(u.ToolCallFields, content)
	ts.mergeMeta(u.Meta)
	emitStart := !ts.started
	ts.started = true
	done := ts.terminal() && !ts.completed
	if done {
		ts.completed = true
	}
	item := ts.item()
	var diff string
	if done {
		diff = ts.diffText()
		if diff != "" {
			h.diffs = append(h.diffs, diff)
		}
	}
	h.mu.Unlock()
	if emitStart {
		h.emit(model.KindItemStarted, item)
	}
	if done {
		h.emit(model.KindItemCompleted, item)
	}
}

// finishTools completes tool items the agent left open when the turn ended.
func (h *handle) finishTools(turnID string) {
	h.mu.Lock()
	var items []model.Item
	for _, ts := range h.tools {
		if ts.started && !ts.completed {
			ts.completed = true
			if !ts.terminal() {
				ts.status = acp.ToolFailed
				ts.unfinished = true
			}
			items = append(items, ts.item())
		}
	}
	h.tools = map[string]*toolState{}
	h.mu.Unlock()
	sort.Slice(items, func(i, j int) bool { return items[i].ItemID < items[j].ItemID })
	for _, it := range items {
		h.emit(model.KindItemCompleted, it)
	}
}
