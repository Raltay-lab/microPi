package feynmanext

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"github.com/MichaelKinsy/PiG/coding/fastxivext"
)

const (
	latexMaxArchiveBytes  = 16 << 20 // 16 MiB total decompressed cap
	latexMaxFileBytes     = 2 << 20  // 2 MiB per .tex file cap
	latexMaxExpandedBytes = 4 << 20  // 4 MiB expanded TeX cap
	latexMaxFiles         = 256      // max tar entries inspected
	latexMaxIncludeDepth  = 16       // max \input / \include recursion depth
)

var (
	errArxivSourceIsPDF = errors.New("arXiv e-print source is a PDF-only submission")

	latexInputCmdRe       = regexp.MustCompile(`\\(input|include)\s*\{([^}]+)\}`)
	latexAbstractRe       = regexp.MustCompile(`(?s)\\begin\{abstract\}(.*?)\\end\{abstract\}`)
	latexBeginDocRe       = regexp.MustCompile(`\\begin\{document\}`)
	latexEndDocRe         = regexp.MustCompile(`\\end\{document\}`)
	latexDocClassRe       = regexp.MustCompile(`\\documentclass(?:\[[^\]]*\])?\{`)
	latexBeginProtectedRe = regexp.MustCompile(`\\begin\{(equation\*?|align\*?|eqnarray\*?|gather\*?|multline\*?|table\*?|tabular\*?|longtable)\}`)
	latexLabelRe          = regexp.MustCompile(`\\label\{[^}]*\}`)
	latexCiteRe           = regexp.MustCompile(`\\cite[a-zA-Z]*\*?(?:\[[^\]]*\])*\{([^}]*)\}`)
	latexRefRe            = regexp.MustCompile(`\\(?:eq)?ref\{([^}]*)\}`)
	latexItemRe           = regexp.MustCompile(`(?m)^[ \t]*\\item(?:\[([^\]]*)\])?[ \t]*`)
	latexNoiseEnvRe       = regexp.MustCompile(`\\(?:begin|end)\{(?:itemize|enumerate|description|center|figure\*?|minipage|quote|quotation)\}(?:\[[^\]]*\])?`)
	latexSingleCmdDrop    = regexp.MustCompile(`\\(?:maketitle|tableofcontents|newpage|clearpage|pagebreak|noindent|smallskip|medskip|bigskip|vspace\*?\{[^}]*\}|hspace\*?\{[^}]*\}|centering|bibliography\{[^}]*\}|bibliographystyle\{[^}]*\})`)
)

type latexExtractResult struct {
	Title      string
	Markdown   string
	MainFile   string
	URL        string
	Cached     bool
	CachedPath string
	Warnings   []string
}

// fetchArxivLatexSource reuses fastxivext.FetchPaper(..., "source", "") via a keyed mutex
// to download/cache the arXiv e-print source bundle and extract it into structured Markdown.
func fetchArxivLatexSource(ctx context.Context, cfg *docReaderConfig, arxivID string) (latexExtractResult, error) {
	timeout := docHTMLTimeout
	if cfg != nil && cfg.timeout > 0 {
		timeout = cfg.timeout
	}
	httpClient := docHTTPClientFor(cfg, timeout)
	var baseURL, dataDir string
	if cfg != nil {
		baseURL = cfg.arxivBaseURL
		dataDir = cfg.resolveFastxivDataDir()
	} else {
		dataDir = fastxivext.LoadSettings().DataDir
	}

	fetched, err := fetchFastxivPaperSerialized(ctx, httpClient, baseURL, dataDir, arxivID, "source")
	if err != nil {
		return latexExtractResult{}, fmt.Errorf("fetch arXiv source via fastxivext: %w", err)
	}

	data, err := readFileBounded(fetched.Path, latexMaxArchiveBytes+1)
	if err != nil {
		return latexExtractResult{}, fmt.Errorf("read cached arXiv source %s: %w", fetched.Path, err)
	}
	if len(data) > latexMaxArchiveBytes {
		return latexExtractResult{}, fmt.Errorf("arXiv source archive exceeds %d byte safety limit", latexMaxArchiveBytes)
	}

	res, err := extractLatexFromArchiveBytes(data)
	if err != nil {
		return latexExtractResult{}, err
	}
	res.URL = fetched.URL
	res.Cached = fetched.Cached
	res.CachedPath = fetched.Path
	return res, nil
}

