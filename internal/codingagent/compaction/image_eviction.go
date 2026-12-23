// SPDX-License-Identifier: MIT

package compaction

import (
	"os"
	"strconv"
	"strings"

	"github.com/MichaelKinsy/PiG/agent"
	"github.com/MichaelKinsy/PiG/ai"
)

// µPi: Item 9a — quarter-block hysteresis image eviction (inspired by fx request_image_budget.zig).
// When total images or serialized request bytes exceed provider limits (or the working-set image
// budget), drops oldest images in anchored quarter-block steps so the prompt prefix stays KV-cache
// warm for ~25% of budget between evictions instead of busting the cache on every turn.

const (
	// DefaultMaxWorkingSetImages bounds how many images are re-sent per request in a live session
	// even when the provider API ceiling is far higher (600–3,600 images), preventing quadratic
	// vision-token blow-up. Override with MICROPI_MAX_REQUEST_IMAGES.
	DefaultMaxWorkingSetImages = 8

	defaultMaxRequestImages = DefaultMaxWorkingSetImages
	defaultMaxRequestBytes  = 30 * 1024 * 1024 // 30 MiB
	imageNoticeReserveBytes = 320

	evictedImageNotice = "[Image omitted to stay within image/size budget; re-read or re-attach if needed.]"
)

// workingSetMaxImages returns the active per-request working-set image cap, honoring a positive
// MICROPI_MAX_REQUEST_IMAGES env override, then positive defaultCap, and otherwise DefaultMaxWorkingSetImages.
func workingSetMaxImages(defaultCap int) int {
	if raw := strings.TrimSpace(os.Getenv("MICROPI_MAX_REQUEST_IMAGES")); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n > 0 {
			return n
		}
	}
	if defaultCap > 0 {
		return defaultCap
	}
	return DefaultMaxWorkingSetImages
}

// quarterBlockSizeU64 returns the quarter-block hysteresis step size (floor(limit/4), floored at 1)
// without narrowing 64-bit limits to uint32.
func quarterBlockSizeU64(limit uint64) uint64 {
	q := limit / 4
	if q == 0 {
		return 1
	}
	return q
}

// capWorkingSetImages caps an API image ceiling (0 = unset) to the working-set budget,
// preserving lower explicit API limits unchanged.
func capWorkingSetImages(apiMax, workingSetCap uint64) uint64 {
	if apiMax == 0 || apiMax > workingSetCap {
		return workingSetCap
	}
	return apiMax
}

// EffectiveImageLimits returns a copy of limits with Images.MaxPerRequest capped to the practical
// working-set budget (default 8, or MICROPI_MAX_REQUEST_IMAGES) when the API limit is absent or
// higher. Explicit lower API limits are preserved unchanged. Never mutates limits.
func EffectiveImageLimits(limits *ai.ModelInputLimits) *ai.ModelInputLimits {
	return EffectiveImageLimitsWithDefault(limits, DefaultMaxWorkingSetImages)
}

// EffectiveImageLimitsWithDefault behaves like EffectiveImageLimits but allows a per-session
// default working-set cap (when positive and MICROPI_MAX_REQUEST_IMAGES is unset).
// µPi: lets opt-in extensions (such as builtin:feynman) raise working-set image retention without
// changing the default 8-image budget when disabled or overriding MICROPI_MAX_REQUEST_IMAGES.
func EffectiveImageLimitsWithDefault(limits *ai.ModelInputLimits, defaultCap int) *ai.ModelInputLimits {
	capImages := workingSetMaxImages(defaultCap)
	if limits == nil {
		return &ai.ModelInputLimits{
			MaxRequestBytes: defaultMaxRequestBytes,
			Images:          &ai.ModelImageInputLimits{MaxPerRequest: capImages},
		}
	}
	out := limits.Clone()
	if out.Images == nil {
		out.Images = &ai.ModelImageInputLimits{MaxPerRequest: capImages}
	} else {
		apiMax := uint64(0)
		if out.Images.MaxPerRequest > 0 {
			apiMax = uint64(out.Images.MaxPerRequest)
		}
		out.Images.MaxPerRequest = int(capWorkingSetImages(apiMax, uint64(capImages)))
	}
	return out
}

