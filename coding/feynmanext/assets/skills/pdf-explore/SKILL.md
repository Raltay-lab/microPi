---
name: pdf-explore
description: Read, extract, and cross-check content across scientific PDFs. Use when a task needs methods, figures, tables, citations, accessions, or claims from multiple places in one or more papers.
---

# PDF Explore

Use this skill when a PDF answer depends on more than one page or section.

## Tool Sequence (microPi Native)

1. **`pdf_info`** (when host Poppler `pdfinfo` is active) — inspect page count, title, and document metadata before reading large files.
2. **`paper_read`** — extract structured text with `section`, `sections`, `pages`, or `max_chars` slicing. For arXiv papers, `paper_read` automatically prefers arXiv HTML → ar5iv HTML → raw LaTeX e-print source (preserving exact equations and tables without PDF artifacts) before falling back to Poppler `pdftotext` for PDF-only documents.
3. **`pdf_to_images` + `read(path, question)`** (when host Poppler `pdftoppm` is active, capped at ≤10 pages per call) — render specific pages containing dense figures, plots, diagrams, or complex multi-column tables and prefer `read(path, question: "...")` (batching multiple page calls in one response) so isolated vision checks add zero image tokens to the main context/KV cache and avoid image pruning; omit `question` only for 1–2 key pages needing raw visual inspection.
4. **Missing Poppler fallback** — if host `poppler-utils` (`pdfinfo`, `pdftotext`, `pdftoppm`) is not installed and the document is PDF-only (no arXiv HTML/LaTeX available), check `<feynman_capabilities>` / `tool_search` for a user-configured PDF MCP server. If no PDF reader is available, surface an actionable note (install `poppler-utils` or configure a PDF MCP server) and mark affected checks `Verification: BLOCKED`.

## Workflow

1. Map the document structure first: title, abstract, methods, figures, tables, supplement references, and citations.
2. Extract the exact pages, sections, and figure/table regions that support the answer.
3. Keep table values, figure labels, accession IDs, and quoted snippets explicitly tied to page numbers or section headings.
4. Cross-check claims against methods, figure captions, supplement text, and cited papers whenever conclusions depend on them.
5. Save extracted notes, annotations (`paper_annotate`), and provenance when writing artifacts is appropriate (skip workspace writes when in `/plan` read-only mode).

Do not answer from a single visible page when the question spans methods, figures, or supplements.
