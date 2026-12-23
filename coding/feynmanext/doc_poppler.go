package feynmanext

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/MichaelKinsy/PiG/coding"
	"github.com/MichaelKinsy/PiG/coding/extension"
	"github.com/MichaelKinsy/PiG/internal/codingagent"
)

const (
	pdfInfoToolName        = "pdf_info"
	pdfToImagesToolName    = "pdf_to_images"
	popplerMaxPagesPerCall = 10
	popplerDefaultPages    = 5
	popplerDefaultDPI      = 150
	popplerMinDPI          = 72
	popplerMaxDPI          = 300
	popplerCmdTimeout      = 30 * time.Second
	popplerMaxOutputBytes  = 16 << 20 // 16 MiB stdout safety cap
)

var (
	errPopplerUnavailable = errors.New("poppler-utils binary not found on PATH")

	pdfInfoParamsSchema = json.RawMessage(`{
		"type": "object",
		"properties": {
			"path": {
				"type": "string",
				"description": "Local path to the PDF file."
			}
		},
		"required": ["path"],
		"additionalProperties": false
	}`)

	pdfToImagesParamsSchema = json.RawMessage(`{
		"type": "object",
		"properties": {
			"path": {
				"type": "string",
				"description": "Local path to the PDF file."
			},
			"pages": {
				"type": "string",
				"description": "Optional page number or range (e.g. '1-3' or '2', default '1-5', strictly capped at 10 pages per call)."
			},
			"dpi": {
				"type": "integer",
				"description": "Optional render resolution in DPI (default 150, range 72-300)."
			},
			"out_dir": {
				"type": "string",
				"description": "Optional directory where rendered PNG images should be written."
			}
		},
		"required": ["path"],
		"additionalProperties": false
	}`)
)

type popplerRunFunc func(ctx context.Context, bin string, args ...string) (stdout, stderr []byte, err error)

type popplerConfig struct {
	lookPath func(string) (string, error)
	run      popplerRunFunc
	timeout  time.Duration
}

func (c *popplerConfig) findBin(name string) (string, error) {
	if c != nil && c.lookPath != nil {
		return c.lookPath(name)
	}
	return lookPathFn(name)
}

func (c *popplerConfig) execCmd(ctx context.Context, bin string, args ...string) ([]byte, []byte, error) {
	timeout := popplerCmdTimeout
	if c != nil && c.timeout > 0 {
		timeout = c.timeout
	}
	cmdCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	if c != nil && c.run != nil {
		return c.run(cmdCtx, bin, args...)
	}
	return runPopplerCommand(cmdCtx, bin, args...)
}

func runPopplerCommand(ctx context.Context, bin string, args ...string) ([]byte, []byte, error) {
	cmd := exec.CommandContext(ctx, bin, args...) //nolint:gosec // bin resolved via exec.LookPath; validated args executed directly without a shell
	var stdout, stderr limitedBuffer
	stdout.limit = popplerMaxOutputBytes
	stderr.limit = 64 << 10
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	return stdout.buf.Bytes(), stderr.buf.Bytes(), err
}

type limitedBuffer struct {
	buf   bytes.Buffer
	limit int
}

func (l *limitedBuffer) Write(p []byte) (int, error) {
	if l.limit <= 0 {
		return len(p), nil
	}
	remaining := l.limit - l.buf.Len()
	if remaining <= 0 {
		return len(p), nil
	}
	if len(p) > remaining {
		_, _ = l.buf.Write(p[:remaining])
		return len(p), nil
	}
	return l.buf.Write(p)
}

