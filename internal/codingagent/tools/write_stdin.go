package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/MichaelKinsy/PiG/agent"
	"github.com/MichaelKinsy/PiG/ai"
)

// µPi: WriteStdinTool interacts with running PTY sessions started by bash(tty: true).
type WriteStdinTool struct {
	PTY *PTYManager
}

// CreateWriteStdinTool creates the write_stdin tool bound to mgr.
func CreateWriteStdinTool(mgr *PTYManager) *WriteStdinTool {
	return &WriteStdinTool{PTY: mgr}
}

func (t *WriteStdinTool) Name() string  { return "write_stdin" }
func (t *WriteStdinTool) Label() string { return "write_stdin" }

func (t *WriteStdinTool) ExecutionMode() agent.ToolExecutionMode { return agent.ToolModeSequential }

func (t *WriteStdinTool) Schema() ai.ToolSchema {
	return toolSchemaWithParameters(ai.ToolSchema{
		Name:        "write_stdin",
		Description: "Write characters to a running interactive PTY session (started via bash with tty: true) and return any new output, or poll for output when chars is empty.",
	}, `{"type":"object","required":["session_id"],"properties":{
		"session_id":{"type":"string","description":"PTY session ID returned by bash with tty: true (e.g. pty1)"},
		"chars":{"type":"string","description":"Characters to write to stdin (include \\n for Enter, or \\u0003 for Ctrl-C). Omit or pass empty string to poll for output"},
		"yield_time_ms":{"type":"number","description":"Milliseconds to wait for output (default 250 when writing, 2000 when polling; max 30000)"}
	}}`, false)
}

type writeStdinParams struct {
	SessionID   string   `json:"session_id"`
	Chars       string   `json:"chars,omitempty"`
	YieldTimeMs *float64 `json:"yield_time_ms,omitempty"`
}

func (t *WriteStdinTool) Execute(ctx context.Context, _ string, rawParams json.RawMessage, _ agent.ToolUpdateCallback) (agent.AgentToolResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if t.PTY == nil || !PTYEnabled() {
		return shellToolError("Interactive PTY mode is not enabled in this session."), nil
	}
	var p writeStdinParams
	if err := json.Unmarshal(rawParams, &p); err != nil {
		return agent.AgentToolResult{}, fmt.Errorf("write_stdin: invalid params: %w", err)
	}
	sessionID := strings.TrimSpace(p.SessionID)
	if sessionID == "" {
		return shellToolError("write_stdin: session_id is required"), nil
	}

	yield := defaultPTYWriteYield
	if p.Chars == "" {
		yield = defaultPTYPollYield
	}
	if p.YieldTimeMs != nil {
		if math.IsNaN(*p.YieldTimeMs) || math.IsInf(*p.YieldTimeMs, 0) || *p.YieldTimeMs < 0 {
			return shellToolError("write_stdin: invalid yield_time_ms"), nil
		}
		ms := *p.YieldTimeMs
		if maxMs := float64(maxPTYYield / time.Millisecond); ms > maxMs {
			ms = maxMs
		}
		yield = time.Duration(ms * float64(time.Millisecond))
		if yield > 0 {
			yield = time.Duration(clampPositiveDuration(uint64(yield), 0, uint64(maxPTYYield)))
		}
	}

	res, err := t.PTY.WriteAndRead(ctx, sessionID, p.Chars, yield)
	if err != nil {
		msg := err.Error()
		if strings.HasPrefix(sessionID, "bg") && strings.Contains(msg, "unknown PTY session") {
			msg += " (background bash jobs use wait, not write_stdin)"
		}
		return shellToolError(msg), nil
	}
	return formatPTYStepResult(res), nil
}

// capPTYOutput limits returned PTY output to shellMaxBytes using a UTF-8-safe head/tail split.
func capPTYOutput(text string) string {
	if len(text) <= shellMaxBytes {
		return text
	}
	headLimit := int(truncateHeadBytes(uint64(shellMaxBytes), uint64(shellHeadBytes)))
	tailLimit := int(truncateTailBytes(uint64(shellMaxBytes), uint64(headLimit)))
	headEnd := headLimit
	for headEnd > 0 && !utf8.RuneStart(text[headEnd]) {
		headEnd--
	}
	tailStart := len(text) - tailLimit
	for tailStart < len(text) && !utf8.RuneStart(text[tailStart]) {
		tailStart++
	}
	if headEnd >= tailStart {
		return text
	}
	omitted := int(headTailOmittedBytes(uint64(headEnd), uint64(tailStart)))
	notice := fmt.Sprintf("\n\n[... %s omitted from PTY output (exceeded %s limit) ...]\n\n", FormatSize(omitted), FormatSize(shellMaxBytes))
	if omitted <= len(notice) {
		return text
	}
	return text[:headEnd] + notice + text[tailStart:]
}

func formatPTYStepResult(res ptyStepResult) agent.AgentToolResult {
	text := capPTYOutput(res.Output)
	if text == "" {
		text = "(no output)"
	}
	if res.Exited {
		if res.ExitCode != 0 {
			text = appendShellStatus(text, fmt.Sprintf("Command exited with code %d", res.ExitCode))
			return agent.AgentToolResult{
				Content: []ai.ToolResultMessageContent{ai.TextContent{Text: text}},
				Details: map[string]any{"session_id": res.SessionID, "running": false, "exit_code": res.ExitCode},
				IsError: true,
			}
		}
		text = appendShellStatus(text, fmt.Sprintf("[PTY session %s exited with code 0]", res.SessionID))
		return agent.AgentToolResult{
			Content: []ai.ToolResultMessageContent{ai.TextContent{Text: text}},
			Details: map[string]any{"session_id": res.SessionID, "running": false, "exit_code": 0},
		}
	}
	note := fmt.Sprintf("[PTY session %s is still running. Use write_stdin with session_id=%q to send input or poll for output, or send \"\\u0003\" (Ctrl-C) to interrupt.]", res.SessionID, res.SessionID)
	text = appendShellStatus(text, note)
	return agent.AgentToolResult{
		Content: []ai.ToolResultMessageContent{ai.TextContent{Text: text}},
		Details: map[string]any{"session_id": res.SessionID, "running": true},
	}
}

var _ agent.AgentTool = (*WriteStdinTool)(nil)
