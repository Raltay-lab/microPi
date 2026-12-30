Run deep research for: {{TOPIC}}

Run metadata:
- **Date:** {{DATE}}
- **Slug:** `{{SLUG}}`
- **Scratch directory (out-of-repo):** `{{SCRATCH_DIR}}` (`plans/`, `drafts/`, `notes/`)
- **Workspace deliverable root:** `{{OUTPUT_DIR}}`
- **Canonical deliverable:** `{{DELIVERABLE_PATH}}` (or `{{OUTPUT_DIR}}/papers/{{SLUG}}.md` for paper-style drafts)
- **Canonical provenance sidecar:** `{{PROVENANCE_PATH}}` (or sibling `.provenance.md` alongside the deliverable)

## Tool & Capability Routing

Follow `<feynman_capabilities>` for live tool availability in this session:
- Prefer active built-in tools: `arxiv_search`, `arxiv_paper`, `arxiv_related`, `arxiv_fetch`, `science_search`, `paper_read`, `web_search`, `web_fetch`, `hf_dataset_info`, `hf_repo_files`, `hf_repo_read_file`, `pdf_info`, `pdf_to_images`, and `paper_annotate`.
- When needed, discover connected MCP servers (such as `alphaxiv`, `fastcrw`, or `zotero`) or additional tools via `tool_search` / `codemode`.
- **Honest anti-bot / CAPTCHA policy:** Never attempt to bypass CAPTCHA or anti-bot gates. If `web_fetch` or another tool hits a CAPTCHA or anti-bot block (`blocked_antibot`), stop on that route, mark the affected source `Blocked` / `Unverified`, and fall back only to legitimate open scholarly APIs or alternate primary sources.

## Required Artifacts

Keep all intermediate plans, drafts, and notes under `{{SCRATCH_DIR}}` (out-of-repo). Every run must leave these files on disk:
- `{{SCRATCH_DIR}}/plans/{{SLUG}}.md`
- `{{SCRATCH_DIR}}/drafts/{{SLUG}}-draft.md`
- `{{SCRATCH_DIR}}/drafts/{{SLUG}}-cited.md`
- `{{DELIVERABLE_PATH}}` (or `{{OUTPUT_DIR}}/papers/{{SLUG}}.md` for paper-style drafts)
- `{{PROVENANCE_PATH}}` (sibling `.provenance.md` alongside the final deliverable)

Do not create placeholder drafts, final outputs, or provenance files before their stage. If any capability fails, continue in degraded mode and still write a blocked or partial final output and provenance sidecar. Never end with chat-only output or with only an explanation in chat. Use `Verification: BLOCKED` (or `Status: BLOCKED`) when verification could not be completed due to tool, network, or anti-bot failures.

## Step 1: Plan

Create `{{SCRATCH_DIR}}/plans/{{SLUG}}.md` immediately. The plan must include:
- Key questions
- Evidence needed
- Scale decision
- Task ledger
- Verification log
- Decision log

Make the scale decision before assigning owners in the plan. If the topic is a narrow "what is X" explainer, the plan must use lead-owned direct search tasks only; do not allocate researcher subagents in the task ledger.

After writing the plan, summarize it in a few lines and continue immediately in the same turn with the next tool call; never end a turn with a message that only announces what you will do next. Stop for confirmation only when the user explicitly asked to review the plan first; then ask `Proceed with this deep research plan? Reply "yes" to continue, or tell me what to change.`, and if they request changes, update `{{SCRATCH_DIR}}/plans/{{SLUG}}.md` before asking again.

## Step 2: Scale

Use direct search for:
- Single fact or narrow question, including "what is X" explainers
- Work you can answer with 3–10 tool calls

For "what is X" explainer topics, you MUST NOT spawn researcher subagents unless the user explicitly asks for comprehensive coverage, current landscape, benchmarks, or production deployment. Do not inflate a simple explainer into a multi-agent survey.

Use subagents only when decomposition clearly helps:
- Direct comparison of 2–3 items: 2 `feynman-researcher` subagents
- Broad survey or multi-faceted topic: 3–4 `feynman-researcher` subagents
- Complex multi-domain research: 4–6 `feynman-researcher` subagents

## Step 3: Gather Evidence

Prefer abstracts, HTML pages, official docs, arXiv HTML/LaTeX (`paper_read`), and paper metadata (`arxiv_paper`, `science_search`). Read full text only for the few papers the conclusions depend on.

