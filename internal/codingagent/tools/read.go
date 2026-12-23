package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"math/bits"
	"os"
	"path"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/MichaelKinsy/PiG/agent"
	"github.com/MichaelKinsy/PiG/ai"
	"github.com/MichaelKinsy/PiG/internal/codingagent/checks"
	"github.com/MichaelKinsy/PiG/internal/codingagent/filetracking"
	"github.com/MichaelKinsy/PiG/internal/imageprocessing"
	"github.com/MichaelKinsy/PiG/internal/nodeerrno"
	"github.com/MichaelKinsy/PiG/internal/nodefs"
	"github.com/MichaelKinsy/PiG/internal/utf8stream"
)

// ─── Read Tool ────────────────────────────────────────────────────────────────

type readParams struct {
	Path     string   `json:"path"`
	Offset   *float64 `json:"offset,omitempty"`
	Limit    *float64 `json:"limit,omitempty"`
	Question string   `json:"question,omitempty"`
}

// ReadTool reads file contents.
type ReadTool struct {
	CWD              string
	AutoResizeImages *bool
	ResizeOptions    *ai.ModelImageResizeOptions
	// Operations delegates the file reads; nil selects the local filesystem (upstream options.operations).
	Operations *ReadOperations
	Tracker    *filetracking.Tracker
	Checks     *checks.BackgroundChecks
	// InspectImage handles isolated single-turn vision checks when question is supplied.
	InspectImage func(ctx context.Context, path string, img ai.ImageContent, question string) (string, error)
}

// ReadOperations is upstream's ReadOperations: pluggable file reads, for example over SSH.
// Ports packages/coding-agent/src/core/tools/read.ts.
type ReadOperations struct {
	// ReadFile reads the file contents.
	ReadFile func(absolutePath string) ([]byte, error)
	// Access fails when the file is not readable.
	Access func(absolutePath string) error
	// DetectImageMimeType returns the image MIME type, or "" for a non-image. A nil function treats every file as text.
	DetectImageMimeType func(absolutePath string) (string, error)
	// CreateReadStream streams the file contents (upstream createReadStream). When set, text files are read through it and only the
	// lines that will be shown stay in memory; otherwise ReadFile loads the whole file. The read stops consuming the stream and
	// closes it when ctx is done; an implementation should stop reading then too.
	CreateReadStream func(ctx context.Context, absolutePath string) (*ReadStream, error)

	remoteActive  func() bool
	remoteBase    *ReadOperations
	resolveRemote func(string) string
	readFileCtx   func(ctx context.Context, absolutePath string) ([]byte, error)
	accessCtx     func(ctx context.Context, absolutePath string) error
}

func (o *ReadOperations) access(ctx context.Context, path string) error {
	if o.accessCtx != nil {
		return o.accessCtx(ctx, path)
	}
	return o.Access(path)
}

func (o *ReadOperations) readFile(ctx context.Context, path string) ([]byte, error) {
	if o.readFileCtx != nil {
		return o.readFileCtx(ctx, path)
	}
	return o.ReadFile(path)
}

func (t *ReadTool) activeOperations() (*ReadOperations, bool) {
	ops := t.Operations
	for ops != nil && ops.remoteActive != nil {
		if ops.remoteActive() {
			return ops, true
		}
		ops = ops.remoteBase
	}
	return ops, false
}

func (t *ReadTool) Name() string  { return "read" }
func (t *ReadTool) Label() string { return "" }

func (t *ReadTool) Schema() ai.ToolSchema { return t.schema(false) }

// BorrowedSchema is Schema with the parameters shared, not copied: the caller reads them and never modifies them.
func (t *ReadTool) BorrowedSchema() ai.ToolSchema { return t.schema(true) }

func (t *ReadTool) schema(borrow bool) ai.ToolSchema {
	return toolSchemaWithParameters(ai.ToolSchema{
		Name:                "read",
		Description:         "Read the contents of a file. Supports text files and images (jpg, png, gif, webp, bmp). Images are sent as attachments. For text files, output is truncated to 2000 lines or 50KB (whichever is hit first). Use offset/limit for large files. When you need the full file, continue with offset until complete.",
		ConstrainedSampling: strictToolSampling(),
		PromptGuidelines: []string{
			"Use read to examine files instead of cat or sed.",
		},
	}, `{"type":"object","required":["path"],"properties":{
		"path":{"type":"string","description":"Path to the file to read (relative or absolute)"},
		"offset":{"type":"number","description":"Line number to start reading from (1-indexed)"},
		"limit":{"type":"number","description":"Maximum number of lines to read"},
		"question":{"type":"string","description":"Optional question for an isolated single-turn vision check of an image file (returns only text — 0 image tokens in main context). Prefer this for repeated screenshot/render checks, and batch multiple read calls in one response when inspecting several images/files. Omit to attach the image directly."}
	}}`, borrow)
}

func (t *ReadTool) ExecutionMode() agent.ToolExecutionMode { return agent.ToolModeParallel }

