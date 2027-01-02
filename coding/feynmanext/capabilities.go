package feynmanext

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/MichaelKinsy/PiG/coding"
	"github.com/MichaelKinsy/PiG/coding/chatrecallext"
	"github.com/MichaelKinsy/PiG/coding/extension"
	"github.com/MichaelKinsy/PiG/coding/websearchext"
	"github.com/MichaelKinsy/PiG/internal/codingagent"
)

const feynmanContextCustomType = "feynman-context"

// capabilitySnapshot holds the live classified capability state for one agent turn.
type capabilitySnapshot struct {
	ArxivTools      []string
	ScholarlyTools  []string
	WebSearchTools  []string
	URLFetchTools   []string
	DocReadTools    []string
	MemoryTools     []string
	ChatRecallTools []string
	SubagentTools   []string
	DiscoveryTools  []string
	MCPServers      []string
	Skills          []string
	HasAlphaXivMCP  bool
	HasFastCRWMCP   bool
	HasZoteroMCP    bool
	HasWebSearchMCP bool
	HasFetchMCP     bool
	HasPDFMCP       bool
}

// buildCapabilitySnapshot inspects live tools, MCP servers, and loaded skills without assuming fixed built-ins.
func buildCapabilitySnapshot(api extension.API, sess *coding.Session) capabilitySnapshot {
	allTools := collectAllTools(api, sess)
	activeSet := collectActiveToolSet(api, sess)
	mcpServers := detectMCPServers(api, sess, allTools)
	skills := collectSkillNames(sess)

	var snap capabilitySnapshot
	snap.MCPServers = mcpServers
	snap.Skills = skills

	isActive := func(name string) bool {
		return activeSet[name]
	}

	for _, name := range []string{"arxiv_search", "arxiv_paper", "arxiv_related", "arxiv_fetch"} {
		if isActive(name) {
			snap.ArxivTools = append(snap.ArxivTools, name)
		}
	}
	for _, name := range []string{"science_search", "hf_dataset_info", "hf_repo_files", "hf_repo_read_file", "paper_annotate", "paper_list_annotations"} {
		if isActive(name) {
			snap.ScholarlyTools = append(snap.ScholarlyTools, name)
		}
	}
	if isActive("web_search") {
		snap.WebSearchTools = append(snap.WebSearchTools, "web_search")
	}
	if isActive("web_fetch") {
		snap.URLFetchTools = append(snap.URLFetchTools, "web_fetch")
	}
	for _, name := range []string{"paper_read", "pdf_info", "pdf_to_images", "read"} {
		if isActive(name) {
			snap.DocReadTools = append(snap.DocReadTools, name)
		}
	}
	for _, name := range []string{"memory_recall", "memory_propose", "memory_flag_stale"} {
		if isActive(name) {
			snap.MemoryTools = append(snap.MemoryTools, name)
		}
	}
	// µPi: detect active lossless chat recall tools for the current session branch.
	for _, name := range []string{chatrecallext.SearchToolName, chatrecallext.ReadToolName} {
		if isActive(name) {
			snap.ChatRecallTools = append(snap.ChatRecallTools, name)
		}
	}
	for _, name := range []string{"invoke_subagent", "wait"} {
		if isActive(name) {
			snap.SubagentTools = append(snap.SubagentTools, name)
		}
	}
	for _, name := range []string{"tool_search", "codemode"} {
		if isActive(name) {
			snap.DiscoveryTools = append(snap.DiscoveryTools, name)
		}
	}

	for _, srv := range mcpServers {
		lower := strings.ToLower(srv)
		switch {
		case strings.Contains(lower, "alphaxiv"):
			snap.HasAlphaXivMCP = true
		case strings.Contains(lower, "fastcrw") || strings.Contains(lower, "firecrawl") || strings.Contains(lower, "crawl") || strings.Contains(lower, "fetch") || strings.Contains(lower, "playwright") || strings.Contains(lower, "browser"):
			snap.HasFetchMCP = true
			if strings.Contains(lower, "fastcrw") {
				snap.HasFastCRWMCP = true
			}
		case strings.Contains(lower, "zotero"):
			snap.HasZoteroMCP = true
		}
		if strings.Contains(lower, "search") || strings.Contains(lower, "exa") || strings.Contains(lower, "brave") || strings.Contains(lower, "tavily") || strings.Contains(lower, "perplexity") || strings.Contains(lower, "searx") {
			snap.HasWebSearchMCP = true
		}
		if strings.Contains(lower, "pdf") || strings.Contains(lower, "doc") || strings.Contains(lower, "markitdown") {
			snap.HasPDFMCP = true
		}
	}

	// Also classify active direct MCP tools by prefix when present in activeSet.
	for name := range activeSet {
		if !strings.HasPrefix(name, "mcp__") {
			continue
		}
		lower := strings.ToLower(name)
		if strings.Contains(lower, "alphaxiv") {
			snap.HasAlphaXivMCP = true
		}
		if strings.Contains(lower, "fastcrw") {
			snap.HasFastCRWMCP = true
			snap.HasFetchMCP = true
		}
		if strings.Contains(lower, "zotero") {
			snap.HasZoteroMCP = true
		}
	}

	return snap
}

