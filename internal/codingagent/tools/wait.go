package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/MichaelKinsy/PiG/agent"
	"github.com/MichaelKinsy/PiG/ai"
	"github.com/MichaelKinsy/PiG/internal/codingagent/jobs"
)

var (
	// WaitLadder defines the progressive wait durations for back-to-back empty waits.
	WaitLadder = [3]time.Duration{
		120 * time.Second,
		300 * time.Second,
		600 * time.Second,
	}
	waitLadderReset    = 60 * time.Second
	jobReportMsgWindow = 60 * time.Second
)

type waitIdleState struct {
	rung    int
	endedAt time.Time
	waited  time.Duration
	jobIDs  []string
	// owner is the hub agent ID the rung waited for ('Hardened wait' D7). It is recorded
	// for test clarity; the ladder itself is per WaitTool instance, i.e. per session.
	owner string
}

// WaitTool blocks until a background job finishes, wakes on user input, or times out along WaitLadder.
type WaitTool struct {
	BackgroundJobs *jobs.Manager

	// AgentID is the hub agent ID of the session this tool belongs to: "" for the root session, a subagent's instance ID otherwise.
	// µPi: S3 of 'Hardened wait' computes the per-call wait scope from it and registers it
	// as the waiter owner, so wakes and claims are audience-bound.
	AgentID string

	mu   sync.Mutex
	idle *waitIdleState
}

func (t *WaitTool) Name() string  { return "wait" }
func (t *WaitTool) Label() string { return "wait" }

func (t *WaitTool) Schema() ai.ToolSchema {
	return toolSchemaWithParameters(ai.ToolSchema{
		Name:        "wait",
		Description: "Wait for your own background bash jobs to end and get their report. Pass background job IDs (e.g., bg1) and/or subagent IDs (e.g., sub1) in on to wait on them too; root wait() without on only covers root's own bash jobs, and watching a subagent also covers its own background jobs.",
	}, `{"type":"object","properties":{"on":{"type":"array","items":{"type":"string"},"description":"Background job IDs (e.g., bg1) and/or subagent IDs (e.g., sub1) to wait on in addition to your own jobs. Watching a subagent also covers its own background jobs. An unknown ID is an error."}}}`, false)
}

func (t *WaitTool) ExecutionMode() agent.ToolExecutionMode { return agent.ToolModeParallel }

// waitAliasOrder defines deterministic alias precedence when normalizing wait targets to on.
var waitAliasOrder = []string{"id", "job_id", "job_ids", "ids"}

// prepareWaitArgumentsRaw normalizes aliases id/job_id/job_ids/ids -> on with deterministic
// precedence (preserving an existing "on" and deleting all alias keys) and coerces a single
// string value for on into a 1-element slice.
func prepareWaitArgumentsRaw(raw json.RawMessage) json.RawMessage {
	if len(raw) == 0 {
		return raw
	}
	var m map[string]json.RawMessage
	if err := json.Unmarshal(raw, &m); err != nil || m == nil {
		return raw
	}
	isJSONNull := func(r json.RawMessage) bool {
		return bytes.Equal(bytes.TrimSpace(r), []byte("null"))
	}
	changed := false
	onRaw, hasOn := m["on"]
	if hasOn && isJSONNull(onRaw) {
		hasOn = false
	}
	var foldKeys []string
	for k := range m {
		if k != "on" && strings.EqualFold(k, "on") {
			foldKeys = append(foldKeys, k)
		}
	}
	if len(foldKeys) > 1 {
		slices.Sort(foldKeys)
	}
	for _, k := range foldKeys {
		v := m[k]
		if !hasOn && !isJSONNull(v) {
			m["on"] = v
			hasOn = true
		}
		delete(m, k)
		changed = true
	}
	for _, alias := range waitAliasOrder {
		v, ok := m[alias]
		if !ok {
			continue
		}
		if !hasOn && !isJSONNull(v) {
			m["on"] = v
			hasOn = true
		}
		delete(m, alias)
		changed = true
	}
	if onRaw, ok := m["on"]; ok {
		trimmed := bytes.TrimSpace(onRaw)
		if len(trimmed) > 0 && trimmed[0] == '"' {
			var single string
			if err := json.Unmarshal(trimmed, &single); err == nil {
				if encoded, err := json.Marshal([]string{single}); err == nil {
					m["on"] = encoded
					changed = true
				}
			}
		}
	}
	if !changed {
		return raw
	}
	out, err := json.Marshal(m)
	if err != nil {
		return raw
	}
	return out
}

