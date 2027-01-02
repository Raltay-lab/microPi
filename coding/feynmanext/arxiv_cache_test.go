package feynmanext

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
)

// formatFastxivCorpusMarkdown mirrors microPi-Plugins/extensions/fastxiv/paper.go:ToMarkdown
// for round-trip compatibility tests without adding unused production code.
func formatFastxivCorpusMarkdown(p fastxivCorpusPaper) string {
	var b strings.Builder
	b.Grow(len(p.Abstract) + 512)
	b.WriteString("# ")
	b.WriteString(strings.TrimSpace(strings.TrimLeft(p.Title, "#")))
	b.WriteString("\n\n")
	if len(p.Authors) > 0 {
		b.WriteString("Authors: ")
		b.WriteString(strings.Join(p.Authors, ", "))
		if p.MoreAuthors > 0 {
			fmt.Fprintf(&b, " and %d more", p.MoreAuthors)
		}
		b.WriteByte('\n')
	}
	b.WriteString("Categories: ")
	b.WriteString(strings.Join(p.Categories, " "))
	b.WriteByte('\n')
	if p.Updated != "" {
		fmt.Fprintf(&b, "Updated: %s\n", p.Updated)
	}
	if p.Comments != "" {
		fmt.Fprintf(&b, "Comments: %s\n", p.Comments)
	}
	if p.Journal != "" {
		fmt.Fprintf(&b, "Journal: %s\n", p.Journal)
	}
	if p.DOI != "" {
		fmt.Fprintf(&b, "DOI: %s\n", p.DOI)
	}
	b.WriteByte('\n')
	b.WriteString(strings.TrimSpace(strings.TrimLeft(p.Abstract, "#`~")))
	b.WriteByte('\n')
	return b.String()
}

