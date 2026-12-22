package e2e

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// ============================================================================
// Tier 1: Feature Coverage (Isolated Happy-Path Equivalence Classes)
// ============================================================================

// TestAuditTier1_EarlyToolStartParallelReadOnlyAndPairedEvents guards F01/F02:
// streaming read-only tool calls in a real session (with builtin:workflows and
// builtin:mcp active) execute mid-stream before finish_reason (proved via POSIX
// FIFO probes for both a pure ToolModeParallel read batch and a read-only bash
// batch) without hanging the UI and emit paired tool_execution_start and
// tool_execution_end events for every toolCallId.
func TestAuditTier1_EarlyToolStartParallelReadOnlyAndPairedEvents(t *testing.T) {
	env := auditNewEnv(t)
	env.WriteFile("warmup.txt", "WARMUP_DOCS_BUNDLE\n")
	env.WriteFile("alpha.txt", "ALPHA_EARLY_CONTENT\n")
	env.WriteFile("beta.txt", "BETA_EARLY_CONTENT\n")

	parallelProbe := auditNewFIFOProbe(t, env.WorkDir, "early_parallel_probe.fifo")
	bashProbe := auditNewFIFOProbe(t, env.WorkDir, "early_bash_probe.fifo")

	q := auditNewTurnQueue(
		auditTextTurn("EARLY_DONE"),
		// Turn 1 (warmup): clears docsBundlePending() in print mode on a fresh home.
		auditToolTurn("tc_warmup", "read", map[string]any{"path": "warmup.txt"}),
		// Turn 2: pure ToolModeParallel read batch exercising executeToolCallsParallel early start.
		auditTurn{
			StreamSteps: []auditStreamStep{
				{IsToolDelta: true, ToolCallIndex: 0, ToolCallID: "tc_early_1", ToolCallName: "read", ToolCallArgsDelta: `{"pa`},
				{DelayBefore: 20 * time.Millisecond, IsToolDelta: true, ToolCallIndex: 0, ToolCallArgsDelta: `th":"alpha.txt"}`},
				{
					DelayBefore:       20 * time.Millisecond,
					IsToolDelta:       true,
					ToolCallIndex:     1,
					ToolCallID:        "tc_early_probe",
					ToolCallName:      "read",
					ToolCallArgsDelta: `{"path":"early_parallel_probe.fifo"}`,
					OnAfterStep: func(ctx context.Context) {
						parallelProbe.WaitMidStream(ctx, 2500*time.Millisecond, "EARLY_PARALLEL_FIFO_OK\n", "LATE_FALLBACK\n")
					},
				},
			},
			FinishReason: "tool_calls",
		},
		// Turn 3: read-only bash batch exercising BashTool.StartsEarly (head avoids markCatFilesRead FIFO re-open).
		auditTurn{
			StreamSteps: []auditStreamStep{
				{IsToolDelta: true, ToolCallIndex: 0, ToolCallID: "tc_early_2", ToolCallName: "bash", ToolCallArgsDelta: `{"command":"cat beta.txt"}`},
				{
					DelayBefore:       20 * time.Millisecond,
					IsToolDelta:       true,
					ToolCallIndex:     1,
					ToolCallID:        "tc_early_bash_probe",
					ToolCallName:      "bash",
					ToolCallArgsDelta: `{"command":"head -n 1 early_bash_probe.fifo"}`,
					OnAfterStep: func(ctx context.Context) {
						bashProbe.WaitMidStream(ctx, 2500*time.Millisecond, "EARLY_BASH_FIFO_OK\n", "LATE_FALLBACK\n")
					},
				},
			},
			FinishReason: "tool_calls",
		},
		auditTextTurn("BOTH_EARLY_READS_OK"),
	)
	srv := auditNewLLMServer(t, func(req CapturedRequest, _ int) auditTurn {
		return q.Next()
	})
	auditAttachLLM(t, env, srv, 128000)

	res, events := env.RunUPIJSON("-p", "--provider", "mock", "--model", "mock-coder", "read alpha and beta")
	assertExitZero(t, res)

	if !parallelProbe.StartedMidStream.Load() {
		t.Fatalf("expected parallel early read batch to execute mid-stream before finish_reason (FIFO reader never connected while SSE stream was open)")
	}
	if !bashProbe.StartedMidStream.Load() {
		t.Fatalf("expected early read-only bash batch to execute mid-stream before finish_reason (FIFO reader never connected while SSE stream was open)")
	}

	auditAssertPairedToolEvents(t, events)

	sawSettled := false
	for _, ev := range events {
		if ev.Type == "agent_settled" {
			sawSettled = true
		}
	}
	if !sawSettled {
		t.Fatalf("expected agent_settled event after early-started parallel tool calls")
	}

	for _, id := range []string{"tc_warmup", "tc_early_1", "tc_early_probe", "tc_early_2", "tc_early_bash_probe"} {
		out, isErr, found := auditToolResultForID(events, id)
		if !found {
			t.Fatalf("expected tool_execution_end for %s", id)
		}
		if isErr {
			t.Fatalf("expected tool %s to succeed, got isError=true out=%q", id, out)
		}
	}

	reqs := srv.Requests()
	if len(reqs) < 4 {
		t.Fatalf("expected >= 4 LLM requests, got %d", len(reqs))
	}
	parallelText := strings.Join(toolResultMessages(reqs[2]), "\n")
	assertContains(t, parallelText, "ALPHA_EARLY_CONTENT", "early read tool result")
	assertContains(t, parallelText, "EARLY_PARALLEL_FIFO_OK", "early parallel FIFO tool result")
	assertNotContains(t, parallelText, "LATE_FALLBACK", "parallel FIFO must not fall back to post-stream execution")

	bashText := strings.Join(toolResultMessages(reqs[3]), "\n")
	assertContains(t, bashText, "BETA_EARLY_CONTENT", "early read-only bash tool result")
	assertContains(t, bashText, "EARLY_BASH_FIFO_OK", "early bash FIFO tool result")
	assertNotContains(t, bashText, "LATE_FALLBACK", "bash FIFO must not fall back to post-stream execution")
}