// FileLockAccess implements agent.FileLockParticipant for per-file batch read/write ordering.
//
// µPi: declares a read lock on the target path so reads serialize against same-file edits/writes
// in strict source order while concurrent reads and disjoint accesses run in parallel.
func (t *ReadTool) FileLockAccess(ctx context.Context, rawParams json.RawMessage) (agent.FileLockAccess, bool) {
	var p struct {
		Path string `json:"path"`
	}
	if err := json.Unmarshal(NormalizeToolArguments(rawParams, ReadPathAliases), &p); err != nil || strings.TrimSpace(p.Path) == "" {
		return agent.FileLockAccess{}, false
	}
	activeOps, isRemote := t.activeOperations()
	if isRemote {
		_, trackPath := resolveRemoteToolPaths(p.Path, activeOps.resolveRemote)
		return agent.FileLockAccess{Path: "\x00remote:" + path.Clean(trackPath), Write: false, IsDir: false}, true
	}
	cwd, err := toolCWD(ctx, t.CWD)
	if err != nil {
		return agent.FileLockAccess{}, false
	}
	resolved, err := resolveReadPath(p.Path, cwd)
	if err != nil {
		return agent.FileLockAccess{}, false
	}
	return agent.FileLockAccess{Path: resolved, Write: false, IsDir: false}, true
}

// PrepareArguments implements agent.ArgumentPreparer, normalizing file_path and absolute_path to path.
func (t *ReadTool) PrepareArguments(raw json.RawMessage) (json.RawMessage, error) {
	return NormalizeToolArguments(raw, ReadPathAliases), nil
}

// readOutputSchema mirrors upstream readOutputSchema (read.ts): the result for programmatic callers such as codemode
// scripts, the text for text files and an image block for images that codemode's `image()` accepts. `note` is the text
// that goes with the image, such as resize hints. The key order is TypeBox's serialization.
const readOutputSchema = `{"anyOf":[{"type":"string"},{"type":"object","required":["type","data","mimeType","note"],"properties":{"type":{"type":"string","const":"image"},"data":{"type":"string"},"mimeType":{"type":"string"},"note":{"type":"string"}}}]}`

// OutputSchema is the schema of the result's structured content.
func (t *ReadTool) OutputSchema() json.RawMessage { return json.RawMessage(readOutputSchema) }

// readOutputParts is the first text block of a read result's content and its first image block, which toReadOutput turns into the
// structured content.
func readOutputParts(content []ai.ToolResultMessageContent) (text string, image ai.ImageContent, haveImage bool) {
	haveText := false
	for _, block := range content {
		switch block := block.(type) {
		case ai.TextContent:
			if !haveText {
				text, haveText = block.Text, true
			}
		case ai.ImageContent:
			if !haveImage {
				image, haveImage = block, true
			}
		}
	}
	return text, image, haveImage
}

// readStructuredContent mirrors upstream toReadOutput: the image block and its note, or the text for text files and for
// images that could not be processed. It writes what a json.Encoder with SetEscapeHTML(false) writes, without the newline, into
// one buffer of the exact size.
func readStructuredContent(content []ai.ToolResultMessageContent) json.RawMessage {
	text, image, haveImage := readOutputParts(content)
	if !haveImage {
		// A large text's encoding is the one the session entry and the request that carry the text use, made once (ai.QuotedPlainText); the
		// structured content is that slice itself, which nothing writes to.
		if quoted, ok := ai.QuotedPlainText(text); ok {
			return quoted
		}
		return appendEncodedString(make([]byte, 0, encodedStringLen(text)), text)
	}
	const imageMembers = `{"type":"image","data":,"mimeType":,"note":}`
	out := make([]byte, 0, len(imageMembers)+encodedStringLen(image.Data)+encodedStringLen(image.MimeType)+encodedStringLen(text))
	out = appendEncodedString(append(out, `{"type":"image","data":`...), image.Data)
	out = appendEncodedString(append(out, `,"mimeType":`...), image.MimeType)
	out = appendEncodedString(append(out, `,"note":`...), text)
	return append(out, '}')
}

// structuredMatchChunk is the bytes of text StructuredContentMatches encodes into its scratch buffer at a time.
const structuredMatchChunk = 2048

// StructuredContentMatches reports whether structured is the structured content the built-in tool named toolName derives from content
// alone (what RebuildStructuredContent returns), false for a tool that derives none. A text result is compared a chunk at a time
// through a buffer on the stack, so a card that retains a finished read result does not encode the file again into a copy of its size.
func StructuredContentMatches(toolName string, content []ai.ToolResultMessageContent, structured json.RawMessage) bool {
	if toolName != "read" {
		return false
	}
	text, _, haveImage := readOutputParts(content)
	if haveImage {
		return bytes.Equal(readStructuredContent(content), structured)
	}
	if len(structured) < len(`""`) || structured[0] != '"' || structured[len(structured)-1] != '"' {
		return false
	}
	if quoted, ok := ai.QuotedPlainText(text); ok {
		// The tool's structured content is the shared encoding itself, which a card that retains the result compares by its address.
		return len(quoted) == len(structured) && (&quoted[0] == &structured[0] || bytes.Equal(quoted, structured))
	}
	rest := structured[1 : len(structured)-1]
	// A chunk of text holds at most six bytes of encoding for each byte, and its quotes.
	var scratch [6*structuredMatchChunk + 2]byte
	for len(text) > 0 {
		end := min(len(text), structuredMatchChunk)
		// The cut falls where a sequence starts: the bytes before it decode as they do in the whole text, and those after it start a sequence.
		for end < len(text) && !utf8.RuneStart(text[end]) {
			end++
		}
		encoded := appendEncodedString(scratch[:0], text[:end])
		body := encoded[1 : len(encoded)-1]
		if !bytes.HasPrefix(rest, body) {
			return false
		}
		rest, text = rest[len(body):], text[end:]
	}
	return len(rest) == 0
}

