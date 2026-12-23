// SPDX-License-Identifier: MIT

package compaction

import (
	"fmt"
	"math"
	"strings"
	"testing"

	"github.com/MichaelKinsy/PiG/agent"
	"github.com/MichaelKinsy/PiG/ai"
)

// Guards Item 9a: quarter-block hysteresis image eviction enforces MaxPerRequest and MaxRequestBytes,
// never mutates persisted messages, returns messages unchanged when within budget, respects
// MICROPI_IMAGE_EVICTION=0, and maintains ~96% prefix cache-warm hit rate across a 150-image
// conversation vs 0% for naive 1-by-1 sliding eviction.
func TestEvictImagesBlockCut_EmpiricalHysteresisAndSafety(t *testing.T) {
	limits := &ai.ModelInputLimits{
		MaxRequestBytes: 32 * 1024 * 1024,
		Images:          &ai.ModelImageInputLimits{MaxPerRequest: 100},
	}

	// 1. Under budget: zero mutation and identical slice returned.
	small := make([]agent.AgentMessage, 5)
	for i := range small {
		small[i] = agent.AgentMessage{
			User: &agent.UserMessage{
				Role: "user",
				Content: ai.UserContentBlocks{
					ai.ImageContent{Data: strings.Repeat("A", 1024), MimeType: "image/png"},
				},
			},
		}
	}
	gotSmall := EvictImagesBlockCut(small, limits)
	if &gotSmall[0] != &small[0] {
		t.Fatalf("expected unchanged slice when under budget")
	}

	// 2. Simulate 150-image conversation (mixed user & tool-result images) against 100-image / 32 MiB budget.
	// Compare prefix cache-hit rate: naive 1-by-1 sliding eviction vs quarter-block hysteresis.
	var conv []ai.Message
	var prevBlockEvicted, prevNaiveEvicted int
	blockCacheHits, naiveCacheHits := 0, 0
	evictionTurns := 0
	budgetViolations := 0

	payload := strings.Repeat("B", 16*1024) // 16 KiB per image
	for turn := 1; turn <= 150; turn++ {
		if turn%2 == 1 {
			conv = append(conv, ai.UserMessage{
				Content: ai.UserContentBlocks{
					ai.TextContent{Text: fmt.Sprintf("turn %d", turn)},
					ai.ImageContent{Data: payload, MimeType: "image/png"},
				},
			})
		} else {
			conv = append(conv, ai.ToolResultMessage{
				ToolCallID: fmt.Sprintf("tc-%d", turn),
				ToolName:   "read",
				Content: []ai.ToolResultMessageContent{
					ai.ImageContent{Data: payload, MimeType: "image/png"},
				},
			})
		}

		// Run quarter-block eviction on LLM messages.
		evictedMsgs := EvictImagesBlockCutLLM(conv, limits)
		remImages := countLLMImages(evictedMsgs)
		evictedCount := turn - remImages
		if remImages > limits.Images.MaxPerRequest {
			budgetViolations++
		}
		// Verify original conv was NEVER mutated.
		if countLLMImages(conv) != turn {
			t.Fatalf("turn %d: EvictImagesBlockCutLLM mutated input history!", turn)
		}

		if turn > limits.Images.MaxPerRequest {
			evictionTurns++
			// If the eviction cut did NOT advance since the previous turn, the entire previous
			// request prefix stayed byte-identical -> KV-cache hit!
			if evictedCount == prevBlockEvicted {
				blockCacheHits++
			}
			// Naive 1-by-1 eviction drops turn - 100 images (advances every single turn).
			naiveEvicted := turn - limits.Images.MaxPerRequest
			if naiveEvicted == prevNaiveEvicted {
				naiveCacheHits++
			}
			prevNaiveEvicted = naiveEvicted
		}
		prevBlockEvicted = evictedCount
	}

	if budgetViolations != 0 {
		t.Fatalf("expected 0 budget violations, got %d", budgetViolations)
	}
	blockHitRate := float64(blockCacheHits) * 100 / float64(evictionTurns)
	naiveHitRate := float64(naiveCacheHits) * 100 / float64(evictionTurns)
	if blockHitRate < 90.0 {
		t.Fatalf("expected >=90%% prefix cache hit rate with quarter-block hysteresis, got %.1f%%", blockHitRate)
	}
	if naiveHitRate != 0.0 {
		t.Fatalf("expected 0%% naive hit rate, got %.1f%%", naiveHitRate)
	}
	t.Logf("EMPIRICAL_9A: turns=150 over_budget_turns=%d block_cut_cache_hits=%d/%d (%.1f%%) vs naive_1by1=%d/%d (%.1f%%) budget_violations=%d",
		evictionTurns, blockCacheHits, evictionTurns, blockHitRate, naiveCacheHits, evictionTurns, naiveHitRate, budgetViolations)

	// 3. Byte-limit eviction (few images, huge payload exceeding MaxRequestBytes).
	byteLimits := &ai.ModelInputLimits{
		MaxRequestBytes: 40 * 1024,
		Images:          &ai.ModelImageInputLimits{MaxPerRequest: 100},
	}
	bigImgs := make([]agent.AgentMessage, 6)
	for i := range bigImgs {
		bigImgs[i] = agent.AgentMessage{
			User: &agent.UserMessage{
				Role: "user",
				Content: ai.UserContentBlocks{
					ai.ImageContent{Data: strings.Repeat("Z", 12*1024), MimeType: "image/jpeg"},
				},
			},
		}
	}
	outBytes := EvictImagesBlockCut(bigImgs, byteLimits)
	rem := 0
	for _, m := range outBytes {
		if m.User != nil {
			if blocks, ok := m.User.Content.(ai.UserContentBlocks); ok {
				for _, b := range blocks {
					if _, isImg := b.(ai.ImageContent); isImg {
						rem++
					}
				}
			}
		}
	}
	if rem >= len(bigImgs) || rem == 0 {
		t.Fatalf("expected byte-limit eviction to keep newest images within 40 KiB, kept=%d of %d", rem, len(bigImgs))
	}

	// 4. Kill-switch MICROPI_IMAGE_EVICTION=0.
	t.Setenv("MICROPI_IMAGE_EVICTION", "0")
	disabled := EvictImagesBlockCutLLM(conv, limits)
	if countLLMImages(disabled) != 150 {
		t.Fatalf("expected no eviction with MICROPI_IMAGE_EVICTION=0, remaining=%d", countLLMImages(disabled))
	}
}

