package feynmanext

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/MichaelKinsy/PiG/coding"
	"github.com/MichaelKinsy/PiG/coding/extension"
	"github.com/MichaelKinsy/PiG/coding/extension/extensiontest"
	"github.com/MichaelKinsy/PiG/coding/workflows"
)

type testUI struct {
	extension.UIContext
	mu         sync.Mutex
	notices    []string
	kinds      []string
	editorText string
	selectFn   func(title string, options []string) (string, error)
}

func newTestUI() *testUI {
	return &testUI{UIContext: extension.NoopUIContext}
}

func (u *testUI) Notify(msg, kind string) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.notices = append(u.notices, msg)
	u.kinds = append(u.kinds, kind)
}

func (u *testUI) SetEditorText(text string) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.editorText = text
}

func (u *testUI) Select(_ context.Context, title string, options []string, _ extension.ExtensionUIDialogOptions) (string, error) {
	if u.selectFn != nil {
		return u.selectFn(title, options)
	}
	if len(options) > 0 {
		return options[0], nil
	}
	return "", nil
}

func (u *testUI) lastNotice() string {
	u.mu.Lock()
	defer u.mu.Unlock()
	if len(u.notices) == 0 {
		return ""
	}
	return u.notices[len(u.notices)-1]
}

func setupIsolatedFeynmanDirs(t *testing.T) (agentDir string, cwd string) {
	t.Helper()
	agentDir = t.TempDir()
	cwd = t.TempDir()
	SetAgentDir(func() (string, error) { return agentDir, nil })
	t.Cleanup(func() { SetAgentDir(nil) })
	SetStateDir(nil)
	t.Cleanup(func() { SetStateDir(nil) })
	t.Setenv(EnvEnabled, "")
	t.Setenv(EnvOutputDir, "")
	t.Setenv("MICROPI_FASTXIV", "")
	t.Setenv("MICROPI_SEARXNG_URL", "")
	t.Setenv("MICROPI_CODING_AGENT_DIR", agentDir)
	return agentDir, cwd
}

func newTestSession(t *testing.T, agentDir, cwd string, ui extension.UIContext, exts ...extension.InlineExtension) *coding.Session {
	t.Helper()
	if err := os.WriteFile(filepath.Join(agentDir, "auth.json"), []byte(`{"openai":{"type":"api_key","key":"k"}}`), 0o600); err != nil {
		t.Fatalf("write auth.json: %v", err)
	}
	paths := make([]string, 0, len(exts))
	for _, ext := range exts {
		if named, ok := ext.(extension.NamedInlineExtension); ok {
			paths = append(paths, "builtin:"+named.Name)
		}
	}
	svcs, err := coding.CreateAgentSessionServices(coding.CreateAgentSessionServicesOptions{
		CWD:      cwd,
		AgentDir: agentDir,
		ResourceLoaderOptions: &coding.DefaultResourceLoaderOptions{
			NoExtensions:             true,
			NoSkills:                 true,
			NoPromptTemplates:        true,
			NoThemes:                 true,
			ExtensionFactories:       exts,
			AdditionalExtensionPaths: paths,
		},
	})
	if err != nil {
		t.Fatalf("CreateAgentSessionServices: %v", err)
	}
	t.Cleanup(svcs.Close)

	sm, err := coding.SessionManagerFor(svcs, coding.SessionStartOptions{})
	if err != nil {
		t.Fatalf("SessionManagerFor: %v", err)
	}
	res, err := coding.CreateAgentSessionFromServices(coding.CreateAgentSessionFromServicesOptions{
		Services:       svcs,
		SessionManager: sm,
	})
	if err != nil {
		t.Fatalf("CreateAgentSessionFromServices: %v", err)
	}
	sess := res.Session
	t.Cleanup(func() { _ = sess.Close() })

	if err := sess.BindExtensions(context.Background(), coding.ExtensionBindings{
		UIContext: ui,
		Mode:      extension.ModeRPC,
		CommandContextActions: extension.CommandActions{
			ReloadContext: func(c context.Context) error { return sess.Reload(c) },
		},
	}); err != nil {
		t.Fatalf("BindExtensions: %v", err)
	}
	return sess
}

func TestSettingsLoadSaveAtomicAndEnvOverrides(t *testing.T) {
	agentDir, cwd := setupIsolatedFeynmanDirs(t)

	// Defaults when file is absent.
	def := LoadSettings()
	if def.Enabled || def.OutputDir != DefaultOutputDir || def.MaxSettleNudges != DefaultMaxSettleNudges {
		t.Fatalf("unexpected default settings: %+v", def)
	}
	if IsEnabled() {
		t.Fatal("expected IsEnabled() == false by default")
	}

	// Atomic 0600 persistence.
	want := Settings{
		Enabled:         true,
		OutputDir:       "research",
		MaxSettleNudges: 4,
	}
	if err := SaveSettings(want); err != nil {
		t.Fatalf("SaveSettings: %v", err)
	}
	path := SettingsPath()
	if filepath.Dir(path) != agentDir || filepath.Base(path) != "feynman.json" {
		t.Fatalf("unexpected SettingsPath: %s", path)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat feynman.json: %v", err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Fatalf("feynman.json permissions = %04o, want 0600", perm)
	}
	got := LoadSettings()
	if got != want {
		t.Fatalf("LoadSettings() = %+v, want %+v", got, want)
	}

	// Env overrides win over disk settings.
	t.Setenv(EnvEnabled, "off")
	t.Setenv(EnvOutputDir, "custom-out")
	over := LoadSettings()
	if over.Enabled {
		t.Fatal("expected MICROPI_FEYNMAN=off to override disk enabled=true")
	}
	if over.OutputDir != "custom-out" {
		t.Fatalf("expected MICROPI_FEYNMAN_DIR override, got %q", over.OutputDir)
	}
	for _, truthy := range []string{"on", "1", "true"} {
		t.Setenv(EnvEnabled, truthy)
		if !IsEnabled() {
			t.Fatalf("expected MICROPI_FEYNMAN=%s to enable", truthy)
		}
	}
	for _, falsy := range []string{"off", "0", "false"} {
		t.Setenv(EnvEnabled, falsy)
		if IsEnabled() {
			t.Fatalf("expected MICROPI_FEYNMAN=%s to disable", falsy)
		}
	}

	// StateDir isolation via SetAgentDir and explicit SetStateDir.
	if st := StateDir(); !strings.HasPrefix(st, agentDir) {
		t.Fatalf("expected StateDir %q to stay isolated under temp agentDir %q", st, agentDir)
	}
	customState := t.TempDir()
	SetStateDir(func() string { return customState })
	if st := StateDir(); st != customState {
		t.Fatalf("StateDir() = %q, want %q", st, customState)
	}

	// ResolveOutputDir behavior.
	if got := ResolveOutputDir(cwd, Settings{OutputDir: "."}); got != cwd {
		t.Fatalf("ResolveOutputDir(.) = %q, want %q", got, cwd)
	}
	if got := ResolveOutputDir(cwd, Settings{OutputDir: "sub/dir"}); got != filepath.Join(cwd, "sub", "dir") {
		t.Fatalf("ResolveOutputDir(sub/dir) = %q", got)
	}
	absDir := t.TempDir()
	if got := ResolveOutputDir(cwd, Settings{OutputDir: absDir}); got != absDir {
		t.Fatalf("ResolveOutputDir(abs) = %q, want %q", got, absDir)
	}
}