// TestAuditTier1_ReadOnlyBashInPlanAndResearchSubagent guards F05/F06:
// in /plan mode and read-only research subagents, quoted `grep "a->b"`,
// `git status`, `go version`, and `go doc` succeed while edit, write, and
// mutating bash are blocked.
func TestAuditTier1_ReadOnlyBashInPlanAndResearchSubagent(t *testing.T) {
	env := auditNewEnv(t)
	env.WriteFile("sample.txt", "arrow a->b match\n")
	env.InitGitRepo()

	rootQ := auditNewTurnQueue(
		auditTextTurn("PLAN_INSPECT_DONE"),
		auditToolsTurn(
			MockToolCall{ID: "ro_grep", Name: "bash", Arguments: `{"command":"grep \"a->b\" sample.txt"}`},
			MockToolCall{ID: "ro_git", Name: "bash", Arguments: `{"command":"git status"}`},
			MockToolCall{ID: "ro_gover", Name: "bash", Arguments: `{"command":"go version"}`},
			MockToolCall{ID: "ro_godoc", Name: "bash", Arguments: `{"command":"go doc fmt.Println"}`},
			MockToolCall{ID: "blk_edit", Name: "edit", Arguments: `{"path":"sample.txt","oldText":"arrow","newText":"mutated"}`},
			MockToolCall{ID: "blk_write", Name: "write", Arguments: `{"path":"blocked.txt","content":"nope"}`},
			MockToolCall{ID: "blk_bash", Name: "bash", Arguments: `{"command":"touch blocked_mut.txt"}`},
		),
		auditToolTurn("ro_sub", "invoke_subagent", map[string]any{
			"wait": true,
			"subagents": []map[string]any{
				{
					"type_name": "research",
					"role":      "Read-Only Scout",
					"prompt":    "Inspect sample.txt and check read-only guard",
				},
			},
		}),
		auditTextTurn("PLAN_COMPLETE"),
	)
	subQ := auditNewTurnQueue(
		auditTextTurn("RESEARCH_DONE"),
		auditToolsTurn(
			MockToolCall{ID: "sub_ro_grep", Name: "bash", Arguments: `{"command":"grep \"a->b\" sample.txt"}`},
			MockToolCall{ID: "sub_blk_bash", Name: "bash", Arguments: `{"command":"touch research_mut.txt"}`},
		),
		auditTextTurn("RESEARCH_CHECKED"),
	)

	srv := auditNewLLMServer(t, func(req CapturedRequest, _ int) auditTurn {
		if auditIsSubagentRequest(req, "research") {
			return subQ.Next()
		}
		return rootQ.Next()
	})
	auditAttachLLM(t, env, srv, 128000)

	sess := auditStartRPC(t, env, "--provider", "mock", "--model", "mock-coder")
	if err := sess.Prompt("/plan inspect sample safely"); err != nil {
		t.Fatalf("prompt /plan: %v", err)
	}
	events, err := sess.DriveUntilSettled(20*time.Second, nil)
	if err != nil {
		t.Fatalf("settle /plan: %v", err)
	}

	// Allowed read-only bash calls in /plan must succeed.
	txt, isErr, found := auditToolResultForID(events, "ro_grep")
	if !found || isErr {
		t.Fatalf("quoted grep a->b in /plan should succeed; found=%v isErr=%v text=%q", found, isErr, txt)
	}
	assertContains(t, txt, "a->b", "quoted grep output")

	for _, id := range []string{"ro_git", "ro_gover", "ro_godoc"} {
		out, errFlag, ok := auditToolResultForID(events, id)
		if !ok || errFlag {
			t.Fatalf("read-only command %s should succeed in /plan; found=%v isErr=%v out=%q", id, ok, errFlag, out)
		}
	}

	// Mutating tools in /plan must be blocked by the read-only guard and leave filesystem untouched.
	for _, id := range []string{"blk_edit", "blk_write", "blk_bash"} {
		out, errFlag, ok := auditToolResultForID(events, id)
		auditAssertBlockedByReadOnlyGuard(t, id, out, errFlag, ok)
	}
	assertContains(t, env.ReadFile("sample.txt"), "arrow a->b match", "sample.txt unchanged in /plan")
	if env.FileExists("blocked.txt") || env.FileExists("blocked_mut.txt") || env.FileExists("research_mut.txt") {
		t.Fatalf("expected no mutating files created in /plan or research subagent")
	}

	// Verify research subagent ran grep "a->b" cleanly and blocked touch.
	subReqs := auditFindRequests(srv.Requests(), func(r CapturedRequest) bool {
		return auditIsSubagentRequest(r, "research")
	})
	if len(subReqs) < 2 {
		t.Fatalf("expected >= 2 LLM requests from research subagent, got %d", len(subReqs))
	}
	subResults := strings.Join(toolResultMessages(subReqs[len(subReqs)-1]), "\n")
	assertContains(t, subResults, "a->b", "research subagent allowed quoted grep a->b")
	assertContains(t, strings.ToLower(subResults), "read-only", "research subagent blocked mutating touch")
}

// TestAuditTier1_RemoteSSHTildeCanonicalizationAndReadWrite guards F12:
// `--remote fakehost:~/Projects/Radiance` expands `~` on the remote host via
// $HOME + `pwd -P` and routes read, edit, and write cleanly to that remote dir.
func TestAuditTier1_RemoteSSHTildeCanonicalizationAndReadWrite(t *testing.T) {
	env := auditNewEnv(t)
	auditInstallFakeSSH(t, env, auditFakeSSHOpts{FakeHome: env.RemoteDir})

	env.WriteRemoteFile("Projects/Radiance/hello.txt", "RADIANCE_V1\n")

	q := auditNewTurnQueue(
		auditTextTurn("REMOTE_TILDE_DONE"),
		auditToolTurn("r1", "read", map[string]any{"path": "hello.txt"}),
		auditToolTurn("r2", "edit", map[string]any{
			"path":    "hello.txt",
			"oldText": "RADIANCE_V1",
			"newText": "RADIANCE_V2",
		}),
		auditToolTurn("r3", "write", map[string]any{
			"path":    "created.txt",
			"content": "CREATED_IN_TILDE_DIR\n",
		}),
		auditTextTurn("REMOTE_TILDE_DONE"),
	)
	srv := auditNewLLMServer(t, func(req CapturedRequest, _ int) auditTurn {
		return q.Next()
	})
	auditAttachLLM(t, env, srv, 128000)

	res := env.RunUPI("-p", "--remote", "fakehost:~/Projects/Radiance", "--provider", "mock", "--model", "mock-coder", "read edit write remote tilde")
	assertExitZero(t, res)

	reqs := srv.Requests()
	if len(reqs) < 2 {
		t.Fatalf("expected >= 2 LLM requests, got %d", len(reqs))
	}
	assertContains(t, strings.Join(toolResultMessages(reqs[1]), "\n"), "RADIANCE_V1", "remote tilde read")
	assertContains(t, env.ReadRemoteFile("Projects/Radiance/hello.txt"), "RADIANCE_V2", "remote tilde edit")
	assertContains(t, env.ReadRemoteFile("Projects/Radiance/created.txt"), "CREATED_IN_TILDE_DIR", "remote tilde write")
	if env.FileExists("created.txt") {
		t.Fatalf("remote write must not write into local WorkDir")
	}
}

// TestAuditTier1_RemoteSSHSeparatedStderrOnReadAndEdit guards F12:
// SSH stderr warnings (e.g. Permanently added host key) must not corrupt
// ReadFile stdout bytes or subsequent edit write-backs.
func TestAuditTier1_RemoteSSHSeparatedStderrOnReadAndEdit(t *testing.T) {
	env := auditNewEnv(t)
	const banner = "Warning: Permanently added 'fakehost' (ED25519) to the list of known hosts."
	auditInstallFakeSSH(t, env, auditFakeSSHOpts{
		FakeHome:     env.RemoteDir,
		StderrBanner: banner,
	})
	env.WriteRemoteFile("clean.txt", "LINE_ONE\nLINE_TWO\n")

	q := auditNewTurnQueue(
		auditTextTurn("STDERR_SEP_DONE"),
		auditToolTurn("r1", "read", map[string]any{"path": "clean.txt"}),
		auditToolTurn("r2", "edit", map[string]any{
			"path":    "clean.txt",
			"oldText": "LINE_ONE",
			"newText": "LINE_ONE_EDITED",
		}),
		auditTextTurn("STDERR_SEP_DONE"),
	)
	srv := auditNewLLMServer(t, func(req CapturedRequest, _ int) auditTurn {
		return q.Next()
	})
	auditAttachLLM(t, env, srv, 128000)

	res := env.RunUPI("-p", "--remote", "fakehost:"+env.RemoteDir, "--provider", "mock", "--model", "mock-coder", "read and edit clean.txt")
	assertExitZero(t, res)

	reqs := srv.Requests()
	if len(reqs) < 2 {
		t.Fatalf("expected >= 2 LLM requests, got %d", len(reqs))
	}
	readRes := strings.Join(toolResultMessages(reqs[1]), "\n")
	assertContains(t, readRes, "LINE_ONE", "remote read returned file content")
	assertNotContains(t, readRes, "Permanently added", "SSH stderr banner must not pollute remote read output")

	gotFile := env.ReadRemoteFile("clean.txt")
	if gotFile != "LINE_ONE_EDITED\nLINE_TWO\n" {
		t.Fatalf("remote file corrupted after edit with SSH stderr banner: got %q", gotFile)
	}
}

