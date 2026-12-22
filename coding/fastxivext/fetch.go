package fastxivext

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	stdhtml "html"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/MichaelKinsy/PiG/ai"
	"github.com/MichaelKinsy/PiG/coding/extension"
)

const (
	defaultArxivBaseURL  = "https://arxiv.org"
	maxFetchedPaperBytes = 128 << 20 // 128 MiB safety cap
)

var (
	newArxivIDRe = regexp.MustCompile(`^[0-9]{4}\.[0-9]{4,5}(v[0-9]+)?$`)
	oldArxivIDRe = regexp.MustCompile(`^[a-z-]+(\.[A-Z]{2})?/[0-9]{7}(v[0-9]+)?$`)
	scriptRe     = regexp.MustCompile(`(?is)<(script|style|nav|header|footer|noscript)\b[^>]*>.*?</(script|style|nav|header|footer|noscript)>`)
	blockBreakRe = regexp.MustCompile(`(?i)</?(p|div|section|article|h[1-6]|li|tr|br|blockquote|pre)\b[^>]*>`)
	anyTagRe     = regexp.MustCompile(`(?s)<[^>]+>`)
	multiNLRe    = regexp.MustCompile(`\n{3,}`)
)

// FetchedPaper describes a locally downloaded arXiv PDF, HTML, readable text/markdown, or LaTeX source bundle.
type FetchedPaper struct {
	ID       string `json:"id"`
	Format   string `json:"format"`
	URL      string `json:"url"`
	Path     string `json:"path"`
	Bytes    int64  `json:"bytes"`
	Cached   bool   `json:"cached,omitempty"`
	Fallback bool   `json:"fallback,omitempty"`
}

func normalizeArxivID(raw string) (string, error) {
	id := strings.TrimSpace(raw)
	if len(id) >= 6 && strings.EqualFold(id[:6], "arxiv:") {
		id = strings.TrimSpace(id[6:])
	}
	if id == "" {
		return "", errors.New("arXiv ID is required")
	}
	if strings.Contains(id, "..") || strings.ContainsAny(id, " \t\r\n\\") {
		return "", fmt.Errorf("invalid arXiv ID %q", raw)
	}
	if !newArxivIDRe.MatchString(id) && !oldArxivIDRe.MatchString(id) {
		return "", fmt.Errorf("invalid arXiv ID %q", raw)
	}
	return id, nil
}

func normalizeFetchFormat(raw string) (string, error) {
	f := strings.ToLower(strings.TrimSpace(raw))
	switch f {
	case "", "pdf":
		return "pdf", nil
	case "source", "tex", "src":
		return "source", nil
	case "html":
		return "html", nil
	case "text", "txt", "md", "markdown":
		return "text", nil
	default:
		return "", fmt.Errorf("unsupported format %q (use pdf, html, text, or source)", raw)
	}
}

func safePaperFilename(id, format string) string {
	safe := strings.ReplaceAll(id, "/", "_")
	switch format {
	case "source":
		return safe + ".tar.gz"
	case "html":
		return safe + ".html"
	case "text":
		return safe + ".md"
	default:
		return safe + ".pdf"
	}
}

// htmlToReadableText strips scripts/styles/tags from arXiv HTML into compact readable text.
func htmlToReadableText(raw []byte) string {
	s := scriptRe.ReplaceAllString(string(raw), "\n")
	s = blockBreakRe.ReplaceAllString(s, "\n")
	s = anyTagRe.ReplaceAllString(s, " ")
	s = stdhtml.UnescapeString(s)
	lines := strings.Split(s, "\n")
	cleaned := make([]string, 0, len(lines))
	for _, line := range lines {
		line = strings.Join(strings.Fields(line), " ")
		if line != "" {
			cleaned = append(cleaned, line)
		} else if len(cleaned) > 0 && cleaned[len(cleaned)-1] != "" {
			cleaned = append(cleaned, "")
		}
	}
	out := strings.TrimSpace(strings.Join(cleaned, "\n"))
	return multiNLRe.ReplaceAllString(out, "\n\n") + "\n"
}

