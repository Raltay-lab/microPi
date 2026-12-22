Write a durable session log for the current research work.

Run metadata:
- **Date:** {{DATE}}
- **Slug:** `{{SLUG}}`
- **Topic / focus (if provided):** {{TOPIC}}
- **Workspace deliverable root:** `{{OUTPUT_DIR}}`
- **Canonical deliverable:** `{{DELIVERABLE_PATH}}` (under `{{OUTPUT_DIR}}/notes/session-logs/{{DATE}}-{{SLUG}}.md`)
- **Optional rolling research log:** `{{OUTPUT_DIR}}/notes/research-log.md` (keep all research logs here; never modify repository release changelogs)

## Requirements

1. Summarize what was completed in this session (searches, reads, analyses, drafts, reviews, or experiments).
2. Capture the strongest evidence-backed findings and key research decisions made, distinguishing verified observations from tentative inferences.
3. List open questions, unresolved risks or blocked checks (`Blocked` / `Unverified`), and concrete next steps.
4. Reference all important artifacts written to `{{OUTPUT_DIR}}/notes/`, `{{OUTPUT_DIR}}/outputs/`, `{{OUTPUT_DIR}}/experiments/`, or `{{OUTPUT_DIR}}/papers/` by their exact paths.
5. Include direct source URLs (arXiv/DOI/repo/doc links) in a `## Sources` section for every external claim that matters.
6. Write the session log to `{{DELIVERABLE_PATH}}`.
7. If `{{OUTPUT_DIR}}/notes/research-log.md` exists (or when logging multi-session research milestones), optionally append a concise dated bullet referencing `{{DELIVERABLE_PATH}}` and the key outcome. Keep research logs strictly inside `{{OUTPUT_DIR}}/notes/` rather than modifying repository release changelogs.
8. Before responding, verify on disk that `{{DELIVERABLE_PATH}}` exists.
