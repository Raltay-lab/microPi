// Streaming output accumulator for the shell tools.
//
// Mirrors upstream packages/coding-agent/src/core/tools/output-accumulator.ts.
package tools

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"hash"
	"io"
	"os"
	"strconv"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/MichaelKinsy/PiG/internal/outputfiles"
	pitext "github.com/MichaelKinsy/PiG/internal/text"
	"github.com/MichaelKinsy/PiG/internal/truncate"
	"github.com/MichaelKinsy/PiG/internal/utf8stream"
)

// OutputSnapshot mirrors upstream OutputSnapshot.
type OutputSnapshot struct {
	// Content is the output, or when truncated its head (if kept), an omission line, and its tail.
	Content string
	// Truncation is what Content shows: with a head, its lines and bytes count the head and the tail, not the omission line.
	Truncation     TruncationResult
	FullOutputPath string
	// HeadLines is the number of head lines before the omission line, when the output is truncated and a head is kept.
	HeadLines int
	// FullOutputSHA256 is the hex-encoded SHA-256 digest of the full pre-truncation stream (µPi: loop-detector fingerprinting).
	FullOutputSHA256 string `json:"fullOutputSha256,omitempty"`
	// TempFileCapped reports whether the full-output temp file hit maxTempFileBytes and stopped growing.
	TempFileCapped bool `json:"tempFileCapped,omitempty"`
	// clean reports whether this snapshot came from µPi's cleaned shell accumulator.
	clean bool
}

// OutputAccumulator incrementally tracks streaming output with bounded
// memory. It decodes chunks with a streaming UTF-8 decoder (so a character
// split across reads survives), keeps only a decoded tail for snapshots, and
// writes the raw bytes to a temp file once the full output must be kept.
// Methods are safe for concurrent use.
type OutputAccumulator struct {
	mu sync.Mutex

	maxLines        int
	maxBytes        int
	maxRollingBytes int
	tempFilePrefix  string
	decoder         utf8stream.Decoder

	// µPi: clean keeps the output as a terminal shows it (no escape sequences or control characters, a line rewritten after a carriage
	// return only as last written); counts, snapshots and the full-output file then all hold the cleaned text. headLineLimit and
	// headByteLimit keep the first lines of truncated output before its tail. Ports microPi's output-accumulator.ts.
	clean         bool
	headLineLimit int
	headByteLimit int
	// µPi: maxLineChars caps overlong display lines (>2000 chars) on model-facing buffers while keeping disk spill intact.
	maxLineChars int
	// µPi: hasher computes a streaming SHA-256 digest over the full pre-truncation output stream.
	hasher hash.Hash
	// pendingANSI is an unfinished escape sequence at the end of the last chunk, openLine the cleaned line not yet ended.
	pendingANSI   string
	openLine      string
	longLine      openLineShaper
	headText      strings.Builder
	headLineCount int
	headFull      bool
	pendingHead   string

	// raw holds the raw bytes until the full-output file exists. Append copies a chunk into it, since the caller's slice is only lent for the call.
	raw []byte
	// tail is the decoded rolling tail as UTF-8 bytes: a chunk is decoded straight onto its end, so appending costs the chunk, not a copy of the tail (a string concatenation copied up to 4 maxBytes per chunk), and a snapshot makes the one string it keeps.
	tail                     []byte
	tailStartsAtLineBoundary bool
	totalRawBytes            int
	totalDecodedBytes        int
	completedLines           int
	totalLines               int
	currentLineBytes         int
	lastCompletedLineBytes   int
	hasOpenLine              bool
	finished                 bool

	tempFilePath   string
	tempFile       *os.File
	tempFileBytes  int
	tempFileFailed bool
	tempFileCapped bool
	// tempWriter coalesces the raw chunks written to tempFile: a syscall per chunk was most of the cost of a small chunk. It is flushed whenever the file is read or its path is handed out (Snapshot, ReadFullOutput) and before the file closes, so the file holds every appended byte whenever anything can see it.
	tempWriter *bufio.Writer

	// snapshot is the last snapshot taken and snapshotBytes the decoded byte count it saw: a snapshot depends only on the decoded output and the file path,
	// so the final update and the tool result share one.
	snapshot      OutputSnapshot
	snapshotBytes int
	hasSnapshot   bool
}

