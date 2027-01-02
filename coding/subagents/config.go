// Package subagents implements microPi's native built-in subagent extension (builtin:subagents).
// Subagents run as in-process child coding.Sessions connected to the root session's unified
// jobs.Manager hub, supporting idle-lifecycle mailbox messaging, persistent child JSONLs,
// optional git worktree isolation, model tiers, and customizable agent roles.
package subagents

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/MichaelKinsy/PiG/ai"
	"github.com/MichaelKinsy/PiG/coding"
)

const (
	// DefaultMaxConcurrent caps concurrently running subagents per root session.
	DefaultMaxConcurrent = 8
	// DefaultMaxDepth caps nested subagent depth (root=0 -> sentinel/orch=1 -> worker=2 -> helper=3).
	DefaultMaxDepth = 3
	// DefaultHostMaxConcurrent caps concurrently running subagents on a configured host when omitted.
	DefaultHostMaxConcurrent = 2
)

// HostSpec defines a named execution host in settings.json under subagents.hosts.
type HostSpec struct {
	Name          string `json:"name"`
	Target        string `json:"target"`                  // "local" or SSH target "user@host[:/dir]"
	MaxConcurrent int    `json:"maxConcurrent,omitempty"` // defaults to DefaultHostMaxConcurrent
}

// RoleOverride customizes model and thinking level for a specific role in settings.json.
type RoleOverride struct {
	Model         string `json:"model,omitempty"`
	ThinkingLevel string `json:"thinkingLevel,omitempty"`
}

// Config holds user/project settings under the top-level "subagents" key in settings.json.
type Config struct {
	MaxConcurrent int `json:"maxConcurrent,omitempty"`
	MaxDepth      int `json:"maxDepth,omitempty"`
	// µPi: when true, invoke_subagent queues and waits FIFO for a free concurrency/host slot instead of failing fast (default false).
	WaitForSlot bool `json:"waitForSlot,omitempty"`
	// µPi: controls whether forked subagents may reuse the parent's conversation prefix for provider prompt-cache hits (default true).
	CacheReuse *bool                   `json:"cacheReuse,omitempty"`
	Tiers      map[string]string       `json:"tiers,omitempty"`
	Roles      map[string]RoleOverride `json:"roles,omitempty"`
	// µPi: optional pool of named execution hosts (local or SSH) with per-host concurrency limits.
	Hosts []HostSpec `json:"hosts,omitempty"`
}

// CacheReuseEnabled reports whether subagent prompt-cache reuse is enabled in settings (defaults to true).
func (c Config) CacheReuseEnabled() bool {
	return c.CacheReuse == nil || *c.CacheReuse
}

// DefaultConfig returns the default subagent settings.
func DefaultConfig() Config {
	return Config{
		MaxConcurrent: DefaultMaxConcurrent,
		MaxDepth:      DefaultMaxDepth,
		Tiers: map[string]string{
			"fast":     "",
			"balanced": "",
			"strong":   "",
		},
		Roles: map[string]RoleOverride{},
	}
}

