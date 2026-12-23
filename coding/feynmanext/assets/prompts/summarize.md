Summarize the following research source: {{TOPIC}}

Run metadata:
- **Date:** {{DATE}}
- **Slug:** `{{SLUG}}`
- **Scratch directory (out-of-repo):** `{{SCRATCH_DIR}}` (`notes/` for raw dumps, chunk files, and checkpoint notes)
- **Workspace deliverable root:** `{{OUTPUT_DIR}}`
- **Canonical deliverable:** `{{DELIVERABLE_PATH}}`

## Why This Uses the RLM Pattern

Standard summarization injects the full document into context. Above ~15k tokens, early content degrades as the window fills (context rot). This workflow keeps the document on disk under `{{SCRATCH_DIR}}/notes/` as an external variable and reads only bounded windows — so context pressure is proportional to the window size, not the document size.

Tier 1 (below `{{TIER1_THRESHOLD}}` characters) is a deliberate exception: direct injection is safe for short inputs and windowed reading would add unnecessary friction.

## Runtime Knobs (Validated Context-Window Controls)

Resolved parameters for this run:
- `--window-size`: `{{WINDOW_SIZE}}` chars
- `--overlap`: `{{OVERLAP}}` chars
- `--tier1-threshold`: `{{TIER1_THRESHOLD}}` chars
- `--tier2-threshold`: `{{TIER2_THRESHOLD}}` chars

Rules:
- Ensure `{{WINDOW_SIZE}} > {{OVERLAP}}` and `{{TIER1_THRESHOLD}} < {{TIER2_THRESHOLD}}`; if invalid, stop and report a clear configuration error.
- Log resolved values once per run: `[summarize] config window={{WINDOW_SIZE}} overlap={{OVERLAP}} tier1={{TIER1_THRESHOLD}} tier2={{TIER2_THRESHOLD}}`.

---

## Step 1 — Fetch, Validate, Measure

Run all guards before any tier logic. Keep all intermediate raw/chunk/note files inside `{{SCRATCH_DIR}}/notes/` so the workspace stays clean.

- **GitHub repo root URL** (`https://github.com/owner/repo` — exactly 4 slashes): fetch the raw README instead. Try `https://raw.githubusercontent.com/{owner}/{repo}/main/README.md`, then `/master/README.md`.
- **Remote web URL**: use `web_fetch` (with `max_chars: 24000`) and write to `{{SCRATCH_DIR}}/notes/{{SLUG}}-raw.txt`, or for pages >24k chars fetch directly to disk with `curl -sL -o "{{SCRATCH_DIR}}/notes/{{SLUG}}-raw.txt" <url>` so full text stays on disk and never floods context.
  - **Honest anti-bot / CAPTCHA policy:** Never attempt to bypass CAPTCHA or anti-bot gates. If `web_fetch` returns `blocked_antibot`, stop fetching that URL, write a blocked summary at `{{DELIVERABLE_PATH}}` marked `Status: BLOCKED` / `Verification: BLOCKED` explaining the anti-bot block, and stop cleanly.
- **arXiv ID/URL, local/remote PDF, DOCX, or TeX**: use `paper_read` (arXiv HTML → ar5iv → LaTeX → Poppler `pdftotext` / DOCX) or host `pdftotext <file> "{{SCRATCH_DIR}}/notes/{{SLUG}}-raw.txt"` (or any connected PDF MCP server discovered via `<feynman_capabilities>`), writing the extracted text to `{{SCRATCH_DIR}}/notes/{{SLUG}}-raw.txt`. For plain local text/Markdown files, copy to `{{SCRATCH_DIR}}/notes/{{SLUG}}-raw.txt`.
- **Empty or failed fetch**: if `{{SCRATCH_DIR}}/notes/{{SLUG}}-raw.txt` is < 50 bytes after fetching, stop and write a `Status: BLOCKED` summary at `{{DELIVERABLE_PATH}}` (or report the exact fetch error) — do not proceed to tier selection.
- **Binary content**: if the file is > 1 KB but contains < 100 readable text characters, stop and report that the content appears binary or unextracted.
- **Existing output**: if `{{DELIVERABLE_PATH}}` already exists, ask the user (via `ask_question` or chat) whether to overwrite it or use a different slug. Do not overwrite until confirmed.

Measure decoded UTF-8 **characters** (not bytes — multi-byte UTF-8 characters would overcount) using `python3`. Log: `[summarize] source={{TOPIC}} slug={{SLUG}} chars=<count>`.

---

## Step 2 — Choose Tier

| Chars | Tier | Strategy |
|---|---|---|
| `< {{TIER1_THRESHOLD}}` | 1 | Direct read — full content enters context (safe for short inputs) |
| `{{TIER1_THRESHOLD}}` – `{{TIER2_THRESHOLD}}` | 2 | RLM-lite — `python3` windowed extraction, progressive checkpoint notes to disk |
| `> {{TIER2_THRESHOLD}}` | 3 | Full RLM — `python3` overlapped chunking + parallel `feynman-researcher` subagents |

Log: `[summarize] tier=<N> chars=<count>`.

---

## Tier 1 — Direct Read

Read `{{SCRATCH_DIR}}/notes/{{SLUG}}-raw.txt` in full. Summarize directly using the Output Format below and write to `{{DELIVERABLE_PATH}}`.

---

## Tier 2 — RLM-Lite Windowed Read

The document stays on disk. Extract `{{WINDOW_SIZE}}`-character windows via `python3` in bash (decoding UTF-8 characters cleanly so multi-byte characters are never split):

