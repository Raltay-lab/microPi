// µPi: tests for BtwRunner KV-cache prefix reuse, read-only tool guard, and lifecycle isolation.
package codingagent

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MichaelKinsy/PiG/agent"
	"github.com/MichaelKinsy/PiG/ai"
	"github.com/MichaelKinsy/PiG/internal/codingagent/filetracking"
	"github.com/MichaelKinsy/PiG/internal/codingagent/jobs"
	"github.com/MichaelKinsy/PiG/internal/codingagent/tools"
)

type btwStubTool struct {
	name     string
	executed atomic.Int32
}

func (t *btwStubTool) Name() string  { return t.name }
func (t *btwStubTool) Label() string { return t.name }
func (t *btwStubTool) Schema() ai.ToolSchema {
	return ai.ToolSchema{
		Name:        t.name,
		Description: "stub tool " + t.name,
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"path": map[string]any{"type": "string"},
			},
		},
	}
}
func (t *btwStubTool) Execute(_ context.Context, _ string, _ json.RawMessage, _ agent.ToolUpdateCallback) (agent.AgentToolResult, error) {
	t.executed.Add(1)
	return agent.AgentToolResult{
		Content: []ai.ToolResultMessageContent{ai.TextContent{Text: "ok:" + t.name}},
	}, nil
}
func (t *btwStubTool) ExecutionMode() agent.ToolExecutionMode { return agent.ToolModeParallel }

func newBtwTextStream(deltas ...string) *ai.AssistantMessageEventStream {
	stream := ai.NewAssistantMessageEventStream()
	go func() {
		full := strings.Join(deltas, "")
		partial := &ai.AssistantMessage{
			Content:   []ai.AssistantContentBlock{ai.TextContent{Text: ""}},
			Provider:  "test-provider",
			Model:     "test-model",
			Timestamp: time.Now().UnixMilli(),
		}
		_ = stream.Push(ai.StartEvent{Partial: partial})
		var acc strings.Builder
		for _, d := range deltas {
			acc.WriteString(d)
			p := &ai.AssistantMessage{
				Content:   []ai.AssistantContentBlock{ai.TextContent{Text: acc.String()}},
				Provider:  "test-provider",
				Model:     "test-model",
				Timestamp: time.Now().UnixMilli(),
			}
			_ = stream.Push(ai.TextDeltaEvent{ContentIndex: 0, Delta: d, Partial: p})
		}
		final := &ai.AssistantMessage{
			Content:    []ai.AssistantContentBlock{ai.TextContent{Text: full}},
			Provider:   "test-provider",
			Model:      "test-model",
			StopReason: ai.StopReasonStop,
			Timestamp:  time.Now().UnixMilli(),
		}
		_ = stream.Push(ai.DoneEvent{Reason: ai.StopReasonStop, Message: final})
		stream.End(final)
	}()
	return stream
}

