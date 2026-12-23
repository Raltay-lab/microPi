package ai

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"slices"
	"testing"
)

// µPi: guards the zai-coding provider, the international Z.AI Coding Plan (ai/zai_coding.go).

func TestZaiCodingProviderListsThePlanModels(t *testing.T) {
	if !slices.Contains(ListProviders(), "zai-coding") {
		t.Fatalf("zai-coding is not a built-in provider: %v", ListProviders())
	}
	// The plan's models (the z.ai FAQ), and only those: a model outside the plan is refused as well.
	want := []string{"glm-5.3", "glm-5.3-flash", "glm-5.4"}
	var ids []string
	for _, model := range ListModels("zai-coding") {
		ids = append(ids, model.ID)
	}
	if !slices.Equal(ids, want) {
		t.Fatalf("model ids = %v, want %v", ids, want)
	}
	for _, tc := range []struct {
		id                         string
		input                      []string
		inCost, outCost, cacheRead float64
	}{
		{"glm-5.3", []string{"text"}, 1.4, 4.4, 0.26},
		{"glm-5.3-flash", []string{"text", "image"}, 0.15, 0.5, 0.03},
		{"glm-5.4", []string{"text", "image"}, 1.4, 4.4, 0.26},
	} {
		t.Run(tc.id, func(t *testing.T) {
			model, ok := LookupModelExact("zai-coding/" + tc.id)
			if !ok {
				t.Fatalf("zai-coding/%s is not in the catalog", tc.id)
			}
			if model.Provider != "zai-coding" || model.API != APIOpenAICompletions || model.BaseURL != zaiCodingBaseURL || !model.Reasoning {
				t.Errorf("routing = %+v", model)
			}
			if model.ContextWindow != 1_000_000 || model.MaxOutputTokens != 131_072 {
				t.Errorf("limits = %d/%d, want 1000000/131072", model.ContextWindow, model.MaxOutputTokens)
			}
			if model.InputCostPerMTokens != tc.inCost || model.OutputCostPerMTokens != tc.outCost || model.CacheReadCost != tc.cacheRead {
				t.Errorf("cost = %v/%v/%v, want %v/%v/%v", model.InputCostPerMTokens, model.OutputCostPerMTokens, model.CacheReadCost, tc.inCost, tc.outCost, tc.cacheRead)
			}
			if !slices.Equal(model.Capabilities, tc.input) {
				t.Errorf("input = %v, want %v", model.Capabilities, tc.input)
			}
			// The wire behavior of the Coding Plan endpoint, as the `zai` models carry it.
			compat := model.Compat
			if compat == nil || compat.ThinkingFormat != "zai" || compat.MaxTokensField != "max_tokens" || compat.SupportsReasoningEffort == nil || !*compat.SupportsReasoningEffort ||
				compat.SupportsStore == nil || *compat.SupportsStore || compat.ZaiToolStream == nil || !*compat.ZaiToolStream {
				t.Errorf("compat = %+v", compat)
			}
			// The plan models always think: low, high and max are the levels, and `off` is explicitly unsupported, as on the `zai` rows.
			if levels := GetSupportedThinkingLevels(model.ToModel()); !slices.Equal(levels, []ModelThinkingLevel{"low", "high", "max"}) {
				t.Errorf("thinking levels = %v, want [low high max]", levels)
			}
			// An image model carries the catalog's conservative resize profile, a text-only model has no limits.
			images := slices.Contains(tc.input, "image")
			if !reflect.DeepEqual(model.InputLimits, catalogImageInputLimits(images)) {
				t.Errorf("InputLimits = %+v for input %v", model.InputLimits, tc.input)
			}
			if images && !reflect.DeepEqual(model.InputLimits.Images.Resize, &ModelImageResizeOptions{MaxWidth: 2000, MaxHeight: 2000, MaxBytes: 4718592, JPEGQuality: 80}) {
				t.Errorf("resize = %+v for input %v", model.InputLimits.Images.Resize, tc.input)
			}
		})
	}
}

