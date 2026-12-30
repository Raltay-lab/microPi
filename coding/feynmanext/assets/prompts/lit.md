Investigate the following topic, lab, PI, or author as a literature review: {{TOPIC}}

Run metadata:
- **Date:** {{DATE}}
- **Slug:** `{{SLUG}}`
- **Scratch directory (out-of-repo):** `{{SCRATCH_DIR}}` (`plans/`, `drafts/`, `notes/`)
- **Workspace deliverable root:** `{{OUTPUT_DIR}}`
- **Canonical deliverable:** `{{DELIVERABLE_PATH}}`
- **Canonical provenance sidecar:** `{{PROVENANCE_PATH}}`

## Tool & Capability Routing

Follow `<feynman_capabilities>` for live tool availability in this session:
- Prefer active scholarly and paper tools: `arxiv_search`, `arxiv_paper`, `arxiv_related`, `arxiv_fetch`, `science_search` (`openalex`, `semanticscholar`, `arxiv`, `pubmed`, `europepmc`, `biorxiv`, `medrxiv`, `crossref`), `paper_read`, `pdf_info`, `pdf_to_images`, `paper_annotate`, `web_search`, `web_fetch`, and `hf_*`.
- Discover connected MCP servers (such as `alphaxiv`, `fastcrw`, or `zotero`) via `tool_search` / `codemode` when helpful.
- **Honest anti-bot / CAPTCHA policy:** Never attempt to bypass CAPTCHA or anti-bot gates. If a page or source returns a CAPTCHA/anti-bot block (`blocked_antibot`), stop on that route, mark the source `Blocked` / `Unverified`, and continue using open scholarly metadata/APIs. If critical verification cannot complete, mark `Verification: BLOCKED` in the deliverable and provenance sidecar.

## Workflow

1. **Plan** — Outline the scope: key questions, source types to search (papers, web, repos), time period, expected sections, scale decision (direct vs. multi-agent), and a small task ledger plus verification log. When the input appears to name a lab, PI, author, institution lab page, or author profile, run the review as a **publication-corpus review**: resolve the lab/author identity first, collect the reachable publication list, then map the research trajectory across that corpus. Write the plan to `{{SCRATCH_DIR}}/plans/{{SLUG}}.md`. Briefly summarize the plan to the user and continue immediately in the same turn with the next tool call; never end a turn with a message that only announces what you will do next. Do not ask for confirmation or wait for a proceed response unless the user explicitly requested plan review.
   - When updating the plan ledger later, keep edits small and valid; for larger updates, rewrite the corrected plan file cleanly and continue to artifact/provenance verification.

2. **Gather** — Use `feynman-researcher` subagents when the sweep is wide enough to benefit from delegated paper triage before synthesis. For narrow topics, search directly and write notes to `{{SCRATCH_DIR}}/drafts/{{SLUG}}-research-direct.md`. Researcher outputs go to `{{SCRATCH_DIR}}/drafts/{{SLUG}}-research-*.md`.
   - For **publication-corpus reviews**, the lead agent owns identity resolution and writes `{{OUTPUT_DIR}}/notes/{{SLUG}}-publications.md` with reachable titles, years, venues, URLs/DOIs/arXiv IDs, and explicit corpus gaps before delegating trajectory synthesis.
   - Prefer lab publication pages, author profiles (e.g., OpenAlex author/works queries via `science_search`), arXiv/OpenReview/Semantic Scholar records, and paper search results that expose stable source URLs.
   - Do not silently skip assigned questions; mark each `done`, `blocked`, or `superseded`.
   - For parallel researchers, invoke `feynman-researcher` directly with microPi's native `invoke_subagent` (`wait: true`, or track via `wait` / `alt+j` Job Hub):

```json
{
  "subagents": [
    {
      "type_name": "feynman-researcher",
      "role": "Foundational literature",
      "prompt": "Read {{SCRATCH_DIR}}/plans/{{SLUG}}.md and gather foundational papers and citation lineages. Write structured evidence notes to {{SCRATCH_DIR}}/drafts/{{SLUG}}-research-foundations.md."
    },
    {
      "type_name": "feynman-researcher",
      "role": "Recent literature",
      "prompt": "Read {{SCRATCH_DIR}}/plans/{{SLUG}}.md and gather recent papers, benchmarks, and critiques. Write structured evidence notes to {{SCRATCH_DIR}}/drafts/{{SLUG}}-research-recent.md."
    }
  ],
  "wait": true
}
```

