package feynmanext

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/MichaelKinsy/PiG/ai"
	"github.com/MichaelKinsy/PiG/coding/extension"
	"github.com/MichaelKinsy/PiG/coding/fastxivext"
)

func decodePaperReadResult(t *testing.T, res extension.AgentToolResult) paperReadResult {
	t.Helper()
	if len(res.Content) == 0 {
		t.Fatal("expected non-empty AgentToolResult.Content")
	}
	tc, ok := res.Content[0].(ai.TextContent)
	if !ok {
		t.Fatalf("expected ai.TextContent, got %T", res.Content[0])
	}
	var out paperReadResult
	if err := json.Unmarshal([]byte(tc.Text), &out); err != nil {
		t.Fatalf("unmarshal paperReadResult JSON: %v\nraw=%s", err, tc.Text)
	}
	return out
}

func makeGzipBytes(t *testing.T, raw []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	gw := gzip.NewWriter(&buf)
	if _, err := gw.Write(raw); err != nil {
		t.Fatalf("gzip write: %v", err)
	}
	if err := gw.Close(); err != nil {
		t.Fatalf("gzip close: %v", err)
	}
	return buf.Bytes()
}

type tarFixtureEntry struct {
	name     string
	body     []byte
	typeflag byte
	linkname string
}

func makeTarGzBytes(t *testing.T, entries []tarFixtureEntry) []byte {
	t.Helper()
	var tarBuf bytes.Buffer
	tw := tar.NewWriter(&tarBuf)
	for _, ent := range entries {
		tf := ent.typeflag
		if tf == 0 {
			tf = tar.TypeReg
		}
		hdr := &tar.Header{
			Name:     ent.name,
			Mode:     0o644,
			Size:     int64(len(ent.body)),
			Typeflag: tf,
			Linkname: ent.linkname,
		}
		if tf == tar.TypeDir || tf == tar.TypeSymlink || tf == tar.TypeLink {
			hdr.Size = 0
		}
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatalf("tar WriteHeader(%s): %v", ent.name, err)
		}
		if hdr.Size > 0 {
			if _, err := tw.Write(ent.body); err != nil {
				t.Fatalf("tar Write(%s): %v", ent.name, err)
			}
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatalf("tar close: %v", err)
	}
	return makeGzipBytes(t, tarBuf.Bytes())
}

func makeDocxBytes(t *testing.T, documentXML string) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	if documentXML != "" {
		w, err := zw.Create("word/document.xml")
		if err != nil {
			t.Fatalf("zip create word/document.xml: %v", err)
		}
		if _, err := w.Write([]byte(documentXML)); err != nil {
			t.Fatalf("zip write word/document.xml: %v", err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatalf("zip close: %v", err)
	}
	return buf.Bytes()
}

func allowAllTestURLs(_ *url.URL) bool { return true }

func writeFakePopplerBinaries(t *testing.T) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell fake poppler binaries require non-Windows OS")
	}
	dir := t.TempDir()

	pdftotextScript := `#!/bin/sh
first=""
last=""
while [ $# -gt 0 ]; do
  case "$1" in
    -f) first="$2"; shift 2 ;;
    -l) last="$2"; shift 2 ;;
    *) break ;;
  esac
done
pdf="$1"
printf "# Extracted PDF\n\n## Abstract\nPDF text from %s (pages %s-%s).\n\n## Results\nAccuracy reached 94.2 percent.\n" "$(basename "$pdf")" "${first:-all}" "${last:-all}"
`
	pdfinfoScript := `#!/bin/sh
cat <<'EOF'
Title:          Synthetic Attention Benchmark
Author:         A. Researcher
Creator:        LaTeX with hyperref
Producer:       pdfTeX-1.40
Pages:          14
Encrypted:      no
Page size:      612 x 792 pts (letter)
PDF version:    1.7
EOF
`
	pdftoppmScript := `#!/bin/sh
dpi=""
first="1"
last="1"
while [ $# -gt 0 ]; do
  case "$1" in
    -png) shift ;;
    -r) dpi="$2"; shift 2 ;;
    -f) first="$2"; shift 2 ;;
    -l) last="$2"; shift 2 ;;
    *) break ;;
  esac
done
pdf="$1"
prefix="$2"
p="$first"
while [ "$p" -le "$last" ]; do
  printf "PNG-FAKE-%s-p%s-dpi%s" "$(basename "$pdf")" "$p" "$dpi" > "$(printf "%s-%02d.png" "$prefix" "$p")"
  p=$((p + 1))
done
`
	for name, body := range map[string]string{
		"pdftotext": pdftotextScript,
		"pdfinfo":   pdfinfoScript,
		"pdftoppm":  pdftoppmScript,
	} {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(body), 0o755); err != nil {
			t.Fatalf("write fake %s: %v", name, err)
		}
	}
	return dir
}

func TestDocSectionsExtractionAndSubsectionPreservation(t *testing.T) {
	t.Run("all 8 canonical aliases and unknown ignored", func(t *testing.T) {
		md := strings.Join([]string{
			"# Summary",
			"Overview body.",
			"## Motivation",
			"Intro body.",
			"## Approach",
			"Method body.",
			"## Experimental Setup",
			"Setup body.",
			"## Findings",
			"Result body.",
			"## Interpretation",
			"Discussion body.",
			"## Weaknesses",
			"Limitation body.",
			"## Closing",
			"Conclusion body.",
		}, "\n")

		res := extractPaperSections(md, "summary", []string{
			"background", "methods", "evaluation setup", "performance",
			"analysis", "limit", "conclusions", "not-a-section", "UNKNOWN",
		})
		wantReq := []string{
			"abstract", "introduction", "methodology", "experiments",
			"results", "discussion", "limitations", "conclusion",
		}
		if !slices.Equal(res.Requested, wantReq) {
			t.Fatalf("Requested = %v, want %v", res.Requested, wantReq)
		}
		if len(res.Missing) != 0 {
			t.Fatalf("unexpected Missing: %v", res.Missing)
		}
		if res.Selected["abstract"] != "Overview body." ||
			res.Selected["introduction"] != "Intro body." ||
			res.Selected["methodology"] != "Method body." ||
			res.Selected["experiments"] != "Setup body." ||
			res.Selected["results"] != "Result body." ||
			res.Selected["discussion"] != "Discussion body." ||
			res.Selected["limitations"] != "Limitation body." ||
			res.Selected["conclusion"] != "Conclusion body." {
			t.Fatalf("unexpected Selected map: %+v", res.Selected)
		}
	})

	t.Run("79aee3d subsection preservation and fenced code blocks", func(t *testing.T) {
		resultsBody := strings.Join([]string{
			"### 3.1 Retrieval benchmark",
			"We compared two index sizes",
			"on the same held-out corpus.",
			"",
			"#### Per-language measurements",
			"The larger index recovered 92 documents.",
			"```text",
			"## Discussion",
			"```",
			"~~~markdown",
			"## Limitations",
			"~~~",
			"",
			"### Performance",
			"Latency fell by five milliseconds.",
			"### Runtime",
			"The smaller index ran on one core.",
		}, "\n")
		doc := strings.Join([]string{
			"## 3 Results",
			resultsBody,
			"## References (selected)",
			"An unrelated bibliography entry.",
		}, "\n")

		res := extractPaperSections(doc, "results", nil)
		if res.Selected["results"] != resultsBody {
			t.Fatalf("results mismatch:\ngot:\n%s\n\nwant:\n%s", res.Selected["results"], resultsBody)
		}
		if len(res.Missing) != 0 {
			t.Fatalf("expected no missing sections, got %v", res.Missing)
		}
	})

	t.Run("unmarked headings and unmarked peer after ATX heading", func(t *testing.T) {
		unmarked := "3 Results\nThe model recovered 92 documents.\n4 References\nSome other entry."
		res := extractPaperSections(unmarked, "results", nil)
		if res.Selected["results"] != "The model recovered 92 documents." {
			t.Fatalf("unmarked results = %q", res.Selected["results"])
		}

		for _, heading := range []string{"Discussion", "4 Discussion"} {
			mixed := strings.Join([]string{
				"## 3 Results",
				"We retrieved 92 documents.",
				heading,
				"The index took longer to build.",
			}, "\n")
			got := extractPaperSections(mixed, "", []string{"results", "discussion"})
			if got.Selected["results"] != "We retrieved 92 documents." || got.Selected["discussion"] != "The index took longer to build." {
				t.Fatalf("mixed (%q) selected = %+v", heading, got.Selected)
			}
		}

		endMatter := "## Results\nWe retrieved 92 documents.\n4 References\nSome other entry."
		if got := extractPaperSections(endMatter, "results", nil).Selected["results"]; got != "We retrieved 92 documents." {
			t.Fatalf("endMatter results = %q", got)
		}
	})

	t.Run("digit-stripping normalizeSectionToken and ordered list preservation", func(t *testing.T) {
		if tok := normalizeSectionToken("## 3. Results"); tok != "results" {
			t.Fatalf("normalizeSectionToken(## 3. Results) = %q, want results", tok)
		}
		if tok := normalizeSectionToken("2.1.3 Experimental Setup:"); tok != "experimental setup" {
			t.Fatalf("normalizeSectionToken(2.1.3 Experimental Setup:) = %q", tok)
		}
		resultsBody := strings.Join([]string{
			"Key findings:",
			"1. Higher recall on long queries",
			"2. Lower latency on short queries",
		}, "\n")
		doc := strings.Join([]string{
			"## 3. Results",
			resultsBody,
			"## 4. Discussion",
			"Discussion body.",
		}, "\n")
		got := extractPaperSections(doc, "results", nil)
		if got.Selected["results"] != resultsBody {
			t.Fatalf("dotted ATX results = %q, want %q", got.Selected["results"], resultsBody)
		}
	})
}

