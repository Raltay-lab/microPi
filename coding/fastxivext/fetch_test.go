package fastxivext

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

func TestNormalizeArxivID(t *testing.T) {
	valid := map[string]string{
		"2408.11850":                                "2408.11850",
		"arXiv:2408.11850v2":                        "2408.11850v2",
		"  hep-th/9901001 ":                         "hep-th/9901001",
		"cs.CL/0102003v1":                           "cs.CL/0102003v1",
		"https://arxiv.org/abs/2408.11850v2":        "2408.11850v2",
		"https://arxiv.org/pdf/2408.11850v1.pdf":    "2408.11850v1",
		"https://arxiv.org/html/2408.11850":         "2408.11850",
		"https://www.alphaxiv.org/abs/2408.11850v3": "2408.11850v3",
	}
	for in, want := range valid {
		got, err := normalizeArxivID(in)
		if err != nil || got != want {
			t.Errorf("normalizeArxivID(%q) = (%q, %v), want (%q, nil)", in, got, err, want)
		}
	}
	invalid := []string{"", "../etc/passwd", "https://arxiv.org/abs/../etc/passwd", "2408.11850;rm", "not-an-id"}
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

func TestFetchPaperValidationCacheEvictionAndConcurrency(t *testing.T) {
	var serveValid atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/pdf/2408.11851.pdf":
			if !serveValid.Load() {
				w.Header().Set("Content-Type", "text/html")
				_, _ = w.Write([]byte("<html><body>oops</body></html>"))
				return
			}
			w.Header().Set("Content-Type", "application/pdf")
			_, _ = w.Write([]byte("%PDF-1.7 valid"))
		case "/e-print/2408.11851":
			if !serveValid.Load() {
				w.Header().Set("Content-Type", "text/html")
				_, _ = w.Write([]byte("<!doctype html><html><body>error</body></html>"))
				return
			}
			w.Header().Set("Content-Type", "application/x-gzip")
			_, _ = w.Write([]byte("\x1f\x8bfake-tar-gz"))
		case "/html/2408.11852":
			w.Header().Set("Content-Type", "text/html")
			_, _ = w.Write([]byte("<html><body><h1>HTML is not available for this paper</h1></body></html>"))
		case "/pdf/2408.11852.pdf":
			w.Header().Set("Content-Type", "application/pdf")
			_, _ = w.Write([]byte("%PDF-1.5 fallback"))
		case "/html/2408.11853":
			w.Header().Set("Content-Type", "text/html")
			_, _ = w.Write([]byte("<html><body>Please verify you are human (captcha)</body></html>"))
		case "/pdf/2408.11854.pdf":
			w.Header().Set("Content-Type", "application/pdf")
			_, _ = w.Write([]byte("%PDF-1.7 parallel"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	dir := t.TempDir()
	papersDir := filepath.Join(dir, "papers")
	if err := os.MkdirAll(papersDir, 0o755); err != nil {
		t.Fatal(err)
	}

	// Reject HTML response for pdf and source.
	if _, err := FetchPaper(context.Background(), srv.Client(), srv.URL, dir, "2408.11851", "pdf", ""); err == nil {
		t.Fatal("expected HTML response for pdf to fail")
	}
	if _, err := FetchPaper(context.Background(), srv.Client(), srv.URL, dir, "2408.11851", "source", ""); err == nil {
		t.Fatal("expected HTML response for source to fail")
	}

	// Evict corrupt cached PDF and HTML-as-source, then re-download valid bytes.
	if err := os.WriteFile(filepath.Join(papersDir, "2408.11851.pdf"), []byte("not-a-pdf"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(papersDir, "2408.11851.tar.gz"), []byte("<html>corrupt</html>"), 0o644); err != nil {
		t.Fatal(err)
	}
	serveValid.Store(true)
	pdfRes, err := FetchPaper(context.Background(), srv.Client(), srv.URL, dir, "2408.11851", "pdf", "")
	if err != nil || pdfRes.Cached {
		t.Fatalf("expected corrupt cached pdf to be re-downloaded: res=%+v err=%v", pdfRes, err)
	}
	srcRes, err := FetchPaper(context.Background(), srv.Client(), srv.URL, dir, "2408.11851", "source", "")
	if err != nil || srcRes.Cached {
		t.Fatalf("expected corrupt cached source to be re-downloaded: res=%+v err=%v", srcRes, err)
	}

	// HTTP 200 "HTML is not available" falls back to PDF, including when the PDF is already cached.
	fb1, err := FetchPaper(context.Background(), srv.Client(), srv.URL, dir, "2408.11852", "text", "")
	if err != nil || !fb1.Fallback || fb1.Format != "pdf" || fb1.Cached {
		t.Fatalf("expected uncached fallback to pdf: res=%+v err=%v", fb1, err)
	}
	fb2, err := FetchPaper(context.Background(), srv.Client(), srv.URL, dir, "2408.11852", "text", "")
	if err != nil || !fb2.Fallback || fb2.Format != "pdf" || !fb2.Cached {
		t.Fatalf("expected cached fallback to report Fallback=true and Cached=true: res=%+v err=%v", fb2, err)
	}

	// Captcha page rejected and not cached.
	if _, err := FetchPaper(context.Background(), srv.Client(), srv.URL, dir, "2408.11853", "html", ""); err == nil {
		t.Fatal("expected captcha page to fail")
	}
	if _, err := os.Stat(filepath.Join(papersDir, "2408.11853.html")); !os.IsNotExist(err) {
		t.Fatal("captcha page must not be cached")
	}

	// Concurrent same-ID downloads must succeed with zero leftover .tmp files.
	var wg sync.WaitGroup
	errs := make(chan error, 8)
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			res, err := FetchPaper(context.Background(), srv.Client(), srv.URL, dir, "2408.11854", "pdf", "")
			if err == nil && !filepath.IsAbs(res.Path) {
				errs <- os.ErrInvalid
				return
			}
			errs <- err
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("parallel FetchPaper failed: %v", err)
		}
	}
	entries, err := os.ReadDir(papersDir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".tmp") {
			t.Fatalf("leftover temp file: %s", e.Name())
		}
	}
}

func TestSettingsPermissionsAndCloseGuards(t *testing.T) {
	cfgRoot := t.TempDir()
	agentDir := filepath.Join(cfgRoot, "agent")
	SetAgentDir(func() (string, error) { return agentDir, nil })
	defer SetAgentDir(nil)

	s := DefaultSettings()
	s.Enabled = true
	if err := SaveSettings(s); err != nil {
		t.Fatalf("SaveSettings: %v", err)
	}
	dirInfo, err := os.Stat(agentDir)
	if err != nil {
		t.Fatal(err)
	}
	if dirInfo.Mode().Perm() != 0o700 {
		t.Fatalf("settings dir mode = %o, want 0700", dirInfo.Mode().Perm())
	}
	fileInfo, err := os.Stat(SettingsPath())
	if err != nil {
		t.Fatal(err)
	}
	if fileInfo.Mode().Perm() != 0o600 {
		t.Fatalf("settings file mode = %o, want 0600", fileInfo.Mode().Perm())
	}

	lib := NewLibrary(filepath.Join(cfgRoot, "data"), DefaultPrior, DefaultPool)
	if err := lib.Close(); err != nil {
		t.Fatal(err)
	}
	if eng := lib.ensureEngine(); eng != nil {
		t.Fatal("expected ensureEngine to return nil after Close")
	}

	ctrl := &controller{}
	bgCtx := ctrl.bgContext()
	ctrl.close()
	if bgCtx.Err() == nil {
		t.Fatal("expected ctrl.close() to cancel background context")
	}
}

// µPi: guards ErrCaptchaOrRateLimit across html, text, pdf, and source for HTTP 200 challenge
// pages, HTTP 429 rate-limit responses, and HTTP 403/503 anti-bot challenges (without false
// positives on plain 403/503 errors).
func TestFetchPaperCaptchaAndRateLimitSentinel(t *testing.T) {
	const captchaBody = `<!doctype html><html><body><div id="cf-challenge">Please verify you are human</div></body></html>`

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/html/2408.20001", "/pdf/2408.20001.pdf", "/e-print/2408.20001":
			w.Header().Set("Content-Type", "text/html")
			_, _ = w.Write([]byte(captchaBody))
		case "/pdf/2408.20002.pdf", "/e-print/2408.20002":
			// Challenge HTML served with misleading binary content-type.
			w.Header().Set("Content-Type", "application/octet-stream")
			_, _ = w.Write([]byte(captchaBody))
		case "/html/2408.20003", "/pdf/2408.20003.pdf":
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte("slow down"))
		case "/html/2408.20004":
			w.Header().Set("Content-Type", "text/html")
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(captchaBody))
		case "/e-print/2408.20004":
			w.Header().Set("Content-Type", "text/html")
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(captchaBody))
		case "/html/2408.20005":
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte("plain forbidden"))
		case "/pdf/2408.20005.pdf":
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte("maintenance window"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	dir := t.TempDir()
	papersDir := filepath.Join(dir, "papers")

	wantSentinel := []struct {
		id     string
		format string
	}{
		{"2408.20001", "html"},
		{"2408.20001", "text"},
		{"2408.20001", "pdf"},
		{"2408.20001", "source"},
		{"2408.20002", "pdf"},
		{"2408.20002", "source"},
		{"2408.20003", "html"},
		{"2408.20003", "pdf"},
		{"2408.20004", "html"},
		{"2408.20004", "source"},
	}
	for _, tc := range wantSentinel {
		_, err := FetchPaper(context.Background(), srv.Client(), srv.URL, dir, tc.id, tc.format, "")
		if !errors.Is(err, ErrCaptchaOrRateLimit) {
			t.Errorf("FetchPaper(%s, %s) err = %v, want errors.Is(_, ErrCaptchaOrRateLimit)", tc.id, tc.format, err)
		}
	}

	plainErrors := []struct {
		id     string
		format string
	}{
		{"2408.20005", "html"},
		{"2408.20005", "pdf"},
	}
	for _, tc := range plainErrors {
		_, err := FetchPaper(context.Background(), srv.Client(), srv.URL, dir, tc.id, tc.format, "")
		if err == nil {
			t.Errorf("FetchPaper(%s, %s) succeeded, want HTTP error", tc.id, tc.format)
		} else if errors.Is(err, ErrCaptchaOrRateLimit) {
			t.Errorf("FetchPaper(%s, %s) unexpectedly matched ErrCaptchaOrRateLimit: %v", tc.id, tc.format, err)
		}
	}

	entries, err := os.ReadDir(papersDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("expected zero cached files after rejected downloads, got %d", len(entries))
	}
}
