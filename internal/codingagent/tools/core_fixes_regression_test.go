package tools

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/MichaelKinsy/PiG/internal/codingagent/filetracking"
	"github.com/MichaelKinsy/PiG/internal/codingagent/jobs"
	"github.com/MichaelKinsy/PiG/internal/codingagent/prompts"
)

func TestWriteUnreadRefusalSizeBinaryAndContentComplete(t *testing.T) {
	dir := t.TempDir()
	tr := filetracking.NewTracker()
	wt := &WriteTool{CWD: dir, Queue: NewFileMutationQueue(), Tracker: tr}

	// 1. Small text file: full content shown -> ContentComplete=true, message says it counts as read.
	smallPath := filepath.Join(dir, "small.txt")
	if err := os.WriteFile(smallPath, []byte("hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	res, err := wt.Execute(context.Background(), "", json.RawMessage(`{"absolute_path":"small.txt","content":"new\n"}`), nil)
	if err != nil || !res.IsError {
		t.Fatalf("small unread write: err=%v isErr=%v", err, res.IsError)
	}
	if !strings.Contains(res.Text(), "It counts as read now: write again to replace it") {
		t.Fatalf("expected counts-as-read notice for full file, got %q", res.Text())
	}
	if st, ok := tr.StateTracker().GetTrackedState(smallPath); !ok || !st.ContentComplete {
		t.Fatalf("expected ContentComplete=true for small file, got ok=%v st=%+v", ok, st)
	}

	// 2. Truncated text file (>30k chars): must NOT mark file as read or tell model it counts as read.
	bigTextPath := filepath.Join(dir, "big.txt")
	if err := os.WriteFile(bigTextPath, []byte(strings.Repeat("x", writeRefusalMaxChars+100)), 0o644); err != nil {
		t.Fatal(err)
	}
	argsBig, _ := json.Marshal(writeParams{Path: "big.txt", Content: "new\n"})
	res, err = wt.Execute(context.Background(), "", argsBig, nil)
	if err != nil || !res.IsError {
		t.Fatalf("big text unread write: err=%v isErr=%v", err, res.IsError)
	}
	if strings.Contains(res.Text(), "It counts as read now: write again to replace it") {
		t.Fatalf("truncated refusal must not claim file counts as read: %q", res.Text()[:min(300, len(res.Text()))])
	}
	if !strings.Contains(res.Text(), "offset/limit") {
		t.Fatalf("truncated refusal should suggest offset/limit: %q", res.Text()[:min(300, len(res.Text()))])
	}
	if tr.StateTracker().HasBeenRead(bigTextPath) {
		t.Fatal("truncated refusal must not mark file as read")
	}
	if retryRes, retryErr := wt.Execute(context.Background(), "", argsBig, nil); retryErr != nil || !retryRes.IsError {
		t.Fatalf("expected immediate retry after truncated refusal to still refuse, got err=%v isErr=%v", retryErr, retryRes.IsError)
	}

	// 3. Binary file (NUL byte in first 8 KiB): refused without dumping bytes or marking read.
	binPath := filepath.Join(dir, "blob.bin")
	if err := os.WriteFile(binPath, []byte("PNG\x00\x01\x02SECRET"), 0o644); err != nil {
		t.Fatal(err)
	}
	argsBin, _ := json.Marshal(writeParams{Path: "blob.bin", Content: "new\n"})
	res, err = wt.Execute(context.Background(), "", argsBin, nil)
	if err != nil || !res.IsError {
		t.Fatalf("binary unread write: err=%v isErr=%v", err, res.IsError)
	}
	if strings.Contains(res.Text(), "SECRET") || strings.Contains(res.Text(), "It counts as read now") {
		t.Fatalf("binary refusal leaked contents or marked read: %q", res.Text())
	}
	if tr.StateTracker().HasBeenRead(binPath) {
		t.Fatal("binary refusal must not mark file as read")
	}

	// 4. Oversized non-binary file (>5 MiB): refused with preview-limit message without reading full file or marking read.
	hugePath := filepath.Join(dir, "huge.txt")
	f, err := os.Create(hugePath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.Write([]byte(strings.Repeat("a", writeRefusalBinaryProbeBytes))); err != nil {
		_ = f.Close()
		t.Fatal(err)
	}
	if err := f.Truncate(writeRefusalMaxFileBytes + 1024); err != nil {
		_ = f.Close()
		t.Fatal(err)
	}
	_ = f.Close()
	argsHuge, _ := json.Marshal(writeParams{Path: "huge.txt", Content: "new\n"})
	res, err = wt.Execute(context.Background(), "", argsHuge, nil)
	if err != nil || !res.IsError {
		t.Fatalf("huge unread write: err=%v isErr=%v", err, res.IsError)
	}
	if !strings.Contains(res.Text(), "offset/limit") || strings.Contains(res.Text(), "It counts as read now") {
		t.Fatalf("huge refusal message unexpected: %q", res.Text())
	}
	if tr.StateTracker().HasBeenRead(hugePath) {
		t.Fatal("huge refusal must not mark file as read")
	}

	// 5. Oversized binary file (>5 MiB, NUL bytes in first 8 KiB): reported as binary rather than preview limit.
	hugeBinPath := filepath.Join(dir, "huge.bin")
	fb, err := os.Create(hugeBinPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := fb.Truncate(writeRefusalMaxFileBytes + 1024); err != nil {
		_ = fb.Close()
		t.Fatal(err)
	}
	_ = fb.Close()
	argsHugeBin, _ := json.Marshal(writeParams{Path: "huge.bin", Content: "new\n"})
	res, err = wt.Execute(context.Background(), "", argsHugeBin, nil)
	if err != nil || !res.IsError {
		t.Fatalf("huge binary unread write: err=%v isErr=%v", err, res.IsError)
	}
	if !strings.Contains(res.Text(), "binary file, 5.0MB") || strings.Contains(res.Text(), "It counts as read now") {
		t.Fatalf("huge binary refusal message unexpected: %q", res.Text())
	}
	if tr.StateTracker().HasBeenRead(hugeBinPath) {
		t.Fatal("huge binary refusal must not mark file as read")
	}

	// 6. formatSize64 handles >4 GiB without int narrowing.
	if got := formatSize64(5 << 30); got != "5120.0MB" {
		t.Fatalf("formatSize64(5GiB) = %q, want %q", got, "5120.0MB")
	}
	if got := formatSize64(512); got != "512B" {
		t.Fatalf("formatSize64(512) = %q, want %q", got, "512B")
	}
	if got := formatSize64(2048); got != "2.0KB" {
		t.Fatalf("formatSize64(2048) = %q, want %q", got, "2.0KB")
	}
}

func TestWaitAliasesUnknownFieldsAndPTYCrossHints(t *testing.T) {
	mgr := jobs.NewManager()
	wt := &WaitTool{BackgroundJobs: mgr}

	for _, tc := range []struct {
		raw  string
		want string
	}{
		{`{"id":"bg1"}`, `{"on":["bg1"]}`},
		{`{"job_id":"bg2"}`, `{"on":["bg2"]}`},
		{`{"job_ids":["bg1","bg2"]}`, `{"on":["bg1","bg2"]}`},
		{`{"ids":"sub1"}`, `{"on":["sub1"]}`},
		{`{"on":"bg3"}`, `{"on":["bg3"]}`},
		{`{"on":["bg1"],"id":"bg2"}`, `{"on":["bg1"]}`},
		{`{"ids":"sub1","job_ids":["bg3"],"id":"bg1"}`, `{"on":["bg1"]}`},
	} {
		got, err := wt.PrepareArguments(json.RawMessage(tc.raw))
		if err != nil {
			t.Fatalf("PrepareArguments(%s): %v", tc.raw, err)
		}
		if string(got) != tc.want {
			t.Errorf("PrepareArguments(%s) = %s, want %s", tc.raw, got, tc.want)
		}
	}

	// Unknown top-level field rejected.
	res, err := wt.Execute(context.Background(), "w", json.RawMessage(`{"bogus":true}`), nil)
	if err != nil || !res.IsError || !strings.Contains(res.Text(), "unknown field") {
		t.Fatalf("expected unknown field error, got err=%v res=%q", err, res.Text())
	}

	// wait(on: ["pty1"]) appends PTY cross-hint.
	res, err = wt.Execute(context.Background(), "w", json.RawMessage(`{"id":"pty1"}`), nil)
	if err != nil || !res.IsError || !strings.Contains(res.Text(), "(PTY sessions use write_stdin, not wait)") {
		t.Fatalf("expected PTY cross-hint, got err=%v res=%q", err, res.Text())
	}

	// write_stdin(session_id: "bg1") appends bg cross-hint.
	ws := CreateWriteStdinTool(NewPTYManager())
	res, err = ws.Execute(context.Background(), "ws", json.RawMessage(`{"session_id":"bg1"}`), nil)
	if err != nil || !res.IsError || !strings.Contains(res.Text(), "(background bash jobs use wait, not write_stdin)") {
		t.Fatalf("expected bg cross-hint, got err=%v res=%q", err, res.Text())
	}

	// Default tool snippet matches updated wording.
	if got := prompts.DefaultToolSnippets()["wait"]; got != "Wait for background jobs or subagents to finish" {
		t.Fatalf("wait snippet = %q", got)
	}
}

func TestBashTimeoutCapAndPTYBypassesLeadingSleep(t *testing.T) {
	mgr := jobs.NewManager()
	bgSchema := (&BashTool{BackgroundJobs: mgr}).Schema()
	paramsJSON, _ := json.Marshal(bgSchema.Parameters)
	if !strings.Contains(string(paramsJSON), "reaching timeout (capped at 120s) moves the command to the background") {
		t.Fatalf("timeout description missing autoBackgroundSeconds cap: %s", paramsJSON)
	}
	stateSchema := (&BashTool{ShellState: NewShellState(t.TempDir())}).Schema()
	if !strings.Contains(stateSchema.Description, "Applies only to foreground bash calls, not read/edit/write/search tools.") {
		t.Fatalf("ShellState description missing scope clarification: %q", stateSchema.Description)
	}

	// With a running background job, leadingSleep must NOT intercept tty:true calls.
	ptyMgr := NewPTYManager()
	t.Cleanup(ptyMgr.CloseAll)
	_ = mgr.Add(jobs.JobSpec{Command: "sleep 60", Kill: func() {}}, time.Now())
	bt := &BashTool{CWD: t.TempDir(), BackgroundJobs: mgr, PTY: ptyMgr}
	args, _ := json.Marshal(map[string]any{"command": "sleep 6 && echo PTY_OK", "tty": true, "timeout": 10.0})
	res, err := bt.Execute(context.Background(), "pty-sleep", args, nil)
	if err != nil || res.IsError {
		t.Fatalf("bash tty leadingSleep err=%v res=%q", err, res.Text())
	}
	if strings.Contains(res.Text(), "The sleep of") {
		t.Fatalf("leadingSleep intercepted tty:true command: %q", res.Text())
	}
	if !strings.Contains(res.Text(), "PTY_OK") {
		t.Fatalf("expected PTY_OK, got %q", res.Text())
	}
}

func TestEditUnicodeEscapedAliasesFuzzyMatchAndStaleClosestText(t *testing.T) {
	// 1. \u-escaped alias keys are normalized instead of taking the fast-path.
	rawEscaped := json.RawMessage(`{"\u0066ile_path":"a.go","edits":[{"\u006fld_text":"a","\u006eew_text":"b"}]}`)
	prepared := prepareEditArgumentsRaw(rawEscaped)
	var m map[string]any
	if err := json.Unmarshal(prepared, &m); err != nil {
		t.Fatalf("unmarshal prepared: %v", err)
	}
	if m["path"] != "a.go" {
		t.Fatalf("expected path=a.go after \\u alias normalization, got %s", prepared)
	}
	editsList, ok := m["edits"].([]any)
	if !ok || len(editsList) != 1 {
		t.Fatalf("expected 1 edit, got %s", prepared)
	}
	entry := editsList[0].(map[string]any)
	if entry["oldText"] != "a" || entry["newText"] != "b" {
		t.Fatalf("expected oldText/newText normalized, got %s", prepared)
	}

	// 2. editsMatchExactlyOnce stays strict (exact LF-normalized substring, unique, non-empty).
	doc := "func alpha() {\n    return 1\n}\n"
	if editsMatchExactlyOnce(doc, []editEntry{{OldText: "func alpha() {\n  return 1\n}", NewText: "func alpha() {\n    return 2\n}"}}) {
		t.Fatal("expected editsMatchExactlyOnce to reject trimmed/fuzzy match")
	}
	if editsMatchExactlyOnce(doc, []editEntry{{OldText: "", NewText: "x"}}) {
		t.Fatal("expected editsMatchExactlyOnce to reject empty oldText")
	}
	if editsMatchExactlyOnce("aaa", []editEntry{{OldText: "aa", NewText: "b"}}) {
		t.Fatal("expected editsMatchExactlyOnce to reject overlapping duplicate match")
	}
	if !editsMatchExactlyOnce(doc, []editEntry{{OldText: "func alpha() {\r\n    return 1\r\n}", NewText: "func alpha() {\n    return 2\n}"}}) {
		t.Fatal("expected editsMatchExactlyOnce to accept exact unique LF-normalized match")
	}

	// 3. Stale-file edit match failure appends DescribeClosestText when available.
	dir := t.TempDir()
	p := filepath.Join(dir, "s.go")
	orig := "package main\n\nfunc alpha(x int) int {\n\treturn x + 1\n}\n"
	if err := os.WriteFile(p, []byte(orig), 0o644); err != nil {
		t.Fatal(err)
	}
	tr := filetracking.NewTracker()
	info, _ := os.Stat(p)
	tr.OnFileRead(p, orig, float64(info.ModTime().UnixNano())/1e6, dir, []byte(orig), true)
	changed := "package main\n\nfunc alpha(x int) int {\n\treturn x + 2\n}\n"
	if err := os.WriteFile(p, []byte(changed), 0o644); err != nil {
		t.Fatal(err)
	}
	et := &EditTool{CWD: dir, Queue: NewFileMutationQueue(), Tracker: tr}
	args, _ := json.Marshal(editParams{
		Path:  "s.go",
		Edits: []editEntry{{OldText: "func alpha(x int) int {\n\treturn x + 999\n}", NewText: "func alpha(x int) int {\n\treturn x + 3\n}"}},
	})
	res, err := et.Execute(context.Background(), "e", args, nil)
	if err != nil || !res.IsError {
		t.Fatalf("expected stale edit failure, got err=%v isErr=%v", err, res.IsError)
	}
	if !strings.Contains(res.Text(), "modified since it was last read") || !strings.Contains(res.Text(), "The closest text in the file is at lines") {
		t.Fatalf("expected stale error with closest text hint, got %q", res.Text())
	}

	// 4. ErrUnreadFile is tool-neutral.
	if got := filetracking.ErrUnreadFile.Error(); got != "File has not been read yet. Read it first before modifying it." {
		t.Fatalf("ErrUnreadFile = %q", got)
	}
}

func TestOpenWeightsAliasesAndPTYHelpers(t *testing.T) {
	gt := &GrepTool{}
	gOut, _ := gt.PrepareArguments(json.RawMessage(`{"pattern":"x","absolute_path":"sub","ignore_case":true}`))
	if !strings.Contains(string(gOut), `"path":"sub"`) || !strings.Contains(string(gOut), `"ignoreCase":true`) {
		t.Fatalf("grep PrepareArguments = %s", gOut)
	}
	ft := &FindTool{}
	fOut, _ := ft.PrepareArguments(json.RawMessage(`{"pattern":"*.go","absolute_path":"sub"}`))
	if !strings.Contains(string(fOut), `"path":"sub"`) {
		t.Fatalf("find PrepareArguments = %s", fOut)
	}
	lt := &LsTool{}
	lOut, _ := lt.PrepareArguments(json.RawMessage(`{"absolute_path":"sub"}`))
	if !strings.Contains(string(lOut), `"path":"sub"`) {
		t.Fatalf("ls PrepareArguments = %s", lOut)
	}

	// appendBounded does not split UTF-8 multi-byte runes.
	src := []byte(strings.Repeat("é", 10)) // 2 bytes per rune -> 20 bytes
	bounded := appendBounded(nil, src, 11)
	if !utf8.Valid(bounded) {
		t.Fatalf("appendBounded produced invalid UTF-8: %q", bounded)
	}
	if len(bounded) != 10 {
		t.Fatalf("expected 10 bytes (5 runes) after skipping continuation byte, got %d", len(bounded))
	}

	// capPTYOutput caps output cleanly with omission notice and preserves UTF-8 validity.
	long := strings.Repeat("é", shellMaxBytes)
	capped := capPTYOutput(long)
	if !utf8.ValidString(capped) || !strings.Contains(capped, "omitted from PTY output") {
		t.Fatalf("capPTYOutput invalid: len=%d valid=%v", len(capped), utf8.ValidString(capped))
	}
}
