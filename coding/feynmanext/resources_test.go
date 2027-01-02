package feynmanext

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/MichaelKinsy/PiG/coding/extension"
	"github.com/MichaelKinsy/PiG/coding/extension/extensiontest"
	"github.com/MichaelKinsy/PiG/coding/subagents"
	"github.com/MichaelKinsy/PiG/internal/codingagent"
	"github.com/MichaelKinsy/PiG/tui"
)

var expectedFeynmanSkills = []string{
	"docker",
	"eli5",
	"pdf-explore",
	"preview",
	"session-search",
}

func TestResourcesDiscoverDisabledVsEnabled(t *testing.T) {
	agentDir, cwd := setupIsolatedFeynmanDirs(t)

	// Disabled: handler is not registered, and direct call returns empty paths.
	fakeDisabled := extensiontest.NewFake()
	if err := Factory()(fakeDisabled); err != nil {
		t.Fatalf("Factory(disabled): %v", err)
	}
	if len(fakeDisabled.OnResourcesDiscoverHandlers) != 0 {
		t.Fatalf("expected 0 OnResourcesDiscover handlers when disabled, got %d", len(fakeDisabled.OnResourcesDiscoverHandlers))
	}
	extDisabled := &feynmanExt{pi: fakeDisabled}
	emptyRes, err := extDisabled.onResourcesDiscover(context.Background(), extension.ResourcesDiscoverEvent{Cwd: cwd, Reason: "startup"})
	if err != nil {
		t.Fatalf("onResourcesDiscover(disabled): %v", err)
	}
	if len(emptyRes.SkillPaths) != 0 || len(emptyRes.ThemePaths) != 0 {
		t.Fatalf("expected empty resources when disabled, got %+v", emptyRes)
	}

	// Enabled: registers OnResourcesDiscover and returns all 5 skills + feynman.json theme under isolated temp dir.
	t.Setenv(EnvEnabled, "on")
	fakeEnabled := extensiontest.NewFake()
	if err := Factory()(fakeEnabled); err != nil {
		t.Fatalf("Factory(enabled): %v", err)
	}
	if len(fakeEnabled.OnResourcesDiscoverHandlers) != 1 {
		t.Fatalf("expected 1 OnResourcesDiscover handler when enabled, got %d", len(fakeEnabled.OnResourcesDiscoverHandlers))
	}
	res, err := fakeEnabled.OnResourcesDiscoverHandlers[0](context.Background(), extension.ResourcesDiscoverEvent{Cwd: cwd, Reason: "startup"})
	if err != nil {
		t.Fatalf("OnResourcesDiscover(enabled): %v", err)
	}
	if len(res.SkillPaths) != len(expectedFeynmanSkills) {
		t.Fatalf("SkillPaths count = %d (%v), want %d", len(res.SkillPaths), res.SkillPaths, len(expectedFeynmanSkills))
	}
	if len(res.ThemePaths) != 1 {
		t.Fatalf("ThemePaths count = %d (%v), want 1", len(res.ThemePaths), res.ThemePaths)
	}

	for _, p := range append(slices.Clone(res.SkillPaths), res.ThemePaths...) {
		if !strings.HasPrefix(p, agentDir) {
			t.Fatalf("materialized resource %q escaped isolated agentDir %q", p, agentDir)
		}
		if _, statErr := os.Stat(p); statErr != nil {
			t.Fatalf("materialized resource %q missing on disk: %v", p, statErr)
		}
	}
}

