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
		ProviderMeta: ai.ProviderMetadata{ProviderID: "radiance", Reasoning: true},
	}
	var c cutOffResponses
	msg := &agent.AssistantMessage{
		StopReason:   ai.StopReasonError,
		ErrorMessage: `400 unsupported_value: reasoning_effort="medium" not allowed; supported values are: 'low', 'high', 'xhigh'`,
	}
	// answerForModel no longer emits a user-role notice on StopReasonError and does not reset cut-off counters.
	c.inARow.Store(1)
	if notice := c.answerForModel(msg, 32768, model); notice != nil {
		t.Fatalf("expected no user-role notice from answerForModel on StopReasonError, got %+v", notice)
	}
	if c.inARow.Load() != 1 {
		t.Fatalf("unrelated or unsupported StopReasonError must not reset inARow, got %d", c.inARow.Load())
	}
	c.inARow.Store(0)

	if !c.learnUnsupportedThinking(msg, model) {
		t.Fatalf("expected learnUnsupportedThinking to succeed")
	}
	// Shared *ai.Model must NEVER be mutated in place.
	if model.ThinkingLevelMap != nil {
		t.Fatalf("shared model.ThinkingLevelMap was mutated: %+v", model.ThinkingLevelMap)
	}
	// Cloned model carries learned ThinkingLevelMap.
	cloned := c.applyLearnedThinking(model)
	if cloned == model {
		t.Fatalf("expected shallow clone from applyLearnedThinking")
	}
	if got := ai.ClampThinkingLevel(cloned, ai.ThinkingMedium); got == ai.ThinkingMedium {
		t.Fatalf("expected medium to be clamped away on cloned model, got %q", got)
	}
	// nearestSupportedThinking steps DOWN from medium -> low rather than clamping UP to high.
	if got := c.thinkingLevelForModel(ai.ThinkingMedium, model); got != ai.ThinkingLow {
		t.Fatalf("thinkingLevelForModel(medium) = %q, want %q (step down)", got, ai.ThinkingLow)
	}
}

func TestParseSupportedThinkingLevels_PreservesNoneAndRejectsUnrelatedUnsupportedValue(t *testing.T) {
	nemoErr := `400 unsupported_value: invalid reasoning_effort. expected one of ["none", "minimal", "low", "high", "max"]`
	wire := parseSupportedThinkingLevelWire(nemoErr)
	if wire[ai.ThinkingOff] != "none" {
		t.Fatalf("wire[ThinkingOff] = %q, want %q", wire[ai.ThinkingOff], "none")
	}
	model := &ai.Model{
		ID:           "nemo",
		ProviderMeta: ai.ProviderMetadata{ProviderID: "radiance", Reasoning: true},
	}
	var c cutOffResponses
	msg := &agent.AssistantMessage{StopReason: ai.StopReasonError, ErrorMessage: nemoErr}
	if !c.learnUnsupportedThinking(msg, model) {
		t.Fatal("expected learnUnsupportedThinking to record nemo levels")
	}
	cloned := c.applyLearnedThinking(model)
	if got := cloned.ThinkingLevelMap[ai.ThinkingOff]; got == nil || *got != "none" {
		t.Fatalf("cloned ThinkingLevelMap[off] = %v, want \"none\"", got)
	}

	// Unrelated unsupported_value errors must NEVER match or poison thinking levels.
	unrelated := []string{
		`400 unsupported_value: tool_choice="foo" is not supported. Supported values are: 'none', 'auto'`,
		`400 unsupported_value: image_detail="ultra" is not supported. Supported values are: 'low', 'high', 'auto'`,
		`400 unsupported_value: verbosity="extreme" is not supported. Supported values are: 'low', 'medium', 'high'`,
	}
	for _, errMsg := range unrelated {
		if got := parseSupportedThinkingLevels(errMsg); got != nil {
			t.Fatalf("parseSupportedThinkingLevels(%q) = %v, want nil", errMsg, got)
		}
	}
}

func TestUnsupportedThinkingRecoveryInSessionRecovery(t *testing.T) {
	errMsg := `400 unsupported_value: reasoning_effort="medium" is not supported. Supported values are: 'low', 'high', 'xhigh'`
	h := newRecoveryHarness(t, harnessOptions{maxTokens: 32768, reasoning: true},
		func([]ai.Message) *ai.AssistantMessage {
			return &ai.AssistantMessage{
				StopReason:   ai.StopReasonError,
				ErrorMessage: errMsg,
				Provider:     "faux",
				Model:        "faux-1",
			}
		},
		fauxReply("Recovered!", ai.StopReasonStop, 0),
	)
	if err := h.session.SetThinkingLevel(ai.ThinkingMedium); err != nil {
		t.Fatal(err)
	}
	levels := recordThinkingLevels(h)
	promptHarness(t, h, "hello")
	if got := h.provider.callCount(); got != 2 {
		t.Fatalf("provider calls = %d, want 2", got)
	}
	if got := cutOffNotices(h); got != 0 {
		t.Fatalf("expected 0 user-role cut-off notices, got %d", got)
	}
	if got, want := levels(), []string{"medium", "low"}; !slices.Equal(got, want) {
		t.Fatalf("levels = %v, want %v", got, want)
	}
	if last := lastAssistant(h); last == nil || last.StopReason != ai.StopReasonStop {
		t.Fatalf("last assistant = %+v, want normal stop", last)
	}
}
