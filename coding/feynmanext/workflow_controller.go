package feynmanext

import (
	"context"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/MichaelKinsy/PiG/ai"
	"github.com/MichaelKinsy/PiG/coding"
	"github.com/MichaelKinsy/PiG/coding/extension"
	"github.com/MichaelKinsy/PiG/coding/subagents"
	"github.com/MichaelKinsy/PiG/internal/codingagent/jobs"
)

//go:embed assets/prompts/*.md
var embeddedPromptsFS embed.FS

const (
	workflowDeepResearch = "deepresearch"
	workflowLit          = "lit"
	workflowAudit        = "audit"
	workflowCompare      = "compare"
	workflowDraft        = "draft"
	workflowRecipe       = "recipe"
	workflowReplicate    = "replicate"
	workflowReview       = "review"
	workflowSummarize    = "summarize"
	workflowLog          = "log"

	feynmanStatusKey = "feynman"

	defaultSummarizeWindowSize     = 6000
	defaultSummarizeOverlap        = 500
	defaultSummarizeTier1Threshold = 8000
	defaultSummarizeTier2Threshold = 60000
)

// workflowSpec defines one top-level Feynman research workflow slash command.
type workflowSpec struct {
	Kind          string
	Description   string
	Usage         string
	RequiresTopic bool
	NeedsProv     bool
}

var workflowSpecs = []workflowSpec{
	{
		Kind:          workflowDeepResearch,
		Description:   "Run structured deep research brief with verified citations and provenance",
		Usage:         "Usage: /deepresearch <topic or research question>",
		RequiresTopic: true,
		NeedsProv:     true,
	},
	{
		Kind:          workflowLit,
		Description:   "Run structured literature review or publication-corpus analysis",
		Usage:         "Usage: /lit <topic, paper, author, or lab>",
		RequiresTopic: true,
		NeedsProv:     true,
	},
	{
		Kind:          workflowAudit,
		Description:   "Audit a paper or research claim against the local codebase and datasets",
		Usage:         "Usage: /audit <paper, URL, or claim to audit against codebase>",
		RequiresTopic: true,
	},
	{
		Kind:          workflowCompare,
		Description:   "Compare multiple papers, models, methods, or systems in a structured matrix",
		Usage:         "Usage: /compare <items, papers, or methods to compare>",
		RequiresTopic: true,
	},
	{
		Kind:          workflowDraft,
		Description:   "Draft a structured research paper from collected notes and verified findings",
		Usage:         "Usage: /draft <paper topic, title, or source notes>",
		RequiresTopic: true,
	},
	{
		Kind:          workflowRecipe,
		Description:   "Find and rank reproducible ML training recipes, datasets, and code",
		Usage:         "Usage: /recipe <model, task, or training objective>",
		RequiresTopic: true,
		NeedsProv:     true,
	},
	{
		Kind:          workflowReplicate,
		Description:   "Design and optionally execute a paper replication plan (pauses for environment choice)",
		Usage:         "Usage: /replicate <paper ID, URL, or repository>",
		RequiresTopic: true,
	},
	{
		Kind:          workflowReview,
		Description:   "Run skeptical internal research critique of a draft, paper, or artifact",
		Usage:         "Usage: /review <file path, paper ID, or artifact>",
		RequiresTopic: true,
	},
	{
		Kind:          workflowSummarize,
		Description:   "Summarize a source using disk-backed RLM chunking (--window-size, --overlap, --tier1-threshold, --tier2-threshold)",
		Usage:         "Usage: /summarize <source URL, arXiv ID, or file path> [--window-size N] [--overlap N] [--tier1-threshold N] [--tier2-threshold N]",
		RequiresTopic: true,
	},
	{
		Kind:          workflowLog,
		Description:   "Write a durable session log under notes/session-logs/",
		Usage:         "Usage: /log [optional focus or topic]",
		RequiresTopic: false,
	},
}

// WorkflowRun tracks the active Feynman workflow run and verification gate progress for a session.
type WorkflowRun struct {
	Kind               string             `json:"kind"`
	Slug               string             `json:"slug"`
	Topic              string             `json:"topic"`
	Stage              string             `json:"stage"`
	ScratchDir         string             `json:"scratchDir"`
	OutputDir          string             `json:"outputDir"`
	DeliverablePath    string             `json:"deliverablePath"`
	ProvenancePath     string             `json:"provenancePath,omitempty"`
	UsedMultiAgent     bool               `json:"usedMultiAgent"`
	VerifierRan        bool               `json:"verifierRan"`
	ReviewerRan        bool               `json:"reviewerRan"`
	VerifierPassed     bool               `json:"verifierPassed,omitempty"`
	ReviewerPassed     bool               `json:"reviewerPassed,omitempty"`
	VerifierVerdict    *subagents.Verdict `json:"verifierVerdict,omitempty"`
	ReviewerVerdict    *subagents.Verdict `json:"reviewerVerdict,omitempty"`
	PendingVerifierIDs []string           `json:"pendingVerifierIds,omitempty"`
	PendingReviewerIDs []string           `json:"pendingReviewerIds,omitempty"`
	ActiveSubagentIDs  []string           `json:"activeSubagentIds,omitempty"`
	AwaitingEnv        bool               `json:"awaitingEnv,omitempty"`
	EnvConfirmed       bool               `json:"envConfirmed,omitempty"`
	NudgeCount         int                `json:"nudgeCount"`
	MaxNudges          int                `json:"maxNudges"`
	Active             bool               `json:"active"`
	StartedAt          time.Time          `json:"startedAt"`
}

