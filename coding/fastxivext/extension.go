package fastxivext

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/MichaelKinsy/PiG/ai"
	"github.com/MichaelKinsy/PiG/coding"
	"github.com/MichaelKinsy/PiG/coding/extension"
)

// ExtensionName is the built-in extension identifier (`builtin:fastxiv`).
const ExtensionName = "fastxiv"

var fastxivToolNames = []string{"arxiv_search", "arxiv_paper", "arxiv_related", "arxiv_fetch"}

// InlineExtension returns the named inline extension descriptor for micropiext.
func InlineExtension() extension.InlineExtension {
	return extension.NamedInlineExtension{
		Name:        ExtensionName,
		Factory:     Factory(),
		Replaceable: true,
		Builtin:     true,
	}
}

type controller struct {
	mu           sync.Mutex
	lib          *Library
	libDataDir   string
	harvesting   bool
	fetchingCite bool
	atomAPIURL   string
	arxivBaseURL string
	httpClient   *http.Client
	bgCtx        context.Context
	bgCancel     context.CancelFunc
}

func (c *controller) bgContext() context.Context {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.bgCtx == nil || c.bgCtx.Err() != nil {
		c.bgCtx, c.bgCancel = context.WithCancel(context.Background())
	}
	return c.bgCtx
}

func (c *controller) library() *Library {
	s := LoadSettings()
	prior := DefaultPrior
	if s.Prior != nil {
		prior = *s.Prior
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.lib != nil && c.libDataDir != s.DataDir {
		_ = c.lib.Close()
		c.lib = nil
	}
	if c.lib == nil {
		c.lib = NewLibrary(s.DataDir, prior, s.Pool)
		c.libDataDir = s.DataDir
	}
	return c.lib
}

func (c *controller) close() {
	c.mu.Lock()
	cancel := c.bgCancel
	c.bgCancel = nil
	c.bgCtx = nil
	lib := c.lib
	c.lib = nil
	c.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	if lib != nil {
		_ = lib.Close()
	}
}

// Factory returns the in-process ExtensionFactory for `builtin:fastxiv`.
func Factory() extension.ExtensionFactory {
	return func(pi extension.API) error {
		ctrl := &controller{}

		syncTools := func(sess *coding.Session) {
			if sess == nil {
				return
			}
			previous := sess.ActiveToolNames()
			active := slices.Clone(previous)
			if IsEnabled() {
				for _, name := range fastxivToolNames {
					if !slices.Contains(active, name) {
						active = append(active, name)
					}
				}
			} else {
				active = slices.DeleteFunc(active, func(name string) bool {
					return slices.Contains(fastxivToolNames, name)
				})
			}
			if !slices.Equal(previous, active) {
				sess.SetActiveToolsByName(active)
			}
		}

		pi.OnSessionStart(func(ctx context.Context, _ extension.SessionStartEvent) error {
			syncTools(coding.SessionFromContext(ctx))
			return nil
		})

		pi.OnSessionShutdown(func(_ context.Context, _ extension.SessionShutdownEvent) error {
			ctrl.close()
			return nil
		})

		pi.RegisterTool(makeSearchTool(ctrl))
		pi.RegisterTool(makePaperTool(ctrl))
		pi.RegisterTool(makeRelatedTool(ctrl))
		pi.RegisterTool(makeFetchTool(ctrl))

		pi.RegisterCommand("fastxiv", extension.CommandOptions{
			Description: "Local arXiv search: status | enable | disable | categories [tags] | harvest | citations | index | pull <id> [text|html|pdf|source] [dir]",
			Group:       "Research",
			Handler: func(ctx context.Context, args string) error {
				return handleFastXiVCommand(ctx, ctrl, syncTools, args)
			},
		})

		return nil
	}
}

func makeSearchTool(ctrl *controller) extension.ToolDefinition {
	return extension.ToolDefinition{
		Name:          "arxiv_search",
		Label:         "arXiv Search",
		Description:   "Search locally harvested arXiv papers (BM25 + entity graph + Personalized PageRank + optional citation prior, default 0.2). Returns titles, arXiv IDs, categories, citations, and abstracts; if the local corpus is empty, prompts to run /fastxiv harvest.",
		PromptSnippet: "Search locally harvested arXiv papers by keyword, entity graph, and citation prior.",
		ExecutionMode: "parallel",
		DefaultActive: new(false),
		Parameters: json.RawMessage(`{
			"type": "object",
			"properties": {
				"query": {"type": "string", "description": "Search query (topic, method name, model, or description)."},
				"k": {"type": "integer", "description": "Number of papers to return (default 10, max 30)."},
				"since": {"type": "string", "description": "Optional lower bound date filter: YYYY or YYYY-MM."},
				"until": {"type": "string", "description": "Optional upper bound date filter: YYYY or YYYY-MM."},
				"categories": {"type": "array", "items": {"type": "string"}, "description": "Optional arXiv category/tag filters (e.g. [\"cs.CL\", \"cs.AI\"] or [\"math.*\"])."},
				"prior": {"type": "number", "description": "Optional citation prior weight override (default 0.2; 0 disables citation re-ranking)."}
			},
			"required": ["query"]
		}`),
		Execute: func(ctx context.Context, _ string, params json.RawMessage, _ extension.AgentToolUpdateCallback) (extension.AgentToolResult, error) {
			var input struct {
				Query      string   `json:"query"`
				K          int      `json:"k"`
				Since      string   `json:"since"`
				Until      string   `json:"until"`
				Categories []string `json:"categories"`
				Prior      *float64 `json:"prior"`
			}
			if err := json.Unmarshal(params, &input); err != nil {
				return extension.AgentToolResult{}, fmt.Errorf("invalid arxiv_search parameters: %w", err)
			}
			qText := strings.TrimSpace(input.Query)
			if qText == "" {
				return extension.AgentToolResult{}, fmt.Errorf("query is required")
			}
			k := input.K
			if k <= 0 {
				k = 10
			}
			if k > 30 {
				k = 30
			}
			since, err := ParseMonthFilter(input.Since)
			if err != nil {
				return extension.AgentToolResult{}, err
			}
			until, err := ParseMonthFilter(input.Until)
			if err != nil {
				return extension.AgentToolResult{}, err
			}
			ans, err := ctrl.library().Search(ctx, Query{
				Text:       qText,
				K:          k,
				Since:      since,
				Until:      until,
				Categories: input.Categories,
				Prior:      input.Prior,
			})
			if err != nil {
				return extension.AgentToolResult{}, err
			}
			detail := min(len(ans.Found), 5)
			return extension.AgentToolResult{
				Content: []ai.ToolResultMessageContent{ai.TextContent{Text: FormatAnswer(ans, qText, detail)}},
				Details: map[string]any{"count": len(ans.Found), "elapsedMs": ans.Elapsed.Milliseconds()},
			}, nil
		},
	}
}

func makePaperTool(ctrl *controller) extension.ToolDefinition {
	return extension.ToolDefinition{
		Name:          "arxiv_paper",
		Label:         "arXiv Paper",
		Description:   "Fetch full metadata and abstract for a specific arXiv paper by ID or URL (e.g. 2106.09685, arXiv:2405.12345, https://arxiv.org/abs/1706.03762; version suffixes like v2 are normalized away). Reads locally first and falls back to arXiv's Atom API if not yet harvested.",
		PromptSnippet: "Fetch metadata and abstract for an arXiv paper by ID or URL (local first, live fallback).",
		ExecutionMode: "parallel",
		DefaultActive: new(false),
		Parameters: json.RawMessage(`{
			"type": "object",
			"properties": {
				"id": {"type": "string", "description": "arXiv ID or URL."}
			},
			"required": ["id"]
		}`),
		Execute: func(ctx context.Context, _ string, params json.RawMessage, _ extension.AgentToolUpdateCallback) (extension.AgentToolResult, error) {
			var input struct {
				ID string `json:"id"`
			}
			if err := json.Unmarshal(params, &input); err != nil {
				return extension.AgentToolResult{}, fmt.Errorf("invalid arxiv_paper parameters: %w", err)
			}
			id, ok := NormalizeID(input.ID)
			if !ok {
				return extension.AgentToolResult{}, fmt.Errorf("invalid arXiv ID %q", input.ID)
			}
			lib := ctrl.library()
			if p, found := lib.Paper(id); found {
				return extension.AgentToolResult{
					Content: []ai.ToolResultMessageContent{ai.TextContent{Text: FormatPaper(*p)}},
					Details: map[string]any{"id": p.ID, "source": "local"},
				}, nil
			}
			p, err := FetchLivePaper(ctx, ctrl.httpClient, ctrl.atomAPIURL, id)
			if err != nil {
				return extension.AgentToolResult{}, err
			}
			_ = lib.SavePaper(*p)
			return extension.AgentToolResult{
				Content: []ai.ToolResultMessageContent{ai.TextContent{Text: FormatPaper(*p)}},
				Details: map[string]any{"id": p.ID, "source": "arxiv_live"},
			}, nil
		},
	}
}

func makeRelatedTool(ctrl *controller) extension.ToolDefinition {
	return extension.ToolDefinition{
		Name:          "arxiv_related",
		Label:         "arXiv Related",
		Description:   "Find arXiv papers related to a given paper ID or URL using shared entities (models, datasets, methods) in the local FastXiV graph. Falls back to arXiv's Atom API to fetch the seed paper if it is not yet cached locally.",
		PromptSnippet: "Find related arXiv papers via shared entities (local first, live seed fallback).",
		ExecutionMode: "parallel",
		DefaultActive: new(false),
		Parameters: json.RawMessage(`{
			"type": "object",
			"properties": {
				"id": {"type": "string", "description": "arXiv ID or URL of the seed paper."},
				"k": {"type": "integer", "description": "Number of related papers to return (default 10, max 30)."}
			},
			"required": ["id"]
		}`),
		Execute: func(ctx context.Context, _ string, params json.RawMessage, _ extension.AgentToolUpdateCallback) (extension.AgentToolResult, error) {
			var input struct {
				ID string `json:"id"`
				K  int    `json:"k"`
			}
			if err := json.Unmarshal(params, &input); err != nil {
				return extension.AgentToolResult{}, fmt.Errorf("invalid arxiv_related parameters: %w", err)
			}
			id, ok := NormalizeID(input.ID)
			if !ok {
				return extension.AgentToolResult{}, fmt.Errorf("invalid arXiv ID %q", input.ID)
			}
			k := input.K
			if k <= 0 {
				k = 10
			}
			if k > 30 {
				k = 30
			}
			lib := ctrl.library()
			p, found := lib.Paper(id)
			if !found {
				var err error
				p, err = FetchLivePaper(ctx, ctrl.httpClient, ctrl.atomAPIURL, id)
				if err != nil {
					return extension.AgentToolResult{}, err
				}
			}
			ans, err := lib.Related(ctx, *p, k)
			if err != nil {
				return extension.AgentToolResult{}, err
			}
			detail := min(len(ans.Found), 5)
			return extension.AgentToolResult{
				Content: []ai.ToolResultMessageContent{ai.TextContent{Text: FormatAnswer(ans, "related to "+p.ID, detail)}},
				Details: map[string]any{"seed": p.ID, "count": len(ans.Found)},
			}, nil
		},
	}
}

func notifyCommand(ctx context.Context, msg, level string) {
	if cc := extension.CommandContextFromContext(ctx); cc != nil {
		if has, err := cc.HasUI(); err == nil && has {
			if ui, err := cc.UI(); err == nil && ui != nil {
				ui.Notify(msg, level)
				return
			}
		}
	}
}

func handleFastXiVCommand(ctx context.Context, ctrl *controller, syncTools func(*coding.Session), rawArgs string) error {
	sess := coding.SessionFromContext(ctx)
	fields := strings.Fields(strings.TrimSpace(rawArgs))
	sub := "status"
	var rest []string
	if len(fields) > 0 {
		sub = strings.ToLower(fields[0])
		rest = fields[1:]
	}

	switch sub {
	case "enable", "on":
		s := LoadSettings()
		s.Enabled = true
		if err := SaveSettings(s); err != nil {
			return err
		}
		syncTools(sess)
		notifyCommand(ctx, fmt.Sprintf("FastXiV enabled (data: %s, categories: %s).", s.DataDir, strings.Join(s.Categories, ", ")), "info")
		return nil

	case "disable", "off":
		s := LoadSettings()
		s.Enabled = false
		if err := SaveSettings(s); err != nil {
			return err
		}
		syncTools(sess)
		ctrl.close()
		notifyCommand(ctx, "FastXiV disabled (arxiv_* tools hidden, index unloaded).", "info")
		return nil

	case "categories", "tags":
		s := LoadSettings()
		if len(rest) == 0 {
			notifyCommand(ctx, fmt.Sprintf("FastXiV categories: %s\nDerived OAI sets: %s\nUsage: /fastxiv categories cs.AI,cs.SE,math.LO | cs.* | all | default",
				strings.Join(s.Categories, ", "), strings.Join(DeriveSets(s.Categories), ", ")), "info")
			return nil
		}
		if len(rest) == 1 && strings.EqualFold(rest[0], "default") {
			s.Categories = slices.Clone(DefaultCategories)
		} else {
			parsed := ParseCategoryList(strings.Join(rest, " "))
			if len(parsed) == 0 {
				return fmt.Errorf("no valid arXiv categories provided")
			}
			s.Categories = parsed
		}
		if err := SaveSettings(s); err != nil {
			return err
		}
		notifyCommand(ctx, fmt.Sprintf("FastXiV categories updated: %s (OAI sets: %s). Run `/fastxiv harvest` to sync.",
			strings.Join(s.Categories, ", "), strings.Join(DeriveSets(s.Categories), ", ")), "info")
		return nil

	case "index", "rebuild":
		ctrl.library().Rebuild()
		notifyCommand(ctx, "FastXiV index rebuild started in background.", "info")
		return nil

	case "harvest":
		s := LoadSettings()
		opts := HarvestOptions{Categories: slices.Clone(s.Categories)}
		for i := 0; i < len(rest); i++ {
			switch rest[i] {
			case "--from":
				if i+1 < len(rest) {
					opts.From = rest[i+1]
					i++
				}
			case "--until":
				if i+1 < len(rest) {
					opts.Until = rest[i+1]
					i++
				}
			case "--categories", "--tags":
				if i+1 < len(rest) {
					opts.Categories = ParseCategoryList(rest[i+1])
					i++
				}
			case "--sets":
				if i+1 < len(rest) {
					opts.Sets = ParseCategoryList(rest[i+1])
					i++
				}
			case "--full":
				opts.From = "1991-01-01"
			}
		}
		ctrl.mu.Lock()
		if ctrl.harvesting {
			ctrl.mu.Unlock()
			notifyCommand(ctx, "FastXiV harvest is already running.", "warning")
			return nil
		}
		ctrl.harvesting = true
		ctrl.mu.Unlock()

		lib := ctrl.library()
		bgCtx := ctrl.bgContext()
		notifyCommand(ctx, fmt.Sprintf("FastXiV harvest started (categories: %s, sets: %s)...",
			strings.Join(opts.Categories, ", "), strings.Join(DeriveSets(opts.Categories), ", ")), "info")
		go func() {
			defer func() {
				ctrl.mu.Lock()
				ctrl.harvesting = false
				ctrl.mu.Unlock()
			}()
			stats, err := RunHarvest(bgCtx, lib.CorpusDir(), lib.StatePath(), opts)
			if bgCtx.Err() != nil {
				return
			}
			if err != nil {
				notifyCommand(ctx, fmt.Sprintf("FastXiV harvest failed: %v", err), "error")
				return
			}
			lib.Rebuild()
			notifyCommand(ctx, fmt.Sprintf("FastXiV harvest done: %d written, %d unchanged, %d removed (%d pages). Rebuilding index.",
				stats.Written, stats.Unchanged, stats.Removed, stats.Pages), "info")
		}()
		return nil

	case "citations":
		missingOnly := !slices.Contains(rest, "--all")
		ctrl.mu.Lock()
		if ctrl.fetchingCite {
			ctrl.mu.Unlock()
			notifyCommand(ctx, "FastXiV citation fetch is already running.", "warning")
			return nil
		}
		ctrl.fetchingCite = true
		ctrl.mu.Unlock()

		lib := ctrl.library()
		bgCtx := ctrl.bgContext()
		notifyCommand(ctx, "FastXiV Semantic Scholar citation fetch started in background...", "info")
		go func() {
			defer func() {
				ctrl.mu.Lock()
				ctrl.fetchingCite = false
				ctrl.mu.Unlock()
			}()
			known, asked, err := FetchCitations(bgCtx, lib.DataDir(), CitationFetchOptions{
				MissingOnly: missingOnly,
				APIKey:      strings.TrimSpace(os.Getenv("S2_API_KEY")),
			})
			if bgCtx.Err() != nil {
				return
			}
			if err != nil {
				notifyCommand(ctx, fmt.Sprintf("FastXiV citations failed: %v", err), "error")
				return
			}
			lib.ReloadCitations()
			notifyCommand(ctx, fmt.Sprintf("FastXiV citations updated: %d/%d papers matched on Semantic Scholar.", known, asked), "info")
		}()
		return nil

	case "status", "help":
		s := LoadSettings()
		corpusCount := len(corpusPaperIDs(filepath.Join(s.DataDir, "corpus")))
		cites := LoadCitations(filepath.Join(s.DataDir, "citations.tsv"))
		lastH := LastHarvest(filepath.Join(s.DataDir, "state.json"))
		if lastH == "" {
			lastH = "never"
		}
		state := "disabled"
		if s.Enabled {
			state = "enabled"
		}
		msg := fmt.Sprintf("FastXiV: %s\nData: %s\nCategories: %s (OAI sets: %s)\nLocal papers: %d · Citations tracked: %d · Last harvest: %s\nCommands: /fastxiv enable|disable | categories <tags> | harvest [--from YYYY-MM-DD] | citations [--all] | index | pull <id> [text|html|pdf|source] [dir]",
			state, s.DataDir, strings.Join(s.Categories, ", "), strings.Join(DeriveSets(s.Categories), ", "),
			corpusCount, cites.Len(), lastH)
		notifyCommand(ctx, msg, "info")
		return nil

	case "pull", "fetch":
		fields := rest
		if len(fields) == 0 {
			return fmt.Errorf("usage: /fastxiv pull <arxiv-id> [text|html|pdf|source] [destDir]")
		}
		id := fields[0]
		fmtName := "pdf"
		dest := ""
		if len(fields) >= 2 {
			fmtName = fields[1]
		}
		if len(fields) >= 3 {
			dest = strings.Join(fields[2:], " ")
			if !filepath.IsAbs(dest) && sess != nil && sess.CWD() != "" {
				dest = filepath.Join(sess.CWD(), dest)
			}
		}
		s := LoadSettings()
		parentCtx := ctrl.bgContext()
		go func() {
			bgCtx, cancel := context.WithTimeout(parentCtx, 2*time.Minute)
			defer cancel()
			res, err := FetchPaper(bgCtx, ctrl.httpClient, ctrl.arxivBaseURL, s.DataDir, id, fmtName, dest)
			if parentCtx.Err() != nil {
				return
			}
			if err != nil {
				notifyCommand(ctx, fmt.Sprintf("FastXiV pull failed for %s: %v", id, err), "error")
				return
			}
			label := "downloaded"
			switch {
			case res.Cached && res.Fallback:
				label = "cached (HTML unavailable, fell back to PDF)"
			case res.Cached:
				label = "cached"
			case res.Fallback:
				label = "downloaded (HTML unavailable, fell back to PDF)"
			}
			notifyCommand(ctx, fmt.Sprintf("FastXiV %s %s (%s, %d bytes): %s", label, res.ID, res.Format, res.Bytes, res.Path), "info")
		}()
		return nil

	default:
		return fmt.Errorf("unknown /fastxiv subcommand %q (use: status, enable, disable, categories, harvest, citations, index, pull)", sub)
	}
}
