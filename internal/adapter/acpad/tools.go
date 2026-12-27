// SPDX-License-Identifier: GPL-3.0-or-later

package acpad

import (
	"encoding/json"
	"strings"

	"github.com/jm2/switchworks/internal/acp"
	"github.com/jm2/switchworks/internal/model"
)

// toolState accumulates one tool call across tool_call and
// tool_call_update notifications.
type toolState struct {
	id, itemID, turnID string

	title, name, kind, status string
	rawInput, rawOutput       json.RawMessage
	content                   []acp.ToolCallContent
	// diffs holds the unified diff of each diff entry of content, once
	// rendered. Every update re-renders the item (under the handle's
	// lock), and an agent resends the same edit with each status change,
	// so an edit's diff is computed once, not per update.
	diffs      []string
	locations  []string
	liveOutput strings.Builder

	// Goose names the tool and its extension in _meta.
	metaTool, metaExt string
	// Antigravity attaches autoReview details in _meta on permission prompts.
	reviewReason string
	// fleetServer is the session's configured fleet MCP server name, used to
	// split single-underscore eager MCP tool names (mcp_<server>_<tool>)
	// even when the server name contains underscores.
	fleetServer string

	started, completed, unfinished bool
}

func (t *toolState) merge(f acp.ToolCallFields, content []acp.ToolCallContent) {
	if f.Title != nil {
		t.title = *f.Title
	}
	if f.Name != nil {
		t.name = *f.Name
	}
	if f.Kind != nil {
		t.kind = *f.Kind
	}
	if f.Status != nil {
		t.status = *f.Status
	}
	if len(f.RawInput) > 0 && string(f.RawInput) != "null" {
		t.rawInput = f.RawInput
	}
	if len(f.RawOutput) > 0 && string(f.RawOutput) != "null" {
		t.rawOutput = f.RawOutput
	}
	if content != nil {
		// Updates replace the content list; diffs of unchanged edits stay.
		diffs := make([]string, len(content))
		for i, c := range content {
			if i < len(t.content) && i < len(t.diffs) && sameEdit(t.content[i], c) {
				diffs[i] = t.diffs[i]
			}
		}
		t.content, t.diffs = content, diffs
	}
	if f.Locations != nil {
		t.locations = t.locations[:0]
		for _, l := range f.Locations {
			t.locations = append(t.locations, l.Path)
		}
	}
}

// mergeMeta reads agent-specific metadata: goose's tool and extension names
// and streamed command output, and Antigravity's autoReview details.
func (t *toolState) mergeMeta(meta json.RawMessage) {
	if len(meta) == 0 {
		return
	}
	var m struct {
		Goose struct {
			ToolCall struct {
				ToolName      string `json:"toolName"`
				ExtensionName string `json:"extensionName"`
			} `json:"toolCall"`
		} `json:"goose"`
		Antigravity struct {
			AutoReview *struct {
				Decision    string `json:"decision"`
				Mode        string `json:"mode"`
				Reason      string `json:"reason"`
				Explanation string `json:"explanation"`
				Message     string `json:"message"`
				Trigger     *struct {
					Type string `json:"type"`
				} `json:"trigger"`
			} `json:"autoReview"`
		} `json:"antigravity"`
		ToolNotification struct {
			Type   string `json:"type"`
			Params struct {
				Chunks []struct {
					Output string `json:"output"`
				} `json:"chunks"`
			} `json:"params"`
		} `json:"toolNotification"`
	}
	if json.Unmarshal(meta, &m) != nil {
		return
	}
	if n := m.Goose.ToolCall.ToolName; n != "" {
		t.metaTool, t.metaExt = n, m.Goose.ToolCall.ExtensionName
	}
	if ar := m.Antigravity.AutoReview; ar != nil {
		reason := firstNonEmpty(ar.Reason, ar.Explanation, ar.Message)
		if reason == "" && ar.Decision == "ask" && ar.Trigger != nil && ar.Trigger.Type != "" {
			reason = "auto review (" + ar.Trigger.Type + ")"
		}
		if reason != "" {
			t.reviewReason = printable(reason)
		}
	}
	if m.ToolNotification.Type == "live_output" {
		for _, c := range m.ToolNotification.Params.Chunks {
			if t.liveOutput.Len() < 64<<10 {
				t.liveOutput.WriteString(c.Output)
			}
		}
	}
}

func firstNonEmpty(vs ...string) string {
	for _, v := range vs {
		if s := strings.TrimSpace(v); s != "" {
			return s
		}
	}
	return ""
}

func (t *toolState) terminal() bool {
	return t.status == acp.ToolCompleted || t.status == acp.ToolFailed
}

// toolName is the best available machine name of the tool.
func (t *toolState) toolName() string {
	if t.metaTool != "" {
		return t.metaTool
	}
	return t.name
}

type classified struct {
	itemType     string // commandExecution | fileChange | mcpToolCall | toolCall
	command      string
	server, tool string
	mcpArgs      json.RawMessage
	paths        []string
}

var shellNames = []string{"shell", "bash", "terminal", "exec", "run_command", "execute_command", "run_shell_command"}

