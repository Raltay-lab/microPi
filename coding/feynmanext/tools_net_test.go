package feynmanext

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MichaelKinsy/PiG/ai"
	"github.com/MichaelKinsy/PiG/coding/extension"
	"github.com/MichaelKinsy/PiG/coding/extension/extensiontest"
)

func decodeToolResultJSON[T any](t *testing.T, res extension.AgentToolResult) T {
	t.Helper()
	if len(res.Content) == 0 {
		t.Fatal("empty tool result content")
	}
	tc, ok := res.Content[0].(ai.TextContent)
	if !ok {
		t.Fatalf("expected ai.TextContent, got %T", res.Content[0])
	}
	var out T
	if err := json.Unmarshal([]byte(tc.Text), &out); err != nil {
		t.Fatalf("unmarshal tool JSON: %v\nraw:\n%s", err, tc.Text)
	}
	return out
}

func TestWebFetchSSRFRefusal(t *testing.T) {
	setupIsolatedFeynmanDirs(t)
	cfg := defaultWebFetchConfig()

	blockedURLs := []string{
		"http://127.0.0.1/",
		"http://127.0.0.1:80/secret",
		"http://10.0.0.1/internal",
		"http://192.168.1.1/router",
		"http://169.254.169.254/latest/meta-data/",
		"http://localhost/admin",
		"http://[::1]/",
		"file:///etc/passwd",
		"ftp://example.com/file.txt",
		"https://example.com:8443/nonstandard",
	}
	for _, rawURL := range blockedURLs {
		args, _ := json.Marshal(map[string]any{"url": rawURL})
		if _, err := executeWebFetch(context.Background(), args, cfg); err == nil {
			t.Errorf("expected SSRF refusal for %q, got nil error", rawURL)
		}
	}
}

