package feynmanext

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MichaelKinsy/PiG/ai"
	"github.com/MichaelKinsy/PiG/coding/extension"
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
		{"https://doi.org/10.1016%2FS0140-6736%2897%2911096-0", "doi:10.1016/s0140-6736(97)11096-0"},
		{"10.1038/s41586-021-03819-2.", "doi:10.1038/s41586-021-03819-2"},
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
