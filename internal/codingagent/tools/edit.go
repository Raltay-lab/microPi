package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path"
	"strings"
	"time"

	"github.com/MichaelKinsy/PiG/agent"
	"github.com/MichaelKinsy/PiG/ai"
	"github.com/MichaelKinsy/PiG/internal/codingagent/checks"
	"github.com/MichaelKinsy/PiG/internal/codingagent/filetracking"
	"github.com/MichaelKinsy/PiG/internal/jsonstringify"
	"github.com/MichaelKinsy/PiG/internal/nodefs"
	"github.com/MichaelKinsy/PiG/internal/orderedjson"
	"github.com/MichaelKinsy/PiG/internal/text"
	"github.com/MichaelKinsy/PiG/internal/utf8stream"
)

// ─── Edit Tool ────────────────────────────────────────────────────────────────

type editEntry struct {
	OldText string `json:"oldText"`
	NewText string `json:"newText"`
}

type editParams struct {
	Path  string      `json:"path"`
	Edits []editEntry `json:"edits"`
}

// EditOperations delegates file editing. Each callback completes before the mutation queue advances.
// Ports packages/coding-agent/src/core/tools/edit.ts.
type EditOperations struct {
	ReadFile  func(string) ([]byte, error)
	WriteFile func(string, string) error
	Access    func(string) error

	remoteActive  func() bool
	remoteBase    *EditOperations
	resolveRemote func(string) string
	readFileCtx   func(ctx context.Context, path string) ([]byte, error)
	writeFileCtx  func(ctx context.Context, path, content string) error
	accessCtx     func(ctx context.Context, path string) error
}

func (o EditOperations) access(ctx context.Context, p string) error {
	if o.accessCtx != nil {
		return o.accessCtx(ctx, p)
	}
	return o.Access(p)
}

func (o EditOperations) readFile(ctx context.Context, p string) ([]byte, error) {
	if o.readFileCtx != nil {
		return o.readFileCtx(ctx, p)
	}
	return o.ReadFile(p)
}

func (o EditOperations) writeFile(ctx context.Context, p, content string) error {
	if o.writeFileCtx != nil {
		return o.writeFileCtx(ctx, p, content)
	}
	return o.WriteFile(p, content)
}

// EditTool performs exact-text-replacement edits on files.
// Mirrors upstream packages/coding-agent/src/core/tools/edit.ts.
type EditTool struct {
	CWD                    string
	Queue                  *FileMutationQueue // serialises concurrent edits
	Operations             *EditOperations
	Tracker                *filetracking.Tracker
	Checks                 *checks.BackgroundChecks
	DisablePostEditSnippet bool
}

// computeEditDiff is generateEditDiff; tests replace it to fail the diff.
var computeEditDiff = generateEditDiff

func (t *EditTool) activeOperations() (*EditOperations, bool) {
	ops := t.Operations
	for ops != nil && ops.remoteActive != nil {
		if ops.remoteActive() {
			return ops, true
		}
		ops = ops.remoteBase
	}
	return ops, false
}

func (t *EditTool) operationsFor(active *EditOperations) EditOperations {
	if active != nil {
		return *active
	}
	return EditOperations{ReadFile: nodefs.ReadFile, WriteFile: writeFileString, Access: accessReadWrite}
}

func (t *EditTool) operations() EditOperations {
	active, _ := t.activeOperations()
	return t.operationsFor(active)
}

func (t *EditTool) Name() string  { return "edit" }
func (t *EditTool) Label() string { return "" }

func (t *EditTool) Schema() ai.ToolSchema { return t.schema(false) }

// BorrowedSchema is Schema with the parameters shared, not copied: the caller reads them and never modifies them.
func (t *EditTool) BorrowedSchema() ai.ToolSchema { return t.schema(true) }

func (t *EditTool) schema(borrow bool) ai.ToolSchema {
	return toolSchemaWithParameters(ai.ToolSchema{
		Name:                "edit",
		Description:         "Edit a single file using exact text replacement. Every edits[].oldText must match a unique, non-overlapping region of the original file (merge nearby changes; avoid large unchanged blocks).",
		ConstrainedSampling: strictToolSampling(),
		PromptGuidelines: []string{
			"Use edit for targeted changes; batch same-file edits in one call.",
		},
	}, `{"type":"object","required":["path","edits"],"properties":{
		"path":{"type":"string","description":"Path to the file to edit (relative or absolute)"},
		"edits":{"type":"array","minItems":1,"items":{"type":"object","required":["oldText","newText"],"properties":{
			"oldText":{"type":"string","description":"Exact original text to replace."},
			"newText":{"type":"string","description":"Replacement text."}
		}},"description":"Targeted replacements matched against the original file."}
	}}`, borrow)
}