type resolvedImageLimits struct {
	maxImages       int
	maxRequestBytes int
}

func resolveImageLimits(limits *ai.ModelInputLimits) resolvedImageLimits {
	out := resolvedImageLimits{
		maxImages:       defaultMaxRequestImages,
		maxRequestBytes: defaultMaxRequestBytes,
	}
	if limits != nil {
		if limits.MaxRequestBytes > 0 {
			out.maxRequestBytes = limits.MaxRequestBytes
		}
		if limits.Images != nil && limits.Images.MaxPerRequest > 0 {
			out.maxImages = limits.Images.MaxPerRequest
		}
	}
	return out
}

// imageBlockCut computes how many oldest images to evict given per-image byte sizes and non-image
// request byte overhead. Returns 0 when already within budget.
// When minimal > 0, rounds UP to the end of an anchored quarter-block (anchored at image index 0)
// without ever dropping the newest block (so at least one recent block stays unless minimal itself
// requires dropping more).
func imageBlockCut(imageSizes []int, baseRequestBytes int, lim resolvedImageLimits) int {
	n := len(imageSizes)
	if n == 0 {
		return 0
	}
	totalImageBytes := 0
	for _, sz := range imageSizes {
		totalImageBytes += sz
	}

	minimal := 0
	remainingImages := n
	remainingBytes := baseRequestBytes + totalImageBytes
	for minimal < n && (remainingImages > lim.maxImages || remainingBytes > lim.maxRequestBytes) {
		remainingImages--
		remainingBytes -= imageSizes[minimal]
		remainingBytes += imageNoticeReserveBytes
		minimal++
	}
	if minimal == 0 {
		return 0
	}
	if minimal >= n {
		return n
	}

	blockImages := int(quarterBlockSizeU64(uint64(max(0, lim.maxImages))))
	blockBytes := int(quarterBlockSizeU64(uint64(max(0, lim.maxRequestBytes))))

	// Walk anchored quarter-blocks from index 0 and stop at the end of the block containing minimal-1.
	// Never advance past the start of the newest block unless minimal already reached it.
	cut := 0
	for cut < n {
		blkStart := cut
		blkImg := 0
		blkByte := 0
		for cut < n && blkImg < blockImages && blkByte < blockBytes {
			blkImg++
			blkByte += imageSizes[cut]
			cut++
		}
		if cut == blkStart {
			cut++
		}
		if cut >= minimal {
			break
		}
	}
	// Preserve the newest block if rounding pushed cut all the way to n while minimal < n.
	if cut >= n && minimal < n {
		cut = minimal
	}
	return cut
}

func imagePayloadBytes(img ai.ImageContent) int {
	return len(img.Data) + len(img.MimeType) + 64
}

