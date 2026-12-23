package workflows

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"github.com/MichaelKinsy/PiG/ai"
	"github.com/MichaelKinsy/PiG/coding"
	"github.com/MichaelKinsy/PiG/coding/extension"
	"github.com/MichaelKinsy/PiG/coding/subagents"
)

// µPi: Lightweight native Guarded-Chain execution (`bash_chain`), inspired by HarnessMM's
// Guarded Decision Reuse without offline training, priors, or replacing `bash`.
// Delegates every step to the session's native `bash` tool so /remote SSH, background jobs,
// self-kill guard, shell state, post-edit checks, and worker git worktrees all work identically.

const maxBashChainSteps = 8

type bashChainGuard struct {
	ExitCode          *int   `json:"exit_code,omitempty"`
	ExitNonZero       bool   `json:"exit_nonzero,omitempty"`
	OutputContains    string `json:"output_contains,omitempty"`
	OutputNotContains string `json:"output_not_contains,omitempty"`
}

type bashChainStep struct {
	ID      string          `json:"id,omitempty"`
	Command string          `json:"command"`
	Timeout float64         `json:"timeout,omitempty"`
	When    *bashChainGuard `json:"when,omitempty"`
	OnFail  string          `json:"on_fail,omitempty"`
}

type bashChainReceipt struct {
	ID              string  `json:"id"`
	Command         string  `json:"command"`
	Status          string  `json:"status"` // "passed" | "failed" | "skipped" | "backgrounded"
	ExitCode        int     `json:"exitCode"`
	WallTimeSeconds float64 `json:"wallTimeSeconds,omitempty"`
	Output          string  `json:"output,omitempty"`
	SkipReason      string  `json:"skipReason,omitempty"`
	OnFailCommand   string  `json:"onFailCommand,omitempty"`
	OnFailOutput    string  `json:"onFailOutput,omitempty"`
	OnFailExitCode  int     `json:"onFailExitCode,omitempty"`
}

type bashStructuredReceipt struct {
	Output          string  `json:"output"`
	Truncated       bool    `json:"truncated"`
	ExitCode        int     `json:"exit_code"`
	WallTimeSeconds float64 `json:"wall_time_seconds"`
}

var bashExitCodeRE = regexp.MustCompile(`Command exited with code (\d+)`)

func extractBashReceipt(res extension.AgentToolResult, execErr error) (exitCode int, output string, wallSec float64, backgrounded bool) {
	var textParts []string
	for _, blk := range res.Content {
		if tc, ok := blk.(ai.TextContent); ok && tc.Text != "" {
			textParts = append(textParts, tc.Text)
		}
	}
	rawText := strings.Join(textParts, "\n")

	if len(res.StructuredContent) > 0 {
		var sc bashStructuredReceipt
		if err := json.Unmarshal(res.StructuredContent, &sc); err == nil {
			output = sc.Output
			if output == "" {
				output = rawText
			}
			return sc.ExitCode, output, sc.WallTimeSeconds, false
		}
	}

	output = rawText
	if execErr != nil {
		if output == "" {
			output = execErr.Error()
		}
		if m := bashExitCodeRE.FindStringSubmatch(output); m != nil {
			if code, convErr := strconv.Atoi(m[1]); convErr == nil {
				return code, output, 0, false
			}
		}
		return 1, output, 0, false
	}

	// Detect auto-backgrounded commands (e.g. >120s) so the chain stops instead of running dependent steps early.
	lower := strings.ToLower(output)
	if strings.Contains(lower, "moved to background") || strings.Contains(lower, "background job bg") || strings.Contains(lower, "running in background as bg") {
		return 0, output, 0, true
	}
	if res.IsError {
		if m := bashExitCodeRE.FindStringSubmatch(output); m != nil {
			if code, convErr := strconv.Atoi(m[1]); convErr == nil {
				return code, output, 0, false
			}
		}
		return 1, output, 0, false
	}
	return 0, output, 0, false
}

