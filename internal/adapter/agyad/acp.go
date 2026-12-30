// SPDX-License-Identifier: GPL-3.0-or-later

package agyad

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/jm2/switchworks/internal/acp"
	"github.com/jm2/switchworks/internal/adapter"
	"github.com/jm2/switchworks/internal/adapter/acpad"
)

// UsesHeadless reports whether these options force headless stream-json
// mode rather than ACP (used by the node when advertising image support).
func (o Options) UsesHeadless() bool {
	return o.PerTurn || strings.EqualFold(strings.TrimSpace(o.Protocol), "headless")
}

// useACP reports whether a should run sessions over `agy acp` rather than
// headless stream-json.
func (a *Adapter) useACP(env map[string]string) (bool, error) {
	proto := strings.ToLower(strings.TrimSpace(a.cfg.Options.Protocol))
	switch proto {
	case "headless":
		return false, nil
	case "acp":
		if a.cfg.Options.PerTurn {
			return false, errors.New(`agy: per_turn applies to headless mode only and cannot be combined with protocol "acp"`)
		}
		f, err := a.flags(env)
		if err != nil {
			return false, fmt.Errorf("agy: protocol is \"acp\" but probing %s failed: %w", a.cfg.Bin, err)
		}
		if !f.acp {
			return false, fmt.Errorf("agy: protocol is \"acp\" but %s does not offer the acp subcommand", a.cfg.Bin)
		}
		return true, nil
	case "", "auto":
		if a.cfg.Options.PerTurn {
			return false, nil
		}
		f, err := a.flags(env)
		if err != nil {
			// Fall through to headless so LookPath / startup reports the
			// underlying binary error consistently.
			return false, nil
		}
		return f.acp, nil
	default:
		return false, fmt.Errorf("agy: unknown protocol %q (use auto, acp, or headless)", a.cfg.Options.Protocol)
	}
}

func (a *Adapter) acpAdapter() *acpad.Adapter {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.acp != nil {
		return a.acp
	}
	var cfgOpts map[string]string
	if tl := strings.TrimSpace(a.cfg.Options.ThoughtLevel); tl != "" {
		cfgOpts = map[string]string{"thought_level": tl}
	}
	a.acp = acpad.New(acpad.Config{
		Harness:         Harness,
		Bin:             a.cfg.Bin,
		Env:             a.cfg.Env,
		ConfigOptions:   cfgOpts,
		SteerWithPrompt: true,
		ArgsFor:         a.acpArgs,
		ModesFor:        acpModes,
		PolicyStrict:    acpPolicyStrict,
		PermissionCheck: acpPermissionCheck,
		SessionMeta:     acpSessionMeta,
		Stderr:          a.cfg.Stderr,
		Tap:             a.cfg.Tap,
		Logf:            a.cfg.Logf,
	})
	return a.acp
}

// acpSessionMeta opts the session's fleet MCP server into eager tool schema
// loading on agy acp 1.5.26+ so the model sees fleet tool schemas directly
// instead of discovering them through read_file + call_mcp_tool.
func acpSessionMeta(spec adapter.StartSpec) json.RawMessage {
	if spec.MCP == nil || spec.MCP.Name == "" {
		return nil
	}
	b, err := json.Marshal(map[string]any{
		"antigravity": map[string]any{
			"eagerMcpServers": []string{spec.MCP.Name},
		},
	})
	if err != nil {
		return nil
	}
	return b
}

// wrapACPError adds actionable agy hints to ACP startup/resume errors,
// matching headless agyad's stderr guidance while preserving error wrapping.
func wrapACPError(err error) error {
	if err == nil {
		return nil
	}
	low := strings.ToLower(err.Error())
	switch {
	case strings.Contains(low, "authentication required") || strings.Contains(low, "not signed in") || strings.Contains(low, "unauthenticated"):
		return fmt.Errorf("%w (sign in once by running agy interactively on this host)", err)
	case (strings.Contains(low, "conversation") || strings.Contains(low, "session")) && strings.Contains(low, "not found"):
		return fmt.Errorf("%w (agy no longer has this conversation, for example after `agy conversations clean`; start a new session)", err)
	}
	return err
}

// baseEnv merges adapter and session env without headless fleet-tools hacks
// (for probing --help before a process starts).
func (a *Adapter) baseEnv(spec adapter.StartSpec) map[string]string {
	env := map[string]string{}
	for k, v := range a.cfg.Env {
		env[k] = v
	}
	for k, v := range spec.Env {
		env[k] = v
	}
	return env
}

// envHasFold reports whether m already defines key (case-insensitively).
func envHasFold(m map[string]string, key string) bool {
	for k := range m {
		if strings.EqualFold(k, key) {
			return true
		}
	}
	return false
}

