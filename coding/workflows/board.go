package workflows

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/MichaelKinsy/PiG/coding"
	"github.com/MichaelKinsy/PiG/coding/extension"
	"github.com/MichaelKinsy/PiG/coding/subagents"
)

// µPi: shared agent-to-agent and user-to-agent communication board for /teamwork and /swarm.
// Workers, the orchestrator, the root agent, and the user can post structured notes
// (finding, interface, warning, decision, handoff, user) and read them at any time.

const maxBoardNotes = 120

func normalizeBoardNoteKind(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "finding", "interface", "warning", "decision", "handoff", "user":
		return strings.ToLower(strings.TrimSpace(raw))
	default:
		return "finding"
	}
}

func maxBoardNoteNum(notes []coding.BoardNote) int {
	maxN := len(notes)
	for _, n := range notes {
		id := strings.TrimSpace(n.ID)
		if len(id) > 1 && (id[0] == 'N' || id[0] == 'n') {
			if v, err := strconv.Atoi(id[1:]); err == nil && v > maxN {
				maxN = v
			}
		}
	}
	return maxN
}

// postBoardNote appends a note to the active /teamwork or /swarm board, persists it, and notifies subscribers.
func (c *Controller) postBoardNote(kind, topic, body, author string) (coding.BoardNote, error) {
	body = strings.TrimSpace(body)
	if body == "" {
		return coding.BoardNote{}, errors.New("board note body must not be empty")
	}
	topic = strings.TrimSpace(topic)
	if topic == "" {
		topic = "General"
	}
	author = strings.TrimSpace(author)
	if author == "" {
		author = "root"
	}
	k := normalizeBoardNoteKind(kind)

	c.mu.Lock()
	var target *[]coding.BoardNote
	var counter *int
	var persist func()
	var notifyOrchID string

	switch {
	case c.activeMode == "teamwork" && c.teamwork != nil:
		target = &c.teamwork.snap.BoardNotes
		counter = &c.teamwork.nextBoardNoteNum
		persist = c.persistTeamworkLocked
		c.teamwork.lastProgress = time.Now()
		if k == "user" && c.teamwork.snap.Active {
			notifyOrchID = c.teamwork.snap.OrchestratorID
		}
	case c.activeMode == "swarm" && c.swarm != nil:
		target = &c.swarm.board.BoardNotes
		counter = &c.swarm.nextBoardNoteNum
		persist = c.persistSwarmLocked
	case c.teamwork != nil && c.teamwork.snap.Active:
		target = &c.teamwork.snap.BoardNotes
		counter = &c.teamwork.nextBoardNoteNum
		persist = c.persistTeamworkLocked
		c.teamwork.lastProgress = time.Now()
		if k == "user" {
			notifyOrchID = c.teamwork.snap.OrchestratorID
		}
	case c.swarm != nil && c.swarm.board.Active:
		target = &c.swarm.board.BoardNotes
		counter = &c.swarm.nextBoardNoteNum
		persist = c.persistSwarmLocked
	default:
		c.mu.Unlock()
		return coding.BoardNote{}, errors.New("no active /teamwork or /swarm board")
	}

	if min := maxBoardNoteNum(*target); *counter < min {
		*counter = min
	}
	*counter++
	note := coding.BoardNote{
		ID:        fmt.Sprintf("N%d", *counter),
		Kind:      k,
		Topic:     topic,
		Body:      body,
		Author:    author,
		CreatedAt: time.Now().UTC(),
	}
	*target = append(*target, note)
	if len(*target) > maxBoardNotes {
		*target = (*target)[len(*target)-maxBoardNotes:]
	}
	persist()
	c.mu.Unlock()

	c.notify()

	// When the user posts a direction on an active /teamwork board, also deliver it to the orchestrator.
	if notifyOrchID != "" && c.sess != nil {
		if mgr := subagents.ForSession(c.sess); mgr != nil {
			_, _ = mgr.SendMessage("root", notifyOrchID, fmt.Sprintf("[User posted to Shared Board — %s]: %s", topic, body))
		}
	}
	return note, nil
}

// readBoardNotes returns a filtered copy of notes from the active (or most recent) /teamwork or /swarm board.
func (c *Controller) readBoardNotes(kindFilter, topicFilter string, limit int) []coding.BoardNote {
	c.mu.Lock()
	defer c.mu.Unlock()

	var src []coding.BoardNote
	switch {
	case c.activeMode == "teamwork" && c.teamwork != nil:
		src = c.teamwork.snap.BoardNotes
	case c.activeMode == "swarm" && c.swarm != nil:
		src = c.swarm.board.BoardNotes
	case c.teamwork != nil:
		src = c.teamwork.snap.BoardNotes
	case c.swarm != nil:
		src = c.swarm.board.BoardNotes
	}
	if len(src) == 0 {
		return nil
	}

	kindFilter = strings.ToLower(strings.TrimSpace(kindFilter))
	topicFilter = strings.ToLower(strings.TrimSpace(topicFilter))
	out := make([]coding.BoardNote, 0, len(src))
	for _, n := range src {
		if kindFilter != "" && strings.ToLower(n.Kind) != kindFilter {
			continue
		}
		if topicFilter != "" && !strings.Contains(strings.ToLower(n.Topic), topicFilter) && !strings.Contains(strings.ToLower(n.Body), topicFilter) {
			continue
		}
		out = append(out, n)
	}
	if limit > 0 && len(out) > limit {
		out = out[len(out)-limit:]
	}
	return slices.Clone(out)
}