// readLocalLatexFile parses a local .tex file and safely expands local \input/\include files
// strictly within the main file's directory subtree.
func readLocalLatexFile(filePath string) (latexExtractResult, error) {
	absMain, err := filepath.Abs(filePath)
	if err != nil {
		return latexExtractResult{}, fmt.Errorf("resolve .tex path: %w", err)
	}
	info, err := os.Stat(absMain)
	if err != nil {
		return latexExtractResult{}, err
	}
	if info.IsDir() {
		return latexExtractResult{}, fmt.Errorf("%q is a directory, not a .tex file", filePath)
	}
	raw, err := readFileBounded(absMain, latexMaxFileBytes+1)
	if err != nil {
		return latexExtractResult{}, err
	}
	if len(raw) > latexMaxFileBytes {
		return latexExtractResult{}, fmt.Errorf("local .tex file exceeds %d byte limit", latexMaxFileBytes)
	}

	baseDir := filepath.Dir(absMain)
	realBase, err := filepath.EvalSymlinks(baseDir)
	if err != nil {
		realBase = filepath.Clean(baseDir)
	}
	mainName := filepath.Base(absMain)

	loader := func(relPosix string) (string, bool, error) {
		cleanRel, ok := sanitizeArchiveRelPath(relPosix)
		if !ok {
			return "", false, fmt.Errorf("blocked path traversal in \\input/%q", relPosix)
		}
		candidate := filepath.Join(baseDir, filepath.FromSlash(cleanRel))
		if !pathWithinDir(baseDir, candidate) {
			return "", false, fmt.Errorf("blocked path traversal in \\input/%q", relPosix)
		}
		realCand, err := filepath.EvalSymlinks(candidate)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return "", false, nil
			}
			return "", false, err
		}
		if !pathWithinDir(realBase, realCand) {
			return "", false, fmt.Errorf("blocked symlink escape in \\input/%q", relPosix)
		}
		b, err := readFileBounded(realCand, latexMaxFileBytes+1)
		if err != nil {
			return "", false, err
		}
		if len(b) > latexMaxFileBytes {
			return "", false, fmt.Errorf("included .tex file %q exceeds %d byte limit", cleanRel, latexMaxFileBytes)
		}
		return string(b), true, nil
	}

	var warnings []string
	expanded, err := expandLatexIncludes(mainName, string(raw), loader, &warnings)
	if err != nil {
		return latexExtractResult{}, err
	}
	title, md := latexToMarkdown(expanded)
	return latexExtractResult{
		Title:    title,
		Markdown: md,
		MainFile: mainName,
		Warnings: warnings,
	}, nil
}