// PrepareArguments implements agent.ArgumentPreparer, normalizing id/job_id/job_ids/ids -> on
// and coercing a single string on target to a 1-element array.
func (t *WaitTool) PrepareArguments(raw json.RawMessage) (json.RawMessage, error) {
	return prepareWaitArgumentsRaw(raw), nil
}

// waitParams is the wait tool's input.
type waitParams struct {
	// On names hub job IDs and subagent IDs to wait on ('Hardened wait' D3).
	On []string `json:"on"`
}

func (t *WaitTool) Execute(ctx context.Context, _ string, rawParams json.RawMessage, _ agent.ToolUpdateCallback) (agent.AgentToolResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	mgr := t.BackgroundJobs

	var params waitParams
	if len(bytes.TrimSpace(rawParams)) > 0 {
		prepared := prepareWaitArgumentsRaw(rawParams)
		dec := json.NewDecoder(bytes.NewReader(prepared))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&params); err != nil {
			return waitToolError(fmt.Sprintf("wait: invalid params: %v", err)), nil
		}
		var trailing any
		if err := dec.Decode(&trailing); err != io.EOF {
			return waitToolError("wait: invalid params: unexpected trailing JSON data"), nil
		}
	}

	// µPi: 'Hardened wait' D3: the wait event set is computed fresh per call: the caller's
	// own live jobs, the on targets (a watched subagent transitively covers its own jobs),
	// plus the always-on interrupts (messages addressed to the owner, user-input wakes).
	var scope jobs.JobScope
	var scopeOrder, unknown []string
	if mgr != nil {
		scope, scopeOrder, unknown = computeWaitScope(mgr, t.AgentID, params.On)
	}

	t.mu.Lock()
	var streak *waitIdleState
	if t.idle != nil {
		held := time.Since(t.idle.endedAt) < waitLadderReset
		if !held && mgr != nil {
			// µPi: 'Hardened wait' D7: the ladder holds only against activity inside the
			// current call's scope, so unrelated jobs never advance or hold a rung.
			for _, j := range mgr.Running() {
				if scope[j.ID] && slices.Contains(t.idle.jobIDs, j.ID) {
					held = true
					break
				}
			}
		}
		if held {
			streak = t.idle
		}
		t.idle = nil
	}
	t.mu.Unlock()

	formatReport := func(ended []jobs.Job) agent.AgentToolResult {
		t.mu.Lock()
		t.idle = nil
		t.mu.Unlock()
		ids := make([]string, len(ended))
		var reportJobs []jobs.Job
		var msgBlocks []string
		for i, j := range ended {
			ids[i] = j.ID
			// µPi: 'Hardened wait' D6: hub messages addressed to this session and claimed
			// with the take are part of the report, not only the inbox delivery.
			for _, msg := range j.PendingAddressed {
				msgBlocks = append(msgBlocks, fmt.Sprintf("[Message from agent %s]:\n%s", msg.From, msg.Body))
			}
			// µPi: 'Hardened wait' M3 MAJOR-1: only jobs whose report this take actually
			// claimed render a report block. An addressed-only claim on a job whose report is
			// still pending for another audience must not surface it: the snapshot already
			// blanks PendingReport/Tail, and an unclaimed terminal job has no report to render.
			if j.ReportedBy != "" && (j.Status.IsTerminal() || j.PendingReport != "" || j.Tail != "") {
				reportJobs = append(reportJobs, j)
			}
		}
		text := ""
		if len(reportJobs) > 0 {
			text = jobs.FormatJobReport(reportJobs)
		}
		if len(msgBlocks) > 0 {
			if text != "" {
				text += "\n\n"
			}
			text += strings.Join(msgBlocks, "\n\n")
		}
		if text == "" {
			text = "Wait ended."
		}
		return agent.AgentToolResult{
			Content: []ai.ToolResultMessageContent{ai.TextContent{Text: text}},
			Details: map[string]any{"jobs": ids},
		}
	}

	formatNoRunning := func() (agent.AgentToolResult, error) {
		if mgr != nil {
			// µPi: close the race where the last running job finished between the initial TakeUnreported and len(Running()) == 0.
			if ended := mgr.TakeUnreported(jobs.ReportedWait); len(ended) > 0 {
				return formatReport(ended), nil
			}
			var messaged []jobs.Job
			for _, j := range mgr.List() {
				if j.ReportedBy == jobs.ReportedMessage && j.EndedAt != nil && time.Since(*j.EndedAt) < jobReportMsgWindow {
					messaged = append(messaged, j)
				}
			}
			if len(messaged) > 0 {
				named := make([]string, len(messaged))
				ids := make([]string, len(messaged))
				for i, j := range messaged {
					named[i] = fmt.Sprintf("%s (`%s`)", j.ID, j.Command)
					ids[i] = j.ID
				}
				var msg string
				if len(messaged) == 1 {
					msg = fmt.Sprintf("Nothing to wait for: none of your background jobs is running. The report of %s came as its own message just now.", strings.Join(named, ", "))
				} else {
					msg = fmt.Sprintf("Nothing to wait for: none of your background jobs is running. The reports of %s came as their own messages just now.", strings.Join(named, ", "))
				}
				return agent.AgentToolResult{
					Content: []ai.ToolResultMessageContent{ai.TextContent{Text: msg}},
					Details: map[string]any{"jobs": ids},
				}, nil
			}
		}
		// µPi: 'Hardened wait' M3 MINOR-3: owner-scoped wording. This message is the root
		// bare-wait path; root's own join excludes KindSubagent jobs (N4), so running
		// subagents must not make "no background job is running" false.
		return agent.AgentToolResult{
			Content: []ai.ToolResultMessageContent{ai.TextContent{Text: "Nothing to wait for: none of your background jobs is running. Subagents run in their own sessions: pass one to on to watch its work."}},
			Details: map[string]any{"jobs": []string{}},
		}, nil
	}

	// formatScopedNothing is the honest empty result for a scoped (non-root) waiter: root
	// keeps the legacy hub-wide fallback-sink path, a subagent never claims hub-wide.
	formatScopedNothing := func() (agent.AgentToolResult, error) {
		if t.AgentID == "" {
			return formatNoRunning()
		}
		return agent.AgentToolResult{
			Content: []ai.ToolResultMessageContent{ai.TextContent{Text: "Nothing to wait for: nothing in your wait scope is running or unreported."}},
			Details: map[string]any{"jobs": []string{}},
		}, nil
	}

	if mgr == nil {
		return formatNoRunning()
	}

	if len(unknown) > 0 {
		msg := fmt.Sprintf("wait: unknown job or subagent ID %s. Pass a known background job ID (e.g., bg1) or subagent ID (e.g., sub1).", strings.Join(unknown, ", "))
		for _, id := range unknown {
			if strings.HasPrefix(id, "pty") {
				msg += " (PTY sessions use write_stdin, not wait)"
				break
			}
		}
		return waitToolError(msg), nil
	}

	// µPi: 'Hardened wait' P1: never park on an empty event set. With nothing live in the
	// computed scope (and nothing addressed to the owner), the wait returns immediately.
	if !waitScopeHasEvents(mgr, t.AgentID, scope) {
		return formatScopedNothing()
	}

	// µPi: subscribe before checking TakeUnreported/Running so any job completion in the
	// TOCTOU window before WaitAndTakeUnreported registers its waiter signals sawEnd.
	// Only terminal transitions and parent reports signal sawEnd; plain non-terminal idle
	// updates precede NotifyParent and must not cancel the wait before NotifyParent runs.
	sawEnd := make(chan struct{}, 1)
	unsub := mgr.Subscribe(func(ev jobs.Event) {
		if ev.Type == "end" || (ev.Type == "update" && (ev.Job.PendingReport != "" || ev.Job.Status.IsTerminal())) {
			select {
			case sawEnd <- struct{}{}:
			default:
			}
		}
	})
	defer unsub()

	rung := 0
	if streak != nil {
		rung = min(streak.rung+1, len(WaitLadder)-1)
	}
	waitDur := WaitLadder[rung]
	deadline := time.Now().Add(waitDur)
	remaining := waitDur
	for {
		// µPi: atomically claim what this audience may take; a zero deadline never parks.
		if _, ended := mgr.WaitAndTakeUnreportedScoped(ctx, 0, jobs.ReportedWait, t.AgentID, scope); len(ended) > 0 {
			return formatReport(ended), nil
		}
		if len(waitAudienceRunning(mgr, t.AgentID, scope)) == 0 && !waitAudiencePending(mgr, t.AgentID, scope) {
			return formatScopedNothing()
		}
		if ctx.Err() != nil {
			return agent.AgentToolResult{}, errors.New("Wait aborted")
		}

		// µPi: cancel WaitAndTakeUnreported internally if sawEnd fired and everything the
		// waiter can act on was drained by another waiter or JobReporter.
		waitCtx, cancelWait := context.WithCancel(ctx)
		done := make(chan struct{})
		var wg sync.WaitGroup
		wg.Add(1)
		go func() {
			defer wg.Done()
			waitWatchStop(ctx, mgr, t.AgentID, scope, sawEnd, done, cancelWait)
		}()

		// µPi: atomically wait and claim unreported completions so JobReporter cannot steal them between WaitForEnd and TakeUnreported.
		outcome, ended := mgr.WaitAndTakeUnreportedScoped(waitCtx, remaining, jobs.ReportedWait, t.AgentID, scope)
		cancelWait()
		close(done)
		wg.Wait()

		if len(ended) > 0 {
			return formatReport(ended), nil
		}
		switch outcome {
		case jobs.OutcomeAborted:
			if ctx.Err() != nil {
				return agent.AgentToolResult{}, errors.New("Wait aborted")
			}
			// µPi: internal cancelWait fired because the audience drained; re-check state
			// in case a job ended, a new job started, or a message arrived concurrently.
			if _, ended := mgr.WaitAndTakeUnreportedScoped(ctx, 0, jobs.ReportedWait, t.AgentID, scope); len(ended) > 0 {
				return formatReport(ended), nil
			}
			if len(waitAudienceRunning(mgr, t.AgentID, scope)) == 0 && !waitAudiencePending(mgr, t.AgentID, scope) {
				return formatScopedNothing()
			}
			remaining = time.Until(deadline)
			if remaining > 0 {
				continue
			}
		case jobs.OutcomeWoken:
			// µPi: 'Hardened wait' M3 NIT-8: a woken wait with nothing claimed may have been
			// woken by user input or by a hub message another parallel waiter of the same
			// session already claimed; the text must not misattribute it to the user alone.
			return agent.AgentToolResult{
				Content: []ai.ToolResultMessageContent{ai.TextContent{Text: "Wait ended for an incoming message (user input or an agent message)."}},
				Details: map[string]any{"jobs": []string{}},
			}, nil
		case jobs.OutcomeEnded:
			// µPi: another concurrent waiter (parallel WaitTool or sleepUntilJobEnds) claimed the ended job first.
			// Exit cleanly if nothing this audience can act on remains (without advancing WaitLadder); otherwise keep waiting until deadline.
			if len(waitAudienceRunning(mgr, t.AgentID, scope)) == 0 && !waitAudiencePending(mgr, t.AgentID, scope) {
				return formatScopedNothing()
			}
			if ctx.Err() != nil {
				return agent.AgentToolResult{}, errors.New("Wait aborted")
			}
			remaining = time.Until(deadline)
			if remaining > 0 {
				continue
			}
		}
		break
	}

	// µPi: guard against the last job finishing or draining right at timeout so WaitTool
	// never advances WaitLadder or emits "Running: ." with zero running jobs.
	if _, ended := mgr.WaitAndTakeUnreportedScoped(ctx, 0, jobs.ReportedWait, t.AgentID, scope); len(ended) > 0 {
		return formatReport(ended), nil
	}
	running := waitAudienceRunning(mgr, t.AgentID, scope)
	if len(running) == 0 && !waitAudiencePending(mgr, t.AgentID, scope) {
		return formatScopedNothing()
	}
	if len(running) == 0 {
		// A scoped report became claimable in the race above; take it once more.
		if _, ended := mgr.WaitAndTakeUnreportedScoped(ctx, 0, jobs.ReportedWait, t.AgentID, scope); len(ended) > 0 {
			return formatReport(ended), nil
		}
	}

	var prevWaited time.Duration
	if streak != nil {
		prevWaited = streak.waited
	}
	waited := prevWaited + waitDur
	jobIDs := make([]string, len(running))
	for i, j := range running {
		jobIDs[i] = j.ID
	}
	t.mu.Lock()
	t.idle = &waitIdleState{
		rung:    rung,
		endedAt: time.Now(),
		waited:  waited,
		jobIDs:  jobIDs,
		owner:   t.AgentID,
	}
	t.mu.Unlock()

	// µPi: 'Hardened wait' D7: the timeout names the scope waited on and splits scoped jobs
	// still running from scoped jobs that already reported.
	msg := fmt.Sprintf("No background job ended within %d s.", int(waitDur/time.Second))
	if len(scopeOrder) > 0 {
		msg += " Waited on: " + strings.Join(scopeOrder, ", ") + "."
	}
	msg += fmt.Sprintf(" Running: %s.", mgr.DescribeRunningJobsWithLiveness(running, time.Now()))
	var reported []string
	for _, j := range mgr.List() {
		if !scope[j.ID] || !j.Status.IsTerminal() || j.ReportedBy == "" {
			continue
		}
		reported = append(reported, j.ID)
	}
	if len(reported) > 0 {
		msg += fmt.Sprintf(" Already reported: %s.", strings.Join(reported, ", "))
	}
	if rung >= 1 {
		msg += fmt.Sprintf("\n\nNothing ended after %d s of back-to-back waits. Waiting is not progress: go on with everything that does not need these jobs, and call wait again only when nothing else is left. Their reports come on their own.", int(waited.Round(time.Second)/time.Second))
	}
	return agent.AgentToolResult{
		Content: []ai.ToolResultMessageContent{ai.TextContent{Text: msg}},
		Details: map[string]any{"jobs": []string{}},
	}, nil
}

