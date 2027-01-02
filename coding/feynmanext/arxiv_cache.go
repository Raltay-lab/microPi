package feynmanext

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

const (
	defaultArxivBaseURL  = "https://arxiv.org"
	maxFetchedPaperBytes = 128 << 20 // 128 MiB safety cap
)

// errArxivCaptchaOrRateLimit signals that arXiv (or an upstream proxy) returned a
// CAPTCHA, anti-bot challenge, or HTTP 429 rate-limit response rather than paper content.
var errArxivCaptchaOrRateLimit = errors.New("rejected captcha or rate-limit page")

// fastxivDiskSettings captures the subset of FastXiV's `<agentDir>/fastxiv.json`
// read directly from disk without importing the external FastXiV plugin.
type fastxivDiskSettings struct {
	Enabled bool   `json:"enabled"`
	DataDir string `json:"dataDir,omitempty"`
}

func fastxivSettingsPath() string {
	return filepath.Join(AgentDir(), "fastxiv.json")
}

// defaultFastxivDataDir mirrors microPi-Plugins/extensions/fastxiv/settings.go:DefaultDataDir.
func defaultFastxivDataDir() string {
	if env := strings.TrimSpace(os.Getenv("FASTXIV_DATA")); env != "" {
		return env
	}
	if xdg := strings.TrimSpace(os.Getenv("XDG_DATA_HOME")); xdg != "" {
		return filepath.Join(xdg, "fastxiv")
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		return filepath.Join(home, ".local", "share", "fastxiv")
	}
	return filepath.Join(AgentDir(), "fastxiv")
}

// loadFastxivDiskSettings reads `<AgentDir()>/fastxiv.json` and applies
// FASTXIV_DATA, XDG_DATA_HOME, and MICROPI_FASTXIV overrides.
func loadFastxivDiskSettings() fastxivDiskSettings {
	s := fastxivDiskSettings{
		Enabled: false,
		DataDir: defaultFastxivDataDir(),
	}
	if raw, err := os.ReadFile(fastxivSettingsPath()); err == nil {
		var disk fastxivDiskSettings
		if json.Unmarshal(raw, &disk) == nil {
			s.Enabled = disk.Enabled
			if dd := strings.TrimSpace(disk.DataDir); dd != "" {
				s.DataDir = dd
			}
		}
	}
	if env := strings.TrimSpace(os.Getenv("FASTXIV_DATA")); env != "" {
		s.DataDir = env
	}
	if env := strings.ToLower(strings.TrimSpace(os.Getenv("MICROPI_FASTXIV"))); env != "" {
		switch env {
		case "1", "true", "on", "yes", "enabled":
			s.Enabled = true
		case "0", "false", "off", "no", "disabled":
			s.Enabled = false
		}
	}
	return s
}

func fastxivSettingsFileExists() bool {
	info, err := os.Stat(fastxivSettingsPath())
	return err == nil && !info.IsDir()
}

// fastxivLastHarvest reads the saved incremental harvest cursor (`YYYY-MM-DD`) from state.json.
// Mirrors microPi-Plugins/extensions/fastxiv/harvest.go:LastHarvest.
func fastxivLastHarvest(stateFile string) string {
	raw, err := os.ReadFile(stateFile)
	if err != nil {
		return ""
	}
	var st struct {
		LastHarvest string `json:"last_harvest"`
	}
	if err := json.Unmarshal(raw, &st); err != nil {
		return ""
	}
	return strings.TrimSpace(st.LastHarvest)
}

func isExistingDir(path string) bool {
	p := strings.TrimSpace(path)
	if p == "" {
		return false
	}
	info, err := os.Stat(p)
	return err == nil && info.IsDir()
}

func fastxivIsPresentOnDisk(fx fastxivDiskSettings) bool {
	if fx.Enabled || strings.TrimSpace(os.Getenv("FASTXIV_DATA")) != "" || fastxivSettingsFileExists() {
		return true
	}
	return isExistingDir(fx.DataDir)
}

