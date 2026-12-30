// SPDX-License-Identifier: GPL-3.0-or-later

package agyad

import (
	"bytes"
	"context"
	"errors"
	"image"
	"image/png"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jm2/switchworks/internal/acp/acptest"
	"github.com/jm2/switchworks/internal/adapter"
	"github.com/jm2/switchworks/internal/attach"
	"github.com/jm2/switchworks/internal/model"
)

func newACPAdapter(t *testing.T, o Options, extraEnv map[string]string) (*Adapter, string, string) {
	t.Helper()
	if o.SettingsPath == "" {
		o.SettingsPath = filepath.Join(t.TempDir(), "settings.json")
	}
	state := t.TempDir()
	log := filepath.Join(t.TempDir(), "agy.log")
	env := map[string]string{
		"SWK_FAKE_AGY":       "1",
		"SWK_FAKE_AGY_ACP":   "1",
		"SWK_FAKE_AGY_LOG":   log,
		"SWK_FAKE_ACP_STATE": state,
	}
	for k, v := range extraEnv {
		env[k] = v
	}
	a := New(Config{Bin: os.Args[0], Env: env, Options: o, Logf: t.Logf})
	t.Cleanup(func() { _ = a.Close() })
	return a, log, state
}

func testPNGBytes(t *testing.T) []byte {
	t.Helper()
	var buf bytes.Buffer
	if err := png.Encode(&buf, image.NewGray(image.Rect(0, 0, 4, 2))); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// When the agy binary advertises the acp subcommand, default Protocol ("")
// drives `agy acp`: immediate session id, streaming, thought_level,
// telemetry off, auto-update disabled, auto-compact env, session/cancel
// interrupt, and session/resume across restarts.
func TestACPDefaultAndLifecycle(t *testing.T) {
	ctx := context.Background()
	a, log, state := newACPAdapter(t, Options{ThoughtLevel: "High", AutoCompactTokens: 80000}, map[string]string{"SWK_TEST_ENV": "ok"})
	cwd := t.TempDir()
	col := &collector{}
	h, err := a.Start(ctx, adapter.StartSpec{
		Cwd: cwd, Model: "gemini-3-flash", ApprovalPolicy: "on-request", Sandbox: "workspace-write",
	}, col.sink)
	if err != nil {
		t.Fatal(err)
	}
	ref := h.Ref()
	if ref.Harness != Harness || !strings.HasPrefix(ref.ID, "fake_") {
		t.Fatalf("ref %+v", ref)
	}
	caps := h.Caps()
	if !caps.Steer || !caps.Approve || !caps.Images || !caps.Policy || !caps.Interrupt {
		t.Fatalf("caps %+v", caps)
	}
	col.turn(t, h, "hello", "completed")
	col.turn(t, h, "second", "completed")

	// Per-turn usage from Antigravity ACP Server is summed, not differenced.
	var us []model.UsageEvent
	for _, e := range col.all() {
		if u, ok := e.Payload.(model.UsageEvent); ok {
			us = append(us, u)
		}
	}
	if len(us) != 2 || us[0].Last.InputTokens != 1000 || us[1].Last.InputTokens != 2000 || us[1].Total.InputTokens != 3000 {
		t.Fatalf("usage %+v", us)
	}

	s, err := acptest.ReadSession(state, ref.ID)
	if err != nil {
		t.Fatal(err)
	}
	if s.Config["mode"] != "auto" || s.Config["model"] != "gemini-3-flash" || s.Config["thought_level"] != "High" {
		t.Fatalf("session config %+v", s.Config)
	}
	inv := invocations(t, log)
	if len(inv) != 1 || inv[0].Argv[0] != "acp" || !hasArgs(inv[0].Argv, "--sandbox") || !hasArgs(inv[0].Argv, "--disable-telemetry") {
		t.Fatalf("argv %+v", inv)
	}
	if inv[0].NoAutoUpdate != "1" || inv[0].AutoCompact != "80000" || inv[0].SessionEnvVar != "ok" {
		t.Fatalf("env %+v", inv[0])
	}

	// Interrupt uses ACP session/cancel and keeps the process alive.
	from := len(col.all())
	if err := h.Deliver(ctx, adapter.Input{Text: "SLOW"}, adapter.DeliverQueue); err != nil {
		t.Fatal(err)
	}
	col.waitFor(t, from, "slow streaming", func(e adapter.Event) bool {
		_, ok := e.Payload.(model.ItemDelta)
		return ok
	})
	if err := h.Interrupt(ctx); err != nil {
		t.Fatal(err)
	}
	col.waitFor(t, from, "interrupted", turnDone("interrupted"))
	waitIdle(t, h)
	col.turn(t, h, "after cancel", "completed")
	if len(invocations(t, log)) != 1 {
		t.Fatalf("interrupt restarted process: %+v", invocations(t, log))
	}

	// Node shutdown + Resume reopens with session/resume (not session/load).
	_ = a.Close()
	a2 := New(Config{Bin: os.Args[0], Env: a.cfg.Env, Options: a.cfg.Options, Logf: t.Logf})
	t.Cleanup(func() { _ = a2.Close() })
	col2 := &collector{}
	h2, err := a2.Resume(ctx, ref, adapter.StartSpec{
		Cwd: cwd, Model: "gemini-3-flash", ApprovalPolicy: "on-request", Sandbox: "workspace-write",
	}, col2.sink)
	if err != nil {
		t.Fatal(err)
	}
	col2.turn(t, h2, "resumed", "completed")
	s, err = acptest.ReadSession(state, ref.ID)
	if err != nil {
		t.Fatal(err)
	}
	if s.Resumes != 1 || s.Loads != 0 {
		t.Fatalf("want Resumes=1 Loads=0, got Resumes=%d Loads=%d", s.Resumes, s.Loads)
	}
	_ = h2.Stop(ctx)
	s, _ = acptest.ReadSession(state, ref.ID)
	if !s.Closed {
		t.Fatal("Stop did not call session/close")
	}
}

// Over ACP, fleet tools are passed per session via mcpServers and auto-approved
// (both lazy call_mcp_tool and eager mcp_swk_*), without touching
// .agents/mcp_config.json or settings.json and without needing FleetTools: true.
func TestACPFleetToolsNoWorkspacePollution(t *testing.T) {
	ctx := context.Background()
	settings := filepath.Join(t.TempDir(), "settings.json")
	a, _, state := newACPAdapter(t, Options{SettingsPath: settings}, nil)
	cwd := t.TempDir()
	mcp := &adapter.MCPServer{Name: "swk", Command: os.Args[0], Args: []string{"mcp"},
		Env: map[string]string{"SWK_TOKEN": "secret-tok"}}
	col := &collector{}
	h, err := a.Start(ctx, adapter.StartSpec{Cwd: cwd, ApprovalPolicy: "untrusted", Sandbox: "workspace-write", MCP: mcp}, col.sink)
	if err != nil {
		t.Fatal(err)
	}
	col.turn(t, h, "LAZYMCP", "completed")
	col.turn(t, h, "EAGERMCP", "completed")

	if _, err := os.Stat(filepath.Join(cwd, ".agents")); !os.IsNotExist(err) {
		t.Fatalf(".agents created in ACP mode: %v", err)
	}
	if _, err := os.Stat(settings); !os.IsNotExist(err) {
		t.Fatalf("settings.json created in ACP mode: %v", err)
	}
	s, err := acptest.ReadSession(state, h.Ref().ID)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(s.McpServers), `"name": "swk"`) || !strings.Contains(string(s.McpServers), `"SWK_TOKEN"`) {
		t.Fatalf("mcpServers %s", s.McpServers)
	}
	if !strings.Contains(string(s.SessionMeta), `"eagerMcpServers"`) || !strings.Contains(string(s.SessionMeta), `"swk"`) {
		t.Fatalf("session _meta missing eagerMcpServers: %s", s.SessionMeta)
	}
	for _, e := range col.all() {
		if e.Kind == model.KindApprovalRequested {
			t.Fatalf("fleet tool asked for approval: %+v", e.Payload)
		}
	}
	mcps := items(col.all(), model.KindItemCompleted, "mcpToolCall")
	if len(mcps) != 2 {
		t.Fatalf("mcp items %+v", mcps)
	}

	// Reopening the session also sends eagerMcpServers on session/resume.
	ref := h.Ref()
	_ = a.Close()
	a2 := New(Config{Bin: os.Args[0], Env: a.cfg.Env, Options: a.cfg.Options, Logf: t.Logf})
	t.Cleanup(func() { _ = a2.Close() })
	h2, err := a2.Resume(ctx, ref, adapter.StartSpec{Cwd: cwd, ApprovalPolicy: "untrusted", Sandbox: "workspace-write", MCP: mcp}, (&collector{}).sink)
	if err != nil {
		t.Fatal(err)
	}
	s2, err := acptest.ReadSession(state, h2.Ref().ID)
	if err != nil {
		t.Fatal(err)
	}
	if s2.Resumes != 1 || !strings.Contains(string(s2.SessionMeta), `"eagerMcpServers"`) || !strings.Contains(string(s2.SessionMeta), `"swk"`) {
		t.Fatalf("resumed session _meta: resumes=%d meta=%s", s2.Resumes, s2.SessionMeta)
	}
}

