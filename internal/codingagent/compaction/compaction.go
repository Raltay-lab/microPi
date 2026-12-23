// Package compaction: core compaction logic.
//
// Mirrors upstream:
//
//	.upstream/current/packages/coding-agent/src/core/compaction/compaction.ts
//
// All functions are pure except Compact (one LLM call via SimpleCompleter).
package compaction

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/MichaelKinsy/PiG/agent"
	"github.com/MichaelKinsy/PiG/ai"
	"github.com/MichaelKinsy/PiG/internal/codingagent"
	"github.com/MichaelKinsy/PiG/internal/compactiontypes"
	"github.com/MichaelKinsy/PiG/internal/jsstring"
	"github.com/MichaelKinsy/PiG/internal/usagetotals"
)

// ─── Types ────────────────────────────────────────────────────────────────────

// CompactionDetails is stored in a CompactionEntry.Details for file tracking
// across compactions.
// Mirrors upstream CompactionDetails (compaction.ts:36).
type CompactionDetails struct {
	ReadFiles     []string `json:"readFiles"`
	ModifiedFiles []string `json:"modifiedFiles"`
}

// CompactionSettings controls when and how compaction runs. upstream: compaction.ts:115
type CompactionSettings = compactiontypes.CompactionSettings

// DefaultCompactionSettings mirrors upstream DEFAULT_COMPACTION_SETTINGS.
var DefaultCompactionSettings = CompactionSettings{
	Enabled:          true,
	ReserveTokens:    16384,
	KeepRecentTokens: 20000,
	MaxContextTokens: 128000,
	// µPi (a4146262): the summary cap grows with the summarizer's window (compaction.ts DEFAULT_COMPACTION_SETTINGS).
	ScaleSummaryWithContextWindow: true,
}

// CutPointResult from FindCutPoint.
// Mirrors upstream CutPointResult (compaction.ts:383).
type CutPointResult struct {
	// FirstKeptEntryIndex is the index in entries[] of the first entry to keep.
	FirstKeptEntryIndex int
	// TurnStartIndex is the index of the user/bash message starting the split
	// turn, or -1 if not splitting.
	TurnStartIndex int
	// IsSplitTurn is true when the cut lands in the middle of a turn.
	IsSplitTurn bool
}

// CompactionPreparation is the output of PrepareCompaction. upstream: compaction.ts:772
type CompactionPreparation = compactiontypes.CompactionPreparation

// CompactionResult is the output of Compact.
// Mirrors upstream CompactionResult (compaction.ts:100).
type CompactionResult struct {
	Summary          string
	FirstKeptEntryID string
	TokensBefore     int
	Details          CompactionDetails
	// Usage is the combined usage of the summarization LLM call(s), if the
	// completer reported it. Mirrors upstream CompactionResult.usage.
	Usage *ai.Usage
}

// combineUsage sums two usage snapshots for the split-turn case (history +
// turn-prefix summaries run as two calls). Mirrors upstream combineUsage.
func combineUsage(a, b *ai.Usage) *ai.Usage {
	if a == nil {
		return b
	}
	if b == nil {
		return a
	}
	sum := usagetotals.CombineUsage(*a, *b)
	return &sum
}

// SimpleCompleter is a minimal interface for LLM calls used by Compact.
// Allows test injection without live LLM calls. options are the request
// options completeSummarization built (upstream SimpleStreamOptions).
type SimpleCompleter interface {
	CompleteSimple(ctx context.Context, model *ai.Model, systemPrompt string, messages []agent.AgentMessage, options ai.StreamOptions) (string, *ai.Usage, error)
}

// StreamFn is an optional summarization path used instead of CompleteSimple.
// Mirrors upstream's streamFn forwarding for compaction requests.
type StreamFn func(ctx context.Context, model *ai.Model, systemPrompt string, messages []agent.AgentMessage, options ai.StreamOptions) (string, *ai.Usage, error)

// ─── Summarization Prompts ────────────────────────────────────────────────────

// SUMMARIZATION_PROMPT is the prompt for initial context summarization.
// Based on upstream compaction.ts:454, hardened with exact-command/verification and grounding rules.
const SUMMARIZATION_PROMPT = `The messages above are a conversation to summarize. Create a structured context checkpoint summary that another LLM will use to continue the work.

Use this EXACT format:

## Goal
[What is the user trying to accomplish? Can be multiple items if the session covers different tasks.]

## Constraints & Preferences
- [Any constraints, preferences, or requirements mentioned by user]
- [Or "(none)" if none were mentioned]

## Progress
### Done
- [x] [Completed tasks/changes]

### In Progress
- [ ] [Current work]

### Blocked
- [Issues preventing progress, if any, or "(none)"]

## Key Decisions
- **[Decision]**: [Brief rationale]

## Next Steps
1. [Ordered list of what should happen next]

## Critical Context
- [Any data, examples, or references needed to continue]
- [Or "(none)" if not applicable]

Keep each section concise. Preserve exact file paths, function names, commands, flags, exit codes, error messages, and explicit verification status (verified / failing / unverified). Only summarize facts explicitly shown above; do not infer outcomes or missing details.`

// UPDATE_SUMMARIZATION_PROMPT is the prompt used when updating an existing summary.
// Based on upstream compaction.ts:487, hardened with checkpoint-strip, superseding, verification, and grounding rules.
const UPDATE_SUMMARIZATION_PROMPT = `The messages above are NEW conversation messages to incorporate into the existing summary provided in <previous-summary> tags.

Update the existing structured summary with new information. RULES:
- PRESERVE all existing information from the previous summary unless superseded by newer messages (newer messages override contradictory earlier facts)
- ADD new progress, decisions, and context from the new messages
- UPDATE the Progress section: move items from "In Progress" to "Done" when completed
- UPDATE "Next Steps" based on what was accomplished
- PRESERVE exact file paths, function names, commands, flags, exit codes, error messages, and explicit verification status (verified / failing / unverified)
- Do NOT copy synthetic XML checkpoint blocks (<active-background-jobs>, <subagents>, <restored-active-files>, <compaction-archive>) into your summary
- Only summarize facts explicitly shown above; do not infer outcomes or missing details
- If something is no longer relevant, you may remove it

Use this EXACT format:

## Goal
[Preserve existing goals, add new ones if the task expanded]

## Constraints & Preferences
- [Preserve existing, add new ones discovered]
- [Or "(none)" if none were mentioned]

## Progress
### Done
- [x] [Include previously done items AND newly completed items]

### In Progress
- [ ] [Current work - update based on progress]

### Blocked
- [Current blockers - remove if resolved, or "(none)"]

## Key Decisions
- **[Decision]**: [Brief rationale] (preserve all previous, add new)

## Next Steps
1. [Update based on current state]

## Critical Context
- [Preserve important context, add new if needed]
- [Or "(none)" if not applicable]

Keep each section concise. Preserve exact file paths, function names, commands, flags, exit codes, error messages, and explicit verification status (verified / failing / unverified).`

// turnPrefixSummarizationPrompt instructs the summary of a split user-message
// span's prefix. Based on upstream TURN_PREFIX_SUMMARIZATION_PROMPT with verification and grounding rules.
const turnPrefixSummarizationPrompt = `The messages above are earlier context from an ongoing conversation. Later messages are stored separately and do not need to be reconstructed.

Create a concise checkpoint of the user's request and the progress shown above. This checkpoint will be placed before the later messages so the conversation can continue with the necessary context.

## Original Request
[What did the user ask for?]

## Progress So Far
- [Key decisions and work completed in these messages]

## Context Needed to Continue
- [Information from these messages needed to understand the later work]

Preserve exact file paths, function names, commands, flags, exit codes, error messages, and explicit verification status (verified / failing / unverified). Only summarize facts explicitly shown above; do not infer outcomes, missing details, or later messages.`

// ─── Token Calculation ────────────────────────────────────────────────────────

// GetLastAssistantUsage returns the usage of the last assistant message with
// valid usage in entries (compaction.ts getLastAssistantUsage).
func GetLastAssistantUsage(entries []codingagent.SessionEntry) *ai.Usage {
	for _, entry := range slices.Backward(entries) {
		if entry.Base().Type != "message" {
			continue
		}
		message, ok := codingagent.AsMessage(entry)
		if !ok {
			continue
		}
		if usage := getAssistantUsage(message.Message); usage != nil {
			return usage
		}
	}
	return nil
}

// shouldAutoCompact reports whether contextTokens exceeds contextWindow - reserveTokens
// without integer overflow or underflow. Equivalent to contextTokens + reserveTokens > contextWindow
// over unbounded natural numbers (preserving zero/small-window trigger behavior).
func shouldAutoCompact(contextTokens, contextWindow, reserveTokens uint64) bool {
	if reserveTokens > contextWindow {
		return true
	}
	return contextTokens > contextWindow-reserveTokens
}

// percentCapU64 returns floor(value * percent / 100) for percent in 1..100
// using overflow-free quotient/remainder arithmetic, or 0 otherwise.
func percentCapU64(value, percent uint64) uint64 {
	if percent == 0 || percent > 100 || value == 0 {
		return 0
	}
	q := value / 100
	r := value % 100
	return q*percent + (r*percent)/100
}