func evalBashChainGuard(guard *bashChainGuard, prev bashChainReceipt) (ok bool, reason string) {
	if guard == nil {
		// Default guard for step 2+: previous step must have exited 0.
		if prev.ExitCode != 0 {
			return false, fmt.Sprintf("previous step %s exited with code %d (expected 0)", prev.ID, prev.ExitCode)
		}
		return true, ""
	}
	if guard.ExitCode != nil && prev.ExitCode != *guard.ExitCode {
		return false, fmt.Sprintf("previous step %s exit_code=%d != required %d", prev.ID, prev.ExitCode, *guard.ExitCode)
	}
	if guard.ExitNonZero && prev.ExitCode == 0 {
		return false, fmt.Sprintf("previous step %s exited 0 (guard requires exit_nonzero)", prev.ID)
	}
	if guard.OutputContains != "" && !strings.Contains(prev.Output, guard.OutputContains) {
		return false, fmt.Sprintf("previous step %s output did not contain %q", prev.ID, guard.OutputContains)
	}
	if guard.OutputNotContains != "" && strings.Contains(prev.Output, guard.OutputNotContains) {
		return false, fmt.Sprintf("previous step %s output contained forbidden %q", prev.ID, guard.OutputNotContains)
	}
	return true, ""
}

// checkBashChainReadOnly validates that every command (and on_fail command) in a bash_chain call is safe read-only.
// Matches steps, command, and on_fail with strings.EqualFold to align with Go json.Unmarshal Unicode case folding.
// Fails closed on missing/malformed/duplicate keys, empty command, or non-string command/on_fail.
func checkBashChainReadOnly(input map[string]any) (block bool, reason string) {
	var (
		stepsCount  int
		rawStepsVal any
	)
	for k, v := range input {
		if strings.EqualFold(strings.TrimSpace(k), "steps") {
			stepsCount++
			rawStepsVal = v
		}
	}
	if stepsCount == 0 {
		return true, "bash_chain steps could not be validated in read-only mode."
	}
	if stepsCount > 1 {
		return true, "bash_chain has duplicate steps keys in read-only mode."
	}
	rawSteps, ok := rawStepsVal.([]any)
	if !ok || len(rawSteps) == 0 {
		return true, "bash_chain steps could not be validated in read-only mode."
	}
	for _, raw := range rawSteps {
		m, ok := raw.(map[string]any)
		if !ok {
			return true, "bash_chain step could not be validated in read-only mode."
		}
		var (
			cmdCount    int
			cmdVal      any
			onFailCount int
		)
		for k, v := range m {
			trimmed := strings.TrimSpace(k)
			switch {
			case strings.EqualFold(trimmed, "command"):
				cmdCount++
				cmdVal = v
				cmd, ok := v.(string)
				if !ok || strings.TrimSpace(cmd) == "" || !subagents.IsSafeReadOnlyBash(cmd) {
					return true, fmt.Sprintf("Mutating or invalid bash_chain command %q is blocked in read-only mode.", fmt.Sprint(v))
				}
			case strings.EqualFold(trimmed, "on_fail"):
				onFailCount++
				if v != nil {
					onFail, ok := v.(string)
					if !ok || (strings.TrimSpace(onFail) != "" && !subagents.IsSafeReadOnlyBash(onFail)) {
						return true, fmt.Sprintf("Mutating or invalid bash_chain on_fail command %q is blocked in read-only mode.", fmt.Sprint(v))
					}
				}
			}
		}
		if cmdCount == 0 || cmdVal == nil {
			return true, "bash_chain step command is missing in read-only mode."
		}
		if cmdCount > 1 {
			return true, "bash_chain step has duplicate command keys in read-only mode."
		}
		if onFailCount > 1 {
			return true, "bash_chain step has duplicate on_fail keys in read-only mode."
		}
	}
	return false, ""
}

