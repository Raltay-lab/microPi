package feynmanext

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/MichaelKinsy/PiG/ai"
	"github.com/MichaelKinsy/PiG/coding"
	"github.com/MichaelKinsy/PiG/coding/extension"
	"github.com/MichaelKinsy/PiG/coding/subagents"
	"github.com/MichaelKinsy/PiG/internal/codingagent/jobs"
)

const (
	feynmanSettleGateCustomType = "micropi-feynman-settle-gate"
	maxDeliverableInspectBytes  = 256 * 1024
)

var blockedMarkerRe = regexp.MustCompile(`(?im)^[ \t]*(?:[#>*+-]+[ \t]+)*\*{0,2}(?:verification|status)\*{0,2}[ \t]*:[ \t]*\*{0,2}[ \t]*\*{0,2}blocked\b`)

// onAgentBeforeSettle enforces bounded deliverable, provenance, and multi-agent verification gates
// before an active Feynman workflow run settles.
func (e *feynmanExt) onAgentBeforeSettle(ctx context.Context, evt *extension.AgentBeforeSettleEvent) (extension.AgentBeforeSettleEventResult, error) {
	if evt == nil || evt.Outcome != extension.AgentActivityCompleted {
		return extension.AgentBeforeSettleEventResult{}, nil
	}
	if hasPendingUserMessages(ctx, evt) {
		return extension.AgentBeforeSettleEventResult{}, nil
	}

	e.reconcilePendingSubagents(ctx, coding.SessionFromContext(ctx))

	e.workflowMu.Lock()
	if e.workflowRun == nil || !e.workflowRun.Active {
		e.workflowMu.Unlock()
		return extension.AgentBeforeSettleEventResult{}, nil
	}
	runPtr := e.workflowRun
	run := cloneWorkflowRun(runPtr)
	statePath := e.workflowStatePath
	e.workflowMu.Unlock()

	deliverablePath, deliverableBody, hasDeliverable := inspectDeliverable(&run)
	if hasDeliverable && hasBlockedMarker(deliverableBody) {
		e.finishWorkflowRunIfMatch(ctx, runPtr, statePath, "blocked")
		return extension.AgentBeforeSettleEventResult{}, nil
	}

	// /replicate intentionally pauses before execution to let the user pick an environment
	// (Local / venv / Docker / Remote SSH / Modal / RunPod / Plan only). Do not false-nudge
	// while waiting for environment confirmation, support plain-chat fallback once the user
	// replies, and never re-enter awaiting_env after environment confirmation.
	if run.Kind == workflowReplicate && !hasDeliverable {
		switch {
		case run.EnvConfirmed:
			// Environment already confirmed; proceed to enforce deliverable gate.
		case run.AwaitingEnv:
			if run.Stage == "awaiting_env" && !assistantAskingForEnvironment(evt) {
				if !e.confirmReplicateEnvironmentIfMatch(ctx, runPtr) {
					return extension.AgentBeforeSettleEventResult{}, nil
				}
				run.AwaitingEnv = false
				run.EnvConfirmed = true
				run.Stage = "execute"
			} else {
				e.markWorkflowStageIfMatch(ctx, runPtr, "awaiting_env")
				return extension.AgentBeforeSettleEventResult{}, nil
			}
		case assistantAskingForEnvironment(evt):
			e.markWorkflowStageIfMatch(ctx, runPtr, "awaiting_env")
			return extension.AgentBeforeSettleEventResult{}, nil
		}
	}

	missing := collectMissingWorkflowRequirements(&run, deliverablePath, hasDeliverable)
	if len(missing) == 0 {
		e.finishWorkflowRunIfMatch(ctx, runPtr, statePath, "done")
		return extension.AgentBeforeSettleEventResult{}, nil
	}

	e.workflowMu.Lock()
	if e.workflowRun != runPtr || e.workflowRun == nil || !e.workflowRun.Active {
		e.workflowMu.Unlock()
		return extension.AgentBeforeSettleEventResult{}, nil
	}
	maxNudges := e.workflowRun.MaxNudges
	if maxNudges <= 0 {
		maxNudges = DefaultMaxSettleNudges
	}
	if e.workflowRun.NudgeCount >= maxNudges {
		e.workflowRun.Active = false
		e.workflowRun.Stage = "budget_exhausted"
		snapshot := cloneWorkflowRun(e.workflowRun)
		sp := e.workflowStatePath
		e.workflowMu.Unlock()
		_ = saveWorkflowState(sp, &snapshot)
		e.setStatusPill(ctx, "")
		return extension.AgentBeforeSettleEventResult{}, nil
	}
	e.workflowRun.NudgeCount++
	nudgeNum := e.workflowRun.NudgeCount
	snapshot := cloneWorkflowRun(e.workflowRun)
	sp := e.workflowStatePath
	e.workflowMu.Unlock()

	_ = saveWorkflowState(sp, &snapshot)
	e.setStatusPill(ctx, formatWorkflowStatusPill(&snapshot))

	nudgeMsg := formatSettleGateNudge(&snapshot, nudgeNum, maxNudges, missing)
	cont := true
	drafts := append([]extension.SessionBoundaryDraft(nil), evt.Entries...)
	drafts = append(drafts, extension.SessionBoundaryDraft{
		Type:       extension.SessionBoundaryDraftCustomMessage,
		CustomType: feynmanSettleGateCustomType,
		Content:    nudgeMsg,
		Display:    false,
	})
	return extension.AgentBeforeSettleEventResult{
		Entries:  &drafts,
		Continue: &cont,
	}, nil
}

