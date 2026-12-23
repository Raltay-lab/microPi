package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/MichaelKinsy/PiG/agent"
	"github.com/MichaelKinsy/PiG/ai"
	"github.com/MichaelKinsy/PiG/internal/codingagent/checks"
	"github.com/MichaelKinsy/PiG/internal/codingagent/filetracking"
	"github.com/MichaelKinsy/PiG/internal/nodefs"
)

// ─── Write Tool ───────────────────────────────────────────────────────────────

const (
	writeRefusalMaxChars         = 30000
	writeRefusalMaxFileBytes     = 5 << 20
	writeRefusalBinaryProbeBytes = 8 * 1024
)

func isBinaryPrefix(data []byte) bool {
	if len(data) > writeRefusalBinaryProbeBytes {
		data = data[:writeRefusalBinaryProbeBytes]
	}
	return bytes.IndexByte(data, 0) >= 0
}

func unreadWriteRefusal(path, existing string) (msg string, truncated bool) {
	runes := []rune(existing)
	if len(runes) > writeRefusalMaxChars {
		shown := string(runes[:writeRefusalMaxChars])
		return fmt.Sprintf("Not written: %s exists and was not read, and only the first %d of %d characters are shown below. Inspect it with read (using offset/limit for large files) before replacing it.\n\n%s\n[cut at %d of %d characters: read the rest with read using offset/limit]", path, writeRefusalMaxChars, len(runes), shown, writeRefusalMaxChars, len(runes)), true
	}
	return fmt.Sprintf("Not written: %s exists and was not read, so writing would replace what is below unseen. It counts as read now: write again to replace it, or edit it.\n\n%s", path, existing), false
}

func formatSize64(size int64) string {
	switch {
	case size < 1024:
		return strconv.FormatInt(size, 10) + "B"
	case size < 1024*1024:
		scaled := int64((float64(size)/1024.0)*10 + 0.5)
		return strconv.FormatInt(scaled/10, 10) + "." + string('0'+byte(scaled%10)) + "KB"
	default:
		scaled := int64((float64(size)/(1024.0*1024.0))*10 + 0.5)
		return strconv.FormatInt(scaled/10, 10) + "." + string('0'+byte(scaled%10)) + "MB"
	}
}

func unreadWriteBinaryRefusal(path string, size int64) string {
	if size > writeRefusalMaxFileBytes {
		return fmt.Sprintf("Not written: %s exists and was not read (binary file, %s exceeds the %s preview limit). Inspect it with read before replacing it.", path, formatSize64(size), formatSize64(writeRefusalMaxFileBytes))
	}
	return fmt.Sprintf("Not written: %s exists and was not read (binary file, %s). Inspect it with read before replacing it.", path, formatSize64(size))
}

func unreadWriteTooLargeRefusal(path string, size int64) string {
	sizeStr := formatSize64(size)
	limitStr := formatSize64(writeRefusalMaxFileBytes)
	if sizeStr == limitStr {
		sizeStr = fmt.Sprintf("%d bytes", size)
	}
	return fmt.Sprintf("Not written: %s exists and was not read (%s exceeds the %s preview limit). Inspect it with read (using offset/limit for large files) before replacing it.", path, sizeStr, limitStr)
}

type writeParams struct {
	Path    string `json:"path"`
	Content string `json:"content"`
}

// WriteOperations delegates file creation. Each callback completes before the mutation queue advances.
// Ports packages/coding-agent/src/core/tools/write.ts.
type WriteOperations struct {
	WriteFile    func(string, string) error
	Mkdir        func(string) error
	ReadExisting func(string) (string, bool, error)

	remoteActive    func() bool
	remoteBase      *WriteOperations
	resolveRemote   func(string) string
	writeFileCtx    func(ctx context.Context, path, content string) error
	mkdirCtx        func(ctx context.Context, dir string) error
	readExistingCtx func(ctx context.Context, path string) (string, bool, error)
}

func (o WriteOperations) writeFile(ctx context.Context, p, content string) error {
	if o.writeFileCtx != nil {
		return o.writeFileCtx(ctx, p, content)
	}
	return o.WriteFile(p, content)
}

func (o WriteOperations) mkdir(ctx context.Context, dir string) error {
	if o.mkdirCtx != nil {
		return o.mkdirCtx(ctx, dir)
	}
	return o.Mkdir(dir)
}

func (o WriteOperations) readExisting(ctx context.Context, p string) (string, bool, error) {
	if o.readExistingCtx != nil {
		return o.readExistingCtx(ctx, p)
	}
	return o.ReadExisting(p)
}

