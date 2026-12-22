// SPDX-License-Identifier: MIT

package compaction

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/MichaelKinsy/PiG/agent"
	"github.com/MichaelKinsy/PiG/ai"
	"github.com/MichaelKinsy/PiG/internal/codingagent"
	"github.com/MichaelKinsy/PiG/internal/sessionentry"
)

func TestSyntheticCheckpointsStrippedBeforeSummarization(t *testing.T) {
	summaryWithCheckpoints := strings.Join([]string{
		"## Goal\nShip compaction fixes.",
		"<compaction-archive>\narchived at /tmp/segment_001.md\n</compaction-archive>",
		"<active-background-jobs>\n- job-1 [running]: make build\n</active-background-jobs>",
		"<subagents>\n- sub-1 [running] role=\"helper\"\n</subagents>",
		"<restored-active-files>\n### foo.go\n```\npackage foo\n```\n</restored-active-files>",
	}, "\n\n")

	compEntryRaw, err := json.Marshal(map[string]any{
		"type":             "compaction",
		"id":               "c1",
		"parentId":         nil,
		"summary":          summaryWithCheckpoints,
		"firstKeptEntryId": "m1",
		"tokensBefore":     1234,
	})
	if err != nil {
		t.Fatal(err)
	}
	compEntry := sessionentry.DecodeSessionEntry(compEntryRaw)
	m1 := makeMessageEntry("m1", new("c1"), 100)
	m2 := makeMessageEntry("m2", new("m1"), 200)
	m3 := makeMessageEntry("m3", new("m2"), 200)

	prep := PrepareCompaction([]codingagent.SessionEntry{compEntry, m1, m2, m3}, CompactionSettings{
		Enabled:          true,
		KeepRecentTokens: 200,
	})
	if prep == nil {
		t.Fatal("expected non-nil CompactionPreparation")
	}
	for _, tag := range []string{"<compaction-archive>", "<active-background-jobs>", "<subagents>", "<restored-active-files>"} {
		if strings.Contains(prep.PreviousSummary, tag) {
			t.Fatalf("PrepareCompaction leaked %s in PreviousSummary:\n%s", tag, prep.PreviousSummary)
		}
	}
	if !strings.Contains(prep.PreviousSummary, "## Goal\nShip compaction fixes.") {
		t.Fatalf("PrepareCompaction dropped real summary content: %q", prep.PreviousSummary)
	}

	// Branch summarization path must also strip synthetic XML checkpoint blocks from compaction entries.
	msg, ok := getMessageFromEntryForBranch(compEntry, nil)
	if !ok {
		t.Fatal("expected compaction entry to convert for branch summarization")
	}
	branchSummary, _ := msg.Custom["summary"].(string)
	for _, tag := range []string{"<compaction-archive>", "<active-background-jobs>", "<subagents>", "<restored-active-files>"} {
		if strings.Contains(branchSummary, tag) {
			t.Fatalf("getMessageFromEntryForBranch leaked %s:\n%s", tag, branchSummary)
		}
	}
	if !strings.Contains(branchSummary, "## Goal\nShip compaction fixes.") {
		t.Fatalf("getMessageFromEntryForBranch dropped real summary content: %q", branchSummary)
	}
}

func TestGetMessageFromEntryForBranchIncludesCappedErrorToolResult(t *testing.T) {
	okRaw, _ := json.Marshal(map[string]any{
		"type":     "message",
		"id":       "tr-ok",
		"parentId": nil,
		"message": map[string]any{
			"role":       "toolResult",
			"toolCallId": "call-ok",
			"toolName":   "bash",
			"isError":    false,
			"content":    []any{map[string]any{"type": "text", "text": "lots of output"}},
		},
	})
	if _, ok := getMessageFromEntryForBranch(sessionentry.DecodeSessionEntry(okRaw), nil); ok {
		t.Fatal("expected non-error tool result to remain skipped")
	}

	errRaw, _ := json.Marshal(map[string]any{
		"type":     "message",
		"id":       "tr-err",
		"parentId": nil,
		"message": map[string]any{
			"role":       "toolResult",
			"toolCallId": "call-err",
			"toolName":   "bash",
			"isError":    true,
			"content":    []any{map[string]any{"type": "text", "text": strings.Repeat("E", 900)}},
		},
	})
	msg, ok := getMessageFromEntryForBranch(sessionentry.DecodeSessionEntry(errRaw), nil)
	if !ok || msg.ToolResult == nil {
		t.Fatal("expected error tool result to be included")
	}
	text := ai.ContentText(msg.ToolResult.Content, "")
	if !strings.HasPrefix(text, "[ERROR bash]: ") || !strings.Contains(text, "truncated") {
		t.Fatalf("expected capped error tool result, got %q", text)
	}
}