// encodedASCIILen is the length encoding/json writes for each ASCII byte with HTML escaping off: 1 for the byte itself, 2 for a short
// escape and 6 for \u00XX.
var encodedASCIILen = func() (lengths [utf8.RuneSelf]uint8) {
	for c := range lengths {
		switch {
		case c == '"' || c == '\\' || c == '\b' || c == '\f' || c == '\n' || c == '\r' || c == '\t':
			lengths[c] = 2
		case c < 0x20:
			lengths[c] = 6
		default:
			lengths[c] = 1
		}
	}
	return lengths
}()

// nextEscape is the index of the first byte of s at or after i that the encoder does not copy as it is: an ASCII control, a quote, a
// backslash, or a byte of a multi-byte sequence; len(s) when there is none. It tests eight bytes at a time: a word's lowest flagged byte
// is always a true hit (a borrow only spoils the bytes above it), so the lowest flag names the first byte.
func nextEscape(s string, i int) int {
	const (
		ones = 0x0101010101010101
		high = 0x8080808080808080
	)
	for ; i+8 <= len(s); i += 8 {
		w := uint64(s[i]) | uint64(s[i+1])<<8 | uint64(s[i+2])<<16 | uint64(s[i+3])<<24 |
			uint64(s[i+4])<<32 | uint64(s[i+5])<<40 | uint64(s[i+6])<<48 | uint64(s[i+7])<<56
		quote, slash := w^(ones*'"'), w^(ones*'\\')
		flags := ((w-ones*0x20)&^w | (quote-ones)&^quote | (slash-ones)&^slash | w) & high
		if flags != 0 {
			return i + bits.TrailingZeros64(flags)>>3
		}
	}
	for ; i < len(s); i++ {
		if c := s[i]; c < 0x20 || c == '"' || c == '\\' || c >= utf8.RuneSelf {
			return i
		}
	}
	return len(s)
}

// encodedStringLen is len(appendEncodedString(nil, s)).
func encodedStringLen(s string) int {
	n := len(`""`)
	for i := 0; i < len(s); {
		next := nextEscape(s, i)
		n += next - i
		if i = next; i == len(s) {
			break
		}
		if c := s[i]; c < utf8.RuneSelf {
			n += int(encodedASCIILen[c])
			i++
			continue
		}
		r, size := utf8.DecodeRuneInString(s[i:])
		switch {
		case r == utf8.RuneError && size == 1:
			n += len(encodedInvalidUTF8)
		case r == '\u2028' || r == '\u2029':
			n += len(`\u2028`)
		default:
			n += size
		}
		i += size
	}
	return n
}

// appendEncodedString appends s as encoding/json writes a string with HTML escaping off: the short escapes, other controls as
// \u00XX, U+2028 and U+2029 escaped, and each byte of ill-formed UTF-8 as U+FFFD.
func appendEncodedString(dst []byte, s string) []byte {
	const hex = "0123456789abcdef"
	dst = append(dst, '"')
	start := 0
	for i := 0; i < len(s); {
		if i = nextEscape(s, i); i == len(s) {
			break
		}
		if c := s[i]; c < utf8.RuneSelf {
			dst = append(dst, s[start:i]...)
			switch c {
			case '"', '\\':
				dst = append(dst, '\\', c)
			case '\b':
				dst = append(dst, '\\', 'b')
			case '\f':
				dst = append(dst, '\\', 'f')
			case '\n':
				dst = append(dst, '\\', 'n')
			case '\r':
				dst = append(dst, '\\', 'r')
			case '\t':
				dst = append(dst, '\\', 't')
			default:
				dst = append(dst, '\\', 'u', '0', '0', hex[c>>4], hex[c&0xF])
			}
			i++
			start = i
			continue
		}
		r, size := utf8.DecodeRuneInString(s[i:])
		switch {
		case r == utf8.RuneError && size == 1:
			dst = append(append(dst, s[start:i]...), encodedInvalidUTF8...)
			start = i + size
		case r == '\u2028' || r == '\u2029':
			dst = append(append(dst, s[start:i]...), '\\', 'u', '2', '0', '2', hex[r&0xF])
			start = i + size
		}
		i += size
	}
	dst = append(dst, s[start:]...)
	return append(dst, '"')
}

// RebuildStructuredContent returns the structured content the built-in tool named toolName derives from a result's content alone, and
// false for a tool whose structured content holds more than its content (bash's exit code and wall time) or that has none: read's is
// toReadOutput(content) (read.ts).
func RebuildStructuredContent(toolName string, content []ai.ToolResultMessageContent) (json.RawMessage, bool) {
	if toolName != "read" {
		return nil, false
	}
	return readStructuredContent(content), true
}

