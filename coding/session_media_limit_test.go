// SPDX-License-Identifier: MIT

package coding

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/MichaelKinsy/PiG/agent"
	"github.com/MichaelKinsy/PiG/ai"
	"github.com/MichaelKinsy/PiG/internal/codingagent/compaction"
)

func countImagesInLLMMessages(messages []ai.Message) int {
	return compaction.MeasureLLMMedia(messages).ImageCount
}

func TestMediaLimitParseExplicitCapsAndRejections(t *testing.T) {
	cases := []struct {
		name string
		err  string
		want mediaLimitError
	}{
		{
			name: "maximum allowed images colon",
			err:  "400 maximum allowed images: 4",
			want: mediaLimitError{kind: mediaLimitCount, explicit: 4},
		},
		{
			name: "too_many_images at most",
			err:  "too_many_images: at most 5 images are allowed per request",
			want: mediaLimitError{kind: mediaLimitCount, explicit: 5},
		},
		{
			name: "images greater than",
			err:  "invalid request: images > 3",
			want: mediaLimitError{kind: mediaLimitCount, explicit: 3},
		},
		{
			name: "limit of N images",
			err:  "400 bad request: exceeded limit of 2 images",
			want: mediaLimitError{kind: mediaLimitCount, explicit: 2},
		},
		{
			name: "maximum number of images per request is",
			err:  "maximum number of images per request is 6",
			want: mediaLimitError{kind: mediaLimitCount, explicit: 6},
		},
		{
			name: "too_many_images with limit",
			err:  "413 too_many_images (limit: 4)",
			want: mediaLimitError{kind: mediaLimitCount, explicit: 4},
		},
		{
			name: "generic too_many_images without count",
			err:  "400 too_many_images: request rejected",
			want: mediaLimitError{kind: mediaLimitCount, explicit: 0},
		},
		{
			name: "413 payload too large",
			err:  "413 Payload Too Large",
			want: mediaLimitError{kind: mediaLimitPayloadBytes},
		},
		{
			name: "request entity too large",
			err:  "Request Entity Too Large",
			want: mediaLimitError{kind: mediaLimitPayloadBytes},
		},
		{
			name: "request too large",
			err:  "API error: request too large",
			want: mediaLimitError{kind: mediaLimitPayloadBytes},
		},
		{
			name: "body too large",
			err:  "http error: body too large",
			want: mediaLimitError{kind: mediaLimitPayloadBytes},
		},
		{
			name: "unrelated 400 error",
			err:  "400 unsupported_value: reasoning_effort=\"medium\"",
			want: mediaLimitError{},
		},
		{
			name: "unrelated 500 error",
			err:  "500 internal server error",
			want: mediaLimitError{},
		},
		{
			name: "zero explicit cap ignored",
			err:  "maximum allowed images: 0",
			want: mediaLimitError{},
		},
		{
			name: "bare 413 without HTTP context ignored",
			err:  "failed at line 413 while decoding json",
			want: mediaLimitError{},
		},
		{
			name: "HTTP 413 status matched",
			err:  "HTTP/1.1 413 from gateway",
			want: mediaLimitError{kind: mediaLimitPayloadBytes},
		},
		{
			name: "status code 413 matched",
			err:  "request failed with status code: 413",
			want: mediaLimitError{kind: mediaLimitPayloadBytes},
		},
		{
			name: "error 413 matched",
			err:  "upstream error 413",
			want: mediaLimitError{kind: mediaLimitPayloadBytes},
		},
		{
			name: "image dimension error excluded",
			err:  "exceeds maximum image dimension",
			want: mediaLimitError{},
		},
		{
			name: "image pixel error excluded",
			err:  "exceeded image pixel limit",
			want: mediaLimitError{},
		},
		{
			name: "image resolution error excluded",
			err:  "exceeds image resolution",
			want: mediaLimitError{},
		},
		{
			name: "image width height format aspect excluded",
			err:  "exceeds maximum image width/height/format/aspect ratio",
			want: mediaLimitError{},
		},
		{
			name: "image exceeds size MB excluded",
			err:  "HTTP 400: image exceeds 5 MB",
			want: mediaLimitError{},
		},
		{
			name: "image exceeds size KB compact excluded",
			err:  "image exceeds 512KB",
			want: mediaLimitError{},
		},
		{
			name: "image exceeds size GB excluded",
			err:  "image exceeds 1 GB",
			want: mediaLimitError{},
		},
		{
			name: "image exceeds bytes excluded",
			err:  "image exceeds 1048576 bytes",
			want: mediaLimitError{},
		},
		{
			name: "image exceeds px excluded",
			err:  "image exceeds 4096 px",
			want: mediaLimitError{},
		},
		{
			name: "image exceeds pixels excluded",
			err:  "image exceeds 4096 pixels",
			want: mediaLimitError{},
		},
		{
			name: "image exceeds dimensions WxH excluded",
			err:  "image exceeds 1024x768",
			want: mediaLimitError{},
		},
		{
			name: "image exceeds percent excluded",
			err:  "image exceeds 100%",
			want: mediaLimitError{},
		},
		{
			name: "image exceeds with non-count keyword excluded",
			err:  "image exceeds 2 due to unsupported format",
			want: mediaLimitError{},
		},
		{
			name: "image_count exceeds despite non-count keyword elsewhere",
			err:  "400: image_count exceeds 4. Reduce image size or count.",
			want: mediaLimitError{kind: mediaLimitCount, explicit: 4},
		},
		{
			name: "num_images greater-or-equal despite non-count keyword elsewhere",
			err:  "400: NUM_IMAGES >= 8 (reduce payload size)",
			want: mediaLimitError{kind: mediaLimitCount, explicit: 8},
		},
		{
			name: "exceeded maximum image size MB excluded",
			err:  "exceeded maximum image size of 5 MB",
			want: mediaLimitError{},
		},
		{
			name: "exceeded rate limit for image generation excluded",
			err:  "exceeded rate limit for image generation",
			want: mediaLimitError{},
		},
		{
			name: "exceeded image quota excluded",
			err:  "exceeded quota for image requests",
			want: mediaLimitError{},
		},
		{
			name: "exceeded image token limit excluded",
			err:  "exceeded maximum image tokens limit",
			want: mediaLimitError{},
		},
		{
			name: "exceeded image payload size with 413 classified as payloadBytes",
			err:  "HTTP 413: exceeded maximum image payload size of 20 MiB",
			want: mediaLimitError{kind: mediaLimitPayloadBytes},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := parseMediaLimitError(tc.err); got != tc.want {
				t.Fatalf("parseMediaLimitError(%q) = %+v, want %+v", tc.err, got, tc.want)
			}
		})
	}

	// Structured FailureResponse.Status == 413 is recognized even with vague error text.
	frMsg := &agent.AssistantMessage{
		StopReason:      ai.StopReasonError,
		ErrorMessage:    "request rejected by proxy",
		FailureResponse: &ai.FailureResponse{Status: 413},
	}
	if got := parseMediaLimitMessage(frMsg); got != (mediaLimitError{kind: mediaLimitPayloadBytes}) {
		t.Fatalf("parseMediaLimitMessage(FailureResponse 413) = %+v, want payloadBytes", got)
	}
}

