package feynmanext

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/MichaelKinsy/PiG/ai"
	"github.com/MichaelKinsy/PiG/coding"
	"github.com/MichaelKinsy/PiG/coding/extension"
	"github.com/MichaelKinsy/PiG/coding/extension/extensiontest"
	"github.com/MichaelKinsy/PiG/coding/subagents"
	"github.com/MichaelKinsy/PiG/coding/workflows"
	"github.com/MichaelKinsy/PiG/internal/codingagent/jobs"
)

// statusTestUI extends testUI to record SetStatus and ClearStatus calls for status pill assertions.
type statusTestUI struct {
	*testUI
	statusMu sync.Mutex
	statuses map[string]string
	history  []string
}

func newStatusTestUI() *statusTestUI {
	return &statusTestUI{
		testUI:   newTestUI(),
		statuses: map[string]string{},
	}
}

func (u *statusTestUI) SetStatus(key, text string) {
	u.statusMu.Lock()
	defer u.statusMu.Unlock()
	if text == "" {
		delete(u.statuses, key)
	} else {
		u.statuses[key] = text
	}
	u.history = append(u.history, key+"="+text)
}

func (u *statusTestUI) ClearStatus(key string) {
	u.SetStatus(key, "")
}

func (u *statusTestUI) status(key string) string {
	u.statusMu.Lock()
	defer u.statusMu.Unlock()
	return u.statuses[key]
}

func testCommandContext(cwd string, ui extension.UIContext, sess *coding.Session) context.Context {
	return extension.WithContext(context.Background(), extension.NewContext(cwd, ui, func() error { return nil }, extension.ContextActions{
		HostSession: func() any { return sess },
	}))
}

func findCommandHandler(t *testing.T, fake *extensiontest.Fake, name string) extension.CommandHandler {
	t.Helper()
	for _, c := range fake.RegisterCommandCalls {
		if c.Name == name {
			return c.Options.Handler
		}
	}
	t.Fatalf("command %q was not registered", name)
	return nil
}

func TestWorkflowCommandRegistrationEnabledVsDisabled(t *testing.T) {
	setupIsolatedFeynmanDirs(t)

	// Disabled: only /feynman, zero workflow commands, zero Slice 6/7 hooks.
	fakeDisabled := extensiontest.NewFake()
	if err := Factory()(fakeDisabled); err != nil {
		t.Fatalf("Factory(disabled): %v", err)
	}
	if len(fakeDisabled.RegisterCommandCalls) != 1 || fakeDisabled.RegisterCommandCalls[0].Name != "feynman" {
		t.Fatalf("disabled commands = %+v, want only /feynman", fakeDisabled.RegisterCommandCalls)
	}
	if len(fakeDisabled.OnToolExecutionEndHandlers) != 0 || len(fakeDisabled.OnAgentBeforeSettleHandlers) != 0 {
		t.Fatalf("expected 0 Slice 6 hooks when disabled, got toolEnd=%d beforeSettle=%d",
			len(fakeDisabled.OnToolExecutionEndHandlers), len(fakeDisabled.OnAgentBeforeSettleHandlers))
	}

	// Enabled: /feynman + all 10 workflow commands under Group "Research", plus Slice 6 hooks.
	t.Setenv(EnvEnabled, "on")
	fakeEnabled := extensiontest.NewFake()
	if err := Factory()(fakeEnabled); err != nil {
		t.Fatalf("Factory(enabled): %v", err)
	}

	wantCmds := []string{
		"feynman",
		"deepresearch", "lit", "audit", "compare", "draft",
		"recipe", "replicate", "review", "summarize", "log",
	}
	gotNames := make([]string, 0, len(fakeEnabled.RegisterCommandCalls))
	for _, call := range fakeEnabled.RegisterCommandCalls {
		gotNames = append(gotNames, call.Name)
		if call.Options.Group != "Research" {
			t.Errorf("command %q Group = %q, want Research", call.Name, call.Options.Group)
		}
	}
	for _, want := range wantCmds {
		if !slices.Contains(gotNames, want) {
			t.Fatalf("missing command %q in registered commands %v", want, gotNames)
		}
	}
	if len(gotNames) != len(wantCmds) {
		t.Fatalf("registered command count = %d (%v), want %d", len(gotNames), gotNames, len(wantCmds))
	}
	if len(fakeEnabled.OnToolExecutionEndHandlers) != 1 {
		t.Fatalf("expected 1 OnToolExecutionEnd handler, got %d", len(fakeEnabled.OnToolExecutionEndHandlers))
	}
	if len(fakeEnabled.OnAgentBeforeSettleHandlers) != 1 {
		t.Fatalf("expected 1 OnAgentBeforeSettle handler, got %d", len(fakeEnabled.OnAgentBeforeSettleHandlers))
	}
}

func TestWorkflowCommandsBlockedInExclusiveModes(t *testing.T) {
	agentDir, cwd := setupIsolatedFeynmanDirs(t)
	t.Setenv(EnvEnabled, "on")
	ui := newStatusTestUI()
	sess := newTestSession(t, agentDir, cwd, ui, workflows.InlineExtension(), InlineExtension())

	// Activate /plan read-only mode on the live session.
	if err := sess.Prompt(context.Background(), "/plan on"); err != nil {
		t.Fatalf("/plan on: %v", err)
	}

	fake := extensiontest.NewFake()
	ext := &feynmanExt{pi: fake}
	ext.registerWorkflowCommands()
	ctx := testCommandContext(cwd, ui, sess)

	for _, cmd := range []string{"deepresearch", "lit", "summarize", "log"} {
		handler := findCommandHandler(t, fake, cmd)
		if err := handler(ctx, "test topic"); err != nil {
			t.Fatalf("/%s in /plan returned unexpected err: %v", cmd, err)
		}
		if len(fake.SendUserMessageCalls) != 0 {
			t.Fatalf("/%s sent user message while blocked in /plan", cmd)
		}
		if ext.activeWorkflowRun() != nil {
			t.Fatalf("/%s created active WorkflowRun while blocked in /plan", cmd)
		}
		if !strings.Contains(ui.lastNotice(), "/plan") {
			t.Fatalf("expected /plan warning notice for /%s, got %q", cmd, ui.lastNotice())
		}
	}

	// Verify scratch state.json was never created while blocked.
	paths := ResolveArtifactPaths(sess, LoadSettings())
	if _, err := os.Stat(paths.StateFile); !os.IsNotExist(err) {
		t.Fatalf("expected no state.json created while blocked, stat err=%v", err)
	}

	// Verify /autoresearch, /teamwork, /swarm snapshots also trigger blocking.
	for _, mode := range []string{"autoresearch", "teamwork", "swarm"} {
		gotMode, blocked := blockingWorkflowModeFromSnapshot(coding.WorkflowSnapshot{ActiveMode: mode})
		if !blocked || gotMode != mode {
			t.Fatalf("expected %s to block, got (%q, %v)", mode, gotMode, blocked)
		}
		msg := blockingModeMessage(gotMode, "/deepresearch")
		if !strings.Contains(msg, "/"+mode) {
			t.Fatalf("blocking message for %s missing mode name: %q", mode, msg)
		}
	}
}

func TestWorkflowPromptExpansionAllTenAndDeliverablePaths(t *testing.T) {
	agentDir, cwd := setupIsolatedFeynmanDirs(t)
	t.Setenv(EnvEnabled, "on")
	fixedNow := time.Date(2026, 12, 21, 18, 30, 0, 0, time.UTC)

	ui := newStatusTestUI()
	sess := newTestSession(t, agentDir, cwd, ui, InlineExtension())
	paths := ResolveArtifactPaths(sess, LoadSettings())

	cases := []struct {
		kind            string
		args            string
		wantSlug        string
		wantDeliv       string
		wantProv        string
		wantMustContain []string
	}{
		{
			kind:      workflowDeepResearch,
			args:      "FlashAttention-3 kernel design",
			wantSlug:  "flashattention-3-kernel-design",
			wantDeliv: paths.OutputFile("flashattention-3-kernel-design.md"),
			wantProv:  paths.OutputFile("flashattention-3-kernel-design.provenance.md"),
		},
		{
			kind:      workflowLit,
			args:      "Sparse Autoencoders",
			wantSlug:  "sparse-autoencoders",
			wantDeliv: paths.OutputFile("sparse-autoencoders.md"),
			wantProv:  paths.OutputFile("sparse-autoencoders.provenance.md"),
		},
		{
			kind:      workflowAudit,
			args:      "arXiv:2405.12345 implementation claims",
			wantSlug:  "arxiv-2405-12345-implementation-claims",
			wantDeliv: paths.OutputFile("arxiv-2405-12345-implementation-claims-audit.md"),
		},
		{
			kind:      workflowCompare,
			args:      "GRPO vs PPO vs DPO",
			wantSlug:  "grpo-vs-ppo-vs-dpo",
			wantDeliv: paths.OutputFile("grpo-vs-ppo-vs-dpo-comparison.md"),
		},
		{
			kind:      workflowDraft,
			args:      "Ring Attention Scaling Laws",
			wantSlug:  "ring-attention-scaling-laws",
			wantDeliv: paths.PaperFile("ring-attention-scaling-laws.md"),
		},
		{
			kind:      workflowRecipe,
			args:      "7B reasoning post-training",
			wantSlug:  "7b-reasoning-post-training",
			wantDeliv: paths.OutputFile("7b-reasoning-post-training-recipe.md"),
			wantProv:  paths.OutputFile("7b-reasoning-post-training-recipe.provenance.md"),
		},
		{
			kind:      workflowReplicate,
			args:      "https://arxiv.org/abs/2305.18290",
			wantSlug:  "https-arxiv-org-abs-2305",
			wantDeliv: paths.OutputFile("https-arxiv-org-abs-2305-replication.md"),
		},
		{
			kind:      workflowReview,
			args:      "papers/draft-v1.md",
			wantSlug:  "papers-draft-v1-md",
			wantDeliv: paths.OutputFile("papers-draft-v1-md-review.md"),
		},
		{
			kind:      workflowSummarize,
			args:      "https://arxiv.org/abs/1706.03762 --window-size 4000 --overlap 400 --tier1-threshold 6000 --tier2-threshold 40000",
			wantSlug:  "https-arxiv-org-abs-1706",
			wantDeliv: paths.OutputFile("https-arxiv-org-abs-1706-summary.md"),
			wantMustContain: []string{
				"4000", "400", "6000", "40000",
			},
		},
		{
			kind:      workflowLog,
			args:      "",
			wantSlug:  "session",
			wantDeliv: filepath.Join(paths.SessionLogsDir, "2026-12-21-session.md"),
			wantMustContain: []string{
				"(none specified)",
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.kind, func(t *testing.T) {
			fake := extensiontest.NewFake()
			ext := &feynmanExt{
				pi:    fake,
				nowFn: func() time.Time { return fixedNow },
			}
			ext.registerWorkflowCommands()
			ctx := testCommandContext(cwd, ui, sess)

			handler := findCommandHandler(t, fake, tc.kind)
			if err := handler(ctx, tc.args); err != nil {
				t.Fatalf("/%s handler error: %v", tc.kind, err)
			}
			if len(fake.SendUserMessageCalls) != 1 {
				t.Fatalf("/%s SendUserMessageCalls = %d, want 1", tc.kind, len(fake.SendUserMessageCalls))
			}
			prompt, _ := fake.SendUserMessageCalls[0].Content.(string)
			if prompt == "" {
				t.Fatalf("/%s expanded prompt is empty", tc.kind)
			}
			if strings.Contains(prompt, "{{") || strings.Contains(prompt, "}}") {
				t.Fatalf("/%s prompt still contains unexpanded template token:\n%s", tc.kind, prompt)
			}
			if !strings.Contains(prompt, tc.wantDeliv) {
				t.Fatalf("/%s prompt missing deliverable path %q", tc.kind, tc.wantDeliv)
			}
			if tc.wantProv != "" && !strings.Contains(prompt, tc.wantProv) {
				t.Fatalf("/%s prompt missing provenance path %q", tc.kind, tc.wantProv)
			}
			for _, sub := range tc.wantMustContain {
				if !strings.Contains(prompt, sub) {
					t.Fatalf("/%s prompt missing expected substring %q", tc.kind, sub)
				}
			}

			run := ext.activeWorkflowRun()
			if run == nil || !run.Active {
				t.Fatalf("/%s expected active WorkflowRun", tc.kind)
			}
			if run.Slug != tc.wantSlug {
				t.Errorf("/%s slug = %q, want %q", tc.kind, run.Slug, tc.wantSlug)
			}
			if run.DeliverablePath != tc.wantDeliv {
				t.Errorf("/%s deliverable = %q, want %q", tc.kind, run.DeliverablePath, tc.wantDeliv)
			}
			if run.ProvenancePath != tc.wantProv {
				t.Errorf("/%s provenance = %q, want %q", tc.kind, run.ProvenancePath, tc.wantProv)
			}
			if gotPill := ui.status(feynmanStatusKey); gotPill != "feynman: /"+tc.kind+" [plan]" {
				t.Errorf("/%s status pill = %q, want %q", tc.kind, gotPill, "feynman: /"+tc.kind+" [plan]")
			}
		})
	}

	// Verify out-of-repo scratch dirs exist, while workspace deliverable dirs were NOT eagerly created.
	for _, d := range []string{paths.ScratchRoot, paths.PlansDir, paths.DraftsDir, paths.NotesDir} {
		if info, err := os.Stat(d); err != nil || !info.IsDir() {
			t.Fatalf("expected scratch dir %s to exist, err=%v", d, err)
		}
	}
	info, err := os.Stat(paths.StateFile)
	if err != nil {
		t.Fatalf("stat state.json: %v", err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Fatalf("state.json permissions = %04o, want 0600", perm)
	}
	for _, workspaceDir := range []string{paths.OutputsDir, paths.PapersDir, paths.WorkspaceNotes} {
		if _, err := os.Stat(workspaceDir); !os.IsNotExist(err) {
			t.Fatalf("workspace deliverable dir %s must NOT be created eagerly, stat err=%v", workspaceDir, err)
		}
	}

	// Non-/log workflow with empty topic prints usage hint and mutates nothing.
	fakeEmpty := extensiontest.NewFake()
	extEmpty := &feynmanExt{pi: fakeEmpty}
	extEmpty.registerWorkflowCommands()
	if err := findCommandHandler(t, fakeEmpty, workflowDeepResearch)(testCommandContext(cwd, ui, sess), "   "); err != nil {
		t.Fatalf("empty topic /deepresearch returned error: %v", err)
	}
	if len(fakeEmpty.SendUserMessageCalls) != 0 || extEmpty.activeWorkflowRun() != nil {
		t.Fatal("empty topic /deepresearch must not start a run or send a message")
	}
	if !strings.Contains(ui.lastNotice(), "Usage: /deepresearch") {
		t.Fatalf("expected usage hint notice, got %q", ui.lastNotice())
	}
}

func TestSummarizeFlagParsingAndValidation(t *testing.T) {
	// Defaults.
	def, err := parseSummarizeArgs("paper.pdf")
	if err != nil {
		t.Fatalf("default parseSummarizeArgs: %v", err)
	}
	if def.Topic != "paper.pdf" || def.WindowSize != 6000 || def.Overlap != 500 || def.Tier1Threshold != 8000 || def.Tier2Threshold != 60000 {
		t.Fatalf("unexpected defaults: %+v", def)
	}

	// Valid custom flags with quoted topic and --flag=val syntax, plus zero overlap.
	custom, err := parseSummarizeArgs(`"my long paper.pdf" --window-size=4000 --overlap 0 --tier1-threshold 3000 --tier2-threshold=15000`)
	if err != nil {
		t.Fatalf("custom parseSummarizeArgs: %v", err)
	}
	if custom.Topic != "my long paper.pdf" || custom.WindowSize != 4000 || custom.Overlap != 0 || custom.Tier1Threshold != 3000 || custom.Tier2Threshold != 15000 {
		t.Fatalf("unexpected custom params: %+v", custom)
	}

	// Quoted positional argument starting with "--" and explicit "--" end-of-flags separator.
	quotedDash, err := parseSummarizeArgs(`"--my-weird-paper.pdf" --window-size 4000`)
	if err != nil {
		t.Fatalf("quoted -- positional parseSummarizeArgs: %v", err)
	}
	if quotedDash.Topic != "--my-weird-paper.pdf" || quotedDash.WindowSize != 4000 {
		t.Fatalf("unexpected quotedDash params: %+v", quotedDash)
	}
	endFlags, err := parseSummarizeArgs(`--window-size 4000 -- --weird-file.pdf`)
	if err != nil {
		t.Fatalf("-- end-of-flags parseSummarizeArgs: %v", err)
	}
	if endFlags.Topic != "--weird-file.pdf" || endFlags.WindowSize != 4000 {
		t.Fatalf("unexpected endFlags params: %+v", endFlags)
	}

	invalidCases := []struct {
		name string
		args string
	}{
		{name: "negative overlap", args: "paper.pdf --overlap -1"},
		{name: "overlap equals window", args: "paper.pdf --window-size 1000 --overlap 1000"},
		{name: "overlap exceeds window", args: "paper.pdf --window-size 1000 --overlap 1200"},
		{name: "zero window", args: "paper.pdf --window-size 0"},
		{name: "tier1 equals tier2", args: "paper.pdf --tier1-threshold 10000 --tier2-threshold 10000"},
		{name: "tier1 exceeds tier2", args: "paper.pdf --tier1-threshold 20000 --tier2-threshold 10000"},
		{name: "zero tier1", args: "paper.pdf --tier1-threshold 0"},
		{name: "non-integer window", args: "paper.pdf --window-size abc"},
		{name: "missing flag value", args: "paper.pdf --overlap"},
		{name: "unknown flag", args: "paper.pdf --bogus 42"},
		{name: "unclosed quote", args: `"unterminated.pdf`},
	}
	for _, tc := range invalidCases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := parseSummarizeArgs(tc.args); err == nil {
				t.Fatalf("expected error for %q, got nil", tc.args)
			}
		})
	}
}