func TestBtwRunner_KVCachePrefixIdentityAndParentIsolation(t *testing.T) {
	var parentPersisted atomic.Int32
	var mu sync.Mutex
	var seenTranscripts []ai.TranscriptContext
	var seenOptions []ai.StreamOptions

	streamFn := func(_ context.Context, _ *ai.Model, transcript ai.TranscriptContext, opts ai.StreamOptions) (*ai.AssistantMessageEventStream, error) {
		mu.Lock()
		seenTranscripts = append(seenTranscripts, transcript)
		seenOptions = append(seenOptions, opts)
		mu.Unlock()
		return newBtwTextStream("hello ", "world"), nil
	}

	readTool := &btwStubTool{name: "read"}
	editTool := &btwStubTool{name: "edit"}
	model := &ai.Model{
		ID:          "claude-sonnet-4",
		DisplayName: "Claude Sonnet 4",
		Input:       []ai.ModelInputModality{ai.ModelInputText},
	}

	completedPrefix := []agent.AgentMessage{
		{User: &agent.UserMessage{Role: agent.RoleUser, Content: ai.UserText("parent q1"), Timestamp: 1}},
		{Assistant: &agent.AssistantMessage{
			Role: agent.RoleAssistant,
			Content: []ai.AssistantContentBlock{
				ai.ToolCall{ID: "call-1", Name: "read", Arguments: map[string]any{"path": "a.go"}},
			},
			StopReason: ai.StopReasonToolUse,
			Timestamp:  2,
		}},
		{ToolResult: &agent.ToolResultMessage{
			Role:       agent.RoleToolResult,
			ToolCallID: "call-1",
			ToolName:   "read",
			Content:    []ai.ToolResultMessageContent{ai.TextContent{Text: "package main"}},
			Timestamp:  3,
		}},
		{Assistant: &agent.AssistantMessage{
			Role:       agent.RoleAssistant,
			Content:    []ai.AssistantContentBlock{ai.TextContent{Text: "parent answer"}},
			StopReason: ai.StopReasonStop,
			Timestamp:  4,
		}},
	}

	parent, err := agent.NewAgent(agent.AgentOptions{
		InitialState: &agent.AgentInitialState{
			Model:         model,
			ThinkingLevel: ai.ThinkingMedium,
			Tools:         []agent.AgentTool{readTool, editTool},
			SystemPrompt:  "sys-prompt-1",
			Messages:      completedPrefix,
		},
		SessionID:        "sess-kv-1",
		StreamFn:         streamFn,
		OnMessagePersist: func(agent.AgentMessage) error { parentPersisted.Add(1); return nil },
	})
	if err != nil {
		t.Fatalf("NewAgent(parent): %v", err)
	}
	parentSnapBefore := parent.MessagesSnapshot()

	var deltasMu sync.Mutex
	var deltas []string
	doneCh := make(chan struct{}, 1)
	errCh := make(chan error, 1)

	runner, err := NewBtwRunner(parent, BtwCallbacks{
		OnDelta: func(d string) {
			deltasMu.Lock()
			deltas = append(deltas, d)
			deltasMu.Unlock()
		},
		OnDone:  func() { doneCh <- struct{}{} },
		OnError: func(e error) { errCh <- e },
	})
	if err != nil {
		t.Fatalf("NewBtwRunner: %v", err)
	}
	defer runner.Close()

	if got := runner.ModelLabel(); got != "Claude Sonnet 4" {
		t.Fatalf("ModelLabel() = %q, want %q", got, "Claude Sonnet 4")
	}

	if err := runner.Send("what does a.go do?"); err != nil {
		t.Fatalf("Send: %v", err)
	}
	select {
	case <-doneCh:
	case e := <-errCh:
		t.Fatalf("unexpected OnError: %v", e)
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for OnDone")
	}

	deltasMu.Lock()
	gotText := strings.Join(deltas, "")
	deltasMu.Unlock()
	if gotText != "hello world" {
		t.Fatalf("streamed text = %q, want %q", gotText, "hello world")
	}

	if runner.sideAgent.SystemPrompt() != parent.SystemPrompt() {
		t.Fatalf("sideAgent SystemPrompt = %q, want %q", runner.sideAgent.SystemPrompt(), parent.SystemPrompt())
	}
	if runner.sideAgent.SessionID() != parent.SessionID() {
		t.Fatalf("sideAgent SessionID = %q, want %q", runner.sideAgent.SessionID(), parent.SessionID())
	}
	if runner.sideAgent.ThinkingLevel() != parent.ThinkingLevel() {
		t.Fatalf("sideAgent ThinkingLevel = %q, want %q", runner.sideAgent.ThinkingLevel(), parent.ThinkingLevel())
	}
	if len(runner.sideAgent.Tools()) != len(parent.Tools()) {
		t.Fatalf("sideAgent Tools len = %d, want %d", len(runner.sideAgent.Tools()), len(parent.Tools()))
	}

	mu.Lock()
	defer mu.Unlock()
	if len(seenTranscripts) != 1 {
		t.Fatalf("stream calls = %d, want 1", len(seenTranscripts))
	}
	if seenOptions[0].SessionID != "sess-kv-1" {
		t.Fatalf("StreamOptions.SessionID = %q, want %q", seenOptions[0].SessionID, "sess-kv-1")
	}
	msgs := seenTranscripts[0].Messages()
	// parentSnapBefore includes the initial system message prepended by NewAgent + 4 turn messages = 5;
	// plus 1 user message for the /btw question = 6.
	if len(msgs) != len(parentSnapBefore)+1 {
		t.Fatalf("transcript messages len = %d, want %d", len(msgs), len(parentSnapBefore)+1)
	}
	if parentPersisted.Load() != 0 {
		t.Fatalf("parent OnMessagePersist called %d times, want 0", parentPersisted.Load())
	}
	parentSnapAfter := parent.MessagesSnapshot()
	if len(parentSnapAfter) != len(parentSnapBefore) {
		t.Fatalf("parent messages mutated: len %d -> %d", len(parentSnapBefore), len(parentSnapAfter))
	}
}

func TestBtwRunner_UnbalancedPrefixAndFirstTurnWrapping(t *testing.T) {
	var mu sync.Mutex
	var prompts []string

	streamFn := func(_ context.Context, _ *ai.Model, transcript ai.TranscriptContext, _ ai.StreamOptions) (*ai.AssistantMessageEventStream, error) {
		mu.Lock()
		msgs := transcript.Messages()
		last := msgs[len(msgs)-1]
		if u, ok := last.(ai.UserMessage); ok {
			switch c := u.Content.(type) {
			case ai.UserText:
				prompts = append(prompts, string(c))
			case ai.UserContentBlocks:
				var sb strings.Builder
				for _, blk := range c {
					if tc, ok := blk.(ai.TextContent); ok {
						sb.WriteString(tc.Text)
					}
				}
				prompts = append(prompts, sb.String())
			}
		}
		mu.Unlock()
		return newBtwTextStream("ok"), nil
	}

	model := &ai.Model{ID: "gpt-4o", Input: []ai.ModelInputModality{ai.ModelInputText}}
	parentMsgs := []agent.AgentMessage{
		{System: ai.CreateInitialSystemMessage("sys", nil)},
		{User: &agent.UserMessage{Role: agent.RoleUser, Content: ai.UserText("q1"), Timestamp: 1}},
		{Assistant: &agent.AssistantMessage{
			Role:       agent.RoleAssistant,
			Content:    []ai.AssistantContentBlock{ai.TextContent{Text: "a1"}},
			StopReason: ai.StopReasonStop,
			Timestamp:  2,
		}},
		// Unbalanced trailing mid-turn tool call without a ToolResultMessage.
		{Assistant: &agent.AssistantMessage{
			Role: agent.RoleAssistant,
			Content: []ai.AssistantContentBlock{
				ai.ToolCall{ID: "unbalanced-call", Name: "read", Arguments: map[string]any{"path": "x.go"}},
			},
			StopReason: ai.StopReasonToolUse,
			Timestamp:  3,
		}},
	}

	parent, err := agent.NewAgent(agent.AgentOptions{
		InitialState: &agent.AgentInitialState{
			Model:        model,
			SystemPrompt: "sys",
			Messages:     parentMsgs,
		},
		StreamFn: streamFn,
	})
	if err != nil {
		t.Fatalf("NewAgent(parent): %v", err)
	}

	doneCh := make(chan struct{}, 2)
	runner, err := NewBtwRunner(parent, BtwCallbacks{
		OnDone: func() { doneCh <- struct{}{} },
	})
	if err != nil {
		t.Fatalf("NewBtwRunner: %v", err)
	}
	defer runner.Close()

	if got := runner.ModelLabel(); got != "gpt-4o" {
		t.Fatalf("ModelLabel() = %q, want %q", got, "gpt-4o")
	}

	if err := runner.Send("   "); err == nil {
		t.Fatal("expected error for whitespace-only question")
	}

	// Unbalanced trailing turn must have been stripped before the first /btw prompt.
	if got := len(runner.sideAgent.MessagesSnapshot()); got != 3 {
		t.Fatalf("initial sideAgent messages len = %d, want 3 (unbalanced turn stripped)", got)
	}

	if err := runner.Send("first question"); err != nil {
		t.Fatalf("first Send: %v", err)
	}
	select {
	case <-doneCh:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for first turn")
	}

	if err := runner.Send("second question"); err != nil {
		t.Fatalf("second Send: %v", err)
	}
	select {
	case <-doneCh:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for second turn")
	}

	mu.Lock()
	defer mu.Unlock()
	if len(prompts) != 2 {
		t.Fatalf("prompts len = %d, want 2", len(prompts))
	}
	if !strings.Contains(prompts[0], "<btw-side-conversation>") || !strings.Contains(prompts[0], "first question") {
		t.Fatalf("first prompt missing <btw-side-conversation> wrapper: %q", prompts[0])
	}
	if strings.Contains(prompts[1], "<btw-side-conversation>") || prompts[1] != "second question" {
		t.Fatalf("second prompt = %q, want exact %q without wrapper", prompts[1], "second question")
	}
}

