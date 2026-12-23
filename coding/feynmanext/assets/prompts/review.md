Review this AI/scientific research artifact: {{TOPIC}}

Run metadata:
- **Date:** {{DATE}}
- **Slug:** `{{SLUG}}`
- **Scratch directory (out-of-repo):** `{{SCRATCH_DIR}}` (`plans/`, `drafts/`, `notes/`)
- **Workspace deliverable root:** `{{OUTPUT_DIR}}`
- **Canonical deliverable:** `{{DELIVERABLE_PATH}}`

Do not ask for confirmation. Briefly summarize the review plan to the user and continue immediately in the same turn unless the user explicitly asked to review the plan first.

## Tool & Capability Routing

Follow `<feynman_capabilities>` for live tool availability in this session:
- **Local files / drafts:** Inspect directly with `read` (and `project_search` / `grep` / `find` for linked codebases).
- **arXiv IDs, URLs, DOCX, TeX, and PDFs:** Use `paper_read` (arXiv HTML → ar5iv → LaTeX source → Poppler `pdftotext` / DOCX XML), `pdf_info` (when Poppler `pdfinfo` is available), and `pdf_to_images` + `read(path, question: "...")` (when Poppler `pdftoppm` is available, batching multiple page calls in one response to inspect figures, plots, and dense tables without filling main context with image tokens; omit `question` only for 1–2 pages needing raw visual detail). Use `arxiv_paper`, `science_search`, `hf_*`, `web_fetch`, and connected MCP servers (`alphaxiv`, PDF MCPs, `fastcrw`) discovered via `tool_search` / `codemode` to verify related work, datasets, and linked code.
- **Honest anti-bot / CAPTCHA policy:** Never attempt to bypass CAPTCHA or anti-bot gates. If the artifact or a critical linked resource cannot be parsed or hits an anti-bot gate (`blocked_antibot`), record the exact failure, mark affected checks `Verification: BLOCKED`, and clearly distinguish blocked checks from genuine paper weaknesses.

## Required Artifacts

- Plan (out-of-repo scratch): `{{SCRATCH_DIR}}/plans/{{SLUG}}-review-plan.md`
- Evidence notes (out-of-repo scratch): `{{SCRATCH_DIR}}/drafts/{{SLUG}}-review-evidence.md`
- Final review (workspace deliverable): `{{DELIVERABLE_PATH}}`

## Workflow

1. Write `{{SCRATCH_DIR}}/plans/{{SLUG}}-review-plan.md` with:
   - artifact identifier and source type (arXiv ID, URL, local Markdown/LaTeX/DOCX/PDF file, etc.)
   - review criteria: novelty, empirical rigor, baselines, reproducibility, claims validity, figures/tables, metrics, related work, writing quality
   - verification checks needed for claims, figures, reported metrics, data/code availability, and linked artifacts
2. Continue immediately in the same turn. Do not end after planning.
3. Inspect the artifact thoroughly:
   - For local files, read or parse the file directly.
   - For PDFs, use `pdf_info`, `paper_read`, and (for figures/tables) `pdf_to_images` + `read(path, question: "...")`, or any configured PDF MCP server. If PDF extraction is unavailable or fails, continue from available metadata/abstract/HTML/LaTeX fallbacks, record the failure explicitly, and produce a partial or `Verification: BLOCKED` review artifact.
   - For arXiv IDs or URLs, fetch the paper/source directly (`paper_read`, `arxiv_paper`, `web_fetch`) and record the exact URL.
   - Inspect linked code, datasets (`hf_dataset_info`, `hf_repo_files`, `hf_repo_read_file`), supplemental material, or key citations when reachable and material to the critique.
4. Write evidence notes to `{{SCRATCH_DIR}}/drafts/{{SLUG}}-review-evidence.md` before writing the final review. Include quoted or paraphrased claims, observed methods, reported metrics, baseline comparisons, reproducibility facts, and every inspected file path or URL.
5. Delegate to `feynman-researcher` (for related-work/baseline/code verification) and/or `feynman-reviewer` (`fork: true` for warm KV-cache reuse) via `invoke_subagent` (`wait: true`) only if the artifact is large enough to benefit from delegation. If delegation is unnecessary or unavailable, complete the lead-owned critique directly. Never claim a subagent was spawned unless you actually invoked `invoke_subagent` and consumed its output.
6. Write exactly one final review artifact to `{{DELIVERABLE_PATH}}` containing:
   - `## Summary Assessment`
   - `## Strengths`
   - `## Critical Issues` (`FATAL`)
   - `## Major Issues` (`MAJOR`)
   - `## Minor Issues` (`MINOR`)
   - `## Reproducibility and Verification`
   - `## Inline Annotations` (exact quotes tied to sections, claims, figures, or tables where possible)
   - `## Recommendation` (framed as revision risk and concrete revision plan — never predict venue acceptance)
   - `## Sources` (direct URLs and inspected local paths)
7. If the artifact cannot be parsed or critical evidence is unavailable, still write `{{DELIVERABLE_PATH}}`. Mark affected sections with `Verification: BLOCKED`, explain exactly what failed, and separate blocked checks from substantive paper weaknesses.
8. Before responding, verify on disk that `{{DELIVERABLE_PATH}}` exists. If it does not exist, write it immediately as a blocked review artifact with the failure reason.

Never end with planning-only chat. Never ask what to do next. Never claim the review is complete unless `{{DELIVERABLE_PATH}}` exists on disk.
