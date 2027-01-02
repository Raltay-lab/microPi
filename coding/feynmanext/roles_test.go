package feynmanext

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
	"weak"

	"github.com/MichaelKinsy/PiG/ai"
	"github.com/MichaelKinsy/PiG/coding/chatrecallext"
	"github.com/MichaelKinsy/PiG/coding/extension"
	"github.com/MichaelKinsy/PiG/coding/subagents"
	"github.com/MichaelKinsy/PiG/coding/websearchext"
	"github.com/MichaelKinsy/PiG/coding/workflows"
)

func TestFeynmanRoleRegistrationNoShadowingAndUserOverrides(t *testing.T) {
	agentDir, cwd := setupIsolatedFeynmanDirs(t)

	// Configure a settings.json role override for feynman-researcher before session creation.
	settingsJSON := `{
		"subagents": {
			"roles": {
				"feynman-researcher": {
					"thinkingLevel": "low"
				},
				"feynman-writer": {
					"thinkingLevel": "high"
				}
			}
		}
	}`
	if err := os.WriteFile(filepath.Join(agentDir, "settings.json"), []byte(settingsJSON), 0o600); err != nil {
		t.Fatalf("write settings.json: %v", err)
	}

	// 1. Disabled by default: none of the 4 Feynman roles should be registered.
	if err := SaveSettings(Settings{Enabled: false}); err != nil {
		t.Fatal(err)
	}
	disabledSess := newTestSession(t, agentDir, cwd, newTestUI(), subagents.InlineExtension(), InlineExtension())
	disabledMgr := subagents.ForSession(disabledSess)
	if disabledMgr == nil {
		t.Fatal("expected non-nil subagents.Manager")
	}
	for _, role := range []string{RoleFeynmanResearcher, RoleFeynmanWriter, RoleFeynmanVerifier, RoleFeynmanReviewer} {
		if _, ok := disabledMgr.ResolveRole(role); ok {
			t.Fatalf("role %q must NOT be registered when feynman is disabled", role)
		}
	}

	// 2. Enabled: all 4 Feynman roles register cleanly without shadowing built-in research or verifier.
	if err := SaveSettings(Settings{Enabled: true}); err != nil {
		t.Fatal(err)
	}
	sess := newTestSession(t, agentDir, cwd, newTestUI(), subagents.InlineExtension(), InlineExtension())
	mgr := subagents.ForSession(sess)
	if mgr == nil {
		t.Fatal("expected non-nil subagents.Manager")
	}

	expected := []struct {
		name      string
		model     string
		thinking  string
		write     bool
		mcp       bool
		subagents bool
	}{
		{RoleFeynmanResearcher, "inherit", "high", true, true, false},
		{RoleFeynmanWriter, "inherit", "medium", true, false, false},
		{RoleFeynmanVerifier, "inherit", "medium", true, true, false},
		{RoleFeynmanReviewer, "inherit", "high", true, true, false},
	}

	for _, want := range expected {
		spec, ok := mgr.ResolveRole(want.name)
		if !ok {
			t.Fatalf("expected role %q registered when feynman is enabled", want.name)
		}
		if spec.Model != want.model || spec.ThinkingLevel != want.thinking ||
			spec.EnableWrite != want.write || spec.EnableMCP != want.mcp ||
			spec.EnableSubagents != want.subagents {
			t.Fatalf("role %q mismatch: got %+v, want %+v", want.name, spec, want)
		}
		if strings.TrimSpace(spec.SystemPrompt) == "" {
			t.Fatalf("role %q has empty SystemPrompt", want.name)
		}
		if strings.Contains(spec.SystemPrompt, "workflow.js") || strings.Contains(spec.SystemPrompt, "feynman alpha") {
			t.Fatalf("role %q prompt still references legacy Feynman CLI/JS primitives", want.name)
		}
	}

	// Verify writer enforces explicit offline local tool allowlist and skill isolation.
	writerSpec, _ := mgr.ResolveRole(RoleFeynmanWriter)
	if !slices.Equal(writerSpec.Tools, feynmanWriterOfflineTools) {
		t.Fatalf("feynman-writer Tools = %v, want %v", writerSpec.Tools, feynmanWriterOfflineTools)
	}
	if !writerSpec.ToolsSpecified || !writerSpec.NoSkills {
		t.Fatalf("feynman-writer must set ToolsSpecified=true and NoSkills=true, got %+v", writerSpec)
	}
	// Verify reviewer keeps project context so fork: true remains valid.
	reviewerSpec, _ := mgr.ResolveRole(RoleFeynmanReviewer)
	if reviewerSpec.NoProjectContext {
		t.Fatalf("feynman-reviewer must keep NoProjectContext=false for fork compatibility, got %+v", reviewerSpec)
	}

	// Built-in research and verifier roles must remain unshadowed and intact.
	builtinResearch, ok := mgr.ResolveRole("research")
	if !ok || !mgr.IsRoleReadOnly("research") || strings.Contains(builtinResearch.SystemPrompt, "Feynman") {
		t.Fatalf("built-in research role appears shadowed or altered: ok=%v spec=%+v", ok, builtinResearch)
	}
	builtinVerifier, ok := mgr.ResolveRole("verifier")
	if !ok || builtinVerifier.EnableWrite || strings.Contains(builtinVerifier.SystemPrompt, "Feynman") {
		t.Fatalf("built-in verifier role appears shadowed or altered: ok=%v spec=%+v", ok, builtinVerifier)
	}

	// User overrides in settings.json (`subagents.roles.<name>`) must override role defaults.
	cfg := mgr.Config()
	resSpec, _ := mgr.ResolveRole(RoleFeynmanResearcher)
	gotThinking := subagents.ResolveThinkingLevel(cfg, RoleFeynmanResearcher, "", resSpec.ThinkingLevel, ai.ThinkingMedium, nil)
	if gotThinking != ai.ThinkingLow {
		t.Fatalf("expected settings.json override thinkingLevel=low for %s, got %q", RoleFeynmanResearcher, gotThinking)
	}
	gotWriterThinking := subagents.ResolveThinkingLevel(cfg, RoleFeynmanWriter, "", writerSpec.ThinkingLevel, ai.ThinkingMedium, nil)
	if gotWriterThinking != ai.ThinkingHigh {
		t.Fatalf("expected settings.json override thinkingLevel=high for %s, got %q", RoleFeynmanWriter, gotWriterThinking)
	}
}