// WriteTool creates or overwrites files.
type WriteTool struct {
	CWD        string
	Queue      *FileMutationQueue // serialises concurrent writes
	Operations *WriteOperations
	Tracker    *filetracking.Tracker
	Checks     *checks.BackgroundChecks
}

func (t *WriteTool) activeOperations() (*WriteOperations, bool) {
	ops := t.Operations
	for ops != nil && ops.remoteActive != nil {
		if ops.remoteActive() {
			return ops, true
		}
		ops = ops.remoteBase
	}
	return ops, false
}

func (t *WriteTool) operationsFor(active *WriteOperations) WriteOperations {
	if active != nil {
		return *active
	}
	return WriteOperations{WriteFile: writeFileString, Mkdir: func(dir string) error { return os.MkdirAll(dir, 0o755) }}
}

// writeFileString is os.WriteFile(path, []byte(content), 0o644) without copying content: File.WriteString writes the string's bytes.
func writeFileString(path, content string) error {
	f, err := nodefs.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o644)
	if err != nil {
		return err
	}
	_, err = f.WriteString(content)
	if closeErr := f.Close(); closeErr != nil && err == nil {
		err = closeErr
	}
	return err
}

// unreadString is a string member decoded for its type only. It fails exactly where decoding into a string fails (any JSON value but a
// string or null) without unquoting the text, so a reservation that needs only the path does not copy the content.
type unreadString struct{}

func (*unreadString) UnmarshalJSON(raw []byte) error {
	if raw[0] == '"' || string(raw) == "null" {
		return nil
	}
	return errors.New("tools: value is not a string")
}

// writeReservation is writeParams for ReserveMutationOrder: it decodes the path and checks the content's type.
type writeReservation struct {
	Path    string       `json:"path"`
	Content unreadString `json:"content"`
}

func (t *WriteTool) Name() string  { return "write" }
func (t *WriteTool) Label() string { return "" }

func (t *WriteTool) Schema() ai.ToolSchema { return t.schema(false) }

// BorrowedSchema is Schema with the parameters shared, not copied: the caller reads them and never modifies them.
func (t *WriteTool) BorrowedSchema() ai.ToolSchema { return t.schema(true) }

func (t *WriteTool) schema(borrow bool) ai.ToolSchema {
	return toolSchemaWithParameters(ai.ToolSchema{
		Name:                "write",
		Description:         "Write content to a file. Creates the file if it doesn't exist, overwrites if it does. Automatically creates parent directories.",
		ConstrainedSampling: strictToolSampling(),
		PromptGuidelines: []string{
			"Use write only for new files or complete rewrites. Read an existing file before overwriting it with write (or use edit for targeted changes).",
		},
	}, `{"type":"object","required":["path","content"],"properties":{
		"path":{"type":"string","description":"Path to the file to write (relative or absolute)"},
		"content":{"type":"string","description":"Content to write to the file"}
	}}`, borrow)
}

// µPi: parallel with per-canonical-path write locking (FileLockParticipant), so disjoint-file writes
// execute concurrently while same-file and overlapping-directory accesses serialize in source order.
func (t *WriteTool) ExecutionMode() agent.ToolExecutionMode { return agent.ToolModeParallel }