// fastxivCorpusPaper holds the normalized metadata parsed from FastXiV's on-disk corpus Markdown.
// Mirrors microPi-Plugins/extensions/fastxiv/paper.go:Paper.
type fastxivCorpusPaper struct {
	ID          string
	Title       string
	Authors     []string
	MoreAuthors int
	Categories  []string
	Updated     string
	Comments    string
	Journal     string
	DOI         string
	Abstract    string
}

// fastxivCorpusRelPath returns the corpus-relative Markdown path for an arXiv ID (`YYMM/<id>.md`).
// Mirrors microPi-Plugins/extensions/fastxiv/paper.go:RelPath.
func fastxivCorpusRelPath(id string) string {
	number := id
	if idx := strings.LastIndexByte(id, '/'); idx >= 0 {
		number = id[idx+1:]
	}
	month := "0000"
	if len(number) >= 4 {
		month = number[0:4]
	}
	return filepath.Join(month, strings.ReplaceAll(id, "/", "_")+".md")
}

// parseFastxivCorpusMarkdown parses FastXiV's corpus Markdown format back into a fastxivCorpusPaper.
// Byte-compatible with microPi-Plugins/extensions/fastxiv/paper.go:ParseMarkdown.
func parseFastxivCorpusMarkdown(id, text string) fastxivCorpusPaper {
	p := fastxivCorpusPaper{ID: id}
	lines := strings.Split(strings.ReplaceAll(text, "\r\n", "\n"), "\n")
	if len(lines) > 0 {
		p.Title = strings.TrimSpace(strings.TrimLeft(lines[0], "#"))
	}
	inMeta := false
	var body []string
	for _, line := range lines[1:] {
		if len(body) == 0 && !inMeta && line == "" {
			inMeta = true
			continue
		}
		if inMeta {
			if line == "" {
				inMeta = false
				body = append(body, "")
				continue
			}
			key, val, ok := strings.Cut(line, ": ")
			if !ok {
				continue
			}
			switch key {
			case "Authors":
				names := val
				if idx := strings.LastIndex(val, " and "); idx >= 0 && strings.HasSuffix(val, " more") {
					tail := strings.TrimSuffix(val[idx+len(" and "):], " more")
					if n, err := strconv.Atoi(tail); err == nil {
						names = val[:idx]
						p.MoreAuthors = n
					}
				}
				if names != "" {
					p.Authors = strings.Split(names, ", ")
				}
			case "Categories":
				p.Categories = strings.Fields(val)
			case "Updated":
				p.Updated = val
			case "Comments":
				p.Comments = val
			case "Journal":
				p.Journal = val
			case "DOI":
				p.DOI = val
			}
		} else {
			body = append(body, line)
		}
	}
	p.Abstract = strings.TrimSpace(strings.Join(body, "\n"))
	return p
}

// arxivFetchedPaper describes a locally downloaded or cached arXiv PDF, HTML, or LaTeX source bundle.
type arxivFetchedPaper struct {
	ID       string `json:"id"`
	Format   string `json:"format"`
	URL      string `json:"url"`
	Path     string `json:"path"`
	Bytes    int64  `json:"bytes"`
	Cached   bool   `json:"cached,omitempty"`
	Fallback bool   `json:"fallback,omitempty"`
}

// resolveArxivPaperDirs resolves the target write directory and ordered read directories
// for cached arXiv papers. When overrideDir is set (tests), only `<overrideDir>/papers` is used.
func resolveArxivPaperDirs(overrideDir string) (writeDir string, readDirs []string) {
	if ov := strings.TrimSpace(overrideDir); ov != "" {
		dir := filepath.Join(ov, "papers")
		return dir, []string{dir}
	}
	fx := loadFastxivDiskSettings()
	var fxPapers string
	if dd := strings.TrimSpace(fx.DataDir); dd != "" {
		fxPapers = filepath.Join(dd, "papers")
	}
	feynmanPapers := filepath.Join(StateDir(), "papers")

	addUnique := func(dirs []string, candidate string) []string {
		if strings.TrimSpace(candidate) == "" {
			return dirs
		}
		c := filepath.Clean(candidate)
		for _, d := range dirs {
			if filepath.Clean(d) == c {
				return dirs
			}
		}
		return append(dirs, candidate)
	}

	if isExistingDir(fxPapers) {
		readDirs = addUnique(readDirs, fxPapers)
	}
	readDirs = addUnique(readDirs, feynmanPapers)

	if fxPapers != "" && fastxivIsPresentOnDisk(fx) {
		writeDir = fxPapers
	} else {
		writeDir = feynmanPapers
	}
	return writeDir, readDirs
}