// NewOutputAccumulator mirrors `new OutputAccumulator({ tempFilePrefix })`
// with the default line and byte limits. An empty prefix means "pi-output".
func NewOutputAccumulator(tempFilePrefix string) *OutputAccumulator {
	return newOutputAccumulator(DefaultMaxLinesUpstream, DefaultMaxBytesUpstream, tempFilePrefix)
}

func newOutputAccumulator(maxLines, maxBytes int, tempFilePrefix string) *OutputAccumulator {
	if tempFilePrefix == "" {
		tempFilePrefix = "pi-output"
	}
	return &OutputAccumulator{
		maxLines:                 maxLines,
		maxBytes:                 maxBytes,
		maxRollingBytes:          max(maxBytes*2, 1),
		tempFilePrefix:           tempFilePrefix,
		tailStartsAtLineBoundary: true,
		decoder:                  utf8stream.Decoder{StripBOM: true},
		headFull:                 true,
	}
}

// µPi: what the model gets of a shell command's output: its first lines (the first error) and its end (the summary),
// with a 25/75 head/tail byte split (4 KiB head within 16 KiB total) and per-line shaping above 2,000 runes.
const (
	shellMaxBytes     = 16 * 1024
	shellHeadLines    = 40
	shellHeadBytes    = 4 * 1024
	shellMaxLineChars = 2000
)

// newShellOutputAccumulator is microPi's shell tool accumulator: cleaned output, at most shellMaxBytes, with the first shellHeadLines lines
// (up to shellHeadBytes) kept before the tail of truncated output and overlong lines shaped on display buffers.
func newShellOutputAccumulator(tempFilePrefix string) *OutputAccumulator {
	a := newOutputAccumulator(DefaultMaxLinesUpstream, shellMaxBytes, tempFilePrefix)
	a.clean = true
	a.hasher = sha256.New()
	a.headLineLimit, a.headByteLimit = shellHeadLines, shellHeadBytes
	a.headFull = false
	// µPi: kill-switch MICROPI_BASH_LINE_SHAPE=0 disables per-line shaping on display buffers.
	if os.Getenv("MICROPI_BASH_LINE_SHAPE") != "0" {
		a.maxLineChars = shellMaxLineChars
	}
	return a
}

// µPi: shapeLine caps a single line to at most maxChars runes by retaining its head and tail around an omission marker,
// preserving UTF-8 rune boundaries without allocating a full []rune slice.
func shapeLine(line string, maxChars int) string {
	if maxChars <= 64 || len(line) <= maxChars {
		return line
	}
	runeCount := utf8.RuneCountInString(line)
	if runeCount <= maxChars {
		return line
	}
	const markerReserve = 40
	budget := maxChars - markerReserve
	headKeep := budget / 2
	tailKeep := budget - headKeep
	omitted := runeCount - headKeep - tailKeep

	headEnd := 0
	for i := 0; i < headKeep && headEnd < len(line); i++ {
		_, size := utf8.DecodeRuneInString(line[headEnd:])
		headEnd += size
	}
	tailStart := len(line)
	for i := 0; i < tailKeep && tailStart > headEnd; i++ {
		_, size := utf8.DecodeLastRuneInString(line[:tailStart])
		tailStart -= size
	}
	return line[:headEnd] + " [... " + strconv.Itoa(omitted) + " chars omitted ...] " + line[tailStart:]
}

// µPi: shapeLongLines applies shapeLine to any line in text longer than maxChars runes.
// Returns text unchanged with zero allocations when every line fits within maxChars.
func shapeLongLines(text string, maxChars int) string {
	if maxChars <= 64 || len(text) <= maxChars {
		return text
	}
	var b strings.Builder
	built := false
	pos := 0
	for pos < len(text) {
		nl := strings.IndexByte(text[pos:], '\n')
		var lineEnd, nextPos int
		if nl < 0 {
			lineEnd = len(text)
			nextPos = len(text)
		} else {
			lineEnd = pos + nl
			nextPos = lineEnd + 1
		}
		line := text[pos:lineEnd]
		if len(line) > maxChars {
			shaped := shapeLine(line, maxChars)
			if shaped != line {
				if !built {
					b.Grow(len(text))
					b.WriteString(text[:pos])
					built = true
				}
				b.WriteString(shaped)
				if nl >= 0 {
					b.WriteByte('\n')
				}
				pos = nextPos
				continue
			}
		}
		if built {
			b.WriteString(text[pos:nextPos])
		}
		pos = nextPos
	}
	if !built {
		return text
	}
	return b.String()
}