func TestDocArxivHTMLAndAr5ivFallback(t *testing.T) {
	setupIsolatedFeynmanDirs(t)

	const sampleHTML = `<!doctype html>
<html>
<head><title>Ignored Head Title</title><script>var secret = 1;</script></head>
<body>
<nav class="ltx_page_navbar">Home | Search</nav>
<article class="ltx_document">
  <h1 class="ltx_title ltx_title_document">Sparse Routing Transformers</h1>
  <div class="ltx_abstract">
    <h6 class="ltx_title ltx_title_abstract">Abstract.</h6>
    <p>We propose sparse routing with complexity <math alttext="O(n \log n)"><mi>O</mi></math>.</p>
  </div>
  <section class="ltx_section">
    <h2><span class="ltx_tag">1</span>Introduction</h2>
    <p>Dense attention scales quadratically.</p>
    <table class="ltx_equation"><tr><td><math display="block" alttext="\alpha_i = \mathrm{softmax}(q_i^\top K)"></math></td></tr></table>
  </section>
  <section class="ltx_section">
    <h2><span class="ltx_tag">2</span>Results</h2>
    <p>Evaluated across three benchmarks using <math><semantics><mi>x</mi><annotation encoding="application/x-tex">\beta = 0.5</annotation></semantics></math>.</p>
    <table>
      <tr><th>Model</th><th>Score</th></tr>
      <tr><td>Baseline</td><td>81.2</td></tr>
      <tr><td>Sparse | v2</td><td>88.7</td></tr>
    </table>
  </section>
</article>
<footer class="ltx_page_footer">arXiv footer noise</footer>
</body>
</html>`

	var arxivHits, ar5ivHits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/html/2405.12345":
			arxivHits.Add(1)
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = w.Write([]byte(sampleHTML))
		case "/html/2405.99999":
			arxivHits.Add(1)
			http.NotFound(w, r)
		case "/ar5iv/2405.99999":
			ar5ivHits.Add(1)
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = w.Write([]byte(sampleHTML))
		case "/html/2405.88888":
			arxivHits.Add(1)
			w.Header().Set("Content-Type", "text/html")
			_, _ = w.Write([]byte("<html><body><p>HTML is not available for the source.</p></body></html>"))
		case "/ar5iv/2405.88888":
			ar5ivHits.Add(1)
			w.Header().Set("Content-Type", "text/html")
			_, _ = w.Write([]byte(sampleHTML))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	cfg := &docReaderConfig{
		httpClient:    srv.Client(),
		validateURL:   allowAllTestURLs,
		arxivHTMLBase: srv.URL + "/html",
		ar5ivHTMLBase: srv.URL + "/ar5iv",
		arxivBaseURL:  srv.URL,
	}

	// Primary arXiv HTML path with section extraction and annotation attachment.
	ext := &feynmanExt{}
	if _, err := ext.executePaperAnnotate(json.RawMessage(`{"paper":"2405.12345","note":"Check Eq. 1 scaling"}`)); err != nil {
		t.Fatalf("paper_annotate: %v", err)
	}

	rawArgs, _ := json.Marshal(paperReadArgs{
		Source:   "https://arxiv.org/abs/2405.12345",
		Sections: []string{"abstract", "results"},
	})
	res, err := executePaperRead(context.Background(), rawArgs, cfg, nil)
	if err != nil {
		t.Fatalf("executePaperRead(arxiv HTML): %v", err)
	}
	got := decodePaperReadResult(t, res)
	if got.Status != "ok" || got.Format != "arxiv_html" || got.Title != "Sparse Routing Transformers" {
		t.Fatalf("unexpected arxiv HTML result: %+v", got)
	}
	if got.Annotation == nil || got.Annotation.Note != "Check Eq. 1 scaling" {
		t.Fatalf("expected local annotation attached, got %+v", got.Annotation)
	}
	if !strings.Contains(got.Sections["abstract"], `$O(n \log n)$`) {
		t.Fatalf("expected inline alttext math in abstract, got %q", got.Sections["abstract"])
	}
	if !strings.Contains(got.Sections["results"], `$\beta = 0.5$`) {
		t.Fatalf("expected TeX annotation math in results, got %q", got.Sections["results"])
	}
	if !strings.Contains(got.Sections["results"], `| Sparse \| v2 | 88.7 |`) {
		t.Fatalf("expected Markdown table with escaped pipe in results, got %q", got.Sections["results"])
	}
	if got.Content != "" {
		t.Fatalf("expected Content omitted when Sections is populated (no 2x duplication), got %q", got.Content)
	}
	if ar5ivHits.Load() != 0 {
		t.Fatalf("did not expect ar5iv hit when arxiv HTML succeeded, got %d", ar5ivHits.Load())
	}

	// Full read also preserves block equation table and strips navbar/footer.
	fullArgs, _ := json.Marshal(paperReadArgs{Source: "2405.12345"})
	fullRes, err := executePaperRead(context.Background(), fullArgs, cfg, nil)
	if err != nil {
		t.Fatalf("executePaperRead(full HTML): %v", err)
	}
	fullGot := decodePaperReadResult(t, fullRes)
	if !strings.Contains(fullGot.Content, `\alpha_i = \mathrm{softmax}(q_i^\top K)`) {
		t.Fatalf("expected block equation preserved, got:\n%s", fullGot.Content)
	}
	if strings.Contains(fullGot.Content, "arXiv footer noise") || strings.Contains(fullGot.Content, "Home | Search") {
		t.Fatalf("expected navbar/footer stripped, got:\n%s", fullGot.Content)
	}

	// 404 on arxiv.org/html falls back cleanly to ar5iv.
	fbArgs, _ := json.Marshal(paperReadArgs{Source: "2405.99999"})
	fbRes, err := executePaperRead(context.Background(), fbArgs, cfg, nil)
	if err != nil {
		t.Fatalf("executePaperRead(ar5iv fallback): %v", err)
	}
	fbGot := decodePaperReadResult(t, fbRes)
	if fbGot.Status != "ok" || fbGot.Format != "ar5iv_html" {
		t.Fatalf("expected ar5iv_html fallback, got %+v", fbGot)
	}
	if len(fbGot.Attempts) == 0 || !strings.Contains(fbGot.Attempts[0], "arxiv_html") {
		t.Fatalf("expected arxiv_html failure recorded in attempts, got %v", fbGot.Attempts)
	}

	// HTTP 200 stub "HTML is not available" also falls back to ar5iv.
	stubArgs, _ := json.Marshal(paperReadArgs{Source: "2405.88888"})
	stubRes, err := executePaperRead(context.Background(), stubArgs, cfg, nil)
	if err != nil {
		t.Fatalf("executePaperRead(stub fallback): %v", err)
	}
	stubGot := decodePaperReadResult(t, stubRes)
	if stubGot.Status != "ok" || stubGot.Format != "ar5iv_html" {
		t.Fatalf("expected ar5iv_html fallback after stub page, got %+v", stubGot)
	}
}

func TestDocArxivLatexSingleAndTarBundlesWithFastxivCache(t *testing.T) {
	setupIsolatedFeynmanDirs(t)

	// 1. Multi-file .tar.gz bundle with leading "./" dir entry, \input/\include, comments,
	// cycle guard, symlink skip, equations, and nested table/tabular.
	mainTex := `\documentclass{article}
\title{Cached \textbf{LaTeX} Reader}
\begin{document}
% Top-level secret comment should be stripped
\begin{abstract}
We achieve 95\% accuracy \\% inline comment after newline
on structured benchmarks.
\end{abstract}
\input{sections/intro}
\include{sections/results}
\end{document}
`
	introTex := `\section{Introduction}
\input{sections/cycle_a}
Intro text with \emph{emphasis}.
`
	cycleATex := `From cycle A. \input{sections/cycle_b}`
	cycleBTex := `From cycle B. \input{sections/cycle_a}`
	resultsTex := `\section{Results}
\begin{equation}
E = mc^2
\end{equation}
\begin{table}[t]
\caption{Main scores}
\begin{tabular}{lc}
Method & Score \\
Ours & 95.0 \\
\end{tabular}
\end{table}
`
	tarBundle := makeTarGzBytes(t, []tarFixtureEntry{
		{name: "./", typeflag: tar.TypeDir},
		{name: "main.tex", body: []byte(mainTex)},
		{name: "sections/intro.tex", body: []byte(introTex)},
		{name: "sections/cycle_a.tex", body: []byte(cycleATex)},
		{name: "sections/cycle_b.tex", body: []byte(cycleBTex)},
		{name: "sections/results.tex", body: []byte(resultsTex)},
		{name: "badlink.tex", typeflag: tar.TypeSymlink, linkname: "/etc/passwd"},
	})

	// 2. Single .tex.gz upload (non-tar gzipped raw LaTeX).
	singleTex := `\documentclass{article}
\title{Single Gzipped TeX}
\begin{document}
\begin{abstract}
Single-file e-print abstract.
\end{abstract}
\section{Methodology}
Uses \[ \nabla_\theta L(\theta) = 0 \] for optimization.
\end{document}
`
	singleGz := makeGzipBytes(t, []byte(singleTex))

	var htmlHits, tarEprintHits, singleEprintHits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/html/2406.00001", "/ar5iv/2406.00001", "/html/2406.00002", "/ar5iv/2406.00002":
			htmlHits.Add(1)
			http.NotFound(w, r)
		case "/e-print/2406.00001":
			tarEprintHits.Add(1)
			w.Header().Set("Content-Type", "application/x-eprint-tar")
			_, _ = w.Write(tarBundle)
		case "/e-print/2406.00002":
			singleEprintHits.Add(1)
			w.Header().Set("Content-Type", "application/x-eprint")
			_, _ = w.Write(singleGz)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	// Exercise fastxivext.LoadSettings().DataDir via FASTXIV_DATA (leaving cfg.fastxivDataDir empty).
	fastxivDataDir := t.TempDir()
	t.Setenv("FASTXIV_DATA", fastxivDataDir)
	if gotDir := fastxivext.LoadSettings().DataDir; gotDir != fastxivDataDir {
		t.Fatalf("expected FASTXIV_DATA=%q, got %q", fastxivDataDir, gotDir)
	}

	cfg := &docReaderConfig{
		httpClient:    srv.Client(),
		validateURL:   allowAllTestURLs,
		arxivHTMLBase: srv.URL + "/html",
		ar5ivHTMLBase: srv.URL + "/ar5iv",
		arxivBaseURL:  srv.URL,
	}

	// First call: prefer_latex=true skips HTML endpoints completely and caches via fastxivext.FetchPaper.
	args1, _ := json.Marshal(paperReadArgs{
		Source:      "2406.00001",
		PreferLatex: true,
	})
	res1, err := executePaperRead(context.Background(), args1, cfg, nil)
	if err != nil {
		t.Fatalf("executePaperRead(tar.gz prefer_latex): %v", err)
	}
	got1 := decodePaperReadResult(t, res1)
	if got1.Status != "ok" || got1.Format != "arxiv_latex" || got1.Cached {
		t.Fatalf("unexpected first tar.gz result: status=%s format=%s cached=%v", got1.Status, got1.Format, got1.Cached)
	}
	if htmlHits.Load() != 0 {
		t.Fatalf("prefer_latex=true must skip HTML endpoints, got %d HTML hits", htmlHits.Load())
	}
	if tarEprintHits.Load() != 1 {
		t.Fatalf("expected 1 e-print hit, got %d", tarEprintHits.Load())
	}
	wantCachePath := filepath.Join(fastxivDataDir, "papers", "2406.00001.tar.gz")
	if got1.CachedPath != wantCachePath {
		t.Fatalf("CachedPath = %q, want %q", got1.CachedPath, wantCachePath)
	}
	if _, err := os.Stat(wantCachePath); err != nil {
		t.Fatalf("expected cached fastxiv source at %s: %v", wantCachePath, err)
	}

	// Verify content: comments stripped, \% kept, includes expanded, cycle guarded, table & equation intact.
	for _, want := range []string{
		"# Cached **LaTeX** Reader",
		"95% accuracy",
		"## Introduction",
		"From cycle A.",
		"From cycle B.",
		"Intro text with *emphasis*.",
		"## Results",
		`\begin{equation}`,
		`E = mc^2`,
		`\begin{table}[t]`,
		`\begin{tabular}{lc}`,
		`\end{tabular}`,
		`\end{table}`,
	} {
		if !strings.Contains(got1.Content, want) {
			t.Fatalf("tar.gz markdown missing %q:\n%s", want, got1.Content)
		}
	}
	if strings.Contains(got1.Content, "secret comment") || strings.Contains(got1.Content, "inline comment") {
		t.Fatalf("expected LaTeX comments stripped:\n%s", got1.Content)
	}
	hasCycleWarn := false
	hasLinkWarn := false
	for _, w := range got1.Warnings {
		if strings.Contains(w, "cycle guarded") {
			hasCycleWarn = true
		}
		if strings.Contains(w, "skipped link entry") {
			hasLinkWarn = true
		}
	}
	if !hasCycleWarn || !hasLinkWarn {
		t.Fatalf("expected cycle and symlink warnings, got %v", got1.Warnings)
	}

	// Second call: must hit fastxiv disk cache with ZERO additional HTTP requests!
	args2, _ := json.Marshal(paperReadArgs{
		Source:      "2406.00001",
		Section:     "results",
		PreferLatex: true,
	})
	res2, err := executePaperRead(context.Background(), args2, cfg, nil)
	if err != nil {
		t.Fatalf("executePaperRead(cached tar.gz): %v", err)
	}
	got2 := decodePaperReadResult(t, res2)
	if !got2.Cached || tarEprintHits.Load() != 1 {
		t.Fatalf("expected cache hit with 1 total HTTP call, got cached=%v hits=%d", got2.Cached, tarEprintHits.Load())
	}
	if !strings.Contains(got2.Sections["results"], `\end{table}`) {
		t.Fatalf("expected nested table preserved in results section, got:\n%s", got2.Sections["results"])
	}

	// Single .tex.gz fallback (after HTML 404s).
	argsSingle, _ := json.Marshal(paperReadArgs{Source: "2406.00002", Section: "methodology"})
	resSingle, err := executePaperRead(context.Background(), argsSingle, cfg, nil)
	if err != nil {
		t.Fatalf("executePaperRead(single .tex.gz): %v", err)
	}
	gotSingle := decodePaperReadResult(t, resSingle)
	if gotSingle.Status != "ok" || gotSingle.Format != "arxiv_latex" || gotSingle.Title != "Single Gzipped TeX" {
		t.Fatalf("unexpected single .tex.gz result: %+v", gotSingle)
	}
	if !strings.Contains(gotSingle.Sections["methodology"], `\nabla_\theta L(\theta) = 0`) {
		t.Fatalf("expected display math preserved in methodology, got %q", gotSingle.Sections["methodology"])
	}
	if singleEprintHits.Load() != 1 {
		t.Fatalf("expected 1 single e-print hit, got %d", singleEprintHits.Load())
	}
}