3. **Synthesize** — Write the draft to `{{SCRATCH_DIR}}/drafts/{{SLUG}}-draft.md`. Separate consensus, disagreements, and open questions. For publication-corpus reviews, also identify 3–5 research trajectories and the 3–5 papers that most changed the corpus direction; rank them by contrastive originality, methodology strength, and relationship to prior art rather than by author prestige alone. When useful, propose concrete next experiments or follow-up reading. Use Markdown tables for quantitative comparisons and Mermaid diagrams for taxonomies, method pipelines, or lab trajectory maps when the structure is source-supported and informs the reader's research decision. Keep the output to research evidence, source coverage, and next research decisions; do not create non-research operational artifacts from a literature review run.

4. **Cite** — For multi-agent runs, spawn `feynman-verifier` in structured judge mode (`fork: true`, `verdict: true`, `wait: true`) to add inline `[1]`/`[2]` citations, verify every source URL, cross-check paper identifiers against two scholarly indexes, and write `{{SCRATCH_DIR}}/drafts/{{SLUG}}-cited.md`:

```json
{
  "subagents": [
    {
      "type_name": "feynman-verifier",
      "role": "Cite & verify literature",
      "fork": true,
      "verdict": true,
      "prompt": "Add inline citations to {{SCRATCH_DIR}}/drafts/{{SLUG}}-draft.md using {{SCRATCH_DIR}}/drafts/{{SLUG}}-research-*.md. Verify every URL and cross-check paper DOIs/arXiv IDs across two scholarly indexes. Mark anti-bot blocked sources Blocked/Unverified. Write the cited review to {{SCRATCH_DIR}}/drafts/{{SLUG}}-cited.md, then record your structured pass/fail verdict."
    }
  ],
  "wait": true
}
```

   If `feynman-verifier` records `verdict: "fail"`, resolve its findings and re-run with `verdict: true`. For narrow direct-search runs, verify URLs and identifiers yourself, check cited DOIs for retraction/correction notices via `science_search` (`source="crossref"` and `source="openalex"`), and write `{{SCRATCH_DIR}}/drafts/{{SLUG}}-cited.md`.

5. **Verify** — Only after `{{SCRATCH_DIR}}/drafts/{{SLUG}}-cited.md` exists and `feynman-verifier` passed, for multi-agent runs spawn `feynman-reviewer` in structured judge mode (`fork: true`, `verdict: true`, `wait: true`) as an evidence-integrity pass to check the cited draft for unsupported claims, logical gaps, zombie sections, and single-source critical findings, writing `{{SCRATCH_DIR}}/drafts/{{SLUG}}-verification.md` (omitting any prose `## Verdict` heading) and recording a structured `pass`/`fail` verdict. For narrow direct-search runs, perform this verification pass yourself. If `feynman-reviewer` records `verdict: "fail"` (`FATAL`/`MAJOR` integrity blockers), fix them before delivering (writing `{{SCRATCH_DIR}}/drafts/{{SLUG}}-revised.md` if >3 substantive fixes are needed) and re-run `feynman-reviewer` with `verdict: true` until `pass` (also re-run `feynman-verifier` with `verdict: true` if post-review edits add new citations or factual claims). Accept `MINOR` notes.

6. **Deliver** — Save the final literature review to `{{DELIVERABLE_PATH}}`. Write a provenance record alongside it at `{{PROVENANCE_PATH}}` listing: date (`{{DATE}}`), sources consulted vs. accepted vs. rejected/blocked, verification status (`PASS` / `PASS WITH NOTES` / `BLOCKED`), plan path (`{{SCRATCH_DIR}}/plans/{{SLUG}}.md`), and intermediate research files used; for publication-corpus reviews, include `{{OUTPUT_DIR}}/notes/{{SLUG}}-publications.md` and unresolved corpus gaps. Before you stop, verify on disk that both `{{DELIVERABLE_PATH}}` and `{{PROVENANCE_PATH}}` exist; do not stop at an intermediate cited draft alone.