If direct search was chosen:
- Skip researcher spawning entirely.
- Search and fetch sources yourself using active `<feynman_capabilities>` tools.
- Use multiple search terms and angles before drafting. Minimum: 3 distinct queries for direct-mode research, covering definition/history, mechanism/formula, and current usage/comparison when relevant.
- Record the exact search terms used and write structured evidence notes to `{{SCRATCH_DIR}}/drafts/{{SLUG}}-research-direct.md`.
- Continue to synthesis.

If subagents were chosen:
- Write a concise per-researcher brief first, such as `{{SCRATCH_DIR}}/plans/{{SLUG}}-T1.md`, `{{SCRATCH_DIR}}/plans/{{SLUG}}-T2.md`, etc.
- Launch `feynman-researcher` subagents in parallel with microPi's native `invoke_subagent` tool (`wait: true`, or omit `wait` and track progress via `wait` / `alt+j` Job Hub):

```json
{
  "subagents": [
    {
      "type_name": "feynman-researcher",
      "role": "Web & primary docs",
      "prompt": "Read {{SCRATCH_DIR}}/plans/{{SLUG}}-T1.md and write evidence notes to {{SCRATCH_DIR}}/drafts/{{SLUG}}-research-web.md."
    },
    {
      "type_name": "feynman-researcher",
      "role": "Scholarly literature",
      "prompt": "Read {{SCRATCH_DIR}}/plans/{{SLUG}}-T2.md and write evidence notes to {{SCRATCH_DIR}}/drafts/{{SLUG}}-research-papers.md."
    }
  ],
  "wait": true
}
```

- Keep each subagent prompt concise and point it to its brief file and exact output path under `{{SCRATCH_DIR}}/drafts/`.
- Prefer broad guidance such as "use scholarly paper search (`arxiv_search`/`science_search`/`paper_read`) and web search (`web_search`/`web_fetch` or connected MCPs)"; if a PDF or URL cannot be read or hits an anti-bot gate, the researcher must continue from metadata, abstracts, and alternate open sources and mark the blocked route as `Blocked`.
- Inspect every returned subagent result and verify each expected research file on disk before synthesis. Do not assume every output exists. After evidence gathering, update `{{SCRATCH_DIR}}/plans/{{SLUG}}.md` (task ledger and verification log). If research failed or was partially blocked, record exactly what failed and proceed with a blocked or partial draft.

## Step 4: Draft

Write the report yourself. Do not delegate synthesis.

Save to `{{SCRATCH_DIR}}/drafts/{{SLUG}}-draft.md`.

Include:
- Executive summary
- Findings organized by question/theme
- Evidence-backed caveats and disagreements
- Open questions
- Markdown tables for quantitative comparisons, Mermaid diagrams only when source-backed, and LaTeX where equations clarify the argument
- No invented sources, results, figures, benchmarks, images, charts, or tables

Before citation, sweep the draft:
- Every critical claim, number, figure, table, or benchmark must map to a source URL, research note, raw artifact path, or command/script output.
- Remove or downgrade unsupported claims.
- Mark inferences explicitly as inferences.

## Step 5: Cite

If direct search (no researcher subagents) was chosen:
- Perform citation yourself.
- Verify reachable HTML/doc/paper URLs with available fetch/search tools (`web_fetch`, `paper_read`, `science_search`, `arxiv_paper`).
- Check cited paper DOIs for retraction/correction notices via `science_search` (`source="crossref"` and `source="openalex"`), removing or flagging affected claims rather than citing retracted papers as support.
- Write `{{SCRATCH_DIR}}/drafts/{{SLUG}}-cited.md` with inline `[1]`/`[2]` citations and a unified numbered `Sources` section.
- Do not spawn `feynman-verifier` for simple direct-search runs.

If researcher subagents were used, run `feynman-verifier` in structured judge mode (`verdict: true`) after the draft exists. This step is mandatory and MUST complete with a `pass` verdict before `feynman-reviewer` runs. Do not run `feynman-verifier` and `feynman-reviewer` in the same parallel `invoke_subagent` call:

