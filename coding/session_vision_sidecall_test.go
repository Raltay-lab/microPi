package coding

import (
	"context"
	"strings"
	"testing"

	"github.com/MichaelKinsy/PiG/agent"
	"github.com/MichaelKinsy/PiG/ai"
)

// µPi: guards Session.inspectImageSidecall's 1536-token budget and explicit truncation notice
// when the vision sidecall terminates with StopReasonLength.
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

	stopReason = ai.StopReasonStop
	out, err := sess.inspectImageSidecall(context.Background(), "page-1.png", img, "Read Table 1")
	if err != nil {
		t.Fatalf("inspectImageSidecall (stop): %v", err)
	}
	if gotMaxTokens != 1536 {
		t.Fatalf("MaxTokens = %d, want 1536", gotMaxTokens)
	}
	if out != "Table 1 shows accuracy 92.4%." {
		t.Fatalf("unexpected normal output: %q", out)
	}

	stopReason = ai.StopReasonLength
	outLen, err := sess.inspectImageSidecall(context.Background(), "page-1.png", img, "Read Table 1")
	if err != nil {
		t.Fatalf("inspectImageSidecall (length): %v", err)
	}
	if !strings.Contains(outLen, "Table 1 shows accuracy 92.4%.") || !strings.Contains(outLen, "truncated at max token limit") {
		t.Fatalf("expected truncation notice on StopReasonLength, got %q", outLen)
	}
}
