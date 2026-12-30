// SPDX-License-Identifier: GPL-3.0-or-later

package acpad

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jm2/switchworks/internal/acp"
	"github.com/jm2/switchworks/internal/acp/acptest"
	"github.com/jm2/switchworks/internal/adapter"
	"github.com/jm2/switchworks/internal/model"
)

func TestMain(m *testing.M) {
	if acptest.MaybeRun() {
		return
	}
	os.Exit(m.Run())
}

type rec struct {
	mu  sync.Mutex
	evs []adapter.Event
	ch  chan struct{}
}

func newRec() *rec { return &rec{ch: make(chan struct{}, 1)} }

func (r *rec) sink(e adapter.Event) {
	r.mu.Lock()
	r.evs = append(r.evs, e)
	r.mu.Unlock()
	select {
	case r.ch <- struct{}{}:
	default:
	}
}

func (r *rec) all() []adapter.Event {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]adapter.Event(nil), r.evs...)
}

// waitFor waits until an event satisfies f and returns it.
func (r *rec) waitFor(t *testing.T, what string, f func(adapter.Event) bool) adapter.Event {
	t.Helper()
	deadline := time.After(15 * time.Second)
	for {
		for _, e := range r.all() {
			if f(e) {
				return e
			}
		}
		select {
		case <-r.ch:
		case <-deadline:
			t.Fatalf("timed out waiting for %s; events:\n%s", what, dump(r.all()))
		}
	}
}

func dump(evs []adapter.Event) string {
	var b strings.Builder
	for _, e := range evs {
		p, _ := json.Marshal(e.Payload)
		b.WriteString(e.Kind + " " + string(p) + "\n")
	}
	return b.String()
}

func kind(k string) func(adapter.Event) bool {
	return func(e adapter.Event) bool { return e.Kind == k }
}

// waitTurns waits until n turns have completed and returns the last one.
func (r *rec) waitTurns(t *testing.T, n int) model.TurnCompleted {
	t.Helper()
	deadline := time.After(15 * time.Second)
	for {
		var last model.TurnCompleted
		seen := 0
		for _, e := range r.all() {
			if p, ok := e.Payload.(model.TurnCompleted); ok {
				seen++
				last = p
			}
		}
		if seen >= n {
			return last
		}
		select {
		case <-r.ch:
		case <-deadline:
			t.Fatalf("timed out waiting for %d turns; events:\n%s", n, dump(r.all()))
		}
	}
}

func (r *rec) countTurns() int {
	n := 0
	for _, e := range r.all() {
		if e.Kind == model.KindTurnCompleted {
			n++
		}
	}
	return n
}

// turn delivers a prompt and waits for its completion event.
func (r *rec) turn(t *testing.T, h adapter.Handle, text string) model.TurnCompleted {
	t.Helper()
	n := r.countTurns()
	if err := h.Deliver(context.Background(), adapter.Input{Text: text}, adapter.DeliverQueue); err != nil {
		t.Fatalf("deliver %q: %v", text, err)
	}
	last := r.waitTurns(t, n+1)
	waitStatus(t, h, model.StatusIdle)
	return last
}

