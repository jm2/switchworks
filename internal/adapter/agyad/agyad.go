// SPDX-License-Identifier: GPL-3.0-or-later

// Package agyad adapts the Antigravity CLI (`agy`) to the adapter interface.
//
// EXPERIMENTAL: by default (`Options.Protocol` "" or "auto"), when the agy
// binary advertises the `acp` subcommand (agy 1.6+), sessions run over
// `agy acp` through acpad (real approval relay, per-session MCP fleet tools,
// ACP image blocks, session/resume, session/cancel, live mode switching, and
// a read-only permission gate + settings.json preflight). For older agy
// binaries, `Options.Protocol == "headless"`, or `Options.PerTurn`, it falls
// back to agy's documented headless mode
// (https://antigravity.google/docs/cli/headless):
//
//	agy --output-format stream-json --input-format stream-json [--conversation ID]
//
// Prompts are written to its stdin as {"event":"user",...} lines; every turn
// ends with its own "result" event. With Options.PerTurn, each turn runs its
// own process (prompt on stdin, stdin then closed), which is slower but uses
// only the older single-shot mode.
//
// stream-json output is NDJSON whose "event" field is init, step_update or
// result, with the payload under the key of the same name. step_update
// carries text_delta for agent text and tool_info for tool steps; result
// carries status, response, conversation_id, usage and duration_seconds
// (both cumulative for the process in stream-input mode, so turn durations
// are measured here instead; input_tokens excludes cache reads, which are
// added in).
//
// Only sandbox danger-full-access runs agy with
// --dangerously-skip-permissions: agy's --sandbox confines its terminal, not
// its edit tools, so skipping permissions in a sandbox would let it write
// anywhere. Below full access, approval policy maps to agy's agent modes:
// "on-request" to --mode auto (edits proceed, commands run in agy's
// terminal sandbox, and agy's own reviewer clears the ones that would leave
// it), "never" and "on-failure" to --mode accept-edits (edits proceed,
// commands and MCP calls do not), and "untrusted", none or a read-only
// sandbox to reading only. Since 1.5.7 agy starts in Auto unless told
// otherwise, and headless agy 1.5 no longer stops edits in its default
// mode, so reading only takes --settings with agy's default mode and a
// deny rule for every file write (see readOnlySettings); an agy without
// --settings predates both changes and needs neither. A --mode in node.json
// agy.args wins.
//
// Differences from Codex: no approval relay (headless agy never asks; tools
// that would need confirmation are soft-denied unless allowed in agy's
// settings or permissions are skipped), no mid-turn
// steering, and Interrupt stops the process (the next turn starts a new one
// on the same conversation). The conversation id is only known once agy
// reports it; session.registered is emitted again then.
//
// Fleet tools (Options.FleetTools, opt-in): agy has no per-run MCP flag, so
// the node adds an entry with a random name ("swk-" and 16 hex digits) to
// the workspace's .agents/mcp_config.json (command and args only; the
// per-session credentials reach `swk mcp` through the agy process
// environment) and, unless the session already skips permissions, an
// allow rule for that name alone to agy's settings.json. A fixed name would
// pre-approve any server so named, such as one an untrusted repository
// defines. New sessions set this up; a resumed one only takes over an entry
// of exactly that shape left by an earlier node. The rule is removed when
// the workspace's last session ends (and stale ones when the adapter first
// sets up fleet tools); an explicit Stop also removes the workspace entry
// (and its .git/info/exclude line) if the session created the file.
package agyad

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/jm2/switchworks/internal/adapter"
	"github.com/jm2/switchworks/internal/adapter/acpad"
	"github.com/jm2/switchworks/internal/jsonrpc"
	"github.com/jm2/switchworks/internal/model"
	"github.com/jm2/switchworks/internal/proc"
	"github.com/jm2/switchworks/internal/ulid"
)

// Harness is this adapter's name.
const Harness = "agy"