func normalizeArxivFetchFormat(raw string) (string, error) {
	f := strings.ToLower(strings.TrimSpace(raw))
	switch f {
	case "", "pdf":
		return "pdf", nil
	case "source", "tex", "src":
		return "source", nil
	case "html":
		return "html", nil
	default:
		return "", fmt.Errorf("unsupported format %q (use pdf, html, or source)", raw)
	}
}

func safeArxivPaperFilename(id, format string) string {
	safe := strings.ReplaceAll(id, "/", "_")
	switch format {
	case "source":
		return safe + ".tar.gz"
	case "html":
		return safe + ".html"
	default:
		return safe + ".pdf"
	}
}

func isHTMLContentType(ct string) bool {
	ct = strings.ToLower(ct)
	return strings.Contains(ct, "text/html") || strings.Contains(ct, "application/xhtml")
}

func isLikelyHTMLBytes(data []byte) bool {
	head := bytes.ToLower(bytes.TrimSpace(data))
	return bytes.HasPrefix(head, []byte("<!doctype html")) ||
		bytes.HasPrefix(head, []byte("<html")) ||
		bytes.HasPrefix(head, []byte("<head")) ||
		bytes.HasPrefix(head, []byte("<!--"))
}

func isFileValidPDF(path string) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer func() { _ = f.Close() }()
	var buf [5]byte
	n, _ := io.ReadFull(f, buf[:])
	return n == 5 && string(buf[:]) == "%PDF-"
}

func isFileLikelyHTML(path string) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer func() { _ = f.Close() }()
	buf := make([]byte, 512)
	n, _ := f.Read(buf)
	return n > 0 && isLikelyHTMLBytes(buf[:n])
}

func isUnavailableHTMLPage(raw []byte) bool {
	if len(raw) > 64*1024 {
		return false
	}
	lower := bytes.ToLower(raw)
	if bytes.Contains(lower, []byte("ltx_document")) {
		return false
	}
	markers := [][]byte{
		[]byte("html is not available"),
		[]byte("html version is not available"),
		[]byte("no html for "),
		[]byte("no html version"),
		[]byte("no html available"),
		[]byte("does not have an html"),
	}
	for _, m := range markers {
		if bytes.Contains(lower, m) {
			return true
		}
	}
	return false
}

func isCaptchaOrRateLimitPage(raw []byte) bool {
	if len(raw) > 32*1024 {
		return false
	}
	lower := bytes.ToLower(raw)
	if bytes.Contains(lower, []byte("ltx_document")) {
		return false
	}
	markers := [][]byte{
		[]byte("verify you are human"),
		[]byte("g-recaptcha"),
		[]byte("recaptcha"),
		[]byte("hcaptcha"),
		[]byte("cf-challenge"),
		[]byte("cf-chl"),
		[]byte("attention required! | cloudflare"),
		[]byte("rate limit exceeded"),
		[]byte("too many requests"),
		[]byte("unusual traffic"),
		[]byte("automated access"),
		[]byte("access denied"),
		[]byte("captcha"),
	}
	for _, m := range markers {
		if bytes.Contains(lower, m) {
			return true
		}
	}
	return false
}

func readCaptchaSnippet(prefix []byte, r io.Reader) bool {
	const limit = 32*1024 + 1
	if len(prefix) >= limit {
		return isCaptchaOrRateLimitPage(prefix[:limit])
	}
	rest, _ := io.ReadAll(io.LimitReader(r, int64(limit-len(prefix))))
	buf := make([]byte, 0, len(prefix)+len(rest))
	buf = append(buf, prefix...)
	buf = append(buf, rest...)
	return isCaptchaOrRateLimitPage(buf)
}