func (e *feynmanExt) lookupSubagentVerdict(sess *coding.Session, id string) (*subagents.Verdict, bool) {
	if e != nil && e.verdictLookup != nil {
		return e.verdictLookup(sess, id)
	}
	if sess == nil {
		return nil, false
	}
	return subagents.ForSession(sess).LastVerdict(id)
}

// reconcilePendingSubagents checks any async (wait: false) verifier/reviewer subagent IDs
// recorded on the active WorkflowRun against the session's background job hub and structured
// subagents.Manager.LastVerdict (never scanning prose).
func (e *feynmanExt) reconcilePendingSubagents(ctx context.Context, sess *coding.Session) {
	if sess == nil || sess.BackgroundJobs() == nil {
		return
	}
	hub := sess.BackgroundJobs()

	// Snapshot pending IDs under workflowMu and query hub/subagents unlocked to prevent lock inversion.
	e.workflowMu.Lock()
	if e.workflowRun == nil || !e.workflowRun.Active {
		e.workflowMu.Unlock()
		return
	}
	runPtr := e.workflowRun
	needVerifier := !runPtr.VerifierPassed && len(runPtr.PendingVerifierIDs) > 0
	needReviewer := !runPtr.ReviewerPassed && len(runPtr.PendingReviewerIDs) > 0
	var vIDs, rIDs []string
	if needVerifier {
		vIDs = slices.Clone(runPtr.PendingVerifierIDs)
	}
	if needReviewer {
		rIDs = slices.Clone(runPtr.PendingReviewerIDs)
	}
	e.workflowMu.Unlock()

	if !needVerifier && !needReviewer {
		return
	}

	var vRes pendingJudgeReconcile
	if needVerifier {
		vRes = reconcilePendingJudgeIDs(hub, sess, vIDs, e.lookupSubagentVerdict)
	}
	var rRes pendingJudgeReconcile
	if needReviewer {
		rRes = reconcilePendingJudgeIDs(hub, sess, rIDs, e.lookupSubagentVerdict)
	}
	if !vRes.changed && !rRes.changed {
		return
	}

	e.workflowMu.Lock()
	if e.workflowRun != runPtr || e.workflowRun == nil || !e.workflowRun.Active {
		e.workflowMu.Unlock()
		return
	}
	changed := false
	if needVerifier && vRes.changed && !e.workflowRun.VerifierPassed {
		if vRes.ran {
			e.workflowRun.VerifierRan = true
		}
		if vRes.passed {
			e.workflowRun.VerifierPassed = true
			e.workflowRun.VerifierVerdict = cloneVerdict(vRes.verdict)
			e.workflowRun.PendingVerifierIDs = nil
			advanceWorkflowStage(e.workflowRun, "cite")
		} else {
			if vRes.verdict != nil {
				e.workflowRun.VerifierVerdict = cloneVerdict(vRes.verdict)
			} else if vRes.ran {
				e.workflowRun.VerifierVerdict = nil
			}
			e.workflowRun.PendingVerifierIDs = mergePendingIDs(e.workflowRun.PendingVerifierIDs, vIDs, vRes.remaining)
		}
		changed = true
	}
	if needReviewer && rRes.changed && !e.workflowRun.ReviewerPassed {
		if rRes.ran {
			e.workflowRun.ReviewerRan = true
		}
		if rRes.passed {
			e.workflowRun.ReviewerPassed = true
			e.workflowRun.ReviewerVerdict = cloneVerdict(rRes.verdict)
			e.workflowRun.PendingReviewerIDs = nil
			advanceWorkflowStage(e.workflowRun, "review")
		} else {
			if rRes.verdict != nil {
				e.workflowRun.ReviewerVerdict = cloneVerdict(rRes.verdict)
			} else if rRes.ran {
				e.workflowRun.ReviewerVerdict = nil
			}
			e.workflowRun.PendingReviewerIDs = mergePendingIDs(e.workflowRun.PendingReviewerIDs, rIDs, rRes.remaining)
		}
		changed = true
	}
	if !changed {
		e.workflowMu.Unlock()
		return
	}
	snapshot := cloneWorkflowRun(e.workflowRun)
	statePath := e.workflowStatePath
	e.workflowMu.Unlock()

	_ = saveWorkflowState(statePath, &snapshot)
	e.setStatusPill(ctx, formatWorkflowStatusPill(&snapshot))
}

