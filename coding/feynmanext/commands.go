package feynmanext

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"

	"github.com/MichaelKinsy/PiG/coding"
	"github.com/MichaelKinsy/PiG/coding/extension"
	"github.com/MichaelKinsy/PiG/coding/websearchext"
)

const (
	alphaxivMCPURL      = "https://api.alphaxiv.org/mcp/v1"
	alphaxivAddCommand  = "upi mcp add alphaxiv --url " + alphaxivMCPURL
	alphaxivAuthCommand = "upi mcp login alphaxiv"
)

// lookPathFn allows tests to override PATH lookups deterministically.
var lookPathFn = exec.LookPath

func (e *feynmanExt) handleFeynmanCommand(ctx context.Context, rawArgs string) error {
	sess := coding.SessionFromContext(ctx)
	fields := strings.Fields(strings.TrimSpace(rawArgs))
	sub := "status"
	if len(fields) > 0 {
		sub = strings.ToLower(fields[0])
	}

	switch sub {
	case "status":
		msg := e.formatStatusCard(sess, "")
		notifyUI(ctx, msg, "info")
		return nil

	case "enable", "on":
		s := LoadSettings()
		s.Enabled = true
		if err := SaveSettings(s); err != nil {
			return fmt.Errorf("save feynman settings: %w", err)
		}
		ui := getUI(ctx)
		reloadNote, reloadAttempted := reloadIfIdle(ctx, sess, true)
		api := e.pi
		if reloadAttempted && sess != nil {
			api = nil
		}
		msg := e.formatStatusCardWithAPI(api, sess, reloadNote)
		if ui != nil {
			ui.Notify(msg, "info")
		}
		return nil

	case "disable", "off":
		s := LoadSettings()
		s.Enabled = false
		if err := SaveSettings(s); err != nil {
			return fmt.Errorf("save feynman settings: %w", err)
		}
		ui := getUI(ctx)
		e.setStatusPill(ctx, "")
		reloadNote, _ := reloadIfIdle(ctx, sess, false)
		msg := "Feynman disabled."
		if reloadNote != "" {
			msg += " " + reloadNote
		}
		if ui != nil {
			ui.Notify(msg, "info")
		}
		return nil

	case "init":
		cwd := sessionCWD(sess)
		outDir := ResolveOutputDir(cwd, LoadSettings())
		created, existing, err := scaffoldResearchWorkspace(outDir)
		if err != nil {
			return err
		}
		notifyUI(ctx, formatInitResult(outDir, created, existing), "info")
		return nil

	case "outputs":
		return e.handleOutputsCommand(ctx, sess)

	case "alphaxiv-mcp":
		msg := e.formatAlphaXivMCPStatus(sess)
		notifyUI(ctx, msg, "info")
		return nil

	case "cancel":
		if e.cancelWorkflow != nil {
			if msg, canceled := e.cancelWorkflow(ctx, sess); canceled {
				notifyUI(ctx, msg, "info")
				return nil
			}
		}
		notifyUI(ctx, "No active Feynman workflow run to cancel.", "info")
		return nil

	case "help":
		notifyUI(ctx, feynmanUsageText(), "info")
		return nil

	default:
		return fmt.Errorf("unknown /feynman subcommand %q (%s)", sub, feynmanSubcommandList())
	}
}

func feynmanSubcommandList() string {
	return "use: enable|on, disable|off, status, init, outputs, alphaxiv-mcp, cancel, help"
}

func feynmanUsageText() string {
	return strings.Join([]string{
		"Feynman commands:",
		"  /feynman enable|on      Enable builtin:feynman and reload when idle",
		"  /feynman disable|off    Disable builtin:feynman and reload when idle",
		"  /feynman status         Show Feynman, tools, MCP, API key presence, and host binary status",
		"  /feynman init           Scaffold outputs/, papers/, notes/, notes/research-log.md, and notes/session-logs/README.md",
		"  /feynman outputs        Browse research artifacts in outputs/, papers/, experiments/, and notes/",
		"  /feynman alphaxiv-mcp   Show native MCP setup commands for alphaXiv and detection status",
		"  /feynman cancel         Cancel the active Feynman workflow run",
	}, "\n")
}

