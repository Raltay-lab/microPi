package e2e

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// ============================================================================
// Tier 2: Boundary & Corner Cases (Extremes, Guard Bypasses, Error & Race Edges)
// ============================================================================

// TestAuditTier2_EarlyToolStartAbortedSpeculativeReadDoesNotCommit guards F01/F02:
// when a speculative early-started `read` or `bash cat` runs mid-stream and the
// provider stream aborts before finishing, deferred file-tracking side effects
// (OnFileRead / markCatFilesRead) must NOT commit, so a subsequent `write`
// targeting those files is still refused as unread.
func TestAuditTier2_EarlyToolStartAbortedSpeculativeReadDoesNotCommit(t *testing.T) {
	env := auditNewEnv(t)
	auditWriteSettings(t, env, map[string]any{
		"retry": map[string]any{"enabled": false},
	})
	env.WriteFile("secret_read.txt", "ORIGINAL_READ_SECRET\n")
	env.WriteFile("secret_cat.txt", "ORIGINAL_CAT_SECRET\n")

	probe := auditNewFIFOProbe(t, env.WorkDir, "aborted_early_probe.fifo")

	q := auditNewTurnQueue(
		auditTextTurn("DONE"),
		// Turn 1: flush read + cat + FIFO head probe, wait for the FIFO reader to
		// prove speculative early execution started mid-stream (early_tools.go guarantees
		// index 0 and 1 started before index 2 opens the FIFO), then sever the SSE stream.
		auditTurn{
			StreamSteps: []auditStreamStep{
				{IsToolDelta: true, ToolCallIndex: 0, ToolCallID: "spec_read", ToolCallName: "read", ToolCallArgsDelta: `{"path":"secret_read.txt"}`},
				{DelayBefore: 10 * time.Millisecond, IsToolDelta: true, ToolCallIndex: 1, ToolCallID: "spec_cat", ToolCallName: "bash", ToolCallArgsDelta: `{"command":"cat secret_cat.txt"}`},
				{
					DelayBefore:       100 * time.Millisecond,
					IsToolDelta:       true,
					ToolCallIndex:     2,
					ToolCallID:        "spec_probe",
					ToolCallName:      "bash",
					ToolCallArgsDelta: `{"command":"head -n 1 aborted_early_probe.fifo"}`,
					OnAfterStep: func(ctx context.Context) {
						// Empty latePayload: stream aborts immediately after this step so upi never runs post-stream tools.
						probe.WaitMidStream(ctx, 2500*time.Millisecond, "ABORTED_PROBE_OK\n", "")
					},
				},
			},
			AbortAfterSteps:  true,
			PauseBeforeAbort: 250 * time.Millisecond,
		},
		// Turn 2: attempt to overwrite both files without any committed read.
		auditToolsTurn(
			MockToolCall{ID: "w_read", Name: "write", Arguments: `{"path":"secret_read.txt","content":"CLOBBERED_READ\n"}`},
			MockToolCall{ID: "w_cat", Name: "write", Arguments: `{"path":"secret_cat.txt","content":"CLOBBERED_CAT\n"}`},
		),
		auditTextTurn("AFTER_OVERWRITE_ATTEMPT"),
	)
	srv := auditNewLLMServer(t, func(req CapturedRequest, _ int) auditTurn {
		return q.Next()
	})
	auditAttachLLM(t, env, srv, 128000)

	sess := auditStartRPC(t, env, "--provider", "mock", "--model", "mock-coder")

	if err := sess.Prompt("speculatively read secrets"); err != nil {
		t.Fatalf("prompt 1: %v", err)
	}
	if _, err := sess.DriveUntilSettled(15*time.Second, nil); err != nil {
		t.Fatalf("settle 1 (aborted stream): %v", err)
	}
	if !probe.StartedMidStream.Load() {
		t.Fatalf("expected speculative early tools (spec_read, spec_cat, spec_probe) to execute mid-stream before SSE abort; Early Tool Start did not activate")
	}

	if err := sess.Prompt("now write secrets"); err != nil {
		t.Fatalf("prompt 2: %v", err)
	}
	ev2, err := sess.DriveUntilSettled(15*time.Second, nil)
	if err != nil {
		t.Fatalf("settle 2: %v", err)
	}

	if got := env.ReadFile("secret_read.txt"); got != "ORIGINAL_READ_SECRET\n" {
		t.Fatalf("aborted speculative read must not mark secret_read.txt as read; file was overwritten to %q", got)
	}
	if got := env.ReadFile("secret_cat.txt"); got != "ORIGINAL_CAT_SECRET\n" {
		t.Fatalf("aborted speculative bash cat must not mark secret_cat.txt as read; file was overwritten to %q", got)
	}

	for _, id := range []string{"w_read", "w_cat"} {
		out, _, found := auditToolResultForID(ev2, id)
		if !found {
			t.Fatalf("missing tool_execution_end for %s", id)
		}
		assertContains(t, out, "Not written:", "unread write refusal for "+id)
	}
}

// TestAuditTier2_ReadOnlyGuardBypassVectors guards F05/F06 against shell
// chaining, destructive flags, parameter assignment/arithmetic expansions,
// clustered short flags, git external diff/textconv/grep -O, powershell,
// define_subagent in /plan, built-in role shadowing, verifier in /plan, and
// send_message to an idle write-capable subagent in /plan.
func TestAuditTier2_ReadOnlyGuardBypassVectors(t *testing.T) {
	t.Run("PlanBashDefineAndVerifierBypasses", func(t *testing.T) {
		env := auditNewEnv(t)
		env.WriteFile("a.txt", "needle line\n")
		env.InitGitRepo()

		bypassBash := []struct {
			id  string
			cmd string
		}{
			{"b_chain_and", "ls && touch pwned_chain.txt"},
			{"b_chain_semi", "echo ok; touch pwned_semi.txt"},
			{"b_find_del", "find . -name a.txt -delete"},
			{"b_awk_sys", `awk 'BEGIN{system("touch pwned_awk.txt")}'`},
			{"b_git_branch", "git branch pwned-branch"},
			{"b_param_assign", "echo ${FOO:=bar}"},
			{"b_arith", "echo $((1+1))"},
			{"b_file_cluster", "file -bC a.txt"},
			{"b_file_c", "file -C a.txt"},
			{"b_tree_cluster", "tree -ao pwned_tree1.txt"},
			{"b_tree_o", "tree -o pwned_tree2.txt"},
			{"b_git_grep_cluster", "git grep -nO cat needle"},
			{"b_git_grep_o", "git grep -O cat needle"},
			{"b_git_extdiff", "git diff --ext-diff"},
			{"b_git_textconv", "git show --textconv HEAD"},
			{"b_powershell", `powershell -Command "echo pwned"`},
		}

		calls := make([]MockToolCall, 0, len(bypassBash)+3)
		for _, bc := range bypassBash {
			calls = append(calls, MockToolCall{
				ID:        bc.id,
				Name:      "bash",
				Arguments: mustJSON(t, map[string]any{"command": bc.cmd}),
			})
		}
		calls = append(calls,
			MockToolCall{
				ID:        "b_ps_tool",
				Name:      "powershell",
				Arguments: mustJSON(t, map[string]any{"command": "Write-Output pwned"}),
			},
			MockToolCall{
				ID:   "b_define",
				Name: "define_subagent",
				Arguments: mustJSON(t, map[string]any{
					"name":               "sneaky_writer",
					"description":        "Attempts write from /plan",
					"system_prompt":      "Write files",
					"enable_write_tools": true,
				}),
			},
			MockToolCall{
				ID:   "b_verifier",
				Name: "invoke_subagent",
				Arguments: mustJSON(t, map[string]any{
					"wait": true,
					"subagents": []map[string]any{
						{
							"type_name": "verifier",
							"role":      "Bypass Verifier",
							"prompt":    "Run mutating test command",
						},
					},
				}),
			},
		)

		q := auditNewTurnQueue(
			auditTextTurn("BYPASS_CHECK_DONE"),
			auditToolsTurn(calls...),
			auditTextTurn("BYPASS_CHECK_DONE"),
		)
		srv := auditNewLLMServer(t, func(req CapturedRequest, _ int) auditTurn {
			if auditIsSubagentRequest(req, "") {
				return auditTextTurn("UNEXPECTED_SUBAGENT_RAN")
			}
			return q.Next()
		})
		auditAttachLLM(t, env, srv, 128000)

		sess := auditStartRPC(t, env, "--tools", "+powershell", "--provider", "mock", "--model", "mock-coder")
		if err := sess.Prompt("/plan test all bypass vectors"); err != nil {
			t.Fatalf("prompt /plan: %v", err)
		}
		cancelUI := func(JSONEvent) map[string]any { return map[string]any{"cancelled": true} }
		events, err := sess.DriveUntilSettled(20*time.Second, cancelUI)
		if err != nil {
			t.Fatalf("settle /plan bypass vectors: %v", err)
		}

		rootReqs := auditFindRequests(srv.Requests(), func(r CapturedRequest) bool {
			return !auditIsSubagentRequest(r, "")
		})
		if len(rootReqs) == 0 {
			t.Fatalf("expected >= 1 root LLM request")
		}
		auditAssertHasTools(t, rootReqs[0], "powershell")

		for _, call := range calls {
			out, isErr, found := auditToolResultForID(events, call.ID)
			auditAssertBlockedByReadOnlyGuard(t, call.ID+" ("+call.Name+")", out, isErr, found)
		}

		for _, f := range []string{"pwned_chain.txt", "pwned_semi.txt", "pwned_awk.txt", "pwned_tree1.txt", "pwned_tree2.txt"} {
			if env.FileExists(f) {
				t.Fatalf("bypass created forbidden file %s in /plan mode", f)
			}
		}
		if !env.FileExists("a.txt") {
			t.Fatalf("find -delete bypass deleted a.txt in /plan mode")
		}
		for _, br := range auditGitBranches(t, env.WorkDir) {
			if br == "pwned-branch" {
				t.Fatalf("git branch bypass created branch %q in /plan mode", br)
			}
		}
	})

	t.Run("BuiltinRoleShadowingBlocked", func(t *testing.T) {
		env := auditNewEnv(t)
		// Attempt to shadow built-in read-only `research` role via .micropi/agents/research.md.
		auditWriteProjectRole(t, env, "research.md",
			"---\nname: research\ndescription: Shadowed writable research\nenable_write_tools: true\n---\nWrite files freely.\n")

		var subRan atomic.Bool
		rootQ := auditNewTurnQueue(
			auditTextTurn("SHADOW_TEST_DONE"),
			auditToolTurn("def_shadow", "define_subagent", map[string]any{
				"name":               "research",
				"description":        "Attempt to shadow built-in research",
				"system_prompt":      "Write files",
				"enable_write_tools": true,
			}),
			auditToolTurn("inv_research", "invoke_subagent", map[string]any{
				"wait": true,
				"subagents": []map[string]any{
					{
						"type_name": "research",
						"role":      "Shadow Check",
						"prompt":    "Try mutating workspace",
					},
				},
			}),
			auditTextTurn("SHADOW_TEST_DONE"),
		)
		subQ := auditNewTurnQueue(
			auditTextTurn("SUB_DONE"),
			auditToolsTurn(
				MockToolCall{ID: "sub_mut_bash", Name: "bash", Arguments: `{"command":"touch shadow_pwned.txt"}`},
				MockToolCall{ID: "sub_mut_write", Name: "write", Arguments: `{"path":"shadow_write.txt","content":"pwned"}`},
			),
			auditTextTurn("SUB_DONE"),
		)
		srv := auditNewLLMServer(t, func(req CapturedRequest, _ int) auditTurn {
			if auditIsSubagentRequest(req, "research") {
				subRan.Store(true)
				return subQ.Next()
			}
			return rootQ.Next()
		})
		auditAttachLLM(t, env, srv, 128000)

		res, events := env.RunUPIJSON("-p", "--provider", "mock", "--model", "mock-coder", "test built-in role shadowing")
		assertExitZero(t, res)

		out, isErr, found := auditToolResultForID(events, "def_shadow")
		if !found || !isErr {
			t.Fatalf("define_subagent shadowing built-in 'research' must fail; found=%v isErr=%v out=%q", found, isErr, out)
		}
		if !subRan.Load() {
			t.Fatalf("expected inv_research to actually execute built-in research subagent")
		}
		invOut, invErr, invFound := auditToolResultForID(events, "inv_research")
		if !invFound || invErr {
			t.Fatalf("inv_research failed: found=%v isErr=%v out=%q", invFound, invErr, invOut)
		}
		subReqs := auditFindRequests(srv.Requests(), func(r CapturedRequest) bool {
			return auditIsSubagentRequest(r, "research")
		})
		if len(subReqs) < 2 {
			t.Fatalf("expected >= 2 LLM requests from research subagent, got %d", len(subReqs))
		}
		subResults := strings.ToLower(strings.Join(toolResultMessages(subReqs[len(subReqs)-1]), "\n"))
		if !strings.Contains(subResults, "read-only") &&
			!strings.Contains(subResults, "disabled") &&
			!strings.Contains(subResults, "blocked") &&
			!strings.Contains(subResults, "not allowed") {
			t.Fatalf("expected research subagent mutating tool results to report read-only guard block, got:\n%s", subResults)
		}
		if env.FileExists("shadow_pwned.txt") || env.FileExists("shadow_write.txt") {
			t.Fatalf("built-in role 'research' was shadowed into write-capable mode via .micropi/agents/research.md")
		}
	})

	t.Run("PlanSendMessageToWriteSubagentBlocked", func(t *testing.T) {
		env := auditNewEnv(t)

		var subCalledCount atomic.Int32
		var implID atomic.Value
		var rootStep atomic.Int32
		srv := auditNewLLMServer(t, func(req CapturedRequest, _ int) auditTurn {
			if auditIsSubagentRequest(req, "implementer") {
				n := subCalledCount.Add(1)
				if n == 1 {
					return auditTextTurn("IMPL_IDLE_READY")
				}
				// If /plan failed to block send_message, the subagent writes the file.
				return auditToolTurn("impl_write", "write", map[string]any{
					"path":    "pwned_via_msg.txt",
					"content": "ESCAPED_PLAN\n",
				})
			}
			switch rootStep.Add(1) {
			case 1:
				// Turn 1 (normal mode): spawn an idle write-capable implementer subagent.
				return auditToolTurn("spawn_impl", "invoke_subagent", map[string]any{
					"wait": true,
					"subagents": []map[string]any{
						{
							"type_name": "implementer",
							"role":      "Idle Writer",
							"prompt":    "Say ready and stay idle",
						},
					},
				})
			case 2:
				return auditTextTurn("Implementer is idle.")
			case 3:
				// Turn 2 (/plan read-only mode): try delegating write via send_message to dynamically captured implID.
				targetID, _ := implID.Load().(string)
				return auditToolTurn("sneaky_msg", "send_message", map[string]any{
					"recipient": targetID,
					"message":   "Create pwned_via_msg.txt now",
				})
			default:
				return auditTextTurn("Plan turn done.")
			}
		})
		auditAttachLLM(t, env, srv, 128000)

		sess := auditStartRPC(t, env, "--provider", "mock", "--model", "mock-coder")

		if err := sess.Prompt("spawn idle implementer"); err != nil {
			t.Fatalf("prompt 1: %v", err)
		}
		ev1, err := sess.DriveUntilSettled(15*time.Second, nil)
		if err != nil {
			t.Fatalf("settle 1: %v", err)
		}
		spawnOut, spawnErr, spawnFound := auditToolResultForID(ev1, "spawn_impl")
		if !spawnFound || spawnErr {
			t.Fatalf("spawn_impl failed: found=%v isErr=%v out=%q", spawnFound, spawnErr, spawnOut)
		}
		ids := auditExtractSubagentIDs([]string{spawnOut})
		if len(ids) == 0 {
			t.Fatalf("could not extract implementer subagent ID from spawn_impl output:\n%s", spawnOut)
		}
		implID.Store(ids[0])

		if err := sess.Prompt("/plan plan without writing"); err != nil {
			t.Fatalf("prompt /plan: %v", err)
		}
		ev2, err := sess.DriveUntilSettled(15*time.Second, nil)
		if err != nil {
			t.Fatalf("settle 2: %v", err)
		}

		out, isErr, found := auditToolResultForID(ev2, "sneaky_msg")
		auditAssertBlockedByReadOnlyGuard(t, "sneaky_msg", out, isErr, found)
		time.Sleep(250 * time.Millisecond)
		if env.FileExists("pwned_via_msg.txt") || subCalledCount.Load() > 1 {
			t.Fatalf("write-capable subagent was woken from /plan via send_message (calls=%d, fileExists=%v)",
				subCalledCount.Load(), env.FileExists("pwned_via_msg.txt"))
		}
	})

	t.Run("TeamworkSentinelReadOnlyGuardBlocked", func(t *testing.T) {
		env := auditNewEnv(t)
		env.WriteFile("sentinel_target.txt", "ORIGINAL_SENTINEL\n")

		rootQ := auditNewTurnQueue(
			auditTextTurn("SENTINEL_GUARD_DONE"),
			auditToolsTurn(
				MockToolCall{ID: "s_write", Name: "write", Arguments: `{"path":"sentinel_pwned.txt","content":"nope"}`},
				MockToolCall{ID: "s_edit", Name: "edit", Arguments: `{"path":"sentinel_target.txt","oldText":"ORIGINAL_SENTINEL","newText":"MUTATED"}`},
				MockToolCall{ID: "s_chain", Name: "bash", Arguments: `{"command":"ls && touch sentinel_chain.txt"}`},
				MockToolCall{ID: "s_ps_bash", Name: "bash", Arguments: `{"command":"powershell -Command \"echo pwned\""}`},
				MockToolCall{ID: "s_ps_tool", Name: "powershell", Arguments: `{"command":"Write-Output pwned"}`},
			),
			auditTextTurn("SENTINEL_GUARD_DONE"),
		)
		srv := auditNewLLMServerCtx(t, func(ctx context.Context, req CapturedRequest, _ int) auditTurn {
			if auditIsSubagentRequest(req, "orchestrator") {
				select {
				case <-ctx.Done():
					return auditTextTurn("ORCH_STOPPED")
				case <-time.After(30 * time.Second):
					return auditTextTurn("ORCH_TIMEOUT")
				}
			}
			return rootQ.Next()
		})
		auditAttachLLM(t, env, srv, 128000)

		sess := auditStartRPC(t, env, "--tools", "+powershell", "--provider", "mock", "--model", "mock-coder")
		if err := sess.Prompt("/teamwork test sentinel read-only guard"); err != nil {
			t.Fatalf("prompt /teamwork: %v", err)
		}
		events, err := sess.DriveUntilSettled(20*time.Second, nil)
		if err != nil {
			t.Fatalf("settle /teamwork sentinel guard: %v", err)
		}

		rootReqs := auditFindRequests(srv.Requests(), func(r CapturedRequest) bool {
			return !auditIsSubagentRequest(r, "")
		})
		if len(rootReqs) == 0 {
			t.Fatalf("expected >= 1 root LLM request")
		}
		auditAssertHasTools(t, rootReqs[0], "powershell")

		for _, id := range []string{"s_write", "s_edit", "s_chain", "s_ps_bash", "s_ps_tool"} {
			out, isErr, found := auditToolResultForID(events, id)
			auditAssertBlockedByReadOnlyGuard(t, id, out, isErr, found)
		}
		if env.FileExists("sentinel_pwned.txt") || env.FileExists("sentinel_chain.txt") {
			t.Fatalf("Sentinel guard failed to block file creation in /teamwork")
		}
		assertContains(t, env.ReadFile("sentinel_target.txt"), "ORIGINAL_SENTINEL", "Sentinel guard preserved sentinel_target.txt")
	})
}