func (c *Controller) makeBashChainTool() extension.ToolDefinition {
	return extension.ToolDefinition{
		Name:          "bash_chain",
		Label:         "bash_chain",
		Description:   "Run a guarded chain of sequential shell commands (e.g. build -> test -> lint) through the native bash executor without extra LLM turns between passing steps. Supports /remote, background jobs, and self-kill guard. By default each step after the first runs only if the previous step exited 0; customize with when ({exit_code, exit_nonzero, output_contains, output_not_contains}) or on_fail.",
		PromptSnippet: "Run a guarded multi-step bash chain (e.g. build -> test -> lint) in one turn without extra LLM roundtrips.",
		Parameters: json.RawMessage(`{
			"type": "object",
			"properties": {
				"steps": {
					"type": "array",
					"minItems": 1,
					"maxItems": 8,
					"description": "Ordered list of guarded shell steps (max 8).",
					"items": {
						"type": "object",
						"properties": {
							"id": { "type": "string", "description": "Optional short step label (default S1, S2, ...)." },
							"command": { "type": "string", "description": "Shell command to run via native bash." },
							"timeout": { "type": "number", "description": "Optional timeout in seconds for this step." },
							"when": {
								"type": "object",
								"description": "Optional guard evaluated on the immediately preceding step's receipt (default for step 2+: exit_code == 0).",
								"properties": {
									"exit_code": { "type": "integer" },
									"exit_nonzero": { "type": "boolean" },
									"output_contains": { "type": "string" },
									"output_not_contains": { "type": "string" }
								}
							},
							"on_fail": { "type": "string", "description": "Optional diagnostic/fallback command to run if this step exits non-zero, then stop the chain." }
						},
						"required": ["command"]
					}
				}
			},
			"required": ["steps"]
		}`),
		ExecutionMode: "sequential",
		Execute: func(ctx context.Context, callID string, args json.RawMessage, onUpdate extension.AgentToolUpdateCallback) (extension.AgentToolResult, error) {
			var input struct {
				Steps []bashChainStep `json:"steps"`
			}
			if err := json.Unmarshal(args, &input); err != nil {
				return extension.AgentToolResult{}, fmt.Errorf("invalid bash_chain arguments: %w", err)
			}
			if len(input.Steps) == 0 {
				return extension.AgentToolResult{}, errors.New("bash_chain requires at least one step")
			}
			if len(input.Steps) > maxBashChainSteps {
				return extension.AgentToolResult{}, fmt.Errorf("bash_chain supports at most %d steps (got %d)", maxBashChainSteps, len(input.Steps))
			}

			sess := coding.SessionFromContext(ctx)
			if sess == nil {
				sess = c.sess
			}
			if sess == nil {
				return extension.AgentToolResult{}, errors.New("bash_chain requires an active session")
			}
			bashDef, ok := sess.GetToolDefinition("bash")
			if !ok || bashDef.Execute == nil {
				return extension.AgentToolResult{}, errors.New("native bash tool is unavailable in this session")
			}

			runBash := func(stepCallID, cmd string, timeout float64) (int, string, float64, bool) {
				payload := map[string]any{"command": cmd}
				if timeout > 0 {
					payload["timeout"] = timeout
				}
				rawArgs, _ := json.Marshal(payload)
				res, err := bashDef.Execute(ctx, stepCallID, rawArgs, onUpdate)
				return extractBashReceipt(res, err)
			}

			receipts := make([]bashChainReceipt, 0, len(input.Steps))
			ranCount := 0
			skippedCount := 0
			backgrounded := false
			halted := false
			haltReason := ""
			var prev bashChainReceipt
			hasPrev := false

			for i, st := range input.Steps {
				stepID := strings.TrimSpace(st.ID)
				if stepID == "" {
					stepID = fmt.Sprintf("S%d", i+1)
				}
				cmd := strings.TrimSpace(st.Command)
				if cmd == "" {
					return extension.AgentToolResult{}, fmt.Errorf("step %s command must not be empty", stepID)
				}
				if ctx.Err() != nil {
					receipts = append(receipts, bashChainReceipt{
						ID:         stepID,
						Command:    cmd,
						Status:     "skipped",
						SkipReason: "cancelled",
					})
					skippedCount++
					continue
				}
				if halted {
					receipts = append(receipts, bashChainReceipt{
						ID:         stepID,
						Command:    cmd,
						Status:     "skipped",
						SkipReason: haltReason,
					})
					skippedCount++
					continue
				}
				if hasPrev {
					if pass, reason := evalBashChainGuard(st.When, prev); !pass {
						receipts = append(receipts, bashChainReceipt{
							ID:         stepID,
							Command:    cmd,
							Status:     "skipped",
							SkipReason: reason,
						})
						skippedCount++
						// Stop remaining chain unless a subsequent step explicitly guards on exit_nonzero.
						if prev.ExitCode != 0 {
							hasNextNonZero := false
							for _, nextSt := range input.Steps[i+1:] {
								if nextSt.When != nil && nextSt.When.ExitNonZero {
									hasNextNonZero = true
									break
								}
							}
							if !hasNextNonZero {
								halted = true
								haltReason = reason
							}
						} else {
							halted = true
							haltReason = reason
						}
						continue
					}
				}

				if onUpdate != nil {
					onUpdate(extension.AgentToolResult{
						Content: []ai.ToolResultMessageContent{ai.TextContent{
							Text: fmt.Sprintf("bash_chain: running %s (%d/%d): %s", stepID, i+1, len(input.Steps), cmd),
						}},
					})
				}

				exitCode, outText, wallSec, bg := runBash(fmt.Sprintf("%s:%s", callID, stepID), cmd, st.Timeout)
				ranCount++

				rec := bashChainReceipt{
					ID:              stepID,
					Command:         cmd,
					ExitCode:        exitCode,
					WallTimeSeconds: wallSec,
					Output:          outText,
				}
				switch {
				case bg:
					rec.Status = "backgrounded"
					backgrounded = true
					halted = true
					haltReason = fmt.Sprintf("step %s moved to background; wait for job before continuing", stepID)
				case exitCode == 0:
					rec.Status = "passed"
				default:
					rec.Status = "failed"
					if onFailCmd := strings.TrimSpace(st.OnFail); onFailCmd != "" {
						fCode, fOut, _, _ := runBash(fmt.Sprintf("%s:%s:on_fail", callID, stepID), onFailCmd, st.Timeout)
						rec.OnFailCommand = onFailCmd
						rec.OnFailOutput = fOut
						rec.OnFailExitCode = fCode
						halted = true
						haltReason = fmt.Sprintf("step %s failed (exit %d); ran on_fail and halted chain", stepID, exitCode)
					}
				}

				receipts = append(receipts, rec)
				prev = rec
				hasPrev = true
			}

			allPassed := !backgrounded && skippedCount == 0 && ranCount == len(input.Steps)
			for _, r := range receipts {
				if r.Status != "passed" {
					allPassed = false
					break
				}
			}
			savedTurns := 0
			if ranCount > 1 {
				savedTurns = ranCount - 1
			}

			var summary strings.Builder
			fmt.Fprintf(&summary, "bash_chain: %d/%d steps ran (%d skipped, %d LLM roundtrip(s) saved)\n", ranCount, len(input.Steps), skippedCount, savedTurns)
			for idx, r := range receipts {
				switch r.Status {
				case "skipped":
					fmt.Fprintf(&summary, "\n[%s] SKIPPED: %s (%s)\n", r.ID, r.Command, r.SkipReason)
				case "backgrounded":
					fmt.Fprintf(&summary, "\n[%s] BACKGROUNDED: %s\n%s\n", r.ID, r.Command, strings.TrimSpace(r.Output))
				default:
					fmt.Fprintf(&summary, "\n[%s] %s (exit %d, %.2fs): %s\n", r.ID, strings.ToUpper(r.Status), r.ExitCode, r.WallTimeSeconds, r.Command)
					out := strings.TrimSpace(r.Output)
					// Keep output compact for earlier passing steps while preserving full context on the final/failing step.
					if r.Status == "passed" && idx < len(receipts)-1 && len(out) > 1200 {
						out = out[:400] + "\n... [middle omitted] ...\n" + out[len(out)-700:]
					}
					if out != "" {
						summary.WriteString(out + "\n")
					}
					if r.OnFailCommand != "" {
						fmt.Fprintf(&summary, "[%s on_fail] (exit %d): %s\n%s\n", r.ID, r.OnFailExitCode, r.OnFailCommand, strings.TrimSpace(r.OnFailOutput))
					}
				}
			}

			details := map[string]any{
				"steps":        receipts,
				"ran":          ranCount,
				"skipped":      skippedCount,
				"savedTurns":   savedTurns,
				"allPassed":    allPassed,
				"backgrounded": backgrounded,
			}
			res := textResult(strings.TrimSpace(summary.String()), details)
			if !allPassed && !backgrounded && hasPrev && prev.Status == "failed" {
				res.IsError = true
			}
			return res, nil
		},
	}
}

func bashChainRootTool(pi extension.API) extension.ToolDefinition {
	def := (&Controller{}).makeBashChainTool()
	def.DefaultActive = new(false)
	def.Execute = func(ctx context.Context, id string, args json.RawMessage, upd extension.AgentToolUpdateCallback) (extension.AgentToolResult, error) {
		ctrl, err := controllerFromCtx(ctx, pi)
		if err != nil {
			return extension.AgentToolResult{}, err
		}
		return ctrl.makeBashChainTool().Execute(ctx, id, args, upd)
	}
	return def
}