// extractLatexFromArchiveBytes sniffs raw arXiv e-print bytes (.tar.gz, .tex.gz, .tar, or raw .tex)
// and enforces decompression caps, file limits, path-traversal checks, and cycle-guarded \input expansion.
func extractLatexFromArchiveBytes(data []byte) (latexExtractResult, error) {
	if len(data) == 0 {
		return latexExtractResult{}, errors.New("empty arXiv source payload")
	}
	if bytes.HasPrefix(data, []byte("%PDF-")) {
		return latexExtractResult{}, errArxivSourceIsPDF
	}
	if bytes.HasPrefix(data, []byte("PK\x03\x04")) {
		return latexExtractResult{}, errors.New("unsupported ZIP e-print source bundle")
	}
	if bytes.HasPrefix(data, []byte("%!PS-")) {
		return latexExtractResult{}, errors.New("PostScript-only e-print source is not supported")
	}

	payload := data
	if len(data) >= 2 && data[0] == 0x1f && data[1] == 0x8b {
		gz, err := gzip.NewReader(bytes.NewReader(data))
		if err != nil {
			return latexExtractResult{}, fmt.Errorf("open gzip source: %w", err)
		}
		defer func() { _ = gz.Close() }()

		uncompressed, err := io.ReadAll(io.LimitReader(gz, latexMaxArchiveBytes+1))
		if err != nil {
			return latexExtractResult{}, fmt.Errorf("decompress gzip source: %w", err)
		}
		if len(uncompressed) > latexMaxArchiveBytes {
			return latexExtractResult{}, fmt.Errorf("decompressed arXiv source exceeds %d byte safety limit", latexMaxArchiveBytes)
		}
		payload = uncompressed
	}

	if bytes.HasPrefix(payload, []byte("%PDF-")) {
		return latexExtractResult{}, errArxivSourceIsPDF
	}

	var files map[string]string
	var warnings []string

	isTar := looksLikeTarArchive(payload)
	if isTar {
		var err error
		files, warnings, err = extractTarTexFiles(payload)
		if err != nil {
			return latexExtractResult{}, err
		}
		if len(files) == 0 {
			return latexExtractResult{}, errors.New("arXiv e-print tar archive contains no readable .tex files")
		}
	}

	if len(files) == 0 {
		if len(payload) > latexMaxFileBytes {
			return latexExtractResult{}, fmt.Errorf("single .tex source exceeds %d byte limit", latexMaxFileBytes)
		}
		if looksBinaryPayload(payload) {
			return latexExtractResult{}, errors.New("arXiv e-print source contains no readable .tex files")
		}
		files = map[string]string{"main.tex": string(payload)}
	}

	mainFile := findMainTexFile(files)
	if mainFile == "" {
		return latexExtractResult{}, errors.New("no .tex file found in arXiv source archive")
	}

	loader := func(relPosix string) (string, bool, error) {
		cleanRel, ok := sanitizeArchiveRelPath(relPosix)
		if !ok {
			return "", false, fmt.Errorf("blocked path traversal in \\input/%q", relPosix)
		}
		if content, exists := files[cleanRel]; exists {
			return content, true, nil
		}
		return "", false, nil
	}

	expanded, err := expandLatexIncludes(mainFile, files[mainFile], loader, &warnings)
	if err != nil {
		return latexExtractResult{}, err
	}

	title, md := latexToMarkdown(expanded)
	if strings.TrimSpace(md) == "" {
		return latexExtractResult{}, errors.New("extracted LaTeX document is empty")
	}

	return latexExtractResult{
		Title:    title,
		Markdown: md,
		MainFile: mainFile,
		Warnings: warnings,
	}, nil
}

func looksLikeTarArchive(data []byte) bool {
	if len(data) < 512 {
		return false
	}
	if bytes.Equal(data[257:262], []byte("ustar")) {
		return true
	}
	tr := tar.NewReader(bytes.NewReader(data))
	hdr, err := tr.Next()
	return err == nil && hdr != nil && hdr.Name != ""
}

func looksBinaryPayload(data []byte) bool {
	sample := data
	if len(sample) > 4096 {
		sample = sample[:4096]
	}
	if len(sample) == 0 {
		return true
	}
	nuls := bytes.Count(sample, []byte{0})
	return nuls > 0
}