func TestExtraChildToolProviderActiveFilteringAndOfflineWriter(t *testing.T) {
	agentDir, cwd := setupIsolatedFeynmanDirs(t)
	t.Setenv(EnvEnabled, "on")
	t.Setenv("MICROPI_FASTXIV", "on")

	binDir := writeFakePopplerBinaries(t)
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	// Stub active web_search + web_fetch extension (avoiding real network/SearXNG dependency).
	webSearchStub := extension.NamedInlineExtension{
		Name: "websearch-stub",
		Factory: func(pi extension.API) error {
			pi.RegisterTool(extension.ToolDefinition{
				Name:        websearchext.ToolName,
				Label:       "Web Search",
				Description: "Stub web_search",
				Parameters:  json.RawMessage(`{"type":"object","properties":{"query":{"type":"string"}}}`),
				Execute: func(_ context.Context, _ string, _ json.RawMessage, _ extension.AgentToolUpdateCallback) (extension.AgentToolResult, error) {
					return extension.AgentToolResult{}, nil
				},
			})
			pi.RegisterTool(extension.ToolDefinition{
				Name:        websearchext.FetchToolName,
				Label:       "Web Fetch",
				Description: "Stub web_fetch",
				Parameters:  json.RawMessage(`{"type":"object","properties":{"url":{"type":"string"}}}`),
				Execute: func(_ context.Context, _ string, _ json.RawMessage, _ extension.AgentToolUpdateCallback) (extension.AgentToolResult, error) {
					return extension.AgentToolResult{}, nil
				},
			})
			return nil
		},
	}

	// Stub active FastXiV arXiv tools (FastXiV moved out of tree to microPi-Plugins).
	fastxivStub := extension.NamedInlineExtension{
		Name: "fastxiv-stub",
		Factory: func(pi extension.API) error {
			for _, name := range []string{"arxiv_search", "arxiv_paper", "arxiv_related", "arxiv_fetch"} {
				pi.RegisterTool(extension.ToolDefinition{
					Name:        name,
					Label:       name,
					Description: "Stub " + name,
					Parameters:  json.RawMessage(`{"type":"object","properties":{}}`),
					Execute: func(_ context.Context, _ string, _ json.RawMessage, _ extension.AgentToolUpdateCallback) (extension.AgentToolResult, error) {
						return extension.AgentToolResult{}, nil
					},
				})
			}
			return nil
		},
	}

	sess := newTestSession(t, agentDir, cwd, newTestUI(),
		subagents.InlineExtension(),
		fastxivStub,
		chatrecallext.InlineExtension(),
		webSearchStub,
		InlineExtension(),
	)

	provider := makeFeynmanChildToolProvider(sess)
	wantTools := []string{
		scienceSearchToolName,
		hfDatasetInfoToolName,
		hfRepoFilesToolName,
		hfRepoReadFileToolName,
		paperReadToolName,
		pdfInfoToolName,
		pdfToImagesToolName,
		websearchext.FetchToolName,
		"arxiv_search",
		"arxiv_paper",
		"arxiv_related",
		"arxiv_fetch",
		websearchext.ToolName,
		chatrecallext.SearchToolName,
		chatrecallext.ReadToolName,
	}

	toolNamesOf := func(defs []extension.ToolDefinition) []string {
		out := make([]string, len(defs))
		for i, d := range defs {
			out[i] = d.Name
		}
		return out
	}

	// 1. researcher, verifier, and reviewer receive all active research tools including arxiv_fetch.
	for _, role := range []string{RoleFeynmanResearcher, RoleFeynmanVerifier, RoleFeynmanReviewer} {
		got := toolNamesOf(provider("sub1", "label", role))
		for _, want := range wantTools {
			if !slices.Contains(got, want) {
				t.Fatalf("role %q missing expected active tool %q; got=%v", role, want, got)
			}
		}
	}

	// 2. feynman-writer receives ZERO network/research tools.
	if got := provider("sub2", "Writer", RoleFeynmanWriter); len(got) != 0 {
		t.Fatalf("feynman-writer must receive 0 injected tools, got %v", toolNamesOf(got))
	}

	// 3. Non-Feynman roles receive ZERO injected tools.
	for _, nonFeynman := range []string{"research", "implementer", "verifier", "challenger", "self"} {
		if got := provider("sub3", "Other", nonFeynman); len(got) != 0 {
			t.Fatalf("non-Feynman role %q must receive 0 injected tools, got %v", nonFeynman, toolNamesOf(got))
		}
	}

	// 4. Deactivating arxiv_fetch and web_search in rootSess removes them from provider output immediately.
	filtered := make([]string, 0, len(sess.ActiveToolNames()))
	for _, name := range sess.ActiveToolNames() {
		if name == "arxiv_fetch" || name == "web_search" {
			continue
		}
		filtered = append(filtered, name)
	}
	sess.SetActiveToolsByName(filtered)

	gotAfter := toolNamesOf(provider("sub4", "Researcher", RoleFeynmanResearcher))
	if slices.Contains(gotAfter, "arxiv_fetch") || slices.Contains(gotAfter, "web_search") {
		t.Fatalf("inactive tools must be omitted from child tool injection; got=%v", gotAfter)
	}
	if !slices.Contains(gotAfter, scienceSearchToolName) || !slices.Contains(gotAfter, "arxiv_search") {
		t.Fatalf("remaining active tools should still be injected; got=%v", gotAfter)
	}
}

