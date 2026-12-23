// SPDX-License-Identifier: MIT

package coding

import (
	"math"
	"regexp"
	"strconv"
	"strings"
	"sync"

	"github.com/MichaelKinsy/PiG/agent"
	"github.com/MichaelKinsy/PiG/ai"
	"github.com/MichaelKinsy/PiG/internal/codingagent/compaction"
)

// µPi: adaptive media-limit recovery (inspired by OpenCode's media-limit.ts).
// When a provider rejects a request containing images with a 400 too_many_images
// (or explicit image-count cap) or 413 payload-too-large error, learns a tighter
// per-session limit (and per-route explicit count cap) without mutating shared
// *ai.Model values, applies ~25% KV-cache headroom on explicit caps, and retries
// only when the tighter limit actually shrinks the outgoing request.

const (
	// maxMediaLimitRetries bounds consecutive automatic media-limit recoveries
	// before surfacing the provider error.
	maxMediaLimitRetries = 3

	// minLearnedImageBytes is the safe floor when halving image byte budgets
	// after 413 payload-too-large failures.
	minLearnedImageBytes = 1024
)

type mediaLimitKind uint8

const (
	mediaLimitNone mediaLimitKind = iota
	mediaLimitCount
	mediaLimitPayloadBytes
)

type mediaLimitError struct {
	kind     mediaLimitKind
	explicit int // > 0 when provider reported an explicit max image count
}

type mediaLimitRouteKey struct {
	providerID string
	modelID    string
	baseURL    string
}

func modelMediaLimitKey(model *ai.Model) mediaLimitRouteKey {
	if model == nil {
		return mediaLimitRouteKey{}
	}
	return mediaLimitRouteKey{
		providerID: providerID(model),
		modelID:    model.ID,
		baseURL:    model.ProviderMeta.BaseURL,
	}
}

type learnedMediaLimit struct {
	maxImages       int // 0 = unset
	maxRequestBytes int // 0 = unset
}

type mediaLimitPlan struct {
	kind            mediaLimitKind
	explicit        bool
	maxImages       int // > 0 when tightening count
	maxRequestBytes int // > 0 when tightening request bytes
}

// mediaLimitState tracks learned image count and byte limits for one Session
// without mutating shared *ai.Model structs.
type mediaLimitState struct {
	mu            sync.RWMutex
	routeCaps     map[mediaLimitRouteKey]learnedMediaLimit
	sessionCap    learnedMediaLimit
	lastSent      compaction.LLMMediaUsage
	retriesInARow int
}

var (
	// Explicit image-count limit patterns (checked before generic fallbacks).
	explicitImageCapPatterns = []*regexp.Regexp{
		regexp.MustCompile(`(?i)maximum\s+allowed\s+images?\s*[:=]\s*(\d+)`),
		regexp.MustCompile(`(?i)at\s+most\s+(\d+)\s+images?\b`),
		regexp.MustCompile(`(?i)limit\s+of\s+(\d+)\s+images?\b`),
		regexp.MustCompile(`(?i)max(?:imum)?(?:\s+of)?\s+(\d+)\s+images?\b`),
		regexp.MustCompile(`(?i)maximum\s+(?:number\s+of\s+)?images?(?:\s+(?:is|allowed|per\s+request))*\s*[:=]?\s*(\d+)`),
		regexp.MustCompile(`(?i)(?:images?|image_count|num_images)\s*(?:>|>=|exceeds?)\s*(\d+)`),
		regexp.MustCompile(`(?i)exceed(?:s|ed)?\s+(?:the\s+)?(?:max(?:imum)?\s+)?(\d+)\s+images?\b`),
		regexp.MustCompile(`(?i)too[_ ]many[_ ]images?.{0,60}(?:max(?:imum)?|limit)\s*[:=]?\s*(\d+)`),
		regexp.MustCompile(`(?i)\b(\d+)\s+images?\s+(?:allowed|max(?:imum)?|limit)\b`),
	}

	explicitTooManyImagesRe = regexp.MustCompile(`(?i)(?:too[_ ]many[_ ]images?|image\s+count\s+(?:limit|exceeded)|maximum\s+(?:number\s+of\s+)?images?\s+exceeded)`)
	genericExceedsImageRe   = regexp.MustCompile(`(?i)exceed(?:s|ed)?[^.\n]{0,40}\bimage(?:s|\s+limit)\b`)
	nonCountImageErrorRe    = regexp.MustCompile(`(?i)\b(?:dimensions?|pixels?|resolution|width|height|format|aspect(?:\s+ratio)?|size|bytes?|kib|kb|mib|mb|gib|gb|tib|tb|rate|quota|payload|tokens?)\b`)
	nonCountUnitSuffixRe    = regexp.MustCompile(`(?i)^(?:\.\d+)?\s*(?:(?:kb|kib|mb|mib|gb|gib|tb|tib|bytes?|px|pixels?)\b|%|x\s*\d+\b)`)
	payloadTooLargeRe       = regexp.MustCompile(`(?i)(?:^\s*413\b|HTTP(?:/\d\.\d)?\s+413\b|\bstatus(?:\s+code)?\s*[:=]?\s*413\b|\berror\s+413\b|payload\s+too\s+large|content\s+too\s+large|request\s+entity\s+too\s+large|request\s+too\s+large|body\s+too\s+large)`)
)