```json
{
  "subagents": [
    {
      "type_name": "feynman-verifier",
      "role": "Cite & verify sources",
      "fork": true,
      "verdict": true,
      "prompt": "Add inline citations to {{SCRATCH_DIR}}/drafts/{{SLUG}}-draft.md using the research files in {{SCRATCH_DIR}}/drafts/ as source material. Verify every URL and cross-check paper identifiers against two indexes. Never bypass CAPTCHA/anti-bot gates; mark blocked sources Blocked/Unverified. Write the complete cited brief to {{SCRATCH_DIR}}/drafts/{{SLUG}}-cited.md, then record your structured pass/fail verdict."
    }
  ],
  "wait": true
}
```

Wait for `feynman-verifier` to record `verdict: "pass"` and verify on disk that `{{SCRATCH_DIR}}/drafts/{{SLUG}}-cited.md` exists before proceeding. If it records `verdict: "fail"`, address its findings and re-run `feynman-verifier` with `verdict: true`.

## Step 6: Review

If direct search (no researcher subagents) was chosen:
- Review the cited draft yourself.
- Write `{{SCRATCH_DIR}}/drafts/{{SLUG}}-verification.md` with `FATAL` / `MAJOR` / `MINOR` findings and the checks performed.
- Fix `FATAL` issues before delivery.
- Do not spawn `feynman-reviewer` for simple direct-search runs.

If researcher subagents were used, only after `{{SCRATCH_DIR}}/drafts/{{SLUG}}-cited.md` exists, run `feynman-reviewer` against it in structured judge mode (`fork: true`, `verdict: true`):

```json
{
  "subagents": [
    {
      "type_name": "feynman-reviewer",
      "role": "Verify cited brief",
      "fork": true,
      "verdict": true,
      "prompt": "Verify {{SCRATCH_DIR}}/drafts/{{SLUG}}-cited.md against its evidence in {{SCRATCH_DIR}}/drafts/. Flag unsupported claims, logical gaps, single-source critical claims, zombie sections, and overstated confidence (FATAL / MAJOR / MINOR). This is an evidence-integrity verification pass, not a venue peer review. Write your verification report to {{SCRATCH_DIR}}/drafts/{{SLUG}}-verification.md (omitting any prose Verdict heading), then record your structured pass/fail verdict."
    }
  ],
  "wait": true
}
```

Inspect `{{SCRATCH_DIR}}/drafts/{{SLUG}}-verification.md` and the structured verdict before proceeding. If `feynman-reviewer` records `verdict: "fail"` (any `FATAL` or `MAJOR` integrity blockers), fix the blocking findings and re-run `feynman-reviewer` with `verdict: true` until `pass` (also re-run `feynman-verifier` with `verdict: true` if your edits introduce new citations or factual claims). Note remaining non-blocking caveats in `Open Questions` and accept `MINOR` issues.

When applying reviewer fixes, do not issue one giant `edit` call with many replacements. Use small localized edits only for 1–3 simple corrections. For section rewrites, table rewrites, or more than 3 substantive fixes, read the cited draft and write a corrected full file to `{{SCRATCH_DIR}}/drafts/{{SLUG}}-revised.md` instead.

The final candidate is `{{SCRATCH_DIR}}/drafts/{{SLUG}}-revised.md` if it exists; otherwise it is `{{SCRATCH_DIR}}/drafts/{{SLUG}}-cited.md`.

## Step 7: Deliver

Write the final candidate to `{{DELIVERABLE_PATH}}` (or `{{OUTPUT_DIR}}/papers/{{SLUG}}.md` for paper-style drafts).

Write the provenance sidecar alongside it at `{{PROVENANCE_PATH}}`:

```markdown
# Provenance: {{TOPIC}}

- **Date:** {{DATE}}
- **Rounds:** [number of research rounds]
- **Sources consulted:** [count and/or list]
- **Sources accepted:** [count and/or list]
- **Sources rejected / blocked:** [dead, unverifiable, anti-bot blocked, or removed]
- **Verification:** [PASS / PASS WITH NOTES / BLOCKED]
- **Plan:** {{SCRATCH_DIR}}/plans/{{SLUG}}.md
- **Research files:** [files used under {{SCRATCH_DIR}}/drafts/]
```

Before responding, verify on disk that both `{{DELIVERABLE_PATH}}` and `{{PROVENANCE_PATH}}` exist. If verification could not be completed due to tool, network, or anti-bot failures, record `Verification: BLOCKED` in both the deliverable and provenance sidecar and list the missing checks explicitly.

Keep the final chat response concise: cite the final deliverable path, provenance path, key takeaways, and any blocked checks.