func TestMediaLimitHeadroomAndFallbackHalving(t *testing.T) {
	// Headroom formula: max(1, floor(cap * 0.75)) for cap > 1, 1 for cap == 1.
	for capVal, want := range map[int]int{
		1:  1,
		2:  1,
		3:  2,
		4:  3,
		5:  3,
		8:  6,
		10: 7,
	} {
		if got := headroomImageCap(capVal); got != want {
			t.Fatalf("headroomImageCap(%d) = %d, want %d", capVal, got, want)
		}
	}

	// Values above math.MaxUint32 must not narrow to 0 on 64-bit platforms.
	if int64(^uint(0)>>1) > int64(^uint32(0)) {
		bigCap := int(uint64(1) << 32)
		if got, want := headroomImageCap(bigCap), int((uint64(3) << 30)); got != want {
			t.Fatalf("headroomImageCap(%d) = %d, want %d", bigCap, got, want)
		}
		plan, ok := planMediaLimitRecovery(
			mediaLimitError{kind: mediaLimitCount},
			compaction.LLMMediaUsage{ImageCount: bigCap},
			0,
		)
		if !ok || plan.maxImages != bigCap/2 {
			t.Fatalf("planMediaLimitRecovery(bigCap) = %+v, %v; want maxImages=%d, true", plan, ok, bigCap/2)
		}
	}

	// Fallback halving when no explicit count is in the error message.
	var state mediaLimitState
	model := &ai.Model{
		ID:           "vision-1",
		ProviderMeta: ai.ProviderMetadata{ProviderID: "prov", BaseURL: "https://api.example/v1"},
	}
	state.lastSent = compaction.LLMMediaUsage{ImageCount: 6, ImageBytes: 60_000, BaseBytes: 1_000}
	errMsg := &agent.AssistantMessage{StopReason: ai.StopReasonError, ErrorMessage: "400 too_many_images"}

	if !state.willRecover(errMsg) {
		t.Fatal("expected willRecover to be true for 6 images with generic too_many_images")
	}
	if !state.learn(errMsg, model) {
		t.Fatal("expected learn to tighten limit")
	}
	eff := state.effectiveLimits(model, nil)
	if eff.Images == nil || eff.Images.MaxPerRequest != 3 {
		t.Fatalf("effective max images after fallback halving = %+v, want 3", eff.Images)
	}
	// Learned image-count caps (including non-explicit halving) survive clearSessionLimits().
	state.clearSessionLimits()
	effAfterClear := state.effectiveLimits(model, nil)
	if effAfterClear.Images.MaxPerRequest != 3 {
		t.Fatalf("after clearSessionLimits, max images = %d, want 3 (preserved across compaction)", effAfterClear.Images.MaxPerRequest)
	}
}