// Options adjust agy behavior (node.json "agy" section).
type Options struct {
	// Protocol chooses how Switchworks drives agy: "" or "auto" uses
	// `agy acp` when the binary supports it (and PerTurn is false),
	// falling back to headless stream-json for older binaries; "acp"
	// requires `agy acp`; "headless" forces headless stream-json.
	Protocol string `json:"protocol,omitempty"`
	// PerTurn runs one agy process per turn instead of one long-lived
	// --input-format stream-json process per session (headless mode only).
	PerTurn bool `json:"per_turn,omitempty"`
	// FleetTools gives headless agy sessions the fleet tools through the
	// workspace's .agents/mcp_config.json (see the package comment). In
	// ACP mode fleet tools are passed per session over ACP automatically.
	FleetTools bool `json:"fleet_tools,omitempty"`
	// SettingsPath overrides ~/.gemini/antigravity-cli/settings.json, where
	// headless fleet tools add their allow rule and read-only checks read
	// existing permission rules.
	SettingsPath string `json:"settings_path,omitempty"`
	// SlashCommands lets agy treat a message that starts with "/" as one of
	// its slash commands or skills. Off by default where agy offers
	// --disable-slash-commands: messages come from the fleet as well as
	// from people, and a command agy answers itself (such as /usage) ends
	// a headless session.
	SlashCommands bool `json:"slash_commands,omitempty"`
	// ThoughtLevel sets agy acp's thought_level config option (None, Low,
	// Medium, High, Extra, Max) when non-empty.
	ThoughtLevel string `json:"thought_level,omitempty"`
	// Telemetry keeps agy acp telemetry enabled (off by default when
	// agy acp offers --disable-telemetry).
	Telemetry bool `json:"telemetry,omitempty"`
	// AutoCompactTokens, when positive, sets AGY_CLI_AUTO_COMPACT_OVERRIDE
	// for agy acp sessions (1.5.32+).
	AutoCompactTokens int `json:"auto_compact_tokens,omitempty"`
}

// Config configures the adapter.
type Config struct {
	Bin       string            // default "agy"
	ExtraArgs []string          // appended to every invocation
	Env       map[string]string // environment overrides
	Options   Options
	Stderr    io.Writer
	Tap       jsonrpc.Tap // raw stream capture: "out" = argv and stdin lines, "in" = stdout lines
	Logf      func(format string, args ...any)
}

// Adapter runs agy sessions.
type Adapter struct {
	cfg Config
	mu  sync.Mutex
	hs  map[*handle]bool
	acp *acpad.Adapter

	// fleetMu serializes fleet tool setup and cleanup; owners maps a
	// workspace's swk entry to what this adapter added and the sessions
	// using it.
	fleetMu sync.Mutex
	owners  map[string]*fleetOwner
	swept   bool // stale allow rules were taken out of agy's settings

	// probeMu guards probed: the flags the agy binary, as it was when last
	// asked (agy updates itself in place), lists in its --help.
	probeMu sync.Mutex
	probed  *probe
}

// probe is what agy's --help (and `agy acp --help`) said, for one binary.
type probe struct {
	path                string
	size                int64
	modTime             time.Time
	settings            bool // --settings (agy 1.5 headless)
	noSlash             bool // --disable-slash-commands (headless)
	acp                 bool // `agy acp` subcommand
	acpAddDir           bool // `agy acp --add-dir`
	acpDisableTelemetry bool // `agy acp --disable-telemetry`
	acpSettings         bool // `agy acp --settings`
	acpNoSlash          bool // `agy acp --disable-slash-commands`
}

// fleetOwner is a workspace entry this adapter added, and the number of
// live sessions there that use it. The last one to stop removes it.
type fleetOwner struct {
	setup *fleetSetup
	refs  int
}

// fleetKey identifies a server entry in a workspace.
func fleetKey(cwd, name string) string {
	if cwd == "" {
		cwd = "."
	}
	abs, err := filepath.Abs(cwd)
	if err != nil {
		abs = cwd
	}
	return abs + "\x00" + name
}

// New returns an adapter.
func New(cfg Config) *Adapter {
	if cfg.Bin == "" {
		cfg.Bin = "agy"
	}
	if cfg.Logf == nil {
		cfg.Logf = func(string, ...any) {}
	}
	return &Adapter{cfg: cfg, hs: map[*handle]bool{}}
}

