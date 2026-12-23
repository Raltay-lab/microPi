package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"math"

	"github.com/MichaelKinsy/PiG/agent"
	"github.com/MichaelKinsy/PiG/ai"
	"github.com/MichaelKinsy/PiG/internal/codingagent/checks"
	"github.com/MichaelKinsy/PiG/internal/codingagent/filetracking"
	"github.com/MichaelKinsy/PiG/internal/codingagent/jobs"
	"github.com/MichaelKinsy/PiG/internal/codingagent/remote"
)

// ─── Bash Tool ────────────────────────────────────────────────────────────────

// BashTool executes shell commands with local or caller-supplied operations.
// Ports packages/coding-agent/src/core/tools/bash.ts.
//
// Contract (mirrors upstream tools/bash.ts):
//   - One-shot spawn per call. cwd does NOT persist between calls unless ShellState is set.
//   - Resolved command = CommandPrefix + "\n" + command (when prefix set).
//   - Spawn via getShellConfig: settings shellPath, else /bin/bash, bash on
//     PATH, then sh (always with -c).
//   - Stream chunks: ANSI strip, binary sanitize, drop \r.
//   - Tempfile overflow at DEFAULT_MAX_BYTES (50 KB); rolling buffer 2x.
//   - On exit ≠ 0: append "Command exited with code N", return as IsError.
//     A signal-killed shell reports 128 + the signal number.
//   - On context cancel: append "Command aborted", return as IsError.
//   - Details: BashDetails{Truncation, FullOutputPath} on a truncated
//     success; error results carry none (upstream throws).
type BashTool struct {
	CWD string
	// Operations delegates command execution; nil selects local bash.
	Operations BashOperations
	// Settings is consulted via GetShellConfig to resolve shellPath. nil
	// falls through to the platform default.
	Settings SettingsView
	// CommandPrefix prepended (with \n) to every command. Empty = no prefix.
	CommandPrefix string
	// BinDir (<agentDir>/bin) is prepended to the command's PATH, mirroring
	// upstream getShellEnv. Empty leaves PATH unchanged.
	BinDir string
	// HideSessionEnvironment turns off upstream's exposeSessionEnvironment:
	// commands then see no PI_* session variables, and the prompt omits the
	// guideline that mentions them.
	HideSessionEnvironment bool
	// SpawnHook adjusts the command, working directory or environment before execution (upstream spawnHook). nil runs the command as built.
	SpawnHook BashSpawnHook
	// BackgroundJobs manages backgrounded bash commands and wakeup notifications.
	BackgroundJobs *jobs.Manager
	// OwnerAgentID is the hub agent ID of the agent this tool belongs to: "" for the root session, a subagent's instance ID otherwise.
	// µPi: backgrounded jobs record it as JobSpec.ParentID so wait can scope jobs per agent ('Hardened wait' D1).
	OwnerAgentID string
	// Remote routes execution over SSH when active.
	Remote *remote.Manager
	// Tracker, given, takes the files a command printed whole with `cat` as read, and the files it changed as edit
	// or write would as read and edited (µPi: microPi's fileTracker option).
	Tracker *filetracking.Tracker
	Checks  *checks.BackgroundChecks
	// EditToolActive reports whether the edit tool is there: then a command that changes a file as edit or write
	// would (`sed -i`, text redirected into a file) is watched here and refused on a remote machine
	// (bash_file_writes.go). Nil is false. µPi: microPi's editToolActive option.
	EditToolActive func() bool
	// ShellState persists bash cwd, filtered env, shopt, functions, and aliases across foreground calls via fd 3/4.
	// Nil by default on bare BashTool / CreateBashTool(dir, nil) to preserve PiG parity tests (µPi: shell-state persistence).
	ShellState *ShellState
	// PTY enables interactive tty mode (bash tty: true) when non-nil. Nil by default to preserve PiG parity (µPi: interactive PTY).
	PTY *PTYManager
}

func (t *BashTool) Name() string  { return "bash" }
func (t *BashTool) Label() string { return "" }

// OutputSchema mirrors upstream bashOutputSchema: the structuredContent of a
// completed command.
func (t *BashTool) OutputSchema() json.RawMessage { return json.RawMessage(shellOutputSchema) }

func (t *BashTool) Schema() ai.ToolSchema { return t.schema(false) }

// BorrowedSchema is Schema with the parameters shared, not copied: the caller reads them and never modifies them.
func (t *BashTool) BorrowedSchema() ai.ToolSchema { return t.schema(true) }

func (t *BashTool) schema(borrow bool) ai.ToolSchema {
	var guidelines []string
	if !t.HideSessionEnvironment {
		guidelines = append(guidelines, sessionGuideline)
	}
	autoBG := t.autoBackgroundSeconds()
	if autoBG > 0 {
		guidelines = append(guidelines, formatBashBackgroundGuideline(autoBG))
	}
	descriptionExtra := ""
	if t.ShellState != nil {
		descriptionExtra = " Working directory and shell state persist across foreground calls. Applies only to foreground bash calls, not read/edit/write/search tools."
	}
	return shellToolSchemaWithOptions("bash", "bash", guidelines, autoBG, true, t.PTY != nil, descriptionExtra, borrow)
}

// autoBackgroundSeconds is after how long a command goes on in the background: 0 without background jobs.
func (t *BashTool) autoBackgroundSeconds() float64 {
	if t.BackgroundJobs == nil {
		return 0
	}
	return autoBackgroundSeconds()
}