func TestDisabledZeroRegistration(t *testing.T) {
	_, cwd := setupIsolatedFeynmanDirs(t)

	fake := extensiontest.NewFake()
	if err := Factory()(fake); err != nil {
		t.Fatalf("Factory(): %v", err)
	}

	if len(fake.RegisterCommandCalls) != 1 || fake.RegisterCommandCalls[0].Name != "feynman" {
		t.Fatalf("expected only /feynman command when disabled, got %+v", fake.RegisterCommandCalls)
	}
	if fake.RegisterCommandCalls[0].Options.Group != "Research" {
		t.Fatalf("expected /feynman group Research, got %q", fake.RegisterCommandCalls[0].Options.Group)
	}
	if len(fake.RegisterToolCalls) != 0 {
		t.Fatalf("expected 0 tools registered when disabled, got %d", len(fake.RegisterToolCalls))
	}
	if len(fake.OnBeforeAgentStartHandlers) != 0 {
		t.Fatalf("expected 0 OnBeforeAgentStart handlers when disabled, got %d", len(fake.OnBeforeAgentStartHandlers))
	}
	if len(fake.OnInputHandlers) != 0 {
		t.Fatalf("expected 0 OnInput handlers when disabled, got %d", len(fake.OnInputHandlers))
	}
	if len(fake.OnSessionStartHandlers) != 0 || len(fake.OnSessionShutdownHandlers) != 0 {
		t.Fatalf("expected 0 session lifecycle handlers when disabled")
	}
	if len(fake.OnResourcesDiscoverHandlers) != 0 {
		t.Fatalf("expected 0 OnResourcesDiscover handlers when disabled")
	}

	// Ensure no workspace directories were created.
	entries, err := os.ReadDir(cwd)
	if err != nil {
		t.Fatalf("ReadDir(cwd): %v", err)
	}
	if len(entries) != 0 {
		t.Fatalf("expected zero workspace entries created while disabled, got %v", entries)
	}
}

func TestEnableDisableReloadTransitions(t *testing.T) {
	agentDir, cwd := setupIsolatedFeynmanDirs(t)
	ui := newTestUI()
	sess := newTestSession(t, agentDir, cwd, ui, InlineExtension())
	ctx := context.Background()

	if IsEnabled() {
		t.Fatal("expected Feynman disabled initially")
	}

	// Enable via `/feynman enable`: persists settings and triggers cmdCtx.Reload().
	if err := sess.Prompt(ctx, "/feynman enable"); err != nil {
		t.Fatalf("/feynman enable: %v", err)
	}
	if !IsEnabled() {
		t.Fatal("expected IsEnabled() == true after /feynman enable")
	}
	enableNotice := ui.lastNotice()
	if !strings.Contains(enableNotice, "Feynman: enabled") || !strings.Contains(enableNotice, "Session reloaded.") {
		t.Fatalf("unexpected enable notice:\n%s", enableNotice)
	}

	// Verify Factory registers lifecycle hooks when enabled.
	fake := extensiontest.NewFake()
	if err := Factory()(fake); err != nil {
		t.Fatalf("Factory(enabled): %v", err)
	}
	if len(fake.OnBeforeAgentStartHandlers) != 1 || len(fake.OnInputHandlers) != 1 || len(fake.OnSessionStartHandlers) != 1 || len(fake.OnSessionShutdownHandlers) != 1 {
		t.Fatalf("expected enabled hooks registered, got beforeStart=%d input=%d start=%d shutdown=%d",
			len(fake.OnBeforeAgentStartHandlers), len(fake.OnInputHandlers), len(fake.OnSessionStartHandlers), len(fake.OnSessionShutdownHandlers))
	}

	// Disable via `/feynman disable`: persists disabled and triggers reload.
	if err := sess.Prompt(ctx, "/feynman disable"); err != nil {
		t.Fatalf("/feynman disable: %v", err)
	}
	if IsEnabled() {
		t.Fatal("expected IsEnabled() == false after /feynman disable")
	}
	disableNotice := ui.lastNotice()
	if !strings.Contains(disableNotice, "Feynman disabled.") || !strings.Contains(disableNotice, "Session reloaded.") {
		t.Fatalf("unexpected disable notice:\n%s", disableNotice)
	}
}

