package e2e

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// ============================================================================
// Tier 4: Real-World End-to-End Application Scenarios (Multi-Turn Journeys)
// ============================================================================

// TestAuditTier4_Scenario_GrillMeToPlanApprovalToPythonRuffFix exercises a
// complete multi-turn workflow:
// /grill-me interview -> /plan strict read-only (mutation blocked + plan_update)
// -> OnAgentSettled approval gate ("Execute now") -> edit tsconfig.app.json
// (JSONC ignored) + service.py (triggers ruff F401 without ty) -> fix F401 ->
// clean plan completion.
func TestAuditTier4_Scenario_GrillMeToPlanApprovalToPythonRuffFix(t *testing.T) {
	env := auditNewEnv(t)
	binDir := auditMakeIsolatedBinDir(t,
		[]string{"bash", "sh", "cat", "grep", "python3", "env"},
		map[string]string{
			"ruff": auditRuffShim("import unused_audit_mod", "F401", "`unused_audit_mod` imported but unused"),
		},
	)
	env.Env["PATH"] = binDir
	env.Env["PI_CHECKS"] = "python,json"

	env.WriteFile("ruff.toml", "lint.select = [\"F\"]\n")
	env.WriteFile("service.py", "def compute():\n    return 42\n")
	env.WriteFile("tsconfig.app.json", "{\n  // JSONC comment\n  \"compilerOptions\": { \"strict\": false }\n}\n")

	var sawRuffF401InPrompt atomic.Bool
	var sawFalseJsoncError atomic.Bool

	q := auditNewTurnQueue(
		auditTextTurn("SCENARIO_DONE"),
		// Phase 1 (/grill-me): ask final proceed question.
		auditToolTurn("gq1", "ask_question", map[string]any{
			"title": "Refactor Decisions Locked",
			"questions": []map[string]any{
				{
					"id":       "proceed",
					"question": "Decisions locked. How would you like to proceed?",
					"options": []map[string]any{
						{"label": "Create formal /plan", "recommended": true},
						{"label": "Execute now"},
						{"label": "Continue refining"},
					},
				},
			},
		}),
		auditTextTurn("Understood, ready for formal /plan."),
		// Phase 2 (/plan): try forbidden edit (must be blocked) and persist plan.
		auditToolsTurn(
			MockToolCall{ID: "plan_blk_edit", Name: "edit", Arguments: `{"path":"service.py","oldText":"return 42","newText":"return 999"}`},
			MockToolCall{ID: "plan_save", Name: "plan_update", Arguments: mustJSON(t, map[string]any{
				"title":    "Update service.py and tsconfig.app.json",
				"markdown": "# Refactor Plan\n1. Enable strict mode in tsconfig.app.json\n2. Update compute() in service.py",
				"steps":    []string{"Enable strict mode in tsconfig.app.json", "Update compute() in service.py"},
			})},
		),
		auditTextTurn("Plan drafted for approval."),
		// Phase 3 (Approved execution): edit tsconfig.app.json (valid JSONC) and
		// introduce unused import in service.py so ruff catches F401 without ty.
		auditToolsTurn(
			MockToolCall{ID: "exec_ts", Name: "edit", Arguments: `{"path":"tsconfig.app.json","oldText":"\"strict\": false","newText":"\"strict\": true"}`},
			MockToolCall{ID: "exec_py_1", Name: "edit", Arguments: `{"path":"service.py","oldText":"def compute():\n    return 42","newText":"import unused_audit_mod\n\ndef compute():\n    return 84"}`},
		),
		// Attempt to conclude so BackgroundChecks flushes ruff lint findings (TakeLintReport).
		auditTextTurn("Applied changes to tsconfig.app.json and service.py."),
		// Phase 4 (After ruff F401 report wakes agent): remove unused import and mark plan done.
		auditToolsTurn(
			MockToolCall{ID: "exec_py_fix", Name: "edit", Arguments: `{"path":"service.py","oldText":"import unused_audit_mod\n\ndef compute():","newText":"def compute():"}`},
			MockToolCall{ID: "plan_done", Name: "plan_update", Arguments: `{"completed_steps":[1,2]}`},
		),
		auditTextTurn("Fixed F401 lint finding and completed all steps."),
	)

	srv := auditNewLLMServer(t, func(req CapturedRequest, _ int) auditTurn {
		msgText := nonSystemMessagesText(req)
		if strings.Contains(msgText, "F401") && strings.Contains(msgText, "unused_audit_mod") {
			sawRuffF401InPrompt.Store(true)
		}
		if strings.Contains(msgText, "tsconfig.app.json") && strings.Contains(strings.ToLower(msgText), "invalid character") {
			sawFalseJsoncError.Store(true)
		}
		return q.Next()
	})
	auditAttachLLM(t, env, srv, 128000)

	sess := auditStartRPC(t, env, "--provider", "mock", "--model", "mock-coder")

	var sawPlanApproval atomic.Bool
	onUI := func(ev JSONEvent) map[string]any {
		method, _ := ev.Data["method"].(string)
		if method != "select" {
			return map[string]any{"cancelled": true}
		}
		rawOpts, _ := ev.Data["options"].([]any)
		for _, raw := range rawOpts {
			if s, ok := raw.(string); ok && strings.Contains(s, "Create formal /plan") {
				return map[string]any{"value": s}
			}
		}
		sawPlanApproval.Store(true)
		return auditUISelectOption(ev, "Execute now")
	}

	// Step 1: /grill-me interview.
	if err := sess.Prompt("/grill-me refactor compute service"); err != nil {
		t.Fatalf("prompt /grill-me: %v", err)
	}
	if _, err := sess.DriveUntilSettled(15*time.Second, onUI); err != nil {
		t.Fatalf("settle /grill-me: %v", err)
	}

	// Step 2: enter /plan -> draft -> OnAgentSettled approval -> Execute now -> ruff fix -> settle #2.
	if err := sess.Prompt("/plan update service.py and tsconfig.app.json"); err != nil {
		t.Fatalf("prompt /plan: %v", err)
	}
	planAndExecEvs, err := sess.DriveNSettles(2, 25*time.Second, onUI)
	if err != nil {
		t.Fatalf("drive /plan + approval + execution: %v\nevents:\n%s", err, auditEventsRaw(planAndExecEvs))
	}

	// Verify /plan blocked the early edit attempt.
	blkOut, blkErr, blkFound := auditToolResultForID(planAndExecEvs, "plan_blk_edit")
	if !blkFound || !blkErr {
		t.Fatalf("expected edit to be blocked during /plan; found=%v isErr=%v out=%q", blkFound, blkErr, blkOut)
	}
	if !sawPlanApproval.Load() {
		t.Fatalf("expected /plan approval select dialog on OnAgentSettled")
	}
	assertNotContains(t, strings.ToLower(auditEventsRaw(planAndExecEvs)+sess.Stderr()), "already processing", "no errAgentAlreadyProcessing on plan approval")

	if !sawRuffF401InPrompt.Load() {
		t.Fatalf("expected pythonChecker to run ruff without ty and report F401 to the model")
	}
	if sawFalseJsoncError.Load() {
		t.Fatalf("jsonChecker must not report false JSON syntax error on JSONC tsconfig.app.json")
	}

	finalPy := env.ReadFile("service.py")
	assertContains(t, finalPy, "return 84", "service.py updated")
	assertNotContains(t, finalPy, "unused_audit_mod", "F401 unused import cleaned up")
	assertContains(t, env.ReadFile("tsconfig.app.json"), `"strict": true`, "tsconfig.app.json updated")
}