// maxOpenLineChars: an open line longer than this is passed on without waiting for its end; only its last rewrite is kept.
const maxOpenLineChars = 16 * 1024

// µPi: openLineShaper tracks a single overlong open line (>maxOpenLineChars) across chunk boundaries
// with bounded memory (headKeep + rolling tailKeep runes) while raw cleaned bytes stream to disk/hasher.
type openLineShaper struct {
	active     bool
	pendingCR  bool
	headKeep   int
	tailKeep   int
	head       []byte
	headRunes  int
	tail       []rune
	totalRunes int
}

func (s *openLineShaper) start(maxChars int) {
	const markerReserve = 40
	budget := maxChars - markerReserve
	s.active = true
	s.pendingCR = false
	s.headKeep = budget / 2
	s.tailKeep = budget - s.headKeep
	s.head = s.head[:0]
	s.headRunes = 0
	s.tail = s.tail[:0]
	s.totalRunes = 0
}

func (s *openLineShaper) reset() {
	s.active = false
	s.pendingCR = false
	s.head = s.head[:0]
	s.headRunes = 0
	s.tail = s.tail[:0]
	s.totalRunes = 0
}

func (s *openLineShaper) feed(text string) {
	for _, r := range text {
		s.totalRunes++
		if s.headRunes < s.headKeep {
			s.head = utf8.AppendRune(s.head, r)
			s.headRunes++
			continue
		}
		s.tail = append(s.tail, r)
		if len(s.tail) > s.tailKeep*2 {
			copy(s.tail, s.tail[len(s.tail)-s.tailKeep:])
			s.tail = s.tail[:s.tailKeep]
		}
	}
}

func (s *openLineShaper) format() string {
	t := s.tail
	if len(t) > s.tailKeep {
		t = t[len(t)-s.tailKeep:]
	}
	omitted := s.totalRunes - s.headRunes - len(t)
	if omitted <= 0 {
		return string(s.head) + string(t)
	}
	return string(s.head) + " [... " + strconv.Itoa(omitted) + " chars omitted ...] " + string(t)
}

func (s *openLineShaper) finish() string {
	out := s.format()
	s.reset()
	return out
}

// collapseCarriageReturns keeps each line as it was last written: CRLF is a newline, text before a lone carriage return was overwritten.
func collapseCarriageReturns(text string) string {
	if !strings.Contains(text, "\r") {
		return text
	}
	lines := strings.Split(text, "\n")
	for i, line := range lines {
		if i < len(lines)-1 {
			line = strings.TrimRight(line, "\r")
		}
		if j := strings.LastIndexByte(line, '\r'); j >= 0 {
			line = line[j+1:]
		}
		lines[i] = line
	}
	return strings.Join(lines, "\n")
}

// errAppendAfterFinish is the error output-accumulator.ts:66 throws.
var errAppendAfterFinish = errors.New("Cannot append to a finished output accumulator")

// Append adds a raw output chunk; once Finish has run it fails like upstream's append(), which throws. Append keeps no reference to data: the reader
// lends its read buffer for the call.
//
//perf:hot
func (a *OutputAccumulator) Append(data []byte) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.finished {
		return errAppendAfterFinish
	}
	if a.clean {
		a.appendCleaned(a.decoder.Decode(data, true), false)
		return nil
	}
	a.totalRawBytes += len(data)
	if a.hasher != nil {
		_, _ = a.hasher.Write(data)
	}
	a.decodeOntoTail(data, true)
	a.store(data)
	return nil
}

// µPi (Pi-Bolt 1.4.0): cap per-command full-output temp files at 256 MiB so runaway commands cannot fill /tmp.
const maxTempFileBytes = 256 << 20