func TestWebFetchContentTypesTruncationSavePathAndClassifications(t *testing.T) {
	_, cwd := setupIsolatedFeynmanDirs(t)

	longArticleMentioningCaptcha := "<html><body><article>" +
		strings.Repeat("Academic overview of reCAPTCHA usability and web bot research findings. ", 35) +
		"</article></body></html>"

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/html":
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = io.WriteString(w, `<html><head><title>Skip</title><style>body{}</style></head><body><script>ignore()</script><nav>menu</nav><main><h1>Paper Title</h1><p>Key finding: 42% speedup.</p></main><footer>copyright</footer></body></html>`)
		case "/json":
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"metric":"accuracy","score":0.95}`)
		case "/plain":
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			_, _ = io.WriteString(w, strings.Repeat("abcdefghij", 15)) // 150 chars
		case "/markdown":
			w.Header().Set("Content-Type", "text/markdown")
			_, _ = io.WriteString(w, "# Notes\n\n- bullet one\n")
		case "/xml":
			w.Header().Set("Content-Type", "application/atom+xml")
			_, _ = io.WriteString(w, `<feed><title>arXiv</title></feed>`)
		case "/cf-403":
			w.Header().Set("Content-Type", "text/html")
			w.Header().Set("Cf-Mitigated", "challenge")
			w.WriteHeader(http.StatusForbidden)
			_, _ = io.WriteString(w, `<html><head><title>Just a moment...</title></head><body><div id="cf-browser-verification">Checking your browser</div></body></html>`)
		case "/recaptcha-429":
			w.Header().Set("Content-Type", "text/html")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = io.WriteString(w, `<html><body><div class="g-recaptcha" data-sitekey="abc"></div><p>Verify you are human</p></body></html>`)
		case "/hcaptcha-403":
			w.Header().Set("Content-Type", "text/html")
			w.WriteHeader(http.StatusForbidden)
			_, _ = io.WriteString(w, `<html><body><div class="h-captcha"></div></body></html>`)
		case "/article-about-captcha":
			w.Header().Set("Content-Type", "text/html")
			_, _ = io.WriteString(w, longArticleMentioningCaptcha)
		case "/spa-shell":
			w.Header().Set("Content-Type", "text/html")
			_, _ = io.WriteString(w, `<html><head><script id="__NEXT_DATA__" type="application/json">`+strings.Repeat("x", 3000)+`</script></head><body><div id="root"></div><noscript>You need to enable JavaScript to run this app.</noscript></body></html>`)
		case "/err-502":
			w.Header().Set("Content-Type", "text/plain")
			w.WriteHeader(http.StatusBadGateway)
			_, _ = io.WriteString(w, "upstream gateway failed")
		case "/pdf":
			w.Header().Set("Content-Type", "application/pdf")
			_, _ = io.WriteString(w, "%PDF-1.7 fake")
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	cfg := &webFetchConfig{
		httpClient:  srv.Client(),
		validateURL: func(*url.URL) bool { return true },
		timeout:     5 * time.Second,
	}

	call := func(params map[string]any) (webFetchResult, error) {
		raw, _ := json.Marshal(params)
		ctx := extension.WithContext(context.Background(), extension.NewContext(cwd, extension.NoopUIContext, func() error { return nil }, extension.ContextActions{}))
		// Set working directory by passing cwd via relative save_path resolution fallback if session is nil.
		res, err := executeWebFetch(ctx, raw, cfg)
		if err != nil {
			return webFetchResult{}, err
		}
		return decodeToolResultJSON[webFetchResult](t, res), nil
	}

	// HTML extraction strips script/style/nav/footer.
	gotHTML, err := call(map[string]any{"url": srv.URL + "/html"})
	if err != nil {
		t.Fatalf("/html: %v", err)
	}
	if gotHTML.Status != "ok" || !strings.Contains(gotHTML.Content, "Paper Title") || !strings.Contains(gotHTML.Content, "42% speedup") {
		t.Fatalf("unexpected /html result: %+v", gotHTML)
	}
	if strings.Contains(gotHTML.Content, "ignore()") || strings.Contains(gotHTML.Content, "menu") || strings.Contains(gotHTML.Content, "copyright") {
		t.Fatalf("expected non-content tags stripped, got %q", gotHTML.Content)
	}

	// JSON, Markdown, Atom+XML handling.
	gotJSON, err := call(map[string]any{"url": srv.URL + "/json"})
	if err != nil || gotJSON.Status != "ok" || !strings.Contains(gotJSON.Content, `"score":0.95`) {
		t.Fatalf("/json: err=%v res=%+v", err, gotJSON)
	}
	gotMD, err := call(map[string]any{"url": srv.URL + "/markdown"})
	if err != nil || gotMD.Status != "ok" || !strings.Contains(gotMD.Content, "# Notes") {
		t.Fatalf("/markdown: err=%v res=%+v", err, gotMD)
	}
	gotXML, err := call(map[string]any{"url": srv.URL + "/xml"})
	if err != nil || gotXML.Status != "ok" || !strings.Contains(gotXML.Content, "<title>arXiv</title>") {
		t.Fatalf("/xml: err=%v res=%+v", err, gotXML)
	}

	// max_chars truncation.
	gotTrunc, err := call(map[string]any{"url": srv.URL + "/plain", "max_chars": 40})
	if err != nil {
		t.Fatalf("/plain trunc: %v", err)
	}
	if gotTrunc.Status != "ok" || !gotTrunc.Truncated || gotTrunc.SizeChars != 150 || !strings.Contains(gotTrunc.Content, "[truncated: 110 chars omitted]") {
		t.Fatalf("unexpected truncation result: %+v", gotTrunc)
	}

	// save_path writes full text atomically with 0600 perms and returns short preview.
	outFile := filepath.Join(t.TempDir(), "scratch", "saved.txt")
	gotSaved, err := call(map[string]any{"url": srv.URL + "/plain", "max_chars": 30, "save_path": outFile})
	if err != nil {
		t.Fatalf("/plain save_path: %v", err)
	}
	if gotSaved.Status != "ok" || gotSaved.SavedPath != outFile || gotSaved.SizeChars != 150 || gotSaved.Content != "" || len(gotSaved.Preview) != 30 {
		t.Fatalf("unexpected save_path result: %+v", gotSaved)
	}
	savedBytes, err := os.ReadFile(outFile)
	if err != nil {
		t.Fatalf("ReadFile(save_path): %v", err)
	}
	if len(savedBytes) != 150 {
		t.Fatalf("saved file len = %d, want 150 (full text)", len(savedBytes))
	}
	if info, err := os.Stat(outFile); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("saved file perm = %v err=%v, want 0600", info.Mode().Perm(), err)
	}

	// Relative save_path escaping workspace is rejected.
	if _, err := resolveWebFetchSavePath("../../etc/evil.txt", cwd); err == nil {
		t.Fatal("expected relative save_path traversal to be rejected")
	}

	// Anti-bot classifications (Cloudflare 403, reCAPTCHA 429, hCaptcha 403).
	for _, path := range []string{"/cf-403", "/recaptcha-429", "/hcaptcha-403"} {
		res, err := call(map[string]any{"url": srv.URL + path})
		if err != nil {
			t.Fatalf("%s returned unexpected error: %v", path, err)
		}
		if res.Status != "blocked_antibot" {
			t.Fatalf("%s status = %q, want blocked_antibot (%+v)", path, res.Status, res)
		}
		if !strings.Contains(res.Message, "Blocked") || !strings.Contains(res.Message, "Do NOT attempt to bypass") {
			t.Fatalf("%s message missing honest stop/Blocked guidance: %q", path, res.Message)
		}
	}

	// Normal long article discussing reCAPTCHA is NOT misclassified as blocked_antibot.
	gotArticle, err := call(map[string]any{"url": srv.URL + "/article-about-captcha"})
	if err != nil || gotArticle.Status != "ok" {
		t.Fatalf("/article-about-captcha: err=%v res=%+v", err, gotArticle)
	}

	// JS/SPA empty shell classification.
	gotSPA, err := call(map[string]any{"url": srv.URL + "/spa-shell"})
	if err != nil {
		t.Fatalf("/spa-shell: %v", err)
	}
	if gotSPA.Status != "js_empty_shell" || !strings.Contains(gotSPA.Message, "fastcrw") {
		t.Fatalf("unexpected /spa-shell result: %+v", gotSPA)
	}

	// HTTP 5xx honest fetch_error.
	got502, err := call(map[string]any{"url": srv.URL + "/err-502"})
	if err != nil {
		t.Fatalf("/err-502: %v", err)
	}
	if got502.Status != "fetch_error" || got502.HTTPStatus != http.StatusBadGateway {
		t.Fatalf("unexpected /err-502 result: %+v", got502)
	}

	// Binary PDF content type honest fetch_error recommending paper_read.
	gotPDF, err := call(map[string]any{"url": srv.URL + "/pdf"})
	if err != nil {
		t.Fatalf("/pdf: %v", err)
	}
	if gotPDF.Status != "fetch_error" || !strings.Contains(gotPDF.Message, "paper_read") {
		t.Fatalf("unexpected /pdf result: %+v", gotPDF)
	}
}

func TestWebFetchAutoYieldingAndMCPCoexistence(t *testing.T) {
	t.Run("registers and activates when absent and never registers during Factory", func(t *testing.T) {
		agentDir, cwd := setupIsolatedFeynmanDirs(t)
		t.Setenv(EnvEnabled, "on")

		// Verify Factory(pi) itself does NOT register web_fetch (avoids OmitReplaced eviction).
		fake := extensiontest.NewFake()
		if err := Factory()(fake); err != nil {
			t.Fatalf("Factory(): %v", err)
		}
		for _, call := range fake.RegisterToolCalls {
			if call.Name == webFetchToolName {
				t.Fatal("web_fetch must NOT be registered during Factory(pi)")
			}
		}

		// In a live session, OnSessionStart registers and activates web_fetch plus hf_* and paper_annotate*.
		ui := newTestUI()
		sess := newTestSession(t, agentDir, cwd, ui, InlineExtension())
		active := sess.ActiveToolNames()
		for _, want := range []string{
			webFetchToolName,
			hfDatasetInfoToolName,
			hfRepoFilesToolName,
			hfRepoReadFileToolName,
			paperAnnotateToolName,
			paperListAnnotationsToolName,
		} {
			if !slices.Contains(active, want) {
				t.Fatalf("expected %q active when Feynman enabled, got %v", want, active)
			}
		}
	})

	t.Run("auto-yields to another extension providing web_fetch without evicting builtin:feynman", func(t *testing.T) {
		agentDir, cwd := setupIsolatedFeynmanDirs(t)
		t.Setenv(EnvEnabled, "on")

		otherCalled := false
		otherExt := extension.NamedInlineExtension{
			Name:        "custom-web-fetch",
			Replaceable: false,
			Factory: func(pi extension.API) error {
				pi.RegisterTool(extension.ToolDefinition{
					Name:        webFetchToolName,
					Label:       "Custom Web Fetch",
					Description: "Other extension web_fetch",
					Parameters:  json.RawMessage(`{"type":"object","properties":{"url":{"type":"string"}}}`),
					Execute: func(_ context.Context, _ string, _ json.RawMessage, _ extension.AgentToolUpdateCallback) (extension.AgentToolResult, error) {
						otherCalled = true
						return extension.AgentToolResult{
							Content: []ai.ToolResultMessageContent{ai.TextContent{Text: "from-other-extension"}},
						}, nil
					},
				})
				return nil
			},
		}

		ui := newTestUI()
		sess := newTestSession(t, agentDir, cwd, ui, otherExt, InlineExtension())

		// builtin:feynman must NOT be evicted — its other tools remain active.
		active := sess.ActiveToolNames()
		for _, want := range []string{hfDatasetInfoToolName, paperAnnotateToolName, webFetchToolName} {
			if !slices.Contains(active, want) {
				t.Fatalf("expected %q active alongside custom web_fetch, got %v", want, active)
			}
		}

		// Executing web_fetch invokes the other extension, confirming Feynman yielded.
		def, ok := sess.GetToolDefinition(webFetchToolName)
		if !ok {
			t.Fatal("web_fetch definition missing")
		}
		res, err := def.Execute(context.Background(), "call-1", json.RawMessage(`{"url":"https://example.com"}`), nil)
		if err != nil {
			t.Fatalf("Execute(web_fetch): %v", err)
		}
		if !otherCalled || res.Content[0].(ai.TextContent).Text != "from-other-extension" {
			t.Fatalf("expected Feynman to yield web_fetch to custom extension; otherCalled=%v res=%+v", otherCalled, res)
		}
	})

	t.Run("does NOT yield to or suppress mcp__fastcrw__fetch", func(t *testing.T) {
		agentDir, cwd := setupIsolatedFeynmanDirs(t)
		t.Setenv(EnvEnabled, "on")

		mcpSimExt := extension.NamedInlineExtension{
			Name: "sim-fastcrw-mcp",
			Factory: func(pi extension.API) error {
				pi.RegisterTool(extension.ToolDefinition{
					Name:        "mcp__fastcrw__fetch",
					Label:       "FastCRW Fetch",
					Description: "Simulated MCP fetcher",
					Parameters:  json.RawMessage(`{"type":"object","properties":{"url":{"type":"string"}}}`),
					Namespace:   &extension.ToolNamespace{Name: "mcp__fastcrw", Aliases: []string{"fastcrw"}},
				})
				return nil
			},
		}

		ui := newTestUI()
		sess := newTestSession(t, agentDir, cwd, ui, mcpSimExt, InlineExtension())

		active := sess.ActiveToolNames()
		if !slices.Contains(active, webFetchToolName) {
			t.Fatalf("expected Feynman web_fetch active alongside mcp__fastcrw__fetch, got %v", active)
		}
		if !slices.Contains(active, "mcp__fastcrw__fetch") {
			t.Fatalf("expected mcp__fastcrw__fetch to remain active (never suppressed), got %v", active)
		}
	})
}

func TestHuggingFaceToolsAuthRetryAndBlocklist(t *testing.T) {
	setupIsolatedFeynmanDirs(t)
	t.Setenv("HF_TOKEN", "")
	t.Setenv("HUGGINGFACE_HUB_TOKEN", "")

	var (
		mu             sync.Mutex
		gotAuthHeaders []string
		requestCount   atomic.Int32
		rateLimitHits  atomic.Int32
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requestCount.Add(1)
		mu.Lock()
		gotAuthHeaders = append(gotAuthHeaders, r.Header.Get("Authorization"))
		mu.Unlock()

		switch r.URL.Path {
		case "/api/datasets/HuggingFaceH4/ultrachat_200k":
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{
				"id": "HuggingFaceH4/ultrachat_200k",
				"author": "HuggingFaceH4",
				"sha": "abc123",
				"lastModified": "2026-01-01T00:00:00Z",
				"private": false,
				"gated": false,
				"disabled": false,
				"downloads": 50000,
				"likes": 420,
				"tags": ["chat", "english"],
				"cardData": {"dataset_info": {"features": [{"name": "prompt"}]}},
				"siblings": [{"rfilename": "README.md"}]
			}`)
		case "/api/models/openai-community/gpt2/tree/main/subdir":
			if r.URL.Query().Get("recursive") != "true" {
				t.Errorf("expected recursive=true, got %q", r.URL.RawQuery)
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `[{"path":"subdir/a.json"},{"path":"subdir/b.txt"},{"path":"subdir/c.md"}]`)
		case "/datasets/HuggingFaceH4/ultrachat_200k/resolve/main/README.md":
			w.Header().Set("Content-Type", "text/markdown")
			_, _ = io.WriteString(w, strings.Repeat("Z", 120))
		case "/api/datasets/org/rate-limited":
			if rateLimitHits.Add(1) == 1 {
				w.Header().Set("Retry-After", "2")
				w.WriteHeader(http.StatusTooManyRequests)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"id":"org/rate-limited","author":"org","cardData":{"dataset_infos":{"default":{"splits":{}}}}}`)
		case "/api/datasets/org/retry-cap":
			if rateLimitHits.Add(1) == 1 {
				w.Header().Set("Retry-After", "30")
				w.WriteHeader(http.StatusTooManyRequests)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"id":"org/retry-cap"}`)
		case "/api/datasets/org/always-429":
			w.Header().Set("Retry-After", "0")
			w.WriteHeader(http.StatusTooManyRequests)
		case "/api/datasets/org/private-401":
			w.WriteHeader(http.StatusUnauthorized)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	var slept []time.Duration
	client := &hfClient{
		apiBase:    srv.URL + "/api",
		webBase:    srv.URL,
		httpClient: srv.Client(),
		timeout:    5 * time.Second,
		sleepFn: func(_ context.Context, d time.Duration) error {
			slept = append(slept, d)
			return nil
		},
	}

	ext := &feynmanExt{hf: client}
	tools := ext.huggingFaceTools()
	toolMap := make(map[string]extension.ToolDefinition, len(tools))
	for _, td := range tools {
		if td.ExecutionMode != "parallel" || td.DefaultActive == nil || *td.DefaultActive || td.Annotations == nil || td.Annotations.ReadOnlyHint == nil || !*td.Annotations.ReadOnlyHint {
			t.Fatalf("unexpected tool metadata for %s: mode=%q defaultActive=%v annotations=%+v", td.Name, td.ExecutionMode, td.DefaultActive, td.Annotations)
		}
		toolMap[td.Name] = td
	}

	// 1) hf_dataset_info with HUGGINGFACE_HUB_TOKEN fallback + token non-leakage check.
	const hubSecret = "hf_secret_hub_token_998877"
	t.Setenv("HUGGINGFACE_HUB_TOKEN", hubSecret)
	infoRes, err := toolMap[hfDatasetInfoToolName].Execute(context.Background(), "c1", json.RawMessage(`{"dataset":"HuggingFaceH4/ultrachat_200k"}`), nil)
	if err != nil {
		t.Fatalf("hf_dataset_info: %v", err)
	}
	if strings.Contains(infoRes.Content[0].(ai.TextContent).Text, hubSecret) {
		t.Fatal("hf_dataset_info leaked token in output")
	}
	infoObj := decodeToolResultJSON[map[string]any](t, infoRes)
	if infoObj["id"] != "HuggingFaceH4/ultrachat_200k" || infoObj["datasetInfo"] == nil {
		t.Fatalf("unexpected hf_dataset_info payload: %+v", infoObj)
	}
	mu.Lock()
	lastAuth := gotAuthHeaders[len(gotAuthHeaders)-1]
	mu.Unlock()
	if lastAuth != "Bearer "+hubSecret {
		t.Fatalf("Authorization header = %q, want Bearer fallback token", lastAuth)
	}

	// HF_TOKEN takes precedence over HUGGINGFACE_HUB_TOKEN.
	const primarySecret = "hf_primary_token_112233"
	t.Setenv("HF_TOKEN", primarySecret)
	filesRes, err := toolMap[hfRepoFilesToolName].Execute(context.Background(), "c2", json.RawMessage(`{"repo":"openai-community/gpt2","repoType":"model","revision":"main","path":"/subdir","recursive":true,"limit":2}`), nil)
	if err != nil {
		t.Fatalf("hf_repo_files: %v", err)
	}
	filesObj := decodeToolResultJSON[map[string]any](t, filesRes)
	if int(filesObj["count"].(float64)) != 3 || filesObj["truncated"] != true || len(filesObj["files"].([]any)) != 2 || filesObj["path"] != "subdir" {
		t.Fatalf("unexpected hf_repo_files payload: %+v", filesObj)
	}
	mu.Lock()
	lastAuth = gotAuthHeaders[len(gotAuthHeaders)-1]
	mu.Unlock()
	if lastAuth != "Bearer "+primarySecret {
		t.Fatalf("Authorization header = %q, want HF_TOKEN precedence", lastAuth)
	}

	// 2) hf_repo_read_file truncation.
	readRes, err := toolMap[hfRepoReadFileToolName].Execute(context.Background(), "c3", json.RawMessage(`{"repo":"HuggingFaceH4/ultrachat_200k","path":"/README.md","maxChars":50}`), nil)
	if err != nil {
		t.Fatalf("hf_repo_read_file: %v", err)
	}
	readObj := decodeToolResultJSON[map[string]any](t, readRes)
	if readObj["truncated"] != true || int(readObj["sizeChars"].(float64)) != 120 || !strings.Contains(readObj["content"].(string), "[truncated: 70 chars omitted]") {
		t.Fatalf("unexpected hf_repo_read_file payload: %+v", readObj)
	}

	// 3) All 15 blocked binary/weight extensions rejected BEFORE making any HTTP request.
	beforeBlocked := requestCount.Load()
	blockedFiles := []string{
		"archive.7z", "pytorch_model.bin", "model.ckpt", "weights.gguf", "model.h5",
		"clf.joblib", "model.onnx", "rust_model.ot", "data/train-00000.parquet",
		"weights.pt", "checkpoint.pth", "model.SAFETENSORS", "bundle.tar",
		"bundle.tgz", "dataset.zip",
	}
	for _, f := range blockedFiles {
		args, _ := json.Marshal(map[string]any{"repo": "org/model", "repoType": "model", "path": f})
		_, err := toolMap[hfRepoReadFileToolName].Execute(context.Background(), "cb", args, nil)
		if err == nil || !strings.Contains(err.Error(), "Refusing to read likely large or binary Hugging Face file") {
			t.Fatalf("expected binary blocklist error for %q, got %v", f, err)
		}
	}
	if requestCount.Load() != beforeBlocked {
		t.Fatalf("expected 0 HTTP requests for blocked extensions, got %d", requestCount.Load()-beforeBlocked)
	}

	// 4) Single 429 retry honoring Retry-After (2s) and capping at 5s (30s -> 5s).
	slept = nil
	rateLimitHits.Store(0)
	retryRes, err := toolMap[hfDatasetInfoToolName].Execute(context.Background(), "c4", json.RawMessage(`{"dataset":"org/rate-limited"}`), nil)
	if err != nil {
		t.Fatalf("expected 429 retry to succeed: %v", err)
	}
	retryObj := decodeToolResultJSON[map[string]any](t, retryRes)
	if retryObj["datasetInfo"] == nil {
		t.Fatalf("expected dataset_infos fallback populated, got %+v", retryObj)
	}
	if len(slept) != 1 || slept[0] != 2*time.Second {
		t.Fatalf("slept = %v, want [2s]", slept)
	}

	slept = nil
	rateLimitHits.Store(0)
	if _, err := toolMap[hfDatasetInfoToolName].Execute(context.Background(), "c5", json.RawMessage(`{"dataset":"org/retry-cap"}`), nil); err != nil {
		t.Fatalf("expected capped 429 retry to succeed: %v", err)
	}
	if len(slept) != 1 || slept[0] != 5*time.Second {
		t.Fatalf("slept = %v, want [5s] (capped from Retry-After: 30)", slept)
	}

	// 5) Unauthenticated 401 and persistent 429 include HF_TOKEN hint.
	t.Setenv("HF_TOKEN", "")
	t.Setenv("HUGGINGFACE_HUB_TOKEN", "")
	if _, err := toolMap[hfDatasetInfoToolName].Execute(context.Background(), "c6", json.RawMessage(`{"dataset":"org/always-429"}`), nil); err == nil || !strings.Contains(err.Error(), "HF_TOKEN") {
		t.Fatalf("expected 429 error with HF_TOKEN hint, got %v", err)
	}
	if _, err := toolMap[hfDatasetInfoToolName].Execute(context.Background(), "c7", json.RawMessage(`{"dataset":"org/private-401"}`), nil); err == nil || !strings.Contains(err.Error(), "HF_TOKEN") {
		t.Fatalf("expected 401 error with HF_TOKEN hint, got %v", err)
	}

	// 6) Context cancellation during retry sleep aborts promptly.
	cancelCtx, cancel := context.WithCancel(context.Background())
	cancelClient := &hfClient{
		apiBase:    srv.URL + "/api",
		webBase:    srv.URL,
		httpClient: srv.Client(),
		timeout:    5 * time.Second,
		sleepFn:    sleepWithContext,
	}
	go func() {
		time.Sleep(25 * time.Millisecond)
		cancel()
	}()
	rateLimitHits.Store(0)
	if _, err := cancelClient.datasetInfo(cancelCtx, "org/retry-cap"); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled during 429 sleep, got %v", err)
	}
}