// TestAuditTier1_RemoteMidSessionToggleSyncsToolsAndChecks guards F12:
// switching `/remote fakehost:~/proj` mid-session removes local-only tools
// (grep, find, ls, project_search) from subsequent LLM requests and pauses
// local checks, and `/remote off` restores local tools cleanly.
func TestAuditTier1_RemoteMidSessionToggleSyncsToolsAndChecks(t *testing.T) {
	env := auditNewEnv(t)
	env.Env["PI_CHECKS"] = "json"
	auditInstallFakeSSH(t, env, auditFakeSSHOpts{FakeHome: env.RemoteDir})
	if err := os.MkdirAll(filepath.Join(env.RemoteDir, "proj"), 0o755); err != nil {
		t.Fatalf("mkdir remote proj: %v", err)
	}
	env.WriteFile("data.json", `{"ok": true}`+"\n")
	env.WriteRemoteFile("proj/data.json", `{"ok": true}`+"\n")

	q := auditNewTurnQueue(
		auditTextTurn("TURN_OK"),
		auditTextTurn("LOCAL_TURN_1"),
		auditToolTurn("r_edit", "edit", map[string]any{
			"path":    "data.json",
			"oldText": `{"ok": true}`,
			"newText": `{"ok": broken}`,
		}),
		auditTextTurn("REMOTE_TURN_DONE"),
		auditTextTurn("LOCAL_RESTORED_TURN"),
	)
	srv := auditNewLLMServer(t, func(req CapturedRequest, _ int) auditTurn {
		return q.Next()
	})
	auditAttachLLM(t, env, srv, 128000)

	sess := auditStartRPC(t, env, "--tools", "+grep,+find,+ls", "--provider", "mock", "--model", "mock-coder")

	// Turn 1: local mode exposes grep, find, ls.
	if err := sess.Prompt("local check"); err != nil {
		t.Fatalf("prompt 1: %v", err)
	}
	if _, err := sess.DriveUntilSettled(15*time.Second, nil); err != nil {
		t.Fatalf("settle 1: %v", err)
	}
	reqs := srv.Requests()
	if len(reqs) != 1 {
		t.Fatalf("expected 1 LLM request after local turn, got %d", len(reqs))
	}
	auditAssertHasTools(t, reqs[0], "grep", "find", "ls")

	// Switch to remote mid-session via /remote with tilde path.
	if err := sess.Prompt("/remote fakehost:~/proj"); err != nil {
		t.Fatalf("prompt /remote: %v", err)
	}
	remEvs, err := sess.DriveUntilSettled(15*time.Second, nil)
	if err != nil {
		t.Fatalf("settle /remote: %v", err)
	}
	remOut := auditEventsRaw(remEvs)
	assertContains(t, remOut, "Remote connected:", "/remote connect message")
	wantRemoteProj := filepath.Join(env.RemoteDir, "proj")
	resolvedRemoteProj := wantRemoteProj
	if eval, err := filepath.EvalSymlinks(wantRemoteProj); err == nil {
		resolvedRemoteProj = eval
	}
	if !strings.Contains(remOut, wantRemoteProj) && !strings.Contains(remOut, resolvedRemoteProj) {
		t.Fatalf("/remote tilde canonicalized to absolute path: expected %q (or %q) in:\n%s", wantRemoteProj, resolvedRemoteProj, remOut)
	}

	// Turn 2: remote mode drops local-only tools and pauses local background checks.
	if err := sess.Prompt("edit remote json"); err != nil {
		t.Fatalf("prompt remote turn: %v", err)
	}
	if _, err := sess.DriveUntilSettled(15*time.Second, nil); err != nil {
		t.Fatalf("settle remote turn: %v", err)
	}
	reqs = srv.Requests()
	if len(reqs) < 2 {
		t.Fatalf("expected >= 2 LLM requests after remote turn, got %d", len(reqs))
	}
	remoteReq := reqs[1]
	auditAssertLacksTools(t, remoteReq, "grep", "find", "ls", "project_search")
	assertContains(t, remoteReq.SystemPrompt, "fakehost", "remote system prompt updated")

	// Verify the edit actually wrote broken JSON on remote while leaving local untouched.
	assertContains(t, env.ReadRemoteFile("proj/data.json"), `{"ok": broken}`, "remote edit applied to remote proj/data.json")
	assertContains(t, env.ReadFile("data.json"), `{"ok": true}`, "local data.json untouched while remote active")

	// Local background checks must stay paused while remote is active.
	afterRemoteEditReq := reqs[len(reqs)-1]
	assertNotContains(t, nonSystemMessagesText(afterRemoteEditReq), "New errors after your changes", "local checks paused during remote")

	// Disconnect remote and verify local tools are restored.
	if err := sess.Prompt("/remote off"); err != nil {
		t.Fatalf("prompt /remote off: %v", err)
	}
	offEvs, err := sess.DriveUntilSettled(15*time.Second, nil)
	if err != nil {
		t.Fatalf("settle /remote off: %v", err)
	}
	assertContains(t, auditEventsRaw(offEvs), "Remote disconnected", "/remote off confirmation")

	if err := sess.Prompt("local restored"); err != nil {
		t.Fatalf("prompt local restored: %v", err)
	}
	if _, err := sess.DriveUntilSettled(15*time.Second, nil); err != nil {
		t.Fatalf("settle local restored: %v", err)
	}
	reqs = srv.Requests()
	lastReq := reqs[len(reqs)-1]
	auditAssertHasTools(t, lastReq, "grep", "find", "ls")
}

// TestAuditTier1_NativeGrepBraceQuantifierAndIgnoreNegation guards F13/F31:
// native grep handles `{m,n}` regex quantifiers without bogus literal prefilter
// drops, and `.ignore` `!dist/` overrides `.gitignore` `dist/` for both grep
// and find inside a git repository.
func TestAuditTier1_NativeGrepBraceQuantifierAndIgnoreNegation(t *testing.T) {
	env := auditNewEnv(t)
	env.WriteFile(".gitignore", "dist/\n")
	env.WriteFile(".ignore", "!dist/\n")
	env.WriteFile("src/hex.txt", "hash=deadbeef1234\n")
	env.InitGitRepo()
	// Create untracked file under gitignored dist/ that .ignore re-includes.
	env.WriteFile("dist/bundle.txt", "bundle_id=deadbeef1234\n")

	q := auditNewTurnQueue(
		auditTextTurn("SEARCH_DONE"),
		auditToolsTurn(
			MockToolCall{ID: "g1", Name: "grep", Arguments: `{"pattern":"[0-9a-f]{8,16}"}`},
			MockToolCall{ID: "f1", Name: "find", Arguments: `{"pattern":"*.txt"}`},
		),
		auditTextTurn("SEARCH_DONE"),
	)
	srv := auditNewLLMServer(t, func(req CapturedRequest, _ int) auditTurn {
		return q.Next()
	})
	auditAttachLLM(t, env, srv, 128000)

	res, events := env.RunUPIJSON("-p", "--tools", "+grep,+find", "--provider", "mock", "--model", "mock-coder", "search hex and bundle")
	assertExitZero(t, res)

	grepOut, isErr, found := auditToolResultForID(events, "g1")
	if !found || isErr {
		t.Fatalf("grep failed: found=%v isErr=%v out=%q", found, isErr, grepOut)
	}
	assertContains(t, grepOut, "deadbeef1234", "grep {m,n} quantifier matched hex literal")
	assertContains(t, grepOut, "src/hex.txt", "grep found src/hex.txt")
	assertContains(t, grepOut, "dist/bundle.txt", "grep honored .ignore !dist/ override")

	findOut, isErr, found := auditToolResultForID(events, "f1")
	if !found || isErr {
		t.Fatalf("find failed: found=%v isErr=%v out=%q", found, isErr, findOut)
	}
	assertContains(t, findOut, "dist/bundle.txt", "find honored .ignore !dist/ override")
}