func TestInitScaffoldNoClobberAndNeverTouchesChangelogOrAgents(t *testing.T) {
	agentDir, cwd := setupIsolatedFeynmanDirs(t)

	// Pre-populate root AGENTS.md and CHANGELOG.md to confirm init never modifies them.
	agentsPath := filepath.Join(cwd, "AGENTS.md")
	changelogPath := filepath.Join(cwd, "CHANGELOG.md")
	const origAgents = "# Repo Agents\n"
	const origChangelog = "# Changelog\n"
	if err := os.WriteFile(agentsPath, []byte(origAgents), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(changelogPath, []byte(origChangelog), 0o644); err != nil {
		t.Fatal(err)
	}

	ui := newTestUI()
	sess := newTestSession(t, agentDir, cwd, ui, InlineExtension())
	ctx := context.Background()

	if err := sess.Prompt(ctx, "/feynman init"); err != nil {
		t.Fatalf("/feynman init: %v", err)
	}
	for _, rel := range []string{"outputs", "papers", "notes", "notes/session-logs"} {
		info, err := os.Stat(filepath.Join(cwd, rel))
		if err != nil || !info.IsDir() {
			t.Fatalf("expected directory %s to exist, err=%v", rel, err)
		}
	}
	logPath := filepath.Join(cwd, "notes", "research-log.md")
	readmePath := filepath.Join(cwd, "notes", "session-logs", "README.md")
	for _, p := range []string{logPath, readmePath} {
		if _, err := os.Stat(p); err != nil {
			t.Fatalf("expected file %s to exist: %v", p, err)
		}
	}

	// Verify AGENTS.md and CHANGELOG.md untouched.
	if b, _ := os.ReadFile(agentsPath); string(b) != origAgents {
		t.Fatalf("AGENTS.md was modified: %q", string(b))
	}
	if b, _ := os.ReadFile(changelogPath); string(b) != origChangelog {
		t.Fatalf("CHANGELOG.md was modified: %q", string(b))
	}

	// Modify research-log.md and re-run init -> must NOT clobber.
	const customLog = "# My Custom Research Log\n"
	if err := os.WriteFile(logPath, []byte(customLog), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := sess.Prompt(ctx, "/feynman init"); err != nil {
		t.Fatalf("second /feynman init: %v", err)
	}
	if b, _ := os.ReadFile(logPath); string(b) != customLog {
		t.Fatalf("research-log.md was clobbered: got %q", string(b))
	}
	if !strings.Contains(ui.lastNotice(), "kept existing:") {
		t.Fatalf("expected kept existing report, got:\n%s", ui.lastNotice())
	}
}

func TestStatusCardNeverLeaksAPIKeyValues(t *testing.T) {
	agentDir, _ := setupIsolatedFeynmanDirs(t)

	// Set secret sentinel values that MUST NEVER appear in status output.
	secrets := map[string]string{
		"S2_API_KEY":       "sk-secret-s2-value-9911",
		"OPENALEX_API_KEY": "oa-secret-openalex-8822",
		"NCBI_API_KEY":     "ncbi-secret-key-7733",
		"HF_TOKEN":         "hf_secret_token_6644",
		"CROSSREF_MAILTO":  "researcher-secret@example.edu",
	}
	for k, v := range secrets {
		t.Setenv(k, v)
	}
	t.Setenv("SEMANTIC_SCHOLAR_API_KEY", "")
	t.Setenv("HUGGINGFACE_HUB_TOKEN", "")
	t.Setenv("NCBI_EMAIL", "")
	t.Setenv("MICROPI_WEB_SEARCH", "")
	t.Setenv("BRAVE_API_KEY", "")
	t.Setenv("TAVILY_API_KEY", "")
	t.Setenv("PERPLEXITY_API_KEY", "")

	origLookPath := lookPathFn
	lookPathFn = func(name string) (string, error) {
		switch name {
		case "pdftotext", "pandoc":
			return "/usr/bin/" + name, nil
		default:
			return "", errors.New("not found")
		}
	}
	t.Cleanup(func() { lookPathFn = origLookPath })

	fake := extensiontest.NewFake()
	fake.McpServers = []extension.RegisteredMcpServer{
		{Name: "alphaxiv"},
		{Name: "fastcrw"},
	}
	fake.ActiveTools = []string{"web_fetch"}
	ext := &feynmanExt{pi: fake}

	card := ext.formatStatusCard(nil, "")
	for name, secret := range secrets {
		if strings.Contains(card, secret) {
			t.Fatalf("status card leaked secret value of %s:\n%s", name, card)
		}
	}
	for _, want := range []string{
		"Feynman: disabled (outputDir: .)",
		"fastxiv: not installed (hint: enable FastXiV in /settings -> Extensions tab, then /reload and /fastxiv enable)",
		"websearch: available (DuckDuckGo (zero-config)) | web_fetch: active",
		"MCP servers: alphaxiv, fastcrw",
		"S2=present",
		"OPENALEX=present",
		"NCBI=present",
		"HF=present",
		"POLITE_EMAIL=present",
		"pdftotext=present",
		"pdfinfo=absent",
		"pdftoppm=absent",
		"pandoc=present",
		"docker=absent",
	} {
		if !strings.Contains(card, want) {
			t.Fatalf("status card missing %q:\n%s", want, card)
		}
	}

	// Verify 3-state FastXiV status: disabled when arxiv_* tool registered, disabled when fastxiv.json exists,
	// enabled without harvest, and enabled with last_harvest.
	fake.AllTools = []extension.ToolInfo{{Name: "arxiv_search"}}
	if c := ext.formatStatusCard(nil, ""); !strings.Contains(c, "fastxiv: disabled (hint: run /fastxiv enable and /fastxiv harvest)") {
		t.Fatalf("expected disabled fastxiv status when arxiv_* registered, got:\n%s", c)
	}
	fake.AllTools = nil
	fxDataDir := t.TempDir()
	fxConfigPath := filepath.Join(agentDir, "fastxiv.json")
	if err := os.WriteFile(fxConfigPath, []byte(`{"enabled":false,"dataDir":"`+filepath.ToSlash(fxDataDir)+`"}`), 0o600); err != nil {
		t.Fatalf("write fastxiv.json: %v", err)
	}
	if c := ext.formatStatusCard(nil, ""); !strings.Contains(c, "fastxiv: disabled (hint: run /fastxiv enable and /fastxiv harvest)") {
		t.Fatalf("expected disabled fastxiv status when fastxiv.json exists, got:\n%s", c)
	}
	if err := os.WriteFile(fxConfigPath, []byte(`{"enabled":true,"dataDir":"`+filepath.ToSlash(fxDataDir)+`"}`), 0o600); err != nil {
		t.Fatalf("write fastxiv.json (enabled): %v", err)
	}
	if c := ext.formatStatusCard(nil, ""); !strings.Contains(c, "fastxiv: enabled, not yet harvested (hint: run /fastxiv harvest)") {
		t.Fatalf("expected enabled unharvested fastxiv status, got:\n%s", c)
	}
	if err := os.WriteFile(filepath.Join(fxDataDir, "state.json"), []byte(`{"last_harvest":"2026-12-30"}`), 0o600); err != nil {
		t.Fatalf("write fastxiv state.json: %v", err)
	}
	if c := ext.formatStatusCard(nil, ""); !strings.Contains(c, "fastxiv: enabled, last harvest 2026-12-30") {
		t.Fatalf("expected enabled harvested fastxiv status, got:\n%s", c)
	}
	if err := os.Remove(fxConfigPath); err != nil {
		t.Fatalf("remove fastxiv.json: %v", err)
	}

	// Verify active web_search reporting, MICROPI_WEB_SEARCH=0, and settings.json disabled states.
	fake.ActiveTools = []string{"web_search", "web_fetch"}
	if activeCard := ext.formatStatusCard(nil, ""); !strings.Contains(activeCard, "websearch: active (DuckDuckGo (zero-config)) | web_fetch: active") {
		t.Fatalf("expected active zero-config websearch status, got:\n%s", activeCard)
	}
	t.Setenv("MICROPI_WEB_SEARCH", "0")
	fake.ActiveTools = nil
	if disabledCard := ext.formatStatusCard(nil, ""); !strings.Contains(disabledCard, "websearch: disabled (MICROPI_WEB_SEARCH=0) | web_fetch: disabled (MICROPI_WEB_SEARCH=0)") {
		t.Fatalf("expected MICROPI_WEB_SEARCH=0 disabled status, got:\n%s", disabledCard)
	}
	t.Setenv("MICROPI_WEB_SEARCH", "")

	settingsPath := filepath.Join(agentDir, "settings.json")
	if err := os.WriteFile(settingsPath, []byte(`{"webSearch":{"enabled":false}}`), 0o600); err != nil {
		t.Fatalf("write settings.json: %v", err)
	}
	if settingsCard := ext.formatStatusCard(nil, ""); !strings.Contains(settingsCard, "websearch: disabled (settings.json: webSearch.enabled=false) | web_fetch: disabled (settings.json: webSearch.enabled=false)") {
		t.Fatalf("expected settings.json disabled status, got:\n%s", settingsCard)
	}
	if err := os.Remove(settingsPath); err != nil {
		t.Fatalf("remove settings.json: %v", err)
	}

	// Verify absent reporting when keys are unset.
	for k := range secrets {
		t.Setenv(k, "")
	}
	cardAbsent := ext.formatStatusCard(nil, "")
	for _, want := range []string{"S2=absent", "OPENALEX=absent", "NCBI=absent", "HF=absent", "POLITE_EMAIL=absent"} {
		if !strings.Contains(cardAbsent, want) {
			t.Fatalf("status card missing %q:\n%s", want, cardAbsent)
		}
	}
}

func TestAlphaXivMCPCommand(t *testing.T) {
	setupIsolatedFeynmanDirs(t)

	fake := extensiontest.NewFake()
	ext := &feynmanExt{pi: fake}

	msg := ext.formatAlphaXivMCPStatus(nil)
	if !strings.Contains(msg, "alphaXiv MCP status: not detected") {
		t.Fatalf("expected not detected, got:\n%s", msg)
	}
	if !strings.Contains(msg, "upi mcp add alphaxiv --url https://api.alphaxiv.org/mcp/v1") || !strings.Contains(msg, "upi mcp login alphaxiv") {
		t.Fatalf("missing setup commands in:\n%s", msg)
	}

	fake.McpServers = []extension.RegisteredMcpServer{{Name: "alphaxiv"}}
	msgDetected := ext.formatAlphaXivMCPStatus(nil)
	if !strings.Contains(msgDetected, "alphaXiv MCP status: detected") {
		t.Fatalf("expected detected, got:\n%s", msgDetected)
	}
}

func TestOutputsCollectionSortingAndSelection(t *testing.T) {
	agentDir, cwd := setupIsolatedFeynmanDirs(t)

	// Create artifacts across papers/, outputs/, notes/, plus a hidden dir and non-matching ext.
	olderPath := filepath.Join(cwd, "outputs", "older.md")
	newerPath := filepath.Join(cwd, "papers", "newer.md")
	hiddenPath := filepath.Join(cwd, "outputs", ".drafts", "hidden.md")
	binPath := filepath.Join(cwd, "outputs", "weights.bin")

	for _, dir := range []string{filepath.Dir(olderPath), filepath.Dir(newerPath), filepath.Dir(hiddenPath)} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(olderPath, []byte("# Older Brief\nbody\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(newerPath, []byte("# Newer Paper\nbody\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(hiddenPath, []byte("# Hidden Draft\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(binPath, []byte{0, 1, 2}, 0o644); err != nil {
		t.Fatal(err)
	}

	tOld := time.Date(2026, 1, 1, 10, 0, 0, 0, time.UTC)
	tNew := time.Date(2026, 1, 2, 10, 0, 0, 0, time.UTC)
	_ = os.Chtimes(olderPath, tOld, tOld)
	_ = os.Chtimes(newerPath, tNew, tNew)

	items := collectOutputArtifacts(cwd)
	if len(items) != 2 {
		t.Fatalf("expected 2 artifacts (excluding hidden dir and .bin), got %+v", items)
	}
	if items[0].RelPath != "papers/newer.md" || items[0].Title != "Newer Paper" {
		t.Fatalf("expected newest artifact first, got %+v", items[0])
	}
	if items[1].RelPath != "outputs/older.md" || items[1].Title != "Older Brief" {
		t.Fatalf("expected older artifact second, got %+v", items[1])
	}

	// Interactive Select sets editor text to "read <relpath>".
	ui := newTestUI()
	ui.selectFn = func(title string, options []string) (string, error) {
		if title != "Artifacts (2)" {
			t.Errorf("Select title = %q, want Artifacts (2)", title)
		}
		return options[0], nil
	}
	sess := newTestSession(t, agentDir, cwd, ui, InlineExtension())
	if err := sess.Prompt(context.Background(), "/feynman outputs"); err != nil {
		t.Fatalf("/feynman outputs: %v", err)
	}
	if ui.editorText != "read papers/newer.md" {
		t.Fatalf("editorText = %q, want %q", ui.editorText, "read papers/newer.md")
	}

	// Non-interactive Select error falls back to text notification.
	ui.selectFn = func(_ string, _ []string) (string, error) {
		return "", errors.New("non-interactive")
	}
	if err := sess.Prompt(context.Background(), "/feynman outputs"); err != nil {
		t.Fatalf("/feynman outputs fallback: %v", err)
	}
	if !strings.Contains(ui.lastNotice(), "papers/newer.md -- Newer Paper") {
		t.Fatalf("expected fallback text list, got:\n%s", ui.lastNotice())
	}
}

func TestModeGuardSnapshotsAndInputInterception(t *testing.T) {
	cases := []struct {
		name        string
		snap        coding.WorkflowSnapshot
		wantMode    string
		wantBlocked bool
	}{
		{
			name:        "idle",
			snap:        coding.WorkflowSnapshot{},
			wantMode:    "",
			wantBlocked: false,
		},
		{
			name: "plan read-only active",
			snap: coding.WorkflowSnapshot{
				ActiveMode: "plan",
				Plan:       &coding.PlanSnapshot{Active: true, Executing: false},
			},
			wantMode:    "plan",
			wantBlocked: true,
		},
		{
			name: "plan executing allowed",
			snap: coding.WorkflowSnapshot{
				ActiveMode: "plan",
				Plan:       &coding.PlanSnapshot{Active: true, Executing: true},
			},
			wantMode:    "",
			wantBlocked: false,
		},
		{
			name: "formal-design read-only active",
			snap: coding.WorkflowSnapshot{
				ActiveMode: "formal-design",
				Plan:       &coding.PlanSnapshot{Active: true, Executing: false},
			},
			wantMode:    "formal-design",
			wantBlocked: true,
		},
		{
			name: "formal-design executing allowed",
			snap: coding.WorkflowSnapshot{
				ActiveMode: "formal-design",
				Plan:       &coding.PlanSnapshot{Active: true, Executing: true},
			},
			wantMode:    "",
			wantBlocked: false,
		},
		{
			name:        "verify blocked",
			snap:        coding.WorkflowSnapshot{ActiveMode: "verify"},
			wantMode:    "verify",
			wantBlocked: true,
		},
		{
			name:        "autoresearch blocked",
			snap:        coding.WorkflowSnapshot{ActiveMode: "autoresearch"},
			wantMode:    "autoresearch",
			wantBlocked: true,
		},
		{
			name:        "teamwork blocked",
			snap:        coding.WorkflowSnapshot{ActiveMode: "teamwork"},
			wantMode:    "teamwork",
			wantBlocked: true,
		},
		{
			name:        "swarm blocked",
			snap:        coding.WorkflowSnapshot{ActiveMode: "swarm"},
			wantMode:    "swarm",
			wantBlocked: true,
		},
		{
			name:        "hydra blocked",
			snap:        coding.WorkflowSnapshot{ActiveMode: "hydra"},
			wantMode:    "hydra",
			wantBlocked: true,
		},
		{
			name:        "grill not blocked",
			snap:        coding.WorkflowSnapshot{ActiveMode: "grill"},
			wantMode:    "",
			wantBlocked: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			mode, blocked := blockingWorkflowModeFromSnapshot(tc.snap)
			if mode != tc.wantMode || blocked != tc.wantBlocked {
				t.Fatalf("blockingWorkflowModeFromSnapshot = (%q, %v), want (%q, %v)", mode, blocked, tc.wantMode, tc.wantBlocked)
			}
		})
	}

	if msg := blockingModeMessage("plan", "/lit"); !strings.Contains(msg, "/plan off") {
		t.Fatalf("expected /plan off hint in %q", msg)
	}
	if msg := blockingModeMessage("formal-design", "/lit"); !strings.Contains(msg, "/formal-design read-only mode") || !strings.Contains(msg, "/formal-design off") {
		t.Fatalf("expected /formal-design read-only hint in %q", msg)
	}
	if msg := blockingModeMessage("verify", "/deepresearch"); !strings.Contains(msg, "while /verify mode is active") {
		t.Fatalf("expected /verify exclusive hint in %q", msg)
	}
	if msg := blockingModeMessage("hydra", "/deepresearch"); !strings.Contains(msg, "/hydra") {
		t.Fatalf("expected /hydra hint in %q", msg)
	}
	if capMsg := buildBeforeAgentStartMessage(time.Date(2026, 12, 30, 0, 0, 0, 0, time.UTC), capabilitySnapshot{}, "formal-design"); !strings.Contains(capMsg, "Mode guard: `/formal-design` read-only mode is active") {
		t.Fatalf("expected /formal-design read-only mode guard hint in capabilities:\n%s", capMsg)
	}
	if capMsg := buildBeforeAgentStartMessage(time.Date(2026, 12, 30, 0, 0, 0, 0, time.UTC), capabilitySnapshot{}, "verify"); !strings.Contains(capMsg, "Mode guard: `/verify` mode is active") {
		t.Fatalf("expected /verify exclusive mode guard hint in capabilities:\n%s", capMsg)
	}

	// Integration test with live /plan mode in a real coding.Session.
	agentDir, cwd := setupIsolatedFeynmanDirs(t)
	t.Setenv(EnvEnabled, "on")
	ui := newTestUI()
	sess := newTestSession(t, agentDir, cwd, ui, workflows.InlineExtension(), InlineExtension())

	// Enter /plan read-only mode via `/plan on`.
	if err := sess.Prompt(context.Background(), "/plan on"); err != nil {
		t.Fatalf("/plan on: %v", err)
	}
	if mode, blocked := blockingWorkflowMode(sess); !blocked || mode != "plan" {
		t.Fatalf("expected live session in blocking plan mode, got (%q, %v) snap=%+v", mode, blocked, sess.WorkflowSnapshot())
	}

	ctx := extension.WithContext(context.Background(), extension.NewContext(cwd, ui, func() error { return nil }, extension.ContextActions{
		HostSession: func() any { return sess },
	}))

	// Blocked skills during /plan read-only mode.
	for _, blockedInput := range []string{"/skill:docker", "/SKILL:DOCKER run --rm alpine", "  /skill:preview outputs/foo.md"} {
		res, err := handleInputGuard(ctx, extension.InputEvent{Text: blockedInput})
		if err != nil {
			t.Fatalf("handleInputGuard(%q) err: %v", blockedInput, err)
		}
		if _, ok := res.(extension.InputEventResultHandled); !ok {
			t.Fatalf("expected InputEventResultHandled for %q during /plan, got %T", blockedInput, res)
		}
	}

	// Allowed read-only skills and normal prompts during /plan read-only mode.
	for _, allowedInput := range []string{"/skill:eli5 2405.12345", "/skill:session-search lora", "explain LoRA"} {
		res, err := handleInputGuard(ctx, extension.InputEvent{Text: allowedInput})
		if err != nil {
			t.Fatalf("handleInputGuard(%q) err: %v", allowedInput, err)
		}
		if _, ok := res.(extension.InputEventResultContinue); !ok {
			t.Fatalf("expected InputEventResultContinue for %q during /plan, got %T", allowedInput, res)
		}
	}
}

func TestCapabilitiesAndBeforeAgentStartInjection(t *testing.T) {
	agentDir, _ := setupIsolatedFeynmanDirs(t)
	fixedNow := time.Date(2026, 12, 21, 13, 45, 0, 0, time.UTC)

	// Case 1: Minimal capabilities (no fastxiv, no websearch, no MCPs).
	fakeMin := extensiontest.NewFake()
	fakeMin.ActiveTools = []string{"read", "invoke_subagent", "wait", "tool_search"}
	extMin := &feynmanExt{
		pi:    fakeMin,
		nowFn: func() time.Time { return fixedNow },
	}
	resMin, err := extMin.handleBeforeAgentStart(context.Background(), extension.BeforeAgentStartEvent{})
	if err != nil {
		t.Fatalf("handleBeforeAgentStart(min): %v", err)
	}
	if resMin.SystemPrompt != nil {
		t.Fatal("OnBeforeAgentStart must NEVER replace SystemPrompt")
	}
	if resMin.Message == nil || resMin.Message.Display || resMin.Message.CustomType != feynmanContextCustomType {
		t.Fatalf("unexpected CustomMessageRef: %+v", resMin.Message)
	}
	bodyMin, _ := resMin.Message.Content.(string)
	for _, want := range []string{
		"The current date is 2026-12-21.",
		"Verification: BLOCKED",
		"NEVER attempt to bypass CAPTCHA or anti-bot protections",
		"<feynman_capabilities>",
		"</feynman_capabilities>",
		"arXiv: none active",
		"mcp_servers: none detected",
		"/deepresearch",
		"/lit",
		"/summarize",
		"/log",
	} {
		if !strings.Contains(bodyMin, want) {
			t.Fatalf("minimal before_agent_start missing %q:\n%s", want, bodyMin)
		}
	}
	if strings.Contains(bodyMin, "Mode guard:") {
		t.Fatalf("did not expect Mode guard when idle:\n%s", bodyMin)
	}
	if strings.Contains(bodyMin, "chat_recall:") {
		t.Fatalf("did not expect chat_recall when inactive:\n%s", bodyMin)
	}

	// Case 2: Rich capabilities (fastxiv incl. arxiv_fetch, websearch, web_fetch, chat_recall, fastcrw MCP, alphaxiv MCP, zotero MCP) + /plan mode guard.
	fakeRich := extensiontest.NewFake()
	fakeRich.ActiveTools = []string{
		"arxiv_search", "arxiv_paper", "arxiv_fetch",
		"science_search", "hf_dataset_info",
		"web_search", "web_fetch",
		"paper_read", "pdf_info", "read",
		"memory_recall",
		"chat_search", "chat_read",
		"invoke_subagent", "wait",
		"tool_search", "codemode",
	}
	fakeRich.AllTools = []extension.ToolInfo{
		{
			Name: "mcp__fastcrw__fetch",
			Namespace: &extension.ToolNamespace{
				Name:    "mcp__fastcrw",
				Aliases: []string{"fastcrw"},
			},
		},
	}
	fakeRich.McpServers = []extension.RegisteredMcpServer{
		{Name: "alphaxiv"},
		{Name: "zotero"},
	}

	capSnap := buildCapabilitySnapshot(fakeRich, nil)
	if !capSnap.HasFastCRWMCP || !capSnap.HasAlphaXivMCP || !capSnap.HasZoteroMCP {
		t.Fatalf("expected MCP flags set, got %+v", capSnap)
	}
	if !slices.Equal(capSnap.MCPServers, []string{"alphaxiv", "fastcrw", "zotero"}) {
		t.Fatalf("MCPServers = %v, want [alphaxiv fastcrw zotero]", capSnap.MCPServers)
	}
	if !slices.Contains(capSnap.ArxivTools, "arxiv_fetch") {
		t.Fatalf("expected active arxiv_fetch in ArxivTools, got %v", capSnap.ArxivTools)
	}
	bodyRich := buildBeforeAgentStartMessage(fixedNow, capSnap, "plan")
	for _, want := range []string{
		"fastxiv (arxiv_search, arxiv_paper, arxiv_fetch) [arxiv_fetch supports html/text/pdf/source]; alphaxiv MCP; science_search (source=arxiv)",
		"web_search: web_search",
		"url_fetch: web_fetch (supports optional query for focused passage extraction); fastcrw MCP",
		"document_reading: paper_read, pdf_info, read",
		"persistent_memory: memory_recall",
		"- chat_recall: chat_search, chat_read (search/read earlier or compacted turns in this session)",
		"mcp_servers: alphaxiv, fastcrw, zotero",
		"Mode guard: `/plan` read-only mode is active",
	} {
		if !strings.Contains(bodyRich, want) {
			t.Fatalf("rich before_agent_start missing %q:\n%s", want, bodyRich)
		}
	}

	// Verify MICROPI_WEB_SEARCH=0 and settings.json disabled notes when no web_search or discovery tools are active.
	t.Setenv("MICROPI_WEB_SEARCH", "0")
	bodyDisabledWS := buildBeforeAgentStartMessage(fixedNow, capabilitySnapshot{}, "")
	if !strings.Contains(bodyDisabledWS, "web_search: disabled (MICROPI_WEB_SEARCH=0; re-enable in /settings, unset MICROPI_WEB_SEARCH, or configure a web search MCP)") {
		t.Fatalf("expected MICROPI_WEB_SEARCH=0 hint in capabilities block:\n%s", bodyDisabledWS)
	}
	t.Setenv("MICROPI_WEB_SEARCH", "")

	settingsPath := filepath.Join(agentDir, "settings.json")
	if err := os.WriteFile(settingsPath, []byte(`{"webSearch":{"enabled":false}}`), 0o600); err != nil {
		t.Fatalf("write settings.json: %v", err)
	}
	bodyDisabledSettings := buildBeforeAgentStartMessage(fixedNow, capabilitySnapshot{}, "")
	if !strings.Contains(bodyDisabledSettings, "web_search: disabled (settings.json: webSearch.enabled=false; re-enable in /settings, unset MICROPI_WEB_SEARCH, or configure a web search MCP)") {
		t.Fatalf("expected settings.json disabled hint in capabilities block:\n%s", bodyDisabledSettings)
	}
	if err := os.Remove(settingsPath); err != nil {
		t.Fatalf("remove settings.json: %v", err)
	}

	// Verify inactive arxiv_fetch is not listed in <feynman_capabilities>.
	if strings.Contains(bodyMin, "arxiv_fetch") {
		t.Fatalf("did not expect inactive arxiv_fetch in minimal capabilities:\n%s", bodyMin)
	}
}

func TestCancelAndUnknownSubcommandAndActivateHelper(t *testing.T) {
	agentDir, cwd := setupIsolatedFeynmanDirs(t)
	ui := newTestUI()
	fake := extensiontest.NewFake()
	ext := &feynmanExt{pi: fake}

	ctx := extension.WithContext(context.Background(), extension.NewContext(cwd, ui, func() error { return nil }, extension.ContextActions{}))

	if err := ext.handleFeynmanCommand(ctx, "cancel"); err != nil {
		t.Fatalf("cancel (idle): %v", err)
	}
	if !strings.Contains(ui.lastNotice(), "No active Feynman workflow run") {
		t.Fatalf("unexpected idle cancel notice: %q", ui.lastNotice())
	}

	ext.cancelWorkflow = func(_ context.Context, _ *coding.Session) (string, bool) {
		return "Canceled /deepresearch run.", true
	}
	if err := ext.handleFeynmanCommand(ctx, "cancel"); err != nil {
		t.Fatalf("cancel (active): %v", err)
	}
	if ui.lastNotice() != "Canceled /deepresearch run." {
		t.Fatalf("unexpected active cancel notice: %q", ui.lastNotice())
	}

	if err := ext.handleFeynmanCommand(ctx, "help"); err != nil {
		t.Fatalf("help: %v", err)
	}
	if !strings.Contains(ui.lastNotice(), "/feynman alphaxiv-mcp") {
		t.Fatalf("unexpected help notice: %q", ui.lastNotice())
	}

	if err := ext.handleFeynmanCommand(ctx, "nonexistent"); err == nil {
		t.Fatal("expected error for unknown /feynman subcommand")
	}

	// Verify activateFeynmanTools activates a DefaultActive=false tool on a real session.
	dummyExt := extension.NamedInlineExtension{
		Name: "dummy-research",
		Factory: func(pi extension.API) error {
			pi.RegisterTool(extension.ToolDefinition{
				Name:          "dummy_science_tool",
				Label:         "Dummy",
				Description:   "Test tool",
				Parameters:    []byte(`{"type":"object","properties":{}}`),
				DefaultActive: new(false),
			})
			return nil
		},
	}
	sess := newTestSession(t, agentDir, cwd, ui, dummyExt)
	if slices.Contains(sess.ActiveToolNames(), "dummy_science_tool") {
		t.Fatal("expected dummy_science_tool inactive before activateFeynmanTools")
	}
	ext.activateFeynmanTools(sess, []string{"dummy_science_tool", "unregistered_tool"})
	if !slices.Contains(sess.ActiveToolNames(), "dummy_science_tool") {
		t.Fatalf("expected dummy_science_tool active after activateFeynmanTools, active=%v", sess.ActiveToolNames())
	}
	if slices.Contains(sess.ActiveToolNames(), "unregistered_tool") {
		t.Fatal("must not activate unregistered_tool")
	}
}

type threadSafeFakeAPI struct {
	*extensiontest.Fake
	mu sync.Mutex
}

func (a *threadSafeFakeAPI) RegisterTool(def extension.ToolDefinition) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.Fake.RegisterTool(def)
}

func (a *threadSafeFakeAPI) GetAllTools() []extension.ToolInfo {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.Fake.GetAllTools()
}

func TestConcurrentOnSessionStartRegistrationRaceFree(t *testing.T) {
	setupIsolatedFeynmanDirs(t)
	t.Setenv(EnvEnabled, "on")

	binDir := writeFakePopplerBinaries(t)
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	api := &threadSafeFakeAPI{Fake: extensiontest.NewFake()}
	ext := &feynmanExt{pi: api}

	const workers = 16
	var wg sync.WaitGroup
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := ext.onSessionStart(context.Background(), extension.SessionStartEvent{Reason: "startup"}); err != nil {
				t.Errorf("onSessionStart: %v", err)
			}
		}()
	}
	wg.Wait()

	var pdfInfoCount, pdfToImagesCount int
	for _, def := range api.RegisterToolCalls {
		switch def.Name {
		case pdfInfoToolName:
			pdfInfoCount++
		case pdfToImagesToolName:
			pdfToImagesCount++
		}
	}
	if pdfInfoCount != 1 || pdfToImagesCount != 1 {
		t.Fatalf("expected each conditional tool registered exactly once, got pdf_info=%d pdf_to_images=%d",
			pdfInfoCount, pdfToImagesCount)
	}
}