// store keeps data for the full output: in the full-output file once it is needed, else in memory.
func (a *OutputAccumulator) store(data []byte) {
	if a.tempFileFailed {
		return
	}
	if a.tempFile != nil || a.shouldUseTempFile() {
		a.ensureTempFile()
		a.writeTempBytes(data)
	} else {
		a.raw = append(a.raw, data...)
	}
}

func (a *OutputAccumulator) writeTempBytes(data []byte) {
	if a.tempWriter == nil || a.tempFileCapped || len(data) == 0 {
		return
	}
	remaining := maxTempFileBytes - a.tempFileBytes
	if remaining <= 0 {
		a.tempFileCapped = true
		return
	}
	chunk := data
	if len(chunk) > remaining {
		chunk = chunk[:remaining]
		a.tempFileCapped = true
	}
	n, err := a.tempWriter.Write(chunk)
	a.tempFileBytes += n
	if err != nil {
		// µPi (Pi 1.6.1 #10585): stop writing to a full/failing temp file, remove the partial file,
		// and clear tempFilePath so Snapshot/ReadFullOutput never advertise a truncated file.
		a.discardTempFileLocked()
	}
}

func (a *OutputAccumulator) discardTempFileLocked() {
	a.tempFileFailed = true
	if a.tempFile != nil {
		_ = a.tempFile.Close()
		a.tempFile = nil
	}
	a.tempWriter = nil
	if a.tempFilePath != "" {
		_ = os.Remove(a.tempFilePath)
		a.tempFilePath = ""
	}
	a.tempFileCapped = false
}

// flushLongLineRaw accounts for and stores raw cleaned bytes of an active overlong open line
// so memory stays bounded while disk spill and SHA-256 receive the exact unshaped stream.
func (a *OutputAccumulator) flushLongLineRaw(s string) {
	if s == "" {
		return
	}
	a.totalRawBytes += len(s)
	a.totalDecodedBytes += len(s)
	if a.hasher != nil {
		_, _ = io.WriteString(a.hasher, s)
	}
	a.store([]byte(s))
}