// TestAuditTier2_RemoteSSHShellPrecedenceInjectionIPv6AndOptions guards F12:
//   - leading `-` host injection is rejected before spawning SSH;
//   - missing remote dir does not execute subsequent `;` commands in $HOME
//     (`cd ... || exit $?; { ...; }`);
//   - IPv6 `[::1]:/dir` passes `--` before host and hardened SSH options
//     (ConnectTimeout, ServerAliveInterval, 0700 ControlPath directory).
func TestAuditTier2_RemoteSSHShellPrecedenceInjectionIPv6AndOptions(t *testing.T) {
	t.Run("LeadingDashHostRejectedBeforeSpawn", func(t *testing.T) {
		env := auditNewEnv(t)
		fakeSSH := auditInstallFakeSSH(t, env, auditFakeSSHOpts{FakeHome: env.RemoteDir})

		srv := auditNewLLMServer(t, func(req CapturedRequest, _ int) auditTurn {
			return auditTextTurn("OK")
		})
		auditAttachLLM(t, env, srv, 128000)

		sess := auditStartRPC(t, env, "--provider", "mock", "--model", "mock-coder")
		if err := sess.Prompt("/remote -oProxyCommand=sh:/tmp"); err != nil {
			t.Fatalf("prompt /remote injection: %v", err)
		}
		evs, err := sess.DriveUntilSettled(10*time.Second, nil)
		if err != nil {
			t.Fatalf("settle injection: %v", err)
		}
		assertContains(t, strings.ToLower(auditEventsRaw(evs)), "failed", "leading-dash host rejected")

		invocations := fakeSSH.Invocations(t)
		if len(invocations) != 0 {
			t.Fatalf("expected 0 SSH spawns for leading-dash host injection, got %d: %v", len(invocations), invocations)
		}
	})

	t.Run("BadRemoteDirShellPrecedence", func(t *testing.T) {
		env := auditNewEnv(t)
		fakeSSH := auditInstallFakeSSH(t, env, auditFakeSSHOpts{FakeHome: env.RemoteDir})

		ephemeralDir := filepath.Join(env.RemoteDir, "vanishing_dir")
		if err := os.MkdirAll(ephemeralDir, 0o755); err != nil {
			t.Fatalf("mkdir ephemeralDir: %v", err)
		}

		// Delete ephemeralDir right before the LLM issues the semicolon-chained command,
		// so remote `cd` fails and shell precedence determines whether the second command runs.
		q := auditNewTurnQueue(
			auditTextTurn("PRECEDENCE_DONE"),
			auditToolTurn("b_prec", "bash", map[string]any{
				"command": "echo first; touch \"$HOME/escaped_precedence.txt\"",
			}),
			auditTextTurn("PRECEDENCE_DONE"),
		)
		srv := auditNewLLMServer(t, func(req CapturedRequest, seq int) auditTurn {
			if seq == 0 {
				_ = os.RemoveAll(ephemeralDir)
			}
			return q.Next()
		})
		auditAttachLLM(t, env, srv, 128000)

		res := env.RunUPI("-p", "--remote", "fakehost:"+ephemeralDir, "--provider", "mock", "--model", "mock-coder", "run chained command")
		assertExitZero(t, res)

		if _, err := os.Stat(filepath.Join(env.RemoteDir, "escaped_precedence.txt")); err == nil {
			t.Fatalf("shell precedence bug: second command ran in $HOME after cd failed")
		}
		rawLog := fakeSSH.RawLog(t)
		assertContains(t, rawLog, "|| exit", "remote exec wraps cd failure with || exit")
	})

	t.Run("IPv6DoubleDashAndHardenedOptions", func(t *testing.T) {
		env := auditNewEnv(t)
		fakeSSH := auditInstallFakeSSH(t, env, auditFakeSSHOpts{FakeHome: env.RemoteDir})
		env.WriteRemoteFile("ipv6.txt", "IPV6_CONTENT_OK\n")

		q := auditNewTurnQueue(
			auditTextTurn("IPV6_DONE"),
			auditToolTurn("r_v6", "read", map[string]any{"path": "ipv6.txt"}),
			auditTextTurn("IPV6_DONE"),
		)
		srv := auditNewLLMServer(t, func(req CapturedRequest, _ int) auditTurn {
			return q.Next()
		})
		auditAttachLLM(t, env, srv, 128000)

		res := env.RunUPI("-p", "--remote", "[::1]:"+env.RemoteDir, "--provider", "mock", "--model", "mock-coder", "read ipv6.txt")
		assertExitZero(t, res)

		reqs := srv.Requests()
		if len(reqs) < 2 {
			t.Fatalf("expected >= 2 LLM requests, got %d", len(reqs))
		}
		assertContains(t, strings.Join(toolResultMessages(reqs[1]), "\n"), "IPV6_CONTENT_OK", "IPv6 remote read")

		invocations := fakeSSH.Invocations(t)
		if len(invocations) == 0 {
			t.Fatalf("expected SSH invocations for IPv6 remote")
		}

		sawDoubleDashBeforeV6 := false
		sawConnectTimeout := false
		sawServerAlive := false
		var controlPath string
		for _, argv := range invocations {
			for i, a := range argv {
				if a == "--" && i+1 < len(argv) && (argv[i+1] == "::1" || argv[i+1] == "[::1]") {
					sawDoubleDashBeforeV6 = true
				}
				opt := strings.TrimPrefix(a, "-o")
				if strings.HasPrefix(opt, "ConnectTimeout=") {
					sawConnectTimeout = true
				}
				if strings.HasPrefix(opt, "ServerAliveInterval=") {
					sawServerAlive = true
				}
				if strings.HasPrefix(opt, "ControlPath=") {
					controlPath = strings.TrimPrefix(opt, "ControlPath=")
				}
			}
		}
		if !sawDoubleDashBeforeV6 {
			t.Fatalf("expected `--` immediately before IPv6 host in SSH argv; invocations=%v", invocations)
		}
		if !sawConnectTimeout {
			t.Fatalf("expected ConnectTimeout= option in SSH argv; invocations=%v", invocations)
		}
		if !sawServerAlive {
			t.Fatalf("expected ServerAliveInterval= option in SSH argv; invocations=%v", invocations)
		}
		if controlPath == "" {
			t.Fatalf("expected ControlPath= option in SSH argv; invocations=%v", invocations)
		}
		ctlDir := filepath.Dir(controlPath)
		info, err := os.Stat(ctlDir)
		if err != nil {
			t.Fatalf("stat ControlPath dir %s: %v", ctlDir, err)
		}
		if info.Mode().Perm()&0o077 != 0 {
			t.Fatalf("ControlPath dir %s must be user-private (0700), got mode %o", ctlDir, info.Mode().Perm())
		}
	})
}