// clampPositiveDuration returns fallback when val is 0, else val capped at maxCap when maxCap > 0.
func clampPositiveDuration(val, fallback, maxCap uint64) uint64 {
	if val == 0 {
		return fallback
	}
	if maxCap > 0 && val > maxCap {
		return maxCap
	}
	return val
}

// PrepareArguments implements agent.ArgumentPreparer: Claude Code's run_in_background and Qwen Code's is_background
// are background (µPi: microPi's prepareArguments, argument-aliases.ts), and Grok Build's block_until_ms maps
// 0 -> background:true and N > 0 -> timeout:N/1000 when neither background nor timeout is already set.
func (t *BashTool) PrepareArguments(raw json.RawMessage) (json.RawMessage, error) {
	out := NormalizeToolArguments(raw, BashAliases)
	return normalizeBashBlockUntilMs(out), nil
}

// normalizeBashBlockUntilMs maps Grok Build's block_until_ms parameter to background/timeout
// only when neither background nor timeout is already set (µPi: auto-backgrounding alias).
func normalizeBashBlockUntilMs(raw json.RawMessage) json.RawMessage {
	if len(raw) == 0 || (!bytes.Contains(raw, []byte("block_until_ms")) && !bytes.Contains(raw, []byte(`\u`))) {
		return raw
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil || m == nil {
		return raw
	}
	val, ok := m["block_until_ms"]
	if !ok {
		return raw
	}
	ms, isNum := val.(float64)
	if !isNum || math.IsNaN(ms) || math.IsInf(ms, 0) || ms < 0 {
		return raw
	}
	delete(m, "block_until_ms")
	_, hasBg := m["background"]
	_, hasTimeout := m["timeout"]
	if !hasBg && !hasTimeout {
		if ms == 0 {
			m["background"] = true
		} else {
			m["timeout"] = ms / 1000.0
		}
	}
	encoded, err := json.Marshal(m)
	if err != nil {
		return raw
	}
	return encoded
}

// µPi: sequential, as microPi's: a response's calls run in order when one of them changes files or runs a command, so an edit and the
// command that tests it can come in one response (the system prompt's rule).
func (t *BashTool) ExecutionMode() agent.ToolExecutionMode { return agent.ToolModeSequential }

func (t *BashTool) remoteActive() bool {
	if t.Remote != nil && t.Remote.Active() {
		return true
	}
	if remoteOps, ok := t.Operations.(*RemoteBashOperations); ok && remoteOps.Remote != nil && remoteOps.Remote.Active() {
		return true
	}
	return false
}

// Execute runs the command through the shared shell tool execution (upstream
// createShellToolDefinition with the bash config: getShellConfig-resolved
// bash, the settings command prefix, and pig-bash temp files).
func (t *BashTool) Execute(ctx context.Context, _ string, rawParams json.RawMessage, onUpdate agent.ToolUpdateCallback) (agent.AgentToolResult, error) {
	operations := t.Operations
	local := operations == nil
	if operations == nil {
		localOps := &LocalShellOperations{ShellName: "bash", ResolveShell: func() (ShellConfig, error) { return resolveShellConfig(t.Settings) }}
		if t.Remote != nil && t.Remote.Active() {
			// µPi: honor BashTool.Remote and pin to remote-only (Local: nil) so mid-call Disconnect fails closed
			// instead of executing locally without selfKillPattern or WatchFiles/AwaitBaseline.
			operations = &RemoteBashOperations{Remote: t.Remote}
			local = false
		} else {
			// µPi: pin to localOps so mid-call Connect cannot execute a local-prepared command remotely.
			operations = localOps
			local = true
		}
	} else if remoteOps, ok := operations.(*RemoteBashOperations); ok {
		if remoteOps.Remote != nil && remoteOps.Remote.Active() {
			// µPi: pin to remote-only (Local: nil) so mid-call Disconnect fails closed instead of running locally.
			operations = &RemoteBashOperations{Remote: remoteOps.Remote}
			local = false
		} else {
			local = true
			if remoteOps.Local != nil {
				operations = remoteOps.Local
			} else {
				operations = &LocalShellOperations{ShellName: "bash", ResolveShell: func() (ShellConfig, error) { return resolveShellConfig(t.Settings) }}
			}
		}
	}
	autoBackground := t.autoBackgroundSeconds()
	if agent.StartedEarly(ctx) {
		// An early run may be dropped and must stay cancellable: it never moves to the background.
		autoBackground = 0
	}
	return executeShellTool(ctx, t.CWD, shellToolConfig{
		name:                     "bash",
		shellName:                "bash",
		tempFilePrefix:           "pi-bash",
		operations:               operations,
		local:                    local,
		autoBackgroundSeconds:    autoBackground,
		editToolActive:           t.EditToolActive,
		commandPrefix:            t.CommandPrefix,
		exposeSessionEnvironment: !t.HideSessionEnvironment,
		binDir:                   t.BinDir,
		spawnHook:                t.SpawnHook,
		backgroundJobs:           t.BackgroundJobs,
		ownerAgentID:             t.OwnerAgentID,
		remote:                   t.Remote,
		tracker:                  t.Tracker,
		checks:                   t.Checks,
		shellState:               t.ShellState,
		pty:                      t.PTY,
		resolveShell:             func() (ShellConfig, error) { return resolveShellConfig(t.Settings) },
	}, rawParams, onUpdate)
}