// appendCleaned passes on the complete lines of text (all of it at the end), cleaned, as if the command had printed them.
func (a *OutputAccumulator) appendCleaned(text string, end bool) {
	complete := a.pendingANSI + text
	a.pendingANSI = ""
	if !end {
		complete, a.pendingANSI = SplitIncompleteAnsiSuffix(complete)
	}
	cleaned := pitext.SanitizeBinaryOutput(pitext.StripANSIString(complete))

	// µPi: when streaming an overlong open line (>maxOpenLineChars) with line shaping enabled,
	// keep raw cleaned bytes streaming to disk/hasher while maintaining one bounded shaped display line.
	if a.longLine.active {
		if a.longLine.pendingCR {
			if cleaned == "" && !end {
				return
			}
			a.longLine.pendingCR = false
			if cleaned != "" && cleaned[0] != '\n' {
				// Lone \r followed by non-newline overwrote the open line.
				a.longLine.reset()
			}
		}
	}
	if a.longLine.active {
		nl := strings.IndexByte(cleaned, '\n')
		if nl < 0 && !end {
			trailingCR := strings.HasSuffix(cleaned, "\r")
			trimmed := strings.TrimRight(cleaned, "\r")
			if j := strings.LastIndexByte(trimmed, '\r'); j >= 0 {
				a.longLine.reset()
				a.openLine = cleaned[j+1:]
				return
			}
			a.longLine.feed(trimmed)
			a.flushLongLineRaw(trimmed)
			a.longLine.pendingCR = trailingCR
			return
		}
		var seg, rest string
		hasNL := nl >= 0
		if hasNL {
			seg, rest = cleaned[:nl], cleaned[nl+1:]
		} else {
			seg = cleaned
		}
		seg = strings.TrimRight(seg, "\r")
		if j := strings.LastIndexByte(seg, '\r'); j >= 0 {
			// Lone \r inside the final segment overwrote the overlong line.
			a.longLine.reset()
			seg = seg[j+1:]
			rawSeg := seg
			if hasNL {
				rawSeg += "\n"
			}
			a.totalRawBytes += len(rawSeg)
			if a.hasher != nil {
				_, _ = io.WriteString(a.hasher, rawSeg)
			}
			display := rawSeg
			if a.maxLineChars > 0 {
				display = shapeLongLines(rawSeg, a.maxLineChars)
			}
			a.appendTextOntoTail([]byte(display), len(rawSeg))
			a.store([]byte(rawSeg))
		} else {
			a.longLine.feed(seg)
			shaped := a.longLine.finish()
			rawSeg := seg
			if hasNL {
				rawSeg += "\n"
				shaped += "\n"
			}
			a.totalRawBytes += len(rawSeg)
			if a.hasher != nil {
				_, _ = io.WriteString(a.hasher, rawSeg)
			}
			a.appendTextOntoTail([]byte(shaped), len(rawSeg))
			a.store([]byte(rawSeg))
		}
		cleaned = rest
		if cleaned == "" && !end {
			return
		}
	}

	line := a.openLine + cleaned
	ready := ""
	if end {
		ready = strings.TrimRight(line, "\r")
		line = ""
	} else if i := strings.LastIndexByte(line, '\n'); i >= 0 {
		ready, line = line[:i+1], line[i+1:]
	}
	if len(line) > maxOpenLineChars {
		// A line rewritten without end (a progress bar) or very long: keep its last rewrite, or pass it on.
		trailingCR := strings.HasSuffix(line, "\r")
		line = collapseCarriageReturns(strings.TrimRight(line, "\r"))
		if len(line) > maxOpenLineChars {
			// µPi: only engage per-line shaping on multi-line streams (>= 3 lines) so 1-2 line >32KB outputs
			// retain the full 32KB partial tail and LastLinePartial parity.
			multiLine := a.completedLines >= 2 || strings.Count(ready, "\n") >= 3
			if a.maxLineChars > 64 && multiLine {
				// Emit any completed lines before transitioning the overlong open line into streaming shaper mode.
				if ready != "" {
					ready = collapseCarriageReturns(ready)
					if ready != "" {
						a.totalRawBytes += len(ready)
						if a.hasher != nil {
							_, _ = io.WriteString(a.hasher, ready)
						}
						display := shapeLongLines(ready, a.maxLineChars)
						a.appendTextOntoTail([]byte(display), len(ready))
						a.store([]byte(ready))
					}
				}
				a.longLine.start(a.maxLineChars)
				a.longLine.feed(line)
				a.flushLongLineRaw(line)
				a.longLine.pendingCR = trailingCR
				a.openLine = ""
				return
			}
			ready += line
			line = ""
		} else if trailingCR {
			line += "\r"
		}
	}
	a.openLine = line
	ready = collapseCarriageReturns(ready)
	if ready == "" {
		return
	}
	a.totalRawBytes += len(ready)
	if a.hasher != nil {
		_, _ = io.WriteString(a.hasher, ready)
	}
	display := ready
	if a.maxLineChars > 0 && (a.completedLines >= 2 || strings.Count(ready, "\n") >= 3) {
		display = shapeLongLines(ready, a.maxLineChars)
	}
	a.appendTextOntoTail([]byte(display), len(ready))
	a.store([]byte(ready))
}

// appendHead keeps the first complete lines of the output, as many as fit in the head limits.
func (a *OutputAccumulator) appendHead(text []byte) {
	start := 0
	for !a.headFull {
		i := bytes.IndexByte(text[start:], '\n')
		if i < 0 {
			// The rest of a line still open: kept once it ends and fits.
			a.pendingHead += string(text[start:])
			if len(a.pendingHead) > a.headByteLimit {
				a.headFull = true
			}
			return
		}
		line := a.pendingHead + string(text[start:start+i])
		a.pendingHead = ""
		if a.headText.Len()+len(line)+1 > a.headByteLimit {
			a.headFull = true
			return
		}
		a.headText.WriteString(line)
		a.headText.WriteByte('\n')
		a.headLineCount++
		if a.headLineCount >= a.headLineLimit {
			a.headFull = true
		}
		start += i + 1
	}
}