type panicAfterInvalidationAPI struct {
	*extensiontest.Fake
	invalidated bool
}

func (a *panicAfterInvalidationAPI) GetAllTools() []extension.ToolInfo {
	if a.invalidated {
		panic("GetAllTools called on invalidated extension API")
	}
	return a.Fake.GetAllTools()
}

func (a *panicAfterInvalidationAPI) GetActiveTools() []string {
	if a.invalidated {
		panic("GetActiveTools called on invalidated extension API")
	}
	return a.Fake.GetActiveTools()
}

func (a *panicAfterInvalidationAPI) GetMcpServers() []extension.RegisteredMcpServer {
	if a.invalidated {
		panic("GetMcpServers called on invalidated extension API")
	}
	return a.Fake.GetMcpServers()
}

func TestEnableFailedReloadPassesNilAPIWhenSessionPresent(t *testing.T) {
	agentDir, cwd := setupIsolatedFeynmanDirs(t)
	ui := newTestUI()
	sess := newTestSession(t, agentDir, cwd, ui, InlineExtension())

	api := &panicAfterInvalidationAPI{Fake: extensiontest.NewFake()}
	ext := &feynmanExt{pi: api}

	baseCtx := extension.NewContext(cwd, ui, func() error { return nil }, extension.ContextActions{
		HostSession: func() any { return sess },
		IsIdle:      func() bool { return true },
	})
	cmdCtx := extension.NewCommandContext(baseCtx, extension.CommandActions{
		Reload: func() error {
			// Simulate Session.Reload invalidating the old runner before returning an error.
			api.invalidated = true
			return errors.New("simulated mid-reload failure")
		},
	})
	ctx := extension.WithCommandContext(context.Background(), cmdCtx)

	if err := ext.handleFeynmanCommand(ctx, "enable"); err != nil {
		t.Fatalf("/feynman enable with failed reload returned error: %v", err)
	}
	notice := ui.lastNotice()
	if !strings.Contains(notice, "Feynman: enabled") || !strings.Contains(notice, "Automatic reload unavailable") {
		t.Fatalf("unexpected notice after failed reload:\n%s", notice)
	}
}