// clampCompactionThreshold applies optional positive percentage and absolute
// token caps (0 = disabled) so the compaction threshold can only decrease.
func clampCompactionThreshold(threshold, pctCap, maxContextTokens uint64) uint64 {
	if pctCap > 0 && pctCap < threshold {
		if maxContextTokens > 0 && maxContextTokens < pctCap {
			return maxContextTokens
		}
		return pctCap
	}
	if maxContextTokens > 0 && maxContextTokens < threshold {
		return maxContextTokens
	}
	return threshold
}

// compactionThresholdBaseU64 returns max(0, contextWindow - reserveTokens)
// without integer underflow.
func compactionThresholdBaseU64(contextWindow, reserveTokens uint64) uint64 {
	if reserveTokens >= contextWindow {
		return 0
	}
	return contextWindow - reserveTokens
}

// compactionThresholdU64 returns the non-negative compaction threshold:
// max(0, contextWindow - reserveTokens) capped by positive percentage (1..100)
// and absolute maxContextTokens limits, using overflow-free arithmetic.
func compactionThresholdU64(contextWindow, reserveTokens, maxContextTokens, maxContextPercent uint64) uint64 {
	base := compactionThresholdBaseU64(contextWindow, reserveTokens)
	pctCap := percentCapU64(contextWindow, maxContextPercent)
	return clampCompactionThreshold(base, pctCap, maxContextTokens)
}

// clampSummaryMaxTokens bounds budget by maxOutputTokens when maxOutputTokens > 0.
func clampSummaryMaxTokens(budget, maxOutputTokens uint64) uint64 {
	if maxOutputTokens > 0 && budget > maxOutputTokens {
		return maxOutputTokens
	}
	return budget
}

// explicitSummaryBudget returns summaryMaxTokens, or ceil(summaryMaxTokens/2)
// for a split turn's prefix, using overflow-free arithmetic.
func explicitSummaryBudget(summaryMaxTokens uint64, turnPrefix bool) uint64 {
	if turnPrefix {
		return summaryMaxTokens/2 + summaryMaxTokens%2
	}
	return summaryMaxTokens
}

// GetCompactionThreshold is the context size above which compaction triggers: contextWindow - reserveTokens, or maxContextTokens
// when that is lower (compaction.ts getCompactionThreshold). µPi (710e4993): maxContextTokens caps the threshold, not the window, so
// an overflow is still the window's.
func GetCompactionThreshold(contextWindow int, s CompactionSettings) int {
	if contextWindow >= 0 && s.ReserveTokens >= 0 && s.MaxContextTokens >= 0 && s.MaxContextPercent >= 0 && contextWindow >= s.ReserveTokens {
		return int(compactionThresholdU64(uint64(contextWindow), uint64(s.ReserveTokens), uint64(s.MaxContextTokens), uint64(s.MaxContextPercent)))
	}
	threshold := contextWindow - s.ReserveTokens
	// µPi: optional percentage cap (1..100) of the active model's context window.
	if s.MaxContextPercent > 0 && s.MaxContextPercent <= 100 && contextWindow > 0 {
		if pctCap := (contextWindow * s.MaxContextPercent) / 100; pctCap > 0 {
			threshold = min(threshold, pctCap)
		}
	}
	if s.MaxContextTokens > 0 {
		threshold = min(threshold, s.MaxContextTokens)
	}
	return threshold
}

// ShouldCompact reports whether compaction should trigger.
// Mirrors upstream shouldCompact (compaction.ts).
func ShouldCompact(contextTokens, contextWindow int, s CompactionSettings) bool {
	if !s.Enabled {
		return false
	}
	if contextTokens >= 0 && contextWindow >= 0 && s.ReserveTokens >= 0 && s.MaxContextTokens >= 0 && s.MaxContextPercent >= 0 {
		if s.ReserveTokens > contextWindow || (s.MaxContextTokens == 0 && (s.MaxContextPercent == 0 || s.MaxContextPercent > 100)) {
			return shouldAutoCompact(uint64(contextTokens), uint64(contextWindow), uint64(s.ReserveTokens))
		}
		return uint64(contextTokens) > compactionThresholdU64(uint64(contextWindow), uint64(s.ReserveTokens), uint64(s.MaxContextTokens), uint64(s.MaxContextPercent))
	}
	return contextTokens > GetCompactionThreshold(contextWindow, s)
}

// ─── Cut Point Detection ──────────────────────────────────────────────────────

// isCutPointMessage reports whether a context message may start the kept
// suffix (compaction.ts isCutPointMessage). Tool results never can: they must
// follow their tool call.
func isCutPointMessage(message agent.AgentMessage) bool {
	switch message.Role() {
	case agent.RoleUser, agent.RoleAssistant, agent.RoleBashExecution, agent.RoleCustom,
		agent.RoleBranchSummary, agent.RoleCompactionSummary:
		return true
	}
	return false
}

// isTurnStartMessage reports whether a context message starts a user-message
// span (compaction.ts isTurnStartMessage).
func isTurnStartMessage(message agent.AgentMessage) bool {
	switch message.Role() {
	case agent.RoleUser, agent.RoleBashExecution, agent.RoleCustom,
		agent.RoleBranchSummary, agent.RoleCompactionSummary:
		return true
	}
	return false
}

func isTurnStartEntry(entry codingagent.SessionEntry) bool {
	if entry.Base().Type == "compaction" {
		return false
	}
	return slices.ContainsFunc(codingagent.SessionEntryToContextMessages(entry), isTurnStartMessage)
}

// findValidCutPoints returns the indices of context-visible user-like or
// assistant entries (compaction.ts findValidCutPoints).
func findValidCutPoints(entries []codingagent.SessionEntry, startIdx, endIdx int) []int {
	var points []int
	for i := startIdx; i < endIdx; i++ {
		if entries[i].Base().Type == "compaction" {
			continue
		}
		if slices.ContainsFunc(codingagent.SessionEntryToContextMessages(entries[i]), isCutPointMessage) {
			points = append(points, i)
		}
	}
	return points
}

// FindTurnStartIndex returns the index of the context-visible user-role entry
// that starts the span containing entryIndex, or -1 when none exists at or
// after startIndex (compaction.ts findTurnStartIndex).
func FindTurnStartIndex(entries []codingagent.SessionEntry, entryIndex, startIndex int) int {
	for i := entryIndex; i >= startIndex; i-- {
		if isTurnStartEntry(entries[i]) {
			return i
		}
	}
	return -1
}

func estimateMessagesTokens(messages []agent.AgentMessage) int {
	tokens := 0
	for _, message := range messages {
		tokens += EstimateTokens(message)
	}
	return tokens
}

// FindCutPoint finds the raw-entry cut point that keeps approximately
// keepRecentTokens of recent context between startIndex and endIndex
// (exclusive) (compaction.ts findCutPoint).
func FindCutPoint(entries []codingagent.SessionEntry, startIndex, endIndex, keepRecentTokens int) CutPointResult {
	cutPoints := findValidCutPoints(entries, startIndex, endIndex)
	if len(cutPoints) == 0 {
		return CutPointResult{FirstKeptEntryIndex: startIndex, TurnStartIndex: -1}
	}
	accumulated := 0
	cutIdx := cutPoints[0]
	for i := endIndex - 1; i >= startIndex; i-- {
		tokens := estimateMessagesTokens(codingagent.SessionEntryToContextMessages(entries[i]))
		if tokens == 0 {
			continue
		}
		accumulated += tokens
		if accumulated >= keepRecentTokens {
			cutIdx = closestCutPointAtOrAfter(cutPoints, i)
			break
		}
	}
	// Absorb adjacent metadata entries that do not affect context.
	for cutIdx > startIndex {
		previous := entries[cutIdx-1]
		if previous.Base().Type == "compaction" || len(codingagent.SessionEntryToContextMessages(previous)) > 0 {
			break
		}
		cutIdx--
	}
	startsTurn := isTurnStartEntry(entries[cutIdx])
	turnStartIdx := -1
	if !startsTurn {
		turnStartIdx = FindTurnStartIndex(entries, cutIdx, startIndex)
	}
	return CutPointResult{
		FirstKeptEntryIndex: cutIdx,
		TurnStartIndex:      turnStartIdx,
		IsSplitTurn:         !startsTurn && turnStartIdx != -1,
	}
}

// closestCutPointAtOrAfter prefers the closest cut point at or after index. If
// trailing tool results exceed the budget by themselves, the last cut point
// keeps their preceding assistant tool call.
func closestCutPointAtOrAfter(cutPoints []int, index int) int {
	for _, candidate := range cutPoints {
		if candidate >= index {
			return candidate
		}
	}
	return cutPoints[len(cutPoints)-1]
}

// ─── File Operation Extraction ────────────────────────────────────────────────