// TestAuditTier4_Scenario_TeamworkParallelWorktreesDirtyRootAndVerifiedMerge
// exercises a full 3-tier /teamwork journey in a git repository:
// /teamwork -> team_task_create -> 2 parallel worktree workers under
// <agentDir>/worktrees/<sessionID>/ -> dirty-root merge refusal -> root cleaned
// -> independent verifier running inside each worktree -> clean verified squash
// merges -> clean root and completed task board.
func TestAuditTier4_Scenario_TeamworkParallelWorktreesDirtyRootAndVerifiedMerge(t *testing.T) {
	env := auditNewEnv(t)
	env.WriteFile("mod_a.txt", "a_v1\n")
	env.WriteFile("mod_b.txt", "b_v1\n")
	env.WriteFile("notes.txt", "notes_v1\n")
	env.InitGitRepo()

	sessionID := "audit-t4-teamwork"
	wantWTRoot := filepath.Join(env.AgentDir, "worktrees", sessionID)

	// Concurrency barrier proving both implementer worktrees execute simultaneously.
	barrier := auditNewConcurrencyBarrier(2)

	doneCh := make(chan struct{})
	var closeDoneOnce sync.Once
	closeDone := func() {
		closeDoneOnce.Do(func() { close(doneCh) })
	}
	dirtyReady := make(chan struct{})
	dirtySet := make(chan struct{})
	cleanReady := make(chan struct{})
	cleanDone := make(chan struct{})
	orchFinished := make(chan struct{})
	bgErrCh := make(chan error, 1)

	var dirtyMergeOut atomic.Value
	var modAAfterDirty atomic.Value
	var notesAfterDirty atomic.Value
	var untrackedAfterDirty atomic.Value
	var verifierCWDsMu sync.Mutex
	var verifierCWDs []string
	var workerAWT atomic.Value
	var workerBWT atomic.Value
	var workerIDsMu sync.Mutex
	var workerIDs []string
	var orchStep atomic.Int32

	workerAQ := auditNewTurnQueue(
		auditTextTurn("WORKER_A_DONE"),
		auditToolTurn("wa_edit", "edit", map[string]any{
			"path":    "mod_a.txt",
			"oldText": "a_v1",
			"newText": "a_v2",
		}),
		auditTextTurn("Updated mod_a.txt to a_v2."),
	)
	workerBQ := auditNewTurnQueue(
		auditTextTurn("WORKER_B_DONE"),
		auditToolTurn("wb_edit", "edit", map[string]any{
			"path":    "mod_b.txt",
			"oldText": "b_v1",
			"newText": "b_v2",
		}),
		auditTextTurn("Updated mod_b.txt to b_v2."),
	)
	var workerACall atomic.Int32
	var workerBCall atomic.Int32
	var verifierTurns sync.Map

	srv := auditNewLLMServerCtx(t, func(ctx context.Context, req CapturedRequest, _ int) auditTurn {
		msg := allMessagesText(req)

		if auditIsSubagentRequest(req, "implementer") {
			if strings.Contains(msg, "TASK_MOD_A") {
				if workerACall.Add(1) == 1 {
					workerAWT.Store(req.SystemPrompt)
					_ = barrier.Wait(ctx, 5*time.Second)
				}
				return workerAQ.Next()
			}
			if strings.Contains(msg, "TASK_MOD_B") {
				if workerBCall.Add(1) == 1 {
					workerBWT.Store(req.SystemPrompt)
					_ = barrier.Wait(ctx, 5*time.Second)
				}
				return workerBQ.Next()
			}
		}

		if auditIsSubagentRequest(req, "verifier") {
			// Run `pwd` inside the verifier subagent to prove its CWD is the worktree path.
			key := req.SystemPrompt
			if _, seen := verifierTurns.LoadOrStore(key, true); !seen {
				return auditToolTurn("v_pwd", "bash", map[string]any{"command": "pwd"})
			}
			pwdOut := strings.Join(toolResultMessages(req), "\n")
			verifierCWDsMu.Lock()
			verifierCWDs = append(verifierCWDs, strings.TrimSpace(pwdOut))
			verifierCWDsMu.Unlock()
			return auditToolTurn("v_pass", "verdict", map[string]any{"decision": "pass", "summary": "Checked worktree changes cleanly."})
		}

		if auditIsSubagentRequest(req, "orchestrator") {
			switch orchStep.Add(1) {
			case 1:
				return auditToolTurn("o_tasks", "team_task_create", map[string]any{
					"tasks": []map[string]any{
						{"title": "Update mod_a", "role": "implementer"},
						{"title": "Update mod_b", "role": "implementer"},
					},
				})
			case 2:
				return auditToolTurn("o_spawn", "invoke_subagent", map[string]any{
					"wait": true,
					"subagents": []map[string]any{
						{"type_name": "implementer", "role": "Worker A", "prompt": "TASK_MOD_A: edit mod_a.txt", "workspace": "worktree"},
						{"type_name": "implementer", "role": "Worker B", "prompt": "TASK_MOD_B: edit mod_b.txt", "workspace": "worktree"},
					},
				})
			case 3:
				ids := auditExtractSubagentIDs(toolResultMessages(req))
				if len(ids) < 2 {
					ids = []string{"sub2", "sub3"}
				}
				workerIDsMu.Lock()
				workerIDs = ids
				firstID := workerIDs[0]
				workerIDsMu.Unlock()
				// Let test dirty unrelated files on root repo before first merge attempt.
				close(dirtyReady)
				select {
				case <-dirtySet:
				case <-doneCh:
					return auditTextTurn("ABORTED")
				case <-ctx.Done():
					return auditTextTurn("ABORTED")
				}
				return auditToolTurn("o_merge_dirty", "team_merge_worktree", map[string]any{
					"subagent_id":    firstID,
					"task_id":        "T1",
					"commit_message": "merge A while dirty",
				})
			case 4:
				dirtyMergeOut.Store(auditLastToolResult(req))
				workerIDsMu.Lock()
				firstID := workerIDs[0]
				workerIDsMu.Unlock()
				// Let test snapshot preservation and clean root repo before verified merges.
				close(cleanReady)
				select {
				case <-cleanDone:
				case <-doneCh:
					return auditTextTurn("ABORTED")
				case <-ctx.Done():
					return auditTextTurn("ABORTED")
				}
				return auditToolTurn("o_merge_a", "team_merge_worktree", map[string]any{
					"subagent_id":    firstID,
					"task_id":        "T1",
					"commit_message": "merge mod_a verified",
				})
			case 5:
				workerIDsMu.Lock()
				secondID := workerIDs[1]
				workerIDsMu.Unlock()
				return auditToolTurn("o_merge_b", "team_merge_worktree", map[string]any{
					"subagent_id":    secondID,
					"task_id":        "T2",
					"commit_message": "merge mod_b verified",
				})
			default:
				select {
				case <-orchFinished:
				default:
					close(orchFinished)
				}
				return auditTextTurn("All tasks verified and squash-merged.")
			}
		}

		return auditTextTurn("SENTINEL_ACK")
	})
	defer closeDone()
	auditAttachLLM(t, env, srv, 128000)

	sess := auditStartRPC(t, env, "--session-id", sessionID, "--provider", "mock", "--model", "mock-coder")

	go func() {
		select {
		case <-dirtyReady:
		case <-doneCh:
			return
		}
		if err := os.WriteFile(filepath.Join(env.WorkDir, "dirty_root_file.txt"), []byte("UNTRACKED_PROTECTED\n"), 0o644); err != nil {
			bgErrCh <- err
			close(dirtySet)
			return
		}
		if err := os.WriteFile(filepath.Join(env.WorkDir, "notes.txt"), []byte("NOTES_DIRTY_UNCOMMITTED\n"), 0o644); err != nil {
			bgErrCh <- err
			close(dirtySet)
			return
		}
		close(dirtySet)

		select {
		case <-cleanReady:
		case <-doneCh:
			return
		}
		if b, err := os.ReadFile(filepath.Join(env.WorkDir, "mod_a.txt")); err == nil {
			modAAfterDirty.Store(string(b))
		}
		if b, err := os.ReadFile(filepath.Join(env.WorkDir, "notes.txt")); err == nil {
			notesAfterDirty.Store(string(b))
		}
		if b, err := os.ReadFile(filepath.Join(env.WorkDir, "dirty_root_file.txt")); err == nil {
			untrackedAfterDirty.Store(string(b))
		}
		_ = os.Remove(filepath.Join(env.WorkDir, "dirty_root_file.txt"))
		if err := os.WriteFile(filepath.Join(env.WorkDir, "notes.txt"), []byte("notes_v1\n"), 0o644); err != nil {
			bgErrCh <- err
		}
		close(cleanDone)
	}()

	if err := sess.Prompt("/teamwork update mod_a and mod_b in parallel"); err != nil {
		t.Fatalf("prompt /teamwork: %v", err)
	}
	if _, err := sess.DriveUntilSettled(20*time.Second, nil); err != nil {
		t.Fatalf("settle sentinel start: %v", err)
	}

	select {
	case <-orchFinished:
	case <-time.After(25 * time.Second):
		t.Fatalf("timed out waiting for orchestrator to complete verified merges; stderr:\n%s", sess.Stderr())
	}
	_ = sess.DrainFor(400*time.Millisecond, nil)

	select {
	case err := <-bgErrCh:
		t.Fatalf("background dirty-file helper failed: %v", err)
	default:
	}

	if !barrier.Proved() {
		t.Fatalf("expected both worktree workers to run simultaneously (inFlight never reached 2 concurrently)")
	}

	sysA, _ := workerAWT.Load().(string)
	sysB, _ := workerBWT.Load().(string)
	assertContains(t, sysA, wantWTRoot, "Worker A worktree under <agentDir>/worktrees/<sessionID>")
	assertContains(t, sysB, wantWTRoot, "Worker B worktree under <agentDir>/worktrees/<sessionID>")
	if sysA == sysB {
		t.Fatalf("expected Worker A and Worker B to receive distinct worktree branch identities")
	}

	dirtyMsg, _ := dirtyMergeOut.Load().(string)
	assertNotContains(t, dirtyMsg, "Squash-merged branch", "dirty root must refuse merge")
	lowerDirty := strings.ToLower(dirtyMsg)
	if !strings.Contains(lowerDirty, "dirty") &&
		!strings.Contains(lowerDirty, "uncommitted") &&
		!strings.Contains(lowerDirty, "clean") &&
		!strings.Contains(lowerDirty, "working tree") {
		t.Fatalf("expected dirty root to block team_merge_worktree, got:\n%s", dirtyMsg)
	}
	if got, _ := modAAfterDirty.Load().(string); got != "a_v1\n" {
		t.Fatalf("refused dirty merge must not alter mod_a.txt; got %q, want %q", got, "a_v1\n")
	}
	if got, _ := notesAfterDirty.Load().(string); got != "NOTES_DIRTY_UNCOMMITTED\n" {
		t.Fatalf("refused dirty merge must preserve dirty tracked notes.txt; got %q", got)
	}
	if got, _ := untrackedAfterDirty.Load().(string); got != "UNTRACKED_PROTECTED\n" {
		t.Fatalf("refused dirty merge must preserve untracked dirty_root_file.txt; got %q", got)
	}

	// Verify independent verifier executed inside the isolated worktrees.
	verifierCWDsMu.Lock()
	cwds := append([]string(nil), verifierCWDs...)
	verifierCWDsMu.Unlock()
	if len(cwds) < 2 {
		t.Fatalf("expected >= 2 verifier runs (one per worktree merge), got %d: %v", len(cwds), cwds)
	}
	resolvedWTRoot := wantWTRoot
	if eval, err := filepath.EvalSymlinks(wantWTRoot); err == nil {
		resolvedWTRoot = eval
	}
	for i, cwd := range cwds {
		if !strings.Contains(cwd, wantWTRoot) && !strings.Contains(cwd, resolvedWTRoot) {
			t.Fatalf("verifier %d expected CWD under %q (or %q), got %q", i+1, wantWTRoot, resolvedWTRoot, cwd)
		}
	}

	// Verify both edits landed cleanly on main and task board marked T1 & T2 done.
	assertContains(t, env.ReadFile("mod_a.txt"), "a_v2", "mod_a merged to root")
	assertContains(t, env.ReadFile("mod_b.txt"), "b_v2", "mod_b merged to root")
	if st := auditGitStatusPorcelain(t, env.WorkDir); st != "" {
		t.Fatalf("expected clean root working tree after verified merges, got:\n%s", st)
	}

	boardPath := filepath.Join(env.AgentDir, "artifacts", sessionID, "team-board.json")
	rawBoard, err := os.ReadFile(boardPath)
	if err != nil {
		t.Fatalf("read team-board.json: %v", err)
	}
	var board struct {
		Tasks []struct {
			ID     string `json:"id"`
			Status string `json:"status"`
		} `json:"tasks"`
	}
	if err := json.Unmarshal(rawBoard, &board); err != nil {
		t.Fatalf("parse team-board.json: %v", err)
	}
	doneCount := 0
	for _, tk := range board.Tasks {
		if tk.Status == "done" {
			doneCount++
		}
	}
	if doneCount < 2 {
		t.Fatalf("expected at least 2 tasks marked done in team-board.json, got %d (%s)", doneCount, string(rawBoard))
	}
}