func cloneVerdict(v *subagents.Verdict) *subagents.Verdict {
	if v == nil {
		return nil
	}
	cp := *v
	cp.BlockingFindings = slices.Clone(v.BlockingFindings)
	cp.AdvisoryFindings = slices.Clone(v.AdvisoryFindings)
	return &cp
}

func cloneWorkflowRun(run *WorkflowRun) WorkflowRun {
	if run == nil {
		return WorkflowRun{}
	}
	cp := *run
	cp.VerifierVerdict = cloneVerdict(run.VerifierVerdict)
	cp.ReviewerVerdict = cloneVerdict(run.ReviewerVerdict)
	cp.PendingVerifierIDs = slices.Clone(run.PendingVerifierIDs)
	cp.PendingReviewerIDs = slices.Clone(run.PendingReviewerIDs)
	cp.ActiveSubagentIDs = slices.Clone(run.ActiveSubagentIDs)
	return cp
}

// summarizeParams holds validated RLM chunking parameters for `/summarize`.
type summarizeParams struct {
	Topic          string
	WindowSize     int
	Overlap        int
	Tier1Threshold int
	Tier2Threshold int
}

// registerWorkflowCommands registers all 10 top-level Feynman workflow commands under Group: "Research".
// Callers must only invoke this when IsEnabled() is true.
func (e *feynmanExt) registerWorkflowCommands() {
	for _, spec := range workflowSpecs {
		s := spec
		e.pi.RegisterCommand(s.Kind, extension.CommandOptions{
			Description: s.Description,
			Group:       "Research",
			Handler: func(ctx context.Context, args string) error {
				return e.handleWorkflowCommand(ctx, s, args)
			},
		})
	}
}

func (e *feynmanExt) handleWorkflowCommand(ctx context.Context, spec workflowSpec, rawArgs string) error {
	sess := coding.SessionFromContext(ctx)
	if ui := getUI(ctx); ui != nil {
		e.setLastUI(ui)
	}

	if mode, blocked := blockingWorkflowMode(sess); blocked {
		notifyUI(ctx, blockingModeMessage(mode, "/"+spec.Kind), "warning")
		return nil
	}

	var topic string
	var sumParams summarizeParams
	if spec.Kind == workflowSummarize {
		parsed, err := parseSummarizeArgs(rawArgs)
		if err != nil {
			notifyUI(ctx, err.Error(), "error")
			return err
		}
		sumParams = parsed
		topic = parsed.Topic
	} else {
		topic = strings.TrimSpace(rawArgs)
	}

	if spec.RequiresTopic && topic == "" {
		notifyUI(ctx, spec.Usage, "info")
		return nil
	}

	displayTopic := topic
	slug := SlugifyTopic(topic)
	if spec.Kind == workflowLog && topic == "" {
		displayTopic = "(none specified)"
		slug = "session"
	}

	settings := LoadSettings()
	paths := ResolveArtifactPaths(sess, settings)
	if err := paths.EnsureScratchDirs(); err != nil {
		return err
	}

	now := e.now().UTC()
	dateStr := now.Format("2006-01-02")
	deliverablePath, provenancePath := resolveWorkflowDeliverables(spec.Kind, paths, slug, dateStr)

	maxNudges := settings.MaxSettleNudges
	if maxNudges <= 0 {
		maxNudges = DefaultMaxSettleNudges
	}

	run := &WorkflowRun{
		Kind:            spec.Kind,
		Slug:            slug,
		Topic:           displayTopic,
		Stage:           "plan",
		ScratchDir:      paths.ScratchRoot,
		OutputDir:       paths.OutputRoot,
		DeliverablePath: deliverablePath,
		ProvenancePath:  provenancePath,
		AwaitingEnv:     spec.Kind == workflowReplicate,
		MaxNudges:       maxNudges,
		Active:          true,
		StartedAt:       now,
	}

	prompt, err := expandWorkflowPrompt(spec.Kind, run, dateStr, sumParams)
	if err != nil {
		return err
	}

	if err := saveWorkflowState(paths.StateFile, run); err != nil {
		return fmt.Errorf("persist feynman workflow state: %w", err)
	}

	e.workflowMu.Lock()
	e.workflowRun = run
	e.workflowStatePath = paths.StateFile
	pill := formatWorkflowStatusPill(run)
	e.workflowMu.Unlock()

	e.setStatusPill(ctx, pill)
	e.pi.SendUserMessage(prompt, &extension.SendUserMessageOptions{
		DeliverAs: extension.DeliverAsFollowUp,
	})
	return nil
}

// resolveWorkflowDeliverables computes the exact canonical deliverable and provenance paths
// defined in the prompt contract for each of the 10 workflows.
func resolveWorkflowDeliverables(kind string, paths ArtifactPaths, slug, dateStr string) (deliverable string, provenance string) {
	switch kind {
	case workflowDeepResearch, workflowLit:
		return paths.OutputFile(slug + ".md"), paths.OutputFile(slug + ".provenance.md")
	case workflowAudit:
		return paths.OutputFile(slug + "-audit.md"), ""
	case workflowCompare:
		return paths.OutputFile(slug + "-comparison.md"), ""
	case workflowDraft:
		return paths.PaperFile(slug + ".md"), ""
	case workflowRecipe:
		return paths.OutputFile(slug + "-recipe.md"), paths.OutputFile(slug + "-recipe.provenance.md")
	case workflowReplicate:
		return paths.OutputFile(slug + "-replication.md"), ""
	case workflowReview:
		return paths.OutputFile(slug + "-review.md"), ""
	case workflowSummarize:
		return paths.OutputFile(slug + "-summary.md"), ""
	case workflowLog:
		return filepath.Join(paths.SessionLogsDir, dateStr+"-"+slug+".md"), ""
	default:
		return paths.OutputFile(slug + ".md"), ""
	}
}