// extractFileOperations builds FileOperations from messages and the previous
// Pi-generated compaction's details (compaction.ts extractFileOperations).
func extractFileOperations(
	messages []agent.AgentMessage,
	entries []codingagent.SessionEntry,
	prevCompactionIndex int,
) FileOperations {
	ops := NewFileOps()

	if prevCompactionIndex >= 0 {
		var raw struct {
			FromHook bool               `json:"fromHook"`
			Details  *CompactionDetails `json:"details"`
		}
		if err := json.Unmarshal(entries[prevCompactionIndex].Raw(), &raw); err == nil && !raw.FromHook && raw.Details != nil {
			for _, f := range raw.Details.ReadFiles {
				ops.Read[f] = struct{}{}
			}
			for _, f := range raw.Details.ModifiedFiles {
				ops.Edited[f] = struct{}{}
			}
		}
	}

	for _, msg := range messages {
		ExtractFileOpsFromMessage(msg, &ops)
	}

	return ops
}

// ─── Compaction Preparation ───────────────────────────────────────────────────

// getMessagesFromProjectedEntryForCompaction returns an entry's projected
// messages without system messages, which are prompt state rather than
// conversation; the compaction entry carries their replay. The previous
// compaction contributes its summary through PreviousSummary instead.
func getMessagesFromProjectedEntryForCompaction(entry codingagent.ProjectedSessionEntry) []agent.AgentMessage {
	if entry.SourceEntry.Base().Type == "compaction" {
		return nil
	}
	out := make([]agent.AgentMessage, 0, len(entry.Messages))
	for _, message := range entry.Messages {
		if message.Role() != "system" {
			out = append(out, message)
		}
	}
	return out
}

// projectedMessages returns a non-nil slice: upstream's flatMap yields [],
// which the session_before_compact wire carries as an empty array.
func projectedMessages(entries []codingagent.ProjectedSessionEntry) []agent.AgentMessage {
	out := []agent.AgentMessage{}
	for _, entry := range entries {
		out = append(out, getMessagesFromProjectedEntryForCompaction(entry)...)
	}
	return out
}

// ownedMessages replaces each message with a copy the caller owns. The projection PrepareCompaction reads holds the session
// entries' own messages; the preparation it returns goes to extension hooks, the summarizer and the session file, none of
// which may reach an entry. A system message never gets here (getMessagesFromProjectedEntryForCompaction leaves them out), so
// the tool declarations the entries hold are read for the estimate and cloned for nobody.
func ownedMessages(messages []agent.AgentMessage) []agent.AgentMessage {
	for i, message := range messages {
		messages[i] = message.Clone()
	}
	return messages
}

// stripSyntheticCheckpoints removes previously appended synthetic XML checkpoint blocks
// (<compaction-archive>, <active-background-jobs>, <subagents>, <restored-active-files>)
// so follow-up summarization never copies stale snapshot metadata into new summaries.
func stripSyntheticCheckpoints(summary string) string {
	if summary == "" {
		return ""
	}
	summary = StripArchiveHint(summary)
	summary = StripActiveJobsCheckpoint(summary)
	summary = StripActiveFilesRestoration(summary)
	return strings.TrimRight(summary, "\n")
}

// PrepareCompaction selects what a compaction of pathEntries, a root-to-leaf
// branch, summarizes and keeps (compaction.ts prepareCompaction). It works on
// the canonical session projection, so context edits, omissions, and the
// previous compaction's retained range all apply. It returns nil when the
// branch ends in a compaction or nothing would be summarized.
func PrepareCompaction(
	pathEntries []codingagent.SessionEntry,
	s CompactionSettings,
) *CompactionPreparation {
	if len(pathEntries) > 0 && pathEntries[len(pathEntries)-1].Base().Type == "compaction" {
		return nil
	}

	projection := codingagent.ProjectSessionPath(pathEntries)
	entries := projection.Entries
	// The newest compaction is projected first. Older compaction entries can
	// occur in its retained range, but their projected contribution is empty.
	prevCompactionIndex := slices.IndexFunc(entries, func(entry codingagent.ProjectedSessionEntry) bool {
		return entry.SourceEntry.Base().Type == "compaction" && len(entry.Messages) > 0
	})

	var previousSummary string
	boundaryStart := 0
	if prevCompactionIndex >= 0 {
		var previous codingagent.CompactionEntry
		_ = json.Unmarshal(entries[prevCompactionIndex].SourceEntry.Raw(), &previous)
		previousSummary = stripSyntheticCheckpoints(previous.Summary)
		// The projection has already selected the previous compaction's kept range.
		boundaryStart = prevCompactionIndex + 1
	}
	contextEstimate := EstimateProjectedContextTokens(projection, pathEntries)
	cutPoint := findProjectedCutPoint(entries, boundaryStart, len(entries), s.KeepRecentTokens)
	if cutPoint.FirstKeptEntryIndex >= len(entries) {
		return nil
	}
	firstKeptEntryID := entries[cutPoint.FirstKeptEntryIndex].SourceEntry.Base().ID
	if firstKeptEntryID == "" {
		return nil
	}
	historyEnd := cutPoint.FirstKeptEntryIndex
	if cutPoint.IsSplitTurn {
		historyEnd = cutPoint.TurnStartIndex
	}

	toSummarize := ownedMessages(projectedMessages(entries[boundaryStart:historyEnd]))
	turnPrefix := []agent.AgentMessage{}
	if cutPoint.IsSplitTurn {
		turnPrefix = ownedMessages(projectedMessages(entries[cutPoint.TurnStartIndex:cutPoint.FirstKeptEntryIndex]))
	}
	if len(toSummarize) == 0 && len(turnPrefix) == 0 {
		return nil
	}

	sourceEntries := make([]codingagent.SessionEntry, len(entries))
	for i, entry := range entries {
		sourceEntries[i] = entry.SourceEntry
	}
	fileOps := extractFileOperations(toSummarize, sourceEntries, prevCompactionIndex)
	for _, message := range turnPrefix {
		ExtractFileOpsFromMessage(message, &fileOps)
	}

	prep := &CompactionPreparation{
		FirstKeptEntryID:    firstKeptEntryID,
		MessagesToSummarize: toSummarize,
		TurnPrefixMessages:  turnPrefix,
		IsSplitTurn:         cutPoint.IsSplitTurn,
		TokensBefore:        contextEstimate.Tokens,
		PreviousSummary:     previousSummary,
		FileOps:             fileOps,
		Settings:            s,
	}
	compactiontypes.SetTokenRatio(prep, providerTokenRatio(projection, contextEstimate))
	if codingagent.CompactionUserMessagesEnabled() {
		// µPi: the user's messages before the kept part go verbatim beside the summary (compaction.ts prepareCompaction).
		keptIndex := slices.IndexFunc(pathEntries, func(entry codingagent.SessionEntry) bool { return entry.Base().ID == firstKeptEntryID })
		if keptIndex < 0 {
			keptIndex = len(pathEntries)
		}
		kept, complete := codingagent.UserMessagesBefore(pathEntries, keptIndex)
		compactiontypes.SetKeptUserMessages(prep, kept, complete)
	}
	return prep
}

// KeptUserMessagesInstruction is what Pi's own summary request is told when the user's messages stay verbatim beside the summary
// (CompactionPreparation keptUserMessages): not to restate them, so its room goes to the progress; "" when none stay. µPi
// (compaction.ts keptUserMessagesInstruction).
func KeptUserMessagesInstruction(prep CompactionPreparation) string {
	kept, complete := compactiontypes.KeptUserMessagesOf(prep)
	if len(kept) == 0 {
		return ""
	}
	instruction := "The user's own messages from this history stay word for word next to your summary (up to " + compactedUserMessagesMaxCharsText + " characters; a longer one is cut there and its rest is yours to summarize). Do not quote, copy or restate them anywhere in the summary. Under Goal, write one line that names the task (such as an issue's number and title) and says it is in the user's messages; under Constraints & Preferences, list only what the conversation added to them (clarifications, decisions, constraints found during the work), or \"(none beyond the user's messages)\"."
	if complete {
		return instruction
	}
	// Not all fit: the summarizer has to know which stay, to summarize the others.
	starts := make([]string, len(kept))
	for i, text := range kept {
		line, _, _ := strings.Cut(text, "\n")
		quoted, _ := jsstring.MarshalJSON(jsstring.Slice(line, 0, 100))
		starts[i] = "- " + string(quoted)
	}
	return instruction + "\n\nNot all of them fit: only those that start as listed below stay (one cut short ends with \"" + strings.TrimSpace(codingagent.CompactedUserMessageCut) + "\"). Summarize the user's other messages, and the rest of a cut one, as usual:\n" + strings.Join(starts, "\n")
}

// compactedUserMessagesMaxCharsText is CompactedUserMessagesMaxChars.toLocaleString("en-US").
var compactedUserMessagesMaxCharsText = func() string {
	digits := fmt.Sprint(codingagent.CompactedUserMessagesMaxChars)
	var out []byte
	for i := range len(digits) {
		if i > 0 && (len(digits)-i)%3 == 0 {
			out = append(out, ',')
		}
		out = append(out, digits[i])
	}
	return string(out)
}()

// ─── LLM Summarization ────────────────────────────────────────────────────────