// TestAuditTier1_CompactionSettingsNumericCapVsModelWindow guards F14:
// numeric compaction.maxContextTokens caps compaction threshold below the model
// window, whereas "model window" (`disableMaxContextCap: true`) lifts the
// default 128k cap cleanly without breaking startup or validation.
func TestAuditTier1_CompactionSettingsNumericCapVsModelWindow(t *testing.T) {
	// Subcase A: numeric cap (24k) compacts well below 300k model window.
	t.Run("NumericCap", func(t *testing.T) {
		env := auditNewEnv(t)
		auditWriteSettings(t, env, map[string]any{
			"compaction": map[string]any{
				"enabled":          true,
				"maxContextTokens": 24000,
				"reserveTokens":    4000,
				"keepRecentTokens": 8000,
			},
			"retry": map[string]any{"enabled": false},
		})

		var sawCompact atomic.Bool
		srv := auditNewLLMServer(t, func(req CapturedRequest, seq int) auditTurn {
			if auditIsCompactionRequest(req) {
				sawCompact.Store(true)
				return auditTextTurn("Summary of numeric-cap history.")
			}
			return auditTextTurn(fmt.Sprintf("ACK_%d", seq))
		})
		auditAttachLLM(t, env, srv, 300000)

		sess := auditStartRPC(t, env, "--provider", "mock", "--model", "mock-coder")
		chunk := strings.Repeat("NUMERIC_CAP_FILLER_LINE_0123456789ABCDEF\n", 900) // ~37KB (~9k tokens)
		for i := 0; i < 4; i++ {
			if err := sess.Prompt(fmt.Sprintf("TURN_%d\n%s", i, chunk)); err != nil {
				t.Fatalf("prompt %d: %v", i, err)
			}
			if _, err := sess.DriveUntilSettled(15*time.Second, nil); err != nil {
				t.Fatalf("settle %d: %v", i, err)
			}
		}
		if !sawCompact.Load() {
			t.Fatalf("expected numeric maxContextTokens=24000 to trigger compaction below 300k model window")
		}
	})

	// Subcase B: "model window" (disableMaxContextCap: true) lifts the default
	// 128k cap so ~145k tokens on a 300k model does NOT trigger compaction.
	t.Run("ModelWindow", func(t *testing.T) {
		env := auditNewEnv(t)
		auditWriteSettings(t, env, map[string]any{
			"compaction": map[string]any{
				"enabled":              true,
				"disableMaxContextCap": true,
			},
			"retry": map[string]any{"enabled": false},
		})

		var compactCount atomic.Int32
		srv := auditNewLLMServer(t, func(req CapturedRequest, seq int) auditTurn {
			if auditIsCompactionRequest(req) {
				compactCount.Add(1)
				return auditTextTurn("Unexpected compaction summary.")
			}
			return auditTextTurn(fmt.Sprintf("MW_ACK_%d", seq))
		})
		auditAttachLLM(t, env, srv, 300000)

		sess := auditStartRPC(t, env, "--provider", "mock", "--model", "mock-coder")
		// 4 turns * ~145KB (~36k tokens each) = ~145k tokens: above default 128k cap,
		// well below 300k model window threshold (~283k) and ahead threshold (~226k).
		chunk := strings.Repeat("MODEL_WINDOW_FILLER_0123456789_ABCDEFGH\n", 3625)
		for i := 0; i < 4; i++ {
			if err := sess.Prompt(fmt.Sprintf("MW_%d\n%s", i, chunk)); err != nil {
				t.Fatalf("prompt %d: %v", i, err)
			}
			if _, err := sess.DriveUntilSettled(20*time.Second, nil); err != nil {
				t.Fatalf("settle %d: %v", i, err)
			}
		}
		if compactCount.Load() != 0 {
			t.Fatalf("expected disableMaxContextCap=true (model window 300k) not to compact at ~145k tokens, got %d compaction requests", compactCount.Load())
		}
	})
}

// TestAuditTier1_BackgroundChecksPythonRuffWithoutTyAndJsoncExclusion guards F15/F30:
// (1) editing a Python file with ruff.toml on a PATH without `ty` runs ruff and
// reports its F401 diagnostic in a check-report;
// (2) editing JSONC tsconfig.app.json and jsconfig.json with comments produces
// zero errors while broken data.json reports a JSON syntax error.
func TestAuditTier1_BackgroundChecksPythonRuffWithoutTyAndJsoncExclusion(t *testing.T) {
	t.Run("PythonRuffWithoutTy", func(t *testing.T) {
		env := auditNewEnv(t)
		binDir := auditMakeIsolatedBinDir(t,
			[]string{"bash", "sh", "cat", "grep", "python3", "env"},
			map[string]string{
				"ruff": auditRuffShim("import unused_audit_mod", "F401", "`unused_audit_mod` imported but unused"),
			},
		)
		env.Env["PATH"] = binDir
		env.Env["PI_CHECKS"] = "python"

		env.WriteFile("ruff.toml", "lint.select = [\"F\"]\n")
		env.WriteFile("app.py", "value = 1\n")

		q := auditNewTurnQueue(
			auditTextTurn("ACK_RUFF"),
			auditToolTurn("e_py", "edit", map[string]any{
				"path":    "app.py",
				"oldText": "value = 1",
				"newText": "import unused_audit_mod\nvalue = 1",
			}),
			// Attempting to end run flushes linter findings (TakeLintReport -> check-report).
			auditTextTurn("Edited app.py"),
			auditTextTurn("Saw ruff F401 finding"),
		)
		srv := auditNewLLMServer(t, func(req CapturedRequest, _ int) auditTurn {
			return q.Next()
		})
		auditAttachLLM(t, env, srv, 128000)

		res, events := env.RunUPIJSON("-p", "--provider", "mock", "--model", "mock-coder", "add import to app.py")
		assertExitZero(t, res)

		rawEvents := auditEventsRaw(events)
		allReqText := ""
		for _, r := range srv.Requests() {
			allReqText += nonSystemMessagesText(r) + "\n"
		}
		combined := rawEvents + "\n" + allReqText
		assertContains(t, combined, "F401", "ruff diagnostic code F401 reported without ty")
		assertContains(t, combined, "unused_audit_mod", "ruff diagnostic details reported without ty")
	})

	t.Run("JsoncTsconfigAndJsconfigExcluded", func(t *testing.T) {
		env := auditNewEnv(t)
		env.Env["PI_CHECKS"] = "json"
		env.WriteFile("tsconfig.app.json", "{\n  // existing comment\n  \"compilerOptions\": { \"strict\": false }\n}\n")
		env.WriteFile("jsconfig.json", "{\n  // existing js comment\n  \"compilerOptions\": { \"checkJs\": false }\n}\n")
		env.WriteFile("data.json", "{\"ok\": true}\n")

		q := auditNewTurnQueue(
			auditTextTurn("JSON_DONE"),
			auditToolsTurn(
				MockToolCall{ID: "e_ts", Name: "edit", Arguments: `{"path":"tsconfig.app.json","oldText":"\"strict\": false","newText":"\"strict\": true"}`},
				MockToolCall{ID: "e_js", Name: "edit", Arguments: `{"path":"jsconfig.json","oldText":"\"checkJs\": false","newText":"\"checkJs\": true"}`},
			),
			auditToolTurn("e_bad", "edit", map[string]any{
				"path":    "data.json",
				"oldText": `{"ok": true}`,
				"newText": `{"ok": broken}`,
			}),
			auditTextTurn("JSON_DONE"),
		)
		srv := auditNewLLMServer(t, func(req CapturedRequest, _ int) auditTurn {
			return q.Next()
		})
		auditAttachLLM(t, env, srv, 128000)

		res := env.RunUPI("-p", "--provider", "mock", "--model", "mock-coder", "edit tsconfig.app.json, jsconfig.json, and data.json")
		assertExitZero(t, res)

		reqs := srv.Requests()
		if len(reqs) < 3 {
			t.Fatalf("expected >= 3 LLM requests, got %d", len(reqs))
		}
		// After editing JSONC files (request index 1), zero check errors must be injected.
		afterJSONC := nonSystemMessagesText(reqs[1])
		assertNotContains(t, afterJSONC, "New errors after your changes", "tsconfig.app.json/jsconfig.json JSONC must not trigger jsonChecker")
		assertNotContains(t, afterJSONC, "invalid character", "no JSON syntax error for JSONC configs")

		// After editing broken data.json (last request), inspect check-report messages to ensure
		// data.json was flagged while neither tsconfig.app.json nor jsconfig.json drew a delayed error.
		sawDataDiag := false
		for _, m := range reqs[len(reqs)-1].Messages {
			if m.Role == "system" || m.Role == "developer" {
				continue
			}
			txt := m.ContentText()
			low := strings.ToLower(txt)
			if strings.Contains(txt, "New errors after your changes") || strings.Contains(low, "invalid character") {
				assertNotContains(t, txt, "tsconfig.app.json", "end-of-run check-report must not flag JSONC tsconfig.app.json")
				assertNotContains(t, txt, "jsconfig.json", "end-of-run check-report must not flag JSONC jsconfig.json")
				if strings.Contains(txt, "data.json") {
					sawDataDiag = true
				}
			}
		}
		if !sawDataDiag {
			t.Fatalf("expected jsonChecker diagnostic for broken data.json, got:\n%s", nonSystemMessagesText(reqs[len(reqs)-1]))
		}
	})
}