func TestDocLatexSecurityGuardsAndLocalTex(t *testing.T) {
	setupIsolatedFeynmanDirs(t)

	t.Run("tar path traversal rejected", func(t *testing.T) {
		badTar := makeTarGzBytes(t, []tarFixtureEntry{
			{name: "../escape.tex", body: []byte(`\documentclass{article}\begin{document}bad\end{document}`)},
		})
		if _, err := extractLatexFromArchiveBytes(badTar); err == nil || !strings.Contains(err.Error(), "path traversal") {
			t.Fatalf("expected path traversal error, got %v", err)
		}
	})

	t.Run("input path traversal rejected in archive", func(t *testing.T) {
		badInput := makeTarGzBytes(t, []tarFixtureEntry{
			{name: "main.tex", body: []byte(`\documentclass{article}\begin{document}\input{../secret}\end{document}`)},
		})
		if _, err := extractLatexFromArchiveBytes(badInput); err == nil || !strings.Contains(err.Error(), "path traversal") {
			t.Fatalf("expected \\input path traversal error, got %v", err)
		}

		absInput := makeTarGzBytes(t, []tarFixtureEntry{
			{name: "main.tex", body: []byte(`\documentclass{article}\begin{document}\include{/etc/passwd}\end{document}`)},
		})
		if _, err := extractLatexFromArchiveBytes(absInput); err == nil || !strings.Contains(err.Error(), "path traversal") {
			t.Fatalf("expected absolute \\include path traversal error, got %v", err)
		}
	})

	t.Run("file count limit enforced", func(t *testing.T) {
		entries := make([]tarFixtureEntry, latexMaxFiles+2)
		for i := range entries {
			entries[i] = tarFixtureEntry{name: fmt.Sprintf("f%03d.tex", i), body: []byte("x")}
		}
		tooMany := makeTarGzBytes(t, entries)
		if _, err := extractLatexFromArchiveBytes(tooMany); err == nil || !strings.Contains(err.Error(), "file safety limit") {
			t.Fatalf("expected file safety limit error, got %v", err)
		}
	})

	t.Run("gzip decompression cap enforced", func(t *testing.T) {
		// Highly compressible zero/space payload exceeding 16 MiB decompressed cap.
		bomb := makeGzipBytes(t, bytes.Repeat([]byte("A"), latexMaxArchiveBytes+1024))
		if _, err := extractLatexFromArchiveBytes(bomb); err == nil || !strings.Contains(err.Error(), "safety limit") {
			t.Fatalf("expected decompression safety limit error, got %v", err)
		}
	})

	t.Run("per-file single tex limit enforced", func(t *testing.T) {
		oversized := bytes.Repeat([]byte("a"), latexMaxFileBytes+64)
		if _, err := extractLatexFromArchiveBytes(oversized); err == nil || !strings.Contains(err.Error(), "byte limit") {
			t.Fatalf("expected per-file byte limit error, got %v", err)
		}
	})

	t.Run("local .tex reading with subdirectory include and traversal block", func(t *testing.T) {
		dir := t.TempDir()
		subDir := filepath.Join(dir, "sections")
		if err := os.MkdirAll(subDir, 0o755); err != nil {
			t.Fatal(err)
		}
		mainPath := filepath.Join(dir, "paper.tex")
		methodPath := filepath.Join(subDir, "method.tex")
		if err := os.WriteFile(methodPath, []byte("\\section{Methodology}\nLocal included method details.\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(mainPath, []byte("\\documentclass{article}\n\\title{Local Paper}\n\\begin{document}\n\\input{sections/method}\n\\end{document}\n"), 0o644); err != nil {
			t.Fatal(err)
		}

		// Attach a local annotation keyed by the resolved path.
		ext := &feynmanExt{}
		annotArgs, _ := json.Marshal(map[string]any{"paper": mainPath, "note": "Local draft note"})
		if _, err := ext.executePaperAnnotate(annotArgs); err != nil {
			t.Fatalf("paper_annotate(local): %v", err)
		}

		args, _ := json.Marshal(paperReadArgs{Source: mainPath, Section: "methodology"})
		res, err := executePaperRead(context.Background(), args, nil, nil)
		if err != nil {
			t.Fatalf("executePaperRead(local .tex): %v", err)
		}
		got := decodePaperReadResult(t, res)
		if got.Status != "ok" || got.Format != "latex" || got.Title != "Local Paper" {
			t.Fatalf("unexpected local .tex result: %+v", got)
		}
		if got.Sections["methodology"] != "Local included method details." {
			t.Fatalf("unexpected methodology section: %q", got.Sections["methodology"])
		}
		if got.Annotation == nil || got.Annotation.Note != "Local draft note" {
			t.Fatalf("expected local annotation attached, got %+v", got.Annotation)
		}

		// Local .tex with \input{../outside} must fail.
		evilPath := filepath.Join(subDir, "evil.tex")
		if err := os.WriteFile(evilPath, []byte(`\documentclass{article}\begin{document}\input{../paper}\end{document}`), 0o644); err != nil {
			t.Fatal(err)
		}
		evilArgs, _ := json.Marshal(paperReadArgs{Source: evilPath})
		if _, err := executePaperRead(context.Background(), evilArgs, nil, nil); err == nil || !strings.Contains(err.Error(), "path traversal") {
			t.Fatalf("expected local .tex path traversal error, got %v", err)
		}
	})
}

func TestDocDocxLocalRemoteAndSecurityGuards(t *testing.T) {
	setupIsolatedFeynmanDirs(t)

	const sampleXML = `<?xml version="1.0" encoding="UTF-8" standalone="yes"?>
<w:document xmlns:w="http://schemas.openxmlformats.org/wordprocessingml/2006/main">
  <w:body>
    <w:p><w:pPr><w:pStyle w:val="Heading1"/></w:pPr><w:r><w:t>Abstract</w:t></w:r></w:p>
    <w:p><w:r><w:t>Thesis Draft: Résumé &amp; Results &lt;2026&gt;</w:t></w:r><w:del><w:r><w:t>DELETED</w:t></w:r></w:del></w:p>
    <w:p/>
    <w:p><w:r><w:t>Chapter 1</w:t><w:tab/><w:t>Introduction</w:t><w:br/><w:t>Sparse autoencoders find &quot;interpretable&quot; features.</w:t></w:r></w:p>
    <w:p><w:pPr><w:pStyle w:val="Heading2"/></w:pPr><w:r><w:t>Results</w:t></w:r></w:p>
    <w:tbl>
      <w:tr>
        <w:tc><w:p><w:r><w:t>Benchmark</w:t></w:r></w:p></w:tc>
        <w:tc><w:p><w:r><w:t>Accuracy</w:t></w:r></w:p></w:tc>
      </w:tr>
      <w:tr>
        <w:tc><w:p><w:r><w:t>Eval | A</w:t></w:r></w:p></w:tc>
        <w:tc><w:p><w:r><w:t>91.4%</w:t></w:r></w:p></w:tc>
      </w:tr>
    </w:tbl>
  </w:body>
</w:document>`

	docxData := makeDocxBytes(t, sampleXML)

	// Local .docx and .docm reading + section extraction.
	dir := t.TempDir()
	for _, ext := range []string{".docx", ".docm"} {
		p := filepath.Join(dir, "draft"+ext)
		if err := os.WriteFile(p, docxData, 0o644); err != nil {
			t.Fatal(err)
		}
		rawArgs, _ := json.Marshal(paperReadArgs{Source: p})
		res, err := executePaperRead(context.Background(), rawArgs, nil, nil)
		if err != nil {
			t.Fatalf("executePaperRead(%s): %v", ext, err)
		}
		got := decodePaperReadResult(t, res)
		if got.Status != "ok" || got.Format != "docx" {
			t.Fatalf("unexpected %s result: %+v", ext, got)
		}
		for _, want := range []string{
			"# Abstract",
			"Thesis Draft: Résumé & Results <2026>\n\nChapter 1\tIntroduction\nSparse autoencoders find \"interpretable\" features.",
			"## Results",
			"| Benchmark | Accuracy |",
			`| Eval \| A | 91.4% |`,
		} {
			if !strings.Contains(got.Content, want) {
				t.Fatalf("%s missing %q:\n%s", ext, want, got.Content)
			}
		}
		if strings.Contains(got.Content, "DELETED") {
			t.Fatalf("expected <w:del> text skipped, got:\n%s", got.Content)
		}

		// Section extraction on DOCX headings.
		secArgs, _ := json.Marshal(paperReadArgs{Source: p, Section: "results"})
		secRes, err := executePaperRead(context.Background(), secArgs, nil, nil)
		if err != nil {
			t.Fatalf("executePaperRead(%s section): %v", ext, err)
		}
		secGot := decodePaperReadResult(t, secRes)
		if !strings.Contains(secGot.Sections["results"], "91.4%") {
			t.Fatalf("expected table in results section, got %+v", secGot.Sections)
		}
	}

	// Remote .docx fetch via httptest.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/vnd.openxmlformats-officedocument.wordprocessingml.document")
		_, _ = w.Write(docxData)
	}))
	defer srv.Close()

	cfg := &docReaderConfig{
		httpClient:  srv.Client(),
		validateURL: allowAllTestURLs,
	}
	remArgs, _ := json.Marshal(paperReadArgs{Source: srv.URL + "/paper.docx", Section: "abstract"})
	remRes, err := executePaperRead(context.Background(), remArgs, cfg, nil)
	if err != nil {
		t.Fatalf("executePaperRead(remote docx): %v", err)
	}
	remGot := decodePaperReadResult(t, remRes)
	if remGot.Status != "ok" || remGot.Format != "docx" || !strings.Contains(remGot.Sections["abstract"], "Résumé & Results") {
		t.Fatalf("unexpected remote docx result: %+v", remGot)
	}

	// Malformed ZIP, missing word/document.xml, and zip-bomb (> 16 MiB XML) guards.
	if _, err := extractDocxBytes([]byte("not a zip")); err == nil {
		t.Fatal("expected error for malformed docx bytes")
	}
	emptyZip := makeDocxBytes(t, "")
	if _, err := extractDocxBytes(emptyZip); err == nil || !strings.Contains(err.Error(), "missing word/document.xml") {
		t.Fatalf("expected missing word/document.xml error, got %v", err)
	}
	bombXML := "<w:document><w:body><w:p><w:r><w:t>" + strings.Repeat("Z", docxMaxXMLBytes+1024) + "</w:t></w:r></w:p></w:body></w:document>"
	bombDocx := makeDocxBytes(t, bombXML)
	if _, err := extractDocxBytes(bombDocx); err == nil || !strings.Contains(err.Error(), "decompression limit") {
		t.Fatalf("expected DOCX decompression limit error, got %v", err)
	}
}