// Approval relay works over agy acp (including allow_once/reject_once only and
// autoReview reason).
func TestACPApprovalsAndAutoReview(t *testing.T) {
	ctx := context.Background()
	a, _, _ := newACPAdapter(t, Options{}, nil)
	col := &collector{}
	h, err := a.Start(ctx, adapter.StartSpec{Cwd: t.TempDir(), ApprovalPolicy: "untrusted", Sandbox: "workspace-write"}, col.sink)
	if err != nil {
		t.Fatal(err)
	}
	if err := h.Deliver(ctx, adapter.Input{Text: "AUTOREVIEW"}, adapter.DeliverQueue); err != nil {
		t.Fatal(err)
	}
	idx := col.waitFor(t, 0, "approval request", func(e adapter.Event) bool { return e.Kind == model.KindApprovalRequested })
	req := col.all()[idx].Payload.(model.ApprovalRequested)
	if req.Kind != "command" || req.Command != "rm /tmp/x" || req.Reason != "command touches outside workspace" {
		t.Fatalf("request %+v", req)
	}
	if strings.Join(req.Decisions, ",") != "accept,decline,cancel" {
		t.Fatalf("decisions %v", req.Decisions)
	}
	if err := h.Resolve(ctx, req.ApprovalID, "accept"); err != nil {
		t.Fatal(err)
	}
	col.waitFor(t, idx, "turn completed", turnDone("completed"))
	msgs := items(col.all(), model.KindItemCompleted, "agentMessage")
	if len(msgs) != 1 || msgs[0].Text != "approved allow_once" {
		t.Fatalf("msgs %+v", msgs)
	}
}