// convertToLlm converts context messages to provider messages for a
// summarization prompt (messages.ts convertToLlm). Custom, summary, and bash
// messages become user messages; `!!cmd` bash messages are dropped.
func convertToLlm(msgs []agent.AgentMessage) []ai.Message {
	out := make([]ai.Message, 0, len(msgs))
	for _, m := range msgs {
		switch {
		case m.System != nil:
			out = append(out, *m.System)
		case m.User != nil:
			out = append(out, m.User.LLMMessage())
		case m.Assistant != nil:
			usage := ai.Usage{}
			if m.Assistant.Usage != nil {
				usage = *m.Assistant.Usage
			}
			out = append(out, ai.AssistantMessage{
				Content: m.Assistant.Content, API: m.Assistant.API, Provider: m.Assistant.Provider,
				Model: m.Assistant.ModelID, ResponseModel: m.Assistant.ResponseModel,
				ResponseID: m.Assistant.ResponseID, Diagnostics: m.Assistant.Diagnostics,
				Usage: usage, StopReason: m.Assistant.StopReason, Deferred: m.Assistant.Deferred,
				ErrorMessage: m.Assistant.ErrorMessage, RawStopReason: m.Assistant.RawStopReason,
				Timestamp: m.Assistant.Timestamp,
			})
		case m.ToolResult != nil:
			out = append(out, ai.ToolResultMessage{
				ToolCallID: m.ToolResult.ToolCallID, ToolName: m.ToolResult.ToolName,
				Content: m.ToolResult.Content, Details: m.ToolResult.Details, DetailsNull: m.ToolResult.DetailsNull,
				Usage: m.ToolResult.Usage, IsError: m.ToolResult.IsError,
				Timestamp: m.ToolResult.Timestamp,
			})
		case m.Custom != nil:
			if message, ok := customMessageToLlm(m.Custom); ok {
				out = append(out, message)
			}
		}
	}
	return out
}

func customMessageToLlm(custom map[string]any) (ai.Message, bool) {
	timestamp := customTimestamp(custom["timestamp"])
	text := func(value string) ai.Message {
		return ai.UserMessage{Content: ai.UserContentBlocks{ai.TextContent{Text: value}}, Timestamp: timestamp}
	}
	switch role, _ := custom["role"].(string); role {
	case agent.RoleCustom:
		if content, ok := custom["content"].(string); ok {
			return text(content), true
		}
		raw, err := jsstring.MarshalKeepingSurrogates(map[string]any{"role": agent.RoleUser, "content": custom["content"]})
		if err != nil {
			return nil, false
		}
		var decoded agent.AgentMessage
		if jsstring.UnmarshalKeepingSurrogates(raw, &decoded) != nil || decoded.User == nil {
			return nil, false
		}
		if content, ok := decoded.User.Content.(ai.UserText); ok {
			return text(string(content)), true
		}
		user := decoded.User.LLMMessage()
		user.Timestamp = timestamp
		return user, true
	case agent.RoleBranchSummary:
		summary, _ := custom["summary"].(string)
		return text(agent.BranchSummaryContextText(summary)), true
	case agent.RoleCompactionSummary:
		summary, _ := custom["summary"].(string)
		return text(agent.CompactionSummaryText(summary, agent.CompactionSummaryUserRequests(custom))), true
	case agent.RoleBashExecution:
		if excluded, _ := custom["excludeFromContext"].(bool); excluded {
			return nil, false
		}
		return text(bashExecutionToText(custom)), true
	}
	return nil, false
}

func customTimestamp(value any) int64 {
	switch value := value.(type) {
	case int64:
		return value
	case int:
		return int64(value)
	case float64:
		return int64(value)
	}
	return 0
}

// bashExecutionToText renders a bash execution for model context
// (messages.ts bashExecutionToText).
func bashExecutionToText(custom map[string]any) string {
	command, _ := custom["command"].(string)
	output, _ := custom["output"].(string)
	var text strings.Builder
	text.WriteString("Ran `" + command + "`\n")
	if output != "" {
		text.WriteString("```\n" + output + "\n```")
	} else {
		text.WriteString("(no output)")
	}
	if cancelled, _ := custom["cancelled"].(bool); cancelled {
		text.WriteString("\n\n(command cancelled)")
	} else if exitCode, ok := custom["exitCode"].(float64); ok && exitCode != 0 {
		fmt.Fprintf(&text, "\n\nCommand exited with code %d", int(exitCode))
	}
	if truncated, _ := custom["truncated"].(bool); truncated {
		if path, _ := custom["fullOutputPath"].(string); path != "" {
			fmt.Fprintf(&text, "\n\n[Output truncated. Full output: %s]", path)
		}
	}
	return text.String()
}

// capMaxTokens bounds budget by the model's output limit, when it has one.
func capMaxTokens(budget int, model *ai.Model) int {
	if budget < 0 {
		budget = 0
	}
	if model != nil && model.Capabilities.MaxOutputTokens > 0 {
		return int(clampSummaryMaxTokens(uint64(budget), uint64(model.Capabilities.MaxOutputTokens)))
	}
	return budget
}

// minSummaryOutputTokens is the smallest summary output budget, so a zero or tiny reserveTokens still allows a summary.
const minSummaryOutputTokens = 4096

// GetSummaryMaxTokens is the output cap of a summary, capped by the model's output limit (compaction.ts getSummaryMaxTokens). An explicit
// SummaryMaxTokens is used as set (half of it, rounded up, for a split turn's prefix). Otherwise the cap is 80% of ReserveTokens (50% for
// the prefix), at least 4096, and with ScaleSummaryWithContextWindow at least 3.2% of the model's context window capped at
// MaxContextTokens (1.6% for the prefix).
//
// µPi (a4146262): Pi 6fcb4867 (#9512) sends no cap and lets a summary use the model's output limit; µPi keeps the cap, so a summary
// asked as the continuation of the session's request is bounded as the standalone one is, and a summary whose reasoning used the cap
// is asked again without reasoning (completeSummarization).
func GetSummaryMaxTokens(model *ai.Model, settings CompactionSettings, turnPrefix bool) int {
	var budget int
	if settings.SummaryMaxTokens > 0 {
		budget = int(explicitSummaryBudget(uint64(settings.SummaryMaxTokens), turnPrefix))
	} else {
		share := 0.8
		if turnPrefix {
			share = 0.5
		}
		budget = max(int(math.Floor(share*float64(settings.ReserveTokens))), minSummaryOutputTokens)
		if window := modelContextWindow(model); settings.ScaleSummaryWithContextWindow && window > 0 {
			perMille := 32
			if turnPrefix {
				perMille = 16
			}
			if settings.MaxContextPercent > 0 && settings.MaxContextPercent <= 100 {
				if pctCap := int(percentCapU64(uint64(window), uint64(settings.MaxContextPercent))); pctCap > 0 {
					window = min(window, pctCap)
				}
			}
			if settings.MaxContextTokens > 0 {
				window = min(window, settings.MaxContextTokens)
			}
			budget = max(budget, window*perMille/1000)
		}
	}
	if model != nil && model.Capabilities.MaxOutputTokens > 0 {
		return int(clampSummaryMaxTokens(uint64(budget), uint64(model.Capabilities.MaxOutputTokens)))
	}
	return budget
}

func modelContextWindow(model *ai.Model) int {
	if model == nil {
		return 0
	}
	return model.Capabilities.ContextWindow
}

// createSummarizationOptions builds the request options for one summary call: maxTokens (0 sets none), the auth, the routing session, and
// the thinking level, which applies only to reasoning-capable models. Mirrors upstream createSummarizationOptions (compaction.ts).
func createSummarizationOptions(model *ai.Model, maxTokens int, apiKey string, headers, env map[string]string, thinkingLevel ai.ModelThinkingLevel, sessionID string) ai.StreamOptions {
	options := ai.StreamOptions{MaxTokens: maxTokens, APIKey: apiKey, Headers: ai.ProviderHeadersFromStrings(headers), Env: env, SessionID: sessionID}
	if model != nil && model.Capabilities.MaxThinking != "" {
		options.IsReasoning = true
		options.Thinking = thinkingLevel.ReasoningOption()
	}
	return options
}

