package feynmanext

import (
	"context"
	"io"
	"net/http"
	"slices"
	"sync"
	"time"

	"github.com/MichaelKinsy/PiG/coding"
	"github.com/MichaelKinsy/PiG/coding/extension"
	"github.com/MichaelKinsy/PiG/coding/subagents"
)

// ExtensionName is the built-in extension identifier (`builtin:feynman`).
const ExtensionName = "feynman"

// InlineExtension returns the named inline extension descriptor for micropiext.
func InlineExtension() extension.InlineExtension {
	return extension.NamedInlineExtension{
		Name:        ExtensionName,
		Factory:     Factory(),
		Replaceable: true,
		Builtin:     true,
	}
}

// feynmanExt owns per-load extension state and clean integration seams for Slices 2-7.
type feynmanExt struct {
	pi                    extension.API
	nowFn                 func() time.Time
	toolNames             []string
	hf                    *hfClient
	webFetch              *webFetchConfig
	scienceOnce           sync.Once
	science               *scienceClient
	docReader             *docReaderConfig
	docHTTPClientOnce     sync.Once
	docHTTPClient         *http.Client
	poppler               *popplerConfig
	subagentMgrMu         sync.Mutex
	subagentMgr           *subagents.Manager
	workflowMu            sync.Mutex
	workflowRun           *WorkflowRun
	workflowStatePath     string
	lastUI                extension.UIContext
	outputWriter          io.Writer
	regMu                 sync.Mutex
	webFetchRegistered    bool
	pdfInfoRegistered     bool
	pdfToImagesRegistered bool
	cancelWorkflow        func(ctx context.Context, sess *coding.Session) (string, bool)
	verdictLookup         func(sess *coding.Session, id string) (*subagents.Verdict, bool)
}

func (e *feynmanExt) now() time.Time {
	if e.nowFn != nil {
		return e.nowFn()
	}
	return time.Now()
}

func (e *feynmanExt) registerTools(defs ...extension.ToolDefinition) {
	for _, def := range defs {
		e.pi.RegisterTool(def)
		e.toolNames = append(e.toolNames, def.Name)
	}
}

// ensureWebFetchRegistered registers web_fetch inside OnSessionStart only when no other
// extension or built-in already provides an exact "web_fetch" tool. Registering after
// Factory(pi) avoids extensionset.OmitReplaced evicting builtin:feynman on name collisions,
// and checking exact tool name never suppresses MCP fetchers (such as mcp__fastcrw__*).
func (e *feynmanExt) ensureWebFetchRegistered(sess *coding.Session) bool {
	e.regMu.Lock()
	defer e.regMu.Unlock()
	if e.webFetchRegistered {
		return true
	}
	for _, info := range collectAllTools(e.pi, sess) {
		if info.Name == webFetchToolName {
			return false
		}
	}
	e.pi.RegisterTool(e.webFetchTool())
	e.webFetchRegistered = true
	return true
}

// activateFeynmanTools ensures every registered Feynman tool in toolNames is active on sess,
// mirroring coding/fastxivext's DefaultActive=false + OnSessionStart activation pattern.
func (e *feynmanExt) activateFeynmanTools(sess *coding.Session, toolNames []string) {
	if sess == nil || len(toolNames) == 0 {
		return
	}
	registered := make(map[string]struct{}, len(toolNames))
	for _, info := range sess.GetAllTools() {
		registered[info.Name] = struct{}{}
	}
	active := slices.Clone(sess.ActiveToolNames())
	changed := false
	for _, name := range toolNames {
		if _, ok := registered[name]; !ok {
			continue
		}
		if !slices.Contains(active, name) {
			active = append(active, name)
			changed = true
		}
	}
	if changed {
		sess.SetActiveToolsByName(active)
	}
}

// feynmanImageBudgets raises per-session image retention and vision-sidecall limits while
// builtin:feynman is enabled so multi-figure comparisons and dense academic tables fit cleanly,
// while leaving upstream defaults (512 sidecall tokens, 6/2 pruning, 8 working-set images)
// untouched whenever Feynman is disabled.
var feynmanImageBudgets = coding.ImageBudgetOverrides{
	MaxWorkingSetImages:     24,
	ImagePruneTrigger:       16,
	ImagePruneKeepRecent:    6,
	VisionSidecallMaxTokens: 1536,
}

func (e *feynmanExt) onSessionStart(ctx context.Context, _ extension.SessionStartEvent) error {
	sess := coding.SessionFromContext(ctx)
	if !IsEnabled() {
		return nil
	}
	if sess != nil {
		sess.SetImageBudgets(feynmanImageBudgets)
	}
	if ui := getUI(ctx); ui != nil {
		e.setLastUI(ui)
	}
	activate := slices.Clone(e.toolNames)
	if e.ensureWebFetchRegistered(sess) {
		activate = append(activate, webFetchToolName)
	}
	activate = append(activate, e.ensurePopplerToolsRegistered(sess)...)
	e.activateFeynmanTools(sess, activate)
	e.registerFeynmanSubagents(sess)
	e.restoreWorkflowRun(ctx, sess)
	return nil
}

func (e *feynmanExt) onSessionShutdown(ctx context.Context, _ extension.SessionShutdownEvent) error {
	if sess := coding.SessionFromContext(ctx); sess != nil {
		sess.SetImageBudgets(coding.ImageBudgetOverrides{})
	}
	e.cleanupFeynmanSubagentRegistration()
	e.setLastUI(nil)
	return nil
}

// Factory returns the in-process ExtensionFactory for `builtin:feynman`.
func Factory() extension.ExtensionFactory {
	return func(pi extension.API) error {
		ext := &feynmanExt{
			pi: pi,
		}
		ext.cancelWorkflow = ext.cancelActiveWorkflow

		// Register `/feynman` unconditionally so users can enable, inspect, or initialize Feynman at any time.
		pi.RegisterCommand("feynman", extension.CommandOptions{
			Description: "Research mode controls: enable | disable | status | init | outputs | alphaxiv-mcp | cancel",
			Group:       "Research",
			Handler: func(ctx context.Context, args string) error {
				return ext.handleFeynmanCommand(ctx, args)
			},
		})

		// Opt-in zero-footprint gate: when disabled, register zero tools, workflow commands, hooks, or resources.
		if !IsEnabled() {
			return nil
		}

		// Slice 2, 3 & 4 non-colliding research tools (DefaultActive=false; activated on OnSessionStart).
		// Note: web_fetch, pdf_info, and pdf_to_images are registered conditionally inside onSessionStart to auto-yield cleanly.
		ext.registerTools(ext.huggingFaceTools()...)
		ext.registerTools(ext.annotationTools()...)
		ext.registerTools(ext.scienceSearchTool())
		ext.registerTools(ext.paperReadTool())

		// Slice 6: 10 top-level research workflow commands (Group: "Research").
		ext.registerWorkflowCommands()

		pi.OnSessionStart(ext.onSessionStart)
		pi.OnSessionShutdown(ext.onSessionShutdown)
		pi.OnBeforeAgentStart(ext.handleBeforeAgentStart)
		pi.OnInput(handleInputGuard)
		extension.OnReadOnlyTransparentToolCall(pi, handlePlanReadOnlyToolCall)
		extension.OnReadOnlyTransparentToolCall(pi, ext.onStrictJudgeToolCall)
		pi.OnToolExecutionEnd(ext.onToolExecutionEnd)
		pi.OnAgentBeforeSettle(ext.onAgentBeforeSettle)
		pi.OnResourcesDiscover(ext.onResourcesDiscover)

		return nil
	}
}