type pendingJudgeReconcile struct {
	passed    bool
	ran       bool
	verdict   *subagents.Verdict
	remaining []string
	changed   bool
}

func reconcilePendingJudgeIDs(
	hub *jobs.Manager,
	sess *coding.Session,
	ids []string,
	lookup func(sess *coding.Session, id string) (*subagents.Verdict, bool),
) pendingJudgeReconcile {
	var res pendingJudgeReconcile
	for _, id := range ids {
		job, exists := hub.Get(id)
		if !exists {
			res.changed = true
			continue
		}
		if job.Status == jobs.StatusIdle || job.Status == jobs.StatusDone {
			if strings.HasPrefix(strings.ToLower(strings.TrimSpace(job.StateDetail)), "error:") {
				res.changed = true
				continue
			}
			res.ran = true
			res.changed = true
			if lookup != nil {
				if v, ok := lookup(sess, id); ok && v != nil {
					if v.Passed() {
						res.passed = true
						res.verdict = cloneVerdict(v)
						res.remaining = nil
						return res
					}
					if v.Failed() {
						res.verdict = cloneVerdict(v)
					}
				}
			}
			continue
		}
		if job.Status.IsTerminal() {
			res.changed = true
			continue
		}
		res.remaining = append(res.remaining, id)
	}
	return res
}

// mergePendingIDs removes IDs that were checked in snapshot and are no longer in remaining,
// while preserving any newer pending IDs added concurrently after snapshot was taken.
func mergePendingIDs(current, snapshot, remaining []string) []string {
	checked := make(map[string]struct{}, len(snapshot))
	for _, id := range snapshot {
		checked[id] = struct{}{}
	}
	keep := make(map[string]struct{}, len(remaining))
	for _, id := range remaining {
		keep[id] = struct{}{}
	}
	var out []string
	for _, id := range current {
		if _, wasChecked := checked[id]; wasChecked {
			if _, stillPending := keep[id]; !stillPending {
				continue
			}
		}
		out = append(out, id)
	}
	return out
}

