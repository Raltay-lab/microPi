package ai

// µPi: the international Z.AI Coding Plan as a provider of its own. Pi's `zai` provider already sends requests to
// that plan's endpoint (z.ai documents `/login zai` for Pi), but it is named as a plain API key and carries a
// pay-as-you-go model set. `zai-coding` names the plan the way `zai-coding-cn` does and lists the plan's models.

import (
	"encoding/json"
	"errors"
	"net"
	"strings"
)

const zaiCodingBaseURL = "https://api.z.ai/api/coding/paas/v4"

func init() {
	GeneratedProviders = append(GeneratedProviders, "zai-coding")
	GeneratedModels = append(GeneratedModels, zaiCodingGeneratedModels()...)
}

// ZaiCodingProvider is the built-in "zai-coding" provider: the international Z.AI Coding Plan.
func ZaiCodingProvider() *ModelsProvider { return builtinProvider("zai-coding") }

// zaiCodingCompat is the wire behavior of the Coding Plan endpoint, the one the `zai` models carry.
func zaiCodingCompat() *ModelCompat {
	f, t := false, true
	return &ModelCompat{
		SupportsReasoningEffort: &t,
		SupportsStore:           &f,
		MaxTokensField:          "max_tokens",
		ThinkingFormat:          "zai",
		SupportsStrictMode:      &t,
		ZaiToolStream:           &t,
	}
}

// zaiCodingThinkingMap is the ladder models.dev lists for every plan model, efforts low, high and max. `off` is
// explicitly null: these models always think, and z.ai rejects a disabled `thinking` with code 1210. Without the map
// "off" would count as supported and be sent.
func zaiCodingThinkingMap() map[ModelThinkingLevel]*string {
	low, high, max := "low", "high", "max"
	return map[ModelThinkingLevel]*string{
		"off":     nil,
		"minimal": nil,
		"low":     &low,
		"medium":  nil,
		"high":    &high,
		"xhigh":   nil,
		"max":     &max,
	}
}

// zaiCodingGeneratedModels lists the models every GLM Coding Plan includes (the z.ai FAQ: GLM-5.4, GLM-5.3 and
// GLM-5.3-Flash) with the limits of models.dev's `zai-coding-plan` entries. The rates are the pay-as-you-go API's:
// the plan is a subscription, and z.ai's `GET /models` returns ids only, so nothing can refresh these at runtime.
func zaiCodingGeneratedModels() []GeneratedModel {
	type spec struct {
		id, name              string
		images                bool
		inCost, outCost, read float64
	}
	specs := []spec{
		{"glm-5.3", "GLM-5.3", false, 1.4, 4.4, 0.26},
		{"glm-5.3-flash", "GLM-5.3-Flash", true, 0.15, 0.5, 0.03},
		{"glm-5.4", "GLM-5.4", true, 1.4, 4.4, 0.26},
	}
	out := make([]GeneratedModel, 0, len(specs))
	for _, s := range specs {
		caps := []string{"text"}
		if s.images {
			caps = []string{"text", "image"}
		}
		out = append(out, GeneratedModel{
			ID:                   s.id,
			Provider:             "zai-coding",
			DisplayName:          s.name,
			API:                  APIOpenAICompletions,
			BaseURL:              zaiCodingBaseURL,
			Compat:               zaiCodingCompat(),
			ThinkingLevelMap:     zaiCodingThinkingMap(),
			InputLimits:          catalogImageInputLimits(s.images),
			ContextWindow:        1_000_000,
			MaxOutputTokens:      131_072,
			InputCostPerMTokens:  s.inCost,
			OutputCostPerMTokens: s.outCost,
			CacheReadCost:        s.read,
			Reasoning:            true,
			Capabilities:         caps,
		})
	}
	return out
}

// zaiErrorCode reads the business code of a Z.AI error body, `{"error":{"code":"1113","message":"..."}}`. Z.AI
// quotes the code; an unquoted one reads the same. Anything else is "".
func zaiErrorCode(body []byte) string {
	var envelope struct {
		Error struct {
			Code json.RawMessage `json:"code"`
		} `json:"error"`
	}
	if json.Unmarshal(body, &envelope) != nil {
		return ""
	}
	return strings.Trim(string(envelope.Error.Code), `"`)
}

// zaiNoPlanHint explains Z.AI's business code 1113, "Insufficient balance or no resource package". A key with no
// plan behind it is refused the same way on every endpoint and from every client, and z.ai has typed its keys
// separately since October 2026: a Standard API key is billed pay-as-you-go and never uses plan quota.
const zaiNoPlanHint = "Z.AI code 1113: no GLM Coding Plan or account balance is attached to this key. Create it under the Coding Plan entry of the Z.AI (or BigModel) API key page; a Standard API key is billed pay-as-you-go and never uses plan quota."

// isZaiHost reports whether a request went to Z.AI: the international API or the China endpoint open.bigmodel.cn.
func isZaiHost(host string) bool {
	host = strings.ToLower(strings.TrimSpace(host))
	if strings.IndexByte(host, ':') >= 0 {
		if h, _, err := net.SplitHostPort(host); err == nil {
			host = h
		}
	}
	host = strings.TrimSuffix(host, ".")
	return host == "api.z.ai" || host == "bigmodel.cn" || strings.HasSuffix(host, ".bigmodel.cn")
}

// explainZaiPlanRefusal appends zaiNoPlanHint to a failed request's error when a Z.AI host answered code 1113, so the
// reason is read where the error is shown. Every other error is returned unchanged.
func explainZaiPlanRefusal(err error, host string, body []byte) error {
	providerErr, ok := errors.AsType[*providerError](err)
	if !ok || !isZaiHost(host) {
		return err
	}
	if zaiErrorCode(body) != "1113" {
		return err
	}
	providerErr.message = FormatProviderError(NormalizeProviderError(providerErr)) + "\n" + zaiNoPlanHint
	return err
}