// acpArgs builds the `agy acp` command line, environment overrides and any
// startup warnings for spec.
func (a *Adapter) acpArgs(spec adapter.StartSpec) ([]string, map[string]string, []string, error) {
	f, err := a.flags(a.baseEnv(spec))
	if err != nil {
		return nil, nil, nil, err
	}
	args := []string{"acp"}
	extraEnv := map[string]string{}
	var warns []string
	switch {
	case skipsPermissions(spec):
		args = append(args, "--dangerously-skip-permissions")
	case spec.Sandbox == "read-only":
		args = append(args, "--sandbox")
		if f.acpSettings {
			s, err := a.buildReadOnlySettings()
			if err != nil {
				return nil, nil, nil, err
			}
			args = append(args, "--settings", s)
		} else {
			w, err := a.checkACPReadOnlySettings()
			if err != nil {
				return nil, nil, nil, err
			}
			warns = append(warns, w...)
		}
	case spec.Sandbox == "workspace-write":
		args = append(args, "--sandbox")
		// Give sandboxed writable sessions their own cache directory
		// (XDG_CACHE_HOME and CCACHE_DIR), just like Codex sessions, so
		// tools like ccache and gh work when ~/.cache is read-only.
		if spec.CacheDir != "" && filepath.IsAbs(spec.CacheDir) && f.acpAddDir {
			args = append(args, "--add-dir", spec.CacheDir)
			for _, k := range []string{"XDG_CACHE_HOME", "CCACHE_DIR"} {
				if !envHasFold(a.cfg.Env, k) && !envHasFold(spec.Env, k) {
					extraEnv[k] = spec.CacheDir
				}
			}
		}
	}
	if !a.cfg.Options.Telemetry && f.acpDisableTelemetry && !hasArg(a.cfg.ExtraArgs, "--disable-telemetry") {
		args = append(args, "--disable-telemetry")
	}
	if !a.cfg.Options.SlashCommands && f.acpNoSlash && !hasArg(a.cfg.ExtraArgs, "--disable-slash-commands") {
		args = append(args, "--disable-slash-commands")
	}
	args = append(args, a.cfg.ExtraArgs...)

	if !envHasFold(a.cfg.Env, "AGY_CLI_DISABLE_AUTO_UPDATE") && !envHasFold(spec.Env, "AGY_CLI_DISABLE_AUTO_UPDATE") {
		extraEnv["AGY_CLI_DISABLE_AUTO_UPDATE"] = "1"
	}
	if a.cfg.Options.AutoCompactTokens > 0 {
		extraEnv["AGY_CLI_AUTO_COMPACT_OVERRIDE"] = strconv.Itoa(a.cfg.Options.AutoCompactTokens)
	}
	return args, extraEnv, warns, nil
}

// acpModes maps a Switchworks sandbox + approval policy onto agy acp session
// modes, in preference order, and reports whether runtime policy switching
// (SetApprovalPolicy) is allowed.
//
// Only writable sandboxed sessions allow switching: --dangerously-skip-permissions
// is a process-lifetime flag that set_mode cannot undo, and read-only sessions
// stay locked to default mode + the adapter's permission gate.
func acpModes(spec adapter.StartSpec, policy string) ([]string, bool) {
	if skipsPermissions(spec) {
		return nil, false
	}
	if spec.Sandbox == "read-only" {
		return []string{"default"}, false
	}
	switch policy {
	case "on-request":
		return []string{"auto", "default"}, true
	case "never", "on-failure":
		return []string{"accept-edits", "default"}, true
	default: // "untrusted", "", or unknown
		return []string{"default"}, true
	}
}

// acpPolicyStrict: agy 1.5.7+ defaults to Auto, so every session below
// danger-full-access must have its mode explicitly applied (including
// read-only, untrusted, empty, and never -> accept-edits).
func acpPolicyStrict(spec adapter.StartSpec, policy string) bool {
	return !skipsPermissions(spec)
}