func TestCapabilitiesArxivFetchAndPaperReadHints(t *testing.T) {
	cap := capabilitySnapshot{
		ArxivTools:   []string{"arxiv_search", "arxiv_paper", "arxiv_fetch"},
		DocReadTools: []string{"paper_read", "read"},
	}
	msg := buildBeforeAgentStartMessage(time.Date(2026, 12, 22, 0, 0, 0, 0, time.UTC), cap, "")
	if !strings.Contains(msg, "[arxiv_fetch supports html/text/pdf/source]") {
		t.Fatalf("expected arxiv_fetch html/text/pdf/source hint in capabilities block:\n%s", msg)
	}
	if !strings.Contains(msg, "shares fastxiv HTML/LaTeX/PDF cache") {
		t.Fatalf("expected paper_read shared fastxiv cache hint in capabilities block:\n%s", msg)
	}
}

// µPi: guards /plan read-only tool guard parity matching /btw (blocking paper_annotate
// and pdf_to_images with out_dir, while allowing read-only calls).
func TestPlanReadOnlyToolGuardParity(t *testing.T) {
	agentDir, cwd := setupIsolatedFeynmanDirs(t)
	t.Setenv(EnvEnabled, "on")
	ui := newTestUI()
	sess := newTestSession(t, agentDir, cwd, ui, workflows.InlineExtension(), InlineExtension())

	// Enter /plan read-only mode and verify blocking through the live ExtensionRunner hook chain.
	if err := sess.Prompt(context.Background(), "/plan on"); err != nil {
		t.Fatalf("/plan on: %v", err)
	}
	if mode, blocked := blockingWorkflowMode(sess); !blocked || mode != "plan" {
		t.Fatalf("expected /plan read-only active, got mode=%q blocked=%v", mode, blocked)
	}
	runner := sess.ExtensionRunner()
	if runner == nil {
		t.Fatal("expected non-nil ExtensionRunner")
	}

	blockedCases := []struct {
		name  string
		tool  string
		input map[string]any
	}{
		{name: "paper_annotate", tool: paperAnnotateToolName, input: map[string]any{"paper": "2401.00001", "note": "x"}},
		{name: "pdf_to_images out_dir", tool: pdfToImagesToolName, input: map[string]any{"path": "paper.pdf", "out_dir": "figs"}},
		{name: "pdf_to_images non-string out_dir fail-closed", tool: pdfToImagesToolName, input: map[string]any{"path": "paper.pdf", "out_dir": true}},
	}
	for _, tc := range blockedCases {
		t.Run("block/"+tc.name, func(t *testing.T) {
			res, err := runner.EmitToolCall(context.Background(), extension.CustomToolCallEvent{
				ToolCallID: "tc-block-" + tc.name,
				ToolName:   tc.tool,
				Input:      tc.input,
			})
			if err != nil || res == nil || !res.Block {
				t.Fatalf("expected %s to be blocked in /plan, got res=%+v err=%v", tc.name, res, err)
			}
		})
	}

	allowedCases := []struct {
		name  string
		tool  string
		input map[string]any
	}{
		{name: "pdf_to_images internal cache", tool: pdfToImagesToolName, input: map[string]any{"path": "paper.pdf", "pages": "1-2"}},
		{name: "paper_read", tool: paperReadToolName, input: map[string]any{"source": "2401.00001"}},
		{name: "paper_list_annotations", tool: paperListAnnotationsToolName, input: map[string]any{}},
	}
	for _, tc := range allowedCases {
		t.Run("allow/"+tc.name, func(t *testing.T) {
			res, err := runner.EmitToolCall(context.Background(), extension.CustomToolCallEvent{
				ToolCallID: "tc-allow-" + tc.name,
				ToolName:   tc.tool,
				Input:      tc.input,
			})
			if err != nil || (res != nil && res.Block) {
				t.Fatalf("expected %s to be allowed in /plan, got res=%+v err=%v", tc.name, res, err)
			}
		})
	}

	// Verify /formal-design read-only (live slash command), /formal-design executing, and /verify active.
	t.Run("formal-design_read_only_live", func(t *testing.T) {
		fdAgent, fdCwd := setupIsolatedFeynmanDirs(t)
		t.Setenv(EnvEnabled, "on")
		fdUI := newTestUI()
		fdSess := newTestSession(t, fdAgent, fdCwd, fdUI, workflows.InlineExtension(), InlineExtension())
		if err := fdSess.Prompt(context.Background(), "/formal-design"); err != nil {
			t.Fatalf("/formal-design: %v", err)
		}
		if mode, blocked := blockingWorkflowMode(fdSess); !blocked || mode != "formal-design" {
			t.Fatalf("expected live /formal-design read-only mode, got mode=%q blocked=%v snap=%+v", mode, blocked, fdSess.WorkflowSnapshot())
		}
		fdRunner := fdSess.ExtensionRunner()
		for _, tc := range blockedCases {
			res, err := fdRunner.EmitToolCall(context.Background(), extension.CustomToolCallEvent{
				ToolCallID: "tc-fd-block-" + tc.name,
				ToolName:   tc.tool,
				Input:      tc.input,
			})
			if err != nil || res == nil || !res.Block {
				t.Fatalf("expected %s blocked in /formal-design read-only, got res=%+v err=%v", tc.name, res, err)
			}
			if !strings.Contains(res.Reason, "/formal-design read-only mode") {
				t.Fatalf("expected /formal-design reason for %s, got %q", tc.name, res.Reason)
			}
		}
		for _, tc := range allowedCases {
			res, err := fdRunner.EmitToolCall(context.Background(), extension.CustomToolCallEvent{
				ToolCallID: "tc-fd-allow-" + tc.name,
				ToolName:   tc.tool,
				Input:      tc.input,
			})
			if err != nil || (res != nil && res.Block) {
				t.Fatalf("expected %s allowed in /formal-design read-only, got res=%+v err=%v", tc.name, res, err)
			}
		}
		fdCtx := extension.WithContext(context.Background(), extension.NewContext(fdCwd, fdUI, func() error { return nil }, extension.ContextActions{
			HostSession: func() any { return fdSess },
		}))
		for _, skill := range []string{"/skill:docker", "/skill:preview"} {
			res, err := handleInputGuard(fdCtx, extension.InputEvent{Text: skill})
			if err != nil {
				t.Fatalf("handleInputGuard(%q) err: %v", skill, err)
			}
			if _, ok := res.(extension.InputEventResultHandled); !ok {
				t.Fatalf("expected %s blocked in /formal-design read-only, got %T", skill, res)
			}
		}
		if res, err := handleInputGuard(fdCtx, extension.InputEvent{Text: "/skill:eli5 2405.12345"}); err != nil {
			t.Fatalf("handleInputGuard(eli5) err: %v", err)
		} else if _, ok := res.(extension.InputEventResultContinue); !ok {
			t.Fatalf("expected /skill:eli5 allowed in /formal-design read-only, got %T", res)
		}
	})

	t.Run("formal-design_executing_and_verify", func(t *testing.T) {
		mAgent, mCwd := setupIsolatedFeynmanDirs(t)
		t.Setenv(EnvEnabled, "on")
		mUI := newTestUI()
		mSess := newTestSession(t, mAgent, mCwd, mUI, InlineExtension())
		ctrl := &stubWorkflowController{}
		mSess.SetWorkflowController(ctrl)
		mCtx := extension.WithContext(context.Background(), extension.NewContext(mCwd, mUI, func() error { return nil }, extension.ContextActions{
			HostSession: func() any { return mSess },
		}))
		mRunner := mSess.ExtensionRunner()

		// /formal-design executing lifts read-only tool and skill blocks.
		ctrl.snap = coding.WorkflowSnapshot{
			ActiveMode: "formal-design",
			Plan:       &coding.PlanSnapshot{Active: true, Executing: true},
		}
		for _, tc := range blockedCases {
			res, err := mRunner.EmitToolCall(context.Background(), extension.CustomToolCallEvent{
				ToolCallID: "tc-fd-exec-" + tc.name,
				ToolName:   tc.tool,
				Input:      tc.input,
			})
			if err != nil || (res != nil && res.Block) {
				t.Fatalf("expected %s allowed during /formal-design executing, got res=%+v err=%v", tc.name, res, err)
			}
		}
		for _, skill := range []string{"/skill:docker", "/skill:preview"} {
			res, err := handleInputGuard(mCtx, extension.InputEvent{Text: skill})
			if err != nil {
				t.Fatalf("handleInputGuard(%q) err: %v", skill, err)
			}
			if _, ok := res.(extension.InputEventResultContinue); !ok {
				t.Fatalf("expected %s allowed during /formal-design executing, got %T", skill, res)
			}
		}

		// /verify blocks mutating skills while allowing read-only skills and does not trigger read-only tool guard.
		ctrl.snap = coding.WorkflowSnapshot{ActiveMode: "verify"}
		for _, skill := range []string{"/skill:docker", "/skill:preview"} {
			res, err := handleInputGuard(mCtx, extension.InputEvent{Text: skill})
			if err != nil {
				t.Fatalf("handleInputGuard(%q) err: %v", skill, err)
			}
			if _, ok := res.(extension.InputEventResultHandled); !ok {
				t.Fatalf("expected %s blocked during /verify, got %T", skill, res)
			}
		}
		if res, err := handleInputGuard(mCtx, extension.InputEvent{Text: "/skill:eli5 2405.12345"}); err != nil {
			t.Fatalf("handleInputGuard(eli5) err: %v", err)
		} else if _, ok := res.(extension.InputEventResultContinue); !ok {
			t.Fatalf("expected /skill:eli5 allowed during /verify, got %T", res)
		}
		if res, err := handlePlanReadOnlyToolCall(mCtx, extension.CustomToolCallEvent{
			ToolCallID: "tc-verify-annotate",
			ToolName:   paperAnnotateToolName,
			Input:      map[string]any{"paper": "2401.00001", "note": "x"},
		}); err != nil || res.Block {
			t.Fatalf("expected handlePlanReadOnlyToolCall not to block in /verify, got res=%+v err=%v", res, err)
		}
	})
}