func reloadIfIdle(ctx context.Context, sess *coding.Session, enabling bool) (string, bool) {
	action := "deactivate"
	if enabling {
		action = "activate"
	}
	cc := extension.CommandContextFromContext(ctx)
	if cc == nil {
		return fmt.Sprintf("Run /reload to %s Feynman hooks and tools.", action), false
	}
	if sess != nil && (sess.IsStreaming() || sess.IsCompacting()) {
		return fmt.Sprintf("Session is busy; run /reload when idle to %s Feynman hooks and tools.", action), false
	}
	if idle, err := cc.IsIdle(); err == nil && !idle {
		return fmt.Sprintf("Session is busy; run /reload when idle to %s Feynman hooks and tools.", action), false
	}
	if err := cc.Reload(); err != nil {
		return fmt.Sprintf("Automatic reload unavailable (%v); run /reload when idle to %s Feynman hooks and tools.", err, action), true
	}
	return "Session reloaded.", true
}

func (e *feynmanExt) formatStatusCard(sess *coding.Session, reloadNote string) string {
	return e.formatStatusCardWithAPI(e.pi, sess, reloadNote)
}

func (e *feynmanExt) formatStatusCardWithAPI(api extension.API, sess *coding.Session, reloadNote string) string {
	s := LoadSettings()
	state := "disabled"
	if s.Enabled {
		state = "enabled"
	}

	allTools := collectAllTools(api, sess)
	activeSet := collectActiveToolSet(api, sess)
	mcpServers := detectMCPServers(api, sess, allTools)

	// FastXiV status (3 states: enabled, disabled, not installed).
	fx := loadFastxivDiskSettings()
	hasArxivTool := slices.ContainsFunc(allTools, func(t extension.ToolInfo) bool {
		return strings.HasPrefix(t.Name, "arxiv_")
	})
	var fxStatus string
	switch {
	case fx.Enabled:
		lastH := fastxivLastHarvest(filepath.Join(fx.DataDir, "state.json"))
		if lastH == "" {
			fxStatus = "enabled, not yet harvested (hint: run /fastxiv harvest)"
		} else {
			fxStatus = "enabled, last harvest " + lastH
		}
	case hasArxivTool || fastxivSettingsFileExists():
		fxStatus = "disabled (hint: run /fastxiv enable and /fastxiv harvest)"
	default:
		fxStatus = "not installed (hint: enable FastXiV in /settings -> Extensions tab, then /reload and /fastxiv enable)"
	}

	// µPi: websearch status (zero-config since microPi 0.5.19; opt-out via MICROPI_WEB_SEARCH=0 or settings.json).
	reason := websearchext.DisableReason()
	webSearchStatus := "disabled (" + reason + ")"
	if reason == "" {
		endpoint := websearchext.ResolveEndpoint()
		backend := websearchext.NewClient(endpoint, nil, nil).ActiveBackendName()
		switch {
		case activeSet[websearchext.ToolName]:
			webSearchStatus = fmt.Sprintf("active (%s)", backend)
		case endpoint != "":
			webSearchStatus = fmt.Sprintf("configured (%s)", backend)
		default:
			webSearchStatus = fmt.Sprintf("available (%s)", backend)
		}
	}

	// web_fetch status.
	webFetchStatus := "inactive"
	switch {
	case activeSet[websearchext.FetchToolName]:
		webFetchStatus = "active"
	case slices.ContainsFunc(allTools, func(t extension.ToolInfo) bool { return t.Name == websearchext.FetchToolName }):
		webFetchStatus = "registered (inactive)"
	case reason != "":
		webFetchStatus = "disabled (" + reason + ")"
	}

	// MCP servers.
	mcpLine := "none"
	if len(mcpServers) > 0 {
		mcpLine = strings.Join(mcpServers, ", ")
	}

	// Scholarly API key presence (booleans only; NEVER expose values).
	apiKeys := []string{
		"S2=" + presentAbsent(hasAnyEnv("S2_API_KEY", "SEMANTIC_SCHOLAR_API_KEY")),
		"OPENALEX=" + presentAbsent(hasAnyEnv("OPENALEX_API_KEY")),
		"NCBI=" + presentAbsent(hasAnyEnv("NCBI_API_KEY")),
		"HF=" + presentAbsent(hasAnyEnv("HF_TOKEN", "HUGGINGFACE_HUB_TOKEN")),
		"POLITE_EMAIL=" + presentAbsent(hasAnyEnv("CROSSREF_MAILTO", "NCBI_EMAIL")),
	}

	// Host binary availability.
	pdfTools := []string{
		"pdftotext=" + presentAbsent(hasBinary("pdftotext")),
		"pdfinfo=" + presentAbsent(hasBinary("pdfinfo")),
		"pdftoppm=" + presentAbsent(hasBinary("pdftoppm")),
	}
	hostTools := []string{
		"pandoc=" + presentAbsent(hasBinary("pandoc")),
		"docker=" + presentAbsent(hasBinary("docker")),
	}

	var lines []string
	lines = append(lines,
		fmt.Sprintf("Feynman: %s (outputDir: %s)", state, s.OutputDir),
		"Image budgets: "+formatImageBudgetStatus(sess, s.Enabled),
		"fastxiv: "+fxStatus,
		fmt.Sprintf("websearch: %s | web_fetch: %s", webSearchStatus, webFetchStatus),
		"MCP servers: "+mcpLine,
		"Scholarly API keys: "+strings.Join(apiKeys, ", "),
		"Poppler binaries: "+strings.Join(pdfTools, ", "),
		"Host tools: "+strings.Join(hostTools, ", "),
	)
	if run := e.activeWorkflowRun(); run != nil {
		lines = append(lines, fmt.Sprintf("Active workflow: /%s (slug: %s, stage: %s, deliverable: %s)", run.Kind, run.Slug, run.Stage, run.DeliverablePath))
	}
	if reloadNote != "" {
		lines = append(lines, reloadNote)
	}
	return strings.Join(lines, "\n")
}