// completeSummarization is the shared choke point for every compaction,
// branch-summary, and bug-report summarization call. One-off summaries never
// write prompt cache; callers without a routing session ID get a fresh one,
// reused across retries. Mirrors upstream completeSummarization (compaction.ts).
func completeSummarization(
	ctx context.Context,
	model *ai.Model,
	completer SimpleCompleter,
	streamFn StreamFn,
	retry *ai.RetryPolicy,
	callbacks ai.RetryCallbacks,
	systemPrompt string,
	messages []agent.AgentMessage,
	options ai.StreamOptions,
) (string, *ai.Usage, error) {
	requestOptions := options
	if model != nil {
		requestOptions.ModelCost = model.CostRates()
	}
	// compaction.ts completeSummarization: cacheRetention "none" wins over the environment's PI_CACHE_RETENTION in every provider, so the caller's env is passed as given.
	requestOptions.Env = maps.Clone(options.Env)
	requestOptions.CacheRetention = ai.CacheRetentionNone
	if requestOptions.SessionID == "" {
		// upstream: packages/coding-agent/src/core/compaction/compaction.ts: sessionId: options.sessionId ?? uuidv7()
		id, err := ai.UUIDv7(nil)
		if err != nil {
			return "", nil, err
		}
		requestOptions.SessionID = id
	}
	// cutOffUsage is the usage of an answer cut off at its output cap, which the request without reasoning adds to its own.
	var cutOffUsage *ai.Usage
	produce := func(options ai.StreamOptions) func() (string, *ai.Usage, error) {
		return func() (string, *ai.Usage, error) {
			var text string
			var usage *ai.Usage
			var err error
			if streamFn != nil {
				if text, usage, err = streamFn(ctx, model, systemPrompt, messages, options); err != nil {
					if completer, ok := errors.AsType[*completerError](err); ok {
						err = completer.err
					} else {
						err = &summarizationCallError{err}
					}
				}
			} else {
				text, usage, err = completer.CompleteSimple(ctx, model, systemPrompt, messages, options)
			}
			cutOffUsage = nil
			if err != nil {
				if errors.Is(err, ErrSummaryTokenCap) {
					cutOffUsage = usage
				}
				return "", nil, err
			}
			return text, usage, nil
		}
	}
	text, usage, err := completeSimpleWithRetries(ctx, retry, callbacks, produce(requestOptions))
	// µPi (#9512): reasoning shares the summary's output cap on some providers and can use all of it. Summarize once more without
	// reasoning instead of failing the compaction (compaction.ts completeSummarization).
	if err == nil || !errors.Is(err, ErrSummaryTokenCap) || requestOptions.Thinking == "" {
		return text, usage, err
	}
	first := cutOffUsage
	withoutReasoning := requestOptions
	withoutReasoning.Thinking = ""
	if text, usage, err = completeSimpleWithRetries(ctx, retry, callbacks, produce(withoutReasoning)); err != nil {
		return "", nil, err
	}
	return text, combineUsage(first, usage), nil
}

// GenerateSummary generates or updates a conversation summary with the model's provider and returns its text (compaction.ts:645 generateSummary, which
// returns generateSummaryWithUsage's `text`). apiKey, headers and env are the request auth; a nil streamFn uses the provider's own stream, as upstream's
// completeSimple does. An empty sessionID gives each request a fresh routing session.
func GenerateSummary(
	ctx context.Context,
	messages []agent.AgentMessage,
	model *ai.Model,
	reserveTokens int,
	apiKey string,
	headers map[string]string,
	customInstructions string,
	previousSummary string,
	thinkingLevel ai.ModelThinkingLevel,
	streamFn StreamFn,
	env map[string]string,
	retry *ai.RetryPolicy,
	callbacks ai.RetryCallbacks,
	sessionID string,
) (string, error) {
	text, _, err := GenerateSummaryWithUsage(ctx, messages, model, reserveTokens, apiKey, headers, customInstructions, previousSummary, thinkingLevel, streamFn, env, retry, callbacks, sessionID)
	return text, err
}

// GenerateSummaryWithUsage generates or updates a conversation summary with the model's provider and returns the provider usage (compaction.ts:696
// generateSummaryWithUsage). Its parameters are those of [GenerateSummary].
func GenerateSummaryWithUsage(
	ctx context.Context,
	messages []agent.AgentMessage,
	model *ai.Model,
	reserveTokens int,
	apiKey string,
	headers map[string]string,
	customInstructions string,
	previousSummary string,
	thinkingLevel ai.ModelThinkingLevel,
	streamFn StreamFn,
	env map[string]string,
	retry *ai.RetryPolicy,
	callbacks ai.RetryCallbacks,
	sessionID string,
) (string, *ai.Usage, error) {
	return GenerateSummaryWithUsageUsing(ctx, messages, model, reserveTokens, apiKey, headers, customInstructions, previousSummary, thinkingLevel, ProviderCompleter{}, streamFn, env, retry, callbacks, sessionID)
}

// GenerateSummaryWithUsageUsing is [GenerateSummaryWithUsage] with the completer that stands in for pi-ai's completeSimple when streamFn is nil.
// (compaction.ts:696 generateSummaryWithUsage)
// apiKey, headers and env are the request auth (agent-session.ts _getSummarizationRequestAuth). completer stands in for pi-ai's completeSimple when streamFn is nil.
func GenerateSummaryWithUsageUsing(
	ctx context.Context,
	messages []agent.AgentMessage,
	model *ai.Model,
	reserveTokens int,
	apiKey string,
	headers map[string]string,
	customInstructions string,
	previousSummary string,
	thinkingLevel ai.ModelThinkingLevel,
	completer SimpleCompleter,
	streamFn StreamFn,
	env map[string]string,
	retry *ai.RetryPolicy,
	callbacks ai.RetryCallbacks,
	sessionID string,
) (string, *ai.Usage, error) {
	return generateSummaryChunked(ctx, messages, model, reserveTokens, apiKey, headers, customInstructions, previousSummary, thinkingLevel, completer, streamFn, env, retry, callbacks, sessionID, tokenRatioFromContext(ctx))
}

type tokenRatioKey struct{}

// withTokenRatio carries the session's measured token ratio (D167) to [GenerateSummaryWithUsageUsing], whose signature is Pi's generateSummary and
// has no room for it; Compact calls that function, as Pi's compact does.
func withTokenRatio(ctx context.Context, ratio float64) context.Context {
	return context.WithValue(ctx, tokenRatioKey{}, ratio)
}

func tokenRatioFromContext(ctx context.Context) float64 {
	ratio, _ := ctx.Value(tokenRatioKey{}).(float64)
	return ratio
}

type summaryMaxTokensKey struct{}

// withSummaryMaxTokens carries the output cap of a history summary from the compaction's settings (compaction.ts compact passes
// getSummaryMaxTokens(model, settings) to generateHistorySummary) to [GenerateSummaryWithUsageUsing], whose signature is Pi's
// generateSummary and has only reserveTokens.
func withSummaryMaxTokens(ctx context.Context, maxTokens int) context.Context {
	return context.WithValue(ctx, summaryMaxTokensKey{}, maxTokens)
}

// summaryMaxTokensFromContext is the cap withSummaryMaxTokens carries, else the one reserveTokens alone gives (compaction.ts
// generateSummaryWithUsage: getSummaryMaxTokens(model, { reserveTokens })).
func summaryMaxTokensFromContext(ctx context.Context, model *ai.Model, reserveTokens int) int {
	if maxTokens, ok := ctx.Value(summaryMaxTokensKey{}).(int); ok {
		return maxTokens
	}
	return GetSummaryMaxTokens(model, CompactionSettings{ReserveTokens: reserveTokens}, false)
}

// generateSummaryChunked is [GenerateSummaryWithUsageUsing] with the measured ratio of real to estimated tokens of the session (0: none measured).
// A session without a measured ratio has nothing to calibrate the estimate against: it is summarized as the first form of D167 did
// ([generateSummaryByShare]). With a ratio, a history that one request holds, that is the estimate of its conversation times the ratio and a margin,
// of the summary it carries, of the instructions and the output it asks for together within the model's window, is that one request,
// byte-identical to Pi's; otherwise it is the most messages that fit a request, chunk by chunk.
func generateSummaryChunked(
	ctx context.Context,
	messages []agent.AgentMessage,
	model *ai.Model,
	reserveTokens int,
	apiKey string,
	headers map[string]string,
	customInstructions string,
	previousSummary string,
	thinkingLevel ai.ModelThinkingLevel,
	completer SimpleCompleter,
	streamFn StreamFn,
	env map[string]string,
	retry *ai.RetryPolicy,
	callbacks ai.RetryCallbacks,
	sessionID string,
	tokenRatio float64,
) (string, *ai.Usage, error) {
	plan, ok := newSummaryPlan(model, reserveTokens, customInstructions, tokenRatio)
	if !ok || len(messages) < 2 {
		return generateSummaryByShare(ctx, messages, model, reserveTokens, apiKey, headers, customInstructions, previousSummary, thinkingLevel, completer, streamFn, env, retry, callbacks, sessionID)
	}
	// pig divergence (D167): pi sends the whole history in one request, so a history longer than the model's context window fails with the provider's overflow error and the session can never be compacted. PiG summarizes it chunk by chunk, each chunk updating the summary of the one before (the UPDATE_SUMMARIZATION_PROMPT path pi uses for a previous compaction), each chunk the most messages that fit a request that carries the summary so far.
	sizes := plan.sizes(messages)
	summary := previousSummary
	var usage *ai.Usage
	for start := 0; start < len(messages); {
		end := start + leading(sizes[start:], plan.room(summary))
		next, chunkUsage, err := generateSummaryChunk(ctx, messages[start:end], model, reserveTokens, apiKey, headers, customInstructions, summary, thinkingLevel, completer, streamFn, env, retry, callbacks, sessionID)
		if err != nil {
			if !isContextOverflow(err) {
				return "", nil, err
			}
			// The estimate the ratio calibrates was too low for this request and the provider refused it: the rest of the history is planned again
			// by the share of the first form (generateSummaryAdaptive halves a chunk it still refuses), so the worst case is that form's requests
			// and this one refused request.
			rest, restUsage, err := generateSummaryByShare(ctx, messages[start:], model, reserveTokens, apiKey, headers, customInstructions, summary, thinkingLevel, completer, streamFn, env, retry, callbacks, sessionID)
			if err != nil {
				return "", nil, err
			}
			return rest, combineUsage(usage, restUsage), nil
		}
		summary, usage = next, combineUsage(usage, chunkUsage)
		start = end
	}
	return summary, usage, nil
}