func TestZaiCodingCredentialAndNames(t *testing.T) {
	clearEnvKeyVars(t)
	env := map[string]string{"ZAI_CODING_API_KEY": "plan-key"}
	if got := FindEnvKeys("zai-coding", env); !slices.Equal(got, []string{"ZAI_CODING_API_KEY"}) {
		t.Errorf("FindEnvKeys = %v", got)
	}
	if got := GetEnvAPIKey("zai-coding", env); got != "plan-key" {
		t.Errorf("GetEnvAPIKey = %q", got)
	}
	auth, err := BuiltinProviderAuth("zai-coding")
	if err != nil || auth.APIKey == nil || auth.APIKey.Name != "Z.AI Coding API key" {
		t.Fatalf("auth = %+v, %v; want the API-key method \"Z.AI Coding API key\"", auth, err)
	}
	if got := ProviderDisplayName("zai-coding"); got != "Z.AI Coding" {
		t.Errorf("display name = %q", got)
	}
	if got := APIKeyProviderName("zai-coding"); got != "Z.AI Coding" {
		t.Errorf("APIKeyProviderName = %q, want the display name /login lists", got)
	}
	if got := ProviderBaseURL("zai-coding"); got != zaiCodingBaseURL {
		t.Errorf("base URL = %q, want %q", got, zaiCodingBaseURL)
	}
}

// TestZaiNoPlanRefusalIsExplainedAndNotRetried guards what a key with no plan behind it needs: the error says why
// (code 1113 reads the same on every endpoint and from every client), and it is not retried.
func TestZaiNoPlanRefusalIsExplainedAndNotRetried(t *testing.T) {
	const openAIEnvelope = `{"error":{"code":"1113","message":"Insufficient balance or no resource package. Please recharge."}}`
	const anthropicEnvelope = `{"type":"error","error":{"type":"rate_limit_error","code":"1113","message":"Insufficient balance"}}`
	const unquotedEnvelope = `{"error":{"code":1113,"message":"Insufficient balance"}}`
	plain := openAIHTTPError(429, []byte(openAIEnvelope)).Error()
	if IsRetryableAssistantError(AssistantMessage{StopReason: StopReasonError, ErrorMessage: plain}) {
		t.Fatalf("code 1113 is retried as transient: %q", plain)
	}
	for _, host := range []string{"api.z.ai", "open.bigmodel.cn"} {
		for _, body := range []string{openAIEnvelope, anthropicEnvelope, unquotedEnvelope} {
			got := explainZaiPlanRefusal(openAIHTTPError(429, []byte(body)), host, []byte(body)).Error()
			if want := openAIHTTPError(429, []byte(body)).Error() + "\n" + zaiNoPlanHint; got != want {
				t.Errorf("%s: error = %q, want %q", host, got, want)
			}
			if IsRetryableAssistantError(AssistantMessage{StopReason: StopReasonError, ErrorMessage: got}) {
				t.Errorf("%s: the explained error is retried", host)
			}
		}
	}
	for _, tc := range []struct{ name, host, body string }{
		{"another host", "api.openai.com", openAIEnvelope},
		{"the plan's usage limit", "api.z.ai", `{"error":{"code":"1308","message":"Your API usage has reached the plan's usage limit."}}`},
		{"a nearby code", "api.z.ai", `{"error":{"code":"11130","message":"Insufficient balance"}}`},
		{"an error without a code", "api.z.ai", `{"error":{"message":"rate limited"}}`},
	} {
		t.Run(tc.name+" is left alone", func(t *testing.T) {
			err := openAIHTTPError(429, []byte(tc.body))
			if got := explainZaiPlanRefusal(err, tc.host, []byte(tc.body)); !errors.Is(got, err) || got.Error() != openAIHTTPError(429, []byte(tc.body)).Error() {
				t.Fatalf("error = %q, want it unchanged", got)
			}
		})
	}
}