// µPi: parallel with per-canonical-path write locking (FileLockParticipant), so disjoint-file edits
// execute concurrently while same-file and overlapping-directory accesses serialize in source order.
func (t *EditTool) ExecutionMode() agent.ToolExecutionMode { return agent.ToolModeParallel }

// FileLockAccess implements agent.FileLockParticipant for per-file batch write serialization.
//
// µPi: declares a write lock on the target path so concurrent edits on different files run in
// parallel while conflicting same-file or directory accesses serialize in strict source order.
func (t *EditTool) FileLockAccess(ctx context.Context, rawParams json.RawMessage) (agent.FileLockAccess, bool) {
	var p struct {
		Path string `json:"path"`
	}
	if err := json.Unmarshal(NormalizeToolArguments(rawParams, EditTopLevelAliases), &p); err != nil || strings.TrimSpace(p.Path) == "" {
		return agent.FileLockAccess{}, false
	}
	activeOps, isRemote := t.activeOperations()
	if isRemote {
		_, trackPath := resolveRemoteToolPaths(p.Path, activeOps.resolveRemote)
		return agent.FileLockAccess{Path: "\x00remote:" + path.Clean(trackPath), Write: true, IsDir: false}, true
	}
	cwd, err := toolCWD(ctx, t.CWD)
	if err != nil {
		return agent.FileLockAccess{}, false
	}
	resolved, err := resolvePath(cwd, p.Path)
	if err != nil {
		return agent.FileLockAccess{}, false
	}
	return agent.FileLockAccess{Path: resolved, Write: true, IsDir: false}, true
}

// RegistersInFileMutationQueue implements agent.RegistersInFileMutationQueue: the parallel dispatcher registers this call in the queue after the extension
// tools before it in the batch started, as Pi runs their synchronous prefixes first.
func (t *EditTool) RegistersInFileMutationQueue() bool { return true }

// ReserveMutationOrder implements agent.QueueOrderable: the parallel
// dispatcher calls this synchronously, in tool-call order, before spawning
// this call's goroutine, so this edit's place in the shared file mutation
// queue is fixed before goroutine scheduling can reorder it. Returns
// ok=false whenever Execute would not reach the queue either (invalid
// params or no edits), so no reservation is ever left un-awaited.
func (t *EditTool) ReserveMutationOrder(rawParams json.RawMessage) (*agent.MutationTicket, bool) {
	if t.Queue == nil {
		return nil, false
	}
	if _, isRemote := t.activeOperations(); isRemote {
		// µPi: skip local FileMutationQueue for remote paths so canonicalKey/os.Stat never probes local disk or fails with local EACCES.
		return nil, false
	}
	var p editReservation
	if err := json.Unmarshal(prepareEditArgumentsRaw(rawParams), &p); err != nil || len(p.Edits) == 0 {
		return nil, false
	}
	path, err := resolvePath(t.CWD, p.Path)
	if err != nil {
		return nil, false
	}
	ticket, err := t.Queue.Reserve(path)
	if err != nil {
		return nil, false
	}
	return &agent.MutationTicket{Wait: ticket.Wait, Release: ticket.Release}, true
}

// PrepareArguments implements agent.ArgumentPreparer, mirroring upstream
// edit.ts `prepareArguments: prepareEditArguments`: models that send edits
// as a JSON string, as a single edit object, or in the legacy top-level
// {oldText, newText} shape reach the schema validator as {path, edits:[…]}.
// Anything else passes through unchanged.
func (t *EditTool) PrepareArguments(raw json.RawMessage) (json.RawMessage, error) {
	return prepareEditArgumentsRaw(raw), nil
}

// editReservation is editParams for ReserveMutationOrder: it decodes the path and the number of edits, and checks the type of every
// member the full decode reads, without unquoting the texts.
type editReservation struct {
	Path  string `json:"path"`
	Edits []struct {
		OldText unreadString `json:"oldText"`
		NewText unreadString `json:"newText"`
	} `json:"edits"`
}