func TestMaterializedThemeAndSkillsValidateWithRealLoaders(t *testing.T) {
	setupIsolatedFeynmanDirs(t)
	t.Setenv(EnvEnabled, "on")

	skillPaths, themePaths, err := materializeEmbeddedResources()
	if err != nil {
		t.Fatalf("materializeEmbeddedResources: %v", err)
	}
	if len(themePaths) != 1 {
		t.Fatalf("themePaths = %v, want 1", themePaths)
	}

	// Validate feynman.json with microPi's real theme loader.
	theme, err := tui.LoadThemeFile(themePaths[0])
	if err != nil {
		t.Fatalf("tui.LoadThemeFile(%s): %v", themePaths[0], err)
	}
	if theme.Name != "feynman" {
		t.Fatalf("loaded theme name = %q, want %q", theme.Name, "feynman")
	}
	colors := theme.GetResolvedThemeColors()
	if got := colors["warning"]; got != "#dbbc7f" {
		t.Fatalf("feynman theme warning = %q, want #dbbc7f", got)
	}
	if got := colors["customMessageLabel"]; got != "#7fbbb3" {
		t.Fatalf("feynman theme customMessageLabel = %q, want #7fbbb3", got)
	}
	if colors["warning"] == colors["muted"] || colors["customMessageLabel"] == colors["muted"] {
		t.Fatalf("feynman theme accents must differ from muted (%q): warning=%q customMessageLabel=%q",
			colors["muted"], colors["warning"], colors["customMessageLabel"])
	}

	// Validate all 5 materialized SKILL.md files with microPi's real skill loader and diagnostics.
	var loadedNames []string
	for _, sp := range skillPaths {
		skill, err := codingagent.LoadSkillPath(sp)
		if err != nil {
			t.Fatalf("codingagent.LoadSkillPath(%s): %v", sp, err)
		}
		if diags := codingagent.SkillDiagnostics(skill); len(diags) != 0 {
			t.Fatalf("skill %q (%s) has diagnostics: %v", skill.Name, sp, diags)
		}
		if strings.TrimSpace(skill.Body) == "" {
			t.Fatalf("skill %q has empty body", skill.Name)
		}
		loadedNames = append(loadedNames, skill.Name)
	}
	slices.Sort(loadedNames)
	if !slices.Equal(loadedNames, expectedFeynmanSkills) {
		t.Fatalf("loaded skills = %v, want %v", loadedNames, expectedFeynmanSkills)
	}
}

func TestResourcesMaterializationIdempotencyAndStaleCleanup(t *testing.T) {
	setupIsolatedFeynmanDirs(t)

	resourcesBase := filepath.Join(StateDir(), "resources")
	staleDir := filepath.Join(resourcesBase, "0000deadbeef0000")
	if err := os.MkdirAll(filepath.Join(staleDir, "skills", "old"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(staleDir, "skills", "old", "SKILL.md"), []byte("stale"), 0o600); err != nil {
		t.Fatal(err)
	}

	skills1, themes1, err := materializeEmbeddedResources()
	if err != nil {
		t.Fatalf("first materializeEmbeddedResources: %v", err)
	}
	if _, statErr := os.Stat(staleDir); !os.IsNotExist(statErr) {
		t.Fatalf("expected stale hash directory %s to be cleaned up, stat err=%v", staleDir, statErr)
	}

	// Second call + concurrent calls under -race must be idempotent and return identical paths.
	var wg sync.WaitGroup
	errs := make(chan error, 8)
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			s2, t2, mErr := materializeEmbeddedResources()
			if mErr != nil {
				errs <- mErr
				return
			}
			if !slices.Equal(s2, skills1) || !slices.Equal(t2, themes1) {
				errs <- os.ErrInvalid
			}
		}()
	}
	wg.Wait()
	close(errs)
	for mErr := range errs {
		t.Fatalf("concurrent materializeEmbeddedResources failed: %v", mErr)
	}

	entries, err := os.ReadDir(resourcesBase)
	if err != nil {
		t.Fatalf("ReadDir(%s): %v", resourcesBase, err)
	}
	if len(entries) != 1 {
		t.Fatalf("expected exactly 1 active hash dir in %s, got %d", resourcesBase, len(entries))
	}
}