// isContextOverflow reports whether a summary request failed with the provider's context-overflow answer.
func isContextOverflow(err error) bool {
	return ai.IsContextOverflow(ai.AssistantMessage{StopReason: ai.StopReasonError, ErrorMessage: err.Error()}, 0)
}

// generateSummaryByShare is the first form of D167: the history is split by splitByShare and each chunk is summarized by generateSummaryAdaptive.
func generateSummaryByShare(
	ctx context.Context,
	messages []agent.AgentMessage,
	model *ai.Model,
	reserveTokens int,
	apiKey string,
	headers map[string]string,
	customInstructions string,
	previousSummary string,
	thinkingLevel ai.ModelThinkingLevel,
	completer SimpleCompleter,
	streamFn StreamFn,
	env map[string]string,
	retry *ai.RetryPolicy,
	callbacks ai.RetryCallbacks,
	sessionID string,
) (string, *ai.Usage, error) {
	chunks := splitByShare(messages, model, reserveTokens, previousSummary, customInstructions)
	if len(chunks) <= 1 {
		return generateSummaryAdaptive(ctx, messages, model, reserveTokens, apiKey, headers, customInstructions, previousSummary, thinkingLevel, completer, streamFn, env, retry, callbacks, sessionID)
	}
	// pig divergence (D167): pi sends the whole history in one request, so a history longer than the model's context window fails with the provider's overflow error and the session can never be compacted. PiG summarizes it window-sized chunk by chunk, each chunk updating the summary of the one before (the UPDATE_SUMMARIZATION_PROMPT path pi uses for a previous compaction).
	summary := previousSummary
	var usage *ai.Usage
	for _, chunk := range chunks {
		var chunkUsage *ai.Usage
		var err error
		summary, chunkUsage, err = generateSummaryAdaptive(ctx, chunk, model, reserveTokens, apiKey, headers, customInstructions, summary, thinkingLevel, completer, streamFn, env, retry, callbacks, sessionID)
		if err != nil {
			return "", nil, err
		}
		usage = combineUsage(usage, chunkUsage)
	}
	return summary, usage, nil
}

// generateSummaryAdaptive summarizes messages in one request and, when the provider answers with a context overflow, in two halves, the second updating the summary of the first, until a single message is left.
func generateSummaryAdaptive(
	ctx context.Context,
	messages []agent.AgentMessage,
	model *ai.Model,
	reserveTokens int,
	apiKey string,
	headers map[string]string,
	customInstructions string,
	previousSummary string,
	thinkingLevel ai.ModelThinkingLevel,
	completer SimpleCompleter,
	streamFn StreamFn,
	env map[string]string,
	retry *ai.RetryPolicy,
	callbacks ai.RetryCallbacks,
	sessionID string,
) (string, *ai.Usage, error) {
	summary, usage, err := generateSummaryChunk(ctx, messages, model, reserveTokens, apiKey, headers, customInstructions, previousSummary, thinkingLevel, completer, streamFn, env, retry, callbacks, sessionID)
	if err == nil || !isContextOverflow(err) {
		return summary, usage, err
	}
	if len(messages) >= 2 {
		middle := len(messages) / 2
		summary, firstUsage, err := generateSummaryAdaptive(ctx, messages[:middle], model, reserveTokens, apiKey, headers, customInstructions, previousSummary, thinkingLevel, completer, streamFn, env, retry, callbacks, sessionID)
		if err != nil {
			return "", nil, err
		}
		summary, secondUsage, err := generateSummaryAdaptive(ctx, messages[middle:], model, reserveTokens, apiKey, headers, customInstructions, summary, thinkingLevel, completer, streamFn, env, retry, callbacks, sessionID)
		if err != nil {
			return "", nil, err
		}
		return summary, combineUsage(firstUsage, secondUsage), nil
	}
	if !OverflowRetryEnabled() {
		return summary, usage, err
	}
	// µPi: Item 6b — when a single message (or previousSummary + single message) still overflows the
	// summarizer window, progressively shrink the serialized text (50% -> 25% -> 10% -> 5% head+tail,
	// UTF-8 safe) and shrink/drop previousSummary so compaction succeeds instead of failing permanently.
	return generateSummarySingleOverflowFallback(ctx, messages, model, reserveTokens, apiKey, headers, customInstructions, previousSummary, thinkingLevel, completer, streamFn, env, retry, callbacks, sessionID, err)
}

// µPi: generateSummarySingleOverflowFallback progressively shrinks serialized conversation text and/or
// previousSummary after a single-message summarization request returned IsContextOverflow.
func generateSummarySingleOverflowFallback(
	ctx context.Context,
	messages []agent.AgentMessage,
	model *ai.Model,
	reserveTokens int,
	apiKey string,
	headers map[string]string,
	customInstructions string,
	previousSummary string,
	thinkingLevel ai.ModelThinkingLevel,
	completer SimpleCompleter,
	streamFn StreamFn,
	env map[string]string,
	retry *ai.RetryPolicy,
	callbacks ai.RetryCallbacks,
	sessionID string,
	lastErr error,
) (string, *ai.Usage, error) {
	convText := SerializeConversation(convertToLlm(messages))
	type shrinkStep struct {
		convPct int
		prevPct int // 0 drops previousSummary
	}
	var steps []shrinkStep
	if previousSummary != "" && len(previousSummary) >= len(convText) {
		steps = []shrinkStep{
			{100, 50},
			{50, 25},
			{25, 0},
			{10, 0},
			{5, 0},
		}
	} else {
		steps = []shrinkStep{
			{50, 100},
			{25, 100},
			{10, 100},
			{10, 50},
			{10, 0},
			{5, 0},
		}
	}

	prevPayloadLen := len(convText) + len(previousSummary)
	for _, step := range steps {
		shrunkConv := convText
		if step.convPct < 100 && len(convText) > 0 {
			target := max(256, (len(convText)*step.convPct)/100)
			shrunkConv = shrinkTextHeadTailUTF8(convText, target)
		}
		shrunkPrev := previousSummary
		if previousSummary != "" {
			if step.prevPct == 0 {
				shrunkPrev = ""
			} else if step.prevPct < 100 {
				target := max(256, (len(previousSummary)*step.prevPct)/100)
				shrunkPrev = shrinkTextHeadTailUTF8(previousSummary, target)
			}
		}
		curPayloadLen := len(shrunkConv) + len(shrunkPrev)
		if curPayloadLen >= prevPayloadLen {
			continue
		}
		prevPayloadLen = curPayloadLen

		summary, usage, err := generateSummaryFromText(ctx, shrunkConv, model, reserveTokens, apiKey, headers, customInstructions, shrunkPrev, thinkingLevel, completer, streamFn, env, retry, callbacks, sessionID)
		if err == nil || !isContextOverflow(err) {
			return summary, usage, err
		}
		lastErr = err
	}
	return "", nil, lastErr
}

// µPi: shrinkTextHeadTailUTF8 shrinks text to at most maxBytes preserving head (40%) and tail (60%)
// on valid UTF-8 rune boundaries.
func shrinkTextHeadTailUTF8(text string, maxBytes int) string {
	if maxBytes <= 0 || len(text) <= maxBytes {
		return text
	}
	const marker = "\n[... middle truncated for compaction overflow recovery ...]\n"
	if maxBytes <= len(marker)+16 {
		end := maxBytes
		for end > 0 && !utf8.RuneStart(text[end]) {
			end--
		}
		return text[:end]
	}
	avail := maxBytes - len(marker)
	headBytes := (avail * 40) / 100
	tailBytes := avail - headBytes

	headEnd := min(headBytes, len(text))
	for headEnd > 0 && !utf8.RuneStart(text[headEnd]) {
		headEnd--
	}
	tailStart := max(len(text)-tailBytes, headEnd)
	for tailStart < len(text) && !utf8.RuneStart(text[tailStart]) {
		tailStart++
	}
	return text[:headEnd] + marker + text[tailStart:]
}

