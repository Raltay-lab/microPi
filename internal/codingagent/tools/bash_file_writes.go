package tools

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/MichaelKinsy/PiG/internal/codingagent/filetracking"
)

// ShellSegment represents one simple command in a shell pipeline at the top level.
type ShellSegment struct {
	Words []string
	// Redirects holds targets of >, >|, &> (not appends >>, &>>, or fd duplications such as 2>&1).
	Redirects     []string
	Heredoc       bool
	inputRedirect bool
}

type pendingHeredoc struct {
	delim     string
	stripTabs bool
}

var (
	digitsOnlyRE  = regexp.MustCompile(`^\d+$`)
	fdDupTargetRE = regexp.MustCompile(`^(?:\d+-?|-)$`)
	namedFDRE     = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*(?:\[[^\]]+\])?$`)
	envAssignRE   = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*\+?=`)
	tmpdirEnvRE   = regexp.MustCompile(`^\$\{?TMPDIR\}?/`)
)

// lineContEnd reports whether s[idx:] starts with a POSIX \<LF> line continuation, returning the
// index immediately after it. GNU bash 5.2 strips only \<LF> (never \<CR><LF>) outside single
// quotes, ANSI-C $'...', comments, and quoted heredocs.
func lineContEnd(s string, idx int) (int, bool) {
	if idx+1 < len(s) && s[idx] == '\\' && s[idx+1] == '\n' {
		return idx + 2, true
	}
	return idx, false
}

// skipLineCont advances idx past zero or more consecutive \<LF> line continuations.
func skipLineCont(s string, idx int) int {
	for idx+1 < len(s) && s[idx] == '\\' && s[idx+1] == '\n' {
		idx += 2
	}
	return idx
}

// skipSpacesAndLineCont advances idx past horizontal spaces/tabs and \<LF> line continuations.
func skipSpacesAndLineCont(s string, idx int) int {
	for {
		idx = skipLineCont(s, idx)
		if idx < len(s) && (s[idx] == ' ' || s[idx] == '\t') {
			idx++
			continue
		}
		return idx
	}
}

// matchNamedFDPrefix reports whether s[openBrace:] is a bash {varname} or {arr[idx]} named-FD
// redirect prefix immediately followed (modulo \<LF>) by '<' or '>'. Disallowing '{' inside the
// scan guarantees every byte is inspected at most once across the full parse (strict O(N)).
func matchNamedFDPrefix(s string, openBrace int) (closeBrace int, ok bool) {
	n := len(s)
	k := skipLineCont(s, openBrace+1)
	if k >= n {
		return 0, false
	}
	c := s[k]
	if (c < 'a' || c > 'z') && (c < 'A' || c > 'Z') && c != '_' {
		return 0, false
	}
	k = skipLineCont(s, k+1)
	for k < n {
		ch := s[k]
		if (ch >= 'a' && ch <= 'z') || (ch >= 'A' && ch <= 'Z') || (ch >= '0' && ch <= '9') || ch == '_' {
			k = skipLineCont(s, k+1)
			continue
		}
		break
	}
	if k < n && s[k] == '[' {
		k = skipLineCont(s, k+1)
		subLen := 0
		for k < n && s[k] != ']' {
			if s[k] == '\n' || s[k] == '{' {
				return 0, false
			}
			subLen++
			k = skipLineCont(s, k+1)
		}
		if subLen == 0 || k >= n || s[k] != ']' {
			return 0, false
		}
		k = skipLineCont(s, k+1)
	}
	if k >= n || s[k] != '}' {
		return 0, false
	}
	after := skipLineCont(s, k+1)
	if after >= n || (s[after] != '<' && s[after] != '>') {
		return 0, false
	}
	return k, true
}

func hexDigitValue(b byte) (int, bool) {
	switch {
	case b >= '0' && b <= '9':
		return int(b - '0'), true
	case b >= 'a' && b <= 'f':
		return int(b-'a') + 10, true
	case b >= 'A' && b <= 'F':
		return int(b-'A') + 10, true
	default:
		return 0, false
	}
}

// scanANSICEnd locates the closing unescaped '\” of a bash $'...' literal starting at s[from:]
// (the first byte after "$'"). In bash lexing (parse.y), any \<byte> skips two bytes, so $'\c'
// closes at the second '\” while $'\c\'x' escapes the inner '\” and closes after x.
func scanANSICEnd(s string, from int) (closeQuoteIdx int, closed bool) {
	n := len(s)
	for j := from; j < n; j++ {
		if s[j] == '\\' && j+1 < n {
			j++
			continue
		}
		if s[j] == '\'' {
			return j, true
		}
	}
	return n, false
}

// appendBashUTF8 encodes val in classic 1-to-6-byte RFC 2279 UTF-8 to match GNU bash 5.2's
// u32cconv/u32toutf8 for $'\uXXXX' / $'\UXXXXXXXX' (emitting bytes for surrogates 0xD800..0xDFFF
// and 0x110000..0x7FFFFFFF, and emitting nothing for 0 or >= 0x80000000). Callers handle val == 0
// NUL truncation before calling appendBashUTF8.
func appendBashUTF8(dst []byte, val uint32) []byte {
	switch {
	case val == 0 || val >= 0x80000000:
		return dst
	case val <= 0x7f:
		return append(dst, byte(val))
	case val <= 0x7ff:
		return append(dst, byte(0xc0|(val>>6)), byte(0x80|(val&0x3f)))
	case val <= 0xffff:
		return append(dst, byte(0xe0|(val>>12)), byte(0x80|((val>>6)&0x3f)), byte(0x80|(val&0x3f)))
	case val <= 0x1fffff:
		return append(dst, byte(0xf0|(val>>18)), byte(0x80|((val>>12)&0x3f)), byte(0x80|((val>>6)&0x3f)), byte(0x80|(val&0x3f)))
	case val <= 0x3ffffff:
		return append(dst, byte(0xf8|(val>>24)), byte(0x80|((val>>18)&0x3f)), byte(0x80|((val>>12)&0x3f)), byte(0x80|((val>>6)&0x3f)), byte(0x80|(val&0x3f)))
	default: // 0x04000000..0x7fffffff
		return append(dst, byte(0xfc|(val>>30)), byte(0x80|((val>>24)&0x3f)), byte(0x80|((val>>18)&0x3f)), byte(0x80|((val>>12)&0x3f)), byte(0x80|((val>>6)&0x3f)), byte(0x80|(val&0x3f)))
	}
}

// decodeANSICBytes decodes the raw inner body of a bash $'...' literal onto dst, truncating
// immediately at the first NUL byte/rune (\0, \400, \x00, \u0000, \U00000000, \c@, \c`, \c )
// to match GNU bash 5.2 runtime semantics.
func decodeANSICBytes(body string, dst []byte) []byte {
	n := len(body)
	for i := 0; i < n; i++ {
		if body[i] == 0 {
			return dst
		}
		if body[i] != '\\' || i+1 >= n {
			dst = append(dst, body[i])
			continue
		}
		i++
		switch c := body[i]; c {
		case 'a':
			dst = append(dst, '\a')
		case 'b':
			dst = append(dst, '\b')
		case 'e', 'E':
			dst = append(dst, 0x1b)
		case 'f':
			dst = append(dst, '\f')
		case 'n':
			dst = append(dst, '\n')
		case 'r':
			dst = append(dst, '\r')
		case 't':
			dst = append(dst, '\t')
		case 'v':
			dst = append(dst, '\v')
		case '\\', '\'', '"', '?':
			dst = append(dst, c)
		case '0', '1', '2', '3', '4', '5', '6', '7':
			val := int(c - '0')
			for digits := 1; digits < 3 && i+1 < n && body[i+1] >= '0' && body[i+1] <= '7'; digits++ {
				i++
				val = val*8 + int(body[i]-'0')
			}
			b := byte(val)
			if b == 0 {
				return dst
			}
			dst = append(dst, b)
		case 'x':
			val, digits := 0, 0
			for digits < 2 && i+1 < n {
				d, ok := hexDigitValue(body[i+1])
				if !ok {
					break
				}
				i++
				val = val*16 + d
				digits++
			}
			if digits == 0 {
				dst = append(dst, '\\', 'x')
				continue
			}
			b := byte(val)
			if b == 0 {
				return dst
			}
			dst = append(dst, b)
		case 'u', 'U':
			maxDigits := 4
			if c == 'U' {
				maxDigits = 8
			}
			var val uint32
			digits := 0
			for digits < maxDigits && i+1 < n {
				d, ok := hexDigitValue(body[i+1])
				if !ok {
					break
				}
				i++
				val = val*16 + uint32(d)
				digits++
			}
			if digits == 0 {
				dst = append(dst, '\\', c)
				continue
			}
			if val == 0 {
				return dst
			}
			dst = appendBashUTF8(dst, val)
		case 'c':
			if i+1 >= n {
				dst = append(dst, '\\', 'c')
				return dst
			}
			i++
			ch := body[i]
			if ch == '\\' && i+1 < n && body[i+1] == '\\' {
				i++
			}
			var ctrl byte
			if ch == '?' {
				ctrl = 0x7f
			} else {
				if ch >= 'a' && ch <= 'z' {
					ch -= 'a' - 'A'
				}
				ctrl = ch & 0x1f
			}
			if ctrl == 0 {
				return dst
			}
			dst = append(dst, ctrl)
		default:
			dst = append(dst, '\\', c)
		}
	}
	return dst
}