func TestSummarizationPromptsHardened(t *testing.T) {
	for _, tc := range []struct {
		name   string
		prompt string
		wants  []string
	}{
		{
			name:   "SUMMARIZATION_PROMPT",
			prompt: SUMMARIZATION_PROMPT,
			wants:  []string{"commands, flags, exit codes", "verified / failing / unverified", "Only summarize facts explicitly shown above", `"(none)"`},
		},
		{
			name:   "UPDATE_SUMMARIZATION_PROMPT",
			prompt: UPDATE_SUMMARIZATION_PROMPT,
			wants: []string{
				"newer messages override contradictory earlier facts",
				"Do NOT copy synthetic XML checkpoint blocks",
				"<active-background-jobs>",
				"<subagents>",
				"<restored-active-files>",
				"<compaction-archive>",
				"commands, flags, exit codes",
				"verified / failing / unverified",
				"Only summarize facts explicitly shown above",
				`"(none)"`,
			},
		},
		{
			name:   "turnPrefixSummarizationPrompt",
			prompt: turnPrefixSummarizationPrompt,
			wants:  []string{"commands, flags, exit codes", "verified / failing / unverified", "Only summarize facts explicitly shown above"},
		},
		{
			name:   "BRANCH_SUMMARY_PROMPT",
			prompt: BRANCH_SUMMARY_PROMPT,
			wants:  []string{"## Critical Context", "commands, flags, exit codes", "verified / failing / unverified", "do not infer outcomes, unshown tool results/errors", `"(none)"`},
		},
	} {
		for _, want := range tc.wants {
			if !strings.Contains(tc.prompt, want) {
				t.Errorf("%s missing %q", tc.name, want)
			}
		}
	}
}

func TestExtractRecentActiveFilesSupportsFilePathAliasAndNestedCalls(t *testing.T) {
	msgs := []agent.AgentMessage{
		{
			Assistant: &agent.AssistantMessage{
				Role: "assistant",
				Content: []ai.AssistantContentBlock{
					ai.ToolCall{ID: "c1", Name: "read", Arguments: map[string]any{"file_path": "alias.go"}},
					ai.ToolCall{ID: "c2", Name: "edit", Arguments: map[string]any{"file_path": "failed.go"}},
				},
			},
		},
		{
			ToolResult: &agent.ToolResultMessage{Role: "toolResult", ToolCallID: "c2", ToolName: "edit", IsError: true},
		},
		{
			ToolResult: &agent.ToolResultMessage{
				Role:       "toolResult",
				ToolCallID: "cm1",
				ToolName:   "codemode",
				NestedCalls: &ai.NestedToolCalls{
					Calls: []ai.NestedToolCallRecord{
						{ID: "cm1/1", Name: "read", Arguments: ai.JsonObject{"path": "nested_ok.go"}, Status: ai.NestedToolCallOK},
						{ID: "cm1/2", Name: "edit", Arguments: ai.JsonObject{"file_path": "nested_err.go"}, Status: ai.NestedToolCallError},
						{ID: "cm1/3", Name: "write", Arguments: ai.JsonObject{"file_path": "nested_alias.go"}, Status: ai.NestedToolCallOK},
					},
				},
			},
		},
	}
	got := ExtractRecentActiveFiles(msgs, 5)
	want := []string{"nested_alias.go", "nested_ok.go", "alias.go"}
	if !slices.Equal(got, want) {
		t.Fatalf("ExtractRecentActiveFiles = %v, want %v", got, want)
	}
}
