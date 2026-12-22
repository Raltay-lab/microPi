package coding

import (
	"context"
	"strings"
	"testing"

	"github.com/MichaelKinsy/PiG/agent"
	"github.com/MichaelKinsy/PiG/ai"
)

// µPi: guards Session.inspectImageSidecall's upstream default 512-token budget, per-session
// ImageBudgetOverrides override (used by builtin:feynman), reset to 512, and explicit truncation
// notice when the vision sidecall terminates with StopReasonLength.
func TestInspectImageSidecallMaxTokensAndLengthNotice(t *testing.T) {
	model := &ai.Model{
		ID:           "vision-test",
		Input:        []string{"text", "image"},
		Capabilities: ai.ModelCapabilities{SupportsImages: true},
	}

	var gotMaxTokens int
	var stopReason ai.StopReason

	streamFn := func(_ context.Context, _ *ai.Model, _ ai.TranscriptContext, opts ai.StreamOptions) (*ai.AssistantMessageEventStream, error) {
		gotMaxTokens = opts.MaxTokens
		stream := ai.NewAssistantMessageEventStream()
		go func() {
			msg := ai.AssistantMessage{
				Content:    []ai.AssistantContentBlock{ai.TextContent{Text: "Table 1 shows accuracy 92.4%."}},
				StopReason: stopReason,
			}
			_ = stream.Push(ai.DoneEvent{Reason: stopReason, Message: &msg})
			stream.End(&msg)
		}()
		return stream, nil
	}

	ag, err := agent.NewAgent(agent.AgentOptions{
		InitialState: &agent.AgentInitialState{
			Model: model,
		},
		StreamFn: streamFn,
	})
	if err != nil {
		t.Fatalf("NewAgent: %v", err)
	}
	sess := &Session{agent: ag}
	img := ai.ImageContent{MimeType: "image/png", Data: "AAAA"}

	// Default session keeps upstream 512-token vision sidecall limit.
	stopReason = ai.StopReasonStop
	out, err := sess.inspectImageSidecall(context.Background(), "page-1.png", img, "Read Table 1")
	if err != nil {
		t.Fatalf("inspectImageSidecall (default): %v", err)
	}
	if gotMaxTokens != 512 {
		t.Fatalf("default MaxTokens = %d, want 512", gotMaxTokens)
	}
	if out != "Table 1 shows accuracy 92.4%." {
		t.Fatalf("unexpected normal output: %q", out)
	}

	// Per-session override raises MaxTokens (e.g. builtin:feynman -> 1536).
	sess.SetImageBudgets(ImageBudgetOverrides{VisionSidecallMaxTokens: 1536})
	if _, err := sess.inspectImageSidecall(context.Background(), "page-1.png", img, "Read Table 1"); err != nil {
		t.Fatalf("inspectImageSidecall (override): %v", err)
	}
	if gotMaxTokens != 1536 {
		t.Fatalf("overridden MaxTokens = %d, want 1536", gotMaxTokens)
	}

	// Clearing overrides restores upstream 512-token default.
	sess.SetImageBudgets(ImageBudgetOverrides{})
	if _, err := sess.inspectImageSidecall(context.Background(), "page-1.png", img, "Read Table 1"); err != nil {
		t.Fatalf("inspectImageSidecall (reset): %v", err)
	}
	if gotMaxTokens != 512 {
		t.Fatalf("reset MaxTokens = %d, want 512", gotMaxTokens)
	}

	// StopReasonLength appends truncation guidance regardless of budget.
	stopReason = ai.StopReasonLength
	outLen, err := sess.inspectImageSidecall(context.Background(), "page-1.png", img, "Read Table 1")
	if err != nil {
		t.Fatalf("inspectImageSidecall (length): %v", err)
	}
	if !strings.Contains(outLen, "Table 1 shows accuracy 92.4%.") || !strings.Contains(outLen, "truncated at max token limit") {
		t.Fatalf("expected truncation notice on StopReasonLength, got %q", outLen)
	}
}