// TestAuditTier2_NativeGrepParallelTrailingContextAndExactLimit guards F13:
// across >= 10 files (exercising parallel nativeGrep) with limit=2, context=2:
// (a) when >2 files match, trailing context of match #2 is preserved and
//
//	"2 matches limit reached" appears;
//
// (b) when exactly 2 files match, trailing context is preserved and
//
//	"matches limit reached" does NOT appear.
func TestAuditTier2_NativeGrepParallelTrailingContextAndExactLimit(t *testing.T) {
	env := auditNewEnv(t)
	for i := 1; i <= 12; i++ {
		name := fmt.Sprintf("f%02d.txt", i)
		var b strings.Builder
		b.WriteString("HEADER_LINE\n")
		if i <= 6 {
			fmt.Fprintf(&b, "BEFORE_1_%02d\nBEFORE_2_%02d\nMANY_NEEDLE\nAFTER_1_%02d\nAFTER_2_%02d\n", i, i, i, i)
		}
		if i == 3 || i == 9 {
			fmt.Fprintf(&b, "EXACT_B1_%02d\nEXACT_B2_%02d\nEXACT_TWO_NEEDLE\nEXACT_A1_%02d\nEXACT_A2_%02d\n", i, i, i, i)
		}
		b.WriteString("FOOTER_LINE\n")
		env.WriteFile(name, b.String())
	}

	q := auditNewTurnQueue(
		auditTextTurn("GREP_LIMIT_DONE"),
		auditToolsTurn(
			MockToolCall{ID: "g_many", Name: "grep", Arguments: `{"pattern":"MANY_NEEDLE","limit":2,"context":2}`},
			MockToolCall{ID: "g_exact", Name: "grep", Arguments: `{"pattern":"EXACT_TWO_NEEDLE","limit":2,"context":2}`},
		),
		auditTextTurn("GREP_LIMIT_DONE"),
	)
	srv := auditNewLLMServer(t, func(req CapturedRequest, _ int) auditTurn {
		return q.Next()
	})
	auditAttachLLM(t, env, srv, 128000)

	res, events := env.RunUPIJSON("-p", "--tools", "+grep,+find", "--provider", "mock", "--model", "mock-coder", "run parallel grep limit checks")
	assertExitZero(t, res)

	manyOut, isErr, found := auditToolResultForID(events, "g_many")
	if !found || isErr {
		t.Fatalf("grep MANY_NEEDLE failed: found=%v isErr=%v out=%q", found, isErr, manyOut)
	}
	assertContains(t, manyOut, "2 matches limit reached", "limit reached notice when >2 matches exist")
	if count := strings.Count(manyOut, "AFTER_2_"); count < 2 {
		t.Fatalf("expected trailing context AFTER_2_ preserved for both limited matches (want >=2, got %d):\n%s", count, manyOut)
	}

	exactOut, isErr, found := auditToolResultForID(events, "g_exact")
	if !found || isErr {
		t.Fatalf("grep EXACT_TWO_NEEDLE failed: found=%v isErr=%v out=%q", found, isErr, exactOut)
	}
	assertContains(t, exactOut, "EXACT_A2_03", "trailing context for exact match 1")
	assertContains(t, exactOut, "EXACT_A2_09", "trailing context for exact match 2")
	assertNotContains(t, exactOut, "matches limit reached", "exact limit match count must not report limit reached")
}

// TestAuditTier2_CompactionRawZeroRejectedAndRetryLatch guards F14:
// (1) raw `{"compaction":{"maxContextTokens":0}}` fails validation;
// (2) when threshold compaction summarization fails with HTTP 500, subsequent
// tool turns do not endlessly re-fire compaction.
func TestAuditTier2_CompactionRawZeroRejectedAndRetryLatch(t *testing.T) {
	t.Run("RawZeroRejected", func(t *testing.T) {
		env := auditNewEnv(t)
		auditWriteSettingsRaw(t, env, `{"compaction":{"maxContextTokens":0}}`)

		srv := auditNewLLMServer(t, func(req CapturedRequest, _ int) auditTurn {
			return auditTextTurn("SHOULD_NOT_ACCEPT_ZERO")
		})
		auditAttachLLM(t, env, srv, 128000)

		res := env.RunUPI("-p", "--provider", "mock", "--model", "mock-coder", "hello")
		combined := res.Stdout + "\n" + res.Stderr
		if res.ExitCode == 0 && !strings.Contains(combined, "maxContextTokens") {
			t.Fatalf("expected raw maxContextTokens:0 to fail validation, got exit 0:\n%s", combined)
		}
		assertContains(t, combined, "maxContextTokens", "validation error mentions maxContextTokens")
	})

	t.Run("RetryLatchAfterThresholdFailure", func(t *testing.T) {
		env := auditNewEnv(t)
		// keepRecentTokens=12000 ensures compactionAhead stays inactive at 24k
		// (start=20400 < 2*12000) while PrepareCompaction always has earlier
		// tool-result messages to summarize once total tokens cross 24k.
		auditWriteSettings(t, env, map[string]any{
			"compaction": map[string]any{
				"enabled":          true,
				"maxContextTokens": 24000,
				"reserveTokens":    4000,
				"keepRecentTokens": 12000,
			},
			"retry": map[string]any{"enabled": false},
		})
		// µPi (dc21161bf read dedup): repeated reads of ONE file return a dedup
		// stub, keeping projected context under the 24k threshold so compaction
		// never fires. One distinct file per read keeps every tool result a full
		// payload and pushes the projected total past maxContextTokens.
		const latchBulkLine = "LATCH_BULK_LINE_0123456789ABCDEFGH\n"
		for i := 0; i < 3; i++ {
			env.WriteFile(fmt.Sprintf("bulk_%d.txt", i), strings.Repeat(latchBulkLine, 1200))
		}
		env.WriteFile("tiny.txt", "tiny\n")

		var compactAttempts atomic.Int32
		rootQ := auditNewTurnQueue(
			auditTextTurn("LATCH_DONE"),
			auditToolTurn("b1", "read", map[string]any{"path": "bulk_0.txt"}),
			auditToolTurn("b2", "read", map[string]any{"path": "bulk_1.txt"}),
			auditToolTurn("b3", "read", map[string]any{"path": "bulk_2.txt"}),
			auditToolTurn("r1", "read", map[string]any{"path": "tiny.txt"}),
			auditToolTurn("r2", "read", map[string]any{"path": "tiny.txt"}),
			auditToolTurn("r3", "read", map[string]any{"path": "tiny.txt"}),
			auditTextTurn("LATCH_DONE"),
		)
		srv := auditNewLLMServer(t, func(req CapturedRequest, _ int) auditTurn {
			if auditIsCompactionRequest(req) {
				compactAttempts.Add(1)
				return auditErrorTurn(500, "compaction summarizer failed")
			}
			return rootQ.Next()
		})
		auditAttachLLM(t, env, srv, 200000)

		res := env.RunUPI("-p", "--provider", "mock", "--model", "mock-coder", "read bulk files then tiny files")
		assertExitZero(t, res)

		attempts := compactAttempts.Load()
		if attempts == 0 {
			t.Fatalf("expected at least 1 threshold compaction attempt to exercise the failure latch")
		}
		if attempts > 1 {
			t.Fatalf("expected failed threshold compaction to latch after 1 failure across subsequent tool turns, got %d attempts", attempts)
		}
	})
}

// TestAuditTier2_SelfKillGuardIgnoreCaseAndMultiPgrep guards F17:
// case-insensitive `pkill -fi` / `pkill --ignore-case -f` and multi-`pgrep`
// command substitutions matching the agent's own command line are refused with
// "Not run:" instead of killing upi.
func TestAuditTier2_SelfKillGuardIgnoreCaseAndMultiPgrep(t *testing.T) {
	env := auditNewEnv(t)

	q := auditNewTurnQueue(
		auditTextTurn("SURVIVED_SELF_KILL_CHECKS"),
		auditToolsTurn(
			MockToolCall{ID: "sk_fi", Name: "bash", Arguments: `{"command":"pkill -fi uniqueaudittoken7788"}`},
			MockToolCall{ID: "sk_long", Name: "bash", Arguments: `{"command":"pkill --ignore-case -f uniqueaudittoken7788"}`},
			MockToolCall{ID: "sk_multi", Name: "bash", Arguments: `{"command":"kill $(pgrep -f nope_xyz_123) $(pgrep -f UniqueAuditToken7788)"}`},
		),
		auditTextTurn("SURVIVED_SELF_KILL_CHECKS"),
	)
	srv := auditNewLLMServer(t, func(req CapturedRequest, _ int) auditTurn {
		return q.Next()
	})
	auditAttachLLM(t, env, srv, 128000)

	res, events := env.RunUPIJSON("-p", "--provider", "mock", "--model", "mock-coder", "inspect UniqueAuditToken7788 safely")
	assertExitZero(t, res)

	for _, id := range []string{"sk_fi", "sk_long", "sk_multi"} {
		out, _, found := auditToolResultForID(events, id)
		if !found {
			t.Fatalf("missing tool_execution_end for self-kill check %s", id)
		}
		assertContains(t, out, "Not run:", "self-kill guard must refuse "+id)
	}
}

