package coding

import (
	"slices"
	"testing"

	"github.com/MichaelKinsy/PiG/agent"
	"github.com/MichaelKinsy/PiG/ai"
)

func TestParseSupportedThinkingLevels(t *testing.T) {
	qwenErr := `400 unsupported_value: reasoning_effort="medium" is not supported. Supported values are: 'low', 'high', 'xhigh'`
	got := parseSupportedThinkingLevels(qwenErr)
	want := []ai.ModelThinkingLevel{ai.ThinkingLow, ai.ThinkingHigh, ai.ThinkingXHigh}
	if !slices.Equal(got, want) {
		t.Fatalf("qwen parse = %v, want %v", got, want)
	}

	nemoErr := `400 unsupported_value: invalid reasoning_effort. expected one of ["none", "minimal", "low", "high", "max"]`
	got2 := parseSupportedThinkingLevels(nemoErr)
	want2 := []ai.ModelThinkingLevel{ai.ThinkingOff, ai.ThinkingMinimal, ai.ThinkingLow, ai.ThinkingHigh, ai.ThinkingMax}
	if !slices.Equal(got2, want2) {
		t.Fatalf("nemo parse = %v, want %v", got2, want2)
	}

	if got3 := parseSupportedThinkingLevels("500 internal server error"); got3 != nil {
		t.Fatalf("expected nil for unrelated error, got %v", got3)
	}
}

func TestCutOffStepDownRespectsModelSupportedLevels(t *testing.T) {
	low, high, xhigh := "low", "high", "xhigh"
	model := &ai.Model{
		ID:           "qwen4",
		ProviderMeta: ai.ProviderMetadata{Reasoning: true},
		ThinkingLevelMap: map[ai.ModelThinkingLevel]*string{
			ai.ThinkingOff:     nil,
			ai.ThinkingMinimal: nil,
			ai.ThinkingLow:     &low,
			ai.ThinkingMedium:  nil,
			ai.ThinkingHigh:    &high,
			ai.ThinkingXHigh:   &xhigh,
			ai.ThinkingMax:     nil,
		},
	}

	var c cutOffResponses
	c.inARow.Store(1)
	if got := c.thinkingLevelForModel(ai.ThinkingHigh, model); got != ai.ThinkingLow {
		t.Fatalf("step down from high on qwen4 = %q, want %q (must skip unsupported medium)", got, ai.ThinkingLow)
	}
}

func TestUnsupportedThinkingErrorRecoveryLearnsLevels(t *testing.T) {
	model := &ai.Model{
		ID:           "qwen4-live",
		ProviderMeta: ai.ProviderMetadata{Reasoning: true},
	}
	var c cutOffResponses
	msg := &agent.AssistantMessage{
		StopReason:   ai.StopReasonError,
		ErrorMessage: `400 unsupported_value: reasoning_effort="medium" not allowed; supported values are: 'low', 'high', 'xhigh'`,
	}
	notice := c.answerForModel(msg, 32768, model)
	if notice == nil {
		t.Fatalf("expected recovery notice on unsupported_value thinking error")
	}
	if got := ai.ClampThinkingLevel(model, ai.ThinkingMedium); got == ai.ThinkingMedium {
		t.Fatalf("expected medium to be clamped away after learning supported levels, got %q", got)
	}
	if got := c.thinkingLevelForModel(ai.ThinkingMedium, model); got == ai.ThinkingMedium {
		t.Fatalf("expected thinkingLevelForModel to avoid unsupported medium, got %q", got)
	}
}