func TestMediaLimitPayloadByteBudgetHalvingAndRouteIsolation(t *testing.T) {
	var state mediaLimitState
	modelA := &ai.Model{
		ID:           "vision-1",
		ProviderMeta: ai.ProviderMetadata{ProviderID: "prov", BaseURL: "https://a.example/v1"},
		InputLimits:  &ai.ModelInputLimits{MaxRequestBytes: 30 * 1024 * 1024, Images: &ai.ModelImageInputLimits{MaxPerRequest: 12}},
	}
	modelB := &ai.Model{
		ID:           "vision-1",
		ProviderMeta: ai.ProviderMetadata{ProviderID: "prov", BaseURL: "https://b.example/v1"},
		InputLimits:  &ai.ModelInputLimits{MaxRequestBytes: 30 * 1024 * 1024, Images: &ai.ModelImageInputLimits{MaxPerRequest: 12}},
	}

	// 413 with 0 images must not trigger recovery.
	state.lastSent = compaction.LLMMediaUsage{ImageCount: 0, ImageBytes: 0, BaseBytes: 20_000}
	err413 := &agent.AssistantMessage{StopReason: ai.StopReasonError, ErrorMessage: "413 payload too large"}
	if state.willRecover(err413) || state.learn(err413, modelA) {
		t.Fatal("413 with 0 images must not recover")
	}

	// 413 with 4 images totaling 400 KiB halves image bytes to 200 KiB (+ baseBytes).
	state.lastSent = compaction.LLMMediaUsage{ImageCount: 4, ImageBytes: 400_000, BaseBytes: 5_000}
	if !state.learn(err413, modelA) {
		t.Fatal("expected 413 with images to learn tighter byte budget")
	}
	eff := state.effectiveLimits(modelA, modelA.InputLimits)
	if got, want := eff.MaxRequestBytes, 5_000+200_000; got != want {
		t.Fatalf("MaxRequestBytes = %d, want %d", got, want)
	}
	if modelA.InputLimits.MaxRequestBytes != 30*1024*1024 {
		t.Fatalf("shared modelA.InputLimits was mutated: %d", modelA.InputLimits.MaxRequestBytes)
	}

	// Clearing session limits removes the byte budget; explicit route caps survive and stay route-scoped.
	explicitMsg := &agent.AssistantMessage{StopReason: ai.StopReasonError, ErrorMessage: "400 maximum allowed images: 4"}
	state.lastSent = compaction.LLMMediaUsage{ImageCount: 6, ImageBytes: 400_000, BaseBytes: 5_000}
	if !state.learn(explicitMsg, modelA) {
		t.Fatal("expected explicit cap learning to succeed")
	}
	state.clearSessionLimits()

	effA := state.effectiveLimits(modelA, modelA.InputLimits)
	if effA.MaxRequestBytes != 30*1024*1024 {
		t.Fatalf("expected session byte budget cleared, got %d", effA.MaxRequestBytes)
	}
	if effA.Images.MaxPerRequest != 3 {
		t.Fatalf("expected explicit route cap 3 to survive clearSessionLimits, got %d", effA.Images.MaxPerRequest)
	}
	effB := state.effectiveLimits(modelB, modelB.InputLimits)
	if effB.Images.MaxPerRequest != compaction.DefaultMaxWorkingSetImages {
		t.Fatalf("expected route cap not to leak to different baseURL, got %d", effB.Images.MaxPerRequest)
	}
}