// TestAuditTier1_BashFileWritesBSDSedVarAndIndentedHeredoc guards F27:
// bash_file_writes detects macOS BSD `sed -i ”`, `sed -i.bak`, `${VAR}`
// parameter expansion without breaking tokenization, and `<<-` tab-indented
// / `\EOF` heredocs as watched file writes.
func TestAuditTier1_BashFileWritesBSDSedVarAndIndentedHeredoc(t *testing.T) {
	env := auditNewEnv(t)
	binDir := auditMakeIsolatedBinDir(t,
		[]string{"bash", "sh", "cat", "echo", "printf", "mv", "rm", "env"},
		map[string]string{
			"sed": auditBSDSedShim(t),
		},
	)
	env.Env["PATH"] = binDir

	env.WriteFile("bsd.txt", "alpha\n")
	env.WriteFile("bak.txt", "beta\n")
	env.WriteFile("var_sed.txt", "old_val\n")
	env.WriteFile("var_redir.txt", "before_var\n")
	env.WriteFile("heredoc_tab.txt", "before_tab\n")
	env.WriteFile("heredoc_bs.txt", "before_bs\n")

	q := auditNewTurnQueue(
		auditTextTurn("WRITES_DONE"),
		auditToolTurn("w_bsd", "bash", map[string]any{
			"command": "sed -i '' 's/alpha/ALPHA/' bsd.txt",
		}),
		auditToolTurn("w_bak", "bash", map[string]any{
			"command": "sed -i.bak 's/beta/BETA/' bak.txt",
		}),
		auditToolTurn("w_varsed", "bash", map[string]any{
			"command": "VAL=NEW_VAL; sed -i '' s/old_val/${VAL}/ var_sed.txt",
		}),
		auditToolTurn("w_varredir", "bash", map[string]any{
			"command": "TAG=${EMPTY:-ok} echo VAR_REDIR_OK > var_redir.txt",
		}),
		auditToolTurn("w_hd_tab", "bash", map[string]any{
			"command": "cat <<-\tEOF > heredoc_tab.txt\n\tHEREDOC_TAB_OK\n\tEOF",
		}),
		auditToolTurn("w_hd_bs", "bash", map[string]any{
			"command": "cat <<\\EOF > heredoc_bs.txt\nHEREDOC_BS_OK\nEOF",
		}),
		// Because bash_file_writes tracked bsd.txt and marked it read, a subsequent
		// write without an intervening read tool call must succeed directly.
		auditToolTurn("w_after_bsd", "write", map[string]any{
			"path":    "bsd.txt",
			"content": "ALPHA_FOLLOWUP\n",
		}),
		auditTextTurn("WRITES_DONE"),
	)
	srv := auditNewLLMServer(t, func(req CapturedRequest, _ int) auditTurn {
		return q.Next()
	})
	auditAttachLLM(t, env, srv, 128000)

	res, events := env.RunUPIJSON("-p", "--provider", "mock", "--model", "mock-coder", "exercise bash file writes")
	assertExitZero(t, res)

	cases := []struct {
		id     string
		target string
	}{
		{"w_bsd", "bsd.txt"},
		{"w_bak", "bak.txt"},
		{"w_varsed", "var_sed.txt"},
		{"w_varredir", "var_redir.txt"},
		{"w_hd_tab", "heredoc_tab.txt"},
		{"w_hd_bs", "heredoc_bs.txt"},
	}
	for _, tc := range cases {
		out, isErr, found := auditToolResultForID(events, tc.id)
		if !found || isErr {
			t.Fatalf("bash tool %s failed: found=%v isErr=%v out=%q", tc.id, found, isErr, out)
		}
		assertContains(t, out, tc.target+" changed", "watched bash write report for "+tc.target)
	}

	out, isErr, found := auditToolResultForID(events, "w_after_bsd")
	if !found || isErr {
		t.Fatalf("expected follow-up write to tracked bsd.txt to succeed without unread refusal: found=%v isErr=%v out=%q", found, isErr, out)
	}
	assertNotContains(t, out, "Not written:", "bsd.txt should already be marked read by bash_file_writes")
	assertContains(t, env.ReadFile("bsd.txt"), "ALPHA_FOLLOWUP", "follow-up write applied")
}