func (e *feynmanExt) confirmReplicateEnvironmentIfMatch(ctx context.Context, runPtr *WorkflowRun) bool {
	e.workflowMu.Lock()
	if e.workflowRun != runPtr || e.workflowRun == nil || !e.workflowRun.Active {
		e.workflowMu.Unlock()
		return false
	}
	e.workflowRun.AwaitingEnv = false
	e.workflowRun.EnvConfirmed = true
	e.workflowRun.Stage = "execute"
	snapshot := cloneWorkflowRun(e.workflowRun)
	statePath := e.workflowStatePath
	e.workflowMu.Unlock()

	_ = saveWorkflowState(statePath, &snapshot)
	e.setStatusPill(ctx, formatWorkflowStatusPill(&snapshot))
	return true
}

func (e *feynmanExt) finishWorkflowRunIfMatch(ctx context.Context, runPtr *WorkflowRun, statePath, finalStage string) {
	e.workflowMu.Lock()
	if e.workflowRun != runPtr || e.workflowRun == nil || !e.workflowRun.Active {
		e.workflowMu.Unlock()
		return
	}
	e.workflowRun.Active = false
	e.workflowRun.Stage = finalStage
	e.workflowRun.ActiveSubagentIDs = nil
	snapshot := cloneWorkflowRun(e.workflowRun)
	if statePath == "" {
		statePath = e.workflowStatePath
	}
	e.workflowMu.Unlock()

	_ = saveWorkflowState(statePath, &snapshot)
	e.setStatusPill(ctx, "")
}

func (e *feynmanExt) markWorkflowStageIfMatch(ctx context.Context, runPtr *WorkflowRun, stage string) {
	e.workflowMu.Lock()
	if e.workflowRun != runPtr || e.workflowRun == nil || !e.workflowRun.Active || e.workflowRun.Stage == stage {
		e.workflowMu.Unlock()
		return
	}
	e.workflowRun.Stage = stage
	snapshot := cloneWorkflowRun(e.workflowRun)
	statePath := e.workflowStatePath
	e.workflowMu.Unlock()

	_ = saveWorkflowState(statePath, &snapshot)
	e.setStatusPill(ctx, formatWorkflowStatusPill(&snapshot))
}

func hasPendingUserMessages(ctx context.Context, evt *extension.AgentBeforeSettleEvent) bool {
	if evt != nil && len(evt.Context.PendingMessages) > 0 {
		return true
	}
	if ec := extension.FromContext(ctx); ec != nil {
		if pending, err := ec.HasPendingMessages(); err == nil && pending {
			return true
		}
	}
	return false
}

// inspectDeliverable checks the canonical DeliverablePath (plus papers/<slug>.md for /deepresearch
// paper-style drafts) and returns the matched path, bounded content, and non-empty status.
func inspectDeliverable(run *WorkflowRun) (matchedPath string, content string, ok bool) {
	if run == nil {
		return "", "", false
	}
	if body, exists := readNonEmptyFileBounded(run.DeliverablePath, maxDeliverableInspectBytes); exists {
		return run.DeliverablePath, body, true
	}
	if run.Kind == workflowDeepResearch && run.OutputDir != "" && run.Slug != "" {
		paperAlt := filepath.Join(run.OutputDir, "papers", run.Slug+".md")
		if body, exists := readNonEmptyFileBounded(paperAlt, maxDeliverableInspectBytes); exists {
			return paperAlt, body, true
		}
	}
	return run.DeliverablePath, "", false
}

func truncateUTF8Bytes(s string, maxBytes int) string {
	s = strings.TrimSpace(s)
	if len(s) <= maxBytes {
		return s
	}
	cut := maxBytes
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return strings.TrimSpace(s[:cut]) + "..."
}

func truncateVerdictSummary(summary string) string {
	const maxLen = 600
	return truncateUTF8Bytes(summary, maxLen)
}