// memberShape records how often a member was decoded (encoding/json also matches keys that differ only in case) and the first byte
// of its last value.
type memberShape struct {
	seen  int
	first byte
}

func (m *memberShape) UnmarshalJSON(raw []byte) error {
	m.seen++
	m.first = raw[0]
	return nil
}

// editArgumentsShape is the top-level members prepareEditArgumentsRaw rewrites.
type editArgumentsShape struct {
	Edits   memberShape `json:"edits"`
	OldText memberShape `json:"oldText"`
	NewText memberShape `json:"newText"`
}

// jsonKeyHasUnicodeEscape reports whether any JSON object key in raw contains a \u escape sequence.
// It ignores \u escapes inside JSON string values (such as encoding/json HTML-escaping <, >, & as \u003c).
func jsonKeyHasUnicodeEscape(raw []byte) bool {
	if !bytes.Contains(raw, []byte(`\u`)) {
		return false
	}
	for i := 0; i < len(raw); {
		if raw[i] != '"' {
			i++
			continue
		}
		i++ // skip opening quote
		hasEscapeU := false
		for i < len(raw) {
			switch raw[i] {
			case '\\':
				if i+1 >= len(raw) {
					return false
				}
				if raw[i+1] == 'u' {
					hasEscapeU = true
				}
				i += 2
			case '"':
				i++
				goto afterString
			default:
				i++
			}
		}
		return false
	afterString:
		if !hasEscapeU {
			continue
		}
		j := i
		for j < len(raw) && (raw[j] == ' ' || raw[j] == '\t' || raw[j] == '\r' || raw[j] == '\n') {
			j++
		}
		if j < len(raw) && raw[j] == ':' {
			return true
		}
	}
	return false
}

// prepareEditArgumentsRaw mirrors upstream prepareEditArguments on the raw
// JSON arguments.
func prepareEditArgumentsRaw(raw json.RawMessage) json.RawMessage {
	// Valid arguments with one edits array and no top-level oldText or newText (in any letter case),
	// no Claude/Qwen/open-weights aliases, and no \u-escaped keys are left as they are without orderedjson copying.
	if !bytes.Contains(raw, []byte("file_path")) &&
		!bytes.Contains(raw, []byte("absolute_path")) &&
		!bytes.Contains(raw, []byte("old_string")) &&
		!bytes.Contains(raw, []byte("new_string")) &&
		!bytes.Contains(raw, []byte("old_text")) &&
		!bytes.Contains(raw, []byte("new_text")) &&
		!jsonKeyHasUnicodeEscape(raw) {
		var shape editArgumentsShape
		if json.Unmarshal(raw, &shape) == nil && shape.Edits.seen == 1 && shape.Edits.first == '[' && shape.OldText.seen == 0 && shape.NewText.seen == 0 {
			return raw
		}
	}
	return prepareEditArgumentsOrdered(raw)
}

