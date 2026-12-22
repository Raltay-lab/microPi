package e2e

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// ============================================================================
// Tier 3: Cross-Feature Combinations (Pairwise Interactions)
// ============================================================================

// TestAuditTier3_WorkflowSwitchingStopsPriorTeamworkAndSyncsTools guards F20/F28:
// switching directly from `/teamwork` to `/plan` stops the prior orchestrator
// and watchdog, swaps `team_task_list` for `plan_update`, and enforces `/plan`
// read-only guards.
func TestAuditTier3_WorkflowSwitchingStopsPriorTeamworkAndSyncsTools(t *testing.T) {
	env := auditNewEnv(t)
	auditWriteSettings(t, env, map[string]any{
		"workflows": map[string]any{
			"teamwork": map[string]any{
				"heartbeatSec": 1,
				"stallSec":     1,
			},
		},
	})

	orchStarted := make(chan struct{})
	var orchStartedOnce sync.Once
	orchCancelled := make(chan struct{})
	var orchCancelledOnce sync.Once
	var orchLaunches atomic.Int32
	var emittedPlanWrite atomic.Bool
	var emittedSubList atomic.Bool

	srv := auditNewLLMServerCtx(t, func(ctx context.Context, req CapturedRequest, _ int) auditTurn {
		if auditIsSubagentRequest(req, "orchestrator") {
			if len(req.Messages) <= 2 {
				orchLaunches.Add(1)
			}
			orchStartedOnce.Do(func() { close(orchStarted) })
			select {
			case <-ctx.Done():
				orchCancelledOnce.Do(func() { close(orchCancelled) })
				return auditTextTurn("ORCH_CANCELLED")
			case <-time.After(30 * time.Second):
				return auditTextTurn("ORCH_TIMEOUT")
			}
		}
		msg := allMessagesText(req)
		if strings.Contains(msg, "PROMPT_VERIFY_ORCH_STOPPED") && !emittedSubList.Swap(true) {
			return auditToolTurn("sw_list", "manage_subagents", map[string]any{"action": "list"})
		}
		if strings.Contains(msg, "redesign billing service") && !emittedPlanWrite.Swap(true) {
			return auditToolTurn("sw_write", "write", map[string]any{
				"path":    "blocked_after_switch.txt",
				"content": "nope",
			})
		}
		return auditTextTurn("ROOT_ACK")
	})
	auditAttachLLM(t, env, srv, 128000)

	sess := auditStartRPC(t, env, "--provider", "mock", "--model", "mock-coder")

	if err := sess.Prompt("/teamwork build billing service"); err != nil {
		t.Fatalf("prompt /teamwork: %v", err)
	}
	if _, err := sess.DriveUntilSettled(15*time.Second, nil); err != nil {
		t.Fatalf("settle /teamwork: %v", err)
	}

	// Wait until the asynchronous orchestrator actually launches before recording
	// the baseline count so a delayed initial launch is never mistaken for a restart.
	select {
	case <-orchStarted:
	case <-time.After(10 * time.Second):
		t.Fatalf("timed out waiting for /teamwork orchestrator to start")
	}
	launchesBeforeSwitch := orchLaunches.Load()
	if launchesBeforeSwitch != 1 {
		t.Fatalf("expected exactly 1 orchestrator launch before switching to /plan, got %d", launchesBeforeSwitch)
	}

	teamRootReqs := auditFindRequests(srv.Requests(), func(r CapturedRequest) bool {
		return !auditIsSubagentRequest(r, "")
	})
	if len(teamRootReqs) == 0 {
		t.Fatalf("expected root request in /teamwork")
	}
	auditAssertHasTools(t, teamRootReqs[len(teamRootReqs)-1], "team_task_list")
	auditAssertLacksTools(t, teamRootReqs[len(teamRootReqs)-1], "plan_update")

	// Switch directly to /plan without calling /teamwork stop first.
	if err := sess.Prompt("/plan redesign billing service"); err != nil {
		t.Fatalf("prompt /plan switch: %v", err)
	}
	evPlan, err := sess.DriveUntilSettled(15*time.Second, nil)
	if err != nil {
		t.Fatalf("settle /plan switch: %v", err)
	}

	allRootReqs := auditFindRequests(srv.Requests(), func(r CapturedRequest) bool {
		return !auditIsSubagentRequest(r, "")
	})
	planReq := allRootReqs[len(allRootReqs)-1]
	auditAssertHasTools(t, planReq, "plan_update")
	auditAssertLacksTools(t, planReq, "team_task_list")

	// /plan read-only guard must block write after switching.
	outW, isErrW, foundW := auditToolResultForID(evPlan, "sw_write")
	auditAssertBlockedByReadOnlyGuard(t, "sw_write", outW, isErrW, foundW)
	if env.FileExists("blocked_after_switch.txt") {
		t.Fatalf("write succeeded despite /plan mode after switching from /teamwork")
	}

	// Switching to /plan must cancel the running /teamwork orchestrator.
	select {
	case <-orchCancelled:
	case <-time.After(5 * time.Second):
		t.Fatalf("prior /teamwork orchestrator was not cancelled after switching to /plan")
	}

	// Wait deterministically for the cancelled orchestrator to reach terminal hub status.
	auditWaitForCondition(t, 5*time.Second, "prior orchestrator to reach terminal status in hub", func() bool {
		if err := sess.Prompt("/jobs"); err != nil {
			return false
		}
		evs, err := sess.DriveUntilSettled(5*time.Second, nil)
		if err != nil {
			return false
		}
		raw := auditEventsRaw(evs)
		return !strings.Contains(raw, "[running]") && !strings.Contains(raw, "[idle]")
	})

	// Query manage_subagents(action: "list") and fail fast if JSON is unparseable.
	if err := sess.PromptFollowUp("PROMPT_VERIFY_ORCH_STOPPED"); err != nil {
		t.Fatalf("prompt verify orch stopped: %v", err)
	}
	var listOut string
	var isErrL, foundL bool
	auditWaitForCondition(t, 15*time.Second, "sw_list tool result", func() bool {
		evs := sess.DrainFor(80*time.Millisecond, nil)
		if out, isErr, found := auditToolResultForID(evs, "sw_list"); found {
			listOut, isErrL, foundL = out, isErr, true
			return true
		}
		return false
	})
	if !foundL || isErrL {
		t.Fatalf("manage_subagents list failed: found=%v isErr=%v out=%q", foundL, isErrL, listOut)
	}
	var subs []struct {
		ID    string `json:"id"`
		Type  string `json:"type"`
		State string `json:"state"`
	}
	if err := json.Unmarshal([]byte(listOut), &subs); err != nil {
		t.Fatalf("parse manage_subagents list JSON: %v\nraw:\n%s", err, listOut)
	}
	for _, sub := range subs {
		if sub.Type == "orchestrator" && (sub.State == "running" || sub.State == "idle") {
			t.Fatalf("prior /teamwork orchestrator %s stayed active (%q) after switching to /plan", sub.ID, sub.State)
		}
	}

	// Wait past >2 watchdog ticks (heartbeatSec=1, stallSec=1) to verify watchdog stopped cleanly.
	_ = sess.DrainFor(2300*time.Millisecond, nil)
	if orchLaunches.Load() != launchesBeforeSwitch {
		t.Fatalf("watchdog restarted orchestrator after switching to /plan (before=%d, after=%d)",
			launchesBeforeSwitch, orchLaunches.Load())
	}
}

