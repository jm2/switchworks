// SPDX-License-Identifier: GPL-3.0-or-later

package e2e

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jm2/switchworks/internal/acp/acptest"
	"github.com/jm2/switchworks/internal/apiclient"
	"github.com/jm2/switchworks/internal/attach"
	"github.com/jm2/switchworks/internal/harness"
	"github.com/jm2/switchworks/internal/model"
	"github.com/jm2/switchworks/internal/node"
)

type agyE2EInvocation struct {
	Argv         []string `json:"argv"`
	XDGCacheHome string   `json:"xdg_cache_home,omitempty"`
	CCacheDir    string   `json:"ccache_dir,omitempty"`
	NoAutoUpdate string   `json:"no_auto_update,omitempty"`
}

func fakeAgyE2E() {
	args := os.Args[1:]
	if len(args) == 1 && args[0] == "--help" {
		_, _ = io.WriteString(os.Stderr, "Usage of agy:\n\nCommands:\n  acp  Start an ACP (Agent Client Protocol) server over stdio\n")
		os.Exit(2)
	}
	if len(args) >= 2 && args[0] == "acp" && args[1] == "--help" {
		_, _ = io.WriteString(os.Stderr, "Usage of agy acp:\n  --stdio\n  --sandbox\n  --add-dir\n  --dangerously-skip-permissions\n  --disable-telemetry\n")
		os.Exit(0)
	}
	if len(args) >= 1 && args[0] == "acp" {
		if p := os.Getenv("SWK_FAKE_AGY_E2E_LOG"); p != "" {
			b, _ := json.Marshal(agyE2EInvocation{
				Argv:         args,
				XDGCacheHome: os.Getenv("XDG_CACHE_HOME"),
				CCacheDir:    os.Getenv("CCACHE_DIR"),
				NoAutoUpdate: os.Getenv("AGY_CLI_DISABLE_AUTO_UPDATE"),
			})
			if f, err := os.OpenFile(p, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600); err == nil {
				_, _ = fmt.Fprintf(f, "%s\n", b)
				_ = f.Close()
			}
		}
		_ = os.Setenv(acptest.EnvAgy, "1")
		acptest.Run(os.Stdin, os.Stdout, os.Getenv("SWK_FAKE_ACP_STATE"))
		os.Exit(0)
	}
	os.Exit(1)
}

type agyNode struct {
	*runningNode
	dir      string
	cfg      node.Config
	stateDir string
	logPath  string
}