// parsePageRange parses a 1-based PDF page spec such as "", "3", "2-6", or "4-".
func parsePageRange(spec string) (first, last int, err error) {
	s := strings.TrimSpace(spec)
	if s == "" {
		return 0, 0, nil
	}
	if !strings.Contains(s, "-") {
		n, convErr := strconv.Atoi(s)
		if convErr != nil || n < 1 {
			return 0, 0, fmt.Errorf("invalid page specification %q (use e.g. '3' or '1-5')", spec)
		}
		return n, n, nil
	}
	parts := strings.Split(s, "-")
	if len(parts) != 2 {
		return 0, 0, fmt.Errorf("invalid page range %q (use e.g. '1-5')", spec)
	}
	startStr := strings.TrimSpace(parts[0])
	endStr := strings.TrimSpace(parts[1])
	if startStr == "" {
		return 0, 0, fmt.Errorf("invalid page range %q: missing start page", spec)
	}
	first, convErr := strconv.Atoi(startStr)
	if convErr != nil || first < 1 {
		return 0, 0, fmt.Errorf("invalid start page in %q", spec)
	}
	if endStr == "" {
		return first, 0, nil
	}
	last, convErr = strconv.Atoi(endStr)
	if convErr != nil || last < first {
		return 0, 0, fmt.Errorf("invalid end page in %q (must be >= %d)", spec, first)
	}
	return first, last, nil
}

// extractPDFTextWithPoppler runs host pdftotext on a local PDF file.
// Returns errPopplerUnavailable (wrapped with actionable guidance) when pdftotext is absent.
func extractPDFTextWithPoppler(ctx context.Context, cfg *popplerConfig, path, pageRange string) (string, error) {
	bin, err := cfg.findBin("pdftotext")
	if err != nil {
		return "", fmt.Errorf("%w: pdftotext is not installed on PATH; install poppler-utils (e.g. apt install poppler-utils or brew install poppler) or configure a PDF MCP server", errPopplerUnavailable)
	}
	info, statErr := os.Stat(path)
	if statErr != nil {
		return "", fmt.Errorf("stat PDF %q: %w", path, statErr)
	}
	if info.IsDir() {
		return "", fmt.Errorf("%q is a directory, not a PDF file", path)
	}

	first, last, err := parsePageRange(pageRange)
	if err != nil {
		return "", err
	}
	var args []string
	if first > 0 {
		args = append(args, "-f", strconv.Itoa(first))
	}
	if last > 0 {
		args = append(args, "-l", strconv.Itoa(last))
	}
	args = append(args, path, "-")

	stdout, stderr, runErr := cfg.execCmd(ctx, bin, args...)
	if runErr != nil {
		msg := strings.TrimSpace(string(stderr))
		if msg != "" {
			return "", fmt.Errorf("pdftotext failed: %w (%s)", runErr, msg)
		}
		return "", fmt.Errorf("pdftotext failed: %w", runErr)
	}

	text := strings.ReplaceAll(string(stdout), "\r\n", "\n")
	text = strings.ReplaceAll(text, "\f", "\n\n")
	text = cleanMarkdownSpacing(text)
	if text == "" {
		return "", errors.New("pdftotext returned no extractable text (PDF may be scanned/image-only; try pdf_to_images or a PDF MCP server)")
	}
	return text, nil
}

func (e *feynmanExt) pdfInfoTool() extension.ToolDefinition {
	return extension.ToolDefinition{
		Name:          pdfInfoToolName,
		Label:         "PDF Info",
		Description:   "Inspect PDF metadata and page count using host pdfinfo (poppler-utils).",
		PromptSnippet: "Inspect local PDF page count and metadata via host pdfinfo.",
		Parameters:    pdfInfoParamsSchema,
		ExecutionMode: "parallel",
		DefaultActive: new(false),
		Annotations:   &extension.ToolAnnotations{ReadOnlyHint: new(true)},
		Execute: func(ctx context.Context, _ string, raw json.RawMessage, _ extension.AgentToolUpdateCallback) (extension.AgentToolResult, error) {
			return executePDFInfo(ctx, raw, e.poppler)
		},
	}
}

func (e *feynmanExt) pdfToImagesTool() extension.ToolDefinition {
	return extension.ToolDefinition{
		Name:          pdfToImagesToolName,
		Label:         "PDF to Images",
		Description:   "Render PDF pages to PNG images using host pdftoppm (poppler-utils), capped at 10 pages per call.",
		PromptSnippet: "Render up to 10 PDF pages to PNG images via host pdftoppm.",
		PromptGuidelines: []string{
			"Prefer read(path, question: \"...\") when inspecting rendered PDF PNGs so isolated vision checks add zero image tokens to the main context/KV cache and avoid image pruning, and batch multiple read(path, question: \"...\") calls in one response when inspecting several pages; omit question only for 1-2 key pages needing raw visual inspection.",
		},
		Parameters:    pdfToImagesParamsSchema,
		ExecutionMode: "parallel",
		DefaultActive: new(false),
		Annotations:   &extension.ToolAnnotations{ReadOnlyHint: new(true)},
		Execute: func(ctx context.Context, _ string, raw json.RawMessage, _ extension.AgentToolUpdateCallback) (extension.AgentToolResult, error) {
			return executePDFToImages(ctx, raw, e.poppler)
		},
	}
}