// parseHeredocDelim parses a POSIX/bash heredoc delimiter word (supporting '...', "...", $'...',
// $"...", empty quotes ”/"", and \ escapes) up to whitespace or a shell operator.
// quoted is true iff any quote or backslash escape appeared in the delimiter word (disabling
// parameter/command expansion inside the heredoc body).
func parseHeredocDelim(s string) (delim string, consumed int, quoted bool, ok bool) {
	var b strings.Builder
	n := len(s)
	i := 0
	sawQuote := false
	for i < n {
		c := s[i]
		switch c {
		case ' ', '\t', '\n', '\r', ';', '&', '|', '<', '>', '(', ')':
			if i == 0 || (b.Len() == 0 && !sawQuote) {
				return "", 0, false, false
			}
			return b.String(), i, sawQuote, true
		case '#':
			if b.Len() == 0 && !sawQuote {
				return "", 0, false, false
			}
			b.WriteByte('#')
			i++
		case '\'':
			end := strings.IndexByte(s[i+1:], '\'')
			if end < 0 {
				return "", 0, false, false
			}
			b.WriteString(s[i+1 : i+1+end])
			sawQuote = true
			i += end + 2
		case '"':
			j := i + 1
			closed := false
			for j < n {
				if s[j] == '\\' && j+1 < n {
					if next, ok := lineContEnd(s, j); ok {
						j = next
						continue
					}
					if strings.IndexByte("\"\\$`", s[j+1]) >= 0 {
						b.WriteByte(s[j+1])
						j += 2
						continue
					}
				}
				if s[j] == '"' {
					closed = true
					j++
					break
				}
				b.WriteByte(s[j])
				j++
			}
			if !closed {
				return "", 0, false, false
			}
			sawQuote = true
			i = j
		case '$':
			next := skipLineCont(s, i+1)
			switch {
			case next < n && s[next] == '\'':
				end, closed := scanANSICEnd(s, next+1)
				if !closed {
					return "", 0, false, false
				}
				b.Write(decodeANSICBytes(s[next+1:end], nil))
				sawQuote = true
				i = end + 1
			case next < n && s[next] == '"':
				// Bash $"..." locale quoting behaves like "..." in a heredoc delimiter.
				i = next
			default:
				b.WriteByte('$')
				i = next
			}
		case '\\':
			if next, ok := lineContEnd(s, i); ok {
				i = next
				continue
			}
			if i+1 >= n {
				return "", 0, false, false
			}
			b.WriteByte(s[i+1])
			sawQuote = true
			i += 2
		default:
			b.WriteByte(c)
			i++
		}
	}
	if i == 0 || (b.Len() == 0 && !sawQuote) {
		return "", 0, false, false
	}
	return b.String(), i, sawQuote, true
}

// skipHeredocs advances past all queued heredoc bodies starting after the newline at nlIdx,
// returning the index of the terminating newline of the last heredoc (or len(command) on EOF).
func skipHeredocs(command string, nlIdx int, heredocs *[]pendingHeredoc) int {
	n := len(command)
	pos := nlIdx
	for len(*heredocs) > 0 {
		if pos >= n {
			*heredocs = nil
			break
		}
		hd := (*heredocs)[0]
		*heredocs = (*heredocs)[1:]
		lineStart := pos + 1
		for {
			relEnd := strings.IndexByte(command[lineStart:], '\n')
			var line string
			var lineEnd int
			if relEnd < 0 {
				line = command[lineStart:]
				lineEnd = -1
			} else {
				lineEnd = lineStart + relEnd
				line = command[lineStart:lineEnd]
			}
			candidate := strings.TrimSuffix(line, "\r")
			if hd.stripTabs {
				candidate = strings.TrimLeft(candidate, "\t")
			}
			if candidate == hd.delim || lineEnd < 0 {
				if lineEnd < 0 {
					pos = n
				} else {
					pos = lineEnd
				}
				break
			}
			lineStart = lineEnd + 1
		}
	}
	return pos
}

// scanBacktickRaw returns the index immediately after the closing unescaped '`' of a backtick
// command substitution starting at s[openIdx], or len(s) if unclosed.
func scanBacktickRaw(s string, openIdx int) int {
	n := len(s)
	for j := openIdx + 1; j < n; j++ {
		if s[j] == '\\' && j+1 < n {
			j++
			continue
		}
		if s[j] == '`' {
			return j + 1
		}
	}
	return n
}

type shellScanKind uint8

const (
	shellScanDQuote   shellScanKind = iota // "..." or $"..."
	shellScanParam                         // ${...}
	shellScanParamSQ                       // '...' inside double-quoted "${...}"
	shellScanCmdSubst                      // $(...), <(...), >(...)
	shellScanSubshell                      // (...) inside $(...)
	shellScanArith                         // $((...))
	shellScanArithCmd                      // ((...)) inside $(...)
	shellScanBracket                       // $[...]
	shellScanDBracket                      // [[ ... ]] inside $(...)
	shellScanCase                          // case WORD in ... esac inside $(...)
)

type shellCasePhase uint8

const (
	casePhaseWord shellCasePhase = iota
	casePhaseIn
	casePhasePattern
	casePhaseBody
)

type shellScanPrefix uint8

const (
	scanPrefixNone           shellScanPrefix = iota
	scanPrefixTime                           // saw `time` at cmd start (allows -p, --, !)
	scanPrefixTimeAfterP                     // saw `time -p` (allows --, !)
	scanPrefixCoproc                         // saw `coproc` (allows optional NAME)
	scanPrefixCoprocInName                   // inside quoted `coproc "NAME"`
	scanPrefixFuncName                       // saw `function` (expects NAME)
	scanPrefixFuncAfterName                  // saw `function NAME` (allows optional () or compound cmd)
	scanPrefixAfterFirstWord                 // saw first unquoted word at cmd start (allows `()`)
)

type shellScanFrame struct {
	kind          shellScanKind
	cmdSubstIdx   int
	inDoubleQuote bool
	inlineParen   bool
	isForArith    bool
	atWordStart   bool
	atCmdStart    bool
	canCloseCase  bool
	prefixState   shellScanPrefix
	forHeader     uint8 // 0=none, 1=saw for/select, 2=saw loop variable
	nestDepth     int
	subStart      int // start index of active nested span inside outermost shellScanDQuote (for out)
	casePhase     shellCasePhase
	heredocs      []pendingHeredoc
}

func isShellKeywordBoundary(s string, idx int) bool {
	if idx >= len(s) {
		return true
	}
	switch s[idx] {
	case ' ', '\t', '\n', '\r', ';', '&', '|', '(', ')', '<', '>':
		return true
	default:
		return false
	}
}

func isShellScanCmdFrame(k shellScanKind) bool {
	return k == shellScanCmdSubst || k == shellScanSubshell || k == shellScanCase
}

func markShellScanWordPart(f *shellScanFrame) {
	f.atWordStart = false
	f.canCloseCase = false
	if f.prefixState == scanPrefixCoproc {
		f.prefixState = scanPrefixCoprocInName
		return
	}
	if f.prefixState == scanPrefixCoprocInName {
		return
	}
	f.prefixState = scanPrefixNone
	f.forHeader = 0
	if f.kind != shellScanCase || f.casePhase != casePhaseWord {
		f.atCmdStart = false
	}
}

