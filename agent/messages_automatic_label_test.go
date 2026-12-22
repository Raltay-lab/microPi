package agent

import (
	"strings"
	"testing"

	"github.com/MichaelKinsy/PiG/ai"
)

// Guards µPi's header on harness messages: a job report, check report or output-limit notice reaches the model as a user message, so it
// must say the user did not write it. An extension's custom message stays as Pi sends it, and the stored message is not changed.
func TestConvertToLLMLabelsAutomaticMessages(t *testing.T) {
	first := func(msgs []ai.Message) string {
		t.Helper()
		if len(msgs) != 1 {
			t.Fatalf("got %d messages, want 1", len(msgs))
		}
		user, ok := msgs[0].(ai.UserMessage)
		if !ok {
			t.Fatalf("message is %T, want a user message", msgs[0])
		}
		blocks, ok := user.Content.(ai.UserContentBlocks)
		if !ok {
			t.Fatalf("content is %T, want blocks", user.Content)
		}
		var text []string
		for _, block := range blocks {
			if part, ok := block.(ai.TextContent); ok {
				text = append(text, part.Text)
			}
		}
		return strings.Join(text, "\n")
	}
	custom := func(customType, content string) AgentMessage {
		return AgentMessage{Custom: map[string]any{"role": RoleCustom, "customType": customType, "content": content}}
	}

	for customType, label := range automaticMessageLabels {
		stored := custom(customType, "body")
		got := first(ConvertToLLM([]AgentMessage{stored}))
		want := "[Automatic µPi message: " + label + "]"
		if !strings.HasPrefix(got, want) || !strings.HasSuffix(got, "body") {
			t.Errorf("%s: model sees %q, want the header %q then the body", customType, got, want)
		}
		if stored.Custom["content"] != "body" {
			t.Errorf("%s: the stored message was changed to %v", customType, stored.Custom["content"])
		}
	}

	if got := first(ConvertToLLM([]AgentMessage{custom("some-extension", "body")})); got != "body" {
		t.Errorf("extension message is %q, want it unchanged", got)
	}
}