// TestAuditTier1_SubagentsParallelWaitCRLFRoleAndWorktreeRoot guards F10/F24/F35:
//   - invoke_subagent(wait: true) launches multiple subagents concurrently (proved
//     via a lock-free HTTP barrier) and preserves input order in the tool result;
//   - .micropi/agents/crlf-scout.md with CRLF line endings parses cleanly;
//   - workspace: "worktree" places worktrees under <agentDir>/worktrees/<sessionID>/
//     rather than /tmp/micropi-worktrees.
func TestAuditTier1_SubagentsParallelWaitCRLFRoleAndWorktreeRoot(t *testing.T) {
	env := auditNewEnv(t)
	env.WriteFile("base.txt", "base\n")
	env.InitGitRepo()

	auditWriteProjectRole(t, env, "crlf-scout.md",
		"---\r\nname: crlf-scout\r\ndescription: CRLF Scout Role\r\n---\r\nYou are CRLF_SCOUT_SYSTEM_PROMPT.\r\n")

	barrier := auditNewConcurrencyBarrier(2)

	var alphaSysPrompt atomic.Value
	var betaSysPrompt atomic.Value

	rootQ := auditNewTurnQueue(
		auditTextTurn("SUB_BATCH_DONE"),
		auditToolTurn("sub_batch", "invoke_subagent", map[string]any{
			"wait": true,
			"subagents": []map[string]any{
				{
					"type_name": "crlf-scout",
					"role":      "Scout Alpha",
					"prompt":    "AUDIT_TASK_ALPHA",
				},
				{
					"type_name": "implementer",
					"role":      "Worker Beta",
					"prompt":    "AUDIT_TASK_BETA",
					"workspace": "worktree",
				},
			},
		}),
		auditTextTurn("SUB_BATCH_DONE"),
	)

	srv := auditNewLLMServerCtx(t, func(ctx context.Context, req CapturedRequest, _ int) auditTurn {
		msgText := allMessagesText(req)
		if auditIsSubagentRequest(req, "crlf-scout") || strings.Contains(msgText, "AUDIT_TASK_ALPHA") {
			alphaSysPrompt.Store(req.SystemPrompt)
			_ = barrier.Wait(ctx, 5*time.Second)
			return auditTextTurn("RESULT_ALPHA_FIRST")
		}
		if auditIsSubagentRequest(req, "implementer") || strings.Contains(msgText, "AUDIT_TASK_BETA") {
			betaSysPrompt.Store(req.SystemPrompt)
			_ = barrier.Wait(ctx, 5*time.Second)
			return auditTextTurn("RESULT_BETA_SECOND")
		}
		return rootQ.Next()
	})
	auditAttachLLM(t, env, srv, 128000)

	sessionID := "audit-sub-wt-session"
	res, events := env.RunUPIJSON("-p", "--session-id", sessionID, "--provider", "mock", "--model", "mock-coder", "launch parallel subagents")
	assertExitZero(t, res)

	if !barrier.Proved() {
		t.Fatalf("expected invoke_subagent(wait: true) to run both subagents simultaneously (inFlight never reached 2 concurrently)")
	}

	alphaSys, _ := alphaSysPrompt.Load().(string)
	assertContains(t, alphaSys, "CRLF_SCOUT_SYSTEM_PROMPT", "CRLF markdown role body parsed cleanly")
	assertNotContains(t, alphaSys, "description: CRLF Scout Role", "CRLF frontmatter must not leak into system prompt")

	betaSys, _ := betaSysPrompt.Load().(string)
	wantWTRoot := filepath.Join(env.AgentDir, "worktrees", sessionID)
	assertContains(t, betaSys, wantWTRoot, "worktree created under <agentDir>/worktrees/<sessionID>")
	assertNotContains(t, betaSys, "micropi-worktrees", "worktree must not live under /tmp/micropi-worktrees")

	batchOut, isErr, found := auditToolResultForID(events, "sub_batch")
	if !found || isErr {
		t.Fatalf("invoke_subagent batch failed: found=%v isErr=%v out=%q", found, isErr, batchOut)
	}
	idxAlpha := strings.Index(batchOut, "RESULT_ALPHA_FIRST")
	idxBeta := strings.Index(batchOut, "RESULT_BETA_SECOND")
	if idxAlpha < 0 || idxBeta < 0 {
		t.Fatalf("expected both subagent results in batch output, got:\n%s", batchOut)
	}
	if idxAlpha > idxBeta {
		t.Fatalf("expected invoke_subagent(wait: true) to preserve input order (alpha before beta), got:\n%s", batchOut)
	}
}

// TestAuditTier1_WorkflowsModeGatedToolSchemas guards F20:
// plain turns include ask_question and omit mode-specific workflow tool schemas
// (plan_update, goal_update, goal_complete, team_task_list); entering each mode
// activates only its own tools and exiting removes them again.
func TestAuditTier1_WorkflowsModeGatedToolSchemas(t *testing.T) {
	env := auditNewEnv(t)
	srv := auditNewLLMServer(t, func(req CapturedRequest, _ int) auditTurn {
		if auditIsSubagentRequest(req, "orchestrator") {
			return auditTextTurn("ORCH_ACK")
		}
		return auditTextTurn("MODE_TURN_OK")
	})
	auditAttachLLM(t, env, srv, 128000)

	sess := auditStartRPC(t, env, "--provider", "mock", "--model", "mock-coder")

	rootRequests := func() []CapturedRequest {
		return auditFindRequests(srv.Requests(), func(r CapturedRequest) bool {
			return !auditIsSubagentRequest(r, "")
		})
	}

	// 1. Plain turn: ask_question present; workflow mode tools absent.
	if err := sess.Prompt("plain question"); err != nil {
		t.Fatalf("plain prompt: %v", err)
	}
	if _, err := sess.DriveUntilSettled(15*time.Second, nil); err != nil {
		t.Fatalf("plain settle: %v", err)
	}
	rPlain := rootRequests()
	if len(rPlain) < 1 {
		t.Fatalf("expected plain root request")
	}
	auditAssertHasTools(t, rPlain[len(rPlain)-1], "ask_question")
	auditAssertLacksTools(t, rPlain[len(rPlain)-1], "plan_update", "goal_update", "goal_complete", "team_task_list")

	// 2. /plan activates plan_update only.
	if err := sess.Prompt("/plan outline feature"); err != nil {
		t.Fatalf("/plan prompt: %v", err)
	}
	if _, err := sess.DriveUntilSettled(15*time.Second, nil); err != nil {
		t.Fatalf("/plan settle: %v", err)
	}
	rPlan := rootRequests()
	auditAssertHasTools(t, rPlan[len(rPlan)-1], "ask_question", "plan_update")
	auditAssertLacksTools(t, rPlan[len(rPlan)-1], "goal_update", "goal_complete", "team_task_list")

	// Exit /plan and verify plan_update is removed.
	if err := sess.Prompt("/plan exit"); err != nil {
		t.Fatalf("/plan exit: %v", err)
	}
	if _, err := sess.WaitForCommandResponse("prompt", 10*time.Second); err != nil {
		t.Fatalf("/plan exit response: %v", err)
	}
	if err := sess.Prompt("after plan exit"); err != nil {
		t.Fatalf("after plan exit prompt: %v", err)
	}
	if _, err := sess.DriveUntilSettled(15*time.Second, nil); err != nil {
		t.Fatalf("after plan exit settle: %v", err)
	}
	rAfterPlan := rootRequests()
	auditAssertLacksTools(t, rAfterPlan[len(rAfterPlan)-1], "plan_update", "goal_update", "goal_complete", "team_task_list")

	// 3. /goal activates goal_update + goal_complete.
	srv.SetHandler(func(req CapturedRequest, _ int) auditTurn {
		if auditIsSubagentRequest(req, "") {
			return auditTextTurn("SUB_ACK")
		}
		// Put [GOAL_BLOCKED] on its own line so /goal settles cleanly after 1 round without looping.
		return auditTextTurn("Checking goal tools.\n[GOAL_BLOCKED]")
	})
	if err := sess.Prompt("/goal build feature"); err != nil {
		t.Fatalf("/goal prompt: %v", err)
	}
	if _, err := sess.DriveUntilSettled(15*time.Second, nil); err != nil {
		t.Fatalf("/goal settle: %v", err)
	}
	rGoal := rootRequests()
	auditAssertHasTools(t, rGoal[len(rGoal)-1], "ask_question", "goal_update", "goal_complete")
	auditAssertLacksTools(t, rGoal[len(rGoal)-1], "plan_update", "team_task_list")

	// 4. /teamwork activates team_task_list and removes goal tools.
	// Park the orchestrator on ctx.Done() so it never emits a racing NotifyParent wakeup.
	srv.SetHandlerCtx(func(ctx context.Context, req CapturedRequest, _ int) auditTurn {
		if auditIsSubagentRequest(req, "orchestrator") {
			select {
			case <-ctx.Done():
				return auditTextTurn("ORCH_STOPPED")
			case <-time.After(30 * time.Second):
				return auditTextTurn("ORCH_TIMEOUT")
			}
		}
		return auditTextTurn("SENTINEL_ACK")
	})
	if err := sess.Prompt("/teamwork coordinate work"); err != nil {
		t.Fatalf("/teamwork prompt: %v", err)
	}
	if _, err := sess.DriveUntilSettled(15*time.Second, nil); err != nil {
		t.Fatalf("/teamwork settle: %v", err)
	}
	rTeam := rootRequests()
	auditAssertHasTools(t, rTeam[len(rTeam)-1], "ask_question", "team_task_list")
	auditAssertLacksTools(t, rTeam[len(rTeam)-1], "plan_update", "goal_update", "goal_complete")

	// Stop /teamwork and confirm plain tool list is restored on a uniquely marked turn.
	if err := sess.Prompt("/teamwork stop"); err != nil {
		t.Fatalf("/teamwork stop: %v", err)
	}
	if _, err := sess.WaitForCommandResponse("prompt", 10*time.Second); err != nil {
		t.Fatalf("/teamwork stop response: %v", err)
	}
	const finalPlainMarker = "BACK_TO_PLAIN_FINAL_CHECK"
	if err := sess.PromptFollowUp(finalPlainMarker); err != nil {
		t.Fatalf("back to plain prompt: %v", err)
	}
	var finalReq CapturedRequest
	auditWaitForCondition(t, 15*time.Second, "final plain turn request", func() bool {
		_ = sess.DrainFor(50*time.Millisecond, nil)
		for _, r := range rootRequests() {
			if strings.Contains(allMessagesText(r), finalPlainMarker) {
				finalReq = r
				return true
			}
		}
		return false
	})
	auditAssertHasTools(t, finalReq, "ask_question")
	auditAssertLacksTools(t, finalReq, "plan_update", "goal_update", "goal_complete", "team_task_list")
}

