package feynmanext

import (
	"context"
	"fmt"
	"strings"

	"github.com/MichaelKinsy/PiG/coding"
	"github.com/MichaelKinsy/PiG/coding/extension"
)

// blockingWorkflowMode reports whether sess is in an exclusive or read-only workflow mode
// that must block mutating Feynman workflows and skills.
func blockingWorkflowMode(sess *coding.Session) (string, bool) {
	if sess == nil {
		return "", false
	}
	return blockingWorkflowModeFromSnapshot(sess.WorkflowSnapshot())
}

// blockingWorkflowModeFromSnapshot evaluates a WorkflowSnapshot for mode exclusivity and `/plan` read-only state.
func blockingWorkflowModeFromSnapshot(snap coding.WorkflowSnapshot) (string, bool) {
	switch snap.ActiveMode {
	case "plan":
		if snap.Plan != nil && snap.Plan.Active && !snap.Plan.Executing {
			return "plan", true
		}
		return "", false
	case "autoresearch", "teamwork", "swarm":
		return snap.ActiveMode, true
	default:
		return "", false
	}
}

// blockingModeMessage returns a concise user-facing explanation telling the user to exit the active mode first.
func blockingModeMessage(mode, action string) string {
	target := strings.TrimSpace(action)
	if target == "" {
		target = "this Feynman action"
	}
	switch mode {
	case "plan":
		return fmt.Sprintf("Cannot run %s while /plan read-only mode is active. Exit /plan mode first (for example, run /plan off or approve plan execution).", target)
	case "autoresearch", "teamwork", "swarm":
		return fmt.Sprintf("Cannot run %s while /%s mode is active. Exit /%s first before starting a Feynman workflow.", target, mode, mode)
	default:
		return fmt.Sprintf("Cannot run %s while /%s mode is active. Exit /%s first.", target, mode, mode)
	}
}

// isBlockedSkillInput matches explicit `/skill:docker` or `/skill:preview` invocations (case-insensitive).
// Read-only skills such as `/skill:eli5` and `/skill:session-search` are never blocked.
func isBlockedSkillInput(text string) (string, bool) {
	fields := strings.Fields(strings.TrimSpace(text))
	if len(fields) == 0 {
		return "", false
	}
	switch {
	case strings.EqualFold(fields[0], "/skill:docker"):
		return "docker", true
	case strings.EqualFold(fields[0], "/skill:preview"):
		return "preview", true
	default:
		return "", false
	}
}

// handleInputGuard intercepts `/skill:docker` and `/skill:preview` while `/plan` read-only mode
// or an exclusive workflow mode is active.
func handleInputGuard(ctx context.Context, evt extension.InputEvent) (extension.InputEventResult, error) {
	skill, isBlockedSkill := isBlockedSkillInput(evt.Text)
	if !isBlockedSkill {
		return extension.InputEventResultContinue{}, nil
	}
	mode, blocked := blockingWorkflowMode(coding.SessionFromContext(ctx))
	if !blocked {
		return extension.InputEventResultContinue{}, nil
	}
	notifyUI(ctx, blockingModeMessage(mode, "/skill:"+skill), "warning")
	return extension.InputEventResultHandled{}, nil
}

// handlePlanReadOnlyToolCall blocks Feynman disk-writing tool invocations while /plan read-only
// mode is active, matching /btw read-only guard parity: paper_annotate is always blocked, and
// web_fetch(save_path) / pdf_to_images(out_dir) are blocked when a destination path is supplied
// (failing closed on non-string values). Read-only calls and internal-cache pdf_to_images stay allowed.
func handlePlanReadOnlyToolCall(ctx context.Context, rawEvt extension.ToolCallEvent) (extension.ToolCallEventResult, error) {
	evt, ok := rawEvt.(extension.CustomToolCallEvent)
	if !ok {
		return extension.ToolCallEventResult{}, nil
	}
	mode, blocked := blockingWorkflowMode(coding.SessionFromContext(ctx))
	if !blocked || mode != "plan" {
		return extension.ToolCallEventResult{}, nil
	}
	switch strings.ToLower(strings.TrimSpace(evt.ToolName)) {
	case paperAnnotateToolName:
		return extension.ToolCallEventResult{
			Block:  true,
			Reason: fmt.Sprintf("Tool %q is blocked while /plan read-only mode is active.", evt.ToolName),
		}, nil
	case webFetchToolName:
		if hasNonEmptyOrInvalidInputKey(evt.Input, "save_path") {
			return extension.ToolCallEventResult{
				Block:  true,
				Reason: "web_fetch with save_path is blocked while /plan read-only mode is active. Omit save_path to inspect the page read-only.",
			}, nil
		}
	case pdfToImagesToolName:
		if hasNonEmptyOrInvalidInputKey(evt.Input, "out_dir") {
			return extension.ToolCallEventResult{
				Block:  true,
				Reason: "pdf_to_images with out_dir is blocked while /plan read-only mode is active. Omit out_dir to render into Feynman's internal cache.",
			}, nil
		}
	}
	return extension.ToolCallEventResult{}, nil
}

// hasNonEmptyOrInvalidInputKey reports whether input contains key (case-insensitively) with a
// non-nil value that is either a non-empty string or a non-string (fail-closed).
func hasNonEmptyOrInvalidInputKey(input map[string]any, key string) bool {
	for k, v := range input {
		if !strings.EqualFold(strings.TrimSpace(k), key) || v == nil {
			continue
		}
		s, isStr := v.(string)
		if !isStr || strings.TrimSpace(s) != "" {
			return true
		}
	}
	return false
}