type pdfInfoResult struct {
	Path      string            `json:"path"`
	Pages     int               `json:"pages,omitempty"`
	Title     string            `json:"title,omitempty"`
	Author    string            `json:"author,omitempty"`
	Creator   string            `json:"creator,omitempty"`
	Producer  string            `json:"producer,omitempty"`
	PageSize  string            `json:"pageSize,omitempty"`
	Encrypted string            `json:"encrypted,omitempty"`
	Version   string            `json:"pdfVersion,omitempty"`
	Fields    map[string]string `json:"fields,omitempty"`
}

func executePDFInfo(ctx context.Context, raw json.RawMessage, cfg *popplerConfig) (extension.AgentToolResult, error) {
	var args struct {
		Path string `json:"path"`
	}
	if err := json.Unmarshal(raw, &args); err != nil {
		return extension.AgentToolResult{}, fmt.Errorf("invalid pdf_info arguments: %w", err)
	}
	resolved, err := resolveLocalDocPath(ctx, args.Path)
	if err != nil {
		return extension.AgentToolResult{}, err
	}
	info, err := runPDFInfo(ctx, cfg, resolved)
	if err != nil {
		return extension.AgentToolResult{}, err
	}
	return jsonToolResult(info)
}

func runPDFInfo(ctx context.Context, cfg *popplerConfig, resolvedPath string) (pdfInfoResult, error) {
	bin, err := cfg.findBin("pdfinfo")
	if err != nil {
		return pdfInfoResult{}, fmt.Errorf("%w: pdfinfo is not installed on PATH; install poppler-utils or configure a PDF MCP server", errPopplerUnavailable)
	}
	st, err := os.Stat(resolvedPath)
	if err != nil {
		return pdfInfoResult{}, fmt.Errorf("stat PDF %q: %w", resolvedPath, err)
	}
	if st.IsDir() {
		return pdfInfoResult{}, fmt.Errorf("%q is a directory, not a PDF file", resolvedPath)
	}

	stdout, stderr, runErr := cfg.execCmd(ctx, bin, resolvedPath)
	if runErr != nil {
		msg := strings.TrimSpace(string(stderr))
		if msg != "" {
			return pdfInfoResult{}, fmt.Errorf("pdfinfo failed: %w (%s)", runErr, msg)
		}
		return pdfInfoResult{}, fmt.Errorf("pdfinfo failed: %w", runErr)
	}

	fields := make(map[string]string)
	for _, line := range strings.Split(strings.ReplaceAll(string(stdout), "\r\n", "\n"), "\n") {
		k, v, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		k = strings.TrimSpace(k)
		v = strings.TrimSpace(v)
		if k != "" {
			fields[k] = v
		}
	}

	res := pdfInfoResult{
		Path:      resolvedPath,
		Title:     fields["Title"],
		Author:    fields["Author"],
		Creator:   fields["Creator"],
		Producer:  fields["Producer"],
		PageSize:  fields["Page size"],
		Encrypted: fields["Encrypted"],
		Version:   fields["PDF version"],
		Fields:    fields,
	}
	if pStr, ok := fields["Pages"]; ok {
		if n, err := strconv.Atoi(strings.TrimSpace(pStr)); err == nil && n >= 0 {
			res.Pages = n
		}
	}
	return res, nil
}

type pdfToImagesResult struct {
	Path      string   `json:"path"`
	Pages     string   `json:"pages"`
	FirstPage int      `json:"firstPage"`
	LastPage  int      `json:"lastPage"`
	DPI       int      `json:"dpi"`
	OutDir    string   `json:"outDir"`
	Images    []string `json:"images"`
}