func (a *Adapter) Name() string { return Harness }

// Start creates a session. Over ACP the session id is known immediately;
// headless agy assigns the conversation id on the first turn.
func (a *Adapter) Start(ctx context.Context, spec adapter.StartSpec, sink adapter.Sink) (adapter.Handle, error) {
	acpMode, err := a.useACP(a.baseEnv(spec))
	if err != nil {
		return nil, err
	}
	if acpMode {
		h, err := a.acpAdapter().Start(ctx, spec, sink)
		return h, wrapACPError(err)
	}
	return a.open(spec, sink, "")
}

// Resume reattaches to a conversation by id. Over ACP the process opens
// immediately with session/resume (or session/load); headless agy starts
// its process on the next turn.
func (a *Adapter) Resume(ctx context.Context, ref model.NativeRef, spec adapter.StartSpec, sink adapter.Sink) (adapter.Handle, error) {
	if ref.Harness != "" && ref.Harness != Harness {
		return nil, fmt.Errorf("agy adapter cannot resume %s session", ref.Harness)
	}
	acpMode, err := a.useACP(a.baseEnv(spec))
	if err != nil {
		return nil, err
	}
	if acpMode {
		h, err := a.acpAdapter().Resume(ctx, ref, spec, sink)
		return h, wrapACPError(err)
	}
	return a.open(spec, sink, ref.ID)
}

func (a *Adapter) open(spec adapter.StartSpec, sink adapter.Sink, convID string) (adapter.Handle, error) {
	if _, err := proc.LookPath(a.cfg.Bin); err != nil {
		return nil, err
	}
	h := &handle{a: a, spec: spec, sink: sink, convID: convID, status: model.StatusStarting}
	a.mu.Lock()
	a.hs[h] = true
	a.mu.Unlock()
	// Only a new session gets the fleet tools set up: a resumed one may be a
	// user's own conversation in their own repository, so it only takes
	// over an entry an earlier node left there (the credentials reach it
	// via env either way).
	if spec.MCP != nil && a.cfg.Options.FleetTools {
		key := fleetKey(spec.Cwd, spec.MCP.Name)
		var warns []string
		a.fleetMu.Lock()
		o := a.owners[key]
		switch {
		case o == nil:
			warns = a.sweepRules(spec.MCP.Name)
			var f *fleetSetup
			var w []string
			if convID == "" {
				f, w = setupFleetTools(spec, a.cfg)
			} else {
				f, w = adoptFleetTools(spec, a.cfg)
			}
			warns = append(warns, w...)
			if f != nil {
				o = &fleetOwner{setup: f}
				if a.owners == nil {
					a.owners = map[string]*fleetOwner{}
				}
				a.owners[key] = o
			}
		case o.setup.rule == "" && !skipsPermissions(spec):
			// The workspace's first session skipped permissions; this one
			// needs the rule.
			warns = addFleetRule(o.setup, spec, a.cfg)
		}
		if o != nil {
			// Resumed sessions there count too: the entry stays while any
			// session in the workspace runs.
			o.refs++
			h.fleetKey, h.fleetName = key, o.setup.name
		}
		a.fleetMu.Unlock()
		for _, w := range warns {
			a.cfg.Logf("agy: %s", w)
			h.emit(model.KindWarning, model.ErrorEvent{Message: w})
		}
	}
	h.emitRegistered(convID != "")
	h.setStatus(model.StatusIdle, "")
	return h, nil
}

// Close stops every agy process.
func (a *Adapter) Close() error {
	a.mu.Lock()
	hs := make([]*handle, 0, len(a.hs))
	for h := range a.hs {
		hs = append(hs, h)
	}
	acpAd := a.acp
	a.mu.Unlock()
	for _, h := range hs {
		h.shutdown(false)
	}
	if acpAd != nil {
		_ = acpAd.Close()
	}
	return nil
}