// TestAuditTier1_PlanApprovalGateOnAgentSettled guards F04:
// in RPC mode (HasUI()==true), finishing a `/plan` draft emits the approval
// select dialog on OnAgentSettled, and selecting "Execute now" starts and
// completes the execution turn without failing with errAgentAlreadyProcessing.
func TestAuditTier1_PlanApprovalGateOnAgentSettled(t *testing.T) {
	env := auditNewEnv(t)

	q := auditNewTurnQueue(
		auditTextTurn("DONE"),
		auditToolTurn("p1", "plan_update", map[string]any{
			"title":    "Create output file",
			"markdown": "# Plan\n1. Write out.txt",
			"steps":    []string{"Write out.txt"},
		}),
		auditTextTurn("Plan is ready for your review."),
		auditToolTurn("exec_write", "write", map[string]any{
			"path":    "out.txt",
			"content": "PLAN_APPROVED_AND_EXECUTED\n",
		}),
		auditToolTurn("p2", "plan_update", map[string]any{
			"completed_steps": []int{1},
		}),
		auditTextTurn("All steps completed."),
	)
	srv := auditNewLLMServer(t, func(req CapturedRequest, _ int) auditTurn {
		return q.Next()
	})
	auditAttachLLM(t, env, srv, 128000)

	sess := auditStartRPC(t, env, "--provider", "mock", "--model", "mock-coder")

	var sawApprovalSelect atomic.Bool
	onUI := func(ev JSONEvent) map[string]any {
		method, _ := ev.Data["method"].(string)
		if method == "select" {
			sawApprovalSelect.Store(true)
			return auditUISelectOption(ev, "Execute now")
		}
		return map[string]any{"cancelled": true}
	}

	if err := sess.Prompt("/plan Create out.txt"); err != nil {
		t.Fatalf("prompt /plan: %v", err)
	}
	// Expect 2 settles: settle #1 after plan drafting -> approval dialog fires ->
	// "Execute now" starts execution turn -> settle #2 after execution completes.
	events, err := sess.DriveNSettles(2, 20*time.Second, onUI)
	if err != nil {
		t.Fatalf("drive plan approval & execution: %v\nevents:\n%s", err, auditEventsRaw(events))
	}
	if !sawApprovalSelect.Load() {
		t.Fatalf("expected extension_ui_request select dialog for /plan approval")
	}
	rawAll := auditEventsRaw(events) + "\n" + sess.Stderr()
	assertNotContains(t, strings.ToLower(rawAll), "already processing", "approval gate must run after settle, not while streaming")
	assertContains(t, env.ReadFile("out.txt"), "PLAN_APPROVED_AND_EXECUTED", "approved plan executed write tool")
}