func writeTempAndRename(targetDir, outPath string, writeFn func(*os.File) (int64, error)) (int64, error) {
	f, err := os.CreateTemp(targetDir, filepath.Base(outPath)+".*.tmp")
	if err != nil {
		return 0, err
	}
	tmpPath := f.Name()
	committed := false
	defer func() {
		if !committed {
			_ = os.Remove(tmpPath)
		}
	}()
	n, writeErr := writeFn(f)
	if writeErr != nil {
		_ = f.Close()
		return 0, writeErr
	}
	if err := f.Chmod(0o644); err != nil {
		_ = f.Close()
		return 0, err
	}
	if err := f.Close(); err != nil {
		return 0, err
	}
	if err := os.Rename(tmpPath, outPath); err != nil {
		return 0, err
	}
	committed = true
	return n, nil
}

// fetchArxivPaper checks readDirs (and writeDir if not already listed) for an existing valid cached
// file before downloading from baseURL into writeDir using atomic temp-file + rename writes.
// Ported from f0e5bae9e:coding/fastxivext/fetch.go with two-directory cache support.
func fetchArxivPaper(
	ctx context.Context,
	httpClient *http.Client,
	baseURL, writeDir string,
	readDirs []string,
	rawID, format string,
) (arxivFetchedPaper, error) {
	if strings.TrimSpace(rawID) == "" {
		return arxivFetchedPaper{}, errors.New("arXiv ID is required")
	}
	id, ok := extractArxivIDPreserveVersion(rawID)
	if !ok {
		return arxivFetchedPaper{}, fmt.Errorf("invalid arXiv ID %q", rawID)
	}
	fmtNorm, err := normalizeArxivFetchFormat(format)
	if err != nil {
		return arxivFetchedPaper{}, err
	}
	if strings.TrimSpace(baseURL) == "" {
		baseURL = defaultArxivBaseURL
	}
	baseURL = strings.TrimRight(baseURL, "/")

	targetDir := strings.TrimSpace(writeDir)
	if targetDir == "" {
		targetDir = filepath.Join(StateDir(), "papers")
	}
	if absDir, absErr := filepath.Abs(targetDir); absErr == nil {
		targetDir = absDir
	}

	var dlURL string
	switch fmtNorm {
	case "source":
		dlURL = baseURL + "/e-print/" + id
	case "html":
		dlURL = baseURL + "/html/" + id
	default:
		dlURL = baseURL + "/pdf/" + id + ".pdf"
	}

	filename := safeArxivPaperFilename(id, fmtNorm)

	// Check readDirs in order, then writeDir (deduplicated) so concurrent calls serialized on
	// writeDir hit a newly created writeDir even if it did not exist when readDirs was resolved.
	lookupDirs := make([]string, 0, len(readDirs)+1)
	seen := make(map[string]struct{}, len(readDirs)+1)
	for _, d := range append(append([]string(nil), readDirs...), targetDir) {
		trimmed := strings.TrimSpace(d)
		if trimmed == "" {
			continue
		}
		if absD, absErr := filepath.Abs(trimmed); absErr == nil {
			trimmed = absD
		}
		key := filepath.Clean(trimmed)
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}
		lookupDirs = append(lookupDirs, trimmed)
	}

	for _, dir := range lookupDirs {
		candPath := filepath.Join(dir, filename)
		info, statErr := os.Stat(candPath)
		if statErr != nil || info.IsDir() || info.Size() <= 0 {
			continue
		}
		cacheOK := true
		switch fmtNorm {
		case "pdf":
			cacheOK = isFileValidPDF(candPath)
		case "source":
			cacheOK = !isFileLikelyHTML(candPath)
		case "html":
			if info.Size() <= 64*1024 {
				if raw, readErr := os.ReadFile(candPath); readErr == nil {
					if isUnavailableHTMLPage(raw) {
						_ = os.Remove(candPath)
						fb, fbErr := fetchArxivPaper(ctx, httpClient, baseURL, targetDir, readDirs, id, "pdf")
						if fbErr != nil {
							return arxivFetchedPaper{}, fbErr
						}
						fb.Fallback = true
						return fb, nil
					}
					if isCaptchaOrRateLimitPage(raw) {
						cacheOK = false
					}
				}
			}
		}
		if cacheOK {
			return arxivFetchedPaper{
				ID:     id,
				Format: fmtNorm,
				URL:    dlURL,
				Path:   candPath,
				Bytes:  info.Size(),
				Cached: true,
			}, nil
		}
		_ = os.Remove(candPath)
	}

	if err := os.MkdirAll(targetDir, 0o755); err != nil {
		return arxivFetchedPaper{}, fmt.Errorf("create papers dir: %w", err)
	}
	outPath := filepath.Join(targetDir, filename)

	if httpClient == nil {
		httpClient = &http.Client{Timeout: 60 * time.Second}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, dlURL, nil)
	if err != nil {
		return arxivFetchedPaper{}, err
	}
	req.Header.Set("User-Agent", docReaderUserAgent)

	resp, err := httpClient.Do(req)
	if err != nil {
		return arxivFetchedPaper{}, fmt.Errorf("download %s: %w", dlURL, err)
	}
	defer func() { _ = resp.Body.Close() }()

	// Older papers on arXiv don't have /html/<id> rendered; fall back cleanly to pdf.
	if resp.StatusCode == http.StatusNotFound && fmtNorm == "html" {
		fb, fbErr := fetchArxivPaper(ctx, httpClient, baseURL, targetDir, readDirs, id, "pdf")
		if fbErr != nil {
			return arxivFetchedPaper{}, fbErr
		}
		fb.Fallback = true
		return fb, nil
	}
	// µPi: classify HTTP 429 and 403/503 anti-bot challenge bodies with errArxivCaptchaOrRateLimit
	// so callers (such as paper_read) halt immediately instead of falling through.
	if resp.StatusCode == http.StatusTooManyRequests {
		return arxivFetchedPaper{}, fmt.Errorf("download %s: HTTP %d: %w", dlURL, resp.StatusCode, errArxivCaptchaOrRateLimit)
	}
	if resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusServiceUnavailable {
		if readCaptchaSnippet(nil, resp.Body) {
			return arxivFetchedPaper{}, fmt.Errorf("download %s: HTTP %d: %w", dlURL, resp.StatusCode, errArxivCaptchaOrRateLimit)
		}
		return arxivFetchedPaper{}, fmt.Errorf("download %s: HTTP %d", dlURL, resp.StatusCode)
	}
	if resp.StatusCode != http.StatusOK {
		return arxivFetchedPaper{}, fmt.Errorf("download %s: HTTP %d", dlURL, resp.StatusCode)
	}

	ct := resp.Header.Get("Content-Type")
	switch fmtNorm {
	case "pdf":
		if isHTMLContentType(ct) {
			if readCaptchaSnippet(nil, resp.Body) {
				return arxivFetchedPaper{}, fmt.Errorf("download %s: %w", dlURL, errArxivCaptchaOrRateLimit)
			}
			return arxivFetchedPaper{}, fmt.Errorf("download %s: unexpected HTML response (content-type %q)", dlURL, ct)
		}
		var header [5]byte
		hn, hErr := io.ReadFull(resp.Body, header[:])
		if hErr != nil && hErr != io.ErrUnexpectedEOF && hErr != io.EOF {
			return arxivFetchedPaper{}, fmt.Errorf("read %s: %w", dlURL, hErr)
		}
		if hn < 5 || string(header[:5]) != "%PDF-" {
			if readCaptchaSnippet(header[:hn], resp.Body) {
				return arxivFetchedPaper{}, fmt.Errorf("download %s: %w", dlURL, errArxivCaptchaOrRateLimit)
			}
			return arxivFetchedPaper{}, fmt.Errorf("download %s: response is not a valid PDF (missing %%PDF- header)", dlURL)
		}
		n, err := writeTempAndRename(targetDir, outPath, func(f *os.File) (int64, error) {
			if _, wErr := f.Write(header[:hn]); wErr != nil {
				return 0, fmt.Errorf("write %s: %w", outPath, wErr)
			}
			copied, cErr := io.Copy(f, io.LimitReader(resp.Body, maxFetchedPaperBytes+1-int64(hn)))
			if cErr != nil {
				return 0, fmt.Errorf("write %s: %w", outPath, cErr)
			}
			total := int64(hn) + copied
			if total > maxFetchedPaperBytes {
				return 0, fmt.Errorf("paper exceeds %d byte limit", maxFetchedPaperBytes)
			}
			return total, nil
		})
		if err != nil {
			return arxivFetchedPaper{}, err
		}
		return arxivFetchedPaper{
			ID:     id,
			Format: "pdf",
			URL:    dlURL,
			Path:   outPath,
			Bytes:  n,
		}, nil

	case "source":
		if isHTMLContentType(ct) {
			if readCaptchaSnippet(nil, resp.Body) {
				return arxivFetchedPaper{}, fmt.Errorf("download %s: %w", dlURL, errArxivCaptchaOrRateLimit)
			}
			return arxivFetchedPaper{}, fmt.Errorf("download %s: unexpected HTML response (content-type %q)", dlURL, ct)
		}
		head := make([]byte, 512)
		hn, hErr := io.ReadFull(resp.Body, head)
		if hErr != nil && hErr != io.ErrUnexpectedEOF && hErr != io.EOF {
			return arxivFetchedPaper{}, fmt.Errorf("read %s: %w", dlURL, hErr)
		}
		if hn == 0 {
			return arxivFetchedPaper{}, errors.New("downloaded file was empty")
		}
		if isLikelyHTMLBytes(head[:hn]) {
			if readCaptchaSnippet(head[:hn], resp.Body) {
				return arxivFetchedPaper{}, fmt.Errorf("download %s: %w", dlURL, errArxivCaptchaOrRateLimit)
			}
			return arxivFetchedPaper{}, fmt.Errorf("download %s: unexpected HTML body for source archive", dlURL)
		}
		n, err := writeTempAndRename(targetDir, outPath, func(f *os.File) (int64, error) {
			if _, wErr := f.Write(head[:hn]); wErr != nil {
				return 0, fmt.Errorf("write %s: %w", outPath, wErr)
			}
			copied, cErr := io.Copy(f, io.LimitReader(resp.Body, maxFetchedPaperBytes+1-int64(hn)))
			if cErr != nil {
				return 0, fmt.Errorf("write %s: %w", outPath, cErr)
			}
			total := int64(hn) + copied
			if total > maxFetchedPaperBytes {
				return 0, fmt.Errorf("paper exceeds %d byte limit", maxFetchedPaperBytes)
			}
			return total, nil
		})
		if err != nil {
			return arxivFetchedPaper{}, err
		}
		return arxivFetchedPaper{
			ID:     id,
			Format: "source",
			URL:    dlURL,
			Path:   outPath,
			Bytes:  n,
		}, nil

	default: // "html"
		raw, readErr := io.ReadAll(io.LimitReader(resp.Body, maxFetchedPaperBytes+1))
		if readErr != nil {
			return arxivFetchedPaper{}, fmt.Errorf("read %s: %w", dlURL, readErr)
		}
		if int64(len(raw)) > maxFetchedPaperBytes {
			return arxivFetchedPaper{}, fmt.Errorf("paper exceeds %d byte limit", maxFetchedPaperBytes)
		}
		if len(bytes.TrimSpace(raw)) == 0 {
			return arxivFetchedPaper{}, errors.New("downloaded file was empty")
		}
		if isUnavailableHTMLPage(raw) {
			fb, fbErr := fetchArxivPaper(ctx, httpClient, baseURL, targetDir, readDirs, id, "pdf")
			if fbErr != nil {
				return arxivFetchedPaper{}, fbErr
			}
			fb.Fallback = true
			return fb, nil
		}
		if isCaptchaOrRateLimitPage(raw) {
			return arxivFetchedPaper{}, fmt.Errorf("download %s: %w", dlURL, errArxivCaptchaOrRateLimit)
		}
		n, err := writeTempAndRename(targetDir, outPath, func(f *os.File) (int64, error) {
			written, wErr := f.Write(raw)
			return int64(written), wErr
		})
		if err != nil {
			return arxivFetchedPaper{}, err
		}
		return arxivFetchedPaper{
			ID:     id,
			Format: "html",
			URL:    dlURL,
			Path:   outPath,
			Bytes:  n,
		}, nil
	}
}