// scanBalancedShellSpan iteratively scans a balanced bash double-quote, parameter expansion,
// command substitution, or arithmetic span starting at bodyStart (after the opening delimiter).
// When initial == shellScanDQuote and out != nil, outer double-quote escapes (\<LF>, \", \\, \$,
// \`) are decoded in a single O(N) pass while nested substitutions are copied verbatim once.
func scanBalancedShellSpan(command string, bodyStart int, initial shellScanKind, out *strings.Builder) (endIdx int, closed bool) {
	n := len(command)
	initCmdSubstIdx := -1
	if initial == shellScanCmdSubst {
		initCmdSubstIdx = 0
	}
	initFrame := shellScanFrame{
		kind:        initial,
		cmdSubstIdx: initCmdSubstIdx,
		atWordStart: true,
		atCmdStart:  true,
	}
	stack := []shellScanFrame{initFrame}

	pushFrame := func(f shellScanFrame) {
		switch {
		case f.kind == shellScanCmdSubst:
			f.cmdSubstIdx = len(stack)
		case len(stack) > 0:
			f.cmdSubstIdx = stack[len(stack)-1].cmdSubstIdx
		default:
			f.cmdSubstIdx = -1
		}
		stack = append(stack, f)
	}

	enclosingCmdSubst := func() *shellScanFrame {
		if len(stack) == 0 {
			return nil
		}
		if idx := stack[len(stack)-1].cmdSubstIdx; idx >= 0 && idx < len(stack) {
			return &stack[idx]
		}
		return nil
	}

	popAndFlushDQ := func(afterClose int) {
		stack = stack[:len(stack)-1]
		if out != nil && len(stack) == 1 && stack[0].kind == shellScanDQuote {
			out.WriteString(command[stack[0].subStart:afterClose])
		}
	}

	noteClosedValueInParent := func() {
		if len(stack) == 0 {
			return
		}
		parent := &stack[len(stack)-1]
		switch {
		case isShellScanCmdFrame(parent.kind):
			markShellScanWordPart(parent)
		case parent.kind == shellScanDBracket:
			parent.atWordStart = false
		}
	}

	j := bodyStart
	for j < n && len(stack) > 0 {
		top := &stack[len(stack)-1]
		c := command[j]
		switch top.kind {
		case shellScanDQuote:
			emitDQ := out != nil && len(stack) == 1
			switch c {
			case '\\':
				if next, ok := lineContEnd(command, j); ok {
					j = next
					continue
				}
				if j+1 < n {
					if emitDQ {
						if strings.IndexByte("\"\\$`", command[j+1]) >= 0 {
							out.WriteByte(command[j+1])
						} else {
							out.WriteByte('\\')
							out.WriteByte(command[j+1])
						}
					}
					j += 2
				} else {
					if emitDQ {
						out.WriteByte('\\')
					}
					j++
				}
			case '"':
				stack = stack[:len(stack)-1]
				j++
				noteClosedValueInParent()
			case '$':
				j1 := skipLineCont(command, j+1)
				switch {
				case j1 < n && command[j1] == '{':
					if emitDQ {
						stack[0].subStart = j
					}
					pushFrame(shellScanFrame{kind: shellScanParam, inDoubleQuote: true})
					j = j1 + 1
				case j1 < n && command[j1] == '(':
					if emitDQ {
						stack[0].subStart = j
					}
					if j2 := skipLineCont(command, j1+1); j2 < n && command[j2] == '(' {
						pushFrame(shellScanFrame{kind: shellScanArith, atWordStart: true, atCmdStart: true})
						j = j2 + 1
					} else {
						pushFrame(shellScanFrame{kind: shellScanCmdSubst, atWordStart: true, atCmdStart: true})
						j = j1 + 1
					}
				case j1 < n && command[j1] == '[':
					if emitDQ {
						stack[0].subStart = j
					}
					pushFrame(shellScanFrame{kind: shellScanBracket})
					j = j1 + 1
				default:
					if emitDQ {
						out.WriteByte('$')
					}
					j = j1
				}
			case '`':
				end := scanBacktickRaw(command, j)
				if emitDQ {
					out.WriteString(command[j:end])
				}
				j = end
			default:
				if emitDQ {
					out.WriteByte(c)
				}
				j++
			}
		case shellScanParam:
			switch c {
			case '\\':
				if next, ok := lineContEnd(command, j); ok {
					j = next
				} else if j+1 < n {
					j += 2
				} else {
					j++
				}
			case '}':
				j++
				popAndFlushDQ(j)
				noteClosedValueInParent()
			case '"':
				pushFrame(shellScanFrame{kind: shellScanDQuote})
				j++
			case '\'':
				if !top.inDoubleQuote {
					if end := strings.IndexByte(command[j+1:], '\''); end < 0 {
						j = n
					} else {
						j += end + 2
					}
				} else {
					pushFrame(shellScanFrame{kind: shellScanParamSQ})
					j++
				}
			case '$':
				j1 := skipLineCont(command, j+1)
				switch {
				case j1 < n && command[j1] == '{':
					inDQ := top.inDoubleQuote
					pushFrame(shellScanFrame{kind: shellScanParam, inDoubleQuote: inDQ})
					j = j1 + 1
				case j1 < n && command[j1] == '(':
					if j2 := skipLineCont(command, j1+1); j2 < n && command[j2] == '(' {
						pushFrame(shellScanFrame{kind: shellScanArith, atWordStart: true, atCmdStart: true})
						j = j2 + 1
					} else {
						pushFrame(shellScanFrame{kind: shellScanCmdSubst, atWordStart: true, atCmdStart: true})
						j = j1 + 1
					}
				case j1 < n && command[j1] == '[':
					pushFrame(shellScanFrame{kind: shellScanBracket})
					j = j1 + 1
				case j1 < n && command[j1] == '\'':
					if !top.inDoubleQuote {
						end, ok := scanANSICEnd(command, j1+1)
						if ok {
							j = end + 1
						} else {
							j = n
						}
					} else {
						// Inside double-quoted "${...}", bash lexes $'...' with single-quote nesting
						// that still protects '}' and balances nested $(...)/${...}.
						j = j1
					}
				case j1 < n && command[j1] == '"':
					pushFrame(shellScanFrame{kind: shellScanDQuote})
					j = j1 + 1
				default:
					j = j1
				}
			case '`':
				j = scanBacktickRaw(command, j)
			default:
				j++
			}
		case shellScanParamSQ:
			// Live GNU bash 5.2 does not expand $\<LF>(...) inside "${...:-'...'}": keep $ lookahead direct.
			switch {
			case c == '\\':
				if next, ok := lineContEnd(command, j); ok {
					j = next
				} else if j+1 < n && strings.IndexByte("\"\\$`", command[j+1]) >= 0 {
					j += 2
				} else {
					j++
				}
			case c == '\'':
				stack = stack[:len(stack)-1]
				j++
			case c == '$' && j+1 < n && command[j+1] == '{':
				pushFrame(shellScanFrame{kind: shellScanParam, inDoubleQuote: true})
				j += 2
			case c == '$' && j+1 < n && command[j+1] == '(':
				if j2 := skipLineCont(command, j+2); j2 < n && command[j2] == '(' {
					pushFrame(shellScanFrame{kind: shellScanArith, atWordStart: true, atCmdStart: true})
					j = j2 + 1
				} else {
					pushFrame(shellScanFrame{kind: shellScanCmdSubst, atWordStart: true, atCmdStart: true})
					j += 2
				}
			case c == '$' && j+1 < n && command[j+1] == '[':
				pushFrame(shellScanFrame{kind: shellScanBracket})
				j += 2
			case c == '`':
				j = scanBacktickRaw(command, j)
			default:
				j++
			}
		case shellScanBracket:
			switch c {
			case '\\':
				if next, ok := lineContEnd(command, j); ok {
					j = next
				} else if j+1 < n {
					j += 2
				} else {
					j++
				}
			case '[':
				top.nestDepth++
				j++
			case ']':
				if top.nestDepth > 0 {
					top.nestDepth--
					j++
				} else {
					j++
					popAndFlushDQ(j)
					noteClosedValueInParent()
				}
			case '\'':
				if end := strings.IndexByte(command[j+1:], '\''); end < 0 {
					j = n
				} else {
					j += end + 2
				}
			case '"':
				pushFrame(shellScanFrame{kind: shellScanDQuote})
				j++
			case '$':
				j1 := skipLineCont(command, j+1)
				switch {
				case j1 < n && command[j1] == '\'':
					end, ok := scanANSICEnd(command, j1+1)
					if ok {
						j = end + 1
					} else {
						j = n
					}
				case j1 < n && command[j1] == '"':
					pushFrame(shellScanFrame{kind: shellScanDQuote})
					j = j1 + 1
				case j1 < n && command[j1] == '{':
					pushFrame(shellScanFrame{kind: shellScanParam})
					j = j1 + 1
				case j1 < n && command[j1] == '(':
					if j2 := skipLineCont(command, j1+1); j2 < n && command[j2] == '(' {
						pushFrame(shellScanFrame{kind: shellScanArith, atWordStart: true, atCmdStart: true})
						j = j2 + 1
					} else {
						pushFrame(shellScanFrame{kind: shellScanCmdSubst, atWordStart: true, atCmdStart: true})
						j = j1 + 1
					}
				case j1 < n && command[j1] == '[':
					pushFrame(shellScanFrame{kind: shellScanBracket})
					j = j1 + 1
				default:
					j = j1
				}
			case '`':
				j = scanBacktickRaw(command, j)
			default:
				j++
			}
		case shellScanDBracket:
			switch {
			case c == '\\':
				if next, ok := lineContEnd(command, j); ok {
					j = next
					continue
				}
				top.atWordStart = false
				if j+1 < n {
					j += 2
				} else {
					j++
				}
			case c == '\'':
				if end := strings.IndexByte(command[j+1:], '\''); end < 0 {
					j = n
				} else {
					j += end + 2
				}
				top.atWordStart = false
			case c == '"':
				pushFrame(shellScanFrame{kind: shellScanDQuote})
				j++
			case c == '#' && top.atWordStart:
				if relEnd := strings.IndexByte(command[j:], '\n'); relEnd < 0 {
					j = n
				} else {
					j += relEnd
				}
			case c == '$':
				j1 := skipLineCont(command, j+1)
				switch {
				case j1 < n && command[j1] == '\'':
					if end, ok := scanANSICEnd(command, j1+1); ok {
						j = end + 1
					} else {
						j = n
					}
					top.atWordStart = false
				case j1 < n && command[j1] == '"':
					pushFrame(shellScanFrame{kind: shellScanDQuote})
					j = j1 + 1
				case j1 < n && command[j1] == '{':
					pushFrame(shellScanFrame{kind: shellScanParam})
					j = j1 + 1
				case j1 < n && command[j1] == '(':
					if j2 := skipLineCont(command, j1+1); j2 < n && command[j2] == '(' {
						pushFrame(shellScanFrame{kind: shellScanArith, atWordStart: true, atCmdStart: true})
						j = j2 + 1
					} else {
						pushFrame(shellScanFrame{kind: shellScanCmdSubst, atWordStart: true, atCmdStart: true})
						j = j1 + 1
					}
				case j1 < n && command[j1] == '[':
					pushFrame(shellScanFrame{kind: shellScanBracket})
					j = j1 + 1
				default:
					top.atWordStart = false
					j = j1
				}
			case c == '`':
				j = scanBacktickRaw(command, j)
				top.atWordStart = false
			case c == '(':
				top.nestDepth++
				top.atWordStart = true
				j++
			case c == ')':
				if top.nestDepth > 0 {
					top.nestDepth--
				}
				top.atWordStart = true
				j++
			case c == '\n':
				top.atWordStart = true
				if cs := enclosingCmdSubst(); cs != nil && len(cs.heredocs) > 0 {
					pos := skipHeredocs(command, j, &cs.heredocs)
					if pos < n {
						j = pos + 1
					} else {
						j = n
					}
				} else {
					j++
				}
			case c == ' ' || c == '\t' || c == '\r' || c == '&' || c == '|' || c == ';' || c == '<' || c == '>':
				top.atWordStart = true
				j++
			case c == ']' && top.atWordStart:
				if j1 := skipLineCont(command, j+1); j1 < n && command[j1] == ']' {
					j2 := skipLineCont(command, j1+1)
					if isShellKeywordBoundary(command, j2) {
						stack = stack[:len(stack)-1]
						j = j1 + 1
						if len(stack) > 0 && isShellScanCmdFrame(stack[len(stack)-1].kind) {
							parent := &stack[len(stack)-1]
							parent.atWordStart = false
							parent.atCmdStart = false
							parent.canCloseCase = true
							parent.prefixState = scanPrefixNone
							parent.forHeader = 0
						}
						continue
					}
				}
				top.atWordStart = false
				j++
			default:
				top.atWordStart = false
				j++
			}
		case shellScanArith, shellScanArithCmd:
			switch {
			case c == '\\':
				if next, ok := lineContEnd(command, j); ok {
					j = next
					continue
				}
				top.atWordStart = false
				top.atCmdStart = false
				if j+1 < n {
					j += 2
				} else {
					j++
				}
			case c == '\'':
				if end := strings.IndexByte(command[j+1:], '\''); end < 0 {
					j = n
				} else {
					j += end + 2
				}
				top.atWordStart = false
				top.atCmdStart = false
			case c == '"':
				top.atWordStart = false
				top.atCmdStart = false
				pushFrame(shellScanFrame{kind: shellScanDQuote})
				j++
			case c == '$':
				j1 := skipLineCont(command, j+1)
				top.atWordStart = false
				top.atCmdStart = false
				switch {
				case j1 < n && command[j1] == '\'':
					end, ok := scanANSICEnd(command, j1+1)
					if ok {
						j = end + 1
					} else {
						j = n
					}
				case j1 < n && command[j1] == '"':
					pushFrame(shellScanFrame{kind: shellScanDQuote})
					j = j1 + 1
				case j1 < n && command[j1] == '{':
					pushFrame(shellScanFrame{kind: shellScanParam})
					j = j1 + 1
				case j1 < n && command[j1] == '(':
					if j2 := skipLineCont(command, j1+1); j2 < n && command[j2] == '(' {
						pushFrame(shellScanFrame{kind: shellScanArith, atWordStart: true, atCmdStart: true})
						j = j2 + 1
					} else {
						pushFrame(shellScanFrame{kind: shellScanCmdSubst, atWordStart: true, atCmdStart: true})
						j = j1 + 1
					}
				case j1 < n && command[j1] == '[':
					pushFrame(shellScanFrame{kind: shellScanBracket})
					j = j1 + 1
				default:
					j = j1
				}
			case c == '`':
				j = scanBacktickRaw(command, j)
				top.atWordStart = false
				top.atCmdStart = false
			case c == '(':
				top.nestDepth++
				top.atWordStart = true
				top.atCmdStart = true
				j++
			case c == ')':
				switch {
				case top.nestDepth > 0:
					top.nestDepth--
					top.atWordStart = true
					top.atCmdStart = false
					j++
				case top.kind == shellScanArith:
					if j1 := skipLineCont(command, j+1); j1 < n && command[j1] == ')' {
						j = j1 + 1
						popAndFlushDQ(j)
						noteClosedValueInParent()
					} else {
						// Zero-rewind fallback: $(( ... ); ...) is $( ( ... ); ...).
						top.kind = shellScanCmdSubst
						top.cmdSubstIdx = len(stack) - 1
						top.isForArith = false
						top.atWordStart = true
						top.atCmdStart = false
						top.canCloseCase = true
						top.prefixState = scanPrefixNone
						top.forHeader = 0
						j++
					}
				case j+1 < n && command[j+1] == ')':
					stack = stack[:len(stack)-1]
					j += 2
					if len(stack) > 0 && isShellScanCmdFrame(stack[len(stack)-1].kind) {
						parent := &stack[len(stack)-1]
						parent.atWordStart = true
						parent.atCmdStart = false
						parent.canCloseCase = true
						parent.prefixState = scanPrefixNone
						parent.forHeader = 0
					}
				default:
					// Zero-rewind fallback: (( ... ); ...) is ( ( ... ); ...).
					top.kind = shellScanSubshell
					top.isForArith = false
					top.atWordStart = true
					top.atCmdStart = false
					top.canCloseCase = true
					top.prefixState = scanPrefixNone
					top.forHeader = 0
					j++
				}
			case c == ';' && !top.isForArith && top.nestDepth == 0:
				// Unquoted ';' at depth 0 is never valid in non-for arithmetic; split in-place
				// into two nested frames so inner `case ... esac` parses without backtracking.
				outerKind := shellScanSubshell
				outerCmdSubstIdx := top.cmdSubstIdx
				if top.kind == shellScanArith {
					outerKind = shellScanCmdSubst
					outerCmdSubstIdx = len(stack) - 1
				}
				*top = shellScanFrame{kind: outerKind, cmdSubstIdx: outerCmdSubstIdx, atWordStart: true, atCmdStart: true}
				pushFrame(shellScanFrame{kind: shellScanSubshell, atWordStart: true, atCmdStart: true})
				continue
			case c == '\n':
				top.atWordStart = true
				top.atCmdStart = true
				if cs := enclosingCmdSubst(); cs != nil && len(cs.heredocs) > 0 {
					pos := skipHeredocs(command, j, &cs.heredocs)
					if pos < n {
						j = pos + 1
					} else {
						j = n
					}
				} else {
					j++
				}
			case c == '&' || c == '|':
				j1 := skipLineCont(command, j+1)
				if j1 < n && command[j1] == c {
					j = j1 + 1
				} else {
					j = j1
				}
				top.atWordStart = true
				top.atCmdStart = true
			case c == ' ' || c == '\t' || c == '\r':
				top.atWordStart = true
				j++
			default:
				if top.atWordStart && top.atCmdStart && !top.isForArith && top.nestDepth == 0 && c == 'c' {
					var kw [4]byte
					kwLen := 0
					k := j
					for k < n && kwLen < len(kw) {
						if next, ok := lineContEnd(command, k); ok {
							k = next
							continue
						}
						kw[kwLen] = command[k]
						kwLen++
						k++
					}
					k = skipLineCont(command, k)
					if kwLen == 4 && string(kw[:]) == "case" &&
						k < n && (command[k] == ' ' || command[k] == '\t' || command[k] == '\n' || command[k] == '\r') {
						if next := skipSpacesAndLineCont(command, k); next < n && strings.IndexByte("=+-*/%<>&|^?:,)[];", command[next]) < 0 {
							outerKind := shellScanSubshell
							outerCmdSubstIdx := top.cmdSubstIdx
							if top.kind == shellScanArith {
								outerKind = shellScanCmdSubst
								outerCmdSubstIdx = len(stack) - 1
							}
							*top = shellScanFrame{kind: outerKind, cmdSubstIdx: outerCmdSubstIdx, atWordStart: true, atCmdStart: true}
							pushFrame(shellScanFrame{kind: shellScanSubshell, atWordStart: true, atCmdStart: true})
							continue
						}
					}
				}
				top.atWordStart = false
				top.atCmdStart = false
				j++
			}
		default: // shellScanCmdSubst, shellScanSubshell, shellScanCase
			switch {
			case c == '\\':
				if next, ok := lineContEnd(command, j); ok {
					j = next
					continue
				}
				markShellScanWordPart(top)
				if j+1 < n {
					j += 2
				} else {
					j++
				}
			case c == '\'':
				if end := strings.IndexByte(command[j+1:], '\''); end < 0 {
					j = n
				} else {
					j += end + 2
				}
				markShellScanWordPart(top)
			case c == '"':
				pushFrame(shellScanFrame{kind: shellScanDQuote})
				j++
			case c == '$':
				j1 := skipLineCont(command, j+1)
				switch {
				case j1 < n && command[j1] == '\'':
					end, ok := scanANSICEnd(command, j1+1)
					if ok {
						j = end + 1
					} else {
						j = n
					}
					markShellScanWordPart(top)
				case j1 < n && command[j1] == '"':
					pushFrame(shellScanFrame{kind: shellScanDQuote})
					j = j1 + 1
				case j1 < n && command[j1] == '{':
					pushFrame(shellScanFrame{kind: shellScanParam})
					j = j1 + 1
				case j1 < n && command[j1] == '(':
					if j2 := skipLineCont(command, j1+1); j2 < n && command[j2] == '(' {
						pushFrame(shellScanFrame{kind: shellScanArith, atWordStart: true, atCmdStart: true})
						j = j2 + 1
					} else {
						pushFrame(shellScanFrame{kind: shellScanCmdSubst, atWordStart: true, atCmdStart: true})
						j = j1 + 1
					}
				case j1 < n && command[j1] == '[':
					pushFrame(shellScanFrame{kind: shellScanBracket})
					j = j1 + 1
				default:
					markShellScanWordPart(top)
					j = j1
				}
			case c == '`':
				j = scanBacktickRaw(command, j)
				markShellScanWordPart(top)
			case c == '#' && top.atWordStart:
				if relEnd := strings.IndexByte(command[j:], '\n'); relEnd < 0 {
					j = n
				} else {
					j += relEnd
				}
			case c == '\n':
				if top.kind == shellScanCase && top.casePhase == casePhaseWord && !top.atWordStart {
					top.casePhase = casePhaseIn
				}
				top.atWordStart = true
				top.canCloseCase = false
				top.prefixState = scanPrefixNone
				top.forHeader = 0
				if top.kind != shellScanCase || top.casePhase == casePhaseBody {
					top.atCmdStart = true
				}
				if cs := enclosingCmdSubst(); cs != nil && len(cs.heredocs) > 0 {
					pos := skipHeredocs(command, j, &cs.heredocs)
					if pos < n {
						j = pos + 1
					} else {
						j = n
					}
				} else {
					j++
				}
			case c == ' ' || c == '\t' || c == '\r':
				if top.kind == shellScanCase && top.casePhase == casePhaseWord && !top.atWordStart {
					top.casePhase = casePhaseIn
				}
				if top.prefixState == scanPrefixCoprocInName {
					top.prefixState = scanPrefixNone
					top.atCmdStart = true
				}
				top.atWordStart = true
				j++
			case c == '<':
				j1 := skipLineCont(command, j+1)
				switch {
				case j1 < n && command[j1] == '(':
					pushFrame(shellScanFrame{kind: shellScanCmdSubst, atWordStart: true, atCmdStart: true})
					j = j1 + 1
				case j1 < n && command[j1] == '<':
					j2 := skipLineCont(command, j1+1)
					if j2 < n && command[j2] == '<' {
						j = j2 + 1
					} else {
						k := j2
						stripTabs := false
						if k < n && command[k] == '-' {
							stripTabs = true
							k++
						}
						k = skipSpacesAndLineCont(command, k)
						if delim, consumed, _, ok := parseHeredocDelim(command[k:]); ok {
							if cs := enclosingCmdSubst(); cs != nil {
								cs.heredocs = append(cs.heredocs, pendingHeredoc{delim: delim, stripTabs: stripTabs})
							}
							j = k + consumed
						} else {
							j = j2
						}
					}
					top.atWordStart = true
					top.canCloseCase = false
					top.prefixState = scanPrefixNone
					top.forHeader = 0
				default:
					top.atWordStart = true
					top.canCloseCase = false
					top.prefixState = scanPrefixNone
					top.forHeader = 0
					j = j1
				}
			case c == '>':
				j1 := skipLineCont(command, j+1)
				if j1 < n && command[j1] == '(' {
					pushFrame(shellScanFrame{kind: shellScanCmdSubst, atWordStart: true, atCmdStart: true})
					j = j1 + 1
				} else {
					top.atWordStart = true
					top.canCloseCase = false
					top.prefixState = scanPrefixNone
					top.forHeader = 0
					j = j1
				}
			case c == ';':
				j1 := skipLineCont(command, j+1)
				if top.kind == shellScanCase && top.casePhase == casePhaseBody {
					switch {
					case j1 < n && command[j1] == ';':
						top.casePhase = casePhasePattern
						if j2 := skipLineCont(command, j1+1); j2 < n && command[j2] == '&' {
							j = j2 + 1
						} else {
							j = j2
						}
					case j1 < n && command[j1] == '&':
						top.casePhase = casePhasePattern
						j = j1 + 1
					default:
						j = j1
					}
				} else {
					j = j1
				}
				top.atWordStart = true
				top.atCmdStart = true
				top.canCloseCase = false
				top.prefixState = scanPrefixNone
				top.forHeader = 0
			case c == '|' || c == '&':
				j1 := skipLineCont(command, j+1)
				if j1 < n && ((c == '&' && command[j1] == '&') || (c == '|' && (command[j1] == '|' || command[j1] == '&'))) {
					j = j1 + 1
				} else {
					j = j1
				}
				top.atWordStart = true
				top.canCloseCase = false
				top.prefixState = scanPrefixNone
				top.forHeader = 0
				if top.kind != shellScanCase || top.casePhase == casePhaseBody {
					top.atCmdStart = true
				}
			case c == '(':
				if top.kind == shellScanCase && top.casePhase == casePhasePattern && top.atWordStart && top.atCmdStart {
					top.atCmdStart = false
					j++
					continue
				}
				if top.atWordStart && (top.prefixState == scanPrefixAfterFirstWord || top.prefixState == scanPrefixFuncAfterName) {
					if rp := skipSpacesAndLineCont(command, j+1); rp < n && command[rp] == ')' {
						top.atWordStart = true
						top.atCmdStart = true
						top.canCloseCase = false
						top.prefixState = scanPrefixNone
						top.forHeader = 0
						j = rp + 1
						continue
					}
				}
				if top.atWordStart {
					wasFor := top.forHeader == 1
					top.canCloseCase = false
					top.prefixState = scanPrefixNone
					top.forHeader = 0
					if j1 := skipLineCont(command, j+1); j1 < n && command[j1] == '(' {
						pushFrame(shellScanFrame{kind: shellScanArithCmd, isForArith: wasFor, atWordStart: true, atCmdStart: true})
						j = j1 + 1
					} else {
						pushFrame(shellScanFrame{kind: shellScanSubshell, inlineParen: false, atWordStart: true, atCmdStart: true})
						j = j1
					}
				} else {
					top.canCloseCase = false
					top.prefixState = scanPrefixNone
					top.forHeader = 0
					pushFrame(shellScanFrame{kind: shellScanSubshell, inlineParen: true, atWordStart: true, atCmdStart: true})
					j++
				}
			case c == ')':
				switch top.kind {
				case shellScanCase:
					if top.casePhase == casePhaseWord || top.casePhase == casePhaseIn {
						// Malformed case missing "in": pop without consuming ')' so parent handles it.
						stack = stack[:len(stack)-1]
						continue
					}
					if top.casePhase == casePhasePattern {
						top.casePhase = casePhaseBody
						top.atWordStart = true
						top.atCmdStart = true
						top.canCloseCase = false
						top.prefixState = scanPrefixNone
						top.forHeader = 0
					}
					j++
				case shellScanCmdSubst:
					j++
					popAndFlushDQ(j)
					noteClosedValueInParent()
				case shellScanSubshell:
					inline := top.inlineParen
					stack = stack[:len(stack)-1]
					j++
					if len(stack) > 0 && isShellScanCmdFrame(stack[len(stack)-1].kind) {
						parent := &stack[len(stack)-1]
						if inline {
							markShellScanWordPart(parent)
						} else {
							parent.atWordStart = true
							parent.atCmdStart = false
							parent.canCloseCase = true
							parent.prefixState = scanPrefixNone
							parent.forHeader = 0
						}
					}
				}
			default:
				if top.atWordStart {
					var kwBuf [16]byte
					kwLen := 0
					kwOverflow := false
					k := j
					for k < n {
						if next, ok := lineContEnd(command, k); ok {
							k = next
							continue
						}
						switch command[k] {
						case ' ', '\t', '\n', '\r', ';', '&', '|', '(', ')', '<', '>', '\'', '"', '\\', '$', '`':
							goto wordDone
						}
						if kwLen < len(kwBuf) {
							kwBuf[kwLen] = command[k]
							kwLen++
						} else {
							kwOverflow = true
						}
						k++
					}
				wordDone:
					inNormalBody := top.kind != shellScanCase || top.casePhase == casePhaseBody
					if k > j && isShellKeywordBoundary(command, k) {
						// `function NAME` or `function NAME()` (name can exceed 16 bytes).
						if inNormalBody && top.prefixState == scanPrefixFuncName {
							if k < n && command[k] == '(' {
								if rp := skipSpacesAndLineCont(command, k+1); rp < n && command[rp] == ')' {
									top.atWordStart = true
									top.atCmdStart = true
									top.canCloseCase = false
									top.prefixState = scanPrefixNone
									top.forHeader = 0
									j = rp + 1
									continue
								}
							}
							top.atWordStart = false
							top.atCmdStart = true
							top.canCloseCase = false
							top.prefixState = scanPrefixFuncAfterName
							top.forHeader = 0
							j = k
							continue
						}
						// Loop variable after `for` / `select` (`for VAR do` / `select VAR do`).
						if inNormalBody && top.forHeader == 1 {
							top.atWordStart = false
							top.atCmdStart = false
							top.canCloseCase = false
							top.prefixState = scanPrefixNone
							top.forHeader = 2
							j = k
							continue
						}
						if !kwOverflow && kwLen > 0 {
							w := string(kwBuf[:kwLen])
							switch {
							case w == "case" && top.atCmdStart && inNormalBody &&
								k < n && (command[k] == ' ' || command[k] == '\t' || command[k] == '\n' || command[k] == '\r'):
								top.atCmdStart = false
								top.canCloseCase = false
								top.prefixState = scanPrefixNone
								top.forHeader = 0
								pushFrame(shellScanFrame{kind: shellScanCase, atWordStart: true, atCmdStart: false, casePhase: casePhaseWord})
								j = k
								continue
							case w == "in" && top.kind == shellScanCase && top.casePhase == casePhaseIn:
								top.casePhase = casePhasePattern
								top.atWordStart = true
								top.atCmdStart = true
								top.canCloseCase = false
								top.prefixState = scanPrefixNone
								top.forHeader = 0
								j = k
								continue
							case w == "esac" && top.kind == shellScanCase &&
								((top.casePhase == casePhasePattern && top.atCmdStart) || (top.casePhase == casePhaseBody && (top.atCmdStart || top.canCloseCase))):
								stack = stack[:len(stack)-1]
								j = k
								if len(stack) > 0 && isShellScanCmdFrame(stack[len(stack)-1].kind) {
									parent := &stack[len(stack)-1]
									parent.atWordStart = false
									parent.atCmdStart = false
									parent.canCloseCase = true
									parent.prefixState = scanPrefixNone
									parent.forHeader = 0
								}
								continue
							case w == "[[" && top.atCmdStart && inNormalBody &&
								k < n && (command[k] == ' ' || command[k] == '\t' || command[k] == '\n' || command[k] == '\r' || command[k] == '('):
								top.atCmdStart = false
								top.canCloseCase = false
								top.prefixState = scanPrefixNone
								top.forHeader = 0
								pushFrame(shellScanFrame{kind: shellScanDBracket, atWordStart: true})
								j = k
								continue
							case w == "for" && top.atCmdStart && inNormalBody:
								if k < n && command[k] == '(' {
									if j1 := skipLineCont(command, k+1); j1 < n && command[j1] == '(' {
										top.atCmdStart = false
										top.canCloseCase = false
										top.prefixState = scanPrefixNone
										top.forHeader = 0
										pushFrame(shellScanFrame{kind: shellScanArithCmd, isForArith: true, atWordStart: true, atCmdStart: true})
										j = j1 + 1
										continue
									}
								}
								top.atWordStart = false
								top.atCmdStart = false
								top.canCloseCase = false
								top.prefixState = scanPrefixNone
								top.forHeader = 1
								j = k
								continue
							case w == "select" && top.atCmdStart && inNormalBody:
								top.atWordStart = false
								top.atCmdStart = false
								top.canCloseCase = false
								top.prefixState = scanPrefixNone
								top.forHeader = 1
								j = k
								continue
							case w == "time" && top.atCmdStart && inNormalBody:
								top.atWordStart = false
								top.atCmdStart = true
								top.canCloseCase = false
								top.prefixState = scanPrefixTime
								top.forHeader = 0
								j = k
								continue
							case w == "-p" && top.atCmdStart && inNormalBody && top.prefixState == scanPrefixTime:
								top.atWordStart = false
								top.atCmdStart = true
								top.canCloseCase = false
								top.prefixState = scanPrefixTimeAfterP
								top.forHeader = 0
								j = k
								continue
							case w == "--" && top.atCmdStart && inNormalBody && (top.prefixState == scanPrefixTime || top.prefixState == scanPrefixTimeAfterP):
								top.atWordStart = false
								top.atCmdStart = true
								top.canCloseCase = false
								top.prefixState = scanPrefixNone
								top.forHeader = 0
								j = k
								continue
							case w == "coproc" && top.atCmdStart && inNormalBody:
								top.atWordStart = false
								top.atCmdStart = true
								top.canCloseCase = false
								top.prefixState = scanPrefixCoproc
								top.forHeader = 0
								j = k
								continue
							case w == "function" && top.atCmdStart && inNormalBody:
								top.atWordStart = false
								top.atCmdStart = false
								top.canCloseCase = false
								top.prefixState = scanPrefixFuncName
								top.forHeader = 0
								j = k
								continue
							case (top.atCmdStart || top.canCloseCase || top.forHeader == 2) && inNormalBody && (w == "do" || w == "{"):
								top.atWordStart = false
								top.atCmdStart = true
								top.canCloseCase = false
								top.prefixState = scanPrefixNone
								top.forHeader = 0
								j = k
								continue
							case (top.atCmdStart || top.canCloseCase) && inNormalBody && (w == "then" || w == "elif" || w == "else"):
								top.atWordStart = false
								top.atCmdStart = true
								top.canCloseCase = false
								top.prefixState = scanPrefixNone
								top.forHeader = 0
								j = k
								continue
							case top.atCmdStart && inNormalBody && (w == "if" || w == "while" || w == "until" || w == "!"):
								top.atWordStart = false
								top.atCmdStart = true
								top.canCloseCase = false
								top.prefixState = scanPrefixNone
								top.forHeader = 0
								j = k
								continue
							case (top.atCmdStart || top.canCloseCase) && inNormalBody && (w == "}" || w == "fi" || w == "done"):
								top.atWordStart = false
								top.atCmdStart = false
								top.canCloseCase = true
								top.prefixState = scanPrefixNone
								top.forHeader = 0
								j = k
								continue
							}
						}
						// `coproc NAME` (name can exceed 16 bytes).
						if top.atCmdStart && inNormalBody && top.prefixState == scanPrefixCoproc {
							top.atWordStart = false
							top.atCmdStart = true
							top.canCloseCase = false
							top.prefixState = scanPrefixNone
							top.forHeader = 0
							j = k
							continue
						}
						// POSIX function header `NAME()` (excluding env assignments like `a=()`).
						if top.atCmdStart && inNormalBody && k < n && command[k] == '(' && !envAssignRE.MatchString(command[j:k]) {
							if rp := skipSpacesAndLineCont(command, k+1); rp < n && command[rp] == ')' {
								top.atWordStart = true
								top.atCmdStart = true
								top.canCloseCase = false
								top.prefixState = scanPrefixNone
								top.forHeader = 0
								j = rp + 1
								continue
							}
						}
						// First unquoted word at cmd start (could be `NAME ()` with space before `()`).
						if top.atCmdStart && inNormalBody && !envAssignRE.MatchString(command[j:k]) {
							top.atWordStart = false
							top.atCmdStart = false
							top.canCloseCase = false
							top.prefixState = scanPrefixAfterFirstWord
							top.forHeader = 0
							j = k
							continue
						}
					}
					markShellScanWordPart(top)
					if k > j {
						j = k
					} else {
						j++
					}
				} else {
					markShellScanWordPart(top)
					j++
				}
			}
		}
	}
	if out != nil && len(stack) > 1 && stack[0].kind == shellScanDQuote {
		out.WriteString(command[stack[0].subStart:j])
	}
	return j, len(stack) == 0
}