func TestWorkflowStatePersistenceRestoreStatusAndCancel(t *testing.T) {
	agentDir, cwd := setupIsolatedFeynmanDirs(t)
	t.Setenv(EnvEnabled, "on")

	ui := newStatusTestUI()
	sess := newTestSession(t, agentDir, cwd, ui, InlineExtension())
	ctx := testCommandContext(cwd, ui, sess)

	// Start a /lit workflow via ext1.
	fake1 := extensiontest.NewFake()
	ext1 := &feynmanExt{pi: fake1}
	ext1.cancelWorkflow = ext1.cancelActiveWorkflow
	ext1.registerWorkflowCommands()

	if err := findCommandHandler(t, fake1, workflowLit)(ctx, "diffusion transformers"); err != nil {
		t.Fatalf("/lit start: %v", err)
	}
	if status := ext1.formatStatusCard(sess, ""); !strings.Contains(status, "Active workflow: /lit") {
		t.Fatalf("expected active workflow in status card, got:\n%s", status)
	}

	// Simulate fresh session reload / restart with ext2 restoring from state.json on OnSessionStart.
	ui2 := newStatusTestUI()
	ctx2 := testCommandContext(cwd, ui2, sess)
	fake2 := extensiontest.NewFake()
	ext2 := &feynmanExt{pi: fake2}
	ext2.cancelWorkflow = ext2.cancelActiveWorkflow

	if err := ext2.onSessionStart(ctx2, extension.SessionStartEvent{Reason: "resume"}); err != nil {
		t.Fatalf("onSessionStart restore: %v", err)
	}
	restored := ext2.activeWorkflowRun()
	if restored == nil || restored.Kind != workflowLit || restored.Slug != "diffusion-transformers" {
		t.Fatalf("expected restored /lit run, got %+v", restored)
	}
	if gotPill := ui2.status(feynmanStatusKey); gotPill != "feynman: /lit [plan]" {
		t.Fatalf("restored status pill = %q, want %q", gotPill, "feynman: /lit [plan]")
	}

	// Cancel via `/feynman cancel`.
	if err := ext2.handleFeynmanCommand(ctx2, "cancel"); err != nil {
		t.Fatalf("/feynman cancel: %v", err)
	}
	if ext2.activeWorkflowRun() != nil {
		t.Fatal("expected active workflow run to be nil after cancel")
	}
	if gotPill := ui2.status(feynmanStatusKey); gotPill != "" {
		t.Fatalf("expected cleared status pill after cancel, got %q", gotPill)
	}
	if !strings.Contains(ui2.lastNotice(), "Cancelled active Feynman workflow /lit") {
		t.Fatalf("unexpected cancel notice: %q", ui2.lastNotice())
	}

	// Verify state.json persisted Active=false, Stage="cancelled".
	statePath := ResolveArtifactPaths(sess, LoadSettings()).StateFile
	diskRun, err := loadWorkflowState(statePath)
	if err != nil {
		t.Fatalf("loadWorkflowState after cancel: %v", err)
	}
	if diskRun.Active || diskRun.Stage != "cancelled" {
		t.Fatalf("disk state after cancel = %+v, want Active=false Stage=cancelled", diskRun)
	}

	// Second cancel reports idle.
	if err := ext2.handleFeynmanCommand(ctx2, "cancel"); err != nil {
		t.Fatalf("second /feynman cancel: %v", err)
	}
	if !strings.Contains(ui2.lastNotice(), "No active Feynman workflow run") {
		t.Fatalf("expected idle cancel notice, got %q", ui2.lastNotice())
	}
}

func TestToolExecutionEndSubagentTracking(t *testing.T) {
	agentDir, cwd := setupIsolatedFeynmanDirs(t)
	t.Setenv(EnvEnabled, "on")
	ui := newStatusTestUI()
	sess := newTestSession(t, agentDir, cwd, ui, InlineExtension())
	ctx := testCommandContext(cwd, ui, sess)

	fake := extensiontest.NewFake()
	ext := &feynmanExt{pi: fake}
	ext.registerWorkflowCommands()
	if err := findCommandHandler(t, fake, workflowDeepResearch)(ctx, "speculative decoding"); err != nil {
		t.Fatalf("/deepresearch start: %v", err)
	}

	// Non-Feynman subagent must be ignored.
	_ = ext.onToolExecutionEnd(ctx, extension.ToolExecutionEndEvent{
		ToolName: "invoke_subagent",
		Result: map[string]any{
			"details": map[string]any{
				"subagents": []subagents.InvokeResult{
					{TypeName: "research", Role: "research", Status: "done"},
				},
			},
		},
	})
	if run := ext.activeWorkflowRun(); run.UsedMultiAgent {
		t.Fatal("non-Feynman subagent must not set UsedMultiAgent")
	}

	// Typed []subagents.InvokeResult: researcher advances to gather and sets UsedMultiAgent.
	_ = ext.onToolExecutionEnd(ctx, extension.ToolExecutionEndEvent{
		ToolName: "invoke_subagent",
		Result: map[string]any{
			"details": map[string]any{
				"subagents": []subagents.InvokeResult{
					{TypeName: RoleFeynmanResearcher, Role: "track-1", Status: "done"},
				},
			},
		},
	})
	if run := ext.activeWorkflowRun(); !run.UsedMultiAgent || run.Stage != "gather" {
		t.Fatalf("after researcher: %+v", run)
	}
	if gotPill := ui.status(feynmanStatusKey); gotPill != "feynman: /deepresearch [gather]" {
		t.Fatalf("status pill after researcher = %q", gotPill)
	}

	// Failed verifier (status=failed, error non-empty, and evt.IsError=true) must NOT set VerifierRan.
	for _, failedEvt := range []extension.ToolExecutionEndEvent{
		{
			ToolName: "invoke_subagent",
			IsError:  true,
			Result: map[string]any{
				"details": map[string]any{
					"subagents": []subagents.InvokeResult{{TypeName: RoleFeynmanVerifier, Status: "done"}},
				},
			},
		},
		{
			ToolName: "invoke_subagent",
			Result: map[string]any{
				"details": map[string]any{
					"subagents": []subagents.InvokeResult{{TypeName: RoleFeynmanVerifier, Status: "failed", Error: "timeout"}},
				},
			},
		},
		{
			ToolName: "invoke_subagent",
			Result: map[string]any{
				"details": map[string]any{
					"subagents": []any{map[string]any{"type_name": RoleFeynmanVerifier, "status": "running"}},
				},
			},
		},
	} {
		_ = ext.onToolExecutionEnd(ctx, failedEvt)
		if run := ext.activeWorkflowRun(); run.VerifierRan {
			t.Fatalf("failed/incomplete verifier event must not mark VerifierRan=true: %+v", failedEvt)
		}
	}

	// Succeeded verifier (typed slice with structured pass verdict).
	_ = ext.onToolExecutionEnd(ctx, extension.ToolExecutionEndEvent{
		ToolName: "invoke_subagent",
		Result: map[string]any{
			"details": map[string]any{
				"subagents": []subagents.InvokeResult{
					{
						TypeName: RoleFeynmanVerifier,
						Status:   "done",
						Verdict:  &subagents.Verdict{Decision: subagents.VerdictPass, Summary: "Citations verified."},
					},
				},
			},
		},
	})
	if run := ext.activeWorkflowRun(); !run.VerifierRan || !run.VerifierPassed || run.Stage != "cite" {
		t.Fatalf("after succeeded verifier: %+v", run)
	}

	// JSON-generic []any: failed reviewer ignored, succeeded reviewer recorded.
	_ = ext.onToolExecutionEnd(ctx, extension.ToolExecutionEndEvent{
		ToolName: "invoke_subagent",
		Result: map[string]any{
			"details": map[string]any{
				"subagents": []any{
					map[string]any{"type_name": RoleFeynmanReviewer, "status": "killed"},
				},
			},
		},
	})
	if run := ext.activeWorkflowRun(); run.ReviewerRan || run.ReviewerPassed {
		t.Fatal("killed reviewer must not set ReviewerRan/ReviewerPassed")
	}

	_ = ext.onToolExecutionEnd(ctx, extension.ToolExecutionEndEvent{
		ToolName: "invoke_subagent",
		Result: map[string]any{
			"details": map[string]any{
				"subagents": []any{
					map[string]any{
						"typeName": RoleFeynmanReviewer,
						"status":   "completed",
						"verdict":  map[string]any{"decision": "pass", "summary": "No FATAL/MAJOR blockers."},
					},
				},
			},
		},
	})
	if run := ext.activeWorkflowRun(); !run.ReviewerRan || !run.ReviewerPassed || run.Stage != "review" {
		t.Fatalf("after succeeded JSON-generic reviewer: %+v", run)
	}
}