// µPi: guards fastxivDiskSettings, fastxivSettingsFileExists, and fastxivLastHarvest
// matching FastXiV's on-disk settings/state layout and env precedence.
func TestFastxivDiskSettingsAndLastHarvest(t *testing.T) {
	agentDir, _ := setupIsolatedFeynmanDirs(t)
	xdgData := t.TempDir()
	t.Setenv("FASTXIV_DATA", "")
	t.Setenv("XDG_DATA_HOME", xdgData)
	t.Setenv("MICROPI_FASTXIV", "")

	if fastxivSettingsFileExists() {
		t.Fatal("expected fastxivSettingsFileExists() == false before creating fastxiv.json")
	}
	gotDefault := loadFastxivDiskSettings()
	if gotDefault.Enabled {
		t.Fatal("expected Enabled == false by default")
	}
	wantXDGDir := filepath.Join(xdgData, "fastxiv")
	if gotDefault.DataDir != wantXDGDir {
		t.Fatalf("DataDir = %q, want %q", gotDefault.DataDir, wantXDGDir)
	}

	customDir := filepath.Join(t.TempDir(), "fx-custom")
	cfgPath := filepath.Join(agentDir, "fastxiv.json")
	if err := os.WriteFile(cfgPath, []byte(fmt.Sprintf(`{"enabled":true,"dataDir":%q}`, customDir)), 0o600); err != nil {
		t.Fatal(err)
	}
	if !fastxivSettingsFileExists() {
		t.Fatal("expected fastxivSettingsFileExists() == true after writing fastxiv.json")
	}
	gotDisk := loadFastxivDiskSettings()
	if !gotDisk.Enabled || gotDisk.DataDir != customDir {
		t.Fatalf("loadFastxivDiskSettings() = %+v, want enabled=true dataDir=%q", gotDisk, customDir)
	}

	envDir := t.TempDir()
	t.Setenv("FASTXIV_DATA", envDir)
	t.Setenv("MICROPI_FASTXIV", "0")
	gotEnv := loadFastxivDiskSettings()
	if gotEnv.Enabled || gotEnv.DataDir != envDir {
		t.Fatalf("env override failed: got %+v, want enabled=false dataDir=%q", gotEnv, envDir)
	}

	stateFile := filepath.Join(t.TempDir(), "state.json")
	if got := fastxivLastHarvest(stateFile); got != "" {
		t.Fatalf("expected empty last harvest for missing file, got %q", got)
	}
	if err := os.WriteFile(stateFile, []byte(`{"last_harvest":" 2026-12-01 "}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := fastxivLastHarvest(stateFile); got != "2026-12-01" {
		t.Fatalf("fastxivLastHarvest = %q, want 2026-12-01", got)
	}
}

// µPi: guards two-directory paper cache resolution across absent, disabled/uninstalled,
// and enabled FastXiV configurations plus test overrides.
func TestResolveArxivPaperDirsAndTwoDirCache(t *testing.T) {
	t.Run("override dir isolates read and write", func(t *testing.T) {
		setupIsolatedFeynmanDirs(t)
		ov := t.TempDir()
		writeDir, readDirs := resolveArxivPaperDirs(ov)
		want := filepath.Join(ov, "papers")
		if writeDir != want || !slices.Equal(readDirs, []string{want}) {
			t.Fatalf("got write=%q read=%v, want %q", writeDir, readDirs, want)
		}
	})

	t.Run("fastxiv absent writes and reads feynman state dir", func(t *testing.T) {
		setupIsolatedFeynmanDirs(t)
		t.Setenv("FASTXIV_DATA", "")
		t.Setenv("XDG_DATA_HOME", t.TempDir())
		t.Setenv("MICROPI_FASTXIV", "")

		var hits atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/pdf/2501.00001.pdf" {
				hits.Add(1)
				w.Header().Set("Content-Type", "application/pdf")
				_, _ = w.Write([]byte("%PDF-1.4\nfeynman-only"))
				return
			}
			http.NotFound(w, r)
		}))
		defer srv.Close()

		writeDir, readDirs := resolveArxivPaperDirs("")
		wantFeynman := filepath.Join(StateDir(), "papers")
		if writeDir != wantFeynman || !slices.Equal(readDirs, []string{wantFeynman}) {
			t.Fatalf("got write=%q read=%v, want %q", writeDir, readDirs, wantFeynman)
		}
		got, err := fetchArxivPaper(context.Background(), srv.Client(), srv.URL, writeDir, readDirs, "2501.00001", "pdf")
		if err != nil {
			t.Fatalf("fetchArxivPaper: %v", err)
		}
		if got.Cached || got.Path != filepath.Join(wantFeynman, "2501.00001.pdf") || hits.Load() != 1 {
			t.Fatalf("unexpected fetch result: %+v hits=%d", got, hits.Load())
		}
	})

	t.Run("disabled or uninstalled fastxiv papers dir is still reused on read", func(t *testing.T) {
		setupIsolatedFeynmanDirs(t)
		xdgData := t.TempDir()
		t.Setenv("FASTXIV_DATA", "")
		t.Setenv("XDG_DATA_HOME", xdgData)
		t.Setenv("MICROPI_FASTXIV", "0")

		fxPapers := filepath.Join(xdgData, "fastxiv", "papers")
		if err := os.MkdirAll(fxPapers, 0o755); err != nil {
			t.Fatal(err)
		}
		fxPDF := filepath.Join(fxPapers, "2501.00002.pdf")
		if err := os.WriteFile(fxPDF, []byte("%PDF-1.7\nexisting-fastxiv"), 0o644); err != nil {
			t.Fatal(err)
		}

		var hits atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			http.NotFound(w, r)
		}))
		defer srv.Close()

		writeDir, readDirs := resolveArxivPaperDirs("")
		feynmanPapers := filepath.Join(StateDir(), "papers")
		if !slices.Equal(readDirs, []string{fxPapers, feynmanPapers}) {
			t.Fatalf("readDirs = %v, want [%q %q]", readDirs, fxPapers, feynmanPapers)
		}
		if writeDir != fxPapers {
			t.Fatalf("writeDir = %q, want %q (existing fastxiv data dir)", writeDir, fxPapers)
		}
		got, err := fetchArxivPaper(context.Background(), srv.Client(), srv.URL, writeDir, readDirs, "2501.00002", "pdf")
		if err != nil {
			t.Fatalf("fetchArxivPaper cache hit: %v", err)
		}
		if !got.Cached || got.Path != fxPDF || hits.Load() != 0 {
			t.Fatalf("expected zero-network cache hit in %q, got %+v hits=%d", fxPDF, got, hits.Load())
		}
	})

	t.Run("fastxiv enabled later reads feynman fallback and writes new downloads to fastxiv", func(t *testing.T) {
		agentDir, _ := setupIsolatedFeynmanDirs(t)
		xdgData := t.TempDir()
		t.Setenv("FASTXIV_DATA", "")
		t.Setenv("XDG_DATA_HOME", xdgData)
		t.Setenv("MICROPI_FASTXIV", "")

		// Seed older paper in Feynman state dir before FastXiV data dir exists.
		feynmanPapers := filepath.Join(StateDir(), "papers")
		if err := os.MkdirAll(feynmanPapers, 0o755); err != nil {
			t.Fatal(err)
		}
		oldPDF := filepath.Join(feynmanPapers, "2501.00003.pdf")
		if err := os.WriteFile(oldPDF, []byte("%PDF-1.4\nold-feynman-paper"), 0o644); err != nil {
			t.Fatal(err)
		}

		// Enable FastXiV via fastxiv.json without creating <dataDir> yet.
		fxData := filepath.Join(xdgData, "fastxiv")
		if err := os.WriteFile(filepath.Join(agentDir, "fastxiv.json"), []byte(`{"enabled":true}`), 0o600); err != nil {
			t.Fatal(err)
		}

		var hits atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			if r.URL.Path == "/pdf/2501.00004.pdf" {
				w.Header().Set("Content-Type", "application/pdf")
				_, _ = w.Write([]byte("%PDF-1.4\nnew-fastxiv-paper"))
				return
			}
			http.NotFound(w, r)
		}))
		defer srv.Close()

		writeDir, readDirs := resolveArxivPaperDirs("")
		fxPapers := filepath.Join(fxData, "papers")
		if writeDir != fxPapers {
			t.Fatalf("writeDir = %q, want %q", writeDir, fxPapers)
		}
		if !slices.Equal(readDirs, []string{feynmanPapers}) {
			t.Fatalf("readDirs = %v, want [%q]", readDirs, feynmanPapers)
		}

		// Reading pre-existing Feynman-cached paper hits disk with zero HTTP calls.
		oldGot, err := fetchArxivPaper(context.Background(), srv.Client(), srv.URL, writeDir, readDirs, "2501.00003", "pdf")
		if err != nil {
			t.Fatalf("fetch old paper: %v", err)
		}
		if !oldGot.Cached || oldGot.Path != oldPDF || hits.Load() != 0 {
			t.Fatalf("expected cache hit on feynman dir, got %+v hits=%d", oldGot, hits.Load())
		}

		// Downloading a new paper writes into FastXiV's papers dir.
		newGot, err := fetchArxivPaper(context.Background(), srv.Client(), srv.URL, writeDir, readDirs, "2501.00004", "pdf")
		if err != nil {
			t.Fatalf("fetch new paper: %v", err)
		}
		wantNewPath := filepath.Join(fxPapers, "2501.00004.pdf")
		if newGot.Cached || newGot.Path != wantNewPath || hits.Load() != 1 {
			t.Fatalf("expected download to %q, got %+v hits=%d", wantNewPath, newGot, hits.Load())
		}

		// Calling again with stale readDirs still hits writeDir via lookupDirs deduplication.
		newCached, err := fetchArxivPaper(context.Background(), srv.Client(), srv.URL, writeDir, readDirs, "2501.00004", "pdf")
		if err != nil {
			t.Fatalf("re-fetch new paper: %v", err)
		}
		if !newCached.Cached || newCached.Path != wantNewPath || hits.Load() != 1 {
			t.Fatalf("expected writeDir cache hit with 1 total HTTP call, got %+v hits=%d", newCached, hits.Load())
		}
	})

	t.Run("deduplicates identical fastxiv and feynman dirs", func(t *testing.T) {
		setupIsolatedFeynmanDirs(t)
		t.Setenv("FASTXIV_DATA", StateDir())
		if err := os.MkdirAll(filepath.Join(StateDir(), "papers"), 0o755); err != nil {
			t.Fatal(err)
		}
		writeDir, readDirs := resolveArxivPaperDirs("")
		want := filepath.Join(StateDir(), "papers")
		if writeDir != want || len(readDirs) != 1 || filepath.Clean(readDirs[0]) != filepath.Clean(want) {
			t.Fatalf("expected deduplicated [%q], got write=%q read=%v", want, writeDir, readDirs)
		}
	})
}

// µPi: guards HTTP 429, HTTP 403/503 anti-bot challenge bodies, and HTTP 200 CAPTCHA pages
// returning errArxivCaptchaOrRateLimit without writing poisoned files to disk.
func TestFetchArxivPaperCaptchaAndRateLimitDetection(t *testing.T) {
	const cfBody = `<!doctype html><html><body><div id="cf-challenge">Verify you are human</div></body></html>`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/pdf/2502.00001.pdf":
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte("slow down"))
		case "/pdf/2502.00002.pdf":
			w.Header().Set("Content-Type", "text/html")
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(cfBody))
		case "/pdf/2502.00003.pdf":
			w.Header().Set("Content-Type", "text/html")
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte("<html><body>Attention Required! | Cloudflare</body></html>"))
		case "/pdf/2502.00004.pdf":
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte("plain forbidden"))
		case "/html/2502.00005":
			w.Header().Set("Content-Type", "text/html")
			_, _ = w.Write([]byte(cfBody))
		case "/e-print/2502.00006":
			w.Header().Set("Content-Type", "application/octet-stream")
			_, _ = w.Write([]byte(cfBody))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	dir := filepath.Join(t.TempDir(), "papers")
	for _, tc := range []struct {
		id       string
		format   string
		wantSent bool
	}{
		{id: "2502.00001", format: "pdf", wantSent: true},
		{id: "2502.00002", format: "pdf", wantSent: true},
		{id: "2502.00003", format: "pdf", wantSent: true},
		{id: "2502.00004", format: "pdf", wantSent: false},
		{id: "2502.00005", format: "html", wantSent: true},
		{id: "2502.00006", format: "source", wantSent: true},
	} {
		_, err := fetchArxivPaper(context.Background(), srv.Client(), srv.URL, dir, []string{dir}, tc.id, tc.format)
		if err == nil {
			t.Fatalf("id=%s format=%s: expected error, got nil", tc.id, tc.format)
		}
		if got := errors.Is(err, errArxivCaptchaOrRateLimit); got != tc.wantSent {
			t.Fatalf("id=%s format=%s: errors.Is(errArxivCaptchaOrRateLimit) = %v, want %v (err=%v)", tc.id, tc.format, got, tc.wantSent, err)
		}
	}
}

// µPi: guards byte-compatible corpus path layout and Markdown round-trip with FastXiV's paper.go.
func TestFastxivCorpusRelPathAndMarkdownRoundTrip(t *testing.T) {
	if got := fastxivCorpusRelPath("2405.12345"); got != filepath.Join("2405", "2405.12345.md") {
		t.Fatalf("fastxivCorpusRelPath(new) = %q", got)
	}
	if got := fastxivCorpusRelPath("hep-th/9901001"); got != filepath.Join("9901", "hep-th_9901001.md") {
		t.Fatalf("fastxivCorpusRelPath(old) = %q", got)
	}

	orig := fastxivCorpusPaper{
		ID:          "2405.12345",
		Title:       "Byte Compatible Corpus Entry",
		Authors:     []string{"Ada Lovelace", "Alan Turing"},
		MoreAuthors: 3,
		Categories:  []string{"cs.AI", "cs.LG"},
		Updated:     "2024-05-10",
		Comments:    "12 pages, 4 figures",
		Journal:     "J. Examples 2024",
		DOI:         "10.1000/xyz123",
		Abstract:    "Abstract line one.\nAbstract line two.",
	}
	md := formatFastxivCorpusMarkdown(orig)
	parsed := parseFastxivCorpusMarkdown(orig.ID, md)
	if parsed.ID != orig.ID ||
		parsed.Title != orig.Title ||
		!slices.Equal(parsed.Authors, orig.Authors) ||
		parsed.MoreAuthors != orig.MoreAuthors ||
		!slices.Equal(parsed.Categories, orig.Categories) ||
		parsed.Updated != orig.Updated ||
		parsed.Comments != orig.Comments ||
		parsed.Journal != orig.Journal ||
		parsed.DOI != orig.DOI ||
		parsed.Abstract != orig.Abstract {
		t.Fatalf("round-trip mismatch:\ngot:  %+v\nwant: %+v\nmd:\n%s", parsed, orig, md)
	}
}