// TestAuditTier3_DeepPlusGoalSkipsIntermediateCritic guards F28:
// when /deep and /goal are both active, intermediate /goal continuation rounds
// do not trigger redundant challenger critic runs before the goal completes.
func TestAuditTier3_DeepPlusGoalSkipsIntermediateCritic(t *testing.T) {
	env := auditNewEnv(t)
	auditWriteSettings(t, env, map[string]any{
		"workflows": map[string]any{
			"goal": map[string]any{
				"maxRounds":        4,
				"runVerifierAgent": false,
			},
			"deep": map[string]any{
				"criticPass": true,
			},
		},
	})

	var criticCount atomic.Int32
	var criticCountWhenRound2Arrived atomic.Int32
	criticCountWhenRound2Arrived.Store(-1)

	rootQ := auditNewTurnQueue(
		auditTextTurn("FINAL_DONE"),
		// Round 1: define goal and stop without calling goal_complete -> triggers continuation Round 2.
		auditToolTurn("g_upd", "goal_update", map[string]any{
			"objective":       "Multi-round deep goal",
			"criteria":        []map[string]any{{"id": "c1", "text": "Finish in round 2", "done": false}},
			"verify_commands": []string{"true"},
		}),
		auditTextTurn("Round 1 intermediate progress."),
		// Round 2: complete the goal and settle.
		auditToolTurn("g_done", "goal_complete", map[string]any{
			"summary": "Completed in round 2",
		}),
		auditTextTurn("Goal finished cleanly."),
	)

	srv := auditNewLLMServer(t, func(req CapturedRequest, _ int) auditTurn {
		if auditIsSubagentRequest(req, "challenger") {
			criticCount.Add(1)
			return auditToolTurn("v_pass", "verdict", map[string]any{"decision": "pass", "summary": "No issues found."})
		}
		if strings.Contains(allMessagesText(req), "/goal continuation") {
			criticCountWhenRound2Arrived.Store(criticCount.Load())
		}
		return rootQ.Next()
	})
	auditAttachLLM(t, env, srv, 128000)

	sess := auditStartRPC(t, env, "--provider", "mock", "--model", "mock-coder")
	if err := sess.Prompt("/deep on"); err != nil {
		t.Fatalf("prompt /deep on: %v", err)
	}
	if _, err := sess.WaitForCommandResponse("prompt", 10*time.Second); err != nil {
		t.Fatalf("/deep on response: %v", err)
	}

	if err := sess.Prompt("/goal finish multi-round deep task"); err != nil {
		t.Fatalf("prompt /goal: %v", err)
	}
	if _, err := sess.DriveUntilSettled(20*time.Second, nil); err != nil {
		t.Fatalf("settle /deep + /goal: %v", err)
	}

	if got := criticCountWhenRound2Arrived.Load(); got != 0 {
		t.Fatalf("expected /deep critic to be skipped on intermediate /goal Round 1 continuation, got %d critic calls before Round 2", got)
	}
	if total := criticCount.Load(); total > 1 {
		t.Fatalf("expected at most 1 final critic call after goal completion, got %d", total)
	}
}