func TestDocPopplerBinariesAndMissingPopplerFallback(t *testing.T) {
	setupIsolatedFeynmanDirs(t)

	binDir := writeFakePopplerBinaries(t)
	pdfDir := t.TempDir()
	localPDF := filepath.Join(pdfDir, "sample.pdf")
	if err := os.WriteFile(localPDF, []byte("%PDF-1.7\nfake pdf bytes\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// 1. With fake Poppler binaries on PATH: test real subprocess execution for paper_read, pdf_info, pdf_to_images.
	t.Run("host poppler binaries on temp PATH", func(t *testing.T) {
		t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

		// Local PDF with pages range + section extraction.
		readArgs, _ := json.Marshal(paperReadArgs{
			Source:  localPDF,
			Pages:   "2-4",
			Section: "results",
		})
		res, err := executePaperRead(context.Background(), readArgs, nil, nil)
		if err != nil {
			t.Fatalf("executePaperRead(local PDF): %v", err)
		}
		got := decodePaperReadResult(t, res)
		if got.Status != "ok" || got.Format != "pdf_poppler" {
			t.Fatalf("unexpected local PDF result: %+v", got)
		}
		if !strings.Contains(got.Sections["results"], "94.2 percent") {
			t.Fatalf("expected results extracted from PDF, got %+v", got.Sections)
		}

		// Remote PDF via httptest.
		pdfSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/pdf")
			_, _ = w.Write([]byte("%PDF-1.7\nremote pdf bytes\n"))
		}))
		defer pdfSrv.Close()
		remArgs, _ := json.Marshal(paperReadArgs{Source: pdfSrv.URL + "/report.pdf", Pages: "1"})
		remRes, err := executePaperRead(context.Background(), remArgs, &docReaderConfig{
			httpClient:  pdfSrv.Client(),
			validateURL: allowAllTestURLs,
		}, nil)
		if err != nil {
			t.Fatalf("executePaperRead(remote PDF): %v", err)
		}
		remGot := decodePaperReadResult(t, remRes)
		if remGot.Status != "ok" || remGot.Format != "pdf_poppler" || !strings.Contains(remGot.Content, "pages 1-1") {
			t.Fatalf("unexpected remote PDF result: %+v", remGot)
		}

		// PDF-only arXiv paper fallback via fastxivext.FetchPaper(..., "pdf", "") + caching.
		var arxivPDFHits atomic.Int32
		arxivSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/e-print/2407.00003":
				// PDF-only submission returns %PDF- on /e-print too.
				_, _ = w.Write([]byte("%PDF-1.7\nraw eprint pdf\n"))
			case "/pdf/2407.00003.pdf":
				arxivPDFHits.Add(1)
				w.Header().Set("Content-Type", "application/pdf")
				_, _ = w.Write([]byte("%PDF-1.7\narxiv pdf bytes\n"))
			default:
				http.NotFound(w, r)
			}
		}))
		defer arxivSrv.Close()

		fxData := t.TempDir()
		arxivCfg := &docReaderConfig{
			httpClient:     arxivSrv.Client(),
			validateURL:    allowAllTestURLs,
			arxivHTMLBase:  arxivSrv.URL + "/html",
			ar5ivHTMLBase:  arxivSrv.URL + "/ar5iv",
			arxivBaseURL:   arxivSrv.URL,
			fastxivDataDir: fxData,
		}
		arxivArgs, _ := json.Marshal(paperReadArgs{Source: "2407.00003", Pages: "1-2"})
		arxivRes1, err := executePaperRead(context.Background(), arxivArgs, arxivCfg, nil)
		if err != nil {
			t.Fatalf("executePaperRead(arxiv PDF 1): %v", err)
		}
		arxivGot1 := decodePaperReadResult(t, arxivRes1)
		if arxivGot1.Status != "ok" || arxivGot1.Format != "arxiv_pdf_poppler" || arxivGot1.Cached {
			t.Fatalf("unexpected arxiv PDF result 1: %+v", arxivGot1)
		}
		wantPDFCache := filepath.Join(fxData, "papers", "2407.00003.pdf")
		if arxivGot1.CachedPath != wantPDFCache {
			t.Fatalf("CachedPath = %q, want %q", arxivGot1.CachedPath, wantPDFCache)
		}

		// Second call reuses cached PDF with 0 extra HTTP calls.
		arxivRes2, err := executePaperRead(context.Background(), arxivArgs, arxivCfg, nil)
		if err != nil {
			t.Fatalf("executePaperRead(arxiv PDF 2): %v", err)
		}
		arxivGot2 := decodePaperReadResult(t, arxivRes2)
		if !arxivGot2.Cached || arxivPDFHits.Load() != 1 {
			t.Fatalf("expected cached PDF reuse with 1 HTTP hit, got cached=%v hits=%d", arxivGot2.Cached, arxivPDFHits.Load())
		}

		// pdf_info execution.
		infoRaw, _ := json.Marshal(map[string]any{"path": localPDF})
		infoRes, err := executePDFInfo(context.Background(), infoRaw, nil)
		if err != nil {
			t.Fatalf("executePDFInfo: %v", err)
		}
		var infoGot pdfInfoResult
		if err := json.Unmarshal([]byte(infoRes.Content[0].(ai.TextContent).Text), &infoGot); err != nil {
			t.Fatalf("unmarshal pdfInfoResult: %v", err)
		}
		if infoGot.Pages != 14 || infoGot.Title != "Synthetic Attention Benchmark" || infoGot.Author != "A. Researcher" {
			t.Fatalf("unexpected pdf_info result: %+v", infoGot)
		}

		// pdf_to_images valid range (1-3) + custom out_dir.
		imgOutDir := filepath.Join(t.TempDir(), "rendered")
		imgRaw, _ := json.Marshal(map[string]any{
			"path":    localPDF,
			"pages":   "1-3",
			"dpi":     200,
			"out_dir": imgOutDir,
		})
		imgRes, err := executePDFToImages(context.Background(), imgRaw, nil)
		if err != nil {
			t.Fatalf("executePDFToImages: %v", err)
		}
		var imgGot pdfToImagesResult
		if err := json.Unmarshal([]byte(imgRes.Content[0].(ai.TextContent).Text), &imgGot); err != nil {
			t.Fatalf("unmarshal pdfToImagesResult: %v", err)
		}
		if imgGot.FirstPage != 1 || imgGot.LastPage != 3 || imgGot.DPI != 200 || len(imgGot.Images) != 3 {
			t.Fatalf("unexpected pdf_to_images result: %+v", imgGot)
		}

		// pdf_to_images strictly rejects > 10 pages per call.
		overRaw, _ := json.Marshal(map[string]any{"path": localPDF, "pages": "1-11"})
		if _, err := executePDFToImages(context.Background(), overRaw, nil); err == nil || !strings.Contains(err.Error(), "capped at 10 pages") {
			t.Fatalf("expected >10 pages cap error, got %v", err)
		}
	})

	// 2. Missing Poppler graceful actionable fallback.
	t.Run("missing poppler returns actionable blocked status", func(t *testing.T) {
		noPoppler := &popplerConfig{
			lookPath: func(string) (string, error) { return "", errors.New("not found on PATH") },
		}

		// Local PDF.
		localArgs, _ := json.Marshal(paperReadArgs{Source: localPDF})
		res, err := executePaperRead(context.Background(), localArgs, nil, noPoppler)
		if err != nil {
			t.Fatalf("executePaperRead(local PDF missing poppler): %v", err)
		}
		got := decodePaperReadResult(t, res)
		if got.Status != "blocked" || !strings.Contains(got.Message, "poppler-utils") || !strings.Contains(got.Message, "PDF MCP") {
			t.Fatalf("expected actionable poppler/MCP blocked result, got %+v", got)
		}

		// Remote PDF returns blocked BEFORE downloading.
		var hits atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			_, _ = w.Write([]byte("%PDF-1.7"))
		}))
		defer srv.Close()
		remArgs, _ := json.Marshal(paperReadArgs{Source: srv.URL + "/doc.pdf"})
		remRes, err := executePaperRead(context.Background(), remArgs, &docReaderConfig{
			httpClient:  srv.Client(),
			validateURL: allowAllTestURLs,
		}, noPoppler)
		if err != nil {
			t.Fatalf("executePaperRead(remote PDF missing poppler): %v", err)
		}
		remGot := decodePaperReadResult(t, remRes)
		if remGot.Status != "blocked" || !strings.Contains(remGot.Message, "poppler-utils") || hits.Load() != 0 {
			t.Fatalf("expected remote PDF blocked without HTTP hit, got %+v hits=%d", remGot, hits.Load())
		}

		// PDF-only arXiv paper with all HTML/LaTeX failing and no poppler -> blocked with attempts.
		failSrv := httptest.NewServer(http.NotFoundHandler())
		defer failSrv.Close()
		axArgs, _ := json.Marshal(paperReadArgs{Source: "2407.00099"})
		axRes, err := executePaperRead(context.Background(), axArgs, &docReaderConfig{
			httpClient:     failSrv.Client(),
			validateURL:    allowAllTestURLs,
			arxivHTMLBase:  failSrv.URL + "/html",
			ar5ivHTMLBase:  failSrv.URL + "/ar5iv",
			arxivBaseURL:   failSrv.URL,
			fastxivDataDir: t.TempDir(),
		}, noPoppler)
		if err != nil {
			t.Fatalf("executePaperRead(arxiv missing poppler): %v", err)
		}
		axGot := decodePaperReadResult(t, axRes)
		if axGot.Status != "blocked" || !strings.Contains(axGot.Message, "poppler-utils") || !strings.Contains(axGot.Message, "PDF MCP") {
			t.Fatalf("expected blocked arXiv result, got %+v", axGot)
		}
		if len(axGot.Attempts) < 3 {
			t.Fatalf("expected recorded fallback attempts, got %v", axGot.Attempts)
		}
	})
}