func waitStatus(t *testing.T, h adapter.Handle, want string) {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for h.Status() != want {
		if time.Now().After(deadline) {
			t.Fatalf("status %q, want %q", h.Status(), want)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func items(evs []adapter.Event, k, itemType string) []model.Item {
	var out []model.Item
	for _, e := range evs {
		if e.Kind == k {
			if it, ok := e.Payload.(model.Item); ok && it.ItemType == itemType {
				out = append(out, it)
			}
		}
	}
	return out
}

func testAdapter(t *testing.T, extraEnv map[string]string) (*Adapter, string) {
	t.Helper()
	state := t.TempDir()
	env := acptest.Env(state)
	for k, v := range extraEnv {
		env[k] = v
	}
	a := New(Config{Harness: "fake", Bin: os.Args[0], Env: env, Logf: t.Logf})
	if os.Getenv("ACPAD_TAP") != "" {
		a.cfg.Tap = func(dir string, line []byte) { t.Logf("%s %s", dir, line) }
	}
	t.Cleanup(func() { _ = a.Close() })
	return a, state
}

func start(t *testing.T, a *Adapter, spec adapter.StartSpec) (adapter.Handle, *rec) {
	t.Helper()
	r := newRec()
	if spec.Cwd == "" {
		spec.Cwd = t.TempDir()
	}
	h, err := a.Start(context.Background(), spec, r.sink)
	if err != nil {
		t.Fatal(err)
	}
	return h, r
}

func TestTurnStreamsAndUsage(t *testing.T) {
	a, _ := testAdapter(t, nil)
	h, r := start(t, a, adapter.StartSpec{})
	reg := r.waitFor(t, "registered", kind(model.KindSessionRegistered)).Payload.(model.SessionRegistered)
	if reg.NativeRef.Harness != "fake" || !strings.HasPrefix(reg.NativeRef.ID, "fake_") {
		t.Fatalf("registered %+v", reg)
	}
	if reg.Caps.Steer || !reg.Caps.Approve || !reg.Caps.Interrupt {
		t.Fatalf("caps %+v", reg.Caps)
	}
	if reg.Model != "mock-small" || reg.Provider != "goose" {
		t.Fatalf("model/provider %q/%q", reg.Model, reg.Provider)
	}
	tc := r.turn(t, h, "hello")
	if tc.Status != "completed" {
		t.Fatalf("turn %+v", tc)
	}
	evs := r.all()
	msgs := items(evs, model.KindItemCompleted, "agentMessage")
	if len(msgs) != 1 || msgs[0].Text != "echo: hello" {
		t.Fatalf("messages %+v\n%s", msgs, dump(evs))
	}
	var deltas strings.Builder
	for _, e := range evs {
		if d, ok := e.Payload.(model.ItemDelta); ok {
			deltas.WriteString(d.Text)
		}
	}
	if deltas.String() != "echo: hello" {
		t.Fatalf("deltas %q", deltas.String())
	}
	if u := items(evs, model.KindItemStarted, "userMessage"); len(u) != 1 {
		t.Fatalf("user message items %d", len(u))
	}
	// Usage: the fake reports cumulative totals of 100, 200, ...
	r.turn(t, h, "again")
	var usages []model.UsageEvent
	for _, e := range r.all() {
		if u, ok := e.Payload.(model.UsageEvent); ok {
			usages = append(usages, u)
		}
	}
	if len(usages) != 2 || usages[0].Total.TotalTokens != 100 || usages[1].Last.TotalTokens != 100 ||
		usages[1].Total.TotalTokens != 200 || usages[1].ContextWindow != 128000 || usages[1].Model != "mock-small" {
		t.Fatalf("usage %+v", usages)
	}
	if err := h.Deliver(context.Background(), adapter.Input{Text: "x"}, adapter.DeliverSteer); !errors.Is(err, adapter.ErrNotSupported) {
		t.Fatalf("steer: %v", err)
	}
}

func TestBusy(t *testing.T) {
	a, _ := testAdapter(t, nil)
	h, r := start(t, a, adapter.StartSpec{})
	if err := h.Deliver(context.Background(), adapter.Input{Text: "SLOW"}, adapter.DeliverQueue); err != nil {
		t.Fatal(err)
	}
	if err := h.Deliver(context.Background(), adapter.Input{Text: "second"}, adapter.DeliverQueue); !errors.Is(err, adapter.ErrBusy) {
		t.Fatalf("second deliver: %v", err)
	}
	if err := h.Interrupt(context.Background()); err != nil {
		t.Fatal(err)
	}
	tc := r.waitFor(t, "interrupted", kind(model.KindTurnCompleted)).Payload.(model.TurnCompleted)
	if tc.Status != "interrupted" {
		t.Fatalf("turn %+v", tc)
	}
	waitStatus(t, h, model.StatusIdle)
	if err := h.Interrupt(context.Background()); !errors.Is(err, adapter.ErrNotActive) {
		t.Fatalf("idle interrupt: %v", err)
	}
}

func TestConfigureModeModelProviderAndMCP(t *testing.T) {
	a, state := testAdapter(t, nil)
	h, r := start(t, a, adapter.StartSpec{Model: "mock-large", Provider: "deepseek", ApprovalPolicy: "never",
		MCP: &adapter.MCPServer{Name: "swk", Command: os.Args[0], Args: []string{"mcp"}, Env: map[string]string{"SWK_TOKEN": "t1"}}})
	reg := r.waitFor(t, "registered", kind(model.KindSessionRegistered)).Payload.(model.SessionRegistered)
	if reg.Model != "mock-large" || reg.Provider != "deepseek" {
		t.Fatalf("registered %+v", reg)
	}
	s, err := acptest.ReadSession(state, h.Ref().ID)
	if err != nil {
		t.Fatal(err)
	}
	if s.Config["mode"] != "auto" || s.Config["model"] != "mock-large" || s.Config["provider"] != "deepseek" {
		t.Fatalf("config %+v", s.Config)
	}
	var mcps []struct {
		Name    string   `json:"name"`
		Command string   `json:"command"`
		Args    []string `json:"args"`
		Env     []struct{ Name, Value string }
	}
	if err := json.Unmarshal(s.McpServers, &mcps); err != nil || len(mcps) != 1 {
		t.Fatalf("mcp servers %s: %v", s.McpServers, err)
	}
	if mcps[0].Name != "swk" || mcps[0].Args[0] != "mcp" || mcps[0].Env[0].Name != "SWK_TOKEN" || mcps[0].Env[0].Value != "t1" {
		t.Fatalf("mcp %+v", mcps[0])
	}

	// untrusted maps to goose's "approve"; a bad model is a warning only.
	h2, r2 := start(t, a, adapter.StartSpec{Model: "no-such-model", ApprovalPolicy: "untrusted"})
	w := r2.waitFor(t, "warning", kind(model.KindWarning)).Payload.(model.ErrorEvent)
	if !strings.Contains(w.Message, "no-such-model") {
		t.Fatalf("warning %+v", w)
	}
	s2, _ := acptest.ReadSession(state, h2.Ref().ID)
	if s2.Config["mode"] != "approve" || s2.Config["model"] != "mock-small" {
		t.Fatalf("config %+v", s2.Config)
	}
	if tc := r2.turn(t, h2, "works anyway"); tc.Status != "completed" {
		t.Fatalf("turn %+v", tc)
	}
}

func TestApprovals(t *testing.T) {
	a, _ := testAdapter(t, nil)
	h, r := start(t, a, adapter.StartSpec{})
	for _, c := range []struct{ decision, reply string }{
		{"accept", "approved allow_once"},
		{"acceptForSession", "approved allow_always"},
		{"decline", "declined"},
		{"declineAlways", "declined"},
	} {
		n := len(r.all())
		if err := h.Deliver(context.Background(), adapter.Input{Text: "APPROVE"}, adapter.DeliverQueue); err != nil {
			t.Fatal(err)
		}
		var ar model.ApprovalRequested
		r.waitFor(t, "approval", func(e adapter.Event) bool {
			for _, x := range r.all()[n:] {
				if p, ok := x.Payload.(model.ApprovalRequested); ok {
					ar = p
					return true
				}
			}
			return false
		})
		waitStatus(t, h, model.StatusWaitingApproval)
		if ar.Kind != "command" || ar.Command != "touch x" || strings.Join(ar.Decisions, ",") != "acceptForSession,accept,decline,declineAlways,cancel" {
			t.Fatalf("approval %+v", ar)
		}
		if err := h.Resolve(context.Background(), ar.ApprovalID, "bogus"); err == nil {
			t.Fatal("bogus decision accepted")
		}
		if err := h.Resolve(context.Background(), ar.ApprovalID, c.decision); err != nil {
			t.Fatal(err)
		}
		r.waitTurns(t, r.countTurns()+1)
		waitStatus(t, h, model.StatusIdle)
		msgs := items(r.all()[n:], model.KindItemCompleted, "agentMessage")
		if len(msgs) != 1 || msgs[0].Text != c.reply {
			t.Fatalf("%s: messages %+v", c.decision, msgs)
		}
		cmds := items(r.all()[n:], model.KindItemCompleted, "commandExecution")
		if len(cmds) != 1 {
			t.Fatalf("command items %d\n%s", len(cmds), dump(r.all()[n:]))
		}
		var raw struct {
			Command, Status, AggregatedOutput string
			ExitCode                          *int
		}
		_ = json.Unmarshal(cmds[0].Raw, &raw)
		want := "completed"
		if strings.HasPrefix(c.decision, "decline") {
			want = "failed"
		}
		if raw.Command != "touch x" || raw.Status != want {
			t.Fatalf("%s: command item %s", c.decision, cmds[0].Raw)
		}
	}
	if err := h.Resolve(context.Background(), "nope", "accept"); !errors.Is(err, adapter.ErrUnknown) {
		t.Fatalf("unknown approval: %v", err)
	}
}

func TestApprovalCancelAndInterrupt(t *testing.T) {
	a, _ := testAdapter(t, nil)
	h, r := start(t, a, adapter.StartSpec{})
	// "cancel" declines and stops the turn.
	if err := h.Deliver(context.Background(), adapter.Input{Text: "APPROVE"}, adapter.DeliverQueue); err != nil {
		t.Fatal(err)
	}
	ar := r.waitFor(t, "approval", kind(model.KindApprovalRequested)).Payload.(model.ApprovalRequested)
	if err := h.Resolve(context.Background(), ar.ApprovalID, "cancel"); err != nil {
		t.Fatal(err)
	}
	tc := r.waitFor(t, "turn", kind(model.KindTurnCompleted)).Payload.(model.TurnCompleted)
	if tc.Status != "interrupted" {
		t.Fatalf("turn %+v", tc)
	}
	waitStatus(t, h, model.StatusIdle)

	// Interrupt while an approval is pending clears it.
	n := len(r.all())
	if err := h.Deliver(context.Background(), adapter.Input{Text: "APPROVE"}, adapter.DeliverQueue); err != nil {
		t.Fatal(err)
	}
	r.waitFor(t, "second approval", func(adapter.Event) bool {
		for _, e := range r.all()[n:] {
			if e.Kind == model.KindApprovalRequested {
				return true
			}
		}
		return false
	})
	if err := h.Interrupt(context.Background()); err != nil {
		t.Fatal(err)
	}
	r.waitTurns(t, 2)
	cleared := false
	for _, e := range r.all()[n:] {
		if p, ok := e.Payload.(model.ApprovalResolved); ok && p.Decision == "cancel" {
			cleared = true
		}
	}
	if !cleared {
		t.Fatalf("approval not cleared\n%s", dump(r.all()[n:]))
	}
	waitStatus(t, h, model.StatusIdle)
}

func TestToolItems(t *testing.T) {
	a, _ := testAdapter(t, nil)
	h, r := start(t, a, adapter.StartSpec{})
	r.turn(t, h, "EDIT")
	r.turn(t, h, "MCP")
	r.turn(t, h, "THINK")
	r.turn(t, h, "PLAN")
	evs := r.all()

	fc := items(evs, model.KindItemCompleted, "fileChange")
	if len(fc) != 1 {
		t.Fatalf("file changes %d\n%s", len(fc), dump(evs))
	}
	var change struct {
		Status  string
		Changes []struct{ Path, Kind, Diff string }
	}
	_ = json.Unmarshal(fc[0].Raw, &change)
	if change.Status != "completed" || len(change.Changes) != 1 || change.Changes[0].Path != "/w/main.go" ||
		!strings.Contains(change.Changes[0].Diff, "-\tprintln(\"a\")\n+\tprintln(\"b\")") ||
		!strings.Contains(change.Changes[0].Diff, "@@ -1,5 +1,5 @@") {
		t.Fatalf("file change %s", fc[0].Raw)
	}
	var diff model.TurnDiff
	for _, e := range evs {
		if d, ok := e.Payload.(model.TurnDiff); ok {
			diff = d
		}
	}
	if !strings.HasPrefix(diff.Diff, "--- a/w/main.go\n+++ b/w/main.go\n") {
		t.Fatalf("turn diff %q", diff.Diff)
	}

	mc := items(evs, model.KindItemCompleted, "mcpToolCall")
	if len(mc) != 1 {
		t.Fatalf("mcp items %d", len(mc))
	}
	var m struct {
		Server, Tool, Status string
		Result               struct{ Content []struct{ Text string } }
	}
	_ = json.Unmarshal(mc[0].Raw, &m)
	if m.Server != "swk" || m.Tool != "fleet_list" || m.Status != "completed" || m.Result.Content[0].Text != "2 sessions" {
		t.Fatalf("mcp item %s", mc[0].Raw)
	}
	if th := items(evs, model.KindItemCompleted, "reasoning"); len(th) != 1 || th[0].Text != "hmm" {
		t.Fatalf("reasoning %+v", th)
	}
	if pl := items(evs, model.KindItemCompleted, "plan"); len(pl) != 1 || !strings.Contains(string(pl[0].Raw), "step one") {
		t.Fatalf("plan %+v", pl)
	}
}

func TestFailuresAndStopReasons(t *testing.T) {
	a, _ := testAdapter(t, nil)
	h, r := start(t, a, adapter.StartSpec{})
	if tc := r.turn(t, h, "FAIL"); tc.Status != "failed" || tc.Error != "provider error: no API key" {
		t.Fatalf("fail turn %+v", tc)
	}
	// goose's turn_failed data adds nothing to the message.
	if tc := r.turn(t, h, "GOOSEERR"); tc.Status != "failed" || tc.Error != "model request failed: rate limited" {
		t.Fatalf("goose error turn %+v", tc)
	}
	if tc := r.turn(t, h, "REFUSE"); tc.Status != "failed" || !strings.Contains(tc.Error, "refused") {
		t.Fatalf("refuse turn %+v", tc)
	}
	if tc := r.turn(t, h, "fine"); tc.Status != "completed" {
		t.Fatalf("after failures %+v", tc)
	}
}

func TestResumeAcrossProcessesSuppressesReplay(t *testing.T) {
	a, state := testAdapter(t, nil)
	h, r := start(t, a, adapter.StartSpec{})
	r.turn(t, h, "one")
	ref, cwd := h.Ref(), ""
	reg := r.waitFor(t, "registered", kind(model.KindSessionRegistered)).Payload.(model.SessionRegistered)
	cwd = reg.Cwd
	_ = a.Close() // node shutdown: the session stays open

	a2, _ := New(Config{Harness: "fake", Bin: os.Args[0], Env: acptest.Env(state), Logf: t.Logf}), 0
	t.Cleanup(func() { _ = a2.Close() })
	r2 := newRec()
	h2, err := a2.Resume(context.Background(), ref, adapter.StartSpec{Cwd: cwd}, r2.sink)
	if err != nil {
		t.Fatal(err)
	}
	reg2 := r2.waitFor(t, "registered", kind(model.KindSessionRegistered)).Payload.(model.SessionRegistered)
	if !reg2.Resumed || reg2.NativeRef.ID != ref.ID {
		t.Fatalf("resumed %+v", reg2)
	}
	r2.turn(t, h2, "two")
	msgs := items(r2.all(), model.KindItemCompleted, "agentMessage")
	if len(msgs) != 1 || msgs[0].Text != "echo: two" {
		t.Fatalf("replay leaked or turn missing: %+v\n%s", msgs, dump(r2.all()))
	}
	s, _ := acptest.ReadSession(state, ref.ID)
	if s.Loads != 1 || s.Closed || len(s.History) != 2 {
		t.Fatalf("fake session %+v", s)
	}
	if _, err := a2.Resume(context.Background(), model.NativeRef{Harness: "codex", ID: "x"}, adapter.StartSpec{}, newRec().sink); err == nil {
		t.Fatal("resumed a codex ref")
	}
	// Stop closes the session.
	if err := h2.Stop(context.Background()); err != nil {
		t.Fatal(err)
	}
	if h2.Status() != model.StatusStopped {
		t.Fatalf("status %s", h2.Status())
	}
	s, _ = acptest.ReadSession(state, ref.ID)
	if !s.Closed {
		t.Fatal("stop did not close the session")
	}
	if err := h2.Deliver(context.Background(), adapter.Input{Text: "x"}, adapter.DeliverQueue); !errors.Is(err, adapter.ErrClosed) {
		t.Fatalf("deliver after stop: %v", err)
	}
}

func TestResumeOnlyAndNoLoad(t *testing.T) {
	a, state := testAdapter(t, nil)
	h, r := start(t, a, adapter.StartSpec{})
	r.turn(t, h, "one")
	ref := h.Ref()
	_ = a.Close()

	a2 := New(Config{Harness: "fake", Bin: os.Args[0], Env: mergeEnv(acptest.Env(state), acptest.EnvResumeOnly), Logf: t.Logf})
	t.Cleanup(func() { _ = a2.Close() })
	r2 := newRec()
	h2, err := a2.Resume(context.Background(), ref, adapter.StartSpec{}, r2.sink)
	if err != nil {
		t.Fatal(err)
	}
	if tc := r2.turn(t, h2, "two"); tc.Status != "completed" {
		t.Fatalf("turn %+v", tc)
	}
	_ = a2.Close()

	a3 := New(Config{Harness: "fake", Bin: os.Args[0], Env: mergeEnv(acptest.Env(state), acptest.EnvNoLoad), Logf: t.Logf})
	t.Cleanup(func() { _ = a3.Close() })
	if _, err := a3.Resume(context.Background(), ref, adapter.StartSpec{}, newRec().sink); err == nil ||
		!strings.Contains(err.Error(), "cannot reopen") {
		t.Fatalf("no-load resume: %v", err)
	}
}

func mergeEnv(env map[string]string, flag string) map[string]string {
	env[flag] = "1"
	return env
}

func TestCrashReopens(t *testing.T) {
	a, _ := testAdapter(t, nil)
	h, r := start(t, a, adapter.StartSpec{})
	r.turn(t, h, "before")
	if err := h.Deliver(context.Background(), adapter.Input{Text: "CRASH"}, adapter.DeliverQueue); err != nil {
		t.Fatal(err)
	}
	crash := r.waitTurns(t, 2)
	if crash.Status != "failed" || !strings.Contains(crash.Error, "exited during the turn") {
		t.Fatalf("crash turn %+v", crash)
	}
	// The adapter reopens the session in a new process.
	r.waitFor(t, "reopened", func(e adapter.Event) bool {
		p, ok := e.Payload.(model.SessionRegistered)
		return ok && p.Resumed
	})
	waitStatus(t, h, model.StatusIdle)
	if tc := r.turn(t, h, "after"); tc.Status != "completed" {
		t.Fatalf("after crash %+v", tc)
	}
}

func TestStuckAgentIsKilled(t *testing.T) {
	old := cancelGrace
	cancelGrace = 300 * time.Millisecond
	t.Cleanup(func() { cancelGrace = old })
	a, _ := testAdapter(t, nil)
	h, r := start(t, a, adapter.StartSpec{})
	if err := h.Deliver(context.Background(), adapter.Input{Text: "STUCK"}, adapter.DeliverQueue); err != nil {
		t.Fatal(err)
	}
	r.waitFor(t, "stuck message", kind(model.KindItemDelta))
	if err := h.Interrupt(context.Background()); err != nil {
		t.Fatal(err)
	}
	tc := r.waitFor(t, "turn end", kind(model.KindTurnCompleted)).Payload.(model.TurnCompleted)
	if tc.Status != "interrupted" {
		t.Fatalf("stuck turn %+v", tc)
	}
	r.waitFor(t, "reopened", func(e adapter.Event) bool {
		p, ok := e.Payload.(model.SessionRegistered)
		return ok && p.Resumed
	})
	waitStatus(t, h, model.StatusIdle)
	if tc := r.turn(t, h, "after"); tc.Status != "completed" {
		t.Fatalf("after kill %+v", tc)
	}
}

func TestUnifiedDiff(t *testing.T) {
	old := "a\nb\nc\nd\ne\nf\ng\nh\ni\nj\n"
	nw := "a\nB\nc\nd\ne\nf\ng\nh\ni\nJ\nk\n"
	got := unifiedDiff("x.txt", &old, nw)
	want := "--- a/x.txt\n+++ b/x.txt\n@@ -1,5 +1,5 @@\n a\n-b\n+B\n c\n d\n e\n@@ -7,4 +7,5 @@\n g\n h\n i\n-j\n+J\n+k\n"
	if got != want {
		t.Fatalf("diff:\n%s\nwant:\n%s", got, want)
	}
	if got := unifiedDiff("/n.txt", nil, "x\n"); got != "--- /dev/null\n+++ b/n.txt\n@@ -0,0 +1 @@\n+x\n" {
		t.Fatalf("new file diff %q", got)
	}
}

func TestFleetToolsAutoApproved(t *testing.T) {
	a, _ := testAdapter(t, nil)
	h, r := start(t, a, adapter.StartSpec{ApprovalPolicy: "untrusted",
		MCP: &adapter.MCPServer{Name: "swk", Command: os.Args[0], Args: []string{"mcp"}}})
	if tc := r.turn(t, h, "FLEETPERM"); tc.Status != "completed" {
		t.Fatalf("turn %+v", tc)
	}
	for _, e := range r.all() {
		if e.Kind == model.KindApprovalRequested {
			t.Fatalf("fleet tool surfaced an approval\n%s", dump(r.all()))
		}
	}
	if m := items(r.all(), model.KindItemCompleted, "agentMessage"); len(m) != 1 || m[0].Text != "fleet tool allow_once" {
		t.Fatalf("messages %+v", m)
	}
	// Without the fleet server attached, the same tool asks a person.
	h2, r2 := start(t, a, adapter.StartSpec{ApprovalPolicy: "untrusted"})
	if err := h2.Deliver(context.Background(), adapter.Input{Text: "FLEETPERM"}, adapter.DeliverQueue); err != nil {
		t.Fatal(err)
	}
	r2.waitFor(t, "approval", kind(model.KindApprovalRequested))
	_ = h2.Interrupt(context.Background())
}

// A Stop or node shutdown that lands while the agent is starting must not
// leave the agent process running.
func TestCloseWhileStarting(t *testing.T) {
	pids := filepath.Join(t.TempDir(), "pids")
	a, _ := testAdapter(t, map[string]string{acptest.EnvSlowNew: "600", acptest.EnvPidFile: pids})
	errc := make(chan error, 1)
	go func() {
		_, err := a.Start(context.Background(), adapter.StartSpec{Cwd: t.TempDir()}, newRec().sink)
		errc <- err
	}()
	time.Sleep(300 * time.Millisecond) // the agent is up; session/new is pending
	_ = a.Close()
	if err := <-errc; err == nil {
		t.Fatal("Start succeeded on a closed adapter")
	}
	b, _ := os.ReadFile(pids)
	pid, _ := strconv.Atoi(strings.TrimSpace(string(b)))
	if pid == 0 {
		t.Fatal("fake agent never started")
	}
	deadline := time.Now().Add(5 * time.Second)
	for processAlive(t, pid) {
		if time.Now().After(deadline) {
			t.Fatalf("agent process %d still running after Close", pid)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// A session must not start with fewer approvals than its policy asks for:
// an unmappable policy fails the start instead of falling back to the
// agent's default mode, for a person's spawn too. Only never, which
// nothing is looser than, merely warns.
func TestAgentSpawnApprovalFailsClosed(t *testing.T) {
	a, _ := testAdapter(t, nil)
	a.cfg.Modes = map[string]string{"untrusted": "no-such-mode", "never": "no-such-mode"}
	cwd, err := filepath.EvalSymlinks(t.TempDir()) // as the node records it
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.Start(context.Background(), adapter.StartSpec{Cwd: cwd, CwdRoot: cwd, ApprovalPolicy: "untrusted"}, newRec().sink); err == nil {
		t.Fatal("an agent-spawned session started without its approval policy")
	}
	// Marked as an agent's without a root (guards.spawn_cwd_roots ["*"]).
	if _, err := a.Start(context.Background(), adapter.StartSpec{Cwd: cwd, ByAgent: true, ApprovalPolicy: "untrusted"}, newRec().sink); err == nil {
		t.Fatal("an agent-spawned session without a root started without its approval policy")
	}
	if _, err := a.Start(context.Background(), adapter.StartSpec{Cwd: cwd, ApprovalPolicy: "untrusted"}, newRec().sink); err == nil ||
		!strings.Contains(err.Error(), `"modes"`) {
		t.Fatalf("a person's spawn started without its approval policy: %v", err)
	}
	r := newRec()
	h, err := a.Start(context.Background(), adapter.StartSpec{Cwd: cwd, ApprovalPolicy: "never"}, r.sink)
	if err != nil {
		t.Fatalf("a person's spawn under never: %v", err)
	}
	r.waitFor(t, "warning", kind(model.KindWarning))
	_ = h.Stop(context.Background())
}

// An agent with no session modes at all, or an empty list of them: a
// person's spawn runs with the agent's own configuration and a warning;
// an agent's spawn is refused.
func TestApprovalPolicyWithoutModes(t *testing.T) {
	for _, setup := range []*acp.SessionSetup{
		{SessionID: "s"},
		{SessionID: "s", Modes: &acp.SessionModeState{AvailableModes: []acp.SessionMode{}}},
	} {
		testApprovalPolicyWithoutModes(t, setup)
	}
}

func testApprovalPolicyWithoutModes(t *testing.T, setup *acp.SessionSetup) {
	t.Helper()
	for _, c := range []struct {
		spec         adapter.StartSpec
		fails, warns bool
	}{
		{adapter.StartSpec{ApprovalPolicy: "on-request"}, false, true},
		{adapter.StartSpec{ApprovalPolicy: "on-request", ByAgent: true}, true, false},
		{adapter.StartSpec{ApprovalPolicy: "untrusted", CwdRoot: "/w"}, true, false},
		{adapter.StartSpec{ApprovalPolicy: "never", ByAgent: true}, false, false},
		{adapter.StartSpec{}, false, false},
	} {
		r := newRec()
		h := &handle{a: New(Config{}), spec: c.spec, sink: r.sink}
		err := h.configure(context.Background(), nil, setup)
		warned := len(r.all()) > 0
		if (err != nil) != c.fails || warned != c.warns {
			t.Errorf("%+v: err %v, warned %v", c.spec, err, warned)
		}
	}
}

// Options the vocabulary has no name for are offered under a prefix, so an
// option id cannot pose as accept, decline or cancel.
func TestDecisionsFor(t *testing.T) {
	decisions, by := decisionsFor([]acp.PermissionOption{
		{OptionID: "yes", Kind: acp.AllowOnce},
		{OptionID: "accept", Kind: "allow_forever"},
		{OptionID: "cancel", Kind: "weird"},
		{OptionID: "again", Kind: acp.AllowOnce},
		{OptionID: "accept", Kind: "allow_forever"},
		{OptionID: "x\ny", Kind: "weird"},
	})
	want := []string{"accept", "option:accept", "option:cancel", "option:again", "option:accept#2", `option:"x\ny"`, "cancel"}
	if strings.Join(decisions, "|") != strings.Join(want, "|") {
		t.Fatalf("decisions %q, want %q", decisions, want)
	}
	if by["accept"] != "yes" || by["option:accept"] != "accept" || by["option:cancel"] != "cancel" || by[`option:"x\ny"`] != "x\ny" {
		t.Fatalf("options %v", by)
	}
	if _, ok := by["cancel"]; ok {
		t.Fatal("an option took cancel's name")
	}
}

// A path the model chose cannot add lines to a diff's header.
func TestUnifiedDiffQuotesPaths(t *testing.T) {
	got := unifiedDiff("/x\n+++ b/evil", nil, "x\n")
	if got != "--- /dev/null\n+++ \"b/x\\n+++ b/evil\"\n@@ -0,0 +1 @@\n+x\n" {
		t.Fatalf("diff %q", got)
	}
	old := "a\n"
	bidi := "dir/f" + string(rune(0x202e)) + "gnp.exe" // shows as dir/fexe.png
	if got := unifiedDiff(bidi, &old, "b\n"); strings.ContainsRune(got, 0x202e) || !strings.HasPrefix(got, `--- "a/dir/f\u202egnp.exe"`) {
		t.Fatalf("diff %q", got)
	}
}

// An edit's diff is computed once, not again on each update that resends
// the same edit, and again when the edit changes.
func TestToolDiffComputedOnce(t *testing.T) {
	old := "a\n"
	edit := func(newText string) []acp.ToolCallContent {
		o := old
		return []acp.ToolCallContent{{Type: "diff", Path: "/w/f", OldText: &o, NewText: newText}}
	}
	ts := &toolState{kind: acp.KindEdit}
	ts.merge(acp.ToolCallFields{}, edit("b\n"))
	first := ts.diffText()
	ts.diffs[0] = "cached" // what diffAt would return if it did not recompute
	ts.merge(acp.ToolCallFields{}, edit("b\n"))
	if ts.diffText() != "cached" || !strings.Contains(string(ts.item().Raw), "cached") {
		t.Fatal("an unchanged edit's diff was recomputed")
	}
	ts.merge(acp.ToolCallFields{}, edit("c\n"))
	if d := ts.diffText(); d == "cached" || d == first || !strings.Contains(d, "+c") {
		t.Fatalf("a changed edit kept its old diff: %q", d)
	}
}

// usageSeq feeds reports to a bare handle's usage and returns its events.
func usageSeq(t *testing.T, agentName string, reps ...acp.Usage) []model.UsageEvent {
	t.Helper()
	r := newRec()
	h := &handle{a: New(Config{}), sink: r.sink, agentName: agentName}
	for i := range reps {
		h.usage("t"+strconv.Itoa(i), &reps[i])
	}
	var out []model.UsageEvent
	for _, e := range r.all() {
		if p, ok := e.Payload.(model.UsageEvent); ok {
			out = append(out, p)
		}
	}
	if len(out) != len(reps) {
		t.Fatalf("%d usage events for %d reports", len(out), len(reps))
	}
	for _, ev := range out {
		for _, v := range []int64{ev.Last.InputTokens, ev.Last.CachedInputTokens, ev.Last.OutputTokens,
			ev.Last.ReasoningTokens, ev.Last.TotalTokens, ev.Total.InputTokens, ev.Total.OutputTokens, ev.Total.TotalTokens} {
			if v < 0 {
				t.Fatalf("negative usage %+v", ev)
			}
		}
	}
	return out
}

// Goose 1.55's PromptResponse usage, as recorded in a fleet test: each is
// its last model request, so none is differenced against the one before
// (which gave turn 2 an output of -35).
func TestUsageGooseLastRequest(t *testing.T) {
	reps := []acp.Usage{
		{InputTokens: 8484, OutputTokens: 57, TotalTokens: 8541},
		{InputTokens: 8788, OutputTokens: 22, TotalTokens: 8810},
		{InputTokens: 8903, OutputTokens: 137, TotalTokens: 9040},
	}
	evs := usageSeq(t, "goose 1.55.0", reps...)
	for i, ev := range evs {
		if want := (model.Usage{InputTokens: reps[i].InputTokens, OutputTokens: reps[i].OutputTokens, TotalTokens: reps[i].TotalTokens}); ev.Last != want {
			t.Fatalf("turn %d last %+v, want %+v", i+1, ev.Last, want)
		}
	}
	if got := evs[2].Total; got != (model.Usage{InputTokens: 26175, OutputTokens: 216, TotalTokens: 26391}) {
		t.Fatalf("total %+v", got)
	}
}

// For other agents a report is differenced only when no field shrank.
func TestUsageCumulativeOnlyWhenEveryFieldGrew(t *testing.T) {
	evs := usageSeq(t, "other-agent 1.0",
		acp.Usage{InputTokens: 8484, OutputTokens: 57, TotalTokens: 8541},
		acp.Usage{InputTokens: 8788, OutputTokens: 22, TotalTokens: 8810},  // output shrank: per-turn
		acp.Usage{InputTokens: 9000, OutputTokens: 100, TotalTokens: 9100}, // grew: cumulative
	)
	want := []model.Usage{
		{InputTokens: 8484, OutputTokens: 57, TotalTokens: 8541},
		{InputTokens: 8788, OutputTokens: 22, TotalTokens: 8810},
		{InputTokens: 212, OutputTokens: 78, TotalTokens: 290},
	}
	for i, ev := range evs {
		if ev.Last != want[i] {
			t.Fatalf("turn %d last %+v, want %+v", i+1, ev.Last, want[i])
		}
	}
	if got := evs[2].Total; got != (model.Usage{InputTokens: 17484, OutputTokens: 157, TotalTokens: 17641}) {
		t.Fatalf("total %+v", got)
	}
}

// An agent that reports goose's accumulated usage (opted in through
// initialize's _meta) gives each turn its whole sum and a session Total that
// continues when the session is reopened by another process.
func TestGooseAccumulatedUsage(t *testing.T) {
	a, state := testAdapter(t, map[string]string{acptest.EnvGooseUsage: "1"})
	h, r := start(t, a, adapter.StartSpec{})
	r.turn(t, h, "one")
	r.turn(t, h, "two")
	evs := usageEvents(r.all())
	want := []model.UsageEvent{
		{Last: model.Usage{InputTokens: 1000, OutputTokens: 50, TotalTokens: 1050}, Total: model.Usage{InputTokens: 1000, OutputTokens: 50, TotalTokens: 1050}},
		{Last: model.Usage{InputTokens: 1000, OutputTokens: 50, TotalTokens: 1050}, Total: model.Usage{InputTokens: 2000, OutputTokens: 100, TotalTokens: 2100}},
	}
	if len(evs) != 2 || evs[0].Last != want[0].Last || evs[0].Total != want[0].Total || evs[1].Last != want[1].Last || evs[1].Total != want[1].Total {
		t.Fatalf("usage %+v", evs)
	}
	if evs[1].ContextWindow != 128000 {
		t.Fatalf("context window %d", evs[1].ContextWindow)
	}
	ref := h.Ref()
	cwd := r.waitFor(t, "registered", kind(model.KindSessionRegistered)).Payload.(model.SessionRegistered).Cwd
	_ = a.Close()

	a2 := New(Config{Harness: "fake", Bin: os.Args[0], Env: mergeEnv(acptest.Env(state), acptest.EnvGooseUsage), Logf: t.Logf})
	t.Cleanup(func() { _ = a2.Close() })
	r2 := newRec()
	h2, err := a2.Resume(context.Background(), ref, adapter.StartSpec{Cwd: cwd}, r2.sink)
	if err != nil {
		t.Fatal(err)
	}
	r2.turn(t, h2, "three")
	evs = usageEvents(r2.all())
	if len(evs) != 1 || evs[0].Last != want[0].Last ||
		evs[0].Total != (model.Usage{InputTokens: 3000, OutputTokens: 150, TotalTokens: 3150}) {
		t.Fatalf("usage after reopen %+v", evs)
	}
}

func usageEvents(evs []adapter.Event) []model.UsageEvent {
	var out []model.UsageEvent
	for _, e := range evs {
		if p, ok := e.Payload.(model.UsageEvent); ok {
			out = append(out, p)
		}
	}
	return out
}

// goose's accumulated usage is reported even when the prompt response
// leaves its own usage out.
func TestGooseUsageWithoutPromptUsage(t *testing.T) {
	r := newRec()
	h := &handle{a: New(Config{}), sink: r.sink, agentName: "goose", sessionID: "s1"}
	update := func(in, out int64) {
		b, _ := json.Marshal(acp.GooseUsageUpdate{SessionUpdate: acp.GooseUpdateUsage, AccumulatedInputTokens: in, AccumulatedOutputTokens: out})
		h.OnGooseUpdate(acp.GooseSessionNotification{SessionID: "s1", Update: b})
	}
	update(0, 0)
	update(3000, 120)
	h.usage("t1", nil)
	evs := usageEvents(r.all())
	if len(evs) != 1 || evs[0].Last != (model.Usage{InputTokens: 3000, OutputTokens: 120, TotalTokens: 3120}) || evs[0].Restarted {
		t.Fatalf("usage %+v", evs)
	}
}

// A cumulative report that leaves out an optional field it sent before is
// still differenced, not taken whole.
func TestUsageOmittedOptionalField(t *testing.T) {
	cached := int64(400)
	evs := usageSeq(t, "other-agent 1.0",
		acp.Usage{InputTokens: 1000, OutputTokens: 100, TotalTokens: 1100, CachedReadTokens: &cached},
		acp.Usage{InputTokens: 1500, OutputTokens: 150, TotalTokens: 1650})
	if want := (model.Usage{InputTokens: 500, OutputTokens: 50, TotalTokens: 550}); evs[1].Last != want {
		t.Fatalf("second turn %+v, want %+v", evs[1].Last, want)
	}
	if evs[1].Total.CachedInputTokens != 400 {
		t.Fatalf("total %+v", evs[1].Total)
	}
}

// A permission request that arrives with no turn running is answered
// "cancelled" at once, and the session stays idle for the next message.
func TestPermissionAfterTurnEnded(t *testing.T) {
	a, state := testAdapter(t, nil)
	h, r := start(t, a, adapter.StartSpec{})
	if tc := r.turn(t, h, "LATEPERM"); tc.Status != "completed" {
		t.Fatalf("turn %+v", tc)
	}
	var late string
	deadline := time.Now().Add(10 * time.Second)
	for late == "" && time.Now().Before(deadline) {
		if s, err := acptest.ReadSession(state, h.Ref().ID); err == nil {
			late = s.LatePerm
		}
		time.Sleep(20 * time.Millisecond)
	}
	if late != "cancelled" {
		t.Fatalf("late permission request answered %q", late)
	}
	for _, e := range r.all() {
		if e.Kind == model.KindApprovalRequested {
			t.Fatalf("late request became an approval:\n%s", dump(r.all()))
		}
	}
	if st := h.Status(); st != model.StatusIdle {
		t.Fatalf("status %s", st)
	}
	if tc := r.turn(t, h, "next"); tc.Status != "completed" {
		t.Fatalf("next turn %+v", tc)
	}
}

// A turn that fails still reports the usage goose accumulated in it.
func TestGooseUsageOfFailedTurn(t *testing.T) {
	a, _ := testAdapter(t, map[string]string{acptest.EnvGooseUsage: "1"})
	h, r := start(t, a, adapter.StartSpec{})
	r.turn(t, h, "one")
	if tc := r.turn(t, h, "FAIL"); tc.Status != "failed" {
		t.Fatalf("turn %+v", tc)
	}
	evs := usageEvents(r.all())
	if len(evs) != 2 || evs[1].Last != (model.Usage{InputTokens: 1000, OutputTokens: 50, TotalTokens: 1050}) ||
		evs[1].Total != (model.Usage{InputTokens: 2000, OutputTokens: 100, TotalTokens: 2100}) {
		t.Fatalf("usage %+v", evs)
	}
}

// A running session switches to the agent's mode for a new approval
// policy.
func TestSetApprovalPolicy(t *testing.T) {
	a, state := testAdapter(t, nil)
	h, r := start(t, a, adapter.StartSpec{ApprovalPolicy: "untrusted"})
	reg := r.waitFor(t, "registered", kind(model.KindSessionRegistered)).Payload.(model.SessionRegistered)
	if !reg.Caps.Policy {
		t.Fatal("an agent with session modes should report Caps.Policy")
	}
	mode := func() string {
		s, err := acptest.ReadSession(state, h.Ref().ID)
		if err != nil {
			t.Fatal(err)
		}
		return s.Config["mode"]
	}
	if m := mode(); m != "approve" {
		t.Fatalf("mode %q at start", m)
	}
	ps := h.(adapter.PolicySetter)
	if err := ps.SetApprovalPolicy(context.Background(), "never"); err != nil {
		t.Fatal(err)
	}
	if m := mode(); m != "auto" {
		t.Fatalf("mode %q after setting never", m)
	}
	if tc := r.turn(t, h, "still works"); tc.Status != "completed" {
		t.Fatalf("turn %+v", tc)
	}
}

// When an agent advertises both session/load and session/resume (like agy acp),
// session/resume is preferred so history is not replayed and discarded.
func TestResumePreferredOverLoad(t *testing.T) {
	a, state := testAdapter(t, map[string]string{acptest.EnvBothLoadResume: "1"})
	h, r := start(t, a, adapter.StartSpec{})
	r.turn(t, h, "hello")
	ref := h.Ref()
	cwd := r.waitFor(t, "registered", kind(model.KindSessionRegistered)).Payload.(model.SessionRegistered).Cwd
	_ = a.Close()

	a2 := New(Config{Harness: "fake", Bin: os.Args[0], Env: mergeEnv(acptest.Env(state), acptest.EnvBothLoadResume), Logf: t.Logf})
	t.Cleanup(func() { _ = a2.Close() })
	r2 := newRec()
	h2, err := a2.Resume(context.Background(), ref, adapter.StartSpec{Cwd: cwd}, r2.sink)
	if err != nil {
		t.Fatal(err)
	}
	if tc := r2.turn(t, h2, "again"); tc.Status != "completed" {
		t.Fatalf("turn %+v", tc)
	}
	s, err := acptest.ReadSession(state, ref.ID)
	if err != nil {
		t.Fatal(err)
	}
	if s.Resumes != 1 || s.Loads != 0 {
		t.Fatalf("want Resumes=1 Loads=0, got Resumes=%d Loads=%d", s.Resumes, s.Loads)
	}
}

// Mid-turn agent exit marks TurnCompleted.HarnessExited so the node's
// continue_interrupted can pick up after reopen.
func TestCrashSetsHarnessExited(t *testing.T) {
	a, _ := testAdapter(t, nil)
	h, r := start(t, a, adapter.StartSpec{})
	tc := r.turn(t, h, "CRASH")
	if tc.Status != "failed" || !tc.HarnessExited {
		t.Fatalf("crash turn %+v, want failed with HarnessExited=true", tc)
	}
}

// Antigravity ACP lazy (`call_mcp_tool`) and eager (`mcp_<server>_<tool>`)
// fleet MCP calls classify as mcpToolCall and auto-approve without asking.
func TestAgyMCPToolsAndAutoApprove(t *testing.T) {
	a, _ := testAdapter(t, map[string]string{acptest.EnvAgy: "1"})
	mcp := &adapter.MCPServer{Name: "swk", Command: os.Args[0], Args: []string{"mcp"}}
	h, r := start(t, a, adapter.StartSpec{ApprovalPolicy: "untrusted", MCP: mcp})

	if tc := r.turn(t, h, "LAZYMCP"); tc.Status != "completed" {
		t.Fatalf("lazy mcp turn %+v", tc)
	}
	if tc := r.turn(t, h, "EAGERMCP"); tc.Status != "completed" {
		t.Fatalf("eager mcp turn %+v", tc)
	}
	evs := r.all()
	for _, e := range evs {
		if e.Kind == model.KindApprovalRequested {
			t.Fatalf("fleet tool asked for approval: %+v", e.Payload)
		}
	}
	var got []struct {
		Server    string          `json:"server"`
		Tool      string          `json:"tool"`
		Arguments json.RawMessage `json:"arguments"`
	}
	for _, e := range evs {
		if e.Kind == model.KindItemCompleted {
			if it, ok := e.Payload.(model.Item); ok && it.ItemType == "mcpToolCall" {
				var v struct {
					Server    string          `json:"server"`
					Tool      string          `json:"tool"`
					Arguments json.RawMessage `json:"arguments"`
				}
				_ = json.Unmarshal(it.Raw, &v)
				got = append(got, v)
			}
		}
	}
	if len(got) != 2 || got[0].Server != "swk" || got[0].Tool != "fleet_list" || !strings.Contains(string(got[0].Arguments), `"devbox"`) ||
		got[1].Server != "swk" || got[1].Tool != "fleet_send" || !strings.Contains(string(got[1].Arguments), `"devbox/b"`) {
		t.Fatalf("mcp items %+v", got)
	}
}

// Antigravity autoReview metadata reaches ApprovalRequested.Reason and
// TargetFile populates fileChange paths before diffs arrive.
func TestAutoReviewAndTargetFile(t *testing.T) {
	a, _ := testAdapter(t, map[string]string{acptest.EnvAgy: "1"})
	h, r := start(t, a, adapter.StartSpec{ApprovalPolicy: "untrusted"})
	ctx := context.Background()

	if err := h.Deliver(ctx, adapter.Input{Text: "AUTOREVIEW"}, adapter.DeliverQueue); err != nil {
		t.Fatal(err)
	}
	req := r.waitFor(t, "autoReview approval", kind(model.KindApprovalRequested)).Payload.(model.ApprovalRequested)
	if req.Kind != "command" || req.Command != "rm /tmp/x" || req.Reason != "command touches outside workspace" {
		t.Fatalf("autoReview request %+v", req)
	}
	if err := h.Resolve(ctx, req.ApprovalID, "decline"); err != nil {
		t.Fatal(err)
	}
	r.waitTurns(t, 1)

	if err := h.Deliver(ctx, adapter.Input{Text: "WRITEPERM"}, adapter.DeliverQueue); err != nil {
		t.Fatal(err)
	}
	req2 := r.waitFor(t, "write approval", func(e adapter.Event) bool {
		ar, ok := e.Payload.(model.ApprovalRequested)
		return ok && ar.ApprovalID != req.ApprovalID
	}).Payload.(model.ApprovalRequested)
	if req2.Kind != "file_change" || req2.Reason != "/w/out.txt" {
		t.Fatalf("write request %+v", req2)
	}
	if err := h.Resolve(ctx, req2.ApprovalID, "decline"); err != nil {
		t.Fatal(err)
	}
	r.waitTurns(t, 2)
}

// Antigravity ACP Server reports per-turn PromptResponse usage (never
// differenced across turns) and streams _meta.antigravity.turnUsage so
// failed turns still report usage.
func TestAntigravityPerTurnUsageAndTurnUsageFail(t *testing.T) {
	c1, th1 := int64(200), int64(50)
	c2, th2 := int64(800), int64(80)
	evs := usageSeq(t, "Antigravity ACP Server 1.6.4",
		acp.Usage{InputTokens: 1000, CachedReadTokens: &c1, OutputTokens: 100, ThoughtTokens: &th1, TotalTokens: 1150},
		acp.Usage{InputTokens: 1500, CachedReadTokens: &c2, OutputTokens: 150, ThoughtTokens: &th2, TotalTokens: 1730},
	)
	if evs[1].Last.InputTokens != 1500 || evs[1].Last.TotalTokens != 1730 ||
		evs[1].Total.InputTokens != 2500 || evs[1].Total.CachedInputTokens != 1000 || evs[1].Total.ReasoningTokens != 130 || evs[1].Total.TotalTokens != 2880 {
		t.Fatalf("antigravity usage %+v", evs)
	}

	a, _ := testAdapter(t, map[string]string{acptest.EnvAgy: "1"})
	h, r := start(t, a, adapter.StartSpec{ApprovalPolicy: "untrusted"})
	if tc := r.turn(t, h, "TURNUSAGEFAIL"); tc.Status != "failed" {
		t.Fatalf("turn %+v", tc)
	}
	us := usageEvents(r.all())
	if len(us) != 1 || us[0].Last.InputTokens != 400 || us[0].Last.CachedInputTokens != 100 ||
		us[0].Last.OutputTokens != 60 || us[0].Last.ReasoningTokens != 20 || us[0].Last.TotalTokens != 480 || us[0].ContextWindow != 1000000 {
		t.Fatalf("failed turn usage %+v", us)
	}
}

// SteerWithPrompt enables mid-turn steering via concurrent session/prompt RPCs
// (used by agy acp 1.5.0+): overlapping prompts share one Switchworks turn,
// steered userMessage items appear before post-steer output, cumulative turn
// usage is not double-counted, approval waits and synchronous -32603 rejections
// fall back cleanly without breaking the active turn, and Interrupt cancels all
// in-flight prompts.
func TestSteerWithPrompt(t *testing.T) {
	ctx := context.Background()
	state := t.TempDir()
	env := acptest.Env(state)
	env[acptest.EnvAgy] = "1"
	a := New(Config{Harness: "agy", Bin: os.Args[0], Env: env, SteerWithPrompt: true, Logf: t.Logf})
	t.Cleanup(func() { _ = a.Close() })

	h, r := start(t, a, adapter.StartSpec{ApprovalPolicy: "untrusted"})
	reg := r.waitFor(t, "registered", kind(model.KindSessionRegistered)).Payload.(model.SessionRegistered)
	if !reg.Caps.Steer || !h.Caps().Steer {
		t.Fatalf("caps %+v, want Steer=true", reg.Caps)
	}

	// Steering while idle returns ErrNotActive.
	if err := h.Deliver(ctx, adapter.Input{Text: "idle"}, adapter.DeliverSteer); !errors.Is(err, adapter.ErrNotActive) {
		t.Fatalf("idle steer: %v, want ErrNotActive", err)
	}

	waitSlowDelta := func(from int) {
		t.Helper()
		r.waitFor(t, "slow delta", func(adapter.Event) bool {
			for _, e := range r.all()[from:] {
				if e.Kind == model.KindItemDelta {
					return true
				}
			}
			return false
		})
	}

	// 1. Standard steer: P1 yields early with partial usage (1150), P2 finishes
	// with cumulative turnUsage (2070). Expect one TurnCompleted, userMessage
	// ordered before post-steer text, and no double-counted usage.
	from := len(r.all())
	turns := r.countTurns()
	if err := h.Deliver(ctx, adapter.Input{Text: "SLOW"}, adapter.DeliverQueue); err != nil {
		t.Fatal(err)
	}
	waitSlowDelta(from)
	if err := h.Deliver(ctx, adapter.Input{Text: "focus on tests"}, adapter.DeliverSteer); err != nil {
		t.Fatalf("steer: %v", err)
	}
	tc := r.waitTurns(t, turns+1)
	waitStatus(t, h, model.StatusIdle)
	if tc.Status != "completed" {
		t.Fatalf("steered turn %+v", tc)
	}
	if r.countTurns() != turns+1 {
		t.Fatalf("expected 1 turn completion, got %d", r.countTurns()-turns)
	}
	evs := r.all()[from:]
	idxSteerUser, idxSteerReply := -1, -1
	for i, e := range evs {
		it, ok := e.Payload.(model.Item)
		if !ok {
			continue
		}
		if e.Kind == model.KindItemStarted && it.ItemType == "userMessage" && strings.HasSuffix(it.ItemID, "-steer-1") {
			if it.TurnID != tc.TurnID {
				t.Fatalf("steer item turn %q != %q", it.TurnID, tc.TurnID)
			}
			idxSteerUser = i
		}
		if e.Kind == model.KindItemStarted && it.ItemType == "agentMessage" && idxSteerUser >= 0 {
			idxSteerReply = i
		}
	}
	if idxSteerUser < 0 || idxSteerReply <= idxSteerUser {
		t.Fatalf("steer userMessage not ordered before steered reply (user=%d reply=%d)\n%s", idxSteerUser, idxSteerReply, dump(evs))
	}
	msgs := items(evs, model.KindItemCompleted, "agentMessage")
	if len(msgs) != 2 || msgs[0].Text != "working" || msgs[1].Text != "steered: focus on tests" {
		t.Fatalf("messages %+v\n%s", msgs, dump(evs))
	}
	us := usageEvents(evs)
	if len(us) != 1 || us[0].Last.TotalTokens != 2070 || us[0].Last.InputTokens != 1800 {
		t.Fatalf("steered usage %+v, want single cumulative 2070", us)
	}

	// 2. Consecutive steers (MORE + final) and image attachment on steer.
	from = len(r.all())
	turns = r.countTurns()
	if err := h.Deliver(ctx, adapter.Input{Text: "SLOW"}, adapter.DeliverQueue); err != nil {
		t.Fatal(err)
	}
	waitSlowDelta(from)
	if err := h.Deliver(ctx, adapter.Input{Text: "MORE first"}, adapter.DeliverSteer); err != nil {
		t.Fatalf("first steer: %v", err)
	}
	r.waitFor(t, "first steer reply", func(adapter.Event) bool {
		for _, m := range items(r.all()[from:], model.KindItemCompleted, "agentMessage") {
			if m.Text == "steered: MORE first" {
				return true
			}
		}
		for _, e := range r.all()[from:] {
			if d, ok := e.Payload.(model.ItemDelta); ok && strings.Contains(d.Text, "first") {
				return true
			}
		}
		return false
	})
	imgs := testImages(t, 4)
	if err := h.Deliver(ctx, adapter.Input{Text: "wrap up", Images: imgs}, adapter.DeliverSteer); err != nil {
		t.Fatalf("second steer with image: %v", err)
	}
	tc = r.waitTurns(t, turns+1)
	waitStatus(t, h, model.StatusIdle)
	if tc.Status != "completed" {
		t.Fatalf("multi-steer turn %+v", tc)
	}
	evs = r.all()[from:]
	if u := items(evs, model.KindItemStarted, "userMessage"); len(u) != 3 {
		t.Fatalf("want 3 userMessage items (initial + 2 steers), got %d\n%s", len(u), dump(evs))
	}
	msgs = items(evs, model.KindItemCompleted, "agentMessage")
	if len(msgs) != 3 || !strings.Contains(msgs[2].Text, "steered: wrap up") || !strings.Contains(msgs[2].Text, imgs[0].SHA256) {
		t.Fatalf("multi-steer messages %+v", msgs)
	}
	if us = usageEvents(evs); len(us) != 1 || us[0].Last.TotalTokens != 2070 {
		t.Fatalf("multi-steer duplicate usage %+v, want 2070", us)
	}

	// 3. Separate per-prompt usage reports (non-cumulative) sum cleanly.
	from = len(r.all())
	turns = r.countTurns()
	if err := h.Deliver(ctx, adapter.Input{Text: "SLOW"}, adapter.DeliverQueue); err != nil {
		t.Fatal(err)
	}
	waitSlowDelta(from)
	if err := h.Deliver(ctx, adapter.Input{Text: "SEPARATEUSAGE"}, adapter.DeliverSteer); err != nil {
		t.Fatalf("separate usage steer: %v", err)
	}
	r.waitTurns(t, turns+1)
	waitStatus(t, h, model.StatusIdle)
	if us = usageEvents(r.all()[from:]); len(us) != 1 || us[0].Last.TotalTokens != 770 || us[0].Last.InputTokens != 700 {
		t.Fatalf("separate usage %+v, want summed 770", us)
	}

	// 4. Steering while waiting for approval returns ErrBusy immediately without
	// disturbing the pending approval prompt.
	from = len(r.all())
	turns = r.countTurns()
	if err := h.Deliver(ctx, adapter.Input{Text: "AUTOREVIEW"}, adapter.DeliverQueue); err != nil {
		t.Fatal(err)
	}
	var ar model.ApprovalRequested
	r.waitFor(t, "approval", func(adapter.Event) bool {
		for _, e := range r.all()[from:] {
			if p, ok := e.Payload.(model.ApprovalRequested); ok {
				ar = p
				return true
			}
		}
		return false
	})
	waitStatus(t, h, model.StatusWaitingApproval)
	if err := h.Deliver(ctx, adapter.Input{Text: "during approval"}, adapter.DeliverSteer); !errors.Is(err, adapter.ErrBusy) {
		t.Fatalf("steer while waiting approval: %v, want ErrBusy", err)
	}
	if err := h.Resolve(ctx, ar.ApprovalID, "accept"); err != nil {
		t.Fatal(err)
	}
	tc = r.waitTurns(t, turns+1)
	waitStatus(t, h, model.StatusIdle)
	if tc.Status != "completed" {
		t.Fatalf("approval turn %+v", tc)
	}
	if u := items(r.all()[from:], model.KindItemStarted, "userMessage"); len(u) != 1 {
		t.Fatalf("rejected approval steer emitted userMessage: %+v", u)
	}

	// 5. Synchronous -32603 rejection (e.g. raced permission/question wait)
	// returns error, emits no bogus userMessage, and leaves P1 intact; a late
	// -32603 wait rejection warns without failing P1; a follow-up steer succeeds.
	from = len(r.all())
	turns = r.countTurns()
	if err := h.Deliver(ctx, adapter.Input{Text: "SLOW"}, adapter.DeliverQueue); err != nil {
		t.Fatal(err)
	}
	waitSlowDelta(from)
	if err := h.Deliver(ctx, adapter.Input{Text: "REJECTSTEER"}, adapter.DeliverSteer); err == nil || !strings.Contains(err.Error(), "waiting for a permission") {
		t.Fatalf("synchronous reject steer: %v", err)
	}
	if u := items(r.all()[from:], model.KindItemStarted, "userMessage"); len(u) != 1 {
		t.Fatalf("synchronous reject emitted bogus userMessage: %+v", u)
	}
	if err := h.Deliver(ctx, adapter.Input{Text: "LATEWAITERR"}, adapter.DeliverSteer); err != nil {
		t.Fatalf("late wait err steer should return nil after reject window: %v", err)
	}
	r.waitFor(t, "late wait warning", func(adapter.Event) bool {
		for _, e := range r.all()[from:] {
			if e.Kind == model.KindWarning {
				if w, ok := e.Payload.(model.ErrorEvent); ok && strings.Contains(w.Message, "rejected while waiting") {
					return true
				}
			}
		}
		return false
	})
	if r.countTurns() != turns {
		t.Fatalf("turn ended after late wait rejection: %s", dump(r.all()[from:]))
	}
	if err := h.Deliver(ctx, adapter.Input{Text: "finish cleanly"}, adapter.DeliverSteer); err != nil {
		t.Fatalf("recovery steer: %v", err)
	}
	tc = r.waitTurns(t, turns+1)
	waitStatus(t, h, model.StatusIdle)
	if tc.Status != "completed" {
		t.Fatalf("recovery turn %+v", tc)
	}

	// 6. Synchronous steer failure while P1 settles early finalizes cleanly
	// (no stuck turn); asynchronous non-wait steer failure fails the merged turn.
	from = len(r.all())
	turns = r.countTurns()
	if err := h.Deliver(ctx, adapter.Input{Text: "SLOW"}, adapter.DeliverQueue); err != nil {
		t.Fatal(err)
	}
	waitSlowDelta(from)
	if err := h.Deliver(ctx, adapter.Input{Text: "STEERFAIL"}, adapter.DeliverSteer); err == nil {
		t.Fatal("expected immediate steer failure error")
	}
	tc = r.waitTurns(t, turns+1)
	waitStatus(t, h, model.StatusIdle)
	if tc.Status != "completed" {
		t.Fatalf("early-settled P1 with synchronously rejected steer: %+v", tc)
	}

	from = len(r.all())
	turns = r.countTurns()
	if err := h.Deliver(ctx, adapter.Input{Text: "SLOW"}, adapter.DeliverQueue); err != nil {
		t.Fatal(err)
	}
	waitSlowDelta(from)
	if err := h.Deliver(ctx, adapter.Input{Text: "LATEFAIL"}, adapter.DeliverSteer); err != nil {
		t.Fatalf("late fail steer should return nil before late error: %v", err)
	}
	tc = r.waitTurns(t, turns+1)
	waitStatus(t, h, model.StatusIdle)
	if tc.Status != "failed" || tc.Error != "late steer provider failed" {
		t.Fatalf("late steer failure turn %+v, want failed with late steer provider failed", tc)
	}

	// 7. Interrupt cancels overlapping P1 + P2 cleanly with one TurnCompleted.
	from = len(r.all())
	turns = r.countTurns()
	if err := h.Deliver(ctx, adapter.Input{Text: "SLOW"}, adapter.DeliverQueue); err != nil {
		t.Fatal(err)
	}
	waitSlowDelta(from)
	if err := h.Deliver(ctx, adapter.Input{Text: "WAITCANCEL"}, adapter.DeliverSteer); err != nil {
		t.Fatalf("waitcancel steer: %v", err)
	}
	if err := h.Interrupt(ctx); err != nil {
		t.Fatalf("interrupt overlapping prompts: %v", err)
	}
	tc = r.waitTurns(t, turns+1)
	waitStatus(t, h, model.StatusIdle)
	if tc.Status != "interrupted" {
		t.Fatalf("interrupted overlapping turn %+v", tc)
	}
	if r.countTurns() != turns+1 {
		t.Fatalf("expected 1 turn completion on cancel, got %d", r.countTurns()-turns)
	}
	// Session stays usable afterward.
	if tc := r.turn(t, h, "after steer"); tc.Status != "completed" {
		t.Fatalf("turn after steer tests: %+v", tc)
	}
}

// An Interrupt landing after a steer reserves its slot and before c.Prompt
// writes must reject the steer before sending it, never record it in the
// interrupted turn, and leave the session idle for subsequent turns.
func TestSteerInterruptRace(t *testing.T) {
	ctx := context.Background()
	state := t.TempDir()
	env := acptest.Env(state)
	env[acptest.EnvAgy] = "1"
	a := New(Config{Harness: "agy", Bin: os.Args[0], Env: env, SteerWithPrompt: true, Logf: t.Logf})
	t.Cleanup(func() { _ = a.Close() })

	h, r := start(t, a, adapter.StartSpec{ApprovalPolicy: "untrusted"})
	r.waitFor(t, "registered", kind(model.KindSessionRegistered))

	if err := h.Deliver(ctx, adapter.Input{Text: "SLOW"}, adapter.DeliverQueue); err != nil {
		t.Fatal(err)
	}
	r.waitFor(t, "slow delta", kind(model.KindItemDelta))

	paused := make(chan struct{})
	resume := make(chan struct{})
	ah := h.(*handle)
	ah.mu.Lock()
	ah.beforeSteerPrompt = func() {
		close(paused)
		<-resume
	}
	ah.mu.Unlock()

	steerErr := make(chan error, 1)
	go func() {
		steerErr <- h.Deliver(ctx, adapter.Input{Text: "must not run"}, adapter.DeliverSteer)
	}()

	<-paused
	if err := h.Interrupt(ctx); err != nil {
		close(resume)
		t.Fatalf("Interrupt: %v", err)
	}
	close(resume)

	if err := <-steerErr; !errors.Is(err, adapter.ErrNotActive) {
		t.Fatalf("raced steer err = %v, want ErrNotActive", err)
	}
	ah.mu.Lock()
	ah.beforeSteerPrompt = nil
	ah.mu.Unlock()

	tc := r.waitTurns(t, 1)
	waitStatus(t, h, model.StatusIdle)
	if tc.Status != "interrupted" {
		t.Fatalf("interrupted turn %+v", tc)
	}
	evs := r.all()
	if u := items(evs, model.KindItemStarted, "userMessage"); len(u) != 1 {
		t.Fatalf("aborted steer emitted userMessage: %+v\n%s", u, dump(evs))
	}
	for _, m := range items(evs, model.KindItemCompleted, "agentMessage") {
		if strings.Contains(m.Text, "must not run") {
			t.Fatalf("aborted steer ran on agent: %+v", m)
		}
	}
	// Fake session did not run the aborted steer, and subsequent turns work.
	s, err := acptest.ReadSession(state, h.Ref().ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(s.History) != 0 {
		t.Fatalf("aborted steer recorded in agent history: %+v", s.History)
	}
	if tc := r.turn(t, h, "next turn"); tc.Status != "completed" {
		t.Fatalf("follow-up turn %+v", tc)
	}
	msgs := items(r.all(), model.KindItemCompleted, "agentMessage")
	if last := msgs[len(msgs)-1]; last.Text != "echo: next turn" {
		t.Fatalf("follow-up reply %q, want %q", last.Text, "echo: next turn")
	}
}

// resolveTurnUsage normalizes missing TotalTokens (0 -> InputTokens +
// OutputTokens) per report before summing, preserves explicitly reported
// nonzero totals, deduplicates identical reports, and prefers a cumulative
// streamed turnUsage that covers every prompt report.
func TestResolveTurnUsage(t *testing.T) {
	// Missing TotalTokens on one report + explicit TotalTokens on another.
	got := resolveTurnUsage([]*acp.Usage{
		{InputTokens: 400, OutputTokens: 40, TotalTokens: 0},
		{InputTokens: 300, OutputTokens: 30, TotalTokens: 330},
	}, nil)
	if got == nil || got.TotalTokens != 770 || got.InputTokens != 700 || got.OutputTokens != 70 {
		t.Fatalf("missing+explicit total: %+v, want total=770 in=700 out=70", got)
	}

	// Explicit nonzero TotalTokens (including thought tokens) preserved alongside missing total.
	th := int64(20)
	got = resolveTurnUsage([]*acp.Usage{
		{InputTokens: 400, OutputTokens: 40, ThoughtTokens: &th, TotalTokens: 460},
		{InputTokens: 300, OutputTokens: 30, TotalTokens: 0},
	}, nil)
	if got == nil || got.TotalTokens != 790 || got.ThoughtTokens == nil || *got.ThoughtTokens != 20 {
		t.Fatalf("thought+missing total: %+v, want total=790 thought=20", got)
	}

	// Cumulative streamed turnUsage covering all reports is returned as-is.
	streamed := &acp.Usage{InputTokens: 900, OutputTokens: 90, TotalTokens: 990}
	got = resolveTurnUsage([]*acp.Usage{
		{InputTokens: 400, OutputTokens: 40, TotalTokens: 0},
		{InputTokens: 900, OutputTokens: 90, TotalTokens: 990},
	}, streamed)
	if got == nil || got.TotalTokens != 990 || got.InputTokens != 900 {
		t.Fatalf("cumulative streamed: %+v, want 990", got)
	}

	// Duplicate reports without streamed turnUsage are deduplicated.
	got = resolveTurnUsage([]*acp.Usage{
		{InputTokens: 500, OutputTokens: 50, TotalTokens: 550},
		{InputTokens: 500, OutputTokens: 50, TotalTokens: 550},
	}, nil)
	if got == nil || got.TotalTokens != 550 {
		t.Fatalf("duplicate reports: %+v, want 550", got)
	}
}