// FetchPaper downloads an arXiv paper's PDF, HTML, extracted readable text (.md), or LaTeX source
// archive into destDir (defaulting to <dataDir>/papers). Existing non-empty files are reused.
// For html/text requests, HTTP 404 falls back automatically to pdf for older papers without HTML.
func FetchPaper(ctx context.Context, client *http.Client, baseURL, dataDir, rawID, format, destDir string) (FetchedPaper, error) {
	id, err := normalizeArxivID(rawID)
	if err != nil {
		return FetchedPaper{}, err
	}
	fmtNorm, err := normalizeFetchFormat(format)
	if err != nil {
		return FetchedPaper{}, err
	}
	if strings.TrimSpace(baseURL) == "" {
		baseURL = defaultArxivBaseURL
	}
	baseURL = strings.TrimRight(baseURL, "/")

	targetDir := strings.TrimSpace(destDir)
	if targetDir == "" {
		targetDir = filepath.Join(dataDir, "papers")
	}
	if err := os.MkdirAll(targetDir, 0o755); err != nil {
		return FetchedPaper{}, fmt.Errorf("create papers dir: %w", err)
	}

	var dlURL string
	switch fmtNorm {
	case "source":
		dlURL = baseURL + "/e-print/" + id
	case "html", "text":
		dlURL = baseURL + "/html/" + id
	default:
		dlURL = baseURL + "/pdf/" + id + ".pdf"
	}

	outPath := filepath.Join(targetDir, safePaperFilename(id, fmtNorm))
	if info, statErr := os.Stat(outPath); statErr == nil && !info.IsDir() && info.Size() > 0 {
		return FetchedPaper{
			ID:     id,
			Format: fmtNorm,
			URL:    dlURL,
			Path:   outPath,
			Bytes:  info.Size(),
			Cached: true,
		}, nil
	}

	if client == nil {
		client = &http.Client{Timeout: 60 * time.Second}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, dlURL, nil)
	if err != nil {
		return FetchedPaper{}, err
	}
	req.Header.Set("User-Agent", "microPi-fastxiv/1.0")

	resp, err := client.Do(req)
	if err != nil {
		return FetchedPaper{}, fmt.Errorf("download %s: %w", dlURL, err)
	}
	defer resp.Body.Close()

	// Older papers on arXiv don't have /html/<id> rendered; fall back cleanly to pdf.
	if resp.StatusCode == http.StatusNotFound && (fmtNorm == "html" || fmtNorm == "text") {
		fb, fbErr := FetchPaper(ctx, client, baseURL, dataDir, id, "pdf", targetDir)
		if fbErr != nil {
			return FetchedPaper{}, fbErr
		}
		fb.Fallback = true
		return fb, nil
	}
	if resp.StatusCode != http.StatusOK {
		return FetchedPaper{}, fmt.Errorf("download %s: HTTP %d", dlURL, resp.StatusCode)
	}

	if fmtNorm == "text" {
		raw, readErr := io.ReadAll(io.LimitReader(resp.Body, maxFetchedPaperBytes+1))
		if readErr != nil {
			return FetchedPaper{}, fmt.Errorf("read %s: %w", dlURL, readErr)
		}
		if int64(len(raw)) > maxFetchedPaperBytes {
			return FetchedPaper{}, fmt.Errorf("paper exceeds %d byte limit", maxFetchedPaperBytes)
		}
		text := htmlToReadableText(raw)
		if strings.TrimSpace(text) == "" {
			return FetchedPaper{}, errors.New("extracted text was empty")
		}
		tmpPath := outPath + ".tmp"
		if err := os.WriteFile(tmpPath, []byte(text), 0o644); err != nil {
			return FetchedPaper{}, err
		}
		if err := os.Rename(tmpPath, outPath); err != nil {
			_ = os.Remove(tmpPath)
			return FetchedPaper{}, err
		}
		return FetchedPaper{
			ID:     id,
			Format: "text",
			URL:    dlURL,
			Path:   outPath,
			Bytes:  int64(len(text)),
		}, nil
	}

	tmpPath := outPath + ".tmp"
	f, err := os.OpenFile(tmpPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		return FetchedPaper{}, err
	}
	n, copyErr := io.Copy(f, io.LimitReader(resp.Body, maxFetchedPaperBytes+1))
	closeErr := f.Close()
	if copyErr != nil {
		_ = os.Remove(tmpPath)
		return FetchedPaper{}, fmt.Errorf("write %s: %w", outPath, copyErr)
	}
	if closeErr != nil {
		_ = os.Remove(tmpPath)
		return FetchedPaper{}, closeErr
	}
	if n > maxFetchedPaperBytes {
		_ = os.Remove(tmpPath)
		return FetchedPaper{}, fmt.Errorf("paper exceeds %d byte limit", maxFetchedPaperBytes)
	}
	if n == 0 {
		_ = os.Remove(tmpPath)
		return FetchedPaper{}, errors.New("downloaded file was empty")
	}
	if err := os.Rename(tmpPath, outPath); err != nil {
		_ = os.Remove(tmpPath)
		return FetchedPaper{}, err
	}
	return FetchedPaper{
		ID:     id,
		Format: fmtNorm,
		URL:    dlURL,
		Path:   outPath,
		Bytes:  n,
	}, nil
}