// agy acp supports image prompts via ACP image content blocks.
func TestACPImages(t *testing.T) {
	ctx := context.Background()
	a, _, state := newACPAdapter(t, Options{}, nil)
	col := &collector{}
	h, err := a.Start(ctx, adapter.StartSpec{Cwd: t.TempDir(), ApprovalPolicy: "on-request", Sandbox: "workspace-write"}, col.sink)
	if err != nil {
		t.Fatal(err)
	}
	if !h.Caps().Images {
		t.Fatal("agy acp session should report Caps.Images")
	}
	png := testPNGBytes(t)
	if err := h.Deliver(ctx, adapter.Input{Text: "look", Images: []model.Attachment{{Name: "a.png", MIME: "image/png", Data: png}}}, adapter.DeliverQueue); err != nil {
		t.Fatal(err)
	}
	col.waitFor(t, 0, "image turn", turnDone("completed"))
	msgs := items(col.all(), model.KindItemCompleted, "agentMessage")
	if len(msgs) != 1 || !strings.Contains(msgs[0].Text, attach.SHA256(png)) {
		t.Fatalf("msgs %+v", msgs)
	}
	s, err := acptest.ReadSession(state, h.Ref().ID)
	if err != nil || len(s.Images) != 1 || s.Images[0].SHA256 != attach.SHA256(png) {
		t.Fatalf("images %+v %v", s, err)
	}
}