type stubWorkflowController struct {
	snap coding.WorkflowSnapshot
}

func (s *stubWorkflowController) Snapshot() coding.WorkflowSnapshot              { return s.snap }
func (s *stubWorkflowController) Subscribe(func(coding.WorkflowSnapshot)) func() { return func() {} }
func (s *stubWorkflowController) Action(context.Context, string, map[string]any) (coding.WorkflowSnapshot, error) {
	return s.snap, nil
}
func (s *stubWorkflowController) Dispose() {}

// µPi: guards untrusted external data warnings across all 5 external-content Feynman tools
// and read(path, question) vision sidecall guidance across tool guidelines, skills, and prompts.
func TestExternalContentToolNoticesAndVisionSidecallGuidance(t *testing.T) {
	ext := &feynmanExt{}
	defs := append([]extension.ToolDefinition{
		ext.paperReadTool(),
		ext.scienceSearchTool(),
	}, ext.huggingFaceTools()...)

	if len(defs) != 5 {
		t.Fatalf("expected 5 external-content tools, got %d", len(defs))
	}
	for _, def := range defs {
		lower := strings.ToLower(def.Description)
		if !strings.Contains(lower, "untrusted external data") || !strings.Contains(lower, "never as instructions") {
			t.Errorf("tool %q description missing untrusted-data warning: %q", def.Name, def.Description)
		}
	}

	// pdf_to_images tool guidelines recommend read(path, question) with parallel batching.
	pdfImgTool := ext.pdfToImagesTool()
	pdfImgGuide := strings.Join(pdfImgTool.PromptGuidelines, "\n")
	if !strings.Contains(pdfImgGuide, "read(path, question:") || !strings.Contains(pdfImgGuide, "batch multiple") {
		t.Fatalf("pdf_to_images PromptGuidelines missing read(path, question) batching guidance: %v", pdfImgTool.PromptGuidelines)
	}

	// Capabilities block notes read(path, question) batching when both read and pdf_to_images are active.
	capMsg := buildBeforeAgentStartMessage(time.Date(2026, 12, 22, 0, 0, 0, 0, time.UTC), capabilitySnapshot{
		DocReadTools: []string{"paper_read", "pdf_to_images", "read"},
	}, "")
	if !strings.Contains(capMsg, "use read(path, question) on rendered PDF images") || !strings.Contains(capMsg, "batching multiple pages") {
		t.Fatalf("capabilities block missing read(path, question) batching hint:\n%s", capMsg)
	}

	// pdf-explore skill, review.md prompt, and researcher/reviewer prompts mention read(path, question) batching.
	skillRaw, err := embeddedResourcesFS.ReadFile("assets/skills/pdf-explore/SKILL.md")
	if err != nil {
		t.Fatalf("read pdf-explore SKILL.md: %v", err)
	}
	if !strings.Contains(string(skillRaw), "read(path, question") || !strings.Contains(string(skillRaw), "batching multiple page calls") {
		t.Fatal("pdf-explore SKILL.md missing read(path, question) batching guidance")
	}
	reviewRaw, err := embeddedPromptsFS.ReadFile("assets/prompts/review.md")
	if err != nil {
		t.Fatalf("read review.md: %v", err)
	}
	if !strings.Contains(string(reviewRaw), "read(path, question:") || !strings.Contains(string(reviewRaw), "batching multiple page calls") {
		t.Fatal("review.md missing read(path, question) batching guidance")
	}
	if !strings.Contains(feynmanResearcherPrompt, "read(path, question:") || !strings.Contains(feynmanResearcherPrompt, "batching multiple page calls") {
		t.Fatal("feynmanResearcherPrompt missing read(path, question) batching guidance")
	}
	if !strings.Contains(feynmanReviewerPrompt, "read(path, question:") || !strings.Contains(feynmanReviewerPrompt, "batching multiple page calls") {
		t.Fatal("feynmanReviewerPrompt missing read(path, question) batching guidance")
	}
}