type handle struct {
	a    *Adapter
	spec adapter.StartSpec
	sink adapter.Sink

	mu           sync.Mutex
	convID       string
	status       string
	p            *proc.Process // the running agy process
	turn         *turnState    // the active turn
	stopped      bool
	interrupting bool
	lastRep      *model.Usage // last cumulative usage agy reported
	total        model.Usage
	deniedSeen   map[string]bool // stderr notices already warned about (at most maxDenied)
	initSeen     bool            // an init event was seen
	fleetKey     string          // the workspace entry this session holds (Adapter.owners)
	fleetName    string          // that entry's server name; set before the first turn
}

// maxDenied bounds deniedSeen; past it the set starts again, so a notice
// may be repeated but memory does not grow with a noisy agy.
const maxDenied = 256

func (h *handle) emit(kind string, p any) { h.sink(adapter.Event{Kind: kind, Payload: p}) }

func (h *handle) Ref() model.NativeRef {
	h.mu.Lock()
	defer h.mu.Unlock()
	return model.NativeRef{Harness: Harness, ID: h.convID}
}

func (h *handle) Caps() model.Caps {
	return model.Caps{Message: true, Interrupt: true, Stop: true}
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

func (h *handle) emitRegistered(resumed bool) {
	h.emit(model.KindSessionRegistered, model.SessionRegistered{
		NativeRef: h.Ref(), Cwd: h.spec.Cwd, Model: h.spec.Model, Caps: h.Caps(), Resumed: resumed,
	})
}

func (h *handle) args() ([]string, error) {
	args := []string{"--output-format", "stream-json"}
	if !h.a.cfg.Options.PerTurn {
		args = append(args, "--input-format", "stream-json")
	}
	if h.spec.Model != "" {
		// One argv item, so a model name cannot pass for a flag.
		args = append(args, "--model="+h.spec.Model)
	}
	h.mu.Lock()
	if h.convID != "" {
		args = append(args, "--conversation", h.convID)
	}
	h.mu.Unlock()
	switch h.spec.Sandbox {
	case "read-only", "workspace-write":
		args = append(args, "--sandbox")
	}
	switch {
	case skipsPermissions(h.spec):
		args = append(args, "--dangerously-skip-permissions")
	case hasArg(h.a.cfg.ExtraArgs, "--mode"):
		// node.json agy.args chose the mode.
	case readsOnly(h.spec):
		// --sandbox does not stop agy's edit tools; this does.
		s, err := h.readOnlySettings()
		if err != nil {
			return nil, err
		}
		if s != "" {
			args = append(args, "--settings", s)
		}
	case h.spec.ApprovalPolicy == "on-request":
		args = append(args, "--mode", "auto")
	default: // "never", "on-failure"
		args = append(args, "--mode", "accept-edits")
	}
	if !h.a.cfg.Options.SlashCommands && !hasArg(h.a.cfg.ExtraArgs, "--disable-slash-commands") {
		// An agy too old to say has none to disable worth failing over.
		if f, err := h.a.flags(h.env()); err == nil && f.noSlash {
			args = append(args, "--disable-slash-commands")
		}
	}
	return append(args, h.a.cfg.ExtraArgs...), nil
}

// readsOnly reports whether the session may only read: a read-only sandbox,
// or an approval policy that lets nothing run unasked (any policy this
// adapter does not know counts as one).
func readsOnly(spec adapter.StartSpec) bool {
	switch spec.ApprovalPolicy {
	case "on-request", "on-failure", "never":
		return spec.Sandbox == "read-only"
	}
	return true
}

// readOnlySettings returns the --settings value that keeps a session from
// writing files, or "" for an agy without --settings. Two agy 1.5 changes
// need it: agy starts in Auto mode unless settings say otherwise (1.5.7),
// and headless agy no longer stops edits in its default mode either, so it
// gets the default mode ("agentMode": "") and a deny rule for every file
// write, which agy reports to the model as an error. --settings replaces
// settings.json's permissions rather than adding to them, so the user's own
// rules are carried over (the fleet tools' rule among them); if they cannot
// be read, the session does not start, since dropping them could undo a
// deny rule.
func (h *handle) readOnlySettings() (string, error) {
	f, err := h.a.flags(h.env())
	if err != nil {
		return "", fmt.Errorf("agy: cannot tell whether agy takes --settings, which keeps this session read-only: %w", err)
	}
	if !f.settings {
		return "", nil
	}
	return h.a.buildReadOnlySettings()
}

// flags reports which of the flags and subcommands this adapter cares about
// agy has, going by its --help (and `agy acp --help` when offered). The
// answer is kept until the binary changes.
func (a *Adapter) flags(env map[string]string) (probe, error) {
	path, err := proc.LookPath(a.cfg.Bin)
	if err != nil {
		return probe{}, err
	}
	fi, err := os.Stat(path)
	if err != nil {
		return probe{}, err
	}
	a.probeMu.Lock()
	defer a.probeMu.Unlock()
	if p := a.probed; p != nil && p.path == path && p.size == fi.Size() && p.modTime.Equal(fi.ModTime()) {
		return *p, nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, path, "--help")
	cmd.Env = proc.Environ(env)
	// --help may exit non-zero; what it prints is the answer.
	out, err := cmd.CombinedOutput()
	if len(out) == 0 {
		if err == nil {
			err = errors.New("agy --help printed nothing")
		}
		return probe{}, err
	}
	p := probe{
		path:     path,
		size:     fi.Size(),
		modTime:  fi.ModTime(),
		settings: bytes.Contains(out, []byte("--settings")),
		noSlash:  bytes.Contains(out, []byte("--disable-slash-commands")),
	}
	if hasSubcommand(out, "acp") {
		acpCmd := exec.CommandContext(ctx, path, "acp", "--help")
		acpCmd.Env = proc.Environ(env)
		if acpOut, _ := acpCmd.CombinedOutput(); len(acpOut) > 0 &&
			(bytes.Contains(acpOut, []byte("--stdio")) || bytes.Contains(acpOut, []byte("--sandbox")) || bytes.Contains(acpOut, []byte("Usage"))) {
			p.acp = true
			p.acpAddDir = bytes.Contains(acpOut, []byte("--add-dir"))
			p.acpDisableTelemetry = bytes.Contains(acpOut, []byte("--disable-telemetry"))
			p.acpSettings = bytes.Contains(acpOut, []byte("--settings"))
			p.acpNoSlash = bytes.Contains(acpOut, []byte("--disable-slash-commands"))
		}
	}
	a.probed = &p
	return p, nil
}

// skipsPermissions reports whether the session runs agy with
// --dangerously-skip-permissions: only with full access, since agy's
// --sandbox does not confine its edit tools and the prompts it skips are
// all that would.
func skipsPermissions(spec adapter.StartSpec) bool {
	return spec.Sandbox == "danger-full-access"
}

// hasArg reports whether args has the flag, alone or as flag=value.
func hasArg(args []string, flag string) bool {
	for _, a := range args {
		if a == flag || strings.HasPrefix(a, flag+"=") {
			return true
		}
	}
	return false
}

func (h *handle) env() map[string]string {
	env := map[string]string{}
	for k, v := range h.a.cfg.Env {
		env[k] = v
	}
	for k, v := range h.spec.Env {
		env[k] = v
	}
	// agy starts `swk mcp` from the workspace MCP config; the session's
	// credentials reach it through agy's own environment.
	if h.spec.MCP != nil && h.a.cfg.Options.FleetTools {
		for k, v := range h.spec.MCP.Env {
			env[k] = v
		}
	}
	return env
}

// startProc launches agy for turn t. Callers hold no locks. t.proc is set
// before the reader starts, so a reader only ever treats its own turn as
// ended when its process exits.
func (h *handle) startProc(t *turnState) (*proc.Process, error) {
	if err := proc.CheckPinned(h.spec.CwdRoot, h.spec.Cwd); err != nil {
		return nil, err
	}
	args, err := h.args()
	if err != nil {
		return nil, err
	}
	stderr := h.a.cfg.Stderr
	if stderr == nil {
		stderr = io.Discard
	}
	p, err := proc.Start(h.a.cfg.Bin, args, proc.Options{Dir: h.spec.Cwd, Env: proc.Environ(h.env()),
		Stderr: &lineWriter{w: stderr, line: h.stderrLine}})
	if err != nil {
		return nil, fmt.Errorf("start agy: %w", err)
	}
	if tap := h.a.cfg.Tap; tap != nil {
		b, _ := json.Marshal(map[string]any{"argv": append([]string{h.a.cfg.Bin}, args...)})
		tap("out", b)
	}
	h.mu.Lock()
	h.lastRep = nil // agy's cumulative usage restarts with each process
	t.proc = p
	h.mu.Unlock()
	go h.read(p)
	return p, nil
}

// Deliver runs one turn. Only queue delivery is supported.
func (h *handle) Deliver(ctx context.Context, in adapter.Input, mode adapter.DeliveryMode) error {
	if len(in.Images) > 0 {
		// agy's headless docs: in stream-json input, "text is the only
		// supported block type"; any other block ends the session.
		return fmt.Errorf("%w: agy's headless stream-json input documents text blocks only", adapter.ErrNoImages)
	}
	if mode == adapter.DeliverSteer {
		return adapter.ErrNotSupported
	}
	// Every turn, not only when a process starts: a running agy may still
	// resolve the workspace path anew.
	if err := proc.CheckPinned(h.spec.CwdRoot, h.spec.Cwd); err != nil {
		return err
	}
	h.mu.Lock()
	if h.stopped {
		h.mu.Unlock()
		return adapter.ErrClosed
	}
	if h.turn != nil {
		h.mu.Unlock()
		return adapter.ErrBusy
	}
	t := &turnState{h: h, id: ulid.New(), start: time.Now(), steps: map[int]*step{}}
	h.turn = t
	p := h.p
	if h.interrupting {
		// The interrupted process ended its turn but is still stopping:
		// start a new one, and the flag no longer applies.
		p = nil
		h.interrupting = false
	}
	// Bound to the reused process in the same critical section, so its
	// exit (see read) cannot slip in between unseen.
	t.proc = p
	h.mu.Unlock()

	fail := func(err error) error {
		h.mu.Lock()
		h.turn = nil
		h.mu.Unlock()
		return err
	}
	perTurn := h.a.cfg.Options.PerTurn
	if p == nil || perTurn {
		var err error
		if p, err = h.startProc(t); err != nil {
			return fail(err)
		}
		h.mu.Lock()
		h.p = p
		h.mu.Unlock()
	}
	var line []byte
	if perTurn {
		line = []byte(in.Text)
	} else {
		line, _ = json.Marshal(map[string]any{"event": "user", "message": map[string]any{"content": in.Text}})
		line = append(line, '\n')
	}
	if tap := h.a.cfg.Tap; tap != nil {
		tap("out", bytes.TrimRight(line, "\n"))
	}
	userItem := model.Item{TurnID: t.id, ItemID: t.id + "-user", ItemType: "userMessage",
		Raw: model.Marshal(map[string]any{"type": "userMessage", "content": []map[string]string{{"type": "text", "text": in.Text}}})}
	h.emit(model.KindTurnStarted, model.TurnStarted{TurnID: t.id})
	h.emit(model.KindItemStarted, userItem)
	h.emit(model.KindItemCompleted, userItem)
	h.setStatus(model.StatusActive, "")
	// Write before returning so an immediate Interrupt cannot overtake it.
	_, werr := p.Stdin.Write(line)
	if werr == nil && perTurn {
		_ = p.Stdin.Close()
	}
	// From here read() ends the turn if the process exits; one that exited
	// before (it left the turn to us) or that could not take the message
	// fails the turn here.
	h.mu.Lock()
	t.live = true
	dead := (t.exited || werr != nil) && h.turn == t
	if dead {
		h.turn = nil
		if h.p == p {
			h.p = nil // the next turn starts a new process
		}
	}
	exited, interrupted := t.exited, t.interrupted || h.interrupting || h.stopped
	stopped := h.stopped
	h.mu.Unlock()
	if werr != nil {
		_ = p.Kill()
	}
	if dead {
		tc := model.TurnCompleted{TurnID: t.id, Status: "failed", DurationMs: time.Since(t.start).Milliseconds()}
		if exited {
			t.flush() // read() is done with p's output
			tc.Error = "agy exited without a result event"
			if err := p.Err(); err != nil {
				tc.Error += ": " + err.Error()
			}
		} else {
			tc.Error = "send the message to agy: " + werr.Error()
		}
		if interrupted {
			tc.Status, tc.Error = "interrupted", ""
		}
		h.emit(model.KindTurnCompleted, tc)
		if !stopped {
			h.setStatus(model.StatusIdle, "")
		}
	}
	return nil
}

// read consumes one agy process's stdout until it exits.
func (h *handle) read(p *proc.Process) {
	br := bufio.NewReaderSize(p.Stdout, 1<<20)
	for {
		line, err := readLine(br, maxLine)
		if errors.Is(err, errLineTooLong) {
			if tap := h.a.cfg.Tap; tap != nil {
				tap("in", []byte(`{"switchworks":"dropped an over-long line"}`))
			}
			h.a.cfg.Logf("agy: dropped a stdout line over %d bytes", maxLine)
			continue
		}
		if s := bytes.TrimSpace(line); len(s) > 0 {
			if tap := h.a.cfg.Tap; tap != nil {
				tap("in", s)
			}
			h.handleLine(p, s)
		}
		if err != nil {
			break
		}
	}
	<-p.Done()
	h.mu.Lock()
	current := h.p == p // no newer process has taken over
	if current {
		h.p = nil
	}
	t := h.turn
	if t != nil && t.proc != p {
		t = nil // the turn belongs to another (newer) process
	}
	interrupted := h.interrupting || h.stopped
	if t != nil && !t.live {
		// Deliver is still starting this turn on p; it ends it.
		t.exited, t.interrupted = true, interrupted
		t = nil
	}
	if t != nil {
		h.turn = nil
	}
	if current {
		h.interrupting = false
	}
	stopped := h.stopped
	h.mu.Unlock()
	if t != nil {
		t.flush()
		tc := model.TurnCompleted{TurnID: t.id, Status: "failed", Error: "agy exited without a result event",
			DurationMs: time.Since(t.start).Milliseconds()}
		if interrupted {
			tc.Status, tc.Error = "interrupted", ""
		} else if err := p.Err(); err != nil {
			tc.Error += ": " + err.Error()
		}
		h.emit(model.KindTurnCompleted, tc)
	}
	if !stopped && t != nil {
		h.setStatus(model.StatusIdle, "")
	}
}

// Interrupt stops the running turn's process; the next turn starts a new
// process on the same conversation.
func (h *handle) Interrupt(ctx context.Context) error {
	h.mu.Lock()
	p := h.p
	if h.turn == nil || p == nil {
		h.mu.Unlock()
		return adapter.ErrNotActive
	}
	h.interrupting = true
	h.mu.Unlock()
	go func() { _ = p.Stop(4 * time.Second) }()
	return nil
}

// Resolve is not supported: headless agy never asks.
func (h *handle) Resolve(ctx context.Context, approvalID, decision string) error {
	return adapter.ErrNotSupported
}

// Stop kills any running process and ends management.
func (h *handle) Stop(ctx context.Context) error {
	h.shutdown(true)
	return nil
}

func (h *handle) shutdown(announce bool) {
	h.mu.Lock()
	if h.stopped {
		h.mu.Unlock()
		return
	}
	h.stopped = true
	p := h.p
	key := h.fleetKey
	h.fleetKey = ""
	h.mu.Unlock()
	if p != nil {
		_ = p.Stdin.Close() // a clean end for stream-input mode
		_ = p.Stop(4 * time.Second)
	}
	h.a.mu.Lock()
	delete(h.a.hs, h)
	h.a.mu.Unlock()
	if key != "" {
		h.a.fleetMu.Lock()
		if o := h.a.owners[key]; o != nil {
			o.refs--
			// Only the last explicit Stop cleans up; a node shutdown leaves
			// the entry for the sessions it will resume.
			if o.refs <= 0 {
				o.refs = 0
				if !announce {
					// The workspace entry stays, but not the global rule:
					// the session that resumes there adds it again.
					if err := removeFleetRule(o.setup); err != nil {
						h.a.cfg.Logf("agy: removing %s from %s: %v", o.setup.rule, o.setup.settings, err)
					}
					delete(h.a.owners, key)
				} else if err := removeFleetTools(o.setup); err != nil {
					// Keep the record: the next session there to stop
					// tries again.
					h.a.cfg.Logf("agy: removing fleet tools from %s: %v", o.setup.cwd, err)
				} else {
					delete(h.a.owners, key)
				}
			}
		}
		h.a.fleetMu.Unlock()
	}
	if announce {
		h.setStatus(model.StatusStopped, "")
	}
}

// --- stderr ---

// deniedRe matches agy's notice that a tool was soft-denied in headless
// mode (the exact wording is undocumented, so this is deliberately loose).
var deniedRe = regexp.MustCompile(`(?i)(soft[- ]?denied|denied|requires? (approval|confirmation)|not (allowed|permitted)|permission)`)

func (h *handle) stderrLine(line string) {
	line = strings.TrimSpace(line)
	if line == "" {
		return
	}
	low := strings.ToLower(line)
	msg := ""
	switch {
	case strings.Contains(low, "authentication required") || strings.Contains(low, "not signed in"):
		msg = "agy: " + line + " (sign in once by running agy interactively on this host)"
	case strings.Contains(low, "conversation") && strings.Contains(low, "not found"):
		// agy 1.5.20 refuses an unknown --conversation instead of starting
		// a new one.
		msg = "agy: " + line + " (agy no longer has this conversation, for example after `agy conversations clean`; start a new session)"
	case deniedRe.MatchString(line):
		msg = "agy: " + line + " (headless agy cannot ask; allow it in agy's settings.json permissions or spawn with sandbox danger-full-access)"
	default:
		return
	}
	h.mu.Lock()
	if h.deniedSeen == nil || len(h.deniedSeen) >= maxDenied {
		h.deniedSeen = map[string]bool{}
	}
	dup := h.deniedSeen[line]
	h.deniedSeen[line] = true
	turnID := ""
	if h.turn != nil {
		turnID = h.turn.id
	}
	h.mu.Unlock()
	if !dup || turnID != "" {
		h.emit(model.KindWarning, model.ErrorEvent{TurnID: turnID, Message: truncate(msg, 500)})
	}
}

// lineWriter forwards writes and reports complete lines.
type lineWriter struct {
	w    io.Writer
	line func(string)
	mu   sync.Mutex
	buf  []byte
}

func (l *lineWriter) Write(b []byte) (int, error) {
	l.mu.Lock()
	l.buf = append(l.buf, b...)
	var lines []string
	for {
		i := bytes.IndexByte(l.buf, '\n')
		if i < 0 {
			break
		}
		lines = append(lines, string(l.buf[:i]))
		l.buf = l.buf[i+1:]
	}
	if len(l.buf) > 64<<10 {
		l.buf = l.buf[:0]
	}
	l.mu.Unlock()
	for _, s := range lines {
		l.line(s)
	}
	return l.w.Write(b)
}

// maxLine caps one line of agy's stdout. A longer line is dropped, so a
// runaway agy cannot make us buffer without bound.
const maxLine = 64 << 20

var errLineTooLong = errors.New("line too long")

// readLine reads one line of at most limit bytes, like jsonrpc's. A longer
// line is consumed and reported as errLineTooLong.
func readLine(br *bufio.Reader, limit int) ([]byte, error) {
	var buf []byte
	for {
		frag, err := br.ReadSlice('\n')
		if len(buf)+len(frag) > limit {
			for errors.Is(err, bufio.ErrBufferFull) {
				_, err = br.ReadSlice('\n')
			}
			if err != nil {
				return nil, err
			}
			return nil, errLineTooLong
		}
		buf = append(buf, frag...)
		if !errors.Is(err, bufio.ErrBufferFull) {
			return buf, err
		}
	}
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}
