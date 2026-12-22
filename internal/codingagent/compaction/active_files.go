// SPDX-License-Identifier: MIT

package compaction

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"unicode/utf8"

	"github.com/MichaelKinsy/PiG/agent"
	"github.com/MichaelKinsy/PiG/ai"
)

// µPi: Item 6c — post-compaction active-file restoration (inspired by qwen-code).
// Re-attaches up to 5 recently touched, non-failed, in-workspace, non-binary files fresh from disk
// with strict symlink/traversal containment, per-file/total byte caps, and CommonMark-safe fences.

const (
	maxRestoreFiles      = 5
	maxRestoreFileBytes  = 8 * 1024
	maxRestoreTotalBytes = 28 * 1024

	restoredFilesOpenTag  = "<restored-active-files>"
	restoredFilesCloseTag = "</restored-active-files>"
)

// ExtractRecentActiveFiles walks messages newest-first (and parallel or nested tool calls in reverse),
// skipping tool calls whose corresponding ToolResultMessage had IsError == true (or nested calls whose
// status is not OK), and returns up to maxFiles unique file paths from read/edit/write tool calls.
func ExtractRecentActiveFiles(messages []agent.AgentMessage, maxFiles int) []string {
	if maxFiles <= 0 || len(messages) == 0 {
		return nil
	}
	failedCallIDs := make(map[string]struct{})
	for _, msg := range messages {
		if msg.ToolResult != nil && msg.ToolResult.IsError && msg.ToolResult.ToolCallID != "" {
			failedCallIDs[msg.ToolResult.ToolCallID] = struct{}{}
		}
	}

	seen := make(map[string]struct{}, maxFiles)
	out := make([]string, 0, maxFiles)
	record := func(toolName string, args map[string]any) {
		if toolName != "read" && toolName != "edit" && toolName != "write" {
			return
		}
		raw := args["path"]
		if raw == nil {
			raw = args["file_path"]
		}
		rawPath, _ := raw.(string)
		rawPath = strings.TrimSpace(rawPath)
		if rawPath == "" {
			return
		}
		cleaned := filepath.Clean(rawPath)
		if _, dup := seen[cleaned]; dup {
			return
		}
		seen[cleaned] = struct{}{}
		out = append(out, cleaned)
	}
	for i := len(messages) - 1; i >= 0 && len(out) < maxFiles; i-- {
		if tr := messages[i].ToolResult; tr != nil && tr.NestedCalls != nil {
			for j := len(tr.NestedCalls.Calls) - 1; j >= 0 && len(out) < maxFiles; j-- {
				call := tr.NestedCalls.Calls[j]
				if call.Status != "" && call.Status != ai.NestedToolCallOK {
					continue
				}
				record(call.Name, call.Arguments)
			}
			continue
		}
		asst := messages[i].Assistant
		if asst == nil {
			continue
		}
		for j := len(asst.Content) - 1; j >= 0 && len(out) < maxFiles; j-- {
			var call ai.ToolCall
			switch b := asst.Content[j].(type) {
			case ai.ToolCall:
				call = b
			case *ai.ToolCall:
				if b == nil {
					continue
				}
				call = *b
			default:
				continue
			}
			if call.ID != "" {
				if _, failed := failedCallIDs[call.ID]; failed {
					continue
				}
			}
			record(call.Name, call.Arguments)
		}
	}
	return out
}