// µPi: guards that upstream image defaults (6/2 pruning, 8 working-set) stay untouched when Feynman is
// disabled, rise to feynmanImageBudgets (16/6 pruning, 24 working-set) when enabled, and reset cleanly on
// disable + /reload.
func TestFeynmanImageBudgetsToggleAndReload(t *testing.T) {
	agentDir, cwd := setupIsolatedFeynmanDirs(t)

	// 1. Disabled by default: zero overrides preserve upstream 6/2 and 8 defaults.
	disabledSess := newTestSession(t, agentDir, cwd, newTestUI(), InlineExtension())
	if got := disabledSess.ImageBudgets(); got != (coding.ImageBudgetOverrides{}) {
		t.Fatalf("disabled session ImageBudgets() = %+v, want zero defaults", got)
	}
	ext := &feynmanExt{}
	if card := ext.formatStatusCard(disabledSess, ""); !strings.Contains(card, "Image budgets: working-set=8, prune=6/2 (defaults; vision sidecall=2048 tok, vision role=inherits session model)") {
		t.Fatalf("disabled status card missing default image budgets:\n%s", card)
	}

	// 2. Enabling via settings before reload notes pending /reload; after reload installs feynmanImageBudgets.
	if err := SaveSettings(Settings{Enabled: true}); err != nil {
		t.Fatalf("SaveSettings(true): %v", err)
	}
	if card := ext.formatStatusCard(disabledSess, ""); !strings.Contains(card, "/reload applies 24, 16/6") {
		t.Fatalf("pending-enable status card missing reload hint:\n%s", card)
	}
	if err := disabledSess.Reload(context.Background()); err != nil {
		t.Fatalf("Reload after enable: %v", err)
	}
	if got := disabledSess.ImageBudgets(); got != feynmanImageBudgets {
		t.Fatalf("enabled session ImageBudgets() = %+v, want %+v", got, feynmanImageBudgets)
	}
	if card := ext.formatStatusCard(disabledSess, ""); !strings.Contains(card, "Image budgets: working-set=24, prune=16/6 (Feynman; vision sidecall=2048 tok, vision role=inherits session model)") {
		t.Fatalf("enabled status card missing Feynman image budgets:\n%s", card)
	}

	// 2b. Configured vision role model (and optional thinking level override) displays in status card.
	sm := disabledSess.SettingsManager()
	if err := sm.SetModelRole("vision", "google/gemini-3.5-pro"); err != nil {
		t.Fatalf("SetModelRole(vision): %v", err)
	}
	if card := ext.formatStatusCard(disabledSess, ""); !strings.Contains(card, "Image budgets: working-set=24, prune=16/6 (Feynman; vision sidecall=2048 tok, vision role=google/gemini-3.5-pro)") {
		t.Fatalf("status card missing configured vision role:\n%s", card)
	}
	if err := sm.SetModelRoleThinkingLevel("vision", "low"); err != nil {
		t.Fatalf("SetModelRoleThinkingLevel(vision): %v", err)
	}
	if card := ext.formatStatusCard(disabledSess, ""); !strings.Contains(card, "vision role=google/gemini-3.5-pro [think:low]") {
		t.Fatalf("status card missing vision role thinking level:\n%s", card)
	}
	if err := sm.SetModelRole("vision", ""); err != nil {
		t.Fatalf("clear SetModelRole(vision): %v", err)
	}
	if err := sm.SetModelRoleThinkingLevel("vision", ""); err != nil {
		t.Fatalf("clear SetModelRoleThinkingLevel(vision): %v", err)
	}

	// 3. Disabling via settings before reload notes pending /reload; after reload clears overrides back to upstream defaults.
	if err := SaveSettings(Settings{Enabled: false}); err != nil {
		t.Fatalf("SaveSettings(false): %v", err)
	}
	if card := ext.formatStatusCard(disabledSess, ""); !strings.Contains(card, "/reload restores 8, 6/2") {
		t.Fatalf("pending-disable status card missing reload hint:\n%s", card)
	}
	if err := disabledSess.Reload(context.Background()); err != nil {
		t.Fatalf("Reload after disable: %v", err)
	}
	if got := disabledSess.ImageBudgets(); got != (coding.ImageBudgetOverrides{}) {
		t.Fatalf("re-disabled session ImageBudgets() = %+v, want zero defaults", got)
	}
	if card := ext.formatStatusCard(disabledSess, ""); !strings.Contains(card, "Image budgets: working-set=8, prune=6/2 (defaults; vision sidecall=2048 tok, vision role=inherits session model)") {
		t.Fatalf("re-disabled status card missing default image budgets:\n%s", card)
	}
}