func expandWorkflowPrompt(kind string, run *WorkflowRun, dateStr string, sumParams summarizeParams) (string, error) {
	raw, err := embeddedPromptsFS.ReadFile("assets/prompts/" + kind + ".md")
	if err != nil {
		return "", fmt.Errorf("read embedded prompt for /%s: %w", kind, err)
	}
	if sumParams.WindowSize <= 0 {
		sumParams.WindowSize = defaultSummarizeWindowSize
		sumParams.Overlap = defaultSummarizeOverlap
		sumParams.Tier1Threshold = defaultSummarizeTier1Threshold
		sumParams.Tier2Threshold = defaultSummarizeTier2Threshold
	}
	replacer := strings.NewReplacer(
		"{{TOPIC}}", run.Topic,
		"{{SLUG}}", run.Slug,
		"{{SCRATCH_DIR}}", run.ScratchDir,
		"{{OUTPUT_DIR}}", run.OutputDir,
		"{{DELIVERABLE_PATH}}", run.DeliverablePath,
		"{{PROVENANCE_PATH}}", run.ProvenancePath,
		"{{DATE}}", dateStr,
		"{{WINDOW_SIZE}}", strconv.Itoa(sumParams.WindowSize),
		"{{OVERLAP}}", strconv.Itoa(sumParams.Overlap),
		"{{TIER1_THRESHOLD}}", strconv.Itoa(sumParams.Tier1Threshold),
		"{{TIER2_THRESHOLD}}", strconv.Itoa(sumParams.Tier2Threshold),
	)
	expanded := replacer.Replace(string(raw))
	// µPi: 0.5.18 moved strict autonomous persistence/integrity rules out of the global coding prompt
	// into autonomous workflows (/goal, /teamwork, /swarm); mirror that rule here for Feynman workflows.
	if kind == workflowReplicate {
		expanded += "\n\nAutonomous execution: Pause once for the user's execution-environment choice before running replication code; otherwise work autonomously until the workflow deliverable is complete on disk without stopping mid-task with status prose, never weaken or skip verification checks, and report real blockers honestly."
	} else {
		expanded += "\n\nAutonomous execution: Work autonomously until the workflow deliverable and any required provenance or verification checks are complete on disk; do not stop mid-task with status prose or follow-up lists unless genuine user input is required or you are yielding for active background jobs or subagents. Never weaken, skip, or game verification gates or acceptance criteria, and report real blockers honestly."
	}
	return expanded, nil
}

// parsedArgToken preserves whether a parsed CLI argument token was quoted.
type parsedArgToken struct {
	value  string
	quoted bool
}

// parseSummarizeArgs parses and validates `/summarize` positional source and RLM chunking flags.
func parseSummarizeArgs(raw string) (summarizeParams, error) {
	params := summarizeParams{
		WindowSize:     defaultSummarizeWindowSize,
		Overlap:        defaultSummarizeOverlap,
		Tier1Threshold: defaultSummarizeTier1Threshold,
		Tier2Threshold: defaultSummarizeTier2Threshold,
	}
	tokens, err := splitArgsPreservingQuotes(raw)
	if err != nil {
		return summarizeParams{}, fmt.Errorf("invalid /summarize arguments: %w", err)
	}

	var positional []string
	endOfFlags := false
	for i := 0; i < len(tokens); i++ {
		tok := tokens[i]
		if !endOfFlags && !tok.quoted && tok.value == "--" {
			endOfFlags = true
			continue
		}
		if endOfFlags || tok.quoted || !strings.HasPrefix(tok.value, "--") {
			positional = append(positional, tok.value)
			continue
		}
		flagName := tok.value
		var rawVal string
		hasInlineVal := false
		if eq := strings.IndexByte(tok.value, '='); eq >= 0 {
			flagName = tok.value[:eq]
			rawVal = tok.value[eq+1:]
			hasInlineVal = true
		}

		switch flagName {
		case "--window-size", "--overlap", "--tier1-threshold", "--tier2-threshold":
			if !hasInlineVal {
				if i+1 >= len(tokens) {
					return summarizeParams{}, fmt.Errorf("/summarize: missing integer value for %s", flagName)
				}
				i++
				rawVal = tokens[i].value
			}
			val, convErr := strconv.Atoi(strings.TrimSpace(rawVal))
			if convErr != nil {
				return summarizeParams{}, fmt.Errorf("/summarize: %s must be an integer, got %q", flagName, rawVal)
			}
			switch flagName {
			case "--window-size":
				params.WindowSize = val
			case "--overlap":
				params.Overlap = val
			case "--tier1-threshold":
				params.Tier1Threshold = val
			case "--tier2-threshold":
				params.Tier2Threshold = val
			}
		default:
			return summarizeParams{}, fmt.Errorf("/summarize: unknown flag %q (supported: --window-size, --overlap, --tier1-threshold, --tier2-threshold)", flagName)
		}
	}

	if params.WindowSize <= 0 {
		return summarizeParams{}, fmt.Errorf("/summarize: --window-size must be positive, got %d", params.WindowSize)
	}
	if params.Overlap < 0 {
		return summarizeParams{}, fmt.Errorf("/summarize: --overlap must be >= 0, got %d", params.Overlap)
	}
	if params.WindowSize <= params.Overlap {
		return summarizeParams{}, fmt.Errorf("/summarize: --window-size (%d) must be greater than --overlap (%d)", params.WindowSize, params.Overlap)
	}
	if params.Tier1Threshold <= 0 {
		return summarizeParams{}, fmt.Errorf("/summarize: --tier1-threshold must be positive, got %d", params.Tier1Threshold)
	}
	if params.Tier2Threshold <= 0 {
		return summarizeParams{}, fmt.Errorf("/summarize: --tier2-threshold must be positive, got %d", params.Tier2Threshold)
	}
	if params.Tier1Threshold >= params.Tier2Threshold {
		return summarizeParams{}, fmt.Errorf("/summarize: --tier1-threshold (%d) must be less than --tier2-threshold (%d)", params.Tier1Threshold, params.Tier2Threshold)
	}

	params.Topic = strings.TrimSpace(strings.Join(positional, " "))
	return params, nil
}