func TestBtwRunner_ReadOnlyToolGuard(t *testing.T) {
	hook := btwReadOnlyGuard()

	allowed := []struct {
		name string
		args string
	}{
		{"read", `{"path":"foo.go"}`},
		{"grep", `{"pattern":"NewBtwRunner"}`},
		{"find", `{"pattern":"*.go"}`},
		{"ls", `{"path":"."}`},
		{"project_search", `{"query":"BtwRunner"}`},
		{"pdf_info", `{"path":"doc.pdf"}`},
		{"pdf_to_images", `{"path":"doc.pdf"}`},
		{"pdf_to_images", `{"path":"doc.pdf","out_dir":""}`},
		{"pdf_to_images", `{"path":"doc.pdf","out_dir":"   "}`},
		// µPi: read-only research tools allowed in /btw.
		{"arxiv_search", `{"query":"flash attention"}`},
		{"arxiv_paper", `{"id":"2405.12345"}`},
		{"arxiv_related", `{"id":"2405.12345"}`},
		{"science_search", `{"source":"openalex","query":"transformers"}`},
		{"hf_dataset_info", `{"dataset":"HuggingFaceH4/ultrachat_200k"}`},
		{"hf_repo_files", `{"repo":"openai-community/gpt2"}`},
		{"hf_repo_read_file", `{"repo":"openai-community/gpt2","path":"README.md"}`},
		{"web_fetch", `{"url":"https://example.org/paper"}`},
		{"web_fetch", `{"url":"https://example.org/paper","save_path":""}`},
		{"web_fetch", `{"url":"https://example.org/paper","save_path":"   "}`},
		{"paper_read", `{"source":"2405.12345"}`},
		{"bash", `{"command":"ls -la","tty":false}`},
		{"bash", `{"command":"git status"}`},
	}
	for _, tc := range allowed {
		res := hook(context.Background(), "id-1", tc.name, json.RawMessage(tc.args))
		if res.Block {
			t.Errorf("expected tool %s(%s) to be allowed, got blocked: %s", tc.name, tc.args, res.Reason)
		}
	}

	blocked := []struct {
		name string
		args string
	}{
		{"edit", `{"path":"foo.go"}`},
		{"write", `{"path":"foo.go"}`},
		{"powershell", `{"command":"Get-ChildItem"}`},
		{"write_stdin", `{"session_id":"pty1","chars":"x"}`},
		{"bash", `{"command":"rm -rf /tmp/x","tty":false}`},
		{"bash", `{"command":"echo x > f","tty":false}`},
		{"bash", `{"command":"ls -la","tty":true}`},
		{"bash", `{"command":"ls -la","background":true}`},
		{"bash", `{"command":"cd /tmp && ls"}`},
		{"bash", `{"command":"","tty":false}`},
		{"bash", `{invalid`},
		{"invoke_subagent", `{}`},
		{"manage_subagents", `{}`},
		{"define_subagent", `{}`},
		{"plan_update", `{}`},
		// µPi: web_fetch(save_path) and pdf_to_images(out_dir) write files to disk; block non-empty targets and invalid JSON.
		{"web_fetch", `{"url":"https://example.org/paper","save_path":"go.mod"}`},
		{"web_fetch", `{"url":"https://example.org/paper","save_path":"/tmp/out.txt"}`},
		{"web_fetch", `{invalid`},
		{"web_fetch", `{"url":"https://example.org/paper","save_path":123}`},
		{"pdf_to_images", `{"path":"doc.pdf","out_dir":"rendered"}`},
		{"pdf_to_images", `{"path":"doc.pdf","out_dir":"/tmp/rendered"}`},
		{"pdf_to_images", `{invalid`},
		{"pdf_to_images", `{"path":"doc.pdf","out_dir":true}`},
		// µPi: arxiv_fetch writes cached files to disk and paper_annotate mutates annotations.json; both must stay blocked.
		{"arxiv_fetch", `{"id":"2405.12345","format":"pdf"}`},
		{"paper_annotate", `{"paper":"2405.12345","note":"important"}`},
		{"unknown_tool", `{}`},
	}
	for _, tc := range blocked {
		res := hook(context.Background(), "id-2", tc.name, json.RawMessage(tc.args))
		if !res.Block {
			t.Errorf("expected tool %s(%s) to be blocked, but it was allowed", tc.name, tc.args)
		}
		if !strings.Contains(res.Reason, "read-only") {
			t.Errorf("blocked tool %s(%s) reason %q should mention read-only", tc.name, tc.args, res.Reason)
		}
	}

	// µPi: explicitly guard that arxiv_fetch and paper_annotate are never present in btwReadOnlyTools.
	if _, ok := btwReadOnlyTools["arxiv_fetch"]; ok {
		t.Fatal("arxiv_fetch must NOT be in btwReadOnlyTools because it writes cached files to disk")
	}
	if _, ok := btwReadOnlyTools["paper_annotate"]; ok {
		t.Fatal("paper_annotate must NOT be in btwReadOnlyTools because it mutates annotations.json")
	}
}