// Sandbox and approval policy map onto agy acp flags and session modes;
// live SetApprovalPolicy works on writable sessions and is refused on
// danger-full-access and read-only. Unavailable Auto falls back to default
// with a warning.
func TestACPSandboxModesAndPolicySwitching(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name      string
		sandbox   string
		policy    string
		wantMode  string
		wantFlags []string
		noFlags   []string
		canSwitch bool
	}{
		{"ws-on-request", "workspace-write", "on-request", "auto", []string{"--sandbox"}, []string{"--dangerously-skip-permissions"}, true},
		{"ws-never", "workspace-write", "never", "accept-edits", []string{"--sandbox"}, []string{"--dangerously-skip-permissions"}, true},
		{"ws-on-failure", "workspace-write", "on-failure", "accept-edits", []string{"--sandbox"}, []string{"--dangerously-skip-permissions"}, true},
		{"ws-untrusted", "workspace-write", "untrusted", "default", []string{"--sandbox"}, []string{"--dangerously-skip-permissions"}, true},
		{"ws-empty", "workspace-write", "", "default", []string{"--sandbox"}, []string{"--dangerously-skip-permissions"}, true},
		{"read-only", "read-only", "on-request", "default", []string{"--sandbox"}, []string{"--dangerously-skip-permissions"}, false},
		{"full-access", "danger-full-access", "untrusted", "auto", []string{"--dangerously-skip-permissions"}, []string{"--sandbox"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, log, state := newACPAdapter(t, Options{}, nil)
			col := &collector{}
			h, err := a.Start(ctx, adapter.StartSpec{Cwd: t.TempDir(), Sandbox: tc.sandbox, ApprovalPolicy: tc.policy}, col.sink)
			if err != nil {
				t.Fatal(err)
			}
			if h.Caps().Policy != tc.canSwitch {
				t.Fatalf("Caps.Policy=%v, want %v", h.Caps().Policy, tc.canSwitch)
			}
			s, err := acptest.ReadSession(state, h.Ref().ID)
			if err != nil {
				t.Fatal(err)
			}
			if s.Config["mode"] != tc.wantMode {
				t.Fatalf("mode %q, want %q", s.Config["mode"], tc.wantMode)
			}
			inv := invocations(t, log)
			for _, f := range tc.wantFlags {
				if !hasArgs(inv[0].Argv, f) {
					t.Errorf("missing %s in %v", f, inv[0].Argv)
				}
			}
			for _, f := range tc.noFlags {
				if hasArgs(inv[0].Argv, f) {
					t.Errorf("unexpected %s in %v", f, inv[0].Argv)
				}
			}
			ps := h.(adapter.PolicySetter)
			if tc.canSwitch {
				if err := ps.SetApprovalPolicy(ctx, "never"); err != nil {
					t.Fatalf("SetApprovalPolicy(never): %v", err)
				}
				s, _ = acptest.ReadSession(state, h.Ref().ID)
				if s.Config["mode"] != "accept-edits" {
					t.Fatalf("after never: mode %q", s.Config["mode"])
				}
				if err := ps.SetApprovalPolicy(ctx, "untrusted"); err != nil {
					t.Fatalf("SetApprovalPolicy(untrusted): %v", err)
				}
				s, _ = acptest.ReadSession(state, h.Ref().ID)
				if s.Config["mode"] != "default" {
					t.Fatalf("after untrusted: mode %q", s.Config["mode"])
				}
			} else if err := ps.SetApprovalPolicy(ctx, "never"); err == nil {
				t.Fatalf("SetApprovalPolicy succeeded on %s session", tc.sandbox)
			}
		})
	}

	// Auto mode absent OR rejected at runtime falls back to default with a warning.
	for _, envKey := range []string{acptest.EnvAgyNoAuto, acptest.EnvAgyRejectAuto} {
		t.Run("fallback-"+envKey, func(t *testing.T) {
			a, _, state := newACPAdapter(t, Options{}, map[string]string{envKey: "1"})
			col := &collector{}
			h, err := a.Start(ctx, adapter.StartSpec{Cwd: t.TempDir(), Sandbox: "workspace-write", ApprovalPolicy: "on-request"}, col.sink)
			if err != nil {
				t.Fatal(err)
			}
			s, err := acptest.ReadSession(state, h.Ref().ID)
			if err != nil || s.Config["mode"] != "default" {
				t.Fatalf("mode %+v %v, want default", s, err)
			}
			col.waitFor(t, 0, "auto fallback warning", func(e adapter.Event) bool {
				w, ok := e.Payload.(model.ErrorEvent)
				return ok && e.Kind == model.KindWarning && strings.Contains(w.Message, `"auto"`) && strings.Contains(w.Message, `"default"`)
			})
		})
	}
}

