// Ports packages/coding-agent/src/core/cut-off-response.ts (µPi).

package coding

import (
	"regexp"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/MichaelKinsy/PiG/agent"
	"github.com/MichaelKinsy/PiG/ai"
	icodingagent "github.com/MichaelKinsy/PiG/internal/codingagent"
)

// µPi: a response cut off at the output limit with no tool call did nothing, and would end the run: the model is told and goes on, up to
// maxCutOffNotices times in a row, each time thinking one level less. In Terminal-Bench 2.1, glm-5.3-flash ended 2 of its first 14 runs this
// way, after 65,536 tokens of thinking, with most of the time left.
//
// µPi: a response that ends with a normal stop inside its thinking (thinking, but no text and no tool call) also did nothing, and ended the
// run silently. Qwen 3.x models do this in a few percent of turns, at 13-23K of a 32K thinking budget. The model is told and goes on, up to
// maxSilentStopNotices times in a row, at the session's thinking level: the budget was not used up. A response with no thinking either is
// left to the empty-response retry (session_recovery.go isRetryableEmptyResponse).

// CutOffMessageType is the customType of the notice after a response cut off at the output limit with nothing done.
const CutOffMessageType = "cut-off-response"

// SilentStopMessageType is the customType of the notice after a response that stopped with thinking only.
const SilentStopMessageType = "silent-stop-response"

// cutOffNotice is the notice's text (cut-off-response.ts).
const cutOffNotice = "Your last response reached the output limit while you were still working it out, so nothing was done. Think in shorter steps: take the next concrete step now (a tool call, or write the result), and decide the rest from what it shows."

// silentStopNotice is the text of the notice after a response that stopped with thinking only.
const silentStopNotice = "Your last response ended inside your thinking, with no visible answer and no tool call, so nothing was done. Continue: take the next concrete step now (a tool call, or write the result)."

// maxCutOffNotices is how many such notices come in a row before the run ends as before.
const maxCutOffNotices = 3

// maxSilentStopNotices is how many silent-stop notices come in a row before the run ends as before.
const maxSilentStopNotices = 3

// cutOffThinkingLevels are the thinking levels a cut-off response steps down through ("off" is never chosen for the model).
var cutOffThinkingLevels = []ai.ModelThinkingLevel{ai.ThinkingMinimal, ai.ThinkingLow, ai.ThinkingMedium, ai.ThinkingHigh, ai.ThinkingXHigh, ai.ThinkingMax}

// cutOffResponses counts the responses in a row that did nothing: cut off at the output limit, or stopped with thinking only
// (cut-off-response.ts CutOffResponses).
type cutOffResponses struct {
	inARow             atomic.Int32
	silentInARow       atomic.Int32
	unsupportedInARow  atomic.Int32
	learnedLevels      atomic.Pointer[[]ai.ModelThinkingLevel]
	learnedModelID     atomic.Pointer[string]
}

// reset is a new prompt: a run that ended cut off must not leave it thinking less.
func (c *cutOffResponses) reset() {
	c.inARow.Store(0)
	c.silentInARow.Store(0)
	c.unsupportedInARow.Store(0)
}

var (
	unsupportedValueRe    = regexp.MustCompile(`(?i)unsupported[_ ]value|unsupported.*(?:reasoning|thinking)|invalid.*(?:reasoning|thinking).*effort`)
	supportedLevelsListRe = regexp.MustCompile(`(?i)(?:supported(?:\s+values)?(?:\s+are)?|expected\s+one\s+of|valid\s+values(?:\s+are)?)\s*[:\[]\s*([^\n\]}]+)`)
	thinkingTokenRe       = regexp.MustCompile(`(?i)\b(none|off|minimal|low|medium|high|xhigh|max)\b`)
)