// µPi: guards that /btw summarizes arguments cleanly for all 9 allowlisted research tools.
func TestBtwRunner_ResearchToolArgSummaries(t *testing.T) {
	cases := []struct {
		tool string
		args string
		want string
	}{
		{"arxiv_search", `{"query":"sparse attention"}`, "sparse attention"},
		{"science_search", `{"source":"pubmed","query":"CRISPR"}`, "CRISPR"},
		{"arxiv_paper", `{"id":"2405.12345"}`, "2405.12345"},
		{"arxiv_related", `{"id":"hep-th/9901001"}`, "hep-th/9901001"},
		{"hf_dataset_info", `{"dataset":"HuggingFaceH4/ultrachat_200k"}`, "HuggingFaceH4/ultrachat_200k"},
		{"hf_repo_files", `{"repo":"openai-community/gpt2"}`, "openai-community/gpt2"},
		{"hf_repo_read_file", `{"repo":"openai-community/gpt2","path":"README.md"}`, "openai-community/gpt2"},
		{"web_fetch", `{"url":"https://example.org/spec"}`, "https://example.org/spec"},
		{"paper_read", `{"source":"https://arxiv.org/abs/2405.12345"}`, "https://arxiv.org/abs/2405.12345"},
	}
	for _, tc := range cases {
		if got := summarizeBtwToolArgs(tc.tool, json.RawMessage(tc.args)); got != tc.want {
			t.Errorf("summarizeBtwToolArgs(%q, %s) = %q, want %q", tc.tool, tc.args, got, tc.want)
		}
	}
}

func TestBtwRunner_ToolExecutionCallbacksAndBlockingEndToEnd(t *testing.T) {
	readTool := &btwStubTool{name: "read"}
	editTool := &btwStubTool{name: "edit"}

	var callNum atomic.Int32
	streamFn := func(_ context.Context, _ *ai.Model, _ ai.TranscriptContext, _ ai.StreamOptions) (*ai.AssistantMessageEventStream, error) {
		n := callNum.Add(1)
		if n == 1 {
			stream := ai.NewAssistantMessageEventStream()
			go func() {
				tcRead := ai.ToolCall{ID: "tc-read", Name: "read", Arguments: map[string]any{"path": "main.go"}}
				tcEdit := ai.ToolCall{ID: "tc-edit", Name: "edit", Arguments: map[string]any{"path": "main.go"}}
				final := &ai.AssistantMessage{
					Content:    []ai.AssistantContentBlock{tcRead, tcEdit},
					Provider:   "test",
					Model:      "test-model",
					StopReason: ai.StopReasonToolUse,
					Timestamp:  time.Now().UnixMilli(),
				}
				_ = stream.Push(ai.StartEvent{Partial: final})
				_ = stream.Push(ai.DoneEvent{Reason: ai.StopReasonToolUse, Message: final})
				stream.End(final)
			}()
			return stream, nil
		}
		return newBtwTextStream("done"), nil
	}

	parent, err := agent.NewAgent(agent.AgentOptions{
		InitialState: &agent.AgentInitialState{
			Model: &ai.Model{ID: "test-model", Input: []ai.ModelInputModality{ai.ModelInputText}},
			Tools: []agent.AgentTool{readTool, editTool},
		},
		StreamFn: streamFn,
	})
	if err != nil {
		t.Fatalf("NewAgent: %v", err)
	}

	var cbMu sync.Mutex
	var starts []string
	var ends []string
	doneCh := make(chan struct{}, 1)

	runner, err := NewBtwRunner(parent, BtwCallbacks{
		OnToolStart: func(id, name, summary string) {
			cbMu.Lock()
			starts = append(starts, id+":"+name+":"+summary)
			cbMu.Unlock()
		},
		OnToolEnd: func(id, name string, isError bool) {
			cbMu.Lock()
			tag := "ok"
			if isError {
				tag = "err"
			}
			ends = append(ends, id+":"+name+":"+tag)
			cbMu.Unlock()
		},
		OnDone: func() { doneCh <- struct{}{} },
	})
	if err != nil {
		t.Fatalf("NewBtwRunner: %v", err)
	}
	defer runner.Close()

	if err := runner.Send("check main.go"); err != nil {
		t.Fatalf("Send: %v", err)
	}
	select {
	case <-doneCh:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for OnDone")
	}

	if readTool.executed.Load() != 1 {
		t.Fatalf("readTool executed = %d, want 1", readTool.executed.Load())
	}
	if editTool.executed.Load() != 0 {
		t.Fatalf("editTool executed = %d, want 0 (must be blocked)", editTool.executed.Load())
	}

	cbMu.Lock()
	defer cbMu.Unlock()
	if !slices.Contains(starts, "tc-read:read:main.go") {
		t.Fatalf("OnToolStart missing tc-read summary, got %v", starts)
	}
	if !slices.Contains(ends, "tc-read:read:ok") || !slices.Contains(ends, "tc-edit:edit:err") {
		t.Fatalf("OnToolEnd = %v, want tc-read ok and tc-edit err", ends)
	}
}

