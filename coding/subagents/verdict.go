package subagents

// µPi: structured verdicts for judge subagents. A gate that needs to know whether a judge passed no longer
// scans the judge's prose for a "VERDICT: PASS" line: it launches the judge with InvokeSpec.Verdict, the judge
// records its decision by calling the verdict tool, and InvokeResult.Verdict carries it back. Prose is never
// read as a verdict. A judge that ends its turn without the call is asked for it (nudgeForVerdict); one that
// still records nothing has no verdict, which no gate treats as a pass.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/MichaelKinsy/PiG/ai"
	"github.com/MichaelKinsy/PiG/coding/extension"
	"github.com/MichaelKinsy/PiG/internal/codingagent/jobs"
)

// The decisions the verdict tool accepts.
const (
	VerdictPass = "pass"
	VerdictFail = "fail"
)

// Verdict is the decision a judge recorded with the verdict tool.
type Verdict struct {
	Decision string `json:"decision"`          // VerdictPass or VerdictFail
	Summary  string `json:"summary,omitempty"` // evidence per requirement, or every blocking finding on fail
}

// Passed reports whether the verdict is a pass. A judge that recorded no verdict (nil) never passes.
func (v *Verdict) Passed() bool { return v != nil && v.Decision == VerdictPass }

// Failed reports whether the judge recorded a fail verdict.
func (v *Verdict) Failed() bool { return v != nil && v.Decision == VerdictFail }

// report is a judge's turn output: the recorded decision and the summary carrying its evidence.
func (v *Verdict) report() string { return fmt.Sprintf("[verdict: %s] %s", v.Decision, v.Summary) }

// VerdictExplanation is what a gate reports when a judge did not pass: the judge's recorded findings, or the
// reason no verdict exists. The judge's prose is deliberately left out: it is not a verdict, and a gate's caller
// must not read a decision into it.
func (r InvokeResult) VerdictExplanation() string {
	if r.Verdict != nil {
		return r.Verdict.Summary
	}
	msg := "no verdict recorded: the judge ended its turn without calling the verdict tool"
	if r.VerdictNudges > 0 {
		msg += fmt.Sprintf(" (asked again %d time(s))", r.VerdictNudges)
	}
	if r.Error != "" {
		msg += "\nError: " + r.Error
	}
	return msg
}

// judgeInstructions is the judge-mode part of a judge's prompt: the role prompt says what the role examines,
// this says how its decision is delivered. It is appended to the system prompt of a judge started in its own
// session, and to the fork-context user message of a forked judge, whose system prompt must stay the parent's
// for KV-cache reuse.
const judgeInstructions = `Judge mode:
- Your decision reaches the caller only through the verdict tool. Call it as your final action with decision "pass" or "fail" and a summary holding the concrete evidence per requirement, or every blocking finding on "fail". The call ends your turn.
- Your reply carries findings, not a decision: do not close it with a verdict line or an overall pass/fail statement; the verdict tool's summary is where that goes.
- A turn that ends without the verdict call records no verdict, and the caller treats that as not passed.`

// maxVerdictNudges bounds how often a judge is asked again for its verdict before the turn counts as verdict-less.
const maxVerdictNudges = 2

// verdictNudge is sent to a judge that ended its turn without recording a verdict.
const verdictNudge = `You ended your turn without calling the verdict tool, so no verdict was recorded. Call it now with decision "pass" or "fail" and a summary holding the evidence per requirement, or every blocking finding on "fail". Finish any verification you still need first, then make verdict your final action.`

func (inst *subagentInstance) hasVerdict() bool {
	inst.mu.Lock()
	defer inst.mu.Unlock()
	return inst.verdict != nil
}

// nudgeForVerdict asks a judge that ended its turn without a verdict to record one, up to maxVerdictNudges times,
// and returns the turn's final reply, error and number of nudges. A judge that already recorded a verdict, or
// whose turn failed, is left alone.
func (inst *subagentInstance) nudgeForVerdict(ctx context.Context, reply, turnErr string) (string, string, int) {
	if inst.hasVerdict() || turnErr != "" {
		return reply, turnErr, 0
	}
	nudges := 0
	for nudges < maxVerdictNudges && ctx.Err() == nil && !inst.hasVerdict() {
		nudges++
		inst.handle.Update(func(j *jobs.Job) {
			j.StateDetail = fmt.Sprintf("awaiting verdict (asked again %d/%d)", nudges, maxVerdictNudges)
		})
		inst.appendTranscript(jobs.TranscriptEntry{Role: "user", Text: verdictNudge})
		prevCount := len(inst.sess.Messages())
		text, err := extractTurnOutcome(inst.sess, prevCount, inst.sendTurn(ctx, verdictNudge))
		if text != "" {
			reply = text
		}
		if err != "" {
			turnErr = err
			break
		}
	}
	return reply, turnErr, nudges
}

// makeVerdictTool binds the verdict tool to one judge instance, so only that judge's own session can record
// its verdict. An invalid decision or an empty summary fails the call and the judge stays in its turn to retry.
// A valid call records the verdict (the last call of a turn decides) and ends the turn.
func (m *Manager) makeVerdictTool(inst *subagentInstance) extension.ToolDefinition {
	return extension.ToolDefinition{
		Name:          "verdict",
		Label:         "verdict",
		Description:   "Record your final verdict and end your turn. This call is the only way your decision reaches the caller: a verdict written in prose is not read. Use decision \"pass\" only when every requirement is verified against real evidence; otherwise \"fail\". The summary holds the evidence per requirement, or every blocking finding on \"fail\".",
		PromptSnippet: "Record a pass or fail verdict as the final action of a review or verification.",
		Parameters: json.RawMessage(`{
			"type": "object",
			"properties": {
				"decision": { "type": "string", "enum": ["pass", "fail"], "description": "Your decision." },
				"summary": { "type": "string", "description": "Concrete evidence per requirement, or every blocking finding on fail." }
			},
			"required": ["decision", "summary"],
			"additionalProperties": false
		}`),
		ExecutionMode: "sequential",
		Execute: func(_ context.Context, _ string, args json.RawMessage, _ extension.AgentToolUpdateCallback) (extension.AgentToolResult, error) {
			var input struct {
				Decision string `json:"decision"`
				Summary  string `json:"summary"`
			}
			if err := json.Unmarshal(args, &input); err != nil {
				return extension.AgentToolResult{}, fmt.Errorf("invalid verdict arguments: %w", err)
			}
			v := &Verdict{Decision: strings.ToLower(strings.TrimSpace(input.Decision)), Summary: strings.TrimSpace(input.Summary)}
			if v.Decision != VerdictPass && v.Decision != VerdictFail {
				return extension.AgentToolResult{}, fmt.Errorf("verdict decision must be %q or %q, got %q", VerdictPass, VerdictFail, input.Decision)
			}
			if v.Summary == "" {
				return extension.AgentToolResult{}, errors.New("verdict summary is required: the evidence per requirement, or the blocking findings")
			}
			inst.mu.Lock()
			inst.verdict = v
			inst.mu.Unlock()
			return extension.AgentToolResult{
				Content:   []ai.ToolResultMessageContent{ai.TextContent{Text: fmt.Sprintf("Verdict recorded (%s). Your turn ends here.", v.Decision)}},
				Details:   v,
				Terminate: true,
			}, nil
		},
	}
}