func startAgyNode(t *testing.T, c *apiclient.Client, host string) *agyNode {
	t.Helper()
	tok, err := c.EnrollToken(context.Background(), host, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if _, err := node.Enroll(context.Background(), dir, tok, false); err != nil {
		t.Fatal(err)
	}
	cfg, err := node.LoadConfig(dir)
	if err != nil {
		t.Fatal(err)
	}
	stateDir := filepath.Join(dir, "acp-state")
	logPath := filepath.Join(dir, "agy-invocations.log")
	cfg.Codex.Bin = "/nonexistent/codex"
	cfg.ACP = map[string]harness.ACPAgent{"goose": {Disabled: true}}
	cfg.Agy.Bin = os.Args[0]
	cfg.Agy.SettingsPath = filepath.Join(dir, "agy-settings.json")
	cfg.Agy.ThoughtLevel = "High"
	cfg.Agy.SessionEnv = node.SessionEnv{
		Set: map[string]string{
			"SWK_FAKE_AGY_E2E":     "1",
			"SWK_FAKE_ACP_STATE":   stateDir,
			"SWK_FAKE_AGY_E2E_LOG": logPath,
		},
	}
	cfg.FilesDir = filepath.Join(dir, "received-files")
	cfg.SessionCache.Dir = filepath.Join(dir, "session-cache")
	a := &agyNode{dir: dir, cfg: cfg, stateDir: stateDir, logPath: logPath}
	a.run(t)
	return a
}

func (a *agyNode) run(t *testing.T) {
	t.Helper()
	hopts, err := node.HarnessOptions(a.dir, a.cfg, func(f string, args ...any) { t.Logf(a.cfg.Host+": "+f, args...) })
	if err != nil {
		t.Fatal(err)
	}
	n, err := node.New(a.dir, a.cfg, hopts, hopts.Logf)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	r := &runningNode{n: n, cancel: cancel, done: make(chan struct{})}
	go func() {
		_ = n.Run(ctx)
		close(r.done)
	}()
	a.runningNode = r
}

func readAgyInvocations(t *testing.T, path string) []agyE2EInvocation {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var out []agyE2EInvocation
	for _, line := range strings.Split(strings.TrimSpace(string(b)), "\n") {
		if line == "" {
			continue
		}
		var inv agyE2EInvocation
		if err := json.Unmarshal([]byte(line), &inv); err != nil {
			t.Fatalf("parse invocation %q: %v", line, err)
		}
		out = append(out, inv)
	}
	return out
}

func argAfterValue(argv []string, flag string) string {
	for i := 0; i+1 < len(argv); i++ {
		if argv[i] == flag {
			return argv[i+1]
		}
	}
	return ""
}

// callSwkMCP starts the swk MCP server entry passed over ACP and invokes
// fleet_list, proving the real swk mcp binary, node local API, and coordinator
// work end-to-end with the credentials handed to agy acp.
func callSwkMCP(t *testing.T, mcpServers json.RawMessage) string {
	t.Helper()
	var srvs []struct {
		Name    string   `json:"name"`
		Command string   `json:"command"`
		Args    []string `json:"args"`
		Env     []struct {
			Name  string `json:"name"`
			Value string `json:"value"`
		} `json:"env"`
	}
	if err := json.Unmarshal(mcpServers, &srvs); err != nil {
		t.Fatalf("unmarshal mcpServers %s: %v", mcpServers, err)
	}
	if len(srvs) != 1 || srvs[0].Name != "swk" {
		t.Fatalf("mcpServers = %+v", srvs)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, srvs[0].Command, srvs[0].Args...)
	cmd.Env = append([]string(nil), os.Environ()...)
	for _, e := range srvs[0].Env {
		cmd.Env = append(cmd.Env, e.Name+"="+e.Value)
	}
	in, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		_ = in.Close()
		_ = cmd.Wait()
	}()
	br := bufio.NewReader(out)
	send := func(v any) string {
		b, _ := json.Marshal(v)
		if _, err := fmt.Fprintf(in, "%s\n", b); err != nil {
			t.Fatal(err)
		}
		line, err := br.ReadString('\n')
		if err != nil {
			t.Fatalf("read mcp reply: %v", err)
		}
		return line
	}
	initReply := send(map[string]any{
		"jsonrpc": "2.0", "id": 1, "method": "initialize",
		"params": map[string]any{"protocolVersion": "2025-11-25", "capabilities": map[string]any{}, "clientInfo": map[string]any{"name": "e2e", "version": "1"}},
	})
	if strings.Contains(initReply, `"error"`) {
		t.Fatalf("mcp initialize failed: %s", initReply)
	}
	callReply := send(map[string]any{
		"jsonrpc": "2.0", "id": 2, "method": "tools/call",
		"params": map[string]any{"name": "fleet_list", "arguments": map[string]any{}},
	})
	if strings.Contains(callReply, `"error"`) {
		t.Fatalf("mcp fleet_list failed: %s", callReply)
	}
	return callReply
}