func TestBtwRunner_CloseAbortsInFlightCleanly(t *testing.T) {
	started := make(chan struct{})
	streamFn := func(ctx context.Context, _ *ai.Model, _ ai.TranscriptContext, _ ai.StreamOptions) (*ai.AssistantMessageEventStream, error) {
		stream := ai.NewAssistantMessageEventStream()
		go func() {
			partial := &ai.AssistantMessage{
				Content:   []ai.AssistantContentBlock{ai.TextContent{Text: ""}},
				Provider:  "test",
				Model:     "test-model",
				Timestamp: time.Now().UnixMilli(),
			}
			_ = stream.Push(ai.StartEvent{Partial: partial})
			_ = stream.Push(ai.TextDeltaEvent{ContentIndex: 0, Delta: "partial ", Partial: partial})
			close(started)
			<-ctx.Done()
			aborted := &ai.AssistantMessage{
				Content:    []ai.AssistantContentBlock{ai.TextContent{Text: "partial "}},
				Provider:   "test",
				Model:      "test-model",
				StopReason: ai.StopReasonAborted,
				Timestamp:  time.Now().UnixMilli(),
			}
			_ = stream.Push(ai.ErrorEvent{Reason: ai.StopReasonAborted, Error: aborted})
			stream.End(aborted)
		}()
		return stream, nil
	}

	parent, err := agent.NewAgent(agent.AgentOptions{
		InitialState: &agent.AgentInitialState{
			Model: &ai.Model{ID: "test-model", Input: []ai.ModelInputModality{ai.ModelInputText}},
		},
		StreamFn: streamFn,
	})
	if err != nil {
		t.Fatalf("NewAgent: %v", err)
	}

	var doneCount, errCount atomic.Int32
	runner, err := NewBtwRunner(parent, BtwCallbacks{
		OnDone:  func() { doneCount.Add(1) },
		OnError: func(error) { errCount.Add(1) },
	})
	if err != nil {
		t.Fatalf("NewBtwRunner: %v", err)
	}

	if err := runner.Send("long running question"); err != nil {
		t.Fatalf("Send: %v", err)
	}

	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for stream start")
	}

	// Second Send while in-flight must be rejected.
	if err := runner.Send("concurrent question"); err == nil {
		t.Fatal("expected error when sending while turn is in flight")
	}

	// Close must abort cleanly and be idempotent.
	runner.Close()
	runner.Close()

	if doneCount.Load() != 0 {
		t.Fatalf("OnDone called %d times after Close, want 0", doneCount.Load())
	}
	if errCount.Load() != 0 {
		t.Fatalf("OnError called %d times after Close, want 0", errCount.Load())
	}
	if err := runner.Send("after close"); err == nil {
		t.Fatal("expected error when sending after Close")
	}
	if parent.IsStreaming() {
		t.Fatal("parent should not be streaming")
	}
}