// prepareEditArgumentsOrdered is prepareEditArgumentsRaw by an ordered parse of the arguments.
func prepareEditArgumentsOrdered(raw json.RawMessage) json.RawMessage {
	args, err := orderedjson.Parse(raw)
	if err != nil {
		return raw
	}
	changed := renameOrderedAliases(args, EditTopLevelAliases)
	// Assigning args.edits keeps its position when the member exists and appends it otherwise, as a JS object does.
	if editsRaw, ok := args.Get("edits"); ok && isJSONString(editsRaw) {
		var inner string
		if json.Unmarshal(editsRaw, &inner) == nil {
			// JSON.parse skips only JSON whitespace; strings.TrimSpace would also accept \v, \f, U+0085 and U+00A0.
			switch innerRaw := json.RawMessage(strings.Trim(inner, " \t\n\r")); {
			case json.Valid(innerRaw) && len(innerRaw) > 0 && innerRaw[0] == '[':
				args.Set("edits", innerRaw)
				changed = true
			case json.Valid(innerRaw):
				normalized := NormalizeToolArguments(innerRaw, EditReplacementAliases)
				if isSingleEditInput(normalized) {
					args.Set("edits", append(append(json.RawMessage("["), normalized...), ']'))
					changed = true
				}
			}
		}
	} else if ok {
		normalizedSingle := NormalizeToolArguments(editsRaw, EditReplacementAliases)
		if isSingleEditInput(normalizedSingle) {
			args.Set("edits", append(append(json.RawMessage("["), normalizedSingle...), ']'))
			changed = true
		}
	}
	if editsRaw, ok := args.Get("edits"); ok && len(editsRaw) > 0 && editsRaw[0] == '[' {
		var elemRaws []json.RawMessage
		if json.Unmarshal(editsRaw, &elemRaws) == nil {
			elemChanged := false
			for i, elem := range elemRaws {
				normElem := NormalizeToolArguments(elem, EditReplacementAliases)
				if !bytes.Equal(normElem, elem) {
					elemRaws[i] = normElem
					elemChanged = true
				}
			}
			if elemChanged {
				if list, err := json.Marshal(elemRaws); err == nil {
					args.Set("edits", list)
					changed = true
				}
			}
		}
	}
	oldRaw, _ := args.Get("oldText")
	newRaw, _ := args.Get("newText")
	if isJSONString(oldRaw) && isJSONString(newRaw) {
		// {...rest, edits}: rest keeps its order minus oldText and newText, and edits keeps its place in rest or goes last.
		edits := []json.RawMessage{}
		if current, ok := args.Get("edits"); ok {
			_ = json.Unmarshal(current, &edits)
		}
		edit := orderedjson.New()
		edit.Set("oldText", oldRaw)
		edit.Set("newText", newRaw)
		editRaw, _ := edit.MarshalJSON()
		edits = append(edits, editRaw)
		list, err := json.Marshal(edits)
		if err != nil {
			return raw
		}
		args.Delete("oldText")
		args.Delete("newText")
		args.Set("edits", list)
		changed = true
	}
	if !changed {
		return raw
	}
	out, err := args.MarshalJSON()
	if err != nil {
		return raw
	}
	// JSON.stringify form: no HTML escaping, integer-like members first.
	canonical, err := jsonstringify.Canonicalize(out)
	if err != nil {
		return raw
	}
	return canonical
}

// isSingleEditInput mirrors upstream isSingleEditInput: a non-array object whose oldText and newText are strings.
func isSingleEditInput(raw json.RawMessage) bool {
	edit, err := orderedjson.Parse(raw)
	if err != nil {
		return false
	}
	oldRaw, _ := edit.Get("oldText")
	newRaw, _ := edit.Get("newText")
	return isJSONString(oldRaw) && isJSONString(newRaw)
}

// isJSONString reports whether raw is a JSON string.
func isJSONString(raw json.RawMessage) bool {
	return len(raw) > 0 && raw[0] == '"'
}

// prepareEditArguments prepares the raw arguments and decodes them.
func prepareEditArguments(raw json.RawMessage) (editParams, error) {
	var p editParams
	if err := json.Unmarshal(prepareEditArgumentsRaw(raw), &p); err != nil {
		return editParams{}, fmt.Errorf("edit: invalid params: %w", err)
	}
	return p, nil
}

// Execute mirrors upstream edit.ts execute: inside the file mutation queue
// it checks access, reads, applies the edits, and writes, checking for an
// abort after each step so the queue is never released mid-write.
func (t *EditTool) Execute(ctx context.Context, _ string, rawParams json.RawMessage, _ agent.ToolUpdateCallback) (agent.AgentToolResult, error) {
	p, err := prepareEditArguments(rawParams)
	if err != nil {
		return agent.AgentToolResult{}, err
	}
	if len(p.Edits) == 0 {
		return editError("Edit tool input is invalid. edits must contain at least one replacement."), nil
	}
	cwd, err := toolCWD(ctx, t.CWD)
	if err != nil {
		return agent.AgentToolResult{}, err
	}
	activeOps, isRemote := t.activeOperations()
	var opPath, trackPath string
	if isRemote {
		// µPi: preserve remote ~ and relative paths without expanding local $HOME or joining local CWD.
		opPath, trackPath = resolveRemoteToolPaths(p.Path, activeOps.resolveRemote)
	} else {
		resolved, err := resolvePath(cwd, p.Path)
		if err != nil {
			return agent.AgentToolResult{}, err
		}
		opPath, trackPath = resolved, resolved
	}

	queue := t.Queue
	if isRemote {
		queue = nil
	}
	var result agent.AgentToolResult
	err = runQueued(ctx, queue, trackPath, func() error {
		result = t.editLocked(ctx, cwd, opPath, trackPath, activeOps, isRemote, p)
		return nil
	})
	if err != nil {
		return editError(err.Error()), nil
	}
	return result, nil
}

