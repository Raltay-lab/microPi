package workflows

import (
	"context"
	"fmt"
	"strings"

	"github.com/MichaelKinsy/PiG/ai"
	"github.com/MichaelKinsy/PiG/coding"
	"github.com/MichaelKinsy/PiG/coding/extension"
	"github.com/MichaelKinsy/PiG/coding/subagents"
)

const deepReasoningPrompt = `[WORKFLOW: DEEP REASONING ACTIVE]
Apply rigorous multi-pass deliberative reasoning:
1. Break down the problem, hidden assumptions, invariants, and edge cases before committing to an answer or edit.
2. For non-trivial codebase or architecture questions, launch parallel read-only analysis subagents (e.g. research + architect via invoke_subagent) to cross-check hypotheses against real files.
3. Verify every critical claim against code, docs, or tests rather than guessing.`

const deepReasoningCriticLine = "\n4. Before settling, an independent challenger critic will review your conclusions for flaws or blind spots."

func (c *Controller) isDeepActive() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.deepReasoning
}

func (c *Controller) setDeepMode(enabled, singleShot bool) {
	c.mu.Lock()
	wasEnabled := c.deepReasoning
	c.deepReasoning = enabled
	c.deepSingleShot = enabled && singleShot
	c.deepCriticDone = false
	if enabled {
		c.deepPhase = "analyzing"
		if !wasEnabled && c.sess != nil {
			c.deepPrevThinking = c.sess.ThinkingLevel()
			c.deepHasPrevThink = true
		}
	} else {
		c.deepPhase = ""
	}
	prevThink := c.deepPrevThinking
	elevatedThink := c.deepElevatedThinking
	hasPrev := c.deepHasPrevThink
	if !enabled {
		c.deepHasPrevThink = false
		c.deepElevatedThinking = ""
	}
	c.mu.Unlock()

	if c.sess != nil {
		if enabled {
			if target := highestThinkingLevel(c.sess.AvailableThinkingLevels()); target != "" {
				if err := c.sess.SetThinkingLevel(target); err == nil {
					c.mu.Lock()
					if c.deepReasoning {
						c.deepElevatedThinking = target
					}
					c.mu.Unlock()
				}
			}
		} else if wasEnabled && hasPrev {
			// Only restore previous thinking level if the user did not manually change it while /deep was active.
			if elevatedThink == "" || c.sess.ThinkingLevel() == elevatedThink {
				_ = c.sess.SetThinkingLevel(prevThink)
			}
		}
	}
	c.notify()
}

func highestThinkingLevel(levels []ai.ModelThinkingLevel) ai.ModelThinkingLevel {
	preferred := []ai.ModelThinkingLevel{
		ai.ThinkingMax,
		ai.ThinkingXHigh,
		ai.ThinkingHigh,
		ai.ThinkingMedium,
		ai.ThinkingLow,
	}
	for _, want := range preferred {
		for _, avail := range levels {
			if strings.EqualFold(string(avail), string(want)) {
				return avail
			}
		}
	}
	if len(levels) > 0 {
		return levels[len(levels)-1]
	}
	return ""
}

func isDeepCriticExemptMode(mode string) bool {
	switch mode {
	case "goal", "swarm", "teamwork", "autoresearch":
		return true
	default:
		return false
	}
}

func (c *Controller) deepContextMessage() string {
	c.mu.Lock()
	active := c.deepReasoning
	inActiveWorkflow := isDeepCriticExemptMode(c.activeMode)
	if active {
		c.deepCriticDone = false
		c.deepPhase = "analyzing"
	}
	c.mu.Unlock()
	if !active {
		return ""
	}
	c.notify()
	if c.config().Deep.CriticEnabled() && !inActiveWorkflow {
		return deepReasoningPrompt + deepReasoningCriticLine
	}
	return deepReasoningPrompt
}

func lastUserPrompt(sess *coding.Session) string {
	if sess == nil {
		return ""
	}
	msgs := sess.Messages()
	for i := len(msgs) - 1; i >= 0; i-- {
		if msgs[i].User == nil {
			continue
		}
		switch content := msgs[i].User.Content.(type) {
		case ai.UserText:
			if s := strings.TrimSpace(string(content)); s != "" {
				return s
			}
		case ai.UserContentBlocks:
			var parts []string
			for _, blk := range content {
				if tb, ok := blk.(ai.TextContent); ok && strings.TrimSpace(tb.Text) != "" {
					parts = append(parts, strings.TrimSpace(tb.Text))
				}
			}
			if len(parts) > 0 {
				return strings.Join(parts, "\n")
			}
		}
	}
	return ""
}