func TestBtwRunner_CloseFromCallbacks(t *testing.T) {
	t.Run("close from OnDelta", func(t *testing.T) {
		streamFn := func(ctx context.Context, _ *ai.Model, _ ai.TranscriptContext, _ ai.StreamOptions) (*ai.AssistantMessageEventStream, error) {
			stream := ai.NewAssistantMessageEventStream()
			go func() {
				partial := &ai.AssistantMessage{
					Content:   []ai.AssistantContentBlock{ai.TextContent{Text: ""}},
					Provider:  "test",
					Model:     "test-model",
					Timestamp: time.Now().UnixMilli(),
				}
				_ = stream.Push(ai.StartEvent{Partial: partial})
				_ = stream.Push(ai.TextDeltaEvent{ContentIndex: 0, Delta: "chunk1", Partial: partial})
				<-ctx.Done()
				aborted := &ai.AssistantMessage{
					Content:    []ai.AssistantContentBlock{ai.TextContent{Text: "chunk1"}},
					Provider:   "test",
					Model:      "test-model",
					StopReason: ai.StopReasonAborted,
					Timestamp:  time.Now().UnixMilli(),
				}
				_ = stream.Push(ai.ErrorEvent{Reason: ai.StopReasonAborted, Error: aborted})
				stream.End(aborted)
			}()
			return stream, nil
		}

		parent, err := agent.NewAgent(agent.AgentOptions{
			InitialState: &agent.AgentInitialState{
				Model: &ai.Model{ID: "test-model", Input: []ai.ModelInputModality{ai.ModelInputText}},
			},
			StreamFn: streamFn,
		})
		if err != nil {
			t.Fatalf("NewAgent: %v", err)
		}

		closedInDelta := make(chan struct{})
		var runner *BtwRunner
		runner, err = NewBtwRunner(parent, BtwCallbacks{
			OnDelta: func(string) {
				runner.Close()
				select {
				case <-closedInDelta:
				default:
					close(closedInDelta)
				}
			},
		})
		if err != nil {
			t.Fatalf("NewBtwRunner: %v", err)
		}
		if err := runner.Send("hello"); err != nil {
			t.Fatalf("Send: %v", err)
		}
		select {
		case <-closedInDelta:
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for Close() inside OnDelta")
		}
	})

	t.Run("close from OnDone", func(t *testing.T) {
		parent, err := agent.NewAgent(agent.AgentOptions{
			InitialState: &agent.AgentInitialState{
				Model: &ai.Model{ID: "test-model", Input: []ai.ModelInputModality{ai.ModelInputText}},
			},
			StreamFn: func(_ context.Context, _ *ai.Model, _ ai.TranscriptContext, _ ai.StreamOptions) (*ai.AssistantMessageEventStream, error) {
				return newBtwTextStream("done"), nil
			},
		})
		if err != nil {
			t.Fatalf("NewAgent: %v", err)
		}

		closedInDone := make(chan struct{})
		var runner *BtwRunner
		runner, err = NewBtwRunner(parent, BtwCallbacks{
			OnDone: func() {
				runner.Close()
				close(closedInDone)
			},
		})
		if err != nil {
			t.Fatalf("NewBtwRunner: %v", err)
		}
		if err := runner.Send("hello"); err != nil {
			t.Fatalf("Send: %v", err)
		}
		select {
		case <-closedInDone:
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for Close() inside OnDone")
		}
	})
}

func TestBtwRunner_ProviderErrorStopReasonSurfacesOnErrorAndRollsBackFirstSent(t *testing.T) {
	var callNum atomic.Int32
	var mu sync.Mutex
	var prompts []string

	streamFn := func(_ context.Context, _ *ai.Model, transcript ai.TranscriptContext, _ ai.StreamOptions) (*ai.AssistantMessageEventStream, error) {
		mu.Lock()
		msgs := transcript.Messages()
		if u, ok := msgs[len(msgs)-1].(ai.UserMessage); ok {
			if blocks, ok := u.Content.(ai.UserContentBlocks); ok {
				for _, b := range blocks {
					if tc, ok := b.(ai.TextContent); ok {
						prompts = append(prompts, tc.Text)
					}
				}
			}
		}
		mu.Unlock()

		if callNum.Add(1) == 1 {
			stream := ai.NewAssistantMessageEventStream()
			go func() {
				failed := &ai.AssistantMessage{
					Provider:     "test",
					Model:        "test-model",
					StopReason:   ai.StopReasonError,
					ErrorMessage: "provider rate limit",
					Timestamp:    time.Now().UnixMilli(),
				}
				_ = stream.Push(ai.ErrorEvent{Reason: ai.StopReasonError, Error: failed})
				stream.End(failed)
			}()
			return stream, nil
		}
		return newBtwTextStream("recovered"), nil
	}

	parent, err := agent.NewAgent(agent.AgentOptions{
		InitialState: &agent.AgentInitialState{
			Model: &ai.Model{ID: "test-model", Input: []ai.ModelInputModality{ai.ModelInputText}},
		},
		StreamFn: streamFn,
	})
	if err != nil {
		t.Fatalf("NewAgent: %v", err)
	}

	errCh := make(chan error, 1)
	doneCh := make(chan struct{}, 1)
	runner, err := NewBtwRunner(parent, BtwCallbacks{
		OnError: func(e error) { errCh <- e },
		OnDone:  func() { doneCh <- struct{}{} },
	})
	if err != nil {
		t.Fatalf("NewBtwRunner: %v", err)
	}
	defer runner.Close()

	if err := runner.Send("first try"); err != nil {
		t.Fatalf("Send 1: %v", err)
	}
	select {
	case gotErr := <-errCh:
		if !strings.Contains(gotErr.Error(), "provider rate limit") {
			t.Fatalf("OnError = %q, want provider rate limit", gotErr.Error())
		}
	case <-doneCh:
		t.Fatal("OnDone must not fire when assistant turn ends with StopReasonError")
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for OnError")
	}

	// Retry after failed first turn must still wrap with <btw-side-conversation>.
	if err := runner.Send("second try"); err != nil {
		t.Fatalf("Send 2: %v", err)
	}
	select {
	case <-doneCh:
	case gotErr := <-errCh:
		t.Fatalf("unexpected OnError on retry: %v", gotErr)
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for OnDone on retry")
	}

	mu.Lock()
	defer mu.Unlock()
	if len(prompts) != 2 {
		t.Fatalf("prompts len = %d, want 2", len(prompts))
	}
	if !strings.Contains(prompts[1], "<btw-side-conversation>") {
		t.Fatalf("retry prompt after failed first turn missing <btw-side-conversation>: %q", prompts[1])
	}
}