func TestSubagentProviderOnceGuardAcrossReload(t *testing.T) {
	agentDir, cwd := setupIsolatedFeynmanDirs(t)
	t.Setenv(EnvEnabled, "on")

	sess := newTestSession(t, agentDir, cwd, newTestUI(), subagents.InlineExtension(), InlineExtension())
	mgr1 := subagents.ForSession(sess)
	if mgr1 == nil {
		t.Fatal("expected mgr1")
	}
	if !isFeynmanManagerRegistered(mgr1) {
		t.Fatal("expected mgr1 recorded in feynmanRegisteredManagers after startup")
	}

	// Repeating registerFeynmanSubagents on the same Manager must not panic or duplicate registration.
	ext := &feynmanExt{}
	ext.registerFeynmanSubagents(sess)
	ext.registerFeynmanSubagents(sess)
	if !isFeynmanManagerRegistered(mgr1) {
		t.Fatal("expected mgr1 to remain registered")
	}

	// Full Session.Reload releases mgr1 and creates a fresh *subagents.Manager; roles & provider must re-register on mgr2.
	if err := sess.Reload(context.Background()); err != nil {
		t.Fatalf("sess.Reload: %v", err)
	}
	mgr2 := subagents.ForSession(sess)
	if mgr2 == nil {
		t.Fatal("expected mgr2 after reload")
	}
	if mgr2 == mgr1 {
		t.Fatal("expected Session.Reload to create a fresh *subagents.Manager")
	}
	if !isFeynmanManagerRegistered(mgr2) {
		t.Fatal("expected fresh mgr2 registered in feynmanRegisteredManagers after reload")
	}
	for _, role := range []string{RoleFeynmanResearcher, RoleFeynmanWriter, RoleFeynmanVerifier, RoleFeynmanReviewer} {
		if _, ok := mgr2.ResolveRole(role); !ok {
			t.Fatalf("expected role %q re-registered on mgr2 after reload", role)
		}
	}
}