// parseMediaLimitError classifies provider image-count and payload-size errors.
// Explicit image-count caps are checked before generic count and payload markers.
func parseMediaLimitError(errMsg string) mediaLimitError {
	if errMsg == "" {
		return mediaLimitError{}
	}
	for i, re := range explicitImageCapPatterns {
		if loc := re.FindStringSubmatchIndex(errMsg); len(loc) >= 4 {
			if (i == 4 || i == 5) && nonCountUnitSuffixRe.MatchString(errMsg[loc[1]:]) {
				continue
			}
			if i == 5 {
				matched := strings.ToLower(errMsg[loc[0]:loc[1]])
				isExplicitCount := strings.HasPrefix(matched, "image_count") || strings.HasPrefix(matched, "num_images") || strings.Contains(matched, ">")
				if !isExplicitCount && nonCountImageErrorRe.MatchString(errMsg) {
					continue
				}
			}
			n, err := strconv.Atoi(errMsg[loc[2]:loc[3]])
			if err == nil && n > 0 && n < 1_000_000 {
				return mediaLimitError{kind: mediaLimitCount, explicit: n}
			}
		}
	}
	if explicitTooManyImagesRe.MatchString(errMsg) {
		return mediaLimitError{kind: mediaLimitCount}
	}
	if genericExceedsImageRe.MatchString(errMsg) && !nonCountImageErrorRe.MatchString(errMsg) {
		return mediaLimitError{kind: mediaLimitCount}
	}
	if payloadTooLargeRe.MatchString(errMsg) {
		return mediaLimitError{kind: mediaLimitPayloadBytes}
	}
	return mediaLimitError{}
}

// parseMediaLimitMessage classifies provider image-count and payload-size rejections,
// also checking structured HTTP status 413 on FailureResponse when present.
func parseMediaLimitMessage(message *agent.AssistantMessage) mediaLimitError {
	if message == nil {
		return mediaLimitError{}
	}
	parsed := parseMediaLimitError(message.ErrorMessage)
	if parsed.kind == mediaLimitNone && message.FailureResponse != nil && message.FailureResponse.Status == 413 {
		return mediaLimitError{kind: mediaLimitPayloadBytes}
	}
	return parsed
}

// headroomImageCapU32 applies ~25% KV-cache headroom (floor(cap * 3 / 4), floored at 1)
// using overflow-free quotient/remainder arithmetic for all uint32 values.
func headroomImageCapU32(explicitCap uint32) uint32 {
	q := explicitCap / 4
	r := explicitCap % 4
	res := 3*q + (3*r)/4
	if res < 1 {
		return 1
	}
	return res
}

// halvedImageTargetU32 halves a sent image count (floored at 1) for non-explicit 400 retries.
func halvedImageTargetU32(sentImages uint32) uint32 {
	half := sentImages / 2
	if half < 1 {
		return 1
	}
	return half
}