// Read-only agy acp sessions deny edits and commands automatically, still
// auto-approve fleet tools, relay pure read requests, and fail closed when
// settings.json pre-approves writes or cannot be read.
func TestACPReadOnlyGateAndSettingsPreflight(t *testing.T) {
	ctx := context.Background()
	a, _, _ := newACPAdapter(t, Options{}, nil)
	mcp := &adapter.MCPServer{Name: "swk", Command: os.Args[0], Args: []string{"mcp"}}
	col := &collector{}
	h, err := a.Start(ctx, adapter.StartSpec{Cwd: t.TempDir(), Sandbox: "read-only", ApprovalPolicy: "on-request", MCP: mcp}, col.sink)
	if err != nil {
		t.Fatal(err)
	}

	// Edits and commands are denied automatically without asking a person.
	col.turn(t, h, "WRITEPERM", "completed")
	col.turn(t, h, "APPROVE", "completed")
	// Fleet tools still work in read-only sessions.
	col.turn(t, h, "LAZYMCP", "completed")

	for _, e := range col.all() {
		if e.Kind == model.KindApprovalRequested {
			t.Fatalf("unexpected approval prompt in read-only session: %+v", e.Payload)
		}
	}
	msgs := items(col.all(), model.KindItemCompleted, "agentMessage")
	if len(msgs) != 3 || msgs[0].Text != "write denied" || msgs[1].Text != "declined" || msgs[2].Text != "lazy mcp allow_once" {
		t.Fatalf("msgs %+v", msgs)
	}
	col.waitFor(t, 0, "write denied warning", func(e adapter.Event) bool {
		w, ok := e.Payload.(model.ErrorEvent)
		return ok && e.Kind == model.KindWarning && strings.Contains(w.Message, "read-only session denied file edit")
	})
	col.waitFor(t, 0, "command denied warning", func(e adapter.Event) bool {
		w, ok := e.Payload.(model.ErrorEvent)
		return ok && e.Kind == model.KindWarning && strings.Contains(w.Message, "read-only session denied command")
	})

	// A read permission request still relays to the user.
	from := len(col.all())
	if err := h.Deliver(ctx, adapter.Input{Text: "READPERM"}, adapter.DeliverQueue); err != nil {
		t.Fatal(err)
	}
	idx := col.waitFor(t, from, "read approval", func(e adapter.Event) bool { return e.Kind == model.KindApprovalRequested })
	req := col.all()[idx].Payload.(model.ApprovalRequested)
	if err := h.Resolve(ctx, req.ApprovalID, "accept"); err != nil {
		t.Fatal(err)
	}
	col.waitFor(t, idx, "read done", turnDone("completed"))

	// Permissive or unreadable settings.json fails closed on read-only agy acp.
	for name, body := range map[string]string{
		"write allow":     `{"permissions":{"allow":["write_file(*)"]}}`,
		"wildcard allow":  `{"permissions":{"allow":["*"]}}`,
		"always proceed":  `{"toolPermission":"always-proceed"}`,
		"invalid json":    `{bad`,
		"bad deny format": `{"permissions":{"deny":"write_file(*)"}}`,
	} {
		t.Run("fail-closed-"+name, func(t *testing.T) {
			sp := filepath.Join(t.TempDir(), "settings.json")
			_ = os.WriteFile(sp, []byte(body), 0o600)
			a2, log, _ := newACPAdapter(t, Options{SettingsPath: sp}, nil)
			if _, err := a2.Start(ctx, adapter.StartSpec{Cwd: t.TempDir(), Sandbox: "read-only", ApprovalPolicy: "on-request"}, (&collector{}).sink); err == nil {
				t.Fatalf("%s: read-only session started despite unsafe settings.json", name)
			}
			if len(invocations(t, log)) != 0 {
				t.Fatalf("%s: agy acp was started", name)
			}
		})
	}

	// Pre-approved command rules warn (cannot be overridden without --settings).
	spCmd := filepath.Join(t.TempDir(), "settings.json")
	_ = os.WriteFile(spCmd, []byte(`{"permissions":{"allow":["command(git)"]}}`), 0o600)
	aCmd, _, _ := newACPAdapter(t, Options{SettingsPath: spCmd}, nil)
	colCmd := &collector{}
	if _, err := aCmd.Start(ctx, adapter.StartSpec{Cwd: t.TempDir(), Sandbox: "read-only", ApprovalPolicy: "on-request"}, colCmd.sink); err != nil {
		t.Fatal(err)
	}
	colCmd.waitFor(t, 0, "command allow warning", func(e adapter.Event) bool {
		w, ok := e.Payload.(model.ErrorEvent)
		return ok && e.Kind == model.KindWarning && strings.Contains(w.Message, "command(git)")
	})

	// Future agy acp supporting --settings passes the read-only --settings JSON.
	aFuture, logF, _ := newACPAdapter(t, Options{}, map[string]string{"SWK_FAKE_AGY_ACP_SETTINGS": "1"})
	if _, err := aFuture.Start(ctx, adapter.StartSpec{Cwd: t.TempDir(), Sandbox: "read-only", ApprovalPolicy: "on-request"}, (&collector{}).sink); err != nil {
		t.Fatal(err)
	}
	inv := invocations(t, logF)
	if len(inv) != 1 || argAfter(inv[0].Argv, "--settings") != `{"agentMode":"","permissions":{"deny":["write_file(*)"]}}` {
		t.Fatalf("future acp --settings argv %+v", inv)
	}
}