func TestPlanReadOnlyGuardRejectsAllFourFeynmanRoles(t *testing.T) {
	agentDir, cwd := setupIsolatedFeynmanDirs(t)
	t.Setenv(EnvEnabled, "on")

	ui := newTestUI()
	sess := newTestSession(t, agentDir, cwd, ui,
		workflows.InlineExtension(),
		subagents.InlineExtension(),
		InlineExtension(),
	)

	mgr := subagents.ForSession(sess)
	if mgr == nil {
		t.Fatal("expected non-nil subagents.Manager")
	}

	// 1. All 4 Feynman roles have EnableWrite=true (and 3 have EnableMCP=true), so none are strictly read-only.
	for _, role := range []string{RoleFeynmanResearcher, RoleFeynmanWriter, RoleFeynmanVerifier, RoleFeynmanReviewer} {
		if mgr.IsRoleReadOnly(role) {
			t.Fatalf("role %q must NOT be considered strictly read-only", role)
		}
	}

	// 2. Enter /plan read-only mode and verify invoke_subagent is blocked by /plan's tool_call guard for all 4 roles.
	if err := sess.Prompt(context.Background(), "/plan on"); err != nil {
		t.Fatalf("/plan on: %v", err)
	}
	if mode, blocked := blockingWorkflowMode(sess); !blocked || mode != "plan" {
		t.Fatalf("expected active /plan read-only mode, got mode=%q blocked=%v", mode, blocked)
	}

	runner := sess.ExtensionRunner()
	if runner == nil {
		t.Fatal("expected non-nil ExtensionRunner")
	}
	for _, role := range []string{RoleFeynmanResearcher, RoleFeynmanWriter, RoleFeynmanVerifier, RoleFeynmanReviewer} {
		evt := extension.CustomToolCallEvent{
			ToolCallID: "tc-plan-" + role,
			ToolName:   "invoke_subagent",
			Input: map[string]any{
				"subagents": []any{
					map[string]any{
						"type_name": role,
						"role":      "test",
						"prompt":    "do work",
					},
				},
			},
		}
		res, err := runner.EmitToolCall(context.Background(), evt)
		if err != nil {
			t.Fatalf("EmitToolCall(%s): %v", role, err)
		}
		if !res.Block {
			t.Fatalf("expected /plan read-only guard to block invoke_subagent for role %q", role)
		}
		if !strings.Contains(strings.ToLower(res.Reason), "read-only") && !strings.Contains(strings.ToLower(res.Reason), "plan") {
			t.Fatalf("expected /plan block reason for %q to mention plan/read-only, got %q", role, res.Reason)
		}
	}
}