// parseSupportedThinkingLevels extracts supported reasoning/thinking levels from provider 400 error text
// (e.g. Radiance's unsupported_value error listing 'low', 'high', 'xhigh' or 'none', 'minimal', 'low', 'high', 'max').
func parseSupportedThinkingLevels(errMsg string) []ai.ModelThinkingLevel {
	if errMsg == "" || !unsupportedValueRe.MatchString(errMsg) {
		return nil
	}
	m := supportedLevelsListRe.FindStringSubmatch(errMsg)
	if len(m) < 2 {
		return nil
	}
	tokens := thinkingTokenRe.FindAllString(m[1], -1)
	if len(tokens) == 0 {
		return nil
	}
	seen := make(map[ai.ModelThinkingLevel]bool, len(tokens))
	out := make([]ai.ModelThinkingLevel, 0, len(tokens))
	for _, tok := range tokens {
		var lvl ai.ModelThinkingLevel
		switch strings.ToLower(tok) {
		case "none", "off":
			lvl = ai.ThinkingOff
		case "minimal":
			lvl = ai.ThinkingMinimal
		case "low":
			lvl = ai.ThinkingLow
		case "medium":
			lvl = ai.ThinkingMedium
		case "high":
			lvl = ai.ThinkingHigh
		case "xhigh":
			lvl = ai.ThinkingXHigh
		case "max":
			lvl = ai.ThinkingMax
		default:
			continue
		}
		if !seen[lvl] {
			seen[lvl] = true
			out = append(out, lvl)
		}
	}
	return out
}

// applySupportedThinkingLevels updates model.ThinkingLevelMap so ai.ClampThinkingLevel respects
// the exact levels reported by the server.
func applySupportedThinkingLevels(model *ai.Model, supported []ai.ModelThinkingLevel) {
	if model == nil || len(supported) == 0 {
		return
	}
	allowed := make(map[ai.ModelThinkingLevel]bool, len(supported))
	for _, lvl := range supported {
		allowed[lvl] = true
	}
	newMap := make(map[ai.ModelThinkingLevel]*string, len(cutOffThinkingLevels)+1)
	for _, lvl := range append([]ai.ModelThinkingLevel{ai.ThinkingOff}, cutOffThinkingLevels...) {
		if allowed[lvl] {
			v := string(lvl)
			newMap[lvl] = &v
		} else {
			newMap[lvl] = nil
		}
	}
	model.ThinkingLevelMap = newMap
}

func (c *cutOffResponses) allowedStepDownLevels(model *ai.Model) []ai.ModelThinkingLevel {
	if model != nil {
		if ptr := c.learnedModelID.Load(); ptr != nil && *ptr == model.ID {
			if lvls := c.learnedLevels.Load(); lvls != nil && len(*lvls) > 0 {
				filtered := make([]ai.ModelThinkingLevel, 0, len(*lvls))
				for _, l := range cutOffThinkingLevels {
					if slices.Contains(*lvls, l) {
						filtered = append(filtered, l)
					}
				}
				if len(filtered) > 0 {
					return filtered
				}
			}
		}
		if supported := ai.GetSupportedThinkingLevels(model); len(supported) > 0 {
			filtered := make([]ai.ModelThinkingLevel, 0, len(supported))
			for _, l := range cutOffThinkingLevels {
				if slices.Contains(supported, l) {
					filtered = append(filtered, l)
				}
			}
			if len(filtered) > 0 {
				return filtered
			}
		}
	}
	return cutOffThinkingLevels
}

// thinkingLevel is level, one level less for each response in a row cut off at the output limit (not below minimal). The session's own
// level stays as it is; only the requests use this one.
func (c *cutOffResponses) thinkingLevel(level ai.ModelThinkingLevel) ai.ModelThinkingLevel {
	return c.thinkingLevelForModel(level, nil)
}

func (c *cutOffResponses) thinkingLevelForModel(level ai.ModelThinkingLevel, model *ai.Model) ai.ModelThinkingLevel {
	levels := c.allowedStepDownLevels(model)
	effective := level
	if model != nil {
		effective = ai.ClampThinkingLevel(model, level)
	}
	if ptr := c.learnedModelID.Load(); model != nil && ptr != nil && *ptr == model.ID {
		if lvls := c.learnedLevels.Load(); lvls != nil && len(*lvls) > 0 && !slices.Contains(*lvls, effective) {
			effective = nearestSupportedThinking(effective, *lvls)
		}
	}
	at := slices.Index(levels, effective)
	inARow := int(c.inARow.Load())
	if inARow == 0 || at <= 0 {
		return effective
	}
	return levels[max(0, at-inARow)]
}

func nearestSupportedThinking(target ai.ModelThinkingLevel, supported []ai.ModelThinkingLevel) ai.ModelThinkingLevel {
	if len(supported) == 0 {
		return target
	}
	all := append([]ai.ModelThinkingLevel{ai.ThinkingOff}, cutOffThinkingLevels...)
	idx := slices.Index(all, target)
	if idx < 0 {
		return supported[0]
	}
	// Prefer stepping down to the nearest lower supported level, else up.
	for i := idx; i >= 0; i-- {
		if slices.Contains(supported, all[i]) {
			return all[i]
		}
	}
	for i := idx + 1; i < len(all); i++ {
		if slices.Contains(supported, all[i]) {
			return all[i]
		}
	}
	return supported[0]
}