// Protocol selection: headless override, per_turn headless, acp required error,
// and unknown protocol error.
func TestACPProtocolOptions(t *testing.T) {
	ctx := context.Background()

	// protocol="headless" forces stream-json even when binary offers acp.
	aH, logH, _ := newACPAdapter(t, Options{Protocol: "headless"}, nil)
	colH := &collector{}
	hH, err := aH.Start(ctx, adapter.StartSpec{Cwd: t.TempDir()}, colH.sink)
	if err != nil {
		t.Fatal(err)
	}
	if hH.Caps().Steer || hH.Caps().Images || hH.Caps().Approve {
		t.Fatalf("headless caps %+v", hH.Caps())
	}
	colH.turn(t, hH, "hi", "completed")
	if inv := invocations(t, logH); len(inv) != 1 || inv[0].Argv[0] == "acp" {
		t.Fatalf("expected headless invocation, got %+v", inv)
	}

	// per_turn with default protocol uses headless.
	aPT, logPT, _ := newACPAdapter(t, Options{PerTurn: true}, nil)
	colPT := &collector{}
	hPT, err := aPT.Start(ctx, adapter.StartSpec{Cwd: t.TempDir()}, colPT.sink)
	if err != nil {
		t.Fatal(err)
	}
	colPT.turn(t, hPT, "hi", "completed")
	if inv := invocations(t, logPT); len(inv) != 1 || inv[0].Argv[0] == "acp" {
		t.Fatalf("expected headless per_turn invocation, got %+v", inv)
	}

	// protocol="acp" with per_turn is refused.
	aBadPT, _, _ := newACPAdapter(t, Options{Protocol: "acp", PerTurn: true}, nil)
	if _, err := aBadPT.Start(ctx, adapter.StartSpec{Cwd: t.TempDir()}, (&collector{}).sink); err == nil {
		t.Fatal("accepted protocol=acp with per_turn=true")
	}

	// protocol="acp" against an older binary without acp is refused.
	aOld, _ := newAdapter(t, Options{Protocol: "acp"})
	if _, err := aOld.Start(ctx, adapter.StartSpec{Cwd: t.TempDir()}, (&collector{}).sink); err == nil || !strings.Contains(err.Error(), "acp subcommand") {
		t.Fatalf("old binary with protocol=acp: %v", err)
	}

	// Unknown protocol is refused.
	aUnk, _, _ := newACPAdapter(t, Options{Protocol: "bogus"}, nil)
	if _, err := aUnk.Start(ctx, adapter.StartSpec{Cwd: t.TempDir()}, (&collector{}).sink); err == nil {
		t.Fatal("accepted unknown protocol")
	}
}