type redirectMode uint8

const (
	redirNone       redirectMode = iota
	redirWrite                   // >, >|, &>, 1<> -> append target to segment.Redirects
	redirWriteOrDup              // >& (no FD or FD 1) -> append unless matches fdDupTargetRE
	redirDiscard                 // >>, &>>, <, <&, bare <>, <<<, other-FD >& -> consume target word only
)

type parenFrameKind uint8

const (
	parenSubshell   parenFrameKind = iota // bare '(' outside arithmetic
	parenArithCmd                         // optimistic '((' (at most 1 on stack; arithDepth <= 1)
	parenArithGroup                       // '(' inside active parenArithCmd
	parenInline                           // mid-word '(' outside arithmetic, e.g. a=(1 2), f()
)

type parenFrame struct {
	kind               parenFrameKind
	savedPipelinesLen  int
	savedPipelineLen   int
	savedWordsLen      int
	savedRedirectsLen  int
	savedHeredoc       bool
	savedInputRedirect bool
	savedRedir         redirectMode
}

// ParseShellSegments splits a shell command into pipelines of segments at the top level in a
// single O(N) zero-backtracking pass, skipping heredoc bodies and comments, and unescaping words.
func ParseShellSegments(command string) [][]ShellSegment {
	var pipelines [][]ShellSegment
	var pipeline []ShellSegment
	segment := ShellSegment{}
	var word strings.Builder
	inWord := false
	wordQuoted := false
	justClosedInlineParen := false
	hadNamedFD := false
	redir := redirNone
	var heredocs []pendingHeredoc
	var parenStack []parenFrame
	arithDepth := 0

	endWord := func() {
		if !inWord {
			return
		}
		w := word.String()
		switch redir {
		case redirNone:
			segment.Words = append(segment.Words, w)
		case redirWrite:
			segment.Redirects = append(segment.Redirects, w)
		case redirWriteOrDup:
			if !fdDupTargetRE.MatchString(w) {
				segment.Redirects = append(segment.Redirects, w)
			}
		case redirDiscard:
			// Consumed as append/input/here-string/fd-dup target.
		}
		redir = redirNone
		word.Reset()
		inWord = false
		wordQuoted = false
	}

	// consumeFDPrefix discards an unquoted all-digit FD prefix immediately before a redirection
	// operator (only when no earlier redirect awaits its target word, so `>1>out.txt` and
	// `>&1>out.txt` keep `1` as the first redirect's target).
	consumeFDPrefix := func() (string, bool) {
		if redir == redirNone && inWord && !wordQuoted && digitsOnlyRE.MatchString(word.String()) {
			fd := word.String()
			word.Reset()
			inWord = false
			wordQuoted = false
			return fd, true
		}
		endWord()
		return "", false
	}

	endSegment := func() {
		endWord()
		redir = redirNone
		pipeline = append(pipeline, segment)
		segment = ShellSegment{}
	}

	endPipeline := func() {
		endSegment()
		pipelines = append(pipelines, pipeline)
		pipeline = nil
	}

	n := len(command)
	for i := 0; i < n; i++ {
		prevClosedInlineParen := justClosedInlineParen
		justClosedInlineParen = false
		prevNamedFD := hadNamedFD
		hadNamedFD = false

		c := command[i]
		switch {
		case c == '\'':
			end := strings.IndexByte(command[i+1:], '\'')
			if end < 0 {
				word.WriteString(command[i+1:])
				inWord = true
				wordQuoted = true
				i = n
			} else {
				word.WriteString(command[i+1 : i+1+end])
				inWord = true
				wordQuoted = true
				i = i + 1 + end
			}
		case c == '"':
			end, closed := scanBalancedShellSpan(command, i+1, shellScanDQuote, &word)
			inWord = true
			wordQuoted = true
			if closed {
				i = end - 1
			} else {
				i = n
			}
		case c == '\\':
			if next, ok := lineContEnd(command, i); ok {
				justClosedInlineParen = prevClosedInlineParen
				hadNamedFD = prevNamedFD
				i = next - 1
				continue
			}
			if i+1 < n {
				word.WriteByte(command[i+1])
				i++
			}
			inWord = true
			wordQuoted = true
		case c == '\n':
			endPipeline()
			i = skipHeredocs(command, i, &heredocs)
		case c == '#' && !inWord && !prevClosedInlineParen && arithDepth == 0:
			relEnd := strings.IndexByte(command[i:], '\n')
			if relEnd < 0 {
				i = n - 1
			} else {
				i = i + relEnd - 1
			}
		case c == ';':
			endPipeline()
		case c == '&':
			j1 := skipLineCont(command, i+1)
			switch {
			case j1 < n && command[j1] == '&':
				endPipeline()
				i = j1
			case j1 < n && command[j1] == '>':
				endWord()
				if j2 := skipLineCont(command, j1+1); j2 < n && command[j2] == '>' {
					redir = redirDiscard
					i = j2
				} else {
					redir = redirWrite
					i = j1
				}
			default:
				endPipeline()
			}
		case c == '|':
			j1 := skipLineCont(command, i+1)
			switch {
			case j1 < n && command[j1] == '|':
				endPipeline()
				i = j1
			case j1 < n && command[j1] == '&':
				endSegment()
				i = j1
			default:
				endSegment()
			}
		case c == '<':
			j1 := skipLineCont(command, i+1)
			switch {
			case arithDepth == 0 && j1 < n && command[j1] == '(':
				end, _ := scanBalancedShellSpan(command, j1+1, shellScanCmdSubst, nil)
				word.WriteString(command[i:end])
				inWord = true
				wordQuoted = true
				i = end - 1
			case j1 < n && command[j1] == '<':
				if j2 := skipLineCont(command, j1+1); j2 < n && command[j2] == '<' {
					consumeFDPrefix()
					segment.Heredoc = true
					redir = redirDiscard
					i = j2
					continue
				}
				if arithDepth > 0 {
					// Inside tentative (( ... )), '<<' is bitshift, never a heredoc.
					endWord()
					i = j1
					continue
				}
				consumeFDPrefix()
				k := skipLineCont(command, j1+1)
				stripTabs := false
				if k < n && command[k] == '-' {
					stripTabs = true
					k++
				}
				k = skipSpacesAndLineCont(command, k)
				if delim, consumed, _, ok := parseHeredocDelim(command[k:]); ok {
					heredocs = append(heredocs, pendingHeredoc{delim: delim, stripTabs: stripTabs})
					segment.Heredoc = true
					i = k + consumed - 1
				} else {
					i = j1
				}
			case j1 < n && command[j1] == '>':
				fd, hasFD := consumeFDPrefix()
				if !prevNamedFD && hasFD && fd == "1" {
					redir = redirWrite
				} else {
					redir = redirDiscard
					segment.inputRedirect = true
				}
				i = j1
			case j1 < n && command[j1] == '&':
				consumeFDPrefix()
				redir = redirDiscard
				segment.inputRedirect = true
				i = j1
			default:
				consumeFDPrefix()
				redir = redirDiscard
				segment.inputRedirect = true
			}
		case c == '>':
			j1 := skipLineCont(command, i+1)
			if arithDepth == 0 && j1 < n && command[j1] == '(' {
				end, _ := scanBalancedShellSpan(command, j1+1, shellScanCmdSubst, nil)
				if redir != redirNone {
					redir = redirNone
					justClosedInlineParen = true
				} else {
					word.WriteString(command[i:end])
					inWord = true
					wordQuoted = true
				}
				i = end - 1
				continue
			}
			fd, hasFD := consumeFDPrefix()
			switch {
			case j1 < n && command[j1] == '&':
				if prevNamedFD || (hasFD && fd != "1") {
					redir = redirDiscard
				} else {
					redir = redirWriteOrDup
				}
				i = j1
			case j1 < n && command[j1] == '>':
				redir = redirDiscard
				i = j1
			case j1 < n && command[j1] == '|':
				redir = redirWrite
				i = j1
			default:
				redir = redirWrite
			}
		case c == '$':
			j1 := skipLineCont(command, i+1)
			switch {
			case j1 < n && command[j1] == '\'':
				end, closed := scanANSICEnd(command, j1+1)
				word.Write(decodeANSICBytes(command[j1+1:end], nil))
				inWord = true
				wordQuoted = true
				if closed {
					i = end
				} else {
					i = n
				}
			case j1 < n && command[j1] == '"':
				end, closed := scanBalancedShellSpan(command, j1+1, shellScanDQuote, &word)
				inWord = true
				wordQuoted = true
				if closed {
					i = end - 1
				} else {
					i = n
				}
			case j1 < n && command[j1] == '{':
				// Keep ${...} parameter expansions intact as part of the current word instead of splitting on '{' and '}'.
				end, _ := scanBalancedShellSpan(command, j1+1, shellScanParam, nil)
				word.WriteString(command[i:end])
				inWord = true
				wordQuoted = true
				i = end - 1
			case j1 < n && command[j1] == '(':
				var end int
				if j2 := skipLineCont(command, j1+1); j2 < n && command[j2] == '(' {
					end, _ = scanBalancedShellSpan(command, j2+1, shellScanArith, nil)
				} else {
					end, _ = scanBalancedShellSpan(command, j1+1, shellScanCmdSubst, nil)
				}
				word.WriteString(command[i:end])
				inWord = true
				wordQuoted = true
				i = end - 1
			case j1 < n && command[j1] == '[':
				end, _ := scanBalancedShellSpan(command, j1+1, shellScanBracket, nil)
				word.WriteString(command[i:end])
				inWord = true
				wordQuoted = true
				i = end - 1
			default:
				word.WriteByte('$')
				inWord = true
				i = j1 - 1
			}
		case c == '`':
			end := scanBacktickRaw(command, i)
			word.WriteString(command[i:end])
			inWord = true
			wordQuoted = true
			i = end - 1
		case c == '(':
			switch {
			case arithDepth > 0:
				endWord()
				parenStack = append(parenStack, parenFrame{kind: parenArithGroup})
			case inWord && !wordQuoted && word.String() == "for":
				if j1 := skipLineCont(command, i+1); j1 < n && command[j1] == '(' {
					endWord()
					parenStack = append(parenStack, parenFrame{
						kind:               parenArithCmd,
						savedPipelinesLen:  len(pipelines),
						savedPipelineLen:   len(pipeline),
						savedWordsLen:      len(segment.Words),
						savedRedirectsLen:  len(segment.Redirects),
						savedHeredoc:       segment.Heredoc,
						savedInputRedirect: segment.inputRedirect,
						savedRedir:         redir,
					})
					arithDepth = 1
					i = j1
				} else {
					endWord()
					parenStack = append(parenStack, parenFrame{kind: parenInline})
				}
			case inWord:
				endWord()
				parenStack = append(parenStack, parenFrame{kind: parenInline})
			default:
				if j1 := skipLineCont(command, i+1); j1 < n && command[j1] == '(' {
					parenStack = append(parenStack, parenFrame{
						kind:               parenArithCmd,
						savedPipelinesLen:  len(pipelines),
						savedPipelineLen:   len(pipeline),
						savedWordsLen:      len(segment.Words),
						savedRedirectsLen:  len(segment.Redirects),
						savedHeredoc:       segment.Heredoc,
						savedInputRedirect: segment.inputRedirect,
						savedRedir:         redir,
					})
					arithDepth = 1
					i = j1
				} else {
					parenStack = append(parenStack, parenFrame{kind: parenSubshell})
				}
			}
		case c == ')':
			if len(parenStack) == 0 {
				endWord()
				continue
			}
			top := &parenStack[len(parenStack)-1]
			switch top.kind {
			case parenArithGroup:
				endWord()
				parenStack = parenStack[:len(parenStack)-1]
			case parenArithCmd:
				if i+1 < n && command[i+1] == ')' {
					// Confirmed arithmetic command (( ... )): roll back tentative body in O(1).
					if len(pipelines) > top.savedPipelinesLen {
						pipeline = pipelines[top.savedPipelinesLen]
						pipelines = pipelines[:top.savedPipelinesLen]
					}
					if len(pipeline) > top.savedPipelineLen {
						segment = pipeline[top.savedPipelineLen]
						pipeline = pipeline[:top.savedPipelineLen]
					}
					segment.Words = segment.Words[:top.savedWordsLen]
					segment.Redirects = segment.Redirects[:top.savedRedirectsLen]
					segment.Heredoc = top.savedHeredoc
					segment.inputRedirect = top.savedInputRedirect
					redir = top.savedRedir
					word.Reset()
					inWord = false
					wordQuoted = false
					parenStack = parenStack[:len(parenStack)-1]
					arithDepth = 0
					i++
				} else {
					// Zero-rewind fallback: ((cmd1); (cmd2)) is nested subshells; keep tentative commands in place.
					endWord()
					top.kind = parenSubshell
					arithDepth = 0
				}
			case parenInline:
				endWord()
				parenStack = parenStack[:len(parenStack)-1]
				justClosedInlineParen = true
			default: // parenSubshell
				endWord()
				parenStack = parenStack[:len(parenStack)-1]
			}
		case c == '{' && !inWord && redir == redirNone && arithDepth == 0:
			if closeBrace, ok := matchNamedFDPrefix(command, i); ok {
				hadNamedFD = true
				i = closeBrace
				continue
			}
			if prevClosedInlineParen {
				endPipeline()
			} else {
				endWord()
			}
		case c == ' ' || c == '\t' || c == '\r' || c == '{' || c == '}':
			endWord()
		default:
			word.WriteByte(c)
			inWord = true
		}
	}
	endPipeline()

	var out [][]ShellSegment
	for _, p := range pipelines {
		nonEmpty := false
		for _, s := range p {
			if len(s.Words) > 0 || len(s.Redirects) > 0 {
				nonEmpty = true
				break
			}
		}
		if nonEmpty {
			out = append(out, p)
		}
	}
	return out
}