func TestHybridArtifactPathsAndLazyCreation(t *testing.T) {
	agentDir, cwd := setupIsolatedFeynmanDirs(t)
	t.Setenv(EnvEnabled, "on")

	// Session creation alone must NEVER eagerly create scratch or workspace deliverable directories.
	sess := newTestSession(t, agentDir, cwd, newTestUI(), InlineExtension())
	paths := ResolveArtifactPaths(sess, LoadSettings())

	wantScratchPrefix := filepath.Join(agentDir, "artifacts")
	if !strings.HasPrefix(paths.ScratchRoot, wantScratchPrefix) {
		t.Fatalf("ScratchRoot = %q, want under %q", paths.ScratchRoot, wantScratchPrefix)
	}
	if strings.HasPrefix(paths.ScratchRoot, cwd) {
		t.Fatalf("ScratchRoot %q must stay strictly out-of-repo (not under cwd %q)", paths.ScratchRoot, cwd)
	}
	if filepath.Base(paths.ScratchRoot) != ExtensionName {
		t.Fatalf("ScratchRoot leaf = %q, want %q", filepath.Base(paths.ScratchRoot), ExtensionName)
	}
	if paths.PlansDir != filepath.Join(paths.ScratchRoot, "plans") ||
		paths.DraftsDir != filepath.Join(paths.ScratchRoot, "drafts") ||
		paths.NotesDir != filepath.Join(paths.ScratchRoot, "notes") ||
		paths.StateFile != filepath.Join(paths.ScratchRoot, "state.json") {
		t.Fatalf("unexpected scratch subpaths: %+v", paths)
	}

	if paths.OutputRoot != cwd ||
		paths.OutputsDir != filepath.Join(cwd, "outputs") ||
		paths.PapersDir != filepath.Join(cwd, "papers") ||
		paths.WorkspaceNotes != filepath.Join(cwd, "notes") ||
		paths.ResearchLogPath != filepath.Join(cwd, "notes", "research-log.md") {
		t.Fatalf("unexpected deliverable paths: %+v", paths)
	}

	// Verify lazy creation: neither scratch nor deliverable dirs exist yet.
	for _, p := range []string{paths.ScratchRoot, paths.OutputsDir, paths.PapersDir, paths.WorkspaceNotes} {
		if _, err := os.Stat(p); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("directory %q should not be created eagerly (stat err=%v)", p, err)
		}
	}

	// EnsureScratchDirs creates only out-of-repo scratch dirs, keeping workspace untouched.
	if err := paths.EnsureScratchDirs(); err != nil {
		t.Fatalf("EnsureScratchDirs: %v", err)
	}
	for _, p := range []string{paths.ScratchRoot, paths.PlansDir, paths.DraftsDir, paths.NotesDir} {
		if info, err := os.Stat(p); err != nil || !info.IsDir() {
			t.Fatalf("expected scratch dir %q created, err=%v", p, err)
		}
	}
	if entries, err := os.ReadDir(cwd); err != nil || len(entries) != 0 {
		t.Fatalf("EnsureScratchDirs must not touch workspace cwd; entries=%v err=%v", entries, err)
	}

	// Custom outputDir via MICROPI_FEYNMAN_DIR resolves relative to cwd, and unsafe sessionID is sanitized.
	t.Setenv(EnvOutputDir, "research-out")
	custom := ResolveArtifactPathsFor(agentDir, "../../evil/session", cwd, LoadSettings())
	if !strings.HasPrefix(custom.ScratchRoot, filepath.Join(agentDir, "artifacts")) || strings.Contains(custom.ScratchRoot, "..") {
		t.Fatalf("unsafe sessionID was not sanitized: %q", custom.ScratchRoot)
	}
	if custom.OutputRoot != filepath.Join(cwd, "research-out") {
		t.Fatalf("OutputRoot = %q, want %q", custom.OutputRoot, filepath.Join(cwd, "research-out"))
	}
}