func extractTarTexFiles(tarBytes []byte) (map[string]string, []string, error) {
	tr := tar.NewReader(bytes.NewReader(tarBytes))
	files := make(map[string]string)
	var warnings []string

	var totalRead int64
	entryCount := 0

	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, warnings, fmt.Errorf("read tar archive: %w", err)
		}
		entryCount++
		if entryCount > latexMaxFiles {
			return nil, warnings, fmt.Errorf("tar archive exceeds %d file safety limit", latexMaxFiles)
		}

		if hdr.Typeflag == tar.TypeXGlobalHeader || (hdr.Typeflag == tar.TypeDir && (hdr.Name == "." || hdr.Name == "./")) {
			continue
		}

		cleanName, ok := sanitizeArchiveRelPath(hdr.Name)
		if !ok {
			return nil, warnings, fmt.Errorf("archive entry %q fails path traversal check", hdr.Name)
		}
		if hdr.Typeflag == tar.TypeSymlink || hdr.Typeflag == tar.TypeLink {
			warnings = append(warnings, fmt.Sprintf("skipped link entry %s", cleanName))
			continue
		}
		if hdr.Typeflag != tar.TypeReg && hdr.Typeflag != 0 {
			continue
		}

		ext := strings.ToLower(path.Ext(cleanName))
		if ext != ".tex" && ext != ".ltx" && ext != ".bbl" {
			continue
		}
		if hdr.Size < 0 || hdr.Size > latexMaxFileBytes {
			warnings = append(warnings, fmt.Sprintf("skipped oversized entry %s (%d bytes)", cleanName, hdr.Size))
			continue
		}

		b, err := io.ReadAll(io.LimitReader(tr, latexMaxFileBytes+1))
		if err != nil {
			return nil, warnings, fmt.Errorf("read tar entry %s: %w", cleanName, err)
		}
		if len(b) > latexMaxFileBytes {
			return nil, warnings, fmt.Errorf("tar entry %s exceeds %d byte per-file limit", cleanName, latexMaxFileBytes)
		}
		totalRead += int64(len(b))
		if totalRead > latexMaxArchiveBytes {
			return nil, warnings, fmt.Errorf("tar archive extracted .tex content exceeds %d byte total limit", latexMaxArchiveBytes)
		}
		files[cleanName] = string(b)
	}
	return files, warnings, nil
}

func sanitizeArchiveRelPath(raw string) (string, bool) {
	if raw == "" || strings.ContainsRune(raw, '\x00') || strings.ContainsRune(raw, '\\') {
		return "", false
	}
	trimmed := strings.TrimPrefix(raw, "./")
	if strings.HasPrefix(trimmed, "/") {
		return "", false
	}
	cleaned := path.Clean(trimmed)
	if cleaned == "." || cleaned == "" || cleaned == ".." || strings.HasPrefix(cleaned, "../") || strings.HasPrefix(cleaned, "/") {
		return "", false
	}
	return cleaned, true
}