func estimateLLMMessageNonImageBytes(msg ai.Message) int {
	switch m := msg.(type) {
	case ai.SystemMessage:
		total := 32
		if t, ok := m.Content.(ai.SystemText); ok {
			total += len(t)
		}
		for _, s := range m.Sections {
			total += len(s.Name) + 16
			if s.Value != nil {
				total += len(*s.Value)
			}
		}
		return total
	case *ai.SystemMessage:
		if m != nil {
			return estimateLLMMessageNonImageBytes(*m)
		}
	case ai.UserMessage:
		switch c := m.Content.(type) {
		case ai.UserText:
			return len(c) + 32
		case ai.UserContentBlocks:
			total := 32
			for _, b := range c {
				switch blk := b.(type) {
				case ai.TextContent:
					total += len(blk.Text) + 16
				case *ai.TextContent:
					if blk != nil {
						total += len(blk.Text) + 16
					}
				}
			}
			return total
		}
	case *ai.UserMessage:
		if m != nil {
			return estimateLLMMessageNonImageBytes(*m)
		}
	case ai.AssistantMessage:
		total := 32
		for _, b := range m.Content {
			switch blk := b.(type) {
			case ai.TextContent:
				total += len(blk.Text) + 16
			case ai.ThinkingContent:
				total += len(blk.Thinking) + 16
			case ai.ToolCall:
				total += len(blk.Name) + ai.JSONStringifyLength(blk.Arguments) + 32
			}
		}
		return total
	case *ai.AssistantMessage:
		if m != nil {
			return estimateLLMMessageNonImageBytes(*m)
		}
	case ai.ToolResultMessage:
		total := len(m.ToolName) + len(m.ToolCallID) + 48
		for _, b := range m.Content {
			switch blk := b.(type) {
			case ai.TextContent:
				total += len(blk.Text) + 16
			case *ai.TextContent:
				if blk != nil {
					total += len(blk.Text) + 16
				}
			}
		}
		return total
	case *ai.ToolResultMessage:
		if m != nil {
			return estimateLLMMessageNonImageBytes(*m)
		}
	}
	return 64
}

// LLMMediaUsage summarizes image count, image payload bytes, and non-image bytes
// in a provider-level LLM message slice using the same accounting as eviction.
type LLMMediaUsage struct {
	ImageCount int
	ImageBytes int
	BaseBytes  int
}

// MeasureLLMMedia counts images, image payload bytes, and non-image request bytes
// across provider-level LLM messages without mutating them.
func MeasureLLMMedia(messages []ai.Message) LLMMediaUsage {
	imageSizes, baseBytes := collectLLMMediaSizes(messages)
	totalImageBytes := 0
	for _, sz := range imageSizes {
		totalImageBytes += sz
	}
	return LLMMediaUsage{
		ImageCount: len(imageSizes),
		ImageBytes: totalImageBytes,
		BaseBytes:  baseBytes,
	}
}

func collectLLMMediaSizes(messages []ai.Message) ([]int, int) {
	var imageSizes []int
	baseBytes := 0
	for _, msg := range messages {
		baseBytes += estimateLLMMessageNonImageBytes(msg)
		switch m := msg.(type) {
		case ai.UserMessage:
			if blocks, ok := m.Content.(ai.UserContentBlocks); ok {
				for _, b := range blocks {
					switch img := b.(type) {
					case ai.ImageContent:
						imageSizes = append(imageSizes, imagePayloadBytes(img))
					case *ai.ImageContent:
						if img != nil {
							imageSizes = append(imageSizes, imagePayloadBytes(*img))
						}
					}
				}
			}
		case *ai.UserMessage:
			if m != nil {
				if blocks, ok := m.Content.(ai.UserContentBlocks); ok {
					for _, b := range blocks {
						switch img := b.(type) {
						case ai.ImageContent:
							imageSizes = append(imageSizes, imagePayloadBytes(img))
						case *ai.ImageContent:
							if img != nil {
								imageSizes = append(imageSizes, imagePayloadBytes(*img))
							}
						}
					}
				}
			}
		case ai.ToolResultMessage:
			for _, b := range m.Content {
				switch img := b.(type) {
				case ai.ImageContent:
					imageSizes = append(imageSizes, imagePayloadBytes(img))
				case *ai.ImageContent:
					if img != nil {
						imageSizes = append(imageSizes, imagePayloadBytes(*img))
					}
				}
			}
		case *ai.ToolResultMessage:
			if m != nil {
				for _, b := range m.Content {
					switch img := b.(type) {
					case ai.ImageContent:
						imageSizes = append(imageSizes, imagePayloadBytes(img))
					case *ai.ImageContent:
						if img != nil {
							imageSizes = append(imageSizes, imagePayloadBytes(*img))
						}
					}
				}
			}
		}
	}
	return imageSizes, baseBytes
}