func makeFetchTool(ctrl *controller) extension.ToolDefinition {
	return extension.ToolDefinition{
		Name:          "arxiv_fetch",
		Label:         "arXiv Fetch",
		Description:   "Download an arXiv paper locally as readable text (.md extracted from arXiv HTML), raw HTML, PDF, or LaTeX source bundle (defaults to <fastxiv dataDir>/papers). html/text fall back to pdf if arXiv has no HTML version.",
		ExecutionMode: "parallel",
		DefaultActive: new(false),
		Parameters: json.RawMessage(`{
			"type": "object",
			"properties": {
				"id": {"type": "string", "description": "arXiv ID, e.g. 2408.11850 or hep-th/9901001."},
				"format": {"type": "string", "enum": ["text", "html", "pdf", "source"], "description": "Download format: text (readable .md from arXiv HTML), html, pdf (default), or source (LaTeX e-print archive)."},
				"destDir": {"type": "string", "description": "Optional destination directory (defaults to <dataDir>/papers)."}
			},
			"required": ["id"]
		}`),
		Execute: func(ctx context.Context, _ string, params json.RawMessage, _ extension.AgentToolUpdateCallback) (extension.AgentToolResult, error) {
			var args struct {
				ID      string `json:"id"`
				Format  string `json:"format"`
				DestDir string `json:"destDir"`
			}
			if err := json.Unmarshal(params, &args); err != nil {
				return extension.AgentToolResult{}, fmt.Errorf("invalid arguments: %w", err)
			}
			s := LoadSettings()
			res, err := FetchPaper(ctx, ctrl.httpClient, ctrl.arxivBaseURL, s.DataDir, args.ID, args.Format, args.DestDir)
			if err != nil {
				return extension.AgentToolResult{}, err
			}
			status := "Downloaded"
			if res.Cached {
				status = "Cached"
			} else if res.Fallback {
				status = "Downloaded (HTML unavailable, fell back to PDF)"
			}
			text := fmt.Sprintf("%s %s (%s, %d bytes): %s", status, res.ID, res.Format, res.Bytes, res.Path)
			return extension.AgentToolResult{
				Content: []ai.ToolResultMessageContent{ai.TextContent{Text: text}},
				Details: res,
			}, nil
		},
	}
}