// TestAuditTier3_RemoteSwitchPlusPlanReadOnlyAndLocalChecks guards F06/F12/F20/F27:
// /remote connect -> /plan read-only checks (remote read allowed, remote write
// blocked, local tools omitted) -> /remote off + /plan exit -> local bash write
// triggers local jsonChecker diagnostics.
func TestAuditTier3_RemoteSwitchPlusPlanReadOnlyAndLocalChecks(t *testing.T) {
	env := auditNewEnv(t)
	auditInstallFakeSSH(t, env, auditFakeSSHOpts{FakeHome: env.RemoteDir})
	env.WriteRemoteFile("proj/spec.txt", "REMOTE_SPEC_OK\n")
	env.WriteFile("local_cfg.json", "{\"ok\": true}\n")
	env.Env["PI_CHECKS"] = "json"

	rootQ := auditNewTurnQueue(
		auditTextTurn("DONE"),
		// Turn during /remote + /plan: read remote file (allowed) and try write (blocked).
		auditToolsTurn(
			MockToolCall{ID: "rp_read", Name: "read", Arguments: `{"path":"spec.txt"}`},
			MockToolCall{ID: "rp_write", Name: "write", Arguments: `{"path":"remote_blocked.txt","content":"nope"}`},
		),
		auditTextTurn("Inspected remote read-only."),
		// Turn after /remote off + /plan exit: local bash write breaks local_cfg.json -> jsonChecker fires.
		auditToolTurn("loc_bash", "bash", map[string]any{
			"command": `echo '{"ok": broken}' > local_cfg.json`,
		}),
		auditTextTurn("Updated local_cfg.json."),
	)
	srv := auditNewLLMServer(t, func(req CapturedRequest, _ int) auditTurn {
		return rootQ.Next()
	})
	auditAttachLLM(t, env, srv, 128000)

	sess := auditStartRPC(t, env, "--tools", "+grep,+find,+ls", "--provider", "mock", "--model", "mock-coder")

	// Connect remote.
	if err := sess.Prompt("/remote fakehost:~/proj"); err != nil {
		t.Fatalf("prompt /remote: %v", err)
	}
	if _, err := sess.DriveUntilSettled(15*time.Second, nil); err != nil {
		t.Fatalf("settle /remote: %v", err)
	}

	// Enter /plan while remote is active.
	if err := sess.Prompt("/plan inspect remote spec"); err != nil {
		t.Fatalf("prompt /plan: %v", err)
	}
	evPlan, err := sess.DriveUntilSettled(15*time.Second, nil)
	if err != nil {
		t.Fatalf("settle /plan: %v", err)
	}

	readOut, isErrR, foundR := auditToolResultForID(evPlan, "rp_read")
	if !foundR || isErrR {
		t.Fatalf("remote read inside /plan should succeed; found=%v isErr=%v out=%q", foundR, isErrR, readOut)
	}
	assertContains(t, readOut, "REMOTE_SPEC_OK", "remote read in /plan")

	writeOut, isErrW, foundW := auditToolResultForID(evPlan, "rp_write")
	auditAssertBlockedByReadOnlyGuard(t, "rp_write", writeOut, isErrW, foundW)

	reqsAfterRemotePlan := srv.Requests()
	auditAssertLacksTools(t, reqsAfterRemotePlan[0], "grep", "find", "ls")
	auditAssertHasTools(t, reqsAfterRemotePlan[0], "plan_update")

	// Disconnect remote and exit /plan.
	if err := sess.Prompt("/remote off"); err != nil {
		t.Fatalf("prompt /remote off: %v", err)
	}
	if _, err := sess.DriveUntilSettled(15*time.Second, nil); err != nil {
		t.Fatalf("settle /remote off: %v", err)
	}
	if err := sess.Prompt("/plan exit"); err != nil {
		t.Fatalf("prompt /plan exit: %v", err)
	}
	if _, err := sess.WaitForCommandResponse("prompt", 10*time.Second); err != nil {
		t.Fatalf("/plan exit response: %v", err)
	}

	// Local turn: local tools restored, plan_update gone, bash write triggers jsonChecker.
	if err := sess.Prompt("update local_cfg.json via bash"); err != nil {
		t.Fatalf("prompt local turn: %v", err)
	}
	if _, err := sess.DriveUntilSettled(15*time.Second, nil); err != nil {
		t.Fatalf("settle local turn: %v", err)
	}

	reqs := srv.Requests()
	lastReq := reqs[len(reqs)-1]
	auditAssertHasTools(t, lastReq, "grep", "find", "ls")
	auditAssertLacksTools(t, lastReq, "plan_update")

	diagText := strings.ToLower(nonSystemMessagesText(lastReq))
	if !strings.Contains(diagText, "invalid character") && !strings.Contains(diagText, "new errors after your changes") {
		t.Fatalf("expected resumed local jsonChecker diagnostic after /remote off + bash write, got:\n%s", diagText)
	}
}