// FileLockAccess implements agent.FileLockParticipant for per-file batch write serialization.
//
// µPi: declares a write lock on the target path so concurrent writes on different files run in
// parallel while conflicting same-file or directory accesses serialize in strict source order.
func (t *WriteTool) FileLockAccess(ctx context.Context, rawParams json.RawMessage) (agent.FileLockAccess, bool) {
	var p struct {
		Path string `json:"path"`
	}
	if err := json.Unmarshal(NormalizeToolArguments(rawParams, ReadPathAliases), &p); err != nil || strings.TrimSpace(p.Path) == "" {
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
func (t *WriteTool) RegistersInFileMutationQueue() bool { return true }

// PrepareArguments implements agent.ArgumentPreparer, normalizing file_path/absolute_path -> path.
func (t *WriteTool) PrepareArguments(raw json.RawMessage) (json.RawMessage, error) {
	return NormalizeToolArguments(raw, ReadPathAliases), nil
}

// ReserveMutationOrder implements agent.QueueOrderable: the parallel
// dispatcher calls this synchronously, in tool-call order, before spawning
// this call's goroutine, so this write's place in the shared file mutation
// queue is fixed before goroutine scheduling can reorder it. Returns
// ok=false whenever Execute would not reach the queue either (invalid
// params), so no reservation is ever left un-awaited.
func (t *WriteTool) ReserveMutationOrder(rawParams json.RawMessage) (*agent.MutationTicket, bool) {
	if t.Queue == nil {
		return nil, false
	}
	if _, isRemote := t.activeOperations(); isRemote {
		// µPi: skip local FileMutationQueue for remote paths so canonicalKey/os.Stat never probes local disk or fails with local EACCES.
		return nil, false
	}
	var p writeReservation
	if err := json.Unmarshal(NormalizeToolArguments(rawParams, ReadPathAliases), &p); err != nil {
		return nil, false
	}
	resolved, err := resolvePath(t.CWD, p.Path)
	if err != nil {
		return nil, false
	}
	ticket, err := t.Queue.Reserve(resolved)
	if err != nil {
		return nil, false
	}
	return &agent.MutationTicket{Wait: ticket.Wait, Release: ticket.Release}, true
}

// Execute mirrors upstream write.ts execute: inside the file mutation queue
// create the parent directories and write the file, checking for an abort
// after each step.
func (t *WriteTool) Execute(ctx context.Context, _ string, rawParams json.RawMessage, _ agent.ToolUpdateCallback) (agent.AgentToolResult, error) {
	var p writeParams
	if err := json.Unmarshal(NormalizeToolArguments(rawParams, ReadPathAliases), &p); err != nil {
		return agent.AgentToolResult{}, fmt.Errorf("write: invalid params: %w", err)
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

	ops := t.operationsFor(activeOps)
	queue := t.Queue
	if isRemote {
		queue = nil
	}
	var failure string
	var nestedReminder string
	if err := runQueued(ctx, queue, trackPath, func() error {
		if ctx.Err() != nil {
			failure = "Operation aborted"
			return nil
		}
		if t.Tracker != nil {
			if activeOps == nil {
				if existingInfo, statErr := os.Stat(trackPath); statErr == nil {
					if ctx.Err() != nil {
						failure = "Operation aborted"
						return nil
					}
					mtimeMs := float64(existingInfo.ModTime().UnixNano()) / 1e6
					if !t.Tracker.StateTracker().HasBeenRead(trackPath) {
						if existingInfo.Size() > writeRefusalMaxFileBytes {
							// µPi: cap unread-refusal reads so multi-GB files are not loaded into memory;
							// probe the first 8 KiB so large binary files still report as binary.
							// If opening/reading fails (e.g. EACCES or directory), fall through to AssertCanModifyExistingFile.
							if f, openErr := os.Open(trackPath); openErr == nil {
								probe, readErr := io.ReadAll(io.LimitReader(f, writeRefusalBinaryProbeBytes))
								_ = f.Close()
								if ctx.Err() != nil {
									failure = "Operation aborted"
									return nil
								}
								if readErr == nil {
									reminder := t.Tracker.DiscoverNestedInstructions(trackPath, cwd)
									if isBinaryPrefix(probe) {
										failure = unreadWriteBinaryRefusal(p.Path, existingInfo.Size()) + reminder
									} else {
										failure = unreadWriteTooLargeRefusal(p.Path, existingInfo.Size()) + reminder
									}
									return nil
								}
							} else if ctx.Err() != nil {
								failure = "Operation aborted"
								return nil
							}
						} else {
							existingBytes, readErr := os.ReadFile(trackPath)
							if ctx.Err() != nil {
								failure = "Operation aborted"
								return nil
							}
							if readErr == nil {
								if isBinaryPrefix(existingBytes) {
									reminder := t.Tracker.DiscoverNestedInstructions(trackPath, cwd)
									failure = unreadWriteBinaryRefusal(p.Path, existingInfo.Size()) + reminder
									return nil
								}
								existing := string(existingBytes)
								if !utf8.Valid(existingBytes) {
									existing = string([]rune(existing))
								}
								msg, truncated := unreadWriteRefusal(p.Path, existing)
								// µPi: preserve nested instruction reminder returned on unread existing file refusal;
								// do not mark truncated previews as read so an immediate retry cannot overwrite unseen bytes.
								var reminder string
								if truncated {
									reminder = t.Tracker.DiscoverNestedInstructions(trackPath, cwd)
								} else {
									reminder = t.Tracker.OnFileRead(trackPath, existing, mtimeMs, cwd, existingBytes, true)
								}
								failure = msg + reminder
								return nil
							}
						}
					}
					var currentContent *string
					if tracked, ok := t.Tracker.StateTracker().GetTrackedState(trackPath); ok && (tracked.ContentComplete || t.Tracker.StateTracker().NeedsContentCompare(trackPath, mtimeMs)) && existingInfo.Size() < 10<<20 {
						if existingBytes, readErr := os.ReadFile(trackPath); readErr == nil {
							s := string(existingBytes)
							currentContent = &s
						}
					}
					if ctx.Err() != nil {
						failure = "Operation aborted"
						return nil
					}
					if err := t.Tracker.AssertCanModifyExistingFile(trackPath, &mtimeMs, currentContent); err != nil {
						failure = err.Error()
						return nil
					}
				}
			} else if ops.readExistingCtx != nil || ops.ReadExisting != nil {
				existing, exists, readErr := ops.readExisting(ctx, opPath)
				if ctx.Err() != nil {
					failure = "Operation aborted"
					return nil
				}
				if isRemote && readErr != nil {
					failure = readErr.Error()
					return nil
				}
				if readErr == nil && exists {
					if !t.Tracker.StateTracker().HasBeenRead(trackPath) {
						if isBinaryPrefix([]byte(existing)) {
							reminder := ""
							if !isRemote {
								reminder = t.Tracker.DiscoverNestedInstructions(trackPath, cwd)
							}
							failure = unreadWriteBinaryRefusal(p.Path, int64(len(existing))) + reminder
							return nil
						}
						trackCWD := cwd
						if isRemote {
							trackCWD = trackPath
						}
						msg, truncated := unreadWriteRefusal(p.Path, existing)
						// µPi: preserve nested instruction reminder for local custom-ops writes; suppress for remote;
						// do not mark truncated previews as read so an immediate retry cannot overwrite unseen bytes.
						var reminder string
						if truncated {
							if !isRemote {
								reminder = t.Tracker.DiscoverNestedInstructions(trackPath, cwd)
							}
						} else {
							reminder = t.Tracker.OnFileRead(trackPath, existing, float64(time.Now().UnixMilli()), trackCWD, []byte(existing), true)
							if isRemote {
								reminder = ""
							}
						}
						failure = msg + reminder
						return nil
					}
					if err := t.Tracker.AssertCanModifyExistingFile(trackPath, nil, &existing); err != nil {
						failure = err.Error()
						return nil
					}
				}
			}
		}
		mkdirDir := filepath.Dir(opPath)
		if isRemote {
			mkdirDir = path.Dir(opPath)
		}
		if err := ops.mkdir(ctx, mkdirDir); err != nil {
			if ctx.Err() != nil {
				failure = "Operation aborted"
				return nil
			}
			failure = NodeFSError(err, "mkdir", mkdirDir)
			return nil
		}
		if ctx.Err() != nil {
			failure = "Operation aborted"
			return nil
		}
		// µPi: gate local background checks dynamically on local execution and abort before writing if cancelled during baseline wait.
		if t.Checks != nil && activeOps == nil {
			t.Checks.AwaitBaseline(ctx, trackPath)
			if ctx.Err() != nil {
				failure = "Operation aborted"
				return nil
			}
		}
		if err := ops.writeFile(ctx, opPath, p.Content); err != nil {
			if ctx.Err() != nil {
				failure = "Operation aborted"
				return nil
			}
			failure = NodeFSError(err, "open", opPath)
			return nil
		}
		if ctx.Err() != nil {
			failure = "Operation aborted"
			return nil
		}
		if t.Tracker != nil {
			afterMtimeMs := float64(time.Now().UnixMilli())
			if activeOps == nil {
				if m, ok := statMtimeMs(trackPath); ok {
					afterMtimeMs = m
				}
			}
			t.Tracker.OnFileModified(filetracking.FileModifiedParams{
				AbsolutePath: trackPath,
				NewContent:   p.Content,
				NewMtimeMs:   afterMtimeMs,
			})
			// µPi: discover nested AGENTS.md/CLAUDE.md for newly created or overwritten local subdirectory files.
			if !isRemote {
				nestedReminder = t.Tracker.DiscoverNestedInstructions(trackPath, cwd)
			}
		}
		if t.Checks != nil && activeOps == nil {
			t.Checks.OnEdited(trackPath)
		}
		return nil
	}); err != nil {
		// runQueued/Queue.With failed before the callback ever ran (for
		// example canonicalKey rejecting a symlink cycle): nothing was
		// written, so this must not be reported as a success. Mirrors
		// upstream write.ts awaiting withFileMutationQueue and propagating
		// its rejection instead of assuming the write happened.
		return agent.AgentToolResult{Content: []ai.ToolResultMessageContent{ai.TextContent{Text: err.Error()}}, Details: map[string]any{}, IsError: true, Thrown: true}, nil
	}
	if failure != "" {
		return agent.AgentToolResult{Content: []ai.ToolResultMessageContent{ai.TextContent{Text: failure}}, Details: map[string]any{}, IsError: true, Thrown: true}, nil
	}
	return agent.AgentToolResult{Content: []ai.ToolResultMessageContent{ai.TextContent{Text: "Successfully wrote to " + p.Path + nestedReminder}}}, nil
}