// waitToolError returns a tool-level error result; wait never parks on bad input.
func waitToolError(message string) agent.AgentToolResult {
	return agent.AgentToolResult{
		Content: []ai.ToolResultMessageContent{ai.TextContent{Text: message}},
		Details: map[string]any{},
		IsError: true,
	}
}

// waitJobLive reports whether a job still represents an event a scoped wait can act on: a
// non-terminal job, or an ended/unclaimed job with a report or pending report to claim.
func waitJobLive(j jobs.Job) bool {
	if j.PendingReport != "" || !j.Status.IsTerminal() {
		return true
	}
	return j.ReportedBy == ""
}

// computeWaitScope builds the per-call wait event set ('Hardened wait' D3): the caller's own
// live jobs, the on targets (hub job IDs and subagent IDs; a watched subagent transitively
// covers its own and descendant jobs), and the ordered ID list for timeout messages. Unknown
// on IDs are returned separately so Execute can fail the call. The map is fresh per call;
// jobs.Manager additionally copies it at waiter registration (F3), so no caller mutation can
// race a parked waiter.
func computeWaitScope(mgr *jobs.Manager, owner string, on []string) (scope jobs.JobScope, order, unknown []string) {
	scope = jobs.JobScope{}
	all := mgr.List()
	byID := make(map[string]jobs.Job, len(all))
	for _, j := range all {
		byID[j.ID] = j
	}
	add := func(id string) {
		if !scope[id] {
			scope[id] = true
			order = append(order, id)
		}
	}
	watched := map[string]bool{}
	for _, id := range on {
		id = strings.TrimSpace(id)
		if id == "" {
			continue
		}
		j, ok := byID[id]
		if !ok {
			unknown = append(unknown, id)
			continue
		}
		if j.EffectiveKind() == jobs.KindSubagent {
			watched[id] = true
		}
		add(id)
	}
	// Own live jobs. Root's own join filters by EffectiveKind ('Hardened wait' N4):
	// root-launched subagent jobs carry ParentID "" (hub addressing root is "root",
	// ownership root is ""), and are watched via on rather than counted as root's own
	// background jobs. A subagent owns every live job it spawned, including child subagents.
	for _, j := range all {
		if scope[j.ID] || j.ParentID != owner {
			continue
		}
		if owner == "" && j.EffectiveKind() == jobs.KindSubagent {
			continue
		}
		if !waitJobLive(j) {
			continue
		}
		add(j.ID)
	}
	// Watched subagents' own jobs, transitively through their descendant subagents. Dead
	// jobs are included as well: a report claimed during the wait must stay claimable.
	if len(watched) > 0 {
		parentOf := make(map[string]string, len(all))
		for _, j := range all {
			parentOf[j.ID] = j.ParentID
		}
		for _, j := range all {
			if scope[j.ID] {
				continue
			}
			seen := map[string]bool{}
			for p := j.ParentID; p != "" && !seen[p]; {
				seen[p] = true
				if watched[p] {
					add(j.ID)
					break
				}
				p = parentOf[p]
			}
		}
	}
	return scope, order, unknown
}