// TestAuditTier1_DeepVerdictToolAndGrillMeExitTransition guards F28:
// (1) /deep includes the user's prompt in the challenger critic prompt and
// gives the critic the verdict tool; a pass verdict recorded with it causes
// no refinement, a fail verdict triggers the refinement turn, and single-shot
// /deep restores the thinking level after it finishes;
// (2) /grill-me exits cleanly when the user picks "Execute now" on the final
// ask_question dialog.
func TestAuditTier1_DeepVerdictToolAndGrillMeExitTransition(t *testing.T) {
	t.Run("DeepPassVerdictAndThinkingRestore", func(t *testing.T) {
		env := auditNewEnv(t)
		const userPrompt = "AUDIT_DEEP_USER_PROMPT_9001"

		var criticReqCount atomic.Int32
		var rootReqCount atomic.Int32
		var criticPromptText atomic.Value
		var criticHasVerdictTool atomic.Bool
		var criticTools atomic.Value

		srv := auditNewLLMServer(t, func(req CapturedRequest, _ int) auditTurn {
			if auditIsSubagentRequest(req, "challenger") {
				criticReqCount.Add(1)
				criticPromptText.Store(allMessagesText(req))
				criticHasVerdictTool.Store(hasToolName(req, "verdict"))
				criticTools.Store(req.ToolNames)
				return auditToolTurn("v_pass", "verdict", map[string]any{"decision": "pass", "summary": "No critical or major issues found."})
			}
			rootReqCount.Add(1)
			return auditTextTurn("Deep draft answer addressing the question.")
		})
		auditAttachLLM(t, env, srv, 128000)

		sess := auditStartRPC(t, env, "--provider", "mock", "--model", "mock-coder", "--thinking", "low")

		if err := sess.Prompt("/deep " + userPrompt); err != nil {
			t.Fatalf("prompt /deep: %v", err)
		}
		if _, err := sess.DriveUntilSettled(15*time.Second, nil); err != nil {
			t.Fatalf("settle /deep: %v", err)
		}

		if criticReqCount.Load() != 1 {
			t.Fatalf("expected exactly 1 challenger critic invocation, got %d", criticReqCount.Load())
		}
		gotCriticPrompt, _ := criticPromptText.Load().(string)
		assertContains(t, gotCriticPrompt, userPrompt, "critic prompt must include user prompt")
		assertContains(t, gotCriticPrompt, "verdict tool", "critic prompt must tell the critic to record its verdict with the verdict tool")
		if !criticHasVerdictTool.Load() {
			tools, _ := criticTools.Load().([]string)
			t.Fatalf("expected the critic request to declare the verdict tool, got tools=%v", tools)
		}

		if rootReqCount.Load() != 1 {
			t.Fatalf("expected 1 root turn (no spurious refinement on a pass verdict), got %d", rootReqCount.Load())
		}

		// Single-shot /deep must restore previous thinking level ("low") after settling.
		if err := sess.Send(map[string]any{"type": "get_state"}); err != nil {
			t.Fatalf("send get_state: %v", err)
		}
		stateEv, err := sess.WaitForCommandResponse("get_state", 10*time.Second)
		if err != nil {
			t.Fatalf("get_state response: %v", err)
		}
		dataMap, _ := stateEv.Data["data"].(map[string]any)
		if gotLevel, _ := dataMap["thinkingLevel"].(string); gotLevel != "low" {
			t.Fatalf("expected single-shot /deep to restore thinkingLevel=%q, got %q (raw=%s)", "low", gotLevel, stateEv.Raw)
		}
	})

	t.Run("DeepFailVerdictTriggersRefinement", func(t *testing.T) {
		env := auditNewEnv(t)
		var criticCount atomic.Int32
		var rootReqCount atomic.Int32
		srv := auditNewLLMServer(t, func(req CapturedRequest, _ int) auditTurn {
			if auditIsSubagentRequest(req, "challenger") {
				criticCount.Add(1)
				return auditToolTurn("v_fail", "verdict", map[string]any{"decision": "fail", "summary": "- Fix off-by-one boundary error."})
			}
			n := rootReqCount.Add(1)
			if n == 1 {
				return auditTextTurn("Initial draft with boundary bug.")
			}
			return auditTextTurn("Refined final answer fixing off-by-one.")
		})
		auditAttachLLM(t, env, srv, 128000)

		sess := auditStartRPC(t, env, "--provider", "mock", "--model", "mock-coder")
		if err := sess.Prompt("/deep analyze boundary condition"); err != nil {
			t.Fatalf("prompt /deep: %v", err)
		}
		if _, err := sess.DriveUntilSettled(15*time.Second, nil); err != nil {
			t.Fatalf("settle /deep fail refinement: %v", err)
		}

		if got := criticCount.Load(); got != 1 {
			t.Fatalf("expected exactly 1 challenger critic invocation, got %d", got)
		}
		if rootReqCount.Load() < 2 {
			t.Fatalf("expected a fail verdict to trigger the refinement turn; got %d root turns", rootReqCount.Load())
		}
	})

	t.Run("GrillMeExitTransition", func(t *testing.T) {
		env := auditNewEnv(t)
		q := auditNewTurnQueue(
			auditTextTurn("PLAIN_FOLLOWUP_OK"),
			auditToolTurn("gq_final", "ask_question", map[string]any{
				"title": "Ready to proceed",
				"questions": []map[string]any{
					{
						"id":       "next_step",
						"question": "How would you like to proceed?",
						"options": []map[string]any{
							{"label": "Execute now", "recommended": true},
							{"label": "Create formal /plan"},
							{"label": "Run autonomously with /goal"},
							{"label": "Continue refining"},
						},
					},
				},
			}),
			auditTextTurn("Great, executing now."),
			auditTextTurn("PLAIN_FOLLOWUP_OK"),
		)
		srv := auditNewLLMServer(t, func(req CapturedRequest, _ int) auditTurn {
			return q.Next()
		})
		auditAttachLLM(t, env, srv, 128000)

		sess := auditStartRPC(t, env, "--provider", "mock", "--model", "mock-coder")
		onUI := func(ev JSONEvent) map[string]any {
			return auditUISelectOption(ev, "Execute now")
		}

		if err := sess.Prompt("/grill-me cache eviction strategy"); err != nil {
			t.Fatalf("prompt /grill-me: %v", err)
		}
		if _, err := sess.DriveUntilSettled(15*time.Second, onUI); err != nil {
			t.Fatalf("settle /grill-me: %v", err)
		}

		// Subsequent normal turn must not inject a fresh [WORKFLOW: /grill-me ACTIVE] block.
		const followupMarker = "regular follow-up after grill exit"
		if err := sess.Prompt(followupMarker); err != nil {
			t.Fatalf("prompt follow-up: %v", err)
		}
		if _, err := sess.DriveUntilSettled(15*time.Second, onUI); err != nil {
			t.Fatalf("settle follow-up: %v", err)
		}

		reqs := srv.Requests()
		if len(reqs) < 3 {
			t.Fatalf("expected >= 3 LLM requests, got %d", len(reqs))
		}
		lastReq := reqs[len(reqs)-1]
		afterFollowup := auditMessagesAfterSubstring(lastReq, followupMarker)
		if afterFollowup == "" {
			t.Fatalf("expected follow-up prompt %q in final LLM request", followupMarker)
		}
		assertNotContains(t, afterFollowup, "[WORKFLOW: /grill-me ACTIVE]", "/grill-me should exit cleanly after Execute now")
	})
}

// TestAuditTier1_CLIBrandingHelpAndDocs030Sync guards F32/F33:
// `upi --version` reports the version pinned in the repo VERSION file, `upi --help`
// documents `--remote` and µPi env vars, and README.md + docs/index.html document
// the µPi feature set. Guards against version-string drift: the version assertion
// reads VERSION instead of hardcoding a release, so it stays correct across bumps.
func TestAuditTier1_CLIBrandingHelpAndDocs030Sync(t *testing.T) {
	env := auditNewEnv(t)

	repoRoot, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatalf("resolve repoRoot: %v", err)
	}
	versionBytes, err := os.ReadFile(filepath.Join(repoRoot, "VERSION"))
	if err != nil {
		t.Fatalf("read VERSION: %v", err)
	}
	wantVersion := strings.TrimSpace(string(versionBytes))
	if wantVersion == "" {
		t.Fatalf("VERSION file is empty")
	}

	verRes := env.RunUPI("--version")
	assertExitZero(t, verRes)
	assertContains(t, verRes.Stdout, wantVersion, "upi --version reports VERSION file version")

	helpRes := env.RunUPI("--help")
	assertExitZero(t, helpRes)
	for _, want := range []string{"--remote", "PI_REMOTE", "PI_CHECKS", "MICROPI_CODING_AGENT_DIR"} {
		assertContains(t, helpRes.Stdout, want, "upi --help")
	}

	readmeBytes, err := os.ReadFile(filepath.Join(repoRoot, "README.md"))
	if err != nil {
		t.Fatalf("read README.md: %v", err)
	}
	readme := string(readmeBytes)
	readmeLower := strings.ToLower(readme)
	for _, want := range []string{"subagent", "/plan", "/goal", "/teamwork", "/deep", "/grill-me", "/remote"} {
		assertContains(t, readmeLower, want, "README.md feature sync")
	}
	if !strings.Contains(readme, "maxContextTokens") && !strings.Contains(readmeLower, "compaction limit") {
		t.Fatalf("README.md should document compaction limit / maxContextTokens")
	}

	htmlBytes, err := os.ReadFile(filepath.Join(repoRoot, "docs", "index.html"))
	if err != nil {
		t.Fatalf("read docs/index.html: %v", err)
	}
	html := string(htmlBytes)
	htmlLower := strings.ToLower(html)
	for _, want := range []string{"subagent", "/plan", "/goal", "/teamwork", "/deep", "/grill-me", "/remote"} {
		assertContains(t, htmlLower, want, "docs/index.html feature sync")
	}
	if !strings.Contains(html, "maxContextTokens") && !strings.Contains(htmlLower, "compaction limit") {
		t.Fatalf("docs/index.html should document compaction limit / maxContextTokens")
	}
}