// Finish flushes the decoder; later appends fail.
func (a *OutputAccumulator) Finish() {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.finished {
		return
	}
	a.finished = true
	if a.clean {
		a.appendCleaned(a.decoder.Decode(nil, false), true)
	} else {
		a.decodeOntoTail(nil, false)
	}
	if a.shouldUseTempFile() {
		a.ensureTempFile()
	}
}

// Snapshot mirrors upstream snapshot({ persistIfTruncated }). It copies only the kept text, and a snapshot of output that has not changed since the last
// one returns that one.
func (a *OutputAccumulator) Snapshot(persistIfTruncated bool) OutputSnapshot {
	a.mu.Lock()
	defer a.mu.Unlock()
	// µPi: an active open/long line is appended to text below; count it in totalLines and never cache mid-stream open-line snapshots.
	hasOpenLine := a.longLine.active || a.openLine != ""
	totalLines := a.totalLines
	if hasOpenLine && !a.hasOpenLine {
		totalLines++
	}
	truncated := totalLines > a.maxLines || a.totalDecodedBytes > a.maxBytes
	if persistIfTruncated && truncated {
		a.ensureTempFile()
	}
	a.flushTempFile()
	if a.hasSnapshot && a.snapshotBytes == a.totalDecodedBytes && a.snapshot.FullOutputPath == a.tempFilePath && a.snapshot.TempFileCapped == a.tempFileCapped && !hasOpenLine {
		return a.snapshot
	}
	head := ""
	if truncated {
		head = a.headText.String()
	}
	headLines := 0
	if head != "" {
		headLines = a.headLineCount
	}
	text := a.snapshotText()
	if a.longLine.active {
		open := a.longLine.format()
		text = append(append([]byte(nil), text...), open...)
	} else if a.openLine != "" {
		// While streaming, a line not yet ended shows as it was last written.
		open := collapseCarriageReturns(strings.TrimRight(a.openLine, "\r"))
		if a.maxLineChars > 0 {
			open = shapeLongLines(open, a.maxLineChars)
		}
		text = append(append([]byte(nil), text...), open...)
	}
	tr := truncationResult(truncate.TruncateTailBytes(text, int(tailBudgetMin1(uint64(max(a.maxBytes, 0)), uint64(len(head)))), max(1, a.maxLines-headLines)), a.maxBytes, a.maxLines)
	useHead := false
	omitted := 0
	if head != "" {
		omitted = totalLines - headLines - tr.OutputLines
		if omitted > 0 || (omitted == 0 && tr.LastLinePartial) {
			useHead = true
		} else {
			// µPi: shaped tail already covers all or overlapping lines; recompute with full budget and omit head banner.
			tr = truncationResult(truncate.TruncateTailBytes(text, a.maxBytes, a.maxLines), a.maxBytes, a.maxLines)
		}
	}
	truncatedBy := ""
	if truncated {
		truncatedBy = tr.TruncatedBy
		if truncatedBy == "" {
			truncatedBy = "lines"
			if a.totalDecodedBytes > a.maxBytes {
				truncatedBy = "bytes"
			}
		}
	}
	tr.Truncated = truncated
	tr.TruncatedBy = truncatedBy
	tr.TotalLines = totalLines
	tr.TotalBytes = a.totalDecodedBytes
	fullSHA := ""
	if (truncated || a.tempFilePath != "") && a.hasher != nil {
		fullSHA = hex.EncodeToString(a.hasher.Sum(nil))
	}
	if useHead {
		content := head + "\n[... " + strconv.Itoa(omitted) + " lines omitted ...]\n\n" + tr.Content
		tr.Content = content
		tr.OutputLines += headLines
		tr.OutputBytes += len(head)
		a.snapshot = OutputSnapshot{
			Content:          content,
			Truncation:       tr,
			FullOutputPath:   a.tempFilePath,
			HeadLines:        headLines,
			FullOutputSHA256: fullSHA,
			TempFileCapped:   a.tempFileCapped,
			clean:            a.clean,
		}
		a.snapshotBytes, a.hasSnapshot = a.totalDecodedBytes, !hasOpenLine
		return a.snapshot
	}
	a.snapshot = OutputSnapshot{
		Content:          tr.Content,
		Truncation:       tr,
		FullOutputPath:   a.tempFilePath,
		FullOutputSHA256: fullSHA,
		TempFileCapped:   a.tempFileCapped,
		clean:            a.clean,
	}
	a.snapshotBytes, a.hasSnapshot = a.totalDecodedBytes, !hasOpenLine
	return a.snapshot
}

