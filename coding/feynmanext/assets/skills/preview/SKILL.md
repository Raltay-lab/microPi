---
name: preview
description: Render Markdown or LaTeX research artifacts to HTML or PDF with pandoc. Use when the user wants to review a written artifact, export a report, or view a rendered document.
---

# Preview

Render Markdown or LaTeX research artifacts in workspace `outputs/` (or `<outputDir>/outputs/` if a custom output directory is configured) to HTML or PDF using `pandoc` through the shell. Run `/feynman status` or `command -v pandoc` to check whether `pandoc` is installed.

```bash
pandoc outputs/<slug>.md -s -o outputs/<slug>.html   # HTML preview
pandoc outputs/<slug>.md -o outputs/<slug>.pdf       # PDF preview (requires a LaTeX engine)
open outputs/<slug>.html                             # macOS; use xdg-open on Linux
```

Rendered HTML and PDF files are previews only; the Markdown artifact stays canonical. If `pandoc` or a LaTeX engine is missing, report that clearly and leave the Markdown artifact as the deliverable.