func formatVisionRoleStatus(sess *coding.Session) string {
	if sess == nil || sess.SettingsManager() == nil {
		return "vision role=inherits session model"
	}
	sm := sess.SettingsManager()
	role := sm.GetModelRole("vision")
	if role == "" {
		return "vision role=inherits session model"
	}
	if think := sm.GetModelRoleThinkingLevel("vision"); think != "" {
		return fmt.Sprintf("vision role=%s [think:%s]", role, think)
	}
	return "vision role=" + role
}

func formatImageBudgetStatus(sess *coding.Session, enabled bool) string {
	b := coding.ImageBudgetOverrides{}
	if sess != nil {
		b = sess.ImageBudgets()
	} else if enabled {
		b = feynmanImageBudgets
	}

	visionStatus := formatVisionRoleStatus(sess)
	if b != (coding.ImageBudgetOverrides{}) {
		summary := fmt.Sprintf("working-set=%d, prune=%d/%d (Feynman; vision sidecall=2048 tok, %s)",
			b.MaxWorkingSetImages, b.ImagePruneTrigger, b.ImagePruneKeepRecent, visionStatus)
		if sess != nil && !enabled {
			return summary + "; /reload restores 8, 6/2"
		}
		return summary
	}

	summary := fmt.Sprintf("working-set=8, prune=6/2 (defaults; vision sidecall=2048 tok, %s)", visionStatus)
	if sess != nil && enabled {
		return fmt.Sprintf("%s; /reload applies %d, %d/%d",
			summary,
			feynmanImageBudgets.MaxWorkingSetImages,
			feynmanImageBudgets.ImagePruneTrigger,
			feynmanImageBudgets.ImagePruneKeepRecent,
		)
	}
	return summary
}

func (e *feynmanExt) formatAlphaXivMCPStatus(sess *coding.Session) string {
	allTools := collectAllTools(e.pi, sess)
	mcpServers := detectMCPServers(e.pi, sess, allTools)
	detected := slices.ContainsFunc(mcpServers, func(name string) bool {
		return strings.Contains(strings.ToLower(name), "alphaxiv")
	})

	status := "not detected"
	if detected {
		status = "detected"
	}
	return strings.Join([]string{
		"alphaXiv MCP status: " + status,
		"Setup commands:",
		"  " + alphaxivAddCommand,
		"  " + alphaxivAuthCommand,
	}, "\n")
}