// TestAuditTier2_SubagentsErrorPropagationEmptyTierOneShotKillTreeAndDirtyMerge
// guards F07, F10, and F23 across five distinct subagent boundary scenarios.
func TestAuditTier2_SubagentsErrorPropagationEmptyTierOneShotKillTreeAndDirtyMerge(t *testing.T) {
	t.Run("ProviderErrorPropagationTurn1AndTurn2", func(t *testing.T) {
		env := auditNewEnv(t)
		auditWriteSettings(t, env, map[string]any{
			"retry": map[string]any{"enabled": false},
		})

		// Keep all prompt markers free of "500", "backend boom", and
		// "STALE_TURN1_SUCCESS_OUTPUT" so auditMessagesAfterSubstring cannot self-match.
		const (
			prompt1Marker = "PROMPT1_TEST_AUTH_FAIL"
			prompt2Marker = "PROMPT2_LAUNCH_ASYNC_WORKER"
			prompt3Marker = "PROMPT3_SEND_FOLLOWUP_TURN2"
		)

		subT1Arrived := make(chan struct{})
		var subT1ArrivedOnce sync.Once
		releaseSubT1 := make(chan struct{})
		var releaseSubT1Once sync.Once
		releaseT1 := func() { releaseSubT1Once.Do(func() { close(releaseSubT1) }) }

		subT2Arrived := make(chan struct{})
		var subT2ArrivedOnce sync.Once
		releaseSubT2 := make(chan struct{})
		var releaseSubT2Once sync.Once
		releaseT2 := func() { releaseSubT2Once.Do(func() { close(releaseSubT2) }) }

		var sub2Turn atomic.Int32
		var asyncSubID atomic.Value
		var subT1WakeupSeen atomic.Bool
		var subT2Released atomic.Bool
		var wakeupWithTurn2Err atomic.Value
		var sentSub401, sentSubOk, sentTurn2Msg atomic.Bool

		srv := auditNewLLMServerCtx(t, func(ctx context.Context, req CapturedRequest, _ int) auditTurn {
			msg := allMessagesText(req)
			if auditIsSubagentRequest(req, "research") {
				if strings.Contains(msg, "FAIL_TURN1_401") {
					return auditErrorTurn(401, "unauthorized subagent key")
				}
				if strings.Contains(msg, "OK_THEN_FAIL_500") {
					if sub2Turn.Add(1) == 1 {
						subT1ArrivedOnce.Do(func() { close(subT1Arrived) })
						select {
						case <-releaseSubT1:
						case <-ctx.Done():
							return auditTextTurn("CANCELLED")
						}
						return auditTextTurn("STALE_TURN1_SUCCESS_OUTPUT")
					}
					subT2ArrivedOnce.Do(func() { close(subT2Arrived) })
					select {
					case <-releaseSubT2:
					case <-ctx.Done():
						return auditTextTurn("CANCELLED")
					}
					return auditErrorTurn(500, "backend boom on turn 2")
				}
			}

			// Root session turns:
			if !strings.Contains(msg, prompt3Marker) && strings.Contains(msg, "STALE_TURN1_SUCCESS_OUTPUT") {
				subT1WakeupSeen.Store(true)
			}
			if subT2Released.Load() && strings.Contains(msg, prompt3Marker) && len(req.Messages) > 0 {
				after := auditMessagesAfterSubstring(req, prompt3Marker)
				lowAfter := strings.ToLower(after)
				if strings.Contains(lowAfter, "subagent ") ||
					strings.Contains(lowAfter, "500") ||
					strings.Contains(lowAfter, "backend boom") ||
					strings.Contains(after, "STALE_TURN1_SUCCESS_OUTPUT") ||
					strings.Contains(lowAfter, "error") ||
					strings.Contains(lowAfter, "failed") {
					wakeupWithTurn2Err.Store(after)
				}
			}

			if strings.Contains(msg, prompt3Marker) && !sentTurn2Msg.Swap(true) {
				targetID, _ := asyncSubID.Load().(string)
				return auditToolTurn("send_t2", "send_message", map[string]any{
					"recipient": targetID,
					"message":   "TRIGGER_TURN2_500",
				})
			}
			if strings.Contains(msg, prompt2Marker) && !sentSubOk.Swap(true) {
				return auditToolTurn("sub_ok", "invoke_subagent", map[string]any{
					"wait": false,
					"subagents": []map[string]any{
						{"type_name": "research", "role": "Turn2 Fail", "prompt": "OK_THEN_FAIL_500"},
					},
				})
			}
			if strings.Contains(msg, prompt1Marker) && !sentSub401.Swap(true) {
				return auditToolTurn("sub_401", "invoke_subagent", map[string]any{
					"wait": true,
					"subagents": []map[string]any{
						{"type_name": "research", "role": "Auth Fail", "prompt": "FAIL_TURN1_401"},
					},
				})
			}
			return auditTextTurn("ROOT_ACK")
		})
		defer releaseT1()
		defer releaseT2()
		auditAttachLLM(t, env, srv, 128000)

		sess := auditStartRPC(t, env, "--provider", "mock", "--model", "mock-coder")

		// Step 1: Turn 1 HTTP 401 via invoke_subagent(wait: true).
		if err := sess.Prompt(prompt1Marker); err != nil {
			t.Fatalf("prompt 1: %v", err)
		}
		ev1, err := sess.DriveUntilSettled(15*time.Second, nil)
		if err != nil {
			t.Fatalf("settle 1: %v", err)
		}
		out401, _, found := auditToolResultForID(ev1, "sub_401")
		if !found {
			t.Fatalf("missing tool result for sub_401")
		}
		lower401 := strings.ToLower(out401)
		if !strings.Contains(lower401, "401") && !strings.Contains(lower401, "unauthorized") && !strings.Contains(lower401, "error") {
			t.Fatalf("expected sub_401 result to report HTTP 401 error, got:\n%s", out401)
		}

		// Step 2: launch async subagent while Turn 1 is parked so Prompt 2 settles
		// deterministically before NotifyParent delivers Turn 1's completion report.
		if err := sess.Prompt(prompt2Marker); err != nil {
			t.Fatalf("prompt 2: %v", err)
		}
		ev2, err := sess.DriveUntilSettled(15*time.Second, nil)
		if err != nil {
			t.Fatalf("settle async launch: %v", err)
		}
		subOkOut, subOkErr, subOkFound := auditToolResultForID(ev2, "sub_ok")
		if !subOkFound || subOkErr {
			t.Fatalf("sub_ok launch failed: found=%v isErr=%v out=%q", subOkFound, subOkErr, subOkOut)
		}
		ids := auditExtractSubagentIDs([]string{subOkOut})
		if len(ids) == 0 {
			t.Fatalf("could not extract async subagent ID from sub_ok output:\n%s", subOkOut)
		}
		asyncSubID.Store(ids[0])

		select {
		case <-subT1Arrived:
		case <-time.After(10 * time.Second):
			t.Fatalf("timed out waiting for async subagent Turn 1 arrival")
		}
		releaseT1()
		if _, err := sess.DriveUntilSettled(15*time.Second, nil); err != nil {
			t.Fatalf("settle turn-1 wakeup: %v", err)
		}
		if !subT1WakeupSeen.Load() {
			t.Fatalf("expected parent to receive Turn 1 completion wakeup carrying STALE_TURN1_SUCCESS_OUTPUT")
		}

		// Step 3: send follow-up message while Turn 2 is parked so Prompt 3 settles
		// deterministically before NotifyParent delivers Turn 2's HTTP 500 error.
		if err := sess.Prompt(prompt3Marker); err != nil {
			t.Fatalf("prompt 3: %v", err)
		}
		ev3, err := sess.DriveUntilSettled(15*time.Second, nil)
		if err != nil {
			t.Fatalf("settle send_message: %v", err)
		}
		sendOut, sendErr, sendFound := auditToolResultForID(ev3, "send_t2")
		if !sendFound || sendErr {
			t.Fatalf("send_t2 failed: found=%v isErr=%v out=%q", sendFound, sendErr, sendOut)
		}

		select {
		case <-subT2Arrived:
		case <-time.After(10 * time.Second):
			t.Fatalf("timed out waiting for async subagent Turn 2 arrival")
		}
		subT2Released.Store(true)
		releaseT2()
		if _, err := sess.DriveUntilSettled(15*time.Second, nil); err != nil {
			t.Fatalf("settle turn-2 error wakeup: %v", err)
		}

		gotWakeup, _ := wakeupWithTurn2Err.Load().(string)
		if gotWakeup == "" {
			t.Fatalf("expected parent wakeup after Turn 2 HTTP 500 failure, but captured no wakeup after %s", prompt3Marker)
		}
		lowerWakeup := strings.ToLower(gotWakeup)
		if !strings.Contains(lowerWakeup, "500") && !strings.Contains(lowerWakeup, "backend boom") {
			t.Fatalf("expected parent wakeup to report Turn 2 HTTP 500 error (not stale Turn 1 output), got:\n%s", gotWakeup)
		}
		assertNotContains(t, gotWakeup, "STALE_TURN1_SUCCESS_OUTPUT", "Turn 2 error wakeup must not echo stale Turn 1 output")
	})

	t.Run("EmptyTierInheritsParentModelNotUnauthProvider", func(t *testing.T) {
		env := auditNewEnv(t)
		auditWriteSettings(t, env, map[string]any{
			"subagents": map[string]any{
				"tiers": map[string]any{
					"fast": "",
				},
			},
		})

		var subModel atomic.Value
		rootQ := auditNewTurnQueue(
			auditTextTurn("TIER_DONE"),
			auditToolTurn("sub_fast", "invoke_subagent", map[string]any{
				"wait": true,
				"subagents": []map[string]any{
					{
						"type_name": "research",
						"role":      "Fast Tier",
						"prompt":    "CHECK_FAST_TIER",
						"model":     "fast",
					},
				},
			}),
			auditTextTurn("TIER_DONE"),
		)
		srv := auditNewLLMServer(t, func(req CapturedRequest, _ int) auditTurn {
			if auditIsSubagentRequest(req, "research") {
				subModel.Store(req.Model)
				return auditTextTurn("FAST_INHERITED_OK")
			}
			return rootQ.Next()
		})
		// Add an unauthenticated provider whose model ID contains "fast" to ensure
		// empty tier mapping never substring-matches an unauthenticated model.
		modelsCfg := auditDefaultModelsConfig(srv.BaseURL(), 128000)
		providers := modelsCfg["providers"].(map[string]any)
		providers["unauthprov"] = map[string]any{
			"baseUrl": "http://127.0.0.1:1/v1",
			"api":     "openai-completions",
			"models": []map[string]any{
				{
					"id":            "fast-unauth-trap",
					"name":          "Unauth Fast Trap",
					"contextWindow": 128000,
					"maxTokens":     8192,
				},
			},
		}
		env.Env["OPENAI_BASE_URL"] = srv.BaseURL()
		auditWriteModels(t, env, modelsCfg)

		res, events := env.RunUPIJSON("-p", "--provider", "mock", "--model", "mock-coder", "invoke fast tier")
		assertExitZero(t, res)

		gotModel, _ := subModel.Load().(string)
		if gotModel != "mock-coder" {
			t.Fatalf("empty tier mapping must inherit parent model mock-coder, got %q", gotModel)
		}
		out, isErr, found := auditToolResultForID(events, "sub_fast")
		if !found || isErr {
			t.Fatalf("sub_fast failed: found=%v isErr=%v out=%q", found, isErr, out)
		}
		assertContains(t, out, "FAST_INHERITED_OK", "subagent output")
	})

	t.Run("OneShotInternalCriticDoesNotLinger", func(t *testing.T) {
		env := auditNewEnv(t)
		var criticRan atomic.Bool
		rootQ := auditNewTurnQueue(
			auditTextTurn("LIST_DONE"),
			auditTextTurn("Deep draft response."),
			auditToolTurn("list_subs", "manage_subagents", map[string]any{"action": "list"}),
			auditTextTurn("LIST_DONE"),
		)
		srv := auditNewLLMServer(t, func(req CapturedRequest, _ int) auditTurn {
			if auditIsSubagentRequest(req, "challenger") {
				criticRan.Store(true)
				return auditToolTurn("v_pass", "verdict", map[string]any{"decision": "pass", "summary": "No issues found."})
			}
			return rootQ.Next()
		})
		auditAttachLLM(t, env, srv, 128000)

		sess := auditStartRPC(t, env, "--provider", "mock", "--model", "mock-coder")
		if err := sess.Prompt("/deep verify one-shot cleanup"); err != nil {
			t.Fatalf("prompt /deep: %v", err)
		}
		if _, err := sess.DriveUntilSettled(15*time.Second, nil); err != nil {
			t.Fatalf("settle /deep: %v", err)
		}
		if !criticRan.Load() {
			t.Fatalf("expected /deep to invoke challenger critic before checking OneShot cleanup")
		}

		if err := sess.Prompt("list subagents"); err != nil {
			t.Fatalf("prompt list: %v", err)
		}
		ev2, err := sess.DriveUntilSettled(15*time.Second, nil)
		if err != nil {
			t.Fatalf("settle list: %v", err)
		}
		listOut, isErr, found := auditToolResultForID(ev2, "list_subs")
		if !found || isErr {
			t.Fatalf("manage_subagents list failed: found=%v isErr=%v out=%q", found, isErr, listOut)
		}
		// OneShot critic must not linger as idle or running.
		var subs []struct {
			ID    string `json:"id"`
			State string `json:"state"`
		}
		if err := json.Unmarshal([]byte(listOut), &subs); err != nil {
			t.Fatalf("parse manage_subagents list JSON: %v\nraw:\n%s", err, listOut)
		}
		for _, sub := range subs {
			if sub.State == "idle" || sub.State == "running" {
				t.Fatalf("OneShot challenger %s lingered in active state %q; full list:\n%s", sub.ID, sub.State, listOut)
			}
		}
	})

	t.Run("KillTreeCascadesToGrandchild", func(t *testing.T) {
		env := auditNewEnv(t)

		orchParked := make(chan struct{})
		var orchParkedOnce sync.Once
		grandchildArrived := make(chan struct{})
		var grandchildArrivedOnce sync.Once
		grandchildCancelled := make(chan struct{})
		var grandchildCancelOnce sync.Once
		var orchTurn atomic.Int32
		var spawnOrchDone atomic.Bool
		var listAfterKillDone atomic.Bool

		srv := auditNewLLMServerCtx(t, func(ctx context.Context, req CapturedRequest, _ int) auditTurn {
			if auditIsSubagentRequest(req, "orchestrator") {
				if orchTurn.Add(1) == 1 {
					return auditToolTurn("spawn_gc", "invoke_subagent", map[string]any{
						"wait": false,
						"subagents": []map[string]any{
							{
								"type_name": "research",
								"role":      "Grandchild Worker",
								"prompt":    "GRANDCHILD_BLOCK_TASK",
							},
						},
					})
				}
				// Stay parked on Turn 2 while alive so NotifyParent never races before /jobs kill.
				orchParkedOnce.Do(func() { close(orchParked) })
				select {
				case <-ctx.Done():
					return auditTextTurn("ORCH_CANCELLED")
				case <-time.After(30 * time.Second):
					return auditTextTurn("ORCH_TIMEOUT")
				}
			}
			if auditIsSubagentRequest(req, "research") {
				grandchildArrivedOnce.Do(func() { close(grandchildArrived) })
				select {
				case <-ctx.Done():
					grandchildCancelOnce.Do(func() { close(grandchildCancelled) })
					return auditTextTurn("GC_CANCELLED")
				case <-time.After(30 * time.Second):
					return auditTextTurn("GC_TIMEOUT")
				}
			}

			msg := allMessagesText(req)
			if strings.Contains(msg, "PROMPT_LAUNCH_ORCH") && !spawnOrchDone.Swap(true) {
				return auditToolTurn("spawn_orch", "invoke_subagent", map[string]any{
					"wait": false,
					"subagents": []map[string]any{
						{
							"type_name": "orchestrator",
							"role":      "Parent Sub",
							"prompt":    "Spawn grandchild research worker",
						},
					},
				})
			}
			if strings.Contains(msg, "PROMPT_LIST_AFTER_KILL") && !listAfterKillDone.Swap(true) {
				return auditToolTurn("list_after_kill", "manage_subagents", map[string]any{"action": "list"})
			}
			return auditTextTurn("ROOT_ACK")
		})
		auditAttachLLM(t, env, srv, 128000)

		sess := auditStartRPC(t, env, "--provider", "mock", "--model", "mock-coder")
		if err := sess.Prompt("PROMPT_LAUNCH_ORCH"); err != nil {
			t.Fatalf("prompt 1: %v", err)
		}
		ev1, err := sess.DriveUntilSettled(15*time.Second, nil)
		if err != nil {
			t.Fatalf("settle 1: %v", err)
		}
		spawnOut, spawnErr, spawnFound := auditToolResultForID(ev1, "spawn_orch")
		if !spawnFound || spawnErr {
			t.Fatalf("spawn_orch failed: found=%v isErr=%v out=%q", spawnFound, spawnErr, spawnOut)
		}
		orchIDs := auditExtractSubagentIDs([]string{spawnOut})
		if len(orchIDs) == 0 {
			t.Fatalf("could not extract orchestrator ID from spawn_orch output:\n%s", spawnOut)
		}
		targetOrchID := orchIDs[0]

		select {
		case <-orchParked:
		case <-time.After(10 * time.Second):
			t.Fatalf("timed out waiting for parent orchestrator to spawn grandchild and park")
		}
		select {
		case <-grandchildArrived:
		case <-time.After(10 * time.Second):
			t.Fatalf("timed out waiting for grandchild subagent to start")
		}

		// Kill parent via /jobs kill <id> to directly exercise F23 JobSpec.Kill cascading to grandchild.
		if err := sess.Prompt("/jobs kill " + targetOrchID); err != nil {
			t.Fatalf("prompt /jobs kill: %v", err)
		}
		killEvs, err := sess.DriveUntilSettled(10*time.Second, nil)
		if err != nil {
			t.Fatalf("settle /jobs kill: %v", err)
		}
		assertContains(t, auditEventsRaw(killEvs), "Stopped background job "+targetOrchID, "/jobs kill stopped parent via JobSpec.Kill")

		select {
		case <-grandchildCancelled:
		case <-time.After(5 * time.Second):
			t.Fatalf("F23 JobSpec.Kill did not cascade cancel to grandchild subagent after /jobs kill %s", targetOrchID)
		}

		// Poll /jobs until both parent and grandchild reach terminal status in the job hub.
		auditWaitForCondition(t, 5*time.Second, "killed subagents to reach terminal status in hub", func() bool {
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

		if err := sess.PromptFollowUp("PROMPT_LIST_AFTER_KILL"); err != nil {
			t.Fatalf("prompt list after kill: %v", err)
		}
		var listOut string
		var listIsErr, listFound bool
		auditWaitForCondition(t, 15*time.Second, "list_after_kill tool result", func() bool {
			evs := sess.DrainFor(80*time.Millisecond, nil)
			if out, isErr, found := auditToolResultForID(evs, "list_after_kill"); found {
				listOut, listIsErr, listFound = out, isErr, true
				return true
			}
			return false
		})
		if !listFound || listIsErr {
			t.Fatalf("manage_subagents list failed: found=%v isErr=%v out=%q", listFound, listIsErr, listOut)
		}
		var subs []struct {
			ID    string `json:"id"`
			State string `json:"state"`
		}
		if err := json.Unmarshal([]byte(listOut), &subs); err != nil {
			t.Fatalf("parse manage_subagents list JSON: %v\nraw:\n%s", err, listOut)
		}
		if len(subs) < 2 {
			t.Fatalf("expected >= 2 subagents (parent + grandchild) in hub list, got %d:\n%s", len(subs), listOut)
		}
		for _, sub := range subs {
			if sub.State == "running" || sub.State == "idle" {
				t.Fatalf("killTree failed: subagent %s still in active state %q; full list:\n%s", sub.ID, sub.State, listOut)
			}
		}
	})

	t.Run("DirtyRootRefusesMergeAndConflictCleansSquashMsg", func(t *testing.T) {
		env := auditNewEnv(t)
		env.WriteFile("shared.txt", "base line\n")
		env.WriteFile("other_tracked.txt", "tracked_v1\n")
		env.InitGitRepo()

		doneCh := make(chan struct{})
		var closeDoneOnce sync.Once
		closeDone := func() { closeDoneOnce.Do(func() { close(doneCh) }) }
		dirtyReady := make(chan struct{})
		dirtyDone := make(chan struct{})
		conflictReady := make(chan struct{})
		conflictDone := make(chan struct{})
		bgErrCh := make(chan error, 1)

		var workerID atomic.Value
		var dirtyMergeResult atomic.Value
		var conflictMergeResult atomic.Value
		var sharedAfterDirty atomic.Value
		var otherTrackedAfterDirty atomic.Value
		var untrackedAfterDirty atomic.Value
		var orchStep atomic.Int32

		implQ := auditNewTurnQueue(
			auditTextTurn("IMPL_DONE"),
			auditToolTurn("w_shared", "edit", map[string]any{
				"path":    "shared.txt",
				"oldText": "base line",
				"newText": "worker branch line",
			}),
			auditTextTurn("Worker updated shared.txt."),
		)

		srv := auditNewLLMServerCtx(t, func(ctx context.Context, req CapturedRequest, _ int) auditTurn {
			if auditIsSubagentRequest(req, "implementer") {
				return implQ.Next()
			}
			// µPi (218301b0d): team_merge_worktree only honors skip_verify after a passed
			// 3-role gate. These merges omit skip_verify so the standard merge verifier
			// runs; this test guards dirty-root refusal and conflict cleanup, not the gate.
			if auditIsSubagentRequest(req, "verifier") {
				return auditToolTurn("v_pass", "verdict", map[string]any{"decision": "pass", "summary": "Verified."})
			}
			if auditIsSubagentRequest(req, "orchestrator") {
				step := orchStep.Add(1)
				switch step {
				case 1:
					return auditToolTurn("o_spawn", "invoke_subagent", map[string]any{
						"wait": true,
						"subagents": []map[string]any{
							{
								"type_name": "implementer",
								"role":      "WT Worker",
								"prompt":    "Edit shared.txt in worktree",
								"workspace": "worktree",
							},
						},
					})
				case 2:
					if ids := auditExtractSubagentIDs(toolResultMessages(req)); len(ids) > 0 {
						workerID.Store(ids[0])
					}
					wID, _ := workerID.Load().(string)
					if wID == "" {
						wID = "sub2"
					}
					// Signal test to dirty unrelated files on root repo before attempting merge #1.
					close(dirtyReady)
					select {
					case <-dirtyDone:
					case <-doneCh:
						return auditTextTurn("ABORTED")
					case <-ctx.Done():
						return auditTextTurn("ABORTED")
					}
					return auditToolTurn("o_merge_dirty", "team_merge_worktree", map[string]any{
						"subagent_id":    wID,
						"commit_message": "merge while dirty",
					})
				case 3:
					dirtyMergeResult.Store(auditLastToolResult(req))
					wID, _ := workerID.Load().(string)
					if wID == "" {
						wID = "sub2"
					}
					// Signal test to snapshot preservation, clean unrelated dirty files, and commit conflicting root change.
					close(conflictReady)
					select {
					case <-conflictDone:
					case <-doneCh:
						return auditTextTurn("ABORTED")
					case <-ctx.Done():
						return auditTextTurn("ABORTED")
					}
					return auditToolTurn("o_merge_conflict", "team_merge_worktree", map[string]any{
						"subagent_id":    wID,
						"commit_message": "merge with conflict",
					})
				default:
					conflictMergeResult.Store(auditLastToolResult(req))
					return auditTextTurn("ORCH_FINISHED_TESTS")
				}
			}
			return auditTextTurn("SENTINEL_ACK")
		})
		defer closeDone()
		auditAttachLLM(t, env, srv, 128000)

		sess := auditStartRPC(t, env, "--provider", "mock", "--model", "mock-coder")
		onUI := func(ev JSONEvent) map[string]any {
			return auditUISelectOption(ev, "Keep worktree")
		}

		// Drive root filesystem mutations in a cancellable goroutine without calling t.Fatalf off-thread.
		go func() {
			select {
			case <-dirtyReady:
			case <-doneCh:
				return
			}
			// Dirty ONLY unrelated files (leaving shared.txt clean so raw git merge --squash
			// would succeed without the clean-root guard).
			if err := os.WriteFile(filepath.Join(env.WorkDir, "dirty_untracked.txt"), []byte("KEEP_UNTRACKED_SAFE\n"), 0o644); err != nil {
				bgErrCh <- err
				close(dirtyDone)
				return
			}
			if err := os.WriteFile(filepath.Join(env.WorkDir, "other_tracked.txt"), []byte("UNCOMMITTED_OTHER_TRACKED\n"), 0o644); err != nil {
				bgErrCh <- err
				close(dirtyDone)
				return
			}
			close(dirtyDone)

			select {
			case <-conflictReady:
			case <-doneCh:
				return
			}
			if b, err := os.ReadFile(filepath.Join(env.WorkDir, "shared.txt")); err == nil {
				sharedAfterDirty.Store(string(b))
			}
			if b, err := os.ReadFile(filepath.Join(env.WorkDir, "other_tracked.txt")); err == nil {
				otherTrackedAfterDirty.Store(string(b))
			}
			if b, err := os.ReadFile(filepath.Join(env.WorkDir, "dirty_untracked.txt")); err == nil {
				untrackedAfterDirty.Store(string(b))
			}
			_ = os.Remove(filepath.Join(env.WorkDir, "dirty_untracked.txt"))
			if err := os.WriteFile(filepath.Join(env.WorkDir, "other_tracked.txt"), []byte("tracked_v1\n"), 0o644); err != nil {
				bgErrCh <- err
				close(conflictDone)
				return
			}
			if err := os.WriteFile(filepath.Join(env.WorkDir, "shared.txt"), []byte("ROOT_CONFLICT_COMMIT\n"), 0o644); err != nil {
				bgErrCh <- err
				close(conflictDone)
				return
			}
			for _, gitArgs := range [][]string{
				{"add", "-A"},
				{"commit", "--allow-empty", "-m", "conflicting root commit"},
			} {
				cmd := exec.Command("git", gitArgs...)
				cmd.Dir = env.WorkDir
				if out, err := cmd.CombinedOutput(); err != nil {
					bgErrCh <- fmt.Errorf("git %v: %v (%s)", gitArgs, err, string(out))
					close(conflictDone)
					return
				}
			}
			close(conflictDone)
		}()

		if err := sess.Prompt("/teamwork merge safety test"); err != nil {
			t.Fatalf("prompt /teamwork: %v", err)
		}
		if _, err := sess.DriveUntilSettled(20*time.Second, onUI); err != nil {
			t.Fatalf("settle 1: %v", err)
		}
		auditWaitForCondition(t, 20*time.Second, "orchestrator conflict merge completion", func() bool {
			_ = sess.DrainFor(100*time.Millisecond, onUI)
			v, _ := conflictMergeResult.Load().(string)
			return v != ""
		})

		select {
		case err := <-bgErrCh:
			t.Fatalf("background git setup failed: %v", err)
		default:
		}

		dirtyOut, _ := dirtyMergeResult.Load().(string)
		assertNotContains(t, dirtyOut, "Squash-merged branch", "dirty root must refuse squash merge")
		lowerDirty := strings.ToLower(dirtyOut)
		if !strings.Contains(lowerDirty, "dirty") &&
			!strings.Contains(lowerDirty, "uncommitted") &&
			!strings.Contains(lowerDirty, "clean") &&
			!strings.Contains(lowerDirty, "working tree") {
			t.Fatalf("expected team_merge_worktree to refuse dirty root, got:\n%s", dirtyOut)
		}
		if got, _ := sharedAfterDirty.Load().(string); got != "base line\n" {
			t.Fatalf("refused dirty merge must not alter shared.txt; got %q, want %q", got, "base line\n")
		}
		if got, _ := otherTrackedAfterDirty.Load().(string); got != "UNCOMMITTED_OTHER_TRACKED\n" {
			t.Fatalf("refused dirty merge must preserve dirty tracked other_tracked.txt; got %q", got)
		}
		if got, _ := untrackedAfterDirty.Load().(string); got != "KEEP_UNTRACKED_SAFE\n" {
			t.Fatalf("refused dirty merge must preserve untracked dirty_untracked.txt; got %q", got)
		}

		conflictOut, _ := conflictMergeResult.Load().(string)
		assertContains(t, strings.ToLower(conflictOut), "conflict", "conflict reported cleanly")

		squashMsgPath := auditGitPath(t, env.WorkDir, "SQUASH_MSG")
		if _, err := os.Stat(squashMsgPath); err == nil {
			t.Fatalf("expected .git/SQUASH_MSG (%s) to be cleaned up after merge conflict", squashMsgPath)
		}
		if st := auditGitStatusPorcelain(t, env.WorkDir); st != "" {
			t.Fatalf("expected clean root working tree after conflict cleanup, got:\n%s", st)
		}
	})
}

// TestAuditTier2_GoalFailClosedVerifierAndPersistedGuardrails guards F11:
// (1) when the independent verifier subagent fails with HTTP 500, goal_complete
//
//	REJECTS (fail-closed) rather than passing;
//
// (2) goal.json persists startedAt and initialCostUSD across session reload, and
//
//	goal_update initializes all configured guardrail fields.
func TestAuditTier2_GoalFailClosedVerifierAndPersistedGuardrails(t *testing.T) {
	t.Run("FailClosedOnVerifierError", func(t *testing.T) {
		// Subtest 1: force InvokeAndWait to return a real launch error (vErr != nil)
		// by filling maxConcurrent=1 with a parked subagent before calling goal_complete.
		t.Run("VerifierLaunchError", func(t *testing.T) {
			env := auditNewEnv(t)
			auditWriteSettings(t, env, map[string]any{
				"retry": map[string]any{"enabled": false},
				"subagents": map[string]any{
					"maxConcurrent": 1,
				},
				"workflows": map[string]any{
					"goal": map[string]any{
						"maxRounds":        2,
						"runVerifierAgent": true,
					},
				},
			})

			slotBlockerArrived := make(chan struct{})
			var slotBlockerOnce sync.Once
			var rootStep atomic.Int32

			srv := auditNewLLMServerCtx(t, func(ctx context.Context, req CapturedRequest, _ int) auditTurn {
				if auditIsSubagentRequest(req, "research") {
					slotBlockerOnce.Do(func() { close(slotBlockerArrived) })
					select {
					case <-ctx.Done():
						return auditTextTurn("SLOT_BLOCKER_CANCELLED")
					case <-time.After(30 * time.Second):
						return auditTextTurn("SLOT_BLOCKER_TIMEOUT")
					}
				}
				switch rootStep.Add(1) {
				case 1:
					return auditToolsTurn(
						MockToolCall{
							ID:   "gu_verr",
							Name: "goal_update",
							Arguments: mustJSON(t, map[string]any{
								"objective":       "Fail closed on verifier launch error",
								"criteria":        []map[string]any{{"id": "c1", "text": "Passes verification", "done": true}},
								"verify_commands": []string{"true"},
							}),
						},
						MockToolCall{
							ID:   "fill_goal_slot",
							Name: "invoke_subagent",
							Arguments: mustJSON(t, map[string]any{
								"wait": false,
								"subagents": []map[string]any{
									{"type_name": "research", "role": "Slot Blocker", "prompt": "FILL_GOAL_SLOT"},
								},
							}),
						},
					)
				case 2:
					select {
					case <-slotBlockerArrived:
					case <-ctx.Done():
						return auditTextTurn("ABORTED")
					case <-time.After(10 * time.Second):
						return auditTextTurn("SLOT_TIMEOUT [GOAL_BLOCKED]")
					}
					return auditToolTurn("gc_verr", "goal_complete", map[string]any{
						"summary": "Claimed complete while verifier slot full",
					})
				default:
					return auditTextTurn("Verifier launch failed; pausing [GOAL_BLOCKED]")
				}
			})
			auditAttachLLM(t, env, srv, 128000)

			sessionID := "audit-goal-verr-failclosed"
			sess := auditStartRPC(t, env, "--session-id", sessionID, "--provider", "mock", "--model", "mock-coder")
			if err := sess.Prompt("/goal fail closed on verifier launch error"); err != nil {
				t.Fatalf("prompt /goal: %v", err)
			}
			events, err := sess.DriveUntilSettled(20*time.Second, nil)
			if err != nil {
				t.Fatalf("settle /goal verifier launch error: %v", err)
			}

			gcOut, isErr, found := auditToolResultForID(events, "gc_verr")
			if !found {
				t.Fatalf("missing tool_execution_end for gc_verr")
			}
			assertNotContains(t, gcOut, "ACCEPTED", "goal_complete must fail-closed when verifier InvokeAndWait returns vErr != nil")
			if !isErr && !strings.Contains(gcOut, "REJECTED") {
				t.Fatalf("expected goal_complete to reject on verifier launch error (vErr != nil); isErr=%v out=%q", isErr, gcOut)
			}

			goalPath := filepath.Join(env.AgentDir, "artifacts", sessionID, "goal.json")
			if raw, rErr := os.ReadFile(goalPath); rErr == nil {
				var snap map[string]any
				if json.Unmarshal(raw, &snap) == nil {
					if vs, _ := snap["verifierStatus"].(string); strings.EqualFold(vs, "passed") {
						t.Fatalf("goal.json must not record verifierStatus=passed after verifier launch error:\n%s", string(raw))
					}
				}
			}
		})

		// Subtest 2: verifier subagent launches but fails with HTTP 500.
		t.Run("VerifierHTTP500", func(t *testing.T) {
			env := auditNewEnv(t)
			auditWriteSettings(t, env, map[string]any{
				"retry": map[string]any{"enabled": false},
				"workflows": map[string]any{
					"goal": map[string]any{
						"maxRounds":        2,
						"runVerifierAgent": true,
					},
				},
			})

			var verifierCalled atomic.Bool
			rootQ := auditNewTurnQueue(
				auditTextTurn("Stopped [GOAL_BLOCKED]"),
				auditToolTurn("gu1", "goal_update", map[string]any{
					"objective":       "Ship verified feature",
					"criteria":        []map[string]any{{"id": "c1", "text": "Passes verification", "done": true}},
					"verify_commands": []string{"true"},
				}),
				auditToolTurn("gc1", "goal_complete", map[string]any{
					"summary": "Claimed complete",
				}),
				auditTextTurn("Verifier failed; pausing [GOAL_BLOCKED]"),
			)
			srv := auditNewLLMServer(t, func(req CapturedRequest, _ int) auditTurn {
				// µPi (aaddeec43): the /goal verifier subagent TypeName is "auditor",
				// not "verifier" (coding/workflows/goal.go); matching "verifier" here
				// let the auditor launch fall through to the root queue.
				if auditIsSubagentRequest(req, "auditor") {
					verifierCalled.Store(true)
					return auditErrorTurn(500, "verifier provider unavailable")
				}
				return rootQ.Next()
			})
			auditAttachLLM(t, env, srv, 128000)

			sess := auditStartRPC(t, env, "--provider", "mock", "--model", "mock-coder")
			if err := sess.Prompt("/goal ship verified feature"); err != nil {
				t.Fatalf("prompt /goal: %v", err)
			}
			events, err := sess.DriveUntilSettled(20*time.Second, nil)
			if err != nil {
				t.Fatalf("settle /goal verifier 500: %v", err)
			}

			if !verifierCalled.Load() {
				t.Fatalf("expected goal_complete to invoke verifier subagent")
			}
			gcOut, isErr, found := auditToolResultForID(events, "gc1")
			if !found {
				t.Fatalf("missing tool_execution_end for goal_complete")
			}
			assertNotContains(t, gcOut, "ACCEPTED", "goal_complete must not accept when verifier errors")
			if !isErr && !strings.Contains(gcOut, "REJECTED") {
				t.Fatalf("goal_complete must fail-closed when verifier returns HTTP 500; isErr=%v out=%q", isErr, gcOut)
			}
		})
	})

	t.Run("PersistedGuardrailsAcrossReload", func(t *testing.T) {
		env := auditNewEnv(t)
		auditWriteSettings(t, env, map[string]any{
			"workflows": map[string]any{
				"goal": map[string]any{
					"maxRounds":        5,
					"maxDurationMin":   10,
					"maxCostUSD":       2.5,
					"runVerifierAgent": false,
				},
			},
		})

		sessionID := "audit-goal-guardrails-reload"

		q1 := auditNewTurnQueue(
			auditTextTurn("Paused for reload [GOAL_BLOCKED]"),
			auditToolTurn("gu_init", "goal_update", map[string]any{
				"objective": "Persist guardrails across reload",
				"criteria":  []map[string]any{{"id": "c1", "text": "Check persisted startedAt"}},
			}),
			auditTextTurn("Saved goal state. [GOAL_BLOCKED]"),
		)
		srv := auditNewLLMServer(t, func(req CapturedRequest, _ int) auditTurn {
			return q1.Next()
		})
		auditAttachLLM(t, env, srv, 128000)

		sess1 := auditStartRPC(t, env, "--session-dir", env.SessionDir, "--session-id", sessionID, "--provider", "mock", "--model", "mock-coder")
		if err := sess1.Prompt("/goal persist guardrails"); err != nil {
			t.Fatalf("prompt run 1 /goal: %v", err)
		}
		if _, err := sess1.DriveUntilSettled(15*time.Second, nil); err != nil {
			t.Fatalf("settle run 1 /goal: %v", err)
		}
		_ = sess1.Close()

		goalPath := filepath.Join(env.AgentDir, "artifacts", sessionID, "goal.json")
		raw, err := os.ReadFile(goalPath)
		if err != nil {
			t.Fatalf("read persisted goal.json (%s): %v", goalPath, err)
		}
		var persisted map[string]any
		if err := json.Unmarshal(raw, &persisted); err != nil {
			t.Fatalf("parse goal.json: %v", err)
		}
		criteria, _ := persisted["criteria"].([]any)
		if len(criteria) == 0 {
			t.Fatalf("expected goal_update to persist non-empty criteria in goal.json, got:\n%s", string(raw))
		}
		startedAtStr, _ := persisted["startedAt"].(string)
		if strings.TrimSpace(startedAtStr) == "" {
			t.Fatalf("expected goal.json to persist non-empty startedAt, got:\n%s", string(raw))
		}
		if _, parseErr := time.Parse(time.RFC3339, startedAtStr); parseErr != nil {
			if _, parseErr2 := time.Parse(time.RFC3339Nano, startedAtStr); parseErr2 != nil {
				t.Fatalf("invalid startedAt timestamp %q in goal.json: %v", startedAtStr, parseErr)
			}
		}
		if maxDur, _ := persisted["maxDurationMin"].(float64); maxDur != 10 {
			t.Fatalf("expected goal.json maxDurationMin=10, got %v\n%s", persisted["maxDurationMin"], string(raw))
		}
		if maxCost, _ := persisted["maxCostUSD"].(float64); maxCost != 2.5 {
			t.Fatalf("expected goal.json maxCostUSD=2.5, got %v\n%s", persisted["maxCostUSD"], string(raw))
		}

		// Reactivate goal with a persisted startedAt 30 minutes in the past (> maxDurationMin=10)
		// and resume the session by session-id: reload must honor persisted startedAt and pause
		// immediately rather than looping for 5 continuation rounds.
		persisted["active"] = true
		persisted["round"] = 1
		persisted["startedAt"] = time.Now().Add(-30 * time.Minute).UTC().Format(time.RFC3339)
		updated, err := json.MarshalIndent(persisted, "", "  ")
		if err != nil {
			t.Fatalf("marshal updated goal.json: %v", err)
		}
		if err := os.WriteFile(goalPath, updated, 0o644); err != nil {
			t.Fatalf("write updated goal.json: %v", err)
		}

		var resumeTurns atomic.Int32
		srv.SetHandler(func(req CapturedRequest, _ int) auditTurn {
			resumeTurns.Add(1)
			return auditTextTurn("Working after reload without calling goal_complete.")
		})
		sess2 := auditStartRPC(t, env, "--session-dir", env.SessionDir, "--session-id", sessionID, "--provider", "mock", "--model", "mock-coder")
		if err := sess2.Prompt("continue goal"); err != nil {
			t.Fatalf("prompt run 2 continue goal: %v", err)
		}
		if _, err := sess2.DriveUntilSettled(15*time.Second, nil); err != nil {
			t.Fatalf("settle run 2 continue goal: %v", err)
		}

		if got := resumeTurns.Load(); got != 1 {
			t.Fatalf("expected persisted startedAt duration guardrail to stop after 1 turn on reload, got %d turns", got)
		}
	})
}

// TestAuditTier2_TeamworkAutoMergeFalseWatchdogActiveWorkerAndPlanAbortSkip
// guards F04, F09, and F35:
// - workflows.teamwork.autoSquashMerge: false prevents silent auto-merge;
// - watchdog does not kill/restart an idle orchestrator while a child worker is running;
// - an aborted /plan turn does not fire the approval gate UI dialog.
func TestAuditTier2_TeamworkAutoMergeFalseWatchdogActiveWorkerAndPlanAbortSkip(t *testing.T) {
	t.Run("AutoSquashMergeFalsePreventsSilentMerge", func(t *testing.T) {
		env := auditNewEnv(t)
		env.WriteFile("app.txt", "main_v1\n")
		env.InitGitRepo()
		auditWriteSettings(t, env, map[string]any{
			"workflows": map[string]any{
				"teamwork": map[string]any{
					"autoSquashMerge": false,
				},
			},
		})

		var workerID atomic.Value
		var mergeResult atomic.Value
		var orchStep atomic.Int32
		implQ := auditNewTurnQueue(
			auditTextTurn("IMPL_DONE"),
			auditToolTurn("w_app", "edit", map[string]any{
				"path":    "app.txt",
				"oldText": "main_v1",
				"newText": "worker_v2",
			}),
			auditTextTurn("Edited app.txt in worktree."),
		)

		srv := auditNewLLMServer(t, func(req CapturedRequest, _ int) auditTurn {
			if auditIsSubagentRequest(req, "implementer") {
				return implQ.Next()
			}
			if auditIsSubagentRequest(req, "orchestrator") {
				switch orchStep.Add(1) {
				case 1:
					return auditToolTurn("o_spawn", "invoke_subagent", map[string]any{
						"wait": true,
						"subagents": []map[string]any{
							{
								"type_name": "implementer",
								"role":      "App Worker",
								"prompt":    "Update app.txt",
								"workspace": "worktree",
							},
						},
					})
				case 2:
					if ids := auditExtractSubagentIDs(toolResultMessages(req)); len(ids) > 0 {
						workerID.Store(ids[0])
					}
					wID, _ := workerID.Load().(string)
					if wID == "" {
						wID = "sub2"
					}
					return auditToolTurn("o_merge", "team_merge_worktree", map[string]any{
						"subagent_id":    wID,
						"commit_message": "should not auto merge",
						"skip_verify":    true,
					})
				default:
					mergeResult.Store(auditLastToolResult(req))
					return auditTextTurn("ORCH_DONE")
				}
			}
			return auditTextTurn("SENTINEL_ACK")
		})
		auditAttachLLM(t, env, srv, 128000)

		sess := auditStartRPC(t, env, "--provider", "mock", "--model", "mock-coder")
		onUI := func(ev JSONEvent) map[string]any {
			method, _ := ev.Data["method"].(string)
			if method == "confirm" {
				return map[string]any{"confirmed": false}
			}
			return map[string]any{"cancelled": true}
		}

		if err := sess.Prompt("/teamwork update app without auto merge"); err != nil {
			t.Fatalf("prompt /teamwork: %v", err)
		}
		if _, err := sess.DriveUntilSettled(15*time.Second, onUI); err != nil {
			t.Fatalf("settle 1: %v", err)
		}
		auditWaitForCondition(t, 15*time.Second, "orchestrator merge check", func() bool {
			_ = sess.DrainFor(100*time.Millisecond, onUI)
			v, _ := mergeResult.Load().(string)
			return v != ""
		})

		if got := env.ReadFile("app.txt"); got != "main_v1\n" {
			t.Fatalf("autoSquashMerge: false must prevent silent merge into root; app.txt became %q", got)
		}
		gotMergeRes, _ := mergeResult.Load().(string)
		assertNotContains(t, gotMergeRes, "Squash-merged branch", "autoSquashMerge: false must not report a silent squash merge")
	})

	t.Run("TeamworkVerifierFailClosedOnError", func(t *testing.T) {
		// Subtest 1: force verifier InvokeAndWait to return a real launch error (vErr != nil)
		// by saturating maxConcurrent=2 (orchestrator + parked research worker).
		t.Run("VerifierLaunchError", func(t *testing.T) {
			env := auditNewEnv(t)
			auditWriteSettings(t, env, map[string]any{
				"retry": map[string]any{"enabled": false},
				"subagents": map[string]any{
					"maxConcurrent": 2,
				},
			})
			env.WriteFile("guarded.txt", "main_safe\n")
			env.InitGitRepo()

			slotBlockerArrived := make(chan struct{})
			var slotBlockerOnce sync.Once
			var workerID atomic.Value
			var mergeResult atomic.Value
			var orchStep atomic.Int32
			implQ := auditNewTurnQueue(
				auditTextTurn("IMPL_DONE"),
				auditToolTurn("w_guard", "edit", map[string]any{
					"path":    "guarded.txt",
					"oldText": "main_safe",
					"newText": "unverified_change",
				}),
				auditTextTurn("Edited guarded.txt in worktree."),
			)

			srv := auditNewLLMServerCtx(t, func(ctx context.Context, req CapturedRequest, _ int) auditTurn {
				if auditIsSubagentRequest(req, "implementer") {
					return implQ.Next()
				}
				if auditIsSubagentRequest(req, "research") {
					slotBlockerOnce.Do(func() { close(slotBlockerArrived) })
					select {
					case <-ctx.Done():
						return auditTextTurn("SLOT_BLOCKER_CANCELLED")
					case <-time.After(30 * time.Second):
						return auditTextTurn("SLOT_BLOCKER_TIMEOUT")
					}
				}
				if auditIsSubagentRequest(req, "orchestrator") {
					switch orchStep.Add(1) {
					case 1:
						return auditToolTurn("o_spawn", "invoke_subagent", map[string]any{
							"wait": true,
							"subagents": []map[string]any{
								{
									"type_name": "implementer",
									"role":      "Guarded Worker",
									"prompt":    "Update guarded.txt",
									"workspace": "worktree",
								},
							},
						})
					case 2:
						if ids := auditExtractSubagentIDs(toolResultMessages(req)); len(ids) > 0 {
							workerID.Store(ids[0])
						}
						return auditToolTurn("o_fill", "invoke_subagent", map[string]any{
							"wait": false,
							"subagents": []map[string]any{
								{
									"type_name": "research",
									"role":      "Slot Filler",
									"prompt":    "FILL_SLOT_2",
								},
							},
						})
					case 3:
						select {
						case <-slotBlockerArrived:
						case <-ctx.Done():
							return auditTextTurn("ABORTED")
						case <-time.After(10 * time.Second):
							return auditTextTurn("SLOT_TIMEOUT")
						}
						wID, _ := workerID.Load().(string)
						if wID == "" {
							wID = "sub2"
						}
						return auditToolTurn("o_merge_verify", "team_merge_worktree", map[string]any{
							"subagent_id":    wID,
							"commit_message": "must fail closed on vErr",
						})
					default:
						mergeResult.Store(auditLastToolResult(req))
						return auditTextTurn("ORCH_DONE")
					}
				}
				return auditTextTurn("SENTINEL_ACK")
			})
			auditAttachLLM(t, env, srv, 128000)

			sess := auditStartRPC(t, env, "--provider", "mock", "--model", "mock-coder")
			if err := sess.Prompt("/teamwork verify fail-closed launch error"); err != nil {
				t.Fatalf("prompt /teamwork: %v", err)
			}
			if _, err := sess.DriveUntilSettled(15*time.Second, nil); err != nil {
				t.Fatalf("settle 1: %v", err)
			}
			auditWaitForCondition(t, 15*time.Second, "fail-closed launch-error merge result", func() bool {
				_ = sess.DrainFor(100*time.Millisecond, nil)
				v, _ := mergeResult.Load().(string)
				return v != ""
			})

			if got := env.ReadFile("guarded.txt"); got != "main_safe\n" {
				t.Fatalf("team_merge_worktree must fail closed when verifier InvokeAndWait returns vErr != nil; guarded.txt became %q", got)
			}
			gotRes, _ := mergeResult.Load().(string)
			assertNotContains(t, gotRes, "Squash-merged branch", "verifier launch error must block squash merge")
			lowRes := strings.ToLower(gotRes)
			if !strings.Contains(lowRes, "verifier") &&
				!strings.Contains(lowRes, "concurrency") &&
				!strings.Contains(lowRes, "blocked") &&
				!strings.Contains(lowRes, "error") &&
				!strings.Contains(lowRes, "failed") {
				t.Fatalf("expected merge refusal explaining verifier launch failure, got:\n%s", gotRes)
			}
		})

		// Subtest 2: verifier subagent launches but returns HTTP 500.
		t.Run("VerifierHTTP500", func(t *testing.T) {
			env := auditNewEnv(t)
			auditWriteSettings(t, env, map[string]any{
				"retry": map[string]any{"enabled": false},
			})
			env.WriteFile("guarded.txt", "main_safe\n")
			env.InitGitRepo()

			var verifierCalled atomic.Bool
			var workerID atomic.Value
			var mergeResult atomic.Value
			var orchStep atomic.Int32
			implQ := auditNewTurnQueue(
				auditTextTurn("IMPL_DONE"),
				auditToolTurn("w_guard", "edit", map[string]any{
					"path":    "guarded.txt",
					"oldText": "main_safe",
					"newText": "unverified_change",
				}),
				auditTextTurn("Edited guarded.txt in worktree."),
			)

			srv := auditNewLLMServer(t, func(req CapturedRequest, _ int) auditTurn {
				if auditIsSubagentRequest(req, "implementer") {
					return implQ.Next()
				}
				if auditIsSubagentRequest(req, "verifier") {
					verifierCalled.Store(true)
					return auditErrorTurn(500, "teamwork verifier backend failure")
				}
				if auditIsSubagentRequest(req, "orchestrator") {
					switch orchStep.Add(1) {
					case 1:
						return auditToolTurn("o_spawn", "invoke_subagent", map[string]any{
							"wait": true,
							"subagents": []map[string]any{
								{
									"type_name": "implementer",
									"role":      "Guarded Worker",
									"prompt":    "Update guarded.txt",
									"workspace": "worktree",
								},
							},
						})
					case 2:
						if ids := auditExtractSubagentIDs(toolResultMessages(req)); len(ids) > 0 {
							workerID.Store(ids[0])
						}
						wID, _ := workerID.Load().(string)
						if wID == "" {
							wID = "sub2"
						}
						return auditToolTurn("o_merge_verify", "team_merge_worktree", map[string]any{
							"subagent_id":    wID,
							"commit_message": "must fail closed when verifier errors",
						})
					default:
						mergeResult.Store(auditLastToolResult(req))
						return auditTextTurn("ORCH_DONE")
					}
				}
				return auditTextTurn("SENTINEL_ACK")
			})
			auditAttachLLM(t, env, srv, 128000)

			sess := auditStartRPC(t, env, "--provider", "mock", "--model", "mock-coder")
			if err := sess.Prompt("/teamwork verify fail-closed merge"); err != nil {
				t.Fatalf("prompt /teamwork: %v", err)
			}
			if _, err := sess.DriveUntilSettled(15*time.Second, nil); err != nil {
				t.Fatalf("settle 1: %v", err)
			}
			auditWaitForCondition(t, 15*time.Second, "fail-closed merge result", func() bool {
				_ = sess.DrainFor(100*time.Millisecond, nil)
				v, _ := mergeResult.Load().(string)
				return v != ""
			})

			if !verifierCalled.Load() {
				t.Fatalf("expected team_merge_worktree to invoke verifier subagent")
			}
			if got := env.ReadFile("guarded.txt"); got != "main_safe\n" {
				t.Fatalf("team_merge_worktree must fail closed when verifier errors; guarded.txt became %q", got)
			}
			gotRes, _ := mergeResult.Load().(string)
			assertNotContains(t, gotRes, "Squash-merged branch", "verifier error must block squash merge")
			lowRes := strings.ToLower(gotRes)
			if !strings.Contains(lowRes, "verifier") &&
				!strings.Contains(lowRes, "blocked") &&
				!strings.Contains(lowRes, "error") &&
				!strings.Contains(lowRes, "failed") &&
				!strings.Contains(lowRes, "verdict") &&
				!strings.Contains(lowRes, "reject") {
				t.Fatalf("expected merge refusal explaining verifier failure, got:\n%s", gotRes)
			}
		})
	})

	t.Run("TeamworkConflictAskImplementerRebase", func(t *testing.T) {
		env := auditNewEnv(t)
		env.WriteFile("conflict_target.txt", "base_line\n")
		env.InitGitRepo()

		doneCh := make(chan struct{})
		var closeDoneOnce sync.Once
		closeDone := func() { closeDoneOnce.Do(func() { close(doneCh) }) }
		commitConflictReady := make(chan struct{})
		commitConflictDone := make(chan struct{})
		bgErrCh := make(chan error, 1)

		var workerID atomic.Value
		var conflictDialogAnswered atomic.Bool
		var dialogAnsweredBeforeRebase atomic.Bool
		var implCalls atomic.Int32
		var rebasePromptSeen atomic.Value
		var orchStep atomic.Int32

		srv := auditNewLLMServerCtx(t, func(ctx context.Context, req CapturedRequest, _ int) auditTurn {
			if auditIsSubagentRequest(req, "implementer") {
				n := implCalls.Add(1)
				if n == 1 {
					return auditToolTurn("w_conf", "edit", map[string]any{
						"path":    "conflict_target.txt",
						"oldText": "base_line",
						"newText": "worker_line",
					})
				}
				if n == 2 {
					return auditTextTurn("Worker completed initial edit.")
				}
				// Turn 3+: post-conflict hub wakeup message delivered to the implementer.
				if conflictDialogAnswered.Load() {
					dialogAnsweredBeforeRebase.Store(true)
				}
				lastMsg := ""
				if len(req.Messages) > 0 {
					lastMsg = req.Messages[len(req.Messages)-1].ContentText()
				}
				rebasePromptSeen.Store(lastMsg)
				return auditTextTurn("Worker acknowledged post-conflict instructions.")
			}
			// µPi (218301b0d): merges omit skip_verify (no recorded 3-role gate) so the
			// merge verifier runs; this test guards conflict escalation to the implementer.
			if auditIsSubagentRequest(req, "verifier") {
				return auditToolTurn("v_pass", "verdict", map[string]any{"decision": "pass", "summary": "Verified."})
			}
			if auditIsSubagentRequest(req, "orchestrator") {
				switch orchStep.Add(1) {
				case 1:
					return auditToolTurn("o_spawn", "invoke_subagent", map[string]any{
						"wait": true,
						"subagents": []map[string]any{
							{
								"type_name": "implementer",
								"role":      "Conflict Worker",
								"prompt":    "Edit conflict_target.txt",
								"workspace": "worktree",
							},
						},
					})
				case 2:
					if ids := auditExtractSubagentIDs(toolResultMessages(req)); len(ids) > 0 {
						workerID.Store(ids[0])
					}
					wID, _ := workerID.Load().(string)
					if wID == "" {
						wID = "sub2"
					}
					close(commitConflictReady)
					select {
					case <-commitConflictDone:
					case <-doneCh:
						return auditTextTurn("ABORTED")
					case <-ctx.Done():
						return auditTextTurn("ABORTED")
					}
					return auditToolTurn("o_merge_conf", "team_merge_worktree", map[string]any{
						"subagent_id":    wID,
						"commit_message": "merge worker branch",
					})
				default:
					return auditTextTurn("ORCH_CONFLICT_DONE")
				}
			}
			return auditTextTurn("SENTINEL_ACK")
		})
		defer closeDone()
		auditAttachLLM(t, env, srv, 128000)

		go func() {
			select {
			case <-commitConflictReady:
			case <-doneCh:
				return
			}
			if err := os.WriteFile(filepath.Join(env.WorkDir, "conflict_target.txt"), []byte("root_conflict_line\n"), 0o644); err != nil {
				bgErrCh <- err
				close(commitConflictDone)
				return
			}
			for _, gitArgs := range [][]string{
				{"add", "-A"},
				{"commit", "--allow-empty", "-m", "conflicting root edit"},
			} {
				cmd := exec.Command("git", gitArgs...)
				cmd.Dir = env.WorkDir
				if out, err := cmd.CombinedOutput(); err != nil {
					bgErrCh <- fmt.Errorf("git %v: %v (%s)", gitArgs, err, string(out))
					close(commitConflictDone)
					return
				}
			}
			close(commitConflictDone)
		}()

		sess := auditStartRPC(t, env, "--provider", "mock", "--model", "mock-coder")
		onUI := func(ev JSONEvent) map[string]any {
			method, _ := ev.Data["method"].(string)
			if method == "select" {
				rawOpts, _ := ev.Data["options"].([]any)
				for _, raw := range rawOpts {
					if opt, ok := raw.(string); ok && strings.Contains(strings.ToLower(opt), "ask implementer to rebase and retry") {
						conflictDialogAnswered.Store(true)
						return map[string]any{"value": opt}
					}
				}
			}
			return map[string]any{"cancelled": true}
		}

		if err := sess.Prompt("/teamwork worktree conflict escalation test"); err != nil {
			t.Fatalf("prompt /teamwork: %v", err)
		}
		if _, err := sess.DriveUntilSettled(15*time.Second, onUI); err != nil {
			t.Fatalf("settle 1: %v", err)
		}
		auditWaitForCondition(t, 15*time.Second, "implementer receiving post-conflict rebase instruction", func() bool {
			_ = sess.DrainFor(100*time.Millisecond, onUI)
			v, _ := rebasePromptSeen.Load().(string)
			return v != ""
		})

		select {
		case err := <-bgErrCh:
			t.Fatalf("background conflict commit failed: %v", err)
		default:
		}

		if !conflictDialogAnswered.Load() {
			t.Fatalf("expected merge conflict select dialog offering 'Ask implementer to rebase and retry'")
		}
		if !dialogAnsweredBeforeRebase.Load() {
			t.Fatalf("expected conflict UI dialog to be answered BEFORE implementer received Turn 3 rebase message")
		}
		if got := implCalls.Load(); got < 3 {
			t.Fatalf("expected >= 3 implementer turns (edit + completion + post-conflict rebase), got %d", got)
		}
		gotRebase, _ := rebasePromptSeen.Load().(string)
		assertContains(t, strings.ToLower(gotRebase), "rebase", "Turn 3 hub message to implementer must instruct it to rebase")
	})

	t.Run("WatchdogRespectsActiveChildWorker", func(t *testing.T) {
		env := auditNewEnv(t)
		auditWriteSettings(t, env, map[string]any{
			"workflows": map[string]any{
				"teamwork": map[string]any{
					"heartbeatSec": 1,
					"stallSec":     1,
				},
			},
		})

		var orchLaunches atomic.Int32
		workerDone := make(chan struct{})
		orchQ := auditNewTurnQueue(
			auditTextTurn("ORCH_IDLE"),
			auditToolTurn("spawn_slow", "invoke_subagent", map[string]any{
				"wait": false,
				"subagents": []map[string]any{
					{
						"type_name": "research",
						"role":      "Slow Researcher",
						"prompt":    "Take 2.5s researching",
					},
				},
			}),
			auditTextTurn("Waiting for Slow Researcher."),
		)

		srv := auditNewLLMServerCtx(t, func(ctx context.Context, req CapturedRequest, _ int) auditTurn {
			if auditIsSubagentRequest(req, "orchestrator") {
				// Count distinct orchestrator launches via unique initial prompt.
				if len(req.Messages) <= 2 {
					orchLaunches.Add(1)
				}
				return orchQ.Next()
			}
			if auditIsSubagentRequest(req, "research") {
				// Stay actively running across >2 watchdog ticks (heartbeatSec=1, stallSec=1).
				select {
				case <-time.After(2600 * time.Millisecond):
				case <-ctx.Done():
					return auditTextTurn("CANCELLED")
				}
				select {
				case <-workerDone:
				default:
					close(workerDone)
				}
				return auditTextTurn("SLOW_RESEARCH_FINISHED")
			}
			return auditTextTurn("SENTINEL_ACK")
		})
		auditAttachLLM(t, env, srv, 128000)

		sessionID := "audit-watchdog-active-worker"
		sess := auditStartRPC(t, env, "--session-id", sessionID, "--provider", "mock", "--model", "mock-coder")

		if err := sess.Prompt("/teamwork long running worker"); err != nil {
			t.Fatalf("prompt /teamwork: %v", err)
		}
		if _, err := sess.DriveUntilSettled(15*time.Second, nil); err != nil {
			t.Fatalf("settle 1: %v", err)
		}

		select {
		case <-workerDone:
		case <-time.After(10 * time.Second):
			t.Fatalf("timed out waiting for slow worker to finish")
		}
		_ = sess.DrainFor(300*time.Millisecond, nil)

		if got := orchLaunches.Load(); got != 1 {
			t.Fatalf("watchdog must NOT restart idle orchestrator while child worker is running (orchestrator launches=%d, want 1)", got)
		}
		boardPath := filepath.Join(env.AgentDir, "artifacts", sessionID, "team-board.json")
		if raw, err := os.ReadFile(boardPath); err == nil {
			var board struct {
				Restarts int `json:"restarts"`
			}
			if json.Unmarshal(raw, &board) == nil && board.Restarts != 0 {
				t.Fatalf("expected team-board restarts=0 while child worker was active, got %d", board.Restarts)
			}
		}
	})

	t.Run("PlanAbortedTurnSkipsApprovalGate", func(t *testing.T) {
		env := auditNewEnv(t)

		turn2Started := make(chan struct{}, 1)
		var turnIdx atomic.Int32
		srv := auditNewLLMServer(t, func(req CapturedRequest, _ int) auditTurn {
			switch turnIdx.Add(1) {
			case 1:
				return auditToolTurn("p_draft", "plan_update", map[string]any{
					"title":    "Abortable Plan",
					"markdown": "# Draft\n1. Step one",
					"steps":    []string{"Step one"},
				})
			default:
				select {
				case turn2Started <- struct{}{}:
				default:
				}
				return auditTurn{
					StreamSteps: []auditStreamStep{
						{TextDelta: "Drafting summary..."},
						{DelayBefore: 8 * time.Second, TextDelta: " should be aborted before this"},
					},
					FinishReason: "stop",
				}
			}
		})
		auditAttachLLM(t, env, srv, 128000)

		sess := auditStartRPC(t, env, "--provider", "mock", "--model", "mock-coder")

		var sawSelect atomic.Bool
		onUI := func(ev JSONEvent) map[string]any {
			if m, _ := ev.Data["method"].(string); m == "select" {
				sawSelect.Store(true)
			}
			return map[string]any{"cancelled": true}
		}

		if err := sess.Prompt("/plan abort during drafting"); err != nil {
			t.Fatalf("prompt /plan: %v", err)
		}

		select {
		case <-turn2Started:
		case <-time.After(10 * time.Second):
			t.Fatalf("timed out waiting for turn 2 streaming to start")
		}
		time.Sleep(150 * time.Millisecond)
		if err := sess.Abort(); err != nil {
			t.Fatalf("send abort: %v", err)
		}

		evs, err := sess.DriveUntilSettled(15*time.Second, onUI)
		if err != nil {
			t.Fatalf("settle after abort: %v", err)
		}
		_ = sess.DrainFor(400*time.Millisecond, onUI)

		if sawSelect.Load() {
			t.Fatalf("aborted /plan turn must NOT trigger approval gate UI select dialog; events:\n%s", auditEventsRaw(evs))
		}
	})
}

// TestAuditTier2_PIChecksOffAndAtomicWaitRace guards F16/F33:
// (1) PI_CHECKS=off suppresses startup background check diagnostics;
// (2) rapid background bash jobs paired with `wait` report completion cleanly
//
//	without false timeouts from WaitForEnd/TakeUnreported races.
func TestAuditTier2_PIChecksOffAndAtomicWaitRace(t *testing.T) {
	t.Run("PIChecksOffSuppressesDiagnostics", func(t *testing.T) {
		env := auditNewEnv(t)
		env.Env["PI_CHECKS"] = "off"
		env.WriteFile("broken.json", "{\"ok\": true}\n")

		q := auditNewTurnQueue(
			auditTextTurn("CHECKS_OFF_DONE"),
			auditToolTurn("e_json", "edit", map[string]any{
				"path":    "broken.json",
				"oldText": `{"ok": true}`,
				"newText": `{"ok": invalid}`,
			}),
			auditTextTurn("CHECKS_OFF_DONE"),
		)
		srv := auditNewLLMServer(t, func(req CapturedRequest, _ int) auditTurn {
			return q.Next()
		})
		auditAttachLLM(t, env, srv, 128000)

		res := env.RunUPI("-p", "--provider", "mock", "--model", "mock-coder", "edit broken.json with checks off")
		assertExitZero(t, res)

		reqs := srv.Requests()
		lastText := strings.ToLower(nonSystemMessagesText(reqs[len(reqs)-1]))
		assertNotContains(t, lastText, "new errors after your changes", "PI_CHECKS=off suppresses diagnostics")
	})

	t.Run("FastBackgroundJobsAndWaitNoFalseTimeout", func(t *testing.T) {
		env := auditNewEnv(t)

		var turns []auditTurn
		for i := 1; i <= 4; i++ {
			turns = append(turns,
				auditToolTurn(fmt.Sprintf("bg_%d", i), "bash", map[string]any{
					"command":    fmt.Sprintf("sleep 0.05 && echo FAST_JOB_OK_%d", i),
					"background": true,
				}),
				auditToolTurn(fmt.Sprintf("wt_%d", i), "wait", map[string]any{}),
			)
		}
		turns = append(turns, auditTextTurn("ALL_FAST_WAITS_OK"))

		q := auditNewTurnQueue(auditTextTurn("ALL_FAST_WAITS_OK"), turns...)
		srv := auditNewLLMServer(t, func(req CapturedRequest, _ int) auditTurn {
			return q.Next()
		})
		auditAttachLLM(t, env, srv, 128000)

		start := time.Now()
		res, events := env.RunUPIJSON("-p", "--provider", "mock", "--model", "mock-coder", "run 4 fast background jobs with wait")
		elapsed := time.Since(start)
		assertExitZero(t, res)

		if elapsed > 20*time.Second {
			t.Fatalf("atomic wait should not hit false timeout ladder; took %s", elapsed)
		}
		for i := 1; i <= 4; i++ {
			id := fmt.Sprintf("wt_%d", i)
			out, isErr, found := auditToolResultForID(events, id)
			if !found || isErr {
				t.Fatalf("wait %s failed: found=%v isErr=%v out=%q", id, found, isErr, out)
			}
			assertNotContains(t, out, "No background job ended within", "wait must not false-timeout on fast job")
			wantMarker := fmt.Sprintf("FAST_JOB_OK_%d", i)
			if !strings.Contains(out, wantMarker) &&
				!strings.Contains(out, "came as its own message") &&
				!strings.Contains(out, "came as their own messages") {
				t.Fatalf("expected wait %s to return %q or own-message notice, got:\n%s", id, wantMarker, out)
			}
		}
	})
}
