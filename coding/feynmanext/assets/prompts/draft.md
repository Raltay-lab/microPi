Write a paper-style draft for: {{TOPIC}}

Run metadata:
- **Date:** {{DATE}}
- **Slug:** `{{SLUG}}`
- **Scratch directory (out-of-repo):** `{{SCRATCH_DIR}}` (`plans/`, `drafts/`, `notes/`)
- **Workspace deliverable root:** `{{OUTPUT_DIR}}`
- **Canonical deliverable:** `{{DELIVERABLE_PATH}}`

## Tool & Capability Routing

Follow `<feynman_capabilities>` for live tool availability in this session:
- Use active scholarly/reading tools (`arxiv_search`, `arxiv_paper`, `science_search`, `paper_read`, `web_search`, `web_fetch`, `hf_*`, `pdf_info`, `pdf_to_images`, and connected MCPs via `tool_search`/`codemode`) when collecting or verifying source references.
- **Honest anti-bot / CAPTCHA policy:** Never attempt to bypass CAPTCHA or anti-bot gates. If a source cannot be fetched or verified due to an anti-bot gate (`blocked_antibot`) or outage, mark it `Blocked` / `Unverified` and record `Verification: BLOCKED` / `Status: BLOCKED` rather than fabricating citations or results.

## Workflow & Requirements

1. **Outline** — Before writing, outline the draft structure: proposed title, sections, key claims to make, source material to draw from (existing notes/outputs or targeted literature to gather), and a verification log for critical claims, figures, and calculations. Write the outline to `{{SCRATCH_DIR}}/plans/{{SLUG}}.md`. Briefly summarize the outline to the user and continue immediately in the same turn; do not ask for confirmation or wait for a proceed response unless the user explicitly requested outline review.
2. **Draft** — When producing the draft from already-collected research notes, delegate drafting to the strictly offline `feynman-writer` role via `invoke_subagent` (`fork: false`, `wait: true`) so synthesis stays strictly bounded to supplied evidence, writing to `{{SCRATCH_DIR}}/drafts/{{SLUG}}-draft.md`:

```json
{
  "subagents": [
    {
      "type_name": "feynman-writer",
      "role": "Draft paper from notes",
      "fork": false,
      "prompt": "Read {{SCRATCH_DIR}}/plans/{{SLUG}}.md and the supplied research notes. Draft the paper strictly from those sources with no invented data or citations. Write the draft to {{SCRATCH_DIR}}/drafts/{{SLUG}}-draft.md."
    }
  ],
  "wait": true
}
```

   Otherwise, write `{{SCRATCH_DIR}}/drafts/{{SLUG}}-draft.md` yourself directly from verified notes.
   - Include at minimum: Title, Abstract, Problem Statement, Related Work, Method or Synthesis, Evidence or Experiments, Limitations, and Conclusion.
   - Use clean Markdown with LaTeX where equations materially help.
   - Follow strict provenance rules for all results, figures, charts, images, tables, benchmarks, and quantitative comparisons. If evidence is missing, leave a labeled placeholder (`TODO: run experiment`) or proposed experimental plan instead of claiming an outcome.
   - Use Markdown tables for quantitative comparisons and Mermaid diagrams for source-backed architectures and pipelines. Plot only source-backed data, and save any plotting script next to the draft (`{{SCRATCH_DIR}}/drafts/`). Every figure or table must state its provenance.
3. **Pre-Delivery Claim Sweep** — Before citation, sweep `{{SCRATCH_DIR}}/drafts/{{SLUG}}-draft.md` for any claim that sounds stronger than its support. Mark tentative results as tentative and remove unsupported numerics rather than leaving them for verification to catch.
4. **Cite & Verify** — Run `feynman-verifier` via `invoke_subagent` (`fork: true`, `wait: true`) to add inline `[1]`/`[2]` citations, verify every source URL and paper identifier, and confirm every quantitative claim traces to real evidence (for small self-contained drafts with no external multi-file notes, you may verify directly).
5. **Deliver** — Save exactly one polished paper-style draft to `{{DELIVERABLE_PATH}}`, ending with a `Sources` appendix with direct URLs for all primary references. Before stopping, verify on disk that `{{DELIVERABLE_PATH}}` exists.