// Sandboxed writable agy acp sessions pass --add-dir <CacheDir> and set
// XDG_CACHE_HOME and CCACHE_DIR (without overriding explicit values). Read-only
// sessions do not add a writable cache directory.
func TestACPSessionCacheDir(t *testing.T) {
	ctx := context.Background()
	cacheDir := t.TempDir()

	// workspace-write sets --add-dir, XDG_CACHE_HOME, and CCACHE_DIR.
	a, log, _ := newACPAdapter(t, Options{}, nil)
	if _, err := a.Start(ctx, adapter.StartSpec{
		Cwd: t.TempDir(), Sandbox: "workspace-write", ApprovalPolicy: "on-request", CacheDir: cacheDir,
	}, (&collector{}).sink); err != nil {
		t.Fatal(err)
	}
	inv := invocations(t, log)
	if len(inv) != 1 || argAfter(inv[0].Argv, "--add-dir") != cacheDir {
		t.Fatalf("missing --add-dir %q in %+v", cacheDir, inv)
	}
	if inv[0].XDGCacheHome != cacheDir || inv[0].CCacheDir != cacheDir {
		t.Fatalf("cache env %+v, want %q", inv[0], cacheDir)
	}

	// Explicit XDG_CACHE_HOME in session env is preserved; CCACHE_DIR still gets cacheDir.
	a2, log2, _ := newACPAdapter(t, Options{}, nil)
	if _, err := a2.Start(ctx, adapter.StartSpec{
		Cwd: t.TempDir(), Sandbox: "workspace-write", ApprovalPolicy: "on-request", CacheDir: cacheDir,
		Env: map[string]string{"XDG_CACHE_HOME": "/custom/xdg"},
	}, (&collector{}).sink); err != nil {
		t.Fatal(err)
	}
	inv2 := invocations(t, log2)
	if len(inv2) != 1 || inv2[0].XDGCacheHome != "/custom/xdg" || inv2[0].CCacheDir != cacheDir {
		t.Fatalf("custom XDG_CACHE_HOME env %+v", inv2)
	}

	// read-only does NOT pass --add-dir.
	aRO, logRO, _ := newACPAdapter(t, Options{}, nil)
	if _, err := aRO.Start(ctx, adapter.StartSpec{
		Cwd: t.TempDir(), Sandbox: "read-only", ApprovalPolicy: "on-request", CacheDir: cacheDir,
	}, (&collector{}).sink); err != nil {
		t.Fatal(err)
	}
	if invRO := invocations(t, logRO); len(invRO) != 1 || hasArgs(invRO[0].Argv, "--add-dir") {
		t.Fatalf("read-only passed --add-dir: %+v", invRO)
	}
}