func TestAgentBeforeSettleGates(t *testing.T) {
	completedEvt := func() *extension.AgentBeforeSettleEvent {
		return &extension.AgentBeforeSettleEvent{
			BoundaryState: extension.BoundaryState{
				Outcome: extension.AgentActivityCompleted,
			},
		}
	}

	t.Run("noop when inactive or aborted or pending messages", func(t *testing.T) {
		setupIsolatedFeynmanDirs(t)
		ext := &feynmanExt{pi: extensiontest.NewFake()}
		ctx := context.Background()

		// Inactive.
		res, err := ext.onAgentBeforeSettle(ctx, completedEvt())
		if err != nil || res.Continue != nil {
			t.Fatalf("expected noop when inactive, got res=%+v err=%v", res, err)
		}

		// Active but aborted outcome.
		ext.workflowRun = &WorkflowRun{Kind: workflowAudit, DeliverablePath: "/nonexistent/audit.md", Active: true, MaxNudges: 3}
		aborted := &extension.AgentBeforeSettleEvent{
			BoundaryState: extension.BoundaryState{Outcome: extension.AgentActivityAborted},
		}
		res, err = ext.onAgentBeforeSettle(ctx, aborted)
		if err != nil || res.Continue != nil {
			t.Fatalf("expected noop on aborted outcome, got res=%+v err=%v", res, err)
		}

		// Active with pending user messages.
		withPending := &extension.AgentBeforeSettleEvent{
			BoundaryState: extension.BoundaryState{
				Outcome: extension.AgentActivityCompleted,
				Context: extension.BoundaryContextPreview{
					PendingMessages: []extension.AgentMessage{{Custom: map[string]any{"role": "user", "content": "stop and change direction"}}},
				},
			},
		}
		res, err = ext.onAgentBeforeSettle(ctx, withPending)
		if err != nil || res.Continue != nil {
			t.Fatalf("expected noop with pending messages, got res=%+v err=%v", res, err)
		}
	})

	t.Run("deepresearch multi-agent requires deliverable provenance verifier and reviewer", func(t *testing.T) {
		_, cwd := setupIsolatedFeynmanDirs(t)
		ui := newStatusTestUI()
		ctx := testCommandContext(cwd, ui, nil)

		deliv := filepath.Join(cwd, "outputs", "kv-cache.md")
		prov := filepath.Join(cwd, "outputs", "kv-cache.provenance.md")
		stateFile := filepath.Join(t.TempDir(), "state.json")

		ext := &feynmanExt{
			pi:                extensiontest.NewFake(),
			workflowStatePath: stateFile,
			workflowRun: &WorkflowRun{
				Kind:            workflowDeepResearch,
				Slug:            "kv-cache",
				OutputDir:       cwd,
				DeliverablePath: deliv,
				ProvenancePath:  prov,
				UsedMultiAgent:  true,
				MaxNudges:       3,
				Active:          true,
				Stage:           "gather",
			},
		}

		// Nudge #1: missing deliverable, provenance, verifier, reviewer.
		res, err := ext.onAgentBeforeSettle(ctx, completedEvt())
		if err != nil || res.Continue == nil || !*res.Continue || res.Entries == nil || len(*res.Entries) != 1 {
			t.Fatalf("expected nudge #1 continue=true, got res=%+v err=%v", res, err)
		}
		draft := (*res.Entries)[0]
		if draft.Type != extension.SessionBoundaryDraftCustomMessage || draft.CustomType != feynmanSettleGateCustomType || draft.Display {
			t.Fatalf("unexpected draft metadata: %+v", draft)
		}
		body, _ := draft.Content.(string)
		for _, want := range []string{deliv, prov, RoleFeynmanVerifier, RoleFeynmanReviewer, "Verification: BLOCKED"} {
			if !strings.Contains(body, want) {
				t.Fatalf("nudge #1 missing %q:\n%s", want, body)
			}
		}

		// Write deliverable only -> nudge #2 still names provenance + verifier + reviewer.
		if err := os.MkdirAll(filepath.Dir(deliv), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(deliv, []byte("# KV Cache Brief\nVerified findings.\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		res2, err := ext.onAgentBeforeSettle(ctx, completedEvt())
		if err != nil || res2.Continue == nil || !*res2.Continue {
			t.Fatalf("expected nudge #2, got res=%+v err=%v", res2, err)
		}
		body2, _ := (*res2.Entries)[0].Content.(string)
		if strings.Contains(body2, "missing or empty deliverable") {
			t.Fatalf("nudge #2 should not report missing deliverable:\n%s", body2)
		}
		if !strings.Contains(body2, prov) || !strings.Contains(body2, RoleFeynmanVerifier) {
			t.Fatalf("nudge #2 missing provenance/verifier:\n%s", body2)
		}

		// Write provenance and mark verifier + reviewer passed -> settles cleanly!
		if err := os.WriteFile(prov, []byte("# Provenance\n- https://arxiv.org/abs/2405.12345\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		ext.workflowRun.VerifierRan = true
		ext.workflowRun.ReviewerRan = true
		ext.workflowRun.VerifierPassed = true
		ext.workflowRun.ReviewerPassed = true

		resDone, err := ext.onAgentBeforeSettle(ctx, completedEvt())
		if err != nil || resDone.Continue != nil {
			t.Fatalf("expected clean settle once all requirements satisfied, got res=%+v err=%v", resDone, err)
		}
		if ext.activeWorkflowRun() != nil || ext.workflowRun.Stage != "done" {
			t.Fatalf("expected finished run stage=done, got %+v", ext.workflowRun)
		}
		if ui.status(feynmanStatusKey) != "" {
			t.Fatalf("expected cleared status pill after completion, got %q", ui.status(feynmanStatusKey))
		}
	})

	t.Run("deepresearch paper-style deliverable alternative", func(t *testing.T) {
		_, cwd := setupIsolatedFeynmanDirs(t)
		paperPath := filepath.Join(cwd, "papers", "flash.md")
		paperProv := filepath.Join(cwd, "papers", "flash.provenance.md")
		if err := os.MkdirAll(filepath.Dir(paperPath), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(paperPath, []byte("# Paper Draft\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(paperProv, []byte("# Provenance\n"), 0o644); err != nil {
			t.Fatal(err)
		}

		ext := &feynmanExt{
			pi: extensiontest.NewFake(),
			workflowRun: &WorkflowRun{
				Kind:            workflowDeepResearch,
				Slug:            "flash",
				OutputDir:       cwd,
				DeliverablePath: filepath.Join(cwd, "outputs", "flash.md"),
				ProvenancePath:  filepath.Join(cwd, "outputs", "flash.provenance.md"),
				MaxNudges:       3,
				Active:          true,
			},
		}
		res, err := ext.onAgentBeforeSettle(context.Background(), completedEvt())
		if err != nil || res.Continue != nil {
			t.Fatalf("expected paper-style deepresearch deliverable to settle cleanly, got res=%+v err=%v", res, err)
		}
		if ext.workflowRun.Active || ext.workflowRun.Stage != "done" {
			t.Fatalf("expected done state, got %+v", ext.workflowRun)
		}
	})

	t.Run("BLOCKED marker pass-through allows settle without provenance or verifier", func(t *testing.T) {
		validMarkers := []string{
			"Verification: BLOCKED (anti-bot gate)",
			"Status: BLOCKED",
			"- **Verification:** BLOCKED",
			"**Verification:** **BLOCKED**",
			"## Status: BLOCKED",
			"**Status:** BLOCKED - upstream outage",
		}
		for _, marker := range validMarkers {
			_, cwd := setupIsolatedFeynmanDirs(t)
			deliv := filepath.Join(cwd, "outputs", "blocked-lit.md")
			if err := os.MkdirAll(filepath.Dir(deliv), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(deliv, []byte("# Literature Review\n\n"+marker+"\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			ext := &feynmanExt{
				pi: extensiontest.NewFake(),
				workflowRun: &WorkflowRun{
					Kind:            workflowLit,
					Slug:            "blocked-lit",
					OutputDir:       cwd,
					DeliverablePath: deliv,
					ProvenancePath:  filepath.Join(cwd, "outputs", "blocked-lit.provenance.md"),
					UsedMultiAgent:  true,
					VerifierRan:     false,
					ReviewerRan:     false,
					MaxNudges:       3,
					Active:          true,
				},
			}
			res, err := ext.onAgentBeforeSettle(context.Background(), completedEvt())
			if err != nil || res.Continue != nil {
				t.Fatalf("marker %q: expected immediate settle, got res=%+v err=%v", marker, res, err)
			}
			if ext.workflowRun.Active || ext.workflowRun.Stage != "blocked" {
				t.Fatalf("marker %q: expected Active=false Stage=blocked, got %+v", marker, ext.workflowRun)
			}
		}

		// Mid-sentence prose mentioning verification/status blocked must NOT trigger pass-through.
		falsePositives := []string{
			"During crawler verification: blocked domains were retried.",
			"Candidate 3 verification status: blocked in one benchmark while others succeeded.",
		}
		for _, prose := range falsePositives {
			_, cwd := setupIsolatedFeynmanDirs(t)
			deliv := filepath.Join(cwd, "outputs", "prose-lit.md")
			if err := os.MkdirAll(filepath.Dir(deliv), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(deliv, []byte("# Literature Review\n\n"+prose+"\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			ext := &feynmanExt{
				pi: extensiontest.NewFake(),
				workflowRun: &WorkflowRun{
					Kind:            workflowLit,
					Slug:            "prose-lit",
					OutputDir:       cwd,
					DeliverablePath: deliv,
					ProvenancePath:  filepath.Join(cwd, "outputs", "prose-lit.provenance.md"),
					UsedMultiAgent:  true,
					VerifierRan:     false,
					ReviewerRan:     false,
					MaxNudges:       3,
					Active:          true,
				},
			}
			res, err := ext.onAgentBeforeSettle(context.Background(), completedEvt())
			if err != nil || res.Continue == nil || !*res.Continue {
				t.Fatalf("mid-sentence prose %q must NOT bypass settle gate, got res=%+v err=%v", prose, res, err)
			}
			if !ext.workflowRun.Active || ext.workflowRun.Stage == "blocked" {
				t.Fatalf("mid-sentence prose %q unexpectedly ended run as blocked: %+v", prose, ext.workflowRun)
			}
		}
	})

	t.Run("max nudge budget cap terminates cleanly on 4th attempt", func(t *testing.T) {
		_, cwd := setupIsolatedFeynmanDirs(t)
		ui := newStatusTestUI()
		ctx := testCommandContext(cwd, ui, nil)
		ext := &feynmanExt{
			pi: extensiontest.NewFake(),
			workflowRun: &WorkflowRun{
				Kind:            workflowCompare,
				Slug:            "a-vs-b",
				OutputDir:       cwd,
				DeliverablePath: filepath.Join(cwd, "outputs", "a-vs-b-comparison.md"),
				MaxNudges:       3,
				Active:          true,
				Stage:           "plan",
			},
		}
		for i := 1; i <= 3; i++ {
			res, err := ext.onAgentBeforeSettle(ctx, completedEvt())
			if err != nil || res.Continue == nil || !*res.Continue {
				t.Fatalf("attempt %d: expected continue=true, got res=%+v err=%v", i, res, err)
			}
			if ext.workflowRun.NudgeCount != i {
				t.Fatalf("attempt %d: NudgeCount = %d", i, ext.workflowRun.NudgeCount)
			}
		}
		// 4th settle attempt must exhaust budget and allow settle cleanly (no infinite loop).
		res4, err := ext.onAgentBeforeSettle(ctx, completedEvt())
		if err != nil || res4.Continue != nil {
			t.Fatalf("4th attempt: expected budget exhaustion settle, got res=%+v err=%v", res4, err)
		}
		if ext.workflowRun.Active || ext.workflowRun.Stage != "budget_exhausted" {
			t.Fatalf("expected Active=false Stage=budget_exhausted, got %+v", ext.workflowRun)
		}
		if ui.status(feynmanStatusKey) != "" {
			t.Fatalf("expected status pill cleared on budget exhaustion, got %q", ui.status(feynmanStatusKey))
		}
	})

	t.Run("replicate interactive pause avoids false nudges until env chosen and never re-enters awaiting_env", func(t *testing.T) {
		_, cwd := setupIsolatedFeynmanDirs(t)
		ui := newStatusTestUI()
		ctx := testCommandContext(cwd, ui, nil)
		deliv := filepath.Join(cwd, "outputs", "paper-replication.md")

		// Pre-confirmation heuristic (AwaitingEnv=false, EnvConfirmed=false): explicit env question pauses cleanly.
		extPre := &feynmanExt{
			pi: extensiontest.NewFake(),
			workflowRun: &WorkflowRun{
				Kind:            workflowReplicate,
				Slug:            "paper",
				OutputDir:       cwd,
				DeliverablePath: deliv,
				MaxNudges:       3,
				Active:          true,
				Stage:           "plan",
			},
		}
		askEnvEvt := &extension.AgentBeforeSettleEvent{
			BoundaryState: extension.BoundaryState{
				Outcome: extension.AgentActivityCompleted,
				Context: extension.BoundaryContextPreview{
					LLMMessages: []ai.Message{
						ai.AssistantMessage{
							Content: []ai.AssistantContentBlock{
								ai.TextContent{Text: "Which execution environment would you like to use: Local, Docker, or Plan only?"},
							},
						},
					},
				},
			},
		}
		resPreAsk, err := extPre.onAgentBeforeSettle(ctx, askEnvEvt)
		if err != nil || resPreAsk.Continue != nil || extPre.workflowRun.Stage != "awaiting_env" {
			t.Fatalf("pre-confirmation env prompt should pause cleanly, got res=%+v stage=%q err=%v", resPreAsk, extPre.workflowRun.Stage, err)
		}

		ext := &feynmanExt{
			pi: extensiontest.NewFake(),
			workflowRun: &WorkflowRun{
				Kind:            workflowReplicate,
				Slug:            "paper",
				OutputDir:       cwd,
				DeliverablePath: deliv,
				AwaitingEnv:     true,
				MaxNudges:       3,
				Active:          true,
				Stage:           "plan",
			},
		}

		// Initial pause waiting for environment selection -> settles cleanly with 0 nudges, remains active.
		res1, err := ext.onAgentBeforeSettle(ctx, completedEvt())
		if err != nil || res1.Continue != nil {
			t.Fatalf("replicate pause: expected clean settle, got res=%+v err=%v", res1, err)
		}
		if !ext.workflowRun.Active || ext.workflowRun.Stage != "awaiting_env" || ext.workflowRun.NudgeCount != 0 {
			t.Fatalf("replicate pause state = %+v", ext.workflowRun)
		}

		// Cancelled ask_question keeps AwaitingEnv = true and EnvConfirmed = false.
		_ = ext.onToolExecutionEnd(ctx, extension.ToolExecutionEndEvent{
			ToolName: "ask_question",
			Result:   map[string]any{"details": map[string]any{"cancelled": true}},
		})
		if !ext.workflowRun.AwaitingEnv || ext.workflowRun.EnvConfirmed {
			t.Fatalf("cancelled ask_question must keep AwaitingEnv=true EnvConfirmed=false, got %+v", ext.workflowRun)
		}

		// Answered ask_question clears AwaitingEnv, sets EnvConfirmed=true, and enters execute stage.
		_ = ext.onToolExecutionEnd(ctx, extension.ToolExecutionEndEvent{
			ToolName: "ask_question",
			Result:   map[string]any{"details": extension.AskQuestionsResponse{Answers: []extension.AskQuestionAnswer{{Selected: []string{"Docker"}}}}},
		})
		if ext.workflowRun.AwaitingEnv || !ext.workflowRun.EnvConfirmed || ext.workflowRun.Stage != "execute" {
			t.Fatalf("after ask_question answer: %+v", ext.workflowRun)
		}

		// Post-answer assistant message mentioning "local" + "docker" + "?" must NOT re-enter awaiting_env;
		// missing deliverable must trigger a nudge.
		postAnswerQuestionEvt := &extension.AgentBeforeSettleEvent{
			BoundaryState: extension.BoundaryState{
				Outcome: extension.AgentActivityCompleted,
				Context: extension.BoundaryContextPreview{
					LLMMessages: []ai.Message{
						ai.AssistantMessage{
							Content: []ai.AssistantContentBlock{
								ai.TextContent{Text: "Run finished. Would you like me to remove the local docker image cache?"},
							},
						},
					},
				},
			},
		}
		resPostAsk, err := ext.onAgentBeforeSettle(ctx, postAnswerQuestionEvt)
		if err != nil || resPostAsk.Continue == nil || !*resPostAsk.Continue {
			t.Fatalf("post-answer env keywords must NOT re-enter awaiting_env; expected nudge, got res=%+v err=%v", resPostAsk, err)
		}
		if ext.workflowRun.Stage == "awaiting_env" {
			t.Fatalf("post-answer settle must not revert Stage to awaiting_env: %+v", ext.workflowRun)
		}

		// Writing deliverable completes the run cleanly.
		if err := os.MkdirAll(filepath.Dir(deliv), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(deliv, []byte("# Replication Report\nCompleted.\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		resDone, err := ext.onAgentBeforeSettle(ctx, completedEvt())
		if err != nil || resDone.Continue != nil {
			t.Fatalf("expected replicate completion once deliverable written, got res=%+v err=%v", resDone, err)
		}
		if ext.workflowRun.Active || ext.workflowRun.Stage != "done" {
			t.Fatalf("expected Active=false Stage=done, got %+v", ext.workflowRun)
		}
	})

	t.Run("replicate plain-chat fallback clears AwaitingEnv and enforces deliverable gate", func(t *testing.T) {
		_, cwd := setupIsolatedFeynmanDirs(t)
		ui := newStatusTestUI()
		ctx := testCommandContext(cwd, ui, nil)
		deliv := filepath.Join(cwd, "outputs", "plain-chat-replication.md")
		stateFile := filepath.Join(t.TempDir(), "state.json")

		ext := &feynmanExt{
			pi:                extensiontest.NewFake(),
			workflowStatePath: stateFile,
			workflowRun: &WorkflowRun{
				Kind:            workflowReplicate,
				Slug:            "plain-chat",
				OutputDir:       cwd,
				DeliverablePath: deliv,
				AwaitingEnv:     true,
				MaxNudges:       3,
				Active:          true,
				Stage:           "plan",
			},
		}

		// Turn 1: agent asks in plain chat where to execute -> pauses cleanly in awaiting_env.
		askEnvEvt := &extension.AgentBeforeSettleEvent{
			BoundaryState: extension.BoundaryState{
				Outcome: extension.AgentActivityCompleted,
				Context: extension.BoundaryContextPreview{
					LLMMessages: []ai.Message{
						ai.AssistantMessage{
							Content: []ai.AssistantContentBlock{
								ai.TextContent{Text: "Where to execute this replication: Local, venv, or Docker?"},
							},
						},
					},
				},
			},
		}
		res1, err := ext.onAgentBeforeSettle(ctx, askEnvEvt)
		if err != nil || res1.Continue != nil || ext.workflowRun.Stage != "awaiting_env" || !ext.workflowRun.AwaitingEnv {
			t.Fatalf("turn 1 plain-chat pause failed: res=%+v run=%+v err=%v", res1, ext.workflowRun, err)
		}

		// Turn 2: user replied in plain chat (no ask_question tool fired), agent executed and ended
		// without writing deliverable -> clears AwaitingEnv, sets EnvConfirmed=true/execute, and nudges.
		execEvt := &extension.AgentBeforeSettleEvent{
			BoundaryState: extension.BoundaryState{
				Outcome: extension.AgentActivityCompleted,
				Context: extension.BoundaryContextPreview{
					LLMMessages: []ai.Message{
						ai.AssistantMessage{
							Content: []ai.AssistantContentBlock{
								ai.TextContent{Text: "I ran the benchmark script inside the local venv and observed 92.1% accuracy."},
							},
						},
					},
				},
			},
		}
		res2, err := ext.onAgentBeforeSettle(ctx, execEvt)
		if err != nil || res2.Continue == nil || !*res2.Continue {
			t.Fatalf("turn 2 plain-chat fallback must enforce deliverable gate and nudge, got res=%+v err=%v", res2, err)
		}
		if ext.workflowRun.AwaitingEnv || !ext.workflowRun.EnvConfirmed || ext.workflowRun.Stage != "execute" {
			t.Fatalf("turn 2 expected AwaitingEnv=false EnvConfirmed=true Stage=execute, got %+v", ext.workflowRun)
		}
	})
}

func TestSubagentSucceededStatusCasesAndMalformedDetailsAntiSpoofing(t *testing.T) {
	// Direct unit matrix for subagentSucceeded.
	cases := []struct {
		name            string
		status          string
		errText         string
		waitedCompleted bool
		want            bool
	}{
		{"idle clean", "idle", "", false, true},
		{"idle with error", "idle", "turn failed", true, false},
		{"done clean", "done", "", false, true},
		{"running waited completed", "running", "", true, true},
		{"running waited with error", "running", "boom", true, false},
		{"running async launched", "running", "", false, false},
		{"empty status rejected", "", "", true, false},
		{"invalid status rejected", "<invalid>", "", true, false},
		{"failed rejected", "failed", "", true, false},
		{"killed rejected", "killed", "", true, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := subagentSucceeded(tc.status, tc.errText, tc.waitedCompleted); got != tc.want {
				t.Fatalf("subagentSucceeded(%q, %q, %v) = %v, want %v", tc.status, tc.errText, tc.waitedCompleted, got, tc.want)
			}
		})
	}

	// End-to-end observeSubagentToolEnd tests for real Status="idle", Completed vs Launched "running",
	// and malformed JSON-generic map[string]any spoofing attempts.
	agentDir, cwd := setupIsolatedFeynmanDirs(t)
	t.Setenv(EnvEnabled, "on")
	ui := newStatusTestUI()
	sess := newTestSession(t, agentDir, cwd, ui, InlineExtension())
	ctx := testCommandContext(cwd, ui, sess)

	fake := extensiontest.NewFake()
	ext := &feynmanExt{pi: fake}
	ext.registerWorkflowCommands()
	if err := findCommandHandler(t, fake, workflowDeepResearch)(ctx, "subagent verification hardening"); err != nil {
		t.Fatalf("/deepresearch start: %v", err)
	}

	// 1. Malformed details must NEVER spoof VerifierRan or ReviewerRan.
	spoofEvents := []extension.ToolExecutionEndEvent{
		{
			ToolName: "invoke_subagent",
			Result: map[string]any{
				"content": "Completed subagent(s):\n[]",
				"details": map[string]any{
					"subagents": []any{
						map[string]any{"typeName": RoleFeynmanVerifier, "status": 123, "error": 500},
						map[string]any{"typeName": RoleFeynmanReviewer},
					},
				},
			},
		},
		{
			ToolName: "invoke_subagent",
			Result: map[string]any{
				"content": "Completed subagent(s):\n[]",
				"details": map[string]any{
					"subagents": []any{
						map[string]any{"typeName": RoleFeynmanVerifier, "status": "idle", "error": 500},
						map[string]any{"typeName": RoleFeynmanReviewer, "status": "idle", "error": "failed"},
					},
				},
			},
		},
		{
			ToolName: "invoke_subagent",
			Result: extension.AgentToolResult{
				Content: []ai.ToolResultMessageContent{ai.TextContent{Text: "Launched subagent(s) on the hub:\n[]"}},
				Details: map[string]any{
					"subagents": []subagents.InvokeResult{
						{ID: "sub-launch-1", TypeName: RoleFeynmanVerifier, Status: string(jobs.StatusRunning), Output: "spurious"},
						{ID: "sub-launch-2", TypeName: RoleFeynmanReviewer, Status: string(jobs.StatusRunning)},
					},
				},
			},
		},
	}
	for i, evt := range spoofEvents {
		_ = ext.onToolExecutionEnd(ctx, evt)
		run := ext.activeWorkflowRun()
		if run.VerifierRan || run.ReviewerRan {
			t.Fatalf("event %d must not mark VerifierRan/ReviewerRan true: %+v", i, run)
		}
	}

	// 2. Real microPi Status="idle" with empty Error and pass verdict marks VerifierRan=true and VerifierPassed=true.
	_ = ext.onToolExecutionEnd(ctx, extension.ToolExecutionEndEvent{
		ToolName: "invoke_subagent",
		Result: extension.AgentToolResult{
			Content: []ai.ToolResultMessageContent{ai.TextContent{Text: "Completed subagent(s):\n[]"}},
			Details: map[string]any{
				"subagents": []subagents.InvokeResult{
					{
						ID:       "sub-v1",
						TypeName: RoleFeynmanVerifier,
						Status:   string(jobs.StatusIdle),
						Output:   "[verdict: pass] Verified.",
						Verdict:  &subagents.Verdict{Decision: subagents.VerdictPass, Summary: "Verified."},
					},
				},
			},
		},
	})
	if run := ext.activeWorkflowRun(); !run.VerifierRan || !run.VerifierPassed || run.ReviewerRan || run.ReviewerPassed {
		t.Fatalf("expected VerifierRan=true VerifierPassed=true ReviewerRan=false after Status=idle+pass, got %+v", run)
	}

	// 3. Transient Status="running" with "Completed subagent(s):" and pass verdict marks ReviewerRan=true and ReviewerPassed=true.
	_ = ext.onToolExecutionEnd(ctx, extension.ToolExecutionEndEvent{
		ToolName: "invoke_subagent",
		Result: extension.AgentToolResult{
			Content: []ai.ToolResultMessageContent{ai.TextContent{Text: "Completed subagent(s):\n[]"}},
			Details: map[string]any{
				"subagents": []subagents.InvokeResult{
					{
						ID:       "sub-r1",
						TypeName: RoleFeynmanReviewer,
						Status:   string(jobs.StatusRunning),
						Output:   "[verdict: pass] Reviewed.",
						Verdict:  &subagents.Verdict{Decision: subagents.VerdictPass, Summary: "Reviewed."},
					},
				},
			},
		},
	})
	if run := ext.activeWorkflowRun(); !run.ReviewerRan || !run.ReviewerPassed || run.Stage != "review" {
		t.Fatalf("expected ReviewerRan=true ReviewerPassed=true Stage=review after Completed subagent(s) transient running, got %+v", run)
	}
}

func TestAsyncSubagentJobHubReconciliationOnSettle(t *testing.T) {
	agentDir, cwd := setupIsolatedFeynmanDirs(t)
	t.Setenv(EnvEnabled, "on")
	ui := newStatusTestUI()
	sess := newTestSession(t, agentDir, cwd, ui, InlineExtension())
	ctx := testCommandContext(cwd, ui, sess)

	verdicts := map[string]*subagents.Verdict{}
	fake := extensiontest.NewFake()
	ext := &feynmanExt{
		pi: fake,
		verdictLookup: func(_ *coding.Session, id string) (*subagents.Verdict, bool) {
			v, ok := verdicts[id]
			return v, ok && v != nil
		},
	}
	ext.registerWorkflowCommands()
	if err := findCommandHandler(t, fake, workflowDeepResearch)(ctx, "async job hub reconciliation"); err != nil {
		t.Fatalf("/deepresearch start: %v", err)
	}

	run := ext.activeWorkflowRun()
	if err := os.MkdirAll(filepath.Dir(run.DeliverablePath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(run.DeliverablePath, []byte("# Brief\nDone.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(run.ProvenancePath, []byte("# Provenance\n- https://example.org\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	hub := sess.BackgroundJobs()
	if hub == nil {
		t.Fatal("expected non-nil BackgroundJobs hub on session")
	}

	// Register live async jobs for verifier (clean idle + pass), reviewer-err (idle with error:),
	// reviewer-fail (idle + fail verdict), and reviewer-ok (done + pass verdict).
	vHandle := hub.Add(jobs.JobSpec{Kind: jobs.KindSubagent, ParentID: jobs.RootAgentID, Role: "Verifier", AgentType: RoleFeynmanVerifier}, time.Now())
	rErrHandle := hub.Add(jobs.JobSpec{Kind: jobs.KindSubagent, ParentID: jobs.RootAgentID, Role: "ReviewerErr", AgentType: RoleFeynmanReviewer}, time.Now())
	rFailHandle := hub.Add(jobs.JobSpec{Kind: jobs.KindSubagent, ParentID: jobs.RootAgentID, Role: "ReviewerFail", AgentType: RoleFeynmanReviewer}, time.Now())
	rOKHandle := hub.Add(jobs.JobSpec{Kind: jobs.KindSubagent, ParentID: jobs.RootAgentID, Role: "ReviewerOK", AgentType: RoleFeynmanReviewer}, time.Now())

	verdicts[vHandle.Job.ID] = &subagents.Verdict{Decision: subagents.VerdictPass, Summary: "Citations verified."}
	verdicts[rFailHandle.Job.ID] = &subagents.Verdict{Decision: subagents.VerdictFail, Summary: "FATAL: unsupported table metric."}
	verdicts[rOKHandle.Job.ID] = &subagents.Verdict{Decision: subagents.VerdictPass, Summary: "All blockers resolved."}

	// Simulate invoke_subagent(..., wait: false) recording pending IDs while both are running.
	_ = ext.onToolExecutionEnd(ctx, extension.ToolExecutionEndEvent{
		ToolName: "invoke_subagent",
		Result: extension.AgentToolResult{
			Content: []ai.ToolResultMessageContent{ai.TextContent{Text: "Launched subagent(s) on the hub:\n[]"}},
			Details: map[string]any{
				"subagents": []subagents.InvokeResult{
					{ID: vHandle.Job.ID, TypeName: RoleFeynmanVerifier, Status: string(jobs.StatusRunning)},
					{ID: rErrHandle.Job.ID, TypeName: RoleFeynmanReviewer, Status: string(jobs.StatusRunning)},
				},
			},
		},
	})

	// While both jobs are still running, settle MUST nudge (not mark succeeded).
	completedEvt := &extension.AgentBeforeSettleEvent{
		BoundaryState: extension.BoundaryState{Outcome: extension.AgentActivityCompleted},
	}
	resRunning, err := ext.onAgentBeforeSettle(ctx, completedEvt)
	if err != nil || resRunning.Continue == nil || !*resRunning.Continue {
		t.Fatalf("expected nudge while async verifier/reviewer still running, got res=%+v err=%v", resRunning, err)
	}

	// Mark verifier clean StatusIdle (with pass verdict), and first reviewer StatusIdle with error StateDetail.
	vHandle.Update(func(j *jobs.Job) {
		j.Status = jobs.StatusIdle
		j.StateDetail = ""
	})
	rErrHandle.Update(func(j *jobs.Job) {
		j.Status = jobs.StatusIdle
		j.StateDetail = "error: provider timeout"
	})

	// Verifier reconciles to passed, but errored reviewer must NOT reconcile to passed -> still nudges.
	resErrRev, err := ext.onAgentBeforeSettle(ctx, completedEvt)
	if err != nil || resErrRev.Continue == nil || !*resErrRev.Continue {
		t.Fatalf("errored async reviewer must not satisfy settle gate, got res=%+v err=%v", resErrRev, err)
	}
	if gotRun := ext.activeWorkflowRun(); !gotRun.VerifierPassed || gotRun.ReviewerPassed {
		t.Fatalf("expected VerifierPassed=true ReviewerPassed=false after error reviewer, got %+v", gotRun)
	}

	// Launch async reviewer that finishes cleanly with verdict=fail -> must nudge and surface summary.
	_ = ext.onToolExecutionEnd(ctx, extension.ToolExecutionEndEvent{
		ToolName: "invoke_subagent",
		Result: extension.AgentToolResult{
			Content: []ai.ToolResultMessageContent{ai.TextContent{Text: "Launched subagent(s) on the hub:\n[]"}},
			Details: map[string]any{
				"subagents": []subagents.InvokeResult{
					{ID: rFailHandle.Job.ID, TypeName: RoleFeynmanReviewer, Status: string(jobs.StatusRunning)},
				},
			},
		},
	})
	rFailHandle.Update(func(j *jobs.Job) {
		j.Status = jobs.StatusIdle
		j.StateDetail = ""
	})
	resFailRev, err := ext.onAgentBeforeSettle(ctx, completedEvt)
	if err != nil || resFailRev.Continue == nil || !*resFailRev.Continue {
		t.Fatalf("failed async reviewer verdict must nudge, got res=%+v err=%v", resFailRev, err)
	}
	failNudge, _ := (*resFailRev.Entries)[0].Content.(string)
	if !strings.Contains(failNudge, "FATAL: unsupported table metric.") {
		t.Fatalf("expected async fail verdict summary in nudge, got:\n%s", failNudge)
	}
	if gotRun := ext.activeWorkflowRun(); !gotRun.VerifierPassed || gotRun.ReviewerPassed {
		t.Fatalf("expected VerifierPassed preserved and ReviewerPassed=false after async fail, got %+v", gotRun)
	}

	// Launch replacement async reviewer and finish it cleanly with StatusDone + pass verdict.
	_ = ext.onToolExecutionEnd(ctx, extension.ToolExecutionEndEvent{
		ToolName: "invoke_subagent",
		Result: extension.AgentToolResult{
			Content: []ai.ToolResultMessageContent{ai.TextContent{Text: "Launched subagent(s) on the hub:\n[]"}},
			Details: map[string]any{
				"subagents": []subagents.InvokeResult{
					{ID: rOKHandle.Job.ID, TypeName: RoleFeynmanReviewer, Status: string(jobs.StatusRunning)},
				},
			},
		},
	})
	rOKHandle.Update(func(j *jobs.Job) {
		j.Status = jobs.StatusDone
		j.StateDetail = ""
	})

	resDone, err := ext.onAgentBeforeSettle(ctx, completedEvt)
	if err != nil || resDone.Continue != nil {
		t.Fatalf("expected clean settle once async reviewer finished with pass verdict, got res=%+v err=%v", resDone, err)
	}
	if ext.workflowRun.Active || !ext.workflowRun.VerifierPassed || !ext.workflowRun.ReviewerPassed || ext.workflowRun.Stage != "done" {
		t.Fatalf("unexpected final run after async reconciliation: %+v", ext.workflowRun)
	}
}

type stubSubagentProvider struct{}

func (p *stubSubagentProvider) ID() string   { return "feynman-stub" }
func (p *stubSubagentProvider) Close() error { return nil }

func (p *stubSubagentProvider) Stream(_ context.Context, transcript ai.TranscriptContext, _ ai.StreamOptions) (*ai.AssistantMessageEventStream, error) {
	isJudge := strings.Contains(ai.GetCurrentSystemPrompt(transcript.Messages()), "Judge mode:")
	stream := ai.NewAssistantMessageEventStream()
	if isJudge {
		tc := ai.ToolCall{
			ID:        "verdict-call-1",
			Name:      "verdict",
			Arguments: map[string]any{"decision": "pass", "summary": "Verification passed cleanly."},
		}
		msg := &ai.AssistantMessage{
			Provider:   p.ID(),
			Model:      "feynman-stub-1",
			StopReason: ai.StopReasonToolUse,
			Content:    []ai.AssistantContentBlock{tc},
		}
		_ = stream.Push(ai.StartEvent{Partial: msg})
		_ = stream.Push(ai.ToolCallStartEvent{ContentIndex: 0})
		_ = stream.Push(ai.ToolCallEndEvent{ContentIndex: 0, ToolCall: tc})
		_ = stream.Push(ai.DoneEvent{Reason: ai.StopReasonToolUse, Message: msg})
		return stream, nil
	}
	msg := &ai.AssistantMessage{
		Provider:   p.ID(),
		Model:      "feynman-stub-1",
		StopReason: ai.StopReasonStop,
		Content:    []ai.AssistantContentBlock{ai.TextContent{Text: "Research notes collected."}},
	}
	_ = stream.Push(ai.StartEvent{Partial: msg})
	_ = stream.Push(ai.TextStartEvent{ContentIndex: 0})
	_ = stream.Push(ai.TextDeltaEvent{ContentIndex: 0, Delta: "Research notes collected."})
	_ = stream.Push(ai.TextEndEvent{ContentIndex: 0, Content: "Research notes collected."})
	_ = stream.Push(ai.DoneEvent{Reason: ai.StopReasonStop, Message: msg})
	return stream, nil
}

func TestRealInvokeSubagentWaitTrueSatisfiesMultiAgentSettleGate(t *testing.T) {
	agentDir, cwd := setupIsolatedFeynmanDirs(t)
	t.Setenv(EnvEnabled, "on")

	prov := &stubSubagentProvider{}
	model := &ai.Model{
		ID:          "feynman-stub-1",
		DisplayName: "Feynman Stub 1",
		Provider:    prov,
		ProviderMeta: ai.ProviderMetadata{
			ProviderID: prov.ID(),
		},
		Capabilities: ai.ModelCapabilities{
			ContextWindow: 128000,
		},
	}

	svcs, err := coding.CreateAgentSessionServices(coding.CreateAgentSessionServicesOptions{
		CWD:      cwd,
		AgentDir: agentDir,
		ResourceLoaderOptions: &coding.DefaultResourceLoaderOptions{
			NoExtensions:             true,
			NoSkills:                 true,
			NoPromptTemplates:        true,
			NoThemes:                 true,
			ExtensionFactories:       []extension.InlineExtension{subagents.InlineExtension(), InlineExtension()},
			AdditionalExtensionPaths: []string{"builtin:" + subagents.ExtensionName, "builtin:" + ExtensionName},
		},
	})
	if err != nil {
		t.Fatalf("CreateAgentSessionServices: %v", err)
	}
	t.Cleanup(svcs.Close)

	res, err := coding.CreateAgentSessionFromServices(coding.CreateAgentSessionFromServicesOptions{
		Services: svcs,
		Model:    model,
	})
	if err != nil {
		t.Fatalf("CreateAgentSessionFromServices: %v", err)
	}
	sess := res.Session
	t.Cleanup(func() {
		subagents.ReleaseSession(sess)
		_ = sess.Close()
	})

	ui := newStatusTestUI()
	if err := sess.BindExtensions(context.Background(), coding.ExtensionBindings{
		UIContext: ui,
		Mode:      extension.ModePrint,
	}); err != nil {
		t.Fatalf("BindExtensions: %v", err)
	}

	invokeTool, ok := sess.GetToolDefinition("invoke_subagent")
	if !ok {
		t.Fatal("expected real invoke_subagent tool from subagents.InlineExtension()")
	}

	fake := extensiontest.NewFake()
	ext := &feynmanExt{pi: fake}
	ext.registerWorkflowCommands()
	ctx := testCommandContext(cwd, ui, sess)

	if err := findCommandHandler(t, fake, workflowDeepResearch)(ctx, "real subagent e2e settle gate"); err != nil {
		t.Fatalf("/deepresearch start: %v", err)
	}

	for _, role := range []string{RoleFeynmanResearcher, RoleFeynmanVerifier, RoleFeynmanReviewer} {
		spec := map[string]any{
			"type_name": role,
			"role":      role,
			"prompt":    "Run check and report.",
		}
		if role == RoleFeynmanVerifier || role == RoleFeynmanReviewer {
			spec["verdict"] = true
		}
		args, _ := json.Marshal(map[string]any{
			"wait":      true,
			"subagents": []map[string]any{spec},
		})
		toolRes, execErr := invokeTool.Execute(ctx, "call-"+role, args, nil)
		if execErr != nil {
			t.Fatalf("real invoke_subagent(%s, wait:true): %v", role, execErr)
		}
		if err := ext.onToolExecutionEnd(ctx, extension.ToolExecutionEndEvent{
			ToolCallID: "call-" + role,
			ToolName:   "invoke_subagent",
			Result:     toolRes,
			IsError:    false,
		}); err != nil {
			t.Fatalf("onToolExecutionEnd(%s): %v", role, err)
		}
	}

	run := ext.activeWorkflowRun()
	if run == nil || !run.UsedMultiAgent || !run.VerifierPassed || !run.ReviewerPassed {
		t.Fatalf("expected UsedMultiAgent=true VerifierPassed=true ReviewerPassed=true from real invoke_subagent, got %+v", run)
	}
	if run.VerifierVerdict == nil || !run.VerifierVerdict.Passed() || run.ReviewerVerdict == nil || !run.ReviewerVerdict.Passed() {
		t.Fatalf("expected structured pass verdicts recorded, got verifier=%+v reviewer=%+v", run.VerifierVerdict, run.ReviewerVerdict)
	}

	// Write deliverable + provenance and verify OnAgentBeforeSettle settles cleanly (Continue == nil).
	if err := os.MkdirAll(filepath.Dir(run.DeliverablePath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(run.DeliverablePath, []byte("# Real Multi-Agent Brief\nVerified findings.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(run.ProvenancePath, []byte("# Provenance\n- https://arxiv.org/abs/2405.12345\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	settleRes, err := ext.onAgentBeforeSettle(ctx, &extension.AgentBeforeSettleEvent{
		BoundaryState: extension.BoundaryState{Outcome: extension.AgentActivityCompleted},
	})
	if err != nil || settleRes.Continue != nil {
		t.Fatalf("expected clean settle after real invoke_subagent researcher+verifier+reviewer, got res=%+v err=%v", settleRes, err)
	}
	if ext.workflowRun.Active || ext.workflowRun.Stage != "done" {
		t.Fatalf("expected Active=false Stage=done, got %+v", ext.workflowRun)
	}
}

func TestStrictJudgeToolCallGuard(t *testing.T) {
	_, cwd := setupIsolatedFeynmanDirs(t)
	t.Setenv(EnvOutputDir, cwd)
	ui := newStatusTestUI()
	ctx := testCommandContext(cwd, ui, nil)
	fake := extensiontest.NewFake()
	ext := &feynmanExt{pi: fake}
	ext.registerWorkflowCommands()

	makeEvt := func(subs []any) extension.CustomToolCallEvent {
		return extension.CustomToolCallEvent{
			ToolName: "invoke_subagent",
			Input:    map[string]any{"subagents": subs},
		}
	}

	// Outside strict workflows (standalone /review), verifier/reviewer without verdict: true are allowed.
	if err := findCommandHandler(t, fake, workflowReview)(ctx, "outputs/draft.md"); err != nil {
		t.Fatalf("/review start: %v", err)
	}
	res, err := ext.onStrictJudgeToolCall(ctx, makeEvt([]any{
		map[string]any{"type_name": RoleFeynmanReviewer, "role": "Standalone reviewer", "prompt": "review"},
	}))
	if err != nil || res.Block {
		t.Fatalf("standalone /review must not block non-verdict reviewer, got %+v err=%v", res, err)
	}

	// In strict workflows (/deepresearch, /lit, /recipe), verifier/reviewer MUST pass verdict: true.
	for _, kind := range []string{workflowDeepResearch, workflowLit, workflowRecipe} {
		if err := findCommandHandler(t, fake, kind)(ctx, "judge guard topic"); err != nil {
			t.Fatalf("/%s start: %v", kind, err)
		}
		for _, role := range []string{RoleFeynmanVerifier, RoleFeynmanReviewer} {
			// Omitted verdict -> blocked.
			r1, err := ext.onStrictJudgeToolCall(ctx, makeEvt([]any{
				map[string]any{"type_name": role, "role": role, "prompt": "check"},
			}))
			if err != nil || !r1.Block || !strings.Contains(r1.Reason, "verdict: true") {
				t.Fatalf("/%s %s without verdict should block, got %+v err=%v", kind, role, r1, err)
			}
			// Explicit verdict: false -> blocked.
			r2, err := ext.onStrictJudgeToolCall(ctx, makeEvt([]any{
				map[string]any{"type_name": role, "role": role, "prompt": "check", "verdict": false},
			}))
			if err != nil || !r2.Block {
				t.Fatalf("/%s %s with verdict:false should block, got %+v err=%v", kind, role, r2, err)
			}
			// Explicit verdict: true -> allowed.
			r3, err := ext.onStrictJudgeToolCall(ctx, makeEvt([]any{
				map[string]any{"type_name": role, "role": role, "prompt": "check", "verdict": true},
			}))
			if err != nil || r3.Block {
				t.Fatalf("/%s %s with verdict:true should pass, got %+v err=%v", kind, role, r3, err)
			}
		}
		// Researcher and writer do not require verdict: true.
		r4, err := ext.onStrictJudgeToolCall(ctx, makeEvt([]any{
			map[string]any{"type_name": RoleFeynmanResearcher, "role": "Gather", "prompt": "search"},
			map[string]any{"type_name": RoleFeynmanWriter, "role": "Draft", "prompt": "write"},
		}))
		if err != nil || r4.Block {
			t.Fatalf("/%s researcher/writer must not be blocked, got %+v err=%v", kind, r4, err)
		}
	}
}

func TestSettleGateRequiresPassVerdictAndSurfacesFailSummary(t *testing.T) {
	_, cwd := setupIsolatedFeynmanDirs(t)
	t.Setenv(EnvOutputDir, cwd)
	ui := newStatusTestUI()
	ctx := testCommandContext(cwd, ui, nil)
	fake := extensiontest.NewFake()
	ext := &feynmanExt{pi: fake}
	ext.registerWorkflowCommands()

	if err := findCommandHandler(t, fake, workflowDeepResearch)(ctx, "verdict fail retry"); err != nil {
		t.Fatalf("/deepresearch start: %v", err)
	}
	run := ext.activeWorkflowRun()
	if err := os.MkdirAll(filepath.Dir(run.DeliverablePath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(run.DeliverablePath, []byte("# Draft\nFindings.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(run.ProvenancePath, []byte("# Provenance\n- https://example.org\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Verifier passes, reviewer fails with concrete summary.
	_ = ext.onToolExecutionEnd(ctx, extension.ToolExecutionEndEvent{
		ToolName: "invoke_subagent",
		Result: map[string]any{
			"details": map[string]any{
				"subagents": []subagents.InvokeResult{
					{
						TypeName: RoleFeynmanVerifier,
						Status:   string(jobs.StatusIdle),
						Verdict:  &subagents.Verdict{Decision: subagents.VerdictPass, Summary: "All URLs verified."},
					},
				},
			},
		},
	})
	_ = ext.onToolExecutionEnd(ctx, extension.ToolExecutionEndEvent{
		ToolName: "invoke_subagent",
		Result: map[string]any{
			"details": map[string]any{
				"subagents": []subagents.InvokeResult{
					{
						TypeName: RoleFeynmanReviewer,
						Status:   string(jobs.StatusIdle),
						Verdict:  &subagents.Verdict{Decision: subagents.VerdictFail, Summary: "FATAL: Section 2 overclaims 2x speedup without baseline."},
					},
				},
			},
		},
	})

	completedEvt := &extension.AgentBeforeSettleEvent{
		BoundaryState: extension.BoundaryState{Outcome: extension.AgentActivityCompleted},
	}
	res1, err := ext.onAgentBeforeSettle(ctx, completedEvt)
	if err != nil || res1.Continue == nil || !*res1.Continue {
		t.Fatalf("expected settle nudge on reviewer verdict=fail, got res=%+v err=%v", res1, err)
	}
	nudge1, _ := (*res1.Entries)[0].Content.(string)
	if !strings.Contains(nudge1, "FATAL: Section 2 overclaims 2x speedup without baseline.") {
		t.Fatalf("expected fail summary surfaced in nudge:\n%s", nudge1)
	}
	if strings.Contains(nudge1, "feynman-verifier judge recorded") {
		t.Fatalf("already-passed verifier must not be flagged as failed:\n%s", nudge1)
	}

	// Re-run only reviewer to pass -> settles cleanly without invalidating verifier.
	_ = ext.onToolExecutionEnd(ctx, extension.ToolExecutionEndEvent{
		ToolName: "invoke_subagent",
		Result: map[string]any{
			"details": map[string]any{
				"subagents": []subagents.InvokeResult{
					{
						TypeName: RoleFeynmanReviewer,
						Status:   string(jobs.StatusIdle),
						Verdict:  &subagents.Verdict{Decision: subagents.VerdictPass, Summary: "Baseline caveat added; zero FATAL/MAJOR blockers."},
					},
				},
			},
		},
	})

	res2, err := ext.onAgentBeforeSettle(ctx, completedEvt)
	if err != nil || res2.Continue != nil {
		t.Fatalf("expected clean settle once reviewer re-ran to pass, got res=%+v err=%v", res2, err)
	}
	if ext.workflowRun.Active || !ext.workflowRun.VerifierPassed || !ext.workflowRun.ReviewerPassed || ext.workflowRun.Stage != "done" {
		t.Fatalf("unexpected final run: %+v", ext.workflowRun)
	}
}

func TestSettleGateRejectsMissingVerdictAndAllowsBlockedOverride(t *testing.T) {
	_, cwd := setupIsolatedFeynmanDirs(t)
	t.Setenv(EnvOutputDir, cwd)
	ui := newStatusTestUI()
	ctx := testCommandContext(cwd, ui, nil)
	fake := extensiontest.NewFake()
	ext := &feynmanExt{pi: fake}
	ext.registerWorkflowCommands()

	if err := findCommandHandler(t, fake, workflowLit)(ctx, "missing verdict test"); err != nil {
		t.Fatalf("/lit start: %v", err)
	}
	run := ext.activeWorkflowRun()
	if err := os.MkdirAll(filepath.Dir(run.DeliverablePath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(run.DeliverablePath, []byte("# Lit Review\nContent.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(run.ProvenancePath, []byte("# Provenance\n- https://example.org\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Both verifier and reviewer finish cleanly WITHOUT recording a Verdict.
	_ = ext.onToolExecutionEnd(ctx, extension.ToolExecutionEndEvent{
		ToolName: "invoke_subagent",
		Result: map[string]any{
			"details": map[string]any{
				"subagents": []subagents.InvokeResult{
					{TypeName: RoleFeynmanVerifier, Status: string(jobs.StatusIdle), Output: "Looks good."},
					{TypeName: RoleFeynmanReviewer, Status: string(jobs.StatusIdle), Output: "VERDICT: PASS"},
				},
			},
		},
	})

	completedEvt := &extension.AgentBeforeSettleEvent{
		BoundaryState: extension.BoundaryState{Outcome: extension.AgentActivityCompleted},
	}
	res1, err := ext.onAgentBeforeSettle(ctx, completedEvt)
	if err != nil || res1.Continue == nil || !*res1.Continue {
		t.Fatalf("prose-only / verdict-less judges must not satisfy strict settle gate, got res=%+v err=%v", res1, err)
	}
	nudge, _ := (*res1.Entries)[0].Content.(string)
	if !strings.Contains(nudge, "without a passing structured verdict") || !strings.Contains(nudge, "verdict: true") {
		t.Fatalf("expected missing structured verdict nudge, got:\n%s", nudge)
	}

	// Explicit Verification: BLOCKED in deliverable exits cleanly even after missing/failed verdicts.
	if err := os.WriteFile(run.DeliverablePath, []byte("# Lit Review\nVerification: BLOCKED\nAll scholarly APIs unreachable.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	resBlocked, err := ext.onAgentBeforeSettle(ctx, completedEvt)
	if err != nil || resBlocked.Continue != nil {
		t.Fatalf("expected Verification: BLOCKED to exit cleanly, got res=%+v err=%v", resBlocked, err)
	}
	if ext.workflowRun.Active || ext.workflowRun.Stage != "blocked" {
		t.Fatalf("expected stage=blocked Active=false, got %+v", ext.workflowRun)
	}
}

// µPi: guards observeSubagentToolEnd tracking successfully completed/launched Feynman judges
// inside partial-batch invoke_subagent errors (evt.IsError == true with Details["subagents"]).
func TestPartialBatchSubagentObservation(t *testing.T) {
	_, cwd := setupIsolatedFeynmanDirs(t)
	t.Setenv(EnvOutputDir, cwd)
	ui := newStatusTestUI()
	ctx := testCommandContext(cwd, ui, nil)
	ext := &feynmanExt{
		pi:    extensiontest.NewFake(),
		nowFn: func() time.Time { return time.Date(2026, 12, 22, 10, 0, 0, 0, time.UTC) },
	}

	if err := ext.handleWorkflowCommand(ctx, workflowSpecs[0], "partial batch tracking"); err != nil {
		t.Fatalf("start /deepresearch: %v", err)
	}

	// Partial async launch failure: verifier launched (running) while a 2nd subagent failed to start.
	_ = ext.onToolExecutionEnd(ctx, extension.ToolExecutionEndEvent{
		ToolName: "invoke_subagent",
		IsError:  true,
		Result: extension.AgentToolResult{
			Content: []ai.ToolResultMessageContent{
				ai.TextContent{Text: "partially launched 1 subagent(s) [sub-v1] before error: max concurrency"},
			},
			Details: map[string]any{
				"subagents": []subagents.InvokeResult{
					{ID: "sub-v1", TypeName: RoleFeynmanVerifier, Status: string(jobs.StatusRunning)},
				},
				"error": "max concurrency",
			},
		},
	})
	if !ext.workflowRun.UsedMultiAgent || !slices.Contains(ext.workflowRun.PendingVerifierIDs, "sub-v1") {
		t.Fatalf("expected sub-v1 tracked from partial async launch, got %+v", ext.workflowRun)
	}

	// Partial wait=true completion failure: verifier completed with pass verdict while 2nd subagent failed.
	_ = ext.onToolExecutionEnd(ctx, extension.ToolExecutionEndEvent{
		ToolName: "invoke_subagent",
		IsError:  true,
		Result: extension.AgentToolResult{
			Content: []ai.ToolResultMessageContent{
				ai.TextContent{Text: "partially completed 1 subagent(s) [sub-v2] before error: sibling failed"},
			},
			Details: map[string]any{
				"subagents": []subagents.InvokeResult{
					{
						ID:       "sub-v2",
						TypeName: RoleFeynmanVerifier,
						Status:   string(jobs.StatusIdle),
						Output:   "[verdict: pass] Citations verified.",
						Verdict:  &subagents.Verdict{Decision: subagents.VerdictPass, Summary: "Citations verified."},
					},
				},
				"error": "sibling failed",
			},
		},
	})
	if !ext.workflowRun.VerifierPassed || ext.workflowRun.VerifierVerdict == nil || !ext.workflowRun.VerifierVerdict.Passed() {
		t.Fatalf("expected VerifierPassed=true from partial completed batch, got %+v", ext.workflowRun)
	}
}

// µPi: guards restoreWorkflowRun clearing stale PendingVerifierIDs/PendingReviewerIDs from a
// prior process while preserving Active=true and persisting the reconciled state.json.
func TestRestoreWorkflowRunClearsOrphanedPendingIDs(t *testing.T) {
	agentDir, cwd := setupIsolatedFeynmanDirs(t)
	ui := newTestUI()
	sess := newTestSession(t, agentDir, cwd, ui)
	paths := ResolveArtifactPaths(sess, LoadSettings())
	if err := paths.EnsureScratchDirs(); err != nil {
		t.Fatal(err)
	}
	stale := &WorkflowRun{
		Kind:               workflowDeepResearch,
		Slug:               "orphan-check",
		Topic:              "orphan check",
		Stage:              "draft",
		ScratchDir:         paths.ScratchRoot,
		OutputDir:          paths.OutputRoot,
		DeliverablePath:    paths.OutputFile("orphan-check.md"),
		ProvenancePath:     paths.OutputFile("orphan-check.provenance.md"),
		UsedMultiAgent:     true,
		PendingVerifierIDs: []string{"dead-sub-1"},
		PendingReviewerIDs: []string{"dead-sub-2"},
		Active:             true,
		StartedAt:          time.Date(2026, 12, 22, 10, 0, 0, 0, time.UTC),
	}
	if err := saveWorkflowState(paths.StateFile, stale); err != nil {
		t.Fatal(err)
	}

	ext := &feynmanExt{}
	ctx := extension.WithContext(context.Background(), extension.NewContext(cwd, ui, func() error { return nil }, extension.ContextActions{
		HostSession: func() any { return sess },
	}))
	ext.restoreWorkflowRun(ctx, sess)

	run := ext.activeWorkflowRun()
	if run == nil || !run.Active {
		t.Fatalf("expected restored run Active=true, got %+v", run)
	}
	if len(run.PendingVerifierIDs) != 0 || len(run.PendingReviewerIDs) != 0 {
		t.Fatalf("expected stale pending IDs cleared on cold reload, got verifier=%v reviewer=%v", run.PendingVerifierIDs, run.PendingReviewerIDs)
	}
	reloaded, err := loadWorkflowState(paths.StateFile)
	if err != nil {
		t.Fatalf("loadWorkflowState: %v", err)
	}
	if len(reloaded.PendingVerifierIDs) != 0 || len(reloaded.PendingReviewerIDs) != 0 || !reloaded.Active {
		t.Fatalf("expected reconciled state persisted on disk, got %+v", reloaded)
	}
}

// µPi: guards stale-run pointer checks so replacing or cancelling e.workflowRun while
// onAgentBeforeSettle/reconcilePendingSubagents is unlocked never clobbers the replacement run.
func TestOnAgentBeforeSettleStaleRunPointerGuard(t *testing.T) {
	_, cwd := setupIsolatedFeynmanDirs(t)
	t.Setenv(EnvOutputDir, cwd)
	ui := newStatusTestUI()
	ctx := testCommandContext(cwd, ui, nil)
	ext := &feynmanExt{
		pi:    extensiontest.NewFake(),
		nowFn: func() time.Time { return time.Date(2026, 12, 22, 10, 0, 0, 0, time.UTC) },
	}

	if err := ext.handleWorkflowCommand(ctx, workflowSpecs[0], "original run"); err != nil {
		t.Fatalf("start original run: %v", err)
	}
	origPtr := ext.workflowRun

	// Simulate a replacement workflow starting before finishWorkflowRunIfMatch runs for origPtr.
	if err := ext.handleWorkflowCommand(ctx, workflowSpecs[1], "replacement run"); err != nil {
		t.Fatalf("start replacement run: %v", err)
	}
	newPtr := ext.workflowRun
	if newPtr == origPtr {
		t.Fatal("expected distinct WorkflowRun pointer for replacement run")
	}

	ext.finishWorkflowRunIfMatch(ctx, origPtr, ext.workflowStatePath, "done")
	ext.markWorkflowStageIfMatch(ctx, origPtr, "awaiting_env")
	if ok := ext.confirmReplicateEnvironmentIfMatch(ctx, origPtr); ok {
		t.Fatal("expected confirmReplicateEnvironmentIfMatch to reject stale run pointer")
	}

	active := ext.activeWorkflowRun()
	if active == nil || !active.Active || active.Topic != "replacement run" || active.Stage != "plan" {
		t.Fatalf("replacement workflow was clobbered by stale run operations: %+v", active)
	}
}

// µPi: guards 0.5.18 Unicode case-folding and duplicate/malformed key fail-closed hardening in
// onStrictJudgeToolCall so folded keys like "Subagents", "TYPE_NAME", or duplicate "verdict"
// cannot bypass structured judge enforcement.
func TestStrictJudgeToolCallKeyFoldingAndDuplicates(t *testing.T) {
	ext := &feynmanExt{
		workflowRun: &WorkflowRun{
			Kind:   workflowDeepResearch,
			Active: true,
		},
	}

	blockedCases := []struct {
		name  string
		input map[string]any
	}{
		{
			name: "uppercase Subagents and TYPE_NAME without verdict",
			input: map[string]any{
				"Subagents": []any{
					map[string]any{"TYPE_NAME": RoleFeynmanVerifier, "role": "Verifier"},
				},
			},
		},
		{
			name: "duplicate subagents keys",
			input: map[string]any{
				"subagents": []any{map[string]any{"type_name": RoleFeynmanResearcher}},
				"SUBAGENTS": []any{map[string]any{"type_name": RoleFeynmanVerifier}},
			},
		},
		{
			name: "malformed non-slice subagents",
			input: map[string]any{
				"Subagents": "not-a-slice",
			},
		},
		{
			name: "malformed non-map entry",
			input: map[string]any{
				"subagents": []any{"bad-entry"},
			},
		},
		{
			name: "duplicate type_name keys",
			input: map[string]any{
				"subagents": []any{
					map[string]any{"type_name": RoleFeynmanResearcher, "TYPE_NAME": RoleFeynmanVerifier, "verdict": true},
				},
			},
		},
		{
			name: "duplicate verdict keys",
			input: map[string]any{
				"subagents": []any{
					map[string]any{"type_name": RoleFeynmanReviewer, "verdict": true, "VERDICT": false},
				},
			},
		},
		{
			name: "non-bool verdict value",
			input: map[string]any{
				"subagents": []any{
					map[string]any{"type_name": RoleFeynmanVerifier, "Verdict": "true"},
				},
			},
		},
	}

	for _, tc := range blockedCases {
		t.Run("block/"+tc.name, func(t *testing.T) {
			res, err := ext.onStrictJudgeToolCall(context.Background(), extension.CustomToolCallEvent{
				ToolName: "invoke_subagent",
				Input:    tc.input,
			})
			if err != nil {
				t.Fatalf("unexpected err: %v", err)
			}
			if !res.Block {
				t.Fatalf("expected onStrictJudgeToolCall to block %s, got %+v", tc.name, res)
			}
		})
	}

	// Valid folded keys with Verdict=true pass cleanly.
	res, err := ext.onStrictJudgeToolCall(context.Background(), extension.CustomToolCallEvent{
		ToolName: "invoke_subagent",
		Input: map[string]any{
			"Subagents": []any{
				map[string]any{"TYPE_NAME": RoleFeynmanVerifier, "Role": "Verifier", "Verdict": true},
			},
		},
	})
	if err != nil || res.Block {
		t.Fatalf("expected valid folded judge invocation to pass, got res=%+v err=%v", res, err)
	}
}

// µPi: guards that /feynman cancel tracks all live feynman-* workflow subagents and terminates
// them silently via Manager.KillSilent without leaving unreported hub wake-up reports.
func TestCancelActiveWorkflowKillsTrackedSubagentsSilently(t *testing.T) {
	agentDir, cwd := setupIsolatedFeynmanDirs(t)
	t.Setenv(EnvEnabled, "on")
	t.Setenv(EnvOutputDir, cwd)

	ui := newStatusTestUI()
	sess := newTestSession(t, agentDir, cwd, ui, subagents.InlineExtension(), InlineExtension())
	hub := sess.BackgroundJobs()

	var killedResearcher, killedVerifier bool
	var rHandle, vHandle *jobs.JobHandle
	rHandle = hub.Add(jobs.JobSpec{
		Kind:    jobs.KindSubagent,
		Role:    RoleFeynmanResearcher,
		Command: "gather papers",
		Kill: func() {
			killedResearcher = true
			rHandle.EndSilent(jobs.StatusKilled, nil, "")
		},
	}, time.Now())
	vHandle = hub.Add(jobs.JobSpec{
		Kind:    jobs.KindSubagent,
		Role:    RoleFeynmanVerifier,
		Command: "verify citations",
		Kill: func() {
			killedVerifier = true
			vHandle.EndSilent(jobs.StatusKilled, nil, "")
		},
	}, time.Now())
	// Seed a pending parent report on researcher to ensure KillSilent drains it.
	rHandle.NotifyParent("stale researcher update")

	ext := &feynmanExt{
		pi:    extensiontest.NewFake(),
		nowFn: func() time.Time { return time.Date(2026, 12, 23, 10, 0, 0, 0, time.UTC) },
	}
	ctx := testCommandContext(cwd, ui, sess)
	if err := ext.handleWorkflowCommand(ctx, workflowSpecs[0], "silent cancel test"); err != nil {
		t.Fatalf("start workflow: %v", err)
	}

	// Record live idle researcher and async running verifier via observeSubagentToolEnd.
	ext.observeSubagentToolEnd(ctx, extension.ToolExecutionEndEvent{
		ToolName: "invoke_subagent",
		Result: extension.AgentToolResult{
			Content: []ai.ToolResultMessageContent{ai.TextContent{Text: "Completed subagent(s): 1"}},
			Details: map[string]any{
				"subagents": []subagents.InvokeResult{
					{ID: rHandle.Job.ID, TypeName: RoleFeynmanResearcher, Status: string(jobs.StatusIdle), Output: "notes saved"},
				},
			},
		},
	})
	ext.observeSubagentToolEnd(ctx, extension.ToolExecutionEndEvent{
		ToolName: "invoke_subagent",
		Result: extension.AgentToolResult{
			Content: []ai.ToolResultMessageContent{ai.TextContent{Text: "Launched subagent(s): 1"}},
			Details: map[string]any{
				"subagents": []subagents.InvokeResult{
					{ID: vHandle.Job.ID, TypeName: RoleFeynmanVerifier, Status: string(jobs.StatusRunning)},
				},
			},
		},
	})

	runBefore := ext.activeWorkflowRun()
	if !slices.Contains(runBefore.ActiveSubagentIDs, rHandle.Job.ID) || !slices.Contains(runBefore.ActiveSubagentIDs, vHandle.Job.ID) {
		t.Fatalf("expected both live subagents tracked in ActiveSubagentIDs, got %v", runBefore.ActiveSubagentIDs)
	}

	msg, cancelled := ext.cancelActiveWorkflow(ctx, sess)
	if !cancelled || !strings.Contains(msg, "Cancelled active Feynman workflow /deepresearch") {
		t.Fatalf("cancelActiveWorkflow = (%q, %v)", msg, cancelled)
	}
	if !killedResearcher || !killedVerifier {
		t.Fatalf("expected both subagents killed silently: researcher=%v verifier=%v", killedResearcher, killedVerifier)
	}
	if unreported := hub.TakeUnreported(jobs.ReportedMessage); len(unreported) != 0 {
		t.Fatalf("expected 0 unreported hub reports after silent cancel, got %+v", unreported)
	}
	reloaded, err := loadWorkflowState(ext.workflowStatePath)
	if err != nil {
		t.Fatalf("loadWorkflowState: %v", err)
	}
	if reloaded.Active || reloaded.Stage != "cancelled" || len(reloaded.ActiveSubagentIDs) != 0 || len(reloaded.PendingVerifierIDs) != 0 {
		t.Fatalf("unexpected cancelled workflow state: %+v", reloaded)
	}
}

// µPi: guards that expandWorkflowPrompt injects autonomous completion & verification-integrity
// guidance (moved out of global coding prompt in 0.5.18) while preserving /replicate's single pause.
func TestExpandWorkflowPromptAutonomousExecution(t *testing.T) {
	run := &WorkflowRun{
		Kind:            workflowLit,
		Slug:            "test-slug",
		Topic:           "test topic",
		ScratchDir:      "/tmp/scratch",
		OutputDir:       "/tmp/out",
		DeliverablePath: "/tmp/out/test-slug.md",
		ProvenancePath:  "/tmp/out/test-slug.provenance.md",
	}
	litPrompt, err := expandWorkflowPrompt(workflowLit, run, "2026-12-23", summarizeParams{})
	if err != nil {
		t.Fatalf("expandWorkflowPrompt(lit): %v", err)
	}
	if !strings.Contains(litPrompt, "Autonomous execution: Work autonomously until the workflow deliverable") {
		t.Fatalf("/lit prompt missing autonomous execution clause:\n%s", litPrompt)
	}

	repRun := *run
	repRun.Kind = workflowReplicate
	repPrompt, err := expandWorkflowPrompt(workflowReplicate, &repRun, "2026-12-23", summarizeParams{})
	if err != nil {
		t.Fatalf("expandWorkflowPrompt(replicate): %v", err)
	}
	if !strings.Contains(repPrompt, "Autonomous execution: Pause once for the user's execution-environment choice") {
		t.Fatalf("/replicate prompt missing environment-pause autonomous execution clause:\n%s", repPrompt)
	}
}

// µPi: guards structured Verdict deep-copying, JSON extraction of blocking_findings and
// advisory_findings, and settle-gate feedback formatting (blocking surfaced, advisory omitted).
func TestVerdictStructuredFindingsCloneExtractAndFeedback(t *testing.T) {
	t.Run("cloneVerdict deep-copies slices", func(t *testing.T) {
		orig := &subagents.Verdict{
			Decision:         subagents.VerdictFail,
			Summary:          "contract violated",
			BlockingFindings: []subagents.VerdictFinding{{ClauseRef: "R1", Evidence: "bad metric"}},
			AdvisoryFindings: []string{"optional note"},
		}
		cp := cloneVerdict(orig)
		cp.BlockingFindings[0].ClauseRef = "MUTATED"
		cp.AdvisoryFindings[0] = "MUTATED"
		if orig.BlockingFindings[0].ClauseRef != "R1" || orig.AdvisoryFindings[0] != "optional note" {
			t.Fatalf("cloneVerdict did not isolate slices: %+v", orig)
		}
	})

	t.Run("extractVerdictValue parses value and map payloads", func(t *testing.T) {
		val := subagents.Verdict{
			Decision:         subagents.VerdictFail,
			Summary:          "value fail",
			BlockingFindings: []subagents.VerdictFinding{{ClauseRef: "C1", Evidence: "ev1"}},
			AdvisoryFindings: []string{"adv1"},
		}
		gotVal := extractVerdictValue(val)
		gotVal.BlockingFindings[0].ClauseRef = "MUTATED"
		gotVal.AdvisoryFindings[0] = "MUTATED"
		if val.BlockingFindings[0].ClauseRef != "C1" || val.AdvisoryFindings[0] != "adv1" {
			t.Fatalf("extractVerdictValue(value) did not clone slices: %+v", val)
		}

		rawMap := map[string]any{
			"decision": "fail",
			"summary":  "map fail",
			"blocking_findings": []any{
				map[string]any{"clause_ref": " R2 ", "evidence": " missing citation "},
				map[string]any{"clause_ref": "", "evidence": "ignored"},
			},
			"advisory_findings": []any{" consider polishing ", "", 42},
		}
		gotMap := extractVerdictValue(rawMap)
		if gotMap == nil || gotMap.Decision != subagents.VerdictFail || gotMap.Summary != "map fail" {
			t.Fatalf("unexpected map verdict: %+v", gotMap)
		}
		if len(gotMap.BlockingFindings) != 1 || gotMap.BlockingFindings[0].ClauseRef != "R2" || gotMap.BlockingFindings[0].Evidence != "missing citation" {
			t.Fatalf("unexpected blocking_findings: %+v", gotMap.BlockingFindings)
		}
		if !slices.Equal(gotMap.AdvisoryFindings, []string{"consider polishing"}) {
			t.Fatalf("unexpected advisory_findings: %+v", gotMap.AdvisoryFindings)
		}
	})

	t.Run("collectMissingWorkflowRequirements surfaces BlockingFindings and omits AdvisoryFindings", func(t *testing.T) {
		dir := t.TempDir()
		deliv := filepath.Join(dir, "brief.md")
		prov := filepath.Join(dir, "brief.provenance.md")
		if err := os.WriteFile(deliv, []byte("# Brief\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(prov, []byte("# Prov\n"), 0o600); err != nil {
			t.Fatal(err)
		}

		failRun := &WorkflowRun{
			Kind:            workflowDeepResearch,
			DeliverablePath: deliv,
			ProvenancePath:  prov,
			UsedMultiAgent:  true,
			VerifierVerdict: &subagents.Verdict{
				Decision:         subagents.VerdictFail,
				Summary:          "Citation audit failed.",
				BlockingFindings: []subagents.VerdictFinding{{ClauseRef: "CIT-1", Evidence: "dead URL in §2"}},
				AdvisoryFindings: []string{"advisory-must-not-appear"},
			},
			ReviewerPassed: true,
		}
		missing := collectMissingWorkflowRequirements(failRun, deliv, true)
		if len(missing) != 1 {
			t.Fatalf("expected 1 missing requirement, got %v", missing)
		}
		if !strings.Contains(missing[0], "Citation audit failed.") || !strings.Contains(missing[0], "[CIT-1] dead URL in §2") {
			t.Fatalf("missing requirement did not surface summary and blocking findings: %q", missing[0])
		}
		if strings.Contains(missing[0], "advisory-must-not-appear") {
			t.Fatalf("advisory findings must not be surfaced as blockers: %q", missing[0])
		}

		// Oversized blocking_findings are bounded cleanly without splitting multi-byte UTF-8 runes.
		var many []subagents.VerdictFinding
		for i := range 10 {
			many = append(many, subagents.VerdictFinding{ClauseRef: "C", Evidence: strings.Repeat("x", 120) + string(rune('0'+i))})
		}
		bounded := formatFailedVerdictFeedback(&subagents.Verdict{
			Decision:         subagents.VerdictFail,
			Summary:          "many failures",
			BlockingFindings: many,
		})
		if !strings.Contains(bounded, "... (") || len(bounded) > 1400 {
			t.Fatalf("expected bounded blocking findings feedback, got len=%d: %q", len(bounded), bounded)
		}
		singleUTF8 := formatFailedVerdictFeedback(&subagents.Verdict{
			Decision: subagents.VerdictFail,
			Summary:  "utf8 failure",
			BlockingFindings: []subagents.VerdictFinding{{
				ClauseRef: "R1", // "[R1] " is 5 bytes so byte 600 lands inside a 3-byte "—" rune.
				Evidence:  strings.Repeat("—", 350),
			}},
		})
		if !strings.HasSuffix(singleUTF8, "...") {
			t.Fatalf("expected truncated suffix on oversized UTF-8 finding, got %q", singleUTF8)
		}
		if !utf8.ValidString(singleUTF8) {
			t.Fatalf("truncated UTF-8 finding produced invalid UTF-8: %q", singleUTF8)
		}

		// Pass verdict with AdvisoryFindings must never block completion.
		passRun := &WorkflowRun{
			Kind:            workflowDeepResearch,
			DeliverablePath: deliv,
			ProvenancePath:  prov,
			UsedMultiAgent:  true,
			VerifierPassed:  true,
			VerifierVerdict: &subagents.Verdict{
				Decision:         subagents.VerdictPass,
				Summary:          "All verified.",
				AdvisoryFindings: []string{"nice-to-have"},
			},
			ReviewerPassed: true,
		}
		if got := collectMissingWorkflowRequirements(passRun, deliv, true); len(got) != 0 {
			t.Fatalf("expected no blockers on pass with advisory findings, got %v", got)
		}
	})
}