// splitArgsPreservingQuotes splits command arguments while keeping single- or double-quoted phrases intact.
func splitArgsPreservingQuotes(raw string) ([]parsedArgToken, error) {
	var tokens []parsedArgToken
	var cur strings.Builder
	inQuote := byte(0)
	tokenStarted := false
	tokenQuoted := false

	for i := 0; i < len(raw); i++ {
		ch := raw[i]
		if inQuote != 0 {
			if ch == '\\' && inQuote == '"' && i+1 < len(raw) {
				i++
				cur.WriteByte(raw[i])
				continue
			}
			if ch == inQuote {
				inQuote = 0
				continue
			}
			cur.WriteByte(ch)
			continue
		}

		switch ch {
		case '\'', '"':
			inQuote = ch
			tokenStarted = true
			tokenQuoted = true
		case ' ', '\t', '\n', '\r':
			if tokenStarted {
				tokens = append(tokens, parsedArgToken{value: cur.String(), quoted: tokenQuoted})
				cur.Reset()
				tokenStarted = false
				tokenQuoted = false
			}
		default:
			cur.WriteByte(ch)
			tokenStarted = true
		}
	}
	if inQuote != 0 {
		return nil, errors.New("unclosed quote in arguments")
	}
	if tokenStarted {
		tokens = append(tokens, parsedArgToken{value: cur.String(), quoted: tokenQuoted})
	}
	return tokens, nil
}

func saveWorkflowState(statePath string, run *WorkflowRun) error {
	if strings.TrimSpace(statePath) == "" || run == nil {
		return nil
	}
	raw, err := json.MarshalIndent(run, "", "  ")
	if err != nil {
		return err
	}
	return writeFileAtomic(statePath, append(raw, '\n'), 0o600)
}

func loadWorkflowState(statePath string) (*WorkflowRun, error) {
	raw, err := os.ReadFile(statePath)
	if err != nil {
		return nil, err
	}
	var run WorkflowRun
	if err := json.Unmarshal(raw, &run); err != nil {
		return nil, err
	}
	return &run, nil
}

// restoreWorkflowRun reloads an active WorkflowRun from <scratchDir>/state.json on OnSessionStart.
// Missing or inactive state files are silently ignored without creating any directories.
// Stale async subagent IDs from a prior process are cleared and persisted so the run resumes cleanly.
func (e *feynmanExt) restoreWorkflowRun(ctx context.Context, sess *coding.Session) {
	paths := ResolveArtifactPaths(sess, LoadSettings())
	run, err := loadWorkflowState(paths.StateFile)
	if err != nil || run == nil || !run.Active {
		return
	}
	reconciled := false
	if len(run.PendingVerifierIDs) > 0 {
		run.PendingVerifierIDs = nil
		reconciled = true
	}
	if len(run.PendingReviewerIDs) > 0 {
		run.PendingReviewerIDs = nil
		reconciled = true
	}
	if len(run.ActiveSubagentIDs) > 0 {
		run.ActiveSubagentIDs = nil
		reconciled = true
	}
	e.workflowMu.Lock()
	e.workflowRun = run
	e.workflowStatePath = paths.StateFile
	snapshot := cloneWorkflowRun(run)
	pill := formatWorkflowStatusPill(run)
	e.workflowMu.Unlock()
	if reconciled {
		_ = saveWorkflowState(paths.StateFile, &snapshot)
	}
	e.setStatusPill(ctx, pill)
}

// activeWorkflowRun returns a copy of the current active WorkflowRun, or nil when idle.
func (e *feynmanExt) activeWorkflowRun() *WorkflowRun {
	e.workflowMu.Lock()
	defer e.workflowMu.Unlock()
	if e.workflowRun == nil || !e.workflowRun.Active {
		return nil
	}
	cp := cloneWorkflowRun(e.workflowRun)
	return &cp
}