// answer returns the notice to put ahead of the next request when message did nothing (cut off at the output limit, maxTokens being the
// model's, or stopped with thinking only), or nil: the run goes on with it.
func (c *cutOffResponses) answer(message *agent.AssistantMessage, maxTokens int) *agent.AgentMessage {
	return c.answerForModel(message, maxTokens, nil)
}

func (c *cutOffResponses) answerForModel(message *agent.AssistantMessage, maxTokens int, model *ai.Model) *agent.AgentMessage {
	if message == nil {
		return nil
	}
	switch message.StopReason {
	case ai.StopReasonLength:
		return c.answerCutOff(message, maxTokens)
	case ai.StopReasonStop:
		if message.ErrorMessage == "" && thinkingOnly(message) {
			return c.answerSilentStop()
		}
	case ai.StopReasonError:
		if supported := parseSupportedThinkingLevels(message.ErrorMessage); len(supported) > 0 && c.unsupportedInARow.Load() < 2 {
			c.unsupportedInARow.Add(1)
			cp := slices.Clone(supported)
			c.learnedLevels.Store(&cp)
			if model != nil {
				id := model.ID
				c.learnedModelID.Store(&id)
				applySupportedThinkingLevels(model, cp)
			}
			return noticeMessage(CutOffMessageType, "Adjusted thinking level to a value supported by this model; retrying the request.")
		}
	}
	// The response did something: the counts start over. Both reset only here, so alternating cut-offs and silent stops still end.
	c.inARow.Store(0)
	c.silentInARow.Store(0)
	c.unsupportedInARow.Store(0)
	return nil
}

// answerCutOff handles a response stopped at the output limit.
func (c *cutOffResponses) answerCutOff(message *agent.AssistantMessage, maxTokens int) *agent.AgentMessage {
	// Only a response that did nothing but think: one cut off in its answer text ends as before (Pi's behaviour).
	for _, block := range message.Content {
		switch block := block.(type) {
		case ai.ToolCall:
			return nil
		case ai.TextContent:
			if strings.TrimSpace(block.Text) != "" {
				return nil
			}
		}
	}
	// Cut off below the output limit: the context ran out, which compact-and-retry handles.
	if maxTokens > 0 && icodingagent.IsRecoverableLength(message, maxTokens) {
		return nil
	}
	if c.inARow.Load() >= maxCutOffNotices {
		return nil
	}
	c.inARow.Add(1)
	return noticeMessage(CutOffMessageType, cutOffNotice)
}

// answerSilentStop handles a normal stop with thinking only.
func (c *cutOffResponses) answerSilentStop() *agent.AgentMessage {
	if c.silentInARow.Load() >= maxSilentStopNotices {
		return nil
	}
	c.silentInARow.Add(1)
	return noticeMessage(SilentStopMessageType, silentStopNotice)
}

// thinkingOnly reports whether message has thinking text but no visible text and no other block. Without thinking text it is an empty
// response, which the empty-response retry handles.
func thinkingOnly(message *agent.AssistantMessage) bool {
	thought := false
	for _, block := range message.Content {
		switch block := block.(type) {
		case ai.TextContent:
			if strings.TrimSpace(block.Text) != "" {
				return false
			}
		case ai.ThinkingContent:
			if strings.TrimSpace(block.Thinking) != "" {
				thought = true
			}
		default:
			return false
		}
	}
	return thought
}

func noticeMessage(customType, content string) *agent.AgentMessage {
	notice := agent.AgentMessage{Custom: map[string]any{
		"role":       agent.RoleCustom,
		"customType": customType,
		"content":    content,
		"display":    true,
		"timestamp":  time.Now().UnixMilli(),
	}}.WithOrderRecord()
	return &notice
}

// requestThinkingLevel is the session's thinking level, one level less for each response in a row cut off at the output limit
// (agent-session.ts _requestThinkingLevel).
func (s *Session) requestThinkingLevel() ai.ModelThinkingLevel {
	return s.cutOffResponses.thinkingLevelForModel(s.agent.ThinkingLevel(), s.agent.Model())
}