// halvedImageBytesU64 halves a sent image byte budget (floored at floorBytes) for 413 retries.
func halvedImageBytesU64(sentBytes, floorBytes uint64) uint64 {
	half := sentBytes / 2
	if half < floorBytes {
		return floorBytes
	}
	return half
}

// minPositiveU32 returns the smaller of two positive uint32 limits, treating 0 as unset.
func minPositiveU32(a, b uint32) uint32 {
	if a == 0 {
		return b
	}
	if b == 0 {
		return a
	}
	if b < a {
		return b
	}
	return a
}

// headroomImageCap applies ~25% KV-cache headroom when tightening an explicit
// image-count cap (floor(cap * 0.75) for cap > 1, floored at 1).
func headroomImageCap(explicitCap int) int {
	if explicitCap <= 1 {
		return 1
	}
	if int64(explicitCap) > math.MaxUint32 {
		q := explicitCap / 4
		r := explicitCap % 4
		return 3*q + (3*r)/4
	}
	return int(headroomImageCapU32(uint32(explicitCap)))
}

func minPositive(a, b int) int {
	if a <= 0 {
		return b
	}
	if b <= 0 {
		return a
	}
	if a <= int(^uint32(0)>>1) && b <= int(^uint32(0)>>1) {
		return int(minPositiveU32(uint32(a), uint32(b)))
	}
	if b < a {
		return b
	}
	return a
}

func planMediaLimitRecovery(parsed mediaLimitError, lastSent compaction.LLMMediaUsage, retriesInARow int) (mediaLimitPlan, bool) {
	if !compaction.ImageEvictionEnabled() || retriesInARow >= maxMediaLimitRetries || lastSent.ImageCount <= 0 {
		return mediaLimitPlan{}, false
	}
	switch parsed.kind {
	case mediaLimitCount:
		target := 0
		if parsed.explicit > 0 {
			target = headroomImageCap(parsed.explicit)
		} else if int64(lastSent.ImageCount) > math.MaxUint32 {
			target = lastSent.ImageCount / 2
		} else {
			target = int(halvedImageTargetU32(uint32(lastSent.ImageCount)))
		}
		if target >= lastSent.ImageCount {
			return mediaLimitPlan{}, false
		}
		return mediaLimitPlan{
			kind:      mediaLimitCount,
			explicit:  parsed.explicit > 0,
			maxImages: target,
		}, true
	case mediaLimitPayloadBytes:
		if lastSent.ImageBytes <= minLearnedImageBytes {
			return mediaLimitPlan{}, false
		}
		targetImageBytes := int(halvedImageBytesU64(uint64(lastSent.ImageBytes), minLearnedImageBytes))
		if targetImageBytes >= lastSent.ImageBytes {
			return mediaLimitPlan{}, false
		}
		return mediaLimitPlan{
			kind:            mediaLimitPayloadBytes,
			maxRequestBytes: lastSent.BaseBytes + targetImageBytes,
		}, true
	default:
		return mediaLimitPlan{}, false
	}
}

// recordSent records the exact image count and byte sizes of an outgoing LLM request.
func (m *mediaLimitState) recordSent(messages []ai.Message) {
	usage := compaction.MeasureLLMMedia(messages)
	m.mu.Lock()
	m.lastSent = usage
	m.mu.Unlock()
}

// resetRetries clears the consecutive retry counter (new user prompt or non-error turn).
func (m *mediaLimitState) resetRetries() {
	m.mu.Lock()
	m.retriesInARow = 0
	m.mu.Unlock()
}

// clearSessionLimits clears session-scoped byte budgets after compaction shrinks history.
// Learned image-count caps (both explicit and non-explicit) remain preserved because
// provider image-count ceilings do not relax on compaction.
func (m *mediaLimitState) clearSessionLimits() {
	m.mu.Lock()
	m.sessionCap.maxRequestBytes = 0
	m.mu.Unlock()
}