// waitScopeHasEvents reports whether the computed scope holds any event a wait can act on:
// a live scoped job, or (for a non-root owner) a hub message addressed to it. Root never
// claims addressed messages, so they do not make root's scope live.
func waitScopeHasEvents(mgr *jobs.Manager, owner string, scope jobs.JobScope) bool {
	all := mgr.List()
	for _, j := range all {
		if scope[j.ID] && waitJobLive(j) {
			return true
		}
	}
	if owner != "" {
		for _, j := range all {
			for _, msg := range j.PendingAddressed {
				if msg.To == owner {
					return true
				}
			}
		}
	}
	return false
}

// waitAudienceRunning returns the running jobs the waiter is woken by and can claim: hub-wide
// for root (the legacy fallback sink), scope plus own jobs for a scoped owner.
func waitAudienceRunning(mgr *jobs.Manager, owner string, scope jobs.JobScope) []jobs.Job {
	var out []jobs.Job
	for _, j := range mgr.Running() {
		if owner == "" || scope[j.ID] || j.ParentID == owner {
			out = append(out, j)
		}
	}
	return out
}

// waitAudiencePending reports whether any claimable report or addressed message remains for
// the audience: hub-wide for root, scoped plus addressed for a scoped owner.
func waitAudiencePending(mgr *jobs.Manager, owner string, scope jobs.JobScope) bool {
	all := mgr.List()
	for _, j := range all {
		if owner != "" && !scope[j.ID] && j.ParentID != owner {
			continue
		}
		if (j.Status.IsTerminal() && j.ReportedBy == "") || j.PendingReport != "" {
			return true
		}
	}
	if owner != "" {
		for _, j := range all {
			for _, msg := range j.PendingAddressed {
				if msg.To == owner {
					return true
				}
			}
		}
	}
	return false
}