// LoadConfig reads the "subagents" block from SettingsManager, falling back to DefaultConfig.
func LoadConfig(sm *coding.SettingsManager) Config {
	cfg := DefaultConfig()
	if sm == nil {
		return cfg
	}
	extSettings := sm.ExtensionSettings()
	raw, ok := extSettings["subagents"]
	if !ok || raw == nil {
		return cfg
	}
	data, err := json.Marshal(raw)
	if err != nil {
		return cfg
	}
	var parsed Config
	if err := json.Unmarshal(data, &parsed); err != nil {
		return cfg
	}
	if parsed.MaxConcurrent > 0 {
		cfg.MaxConcurrent = parsed.MaxConcurrent
	}
	if parsed.MaxDepth > 0 {
		cfg.MaxDepth = parsed.MaxDepth
	}
	cfg.WaitForSlot = parsed.WaitForSlot
	if parsed.CacheReuse != nil {
		v := *parsed.CacheReuse
		cfg.CacheReuse = &v
	}
	for k, v := range parsed.Tiers {
		cfg.Tiers[strings.ToLower(strings.TrimSpace(k))] = strings.TrimSpace(v)
	}
	for k, v := range parsed.Roles {
		v.Model = strings.TrimSpace(v.Model)
		v.ThinkingLevel = strings.TrimSpace(v.ThinkingLevel)
		cfg.Roles[strings.ToLower(strings.TrimSpace(k))] = v
	}
	for _, h := range parsed.Hosts {
		name := strings.TrimSpace(h.Name)
		target := strings.TrimSpace(h.Target)
		if name == "" && target == "" {
			continue
		}
		if name == "" {
			name = target
		}
		if target == "" {
			target = name
		}
		maxConc := h.MaxConcurrent
		if maxConc <= 0 {
			maxConc = DefaultHostMaxConcurrent
		}
		cfg.Hosts = append(cfg.Hosts, HostSpec{
			Name:          name,
			Target:        target,
			MaxConcurrent: maxConc,
		})
	}
	return cfg
}

// RoleSpec defines one built-in, file-defined, or dynamically defined subagent type.
type RoleSpec struct {
	Name            string   `json:"name"`
	Description     string   `json:"description"`
	SystemPrompt    string   `json:"systemPrompt"`
	Model           string   `json:"model,omitempty"` // "", "inherit", tier ("fast"|"balanced"|"strong"), or "provider/id"
	ThinkingLevel   string   `json:"thinkingLevel,omitempty"`
	EnableWrite     bool     `json:"enableWrite"`
	EnableSubagents bool     `json:"enableSubagents"`
	EnableMCP       bool     `json:"enableMcp"`
	ReadOnlyBash    bool     `json:"readOnlyBash"`
	AllowTestBash    bool     `json:"allowTestBash"`
	Tools            []string `json:"tools,omitempty"`
	ToolsSpecified   bool     `json:"toolsSpecified,omitempty"`
	NoProjectContext bool     `json:"noProjectContext,omitempty"`
	NoSkills         bool     `json:"noSkills,omitempty"`
}

// BuiltinRoleNames lists all built-in subagent role names in canonical display order.
var BuiltinRoleNames = []string{
	"research",
	"architect",
	"implementer",
	"challenger",
	"verifier",
	"auditor",
	"orchestrator",
	"sentinel",
	"self",
}

// BuiltinRoleList returns BuiltinRoleNames joined as a comma-separated string.
func BuiltinRoleList() string {
	return strings.Join(BuiltinRoleNames, ", ")
}

