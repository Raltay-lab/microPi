// Ports packages/coding-agent/src/core/cut-off-response.ts (µPi).

package coding

import (
	"context"
	"maps"
	"regexp"
	"slices"
	"strings"
	"sync"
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

// learnedThinkingKey scopes learned wire thinking levels to a specific (providerID, modelID) pair.
type learnedThinkingKey struct {
	providerID string
	modelID    string
}

func modelLearnedKey(model *ai.Model) learnedThinkingKey {
	if model == nil {
		return learnedThinkingKey{}
	}
	return learnedThinkingKey{providerID: providerID(model), modelID: model.ID}
}

// allThinkingLevels is the full ordered range from off through max.
var allThinkingLevels = []ai.ModelThinkingLevel{
	ai.ThinkingOff, ai.ThinkingMinimal, ai.ThinkingLow, ai.ThinkingMedium, ai.ThinkingHigh, ai.ThinkingXHigh, ai.ThinkingMax,
}

// cutOffResponses counts the responses in a row that did nothing: cut off at the output limit, or stopped with thinking only
// (cut-off-response.ts CutOffResponses). It also stores learned thinking-level wire tokens per (providerID, modelID) without
// mutating shared *ai.Model values.
type cutOffResponses struct {
	inARow            atomic.Int32
	silentInARow      atomic.Int32
	unsupportedInARow atomic.Int32

	mu      sync.RWMutex
	learned map[learnedThinkingKey]map[ai.ModelThinkingLevel]string
}

// reset is a new prompt: a run that ended cut off must not leave it thinking less.
// Learned server capabilities remain cached across prompts.
func (c *cutOffResponses) reset() {
	c.inARow.Store(0)
	c.silentInARow.Store(0)
	c.unsupportedInARow.Store(0)
}

var (
	// unsupportedValueRe only matches unsupported_value (or unsupported/invalid reasoning/thinking effort)
	// when reasoning, thinking, or effort appears alongside it — never tool_choice or image_detail errors.
	unsupportedValueRe    = regexp.MustCompile(`(?i)(?:unsupported[_ ]value.{0,200}(?:reasoning|thinking|effort)|(?:reasoning|thinking|effort).{0,200}unsupported[_ ]value|unsupported.{0,80}(?:reasoning|thinking)|invalid.{0,80}(?:reasoning|thinking).{0,40}effort)`)
	supportedLevelsListRe = regexp.MustCompile(`(?i)(?:supported(?:\s+values)?(?:\s+are)?|expected\s+one\s+of|valid\s+values(?:\s+are)?)\s*[:\[]\s*([^\n\]}]+)`)
	thinkingTokenRe       = regexp.MustCompile(`(?i)\b(none|off|minimal|low|medium|high|xhigh|max)\b`)
)

func canonicalThinkingToken(raw string) (ai.ModelThinkingLevel, string, bool) {
	lower := strings.ToLower(raw)
	switch lower {
	case "none":
		return ai.ThinkingOff, "none", true
	case "off":
		return ai.ThinkingOff, "off", true
	case "minimal":
		return ai.ThinkingMinimal, "minimal", true
	case "low":
		return ai.ThinkingLow, "low", true
	case "medium":
		return ai.ThinkingMedium, "medium", true
	case "high":
		return ai.ThinkingHigh, "high", true
	case "xhigh":
		return ai.ThinkingXHigh, "xhigh", true
	case "max":
		return ai.ThinkingMax, "max", true
	default:
		return "", "", false
	}
}

// parseSupportedThinkingLevelWire extracts supported reasoning/thinking levels and their exact
// wire tokens (preserving "none" vs "off") from provider 400 error text.
func parseSupportedThinkingLevelWire(errMsg string) map[ai.ModelThinkingLevel]string {
	levels, wire := parseSupportedThinkingLevelsAndWire(errMsg)
	if len(levels) == 0 {
		return nil
	}
	return wire
}

// parseSupportedThinkingLevels extracts supported canonical reasoning/thinking levels from provider
// 400 error text (e.g. Radiance's unsupported_value error listing 'low', 'high', 'xhigh' or
// 'none', 'minimal', 'low', 'high', 'max').
func parseSupportedThinkingLevels(errMsg string) []ai.ModelThinkingLevel {
	levels, _ := parseSupportedThinkingLevelsAndWire(errMsg)
	return levels
}

func parseSupportedThinkingLevelsAndWire(errMsg string) ([]ai.ModelThinkingLevel, map[ai.ModelThinkingLevel]string) {
	if errMsg == "" || !unsupportedValueRe.MatchString(errMsg) {
		return nil, nil
	}
	m := supportedLevelsListRe.FindStringSubmatch(errMsg)
	if len(m) < 2 {
		return nil, nil
	}
	tokens := thinkingTokenRe.FindAllString(m[1], -1)
	if len(tokens) == 0 {
		return nil, nil
	}
	wire := make(map[ai.ModelThinkingLevel]string, len(tokens))
	out := make([]ai.ModelThinkingLevel, 0, len(tokens))
	for _, tok := range tokens {
		lvl, exact, ok := canonicalThinkingToken(tok)
		if !ok {
			continue
		}
		if _, seen := wire[lvl]; !seen {
			wire[lvl] = exact
			out = append(out, lvl)
		}
	}
	if len(out) == 0 {
		return nil, nil
	}
	return out, wire
}

// learnedWireFor returns a copy of the learned wire map for model, or nil if none has been learned.
func (c *cutOffResponses) learnedWireFor(model *ai.Model) map[ai.ModelThinkingLevel]string {
	if model == nil {
		return nil
	}
	key := modelLearnedKey(model)
	c.mu.RLock()
	wire := c.learned[key]
	if len(wire) == 0 {
		c.mu.RUnlock()
		return nil
	}
	cp := maps.Clone(wire)
	c.mu.RUnlock()
	return cp
}

// willLearnUnsupportedThinking reports without mutating state whether message is a recoverable
// unsupported-thinking StopReasonError within the retry cap.
func (c *cutOffResponses) willLearnUnsupportedThinking(message *agent.AssistantMessage) bool {
	if message == nil || message.StopReason != ai.StopReasonError || c.unsupportedInARow.Load() >= 2 {
		return false
	}
	return len(parseSupportedThinkingLevelWire(message.ErrorMessage)) > 0
}

// learnUnsupportedThinking records the server-advertised wire thinking levels for model without
// mutating model or its ThinkingLevelMap. Returns true when levels were learned and recovery should retry.
func (c *cutOffResponses) learnUnsupportedThinking(message *agent.AssistantMessage, model *ai.Model) bool {
	if message == nil || message.StopReason != ai.StopReasonError || c.unsupportedInARow.Load() >= 2 {
		return false
	}
	wire := parseSupportedThinkingLevelWire(message.ErrorMessage)
	if len(wire) == 0 {
		return false
	}
	c.unsupportedInARow.Add(1)
	if model != nil {
		key := modelLearnedKey(model)
		c.mu.Lock()
		if c.learned == nil {
			c.learned = make(map[learnedThinkingKey]map[ai.ModelThinkingLevel]string)
		}
		c.learned[key] = wire
		c.mu.Unlock()
	}
	return true
}

// applyLearnedThinking returns a shallow clone of model with ThinkingLevelMap populated from the
// learned exact wire strings for (providerID, modelID) (preserving "none" vs "off"), or model
// unchanged when nothing has been learned. Never mutates the original *ai.Model.
func (c *cutOffResponses) applyLearnedThinking(model *ai.Model) *ai.Model {
	if model == nil {
		return nil
	}
	wire := c.learnedWireFor(model)
	if len(wire) == 0 {
		return model
	}
	newMap := make(ai.ThinkingLevelMap, len(allThinkingLevels))
	for _, lvl := range allThinkingLevels {
		if tok, ok := wire[lvl]; ok {
			v := tok
			newMap[lvl] = &v
		} else {
			newMap[lvl] = nil
		}
	}
	cloned := *model
	cloned.ThinkingLevelMap = newMap
	switch b := cloned.Provider.(type) {
	case *nativeModelBackend:
		if b != nil {
			cp := *b
			cp.model = &cloned
			cloned.Provider = &cp
		}
	case *catalogModelBackend:
		if b != nil {
			cp := *b
			cp.model = &cloned
			cloned.Provider = &cp
		}
	}
	return &cloned
}

// thinkingLevelRank maps a canonical thinking level to its 0..6 rank in allThinkingLevels.
func thinkingLevelRank(level ai.ModelThinkingLevel) (uint8, bool) {
	switch level {
	case ai.ThinkingOff:
		return 0, true
	case ai.ThinkingMinimal:
		return 1, true
	case ai.ThinkingLow:
		return 2, true
	case ai.ThinkingMedium:
		return 3, true
	case ai.ThinkingHigh:
		return 4, true
	case ai.ThinkingXHigh:
		return 5, true
	case ai.ThinkingMax:
		return 6, true
	default:
		return 0, false
	}
}

// thinkingLevelsMask encodes canonical thinking levels into bits 0..6 (off..max).
func thinkingLevelsMask(levels []ai.ModelThinkingLevel) uint8 {
	var mask uint8
	for _, l := range levels {
		if r, ok := thinkingLevelRank(l); ok {
			mask |= 1 << r
		}
	}
	return mask
}

// hasStepDownThinkingLevel reports whether mask (bits 0..6 for off..max) includes
// at least one step-down thinking level (bits 1..6: minimal..max).
func hasStepDownThinkingLevel(mask uint8) bool {
	return (mask % 128) >= 2
}

// stepDownThinkingRank steps a 0-based thinking rank down by inARow consecutive
// cut-offs, saturating at 0 so it never underflows and terminates at rank 0.
func stepDownThinkingRank(at, inARow uint32) uint32 {
	if inARow >= at {
		return 0
	}
	return at - inARow
}

// nearestSupportedThinkingRank picks the rank (0..6 for off..max) from mask
// matching target when supported, otherwise the nearest lower supported rank,
// otherwise the nearest higher supported rank. Returns target when mask is 0
// and fallback when target > 6 or no bit in 0..6 is set.
func nearestSupportedThinkingRank(target, mask, fallback uint8) uint8 {
	if mask == 0 {
		return target
	}
	if target > 6 {
		return fallback
	}
	// Exact match or nearest lower supported level.
	if target >= 6 && (mask/64)%2 == 1 {
		return 6
	}
	if target >= 5 && (mask/32)%2 == 1 {
		return 5
	}
	if target >= 4 && (mask/16)%2 == 1 {
		return 4
	}
	if target >= 3 && (mask/8)%2 == 1 {
		return 3
	}
	if target >= 2 && (mask/4)%2 == 1 {
		return 2
	}
	if target >= 1 && (mask/2)%2 == 1 {
		return 1
	}
	if mask%2 == 1 {
		return 0
	}
	// Nearest higher supported level.
	if target < 1 && (mask/2)%2 == 1 {
		return 1
	}
	if target < 2 && (mask/4)%2 == 1 {
		return 2
	}
	if target < 3 && (mask/8)%2 == 1 {
		return 3
	}
	if target < 4 && (mask/16)%2 == 1 {
		return 4
	}
	if target < 5 && (mask/32)%2 == 1 {
		return 5
	}
	if target < 6 && (mask/64)%2 == 1 {
		return 6
	}
	return fallback
}

func (c *cutOffResponses) allowedStepDownLevels(model *ai.Model) []ai.ModelThinkingLevel {
	if model != nil {
		if wire := c.learnedWireFor(model); len(wire) > 0 {
			var mask uint8
			for _, l := range cutOffThinkingLevels {
				if _, ok := wire[l]; ok {
					if r, valid := thinkingLevelRank(l); valid {
						mask |= 1 << r
					}
				}
			}
			if hasStepDownThinkingLevel(mask) {
				filtered := make([]ai.ModelThinkingLevel, 0, len(wire))
				for _, l := range cutOffThinkingLevels {
					if _, ok := wire[l]; ok {
						filtered = append(filtered, l)
					}
				}
				return filtered
			}
		}
		if supported := ai.GetSupportedThinkingLevels(model); len(supported) > 0 {
			if hasStepDownThinkingLevel(thinkingLevelsMask(supported)) {
				filtered := make([]ai.ModelThinkingLevel, 0, len(supported))
				for _, l := range cutOffThinkingLevels {
					if slices.Contains(supported, l) {
						filtered = append(filtered, l)
					}
				}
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
	if wire := c.learnedWireFor(model); len(wire) > 0 {
		// Resolve directly against learned levels so upward ai.ClampThinkingLevel cannot bypass
		// nearestSupportedThinking's step-down preference.
		if _, ok := wire[effective]; !ok {
			supported := make([]ai.ModelThinkingLevel, 0, len(wire))
			for _, l := range allThinkingLevels {
				if _, ok := wire[l]; ok {
					supported = append(supported, l)
				}
			}
			effective = nearestSupportedThinking(effective, supported)
		}
	} else if model != nil {
		effective = ai.ClampThinkingLevel(model, level)
	}
	at := slices.Index(levels, effective)
	inARow := int(c.inARow.Load())
	if inARow <= 0 || at <= 0 {
		return effective
	}
	return levels[int(stepDownThinkingRank(uint32(at), uint32(inARow)))]
}

func nearestSupportedThinking(target ai.ModelThinkingLevel, supported []ai.ModelThinkingLevel) ai.ModelThinkingLevel {
	if len(supported) == 0 {
		return target
	}
	targetRank, ok := thinkingLevelRank(target)
	if !ok {
		return supported[0]
	}
	mask := thinkingLevelsMask(supported)
	if mask == 0 {
		return supported[0]
	}
	return allThinkingLevels[nearestSupportedThinkingRank(targetRank, mask, 0)]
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
	contextWindow := 0
	if model != nil {
		contextWindow = model.Capabilities.ContextWindow
	}
	switch message.StopReason {
	case ai.StopReasonLength:
		return c.answerCutOff(message, maxTokens, contextWindow)
	case ai.StopReasonStop:
		if message.ErrorMessage == "" && thinkingOnly(message) {
			return c.answerSilentStop()
		}
		if isEmptyStopResponse(message) {
			return nil
		}
	case ai.StopReasonError, ai.StopReasonAborted:
		// Unsupported-thinking recovery runs in session_recovery.go (handlePostAgentRun + omitRecoveryAttempt).
		// Do not reset inARow, silentInARow, or unsupportedInARow on errors or aborts so alternating failures still terminate.
		return nil
	}
	// The response did something: the counts start over. Both reset only here, so alternating cut-offs and silent stops still end.
	c.inARow.Store(0)
	c.silentInARow.Store(0)
	c.unsupportedInARow.Store(0)
	return nil
}

// answerCutOff handles a response stopped at the output limit.
func (c *cutOffResponses) answerCutOff(message *agent.AssistantMessage, maxTokens, contextWindow int) *agent.AgentMessage {
	// Only a response that did nothing but think: one cut off in its answer text (or with no thinking content at all) ends as before (Pi's behaviour).
	if !thinkingOnly(message) {
		return nil
	}
	// Cut off below the output limit or on context overflow: compact-and-retry handles it.
	if (maxTokens > 0 && icodingagent.IsRecoverableLength(message, maxTokens)) || icodingagent.IsContextOverflow(message, contextWindow) {
		return nil
	}
	if c.inARow.Load() >= maxCutOffNotices {
		return nil
	}
	c.inARow.Add(1)
	return noticeMessage(CutOffMessageType, cutOffNotice)
}

// isEmptyStopResponse reports whether a StopReasonStop message contains no non-whitespace text and no tool calls.
func isEmptyStopResponse(message *agent.AssistantMessage) bool {
	for _, block := range message.Content {
		switch block := block.(type) {
		case ai.ToolCall:
			return false
		case ai.TextContent:
			if strings.TrimSpace(block.Text) != "" {
				return false
			}
		}
	}
	return true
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

// canRecoverUnsupportedThinking reports without mutating state whether message is a recoverable
// unsupported-thinking StopReasonError.
func (s *Session) canRecoverUnsupportedThinking(message *agent.AssistantMessage) bool {
	return s.cutOffResponses.willLearnUnsupportedThinking(message)
}

// learnedThinkingStreamFn applies learned per-(providerID, modelID) thinking-level wire tokens to a
// shallow-cloned *ai.Model at request time so shared *ai.Model instances are never mutated.
func learnedThinkingStreamFn(next agent.StreamFn, session func() *Session) agent.StreamFn {
	return func(ctx context.Context, model *ai.Model, transcript ai.TranscriptContext, options ai.StreamOptions) (*ai.AssistantMessageEventStream, error) {
		if s := session(); s != nil && model != nil {
			model = s.cutOffResponses.applyLearnedThinking(model)
		}
		return next(ctx, model, transcript, options)
	}
}

// requestThinkingLevel is the session's thinking level, one level less for each response in a row cut off at the output limit
// (agent-session.ts _requestThinkingLevel).
func (s *Session) requestThinkingLevel() ai.ModelThinkingLevel {
	return s.cutOffResponses.thinkingLevelForModel(s.agent.ThinkingLevel(), s.agent.Model())
}