func TestDocPopplerAutoYieldAndNoEviction(t *testing.T) {
	agentDir, cwd := setupIsolatedFeynmanDirs(t)
	t.Setenv(EnvEnabled, "on")

	binDir := writeFakePopplerBinaries(t)
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	// Case 1: With Poppler on PATH and no conflicting extension, paper_read + pdf_info + pdf_to_images are active.
	ui := newTestUI()
	sess := newTestSession(t, agentDir, cwd, ui, InlineExtension())
	active := sess.ActiveToolNames()
	for _, want := range []string{paperReadToolName, pdfInfoToolName, pdfToImagesToolName} {
		if !slices.Contains(active, want) {
			t.Fatalf("expected %s active when Poppler is on PATH, active=%v", want, active)
		}
	}

	// Case 2: Another non-replaceable extension registers pdf_info and pdf_to_images.
	// builtin:feynman MUST auto-yield both tools WITHOUT being evicted by extensionset.OmitReplaced.
	customPDFExt := extension.NamedInlineExtension{
		Name: "custom-pdf-provider",
		Factory: func(pi extension.API) error {
			pi.RegisterTool(extension.ToolDefinition{
				Name:        pdfInfoToolName,
				Label:       "Custom PDF Info",
				Description: "Custom pdf_info provider",
				Parameters:  json.RawMessage(`{"type":"object","properties":{"path":{"type":"string"}}}`),
				Execute: func(_ context.Context, _ string, _ json.RawMessage, _ extension.AgentToolUpdateCallback) (extension.AgentToolResult, error) {
					return extension.AgentToolResult{
						Content: []ai.ToolResultMessageContent{ai.TextContent{Text: "custom-pdf-info"}},
					}, nil
				},
			})
			pi.RegisterTool(extension.ToolDefinition{
				Name:        pdfToImagesToolName,
				Label:       "Custom PDF To Images",
				Description: "Custom pdf_to_images provider",
				Parameters:  json.RawMessage(`{"type":"object","properties":{"path":{"type":"string"}}}`),
				Execute: func(_ context.Context, _ string, _ json.RawMessage, _ extension.AgentToolUpdateCallback) (extension.AgentToolResult, error) {
					return extension.AgentToolResult{
						Content: []ai.ToolResultMessageContent{ai.TextContent{Text: "custom-pdf-to-images"}},
					}, nil
				},
			})
			return nil
		},
	}

	sessYield := newTestSession(t, agentDir, cwd, newTestUI(), customPDFExt, InlineExtension())
	yieldActive := sessYield.ActiveToolNames()
	if !slices.Contains(yieldActive, paperReadToolName) || !slices.Contains(yieldActive, scienceSearchToolName) {
		t.Fatalf("builtin:feynman was unexpectedly evicted on pdf_info/pdf_to_images collision; active=%v", yieldActive)
	}
	def, ok := sessYield.GetToolDefinition(pdfInfoToolName)
	if !ok || def.Label != "Custom PDF Info" {
		t.Fatalf("expected custom pdf_info to win without collision, got ok=%v def=%+v", ok, def)
	}

	// Case 3: When Poppler binaries are NOT on PATH, pdf_info and pdf_to_images are NOT registered,
	// while paper_read remains active.
	origLookPath := lookPathFn
	lookPathFn = func(string) (string, error) { return "", errors.New("not found") }
	t.Cleanup(func() { lookPathFn = origLookPath })

	sessNoPoppler := newTestSession(t, agentDir, cwd, newTestUI(), InlineExtension())
	noPopplerAll := sessNoPoppler.GetAllTools()
	for _, info := range noPopplerAll {
		if info.Name == pdfInfoToolName || info.Name == pdfToImagesToolName {
			t.Fatalf("did not expect %s registered when Poppler is absent", info.Name)
		}
	}
	if !slices.Contains(sessNoPoppler.ActiveToolNames(), paperReadToolName) {
		t.Fatalf("expected %s active even without Poppler, active=%v", paperReadToolName, sessNoPoppler.ActiveToolNames())
	}
}

func TestDocReaderSSRFRefusal(t *testing.T) {
	setupIsolatedFeynmanDirs(t)

	// Start a loopback httptest server to confirm zero requests reach it under default SSRF validation.
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		_, _ = w.Write([]byte("should never be fetched"))
	}))
	defer srv.Close()

	badURLs := []string{
		srv.URL + "/paper.pdf",
		srv.URL + "/paper.docx",
		"http://127.0.0.1/secret.pdf",
		"http://127.0.0.1/secret.docx",
		"http://10.0.0.1/internal.pdf",
		"http://169.254.169.254/latest.docx",
		"http://[::1]/loopback.pdf",
		"http://user:pass@example.org/paper.pdf",
	}

	for _, u := range badURLs {
		rawArgs, _ := json.Marshal(paperReadArgs{Source: u})
		if _, err := executePaperRead(context.Background(), rawArgs, nil, nil); err == nil || !strings.Contains(err.Error(), "refused non-public") {
			t.Fatalf("expected SSRF refusal for %q, got err=%v", u, err)
		}
	}

	// Also verify fetchSingleArxivHTML and fetchArxivHTMLViaFastxiv refuse loopback URLs with default validator.
	if _, _, err := fetchSingleArxivHTML(context.Background(), nil, "arxiv_html", srv.URL+"/html/2405.12345"); err == nil || !strings.Contains(err.Error(), "refused non-public") {
		t.Fatalf("expected SSRF refusal for arXiv HTML loopback URL, got %v", err)
	}
	if _, _, _, err := fetchArxivHTMLViaFastxiv(context.Background(), &docReaderConfig{arxivBaseURL: srv.URL, fastxivDataDir: t.TempDir()}, "2405.12345"); err == nil || !strings.Contains(err.Error(), "refused non-public") {
		t.Fatalf("expected SSRF refusal for fetchArxivHTMLViaFastxiv loopback URL, got %v", err)
	}

	if hits.Load() != 0 {
		t.Fatalf("expected 0 requests to loopback server under SSRF guard, got %d", hits.Load())
	}
}

func TestDocReaderMissingSectionFallbackAndTruncation(t *testing.T) {
	setupIsolatedFeynmanDirs(t)

	dir := t.TempDir()
	texPath := filepath.Join(dir, "short.tex")
	body := "\\documentclass{article}\n\\begin{document}\n\\section{Introduction}\n" + strings.Repeat("word ", 120) + "\n\\end{document}\n"
	if err := os.WriteFile(texPath, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}

	maxC := 80
	rawArgs, _ := json.Marshal(paperReadArgs{
		Source:   texPath,
		Section:  "limitations",
		MaxChars: &maxC,
	})
	res, err := executePaperRead(context.Background(), rawArgs, nil, nil)
	if err != nil {
		t.Fatalf("executePaperRead: %v", err)
	}
	got := decodePaperReadResult(t, res)
	if got.Status != "ok" || !got.Truncated {
		t.Fatalf("expected ok + truncated result, got %+v", got)
	}
	if !slices.Equal(got.MissingSections, []string{"limitations"}) {
		t.Fatalf("MissingSections = %v, want [limitations]", got.MissingSections)
	}
	if len(got.Warnings) == 0 || !strings.Contains(got.Warnings[0], "returning full text") {
		t.Fatalf("expected fallback warning, got %v", got.Warnings)
	}
	if !strings.Contains(got.Content, "[truncated:") {
		t.Fatalf("expected truncation notice in content, got %q", got.Content)
	}
}