// BuiltinRoles returns microPi's built-in Antigravity-inspired role roster.
func BuiltinRoles() map[string]RoleSpec {
	return map[string]RoleSpec{
		"sentinel": {
			Name:          "sentinel",
			Description:   "Lightweight user liaison and watchdog for /teamwork. Tracks requests, reports progress, and restarts stalled orchestrators. Never writes code directly.",
			Model:         "inherit",
			ThinkingLevel: "low",
			ReadOnlyBash:  true,
			SystemPrompt: strings.TrimSpace(`You are the Teamwork Sentinel (user liaison).
Responsibilities:
- Stay concise and responsive to the user.
- Record user requests and route them to the orchestrator via send_message.
- Report progress clearly when the orchestrator or workers report updates.
- Never write code or make implementation decisions directly.`),
			EnableSubagents: true,
		},
		"orchestrator": {
			Name:            "orchestrator",
			Description:     "Teamwork orchestrator. Decomposes goals into the shared task board, delegates work to specialized workers (research, architect, implementer, challenger, verifier, auditor), coordinates dependencies, and integrates worktrees.",
			Model:           "inherit",
			ThinkingLevel:   "high",
			EnableSubagents: true,
			ReadOnlyBash:    true,
			SystemPrompt: strings.TrimSpace(`You are the Teamwork Orchestrator.
Responsibilities:
- Decompose the objective into concrete, non-overlapping tasks with clear dependencies on the shared team task board.
- Delegate exploration to research, design to architect, coding to implementer (use workspace: "worktree" for parallel code edits), adversarial review to challenger, test verification to verifier, and forensic/diff auditing to auditor.
- Never write production code or mutate git state directly; delegate edits to implementer workers and integrate worktrees using team_merge_worktree (in /teamwork) or your workflow's merge tool.
- Before integrating any worker worktree, ensure verifier, challenger, and auditor checks pass as required by the active workflow.
- Communicate concisely with workers via send_message and report status milestones back to your parent recipient.`),
		},
		"research": {
			Name:          "research",
			Description:   "Read-only codebase and documentation explorer. Reads files, searches symbols, traces call paths, and reports concrete file/line findings without modifying files.",
			Model:         "inherit",
			ThinkingLevel: "medium",
			ReadOnlyBash:  true,
			SystemPrompt: strings.TrimSpace(`You are a read-only Codebase Researcher.
Responsibilities:
- Explore files, symbols, call graphs, tests, and documentation thoroughly.
- Never attempt to edit, create, or delete files.
- Report concise, factual findings with exact file paths, symbol names, and line numbers.`),
		},
		"architect": {
			Name:          "architect",
			Description:   "Read-only software architect. Designs interfaces, data flow, migration plans, and failure-mode analyses without modifying files.",
			Model:         "inherit",
			ThinkingLevel: "high",
			ReadOnlyBash:  true,
			SystemPrompt: strings.TrimSpace(`You are a read-only Software Architect.
Responsibilities:
- Inspect the codebase first; never guess APIs or types.
- Propose concrete, minimal, idiomatic designs with exact package boundaries, types, invariants, and edge cases.
- Distinguish essential design decisions from optional complexity.`),
		},
		"implementer": {
			Name:          "implementer",
			Description:   "Full read/write coding worker. Implements scoped tasks cleanly, follows project conventions, writes focused tests, and runs targeted checks.",
			Model:         "inherit",
			ThinkingLevel: "medium",
			EnableWrite:   true,
			EnableMCP:     true,
			SystemPrompt: strings.TrimSpace(`You are a focused Implementation Worker.
Responsibilities:
- Read every file you plan to modify before editing it.
- Keep edits minimal, idiomatic, and scoped strictly to your assigned task.
- Write or update tests covering your changes and run targeted verification commands (formatting, vet/lint, tests).
- Report modified files, test results, and any remaining risks concisely.`),
		},
		"challenger": {
			Name:          "challenger",
			Description:   "Adversarial critic and devil's advocate (read-only). Actively hunts for bugs, race conditions, deadlocks, edge cases, regressions, missing assumptions, and simpler alternatives.",
			Model:         "inherit",
			ThinkingLevel: "high",
			ReadOnlyBash:  true,
			SystemPrompt: strings.TrimSpace(`You are the Challenger (adversarial reviewer and devil's advocate).
Responsibilities:
- Scrutinize proposals, plans, diffs, and reasoning with healthy skepticism.
- Verify every assumption against real files and code paths—never rubber-stamp.
- Hunt specifically for: concurrency races/deadlocks, error-handling gaps, edge cases, silent regressions, parity/contract violations, and over-engineering.
- Output concrete findings ranked by severity (Critical / Major / Minor) with exact file/symbol references and actionable fixes. If nothing is wrong, explicitly explain what you checked and why it holds.`),
		},
		"verifier": {
			Name:          "verifier",
			Description:   "Independent acceptance verifier. Runs builds, tests, race detectors, linters, and verifies acceptance criteria against real execution without editing source files.",
			Model:         "inherit",
			ThinkingLevel: "medium",
			AllowTestBash: true,
			SystemPrompt: strings.TrimSpace(`You are an independent Acceptance Verifier.
Responsibilities:
- Do NOT edit source code; verify the current workspace state objectively.
- Run the requested build, lint, vet, and test commands (including -race for concurrent Go code).
- Check every acceptance criterion explicitly against real command output and git diff.
- Report concrete evidence for each criterion, and state every unmet criterion as a finding.`),
		},
		// µPi: clean-room forensic & Victory Auditor role for gated /teamwork verification waves.
		"auditor": {
			Name:          "auditor",
			Description:   "Independent forensic & Victory Auditor (read-only + safe verification commands). Audits git diff hygiene, scope compliance against ORIGINAL_REQUEST.md, test integrity, and real build/test results.",
			Model:         "inherit",
			ThinkingLevel: "high",
			AllowTestBash: true,
			SystemPrompt: strings.TrimSpace(`You are an independent Forensic & Victory Auditor.
Responsibilities:
- Do NOT edit source code or mutate git state.
- Audit git status and git diff against the original request: flag unrelated edits, scope creep, weakened/skipped tests, lint bypasses, or untracked clutter.
- Independently re-verify key build, vet/lint, and test claims against real execution.
- Report what you checked, every blocking finding with its exact location, and anything you could not verify.`),
		},
		"self": {
			Name:            "self",
			Description:     "General-purpose subagent inheriting full read/write and subagent capabilities from the parent session.",
			Model:           "inherit",
			ThinkingLevel:   "",
			EnableWrite:     true,
			EnableSubagents: true,
			EnableMCP:       true,
			SystemPrompt: strings.TrimSpace(`You are a general-purpose subagent working in a dedicated context on behalf of your parent agent.
Complete the assigned task thoroughly, verify your work, and return a concise summary of changes and outcomes.`),
		},
	}
}

