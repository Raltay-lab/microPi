Design a replication plan for: {{TOPIC}}

Run metadata:
- **Date:** {{DATE}}
- **Slug:** `{{SLUG}}`
- **Scratch directory (out-of-repo):** `{{SCRATCH_DIR}}` (`plans/`, `drafts/`, `notes/`)
- **Workspace deliverable root:** `{{OUTPUT_DIR}}`
- **Replication report / plan path (when written):** `{{DELIVERABLE_PATH}}`
- **Workspace experiments root (when executing):** `{{OUTPUT_DIR}}/experiments/{{SLUG}}/`
- **Durable research log:** `{{OUTPUT_DIR}}/notes/research-log.md` (keep all research logs here; never modify repository release changelogs)

## Tool & Capability Routing

Follow `<feynman_capabilities>` for live tool availability in this session:
- Use active `paper_read`, `arxiv_paper`, `arxiv_fetch`, `science_search`, `hf_dataset_info`, `hf_repo_files`, `hf_repo_read_file`, `web_search`, `web_fetch`, `pdf_info`, `pdf_to_images`, and connected MCPs (`alphaxiv`, `fastcrw`, etc.) via `tool_search` / `codemode` to extract exact experimental setups.
- **Honest anti-bot / CAPTCHA policy:** Never attempt to bypass CAPTCHA or anti-bot gates. Mark blocked sources or gated datasets `Blocked` / `Unverified` explicitly in the plan.

## Workflow

1. **Extract** — Use `feynman-researcher` via `invoke_subagent` (`wait: true`) (or inspect directly for a single local artifact) to pull exact implementation details from the target paper and any linked code/datasets. If `{{OUTPUT_DIR}}/notes/research-log.md` already exists, read its most recent relevant entries before planning or resuming.

2. **Recipe Pass** — For ML training, fine-tuning, benchmark, or dataset-heavy targets, perform recipe extraction before execution planning. Link each claimed result to the exact dataset, method, hyperparameters, compute assumptions, metric, and code path that produced it. Validate dataset availability and schema (`hf_dataset_info`, `hf_repo_files`, `hf_repo_read_file`) when possible and mark unchecked details as `unverified` instead of assuming they are usable.

3. **Plan** — Write a concrete replication plan to `{{SCRATCH_DIR}}/plans/{{SLUG}}-replication.md` specifying required code, datasets, metrics, compute/dependencies, and environment. Be explicit about what is `verified`, what is `inferred`, what is still `missing`/`blocked`, and which concrete checks or test oracles determine whether the replication succeeded.

4. **Environment Selection (MANDATORY PAUSE BEFORE EXECUTION)** — Before installing packages, downloading large assets, or running any experiment code, ask the user where to execute using the **`ask_question`** tool (falling back to plain chat only if `ask_question` is unavailable):
   - **Local** — run in the current working directory
   - **Virtual environment** — create an isolated `venv` / `conda` environment first
   - **Docker** — run experiment code inside an isolated Docker container (pair with `/skill:docker` when selected)
   - **Remote SSH (`/remote`)** — run on a remote GPU/CPU host using microPi's native `/remote` SSH execution
   - **Modal** — only if the `modal` CLI is installed and configured: write a Modal-decorated Python script and run it with `modal run <script.py>` (best for burst GPU jobs without persistent state)
   - **RunPod** — only if `runpodctl` is installed and `RUNPOD_API_KEY` is set: provision a GPU pod, run via SSH, transfer files with `runpodctl`, and stop the pod when finished
   - **Plan only** — save the replication plan to `{{DELIVERABLE_PATH}}` without executing

   **HARD RULE:** Do NOT install packages, run training, or execute experiments until the user explicitly confirms an execution environment.

5. **Execute** — Only after the user chooses an execution environment:
   - If **Docker** was selected, follow `/skill:docker` to run safely inside an isolated container while keeping microPi on the host.
   - If **Remote SSH** was selected, run through microPi's `/remote` session/host workflow.
   - For long-running setup, download, training, or evaluation commands, launch background bash jobs and track them via microPi's `wait` tool and `alt+j` Job Hub rather than blocking blindly.
   - Save notes, scripts, configs, raw outputs, and results to disk in a reproducible layout under `{{OUTPUT_DIR}}/experiments/{{SLUG}}/`.
   - Never call the outcome `replicated` unless the planned checks and test oracles actually passed and you can point to the exact command outputs and files.

6. **Log** — For multi-step or resumable replication work, append concise timestamped (`{{DATE}}`) entries to `{{OUTPUT_DIR}}/notes/research-log.md` after meaningful progress, failed attempts, major verification outcomes, and before stopping. Record the active objective, what changed, what was checked, and the next step. Keep research logs strictly inside `{{OUTPUT_DIR}}/notes/research-log.md` rather than repository release changelogs.

7. **Report** — Write or update `{{DELIVERABLE_PATH}}` (whether plan-only or executed) summarizing verified vs. inferred details, environment used, exact commands/results (or `Status: BLOCKED` if blocked), and end with a `Sources` section containing direct paper, dataset, documentation, and repository URLs.