// TestZaiThinkingDisabledGuardAndHostCompat guards H6 (suppressing thinking:{type:"disabled"} when
// thinkingLevelMap["off"] is explicitly nil), zai-coding compat detection, and isZaiHost port/apex normalization.
func TestZaiThinkingDisabledGuardAndHostCompat(t *testing.T) {
	capture := func(t *testing.T, model *Model, thinking ThinkingLevel) map[string]any {
		t.Helper()
		sentinel := errors.New("captured")
		var raw []byte
		provider := NewOpenAIProvider(OpenAIConfig{
			BaseURL:       model.ProviderMeta.BaseURL,
			APIKey:        "plan-key",
			Model:         model.ID,
			ModelMetadata: model,
			ProviderID:    model.ProviderMeta.ProviderID,
			Compat:        model.ProviderMeta.Compat,
		})
		transcript := NormalizeContext(Context{
			Messages: []Message{UserMessage{Content: UserText("hello")}},
		})
		_, err := provider.Stream(context.Background(), transcript, StreamOptions{
			IsReasoning: true,
			Thinking:    thinking,
			OnPayload: func(payload any, _ *Model) (any, error) {
				var mErr error
				raw, mErr = json.Marshal(payload)
				if mErr != nil {
					return nil, mErr
				}
				return nil, sentinel
			},
		})
		if !errors.Is(err, sentinel) {
			t.Fatalf("expected captured sentinel error, got %v", err)
		}
		var body map[string]any
		if err := json.Unmarshal(raw, &body); err != nil {
			t.Fatalf("unmarshal payload: %v", err)
		}
		return body
	}

	for _, id := range []string{"glm-5.3", "glm-5.4"} {
		gen, ok := LookupModelExact("zai-coding/" + id)
		if !ok {
			t.Fatalf("zai-coding/%s not found", id)
		}
		offBody := capture(t, gen.ToModel(), ThinkingLevel(ThinkingOff))
		if _, hasThinking := offBody["thinking"]; hasThinking {
			t.Fatalf("%s with off=nil must omit thinking field, got %v", id, offBody["thinking"])
		}
		highBody := capture(t, gen.ToModel(), ThinkingLevelHigh)
		th, ok := highBody["thinking"].(map[string]any)
		if !ok || th["type"] != "enabled" || th["clear_thinking"] != false {
			t.Fatalf("%s with high thinking unexpected thinking field: %v", id, highBody["thinking"])
		}
		if highBody["reasoning_effort"] != "high" {
			t.Fatalf("%s with high thinking reasoning_effort = %v, want high", id, highBody["reasoning_effort"])
		}
	}

	// Absent "off" entry must still emit thinking:{type:"disabled"}.
	zaiNoOff := &Model{
		ID:    "glm-absent-off",
		Input: []string{"text"},
		Capabilities: ModelCapabilities{
			MaxThinking: ThinkingLevelHigh,
		},
		ProviderMeta: ProviderMetadata{
			ProviderID: "zai",
			API:        APIOpenAICompletions,
			BaseURL:    "https://api.z.ai/api/paas/v4",
			Reasoning:  true,
			Compat:     &OpenAICompat{ThinkingFormat: "zai", SupportsReasoningEffort: new(true)},
		},
	}
	absentBody := capture(t, zaiNoOff, ThinkingLevel(ThinkingOff))
	th, ok := absentBody["thinking"].(map[string]any)
	if !ok || th["type"] != "disabled" {
		t.Fatalf("expected thinking:{type:disabled} when off is absent, got %v", absentBody["thinking"])
	}

	// detectOpenAICompletionsCompat must recognize zai-coding even without a Z.AI base URL.
	compat := detectOpenAICompletionsCompat("zai-coding", "https://proxy.example.com/v1", "glm-5.4")
	if compat.ThinkingFormat != "zai" || compat.MaxTokensField != "max_tokens" || *compat.SupportsStore {
		t.Fatalf("unexpected zai-coding compat: %+v", compat)
	}

	// isZaiHost must normalize ports, casing, trailing dots, and apex bigmodel.cn.
	for _, host := range []string{"api.z.ai", "api.z.ai:443", "API.Z.AI:443", "api.z.ai.", "bigmodel.cn", "bigmodel.cn:443", "open.bigmodel.cn", "open.bigmodel.cn:443"} {
		if !isZaiHost(host) {
			t.Errorf("expected isZaiHost(%q) = true", host)
		}
	}
	for _, host := range []string{"api.openai.com", "notbigmodel.cn", "z.ai", "evil-api.z.ai"} {
		if isZaiHost(host) {
			t.Errorf("expected isZaiHost(%q) = false", host)
		}
	}
}