func TestSessionReloadRoundTripResourcesWorkflowsAndTools(t *testing.T) {
	agentDir, cwd := setupIsolatedFeynmanDirs(t)
	ui := newStatusTestUI()
	sess := newTestSession(t, agentDir, cwd, ui, subagents.InlineExtension(), InlineExtension())
	ctx := context.Background()

	hasSkill := func(name string) bool {
		for _, sk := range sess.ResourceLoader().GetSkills().Skills {
			if sk.Name == name {
				return true
			}
		}
		return false
	}
	hasTheme := func(name string) bool {
		for _, th := range sess.ResourceLoader().GetThemes().Themes {
			if th.Name == name {
				return true
			}
		}
		return false
	}
	commandNames := func() []string {
		var names []string
		for _, c := range sess.SlashCommands() {
			names = append(names, c.Name)
		}
		return names
	}

	// Phase 1: Disabled (default) — 0 workflows, 0 skills, 0 feynman theme, 0 Feynman tools.
	if cmds := commandNames(); slices.Contains(cmds, "deepresearch") || slices.Contains(cmds, "lit") {
		t.Fatalf("expected 0 workflow commands while disabled, got %v", cmds)
	}
	for _, sk := range expectedFeynmanSkills {
		if hasSkill(sk) {
			t.Fatalf("expected skill %q absent while disabled", sk)
		}
	}
	if hasTheme("feynman") {
		t.Fatal("expected feynman theme absent while disabled")
	}
	if slices.Contains(sess.ActiveToolNames(), scienceSearchToolName) || slices.Contains(sess.ActiveToolNames(), paperReadToolName) {
		t.Fatalf("expected 0 Feynman tools active while disabled, got %v", sess.ActiveToolNames())
	}

	// Phase 2: Enable via `/feynman enable` (persists settings + Reload()).
	if err := sess.Prompt(ctx, "/feynman enable"); err != nil {
		t.Fatalf("/feynman enable: %v", err)
	}

	cmdsEnabled := commandNames()
	for _, spec := range workflowSpecs {
		if !slices.Contains(cmdsEnabled, spec.Kind) {
			t.Fatalf("expected workflow command /%s registered after enable, got %v", spec.Kind, cmdsEnabled)
		}
	}
	skillsRes := sess.ResourceLoader().GetSkills()
	if len(skillsRes.Diagnostics) != 0 {
		t.Fatalf("expected 0 skill diagnostics after enable, got %+v", skillsRes.Diagnostics)
	}
	for _, sk := range expectedFeynmanSkills {
		if !hasSkill(sk) {
			t.Fatalf("expected skill %q loaded after enable", sk)
		}
	}
	themesRes := sess.ResourceLoader().GetThemes()
	if len(themesRes.Diagnostics) != 0 {
		t.Fatalf("expected 0 theme diagnostics after enable, got %+v", themesRes.Diagnostics)
	}
	if !hasTheme("feynman") {
		t.Fatal("expected feynman theme loaded after enable")
	}

	activeTools := sess.ActiveToolNames()
	for _, toolName := range []string{
		scienceSearchToolName,
		paperReadToolName,
		hfDatasetInfoToolName,
		hfRepoFilesToolName,
		hfRepoReadFileToolName,
		paperAnnotateToolName,
		paperListAnnotationsToolName,
	} {
		if !slices.Contains(activeTools, toolName) {
			t.Fatalf("expected tool %q active after enable, active=%v", toolName, activeTools)
		}
	}

	mgr := subagents.ForSession(sess)
	if mgr == nil {
		t.Fatal("expected subagents manager on enabled session")
	}
	for _, role := range []string{RoleFeynmanResearcher, RoleFeynmanWriter, RoleFeynmanVerifier, RoleFeynmanReviewer} {
		if _, ok := mgr.ResolveRole(role); !ok {
			t.Fatalf("expected subagent role %q registered after enable", role)
		}
	}

	// Phase 3: Disable via `/feynman disable` (persists settings + Reload()).
	if err := sess.Prompt(ctx, "/feynman disable"); err != nil {
		t.Fatalf("/feynman disable: %v", err)
	}

	cmdsDisabled := commandNames()
	for _, spec := range workflowSpecs {
		if slices.Contains(cmdsDisabled, spec.Kind) {
			t.Fatalf("expected workflow command /%s removed after disable, got %v", spec.Kind, cmdsDisabled)
		}
	}
	for _, sk := range expectedFeynmanSkills {
		if hasSkill(sk) {
			t.Fatalf("expected skill %q unloaded after disable", sk)
		}
	}
	if hasTheme("feynman") {
		t.Fatal("expected feynman theme unloaded after disable")
	}
	for _, toolName := range []string{scienceSearchToolName, paperReadToolName} {
		if slices.Contains(sess.ActiveToolNames(), toolName) {
			t.Fatalf("expected tool %q removed after disable", toolName)
		}
	}
	mgrDisabled := subagents.ForSession(sess)
	for _, role := range []string{RoleFeynmanResearcher, RoleFeynmanWriter, RoleFeynmanVerifier, RoleFeynmanReviewer} {
		if _, ok := mgrDisabled.ResolveRole(role); ok {
			t.Fatalf("expected subagent role %q removed after disable", role)
		}
	}
}