var editNames = []string{
	"write_file", "write_to_file", "edit_file", "replace_file_content",
	"multi_replace_file_content", "apply_patch", "delete_file", "remove_file",
}

func inputString(raw json.RawMessage, keys ...string) string {
	var m map[string]any
	if json.Unmarshal(raw, &m) != nil {
		return ""
	}
	for _, k := range keys {
		if s, ok := m[k].(string); ok && s != "" {
			return s
		}
		if a, ok := m[k].([]any); ok && len(a) > 0 {
			parts := make([]string, 0, len(a))
			for _, x := range a {
				if s, ok := x.(string); ok {
					parts = append(parts, s)
				}
			}
			return strings.Join(parts, " ")
		}
	}
	return ""
}

// callMCPTool extracts server, tool and arguments from Antigravity's lazy
// MCP wrapper (`call_mcp_tool`).
func callMCPTool(raw json.RawMessage) (server, tool string, args json.RawMessage) {
	var m map[string]json.RawMessage
	if json.Unmarshal(raw, &m) != nil {
		return "", "", nil
	}
	str := func(keys ...string) string {
		for _, k := range keys {
			if v, ok := m[k]; ok {
				var s string
				if json.Unmarshal(v, &s) == nil && s != "" {
					return s
				}
			}
		}
		return ""
	}
	server = str("ServerName", "serverName", "server_name", "server")
	tool = str("ToolName", "toolName", "tool_name", "tool")
	for _, k := range []string{"Arguments", "arguments", "args"} {
		v, ok := m[k]
		if !ok || len(v) == 0 || string(v) == "null" {
			continue
		}
		var s string
		if json.Unmarshal(v, &s) == nil && json.Valid([]byte(s)) {
			args = json.RawMessage(s)
		} else {
			args = v
		}
		break
	}
	return server, tool, args
}

func (t *toolState) classify() classified {
	name := t.toolName()
	low := strings.ToLower(name)

	// MCP tools: harnesses prefix them with their server ("swk__fleet_list",
	// "mcp__swk__fleet_list").
	if strings.Contains(name, "__") {
		n := strings.TrimPrefix(name, "mcp__")
		server, tool, _ := strings.Cut(n, "__")
		if t.metaExt != "" {
			server = t.metaExt
		}
		return classified{itemType: "mcpToolCall", server: server, tool: tool}
	}

	// Antigravity lazy MCP wrapper (1.5.26+): call_mcp_tool with
	// ServerName/ToolName/Arguments in rawInput.
	if low == "call_mcp_tool" || (name == "" && strings.EqualFold(strings.TrimSpace(t.title), "call_mcp_tool")) {
		if server, tool, args := callMCPTool(t.rawInput); server != "" && tool != "" {
			return classified{itemType: "mcpToolCall", server: server, tool: tool, mcpArgs: args}
		}
	}

	// Antigravity eager MCP tools: single-underscore "mcp_<server>_<tool>".
	if strings.HasPrefix(name, "mcp_") &&
		t.kind != acp.KindExecute && t.kind != acp.KindEdit && t.kind != acp.KindDelete && t.kind != acp.KindMove {
		rest := strings.TrimPrefix(name, "mcp_")
		if t.fleetServer != "" && strings.HasPrefix(rest, t.fleetServer+"_") {
			if tool := strings.TrimPrefix(rest, t.fleetServer+"_"); tool != "" {
				return classified{itemType: "mcpToolCall", server: t.fleetServer, tool: tool}
			}
		}
		if server, tool, ok := strings.Cut(rest, "_"); ok && server != "" && tool != "" {
			return classified{itemType: "mcpToolCall", server: server, tool: tool}
		}
	}

	cmd := inputString(t.rawInput, "command", "cmd", "commandLine", "CommandLine")
	isShell := t.kind == acp.KindExecute
	for _, s := range shellNames {
		if low == s || strings.HasSuffix(low, "_"+s) {
			isShell = true
		}
	}
	if isShell {
		if cmd == "" {
			cmd = t.title
		}
		return classified{itemType: "commandExecution", command: cmd}
	}

	var diffs []string
	for _, c := range t.content {
		if c.Type == "diff" {
			diffs = append(diffs, c.Path)
		}
	}
	isEdit := len(diffs) > 0 || t.kind == acp.KindEdit || t.kind == acp.KindDelete || t.kind == acp.KindMove
	if !isEdit {
		for _, e := range editNames {
			if low == e {
				isEdit = true
				break
			}
		}
	}
	if isEdit {
		paths := diffs
		if len(paths) == 0 {
			paths = append(paths, t.locations...)
		}
		if len(paths) == 0 {
			if p := inputString(t.rawInput, "path", "file_path", "filePath", "file", "TargetFile", "target_file", "AbsolutePath", "absolute_path"); p != "" {
				paths = []string{p}
			}
		}
		return classified{itemType: "fileChange", paths: paths}
	}
	return classified{itemType: "toolCall"}
}