// cancelActiveWorkflow deactivates the active WorkflowRun, silently terminates tracked workflow
// subagents via Manager.KillSilent, persists state.json, and clears the status pill.
func (e *feynmanExt) cancelActiveWorkflow(ctx context.Context, sess *coding.Session) (string, bool) {
	e.workflowMu.Lock()
	run := e.workflowRun
	statePath := e.workflowStatePath
	if (run == nil || !run.Active) && sess != nil {
		// Fallback: check on-disk state.json if not yet loaded into memory.
		diskPath := ResolveArtifactPaths(sess, LoadSettings()).StateFile
		if loaded, err := loadWorkflowState(diskPath); err == nil && loaded != nil && loaded.Active {
			run = loaded
			statePath = diskPath
			e.workflowRun = loaded
			e.workflowStatePath = diskPath
		}
	}
	if run == nil || !run.Active {
		e.workflowMu.Unlock()
		return "", false
	}
	kind := run.Kind
	slug := run.Slug
	var killIDs []string
	appendUnique := func(ids []string) {
		for _, id := range ids {
			id = strings.TrimSpace(id)
			if id != "" && !slices.Contains(killIDs, id) {
				killIDs = append(killIDs, id)
			}
		}
	}
	appendUnique(run.ActiveSubagentIDs)
	appendUnique(run.PendingVerifierIDs)
	appendUnique(run.PendingReviewerIDs)

	run.Active = false
	run.Stage = "cancelled"
	run.ActiveSubagentIDs = nil
	run.PendingVerifierIDs = nil
	run.PendingReviewerIDs = nil
	snapshot := cloneWorkflowRun(run)
	e.workflowMu.Unlock()

	if sess != nil && len(killIDs) > 0 {
		if mgr := subagents.ForSession(sess); mgr != nil {
			for _, id := range killIDs {
				_ = mgr.KillSilent(id)
			}
		}
	}

	_ = saveWorkflowState(statePath, &snapshot)
	e.setStatusPill(ctx, "")
	return fmt.Sprintf("Cancelled active Feynman workflow /%s (%s).", kind, slug), true
}

func (e *feynmanExt) setLastUI(ui extension.UIContext) {
	e.workflowMu.Lock()
	e.lastUI = ui
	e.workflowMu.Unlock()
}

func (e *feynmanExt) resolveUI(ctx context.Context) extension.UIContext {
	if ui := getUI(ctx); ui != nil {
		e.setLastUI(ui)
		return ui
	}
	e.workflowMu.Lock()
	defer e.workflowMu.Unlock()
	return e.lastUI
}

func (e *feynmanExt) setStatusPill(ctx context.Context, text string) {
	ui := e.resolveUI(ctx)
	if ui == nil {
		return
	}
	if text == "" {
		if clearer, ok := ui.(extension.StatusClearer); ok {
			clearer.ClearStatus(feynmanStatusKey)
		} else {
			ui.SetStatus(feynmanStatusKey, "")
		}
		return
	}
	ui.SetStatus(feynmanStatusKey, text)
}

func formatWorkflowStatusPill(run *WorkflowRun) string {
	if run == nil || !run.Active {
		return ""
	}
	stage := strings.TrimSpace(run.Stage)
	if stage == "" {
		stage = "plan"
	}
	return fmt.Sprintf("feynman: /%s [%s]", run.Kind, stage)
}

// onStrictJudgeToolCall blocks invoke_subagent calls targeting feynman-verifier or feynman-reviewer
// without verdict: true while a strict Feynman workflow (/deepresearch, /lit, /recipe) is active.
// Matches keys with strings.EqualFold to align with Go json.Unmarshal Unicode case folding and fails
// closed on duplicate or malformed keys. Registered via OnReadOnlyTransparentToolCall so parallel
// read-only tool batching stays unaffected.
func (e *feynmanExt) onStrictJudgeToolCall(_ context.Context, rawEvt extension.ToolCallEvent) (extension.ToolCallEventResult, error) {
	evt, ok := rawEvt.(extension.CustomToolCallEvent)
	if !ok || evt.ToolName != "invoke_subagent" {
		return extension.ToolCallEventResult{}, nil
	}

	e.workflowMu.Lock()
	var strictKind string
	if e.workflowRun != nil && e.workflowRun.Active && workflowRequiresProvenance(e.workflowRun.Kind) {
		strictKind = e.workflowRun.Kind
	}
	e.workflowMu.Unlock()
	if strictKind == "" {
		return extension.ToolCallEventResult{}, nil
	}

	var (
		subagentsCount int
		rawSubs        any
	)
	for k, v := range evt.Input {
		if strings.EqualFold(strings.TrimSpace(k), "subagents") {
			subagentsCount++
			rawSubs = v
		}
	}
	if subagentsCount > 1 {
		return extension.ToolCallEventResult{
			Block:  true,
			Reason: fmt.Sprintf("Active Feynman /%s workflow blocked duplicate invoke_subagent subagents keys.", strictKind),
		}, nil
	}
	if subagentsCount == 0 || rawSubs == nil {
		return extension.ToolCallEventResult{}, nil
	}

	var specs []map[string]any
	switch typed := rawSubs.(type) {
	case []any:
		for _, item := range typed {
			m, ok := item.(map[string]any)
			if !ok {
				return extension.ToolCallEventResult{
					Block:  true,
					Reason: fmt.Sprintf("Active Feynman /%s workflow blocked malformed invoke_subagent entry.", strictKind),
				}, nil
			}
			specs = append(specs, m)
		}
	case []map[string]any:
		specs = typed
	default:
		return extension.ToolCallEventResult{
			Block:  true,
			Reason: fmt.Sprintf("Active Feynman /%s workflow blocked malformed invoke_subagent subagents parameter.", strictKind),
		}, nil
	}

	for _, spec := range specs {
		var (
			typeNameCount   int
			typeNameInvalid bool
			typeName        string
			roleCount       int
			roleInvalid     bool
			role            string
			verdictCount    int
			verdictInvalid  bool
			verdictVal      bool
		)
		for k, v := range spec {
			trimmed := strings.TrimSpace(k)
			switch {
			case strings.EqualFold(trimmed, "type_name") || strings.EqualFold(trimmed, "typename"):
				typeNameCount++
				if v != nil {
					s, ok := v.(string)
					if !ok {
						typeNameInvalid = true
					} else {
						typeName = s
					}
				}
			case strings.EqualFold(trimmed, "role"):
				roleCount++
				if v != nil {
					s, ok := v.(string)
					if !ok {
						roleInvalid = true
					} else {
						role = s
					}
				}
			case strings.EqualFold(trimmed, "verdict"):
				verdictCount++
				if v != nil {
					b, ok := v.(bool)
					if !ok {
						verdictInvalid = true
					} else {
						verdictVal = b
					}
				}
			}
		}
		if typeNameCount > 1 || typeNameInvalid || roleCount > 1 || roleInvalid {
			return extension.ToolCallEventResult{
				Block:  true,
				Reason: fmt.Sprintf("Active Feynman /%s workflow blocked duplicate or malformed invoke_subagent role/type_name keys.", strictKind),
			}, nil
		}
		roleName := normalizeFeynmanRoleName(typeName, role)
		if roleName != RoleFeynmanVerifier && roleName != RoleFeynmanReviewer {
			continue
		}
		if verdictCount > 1 || verdictInvalid || !verdictVal {
			return extension.ToolCallEventResult{
				Block:  true,
				Reason: fmt.Sprintf("Active Feynman /%s workflow requires structured judge mode: re-invoke %s via invoke_subagent with verdict: true.", strictKind, roleName),
			}, nil
		}
	}
	return extension.ToolCallEventResult{}, nil
}