// resetSession clears session-scoped learned state when ReplaceInner switches
// to a different session while preserving learned per-route image-count caps.
func (m *mediaLimitState) resetSession() {
	m.mu.Lock()
	m.sessionCap = learnedMediaLimit{}
	m.lastSent = compaction.LLMMediaUsage{}
	m.retriesInARow = 0
	m.mu.Unlock()
}

// effectiveLimits returns a cloned *ai.ModelInputLimits tightened by any learned
// route-scoped or session-scoped caps. Never mutates base.
func (m *mediaLimitState) effectiveLimits(model *ai.Model, base *ai.ModelInputLimits) *ai.ModelInputLimits {
	return m.effectiveLimitsWithDefault(model, base, compaction.DefaultMaxWorkingSetImages)
}

// effectiveLimitsWithDefault behaves like effectiveLimits with a per-session working-set image default cap.
// µPi: lets opt-in extensions (such as builtin:feynman) raise working-set image retention while still
// honoring adaptive 400/413 learned media limits.
func (m *mediaLimitState) effectiveLimitsWithDefault(model *ai.Model, base *ai.ModelInputLimits, defaultCap int) *ai.ModelInputLimits {
	out := compaction.EffectiveImageLimitsWithDefault(base, defaultCap)
	key := modelMediaLimitKey(model)

	m.mu.RLock()
	route := m.routeCaps[key]
	sess := m.sessionCap
	m.mu.RUnlock()

	maxImages := minPositive(route.maxImages, sess.maxImages)
	if maxImages > 0 {
		if out.Images == nil {
			out.Images = &ai.ModelImageInputLimits{MaxPerRequest: maxImages}
		} else if out.Images.MaxPerRequest <= 0 || maxImages < out.Images.MaxPerRequest {
			out.Images.MaxPerRequest = maxImages
		}
	}
	maxBytes := minPositive(route.maxRequestBytes, sess.maxRequestBytes)
	if maxBytes > 0 && (out.MaxRequestBytes <= 0 || maxBytes < out.MaxRequestBytes) {
		out.MaxRequestBytes = maxBytes
	}
	return out
}

// willRecover reports without mutating state whether message is a recoverable
// media-limit StopReasonError that will shrink the next request.
func (m *mediaLimitState) willRecover(message *agent.AssistantMessage) bool {
	if message == nil || message.StopReason != ai.StopReasonError {
		return false
	}
	m.mu.RLock()
	lastSent := m.lastSent
	retries := m.retriesInARow
	m.mu.RUnlock()
	_, ok := planMediaLimitRecovery(parseMediaLimitMessage(message), lastSent, retries)
	return ok
}

// learn records the tightened limit for message and model without mutating model.
// Returns true when limits tightened and the caller should retry.
func (m *mediaLimitState) learn(message *agent.AssistantMessage, model *ai.Model) bool {
	if message == nil || message.StopReason != ai.StopReasonError {
		return false
	}
	key := modelMediaLimitKey(model)
	parsed := parseMediaLimitMessage(message)
	m.mu.Lock()
	defer m.mu.Unlock()

	plan, ok := planMediaLimitRecovery(parsed, m.lastSent, m.retriesInARow)
	if !ok {
		return false
	}
	m.retriesInARow++
	if plan.maxImages > 0 {
		if model != nil {
			if m.routeCaps == nil {
				m.routeCaps = make(map[mediaLimitRouteKey]learnedMediaLimit)
			}
			rc := m.routeCaps[key]
			rc.maxImages = minPositive(rc.maxImages, plan.maxImages)
			m.routeCaps[key] = rc
		} else {
			m.sessionCap.maxImages = minPositive(m.sessionCap.maxImages, plan.maxImages)
		}
	}
	if plan.maxRequestBytes > 0 {
		m.sessionCap.maxRequestBytes = minPositive(m.sessionCap.maxRequestBytes, plan.maxRequestBytes)
	}
	return true
}

// canRecoverMediaLimit reports without mutating state whether message is a
// recoverable image-count or payload-size StopReasonError.
func (s *Session) canRecoverMediaLimit(message *agent.AssistantMessage) bool {
	return s.mediaLimits.willRecover(message)
}