func TestMediaLimitResetSessionPreservesRouteCaps(t *testing.T) {
	var state mediaLimitState
	model := &ai.Model{
		ID:           "vision-1",
		ProviderMeta: ai.ProviderMetadata{ProviderID: "prov", BaseURL: "https://a.example/v1"},
		InputLimits:  &ai.ModelInputLimits{MaxRequestBytes: 30 * 1024 * 1024, Images: &ai.ModelImageInputLimits{MaxPerRequest: 12}},
	}
	state.lastSent = compaction.LLMMediaUsage{ImageCount: 6, ImageBytes: 400_000, BaseBytes: 5_000}
	if !state.learn(&agent.AssistantMessage{StopReason: ai.StopReasonError, ErrorMessage: "400 maximum allowed images: 4"}, model) {
		t.Fatal("expected route cap learning to succeed")
	}
	if !state.learn(&agent.AssistantMessage{StopReason: ai.StopReasonError, ErrorMessage: "413 payload too large"}, model) {
		t.Fatal("expected byte budget learning to succeed")
	}
	state.sessionCap.maxImages = 2
	state.resetSession()

	if state.sessionCap != (learnedMediaLimit{}) {
		t.Fatalf("sessionCap not cleared: %+v", state.sessionCap)
	}
	if state.lastSent != (compaction.LLMMediaUsage{}) {
		t.Fatalf("lastSent not cleared: %+v", state.lastSent)
	}
	if state.retriesInARow != 0 {
		t.Fatalf("retriesInARow = %d, want 0", state.retriesInARow)
	}
	eff := state.effectiveLimits(model, model.InputLimits)
	if eff.Images.MaxPerRequest != 3 {
		t.Fatalf("route cap lost on resetSession: got %d, want 3", eff.Images.MaxPerRequest)
	}
	if eff.MaxRequestBytes != 30*1024*1024 {
		t.Fatalf("session byte cap not cleared on resetSession: got %d", eff.MaxRequestBytes)
	}
}

func TestSessionMediaLimitExplicitCapRetryWithoutMutatingModel(t *testing.T) {
	sharedLimits := &ai.ModelInputLimits{
		MaxRequestBytes: 30 * 1024 * 1024,
		Images:          &ai.ModelImageInputLimits{MaxPerRequest: 10},
	}
	var mu sync.Mutex
	var seenCounts []int

	h := newRecoveryHarness(t, harnessOptions{
		inputLimits: sharedLimits,
		settings:    `{"images":{"autoResize":false}}`,
	},
		func(req []ai.Message) *ai.AssistantMessage {
			mu.Lock()
			seenCounts = append(seenCounts, countImagesInLLMMessages(req))
			mu.Unlock()
			return &ai.AssistantMessage{
				StopReason:   ai.StopReasonError,
				ErrorMessage: "400 maximum allowed images: 4",
				Provider:     "faux",
				Model:        "faux-1",
				Timestamp:    time.Now().UnixMilli(),
			}
		},
		func(req []ai.Message) *ai.AssistantMessage {
			mu.Lock()
			seenCounts = append(seenCounts, countImagesInLLMMessages(req))
			mu.Unlock()
			return &ai.AssistantMessage{
				Content:    []ai.AssistantContentBlock{ai.TextContent{Text: "Recovered!"}},
				StopReason: ai.StopReasonStop,
				Provider:   "faux",
				Model:      "faux-1",
				Timestamp:  time.Now().UnixMilli(),
			}
		},
	)

	images := make([]ai.ImageContent, 6)
	fixture := sessionImageFixture(t)
	for i := range images {
		images[i] = fixture
	}
	if err := h.session.Prompt(context.Background(), "describe these images", &PromptOptions{Images: images}); err != nil {
		t.Fatal(err)
	}
	h.settle(t)

	mu.Lock()
	counts := append([]int(nil), seenCounts...)
	mu.Unlock()
	if len(counts) != 2 {
		t.Fatalf("provider calls = %d (%v), want 2", len(counts), counts)
	}
	if counts[0] != 6 {
		t.Fatalf("attempt 1 image count = %d, want 6", counts[0])
	}
	if counts[1] > 3 || counts[1] == 0 {
		t.Fatalf("attempt 2 image count = %d, want 1..3 (headroom from cap 4)", counts[1])
	}
	if sharedLimits.Images.MaxPerRequest != 10 {
		t.Fatalf("shared model InputLimits mutated: got %d, want 10", sharedLimits.Images.MaxPerRequest)
	}
	if last := lastAssistant(h); last == nil || last.StopReason != ai.StopReasonStop {
		t.Fatalf("last assistant = %+v, want normal stop", last)
	}
}

