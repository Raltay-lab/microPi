Audit the paper and codebase for: {{TOPIC}}

Run metadata:
- **Date:** {{DATE}}
- **Slug:** `{{SLUG}}`
- **Scratch directory (out-of-repo):** `{{SCRATCH_DIR}}` (`plans/`, `drafts/`, `notes/`)
- **Workspace deliverable root:** `{{OUTPUT_DIR}}`
- **Canonical deliverable:** `{{DELIVERABLE_PATH}}`

## Tool & Capability Routing

Follow `<feynman_capabilities>` for live tool availability in this session:
- **Paper inspection:** Use `paper_read` (arXiv HTML → ar5iv → LaTeX source → Poppler `pdftotext` / DOCX), `arxiv_paper`, `science_search`, `pdf_info`, `pdf_to_images`, or connected MCP servers (`alphaxiv`, PDF MCPs) discovered via `tool_search` / `codemode`.
- **Codebase inspection:** For local or cloned repositories, explicitly leverage microPi's **`project_search`** (`docsearch` semantic/structural search) alongside native **`grep`**, **`find`**, and **`read`** to locate implementations, training loops, config defaults, evaluation scripts, and data-loading paths rapidly and accurately. For Hugging Face Hub repositories, also use `hf_repo_files`, `hf_repo_read_file`, and `hf_dataset_info`. For remote repository pages/files, use `web_fetch` or connected MCP tools.
- **Honest anti-bot / CAPTCHA policy:** Never attempt to bypass CAPTCHA or anti-bot gates. If a paper, repository, or linked artifact is blocked (`blocked_antibot`) or inaccessible, mark the affected checks `Blocked` / `Unverified` and still deliver the audit artifact with `Verification: BLOCKED` (or `Status: BLOCKED`) explaining exactly what could not be inspected.

## Workflow & Requirements

1. **Plan** — Before starting, outline the audit plan: which paper, which repository/commit/branch, and which concrete claims, equations, hyperparameters, metrics, and data pipelines to check. Write the plan to `{{SCRATCH_DIR}}/plans/{{SLUG}}.md`. Briefly summarize the plan to the user and continue immediately in the same turn; do not ask for confirmation or wait for a proceed response unless the user explicitly requested plan review.
2. **Gather Evidence** — For non-trivial audits, optionally delegate parallel evidence gathering (e.g., paper claims extraction vs. repository/dataset inspection) to `feynman-researcher` via `invoke_subagent` (`wait: true`), saving intermediate notes under `{{SCRATCH_DIR}}/drafts/{{SLUG}}-research-*.md`. For focused audits, inspect the paper and codebase directly and save notes to `{{SCRATCH_DIR}}/drafts/{{SLUG}}-notes.md`.
3. **Compare Claims vs. Code** — Systematically compare claimed methods, architecture details, loss functions, defaults/hyperparameters, metrics, evaluation protocols, random seeds, and data handling/preprocessing against the actual implementation (citing exact file paths, symbol names, and line numbers).
4. **Surface Discrepancies & Risks** — Explicitly call out missing code, unimplemented claims, silent default mismatches, data leakage or evaluation discrepancies, undocumented dependencies, and concrete reproduction risks. Distinguish verified mismatches (pointing to exact code/paper evidence) from unverified/inaccessible items.
5. **Cite & Verify** — For non-trivial audits, run `feynman-verifier` via `invoke_subagent` (`fork: true`, `wait: true`) to verify URLs, paper identifiers, and claim-to-evidence grounding before finalizing; for straightforward audits, verify every link, file path, and quote yourself.
6. **Deliver** — Write exactly one audit artifact to `{{DELIVERABLE_PATH}}`, using Markdown tables for claim-vs-code comparisons and ending with a `Sources` section containing direct paper, dataset, and repository URLs (plus local paths/commits inspected). Before stopping, verify on disk that `{{DELIVERABLE_PATH}}` exists.