// TestAuditTier3_EarlyToolStartPlusPlanHooksAndJsonChecks guards F01/F02/F30:
// streaming early-started read-only tools execute cleanly alongside active
// builtin:workflows and builtin:mcp hooks, followed by edits verifying that
// jsonChecker skips tsconfig.app.json while still catching broken data.json.
func TestAuditTier3_EarlyToolStartPlusPlanHooksAndJsonChecks(t *testing.T) {
	env := auditNewEnv(t)
	env.Env["PI_CHECKS"] = "json"
	env.WriteFile("warmup.txt", "T3_WARMUP\n")
	env.WriteFile("src.txt", "EARLY_HOOK_CHECK_CONTENT\n")
	env.WriteFile("tsconfig.app.json", "{\n  // JSONC comment\n  \"compilerOptions\": { \"strict\": false }\n}\n")
	env.WriteFile("data.json", "{\"valid\": true}\n")

	probe := auditNewFIFOProbe(t, env.WorkDir, "t3_early_probe.fifo")

	q := auditNewTurnQueue(
		auditTextTurn("COMBO_DONE"),
		// Turn 1 (warmup): clears docsBundlePending() in print mode on a fresh home.
		auditToolTurn("t3_warmup", "read", map[string]any{"path": "warmup.txt"}),
		// Turn 2: prove read-only early tools actually start mid-stream alongside builtin:workflows/mcp hooks.
		auditTurn{
			StreamSteps: []auditStreamStep{
				{IsToolDelta: true, ToolCallIndex: 0, ToolCallID: "e_read", ToolCallName: "read", ToolCallArgsDelta: `{"path":"src.txt"}`},
				{DelayBefore: 20 * time.Millisecond, IsToolDelta: true, ToolCallIndex: 1, ToolCallID: "e_cat", ToolCallName: "bash", ToolCallArgsDelta: `{"command":"cat src.txt"}`},
				{
					DelayBefore:       20 * time.Millisecond,
					IsToolDelta:       true,
					ToolCallIndex:     2,
					ToolCallID:        "e_probe",
					ToolCallName:      "bash",
					ToolCallArgsDelta: `{"command":"head -n 1 t3_early_probe.fifo"}`,
					OnAfterStep: func(ctx context.Context) {
						probe.WaitMidStream(ctx, 2500*time.Millisecond, "T3_EARLY_FIFO_OK\n", "T3_LATE_FALLBACK\n")
					},
				},
			},
			FinishReason: "tool_calls",
		},
		auditToolTurn("ed_tsconfig", "edit", map[string]any{
			"path":    "tsconfig.app.json",
			"oldText": `"strict": false`,
			"newText": `"strict": true`,
		}),
		auditToolTurn("ed_data", "edit", map[string]any{
			"path":    "data.json",
			"oldText": `{"valid": true}`,
			"newText": `{"valid": broken}`,
		}),
		auditTextTurn("COMBO_DONE"),
	)
	srv := auditNewLLMServer(t, func(req CapturedRequest, _ int) auditTurn {
		return q.Next()
	})
	auditAttachLLM(t, env, srv, 128000)

	res, events := env.RunUPIJSON("-p", "--provider", "mock", "--model", "mock-coder", "read early then edit json configs")
	assertExitZero(t, res)

	if !probe.StartedMidStream.Load() {
		t.Fatalf("expected early tools to execute mid-stream with builtin:workflows/mcp hooks active (FIFO reader never connected before finish_reason)")
	}
	auditAssertPairedToolEvents(t, events)

	reqs := srv.Requests()
	if len(reqs) < 5 {
		t.Fatalf("expected >= 5 LLM requests, got %d", len(reqs))
	}
	earlyRes := strings.Join(toolResultMessages(reqs[2]), "\n")
	assertContains(t, earlyRes, "EARLY_HOOK_CHECK_CONTENT", "early tools delivered content")
	assertContains(t, earlyRes, "T3_EARLY_FIFO_OK", "early FIFO probe delivered mid-stream payload")
	assertNotContains(t, earlyRes, "T3_LATE_FALLBACK", "FIFO probe must not fall back to post-stream execution")

	assertNotContains(t, nonSystemMessagesText(reqs[3]), "New errors after your changes", "tsconfig.app.json must not emit jsonChecker error")

	// Also inspect end-of-run check-report messages to guarantee no delayed diagnostic
	// flagged tsconfig.app.json while data.json did trigger jsonChecker.
	sawDataDiag := false
	for _, m := range reqs[len(reqs)-1].Messages {
		if m.Role == "system" || m.Role == "developer" {
			continue
		}
		txt := m.ContentText()
		low := strings.ToLower(txt)
		if strings.Contains(txt, "New errors after your changes") || strings.Contains(low, "invalid character") {
			assertNotContains(t, txt, "tsconfig.app.json", "end-of-run check-report must not flag JSONC tsconfig.app.json")
			if strings.Contains(txt, "data.json") {
				sawDataDiag = true
			}
		}
	}
	if !sawDataDiag {
		t.Fatalf("expected end-of-run jsonChecker diagnostic for broken data.json, got:\n%s", nonSystemMessagesText(reqs[len(reqs)-1]))
	}
}