func countLLMImages(msgs []ai.Message) int {
	n := 0
	for _, msg := range msgs {
		switch m := msg.(type) {
		case ai.UserMessage:
			if blocks, ok := m.Content.(ai.UserContentBlocks); ok {
				for _, b := range blocks {
					if isLLMUserImage(b) {
						n++
					}
				}
			}
		case ai.ToolResultMessage:
			for _, b := range m.Content {
				if isLLMToolImage(b) {
					n++
				}
			}
		}
	}
	return n
}

func TestEffectiveImageLimits_CapsHighAPILimits(t *testing.T) {
	if DefaultMaxWorkingSetImages != 8 {
		t.Fatalf("DefaultMaxWorkingSetImages = %d, want 8", DefaultMaxWorkingSetImages)
	}
	if !strings.Contains(evictedImageNotice, "re-read or re-attach") {
		t.Fatalf("evictedImageNotice should be neutral: %q", evictedImageNotice)
	}
	api := &ai.ModelInputLimits{
		MaxRequestBytes: 512 * 1024 * 1024,
		Images:          &ai.ModelImageInputLimits{MaxPerRequest: 600},
	}
	eff := EffectiveImageLimits(api)
	if eff.Images.MaxPerRequest != DefaultMaxWorkingSetImages {
		t.Fatalf("capped MaxPerRequest = %d, want %d", eff.Images.MaxPerRequest, DefaultMaxWorkingSetImages)
	}
	if api.Images.MaxPerRequest != 600 {
		t.Fatalf("EffectiveImageLimits mutated caller limits: %d", api.Images.MaxPerRequest)
	}
	// Lower explicit API limit is preserved.
	small := &ai.ModelInputLimits{Images: &ai.ModelImageInputLimits{MaxPerRequest: 4}}
	if got := EffectiveImageLimits(small).Images.MaxPerRequest; got != 4 {
		t.Fatalf("small API limit = %d, want 4", got)
	}
	// Nil limits receive working-set default.
	if got := EffectiveImageLimits(nil).Images.MaxPerRequest; got != DefaultMaxWorkingSetImages {
		t.Fatalf("nil limits MaxPerRequest = %d, want %d", got, DefaultMaxWorkingSetImages)
	}
	// Env override wins.
	t.Setenv("MICROPI_MAX_REQUEST_IMAGES", "10")
	if got := EffectiveImageLimits(api).Images.MaxPerRequest; got != 10 {
		t.Fatalf("env override MaxPerRequest = %d, want 10", got)
	}
}