func executePDFToImages(ctx context.Context, raw json.RawMessage, cfg *popplerConfig) (extension.AgentToolResult, error) {
	var args struct {
		Path   string `json:"path"`
		Pages  string `json:"pages,omitempty"`
		DPI    *int   `json:"dpi,omitempty"`
		OutDir string `json:"out_dir,omitempty"`
	}
	if err := json.Unmarshal(raw, &args); err != nil {
		return extension.AgentToolResult{}, fmt.Errorf("invalid pdf_to_images arguments: %w", err)
	}
	resolved, err := resolveLocalDocPath(ctx, args.Path)
	if err != nil {
		return extension.AgentToolResult{}, err
	}

	bin, err := cfg.findBin("pdftoppm")
	if err != nil {
		return extension.AgentToolResult{}, fmt.Errorf("%w: pdftoppm is not installed on PATH; install poppler-utils or configure a PDF MCP server", errPopplerUnavailable)
	}
	st, err := os.Stat(resolved)
	if err != nil {
		return extension.AgentToolResult{}, fmt.Errorf("stat PDF %q: %w", resolved, err)
	}
	if st.IsDir() {
		return extension.AgentToolResult{}, fmt.Errorf("%q is a directory, not a PDF file", resolved)
	}

	first, last, err := parsePageRange(args.Pages)
	if err != nil {
		return extension.AgentToolResult{}, err
	}
	if first == 0 {
		first = 1
		last = popplerDefaultPages
		if info, infoErr := runPDFInfo(ctx, cfg, resolved); infoErr == nil && info.Pages > 0 && info.Pages < last {
			last = info.Pages
		}
	} else if last == 0 {
		last = first + popplerMaxPagesPerCall - 1
		if info, infoErr := runPDFInfo(ctx, cfg, resolved); infoErr == nil && info.Pages > 0 {
			if first > info.Pages {
				return extension.AgentToolResult{}, fmt.Errorf("requested start page %d exceeds PDF page count (%d)", first, info.Pages)
			}
			if info.Pages < last {
				last = info.Pages
			}
		}
	}

	pageCount := last - first + 1
	if pageCount <= 0 {
		return extension.AgentToolResult{}, fmt.Errorf("invalid page range %d-%d", first, last)
	}
	if pageCount > popplerMaxPagesPerCall {
		return extension.AgentToolResult{}, fmt.Errorf("pdf_to_images is capped at %d pages per call (requested %d pages: %d-%d); specify a smaller pages range", popplerMaxPagesPerCall, pageCount, first, last)
	}

	dpi := clampInt(args.DPI, popplerDefaultDPI, popplerMinDPI, popplerMaxDPI)
	outDir, err := resolvePDFImagesOutDir(ctx, args.OutDir, resolved, first, last, dpi)
	if err != nil {
		return extension.AgentToolResult{}, err
	}
	if err := os.MkdirAll(outDir, 0o700); err != nil {
		return extension.AgentToolResult{}, fmt.Errorf("create pdf_to_images out_dir: %w", err)
	}

	filePrefix := fmt.Sprintf("page-%d-%d", first, last)
	matchPrefix := filePrefix + "-"
	if prevEntries, readErr := os.ReadDir(outDir); readErr == nil {
		for _, ent := range prevEntries {
			if ent.IsDir() {
				continue
			}
			name := ent.Name()
			if strings.HasPrefix(name, matchPrefix) && strings.HasSuffix(strings.ToLower(name), ".png") {
				_ = os.Remove(filepath.Join(outDir, name))
			}
		}
	}

	prefix := filepath.Join(outDir, filePrefix)
	cmdArgs := []string{
		"-png",
		"-r", strconv.Itoa(dpi),
		"-f", strconv.Itoa(first),
		"-l", strconv.Itoa(last),
		resolved,
		prefix,
	}
	_, stderr, runErr := cfg.execCmd(ctx, bin, cmdArgs...)
	if runErr != nil {
		msg := strings.TrimSpace(string(stderr))
		if msg != "" {
			return extension.AgentToolResult{}, fmt.Errorf("pdftoppm failed: %w (%s)", runErr, msg)
		}
		return extension.AgentToolResult{}, fmt.Errorf("pdftoppm failed: %w", runErr)
	}

	entries, err := os.ReadDir(outDir)
	if err != nil {
		return extension.AgentToolResult{}, err
	}
	var matches []string
	for _, ent := range entries {
		if ent.IsDir() {
			continue
		}
		name := ent.Name()
		if strings.HasPrefix(name, matchPrefix) && strings.HasSuffix(strings.ToLower(name), ".png") {
			matches = append(matches, filepath.Join(outDir, name))
		}
	}
	sort.Strings(matches)

	return jsonToolResult(pdfToImagesResult{
		Path:      resolved,
		Pages:     fmt.Sprintf("%d-%d", first, last),
		FirstPage: first,
		LastPage:  last,
		DPI:       dpi,
		OutDir:    outDir,
		Images:    matches,
	})
}

