---
name: eli5
description: Explain research, papers, or technical ideas in plain English with minimal jargon, concrete analogies, and clear takeaways. Use when the user says "ELI5 this", asks for a simple explanation of a paper or research result, wants jargon removed, or asks what something technically dense actually means.
---

# ELI5

This skill is inline and read-only (safe to use during `/plan` mode).

When the user names a specific paper, arXiv ID, DOI, or paper URL, ground the explanation first using active microPi research tools per `<feynman_capabilities>`:
- Use `arxiv_paper` / `arxiv_search` (when `fastxiv` is enabled) or `science_search` to retrieve paper metadata and identifiers.
- Use `paper_read` (arXiv HTML → ar5iv → LaTeX source → Poppler `pdftotext` / DOCX) or `web_fetch` (or any connected `alphaxiv` MCP tools) to read the abstract and key sections before explaining.
- Never attempt to bypass CAPTCHA or anti-bot gates; if a source is blocked, explain clearly what could and could not be inspected.

If the user gives only a topic, identify 1–3 representative papers via `arxiv_search` / `science_search` and anchor the explanation around the clearest or most important one.

Structure the answer with:
- `One-Sentence Summary`
- `Big Idea`
- `How It Works`
- `Why It Matters`
- `What To Be Skeptical Of`
- `If You Remember 3 Things`

Guidelines:
- Use short sentences and concrete words.
- Define jargon immediately or remove it.
- Prefer one good analogy over several weak ones.
- Separate what the paper actually shows from speculation or interpretation.
- Keep the explanation inline unless the user explicitly asks to save it as an artifact.