func TestSessionMediaLimit413PayloadRetry(t *testing.T) {
	var mu sync.Mutex
	var seenCounts []int
	var seenBytes []int

	h := newRecoveryHarness(t, harnessOptions{
		inputLimits: &ai.ModelInputLimits{
			MaxRequestBytes: 30 * 1024 * 1024,
			Images:          &ai.ModelImageInputLimits{MaxPerRequest: 10},
		},
		settings: `{"images":{"autoResize":false}}`,
	},
		func(req []ai.Message) *ai.AssistantMessage {
			usage := compaction.MeasureLLMMedia(req)
			mu.Lock()
			seenCounts = append(seenCounts, usage.ImageCount)
			seenBytes = append(seenBytes, usage.ImageBytes)
			mu.Unlock()
			return &ai.AssistantMessage{
				StopReason:   ai.StopReasonError,
				ErrorMessage: "413 payload too large",
				Provider:     "faux",
				Model:        "faux-1",
				Timestamp:    time.Now().UnixMilli(),
			}
		},
		func(req []ai.Message) *ai.AssistantMessage {
			usage := compaction.MeasureLLMMedia(req)
			mu.Lock()
			seenCounts = append(seenCounts, usage.ImageCount)
			seenBytes = append(seenBytes, usage.ImageBytes)
			mu.Unlock()
			return &ai.AssistantMessage{
				Content:    []ai.AssistantContentBlock{ai.TextContent{Text: "Smaller payload worked!"}},
				StopReason: ai.StopReasonStop,
				Provider:   "faux",
				Model:      "faux-1",
				Timestamp:  time.Now().UnixMilli(),
			}
		},
	)

	big := ai.ImageContent{Data: strings.Repeat("A", 16*1024), MimeType: "image/png"}
	images := []ai.ImageContent{big, big, big, big}
	if err := h.session.Prompt(context.Background(), "analyze images", &PromptOptions{Images: images}); err != nil {
		t.Fatal(err)
	}
	h.settle(t)

	mu.Lock()
	counts := append([]int(nil), seenCounts...)
	bytesSeen := append([]int(nil), seenBytes...)
	mu.Unlock()
	if len(counts) != 2 {
		t.Fatalf("provider calls = %d (%v), want 2", len(counts), counts)
	}
	if counts[0] != 4 || counts[1] >= counts[0] || bytesSeen[1] >= bytesSeen[0] {
		t.Fatalf("expected 413 retry to shrink request: counts=%v bytes=%v", counts, bytesSeen)
	}
	if last := lastAssistant(h); last == nil || last.StopReason != ai.StopReasonStop {
		t.Fatalf("last assistant = %+v, want normal stop", last)
	}
}

