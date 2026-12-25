---
name: session-search
description: Search prior microPi session transcripts on disk. Use when the user asks about earlier research sessions, past findings, or wants to resume a prior session.
---

# Session Search

This skill is inline and read-only (safe to use during `/plan` mode).

Use `chat_search` and `chat_read` to recall earlier or compacted turns in the **current active session**. Use this skill's `grep` commands over `~/.micropi/agent/sessions/` to search **prior sessions on disk**.

microPi stores session transcripts as JSONL files under `~/.micropi/agent/sessions/` (organized by workspace subdirectory, or under `$MICROPI_CODING_AGENT_DIR/sessions/` when overridden). Each line is a JSON record with a `type` (such as `session`, `message`, `model_change`) and, for messages, `message.content`.

```bash
grep -ril "scaling laws" ~/.micropi/agent/sessions/                  # sessions that mention a topic
grep -il "scaling laws" -r ~/.micropi/agent/sessions/ | xargs ls -t  # newest first
```

To continue or inspect a session you found:
- Inside an active session, use `/resume` to pick a prior session or `/tree` to navigate session branches.
- From the shell, launch `upi --session <path>` or select interactively with `upi --resume`.