// µPi: waitWatchStop observes job completion events via sawEnd and cancels waitCtx once
// nothing the waiter can act on remains, closing the TOCTOU window before
// WaitAndTakeUnreported registers its waiter in jobs.Manager. For root the check stays
// hub-wide (legacy); a scoped owner only cancels when its audience drains ('Hardened wait' D3).
func waitWatchStop(ctx context.Context, mgr *jobs.Manager, owner string, scope jobs.JobScope, sawEnd <-chan struct{}, done <-chan struct{}, cancelWait context.CancelFunc) {
	for {
		select {
		case <-done:
			return
		case <-ctx.Done():
			return
		case <-sawEnd:
			select {
			case <-done:
				return
			default:
			}
		}
		if len(waitAudienceRunning(mgr, owner, scope)) > 0 {
			continue
		}
		if !waitAudiencePending(mgr, owner, scope) {
			cancelWait()
			return
		}
		if waitPollDrain(ctx, mgr, owner, scope, sawEnd, done, cancelWait) {
			return
		}
	}
}

func waitPollDrain(ctx context.Context, mgr *jobs.Manager, owner string, scope jobs.JobScope, sawEnd <-chan struct{}, done <-chan struct{}, cancelWait context.CancelFunc) bool {
	ticker := time.NewTicker(5 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-done:
			return true
		case <-ctx.Done():
			return true
		case <-sawEnd:
			select {
			case <-done:
				return true
			default:
			}
		case <-ticker.C:
		}
		if len(waitAudienceRunning(mgr, owner, scope)) > 0 {
			return false
		}
		if !waitAudiencePending(mgr, owner, scope) {
			cancelWait()
			return true
		}
	}
}
