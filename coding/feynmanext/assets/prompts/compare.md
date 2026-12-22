Compare sources for: {{TOPIC}}

Run metadata:
- **Date:** {{DATE}}
- **Slug:** `{{SLUG}}`
- **Scratch directory (out-of-repo):** `{{SCRATCH_DIR}}` (`plans/`, `drafts/`, `notes/`)
- **Workspace deliverable root:** `{{OUTPUT_DIR}}`
- **Canonical deliverable:** `{{DELIVERABLE_PATH}}`

## Tool & Capability Routing

Follow `<feynman_capabilities>` for live tool availability in this session:
- Prefer active scholarly and web tools: `arxiv_search`, `arxiv_paper`, `arxiv_related`, `science_search`, `paper_read`, `web_search`, `web_fetch`, `hf_dataset_info`, `hf_repo_files`, `hf_repo_read_file`, `pdf_info`, and `pdf_to_images`.
- Discover additional connected MCP servers (such as `alphaxiv`, `fastcrw`, or `zotero`) via `tool_search` / `codemode` when relevant.
- **Honest anti-bot / CAPTCHA policy:** Never attempt to bypass CAPTCHA or anti-bot gates. If a source returns an anti-bot/CAPTCHA block (`blocked_antibot`), mark that source `Blocked` / `Unverified` in the matrix rather than guessing its claims; record `Verification: BLOCKED` / `Status: BLOCKED` if critical comparisons could not be verified.

## Workflow & Requirements

1. **Plan** — Before starting, outline the comparison plan: which sources to compare, which evaluation dimensions matter, and the expected output structure. Write the plan to `{{SCRATCH_DIR}}/plans/{{SLUG}}.md`. Briefly summarize the plan to the user and continue immediately in the same turn; do not ask for confirmation or wait for a proceed response unless the user explicitly requested plan review.
2. **Gather Evidence** — When the comparison set is broad, launch parallel `feynman-researcher` subagents via `invoke_subagent` (`wait: true`) to gather structured source notes into `{{SCRATCH_DIR}}/drafts/{{SLUG}}-research-*.md`. For narrow comparisons, gather sources directly into `{{SCRATCH_DIR}}/drafts/{{SLUG}}-notes.md`.
3. **Synthesize Matrix** — Write a draft comparison to `{{SCRATCH_DIR}}/drafts/{{SLUG}}-draft.md`:
   - Build a source-grounded comparison matrix covering: `Source | Key Claim | Evidence Type | Caveats | Confidence`.
   - Use Markdown tables for quantitative metrics (never invent or extrapolate missing numbers; mark missing entries explicitly).
   - Use Mermaid diagrams for method or architecture comparisons when the structure is source-supported.
   - Distinguish agreement, disagreement, and uncertainty clearly.
4. **Cite & Verify** — For non-trivial comparisons, run `feynman-verifier` via `invoke_subagent` (`fork: true`, `wait: true`) to verify every URL and paper identifier, anchor inline `[1]`/`[2]` citations, and check that claims match source wording. For focused direct comparisons, verify all URLs and claims yourself.
5. **Deliver** — Save exactly one final comparison artifact to `{{DELIVERABLE_PATH}}`, ending with a unified numbered `Sources` section containing direct URLs for every source used. Before stopping, verify on disk that `{{DELIVERABLE_PATH}}` exists.