// CommandName returns the command name (past variable assignments and wrappers) and its remaining arguments.
func CommandName(words []string) (name string, args []string) {
	i := 0
	for i < len(words) {
		w := words[i]
		if envAssignRE.MatchString(w) {
			i++
			continue
		}
		switch w {
		case "nohup":
			i++
			continue
		case "builtin":
			i++
			if i < len(words) && words[i] == "--" {
				i++
			}
			continue
		case "command":
			i++
			for i < len(words) {
				if words[i] == "--" {
					i++
					break
				}
				if words[i] == "-p" {
					i++
					continue
				}
				break
			}
			continue
		case "time":
			i++
			for i < len(words) {
				if words[i] == "--" {
					i++
					break
				}
				if words[i] == "-p" {
					i++
					continue
				}
				break
			}
			continue
		case "exec":
			i++
			for i < len(words) {
				a := words[i]
				if a == "--" {
					i++
					break
				}
				if a == "-c" || a == "-l" {
					i++
					continue
				}
				if a == "-a" {
					i += 2
					continue
				}
				break
			}
			continue
		case "env":
			i++
			for i < len(words) {
				a := words[i]
				if a == "--" {
					i++
					break
				}
				if envAssignRE.MatchString(a) {
					i++
					continue
				}
				switch a {
				case "-i", "-0", "-v", "--ignore-environment", "--null", "--debug":
					i++
				case "-u", "-C", "-S", "--unset", "--chdir", "--split-string":
					i += 2
				default:
					if strings.HasPrefix(a, "-u") || strings.HasPrefix(a, "-C") || strings.HasPrefix(a, "-S") ||
						strings.HasPrefix(a, "--unset=") || strings.HasPrefix(a, "--chdir=") || strings.HasPrefix(a, "--split-string=") {
						i++
						continue
					}
					goto envDone
				}
			}
		envDone:
			continue
		case "nice":
			i++
			for i < len(words) {
				a := words[i]
				if a == "--" {
					i++
					break
				}
				if a == "-n" || a == "--adjustment" {
					i += 2
					continue
				}
				if strings.HasPrefix(a, "-n") || strings.HasPrefix(a, "--adjustment=") ||
					(len(a) >= 2 && a[0] == '-' && digitsOnlyRE.MatchString(a[1:])) {
					i++
					continue
				}
				break
			}
			continue
		case "sudo":
			i++
			for i < len(words) {
				a := words[i]
				if a == "--" {
					i++
					break
				}
				if envAssignRE.MatchString(a) {
					i++
					continue
				}
				switch a {
				case "-n", "-E", "-H", "-P", "-s", "-i", "-b", "-k", "-K", "-S", "-A":
					i++
				case "-u", "-g", "-C", "-D", "-p", "-r", "-t", "-h", "-U":
					i += 2
				default:
					if len(a) > 2 && a[0] == '-' && strings.IndexByte("ugCDprthU", a[1]) >= 0 {
						i++
						continue
					}
					goto sudoDone
				}
			}
		sudoDone:
			continue
		}
		break
	}
	if i >= len(words) {
		return "", nil
	}
	cmd := words[i]
	if idx := strings.LastIndexByte(cmd, '/'); idx >= 0 {
		cmd = cmd[idx+1:]
	}
	return cmd, words[i+1:]
}