func collectAllTools(api extension.API, sess *coding.Session) []extension.ToolInfo {
	seen := map[string]struct{}{}
	var out []extension.ToolInfo
	add := func(list []extension.ToolInfo) {
		for _, t := range list {
			if t.Name == "" {
				continue
			}
			if _, ok := seen[t.Name]; ok {
				continue
			}
			seen[t.Name] = struct{}{}
			out = append(out, t)
		}
	}
	if api != nil {
		add(api.GetAllTools())
	}
	if sess != nil {
		add(sess.GetAllTools())
	}
	return out
}

func collectActiveToolSet(api extension.API, sess *coding.Session) map[string]bool {
	active := make(map[string]bool)
	if api != nil {
		for _, name := range api.GetActiveTools() {
			if name != "" {
				active[name] = true
			}
		}
	}
	if sess != nil {
		for _, name := range sess.ActiveToolNames() {
			if name != "" {
				active[name] = true
			}
		}
	}
	return active
}

func collectSkillNames(sess *coding.Session) []string {
	if sess == nil {
		return nil
	}
	loader := sess.ResourceLoader()
	if loader == nil {
		return nil
	}
	res := loader.GetSkills()
	if len(res.Skills) == 0 {
		return nil
	}
	names := make([]string, 0, len(res.Skills))
	for _, sk := range res.Skills {
		if sk != nil && sk.Name != "" {
			names = append(names, sk.Name)
		}
	}
	slices.Sort(names)
	return slices.Compact(names)
}

// detectMCPServers discovers configured and connected MCP server names from api.GetMcpServers(),
// registered mcp__* tool namespaces, and global/project mcp.json server keys (names only, never credentials).
func detectMCPServers(api extension.API, sess *coding.Session, allTools []extension.ToolInfo) []string {
	seen := map[string]struct{}{}
	add := func(name string) {
		n := strings.TrimSpace(name)
		if n == "" {
			return
		}
		seen[n] = struct{}{}
	}

	if api != nil {
		for _, srv := range api.GetMcpServers() {
			add(srv.Name)
		}
	}
	for _, t := range allTools {
		if t.Namespace != nil && strings.HasPrefix(t.Namespace.Name, "mcp__") {
			if len(t.Namespace.Aliases) > 0 && strings.TrimSpace(t.Namespace.Aliases[0]) != "" {
				add(t.Namespace.Aliases[0])
			} else {
				add(strings.TrimPrefix(t.Namespace.Name, "mcp__"))
			}
			continue
		}
		if rest, ok := strings.CutPrefix(t.Name, "mcp__"); ok {
			if srv, _, ok := strings.Cut(rest, "__"); ok {
				add(srv)
			}
		}
	}

	// Read server names only from global and workspace mcp.json if present.
	mcpFiles := []string{filepath.Join(AgentDir(), "mcp.json")}
	if sess != nil && sess.CWD() != "" {
		mcpFiles = append(mcpFiles, filepath.Join(codingagent.ProjectConfigDir(sess.CWD()), "mcp.json"))
	}
	for _, path := range mcpFiles {
		for _, name := range readMCPConfigServerNames(path) {
			add(name)
		}
	}

	out := make([]string, 0, len(seen))
	for name := range seen {
		out = append(out, name)
	}
	slices.Sort(out)
	return out
}

func readMCPConfigServerNames(path string) []string {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	var cfg struct {
		McpServers map[string]struct {
			Enabled *bool `json:"enabled,omitempty"`
		} `json:"mcpServers"`
	}
	if json.Unmarshal(raw, &cfg) != nil || len(cfg.McpServers) == 0 {
		return nil
	}
	names := make([]string, 0, len(cfg.McpServers))
	for name, entry := range cfg.McpServers {
		if entry.Enabled != nil && !*entry.Enabled {
			continue
		}
		names = append(names, name)
	}
	return names
}