func (c *Controller) onDeepBeforeSettle(ctx context.Context, evt *extension.AgentBeforeSettleEvent) (extension.AgentBeforeSettleEventResult, bool) {
	c.mu.Lock()
	active := c.deepReasoning
	criticDone := c.deepCriticDone
	singleShot := c.deepSingleShot
	inActiveWorkflow := isDeepCriticExemptMode(c.activeMode)
	c.mu.Unlock()

	if !active {
		return extension.AgentBeforeSettleEventResult{}, false
	}
	if evt.Outcome != extension.AgentActivityCompleted {
		if singleShot {
			c.setDeepMode(false, false)
		}
		return extension.AgentBeforeSettleEventResult{}, false
	}
	// Skip the challenger critic while an autonomous workflow mode (goal, swarm, teamwork, autoresearch) is active.
	if inActiveWorkflow {
		return extension.AgentBeforeSettleEventResult{}, false
	}

	if !criticDone && c.config().Deep.CriticEnabled() && c.sess != nil {
		lastReply := ""
		if ptr := c.sess.LastAssistantText(); ptr != nil {
			lastReply = strings.TrimSpace(*ptr)
		}
		if lastReply != "" {
			if mgr := subagents.ForSession(c.sess); mgr != nil {
				c.mu.Lock()
				c.deepCriticDone = true
				c.deepPhase = "critic"
				c.mu.Unlock()
				c.notify()

				userReq := lastUserPrompt(c.sess)
				var cp strings.Builder
				cp.WriteString("Challenge this draft response rigorously against the real codebase. Focus ONLY on real bugs, wrong assumptions, missed edge cases, or unverified claims.\n")
				cp.WriteString("Call the verdict tool with decision \"fail\" when a Critical or Major issue exists, listing each concrete issue in the summary; otherwise record \"pass\".\n\n")
				if userReq != "" {
					fmt.Fprintf(&cp, "User prompt:\n%s\n\n", truncateText(userReq, 2000))
				}
				fmt.Fprintf(&cp, "Draft response:\n%s", truncateText(lastReply, 6000))

				res, err := mgr.InvokeAndWait(ctx, subagents.InvokeSpec{
					TypeName:     "challenger",
					Role:         "Deep Critic",
					Prompt:       cp.String(),
					SilentParent: true,
					OneShot:      true,
					Verdict:      true,
				})
				if err == nil && res.Verdict.Failed() {
					c.mu.Lock()
					stillDeep := !c.disposed && c.deepReasoning && !isDeepCriticExemptMode(c.activeMode)
					if stillDeep {
						c.deepPhase = "refining"
					}
					c.mu.Unlock()
					if !stillDeep {
						return extension.AgentBeforeSettleEventResult{}, false
					}
					c.notify()

					cont := true
					drafts := append([]extension.SessionBoundaryDraft(nil), evt.Entries...)
					drafts = append(drafts, extension.SessionBoundaryDraft{
						Type:       extension.SessionBoundaryDraftCustomMessage,
						CustomType: "micropi-deep-critic",
						Content:    "[Deep Reasoning Challenger Review — Address these findings before finalizing]\n" + res.Verdict.Summary,
						Display:    false,
					})
					return extension.AgentBeforeSettleEventResult{
						Entries:  &drafts,
						Continue: &cont,
					}, true
				}
			}
		}
	}

	c.mu.Lock()
	stillActive := !c.disposed && c.deepReasoning
	currentSingleShot := c.deepSingleShot
	if stillActive && !currentSingleShot {
		c.deepPhase = ""
		c.deepCriticDone = false
	}
	c.mu.Unlock()
	if !stillActive {
		return extension.AgentBeforeSettleEventResult{}, false
	}
	if currentSingleShot {
		c.setDeepMode(false, false)
	} else {
		c.notify()
	}
	return extension.AgentBeforeSettleEventResult{}, false
}

func registerDeepCommand(pi extension.API) {
	pi.RegisterCommand("deep", extension.CommandOptions{
		Description: "Deep Reasoning mode: max thinking + parallel analysis + challenger critic pass (/deep [on|off|<prompt>])",
		Group:       "Workflow",
		Handler: func(ctx context.Context, args string) error {
			ctrl, err := controllerFromCtx(ctx, pi)
			if err != nil {
				return err
			}
			ui := ctrl.uiContext(ctx)
			trimmed := strings.TrimSpace(args)
			switch strings.ToLower(trimmed) {
			case "":
				next := !ctrl.isDeepActive()
				ctrl.setDeepMode(next, false)
				if ui != nil {
					if next {
						ui.Notify("Deep Reasoning enabled.", "info")
					} else {
						ui.Notify("Deep Reasoning disabled.", "info")
					}
				}
				return nil
			case "on", "enable":
				ctrl.setDeepMode(true, false)
				if ui != nil {
					ui.Notify("Deep Reasoning enabled.", "info")
				}
				return nil
			case "off", "disable", "stop":
				ctrl.setDeepMode(false, false)
				if ui != nil {
					ui.Notify("Deep Reasoning disabled.", "info")
				}
				return nil
			default:
				// Avoid latching single-shot state onto an already-running turn.
				if ctrl.sess != nil && ctrl.sess.IsStreaming() && !ctrl.isDeepActive() {
					if ui != nil {
						ui.Notify("Wait for the current turn to finish before running single-shot /deep <prompt>, or use /deep on.", "warning")
					}
					return nil
				}
				singleShot := !ctrl.isDeepActive()
				ctrl.setDeepMode(true, singleShot)
				if ui != nil {
					ui.Notify("Running Deep Reasoning turn.", "info")
				}
				pi.SendUserMessage(trimmed, &extension.SendUserMessageOptions{DeliverAs: extension.DeliverAsFollowUp})
				return nil
			}
		},
	})
}
