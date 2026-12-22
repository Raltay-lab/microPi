package fastxivext

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestNormalizeArxivID(t *testing.T) {
	valid := map[string]string{
		"2408.11850":         "2408.11850",
		"arXiv:2408.11850v2": "2408.11850v2",
		"  hep-th/9901001 ":  "hep-th/9901001",
		"cs.CL/0102003v1":    "cs.CL/0102003v1",
	}
	for in, want := range valid {
		got, err := normalizeArxivID(in)
		if err != nil || got != want {
			t.Errorf("normalizeArxivID(%q) = (%q, %v), want (%q, nil)", in, got, err, want)
		}
	}
	invalid := []string{"", "../etc/passwd", "2408.11850;rm", "not-an-id"}
	for _, in := range invalid {
		if _, err := normalizeArxivID(in); err == nil {
			t.Errorf("expected normalizeArxivID(%q) to fail", in)
		}
	}
}

func TestFetchPaperPDFSourceHTMLTextAndFallback(t *testing.T) {
	hits := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		switch r.URL.Path {
		case "/pdf/2408.11850.pdf":
			_, _ = w.Write([]byte("%PDF-1.4 fake paper"))
		case "/pdf/9901.0001.pdf":
			_, _ = w.Write([]byte("%PDF-1.4 old paper"))
		case "/e-print/2408.11850":
			_, _ = w.Write([]byte("fake-latex-tar-gz"))
		case "/html/2408.11850":
			_, _ = w.Write([]byte(`<html><head><style>body{}</style><script>x=1</script></head><body><h1>PEARL</h1><p>Parallel &amp; adaptive decoding.</p></body></html>`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	dir := t.TempDir()

	// PDF fetch + cache
	res, err := FetchPaper(context.Background(), srv.Client(), srv.URL, dir, "2408.11850", "pdf", "")
	if err != nil {
		t.Fatalf("FetchPaper pdf: %v", err)
	}
	if res.Cached || res.Format != "pdf" || !strings.HasSuffix(res.Path, filepath.Join("papers", "2408.11850.pdf")) {
		t.Fatalf("unexpected pdf result: %+v", res)
	}
	res2, err := FetchPaper(context.Background(), srv.Client(), srv.URL, dir, "2408.11850", "pdf", "")
	if err != nil || !res2.Cached || hits != 1 {
		t.Fatalf("expected cached hit without network call: res=%+v, err=%v, hits=%d", res2, err, hits)
	}

	// HTML fetch
	htmlRes, err := FetchPaper(context.Background(), srv.Client(), srv.URL, dir, "2408.11850", "html", "")
	if err != nil || htmlRes.Format != "html" || !strings.HasSuffix(htmlRes.Path, "2408.11850.html") {
		t.Fatalf("unexpected html result: %+v, err=%v", htmlRes, err)
	}

	// Readable text/markdown fetch
	txtRes, err := FetchPaper(context.Background(), srv.Client(), srv.URL, dir, "2408.11850", "text", "")
	if err != nil || txtRes.Format != "text" || !strings.HasSuffix(txtRes.Path, "2408.11850.md") {
		t.Fatalf("unexpected text result: %+v, err=%v", txtRes, err)
	}
	txtData, err := os.ReadFile(txtRes.Path)
	if err != nil {
		t.Fatalf("read text file: %v", err)
	}
	gotTxt := string(txtData)
	if !strings.Contains(gotTxt, "PEARL") || !strings.Contains(gotTxt, "Parallel & adaptive decoding.") || strings.Contains(gotTxt, "x=1") {
		t.Fatalf("unexpected extracted text: %q", gotTxt)
	}

	// Fallback from text -> pdf when /html/<id> returns 404
	fbRes, err := FetchPaper(context.Background(), srv.Client(), srv.URL, dir, "9901.0001", "text", "")
	if err != nil || !fbRes.Fallback || fbRes.Format != "pdf" || !strings.HasSuffix(fbRes.Path, "9901.0001.pdf") {
		t.Fatalf("expected fallback to pdf: %+v, err=%v", fbRes, err)
	}

	// Source bundle fetch into custom destDir
	customDir := filepath.Join(dir, "custom")
	srcRes, err := FetchPaper(context.Background(), srv.Client(), srv.URL, dir, "arXiv:2408.11850", "source", customDir)
	if err != nil {
		t.Fatalf("FetchPaper source: %v", err)
	}
	if srcRes.Format != "source" || !strings.HasPrefix(srcRes.Path, customDir) || !strings.HasSuffix(srcRes.Path, ".tar.gz") {
		t.Fatalf("unexpected source result: %+v", srcRes)
	}
}