func hasAnyEnv(names ...string) bool {
	for _, name := range names {
		if strings.TrimSpace(os.Getenv(name)) != "" {
			return true
		}
	}
	return false
}

func hasBinary(name string) bool {
	_, err := lookPathFn(name)
	return err == nil
}

func presentAbsent(ok bool) string {
	if ok {
		return "present"
	}
	return "absent"
}

func sessionCWD(sess *coding.Session) string {
	if sess != nil && strings.TrimSpace(sess.CWD()) != "" {
		return sess.CWD()
	}
	if wd, err := os.Getwd(); err == nil && wd != "" {
		return wd
	}
	return "."
}

const researchLogTemplate = `# Research Log

Track experiment runs, replication checkpoints, key findings, verification status, and open questions here.

## Active Objective

- Objective: (fill in)
- Output directory: outputs/, papers/, notes/

## Entries

<!-- Append dated entries below:
### YYYY-MM-DD - <short title>
- Progress:
- Verification:
- Blockers:
- Next steps:
-->
`

const sessionLogsReadmeTemplate = `# Session Logs

Durable session summaries written by ` + "`/log`" + ` live in this directory (` + "`YYYY-MM-DD-<slug>.md`" + `).

Each log should record:
- Completed work and decisions
- Strongest verified findings (with direct source URLs for external claims)
- Artifacts written under outputs/, papers/, experiments/, and notes/
- Unresolved questions, blockers, and concrete next steps
`

// scaffoldResearchWorkspace creates standard Feynman research directories and starter note files
// without clobbering existing files and without touching root CHANGELOG.md or AGENTS.md.
func scaffoldResearchWorkspace(outputDir string) (created []string, existing []string, err error) {
	dirs := []string{
		"outputs",
		"papers",
		"notes",
		filepath.Join("notes", "session-logs"),
	}
	for _, rel := range dirs {
		full := filepath.Join(outputDir, rel)
		info, statErr := os.Stat(full)
		if statErr == nil && info.IsDir() {
			existing = append(existing, filepath.ToSlash(rel)+"/")
			continue
		}
		if mkErr := os.MkdirAll(full, 0o755); mkErr != nil {
			return nil, nil, fmt.Errorf("create directory %s: %w", rel, mkErr)
		}
		created = append(created, filepath.ToSlash(rel)+"/")
	}

	files := []struct {
		rel     string
		content string
	}{
		{rel: filepath.Join("notes", "research-log.md"), content: researchLogTemplate},
		{rel: filepath.Join("notes", "session-logs", "README.md"), content: sessionLogsReadmeTemplate},
	}
	for _, item := range files {
		full := filepath.Join(outputDir, item.rel)
		if _, statErr := os.Stat(full); statErr == nil {
			existing = append(existing, filepath.ToSlash(item.rel))
			continue
		}
		if wErr := os.WriteFile(full, []byte(item.content), 0o644); wErr != nil {
			return nil, nil, fmt.Errorf("write %s: %w", item.rel, wErr)
		}
		created = append(created, filepath.ToSlash(item.rel))
	}

	return created, existing, nil
}

func formatInitResult(outputDir string, created, existing []string) string {
	var parts []string
	parts = append(parts, "Feynman workspace initialized at "+outputDir+".")
	if len(created) > 0 {
		parts = append(parts, "created: "+strings.Join(created, ", "))
	}
	if len(existing) > 0 {
		parts = append(parts, "kept existing: "+strings.Join(existing, ", "))
	}
	return strings.Join(parts, "\n")
}

func getUI(ctx context.Context) extension.UIContext {
	if cc := extension.CommandContextFromContext(ctx); cc != nil {
		if has, err := cc.HasUI(); err == nil && has {
			if ui, err := cc.UI(); err == nil && ui != nil {
				return ui
			}
		}
	}
	if ec := extension.FromContext(ctx); ec != nil {
		if has, err := ec.HasUI(); err == nil && has {
			if ui, err := ec.UI(); err == nil && ui != nil {
				return ui
			}
		}
	}
	return nil
}

func notifyUI(ctx context.Context, msg, kind string) {
	if ui := getUI(ctx); ui != nil {
		ui.Notify(msg, kind)
	}
}