func TestSlugifyTopicSanitizationAndEdgeCases(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"Sparse Autoencoders for Mechanistic Interpretability in LLMs", "sparse-autoencoders-for-mechanistic-interpretability"},
		{"  FlashAttention-3: Fast & Accurate!  ", "flashattention-3-fast-accurate"},
		{"../../../etc/passwd", "etc-passwd"},
		{"../../..", "research"},
		{"", "research"},
		{"   ///\\\\\x00   ", "research"},
		{"a/b\\c\x00d..e", "a-b-c-d-e"},
		{"One Two Three Four Five Six Seven", "one-two-three-four-five"},
		{strings.Repeat("a", 80), strings.Repeat("a", maxSlugLen)},
	}
	for _, tc := range cases {
		got := SlugifyTopic(tc.in)
		if got != tc.want {
			t.Errorf("SlugifyTopic(%q) = %q, want %q", tc.in, got, tc.want)
		}
		if strings.Contains(got, "..") || strings.ContainsAny(got, `/\`+"\x00") {
			t.Errorf("SlugifyTopic(%q) produced unsafe path characters: %q", tc.in, got)
		}
	}
}

func TestOutputsWalkerAndInteractiveNonInteractiveModes(t *testing.T) {
	agentDir, cwd := setupIsolatedFeynmanDirs(t)
	t.Setenv(EnvEnabled, "on")

	// Prepare deliverables across outputs/, papers/, experiments/, notes/, plus hidden scratch & unsupported ext.
	for _, rel := range []string{"outputs", "outputs/.plans", "papers", "experiments"} {
		if err := os.MkdirAll(filepath.Join(cwd, rel), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	oldFile := filepath.Join(cwd, "outputs", "older.md")
	newFile := filepath.Join(cwd, "papers", "newer.md")
	expFile := filepath.Join(cwd, "experiments", "run.py")
	hiddenFile := filepath.Join(cwd, "outputs", ".plans", "hidden.md")
	binFile := filepath.Join(cwd, "outputs", "model.bin")

	if err := os.WriteFile(oldFile, []byte("# Older Brief\nbody\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(newFile, []byte("# Newer Paper\n"+strings.Repeat("x", 2048)+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(expFile, []byte("# Experiment Script\nprint('ok')\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(hiddenFile, []byte("# Hidden Plan\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(binFile, []byte{0, 1, 2, 3}, 0o644); err != nil {
		t.Fatal(err)
	}

	now := time.Now()
	_ = os.Chtimes(oldFile, now.Add(-3*time.Hour), now.Add(-3*time.Hour))
	_ = os.Chtimes(expFile, now.Add(-1*time.Hour), now.Add(-1*time.Hour))
	_ = os.Chtimes(newFile, now, now)

	items := collectOutputArtifacts(cwd)
	if len(items) != 3 {
		t.Fatalf("expected 3 artifacts (skipping hidden dir, missing notes/, and .bin), got %+v", items)
	}
	if items[0].RelPath != "papers/newer.md" || items[0].Title != "Newer Paper" {
		t.Fatalf("expected newest first, got %+v", items[0])
	}
	if items[1].RelPath != "experiments/run.py" || items[2].RelPath != "outputs/older.md" {
		t.Fatalf("unexpected mtime sort order: %+v", items)
	}

	// 1. Nil-UI / non-interactive mode writes clean formatted listing to outputWriter.
	var buf bytes.Buffer
	ext := &feynmanExt{outputWriter: &buf}
	sess := newTestSession(t, agentDir, cwd, newTestUI(), InlineExtension())
	if err := ext.handleOutputsCommand(context.Background(), sess); err != nil {
		t.Fatalf("handleOutputsCommand(nil UI): %v", err)
	}
	outText := buf.String()
	for _, want := range []string{"Artifacts (3):", "papers/newer.md -- Newer Paper", "2KB", "outputs/older.md -- Older Brief"} {
		if !strings.Contains(outText, want) {
			t.Fatalf("non-interactive outputs missing %q:\n%s", want, outText)
		}
	}

	// 2. Interactive Select cancellation (context.Canceled) exits silently without notifying or changing editor text.
	ui := newTestUI()
	ui.selectFn = func(_ string, _ []string) (string, error) {
		return "", context.Canceled
	}
	cancelCtx := extension.WithContext(context.Background(), extension.NewContext(cwd, ui, func() error { return nil }, extension.ContextActions{
		HostSession: func() any { return sess },
	}))
	if err := ext.handleOutputsCommand(cancelCtx, sess); err != nil {
		t.Fatalf("handleOutputsCommand(canceled): %v", err)
	}
	if ui.editorText != "" || ui.lastNotice() != "" {
		t.Fatalf("expected silent cancel, got editorText=%q notice=%q", ui.editorText, ui.lastNotice())
	}

	// 3. Interactive Select picks second item and sets editor text to "read <relpath>".
	ui2 := newTestUI()
	ui2.selectFn = func(title string, options []string) (string, error) {
		if title != "Artifacts (3)" {
			t.Errorf("Select title = %q, want Artifacts (3)", title)
		}
		return options[2], nil
	}
	pickCtx := extension.WithContext(context.Background(), extension.NewContext(cwd, ui2, func() error { return nil }, extension.ContextActions{
		HostSession: func() any { return sess },
	}))
	if err := ext.handleOutputsCommand(pickCtx, sess); err != nil {
		t.Fatalf("handleOutputsCommand(select): %v", err)
	}
	if ui2.editorText != "read outputs/older.md" {
		t.Fatalf("editorText = %q, want %q", ui2.editorText, "read outputs/older.md")
	}
}

func TestArtifactPathsConfinementAndNULSanitization(t *testing.T) {
	agentDir, cwd := setupIsolatedFeynmanDirs(t)
	paths := ResolveArtifactPathsFor(agentDir, "sess-1", cwd, Settings{OutputDir: DefaultOutputDir})

	methods := []struct {
		name    string
		baseDir string
		fn      func(string) string
	}{
		{"OutputFile", paths.OutputsDir, paths.OutputFile},
		{"PaperFile", paths.PapersDir, paths.PaperFile},
		{"ScratchPlan", paths.PlansDir, paths.ScratchPlan},
		{"ScratchDraft", paths.DraftsDir, paths.ScratchDraft},
		{"ScratchNote", paths.NotesDir, paths.ScratchNote},
	}

	hostileInputs := []string{
		"../../etc/passwd",
		"../state.json",
		"sub/../../../escape.md",
		"/abs/path/secret.md",
		"foo\x00bar.md",
		"bad\x01\x1f\x7fname.md",
		"..\\..\\win\\escape.md",
		"..",
		"/",
		"",
	}

	for _, m := range methods {
		for _, in := range hostileInputs {
			got := m.fn(in)
			if strings.ContainsRune(got, '\x00') {
				t.Fatalf("%s(%q) retained NUL byte: %q", m.name, in, got)
			}
			for _, r := range got {
				if r < 0x20 || r == 0x7f {
					t.Fatalf("%s(%q) retained ASCII control char %U: %q", m.name, in, r, got)
				}
			}
			rel, err := filepath.Rel(m.baseDir, got)
			if err != nil {
				t.Fatalf("%s(%q) filepath.Rel error: %v", m.name, in, err)
			}
			if rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
				t.Fatalf("%s(%q) escaped base dir %q -> %q (rel=%q)", m.name, in, m.baseDir, got, rel)
			}
		}
	}
}

func TestNoRoleLeakWithoutSubagentsExtension(t *testing.T) {
	agentDir, cwd := setupIsolatedFeynmanDirs(t)
	ui := newTestUI()
	sess := newTestSession(t, agentDir, cwd, ui, InlineExtension())
	ctx := context.Background()

	if err := sess.Prompt(ctx, "/feynman enable"); err != nil {
		t.Fatalf("/feynman enable: %v", err)
	}
	if err := sess.Prompt(ctx, "/feynman disable"); err != nil {
		t.Fatalf("/feynman disable: %v", err)
	}

	mgr := subagents.ForSession(sess)
	t.Cleanup(func() { subagents.ReleaseSession(sess) })
	for _, role := range []string{RoleFeynmanResearcher, RoleFeynmanWriter, RoleFeynmanVerifier, RoleFeynmanReviewer} {
		if _, ok := mgr.ResolveRole(role); ok {
			t.Fatalf("role %q leaked when builtin:subagents was not registered", role)
		}
	}
}

func TestOutputsCustomOutputDirEditorPath(t *testing.T) {
	t.Run("relative custom outputDir", func(t *testing.T) {
		agentDir, cwd := setupIsolatedFeynmanDirs(t)
		t.Setenv(EnvEnabled, "on")
		t.Setenv(EnvOutputDir, "research-out")

		target := filepath.Join(cwd, "research-out", "outputs", "brief.md")
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(target, []byte("# Custom Brief\n"), 0o644); err != nil {
			t.Fatal(err)
		}

		ui := newTestUI()
		ui.selectFn = func(_ string, options []string) (string, error) {
			return options[0], nil
		}
		sess := newTestSession(t, agentDir, cwd, ui, InlineExtension())
		if err := sess.Prompt(context.Background(), "/feynman outputs"); err != nil {
			t.Fatalf("/feynman outputs: %v", err)
		}
		if ui.editorText != "read research-out/outputs/brief.md" {
			t.Fatalf("editorText = %q, want %q", ui.editorText, "read research-out/outputs/brief.md")
		}
	})

	t.Run("absolute outputDir outside cwd", func(t *testing.T) {
		agentDir, cwd := setupIsolatedFeynmanDirs(t)
		t.Setenv(EnvEnabled, "on")
		extOutDir := t.TempDir()
		t.Setenv(EnvOutputDir, extOutDir)

		target := filepath.Join(extOutDir, "outputs", "external.md")
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(target, []byte("# External Brief\n"), 0o644); err != nil {
			t.Fatal(err)
		}

		ui := newTestUI()
		ui.selectFn = func(_ string, options []string) (string, error) {
			return options[0], nil
		}
		sess := newTestSession(t, agentDir, cwd, ui, InlineExtension())
		if err := sess.Prompt(context.Background(), "/feynman outputs"); err != nil {
			t.Fatalf("/feynman outputs: %v", err)
		}
		want := "read " + filepath.ToSlash(target)
		if ui.editorText != want {
			t.Fatalf("editorText = %q, want %q", ui.editorText, want)
		}
	})
}

func TestFeynmanJudgePromptsAndStrictWorkflowContracts(t *testing.T) {
	if !strings.Contains(feynmanVerifierPrompt, "Structured Judge Mode") ||
		!strings.Contains(feynmanVerifierPrompt, `verdict(decision="pass"`) ||
		!strings.Contains(feynmanVerifierPrompt, `verdict(decision="fail"`) {
		t.Fatal("feynmanVerifierPrompt missing structured judge mode rubric")
	}
	for _, want := range []string{
		"isRetracted",
		"updatedBy",
		"retraction status not checked",
		`source="crossref"`,
		`source="openalex"`,
		"not curl",
	} {
		if !strings.Contains(feynmanVerifierPrompt, want) {
			t.Fatalf("feynmanVerifierPrompt missing retraction-check rule %q", want)
		}
	}
	_, judgeSection, hasJudge := strings.Cut(feynmanVerifierPrompt, "## Structured Judge Mode")
	if !hasJudge || !strings.Contains(judgeSection, "retracted/withdrawn/removed papers cited as claim support") {
		t.Fatal("feynmanVerifierPrompt Structured Judge Mode missing retracted/withdrawn/removed fail condition")
	}
	if !strings.Contains(feynmanReviewerPrompt, "Structured Judge Mode") ||
		!strings.Contains(feynmanReviewerPrompt, "standalone /review mode only") ||
		!strings.Contains(feynmanReviewerPrompt, "omit any prose Verdict heading") {
		t.Fatal("feynmanReviewerPrompt missing non-conflicting judge mode vs standalone /review guidance")
	}
	if !strings.Contains(feynmanResearcherPrompt, "html, text/.md, pdf, and source") {
		t.Fatal("feynmanResearcherPrompt missing arxiv_fetch html/text/pdf/source guidance")
	}

	for _, kind := range []string{workflowDeepResearch, workflowLit, workflowRecipe} {
		raw, err := embeddedPromptsFS.ReadFile("assets/prompts/" + kind + ".md")
		if err != nil {
			t.Fatalf("read prompt %s: %v", kind, err)
		}
		text := string(raw)
		if !strings.Contains(text, "verdict") || !strings.Contains(text, "true") {
			t.Fatalf("strict workflow prompt %s must require verdict: true", kind)
		}
		if kind == workflowDeepResearch || kind == workflowLit {
			for _, want := range []string{"retraction/correction notices", `source="crossref"`, `source="openalex"`} {
				if !strings.Contains(text, want) {
					t.Fatalf("workflow prompt %s missing direct-search retraction reminder %q", kind, want)
				}
			}
		}
	}

	reviewRaw, err := embeddedPromptsFS.ReadFile("assets/prompts/review.md")
	if err != nil {
		t.Fatalf("read review.md: %v", err)
	}
	if strings.Contains(string(reviewRaw), `"verdict": true`) {
		t.Fatal("standalone review.md must not mandate judge mode verdict: true")
	}
}

// µPi: guards weak.Pointer + runtime.AddCleanup manager tracking so a disposed subagents.Manager
// is reclaimed from feynmanRegisteredManagers even if OnSessionShutdown never fires.
func TestFeynmanRegisteredManagersReclaimedOnGC(t *testing.T) {
	wp := func() weak.Pointer[subagents.Manager] {
		mgr := &subagents.Manager{}
		if !markFeynmanManagerRegistered(mgr) {
			t.Fatal("expected first markFeynmanManagerRegistered to return true")
		}
		if markFeynmanManagerRegistered(mgr) {
			t.Fatal("expected duplicate markFeynmanManagerRegistered to return false")
		}
		if !isFeynmanManagerRegistered(mgr) {
			t.Fatal("expected mgr to be registered while strongly reachable")
		}
		return weak.Make(mgr)
	}()

	reclaimed := false
	for range 20 {
		runtime.GC()
		feynmanRegisteredManagersMu.Lock()
		_, stillPresent := feynmanRegisteredManagers[wp]
		feynmanRegisteredManagersMu.Unlock()
		if !stillPresent && wp.Value() == nil {
			reclaimed = true
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if !reclaimed {
		t.Fatal("expected dropped *subagents.Manager entry to be reclaimed from feynmanRegisteredManagers after GC")
	}
}