```bash
python3 -c '
with open("{{SCRATCH_DIR}}/notes/{{SLUG}}-raw.txt", encoding="utf-8", errors="replace") as f:
    text = f.read()
w = {{WINDOW_SIZE}}
n = <window_index>
print(text[n * w : (n + 1) * w])
'
```

For each window:
1. Extract key claims, methods, figures/metrics, and evidence.
2. Append checkpoint notes to `{{SCRATCH_DIR}}/notes/{{SLUG}}-notes.md` before reading the next window so completed windows survive any interruption.
3. Log: `[summarize] window <N>/<total> done`.

Synthesize `{{SCRATCH_DIR}}/notes/{{SLUG}}-notes.md` into `{{DELIVERABLE_PATH}}`.

---

## Tier 3 — Full RLM Parallel Chunks

Each chunk gets a fresh `feynman-researcher` subagent context window — context rot is avoided because no subagent sees more than `{{WINDOW_SIZE}}` characters.

Why overlap matters: academic papers contain multi-sentence arguments that span chunk boundaries. The `{{OVERLAP}}`-character overlap ensures a cross-boundary claim appears fully in at least one adjacent chunk.

### 3a. Chunk the Document

```bash
python3 -c '
import os
notes_dir = "{{SCRATCH_DIR}}/notes"
os.makedirs(notes_dir, exist_ok=True)
with open(os.path.join(notes_dir, "{{SLUG}}-raw.txt"), encoding="utf-8", errors="replace") as f:
    text = f.read()

chunk_size, overlap = {{WINDOW_SIZE}}, {{OVERLAP}}
step = chunk_size - overlap
chunks = [text[i : i + chunk_size] for i in range(0, len(text), step)]
for n, chunk in enumerate(chunks):
    with open(os.path.join(notes_dir, f"{{SLUG}}-chunk-{n:03d}.txt"), "w", encoding="utf-8") as out:
        out.write(chunk)

print(f"[summarize] chunks={len(chunks)} chunk_size={chunk_size} overlap={overlap}")
'
```

### 3b. Announce & Continue

Briefly report: `"Source is ~<chars> chars -> <N> chunks -> <N> feynman-researcher subagents. Continuing with the chunked pass."` Then proceed immediately in the same turn unless the user explicitly asked to review before launching.

### 3c. Dispatch Parallel `feynman-researcher` Subagents

Launch `feynman-researcher` subagents directly using microPi's native `invoke_subagent` tool in waves of **at most 4 concurrent chunks** with `wait: true` (or monitor via `wait` / `alt+j` Job Hub). Retain the strict single-source restriction and exact scratch output path inside each subagent's prompt:

```json
{
  "subagents": [
    {
      "type_name": "feynman-researcher",
      "role": "Summarize chunk 000",
      "prompt": "Read ONLY {{SCRATCH_DIR}}/notes/{{SLUG}}-chunk-000.txt. Extract: (1) key claims, (2) methodology or technical approach, (3) cited evidence and quantitative results. Do NOT use web_search, science_search, or fetch external URLs — this is strict single-source summarization. If a claim appears to start or end mid-sentence at the file boundary, mark it BOUNDARY PARTIAL. Write your summary to {{SCRATCH_DIR}}/notes/{{SLUG}}-summary-chunk-000.md."
    }
  ],
  "wait": true
}
```

Inspect every subagent result and verify each `{{SCRATCH_DIR}}/notes/{{SLUG}}-summary-chunk-NNN.md` on disk before aggregating. Record any missing or failed chunks rather than assuming success.

### 3d. Aggregate

After all waves complete, verify every expected `{{SCRATCH_DIR}}/notes/{{SLUG}}-summary-chunk-NNN.md` exists. Note any missing chunk indices for the `## Coverage gaps` section; do not abort on partial coverage.

When synthesizing into `{{DELIVERABLE_PATH}}`:
- **Deduplicate:** a claim appearing across multiple chunks is one claim — keep the most complete formulation.
- **Resolve boundary conflicts:** prefer the adjacent chunk with complete supporting context.
- **Strip `BOUNDARY PARTIAL` markers** where a complete version exists in a neighboring chunk.

---

## Output Format

All tiers produce the same canonical artifact at `{{DELIVERABLE_PATH}}`:

```markdown
# Summary: [document title or source filename]

**Source:** [URL or file path]
**Date:** {{DATE}}
**Tier:** [1 / 2 (N windows) / 3 (N chunks)]

## Key Claims
[3-7 most important assertions, each as a bullet]

## Field Context
[Where the source positions itself, which prior work or research line it claims to extend, and what remains source-inferred rather than externally checked. Do not invent author/lab background; use `/lit` for a corpus-level view.]

## Technical Hinges
[2-4 contributions or decisions that the source turns on, ranked by originality and importance. For each hinge, name the contrast with prior work when the source gives enough evidence.]

## Methodology From Primitives
[Approach, dataset, evidence type, evaluation, baselines, and failure modes explained from first principles. Omit only when the source has no methodology or evidence section.]

## Limitations
[What the source explicitly flags as weak, incomplete, or out of scope]

## Follow-up Questions
[3 questions that would change the next research decision, grounded in the source's discussion, limitations, results, or open problems]

## Verdict
[One paragraph: what this document establishes, its credibility, who should read it]

## Sources
1. [Title or filename] — [URL or file path]

## Coverage gaps *(Tier 3 only — omit if all chunks succeeded)*
[Missing chunk indices and their approximate character ranges]
```

Before you stop, verify on disk that `{{DELIVERABLE_PATH}}` exists.

`Sources` contains only the single source confirmed reachable in Step 1. No `feynman-verifier` subagent is needed — there are no URLs constructed from memory to verify.