func TestSessionMediaLimitBoundedTermination(t *testing.T) {
	t.Run("stops when explicit cap cannot shrink further", func(t *testing.T) {
		var mu sync.Mutex
		var seenCounts []int
		reject := func(req []ai.Message) *ai.AssistantMessage {
			mu.Lock()
			seenCounts = append(seenCounts, countImagesInLLMMessages(req))
			mu.Unlock()
			return &ai.AssistantMessage{
				StopReason:   ai.StopReasonError,
				ErrorMessage: "400 maximum allowed images: 4",
				Provider:     "faux",
				Model:        "faux-1",
				Timestamp:    time.Now().UnixMilli(),
			}
		}
		h := newRecoveryHarness(t, harnessOptions{settings: `{"images":{"autoResize":false}}`}, reject, reject, reject, reject)
		fixture := sessionImageFixture(t)
		images := []ai.ImageContent{fixture, fixture, fixture, fixture, fixture, fixture}
		if err := h.session.Prompt(context.Background(), "go", &PromptOptions{Images: images}); err != nil {
			t.Fatal(err)
		}
		h.settle(t)

		mu.Lock()
		counts := append([]int(nil), seenCounts...)
		mu.Unlock()
		if len(counts) != 2 {
			t.Fatalf("expected exactly 2 attempts (6 -> 3 then stop), got %d: %v", len(counts), counts)
		}
		if counts[0] != 6 || counts[1] != 3 {
			t.Fatalf("unexpected counts = %v, want [6 3]", counts)
		}
	})

	t.Run("stops when zero images sent", func(t *testing.T) {
		reject := fauxError("400 maximum allowed images: 4")
		h := newRecoveryHarness(t, harnessOptions{settings: `{"retry":{"enabled":false}}`}, reject, reject, reject)
		if err := h.session.Prompt(context.Background(), "no images here"); err != nil {
			t.Fatal(err)
		}
		h.settle(t)
		if got := h.provider.callCount(); got != 1 {
			t.Fatalf("expected 1 call with 0 images, got %d", got)
		}
	})

	t.Run("stops after halving down to 1 image", func(t *testing.T) {
		var mu sync.Mutex
		var seenCounts []int
		reject := func(req []ai.Message) *ai.AssistantMessage {
			mu.Lock()
			seenCounts = append(seenCounts, countImagesInLLMMessages(req))
			mu.Unlock()
			return &ai.AssistantMessage{
				StopReason:   ai.StopReasonError,
				ErrorMessage: "400 too_many_images",
				Provider:     "faux",
				Model:        "faux-1",
				Timestamp:    time.Now().UnixMilli(),
			}
		}
		h := newRecoveryHarness(t, harnessOptions{settings: `{"images":{"autoResize":false},"retry":{"enabled":false}}`}, reject, reject, reject, reject, reject)
		fixture := sessionImageFixture(t)
		images := []ai.ImageContent{fixture, fixture, fixture, fixture}
		if err := h.session.Prompt(context.Background(), "go", &PromptOptions{Images: images}); err != nil {
			t.Fatal(err)
		}
		h.settle(t)

		mu.Lock()
		counts := append([]int(nil), seenCounts...)
		mu.Unlock()
		// 4 -> 2 -> 1 -> stop (cannot halve 1 below 1).
		if len(counts) != 3 || counts[0] != 4 || counts[1] != 2 || counts[2] != 1 {
			t.Fatalf("unexpected counts = %v, want [4 2 1]", counts)
		}
	})

	t.Run("declined dedicated recovery does not fall through to generic retry", func(t *testing.T) {
		h := newRecoveryHarness(t, harnessOptions{settings: `{"retry":{"enabled":true,"maxRetries":3}}`})
		// 413 with 0 images: media-limit matches but cannot shrink; must NOT fall through to retry.
		msg := &agent.AssistantMessage{
			StopReason:      ai.StopReasonError,
			ErrorMessage:    "HTTP/1.1 413 payload too large",
			FailureResponse: &ai.FailureResponse{Status: 413},
		}
		if h.session.willRetryAfterAgentEnd(msg) {
			t.Fatal("willRetryAfterAgentEnd must not fall through to retry after media-limit matched")
		}
		h.session.lastAssistantMessage = msg
		cont, err := h.session.handlePostAgentRun(context.Background())
		if err != nil || cont {
			t.Fatalf("handlePostAgentRun fell through on declined media-limit: cont=%v err=%v", cont, err)
		}
		// unsupported_value with retries exhausted: must NOT fall through to retry.
		h.session.cutOffResponses.unsupportedInARow.Store(2)
		thinkMsg := &agent.AssistantMessage{
			StopReason:   ai.StopReasonError,
			ErrorMessage: "400 unsupported_value: reasoning_effort. Supported values are: 'low', 'high'",
		}
		if h.session.willRetryAfterAgentEnd(thinkMsg) {
			t.Fatal("willRetryAfterAgentEnd must not fall through to retry after unsupported-thinking matched")
		}
		h.session.lastAssistantMessage = thinkMsg
		cont, err = h.session.handlePostAgentRun(context.Background())
		if err != nil || cont {
			t.Fatalf("handlePostAgentRun fell through on declined unsupported-thinking: cont=%v err=%v", cont, err)
		}
	})
}