// Execute mirrors upstream read.ts execute: resolve the path, check it is
// readable, return a supported image as an attachment, and otherwise decode
// the text (invalid UTF-8 becomes U+FFFD, as Buffer.toString does) and apply
// offset, limit and head truncation.
func (t *ReadTool) Execute(ctx context.Context, _ string, rawParams json.RawMessage, _ agent.ToolUpdateCallback) (agent.AgentToolResult, error) {
	var p readParams
	if err := json.Unmarshal(NormalizeToolArguments(rawParams, ReadPathAliases), &p); err != nil {
		return agent.AgentToolResult{}, fmt.Errorf("read: invalid params: %w", err)
	}
	if ctx.Err() != nil {
		return agent.AgentToolResult{Content: []ai.ToolResultMessageContent{ai.TextContent{Text: "Operation aborted"}}, Details: map[string]any{}, IsError: true, Thrown: true}, nil
	}

	cwd, err := toolCWD(ctx, t.CWD)
	if err != nil {
		return agent.AgentToolResult{}, err
	}
	activeOps, isRemote := t.activeOperations()
	var opPath, trackPath string
	if isRemote {
		// µPi: preserve remote ~ and relative paths without expanding local $HOME or probing local disk.
		opPath, trackPath = resolveRemoteToolPaths(p.Path, activeOps.resolveRemote)
	} else {
		resolved, err := resolveReadPath(p.Path, cwd)
		if err != nil {
			return agent.AgentToolResult{}, err
		}
		opPath, trackPath = resolved, resolved
	}
	// µPi: inode/mtime/size/range-aware read deduplication for unchanged local files resident in active history.
	if t.Tracker != nil && !isRemote && activeOps == nil && readDedupEnabled() {
		if isFullReq, reqOffset, reqLimit, rangeOK := readDedupRange(p); rangeOK {
			if info, statErr := os.Stat(trackPath); statErr == nil && info.Mode().IsRegular() {
				if dev, ino, idOK := filetracking.FileIdentity(info); idOK {
					mtimeMs := float64(info.ModTime().UnixNano()) / 1e6
					if hit, matched := t.Tracker.CheckReadDedup(trackPath, dev, ino, mtimeMs, info.Size(), isFullReq, reqOffset, reqLimit); matched {
						stub := fmt.Sprintf("File %s is unchanged since it was last read in this conversation (lines %d-%d, %d bytes). Refer to the earlier read result.", p.Path, hit.StartLine, hit.EndLine, hit.SizeBytes)
						result := agent.AgentToolResult{Content: []ai.ToolResultMessageContent{ai.TextContent{Text: stub}}}
						applyDedupCommit := func(res *agent.AgentToolResult, rebuildStructured bool) {
							if reminder := t.Tracker.DiscoverNestedInstructions(trackPath, cwd); reminder != "" {
								if len(res.Content) > 0 {
									if tc, ok := res.Content[0].(ai.TextContent); ok {
										tc.Text += reminder
										if rebuildStructured {
											content := slices.Clone(res.Content)
											content[0] = tc
											res.Content = content
											res.StructuredContent = readStructuredContent(res.Content)
										} else {
											res.Content[0] = tc
										}
									}
								}
							}
						}
						if agent.StartedEarly(ctx) {
							result.StructuredContent = readStructuredContent(result.Content)
							agent.DeferEarlyCommit(ctx, func(res *agent.AgentToolResult) {
								if res == nil || res.IsError {
									return
								}
								applyDedupCommit(res, true)
							})
							return result, nil
						}
						applyDedupCommit(&result, false)
						result.StructuredContent = readStructuredContent(result.Content)
						return result, nil
					}
				}
			}
		}
	}
	var src readSource
	var failure string
	if activeOps != nil {
		src, failure = readThroughOperations(ctx, activeOps, opPath, p, isRemote)
	} else {
		src, failure = readLocalFile(opPath, isStreamableRange(p))
	}
	if failure != "" {
		return agent.AgentToolResult{Content: []ai.ToolResultMessageContent{ai.TextContent{Text: failure}}, Details: map[string]any{}, IsError: true, Thrown: true}, nil
	}
	if src.stream != nil {
		defer func() { _ = src.stream.Close() }()
	}
	if src.stream == nil && ctx.Err() != nil {
		return agent.AgentToolResult{Content: []ai.ToolResultMessageContent{ai.TextContent{Text: "Operation aborted"}}, Details: map[string]any{}, IsError: true, Thrown: true}, nil
	}
	data, mime := src.data, src.mime
	if mime != "" {
		mtimeMs := float64(time.Now().UnixMilli())
		if t.Tracker != nil && activeOps == nil {
			if info, statErr := os.Stat(trackPath); statErr == nil {
				mtimeMs = float64(info.ModTime().UnixNano()) / 1e6
			}
		}
		result, imageOK := t.readImage(ctx, p.Path, data, mime, strings.TrimSpace(p.Question))
		if imageOK && !result.IsError && t.Tracker != nil {
			recordImageRead := func() {
				t.Tracker.StateTracker().RecordFileRead(trackPath, "", mtimeMs, false)
			}
			if agent.StartedEarly(ctx) {
				result.StructuredContent = readStructuredContent(result.Content)
				agent.DeferEarlyCommit(ctx, func(res *agent.AgentToolResult) {
					if res == nil || res.IsError {
						return
					}
					recordImageRead()
				})
				return result, nil
			}
			recordImageRead()
		}
		result.StructuredContent = readStructuredContent(result.Content)
		return result, nil
	}
	isFullRead := p.Offset == nil && p.Limit == nil
	var capture *limitedCaptureReader
	var result agent.AgentToolResult
	if src.stream != nil {
		var stream io.Reader = src.stream
		if t.Tracker != nil && isFullRead {
			capture = &limitedCaptureReader{r: src.stream, limit: 1 << 20}
			stream = capture
		}
		result, err = readStreamedTextResult(ctx, p, stream)
	} else {
		result, err = readTextResult(p, data)
	}
	if err != nil {
		return agent.AgentToolResult{Content: []ai.ToolResultMessageContent{ai.TextContent{Text: err.Error()}}, Details: map[string]any{}, IsError: true, Thrown: true}, nil
	}

	hasTracker := t.Tracker != nil
	// µPi: gate local background compiler checks dynamically on local execution (!remote / no custom ops).
	commitChecks := t.Checks != nil && activeOps == nil
	var (
		mtimeMs         float64
		rawData         []byte
		contentComplete bool
		readContent     string
		trackCWD        string
		dedupMeta       *filetracking.ReadDedupMeta
	)
	if hasTracker {
		mtimeMs = float64(time.Now().UnixMilli())
		if activeOps == nil {
			if info, statErr := os.Stat(trackPath); statErr == nil {
				mtimeMs = float64(info.ModTime().UnixNano()) / 1e6
				// µPi: capture inode/dev/size/range metadata for read deduplication on local regular files.
				if !isRemote && info.Mode().IsRegular() {
					if dev, ino, idOK := filetracking.FileIdentity(info); idOK {
						if isFullReq, reqOffset, reqLimit, rangeOK := readDedupRange(p); rangeOK {
							startLine, endLine, wasTruncated, skipDedup := readResultLineRange(p, result)
							if !skipDedup {
								dedupMeta = &filetracking.ReadDedupMeta{
									Dev:       dev,
									Ino:       ino,
									MtimeMs:   mtimeMs,
									SizeBytes: info.Size(),
									WasFull:   isFullReq && !wasTruncated,
									Offset:    reqOffset,
									Limit:     reqLimit,
									StartLine: startLine,
									EndLine:   endLine,
								}
							}
						}
					}
				}
			}
		}
		rawData = data
		if capture != nil && !capture.exceeded {
			rawData = capture.buf.Bytes()
		}
		contentComplete = isFullRead && (capture == nil || !capture.exceeded) && len(rawData) < (1<<20)
		readContent = result.Text()
		if contentComplete {
			readContent = decodeText(rawData)
		}
		trackCWD = cwd
		if isRemote {
			// µPi: prevent NestedInstructions.Discover from probing local disk or attaching local AGENTS.md
			// on remote reads even when localCWD == remote target dir.
			trackCWD = trackPath
		}
	}
	applyCommit := func(res *agent.AgentToolResult, rebuildStructured bool) {
		if hasTracker {
			if reminder := t.Tracker.OnFileRead(trackPath, readContent, mtimeMs, trackCWD, rawData, contentComplete); reminder != "" && !isRemote {
				if len(res.Content) > 0 {
					if tc, ok := res.Content[0].(ai.TextContent); ok {
						tc.Text += reminder
						if rebuildStructured {
							content := slices.Clone(res.Content)
							content[0] = tc
							res.Content = content
							res.StructuredContent = readStructuredContent(res.Content)
						} else {
							res.Content[0] = tc
						}
					}
				}
			}
			if dedupMeta != nil {
				t.Tracker.RecordReadDedup(trackPath, *dedupMeta)
			}
		}
		if commitChecks {
			t.Checks.OnRead(trackPath)
		}
	}
	if hasTracker || commitChecks {
		if agent.StartedEarly(ctx) {
			result.StructuredContent = readStructuredContent(result.Content)
			// µPi: defer file-read tracking, nested-instruction reminders, and baseline checks
			// until the speculative early read is committed into the turn.
			agent.DeferEarlyCommit(ctx, func(res *agent.AgentToolResult) {
				if res == nil || res.IsError {
					return
				}
				applyCommit(res, true)
			})
			return result, nil
		}
		applyCommit(&result, false)
	}
	result.StructuredContent = readStructuredContent(result.Content)
	return result, nil
}