func formatFailedVerdictFeedback(v *subagents.Verdict) string {
	if v == nil {
		return ""
	}
	summary := truncateVerdictSummary(v.Summary)
	if len(v.BlockingFindings) == 0 {
		return summary
	}
	// AdvisoryFindings are intentionally omitted so non-blocking notes never look like blockers.
	const (
		maxBlockingItems = 6
		maxBlockingLen   = 600
	)
	var findings []string
	totalLen := 0
	for i, f := range v.BlockingFindings {
		if i >= maxBlockingItems {
			findings = append(findings, fmt.Sprintf("... (%d more)", len(v.BlockingFindings)-i))
			break
		}
		ref := strings.TrimSpace(f.ClauseRef)
		ev := strings.TrimSpace(f.Evidence)
		if ref == "" && ev == "" {
			continue
		}
		entry := ev
		if ref != "" {
			entry = fmt.Sprintf("[%s] %s", ref, ev)
		}
		if totalLen+len(entry) > maxBlockingLen {
			if len(findings) == 0 {
				findings = append(findings, truncateUTF8Bytes(entry, maxBlockingLen))
			} else {
				findings = append(findings, fmt.Sprintf("... (%d more)", len(v.BlockingFindings)-i))
			}
			break
		}
		findings = append(findings, entry)
		totalLen += len(entry)
	}
	if len(findings) == 0 {
		return summary
	}
	joined := strings.Join(findings, "; ")
	if summary == "" {
		return "Blocking findings: " + joined
	}
	return summary + " | Blocking findings: " + joined
}

func collectMissingWorkflowRequirements(run *WorkflowRun, matchedDeliverable string, hasDeliverable bool) []string {
	var missing []string
	if !hasDeliverable {
		missing = append(missing, fmt.Sprintf("missing or empty deliverable file: %s", run.DeliverablePath))
	}

	if workflowRequiresProvenance(run.Kind) {
		provPath := resolveEffectiveProvenancePath(run, matchedDeliverable)
		if provPath != "" {
			if _, ok := readNonEmptyFileBounded(provPath, maxDeliverableInspectBytes); !ok {
				// Also check primary ProvenancePath if matchedDeliverable was paper-style.
				primaryOK := provPath != run.ProvenancePath && run.ProvenancePath != "" && fileIsNonEmpty(run.ProvenancePath)
				if !primaryOK {
					missing = append(missing, fmt.Sprintf("missing or empty provenance sidecar: %s", provPath))
				}
			}
		}
		if run.UsedMultiAgent {
			if !run.VerifierPassed {
				switch {
				case run.VerifierVerdict != nil && run.VerifierVerdict.Failed():
					missing = append(missing, fmt.Sprintf("required %s judge recorded verdict=fail (fix findings and re-run with verdict: true): %s", RoleFeynmanVerifier, formatFailedVerdictFeedback(run.VerifierVerdict)))
				case run.VerifierRan:
					missing = append(missing, fmt.Sprintf("required %s stage ended without a passing structured verdict: re-invoke %s via invoke_subagent (wait: true, verdict: true)", RoleFeynmanVerifier, RoleFeynmanVerifier))
				default:
					missing = append(missing, fmt.Sprintf("required multi-agent verification stage not passed: invoke %s via invoke_subagent (wait: true, verdict: true)", RoleFeynmanVerifier))
				}
			}
			if !run.ReviewerPassed {
				switch {
				case run.ReviewerVerdict != nil && run.ReviewerVerdict.Failed():
					missing = append(missing, fmt.Sprintf("required %s judge recorded verdict=fail (fix blocking findings and re-run with verdict: true; also re-run %s if edits add new citations or claims): %s", RoleFeynmanReviewer, RoleFeynmanVerifier, formatFailedVerdictFeedback(run.ReviewerVerdict)))
				case run.ReviewerRan:
					missing = append(missing, fmt.Sprintf("required %s stage ended without a passing structured verdict: re-invoke %s via invoke_subagent (wait: true, verdict: true)", RoleFeynmanReviewer, RoleFeynmanReviewer))
				default:
					missing = append(missing, fmt.Sprintf("required multi-agent review stage not passed: invoke %s via invoke_subagent (wait: true, verdict: true)", RoleFeynmanReviewer))
				}
			}
		}
	}
	return missing
}