// µPi: guards per-session working-set image cap overrides (used by opt-in extensions such as
// builtin:feynman) while preserving upstream default 8, lower model API caps, and env precedence.
func TestEffectiveImageLimitsWithDefault(t *testing.T) {
	api := &ai.ModelInputLimits{
		MaxRequestBytes: 512 * 1024 * 1024,
		Images:          &ai.ModelImageInputLimits{MaxPerRequest: 600},
	}
	// Non-positive defaultCap falls back to DefaultMaxWorkingSetImages (8).
	if got := EffectiveImageLimitsWithDefault(api, 0).Images.MaxPerRequest; got != DefaultMaxWorkingSetImages {
		t.Fatalf("defaultCap=0 MaxPerRequest = %d, want %d", got, DefaultMaxWorkingSetImages)
	}
	// Positive defaultCap raises the working-set ceiling for high-limit models and nil limits.
	if got := EffectiveImageLimitsWithDefault(api, 24).Images.MaxPerRequest; got != 24 {
		t.Fatalf("defaultCap=24 MaxPerRequest = %d, want 24", got)
	}
	if got := EffectiveImageLimitsWithDefault(nil, 24).Images.MaxPerRequest; got != 24 {
		t.Fatalf("nil limits with defaultCap=24 MaxPerRequest = %d, want 24", got)
	}
	// Explicit lower model API cap is never exceeded.
	small := &ai.ModelInputLimits{Images: &ai.ModelImageInputLimits{MaxPerRequest: 12}}
	if got := EffectiveImageLimitsWithDefault(small, 24).Images.MaxPerRequest; got != 12 {
		t.Fatalf("small API limit with defaultCap=24 = %d, want 12", got)
	}
	// Explicit MICROPI_MAX_REQUEST_IMAGES env override wins over defaultCap.
	t.Setenv("MICROPI_MAX_REQUEST_IMAGES", "10")
	if got := EffectiveImageLimitsWithDefault(api, 24).Images.MaxPerRequest; got != 10 {
		t.Fatalf("env override with defaultCap=24 = %d, want 10", got)
	}
}

func TestImageEvictionQuarterBlockSizeU64NoNarrowing(t *testing.T) {
	if got := quarterBlockSizeU64(0); got != 1 {
		t.Fatalf("quarterBlockSizeU64(0) = %d, want 1", got)
	}
	if got := quarterBlockSizeU64(3); got != 1 {
		t.Fatalf("quarterBlockSizeU64(3) = %d, want 1", got)
	}
	big := uint64(math.MaxUint32) + 5 // would wrap to 4 in uint32
	if got, want := quarterBlockSizeU64(big), big/4; got != want {
		t.Fatalf("quarterBlockSizeU64(%d) = %d, want %d", big, got, want)
	}
	// imageBlockCut with maxRequestBytes > math.MaxUint32 must not wrap blockBytes down to 1.
	lim := resolvedImageLimits{
		maxImages:       2,
		maxRequestBytes: math.MaxUint32 + 1, // wraps to 0 -> 1 in uint32
	}
	sizes := []int{10, 10, 10, 10}
	if cut := imageBlockCut(sizes, 0, lim); cut != 2 {
		t.Fatalf("imageBlockCut with maxRequestBytes > MaxUint32 = %d, want 2", cut)
	}
}

func BenchmarkEvictImagesBlockCut(b *testing.B) {
	limits := &ai.ModelInputLimits{
		MaxRequestBytes: 32 * 1024 * 1024,
		Images:          &ai.ModelImageInputLimits{MaxPerRequest: 100},
	}
	payload := strings.Repeat("X", 8*1024)
	msgs := make([]agent.AgentMessage, 130)
	for i := range msgs {
		msgs[i] = agent.AgentMessage{
			User: &agent.UserMessage{
				Role: "user",
				Content: ai.UserContentBlocks{
					ai.ImageContent{Data: payload, MimeType: "image/png"},
				},
			},
		}
	}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = EvictImagesBlockCut(msgs, limits)
	}
}