// onToolExecutionEnd observes invoke_subagent and ask_question completions to update active workflow stages
// and record multi-agent verification evidence (UsedMultiAgent, VerifierPassed, ReviewerPassed, Verdicts).
func (e *feynmanExt) onToolExecutionEnd(ctx context.Context, evt extension.ToolExecutionEndEvent) error {
	switch evt.ToolName {
	case "invoke_subagent":
		e.observeSubagentToolEnd(ctx, evt)
	case "ask_question":
		e.observeAskQuestionToolEnd(ctx, evt)
	}
	return nil
}

type observedSubagent struct {
	ID       string
	TypeName string
	Role     string
	Status   string
	Output   string
	Error    string
	Verdict  *subagents.Verdict
}

func isTerminalSubagentStatus(status string) bool {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case string(jobs.StatusDone), string(jobs.StatusFailed), string(jobs.StatusKilled), "error":
		return true
	default:
		return false
	}
}

func (e *feynmanExt) observeSubagentToolEnd(ctx context.Context, evt extension.ToolExecutionEndEvent) {
	items := extractObservedSubagents(evt.Result)
	if len(items) == 0 {
		return
	}

	resultText := strings.TrimSpace(extractResultText(evt.Result))
	isPartialCompleted := strings.HasPrefix(resultText, "partially completed ")
	isPartialLaunched := strings.HasPrefix(resultText, "partially launched ")
	allowEventItems := !evt.IsError || isPartialCompleted || isPartialLaunched
	hasCompletedPrefix := strings.HasPrefix(resultText, "Completed subagent(s):") || isPartialCompleted
	hasLaunchedPrefix := strings.HasPrefix(resultText, "Launched subagent(s)") || isPartialLaunched

	e.workflowMu.Lock()
	if e.workflowRun == nil || !e.workflowRun.Active {
		e.workflowMu.Unlock()
		return
	}
	changed := false
	for _, item := range items {
		roleName := normalizeFeynmanRoleName(item.TypeName, item.Role)
		if !isFeynmanRole(roleName) {
			continue
		}
		if !e.workflowRun.UsedMultiAgent {
			e.workflowRun.UsedMultiAgent = true
			changed = true
		}
		if allowEventItems && strings.TrimSpace(item.Error) == "" {
			if id := strings.TrimSpace(item.ID); id != "" && !isTerminalSubagentStatus(item.Status) && !slices.Contains(e.workflowRun.ActiveSubagentIDs, id) {
				e.workflowRun.ActiveSubagentIDs = append(e.workflowRun.ActiveSubagentIDs, id)
				changed = true
			}
		}
		waitedCompleted := hasCompletedPrefix || (!hasLaunchedPrefix && strings.TrimSpace(item.Output) != "")
		succeeded := allowEventItems && subagentSucceeded(item.Status, item.Error, waitedCompleted)
		isAsyncLaunch := allowEventItems && !succeeded &&
			strings.TrimSpace(item.Error) == "" &&
			strings.EqualFold(strings.TrimSpace(item.Status), string(jobs.StatusRunning)) &&
			strings.TrimSpace(item.ID) != ""

		switch roleName {
		case RoleFeynmanResearcher:
			if advanceWorkflowStage(e.workflowRun, "gather") {
				changed = true
			}
		case RoleFeynmanWriter:
			if advanceWorkflowStage(e.workflowRun, "draft") {
				changed = true
			}
		case RoleFeynmanVerifier:
			if succeeded {
				if !e.workflowRun.VerifierRan {
					e.workflowRun.VerifierRan = true
					changed = true
				}
				if len(e.workflowRun.PendingVerifierIDs) > 0 {
					e.workflowRun.PendingVerifierIDs = nil
					changed = true
				}
				if item.Verdict != nil {
					e.workflowRun.VerifierVerdict = cloneVerdict(item.Verdict)
					if item.Verdict.Passed() {
						e.workflowRun.VerifierPassed = true
						advanceWorkflowStage(e.workflowRun, "cite")
					} else if item.Verdict.Failed() {
						e.workflowRun.VerifierPassed = false
					}
					changed = true
				} else if !e.workflowRun.VerifierPassed && e.workflowRun.VerifierVerdict != nil {
					e.workflowRun.VerifierVerdict = nil
					changed = true
				}
			} else if isAsyncLaunch && !e.workflowRun.VerifierPassed {
				id := strings.TrimSpace(item.ID)
				if !slices.Contains(e.workflowRun.PendingVerifierIDs, id) {
					e.workflowRun.PendingVerifierIDs = append(e.workflowRun.PendingVerifierIDs, id)
					changed = true
				}
			}
		case RoleFeynmanReviewer:
			if succeeded {
				if !e.workflowRun.ReviewerRan {
					e.workflowRun.ReviewerRan = true
					changed = true
				}
				if len(e.workflowRun.PendingReviewerIDs) > 0 {
					e.workflowRun.PendingReviewerIDs = nil
					changed = true
				}
				if item.Verdict != nil {
					e.workflowRun.ReviewerVerdict = cloneVerdict(item.Verdict)
					if item.Verdict.Passed() {
						e.workflowRun.ReviewerPassed = true
						advanceWorkflowStage(e.workflowRun, "review")
					} else if item.Verdict.Failed() {
						e.workflowRun.ReviewerPassed = false
					}
					changed = true
				} else if !e.workflowRun.ReviewerPassed && e.workflowRun.ReviewerVerdict != nil {
					e.workflowRun.ReviewerVerdict = nil
					changed = true
				}
			} else if isAsyncLaunch && !e.workflowRun.ReviewerPassed {
				id := strings.TrimSpace(item.ID)
				if !slices.Contains(e.workflowRun.PendingReviewerIDs, id) {
					e.workflowRun.PendingReviewerIDs = append(e.workflowRun.PendingReviewerIDs, id)
					changed = true
				}
			}
		}
	}
	if !changed {
		e.workflowMu.Unlock()
		return
	}
	snapshot := cloneWorkflowRun(e.workflowRun)
	statePath := e.workflowStatePath
	e.workflowMu.Unlock()

	_ = saveWorkflowState(statePath, &snapshot)
	e.setStatusPill(ctx, formatWorkflowStatusPill(&snapshot))
}