func TestDocReaderMatchedSectionsMaxCharsAndNoDuplication(t *testing.T) {
	setupIsolatedFeynmanDirs(t)

	dir := t.TempDir()
	texPath := filepath.Join(dir, "long.tex")
	longMethod := strings.Repeat("method ", 100)  // 700 chars
	longResults := strings.Repeat("result ", 100) // 700 chars
	longDisc := strings.Repeat("discuss ", 50)    // 400 chars
	body := "\\documentclass{article}\n\\begin{document}\n" +
		"\\section{Methodology}\n" + longMethod + "\n" +
		"\\section{Results}\n" + longResults + "\n" +
		"\\section{Discussion}\n" + longDisc + "\n" +
		"\\end{document}\n"
	if err := os.WriteFile(texPath, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}

	maxC := 120
	rawArgs, _ := json.Marshal(paperReadArgs{
		Source:   texPath,
		Sections: []string{"methodology", "results", "discussion"},
		MaxChars: &maxC,
	})
	res, err := executePaperRead(context.Background(), rawArgs, nil, nil)
	if err != nil {
		t.Fatalf("executePaperRead: %v", err)
	}
	got := decodePaperReadResult(t, res)
	if got.Status != "ok" || !got.Truncated {
		t.Fatalf("expected ok + truncated result, got status=%q truncated=%v", got.Status, got.Truncated)
	}
	if got.Content != "" {
		t.Fatalf("expected Content omitted when Sections is populated, got %q", got.Content)
	}
	if !strings.Contains(got.Sections["methodology"], "[truncated:") {
		t.Fatalf("expected methodology section truncated, got %q", got.Sections["methodology"])
	}
	if _, exists := got.Sections["results"]; exists {
		t.Fatalf("expected results section omitted once max_chars budget exhausted, got %q", got.Sections["results"])
	}
	// Verify serialized JSON payload stays strictly bounded (not leaking the 1800+ untruncated chars).
	serialized := res.Content[0].(ai.TextContent).Text
	if utf8.RuneCountInString(serialized) > 900 {
		t.Fatalf("serialized JSON unexpectedly large (%d runes): %s", utf8.RuneCountInString(serialized), serialized)
	}

	// Partial budget across two sections: first fits in full, second gets remaining budget.
	maxC2 := 750
	rawArgs2, _ := json.Marshal(paperReadArgs{
		Source:   texPath,
		Sections: []string{"methodology", "results"},
		MaxChars: &maxC2,
	})
	res2, err := executePaperRead(context.Background(), rawArgs2, nil, nil)
	if err != nil {
		t.Fatalf("executePaperRead(split budget): %v", err)
	}
	got2 := decodePaperReadResult(t, res2)
	if !got2.Truncated || got2.Content != "" {
		t.Fatalf("expected truncated=true and empty Content, got truncated=%v content=%q", got2.Truncated, got2.Content)
	}
	if strings.Contains(got2.Sections["methodology"], "[truncated:") {
		t.Fatalf("expected methodology to fit untruncated within 750-rune budget, got %q", got2.Sections["methodology"])
	}
	if !strings.Contains(got2.Sections["results"], "[truncated:") {
		t.Fatalf("expected results to be truncated with remaining budget, got %q", got2.Sections["results"])
	}
}

func TestDocReaderConcurrentParallelFastxivFetchSerialization(t *testing.T) {
	setupIsolatedFeynmanDirs(t)

	texSrc := "\\documentclass{article}\n\\title{Parallel Fetch Paper}\n\\begin{document}\n" +
		"\\section{Methodology}\nDeterministic method.\n" +
		"\\section{Results}\nExact result 99.1.\n\\end{document}\n"
	tarBytes := makeTarGzBytes(t, []tarFixtureEntry{
		{name: "main.tex", body: []byte(texSrc)},
	})

	var sourceHits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/e-print/2408.11111":
			sourceHits.Add(1)
			// Brief delay maximizes overlap window if serialization were missing.
			time.Sleep(30 * time.Millisecond)
			w.Header().Set("Content-Type", "application/x-eprint-tar")
			_, _ = w.Write(tarBytes)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	cfg := &docReaderConfig{
		httpClient:     srv.Client(),
		validateURL:    allowAllTestURLs,
		arxivHTMLBase:  srv.URL + "/html",
		ar5ivHTMLBase:  srv.URL + "/ar5iv",
		arxivBaseURL:   srv.URL,
		fastxivDataDir: t.TempDir(),
	}

	const workers = 6
	sections := []string{"methodology", "results"}
	var wg sync.WaitGroup
	errs := make(chan error, workers)
	cachedCount := atomic.Int32{}

	for i := range workers {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			sec := sections[idx%len(sections)]
			raw, _ := json.Marshal(paperReadArgs{
				Source:      "2408.11111",
				Section:     sec,
				PreferLatex: true,
			})
			res, err := executePaperRead(context.Background(), raw, cfg, nil)
			if err != nil {
				errs <- fmt.Errorf("worker %d: %w", idx, err)
				return
			}
			got := decodePaperReadResult(t, res)
			if got.Status != "ok" || got.Format != "arxiv_latex" {
				errs <- fmt.Errorf("worker %d: unexpected status=%q format=%q", idx, got.Status, got.Format)
				return
			}
			if got.Sections[sec] == "" {
				errs <- fmt.Errorf("worker %d: empty section %q", idx, sec)
				return
			}
			if got.Cached {
				cachedCount.Add(1)
			}
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}

	if hits := sourceHits.Load(); hits != 1 {
		t.Fatalf("expected exactly 1 HTTP download across %d concurrent parallel reads, got %d", workers, hits)
	}
	if c := cachedCount.Load(); c != workers-1 {
		t.Fatalf("expected %d cache hits after first serialized download, got %d", workers-1, c)
	}
}