func TestBtwRunner_NonCloseContextCanceledSurfacesOnError(t *testing.T) {
	streamFn := func(_ context.Context, _ *ai.Model, _ ai.TranscriptContext, _ ai.StreamOptions) (*ai.AssistantMessageEventStream, error) {
		return nil, context.Canceled
	}
	parent, err := agent.NewAgent(agent.AgentOptions{
		InitialState: &agent.AgentInitialState{
			Model: &ai.Model{ID: "test-model", Input: []ai.ModelInputModality{ai.ModelInputText}},
		},
		StreamFn: streamFn,
	})
	if err != nil {
		t.Fatalf("NewAgent: %v", err)
	}

	errCh := make(chan error, 1)
	doneCh := make(chan struct{}, 1)
	runner, err := NewBtwRunner(parent, BtwCallbacks{
		OnError: func(e error) { errCh <- e },
		OnDone:  func() { doneCh <- struct{}{} },
	})
	if err != nil {
		t.Fatalf("NewBtwRunner: %v", err)
	}
	defer runner.Close()

	if err := runner.Send("cancel test"); err != nil {
		t.Fatalf("Send: %v", err)
	}
	select {
	case gotErr := <-errCh:
		if gotErr == nil {
			t.Fatal("expected non-nil error")
		}
	case <-doneCh:
		t.Fatal("OnDone must not fire when streamFn returns context.Canceled without Close()")
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for OnError")
	}
}