// readDedupEnabled reports whether µPi read deduplication is active (default true; disabled by MICROPI_READ_DEDUP=0 or PI_READ_DEDUP=0).
//
// µPi: env kill-switch for file_unchanged read deduplication.
func readDedupEnabled() bool {
	return strings.TrimSpace(os.Getenv("MICROPI_READ_DEDUP")) != "0" &&
		strings.TrimSpace(os.Getenv("PI_READ_DEDUP")) != "0"
}

// readDedupRange extracts integer range parameters for read deduplication, returning ok=false for fractional, negative, or non-positive limit ranges.
//
// µPi: ensures fractional/negative/zero-limit ranges bypass dedup so limit=0 never aliases limit=nil (read to EOF).
func readDedupRange(p readParams) (isFull bool, offset, limit int, ok bool) {
	if !isStreamableRange(p) {
		return false, 0, 0, false
	}
	if (p.Offset != nil && *p.Offset < 0) || (p.Limit != nil && *p.Limit <= 0) {
		return false, 0, 0, false
	}
	if p.Offset == nil && p.Limit == nil {
		return true, 0, 0, true
	}
	if p.Offset != nil {
		offset = int(*p.Offset)
	}
	if p.Limit != nil {
		limit = int(*p.Limit)
	}
	return false, offset, limit, true
}