// UnderDir resolves target relative to dir unless target is absolute, ~-prefixed, or dir is empty.
func UnderDir(dir, target string) string {
	if strings.HasPrefix(target, "/") || strings.HasPrefix(target, "~") || dir == "" {
		return target
	}
	return dir + "/" + target
}

// FileWrite describes a direct file write detected in a bash command.
type FileWrite struct {
	How    string
	Target string
	Dir    string
}

func isScratchPath(target string) bool {
	tmp := strings.TrimRight(os.TempDir(), "/")
	return strings.HasPrefix(target, "/dev/") ||
		strings.HasPrefix(target, "/tmp/") ||
		(tmp != "" && strings.HasPrefix(target, tmp+"/")) ||
		tmpdirEnvRE.MatchString(target) ||
		strings.HasPrefix(target, "/proc/")
}

// isBSDSedBackupArg reports whether args[nextIdx] is a separate BSD sed -i backup suffix
// ("" as in `sed -i ”`, or a dot-extension like `.bak` with at least one argument following it).
func isBSDSedBackupArg(args []string, nextIdx int) bool {
	if nextIdx >= len(args) {
		return false
	}
	next := args[nextIdx]
	if next == "" {
		return true
	}
	return strings.HasPrefix(next, ".") &&
		next != "." &&
		next != ".." &&
		!strings.Contains(next, "/") &&
		nextIdx+1 < len(args)
}