func (t *toolState) info(cl classified) ToolInfo {
	return ToolInfo{
		ItemType: cl.itemType,
		Kind:     t.kind,
		Name:     t.toolName(),
		Title:    t.title,
		Server:   cl.server,
		Tool:     cl.tool,
		Command:  cl.command,
		Paths:    append([]string(nil), cl.paths...),
	}
}

// codexStatus maps ACP tool status onto the statuses the UI already shows.
func (t *toolState) codexStatus() string {
	switch t.status {
	case acp.ToolCompleted:
		return "completed"
	case acp.ToolFailed:
		if t.unfinished {
			return "interrupted"
		}
		return "failed"
	}
	return "inProgress"
}

// output is the tool's text result.
func (t *toolState) output() string {
	if s := acp.ToolText(t.content); s != "" {
		return s
	}
	var o struct {
		Stdout string `json:"stdout"`
		Stderr string `json:"stderr"`
		Output string `json:"output"`
	}
	if json.Unmarshal(t.rawOutput, &o) == nil {
		if s := strings.TrimRight(o.Stdout+o.Stderr+o.Output, "\n"); s != "" {
			return s
		}
	}
	if t.liveOutput.Len() > 0 {
		return t.liveOutput.String()
	}
	var s string
	if json.Unmarshal(t.rawOutput, &s) == nil {
		return s
	}
	if len(t.rawOutput) > 0 {
		return string(t.rawOutput)
	}
	return ""
}

func (t *toolState) exitCode() *int {
	var o map[string]any
	if json.Unmarshal(t.rawOutput, &o) != nil {
		return nil
	}
	for _, k := range []string{"exit_code", "exitCode", "code"} {
		if f, ok := o[k].(float64); ok {
			n := int(f)
			return &n
		}
	}
	return nil
}

// item renders the tool call in the shape of the matching Codex item, so
// the web UI and CLI render it without special cases. Unclassified tools
// become a generic "toolCall".
func (t *toolState) item() model.Item {
	cl := t.classify()
	raw := map[string]any{"type": cl.itemType, "id": t.itemID, "status": t.codexStatus(), "acp": map[string]any{
		"toolCallId": t.id, "title": t.title, "kind": t.kind, "name": t.toolName(),
	}}
	switch cl.itemType {
	case "commandExecution":
		raw["command"] = cl.command
		if code := t.exitCode(); code != nil {
			raw["exitCode"] = *code
		}
		if t.completed {
			raw["aggregatedOutput"] = t.output()
		}
	case "mcpToolCall":
		raw["server"], raw["tool"] = cl.server, cl.tool
		args := cl.mcpArgs
		if len(args) == 0 {
			args = t.rawInput
		}
		if len(args) == 0 {
			args = json.RawMessage(`{}`)
		}
		raw["arguments"] = args
		if t.completed {
			out := t.output()
			if t.status == acp.ToolFailed {
				raw["error"] = map[string]string{"message": out}
			} else {
				raw["result"] = map[string]any{"content": []map[string]string{{"type": "text", "text": out}}}
			}
		}
	case "fileChange":
		changes := make([]map[string]string, 0, len(cl.paths))
		byPath := map[string]int{}
		for i, c := range t.content {
			if c.Type == "diff" {
				byPath[c.Path] = i
			}
		}
		for _, p := range cl.paths {
			ch := map[string]string{"path": p, "kind": "update"}
			if i, ok := byPath[p]; ok {
				if t.content[i].OldText == nil {
					ch["kind"] = "add"
				}
				ch["diff"] = t.diffAt(i)
			}
			if t.kind == acp.KindDelete {
				ch["kind"] = "delete"
			}
			changes = append(changes, ch)
		}
		raw["changes"] = changes
	default:
		raw["title"], raw["kind"] = t.title, t.kind
		raw["tool"] = t.toolName()
		if len(t.rawInput) > 0 {
			raw["input"] = t.rawInput
		}
		if len(t.locations) > 0 {
			raw["locations"] = t.locations
		}
		if t.completed {
			raw["output"] = t.output()
		}
	}
	return model.Item{TurnID: t.turnID, ItemID: t.itemID, ItemType: cl.itemType, Raw: model.Marshal(raw)}
}

// diffText is the unified diff of the call's file edits.
func (t *toolState) diffText() string {
	var b strings.Builder
	for i, c := range t.content {
		if c.Type == "diff" {
			b.WriteString(t.diffAt(i))
		}
	}
	return b.String()
}

// diffAt renders content[i], a diff entry, once.
func (t *toolState) diffAt(i int) string {
	if len(t.diffs) != len(t.content) {
		t.diffs = make([]string, len(t.content))
	}
	if t.diffs[i] == "" {
		c := t.content[i]
		t.diffs[i] = unifiedDiff(c.Path, c.OldText, c.NewText)
	}
	return t.diffs[i]
}

// sameEdit reports whether two diff entries describe the same edit.
func sameEdit(a, b acp.ToolCallContent) bool {
	if a.Type != "diff" || b.Type != "diff" || a.Path != b.Path || a.NewText != b.NewText || (a.OldText == nil) != (b.OldText == nil) {
		return false
	}
	return a.OldText == nil || *a.OldText == *b.OldText
}