// readResultLineRange determines the 1-indexed line span emitted in result for read-dedup stubs.
//
// µPi: computes (startLine, endLine) without altering readTextResult or read_stream.go.
func readResultLineRange(p readParams, result agent.AgentToolResult) (startLine, endLine int, wasTruncated, skipDedup bool) {
	startLine = 1
	if p.Offset != nil && *p.Offset > 1 {
		startLine = int(*p.Offset)
	}
	if rd, ok := result.Details.(*ReadDetails); ok && rd != nil && rd.Truncation != nil {
		if rd.Truncation.FirstLineExceedsLimit {
			return 0, 0, true, true
		}
		if rd.Truncation.Truncated {
			return startLine, startLine + rd.Truncation.OutputLines - 1, true, false
		}
	}
	body := result.Text()
	if p.Limit != nil && strings.HasSuffix(body, " to continue.]") {
		if idx := strings.LastIndex(body, "\n\n["); idx >= 0 {
			body = body[:idx]
		}
	}
	endLine = startLine + strings.Count(body, "\n")
	return startLine, endLine, false, false
}

// readSource is the file a read selected lines from: its bytes, or, when the range can be streamed, the stream that yields them.
type readSource struct {
	data   []byte
	stream *ReadStream
	mime   string
}

// readThroughOperations is upstream's access, image detection and read through pluggable operations, returning the failure text of
// the first step that fails. A text file is read through CreateReadStream when the operations have it and the range can be streamed,
// otherwise through ReadFile (read.ts: ops.createReadStream && isStreamableRange).
func readThroughOperations(ctx context.Context, ops *ReadOperations, path string, p readParams, isRemote bool) (readSource, string) {
	if err := ops.access(ctx, path); err != nil {
		if ctx.Err() != nil {
			return readSource{}, "Operation aborted"
		}
		return readSource{}, NodeFSError(err, "access", path)
	}
	if ctx.Err() != nil {
		return readSource{}, "Operation aborted"
	}
	mime := ""
	if !isRemote && ops.DetectImageMimeType != nil {
		var err error
		// upstream: read.ts:129 a detection failure is a failed read, as the surrounding try/catch reports it.
		if mime, err = ops.DetectImageMimeType(path); err != nil {
			return readSource{}, nodeerrno.FromPathError(err).Error()
		}
	}
	if mime == "" && ops.CreateReadStream != nil && isStreamableRange(p) {
		stream, err := ops.CreateReadStream(ctx, path)
		if err != nil {
			if ctx.Err() != nil {
				return readSource{}, "Operation aborted"
			}
			return readSource{}, NodeFSError(err, "read", "")
		}
		return readSource{stream: stream}, ""
	}
	data, err := ops.readFile(ctx, path)
	if err != nil {
		if ctx.Err() != nil {
			return readSource{}, "Operation aborted"
		}
		return readSource{}, NodeFSError(err, "read", "")
	}
	return readSource{data: data, mime: mime}, ""
}

// readLocalFile is upstream's access(path, R_OK), image detection from the first ImageTypeSniffBytes bytes and readFile on one open
// file: opening is the access check, the first read is the detection's read and the rest completes readFile, each failure reported
// as that step reports it. With stream set, a text file longer than the sniffed bytes is returned as a stream instead of being loaded
// (read.ts readLocalFileChunks): a regular file up to its size when opened, so text appended during the read is not counted, and a
// file reporting size 0 or another file type until EOF.
func readLocalFile(path string, stream bool) (readSource, string) {
	f, err := nodefs.OpenFile(path, os.O_RDONLY, 0)
	if err != nil {
		return readSource{}, NodeFSError(err, "access", path)
	}
	closeFile := true
	defer func() {
		if closeFile {
			_ = f.Close()
		}
	}()
	size := 0
	//perf:ok fstat of the open fd once per read call, the one os.ReadFile makes to size its buffer; it replaces three opens and a stat
	if info, err := f.Stat(); err == nil && info.Mode().IsRegular() {
		size = int(info.Size())
	}
	// One byte past the size, so a file read whole sees EOF without growing the buffer (as os.ReadFile). A streamed read keeps only
	// the sniffed bytes in memory.
	capacity := max(size, imageprocessing.ImageTypeSniffBytes) + 1
	if stream {
		capacity = imageprocessing.ImageTypeSniffBytes
	}
	data := make([]byte, 0, capacity)
	n, err := io.ReadFull(f, data[:imageprocessing.ImageTypeSniffBytes])
	if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) {
		// A failed read inside the detection is Node's fs error ("EISDIR: illegal operation on a directory, read").
		return readSource{}, nodeerrno.FromPathError(err).Error()
	}
	data = data[:n]
	mime := imageprocessing.DetectSupportedImageMimeType(data)
	if n == imageprocessing.ImageTypeSniffBytes {
		if stream && mime == "" {
			closeFile = false
			stream := &sniffedFile{head: data, file: f}
			if size > n {
				stream.limited, stream.limit = true, size-n
			}
			return readSource{stream: NewReadStream(stream)}, ""
		}
		for {
			if len(data) == cap(data) {
				data = append(data, 0)[:len(data)]
			}
			n, err := f.Read(data[len(data):cap(data)])
			data = data[:len(data)+n]
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				return readSource{}, NodeFSError(err, "read", "")
			}
		}
	}
	return readSource{data: data, mime: mime}, ""
}