// The size of a summary request is estimated, as everywhere in compaction, at four characters per token, and then scaled by the ratio of the
// provider's real token count to that estimate, which PrepareCompaction measures on the session's latest assistant usage (compactiontypes.TokenRatioOf),
// and by a margin.
const (
	// minTokenRatio: a measured ratio below 1 (more than four characters per token) is not trusted: prose is not what a summary request holds most of.
	minTokenRatio = 1.0
	// maxTokenRatio bounds a measured ratio against a corrupt usage, or one that counts what the messages do not hold (reasoning tokens): two
	// tokens per four characters would already be a tokenizer of two characters per token.
	maxTokenRatio = 2.0 // pig divergence (D167): the cap of the calibrated request size
	// tokenRatioMargin is the slack on the calibrated estimate for what the estimate does not count: the request body's JSON framing and escapes
	// (measured 2 to 3 % on the fake provider's bodies). Over the measurement grid (six window and output-cap shapes, a history of 30 to 120 % of the
	// window, tokenizers of 4, 3.5, 3 and 2.5 characters per token, all with a usage that says so) 1.03 still had requests refused that the first
	// form of D167 did not get, 1.05 had none and no request more than that form, 1.10 had none but made one request more in two cells.
	tokenRatioMargin = 1.05
)

// scaledTokens is the estimate of the provider's tokens for chars characters.
func scaledTokens(chars int, ratio float64) int {
	return int(math.Ceil(float64(ceilQuarter(chars)) * ratio))
}

// summaryPlan is what the requests of one summary share: the window they must fit and the tokens each holds besides the conversation and the
// summary it carries: the instructions (plain estimate) and the output the request asks for.
type summaryPlan struct {
	window int
	fixed  int
	ratio  float64
}

// newSummaryPlan returns the plan of a summary with the model's window; false when the session has no measured ratio, the window is unknown or the
// instructions and the output alone fill it, where the first form of the split (or Pi's one request) applies.
func newSummaryPlan(model *ai.Model, reserveTokens int, customInstructions string, measuredRatio float64) (summaryPlan, bool) {
	if measuredRatio <= 0 || model == nil || model.Capabilities.ContextWindow <= 0 {
		return summaryPlan{}, false
	}
	// A summary request asks for up to the model's output limit (max_completion_tokens; Pi 6fcb4867 sends no smaller cap); without a known
	// limit, for the reserve as before. The provider refuses a request whose input and asked output together exceed the window, so this is the ONE
	// output reserve.
	maxTokens := capMaxTokens((8*reserveTokens)/10, nil)
	if model.Capabilities.MaxOutputTokens > 0 {
		maxTokens = model.Capabilities.MaxOutputTokens
	}
	ratio := min(max(measuredRatio, minTokenRatio), maxTokenRatio) * tokenRatioMargin
	plan := summaryPlan{
		window: model.Capabilities.ContextWindow,
		fixed:  ceilQuarter(len(SummarizationSystemPrompt)+len(UPDATE_SUMMARIZATION_PROMPT)+len(customInstructions)) + maxTokens,
		ratio:  ratio,
	}
	return plan, plan.window > plan.fixed
}

// room is the tokens of conversation a request that carries the summary carried has left.
func (plan summaryPlan) room(carried string) int {
	return plan.window - plan.fixed - scaledTokens(jsLength(carried), plan.ratio)
}

// sizes is the estimated tokens of each message as the summary request serializes it.
func (plan summaryPlan) sizes(messages []agent.AgentMessage) []int {
	sizes := make([]int, len(messages))
	for index := range messages {
		sizes[index] = scaledTokens(jsLength(SerializeConversation(convertToLlm(messages[index:index+1]))), plan.ratio) + 1
	}
	return sizes
}

// leading is how many of the leading sizes fit room together, at least one: a single message larger than room stays whole.
func leading(sizes []int, room int) int {
	used := 0
	for index, size := range sizes {
		if used > 0 && used+size > room {
			return index
		}
		used += size
	}
	return len(sizes)
}

// splitForContextWindow splits messages into consecutive chunks that each fit one summary request: by the calibrated plan when the session has a
// measured ratio, by the share of the first form of D167 when it has none. A history that fits, a model without a known window, and a single
// message larger than a chunk each stay whole.
func splitForContextWindow(messages []agent.AgentMessage, model *ai.Model, reserveTokens int, previousSummary, customInstructions string, tokenRatio float64) [][]agent.AgentMessage {
	plan, ok := newSummaryPlan(model, reserveTokens, customInstructions, tokenRatio)
	if !ok || len(messages) < 2 {
		return splitByShare(messages, model, reserveTokens, previousSummary, customInstructions)
	}
	sizes := plan.sizes(messages)
	room := plan.room("")
	var chunks [][]agent.AgentMessage
	for start := 0; start < len(messages); {
		end := start + leading(sizes[start:], room)
		chunks = append(chunks, messages[start:end])
		start = end
	}
	return chunks
}

// summarizationInputShare is the share of the room a summary request has left that its conversation text may fill by character estimate, because the estimate is four characters per token.
const summarizationInputShare = 0.75

// splitByShare splits messages into consecutive chunks whose serialized text fits one summary request of the model's context window: the window minus the summary the request carries and the one it asks for, the instructions, and a quarter of what is left. A history that fits, a model without a known window, and a single message larger than a chunk each stay whole. It is the split of the first form of D167, for a session without a measured token ratio and after a refused request.
func splitByShare(messages []agent.AgentMessage, model *ai.Model, reserveTokens int, previousSummary, customInstructions string) [][]agent.AgentMessage {
	if model == nil || model.Capabilities.ContextWindow <= 0 || len(messages) < 2 {
		return [][]agent.AgentMessage{messages}
	}
	// The summary a request carries and the one it asks for are each bounded by the model's output limit, which summary
	// requests use since Pi 6fcb4867; without a known limit, by the reserve as before.
	maxTokens := capMaxTokens((8*reserveTokens)/10, nil)
	if model.Capabilities.MaxOutputTokens > 0 {
		maxTokens = model.Capabilities.MaxOutputTokens
	}
	overhead := ceilQuarter(len(SummarizationSystemPrompt)+len(UPDATE_SUMMARIZATION_PROMPT)+len(customInstructions)) + 2*maxTokens
	room := int(float64(model.Capabilities.ContextWindow-overhead) * summarizationInputShare)
	if room <= 0 {
		return [][]agent.AgentMessage{messages}
	}
	sizes := make([]int, len(messages))
	total := 0
	for index := range messages {
		sizes[index] = ceilQuarter(jsLength(SerializeConversation(convertToLlm(messages[index:index+1])))) + 1
		total += sizes[index]
	}
	if total <= room {
		return [][]agent.AgentMessage{messages}
	}
	var chunks [][]agent.AgentMessage
	start, used := 0, 0
	for index, size := range sizes {
		if used > 0 && used+size > room {
			chunks = append(chunks, messages[start:index])
			start, used = index, 0
		}
		used += size
	}
	return append(chunks, messages[start:])
}

// generateSummaryChunk is one summary request: the body of compaction.ts generateSummaryWithUsage.
func generateSummaryChunk(
	ctx context.Context,
	messages []agent.AgentMessage,
	model *ai.Model,
	reserveTokens int,
	apiKey string,
	headers map[string]string,
	customInstructions string,
	previousSummary string,
	thinkingLevel ai.ModelThinkingLevel,
	completer SimpleCompleter,
	streamFn StreamFn,
	env map[string]string,
	retry *ai.RetryPolicy,
	callbacks ai.RetryCallbacks,
	sessionID string,
) (string, *ai.Usage, error) {
	convText := SerializeConversation(convertToLlm(messages))
	return generateSummaryFromText(ctx, convText, model, reserveTokens, apiKey, headers, customInstructions, previousSummary, thinkingLevel, completer, streamFn, env, retry, callbacks, sessionID)
}

func generateSummaryFromText(
	ctx context.Context,
	convText string,
	model *ai.Model,
	reserveTokens int,
	apiKey string,
	headers map[string]string,
	customInstructions string,
	previousSummary string,
	thinkingLevel ai.ModelThinkingLevel,
	completer SimpleCompleter,
	streamFn StreamFn,
	env map[string]string,
	retry *ai.RetryPolicy,
	callbacks ai.RetryCallbacks,
	sessionID string,
) (string, *ai.Usage, error) {
	basePrompt := SUMMARIZATION_PROMPT
	if previousSummary != "" {
		basePrompt = UPDATE_SUMMARIZATION_PROMPT
	}
	if customInstructions != "" {
		basePrompt += "\n\nAdditional focus: " + customInstructions
	}

	var sb strings.Builder
	sb.WriteString("<conversation>\n")
	sb.WriteString(convText)
	sb.WriteString("\n</conversation>\n\n")
	if previousSummary != "" {
		sb.WriteString("<previous-summary>\n")
		sb.WriteString(previousSummary)
		sb.WriteString("\n</previous-summary>\n\n")
	}
	sb.WriteString(basePrompt)
	promptText := sb.String()

	ts := time.Now().UnixMilli()
	req := []agent.AgentMessage{
		{
			User: &agent.UserMessage{
				Role: "user",
				Content: ai.UserContentBlocks{
					ai.TextContent{Text: promptText},
				},
				Timestamp: ts,
			},
		},
	}

	options := createSummarizationOptions(model, summaryMaxTokensFromContext(ctx, model, reserveTokens), apiKey, headers, env, thinkingLevel, sessionID)
	result, usage, err := completeSummarization(ctx, model, completer, streamFn, retry, callbacks, SummarizationSystemPrompt, req, options)
	if err != nil {
		return "", nil, summarizationFailure("Summarization", err)
	}
	return result, usage, nil
}