func parseSedArgs(args []string) (inPlace, script bool, positional []string) {
	endOfOpts := false
	for k := 0; k < len(args); k++ {
		a := args[k]
		if endOfOpts {
			positional = append(positional, a)
			continue
		}
		if a == "--" {
			endOfOpts = true
			continue
		}
		if !strings.HasPrefix(a, "-") || a == "-" {
			positional = append(positional, a)
			continue
		}
		if strings.HasPrefix(a, "--") {
			switch {
			case isLongOptionPrefix(a, "--in-place", "--i"):
				inPlace = true
			case isLongOptionPrefix(a, "--expression", "--e") || isLongOptionPrefix(a, "--file", "--fi"):
				script = true
				if !strings.Contains(a, "=") {
					k++
				}
			case isLongOptionPrefix(a, "--line-length", "--l"):
				if !strings.Contains(a, "=") {
					k++
				}
			}
			continue
		}
		for b := 1; b < len(a); b++ {
			switch a[b] {
			case 'i':
				inPlace = true
				if b == len(a)-1 && isBSDSedBackupArg(args, k+1) {
					k++
				}
				// Attached backup suffix (e.g. -i.bak, -i'') consumes the rest of this token.
				b = len(a)
			case 'e', 'f':
				script = true
				if b == len(a)-1 {
					k++
				}
				// Attached script/filename (e.g. -e's/a/b/', -fscript.sed) consumes the rest of this token.
				b = len(a)
			case 'l':
				if b == len(a)-1 {
					k++
				}
				b = len(a)
			}
		}
	}
	return inPlace, script, positional
}