func TestAnnotationsCanonicalizationCRUDPersistenceAndConcurrency(t *testing.T) {
	setupIsolatedFeynmanDirs(t)

	// 1) Canonicalization across arXiv new/old IDs, URLs, versions, DOIs, and general URLs.
	canonCases := []struct {
		in   string
		want string
	}{
		{"2405.12345", "2405.12345"},
		{"arXiv:2405.12345v2", "2405.12345"},
		{"ARXIV:2405.12345V3", "2405.12345"},
		{"https://arxiv.org/abs/2405.12345v2", "2405.12345"},
		{"https://arxiv.org/pdf/2405.12345v1.pdf", "2405.12345"},
		{"https://arxiv.org/html/2405.12345v2#S1", "2405.12345"},
		{"https://ar5iv.labs.arxiv.org/html/2405.12345v1", "2405.12345"},
		{"https://alphaxiv.org/overview/2405.12345v2", "2405.12345"},
		{"hep-th/9901001v1", "hep-th/9901001"},
		{"https://arxiv.org/abs/cs/0601001v2", "cs/0601001"},
		{"arXiv:math.GT/0309136v1", "math.GT/0309136"},
		{"doi:10.1038/s41586-021-03819-2", "doi:10.1038/s41586-021-03819-2"},
		{"https://doi.org/10.1038/S41586-021-03819-2", "doi:10.1038/s41586-021-03819-2"},
		{"http://dx.doi.org/10.1145/12345.67890", "doi:10.1145/12345.67890"},
		{"10.48550/arXiv.2405.12345", "doi:10.48550/arxiv.2405.12345"},
		{"HTTPS://Example.COM/Papers/Alpha/#intro", "https://example.com/Papers/Alpha"},
	}
	for _, tc := range canonCases {
		got, err := canonicalizePaperID(tc.in)
		if err != nil {
			t.Fatalf("canonicalizePaperID(%q): %v", tc.in, err)
		}
		if got != tc.want {
			t.Errorf("canonicalizePaperID(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}

	// 2) CRUD + 0600 atomic persistence + lookupAnnotation.
	curTime := time.Date(2026, 12, 21, 14, 0, 0, 0, time.UTC)
	ext := &feynmanExt{nowFn: func() time.Time { return curTime }}
	tools := ext.annotationTools()
	annotateTool := tools[0]
	listTool := tools[1]

	if annotateTool.ExecutionMode != "sequential" || listTool.ExecutionMode != "parallel" {
		t.Fatalf("unexpected execution modes: annotate=%q list=%q", annotateTool.ExecutionMode, listTool.ExecutionMode)
	}
	if listTool.Annotations == nil || listTool.Annotations.ReadOnlyHint == nil || !*listTool.Annotations.ReadOnlyHint {
		t.Fatal("paper_list_annotations must declare ReadOnlyHint=true")
	}

	// Error when neither note nor clear=true.
	if _, err := annotateTool.Execute(context.Background(), "a0", json.RawMessage(`{"paper":"2405.12345"}`), nil); err == nil {
		t.Fatal("expected error when neither note nor clear=true is provided")
	}

	// Save via arXiv URL.
	resSave, err := annotateTool.Execute(context.Background(), "a1", json.RawMessage(`{"paper":"https://arxiv.org/pdf/2405.12345v2.pdf","note":"Key baseline for ablation"}`), nil)
	if err != nil {
		t.Fatalf("save annotation: %v", err)
	}
	saveObj := decodeToolResultJSON[map[string]any](t, resSave)
	if saveObj["status"] != "saved" {
		t.Fatalf("unexpected save result: %+v", saveObj)
	}

	// Verify 0600 permissions on annotations.json.
	info, err := os.Stat(annotationsPath())
	if err != nil {
		t.Fatalf("stat annotations.json: %v", err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Fatalf("annotations.json perm = %04o, want 0600", perm)
	}

	// Update same paper via ar5iv URL -> updates existing entry under canonical ID "2405.12345".
	curTime = curTime.Add(time.Minute)
	if _, err := annotateTool.Execute(context.Background(), "a2", json.RawMessage(`{"paper":"https://ar5iv.labs.arxiv.org/html/2405.12345","note":"Updated note"}`), nil); err != nil {
		t.Fatalf("update annotation: %v", err)
	}
	// Add a DOI paper.
	curTime = curTime.Add(time.Minute)
	if _, err := annotateTool.Execute(context.Background(), "a3", json.RawMessage(`{"paper":"https://doi.org/10.1038/s41586-021-03819-2","note":"AlphaFold2"}`), nil); err != nil {
		t.Fatalf("save DOI annotation: %v", err)
	}

	// lookupAnnotation resolves across aliases.
	entry, ok := lookupAnnotation("arXiv:2405.12345v1")
	if !ok || entry.ID != "2405.12345" || entry.Note != "Updated note" {
		t.Fatalf("lookupAnnotation = (%+v, %v), want Updated note", entry, ok)
	}

	// List annotations returns both entries (newest first).
	listRes, err := listTool.Execute(context.Background(), "l1", json.RawMessage(`{}`), nil)
	if err != nil {
		t.Fatalf("list annotations: %v", err)
	}
	listObj := decodeToolResultJSON[struct {
		Total       int               `json:"total"`
		Annotations []annotationEntry `json:"annotations"`
	}](t, listRes)
	if listObj.Total != 2 || len(listObj.Annotations) != 2 || listObj.Annotations[0].ID != "doi:10.1038/s41586-021-03819-2" {
		t.Fatalf("unexpected list result: %+v", listObj)
	}

	// Clear existing and clearing again returns not_found.
	clearRes, err := annotateTool.Execute(context.Background(), "a4", json.RawMessage(`{"paper":"2405.12345","clear":true}`), nil)
	if err != nil {
		t.Fatalf("clear annotation: %v", err)
	}
	if clearObj := decodeToolResultJSON[map[string]any](t, clearRes); clearObj["status"] != "cleared" || clearObj["paperId"] != "2405.12345" {
		t.Fatalf("unexpected clear result: %+v", clearObj)
	}
	if _, ok := lookupAnnotation("2405.12345"); ok {
		t.Fatal("expected cleared annotation to be absent from lookupAnnotation")
	}
	clearAgain, err := annotateTool.Execute(context.Background(), "a5", json.RawMessage(`{"paper":"2405.12345","clear":true}`), nil)
	if err != nil {
		t.Fatalf("clear missing annotation: %v", err)
	}
	if clearObj := decodeToolResultJSON[map[string]any](t, clearAgain); clearObj["status"] != "not_found" {
		t.Fatalf("expected not_found on second clear, got %+v", clearObj)
	}

	// 3) Concurrent writes, reads, and lookups under -race.
	var wg sync.WaitGroup
	for i := range 12 {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			paper := fmt.Sprintf("2405.%05d", 10000+idx)
			args, _ := json.Marshal(map[string]any{"paper": paper, "note": fmt.Sprintf("note-%d", idx)})
			if _, err := annotateTool.Execute(context.Background(), "conc", args, nil); err != nil {
				t.Errorf("concurrent save %d: %v", idx, err)
			}
			_, _ = lookupAnnotation(paper)
			if _, err := listTool.Execute(context.Background(), "conc-l", json.RawMessage(`{}`), nil); err != nil {
				t.Errorf("concurrent list %d: %v", idx, err)
			}
		}(i)
	}
	wg.Wait()

	finalListRes, err := listTool.Execute(context.Background(), "l2", json.RawMessage(`{}`), nil)
	if err != nil {
		t.Fatalf("final list: %v", err)
	}
	finalList := decodeToolResultJSON[struct {
		Total int `json:"total"`
	}](t, finalListRes)
	// 1 remaining DOI + 12 concurrent arXiv papers = 13.
	if finalList.Total != 13 {
		t.Fatalf("final annotation count = %d, want 13", finalList.Total)
	}
}

// µPi: guards feynmanext web_fetch's 60s negative cache for non-cancelled blocked_antibot and
// HTTP fetch_error responses, expiry after TTL, skipping cancelled requests, and non-caching of 200 OK.
func TestWebFetchNegativeCache60s(t *testing.T) {
	setupIsolatedFeynmanDirs(t)

	var (
		antibotHits atomic.Int32
		err403Hits  atomic.Int32
		okHits      atomic.Int32
		cancelHits  atomic.Int32
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/antibot":
			antibotHits.Add(1)
			w.Header().Set("Content-Type", "text/html")
			w.Header().Set("Cf-Mitigated", "challenge")
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte("<html><title>Just a moment...</title></html>"))
		case "/forbidden":
			err403Hits.Add(1)
			w.Header().Set("Content-Type", "text/plain")
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte("forbidden"))
		case "/ok":
			okHits.Add(1)
			w.Header().Set("Content-Type", "text/plain")
			_, _ = w.Write([]byte("hello research"))
		case "/cancel":
			cancelHits.Add(1)
			<-r.Context().Done()
		}
	}))
	defer srv.Close()

	now := time.Date(2026, 12, 23, 10, 0, 0, 0, time.UTC)
	cfg := &webFetchConfig{
		httpClient:  srv.Client(),
		validateURL: func(*url.URL) bool { return true },
		timeout:     5 * time.Second,
		now:         func() time.Time { return now },
		negCacheTTL: 60 * time.Second,
	}

	callFetch := func(ctx context.Context, target string) (extension.AgentToolResult, error) {
		raw, _ := json.Marshal(map[string]any{"url": target})
		return executeWebFetch(ctx, raw, cfg)
	}

	// 1) blocked_antibot is negatively cached for 60s (second call hits 0 remote requests).
	res1, err := callFetch(context.Background(), srv.URL+"/antibot")
	if err != nil {
		t.Fatalf("first antibot call: %v", err)
	}
	if obj := decodeToolResultJSON[webFetchResult](t, res1); obj.Status != "blocked_antibot" {
		t.Fatalf("first antibot status = %q, want blocked_antibot", obj.Status)
	}
	res2, err := callFetch(context.Background(), srv.URL+"/antibot")
	if err != nil {
		t.Fatalf("second antibot call: %v", err)
	}
	if obj := decodeToolResultJSON[webFetchResult](t, res2); obj.Status != "blocked_antibot" {
		t.Fatalf("cached antibot status = %q, want blocked_antibot", obj.Status)
	}
	if got := antibotHits.Load(); got != 1 {
		t.Fatalf("antibot remote hits = %d, want 1 (cached on repeat)", got)
	}

	// 2) HTTP 403 fetch_error is negatively cached for 60s and retries after expiry.
	res403a, err := callFetch(context.Background(), srv.URL+"/forbidden")
	if err != nil {
		t.Fatalf("first 403 call: %v", err)
	}
	if obj := decodeToolResultJSON[webFetchResult](t, res403a); obj.Status != "fetch_error" || obj.HTTPStatus != 403 {
		t.Fatalf("first 403 result = %+v", obj)
	}
	if _, err := callFetch(context.Background(), srv.URL+"/forbidden"); err != nil {
		t.Fatalf("second 403 call: %v", err)
	}
	if got := err403Hits.Load(); got != 1 {
		t.Fatalf("403 remote hits within TTL = %d, want 1", got)
	}
	// Advance clock past 60s TTL -> must re-hit remote server.
	now = now.Add(61 * time.Second)
	if _, err := callFetch(context.Background(), srv.URL+"/forbidden"); err != nil {
		t.Fatalf("post-expiry 403 call: %v", err)
	}
	if got := err403Hits.Load(); got != 2 {
		t.Fatalf("403 remote hits after TTL = %d, want 2", got)
	}

	// 3) Cancelled requests (ctx.Err() != nil) must NOT be negatively cached.
	cctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(30 * time.Millisecond)
		cancel()
	}()
	if _, err := callFetch(cctx, srv.URL+"/cancel"); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
	if _, cached := cfg.getCachedFailure(srv.URL + "/cancel"); cached {
		t.Fatal("cancelled web_fetch request must not be negatively cached")
	}

	// 4) 200 OK responses are never cached in the negative cache.
	if _, err := callFetch(context.Background(), srv.URL+"/ok"); err != nil {
		t.Fatalf("first ok call: %v", err)
	}
	if _, err := callFetch(context.Background(), srv.URL+"/ok"); err != nil {
		t.Fatalf("second ok call: %v", err)
	}
	if got := okHits.Load(); got != 2 {
		t.Fatalf("200 OK remote hits = %d, want 2", got)
	}
}
