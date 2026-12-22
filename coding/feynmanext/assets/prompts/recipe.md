Find implementable ML training recipes for: {{TOPIC}}

Run metadata:
- **Date:** {{DATE}}
- **Slug:** `{{SLUG}}`
- **Scratch directory (out-of-repo):** `{{SCRATCH_DIR}}` (`plans/`, `drafts/`, `notes/`)
- **Workspace deliverable root:** `{{OUTPUT_DIR}}`
- **Canonical deliverable:** `{{DELIVERABLE_PATH}}`
- **Canonical provenance sidecar:** `{{PROVENANCE_PATH}}`

## Tool & Capability Routing

Follow `<feynman_capabilities>` for live tool availability in this session:
- Prefer active scholarly, web, and Hugging Face tools: `arxiv_search`, `arxiv_paper`, `arxiv_related`, `arxiv_fetch`, `science_search`, `paper_read`, `web_search`, `web_fetch`, `hf_dataset_info`, `hf_repo_files`, `hf_repo_read_file`, `pdf_info`, and `pdf_to_images`.
- Discover connected MCP servers (such as `alphaxiv`, `fastcrw`, or `zotero`) via `tool_search` / `codemode` when helpful.
- **Honest anti-bot / CAPTCHA policy:** Never attempt to bypass CAPTCHA or anti-bot gates. If a page, dataset card, or repo returns an anti-bot block (`blocked_antibot`), mark that source `blocked` / `unverified` and do not guess missing hyperparameters or schemas.

## Required Artifacts

Keep all intermediate plans and drafts under `{{SCRATCH_DIR}}` (out-of-repo):
- `{{SCRATCH_DIR}}/plans/{{SLUG}}-recipe.md`
- `{{SCRATCH_DIR}}/drafts/{{SLUG}}-recipe-research.md`
- `{{DELIVERABLE_PATH}}`
- `{{PROVENANCE_PATH}}`

## Workflow

1. **Plan** — Write `{{SCRATCH_DIR}}/plans/{{SLUG}}-recipe.md` with the target task, benchmark or desired behavior, candidate source types, feasibility constraints, scale decision (direct vs. multi-agent), and a task ledger. Briefly summarize the plan and continue automatically in the same turn unless the user explicitly requested plan review.

2. **Research** — Use parallel `feynman-researcher` subagents via `invoke_subagent` (`wait: true`) in ML recipe mode when the task benefits from a broad paper, dataset, and codebase sweep (writing notes to `{{SCRATCH_DIR}}/drafts/{{SLUG}}-research-*.md`). For narrow tasks, gather evidence directly. Research must start from evidence of results, not from example scripts alone.

3. **Recipe Extraction** — For each promising approach, link the observed result to the exact recipe that produced it. A complete entry captures: paper or report URL, benchmark and exact result, dataset, training method, key hyperparameters, compute assumptions, implementation code path, and current official docs.

4. **Dataset Validation** — Check whether each dataset is available, what splits and columns it exposes, license/gating constraints, and whether the format matches the method. Use `hf_dataset_info` for Hugging Face datasets when available. If schema or availability was not directly checked, mark it `unverified`; never imply it is usable.

5. **Implementation Grounding** — Find working code or official docs for the chosen training path. Use `hf_repo_files` and `hf_repo_read_file` for relevant Hugging Face Hub repositories, and inspect official training docs/code via `web_fetch` or `paper_read`. Record exact file paths, function names, class names, and command patterns when available.

6. **Synthesis** — Write `{{SCRATCH_DIR}}/drafts/{{SLUG}}-recipe-research.md` first, then prepare the ranked brief draft in `{{SCRATCH_DIR}}/drafts/{{SLUG}}-draft.md`.

7. **Verification** —
   - For the #1 ranked recipe (and all critical claims), verify key source URLs, paper identifiers, dataset availability, and code paths before final delivery. If a source, dataset, or code path cannot be checked, retain it only with an explicit `blocked` or `unverified` label.
   - When multi-agent research (`feynman-researcher`) was used, run sequential verification in structured judge mode before delivery:
     1. Spawn `feynman-verifier` via `invoke_subagent` (`fork: true`, `verdict: true`, `wait: true`) to anchor inline `[1]`/`[2]` citations, verify every URL/paper/dataset/code reference, write `{{SCRATCH_DIR}}/drafts/{{SLUG}}-cited.md`, and record a structured `pass`/`fail` verdict. Fix findings and re-run with `verdict: true` if it records `fail`.
     2. Only after `{{SCRATCH_DIR}}/drafts/{{SLUG}}-cited.md` exists and `feynman-verifier` passed, spawn `feynman-reviewer` via `invoke_subagent` (`fork: true`, `verdict: true`, `wait: true`) as an evidence-integrity verification pass checking recipe grounding, hyperparameter/dataset mismatches, and overstated claims, writing `{{SCRATCH_DIR}}/drafts/{{SLUG}}-verification.md` (omitting any prose `## Verdict` heading) and recording a structured `pass`/`fail` verdict. If it records `fail` (`FATAL`/`MAJOR` blockers), fix them and re-run `feynman-reviewer` with `verdict: true` until `pass` (also re-run `feynman-verifier` with `verdict: true` if edits introduce new citations or claims).
   - For narrow direct-search runs, perform URL, dataset, code, and integrity verification yourself.
   - If verification cannot be completed due to tool, network, or anti-bot failures, record `Verification: BLOCKED` in both `{{DELIVERABLE_PATH}}` and `{{PROVENANCE_PATH}}` and list the blocked checks explicitly.

8. **Deliver & Provenance** — Promote the verified ranked brief to `{{DELIVERABLE_PATH}}` and write `{{PROVENANCE_PATH}}` with date (`{{DATE}}`), sources consulted vs. accepted vs. rejected/blocked, verification status (`PASS` / `PASS WITH NOTES` / `BLOCKED`), plan path (`{{SCRATCH_DIR}}/plans/{{SLUG}}-recipe.md`), and intermediate artifact paths. Before responding, verify on disk that both `{{DELIVERABLE_PATH}}` and `{{PROVENANCE_PATH}}` exist.

## Required Final Shape

The final brief at `{{DELIVERABLE_PATH}}` must include:
- **Recommendation:** the one recipe to try first and why.
- **Ranked recipe table:** one row per candidate with paper/source, result, dataset, method, hyperparameters, compute, code/docs, and verification status (`verified` / `unverified` / `blocked` / `inferred`).
- **Dataset notes:** schema, splits, size, and license/access constraints when checked.
- **Implementation plan:** minimal concrete steps to run the top recipe.
- **Known gaps:** missing code, inaccessible data, unclear hyperparameters, or benchmark mismatches.
- **Sources:** direct URLs for every paper, repo, dataset, and doc page used.

Do not claim a method is state of the art, replicated, or production-ready unless the underlying checks prove it. Use `verified`, `unverified`, `blocked`, and `inferred` precisely.