// TestAuditTier3_NativeGrepIgnoreNegationPlusDocsearchFreshness guards F13/F26/F31:
// in a >150-file git repo with `.gitignore` + `.ignore` `!dist/`, editing a Go
// file makes its newly added symbol immediately discoverable via `project_search`
// while `grep` and `find` see the `.ignore`-negated file under `dist/`.
func TestAuditTier3_NativeGrepIgnoreNegationPlusDocsearchFreshness(t *testing.T) {
	env := auditNewEnv(t)
	createManyFiles(t, env, 158)
	env.WriteFile(".gitignore", "dist/\n")
	env.WriteFile(".ignore", "!dist/\n")
	env.WriteFile("pkg/live_target.go", "package pkg\n\nfunc OldBeaconName() int { return 1 }\n")
	env.InitGitRepo()
	env.WriteFile("dist/negated_bundle.go", "package dist\n\nconst BundleHex = \"cafebabe9988\"\n")

	q := auditNewTurnQueue(
		auditTextTurn("SEARCH_FRESH_DONE"),
		auditToolTurn("ed_sym", "edit", map[string]any{
			"path":    "pkg/live_target.go",
			"oldText": "OldBeaconName",
			"newText": "FreshAuditSymbolXYZ99",
		}),
		// Model realistic LLM turnaround after ed_sym so NotifyFileChanged ->
		// MaybeRefreshAsync can finish its background rebuild before ps_fresh runs.
		// Without F26 nothing initiates a refresh during this delay, so the first
		// project_search still hits the stale base index and fails.
		auditTurn{
			Delay: 300 * time.Millisecond,
			ToolCalls: []MockToolCall{
				{ID: "g_neg", Name: "grep", Arguments: `{"pattern":"[0-9a-f]{8,16}"}`},
				{ID: "f_neg", Name: "find", Arguments: `{"pattern":"negated_bundle.go"}`},
				{ID: "ps_fresh", Name: "project_search", Arguments: `{"query":"FreshAuditSymbolXYZ99"}`},
			},
			FinishReason: "tool_calls",
		},
		auditTextTurn("SEARCH_FRESH_DONE"),
	)
	srv := auditNewLLMServer(t, func(req CapturedRequest, _ int) auditTurn {
		return q.Next()
	})
	auditAttachLLM(t, env, srv, 128000)

	res, events := env.RunUPIJSON("-p", "--tools", "+grep,+find", "--provider", "mock", "--model", "mock-coder", "edit symbol and verify grep find project_search")
	assertExitZero(t, res)

	grepOut, isErrG, foundG := auditToolResultForID(events, "g_neg")
	if !foundG || isErrG {
		t.Fatalf("grep failed: found=%v isErr=%v out=%q", foundG, isErrG, grepOut)
	}
	assertContains(t, grepOut, "negated_bundle.go", "grep found .ignore-negated file")
	assertContains(t, grepOut, "cafebabe9988", "grep matched {8,16} hex token")

	findOut, isErrF, foundF := auditToolResultForID(events, "f_neg")
	if !foundF || isErrF {
		t.Fatalf("find failed: found=%v isErr=%v out=%q", foundF, isErrF, findOut)
	}
	assertContains(t, findOut, "negated_bundle.go", "find found .ignore-negated file")

	psOut, isErrP, foundP := auditToolResultForID(events, "ps_fresh")
	if !foundP || isErrP {
		t.Fatalf("project_search failed: found=%v isErr=%v out=%q", foundP, isErrP, psOut)
	}
	assertContains(t, psOut, "live_target.go", "docsearch refreshed and found newly edited symbol")
}