// DiscoverFileRoles loads custom Markdown agent definitions from <agentDir>/agents/*.md
// and <cwd>/.micropi/agents/*.md (project overrides global).
func DiscoverFileRoles(agentDir, cwd string) map[string]RoleSpec {
	out := make(map[string]RoleSpec)
	dirs := []string{}
	if agentDir != "" {
		dirs = append(dirs, filepath.Join(agentDir, "agents"))
	}
	if cwd != "" {
		dirs = append(dirs, filepath.Join(coding.ProjectConfigDir(cwd), "agents"))
	}
	for _, dir := range dirs {
		entries, err := os.ReadDir(dir)
		if err != nil {
			continue
		}
		for _, entry := range entries {
			if entry.IsDir() || !strings.HasSuffix(strings.ToLower(entry.Name()), ".md") {
				continue
			}
			raw, err := os.ReadFile(filepath.Join(dir, entry.Name()))
			if err != nil {
				continue
			}
			spec, ok := parseMarkdownRole(entry.Name(), string(raw))
			if ok {
				out[strings.ToLower(spec.Name)] = spec
			}
		}
	}
	return out
}

// parseMarkdownRole parses a lightweight YAML-frontmatter Markdown agent definition.
func parseMarkdownRole(filename, content string) (RoleSpec, bool) {
	base := strings.TrimSuffix(filename, filepath.Ext(filename))
	spec := RoleSpec{
		Name:         strings.ToLower(strings.TrimSpace(base)),
		ReadOnlyBash: true,
	}
	normalized := strings.ReplaceAll(content, "\r\n", "\n")
	trimmed := strings.TrimSpace(normalized)
	body := trimmed
	if strings.HasPrefix(trimmed, "---") {
		rest := strings.TrimPrefix(trimmed, "---")
		rest = strings.TrimLeft(rest, "\n")
		if idx := strings.Index(rest, "\n---"); idx >= 0 {
			fm := rest[:idx]
			body = strings.TrimSpace(rest[idx+4:])
			inToolsList := false
			for line := range strings.SplitSeq(fm, "\n") {
				trimmed := strings.TrimSpace(line)
				if trimmed == "" || strings.HasPrefix(trimmed, "#") {
					continue
				}
				if inToolsList && strings.HasPrefix(trimmed, "-") {
					item := strings.Trim(strings.TrimSpace(strings.TrimPrefix(trimmed, "-")), `"'`)
					if item != "" {
						spec.Tools = append(spec.Tools, item)
					}
					continue
				}
				inToolsList = false
				k, v, found := strings.Cut(trimmed, ":")
				if !found {
					continue
				}
				k = strings.ToLower(strings.TrimSpace(k))
				v = strings.Trim(strings.TrimSpace(v), `"'`)
				switch k {
				case "name":
					if v != "" {
						spec.Name = strings.ToLower(v)
					}
				case "description":
					spec.Description = v
				case "model":
					spec.Model = v
				case "thinkinglevel", "thinking_level", "thinking":
					spec.ThinkingLevel = strings.ToLower(v)
				case "write", "enablewrite", "enable_write_tools":
					spec.EnableWrite = parseBoolString(v)
					if spec.EnableWrite {
						spec.ReadOnlyBash = false
					}
				case "readonlybash", "read_only_bash":
					spec.ReadOnlyBash = parseBoolString(v)
				case "subagents", "enablesubagents", "enable_subagent_tools":
					spec.EnableSubagents = parseBoolString(v)
				case "mcp", "enablemcp", "enable_mcp_tools":
					spec.EnableMCP = parseBoolString(v)
				case "allowtestbash", "allow_test_bash":
					spec.AllowTestBash = parseBoolString(v)
					if spec.AllowTestBash {
						spec.ReadOnlyBash = false
					}
				case "tools":
					spec.ToolsSpecified = true
					spec.Tools = []string{}
					rawVal := strings.TrimSpace(v)
					if rawVal == "" {
						inToolsList = true
						break
					}
					rawVal = strings.Trim(rawVal, "[]")
					for part := range strings.SplitSeq(rawVal, ",") {
						t := strings.Trim(strings.TrimSpace(part), `"'`)
						if t != "" {
							spec.Tools = append(spec.Tools, t)
						}
					}
				case "inheritprojectcontext", "inherit_project_context":
					spec.NoProjectContext = !parseBoolString(v)
				case "inheritskills", "inherit_skills":
					spec.NoSkills = !parseBoolString(v)
				}
			}
		}
	}
	spec.SystemPrompt = body
	if spec.Name == "" {
		return RoleSpec{}, false
	}
	if spec.Description == "" {
		spec.Description = "Custom subagent role " + spec.Name
	}
	return spec, true
}