// CloseTempFile closes the full-output file, if one was opened.
func (a *OutputAccumulator) CloseTempFile() error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.tempFile == nil {
		return nil
	}
	f := a.tempFile
	flushErr := a.tempWriter.Flush()
	a.tempFile, a.tempWriter = nil, nil
	closeErr := f.Close()
	if flushErr != nil || closeErr != nil {
		a.discardTempFileLocked()
		if closeErr != nil {
			return closeErr
		}
		return flushErr
	}
	return nil
}

// LastLineBytes mirrors upstream getLastLineBytes.
//
// pig divergence (D153): the size is that of the last line the output counts: the open line, or, when the output
// ends with a newline, the line that newline ended. Upstream returns the bytes after the final newline, so the
// notice for a long last line that ends in a newline reads "line is 0B" (Pi #10015).
func (a *OutputAccumulator) LastLineBytes() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.hasOpenLine {
		return a.currentLineBytes
	}
	return a.lastCompletedLineBytes
}

// decodeOntoTail decodes data onto the end of the tail and counts what it added.
func (a *OutputAccumulator) decodeOntoTail(data []byte, stream bool) {
	start := len(a.tail)
	a.tail = a.decoder.AppendDecode(a.tail, data, stream)
	a.countTail(start, len(a.tail)-start)
}

// appendTextOntoTail appends already decoded text to the tail and counts it.
// origBytes is the pre-shaping cleaned byte count for TotalBytes and truncation accounting.
func (a *OutputAccumulator) appendTextOntoTail(text []byte, origBytes int) {
	start := len(a.tail)
	a.tail = append(a.tail, text...)
	a.countTail(start, origBytes)
}

// countTail counts the text the tail gained after start.
func (a *OutputAccumulator) countTail(start, origBytes int) {
	text := a.tail[start:]
	size := len(text)
	if size == 0 {
		return
	}
	if !a.headFull {
		a.appendHead(text)
	}
	a.totalDecodedBytes += origBytes
	newlines := bytes.Count(text, newline)
	if newlines == 0 {
		a.currentLineBytes += size
		a.hasOpenLine = true
	} else {
		a.completedLines += newlines
		last := bytes.LastIndexByte(text, '\n')
		if newlines == 1 {
			a.lastCompletedLineBytes = a.currentLineBytes + last
		} else {
			a.lastCompletedLineBytes = last - 1 - bytes.LastIndexByte(text[:last], '\n')
		}
		a.currentLineBytes = size - last - 1
		a.hasOpenLine = a.currentLineBytes != 0
	}
	a.totalLines = a.completedLines
	if a.hasOpenLine {
		a.totalLines++
	}
	if len(a.tail) > a.maxRollingBytes*2 {
		a.trimTail()
	}
}

var newline = []byte{'\n'}

func (a *OutputAccumulator) trimTail() {
	buffer := a.tail
	var capBytes uint64
	if a.maxRollingBytes > 0 {
		capBytes = uint64(a.maxRollingBytes)
	}
	drop := int(boundedDropBytes(uint64(len(buffer)), capBytes))
	if drop == 0 {
		return
	}
	start := drop
	for start < len(buffer) && buffer[start]&0xc0 == 0x80 {
		start++
	}
	if start != 0 {
		a.tailStartsAtLineBoundary = buffer[start-1] == '\n'
	}
	a.tail = buffer[:copy(buffer, buffer[start:])]
}

// snapshotText is the tail a snapshot truncates: it starts at a line boundary once the tail has been trimmed. The slice aliases the tail.
// Clipping drops the partial first line of the retained tail. When the tail is only the end of one over-long line, that is everything, so the
// unclipped tail is returned instead and the truncation shows the end of that line (Pi 935f0ac0ccfc, #12092).
func (a *OutputAccumulator) snapshotText() []byte {
	tail := a.tail
	if !a.tailStartsAtLineBoundary {
		if i := bytes.IndexByte(tail, '\n'); i >= 0 && i+1 < len(tail) {
			tail = tail[i+1:]
		}
	}
	return tail
}