// TestAuditTier3_GoalAutoCompactionReinjectsCriteria guards F11/F14:
// when low compaction.maxContextTokens triggers automatic compaction during a
// multi-round /goal loop, the post-compaction continuation turn re-injects
// acceptance criteria, verify_commands, and the goal.json artifact path even
// when the compaction summary omits them.
func TestAuditTier3_GoalAutoCompactionReinjectsCriteria(t *testing.T) {
	env := auditNewEnv(t)
	auditWriteSettings(t, env, map[string]any{
		"compaction": map[string]any{
			"enabled":          true,
			"maxContextTokens": 24000,
			"reserveTokens":    4000,
			"keepRecentTokens": 12000,
		},
		"workflows": map[string]any{
			"goal": map[string]any{
				"maxRounds":        5,
				"runVerifierAgent": false,
			},
		},
		"retry": map[string]any{"enabled": false},
	})

	// µPi (dc21161bf read dedup): repeated reads of ONE file return a dedup stub,
	// keeping projected context under the 24k threshold so auto-compaction never
	// fires. One distinct ~45KB file per read keeps every tool result a full payload
	// and pushes the projected total well past 24k.
	const goalBulkLine = "GOAL_COMPACTION_BULK_LINE_0123456789ABCD\n"
	for i := 0; i < 3; i++ {
		env.WriteFile(fmt.Sprintf("bulk_%d.txt", i), strings.Repeat(goalBulkLine, 1100))
	}

	var sawCompaction atomic.Bool
	var postCompactFullReq atomic.Value
	var postCompactContMsg atomic.Value

	rootQ := auditNewTurnQueue(
		auditTextTurn("GOAL_DONE"),
		auditToolTurn("gu_set", "goal_update", map[string]any{
			"objective": "Deliver compacted resilient goal",
			"criteria": []map[string]any{
				{"id": "crit-alpha", "text": "UNIQUE_CRITERION_TOKEN_888", "done": false},
			},
			"verify_commands": []string{"echo UNIQUE_VERIFY_CMD_999"},
		}),
		auditToolTurn("rb1", "read", map[string]any{"path": "bulk_0.txt"}),
		auditToolTurn("rb2", "read", map[string]any{"path": "bulk_1.txt"}),
		auditToolTurn("rb3", "read", map[string]any{"path": "bulk_2.txt"}),
		// End Round 1 without calling goal_complete so /goal emits a continuation turn.
		auditTextTurn("Finished round 1 investigation."),
		// Round 2 continuation completes the goal.
		auditToolTurn("gc_fin", "goal_complete", map[string]any{
			"summary": "All criteria verified after compaction",
		}),
		auditTextTurn("Goal completed after compaction."),
	)

	srv := auditNewLLMServer(t, func(req CapturedRequest, _ int) auditTurn {
		if auditIsCompactionRequest(req) {
			sawCompaction.Store(true)
			// Deliberately omit criteria/verify commands from the summary so only
			// /goal re-injection restores them on continuation.
			return auditTextTurn("Short summary of earlier reads only.")
		}
		if sawCompaction.Load() && strings.Contains(allMessagesText(req), "/goal continuation") {
			postCompactFullReq.Store(allMessagesText(req))
			postCompactContMsg.Store(auditMessagesAfterSubstring(req, "/goal continuation"))
		}
		return rootQ.Next()
	})
	auditAttachLLM(t, env, srv, 200000)

	sess := auditStartRPC(t, env, "--provider", "mock", "--model", "mock-coder")
	if err := sess.Prompt("/goal deliver compacted resilient goal"); err != nil {
		t.Fatalf("prompt /goal: %v", err)
	}
	if _, err := sess.DriveUntilSettled(25*time.Second, nil); err != nil {
		t.Fatalf("settle /goal auto-compaction: %v", err)
	}

	if !sawCompaction.Load() {
		t.Fatalf("expected auto-compaction to trigger under maxContextTokens=24000 during /goal")
	}
	fullText, _ := postCompactFullReq.Load().(string)
	contText, _ := postCompactContMsg.Load().(string)
	if fullText == "" || contText == "" {
		reqs := auditFindRequests(srv.Requests(), func(r CapturedRequest) bool {
			return !auditIsCompactionRequest(r) && !auditIsSubagentRequest(r, "")
		})
		for i := len(reqs) - 1; i >= 0; i-- {
			if after := auditMessagesAfterSubstring(reqs[i], "/goal continuation"); after != "" {
				fullText = allMessagesText(reqs[i])
				contText = after
				break
			}
		}
	}
	if contText == "" {
		t.Fatalf("expected post-compaction /goal continuation message in LLM requests")
	}
	assertContains(t, fullText, "Short summary of earlier reads only.", "compaction summary replaced earlier history")
	assertContains(t, contText, "UNIQUE_CRITERION_TOKEN_888", "post-compaction /goal continuation re-injects acceptance criteria")
	assertContains(t, contText, "UNIQUE_VERIFY_CMD_999", "post-compaction /goal continuation re-injects verify_commands")
	assertContains(t, contText, "goal.json", "post-compaction /goal continuation re-injects artifact path")
}