// EvictImagesBlockCutLLM evicts oldest images in quarter-block steps from provider-level LLM messages
// when image count or estimated request bytes exceed limits. Never mutates input slices or messages.
// Returns messages unchanged when disabled or within budget.
func EvictImagesBlockCutLLM(messages []ai.Message, limits *ai.ModelInputLimits) []ai.Message {
	if !ImageEvictionEnabled() || len(messages) == 0 {
		return messages
	}
	lim := resolveImageLimits(limits)
	imageSizes, baseBytes := collectLLMMediaSizes(messages)

	cut := imageBlockCut(imageSizes, baseBytes, lim)
	if cut <= 0 {
		return messages
	}

	out := make([]ai.Message, len(messages))
	copy(out, messages)
	evicted := 0

	for i, msg := range out {
		if evicted >= cut {
			break
		}
		switch m := msg.(type) {
		case ai.UserMessage:
			blocks, ok := m.Content.(ai.UserContentBlocks)
			if !ok {
				continue
			}
			var cloned ai.UserContentBlocks
			for j, b := range blocks {
				if evicted >= cut {
					break
				}
				if isLLMUserImage(b) {
					if cloned == nil {
						cloned = make(ai.UserContentBlocks, len(blocks))
						copy(cloned, blocks)
					}
					cloned[j] = ai.TextContent{Text: evictedImageNotice}
					evicted++
				}
			}
			if cloned != nil {
				m.Content = cloned
				out[i] = m
			}
		case *ai.UserMessage:
			if m == nil {
				continue
			}
			blocks, ok := m.Content.(ai.UserContentBlocks)
			if !ok {
				continue
			}
			var cloned ai.UserContentBlocks
			for j, b := range blocks {
				if evicted >= cut {
					break
				}
				if isLLMUserImage(b) {
					if cloned == nil {
						cloned = make(ai.UserContentBlocks, len(blocks))
						copy(cloned, blocks)
					}
					cloned[j] = ai.TextContent{Text: evictedImageNotice}
					evicted++
				}
			}
			if cloned != nil {
				cp := *m
				cp.Content = cloned
				out[i] = &cp
			}
		case ai.ToolResultMessage:
			var cloned []ai.ToolResultMessageContent
			for j, b := range m.Content {
				if evicted >= cut {
					break
				}
				if isLLMToolImage(b) {
					if cloned == nil {
						cloned = make([]ai.ToolResultMessageContent, len(m.Content))
						copy(cloned, m.Content)
					}
					cloned[j] = ai.TextContent{Text: evictedImageNotice}
					evicted++
				}
			}
			if cloned != nil {
				m.Content = cloned
				out[i] = m
			}
		case *ai.ToolResultMessage:
			if m == nil {
				continue
			}
			var cloned []ai.ToolResultMessageContent
			for j, b := range m.Content {
				if evicted >= cut {
					break
				}
				if isLLMToolImage(b) {
					if cloned == nil {
						cloned = make([]ai.ToolResultMessageContent, len(m.Content))
						copy(cloned, m.Content)
					}
					cloned[j] = ai.TextContent{Text: evictedImageNotice}
					evicted++
				}
			}
			if cloned != nil {
				cp := *m
				cp.Content = cloned
				out[i] = &cp
			}
		}
	}
	return out
}