func editError(message string) agent.AgentToolResult {
	return agent.AgentToolResult{Content: []ai.ToolResultMessageContent{ai.TextContent{Text: message}}, Details: map[string]any{}, IsError: true, Thrown: true}
}

func editsMatchExactlyOnce(normalizedContent string, edits []editEntry) bool {
	if len(edits) == 0 {
		return false
	}
	type span struct{ start, end int }
	spans := make([]span, 0, len(edits))
	for _, e := range edits {
		old := normalizeToLF(e.OldText)
		if old == "" {
			return false
		}
		idx := strings.Index(normalizedContent, old)
		if idx < 0 {
			return false
		}
		if strings.Contains(normalizedContent[idx+1:], old) {
			return false
		}
		cur := span{start: idx, end: idx + len(old)}
		for _, prev := range spans {
			if cur.start < prev.end && prev.start < cur.end {
				return false
			}
		}
		spans = append(spans, cur)
	}
	return true
}

func statMtimeMs(path string) (float64, bool) {
	info, err := os.Stat(path)
	if err != nil {
		return 0, false
	}
	return float64(info.ModTime().UnixNano()) / 1e6, true
}

func (t *EditTool) editLocked(ctx context.Context, cwd, opPath, trackPath string, activeOps *EditOperations, isRemote bool, p editParams) agent.AgentToolResult {
	aborted := func() bool { return ctx.Err() != nil }
	if aborted() {
		return editError("Operation aborted")
	}
	ops := t.operationsFor(activeOps)
	if err := ops.access(ctx, opPath); err != nil {
		if aborted() {
			return editError("Operation aborted")
		}
		detail := "Error: " + err.Error()
		if code := nodeErrorCode(err); code != "" {
			detail = "Error code: " + code
		}
		return editError(fmt.Sprintf("Could not edit file: %s. %s.", p.Path, detail))
	}
	if aborted() {
		return editError("Operation aborted")
	}
	data, err := ops.readFile(ctx, opPath)
	if err != nil {
		if aborted() {
			return editError("Operation aborted")
		}
		return editError(NodeFSError(err, "read", ""))
	}
	if aborted() {
		return editError("Operation aborted")
	}
	var decoder utf8stream.Decoder
	rawContent := decoder.Decode(data, false)
	bom, content := text.SplitBom(rawContent)
	normalized := normalizeToLF(content)

	var (
		hasReadHere   bool
		readHere      string
		changedOnDisk bool
	)
	if t.Tracker != nil {
		var beforeMtimePtr *float64
		beforeMtimeMs := float64(time.Now().UnixMilli())
		if activeOps == nil {
			if m, ok := statMtimeMs(trackPath); ok {
				beforeMtimeMs = m
				beforeMtimePtr = &m
			}
		}
		if !t.Tracker.StateTracker().HasBeenRead(trackPath) {
			if !editsMatchExactlyOnce(normalized, p.Edits) {
				if err := t.Tracker.AssertCanModifyExistingFile(trackPath, nil, &rawContent); err != nil {
					return editError(err.Error())
				}
			}
			hasReadHere = true
			trackCWD := cwd
			if isRemote {
				trackCWD = trackPath
			}
			readHere = t.Tracker.OnFileRead(trackPath, rawContent, beforeMtimeMs, trackCWD, data, true)
			if isRemote {
				readHere = ""
			}
		}
		if err := t.Tracker.AssertCanModifyExistingFile(trackPath, beforeMtimePtr, &rawContent); err != nil {
			if errors.Is(err, filetracking.ErrStaleFile) {
				if editsMatchExactlyOnce(normalized, p.Edits) {
					changedOnDisk = true
				} else {
					msg := err.Error()
					if _, matchErr := applyEditsToNormalizedContent(normalized, p.Edits, p.Path); matchErr != nil {
						var notFound *EditNotFoundError
						if errors.As(matchErr, &notFound) && notFound.EditIndex >= 0 && notFound.EditIndex < len(p.Edits) {
							if closest := DescribeClosestText(normalized, p.Edits[notFound.EditIndex].OldText); closest != "" {
								msg += "\n\n" + closest
							}
						}
					}
					return editError(msg)
				}
			} else {
				return editError(err.Error())
			}
		}
		if aborted() {
			return editError("Operation aborted")
		}
	}

	applied, err := applyEditsToNormalizedContent(normalized, p.Edits, p.Path)
	if err != nil {
		var notFound *EditNotFoundError
		if errors.As(err, &notFound) {
			errMsg := notFound.Error()
			// µPi: when Tracker is wired (session mode) and a non-trivial replacement (>=20 non-whitespace chars) is
			// already present in the file, report that the edit appears already applied while keeping
			// Tracker==nil PiG parity untouched.
			if t.Tracker != nil && notFound.EditIndex >= 0 && notFound.EditIndex < len(p.Edits) {
				normalizedNew := normalizeToLF(p.Edits[notFound.EditIndex].NewText)
				if len(strings.TrimSpace(normalizedNew)) >= 20 && strings.Contains(normalized, normalizedNew) {
					errMsg += "\n\nNote: the replacement text is already present in the file; this edit appears to have already been applied."
				}
			}
			if closest := DescribeClosestText(normalized, p.Edits[notFound.EditIndex].OldText); closest != "" {
				errMsg += "\n\n" + closest
			}
			return editError(errMsg)
		}
		return editError(err.Error())
	}
	// Diff before writing, so diff computation cannot fail after the write.
	editDiff := computeEditDiff(p.Path, applied.baseContent, applied.newContent, applied.replacements, 4)
	if aborted() {
		return editError("Operation aborted")
	}
	// Splice into the original text, so untouched lines keep their line endings. Without any CR the original is the normalized text,
	// and the normalized result is already final.
	final := bom + applied.newContent
	if content != normalized {
		final = bom + applyReplacementsToOriginal(content, applied.replacements)
	}
	// µPi: gate local background checks dynamically on local execution and abort before writing if cancelled during baseline wait.
	if t.Checks != nil && activeOps == nil {
		t.Checks.AwaitBaseline(ctx, trackPath)
		if aborted() {
			return editError("Operation aborted")
		}
	}
	if err := ops.writeFile(ctx, opPath, final); err != nil {
		if aborted() {
			return editError("Operation aborted")
		}
		return editError(NodeFSError(err, "open", opPath))
	}
	if aborted() {
		return editError("Operation aborted")
	}

	var suffix string
	if t.Tracker != nil {
		afterMtimeMs := float64(time.Now().UnixMilli())
		if activeOps == nil {
			if m, ok := statMtimeMs(trackPath); ok {
				afterMtimeMs = m
			}
		}
		suffix = t.Tracker.OnFileModified(filetracking.FileModifiedParams{
			AbsolutePath:           trackPath,
			NewContent:             final,
			DisplayContent:         applied.newContent,
			NewMtimeMs:             afterMtimeMs,
			FirstChangedLine:       editDiff.firstChangedLine,
			IncludePostEditSnippet: !t.DisablePostEditSnippet,
		})
		// µPi: emit nested instruction reminders even when the file was previously read (e.g. if a nested
		// AGENTS.md was created after the read or after ResetNestedInstructions on compaction).
		if readHere == "" && !isRemote {
			readHere = t.Tracker.DiscoverNestedInstructions(trackPath, cwd)
		}
	}
	if t.Checks != nil && activeOps == nil {
		t.Checks.OnEdited(trackPath)
	}

	msg := fmt.Sprintf("Successfully replaced %d block(s) in %s.", len(p.Edits), p.Path)
	if hasReadHere {
		msg += " The file had not been read in this session; every oldText matched it exactly once."
	}
	if changedOnDisk {
		msg += " The file had changed on disk since it was last read; the edit was applied to its current content."
	}
	if t.Tracker != nil {
		// µPi: concise post-edit freshness note discourages redundant read-back calls while preserving Tracker==nil PiG parity.
		msg += " The file on disk matches this edit; no need to read it back."
	}
	msg += suffix + readHere

	return agent.AgentToolResult{
		Content: []ai.ToolResultMessageContent{ai.TextContent{Text: msg}},
		Details: &EditToolDetails{Diff: editDiff.diff, Patch: editDiff.patch, FirstChangedLine: editDiff.firstChangedLine},
	}
}