// acpPermissionCheck enforces read-only sessions on agy acp: fleet tools
// (handled earlier by acpad) are allowed; file edits, commands, mode
// switches, and unknown tools are rejected automatically.
func acpPermissionCheck(spec adapter.StartSpec, tool acpad.ToolInfo) (acpad.PermissionAction, string) {
	if spec.Sandbox != "read-only" {
		return acpad.PermissionAsk, ""
	}
	switch {
	case tool.ItemType == "fileChange":
		if len(tool.Paths) > 0 {
			return acpad.PermissionDeny, "read-only session denied file edit: " + strings.Join(tool.Paths, ", ")
		}
		return acpad.PermissionDeny, "read-only session denied file edit"
	case tool.ItemType == "commandExecution":
		return acpad.PermissionDeny, "read-only session denied command: " + truncate(tool.Command, 120)
	case tool.Kind == acp.KindRead || tool.Kind == acp.KindSearch || tool.Kind == acp.KindThink:
		return acpad.PermissionAsk, ""
	default:
		name := tool.Name
		if name == "" {
			name = tool.Title
		}
		if name == "" {
			name = tool.Kind
		}
		return acpad.PermissionDeny, "read-only session denied tool " + name
	}
}

// checkACPReadOnlySettings checks agy's global settings.json when agy acp
// has no --settings flag to override it for a read-only session. If the file
// cannot be read, skips prompts globally, or pre-approves file writes, the
// session is refused (fail closed). Pre-approved command rules produce a
// warning, matching headless --settings behavior.
func (a *Adapter) checkACPReadOnlySettings() ([]string, error) {
	path := settingsPath(a.cfg)
	doc, perms, allow, err := readSettings(path)
	if err != nil {
		return nil, fmt.Errorf("agy: %s: %w", path, err)
	}
	if _, isList := perms["deny"].([]any); !isList && perms["deny"] != nil {
		return nil, fmt.Errorf("agy: %s: permissions.deny is not a list", path)
	}
	if tp, ok := doc["toolPermission"].(string); ok {
		switch strings.ToLower(strings.TrimSpace(tp)) {
		case "", "request-review", "strict", "ask":
		default:
			return nil, fmt.Errorf("agy: %s sets toolPermission=%q and agy acp has no --settings flag to override it for read-only sessions (set agy.protocol to \"headless\" or change toolPermission)", path, tp)
		}
	}
	var warns []string
	for _, entry := range allow {
		rule, ok := entry.(string)
		if !ok {
			continue
		}
		low := strings.ToLower(strings.TrimSpace(rule))
		switch {
		case ruleAllowsWrite(low):
			return nil, fmt.Errorf("agy: %s allows file writes (%q) and agy acp has no --settings flag to override it for read-only sessions (remove that allow rule or set agy.protocol to \"headless\")", path, rule)
		case ruleAllowsCommand(low):
			warns = append(warns, fmt.Sprintf("agy acp has no --settings flag; %s allows %q, which may run without asking even in a read-only session", path, rule))
		}
	}
	return warns, nil
}

func ruleAllowsWrite(low string) bool {
	if low == "*" {
		return true
	}
	for _, prefix := range []string{
		"write_file", "write_to_file", "edit_file", "replace_file",
		"multi_replace_file", "delete_file", "remove_file", "apply_patch",
	} {
		if low == prefix || strings.HasPrefix(low, prefix+"(") {
			return true
		}
	}
	return false
}

func ruleAllowsCommand(low string) bool {
	for _, prefix := range []string{"command", "run_command", "bash", "shell"} {
		if low == prefix || strings.HasPrefix(low, prefix+"(") {
			return true
		}
	}
	return false
}

// buildReadOnlySettings builds the --settings JSON payload that forces agy's
// default mode and adds write_file(*) to permissions.deny while carrying over
// the user's own rules from settings.json.
func (a *Adapter) buildReadOnlySettings() (string, error) {
	if hasArg(a.cfg.ExtraArgs, "--settings") {
		return "", errors.New("agy: node.json agy.args has --settings, but a read-only agy session needs its own (or set --mode there)")
	}
	path := settingsPath(a.cfg)
	_, perms, _, err := readSettings(path)
	if err != nil {
		return "", fmt.Errorf("agy: %s: %w", path, err)
	}
	deny, isList := perms["deny"].([]any)
	if !isList && perms["deny"] != nil {
		return "", fmt.Errorf("agy: %s: permissions.deny is not a list", path)
	}
	perms["deny"] = append(deny, "write_file(*)")
	b, err := json.Marshal(map[string]any{"agentMode": "", "permissions": perms})
	return string(b), err
}

// hasSubcommand reports whether help output lists name as a subcommand line
// (e.g. "  acp   Start an ACP server...").
func hasSubcommand(out []byte, name string) bool {
	target := []byte(name)
	for _, line := range bytes.Split(out, []byte("\n")) {
		trimmed := bytes.TrimSpace(line)
		if bytes.Equal(trimmed, target) {
			return true
		}
		if len(trimmed) > len(target) && bytes.HasPrefix(trimmed, target) {
			c := trimmed[len(target)]
			if c == ' ' || c == '\t' {
				return true
			}
		}
	}
	return false
}