func resolveLocalDocPath(ctx context.Context, rawPath string) (string, error) {
	trimmed := strings.TrimSpace(rawPath)
	if trimmed == "" {
		return "", errors.New("path is required")
	}
	if strings.ContainsRune(trimmed, '\x00') {
		return "", errors.New("path contains NUL byte")
	}
	cwd := sessionCWD(coding.SessionFromContext(ctx))
	resolved, err := codingagent.ResolvePath(trimmed, cwd)
	if err != nil {
		return "", fmt.Errorf("resolve path %q: %w", rawPath, err)
	}
	return resolved, nil
}

func resolvePDFImagesOutDir(ctx context.Context, rawOutDir, pdfPath string, first, last, dpi int) (string, error) {
	if trimmed := strings.TrimSpace(rawOutDir); trimmed != "" {
		if strings.ContainsRune(trimmed, '\x00') {
			return "", errors.New("out_dir contains NUL byte")
		}
		expanded := codingagent.ExpandTildePath(trimmed)
		if filepath.IsAbs(expanded) {
			return filepath.Clean(expanded), nil
		}
		baseDir := sessionCWD(coding.SessionFromContext(ctx))
		if strings.TrimSpace(baseDir) == "" {
			wd, err := os.Getwd()
			if err != nil {
				return "", fmt.Errorf("resolve working directory: %w", err)
			}
			baseDir = wd
		}
		cleanBase := filepath.Clean(baseDir)
		joined := filepath.Clean(filepath.Join(cleanBase, expanded))
		rel, err := filepath.Rel(cleanBase, joined)
		if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return "", fmt.Errorf("relative out_dir %q escapes workspace directory", rawOutDir)
		}
		return joined, nil
	}
	sum := sha256.Sum256([]byte(fmt.Sprintf("%s:%d-%d@%d", pdfPath, first, last, dpi)))
	key := hex.EncodeToString(sum[:8])
	return filepath.Join(StateDir(), "pdf-images", key), nil
}

// ensurePopplerToolsRegistered conditionally registers pdf_info and pdf_to_images inside OnSessionStart
// only when the host binaries exist on PATH and no other extension or MCP already registered those names.
func (e *feynmanExt) ensurePopplerToolsRegistered(sess *coding.Session) []string {
	e.regMu.Lock()
	defer e.regMu.Unlock()

	existing := make(map[string]struct{})
	for _, info := range collectAllTools(e.pi, sess) {
		existing[info.Name] = struct{}{}
	}

	var registered []string

	if e.pdfInfoRegistered {
		registered = append(registered, pdfInfoToolName)
	} else if _, exists := existing[pdfInfoToolName]; !exists {
		if _, err := e.poppler.findBin("pdfinfo"); err == nil {
			e.pi.RegisterTool(e.pdfInfoTool())
			e.pdfInfoRegistered = true
			registered = append(registered, pdfInfoToolName)
		}
	}

	if e.pdfToImagesRegistered {
		registered = append(registered, pdfToImagesToolName)
	} else if _, exists := existing[pdfToImagesToolName]; !exists {
		if _, err := e.poppler.findBin("pdftoppm"); err == nil {
			e.pi.RegisterTool(e.pdfToImagesTool())
			e.pdfToImagesRegistered = true
			registered = append(registered, pdfToImagesToolName)
		}
	}

	return registered
}

// Ensure io import is used only if needed — keep helper clean.
var _ io.Writer = (*limitedBuffer)(nil)
