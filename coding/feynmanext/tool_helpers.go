package feynmanext

import (
	"encoding/json"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/MichaelKinsy/PiG/ai"
	"github.com/MichaelKinsy/PiG/coding/extension"
)

func isSSRFTransportError(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	return strings.Contains(msg, "unsafe redirect") || strings.Contains(msg, "no reachable public IP")
}

func clampInt(val *int, fallback, minVal, maxVal int) int {
	n := fallback
	if val != nil && *val > 0 {
		n = *val
	}
	if n < minVal {
		return minVal
	}
	if n > maxVal {
		return maxVal
	}
	return n
}

func truncateRunes(s string, maxRunes int) (string, bool) {
	if maxRunes <= 0 {
		return "", s != ""
	}
	count := 0
	for i := range s {
		if count == maxRunes {
			return s[:i], true
		}
		count++
	}
	return s, false
}

func truncateRunesWithNotice(s string, maxRunes int) (string, bool) {
	head, truncated := truncateRunes(s, maxRunes)
	if !truncated {
		return s, false
	}
	omitted := utf8.RuneCountInString(s) - maxRunes
	return fmt.Sprintf("%s\n\n[truncated: %d chars omitted]", head, omitted), true
}

func jsonToolResult(v any) (extension.AgentToolResult, error) {
	raw, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return extension.AgentToolResult{}, err
	}
	return extension.AgentToolResult{
		Content: []ai.ToolResultMessageContent{ai.TextContent{Text: string(raw)}},
		Details: v,
	}, nil
}