// buildBeforeAgentStartMessage formats the additive research context injected before each agent run.
func buildBeforeAgentStartMessage(now time.Time, cap capabilitySnapshot, blockingMode string) string {
	var b strings.Builder

	fmt.Fprintf(&b, "The current date is %s.\n", now.Format("2006-01-02"))
	b.WriteString("For current, latest, or recent claims, verify against current sources. Do not reject evidence solely because its date is later than your training data.\n\n")

	b.WriteString("Research discipline:\n")
	b.WriteString("- Prefer primary sources (papers, official documentation, datasets, code, direct experimental outputs) over commentary. Separate direct observations from inferences and state uncertainty explicitly.\n")
	b.WriteString("- For current topics (releases, pricing, benchmarks, docs, regulations, latest/recent facts), search the web and fetch sources first rather than relying on paper search alone; for mixed topics, use both.\n")
	b.WriteString("- Never invent results, scores, datasets, sample sizes, ablations, tables, or figures. Every quantitative claim, table, or figure must trace to a source URL, note, artifact path, or command output; otherwise omit it or mark it `TODO: run experiment`.\n")
	b.WriteString("- Use `verified`, `confirmed`, `checked`, or `reproduced` only after running the check and pointing to the evidence. Claim an edit was applied only after verifying it on disk. When verification finds one issue, keep checking for others.\n")
	b.WriteString("- Cite sources with title, year, and a direct URL or identifier (prefer arXiv or alphaXiv links with the arXiv ID), and end source-based answers with a `Sources` section of direct URLs.\n")
	b.WriteString("- Call only tools present in the active tool list; do not repeat `Tool not found` or `Invalid URL`. On macOS/Linux, run `python3` rather than `python`.\n")
	b.WriteString("- If a tool, source, or network route fails (including CAPTCHA or anti-bot gates), NEVER attempt to bypass CAPTCHA or anti-bot protections; stop, record the failure honestly, and still write any requested artifact marked `Verification: BLOCKED` / `Status: BLOCKED`.\n\n")

	b.WriteString("<feynman_capabilities>\n")
	b.WriteString("Routing policy: prefer active built-in tools first; if a built-in is absent or hits a legitimate technical error (e.g., JS-rendered page, timeout, non-HTML layout), discover alternatives via tool_search, codemode, configured MCP servers, or skills; never attempt CAPTCHA/anti-bot bypass (stop and mark `Blocked`).\n")
	fmt.Fprintf(&b, "- arXiv: %s\n", formatArxivCapability(cap))
	fmt.Fprintf(&b, "- scholarly_dbs: %s\n", formatListOrFallback(cap.ScholarlyTools, cap.HasZoteroMCP, "zotero MCP", "none active (check tool_search/MCPs)"))
	fmt.Fprintf(&b, "- web_search: %s\n", formatWebSearchCapability(cap))
	fmt.Fprintf(&b, "- url_fetch: %s\n", formatURLFetchCapability(cap))
	fmt.Fprintf(&b, "- document_reading: %s\n", formatDocReadCapability(cap))
	fmt.Fprintf(&b, "- persistent_memory: %s\n", formatSimpleCapability(cap.MemoryTools, "inactive"))
	if len(cap.ChatRecallTools) > 0 {
		fmt.Fprintf(&b, "- chat_recall: %s (search/read earlier or compacted turns in this session)\n", strings.Join(cap.ChatRecallTools, ", "))
	}
	fmt.Fprintf(&b, "- subagents: %s\n", formatSimpleCapability(cap.SubagentTools, "inactive"))
	if len(cap.MCPServers) > 0 {
		fmt.Fprintf(&b, "- mcp_servers: %s\n", strings.Join(cap.MCPServers, ", "))
	} else {
		b.WriteString("- mcp_servers: none detected\n")
	}
	if len(cap.DiscoveryTools) > 0 {
		fmt.Fprintf(&b, "- tool_discovery: %s\n", strings.Join(cap.DiscoveryTools, ", "))
	}
	if len(cap.Skills) > 0 {
		fmt.Fprintf(&b, "- skills: %s\n", strings.Join(cap.Skills, ", "))
	}
	b.WriteString("</feynman_capabilities>\n\n")

	b.WriteString("Workflow hint: when the user makes a natural-language research request, you may suggest a matching workflow command (`/deepresearch`, `/lit`, `/audit`, `/compare`, `/draft`, `/recipe`, `/replicate`, `/review`, `/summarize`, or `/log`).\n")

	if blockingMode != "" {
		if blockingMode == "plan" || blockingMode == "formal-design" {
			fmt.Fprintf(&b, "Mode guard: `/%s` read-only mode is active; do not start mutating research workflows, write/MCP subagents, or `/skill:docker` and `/skill:preview` until `/%s` exits.\n", blockingMode, blockingMode)
		} else {
			fmt.Fprintf(&b, "Mode guard: `/%s` mode is active; do not start exclusive Feynman workflows until `/%s` exits.\n", blockingMode, blockingMode)
		}
	}

	return b.String()
}