func resolveEffectiveProvenancePath(run *WorkflowRun, matchedDeliverable string) string {
	if run.Kind == workflowDeepResearch && matchedDeliverable != "" && matchedDeliverable != run.DeliverablePath {
		if strings.HasSuffix(matchedDeliverable, ".md") {
			return strings.TrimSuffix(matchedDeliverable, ".md") + ".provenance.md"
		}
	}
	return run.ProvenancePath
}

func workflowRequiresProvenance(kind string) bool {
	switch kind {
	case workflowDeepResearch, workflowLit, workflowRecipe:
		return true
	default:
		return false
	}
}

func fileIsNonEmpty(path string) bool {
	_, ok := readNonEmptyFileBounded(path, maxDeliverableInspectBytes)
	return ok
}

func readNonEmptyFileBounded(path string, limit int64) (string, bool) {
	if strings.TrimSpace(path) == "" {
		return "", false
	}
	info, err := os.Stat(path)
	if err != nil || info.IsDir() || info.Size() == 0 {
		return "", false
	}
	f, err := os.Open(path)
	if err != nil {
		return "", false
	}
	defer func() { _ = f.Close() }()
	data, err := io.ReadAll(io.LimitReader(f, limit))
	if err != nil {
		return "", false
	}
	body := string(data)
	if strings.TrimSpace(body) == "" {
		return "", false
	}
	return body, true
}

func hasBlockedMarker(content string) bool {
	return blockedMarkerRe.MatchString(content)
}

func formatSettleGateNudge(run *WorkflowRun, nudgeNum, maxNudges int, missing []string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "[Feynman /%s completion gate - check %d/%d]\n", run.Kind, nudgeNum, maxNudges)
	b.WriteString("Do not settle yet. The active Feynman workflow is missing required outputs or verification stages:\n")
	for _, item := range missing {
		b.WriteString("- ")
		b.WriteString(item)
		b.WriteByte('\n')
	}
	b.WriteString("Complete the missing items now and write the final deliverable to disk. ")
	b.WriteString("Only if genuine tool, network, or anti-bot outages prevent completion, write the deliverable marked `Verification: BLOCKED` (or `Status: BLOCKED`) explaining the exact outage.")
	return b.String()
}

// assistantAskingForEnvironment checks whether the last assistant message in the settle context
// is asking the user to pick an execution environment for `/replicate`.
func assistantAskingForEnvironment(evt *extension.AgentBeforeSettleEvent) bool {
	if evt == nil {
		return false
	}
	text := lastAssistantText(evt.Context.LLMMessages)
	if text == "" {
		return false
	}
	lower := strings.ToLower(text)
	if strings.Contains(lower, "execution environment") || strings.Contains(lower, "environment selection") || strings.Contains(lower, "where to execute") || strings.Contains(lower, "which environment") {
		return true
	}
	if !strings.Contains(lower, "?") {
		return false
	}
	optionHits := 0
	for _, kw := range []string{"docker", "venv", "virtual environment", "remote", "modal", "runpod", "plan only", "local"} {
		if strings.Contains(lower, kw) {
			optionHits++
		}
	}
	return optionHits >= 2
}

func lastAssistantText(messages []ai.Message) string {
	for i := len(messages) - 1; i >= 0; i-- {
		am, ok := messages[i].(ai.AssistantMessage)
		if !ok {
			if ptr, ptrOK := messages[i].(*ai.AssistantMessage); ptrOK && ptr != nil {
				am = *ptr
			} else {
				continue
			}
		}
		var b strings.Builder
		for _, block := range am.Content {
			if tc, ok := block.(ai.TextContent); ok {
				b.WriteString(tc.Text)
				b.WriteByte('\n')
			}
		}
		return strings.TrimSpace(b.String())
	}
	return ""
}