func (e *feynmanExt) observeAskQuestionToolEnd(ctx context.Context, evt extension.ToolExecutionEndEvent) {
	if evt.IsError || isAskQuestionCancelled(evt.Result) {
		return
	}
	e.workflowMu.Lock()
	if e.workflowRun == nil || !e.workflowRun.Active || e.workflowRun.Kind != workflowReplicate || (!e.workflowRun.AwaitingEnv && e.workflowRun.EnvConfirmed) {
		e.workflowMu.Unlock()
		return
	}
	e.workflowRun.AwaitingEnv = false
	e.workflowRun.EnvConfirmed = true
	e.workflowRun.Stage = "execute"
	snapshot := cloneWorkflowRun(e.workflowRun)
	statePath := e.workflowStatePath
	e.workflowMu.Unlock()

	_ = saveWorkflowState(statePath, &snapshot)
	e.setStatusPill(ctx, formatWorkflowStatusPill(&snapshot))
}

// extractObservedSubagents parses invoke_subagent results from both map[string]any event bridge payloads
// and direct AgentToolResult structs, handling both typed []subagents.InvokeResult and JSON-generic []any slices.
func extractObservedSubagents(result any) []observedSubagent {
	details := extractResultDetails(result)
	if details == nil {
		return nil
	}
	detailsMap, ok := details.(map[string]any)
	if !ok {
		return nil
	}
	rawSubagents, ok := detailsMap["subagents"]
	if !ok || rawSubagents == nil {
		return nil
	}

	switch typed := rawSubagents.(type) {
	case []subagents.InvokeResult:
		out := make([]observedSubagent, 0, len(typed))
		for _, item := range typed {
			out = append(out, observedSubagent{
				ID:       item.ID,
				TypeName: item.TypeName,
				Role:     item.Role,
				Status:   item.Status,
				Output:   item.Output,
				Error:    item.Error,
				Verdict:  cloneVerdict(item.Verdict),
			})
		}
		return out
	case []any:
		out := make([]observedSubagent, 0, len(typed))
		for _, elem := range typed {
			switch m := elem.(type) {
			case subagents.InvokeResult:
				out = append(out, observedSubagent{
					ID:       m.ID,
					TypeName: m.TypeName,
					Role:     m.Role,
					Status:   m.Status,
					Output:   m.Output,
					Error:    m.Error,
					Verdict:  cloneVerdict(m.Verdict),
				})
			case map[string]any:
				typeName := stringField(m, "typeName")
				if typeName == "" {
					typeName = stringField(m, "type_name")
				}
				status := ""
				if v, exists := m["status"]; exists {
					if s, ok := v.(string); ok {
						status = s
					} else {
						status = "<invalid>"
					}
				}
				errText := ""
				if v, exists := m["error"]; exists && v != nil {
					if s, ok := v.(string); ok {
						errText = s
					} else {
						errText = fmt.Sprint(v)
					}
				}
				out = append(out, observedSubagent{
					ID:       stringField(m, "id"),
					TypeName: typeName,
					Role:     stringField(m, "role"),
					Status:   status,
					Output:   stringField(m, "output"),
					Error:    errText,
					Verdict:  extractVerdictValue(m["verdict"]),
				})
			}
		}
		return out
	default:
		return nil
	}
}

func extractVerdictValue(raw any) *subagents.Verdict {
	if raw == nil {
		return nil
	}
	switch v := raw.(type) {
	case *subagents.Verdict:
		return cloneVerdict(v)
	case subagents.Verdict:
		return cloneVerdict(&v)
	case map[string]any:
		decision := strings.ToLower(strings.TrimSpace(stringField(v, "decision")))
		if decision != subagents.VerdictPass && decision != subagents.VerdictFail {
			return nil
		}
		return &subagents.Verdict{
			Decision:         decision,
			Summary:          strings.TrimSpace(stringField(v, "summary")),
			BlockingFindings: extractVerdictFindings(v["blocking_findings"]),
			AdvisoryFindings: extractVerdictStrings(v["advisory_findings"]),
		}
	default:
		return nil
	}
}