// FormatActiveFilesRestoration reads up to 5 recently touched workspace files fresh from disk
// and formats them as a <restored-active-files> checkpoint block.
// Security & hygiene guards:
//   - Resolves symlinks on both cwd and candidate files via filepath.EvalSymlinks and rejects any
//     target outside workspace cwd.
//   - Skips missing files, directories, and binary files (NUL bytes / invalid UTF-8 / control ratio).
//   - Enforces 8 KiB per-file and 28 KiB total caps; downgrades oversized or budget-exceeding text
//     files to path-only references.
//   - Uses CommonMark-safe dynamic backtick fences (longestBacktickRun(content)+1, minimum 3).
func FormatActiveFilesRestoration(cwd string, messages []agent.AgentMessage) string {
	if !ActiveFileRestorationEnabled() || strings.TrimSpace(cwd) == "" || len(messages) == 0 {
		return ""
	}
	realCWD, err := filepath.EvalSymlinks(cwd)
	if err != nil {
		return ""
	}
	realCWD, err = filepath.Abs(realCWD)
	if err != nil {
		return ""
	}

	// Collect extra candidates in case some are outside workspace, missing, or binary.
	candidates := ExtractRecentActiveFiles(messages, maxRestoreFiles*4)
	if len(candidates) == 0 {
		return ""
	}

	seenReal := make(map[string]struct{}, maxRestoreFiles)
	var entries []string
	usedBytes := 0

	for _, candidate := range candidates {
		if len(entries) >= maxRestoreFiles {
			break
		}
		absCandidate := candidate
		if !filepath.IsAbs(absCandidate) {
			absCandidate = filepath.Join(cwd, absCandidate)
		}
		realPath, err := filepath.EvalSymlinks(absCandidate)
		if err != nil {
			continue
		}
		realPath, err = filepath.Abs(realPath)
		if err != nil {
			continue
		}
		rel, err := filepath.Rel(realCWD, realPath)
		if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
			continue
		}
		if _, dup := seenReal[realPath]; dup {
			continue
		}
		info, err := os.Stat(realPath)
		if err != nil || !info.Mode().IsRegular() {
			continue
		}

		displayPath := filepath.ToSlash(rel)
		if info.Size() > maxRestoreFileBytes {
			// Sniff the head of oversized files so binary files are skipped rather than referenced.
			if sample, ok := readFilePrefix(realPath, 512); !ok || isBinaryFileBytes(sample, true) {
				continue
			}
			seenReal[realPath] = struct{}{}
			entries = append(entries, fmt.Sprintf("- `%s` (path-only reference: %d bytes exceeds %d-byte per-file restoration cap; re-read if needed)", displayPath, info.Size(), maxRestoreFileBytes))
			continue
		}

		data, err := os.ReadFile(realPath)
		if err != nil {
			continue
		}
		if isBinaryFileBytes(data, false) {
			continue
		}
		seenReal[realPath] = struct{}{}

		if usedBytes+len(data) > maxRestoreTotalBytes {
			entries = append(entries, fmt.Sprintf("- `%s` (path-only reference: %d bytes exceeds remaining active-file restoration budget; re-read if needed)", displayPath, len(data)))
			continue
		}
		usedBytes += len(data)
		content := string(data)
		fence := commonMarkBacktickFence(content)
		var entry strings.Builder
		fmt.Fprintf(&entry, "### %s\n%s\n%s", displayPath, fence, content)
		if !strings.HasSuffix(content, "\n") {
			entry.WriteByte('\n')
		}
		entry.WriteString(fence)
		entries = append(entries, entry.String())
	}

	if len(entries) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("\n\n")
	b.WriteString(restoredFilesOpenTag)
	b.WriteString("\nNOTE: Recently active workspace files restored fresh from disk after compaction:\n\n")
	b.WriteString(strings.Join(entries, "\n\n"))
	b.WriteByte('\n')
	b.WriteString(restoredFilesCloseTag)
	return b.String()
}

// StripActiveFilesRestoration removes any previously appended <restored-active-files> block.
func StripActiveFilesRestoration(summary string) string {
	return strings.TrimRight(stripTaggedBlock(summary, restoredFilesOpenTag, restoredFilesCloseTag), "\n")
}

func readFilePrefix(path string, maxBytes int64) ([]byte, bool) {
	f, err := os.Open(path)
	if err != nil {
		return nil, false
	}
	defer func() { _ = f.Close() }()
	data, err := io.ReadAll(io.LimitReader(f, maxBytes))
	if err != nil {
		return nil, false
	}
	return data, true
}

func isBinaryFileBytes(data []byte, prefixSniff bool) bool {
	if len(data) == 0 {
		return false
	}
	if bytes.IndexByte(data, 0) >= 0 {
		return true
	}
	// When sniffing a 512-byte prefix of an oversized file, a multi-byte UTF-8 rune may be cut at the end;
	// trim up to 3 trailing continuation/incomplete bytes before validating UTF-8. For full small-file reads,
	// enforce strict utf8.Valid so 1-3 byte invalid UTF-8 files are classified as binary.
	check := data
	if prefixSniff {
		for trim := 0; trim < 3 && len(check) > 0 && !utf8.Valid(check); trim++ {
			if utf8.RuneStart(check[len(check)-1]) {
				check = check[:len(check)-1]
				break
			}
			check = check[:len(check)-1]
		}
	}
	if !utf8.Valid(check) {
		return true
	}
	control := 0
	for _, b := range check {
		if b < 0x20 && b != '\t' && b != '\n' && b != '\r' && b != '\f' {
			control++
		}
	}
	return control*10 > len(check)
}

func longestBacktickRun(s string) int {
	longest, cur := 0, 0
	for i := 0; i < len(s); i++ {
		if s[i] == '`' {
			cur++
			if cur > longest {
				longest = cur
			}
		} else {
			cur = 0
		}
	}
	return longest
}

func commonMarkBacktickFence(content string) string {
	n := max(3, longestBacktickRun(content)+1)
	return strings.Repeat("`", n)
}