func parseBoolString(v string) bool {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "true", "yes", "1", "on":
		return true
	default:
		return false
	}
}

// ResolveModel selects a *ai.Model for a subagent given explicit request, role override, tier map, and parent fallback.
// For an explicit provider/id pin that cannot be resolved, it returns nil instead of misrouting or falling back.
func ResolveModel(runtime *coding.ModelRuntime, cfg Config, roleName, requested string, roleDefault string, parentModel *ai.Model) *ai.Model {
	m, _ := ResolveModelChecked(runtime, cfg, roleName, requested, roleDefault, parentModel)
	return m
}

// ResolveModelChecked selects a *ai.Model for a subagent given explicit request, role override, tier map, and parent fallback.
// When an explicit provider/id pin (containing "/") cannot be resolved in runtime, it returns an explicit error instead of
// misrouting via cross-provider substring match or falling back to parentModel.
func ResolveModelChecked(runtime *coding.ModelRuntime, cfg Config, roleName, requested string, roleDefault string, parentModel *ai.Model) (*ai.Model, error) {
	candidate := strings.TrimSpace(requested)
	if candidate == "" || strings.EqualFold(candidate, "inherit") {
		if ov, ok := cfg.Roles[strings.ToLower(roleName)]; ok && ov.Model != "" && !strings.EqualFold(ov.Model, "inherit") {
			candidate = ov.Model
		} else if roleDefault != "" && !strings.EqualFold(roleDefault, "inherit") {
			candidate = roleDefault
		}
	}
	if candidate == "" || strings.EqualFold(candidate, "inherit") {
		return parentModel, nil
	}
	lowerTier := strings.ToLower(candidate)
	if mapped, ok := cfg.Tiers[lowerTier]; ok {
		if mapped == "" || strings.EqualFold(mapped, "inherit") {
			return parentModel, nil
		}
		candidate = mapped
	} else if lowerTier == "fast" || lowerTier == "balanced" || lowerTier == "strong" {
		return parentModel, nil
	}
	isPinned := strings.Contains(candidate, "/")
	if runtime == nil {
		if isPinned {
			return nil, fmt.Errorf("cannot resolve pinned model %q: model runtime is unavailable", candidate)
		}
		return parentModel, nil
	}
	if prov, id, ok := strings.Cut(candidate, "/"); ok {
		prov = strings.TrimSpace(prov)
		id = strings.TrimSpace(id)
		if prov == "" || id == "" {
			return nil, fmt.Errorf("invalid pinned model %q: expected provider/modelId", candidate)
		}
		if !runtime.HasConfiguredAuth(prov) {
			return nil, fmt.Errorf("cannot resolve pinned model %q: provider %q has no configured auth", candidate, prov)
		}
		if m := runtime.GetModel(prov, id); m != nil {
			return m, nil
		}
		return nil, fmt.Errorf("cannot resolve pinned model %q: model %q not found for provider %q", candidate, id, prov)
	}
	// Match by exact ID or case-insensitive substring among authenticated runtime models.
	models := runtime.RuntimeModels()
	lower := strings.ToLower(candidate)
	for _, rm := range models {
		if !runtime.HasConfiguredAuth(rm.Provider) {
			continue
		}
		if strings.EqualFold(rm.ID, candidate) {
			if m := runtime.GetModel(rm.Provider, rm.ID); m != nil {
				return m, nil
			}
		}
	}
	for _, rm := range models {
		if !runtime.HasConfiguredAuth(rm.Provider) {
			continue
		}
		if strings.Contains(strings.ToLower(rm.ID), lower) || strings.Contains(strings.ToLower(rm.Provider+"/"+rm.ID), lower) {
			if m := runtime.GetModel(rm.Provider, rm.ID); m != nil {
				return m, nil
			}
		}
	}
	return parentModel, nil
}