// µPi: guards that mediaLimitState.effectiveLimitsWithDefault composes per-session working-set
// image caps (such as builtin:feynman's 24-image ceiling) with adaptive 400/413 learned limits,
// lower explicit API caps, and MICROPI_MAX_REQUEST_IMAGES precedence.
func TestMediaLimitEffectiveLimitsWithDefault(t *testing.T) {
	model := &ai.Model{
		ID:           "vision-high-cap",
		ProviderMeta: ai.ProviderMetadata{ProviderID: "openai"},
		InputLimits: &ai.ModelInputLimits{
			MaxRequestBytes: 50 * 1024 * 1024,
			Images:          &ai.ModelImageInputLimits{MaxPerRequest: 600},
		},
	}

	var state mediaLimitState
	// Unlearned route uses per-session defaultCap=24 instead of upstream 8.
	if got := state.effectiveLimitsWithDefault(model, model.InputLimits, 24).Images.MaxPerRequest; got != 24 {
		t.Fatalf("unlearned defaultCap=24 MaxPerRequest = %d, want 24", got)
	}
	// Explicit lower model API cap is never exceeded.
	lowerModel := &ai.Model{
		ID:           "vision-low-cap",
		ProviderMeta: ai.ProviderMetadata{ProviderID: "openai"},
		InputLimits: &ai.ModelInputLimits{
			Images: &ai.ModelImageInputLimits{MaxPerRequest: 12},
		},
	}
	if got := state.effectiveLimitsWithDefault(lowerModel, lowerModel.InputLimits, 24).Images.MaxPerRequest; got != 12 {
		t.Fatalf("lower API cap with defaultCap=24 = %d, want 12", got)
	}

	// Simulate sending 20 images and receiving a 400 explicit cap of 12 -> learned cap 9 (< 24).
	imgMsgs := make([]ai.Message, 20)
	for i := range imgMsgs {
		imgMsgs[i] = ai.UserMessage{Content: ai.UserContentBlocks{ai.ImageContent{MimeType: "image/png", Data: "AAAA"}}}
	}
	state.recordSent(imgMsgs)
	errMsg := &agent.AssistantMessage{
		StopReason:   ai.StopReasonError,
		ErrorMessage: "400 invalid_request: at most 12 images allowed",
	}
	if !state.learn(errMsg, model) {
		t.Fatal("expected learn to tighten route cap on explicit 400 error")
	}
	if got := state.effectiveLimitsWithDefault(model, model.InputLimits, 24).Images.MaxPerRequest; got != 9 {
		t.Fatalf("learned cap with defaultCap=24 MaxPerRequest = %d, want 9", got)
	}

	// Simulate 413 payload-too-large tightening session byte budget below model's 50 MiB cap.
	bigPayload := strings.Repeat("A", 16*1024)
	state.recordSent([]ai.Message{
		ai.UserMessage{Content: ai.UserContentBlocks{ai.ImageContent{MimeType: "image/png", Data: bigPayload}}},
	})
	err413 := &agent.AssistantMessage{
		StopReason:      ai.StopReasonError,
		ErrorMessage:    "HTTP 413 payload too large",
		FailureResponse: &ai.FailureResponse{Status: 413},
	}
	if !state.learn(err413, model) {
		t.Fatal("expected learn to tighten byte cap on 413")
	}
	eff413 := state.effectiveLimitsWithDefault(model, model.InputLimits, 24)
	if eff413.MaxRequestBytes >= model.InputLimits.MaxRequestBytes {
		t.Fatalf("expected 413 tightened MaxRequestBytes < %d, got %d", model.InputLimits.MaxRequestBytes, eff413.MaxRequestBytes)
	}

	// MICROPI_MAX_REQUEST_IMAGES env override takes precedence over defaultCap on an unlearned route.
	var envState mediaLimitState
	t.Setenv("MICROPI_MAX_REQUEST_IMAGES", "10")
	if got := envState.effectiveLimitsWithDefault(model, model.InputLimits, 24).Images.MaxPerRequest; got != 10 {
		t.Fatalf("env override with defaultCap=24 = %d, want 10", got)
	}
}