func extractVerdictFindings(raw any) []subagents.VerdictFinding {
	if raw == nil {
		return nil
	}
	switch items := raw.(type) {
	case []subagents.VerdictFinding:
		var out []subagents.VerdictFinding
		for _, f := range items {
			ref := strings.TrimSpace(f.ClauseRef)
			ev := strings.TrimSpace(f.Evidence)
			if ref != "" && ev != "" {
				out = append(out, subagents.VerdictFinding{ClauseRef: ref, Evidence: ev})
			}
		}
		return out
	case []any:
		var out []subagents.VerdictFinding
		for _, elem := range items {
			switch f := elem.(type) {
			case subagents.VerdictFinding:
				ref := strings.TrimSpace(f.ClauseRef)
				ev := strings.TrimSpace(f.Evidence)
				if ref != "" && ev != "" {
					out = append(out, subagents.VerdictFinding{ClauseRef: ref, Evidence: ev})
				}
			case map[string]any:
				ref := strings.TrimSpace(stringField(f, "clause_ref"))
				ev := strings.TrimSpace(stringField(f, "evidence"))
				if ref != "" && ev != "" {
					out = append(out, subagents.VerdictFinding{ClauseRef: ref, Evidence: ev})
				}
			}
		}
		return out
	default:
		return nil
	}
}

func extractVerdictStrings(raw any) []string {
	if raw == nil {
		return nil
	}
	switch items := raw.(type) {
	case []string:
		var out []string
		for _, s := range items {
			if trimmed := strings.TrimSpace(s); trimmed != "" {
				out = append(out, trimmed)
			}
		}
		return out
	case []any:
		var out []string
		for _, elem := range items {
			s, ok := elem.(string)
			if !ok {
				continue
			}
			if trimmed := strings.TrimSpace(s); trimmed != "" {
				out = append(out, trimmed)
			}
		}
		return out
	default:
		return nil
	}
}

func extractResultDetails(result any) any {
	if result == nil {
		return nil
	}
	switch r := result.(type) {
	case map[string]any:
		return r["details"]
	case extension.AgentToolResult:
		return r.Details
	case *extension.AgentToolResult:
		if r != nil {
			return r.Details
		}
	}
	return nil
}

func extractResultText(result any) string {
	if result == nil {
		return ""
	}
	var b strings.Builder
	appendContent := func(blocks []ai.ToolResultMessageContent) {
		for _, blk := range blocks {
			switch tc := blk.(type) {
			case ai.TextContent:
				b.WriteString(tc.Text)
			case *ai.TextContent:
				if tc != nil {
					b.WriteString(tc.Text)
				}
			}
		}
	}
	switch r := result.(type) {
	case extension.AgentToolResult:
		appendContent(r.Content)
	case *extension.AgentToolResult:
		if r != nil {
			appendContent(r.Content)
		}
	case map[string]any:
		switch c := r["content"].(type) {
		case string:
			b.WriteString(c)
		case []ai.ToolResultMessageContent:
			appendContent(c)
		case []any:
			for _, elem := range c {
				switch item := elem.(type) {
				case ai.TextContent:
					b.WriteString(item.Text)
				case *ai.TextContent:
					if item != nil {
						b.WriteString(item.Text)
					}
				case map[string]any:
					if txt := stringField(item, "text"); txt != "" {
						b.WriteString(txt)
					}
				}
			}
		}
	}
	return b.String()
}

func isAskQuestionCancelled(result any) bool {
	details := extractResultDetails(result)
	if details == nil {
		return false
	}
	switch d := details.(type) {
	case extension.AskQuestionsResponse:
		return d.Cancelled
	case *extension.AskQuestionsResponse:
		return d != nil && d.Cancelled
	case map[string]any:
		if cancelled, ok := d["cancelled"].(bool); ok {
			return cancelled
		}
	}
	return false
}

func stringField(m map[string]any, key string) string {
	if v, ok := m[key].(string); ok {
		return v
	}
	return ""
}

func normalizeFeynmanRoleName(typeName, role string) string {
	t := strings.ToLower(strings.TrimSpace(typeName))
	if isFeynmanRole(t) {
		return t
	}
	r := strings.ToLower(strings.TrimSpace(role))
	if isFeynmanRole(r) {
		return r
	}
	return t
}

func isFeynmanRole(name string) bool {
	switch name {
	case RoleFeynmanResearcher, RoleFeynmanWriter, RoleFeynmanVerifier, RoleFeynmanReviewer:
		return true
	default:
		return false
	}
}

func subagentSucceeded(status, errText string, waitedCompleted bool) bool {
	if strings.TrimSpace(errText) != "" {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(status)) {
	case string(jobs.StatusIdle), string(jobs.StatusDone), "completed", "ok", "succeeded", "success":
		return true
	case string(jobs.StatusRunning):
		return waitedCompleted
	default:
		return false
	}
}

var workflowStageRank = map[string]int{
	"plan":    1,
	"gather":  2,
	"draft":   3,
	"cite":    4,
	"review":  5,
	"deliver": 6,
	"done":    7,
}

func advanceWorkflowStage(run *WorkflowRun, next string) bool {
	if run == nil {
		return false
	}
	if workflowStageRank[next] > workflowStageRank[run.Stage] {
		run.Stage = next
		return true
	}
	return false
}