func pathWithinDir(baseDir, target string) bool {
	cleanBase := filepath.Clean(baseDir)
	cleanTarget := filepath.Clean(target)
	rel, err := filepath.Rel(cleanBase, cleanTarget)
	if err != nil {
		return false
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

func findMainTexFile(files map[string]string) string {
	names := make([]string, 0, len(files))
	for name := range files {
		if strings.EqualFold(path.Ext(name), ".bbl") {
			continue
		}
		names = append(names, name)
	}
	if len(names) == 0 {
		for name := range files {
			names = append(names, name)
		}
	}
	if len(names) == 0 {
		return ""
	}
	sort.Strings(names)

	score := func(name string) int {
		content := stripLatexComments(files[name])
		s := 0
		hasDocClass := latexDocClassRe.MatchString(content)
		hasBeginDoc := latexBeginDocRe.MatchString(content)
		switch {
		case hasDocClass && hasBeginDoc:
			s += 1000
		case hasBeginDoc:
			s += 500
		case hasDocClass:
			s += 250
		}
		if !strings.Contains(name, "/") {
			s += 50
		}
		base := strings.ToLower(path.Base(name))
		switch base {
		case "main.tex", "paper.tex", "ms.tex", "article.tex":
			s += 25
		}
		return s
	}

	best := names[0]
	bestScore := score(best)
	for _, name := range names[1:] {
		sc := score(name)
		if sc > bestScore || (sc == bestScore && len(files[name]) > len(files[best])) {
			best = name
			bestScore = sc
		}
	}
	return best
}

type texFileLoader func(relPosix string) (string, bool, error)

func expandLatexIncludes(mainName, mainContent string, load texFileLoader, warnings *[]string) (string, error) {
	visiting := map[string]bool{mainName: true}
	var totalBytes int
	mainDir := path.Dir(mainName)
	return expandLatexRecursive(mainDir, mainName, mainContent, load, visiting, 0, &totalBytes, warnings)
}

func expandLatexRecursive(mainDir, curName, raw string, load texFileLoader, visiting map[string]bool, depth int, totalBytes *int, warnings *[]string) (string, error) {
	if depth > latexMaxIncludeDepth {
		*warnings = append(*warnings, fmt.Sprintf("include depth limit (%d) reached at %s", latexMaxIncludeDepth, curName))
		return "", nil
	}

	cleaned := stripLatexComments(raw)
	*totalBytes += len(cleaned)
	if *totalBytes > latexMaxExpandedBytes {
		return "", fmt.Errorf("expanded LaTeX document exceeds %d byte safety limit", latexMaxExpandedBytes)
	}

	var out strings.Builder
	lastIdx := 0
	matches := latexInputCmdRe.FindAllStringSubmatchIndex(cleaned, -1)
	curDir := path.Dir(curName)

	for _, m := range matches {
		out.WriteString(cleaned[lastIdx:m[0]])
		lastIdx = m[1]

		cmd := cleaned[m[2]:m[3]]
		target := strings.TrimSpace(cleaned[m[4]:m[5]])
		if target == "" {
			continue
		}

		// Reject explicit path traversal attempts before probing candidates.
		if strings.HasPrefix(target, "/") || strings.Contains(target, "..") || strings.ContainsRune(target, '\\') || strings.ContainsRune(target, '\x00') {
			return "", fmt.Errorf("blocked path traversal in \\%s{%s}", cmd, target)
		}

		resolvedName, content, found, err := resolveTexTarget(mainDir, curDir, target, load)
		if err != nil {
			return "", err
		}
		if !found {
			*warnings = append(*warnings, fmt.Sprintf("unresolved \\%s{%s}", cmd, target))
			continue
		}
		if visiting[resolvedName] {
			*warnings = append(*warnings, fmt.Sprintf("cycle guarded in \\%s{%s}", cmd, resolvedName))
			continue
		}

		visiting[resolvedName] = true
		inc, err := expandLatexRecursive(mainDir, resolvedName, content, load, visiting, depth+1, totalBytes, warnings)
		delete(visiting, resolvedName)
		if err != nil {
			return "", err
		}

		if cmd == "include" {
			out.WriteString("\n\n")
		}
		out.WriteString(inc)
		if cmd == "include" {
			out.WriteString("\n\n")
		}
	}
	out.WriteString(cleaned[lastIdx:])
	return out.String(), nil
}

func resolveTexTarget(mainDir, curDir, target string, load texFileLoader) (string, string, bool, error) {
	var candidates []string
	seen := make(map[string]struct{}, 6)
	addCand := func(p string) {
		p = strings.TrimPrefix(p, "./")
		if _, ok := seen[p]; !ok {
			seen[p] = struct{}{}
			candidates = append(candidates, p)
		}
		if path.Ext(p) == "" {
			withExt := p + ".tex"
			if _, ok := seen[withExt]; !ok {
				seen[withExt] = struct{}{}
				candidates = append(candidates, withExt)
			}
		}
	}
	if curDir != "" && curDir != "." {
		addCand(path.Join(curDir, target))
	}
	if mainDir != "" && mainDir != "." && mainDir != curDir {
		addCand(path.Join(mainDir, target))
	}
	addCand(target)

	for _, cand := range candidates {
		content, ok, err := load(cand)
		if err != nil {
			return "", "", false, err
		}
		if ok {
			clean, _ := sanitizeArchiveRelPath(cand)
			return clean, content, true, nil
		}
	}
	return "", "", false, nil
}

// stripLatexComments removes unescaped '%' comments line-by-line while preserving '\%'.
func stripLatexComments(src string) string {
	src = strings.ReplaceAll(src, "\r\n", "\n")
	lines := strings.Split(src, "\n")
	for i, line := range lines {
		for j := 0; j < len(line); j++ {
			if line[j] == '\\' {
				j++ // skip escaped char
				continue
			}
			if line[j] == '%' {
				line = line[:j]
				break
			}
		}
		lines[i] = line
	}
	return strings.Join(lines, "\n")
}

// latexToMarkdown extracts title and body from expanded LaTeX, converts sectioning commands
// to Markdown headings (for doc_sections.go compatibility), and preserves equations/tables verbatim.
func latexToMarkdown(tex string) (string, string) {
	cleaned := stripLatexComments(tex)

	title := extractLatexMacroArg(cleaned, `\title`)
	if title != "" {
		title = strings.TrimSpace(collapseInlineWhitespace(stripSimpleLatexFormatting(title)))
	}

	body := cleaned
	if loc := latexBeginDocRe.FindStringIndex(body); loc != nil {
		body = body[loc[1]:]
	}
	if loc := latexEndDocRe.FindStringIndex(body); loc != nil {
		body = body[:loc[0]]
	}

	// Protect equation and table blocks verbatim from formatting normalization,
	// matching \begin{env} to its exact \end{env} so nested table/tabular stay intact.
	var protected []string
	body, protected = protectLatexBlocks(body)

	body = latexAbstractRe.ReplaceAllStringFunc(body, func(match string) string {
		sub := latexAbstractRe.FindStringSubmatch(match)
		if len(sub) < 2 {
			return match
		}
		return "\n\n## Abstract\n\n" + strings.TrimSpace(sub[1]) + "\n\n"
	})

	body = replaceLatexSectionHeadings(body)
	body = latexLabelRe.ReplaceAllString(body, "")
	body = latexSingleCmdDrop.ReplaceAllString(body, "")
	body = latexNoiseEnvRe.ReplaceAllString(body, "")
	body = latexCiteRe.ReplaceAllString(body, "[$1]")
	body = latexRefRe.ReplaceAllString(body, "[ref:$1]")
	body = latexItemRe.ReplaceAllStringFunc(body, func(match string) string {
		sub := latexItemRe.FindStringSubmatch(match)
		if len(sub) >= 2 && strings.TrimSpace(sub[1]) != "" {
			return "- **" + strings.TrimSpace(sub[1]) + "**: "
		}
		return "- "
	})
	body = replaceInlineLatexFormatting(body)
	body = strings.ReplaceAll(body, "``", `"`)
	body = strings.ReplaceAll(body, "''", `"`)
	body = strings.ReplaceAll(body, "~", " ")
	body = strings.ReplaceAll(body, `\%`, "%")
	body = strings.ReplaceAll(body, `\_`, "_")
	body = strings.ReplaceAll(body, `\&`, "&")

	// Restore verbatim equation and table blocks.
	for i, blk := range protected {
		body = strings.ReplaceAll(body, fmt.Sprintf("@@LATEX_BLOCK_%d@@", i), blk)
	}

	var out strings.Builder
	if title != "" {
		out.WriteString("# ")
		out.WriteString(title)
		out.WriteString("\n\n")
	}
	out.WriteString(body)
	return title, cleanMarkdownSpacing(out.String())
}

func protectLatexBlocks(body string) (string, []string) {
	var out strings.Builder
	var protected []string
	i := 0
	for i < len(body) {
		bestStart := -1
		bestKind := ""
		bestEnv := ""
		bestAfter := -1

		if m := latexBeginProtectedRe.FindStringSubmatchIndex(body[i:]); m != nil {
			bestStart = i + m[0]
			bestKind = "env"
			bestEnv = body[i+m[2] : i+m[3]]
			bestAfter = i + m[1]
		}
		if pos := findUnescapedToken(body, i, `\[`); pos >= 0 && (bestStart < 0 || pos < bestStart) {
			bestStart = pos
			bestKind = "bracket"
			bestAfter = pos + 2
		}
		if pos := findUnescapedToken(body, i, `$$`); pos >= 0 && (bestStart < 0 || pos < bestStart) {
			bestStart = pos
			bestKind = "dollar"
			bestAfter = pos + 2
		}

		if bestStart < 0 {
			out.WriteString(body[i:])
			break
		}

		out.WriteString(body[i:bestStart])
		var blockEnd int
		switch bestKind {
		case "env":
			blockEnd = findMatchingLatexEnvEnd(body, bestAfter, bestEnv)
		case "bracket":
			if end := findUnescapedToken(body, bestAfter, `\]`); end >= 0 {
				blockEnd = end + 2
			}
		case "dollar":
			if end := findUnescapedToken(body, bestAfter, `$$`); end >= 0 {
				blockEnd = end + 2
			}
		}

		if blockEnd <= 0 {
			out.WriteString(body[bestStart:bestAfter])
			i = bestAfter
			continue
		}

		idx := len(protected)
		protected = append(protected, strings.TrimSpace(body[bestStart:blockEnd]))
		fmt.Fprintf(&out, "\n\n@@LATEX_BLOCK_%d@@\n\n", idx)
		i = blockEnd
	}
	return out.String(), protected
}

func findUnescapedToken(s string, from int, tok string) int {
	for pos := from; pos < len(s); {
		rel := strings.Index(s[pos:], tok)
		if rel < 0 {
			return -1
		}
		idx := pos + rel
		// Count consecutive preceding backslashes; an odd count means the token is escaped (e.g. `\\[` is a linebreak).
		bs := 0
		for k := idx - 1; k >= 0 && s[k] == '\\'; k-- {
			bs++
		}
		if bs%2 == 0 {
			return idx
		}
		pos = idx + 1
	}
	return -1
}

func findMatchingLatexEnvEnd(s string, from int, env string) int {
	beginTok := `\begin{` + env + `}`
	endTok := `\end{` + env + `}`
	depth := 1
	pos := from
	for pos < len(s) {
		nextEnd := strings.Index(s[pos:], endTok)
		if nextEnd < 0 {
			return -1
		}
		nextBegin := strings.Index(s[pos:], beginTok)
		if nextBegin >= 0 && nextBegin < nextEnd {
			depth++
			pos += nextBegin + len(beginTok)
			continue
		}
		depth--
		pos += nextEnd + len(endTok)
		if depth == 0 {
			return pos
		}
	}
	return -1
}

func extractLatexMacroArg(src, macro string) string {
	for i := 0; i < len(src); {
		rel := strings.Index(src[i:], macro)
		if rel < 0 {
			return ""
		}
		start := i + rel
		after := start + len(macro)
		// Ensure command boundary (skip prefix macros like \titleformat or \titlerunning).
		if after < len(src) && ((src[after] >= 'a' && src[after] <= 'z') || (src[after] >= 'A' && src[after] <= 'Z')) {
			i = after
			continue
		}
		// Skip optional [...] argument.
		pos := skipWS(src, after)
		if pos < len(src) && src[pos] == '[' {
			end := findMatchingDelim(src, pos, '[', ']')
			if end < 0 {
				i = after
				continue
			}
			pos = skipWS(src, end+1)
		}
		if pos >= len(src) || src[pos] != '{' {
			i = after
			continue
		}
		end := findMatchingDelim(src, pos, '{', '}')
		if end < 0 {
			i = after
			continue
		}
		return src[pos+1 : end]
	}
	return ""
}

func replaceLatexSectionHeadings(src string) string {
	type headingCmd struct {
		cmd    string
		prefix string
		suffix string
	}
	cmds := []headingCmd{
		{cmd: `\subsubsection`, prefix: "\n\n#### ", suffix: "\n\n"},
		{cmd: `\subsection`, prefix: "\n\n### ", suffix: "\n\n"},
		{cmd: `\section`, prefix: "\n\n## ", suffix: "\n\n"},
		{cmd: `\paragraph`, prefix: "\n\n**", suffix: ".** "},
	}

	out := src
	for _, hc := range cmds {
		out = replaceCommandWithBalancedArg(out, hc.cmd, func(arg string) string {
			clean := strings.TrimSpace(collapseInlineWhitespace(stripSimpleLatexFormatting(arg)))
			if clean == "" {
				return ""
			}
			return hc.prefix + clean + hc.suffix
		})
	}
	return out
}

func replaceInlineLatexFormatting(src string) string {
	type fmtCmd struct {
		cmd    string
		prefix string
		suffix string
	}
	cmds := []fmtCmd{
		{cmd: `\textbf`, prefix: "**", suffix: "**"},
		{cmd: `\textit`, prefix: "*", suffix: "*"},
		{cmd: `\emph`, prefix: "*", suffix: "*"},
		{cmd: `\texttt`, prefix: "`", suffix: "`"},
		{cmd: `\textsc`, prefix: "", suffix: ""},
	}
	out := src
	for _, fc := range cmds {
		out = replaceCommandWithBalancedArg(out, fc.cmd, func(arg string) string {
			return fc.prefix + strings.TrimSpace(arg) + fc.suffix
		})
	}
	return out
}

func stripSimpleLatexFormatting(s string) string {
	s = strings.ReplaceAll(s, `\\`, " ")
	s = replaceInlineLatexFormatting(s)
	s = latexLabelRe.ReplaceAllString(s, "")
	return s
}

func replaceCommandWithBalancedArg(src, cmd string, render func(arg string) string) string {
	var b strings.Builder
	i := 0
	for i < len(src) {
		idx := strings.Index(src[i:], cmd)
		if idx < 0 {
			b.WriteString(src[i:])
			break
		}
		start := i + idx
		after := start + len(cmd)
		// Ensure command boundary (not prefix of a longer macro like \sectioning).
		if after < len(src) && ((src[after] >= 'a' && src[after] <= 'z') || (src[after] >= 'A' && src[after] <= 'Z')) {
			b.WriteString(src[i:after])
			i = after
			continue
		}
		pos := after
		if pos < len(src) && src[pos] == '*' {
			pos++
		}
		pos = skipWS(src, pos)
		if pos < len(src) && src[pos] == '[' {
			endOpt := findMatchingDelim(src, pos, '[', ']')
			if endOpt < 0 {
				b.WriteString(src[i:after])
				i = after
				continue
			}
			pos = skipWS(src, endOpt+1)
		}
		if pos >= len(src) || src[pos] != '{' {
			b.WriteString(src[i:after])
			i = after
			continue
		}
		endArg := findMatchingDelim(src, pos, '{', '}')
		if endArg < 0 {
			b.WriteString(src[i:after])
			i = after
			continue
		}
		b.WriteString(src[i:start])
		b.WriteString(render(src[pos+1 : endArg]))
		i = endArg + 1
	}
	return b.String()
}

func skipWS(s string, pos int) int {
	for pos < len(s) && (s[pos] == ' ' || s[pos] == '\t' || s[pos] == '\n' || s[pos] == '\r') {
		pos++
	}
	return pos
}

func findMatchingDelim(s string, openPos int, openCh, closeCh byte) int {
	depth := 0
	for i := openPos; i < len(s); i++ {
		if s[i] == '\\' {
			i++
			continue
		}
		switch s[i] {
		case openCh:
			depth++
		case closeCh:
			depth--
			if depth == 0 {
				return i
			}
		}
	}
	return -1
}

func readFileBounded(path string, maxBytes int64) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	return io.ReadAll(io.LimitReader(f, maxBytes))
}