func TestBtwRunner_ToolStateIsolation(t *testing.T) {
	dir := t.TempDir()
	sampleFile := filepath.Join(dir, "sample.txt")
	if err := os.WriteFile(sampleFile, []byte("hello btw\n"), 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	parentTracker := filetracking.NewTracker()
	parentJobs := jobs.NewManager()
	parentShellState := tools.NewShellState(dir)

	parentBash := &tools.BashTool{
		CWD:            dir,
		BackgroundJobs: parentJobs,
		Tracker:        parentTracker,
		ShellState:     parentShellState,
	}
	parentRead := &tools.ReadTool{
		CWD:     dir,
		Tracker: parentTracker,
	}

	var callNum atomic.Int32
	streamFn := func(_ context.Context, _ *ai.Model, _ ai.TranscriptContext, _ ai.StreamOptions) (*ai.AssistantMessageEventStream, error) {
		if callNum.Add(1) == 1 {
			stream := ai.NewAssistantMessageEventStream()
			go func() {
				tc := ai.ToolCall{ID: "tc-r1", Name: "read", Arguments: map[string]any{"path": sampleFile}}
				final := &ai.AssistantMessage{
					Content:    []ai.AssistantContentBlock{tc},
					Provider:   "test",
					Model:      "test-model",
					StopReason: ai.StopReasonToolUse,
					Timestamp:  time.Now().UnixMilli(),
				}
				_ = stream.Push(ai.StartEvent{Partial: final})
				_ = stream.Push(ai.DoneEvent{Reason: ai.StopReasonToolUse, Message: final})
				stream.End(final)
			}()
			return stream, nil
		}
		return newBtwTextStream("ok"), nil
	}

	parent, err := agent.NewAgent(agent.AgentOptions{
		InitialState: &agent.AgentInitialState{
			Model: &ai.Model{ID: "test-model", Input: []ai.ModelInputModality{ai.ModelInputText}},
			Tools: []agent.AgentTool{parentBash, parentRead},
		},
		StreamFn: streamFn,
	})
	if err != nil {
		t.Fatalf("NewAgent: %v", err)
	}

	doneCh := make(chan struct{}, 1)
	errCh := make(chan error, 1)
	runner, err := NewBtwRunner(parent, BtwCallbacks{
		OnDone:  func() { doneCh <- struct{}{} },
		OnError: func(e error) { errCh <- e },
	})
	if err != nil {
		t.Fatalf("NewBtwRunner: %v", err)
	}
	defer runner.Close()

	// Verify schemas remain identical to parent for KV-cache hits.
	sideTools := runner.sideAgent.Tools()
	if len(sideTools) != 2 {
		t.Fatalf("sideTools len = %d, want 2", len(sideTools))
	}
	if sideTools[0].Schema().Description != parentBash.Schema().Description {
		t.Fatalf("isolated bash Schema().Description changed: %q vs %q",
			sideTools[0].Schema().Description, parentBash.Schema().Description)
	}

	if err := runner.Send("read sample.txt"); err != nil {
		t.Fatalf("Send: %v", err)
	}
	select {
	case <-doneCh:
	case e := <-errCh:
		t.Fatalf("unexpected OnError: %v", e)
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for OnDone")
	}

	// Parent's file tracker must not record the side-conversation read.
	if st, ok := parentTracker.StateTracker().GetTrackedState(sampleFile); ok && st.ResidentInHistory {
		t.Fatalf("parent tracker was mutated by side-conversation read: %+v", st)
	}
}

func TestBtwRunner_NilParentNilModelAndSystemPromptOverride(t *testing.T) {
	if _, err := NewBtwRunner(nil, BtwCallbacks{}); err == nil {
		t.Fatal("expected error for nil parent")
	}

	parent, err := agent.NewAgent(agent.AgentOptions{
		InitialState: &agent.AgentInitialState{
			Model:        &ai.Model{ID: "test-model", Input: []ai.ModelInputModality{ai.ModelInputText}},
			SystemPrompt: "initial-sys",
		},
		StreamFn: func(_ context.Context, _ *ai.Model, _ ai.TranscriptContext, _ ai.StreamOptions) (*ai.AssistantMessageEventStream, error) {
			return newBtwTextStream("ok"), nil
		},
	})
	if err != nil {
		t.Fatalf("NewAgent: %v", err)
	}
	parent.SetSystemPrompt("override-sys")

	runner, err := NewBtwRunner(parent, BtwCallbacks{})
	if err != nil {
		t.Fatalf("NewBtwRunner: %v", err)
	}
	if got, ok := runner.sideAgent.SystemPromptOverride(); !ok || got != "override-sys" {
		t.Fatalf("sideAgent.SystemPromptOverride() = (%q, %v), want (%q, true)", got, ok, "override-sys")
	}
	runner.Close()

	parent.SetModel(nil)
	if _, err := NewBtwRunner(parent, BtwCallbacks{}); err == nil {
		t.Fatal("expected error when parent.Model() is nil")
	}
}

type btwUnwrappableTool struct {
	agent.AgentTool
	descOverride string
}

func (w *btwUnwrappableTool) Schema() ai.ToolSchema {
	s := w.AgentTool.Schema()
	if w.descOverride != "" {
		s.Description = w.descOverride
	}
	return s
}

func (w *btwUnwrappableTool) Unwrap() agent.AgentTool { return w.AgentTool }

func TestBtwRunner_UnwrapsSessionLikeToolsAndForwardsArgumentMethods(t *testing.T) {
	dir := t.TempDir()
	sampleFile := filepath.Join(dir, "wrapped.txt")
	if err := os.WriteFile(sampleFile, []byte("wrapped ok\n"), 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	parentTracker := filetracking.NewTracker()
	parentJobs := jobs.NewManager()
	parentShellState := tools.NewShellState(dir)

	rawBash := &tools.BashTool{
		CWD:            dir,
		BackgroundJobs: parentJobs,
		Tracker:        parentTracker,
		ShellState:     parentShellState,
	}
	rawRead := &tools.ReadTool{
		CWD:     dir,
		Tracker: parentTracker,
	}

	wrappedBash := &btwUnwrappableTool{AgentTool: rawBash, descOverride: "loadout-bash-desc"}
	wrappedRead := &btwUnwrappableTool{AgentTool: rawRead, descOverride: "loadout-read-desc"}

	var callNum atomic.Int32
	streamFn := func(_ context.Context, _ *ai.Model, _ ai.TranscriptContext, _ ai.StreamOptions) (*ai.AssistantMessageEventStream, error) {
		if callNum.Add(1) == 1 {
			stream := ai.NewAssistantMessageEventStream()
			go func() {
				tc := ai.ToolCall{ID: "tc-wrapped-read", Name: "read", Arguments: map[string]any{"path": sampleFile}}
				final := &ai.AssistantMessage{
					Content:    []ai.AssistantContentBlock{tc},
					Provider:   "test",
					Model:      "test-model",
					StopReason: ai.StopReasonToolUse,
					Timestamp:  time.Now().UnixMilli(),
				}
				_ = stream.Push(ai.StartEvent{Partial: final})
				_ = stream.Push(ai.DoneEvent{Reason: ai.StopReasonToolUse, Message: final})
				stream.End(final)
			}()
			return stream, nil
		}
		return newBtwTextStream("ok"), nil
	}

	parent, err := agent.NewAgent(agent.AgentOptions{
		InitialState: &agent.AgentInitialState{
			Model: &ai.Model{ID: "test-model", Input: []ai.ModelInputModality{ai.ModelInputText}},
			Tools: []agent.AgentTool{wrappedBash, wrappedRead},
		},
		StreamFn: streamFn,
	})
	if err != nil {
		t.Fatalf("NewAgent: %v", err)
	}

	doneCh := make(chan struct{}, 1)
	errCh := make(chan error, 1)
	runner, err := NewBtwRunner(parent, BtwCallbacks{
		OnDone:  func() { doneCh <- struct{}{} },
		OnError: func(e error) { errCh <- e },
	})
	if err != nil {
		t.Fatalf("NewBtwRunner: %v", err)
	}
	defer runner.Close()

	sideTools := runner.sideAgent.Tools()
	if len(sideTools) != 2 {
		t.Fatalf("sideTools len = %d, want 2", len(sideTools))
	}
	if sideTools[0].Schema().Description != "loadout-bash-desc" {
		t.Fatalf("wrapped bash Schema().Description = %q, want %q", sideTools[0].Schema().Description, "loadout-bash-desc")
	}
	if sideTools[1].Schema().Description != "loadout-read-desc" {
		t.Fatalf("wrapped read Schema().Description = %q, want %q", sideTools[1].Schema().Description, "loadout-read-desc")
	}

	// Verify ArgumentSchema and PrepareArguments are forwarded on the isolated bash wrapper.
	argProvider, ok := sideTools[0].(interface{ ArgumentSchema() json.RawMessage })
	if !ok || len(argProvider.ArgumentSchema()) == 0 {
		t.Fatalf("isolated bash missing non-empty ArgumentSchema()")
	}
	preparer, ok := sideTools[0].(agent.ArgumentPreparer)
	if !ok {
		t.Fatalf("isolated bash does not implement agent.ArgumentPreparer")
	}
	prepared, err := preparer.PrepareArguments(json.RawMessage(`{"command":"ls","run_in_background":false}`))
	if err != nil {
		t.Fatalf("PrepareArguments: %v", err)
	}
	if !strings.Contains(string(prepared), `"background"`) {
		t.Fatalf("PrepareArguments did not normalize run_in_background alias: %s", prepared)
	}

	if err := runner.Send("read wrapped.txt"); err != nil {
		t.Fatalf("Send: %v", err)
	}
	select {
	case <-doneCh:
	case e := <-errCh:
		t.Fatalf("unexpected OnError: %v", e)
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for OnDone")
	}

	if st, ok := parentTracker.StateTracker().GetTrackedState(sampleFile); ok && st.ResidentInHistory {
		t.Fatalf("parent tracker mutated through wrapped read tool: %+v", st)
	}
}