// TestAgyACPFlow exercises agy over ACP end-to-end through the coordinator,
// mTLS node, agyad, acpad, swk mcp, and API client.
func TestAgyACPFlow(t *testing.T) {
	ctx := context.Background()
	coordDir := t.TempDir()
	co := startCoordinator(t, coordDir, "127.0.0.1:0", "127.0.0.1:0")
	defer co.stop()
	c := apiClient(t, coordDir)

	na := startAgyNode(t, c, "devbox")
	defer func() { na.stop(t) }() // na is restarted below
	waitOnline(t, c, "devbox")

	// Node advertises agy and image support for agy.
	hosts, err := c.Hosts(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(hosts) != 1 || !slices.Equal(hosts[0].Adapters, []string{"agy"}) || !slices.Equal(hosts[0].Images, []string{"agy"}) {
		t.Fatalf("hosts = %+v", hosts)
	}

	// Spawn workspace-write session with initial prompt.
	work := t.TempDir()
	sess, err := c.Spawn(ctx, model.SpawnSpec{
		Host: "devbox", Name: "work", Harness: "agy", Cwd: work,
		Sandbox: "workspace-write", ApprovalPolicy: "on-request", Prompt: "hello",
	})
	if err != nil {
		t.Fatal(err)
	}
	w := watch(c, sess.ID)
	defer w.cancel()
	i := w.waitFor(t, "registration", 0, kind(model.KindSessionRegistered))
	i = w.waitFor(t, "first reply", i, agentSaid("echo: hello"))
	i = w.waitFor(t, "first turn done", i, turnEnded("completed"))
	waitStatus(t, c, sess.ID, model.StatusIdle)

	sv, err := c.Session(ctx, sess.ID)
	if err != nil {
		t.Fatal(err)
	}
	if sv.NativeRef == nil || sv.NativeRef.Harness != "agy" {
		t.Fatalf("native ref %+v", sv.NativeRef)
	}
	if !sv.Caps.Steer || !sv.Caps.Approve || !sv.Caps.Images || !sv.Caps.Policy || !sv.Caps.Interrupt {
		t.Fatalf("unexpected caps %+v", sv.Caps)
	}

	// ACP session received mode=auto, thought_level=High, per-session swk MCP,
	// and eagerMcpServers=["swk"], with no workspace or settings.json writes.
	fakeS, err := acptest.ReadSession(na.stateDir, sv.NativeRef.ID)
	if err != nil {
		t.Fatal(err)
	}
	if fakeS.Config["mode"] != "auto" || fakeS.Config["thought_level"] != "High" {
		t.Fatalf("session config %+v", fakeS.Config)
	}
	if !strings.Contains(string(fakeS.SessionMeta), `"eagerMcpServers"`) || !strings.Contains(string(fakeS.SessionMeta), `"swk"`) {
		t.Fatalf("session _meta %s", fakeS.SessionMeta)
	}
	if _, err := os.Stat(filepath.Join(work, ".agents")); !os.IsNotExist(err) {
		t.Fatalf(".agents created in ACP mode: %v", err)
	}
	if _, err := os.Stat(na.cfg.Agy.SettingsPath); !os.IsNotExist(err) {
		t.Fatalf("settings.json created in ACP mode: %v", err)
	}

	// Verify per-session cache dir (--add-dir, XDG_CACHE_HOME, CCACHE_DIR) and
	// telemetry/auto-update defaults.
	invs := readAgyInvocations(t, na.logPath)
	realCacheRoot, _ := filepath.EvalSymlinks(na.cfg.SessionCache.Dir)
	wantCache := filepath.Join(realCacheRoot, sess.ID)
	if len(invs) != 1 || !slices.Contains(invs[0].Argv, "--sandbox") || !slices.Contains(invs[0].Argv, "--disable-telemetry") {
		t.Fatalf("invocations %+v", invs)
	}
	if argAfterValue(invs[0].Argv, "--add-dir") != wantCache || invs[0].XDGCacheHome != wantCache || invs[0].CCacheDir != wantCache || invs[0].NoAutoUpdate != "1" {
		t.Fatalf("cache/env mismatch: inv=%+v wantCache=%q", invs[0], wantCache)
	}

	// Exercise the real `swk mcp` process using the exact server entry handed
	// to agy acp over ACP.
	mcpReply := callSwkMCP(t, fakeS.McpServers)
	if !strings.Contains(mcpReply, "devbox/work") {
		t.Fatalf("fleet_list via swk mcp did not list devbox/work: %s", mcpReply)
	}

	// Fleet MCP tool calls (both lazy call_mcp_tool and eager mcp_swk_*)
	// auto-approve without prompting a person.
	if _, err := c.Send(ctx, sess.ID, "LAZYMCP", "queue", ""); err != nil {
		t.Fatal(err)
	}
	i = w.waitFor(t, "lazy mcp done", i, agentSaid("lazy mcp allow_once"))
	i = w.waitFor(t, "lazy mcp turn done", i, turnEnded("completed"))
	if _, err := c.Send(ctx, sess.ID, "EAGERMCP", "queue", ""); err != nil {
		t.Fatal(err)
	}
	i = w.waitFor(t, "eager mcp done", i, agentSaid("eager mcp allow_once"))
	i = w.waitFor(t, "eager mcp turn done", i, turnEnded("completed"))
	waitStatus(t, c, sess.ID, model.StatusIdle)

	// Mid-turn steering via concurrent session/prompt: steers into the running
	// turn without cancelling it and completes as one Switchworks turn.
	if _, err := c.Send(ctx, sess.ID, "SLOW", "queue", ""); err != nil {
		t.Fatal(err)
	}
	i = w.waitFor(t, "slow turn started", i, kind(model.KindItemDelta))
	sr, err := c.Send(ctx, sess.ID, "focus on tests", "steer", "")
	if err != nil {
		t.Fatal(err)
	}
	if sr.Mode != model.ModeSteer {
		t.Fatalf("steer send mode=%q, want %q", sr.Mode, model.ModeSteer)
	}
	i = w.waitFor(t, "steered reply", i, agentSaid("steered: focus on tests"))
	i = w.waitFor(t, "steered turn done", i, turnEnded("completed"))
	waitStatus(t, c, sess.ID, model.StatusIdle)

	// Approval round-trip (with agy autoReview reason) through the coordinator;
	// a steer sent while waiting for approval falls back cleanly to queueing
	// and runs as the next turn after the approval is answered.
	if _, err := c.Send(ctx, sess.ID, "AUTOREVIEW", "queue", ""); err != nil {
		t.Fatal(err)
	}
	j := w.waitFor(t, "approval request", i, kind(model.KindApprovalRequested))
	var req model.ApprovalRequested
	w.mu.Lock()
	_ = json.Unmarshal(w.evs[j].Payload, &req)
	w.mu.Unlock()
	if req.Kind != "command" || req.Reason != "command touches outside workspace" || !slices.Equal(req.Decisions, []string{"accept", "decline", "cancel"}) {
		t.Fatalf("approval request %+v", req)
	}
	waitStatus(t, c, sess.ID, model.StatusWaitingApproval)
	fb, err := c.Send(ctx, sess.ID, "after approval", "steer", "")
	if err != nil {
		t.Fatal(err)
	}
	if fb.Mode != model.ModeQueue {
		t.Fatalf("steer during approval mode=%q, want %q", fb.Mode, model.ModeQueue)
	}
	if err := c.Approve(ctx, sess.ID, req.ApprovalID, "accept"); err != nil {
		t.Fatal(err)
	}
	i = w.waitFor(t, "approved reply", j, agentSaid("approved allow_once"))
	i = w.waitFor(t, "approval turn done", i, turnEnded("completed"))
	i = w.waitFor(t, "queued fallback reply", i, agentSaid("echo: after approval"))
	i = w.waitFor(t, "queued fallback turn done", i, turnEnded("completed"))
	waitStatus(t, c, sess.ID, model.StatusIdle)

	// Image attachment delivered as an ACP image content block.
	shot := pngImage(t, 24, 16)
	sum := attach.SHA256(shot)
	if _, err := c.Send(ctx, sess.ID, "check screenshot", "queue", "", model.Attachment{Name: "shot.png", Data: shot}); err != nil {
		t.Fatal(err)
	}
	i = w.waitFor(t, "image reply", i, agentSaid("sha256="+sum))
	i = w.waitFor(t, "image turn done", i, turnEnded("completed"))
	waitStatus(t, c, sess.ID, model.StatusIdle)
	fakeS, _ = acptest.ReadSession(na.stateDir, sv.NativeRef.ID)
	if len(fakeS.Images) != 1 || fakeS.Images[0].SHA256 != sum {
		t.Fatalf("fake session images %+v", fakeS.Images)
	}

	// Live approval policy switching via session/set_config_option.
	if err := c.SetPolicy(ctx, sess.ID, "never"); err != nil {
		t.Fatalf("SetPolicy(never): %v", err)
	}
	fakeS, _ = acptest.ReadSession(na.stateDir, sv.NativeRef.ID)
	if fakeS.Config["mode"] != "accept-edits" {
		t.Fatalf("after never: mode=%q", fakeS.Config["mode"])
	}
	if err := c.SetPolicy(ctx, sess.ID, "untrusted"); err != nil {
		t.Fatalf("SetPolicy(untrusted): %v", err)
	}
	fakeS, _ = acptest.ReadSession(na.stateDir, sv.NativeRef.ID)
	if fakeS.Config["mode"] != "default" {
		t.Fatalf("after untrusted: mode=%q", fakeS.Config["mode"])
	}

	// Node restart: session reopens with session/resume (not session/load),
	// keeping eagerMcpServers and delivering a message sent while offline.
	na.stop(t)
	waitStatus(t, c, sess.ID, model.StatusOffline)
	if _, err := c.Send(ctx, sess.ID, "while down", "queue", ""); err != nil {
		t.Fatal(err)
	}
	na.run(t)
	waitOnline(t, c, "devbox")
	i = w.waitFor(t, "resumed registration", i, func(e model.Event) bool {
		var p model.SessionRegistered
		_ = json.Unmarshal(e.Payload, &p)
		return e.Kind == model.KindSessionRegistered && p.Resumed
	})
	i = w.waitFor(t, "offline message delivered", i, agentSaid("echo: while down"))
	i = w.waitFor(t, "offline turn done", i, turnEnded("completed"))
	waitStatus(t, c, sess.ID, model.StatusIdle)
	fakeS, _ = acptest.ReadSession(na.stateDir, sv.NativeRef.ID)
	if fakeS.Resumes != 1 || fakeS.Loads != 0 || !strings.Contains(string(fakeS.SessionMeta), `"eagerMcpServers"`) {
		t.Fatalf("after restart: resumes=%d loads=%d meta=%s", fakeS.Resumes, fakeS.Loads, fakeS.SessionMeta)
	}

	// Read-only session locks policy, denies writes/commands without prompting,
	// and does not add a writable cache dir.
	ro, err := c.Spawn(ctx, model.SpawnSpec{
		Host: "devbox", Name: "ro", Harness: "agy", Cwd: t.TempDir(),
		Sandbox: "read-only", ApprovalPolicy: "on-request",
	})
	if err != nil {
		t.Fatal(err)
	}
	wro := watch(c, ro.ID)
	defer wro.cancel()
	ri := wro.waitFor(t, "ro registration", 0, kind(model.KindSessionRegistered))
	waitStatus(t, c, ro.ID, model.StatusIdle)
	roView, _ := c.Session(ctx, ro.ID)
	if roView.Caps.Policy {
		t.Fatalf("read-only session advertised Caps.Policy: %+v", roView.Caps)
	}
	if err := c.SetPolicy(ctx, ro.ID, "never"); err == nil {
		t.Fatal("SetPolicy succeeded on read-only agy session")
	}
	if _, err := c.Send(ctx, ro.ID, "WRITEPERM", "queue", ""); err != nil {
		t.Fatal(err)
	}
	ri = wro.waitFor(t, "ro write denied", ri, agentSaid("write denied"))
	ri = wro.waitFor(t, "ro write turn done", ri, turnEnded("completed"))
	if _, err := c.Send(ctx, ro.ID, "APPROVE", "queue", ""); err != nil {
		t.Fatal(err)
	}
	ri = wro.waitFor(t, "ro cmd denied", ri, agentSaid("declined"))
	wro.waitFor(t, "ro cmd turn done", ri, turnEnded("completed"))
	wro.mu.Lock()
	for _, ev := range wro.evs {
		if ev.Kind == model.KindApprovalRequested {
			t.Fatalf("read-only session prompted for approval: %s", ev.Payload)
		}
	}
	wro.mu.Unlock()
	invs = readAgyInvocations(t, na.logPath)
	if last := invs[len(invs)-1]; slices.Contains(last.Argv, "--add-dir") {
		t.Fatalf("read-only agy passed --add-dir: %+v", last)
	}

	// Stopping sessions closes ACP sessions and removes the session cache dir.
	if err := c.Stop(ctx, sess.ID); err != nil {
		t.Fatal(err)
	}
	if err := c.Stop(ctx, ro.ID); err != nil {
		t.Fatal(err)
	}
	waitStatus(t, c, sess.ID, model.StatusStopped)
	waitStatus(t, c, ro.ID, model.StatusStopped)
	if _, err := os.Stat(wantCache); !os.IsNotExist(err) {
		t.Fatalf("session cache dir kept after stop: %v", err)
	}
	fakeS, _ = acptest.ReadSession(na.stateDir, sv.NativeRef.ID)
	if !fakeS.Closed {
		t.Fatal("Stop did not call session/close on agy acp")
	}
}