// formatBoardNotesContext renders recent shared board notes as a compact XML-tagged context block for workers/auditors.
func formatBoardNotesContext(notes []coding.BoardNote, maxItems int) string {
	if len(notes) == 0 {
		return ""
	}
	if maxItems > 0 && len(notes) > maxItems {
		notes = notes[len(notes)-maxItems:]
	}
	var b strings.Builder
	b.WriteString("<shared_board>\n")
	for _, n := range notes {
		fmt.Fprintf(&b, "- [%s | %s | @%s]: %s\n", strings.ToUpper(n.Kind), n.Topic, n.Author, n.Body)
	}
	b.WriteString("</shared_board>")
	return b.String()
}

func (c *Controller) makeBoardPostTool(author string) extension.ToolDefinition {
	return extension.ToolDefinition{
		Name:          "board_post",
		Label:         "board_post",
		Description:   "Post a structured note to the shared /teamwork or /swarm agent communication board so peer workers, the orchestrator, and the user can coordinate findings, API contracts, warnings, decisions, or handoffs.",
		PromptSnippet: "Post a finding, interface contract, warning, decision, or handoff to the shared agent board.",
		Parameters: json.RawMessage(`{
			"type": "object",
			"properties": {
				"kind": { "type": "string", "enum": ["finding", "interface", "warning", "decision", "handoff"], "description": "Category of the board note." },
				"topic": { "type": "string", "description": "Short topic or component name (e.g. 'API Contract', 'Auth', 'Blocker')." },
				"body": { "type": "string", "description": "Concise note content for peer agents and the user." }
			},
			"required": ["topic", "body"]
		}`),
		ExecutionMode: "sequential",
		Execute: func(_ context.Context, _ string, args json.RawMessage, _ extension.AgentToolUpdateCallback) (extension.AgentToolResult, error) {
			var input struct {
				Kind  string `json:"kind"`
				Topic string `json:"topic"`
				Body  string `json:"body"`
			}
			if err := json.Unmarshal(args, &input); err != nil {
				return extension.AgentToolResult{}, fmt.Errorf("invalid board_post arguments: %w", err)
			}
			note, err := c.postBoardNote(input.Kind, input.Topic, input.Body, author)
			if err != nil {
				return extension.AgentToolResult{}, err
			}
			return textResult(fmt.Sprintf("Posted note %s [%s | %s] to shared board.", note.ID, note.Kind, note.Topic), note), nil
		},
	}
}

func (c *Controller) makeBoardReadTool() extension.ToolDefinition {
	return extension.ToolDefinition{
		Name:          "board_read",
		Label:         "board_read",
		Description:   "Read notes posted by peer agents, the orchestrator, or the user on the shared /teamwork or /swarm communication board.",
		PromptSnippet: "Read shared notes posted by peer agents and the user.",
		Parameters: json.RawMessage(`{
			"type": "object",
			"properties": {
				"kind": { "type": "string", "enum": ["finding", "interface", "warning", "decision", "handoff", "user"], "description": "Optional kind filter." },
				"topic": { "type": "string", "description": "Optional substring filter on topic or body." },
				"limit": { "type": "integer", "minimum": 1, "description": "Optional max number of most-recent notes to return (default 30)." }
			}
		}`),
		ExecutionMode: "parallel",
		Execute: func(_ context.Context, _ string, args json.RawMessage, _ extension.AgentToolUpdateCallback) (extension.AgentToolResult, error) {
			var input struct {
				Kind  string `json:"kind"`
				Topic string `json:"topic"`
				Limit int    `json:"limit"`
			}
			if len(args) > 0 {
				if err := json.Unmarshal(args, &input); err != nil {
					return extension.AgentToolResult{}, fmt.Errorf("invalid board_read arguments: %w", err)
				}
			}
			if input.Limit <= 0 {
				input.Limit = 30
			}
			notes := c.readBoardNotes(input.Kind, input.Topic, input.Limit)
			if len(notes) == 0 {
				return textResult("(shared board has no matching notes yet)", map[string]any{"notes": []coding.BoardNote{}}), nil
			}
			return textResult(formatBoardNotesContext(notes, input.Limit)+"\n\n"+marshalJSON(notes), map[string]any{"notes": notes}), nil
		},
	}
}

func boardPostRootTool(pi extension.API) extension.ToolDefinition {
	def := (&Controller{}).makeBoardPostTool("root")
	def.DefaultActive = new(false)
	def.Execute = func(ctx context.Context, id string, args json.RawMessage, upd extension.AgentToolUpdateCallback) (extension.AgentToolResult, error) {
		ctrl, err := controllerFromCtx(ctx, pi)
		if err != nil {
			return extension.AgentToolResult{}, err
		}
		return ctrl.makeBoardPostTool("root").Execute(ctx, id, args, upd)
	}
	return def
}

func boardReadRootTool(pi extension.API) extension.ToolDefinition {
	def := (&Controller{}).makeBoardReadTool()
	def.DefaultActive = new(false)
	def.Execute = func(ctx context.Context, id string, args json.RawMessage, upd extension.AgentToolUpdateCallback) (extension.AgentToolResult, error) {
		ctrl, err := controllerFromCtx(ctx, pi)
		if err != nil {
			return extension.AgentToolResult{}, err
		}
		return ctrl.makeBoardReadTool().Execute(ctx, id, args, upd)
	}
	return def
}