// sniffedFile is a stream of a file whose first bytes were already read: Read yields head, then the file, up to limit more bytes when
// limited, and Close closes the file.
type sniffedFile struct {
	head    []byte
	file    *os.File
	limited bool
	limit   int
}

func (s *sniffedFile) Read(p []byte) (int, error) {
	// The first read fills p from the file after head, so the first chunk is as large as the others.
	n := copy(p, s.head)
	s.head = s.head[n:]
	if n == len(p) {
		return n, nil
	}
	rest := p[n:]
	if s.limited {
		if s.limit <= 0 {
			if n > 0 {
				return n, nil
			}
			return 0, io.EOF
		}
		rest = rest[:min(len(rest), s.limit)]
	}
	m, err := s.file.Read(rest)
	s.limit -= m
	return n + m, err
}

func (s *sniffedFile) Close() error { return s.file.Close() }

// limitedCaptureReader tees bytes read from r up to limit-1 bytes. Once limit or more bytes are seen,
// it discards the buffer and stops capturing so large streamed reads do not retain memory.
type limitedCaptureReader struct {
	r        io.Reader
	buf      bytes.Buffer
	limit    int
	exceeded bool
}

func (c *limitedCaptureReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	if n > 0 && !c.exceeded {
		if c.buf.Len()+n < c.limit {
			c.buf.Write(p[:n])
		} else {
			c.exceeded = true
			c.buf = bytes.Buffer{}
		}
	}
	return n, err
}

// lineStart is the byte offset at which line `line` (0-based, split on "\n") of data starts, scanning forward from the start of line
// `from` at offset `at`.
func lineStart(data []byte, from, at, line int) int {
	for ; from < line; from++ {
		at += bytes.IndexByte(data[at:], '\n') + 1
	}
	return at
}

// decodeText is the file text Buffer.toString gives for data, a range of the file starting at a line start. Line boundaries survive
// decoding: 0x0A is never part of a multibyte sequence, and an invalid sequence before it becomes U+FFFD before the newline. The
// decoder keeps a BOM, so a range decodes as it reads in the whole file.
func decodeText(data []byte) string {
	var decoder utf8stream.Decoder
	return decoder.Decode(data, false)
}

// readTextResult mirrors the text branch of upstream read.ts execute over the file's bytes. Upstream decodes the file and splits it into
// lines; this counts the lines and decodes only the selected ones.
func readTextResult(p readParams, data []byte) (agent.AgentToolResult, error) {
	totalFileLines := bytes.Count(data, []byte{'\n'}) + 1
	lineCount := float64(totalFileLines)
	// Line numbers stay JavaScript numbers as in read.ts:160-199: a fractional offset or limit shows up in the
	// continuation notices, and slice truncates it only when selecting lines.
	startLine := 0.0
	if p.Offset != nil && *p.Offset != 0 {
		startLine = math.Max(0, *p.Offset-1)
	}
	if startLine >= lineCount {
		return agent.AgentToolResult{}, fmt.Errorf("Offset %s is beyond end of file (%d lines total)", jsNumber(*p.Offset), totalFileLines)
	}
	//portlint:allow numbers 0 <= startLine < totalFileLines (checked above), so the truncated index is in range
	sliceStart := int(startLine)
	selectedStart := lineStart(data, 0, 0, sliceStart)
	// selectedText decodes lines [sliceStart, end) joined by "\n".
	selectedText := func(end int) string {
		if end <= sliceStart {
			return ""
		}
		if end >= totalFileLines {
			return decodeText(data[selectedStart:])
		}
		return decodeText(data[selectedStart : lineStart(data, sliceStart, selectedStart, end)-1])
	}

	var selected string
	userLimitedLines, hasUserLimit := 0.0, p.Limit != nil
	if hasUserLimit {
		endLine := math.Min(startLine+*p.Limit, lineCount)
		// slice truncates the end and counts a negative end from the end of the array.
		relativeEnd := math.Trunc(endLine)
		if relativeEnd < 0 {
			relativeEnd = math.Max(lineCount+relativeEnd, 0)
		}
		//portlint:allow numbers relativeEnd is clamped to [0, totalFileLines] above
		selected = selectedText(max(sliceStart, int(relativeEnd)))
		userLimitedLines = endLine - startLine
	} else {
		selected = selectedText(totalFileLines)
	}
	tr := TruncateHead(selected, TruncationOptions{})
	if tr.FirstLineExceedsLimit && startLine != float64(sliceStart) {
		// allLines[startLine] is undefined for a fractional index, so Buffer.byteLength throws (read.ts:181).
		return agent.AgentToolResult{}, errors.New(`The "string" argument must be of type string or an instance of Buffer or ArrayBuffer. Received undefined`)
	}
	firstLineBytes := 0
	if tr.FirstLineExceedsLimit {
		firstLineBytes = len(selectedText(sliceStart + 1))
	}
	return readSelectionResult(p, startLine, userLimitedLines, totalFileLines, tr, firstLineBytes), nil
}