// generateTurnPrefixSummary summarizes the prefix of a split turn.
// Mirrors upstream generateTurnPrefixSummary (compaction.ts:804).
// µPi: Item 6b — if the provider returns IsContextOverflow, progressively drops oldest prefix
// messages (codex pattern) and shrinks the remaining single message if needed.
func generateTurnPrefixSummary(
	ctx context.Context,
	messages []agent.AgentMessage,
	model *ai.Model,
	maxTokens int,
	apiKey string,
	headers map[string]string,
	env map[string]string,
	thinkingLevel ai.ModelThinkingLevel,
	completer SimpleCompleter,
	streamFn StreamFn,
	retry *ai.RetryPolicy,
	callbacks ai.RetryCallbacks,
	sessionID string,
	customInstructions string,
) (string, *ai.Usage, error) {
	callOnce := func(convText string) (string, *ai.Usage, error) {
		promptText := "# Conversation\n" + convText + "\n\n# Instructions\n" + turnPrefixSummarizationPrompt
		if customInstructions != "" {
			promptText += "\n\nAdditional focus: " + customInstructions
		}
		ts := time.Now().UnixMilli()
		req := []agent.AgentMessage{
			{
				User: &agent.UserMessage{
					Role: "user",
					Content: ai.UserContentBlocks{
						ai.TextContent{Text: promptText},
					},
					Timestamp: ts,
				},
			},
		}
		options := createSummarizationOptions(model, maxTokens, apiKey, headers, env, thinkingLevel, sessionID)
		result, usage, err := completeSummarization(ctx, model, completer, streamFn, retry, callbacks, SummarizationSystemPrompt, req, options)
		if err != nil {
			return "", nil, summarizationFailure("Turn prefix summarization", err)
		}
		return result, usage, nil
	}

	remaining := messages
	convText := SerializeConversation(convertToLlm(remaining))
	result, usage, err := callOnce(convText)
	if err == nil || !isContextOverflow(err) || !OverflowRetryEnabled() {
		return result, usage, err
	}

	// µPi: progressively drop oldest prefix messages while more than 1 message remains.
	for len(remaining) > 1 {
		remaining = remaining[1:]
		convText = SerializeConversation(convertToLlm(remaining))
		result, usage, err = callOnce(convText)
		if err == nil || !isContextOverflow(err) {
			return result, usage, err
		}
	}

	// µPi: single remaining prefix message still overflows — progressively shrink UTF-8 safely.
	prevLen := len(convText)
	for _, pct := range []int{50, 25, 10, 5} {
		if prevLen <= 256 {
			break
		}
		target := max(256, (len(convText)*pct)/100)
		shrunk := shrinkTextHeadTailUTF8(convText, target)
		if len(shrunk) >= prevLen {
			continue
		}
		prevLen = len(shrunk)
		result, usage, err = callOnce(shrunk)
		if err == nil || !isContextOverflow(err) {
			return result, usage, err
		}
	}
	return "", nil, err
}

// ErrSummaryTokenCap is the failure of a summary cut off at its output cap: its partial text must not become a session checkpoint
// (compaction.ts getSummarizationFailure). A completer returns it with the answer's usage.
var ErrSummaryTokenCap = errors.New("generation hit the token cap and the summary is incomplete")

// ErrSummarizationToolCall rejects a provider response containing a tool call;
// standalone summarization requests never provide executable tools.
var ErrSummarizationToolCall = errors.New("summarization attempted to call a tool")

// completerError is an error of a [SimpleCompleter] that [CompleterStreamFn] hands back through a [StreamFn]: it is worded as a failure of the summary request, as a completer's error is, and not returned verbatim as a stream function's own error is.
type completerError struct{ err error }

func (e *completerError) Error() string { return e.err.Error() }
func (e *completerError) Unwrap() error { return e.err }

// CompleterStreamFn is the [StreamFn] that sends each summary request through completer, for a caller that has a completer and not a stream function.
func CompleterStreamFn(completer SimpleCompleter) StreamFn {
	return func(ctx context.Context, model *ai.Model, systemPrompt string, messages []agent.AgentMessage, options ai.StreamOptions) (string, *ai.Usage, error) {
		text, usage, err := completer.CompleteSimple(ctx, model, systemPrompt, messages, options)
		if err != nil {
			return "", usage, &completerError{err}
		}
		return text, usage, nil
	}
}

type summarizationCallError struct{ err error }

func (e *summarizationCallError) Error() string { return e.err.Error() }
func (e *summarizationCallError) Unwrap() error { return e.err }

func summarizationFailure(operation string, err error) error {
	if errors.Is(err, ErrSummarizationToolCall) {
		return fmt.Errorf("%s attempted to call a tool", operation)
	}
	if callError, ok := errors.AsType[*summarizationCallError](err); ok {
		return callError.err
	}
	message := err.Error()
	if errors.Is(err, context.Canceled) {
		message = "This operation was aborted"
	}
	return fmt.Errorf("%s failed: %s", operation, message)
}

// ─── Main Compaction Function ─────────────────────────────────────────────────

// Compact generates the summaries of a compaction using PrepareCompaction output (compaction.ts:965 compact). thinkingLevel applies to
// reasoning-capable models; an empty sessionID gives each summary request a fresh routing ID; apiKey, headers and env are the request auth. streamFn
// sends each summary request, as upstream's streamFn does (agent-session.ts passes this.agent.streamFunction): a [CompleterStreamFn] sends it through a
// [SimpleCompleter] such as a [ProviderCompleter] holding the Agent's stream function, and a nil streamFn streams with the model's own provider.
func Compact(
	ctx context.Context,
	prep CompactionPreparation,
	model *ai.Model,
	apiKey string,
	headers map[string]string,
	customInstructions string,
	thinkingLevel ai.ModelThinkingLevel,
	streamFn StreamFn,
	env map[string]string,
	retry *ai.RetryPolicy,
	callbacks ai.RetryCallbacks,
	sessionID string,
) (CompactionResult, error) {
	// completeSimple: the model's own provider, when no streamFn sends the request.
	completer := ProviderCompleter{}
	var summary string
	var usage *ai.Usage
	historyCtx := withSummaryMaxTokens(withTokenRatio(ctx, compactiontypes.TokenRatioOf(prep)), GetSummaryMaxTokens(model, prep.Settings, false))

	if prep.IsSplitTurn && len(prep.TurnPrefixMessages) > 0 {
		history, prefix := prep.MessagesToSummarize, prep.TurnPrefixMessages
		if chunks := splitForContextWindow(prefix, model, prep.Settings.ReserveTokens, prep.PreviousSummary, customInstructions, compactiontypes.TokenRatioOf(prep)); len(chunks) > 1 {
			// pig divergence (D167): pi sends the whole turn prefix in one request. A prefix longer than the window moves all but its last window-sized part into the chunked history summary.
			last := chunks[len(chunks)-1]
			history = append(slices.Clip(history), prefix[:len(prefix)-len(last)]...)
			prefix = last
		}
		historySummary := cmp.Or(prep.PreviousSummary, "No prior history.")
		var historyUsage *ai.Usage
		if len(history) > 0 {
			var err error
			historySummary, historyUsage, err = GenerateSummaryWithUsageUsing(historyCtx, history, model, prep.Settings.ReserveTokens, apiKey, headers, customInstructions, prep.PreviousSummary, thinkingLevel, completer, streamFn, env, retry, callbacks, sessionID)
			if err != nil {
				return CompactionResult{}, err
			}
		}

		prefixSummary, prefixUsage, err := generateTurnPrefixSummary(ctx, prefix, model, GetSummaryMaxTokens(model, prep.Settings, true), apiKey, headers, env, thinkingLevel, completer, streamFn, retry, callbacks, sessionID, customInstructions)
		if err != nil {
			return CompactionResult{}, err
		}
		summary = historySummary + "\n\n---\n\n**Turn Context (split turn):**\n\n" + prefixSummary
		usage = combineUsage(historyUsage, prefixUsage)
	} else {
		var err error
		summary, usage, err = GenerateSummaryWithUsageUsing(historyCtx, prep.MessagesToSummarize, model, prep.Settings.ReserveTokens, apiKey, headers, customInstructions, prep.PreviousSummary, thinkingLevel, completer, streamFn, env, retry, callbacks, sessionID)
		if err != nil {
			return CompactionResult{}, err
		}
	}

	readFiles, modifiedFiles := ComputeFileLists(prep.FileOps)
	summary += FormatFileOperations(readFiles, modifiedFiles)

	if prep.FirstKeptEntryID == "" {
		return CompactionResult{}, errors.New("First kept entry has no UUID - session may need migration")
	}

	return CompactionResult{
		Summary:          summary,
		FirstKeptEntryID: prep.FirstKeptEntryID,
		TokensBefore:     prep.TokensBefore,
		Usage:            usage,
		Details: CompactionDetails{
			ReadFiles:     readFiles,
			ModifiedFiles: modifiedFiles,
		},
	}, nil
}