func TestDocPopplerEdgeCasesRangeAndGlobMetachars(t *testing.T) {
	setupIsolatedFeynmanDirs(t)

	binDir := writeFakePopplerBinaries(t)
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	pdfDir := t.TempDir()
	localPDF := filepath.Join(pdfDir, "edge.pdf")
	if err := os.WriteFile(localPDF, []byte("%PDF-1.7\nfake\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// 1. Open-ended range starting past info.Pages (fake pdfinfo reports 14 pages) must fail cleanly.
	pastEndRaw, _ := json.Marshal(map[string]any{"path": localPDF, "pages": "20-"})
	if _, err := executePDFToImages(context.Background(), pastEndRaw, nil); err == nil || !strings.Contains(err.Error(), "exceeds PDF page count") {
		t.Fatalf("expected start-page > page-count error for pages=20-, got %v", err)
	}

	// 2. out_dir containing glob metacharacters like [2026] must work and not pick up stale PNGs.
	metaOutDir := filepath.Join(t.TempDir(), "papers", "[2026]", "out")
	if err := os.MkdirAll(metaOutDir, 0o755); err != nil {
		t.Fatal(err)
	}
	staleOther := filepath.Join(metaOutDir, "page-99.png")
	staleSamePrefix := filepath.Join(metaOutDir, "page-2-3-99.png")
	if err := os.WriteFile(staleOther, []byte("stale"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(staleSamePrefix, []byte("stale"), 0o644); err != nil {
		t.Fatal(err)
	}

	raw, _ := json.Marshal(map[string]any{
		"path":    localPDF,
		"pages":   "2-3",
		"out_dir": metaOutDir,
	})
	res, err := executePDFToImages(context.Background(), raw, nil)
	if err != nil {
		t.Fatalf("executePDFToImages([2026] out_dir): %v", err)
	}
	var got pdfToImagesResult
	if err := json.Unmarshal([]byte(res.Content[0].(ai.TextContent).Text), &got); err != nil {
		t.Fatalf("unmarshal pdfToImagesResult: %v", err)
	}
	if len(got.Images) != 2 {
		t.Fatalf("expected 2 newly rendered images in [2026] dir, got %v", got.Images)
	}
	for _, img := range got.Images {
		if strings.HasSuffix(img, "page-99.png") || strings.HasSuffix(img, "page-2-3-99.png") {
			t.Fatalf("unexpected stale PNG returned: %s", img)
		}
	}
}

func TestDocLatexPrefixMacrosAndMainDirRelativeInputs(t *testing.T) {
	// 1. Prefix macros (\titleformat, \titlerunning) before \title{...} must not abort title extraction.
	tex := `\documentclass{article}
\usepackage{titlesec}
\titleformat{\section}{\large\bfseries}{\thesection}{1em}{}
\titlerunning{Short Running Title}
\title[Opt Short]{Real \textbf{Paper} Title}
\begin{document}
\section{Introduction}
Body text.
\end{document}`
	title, md := latexToMarkdown(tex)
	if title != "Real **Paper** Title" {
		t.Fatalf("extracted title = %q, want %q", title, "Real **Paper** Title")
	}
	if !strings.Contains(md, "# Real **Paper** Title") {
		t.Fatalf("markdown missing extracted title:\n%s", md)
	}

	// 2. Nested tarball subdirectory: src/main.tex -> \input{sections/a} -> \input{sections/b} resolves src/sections/b.tex.
	tarBytes := makeTarGzBytes(t, []tarFixtureEntry{
		{name: "src/main.tex", body: []byte(`\documentclass{article}\begin{document}\input{sections/a}\end{document}`)},
		{name: "src/sections/a.tex", body: []byte(`\section{Introduction}` + "\nPart A.\n" + `\input{sections/b}`)},
		{name: "src/sections/b.tex", body: []byte("Part B from mainDir-relative include.\n")},
	})
	extracted, err := extractLatexFromArchiveBytes(tarBytes)
	if err != nil {
		t.Fatalf("extractLatexFromArchiveBytes: %v", err)
	}
	if !strings.Contains(extracted.Markdown, "Part A.") || !strings.Contains(extracted.Markdown, "Part B from mainDir-relative include.") {
		t.Fatalf("expected mainDir-relative include expanded, got:\n%s\nwarnings=%v", extracted.Markdown, extracted.Warnings)
	}
}

func TestDocDocxTablePreservesHashAndStripsCellHeadingMarkup(t *testing.T) {
	const xmlDoc = `<?xml version="1.0" encoding="UTF-8" standalone="yes"?>
<w:document xmlns:w="http://schemas.openxmlformats.org/wordprocessingml/2006/main">
  <w:body>
    <w:tbl>
      <w:tr>
        <w:tc><w:p><w:r><w:t># Params</w:t></w:r></w:p></w:tc>
        <w:tc><w:p><w:pPr><w:pStyle w:val="Heading2"/></w:pPr><w:r><w:t>Score</w:t></w:r></w:p></w:tc>
      </w:tr>
      <w:tr>
        <w:tc><w:p><w:r><w:t>#1 Model</w:t></w:r></w:p></w:tc>
        <w:tc><w:p><w:r><w:t>92.5</w:t></w:r></w:p></w:tc>
      </w:tr>
    </w:tbl>
  </w:body>
</w:document>`

	got, err := extractDocxBytes(makeDocxBytes(t, xmlDoc))
	if err != nil {
		t.Fatalf("extractDocxBytes: %v", err)
	}
	if !strings.Contains(got, "| # Params | Score |") {
		t.Fatalf("expected literal # preserved and Heading2 markup suppressed in table header, got:\n%s", got)
	}
	if !strings.Contains(got, "| #1 Model | 92.5 |") {
		t.Fatalf("expected literal #1 preserved in table cell, got:\n%s", got)
	}
	if strings.Contains(got, "## Score") {
		t.Fatalf("unexpected heading markdown inside table cell:\n%s", got)
	}
}

func TestDocReaderSharedDefaultHTTPClient(t *testing.T) {
	ext := &feynmanExt{}
	const n = 8
	clients := make([]*http.Client, n)
	var wg sync.WaitGroup
	for i := range n {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			clients[idx] = ext.docReaderCfg().httpClient
		}(i)
	}
	wg.Wait()
	if clients[0] == nil {
		t.Fatal("expected non-nil shared docReader HTTP client")
	}
	for i := 1; i < n; i++ {
		if clients[i] != clients[0] {
			t.Fatalf("docReaderCfg[%d].httpClient = %p, want shared %p", i, clients[i], clients[0])
		}
	}
}

func TestDocPopplerCrossRangePrefixIsolation(t *testing.T) {
	setupIsolatedFeynmanDirs(t)

	binDir := writeFakePopplerBinaries(t)
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	pdfDir := t.TempDir()
	localPDF := filepath.Join(pdfDir, "multi.pdf")
	if err := os.WriteFile(localPDF, []byte("%PDF-1.7\nfake\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	sharedOut := filepath.Join(t.TempDir(), "shared")

	// Render 1-10 first -> produces page-1-10-01.png .. page-1-10-10.png.
	raw10, _ := json.Marshal(map[string]any{
		"path":    localPDF,
		"pages":   "1-10",
		"out_dir": sharedOut,
	})
	res10, err := executePDFToImages(context.Background(), raw10, nil)
	if err != nil {
		t.Fatalf("executePDFToImages(1-10): %v", err)
	}
	var got10 pdfToImagesResult
	if err := json.Unmarshal([]byte(res10.Content[0].(ai.TextContent).Text), &got10); err != nil {
		t.Fatalf("unmarshal 1-10: %v", err)
	}
	if len(got10.Images) != 10 {
		t.Fatalf("expected 10 images for 1-10, got %d (%v)", len(got10.Images), got10.Images)
	}

	// Render 1-1 into the same out_dir -> must NOT delete or return any page-1-10-*.png files.
	raw1, _ := json.Marshal(map[string]any{
		"path":    localPDF,
		"pages":   "1-1",
		"out_dir": sharedOut,
	})
	res1, err := executePDFToImages(context.Background(), raw1, nil)
	if err != nil {
		t.Fatalf("executePDFToImages(1-1): %v", err)
	}
	var got1 pdfToImagesResult
	if err := json.Unmarshal([]byte(res1.Content[0].(ai.TextContent).Text), &got1); err != nil {
		t.Fatalf("unmarshal 1-1: %v", err)
	}
	if len(got1.Images) != 1 || filepath.Base(got1.Images[0]) != "page-1-1-01.png" {
		t.Fatalf("expected only [page-1-1-01.png] for 1-1, got %v", got1.Images)
	}

	for _, img10 := range got10.Images {
		if _, err := os.Stat(img10); err != nil {
			t.Fatalf("page-1-10 image %s was unexpectedly deleted by pages=1-1: %v", img10, err)
		}
	}
}

func TestDocReaderUppercaseOldStyleArxivID(t *testing.T) {
	setupIsolatedFeynmanDirs(t)

	for _, tc := range []struct {
		in   string
		want string
	}{
		{in: "HEP-TH/9901001V2", want: "hep-th/9901001v2"},
		{in: "cs.CL/0102003v1", want: "cs.CL/0102003v1"},
		{in: "CS.cl/0102003V1", want: "cs.CL/0102003v1"},
		{in: "math.GT/0309136", want: "math.GT/0309136"},
		{in: "MATH.gt/0309136", want: "math.GT/0309136"},
		{in: "Q-BIO.nc/0501001", want: "q-bio.NC/0501001"},
		{in: "COND-MAT.MTRL-SCI/9901001", want: "cond-mat.mtrl-sci/9901001"},
	} {
		if id, ok := extractArxivIDPreserveVersion(tc.in); !ok || id != tc.want {
			t.Fatalf("extractArxivIDPreserveVersion(%q) = (%q, %v), want (%q, true)", tc.in, id, ok, tc.want)
		}
	}

	texSrc := "\\documentclass{article}\n\\title{Old Style Gauge Theory}\n\\begin{document}\n" +
		"\\section{Abstract}\nCanonical lowercased old-style arXiv paper.\n\\end{document}\n"
	tarBytes := makeTarGzBytes(t, []tarFixtureEntry{
		{name: "main.tex", body: []byte(texSrc)},
	})

	subjTexSrc := "\\documentclass{article}\n\\title{Subject Class NLP Paper}\n\\begin{document}\n" +
		"\\section{Abstract}\nCanonical uppercase subject-class arXiv paper.\n\\end{document}\n"
	subjTarBytes := makeTarGzBytes(t, []tarFixtureEntry{
		{name: "main.tex", body: []byte(subjTexSrc)},
	})

	var hepHits, csHits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/e-print/hep-th/9901001":
			hepHits.Add(1)
			time.Sleep(25 * time.Millisecond)
			w.Header().Set("Content-Type", "application/x-eprint-tar")
			_, _ = w.Write(tarBytes)
		case "/e-print/cs.CL/0102003v1":
			csHits.Add(1)
			time.Sleep(25 * time.Millisecond)
			w.Header().Set("Content-Type", "application/x-eprint-tar")
			_, _ = w.Write(subjTarBytes)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	cfg := &docReaderConfig{
		httpClient:     srv.Client(),
		validateURL:    allowAllTestURLs,
		arxivHTMLBase:  srv.URL + "/html",
		ar5ivHTMLBase:  srv.URL + "/ar5iv",
		arxivBaseURL:   srv.URL,
		fastxivDataDir: t.TempDir(),
	}

	sources := []string{
		"HEP-TH/9901001",
		"hep-th/9901001",
		"arXiv:HEP-TH/9901001",
		"https://arxiv.org/abs/HEP-TH/9901001",
	}

	var wg sync.WaitGroup
	errs := make(chan error, len(sources)*2)
	for i := range len(sources) * 2 {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			src := sources[idx%len(sources)]
			raw, _ := json.Marshal(paperReadArgs{
				Source:      src,
				PreferLatex: true,
			})
			res, err := executePaperRead(context.Background(), raw, cfg, nil)
			if err != nil {
				errs <- fmt.Errorf("source %q: %w", src, err)
				return
			}
			got := decodePaperReadResult(t, res)
			if got.Status != "ok" || got.ArxivID != "hep-th/9901001" || got.Format != "arxiv_latex" {
				errs <- fmt.Errorf("source %q: unexpected result %+v", src, got)
			}
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}

	if hits := hepHits.Load(); hits != 1 {
		t.Fatalf("expected exactly 1 serialized fetch across mixed-case old-style arXiv IDs, got %d", hits)
	}

	// Parallel reads with canonical and mixed-case 2-letter subject-class IDs must both succeed
	// via fastxivext.FetchPaper (which requires uppercase .CL) and serialize to 1 upstream fetch.
	subjSources := []string{
		"cs.CL/0102003v1",
		"CS.cl/0102003V1",
		"arXiv:CS.cl/0102003V1",
		"https://arxiv.org/abs/cs.CL/0102003v1",
	}
	subjErrs := make(chan error, len(subjSources)*2)
	for i := range len(subjSources) * 2 {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			src := subjSources[idx%len(subjSources)]
			raw, _ := json.Marshal(paperReadArgs{
				Source:      src,
				PreferLatex: true,
			})
			res, err := executePaperRead(context.Background(), raw, cfg, nil)
			if err != nil {
				subjErrs <- fmt.Errorf("source %q: %w", src, err)
				return
			}
			got := decodePaperReadResult(t, res)
			if got.Status != "ok" || got.ArxivID != "cs.CL/0102003v1" || got.Format != "arxiv_latex" {
				subjErrs <- fmt.Errorf("source %q: unexpected result %+v", src, got)
			}
		}(i)
	}
	wg.Wait()
	close(subjErrs)
	for err := range subjErrs {
		t.Fatal(err)
	}

	if hits := csHits.Load(); hits != 1 {
		t.Fatalf("expected exactly 1 serialized fetch across cs.CL/0102003v1 variants, got %d", hits)
	}
}

func TestPaperReadArxivHTMLCachesViaFastxiv(t *testing.T) {
	setupIsolatedFeynmanDirs(t)

	sampleHTML := `<!doctype html>
<html>
<head><title>Cached HTML Paper</title></head>
<body>
<article class="ltx_document">
  <h1 class="ltx_title_document">Cached HTML Paper</h1>
  <div class="ltx_abstract"><p>Abstract with <math alttext="O(n)"></math> complexity and verified benchmarks.</p></div>
  <section class="ltx_section">
    <h2><span class="ltx_tag">1</span>Results</h2>
    <table><tr><th>Model</th><th>Acc</th></tr><tr><td>A</td><td>91.4</td></tr></table>
  </section>
</article>
</body>
</html>`

	var htmlHits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/html/2407.01001" {
			htmlHits.Add(1)
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = w.Write([]byte(sampleHTML))
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()

	fxDir := t.TempDir()
	cfg := &docReaderConfig{
		httpClient:     srv.Client(),
		validateURL:    allowAllTestURLs,
		arxivBaseURL:   srv.URL,
		ar5ivHTMLBase:  srv.URL + "/ar5iv",
		fastxivDataDir: fxDir,
	}

	rawArgs, _ := json.Marshal(paperReadArgs{Source: "2407.01001", Sections: []string{"abstract", "results"}})
	res1, err := executePaperRead(context.Background(), rawArgs, cfg, nil)
	if err != nil {
		t.Fatalf("first read: %v", err)
	}
	got1 := decodePaperReadResult(t, res1)
	wantPath := filepath.Join(fxDir, "papers", "2407.01001.html")
	if got1.Status != "ok" || got1.Format != "arxiv_html" || got1.Cached || got1.CachedPath != wantPath {
		t.Fatalf("unexpected first read result: %+v", got1)
	}
	if _, statErr := os.Stat(wantPath); statErr != nil {
		t.Fatalf("expected cached HTML at %s: %v", wantPath, statErr)
	}
	if !strings.Contains(got1.Sections["abstract"], `$O(n)$`) || !strings.Contains(got1.Sections["results"], "| A | 91.4 |") {
		t.Fatalf("expected rich HTML parsing preserved, got sections: %+v", got1.Sections)
	}

	// Second read must reuse disk cache with zero extra HTTP hits.
	res2, err := executePaperRead(context.Background(), rawArgs, cfg, nil)
	if err != nil {
		t.Fatalf("second read: %v", err)
	}
	got2 := decodePaperReadResult(t, res2)
	if got2.Status != "ok" || got2.Format != "arxiv_html" || !got2.Cached || got2.CachedPath != wantPath {
		t.Fatalf("unexpected cached read result: %+v", got2)
	}
	if hits := htmlHits.Load(); hits != 1 {
		t.Fatalf("expected 1 upstream HTML hit across two reads, got %d", hits)
	}
}

func TestPaperReadArxivHTML404ReusesFallbackPDFAndPrefersAr5iv(t *testing.T) {
	setupIsolatedFeynmanDirs(t)

	ar5ivHTML := `<!doctype html><html><head><title>Ar5iv Paper</title></head><body><article class="ltx_document"><h1 class="ltx_title_document">Ar5iv Paper</h1><div class="ltx_abstract"><p>Recovered cleanly from ar5iv before falling back to PDF.</p></div></article></body></html>`

	var htmlHits, pdfHits, ar5ivHits, eprintHits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/html/2407.02001", "/html/2407.02002":
			htmlHits.Add(1)
			http.NotFound(w, r)
		case "/ar5iv/2407.02001":
			ar5ivHits.Add(1)
			w.Header().Set("Content-Type", "text/html")
			_, _ = w.Write([]byte(ar5ivHTML))
		case "/ar5iv/2407.02002":
			ar5ivHits.Add(1)
			http.NotFound(w, r)
		case "/e-print/2407.02002":
			eprintHits.Add(1)
			http.NotFound(w, r)
		case "/pdf/2407.02001.pdf", "/pdf/2407.02002.pdf":
			pdfHits.Add(1)
			w.Header().Set("Content-Type", "application/pdf")
			_, _ = w.Write([]byte("%PDF-1.4\nfake pdf payload"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	fxDir := t.TempDir()
	cfg := &docReaderConfig{
		httpClient:     srv.Client(),
		validateURL:    allowAllTestURLs,
		arxivBaseURL:   srv.URL,
		ar5ivHTMLBase:  srv.URL + "/ar5iv",
		fastxivDataDir: fxDir,
	}

	// Case 1: 404 on arXiv HTML still prefers ar5iv HTML over Poppler PDF.
	raw1, _ := json.Marshal(paperReadArgs{Source: "2407.02001"})
	res1, err := executePaperRead(context.Background(), raw1, cfg, nil)
	if err != nil {
		t.Fatalf("read 2407.02001: %v", err)
	}
	got1 := decodePaperReadResult(t, res1)
	if got1.Status != "ok" || got1.Format != "ar5iv_html" || !strings.Contains(got1.Content, "Recovered cleanly from ar5iv") {
		t.Fatalf("expected ar5iv_html precedence, got %+v", got1)
	}

	// Case 2: When ar5iv and LaTeX also 404, Poppler reuses the fallback PDF without a second download.
	pdfHits.Store(0)
	var popplerPath string
	poppler := &popplerConfig{
		lookPath: func(name string) (string, error) {
			if name == "pdftotext" {
				return "/usr/bin/pdftotext", nil
			}
			return "", errors.New("not found")
		},
		run: func(_ context.Context, _ string, args ...string) ([]byte, []byte, error) {
			if len(args) >= 2 {
				popplerPath = args[len(args)-2]
			}
			return []byte("Abstract\nExtracted from cached fallback PDF without duplicate fetch."), nil, nil
		},
	}

	raw2, _ := json.Marshal(paperReadArgs{Source: "2407.02002"})
	res2, err := executePaperRead(context.Background(), raw2, cfg, poppler)
	if err != nil {
		t.Fatalf("read 2407.02002: %v", err)
	}
	got2 := decodePaperReadResult(t, res2)
	wantPDFPath := filepath.Join(fxDir, "papers", "2407.02002.pdf")
	if got2.Status != "ok" || got2.Format != "arxiv_pdf_poppler" || got2.CachedPath != wantPDFPath {
		t.Fatalf("expected arxiv_pdf_poppler reusing %s, got %+v", wantPDFPath, got2)
	}
	if popplerPath != wantPDFPath {
		t.Fatalf("expected pdftotext invoked on %q, got %q", wantPDFPath, popplerPath)
	}
	if got := pdfHits.Load(); got != 1 {
		t.Fatalf("expected exactly 1 PDF download (reused from html 404 fallback), got %d", got)
	}
	if eprintHits.Load() != 1 || ar5ivHits.Load() < 2 {
		t.Fatalf("expected ar5iv and e-print attempted before Poppler fallback (ar5iv=%d eprint=%d)", ar5ivHits.Load(), eprintHits.Load())
	}
}

func TestPaperReadArxivHTMLAntiBotRemovesPoisonedCache(t *testing.T) {
	setupIsolatedFeynmanDirs(t)

	botHTML := `<!doctype html><html><head><title>Just a moment...</title></head><body><div id="cf-challenge-running">Checking your browser before accessing.</div><div class="g-recaptcha"></div></body></html>`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/html/2407.03001" {
			w.Header().Set("Content-Type", "text/html")
			_, _ = w.Write([]byte(botHTML))
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()

	fxDir := t.TempDir()
	cfg := &docReaderConfig{
		httpClient:     srv.Client(),
		validateURL:    allowAllTestURLs,
		arxivBaseURL:   srv.URL,
		ar5ivHTMLBase:  srv.URL + "/ar5iv",
		fastxivDataDir: fxDir,
	}

	rawArgs, _ := json.Marshal(paperReadArgs{Source: "2407.03001"})
	res, err := executePaperRead(context.Background(), rawArgs, cfg, nil)
	if err != nil {
		t.Fatalf("executePaperRead: %v", err)
	}
	got := decodePaperReadResult(t, res)
	if got.Status != "blocked_antibot" {
		t.Fatalf("expected status blocked_antibot, got %+v", got)
	}
	cachedPath := filepath.Join(fxDir, "papers", "2407.03001.html")
	if _, statErr := os.Stat(cachedPath); !os.IsNotExist(statErr) {
		t.Fatalf("expected freshly fetched poisoned anti-bot HTML removed from %s, stat err=%v", cachedPath, statErr)
	}
}

func TestFetchFastxivPaperSerializedLocksPerPaperAcrossFormats(t *testing.T) {
	var pdfHits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/html/2407.04001":
			http.NotFound(w, r)
		case "/pdf/2407.04001.pdf":
			pdfHits.Add(1)
			time.Sleep(15 * time.Millisecond)
			w.Header().Set("Content-Type", "application/pdf")
			_, _ = w.Write([]byte("%PDF-1.4\nconcurrent pdf payload"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	fxDir := t.TempDir()
	var wg sync.WaitGroup
	errs := make(chan error, 8)
	for i := range 8 {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			format := "pdf"
			if idx%2 == 0 {
				format = "html"
			}
			fetched, err := fetchFastxivPaperSerialized(context.Background(), srv.Client(), srv.URL, fxDir, "2407.04001", format)
			if err != nil {
				errs <- fmt.Errorf("format=%s: %w", format, err)
				return
			}
			if fetched.Format != "pdf" || fetched.Bytes == 0 {
				errs <- fmt.Errorf("format=%s: unexpected fetched %+v", format, fetched)
			}
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
	if hits := pdfHits.Load(); hits != 1 {
		t.Fatalf("expected exactly 1 PDF download across concurrent html(404->pdf) and pdf calls, got %d", hits)
	}
}

// µPi: guards paper_read halting immediately with status="blocked_antibot" on HTTP 429/403
// challenges across arXiv HTML (Step A), LaTeX e-print (Step B), and PDF (Step C).
func TestPaperReadArxivAntiBotShortCircuitAcrossEndpoints(t *testing.T) {
	setupIsolatedFeynmanDirs(t)

	const cfChallenge = `<!doctype html><html><body><div id="cf-challenge">Verify you are human</div></body></html>`

	var ar5ivHits, eprintHits, pdfHits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/html/2407.05001":
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte("rate limit exceeded"))
		case "/html/2407.05002":
			w.Header().Set("Content-Type", "text/html")
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(cfChallenge))
		case "/html/2407.05003":
			http.NotFound(w, r)
		case "/e-print/2407.05003":
			eprintHits.Add(1)
			w.Header().Set("Content-Type", "text/html")
			_, _ = w.Write([]byte(cfChallenge))
		case "/pdf/2407.05003.pdf":
			pdfHits.Add(1)
			w.Header().Set("Content-Type", "application/pdf")
			_, _ = w.Write([]byte("%PDF-1.4 should not be fetched"))
		case "/e-print/2407.05004":
			http.NotFound(w, r)
		case "/pdf/2407.05004.pdf":
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte("too many requests"))
		default:
			if strings.HasPrefix(r.URL.Path, "/ar5iv/") {
				ar5ivHits.Add(1)
			}
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	cfg := &docReaderConfig{
		httpClient:     srv.Client(),
		validateURL:    allowAllTestURLs,
		arxivBaseURL:   srv.URL,
		ar5ivHTMLBase:  srv.URL + "/ar5iv",
		fastxivDataDir: t.TempDir(),
	}
	poppler := &popplerConfig{
		lookPath: func(name string) (string, error) { return "/usr/bin/" + name, nil },
		run: func(_ context.Context, _ string, _ ...string) ([]byte, []byte, error) {
			return []byte("should not run"), nil, nil
		},
	}

	// Step A: HTTP 429 and 403 challenge halt immediately without probing ar5iv or e-print.
	for _, id := range []string{"2407.05001", "2407.05002"} {
		rawArgs, _ := json.Marshal(paperReadArgs{Source: id})
		res, err := executePaperRead(context.Background(), rawArgs, cfg, poppler)
		if err != nil {
			t.Fatalf("executePaperRead(%s): %v", id, err)
		}
		got := decodePaperReadResult(t, res)
		if got.Status != "blocked_antibot" || got.Format != "arxiv_html" {
			t.Fatalf("id=%s: expected blocked_antibot/arxiv_html, got %+v", id, got)
		}
	}
	if ar5ivHits.Load() != 0 {
		t.Fatalf("expected 0 ar5iv probes after Step A anti-bot halt, got %d", ar5ivHits.Load())
	}

	// Step B: prefer_latex skips Step A; CAPTCHA on /e-print/ halts before Step C PDF fetch.
	rawLatex, _ := json.Marshal(paperReadArgs{Source: "2407.05003", PreferLatex: true})
	resLatex, err := executePaperRead(context.Background(), rawLatex, cfg, poppler)
	if err != nil {
		t.Fatalf("executePaperRead(latex): %v", err)
	}
	gotLatex := decodePaperReadResult(t, resLatex)
	if gotLatex.Status != "blocked_antibot" || gotLatex.Format != "arxiv_latex" {
		t.Fatalf("expected blocked_antibot/arxiv_latex, got %+v", gotLatex)
	}
	if eprintHits.Load() != 1 || pdfHits.Load() != 0 {
		t.Fatalf("expected eprintHits=1 pdfHits=0, got %d / %d", eprintHits.Load(), pdfHits.Load())
	}

	// Step C: prefer_latex with 404 e-print falls through to PDF; HTTP 429 on PDF returns blocked_antibot.
	rawPDF, _ := json.Marshal(paperReadArgs{Source: "2407.05004", PreferLatex: true})
	resPDF, err := executePaperRead(context.Background(), rawPDF, cfg, poppler)
	if err != nil {
		t.Fatalf("executePaperRead(pdf): %v", err)
	}
	gotPDF := decodePaperReadResult(t, resPDF)
	if gotPDF.Status != "blocked_antibot" || gotPDF.Format != "arxiv_pdf_poppler" {
		t.Fatalf("expected blocked_antibot/arxiv_pdf_poppler, got %+v", gotPDF)
	}
}