// readSelectionResult is the text and details a read returns for its selected lines tr, whichever way they were selected: the notice for
// a first line over the byte limit, for truncation, and for a user limit that stopped before the end of the file. firstLineBytes is the
// size of the first selected line, used only when that line alone exceeds the byte limit.
func readSelectionResult(p readParams, startLine, userLimitedLines float64, totalFileLines int, tr TruncationResult, firstLineBytes int) agent.AgentToolResult {
	startLineDisplay := startLine + 1
	lineCount := float64(totalFileLines)
	hasUserLimit := p.Limit != nil
	var output string
	var truncation *TruncationResult
	switch {
	case tr.FirstLineExceedsLimit:
		firstLineSize := FormatSize(firstLineBytes)
		line := jsNumber(startLineDisplay)
		output = "[Line " + line + " is " + firstLineSize + ", exceeds " + FormatSize(DefaultMaxBytes) + " limit. Use bash: sed -n '" + line + "p' " +
			p.Path + " | head -c " + itoa(DefaultMaxBytes) + "]"
		truncation = &tr
	case tr.Truncated:
		endLineDisplay := startLineDisplay + float64(tr.OutputLines) - 1
		nextOffset := endLineDisplay + 1
		output = tr.Content
		if tr.TruncatedBy == "lines" {
			output += "\n\n[Showing lines " + jsNumber(startLineDisplay) + "-" + jsNumber(endLineDisplay) + " of " + itoa(totalFileLines) +
				". Use offset=" + jsNumber(nextOffset) + " to continue.]"
		} else {
			output += "\n\n[Showing lines " + jsNumber(startLineDisplay) + "-" + jsNumber(endLineDisplay) + " of " + itoa(totalFileLines) +
				" (" + FormatSize(DefaultMaxBytes) + " limit). Use offset=" + jsNumber(nextOffset) + " to continue.]"
		}
		truncation = &tr
	case hasUserLimit && startLine+userLimitedLines < lineCount:
		remaining := lineCount - (startLine + userLimitedLines)
		nextOffset := startLine + userLimitedLines + 1
		output = tr.Content + "\n\n[" + jsNumber(remaining) + " more lines in file. Use offset=" + jsNumber(nextOffset) + " to continue.]"
	default:
		output = tr.Content
	}
	output = sharedOutput(truncation, output)
	result := agent.AgentToolResult{Content: []ai.ToolResultMessageContent{ai.TextContent{Text: output}}}
	if truncation != nil {
		result.Details = &ReadDetails{Truncation: truncation}
	}
	return result
}

var processReadImage = imageprocessing.ProcessImage

// readImage uses the execution model profile before the standalone fallback,
// matching createReadToolDefinition's ctx.model.inputLimits precedence.
func (t *ReadTool) readImage(ctx context.Context, displayPath string, data []byte, mime, question string) (agent.AgentToolResult, bool) {
	env, _ := agent.ToolEnvironmentFrom(ctx)
	options := t.ResizeOptions
	if env.InputLimits != nil && env.InputLimits.Images != nil && env.InputLimits.Images.Resize != nil {
		options = env.InputLimits.Images.Resize
	}
	autoResize := t.AutoResizeImages == nil || *t.AutoResizeImages
	processed, processedMIME, hints, err := processReadImage(data, mime, autoResize, options)
	var text string
	if err != nil {
		text = fmt.Sprintf("Read image file [%s]\n%s", mime, err)
		return agent.AgentToolResult{Content: []ai.ToolResultMessageContent{ai.TextContent{Text: text}}}, false
	}
	img := ai.ImageContent{MimeType: processedMIME, Data: base64Encode(processed)}
	text = fmt.Sprintf("Read image file [%s]", processedMIME)
	if hints != "" {
		text += "\n" + hints
	}
	if question != "" {
		if t.InspectImage != nil {
			answer, inspectErr := t.InspectImage(ctx, displayPath, img, question)
			if inspectErr == nil {
				body := fmt.Sprintf("Image inspection [%s, %s]\nQuestion: %s\n\n%s", displayPath, processedMIME, question, strings.TrimSpace(answer))
				if hints != "" {
					body = fmt.Sprintf("Image inspection [%s, %s]\n%s\nQuestion: %s\n\n%s", displayPath, processedMIME, hints, question, strings.TrimSpace(answer))
				}
				return agent.AgentToolResult{Content: []ai.ToolResultMessageContent{ai.TextContent{Text: body}}}, true
			}
			if ctx.Err() != nil {
				return agent.AgentToolResult{Content: []ai.ToolResultMessageContent{ai.TextContent{Text: "Operation aborted"}}, Details: map[string]any{}, IsError: true, Thrown: true}, false
			}
			text += fmt.Sprintf("\n(Vision sidecall failed: %s; attached image directly.)", inspectErr.Error())
		} else {
			text += "\n(Vision sidecall unavailable; attached image directly.)"
		}
	}
	result := agent.AgentToolResult{Content: []ai.ToolResultMessageContent{ai.TextContent{Text: text}, img}}
	// read.ts: `if (ctx?.model && !ctx.model.input.includes("image")) details = { imageUnsupportedByModel: ctx.model.id }`. The text
	// says nothing of the model's image support: it is replayed after a switch to a vision model.
	if env.SupportsImages != nil && !*env.SupportsImages {
		model := env.Model
		result.Details = &ReadDetails{ImageUnsupportedByModel: &model}
		return result, false
	}
	return result, true
}