func (a *OutputAccumulator) shouldUseTempFile() bool {
	return a.totalRawBytes > a.maxBytes || a.totalDecodedBytes > a.maxBytes || a.totalLines > a.maxLines
}

// flushTempFile writes the buffered raw chunks to the full-output file.
func (a *OutputAccumulator) flushTempFile() {
	if a.tempWriter != nil {
		if err := a.tempWriter.Flush(); err != nil {
			a.discardTempFileLocked()
		}
	}
}

func (a *OutputAccumulator) ensureTempFile() {
	if a.tempFilePath != "" || a.tempFileFailed {
		return
	}
	path, f, err := outputfiles.CreateStream(a.tempFilePrefix, ".log")
	if err != nil {
		// µPi (Pi 1.6.1 #10585): if /tmp is full or unwritable, keep the truncated tail output
		// without exposing a broken temp-file path or retrying open() on every chunk.
		a.tempFileFailed = true
		a.raw = nil
		return
	}
	a.tempFilePath = path
	a.tempFile = f
	a.tempWriter = bufio.NewWriter(f)
	raw := a.raw
	a.raw = nil
	a.writeTempBytes(raw)
}

// EnsureBackgroundLog ensures a backing .log file exists for a backgrounded command and returns its path.
func (a *OutputAccumulator) EnsureBackgroundLog() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.ensureTempFile()
	a.flushTempFile()
	return a.tempFilePath
}

// FullOutput mirrors upstream FullOutput (output-accumulator.ts): the complete
// output for callers that can take more than the display snapshot.
type FullOutput struct {
	Content string
	// Truncated reports whether Content omits part of the output.
	Truncated bool
}

// ReadFullOutput mirrors upstream readFullOutput: the complete output, for
// callers that can take more than the display snapshot. Call it after Finish
// and CloseTempFile. Output longer than maxBytes raw bytes keeps its first and
// last maxBytes/2 bytes around an omission marker. Both halves are cut at
// character boundaries: the head drops an incomplete trailing sequence and the
// tail skips leading continuation bytes. A full-output file that cannot be
// opened or read returns that error, as upstream's promise rejects.
func (a *OutputAccumulator) ReadFullOutput(maxBytes int) (FullOutput, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.flushTempFile()
	if a.tempFilePath == "" {
		decoder := utf8stream.Decoder{StripBOM: true}
		return FullOutput{Content: decoder.Decode(a.raw, false)}, nil
	}
	file, err := os.Open(a.tempFilePath)
	if err != nil {
		return FullOutput{}, err
	}
	defer func() { _ = file.Close() }()
	info, err := file.Stat()
	if err != nil {
		return FullOutput{}, err
	}
	size := info.Size()
	if size <= int64(maxBytes) {
		data, err := io.ReadAll(file)
		if err != nil {
			return FullOutput{}, err
		}
		decoder := utf8stream.Decoder{StripBOM: true}
		return FullOutput{Content: decoder.Decode(data, false)}, nil
	}
	headBytes := maxBytes / 2
	tailBytes := maxBytes - headBytes
	head := make([]byte, headBytes)
	tail := make([]byte, tailBytes)
	if _, err := file.ReadAt(head, 0); err != nil {
		return FullOutput{}, err
	}
	if _, err := file.ReadAt(tail, size-int64(tailBytes)); err != nil {
		return FullOutput{}, err
	}
	headDecoder := utf8stream.Decoder{StripBOM: true}
	headText := headDecoder.Decode(head, true)
	tailStart := 0
	for tailStart < len(tail) && tail[tailStart]&0xc0 == 0x80 {
		tailStart++
	}
	tailDecoder := utf8stream.Decoder{StripBOM: true}
	tailText := tailDecoder.Decode(tail[tailStart:], false)
	omitted := size - int64(headBytes) - int64(tailBytes)
	return FullOutput{Content: headText + "\n\n[... " + strconv.FormatInt(omitted, 10) + " bytes omitted ...]\n\n" + tailText, Truncated: true}, nil
}