// EvictImagesBlockCut evicts oldest images in quarter-block steps from agent-level messages
// when image count or estimated request bytes exceed limits. Never mutates input slices or messages.
// Returns messages unchanged when disabled or within budget.
func EvictImagesBlockCut(messages []agent.AgentMessage, limits *ai.ModelInputLimits) []agent.AgentMessage {
	if !ImageEvictionEnabled() || len(messages) == 0 {
		return messages
	}
	lim := resolveImageLimits(limits)

	var imageSizes []int
	baseBytes := 0
	for _, msg := range messages {
		switch {
		case msg.User != nil:
			switch c := msg.User.Content.(type) {
			case ai.UserText:
				baseBytes += len(c) + 32
			case ai.UserContentBlocks:
				baseBytes += 32
				for _, b := range c {
					switch blk := b.(type) {
					case ai.TextContent:
						baseBytes += len(blk.Text) + 16
					case *ai.TextContent:
						if blk != nil {
							baseBytes += len(blk.Text) + 16
						}
					case ai.ImageContent:
						imageSizes = append(imageSizes, imagePayloadBytes(blk))
					case *ai.ImageContent:
						if blk != nil {
							imageSizes = append(imageSizes, imagePayloadBytes(*blk))
						}
					}
				}
			default:
				baseBytes += 32
			}
		case msg.ToolResult != nil:
			baseBytes += len(msg.ToolResult.ToolName) + len(msg.ToolResult.ToolCallID) + 48
			for _, b := range msg.ToolResult.Content {
				switch blk := b.(type) {
				case ai.TextContent:
					baseBytes += len(blk.Text) + 16
				case *ai.TextContent:
					if blk != nil {
						baseBytes += len(blk.Text) + 16
					}
				case ai.ImageContent:
					imageSizes = append(imageSizes, imagePayloadBytes(blk))
				case *ai.ImageContent:
					if blk != nil {
						imageSizes = append(imageSizes, imagePayloadBytes(*blk))
					}
				}
			}
		case msg.Assistant != nil:
			baseBytes += 32
			for _, b := range msg.Assistant.Content {
				switch blk := b.(type) {
				case ai.TextContent:
					baseBytes += len(blk.Text) + 16
				case ai.ThinkingContent:
					baseBytes += len(blk.Thinking) + 16
				case ai.ToolCall:
					baseBytes += len(blk.Name) + ai.JSONStringifyLength(blk.Arguments) + 32
				}
			}
		case msg.System != nil:
			baseBytes += estimateLLMMessageNonImageBytes(*msg.System)
		default:
			baseBytes += 64
		}
	}

	cut := imageBlockCut(imageSizes, baseBytes, lim)
	if cut <= 0 {
		return messages
	}

	out := make([]agent.AgentMessage, len(messages))
	copy(out, messages)
	evicted := 0

	for i, msg := range out {
		if evicted >= cut {
			break
		}
		if msg.User != nil {
			blocks, ok := msg.User.Content.(ai.UserContentBlocks)
			if !ok {
				continue
			}
			var cloned ai.UserContentBlocks
			for j, b := range blocks {
				if evicted >= cut {
					break
				}
				if isLLMUserImage(b) {
					if cloned == nil {
						cloned = make(ai.UserContentBlocks, len(blocks))
						copy(cloned, blocks)
					}
					cloned[j] = ai.TextContent{Text: evictedImageNotice}
					evicted++
				}
			}
			if cloned != nil {
				cp := *msg.User
				cp.Content = cloned
				out[i].User = &cp
			}
		} else if msg.ToolResult != nil {
			var cloned []ai.ToolResultMessageContent
			for j, b := range msg.ToolResult.Content {
				if evicted >= cut {
					break
				}
				if isLLMToolImage(b) {
					if cloned == nil {
						cloned = make([]ai.ToolResultMessageContent, len(msg.ToolResult.Content))
						copy(cloned, msg.ToolResult.Content)
					}
					cloned[j] = ai.TextContent{Text: evictedImageNotice}
					evicted++
				}
			}
			if cloned != nil {
				cp := *msg.ToolResult
				cp.Content = cloned
				out[i].ToolResult = &cp
			}
		}
	}
	return out
}

func isLLMUserImage(b ai.UserContentBlock) bool {
	switch img := b.(type) {
	case ai.ImageContent:
		return true
	case *ai.ImageContent:
		return img != nil
	default:
		return false
	}
}

func isLLMToolImage(b ai.ToolResultMessageContent) bool {
	switch img := b.(type) {
	case ai.ImageContent:
		return true
	case *ai.ImageContent:
		return img != nil
	default:
		return false
	}
}