// TestAuditTier4_Scenario_RemoteEditReturnLocalAndSubagentErrorRecovery
// exercises a multi-turn session spanning:
// mid-session /remote with SSH stderr banner -> clean remote read & edit with
// local tools omitted -> /remote off restoring local tools -> parallel
// invoke_subagent(wait: true) where one subagent hits HTTP 500 and a CRLF custom
// role succeeds -> local error recovery write.
func TestAuditTier4_Scenario_RemoteEditReturnLocalAndSubagentErrorRecovery(t *testing.T) {
	env := auditNewEnv(t)
	auditWriteSettings(t, env, map[string]any{
		"retry": map[string]any{"enabled": false},
	})
	auditInstallFakeSSH(t, env, auditFakeSSHOpts{
		FakeHome:     env.RemoteDir,
		StderrBanner: "Warning: Permanently added 'devbox' (ED25519) to the list of known hosts.",
	})
	env.WriteRemoteFile("proj/config.txt", "REMOTE_V1\n")
	env.WriteFile("local_note.txt", "LOCAL_V1\n")
	auditWriteProjectRole(t, env, "recovery-scout.md",
		"---\r\nname: recovery-scout\r\ndescription: CRLF Recovery Scout\r\n---\r\nYou are RECOVERY_SCOUT_CRLF_PROMPT.\r\n")

	var crlfPromptSeen atomic.Value

	rootQ := auditNewTurnQueue(
		auditTextTurn("SCENARIO_REMOTE_RECOVERY_DONE"),
		// Turn 1 (remote active): read and edit remote config.txt.
		auditToolTurn("rem_read", "read", map[string]any{"path": "config.txt"}),
		auditToolTurn("rem_edit", "edit", map[string]any{
			"path":    "config.txt",
			"oldText": "REMOTE_V1",
			"newText": "REMOTE_V2",
		}),
		auditTextTurn("Remote config updated cleanly."),
		// Turn 2 (back local): launch parallel wait:true batch with 1 failing (HTTP 500)
		// and 1 CRLF custom role succeeding, then write a local recovery note.
		auditToolTurn("par_recover", "invoke_subagent", map[string]any{
			"wait": true,
			"subagents": []map[string]any{
				{"type_name": "research", "role": "Failing Scout", "prompt": "TRIGGER_500_FAIL"},
				{"type_name": "recovery-scout", "role": "CRLF Recovery", "prompt": "RUN_CRLF_RECOVERY"},
			},
		}),
		auditToolTurn("loc_write", "write", map[string]any{
			"path":    "recovery_summary.txt",
			"content": "RECOVERED_LOCALLY_OK\n",
		}),
		auditTextTurn("Recovered cleanly after partial subagent failure."),
	)

	srv := auditNewLLMServer(t, func(req CapturedRequest, _ int) auditTurn {
		msg := allMessagesText(req)
		if auditIsSubagentRequest(req, "research") && strings.Contains(msg, "TRIGGER_500_FAIL") {
			return auditErrorTurn(500, "remote provider 500 failure")
		}
		if auditIsSubagentRequest(req, "recovery-scout") || strings.Contains(msg, "RUN_CRLF_RECOVERY") {
			crlfPromptSeen.Store(req.SystemPrompt)
			return auditTextTurn("CRLF_SCOUT_RECOVERY_RESULT")
		}
		return rootQ.Next()
	})
	auditAttachLLM(t, env, srv, 128000)

	sess := auditStartRPC(t, env, "--tools", "+grep,+find,+ls", "--provider", "mock", "--model", "mock-coder")

	// Connect mid-session remote with tilde path.
	if err := sess.Prompt("/remote devbox:~/proj"); err != nil {
		t.Fatalf("prompt /remote: %v", err)
	}
	if _, err := sess.DriveUntilSettled(15*time.Second, nil); err != nil {
		t.Fatalf("settle /remote: %v", err)
	}

	// Remote read & edit turn.
	if err := sess.Prompt("read and edit remote config.txt"); err != nil {
		t.Fatalf("prompt remote edit: %v", err)
	}
	evRem, err := sess.DriveUntilSettled(15*time.Second, nil)
	if err != nil {
		t.Fatalf("settle remote edit: %v", err)
	}
	remReadOut, isErrR, foundR := auditToolResultForID(evRem, "rem_read")
	if !foundR || isErrR {
		t.Fatalf("remote read failed: found=%v isErr=%v out=%q", foundR, isErrR, remReadOut)
	}
	assertContains(t, remReadOut, "REMOTE_V1", "remote read content")
	assertNotContains(t, remReadOut, "Permanently added", "stderr banner excluded from remote read")
	if got := env.ReadRemoteFile("proj/config.txt"); got != "REMOTE_V2\n" {
		t.Fatalf("remote config.txt after edit = %q, want REMOTE_V2\\n", got)
	}

	// Verify local tools were omitted during remote turn.
	rootReqs := auditFindRequests(srv.Requests(), func(r CapturedRequest) bool {
		return !auditIsSubagentRequest(r, "")
	})
	auditAssertLacksTools(t, rootReqs[0], "grep", "find", "ls")

	// Return to local mode.
	if err := sess.Prompt("/remote off"); err != nil {
		t.Fatalf("prompt /remote off: %v", err)
	}
	if _, err := sess.DriveUntilSettled(15*time.Second, nil); err != nil {
		t.Fatalf("settle /remote off: %v", err)
	}

	// Local turn with parallel subagents (1 HTTP 500 + 1 CRLF role) + local write recovery.
	if err := sess.Prompt("run parallel subagents and write local summary"); err != nil {
		t.Fatalf("prompt local recovery: %v", err)
	}
	evLoc, err := sess.DriveUntilSettled(20*time.Second, nil)
	if err != nil {
		t.Fatalf("settle local recovery: %v", err)
	}

	// Verify local tools restored on post-/remote-off request.
	rootReqs = auditFindRequests(srv.Requests(), func(r CapturedRequest) bool {
		return !auditIsSubagentRequest(r, "")
	})
	auditAssertHasTools(t, rootReqs[len(rootReqs)-1], "grep", "find", "ls")

	crlfSys, _ := crlfPromptSeen.Load().(string)
	assertContains(t, crlfSys, "RECOVERY_SCOUT_CRLF_PROMPT", "CRLF role parsed cleanly")

	batchOut, isErrB, foundB := auditToolResultForID(evLoc, "par_recover")
	if !foundB || isErrB {
		t.Fatalf("parallel subagent batch should return combined results without hanging; found=%v isErr=%v out=%q", foundB, isErrB, batchOut)
	}
	assertContains(t, strings.ToLower(batchOut), "500", "failing subagent HTTP 500 propagated in batch result")
	assertContains(t, batchOut, "CRLF_SCOUT_RECOVERY_RESULT", "succeeding CRLF subagent result preserved")
	assertContains(t, env.ReadFile("recovery_summary.txt"), "RECOVERED_LOCALLY_OK", "local recovery write succeeded")
}