func parsePerlArgs(args []string) (inPlace, script bool, positional []string) {
	endOfOpts := false
	for k := 0; k < len(args); k++ {
		a := args[k]
		if endOfOpts {
			positional = append(positional, a)
			continue
		}
		if a == "--" {
			endOfOpts = true
			continue
		}
		if !strings.HasPrefix(a, "-") || a == "-" {
			// Perl stops parsing switches at the first non-option argument (programfile or "-").
			endOfOpts = true
			positional = append(positional, a)
			continue
		}
		if strings.HasPrefix(a, "--") {
			continue
		}
		for b := 1; b < len(a); b++ {
			switch a[b] {
			case 'i':
				inPlace = true
				// Remainder of token (if any) is the optional backup extension, not flags.
				b = len(a)
			case 'e', 'E':
				script = true
				if b == len(a)-1 {
					k++
				}
				b = len(a)
			case 'I':
				// Only -e, -E, and -I consume the next argv when at end of token.
				if b == len(a)-1 {
					k++
				}
				b = len(a)
			case '0':
				// Perl -0x<hex> consumes the remainder of the token; otherwise -0 consumes optional octal digits (0-7) and continues clustered flags.
				if b+1 < len(a) && a[b+1] == 'x' {
					b = len(a)
					break
				}
				for b+1 < len(a) && a[b+1] >= '0' && a[b+1] <= '7' {
					b++
				}
			case 'l':
				// Perl -l consumes optional octal digits (0-7), then continues parsing clustered flags.
				for b+1 < len(a) && a[b+1] >= '0' && a[b+1] <= '7' {
					b++
				}
			case 'd':
				// Perl -d[t][:MOD|=MOD] consumes the rest of the token only when a debugger module follows ':' or '='.
				if b+1 < len(a) && (a[b+1] == ':' || a[b+1] == '=') {
					b = len(a)
				} else if b+2 < len(a) && a[b+1] == 't' && (a[b+2] == ':' || a[b+2] == '=') {
					b = len(a)
				}
			case 'V':
				// Perl -V[:configvar] consumes the rest of the token only when followed by ':'.
				if b+1 < len(a) && a[b+1] == ':' {
					b = len(a)
				}
			case 'F', 'M', 'm', 'C', 'D', 'x':
				// Attached-only argument (never consumes next argv); remainder of this token is not flags.
				b = len(a)
			}
		}
	}
	return inPlace, script, positional
}

// FileWritesInCommand returns file writes detected at the top level of command
// (single-file sed -i, perl -i, or authored literal redirections/tee).
func FileWritesInCommand(command string) []FileWrite {
	var writes []FileWrite
	dir := ""
	scratch := func(target string) bool {
		return isScratchPath(UnderDir(dir, target))
	}

	for _, pipeline := range ParseShellSegments(command) {
		if len(pipeline) == 1 {
			name, args := CommandName(pipeline[0].Words)
			if name == "cd" && len(args) > 0 && args[0] != "" {
				dir = UnderDir(dir, args[0])
				continue
			}
		}

		for _, segment := range pipeline {
			name, args := CommandName(segment.Words)
			if name == "sed" || name == "perl" {
				var inPlace, script bool
				var positional []string
				if name == "sed" {
					inPlace, script, positional = parseSedArgs(args)
				} else {
					inPlace, script, positional = parsePerlArgs(args)
				}
				files := positional
				if !script && len(positional) > 0 {
					files = positional[1:]
				} else if !script {
					files = nil
				}
				if inPlace && len(files) == 1 && files[0] != "" && !strings.ContainsAny(files[0], "*?[") && !scratch(files[0]) {
					writes = append(writes, FileWrite{How: name + " -i", Target: files[0], Dir: dir})
				}
			}
		}

		if len(pipeline) == 0 {
			continue
		}
		head := pipeline[0]
		firstName, firstArgs := CommandName(head.Words)
		authored := firstName == "echo" ||
			firstName == "printf" ||
			(firstName == "cat" && (head.Heredoc || (len(firstArgs) == 0 && !head.inputRedirect))) ||
			(firstName == "tee" && head.Heredoc)
		if !authored {
			continue
		}

		for _, segment := range pipeline {
			name, args := CommandName(segment.Words)
			for _, target := range segment.Redirects {
				if !scratch(target) {
					writes = append(writes, FileWrite{How: "a redirection", Target: target, Dir: dir})
				}
			}
			if name == "tee" {
				appendFlag := false
				for _, a := range args {
					if a == "-a" || a == "--append" {
						appendFlag = true
						break
					}
				}
				if !appendFlag {
					for _, target := range args {
						if !strings.HasPrefix(target, "-") && !scratch(target) {
							writes = append(writes, FileWrite{How: "tee", Target: target, Dir: dir})
						}
					}
				}
			}
		}
	}
	return writes
}

const catUnsafeBytes = "|<>$`*?[" + "()"

// hasUnsafeCatChar reports whether command contains any shell metacharacter, glob, expansion,
// or real newline (skipping POSIX \<LF> line continuations outside single quotes).
func hasUnsafeCatChar(command string) bool {
	inSQ := false
	inDQ := false
	n := len(command)
	for i := 0; i < n; i++ {
		c := command[i]
		if inSQ {
			if c == '\'' {
				inSQ = false
				continue
			}
			if c == '\n' || strings.IndexByte(catUnsafeBytes, c) >= 0 {
				return true
			}
			continue
		}
		if c == '\\' {
			if next, ok := lineContEnd(command, i); ok {
				i = next - 1
				continue
			}
			if i+1 < n {
				next := command[i+1]
				if (inDQ && (next == '"' || next == '\\')) ||
					(!inDQ && (next == '\'' || next == '"' || next == '\\')) {
					i++
				}
			}
			continue
		}
		if c == '"' {
			inDQ = !inDQ
			continue
		}
		if c == '\'' && !inDQ {
			inSQ = true
			continue
		}
		if c == '\n' || strings.IndexByte(catUnsafeBytes, c) >= 0 {
			return true
		}
	}
	return false
}

// FilesShownByCat returns the directory and file paths printed whole by simple cat commands
// (allowing -n and a leading cd). Returns ("", nil) for pipes, redirections, globs, or other flags.
func FilesShownByCat(command string) (string, []string) {
	if hasUnsafeCatChar(command) {
		return "", nil
	}
	dir := ""
	var files []string
	for _, pipeline := range ParseShellSegments(command) {
		if len(pipeline) != 1 {
			return "", nil
		}
		seg := pipeline[0]
		if len(seg.Redirects) > 0 || seg.Heredoc {
			return "", nil
		}
		name, args := CommandName(seg.Words)
		if name == "cd" && len(args) == 1 && len(files) == 0 {
			dir = UnderDir(dir, args[0])
			continue
		}
		if name != "cat" {
			return "", nil
		}
		for _, arg := range args {
			if arg == "-n" {
				continue
			}
			if strings.HasPrefix(arg, "-") {
				return "", nil
			}
			files = append(files, arg)
		}
	}
	if len(files) == 0 {
		return "", nil
	}
	return dir, files
}

// FileWriteRefusal is microPi's fileWriteRefusal (bash.ts): why a command that changes files as the edit and write
// tools would was not run (on a remote machine, where what changed is not known here), and what to do instead.
func FileWriteRefusal(writes []FileWrite) string {
	what := make([]string, len(writes))
	for i, w := range writes {
		what[i] = fmt.Sprintf("%s (%s)", w.Target, w.How)
	}
	return "Not run: the command changes " + strings.Join(what, ", ") + ". Change files with edit (exact replacement with background compiler checks) or write (whole files). " +
		"Appending (`>>`), files under /tmp, and a program's output redirected into a file run."
}

// FileSnapshot is an existing file a bash command changes as edit and write would, with its content before the
// command ran (microPi's WatchedFile).
type FileSnapshot struct {
	AbsolutePath string
	// Target is the file as the command names it.
	Target string
	// Content is "" when the file could not be read.
	Content string
}

// WatchedFileChange is a watched file the command changed, with the first and last line (1-based) that changed.
type WatchedFileChange struct {
	AbsolutePath string
	Target       string
	StartLine    int
	EndLine      int
}

// WatchFiles is microPi's watchFiles: the existing files of writes, with their content before the command ran. Only
// files that exist: a new file has no compiler errors to compare.
func WatchFiles(cwd string, writes []FileWrite) []FileSnapshot {
	seen := make(map[string]struct{}, len(writes))
	var snapshots []FileSnapshot
	for _, w := range writes {
		abs, err := resolveToCwd(UnderDir(w.Dir, w.Target), cwd)
		if err != nil {
			continue
		}
		if _, ok := seen[abs]; ok {
			continue
		}
		if _, err := os.Stat(abs); err != nil {
			continue
		}
		seen[abs] = struct{}{}
		snap := FileSnapshot{AbsolutePath: abs, Target: w.Target}
		if data, err := os.ReadFile(abs); err == nil {
			snap.Content = string(data)
		}
		snapshots = append(snapshots, snap)
	}
	return snapshots
}

// CheckChangedFiles is microPi's checkChangedFiles: for each watched file the command changed, the lines that changed.
// The file tracker takes the new content as read (an edit after it needs no read). Empty when nothing changed.
func CheckChangedFiles(snapshots []FileSnapshot, tracker *filetracking.Tracker) []WatchedFileChange {
	var changes []WatchedFileChange
	for _, snap := range snapshots {
		data, err := os.ReadFile(snap.AbsolutePath)
		if err != nil {
			continue
		}
		newContent := string(data)
		if newContent == snap.Content {
			continue
		}
		startLine, endLine := changedLineRange(snap.Content, newContent)
		changes = append(changes, WatchedFileChange{AbsolutePath: snap.AbsolutePath, Target: snap.Target, StartLine: startLine, EndLine: endLine})
		if tracker == nil {
			continue
		}
		info, statErr := os.Stat(snap.AbsolutePath)
		if statErr != nil {
			continue
		}
		tracker.OnFileModified(filetracking.FileModifiedParams{
			AbsolutePath:     snap.AbsolutePath,
			NewContent:       newContent,
			NewMtimeMs:       float64(info.ModTime().UnixNano()) / 1e6,
			FirstChangedLine: startLine,
		})
	}
	return changes
}

// FormatChangedFiles is the report microPi's checkChangedFiles returns, appended to the command's result:
// "\n\nX changed at line N." or "\n\nX changed in lines A-B." per file.
func FormatChangedFiles(changes []WatchedFileChange) string {
	var b strings.Builder
	for _, ch := range changes {
		if ch.StartLine == ch.EndLine {
			fmt.Fprintf(&b, "\n\n%s changed at line %d.", ch.Target, ch.StartLine)
		} else {
			fmt.Fprintf(&b, "\n\n%s changed in lines %d-%d.", ch.Target, ch.StartLine, ch.EndLine)
		}
	}
	return b.String()
}

// changedLineRange is microPi's changedLineRange: the first and last line (1-based) where after differs from before.
func changedLineRange(before, after string) (int, int) {
	a := strings.Split(before, "\n")
	b := strings.Split(after, "\n")
	start := 0
	for start < len(a) && start < len(b) && a[start] == b[start] {
		start++
	}
	endA, endB := len(a)-1, len(b)-1
	for endA > start && endB > start && a[endA] == b[endB] {
		endA--
		endB--
	}
	return start + 1, max(start+1, endB+1)
}

// Ensure filepath is referenced if needed by callers.
var _ = filepath.Clean