func formatArxivCapability(cap capabilitySnapshot) string {
	var parts []string
	if len(cap.ArxivTools) > 0 {
		label := "fastxiv (" + strings.Join(cap.ArxivTools, ", ") + ")"
		if slices.Contains(cap.ArxivTools, "arxiv_fetch") {
			label += " [arxiv_fetch supports html/text/pdf/source]"
		}
		parts = append(parts, label)
	}
	if cap.HasAlphaXivMCP {
		parts = append(parts, "alphaxiv MCP")
	}
	if slices.Contains(cap.ScholarlyTools, "science_search") {
		parts = append(parts, "science_search (source=arxiv)")
	}
	if len(parts) == 0 {
		return "none active (enable FastXiV in /settings -> Extensions tab, then /reload and /fastxiv enable, or connect alphaxiv MCP via `/feynman alphaxiv-mcp`)"
	}
	return strings.Join(parts, "; ")
}

func formatWebSearchCapability(cap capabilitySnapshot) string {
	var parts []string
	if len(cap.WebSearchTools) > 0 {
		parts = append(parts, strings.Join(cap.WebSearchTools, ", "))
	}
	if cap.HasWebSearchMCP {
		parts = append(parts, "MCP web search")
	}
	if len(parts) == 0 {
		if len(cap.DiscoveryTools) > 0 {
			return "none active directly (check " + strings.Join(cap.DiscoveryTools, "/") + " for web search MCPs)"
		}
		if reason := websearchext.DisableReason(); reason != "" {
			return fmt.Sprintf("disabled (%s; re-enable in /settings, unset MICROPI_WEB_SEARCH, or configure a web search MCP)", reason)
		}
		return "unavailable (enable builtin:websearch or configure a web search MCP)"
	}
	return strings.Join(parts, "; ")
}

func formatURLFetchCapability(cap capabilitySnapshot) string {
	var parts []string
	if len(cap.URLFetchTools) > 0 {
		label := strings.Join(cap.URLFetchTools, ", ")
		if slices.Contains(cap.URLFetchTools, websearchext.FetchToolName) {
			label += " (supports optional query for focused passage extraction)"
		}
		parts = append(parts, label)
	}
	if cap.HasFastCRWMCP {
		parts = append(parts, "fastcrw MCP")
	} else if cap.HasFetchMCP {
		parts = append(parts, "MCP fetcher")
	}
	if len(parts) == 0 {
		return "none active directly (check tool_search/codemode/MCP fetchers or curl fallback)"
	}
	return strings.Join(parts, "; ")
}

func formatDocReadCapability(cap capabilitySnapshot) string {
	var parts []string
	if len(cap.DocReadTools) > 0 {
		label := strings.Join(cap.DocReadTools, ", ")
		var notes []string
		if slices.Contains(cap.DocReadTools, "paper_read") {
			notes = append(notes, "prefer paper_read for structured arXiv sections/math/tables; shares fastxiv HTML/LaTeX/PDF cache")
		}
		if slices.Contains(cap.DocReadTools, "read") && slices.Contains(cap.DocReadTools, "pdf_to_images") {
			notes = append(notes, "use read(path, question) on rendered PDF images (batching multiple pages in one response) to keep main context free of image tokens")
		}
		if len(notes) > 0 {
			label += " (" + strings.Join(notes, "; ") + ")"
		}
		parts = append(parts, label)
	}
	if cap.HasPDFMCP {
		parts = append(parts, "PDF/document MCP")
	}
	if slices.Contains(cap.Skills, "pdf-explore") {
		parts = append(parts, "skill:pdf-explore")
	}
	if len(parts) == 0 {
		return "none active"
	}
	return strings.Join(parts, "; ")
}

func formatListOrFallback(items []string, hasExtra bool, extraLabel, fallback string) string {
	var parts []string
	if len(items) > 0 {
		parts = append(parts, strings.Join(items, ", "))
	}
	if hasExtra {
		parts = append(parts, extraLabel)
	}
	if len(parts) == 0 {
		return fallback
	}
	return strings.Join(parts, "; ")
}

func formatSimpleCapability(items []string, fallback string) string {
	if len(items) == 0 {
		return fallback
	}
	return strings.Join(items, ", ")
}

func (e *feynmanExt) handleBeforeAgentStart(ctx context.Context, _ extension.BeforeAgentStartEvent) (extension.BeforeAgentStartEventResult, error) {
	sess := coding.SessionFromContext(ctx)
	capSnap := buildCapabilitySnapshot(e.pi, sess)
	mode, _ := blockingWorkflowMode(sess)
	content := buildBeforeAgentStartMessage(e.now(), capSnap, mode)
	return extension.BeforeAgentStartEventResult{
		Message: &extension.CustomMessageRef{
			CustomType: feynmanContextCustomType,
			Content:    content,
			Display:    false,
		},
	}, nil
}