// ACP startup/resume errors get actionable agy hints.
func TestACPErrorHints(t *testing.T) {
	ctx := context.Background()

	// Auth failure on session/new hints to sign in interactively.
	aAuth, _, _ := newACPAdapter(t, Options{}, map[string]string{acptest.EnvAgyAuthErr: "1"})
	if _, err := aAuth.Start(ctx, adapter.StartSpec{Cwd: t.TempDir(), Sandbox: "workspace-write", ApprovalPolicy: "on-request"}, (&collector{}).sink); err == nil ||
		!strings.Contains(err.Error(), "running agy interactively") {
		t.Fatalf("want interactive login hint, got %v", err)
	}

	// Missing conversation on session/resume hints about `agy conversations clean`.
	aRes, _, _ := newACPAdapter(t, Options{}, nil)
	if _, err := aRes.Resume(ctx, model.NativeRef{Harness: Harness, ID: "fake_gone"}, adapter.StartSpec{
		Cwd: t.TempDir(), Sandbox: "workspace-write", ApprovalPolicy: "on-request",
	}, (&collector{}).sink); err == nil || !strings.Contains(err.Error(), "agy conversations clean") {
		t.Fatalf("want missing conversation hint, got %v", err)
	}
}

// agy acp sessions advertise Caps.Steer and steer running turns (with text and
// images) via concurrent session/prompt while refusing steers during open
// approval prompts with ErrBusy.
func TestACPSteer(t *testing.T) {
	ctx := context.Background()
	a, _, state := newACPAdapter(t, Options{}, nil)
	col := &collector{}
	h, err := a.Start(ctx, adapter.StartSpec{Cwd: t.TempDir(), ApprovalPolicy: "on-request", Sandbox: "workspace-write"}, col.sink)
	if err != nil {
		t.Fatal(err)
	}
	if !h.Caps().Steer {
		t.Fatalf("agy acp should advertise Caps.Steer: %+v", h.Caps())
	}

	// Steer a running turn with an image attached.
	from := len(col.all())
	if err := h.Deliver(ctx, adapter.Input{Text: "SLOW"}, adapter.DeliverQueue); err != nil {
		t.Fatal(err)
	}
	col.waitFor(t, from, "slow delta", func(e adapter.Event) bool {
		_, ok := e.Payload.(model.ItemDelta)
		return ok
	})
	png := testPNGBytes(t)
	if err := h.Deliver(ctx, adapter.Input{
		Text:   "check this",
		Images: []model.Attachment{{Name: "s.png", MIME: "image/png", Data: png}},
	}, adapter.DeliverSteer); err != nil {
		t.Fatalf("steer with image: %v", err)
	}
	col.waitFor(t, from, "steered turn done", turnDone("completed"))
	waitIdle(t, h)
	msgs := items(col.all()[from:], model.KindItemCompleted, "agentMessage")
	if len(msgs) != 2 || !strings.Contains(msgs[1].Text, "steered: check this") || !strings.Contains(msgs[1].Text, attach.SHA256(png)) {
		t.Fatalf("steered msgs %+v", msgs)
	}
	s, err := acptest.ReadSession(state, h.Ref().ID)
	if err != nil || len(s.Images) != 1 || s.Images[0].SHA256 != attach.SHA256(png) {
		t.Fatalf("steer image not recorded: %+v %v", s, err)
	}

	// Steering while waiting for approval returns ErrBusy and leaves the prompt intact.
	from = len(col.all())
	if err := h.Deliver(ctx, adapter.Input{Text: "AUTOREVIEW"}, adapter.DeliverQueue); err != nil {
		t.Fatal(err)
	}
	idx := col.waitFor(t, from, "approval request", func(e adapter.Event) bool { return e.Kind == model.KindApprovalRequested })
	req := col.all()[idx].Payload.(model.ApprovalRequested)
	if err := h.Deliver(ctx, adapter.Input{Text: "wait"}, adapter.DeliverSteer); !errors.Is(err, adapter.ErrBusy) {
		t.Fatalf("steer during approval: %v, want ErrBusy", err)
	}
	if err := h.Resolve(ctx, req.ApprovalID, "accept"); err != nil {
		t.Fatal(err)
	}
	col.waitFor(t, idx, "approval turn done", turnDone("completed"))
	waitIdle(t, h)
}