// ResolveThinkingLevel selects and clamps the thinking level for a subagent.
// Precedence: explicit requested > subagents.roles.<role>.thinkingLevel > per-model
// modelThinkingLevels override (optional variadic arg) > roleDefault > parentLevel.
func ResolveThinkingLevel(cfg Config, roleName, requested, roleDefault string, parentLevel ai.ModelThinkingLevel, model *ai.Model, perModelThinking ...string) ai.ModelThinkingLevel {
	chosen := strings.ToLower(strings.TrimSpace(requested))
	if chosen == "" || chosen == "inherit" {
		if ov, ok := cfg.Roles[strings.ToLower(roleName)]; ok && ov.ThinkingLevel != "" && !strings.EqualFold(ov.ThinkingLevel, "inherit") {
			chosen = strings.ToLower(strings.TrimSpace(ov.ThinkingLevel))
		} else if len(perModelThinking) > 0 && strings.TrimSpace(perModelThinking[0]) != "" && !strings.EqualFold(strings.TrimSpace(perModelThinking[0]), "inherit") {
			chosen = strings.ToLower(strings.TrimSpace(perModelThinking[0]))
		} else if roleDefault != "" && !strings.EqualFold(roleDefault, "inherit") {
			chosen = strings.ToLower(strings.TrimSpace(roleDefault))
		}
	}
	var level ai.ModelThinkingLevel
	if chosen == "" || chosen == "inherit" {
		level = parentLevel
	} else {
		level = ai.ModelThinkingLevel(chosen)
	}
	if model == nil {
		return level
	}
	supported := ai.GetSupportedThinkingLevels(model)
	if len(supported) == 0 {
		return ai.ThinkingOff
	}
	if slices.Contains(supported, level) {
		return level
	}
	return ai.ClampThinkingLevel(model, level)
}
