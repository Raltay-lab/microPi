package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/MichaelKinsy/PiG/agent"
	"github.com/MichaelKinsy/PiG/internal/codingagent/checks"
	"github.com/MichaelKinsy/PiG/internal/codingagent/filetracking"
	"github.com/MichaelKinsy/PiG/internal/codingagent/jobs"
)

func execShellStateCmd(t *testing.T, bt *BashTool, command string) agent.AgentToolResult {
	t.Helper()
	raw, err := json.Marshal(map[string]any{"command": command})
	if err != nil {
		t.Fatalf("marshal command: %v", err)
	}
	res, err := bt.Execute(context.Background(), "", raw, nil)
	if err != nil {
		t.Fatalf("Execute(%q) returned unexpected error: %v", command, err)
	}
	return res
}

func skipIfWindowsShellState(t *testing.T) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("fd-3/4 shell-state persistence is Unix-only; Windows uses stateless fallback")
	}
}

// TestShellStateCDPersistence guards cwd persistence across 3+ calls including spaces/quotes,
// cd .., and [Current working directory: ...] footer formatting (µPi: shell-state persistence).
func TestShellStateCDPersistence(t *testing.T) {
	skipIfWindowsShellState(t)
	root := t.TempDir()
	// Resolve symlinks on TempDir (e.g. macOS /var -> /private/var) so $PWD comparisons match.
	if resolved, err := filepath.EvalSymlinks(root); err == nil {
		root = resolved
	}
	sub := filepath.Join(root, "dir with spaces", "it's nested")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}

	st := NewShellState(root)
	bt := CreateBashTool(root, &BashToolOptions{ShellState: st})

	// Call 1: stay in root -> no [Current working directory: ...] footer.
	res1 := execShellStateCmd(t, bt, "pwd")
	if res1.IsError {
		t.Fatalf("call 1 error: %s", res1.Text())
	}
	if strings.TrimSpace(res1.Text()) != root {
		t.Fatalf("call 1 pwd = %q, want %q", res1.Text(), root)
	}
	if strings.Contains(res1.Text(), "[Current working directory:") {
		t.Fatalf("unexpected cwd footer on unchanged initial cwd: %q", res1.Text())
	}

	// Call 2: cd into nested dir with spaces and single quote.
	res2 := execShellStateCmd(t, bt, `cd "dir with spaces/it's nested"`)
	if res2.IsError {
		t.Fatalf("call 2 error: %s", res2.Text())
	}
	wantFooter2 := "[Current working directory: " + sub + " (foreground bash only; read/edit/write/search use the session root)]"
	if !strings.Contains(res2.Text(), wantFooter2) {
		t.Fatalf("call 2 missing footer %q in %q", wantFooter2, res2.Text())
	}

	// Call 3: pwd observes persisted nested dir and still shows footer because cwd != initialCWD.
	res3 := execShellStateCmd(t, bt, "pwd")
	if res3.IsError {
		t.Fatalf("call 3 error: %s", res3.Text())
	}
	if !strings.HasPrefix(res3.Text(), sub) || !strings.Contains(res3.Text(), wantFooter2) {
		t.Fatalf("call 3 output = %q, want prefix %q and footer %q", res3.Text(), sub, wantFooter2)
	}

	// Call 4: cd .. -> parent ("dir with spaces").
	parentDir := filepath.Join(root, "dir with spaces")
	res4 := execShellStateCmd(t, bt, "cd .. && pwd")
	if res4.IsError {
		t.Fatalf("call 4 error: %s", res4.Text())
	}
	if !strings.HasPrefix(res4.Text(), parentDir) {
		t.Fatalf("call 4 output = %q, want prefix %q", res4.Text(), parentDir)
	}
	if !strings.Contains(res4.Text(), "[Current working directory: "+parentDir+" (foreground bash only; read/edit/write/search use the session root)]") {
		t.Fatalf("call 4 missing parent footer: %q", res4.Text())
	}

	// Call 5: cd .. back to root -> changed == true, so footer appears once.
	res5 := execShellStateCmd(t, bt, "cd ..")
	if res5.IsError {
		t.Fatalf("call 5 error: %s", res5.Text())
	}
	if !strings.Contains(res5.Text(), "[Current working directory: "+root+" (foreground bash only; read/edit/write/search use the session root)]") {
		t.Fatalf("call 5 should report returning to root: %q", res5.Text())
	}

	// Call 6: still in root -> unchanged and equals initialCWD, so no footer.
	res6 := execShellStateCmd(t, bt, "echo ok")
	if res6.IsError {
		t.Fatalf("call 6 error: %s", res6.Text())
	}
	if strings.TrimSpace(res6.Text()) != "ok" {
		t.Fatalf("call 6 output = %q, want %q", res6.Text(), "ok")
	}

	// Reset clears state back to initial.
	st.Reset(root)
	if gotCWD, gotSnap := st.Snapshot(); gotCWD != root || gotSnap != "" {
		t.Fatalf("after Reset: cwd=%q snapLen=%d, want %q and 0", gotCWD, len(gotSnap), root)
	}
}

// TestShellStateEnvVenvFunctionsAliases guards persistence of multiline/special exports,
// unset (both session-exported and inherited), PATH prepend, simulated venv activation,
// shell functions, and aliases (µPi: shell-state persistence).
func TestShellStateEnvVenvFunctionsAliases(t *testing.T) {
	skipIfWindowsShellState(t)
	root := t.TempDir()
	t.Setenv("UPI_TEST_INHERITED_VAR", "from_parent")

	// Create simulated virtualenv activate script + fake python binary.
	venvBin := filepath.Join(root, ".venv", "bin")
	if err := os.MkdirAll(venvBin, 0o755); err != nil {
		t.Fatalf("mkdir venv: %v", err)
	}
	fakePython := filepath.Join(venvBin, "python")
	if err := os.WriteFile(fakePython, []byte("#!/bin/sh\necho fake-venv-python\n"), 0o755); err != nil {
		t.Fatalf("write fake python: %v", err)
	}
	activateScript := fmt.Sprintf("export VIRTUAL_ENV=%q\nexport PATH=%q:\"$PATH\"\n", filepath.Join(root, ".venv"), venvBin)
	if err := os.WriteFile(filepath.Join(venvBin, "activate"), []byte(activateScript), 0o644); err != nil {
		t.Fatalf("write activate: %v", err)
	}

	bt := CreateBashTool(root, &BashToolOptions{ShellState: NewShellState(root)})

	// Export multiline & special chars, define function, define alias, unset inherited var.
	setupCmd := `export MULTI=$'line1\nline2 "quoted" $literal ` + "`tick`" + `'
export TEMP_VAR="ephemeral"
unset UPI_TEST_INHERITED_VAR
source .venv/bin/activate
greet() { echo "hi $1"; }
alias myecho='echo ALIAS_OK'`
	res := execShellStateCmd(t, bt, setupCmd)
	if res.IsError {
		t.Fatalf("setup failed: %s", res.Text())
	}

	// Verify multiline export, unset of inherited var, venv PATH + VIRTUAL_ENV, function, and alias.
	checkCmd := `printf 'MULTI=[%s]\n' "$MULTI"
printf 'INHERITED=[%s]\n' "${UPI_TEST_INHERITED_VAR-UNSET}"
printf 'VENV=[%s]\n' "$VIRTUAL_ENV"
printf 'PY=[%s]\n' "$(python)"
printf 'FN=[%s]\n' "$(greet world)"
myecho`
	res = execShellStateCmd(t, bt, checkCmd)
	if res.IsError {
		t.Fatalf("check failed: %s", res.Text())
	}
	out := res.Text()
	for _, want := range []string{
		"MULTI=[line1\nline2 \"quoted\" $literal `tick`]",
		"INHERITED=[UNSET]",
		"VENV=[" + filepath.Join(root, ".venv") + "]",
		"PY=[fake-venv-python]",
		"FN=[hi world]",
		"ALIAS_OK",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("output missing %q\ngot:\n%s", want, out)
		}
	}

	// Verify unset of a session-exported variable persists to the next call.
	res = execShellStateCmd(t, bt, "unset TEMP_VAR")
	if res.IsError {
		t.Fatalf("unset TEMP_VAR failed: %s", res.Text())
	}
	res = execShellStateCmd(t, bt, `printf 'TEMP=[%s]\n' "${TEMP_VAR-UNSET}"`)
	if res.IsError || !strings.Contains(res.Text(), "TEMP=[UNSET]") {
		t.Fatalf("expected TEMP_VAR to remain unset, got err=%v text=%q", res.IsError, res.Text())
	}
}

// TestShellStateStdoutStderrCleanliness guards against any state marker/dump leakage into
// stdout or stderr across empty output, ANSI/binary output, and stderr-only output.
func TestShellStateStdoutStderrCleanliness(t *testing.T) {
	skipIfWindowsShellState(t)
	root := t.TempDir()
	bt := CreateBashTool(root, &BashToolOptions{ShellState: NewShellState(root)})

	cases := []struct {
		name string
		cmd  string
		want string
	}{
		{"empty", "true", "(no output)"},
		{"ansi_and_binary", `printf '\033[31mhello\033[0m\x07world\n'`, "helloworld"},
		{"stderr_only", "echo err-line >&2", "err-line"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res := execShellStateCmd(t, bt, tc.cmd)
			if res.IsError {
				t.Fatalf("unexpected error: %s", res.Text())
			}
			got := strings.TrimSpace(res.Text())
			if got != tc.want {
				t.Fatalf("got %q, want %q", got, tc.want)
			}
			if strings.Contains(got, "__UPI_BASH_STATE") {
				t.Fatalf("state marker leaked into output: %q", got)
			}
		})
	}
}

// TestShellStateNonZeroExitCodes guards exact exit code preservation for `cd sub && false`,
// `exit 42`, and `set -e; false` without poisoning subsequent calls with errexit.
func TestShellStateNonZeroExitCodes(t *testing.T) {
	skipIfWindowsShellState(t)
	root := t.TempDir()
	if resolved, err := filepath.EvalSymlinks(root); err == nil {
		root = resolved
	}
	sub := filepath.Join(root, "sub")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	bt := CreateBashTool(root, &BashToolOptions{ShellState: NewShellState(root)})

	// 1. cd sub && false -> exit code 1 AND cwd persists to sub.
	res := execShellStateCmd(t, bt, "cd sub && false")
	if !res.IsError || !strings.Contains(res.Text(), "Command exited with code 1") {
		t.Fatalf("expected exit code 1, got isError=%v text=%q", res.IsError, res.Text())
	}
	res = execShellStateCmd(t, bt, "pwd")
	if res.IsError || !strings.HasPrefix(res.Text(), sub) {
		t.Fatalf("expected cwd persisted to %q after cd sub && false, got %q", sub, res.Text())
	}

	// 2. exit 42 -> exit code 42 AND prior state (cwd=sub) stays intact.
	res = execShellStateCmd(t, bt, "export LOST=1; exit 42")
	if !res.IsError || !strings.Contains(res.Text(), "Command exited with code 42") {
		t.Fatalf("expected exit code 42, got isError=%v text=%q", res.IsError, res.Text())
	}
	res = execShellStateCmd(t, bt, `pwd; echo "LOST=${LOST-NONE}"`)
	if res.IsError || !strings.Contains(res.Text(), sub) || !strings.Contains(res.Text(), "LOST=NONE") {
		t.Fatalf("expected prior state preserved after exit 42, got %q", res.Text())
	}

	// 3. set -e; false -> exit code 1 AND next call is not poisoned with errexit.
	res = execShellStateCmd(t, bt, "set -e; false")
	if !res.IsError || !strings.Contains(res.Text(), "Command exited with code 1") {
		t.Fatalf("expected exit code 1 from set -e; false, got isError=%v text=%q", res.IsError, res.Text())
	}
	res = execShellStateCmd(t, bt, "false; echo survived")
	if res.IsError || !strings.Contains(res.Text(), "survived") {
		t.Fatalf("errexit poisoned next call: isError=%v text=%q", res.IsError, res.Text())
	}
}

// TestShellStateSessionEnvFreshness guards that PI_MODEL, PI_SESSION_ID, and GIT_OPTIONAL_LOCKS
// are filtered out of snapshots so fresh per-call session env always takes effect.
func TestShellStateSessionEnvFreshness(t *testing.T) {
	skipIfWindowsShellState(t)
	root := t.TempDir()
	model := "model-a"
	sessionID := "sess-1"
	bt := CreateBashTool(root, &BashToolOptions{
		ShellState: NewShellState(root),
		SpawnHook: func(ctx BashSpawnContext) BashSpawnContext {
			ctx.Env = append(ctx.Env,
				"PI_MODEL="+model,
				"PI_SESSION_ID="+sessionID,
				"GIT_OPTIONAL_LOCKS=0",
			)
			return ctx
		},
	})

	res1 := execShellStateCmd(t, bt, `echo "$PI_MODEL|$PI_SESSION_ID|$GIT_OPTIONAL_LOCKS"`)
	if res1.IsError || !strings.Contains(res1.Text(), "model-a|sess-1|0") {
		t.Fatalf("call 1 unexpected: %q", res1.Text())
	}

	model = "model-b"
	sessionID = "sess-2"
	res2 := execShellStateCmd(t, bt, `echo "$PI_MODEL|$PI_SESSION_ID"`)
	if res2.IsError || !strings.Contains(res2.Text(), "model-b|sess-2") {
		t.Fatalf("call 2 froze stale PI_* env: %q", res2.Text())
	}

	// Confirm snapshot itself does not contain PI_MODEL, PI_SESSION_ID, or GIT_OPTIONAL_LOCKS.
	_, snap := bt.ShellState.Snapshot()
	for _, forbidden := range []string{"PI_MODEL", "PI_SESSION_ID", "GIT_OPTIONAL_LOCKS"} {
		if strings.Contains(snap, forbidden) {
			t.Errorf("snapshot should not contain %s", forbidden)
		}
	}
}

// TestShellStateLargeSnapshotNoDeadlock guards against Linux 64 KiB pipe buffer deadlocks on
// both fd 3 (replay) and fd 4 (capture) with > 128 KiB of exported env/functions.
func TestShellStateLargeSnapshotNoDeadlock(t *testing.T) {
	skipIfWindowsShellState(t)
	root := t.TempDir()
	st := NewShellState(root)
	bt := CreateBashTool(root, &BashToolOptions{ShellState: st})

	// Generate ~160 KiB across exported vars inside bash (avoiding Linux 128 KiB MAX_ARG_STRLEN on argv)
	// so both fd-4 capture and next-call fd-3 replay exceed the 64 KiB Linux pipe buffer.
	setupCmd := `chunk=$(printf '%0*d' 16384 0); for i in 0 1 2 3 4 5 6 7 8 9; do export "BIG_VAR_${i}=${chunk}"; done; echo big_set`

	done := make(chan agent.AgentToolResult, 1)
	go func() {
		done <- execShellStateCmd(t, bt, setupCmd)
	}()
	select {
	case res := <-done:
		if res.IsError || !strings.Contains(res.Text(), "big_set") {
			t.Fatalf("large capture failed: %q", res.Text())
		}
	case <-time.After(10 * time.Second):
		t.Fatal("deadlock writing/reading > 128 KiB state dump on fd 4")
	}

	_, snap := st.Snapshot()
	if len(snap) < 128*1024 {
		t.Fatalf("expected snapshot > 128 KiB, got %d bytes", len(snap))
	}

	// Now replay the > 128 KiB snapshot on fd 3 and verify variable length.
	done2 := make(chan agent.AgentToolResult, 1)
	go func() {
		done2 <- execShellStateCmd(t, bt, `echo "${#BIG_VAR_0}|${#BIG_VAR_9}"`)
	}()
	select {
	case res := <-done2:
		if res.IsError || !strings.Contains(res.Text(), "16384|16384") {
			t.Fatalf("large replay failed: %q", res.Text())
		}
	case <-time.After(10 * time.Second):
		t.Fatal("deadlock replaying > 128 KiB snapshot on fd 3")
	}
}

// TestShellStateNonBashFallback guards graceful stateless fallback when ShellPath is /bin/sh.
func TestShellStateNonBashFallback(t *testing.T) {
	skipIfWindowsShellState(t)
	if _, err := os.Stat("/bin/sh"); err != nil {
		t.Skip("/bin/sh not available")
	}
	root := t.TempDir()
	bt := CreateBashTool(root, &BashToolOptions{
		ShellPath:  "/bin/sh",
		ShellState: NewShellState(root),
	})
	res := execShellStateCmd(t, bt, "echo sh-fallback-ok")
	if res.IsError || strings.TrimSpace(res.Text()) != "sh-fallback-ok" {
		t.Fatalf("expected /bin/sh fallback to succeed, got isError=%v text=%q", res.IsError, res.Text())
	}
}

// TestShellStateFileWritesAndCatUnderCD guards that WatchFiles, CheckChangedFiles,
// checks.OnEdited, and markCatFilesRead resolve relative paths against persisted effectiveCWD.
func TestShellStateFileWritesAndCatUnderCD(t *testing.T) {
	skipIfWindowsShellState(t)
	root := t.TempDir()
	if resolved, err := filepath.EvalSymlinks(root); err == nil {
		root = resolved
	}
	pkgDir := filepath.Join(root, "pkg")
	if err := os.MkdirAll(pkgDir, 0o755); err != nil {
		t.Fatalf("mkdir pkg: %v", err)
	}
	fPath := filepath.Join(pkgDir, "f.txt")
	otherPath := filepath.Join(pkgDir, "other.txt")
	if err := os.WriteFile(fPath, []byte("old line\n"), 0o644); err != nil {
		t.Fatalf("write f.txt: %v", err)
	}
	if err := os.WriteFile(otherPath, []byte("hello other\n"), 0o644); err != nil {
		t.Fatalf("write other.txt: %v", err)
	}

	editedCh := make(chan string, 4)
	recorder := &recordingTestChecker{edited: editedCh}
	tracker := filetracking.NewTracker()
	bgChecks := checks.NewBackgroundChecks(checks.BackgroundChecksOptions{
		CWD:      root,
		Checkers: []checks.Checker{recorder},
	})
	t.Cleanup(bgChecks.Dispose)
	bt := CreateBashTool(root, &BashToolOptions{
		ShellState:     NewShellState(root),
		Tracker:        tracker,
		Checks:         bgChecks,
		EditToolActive: func() bool { return true },
	})

	// Turn 1: cd pkg
	res1 := execShellStateCmd(t, bt, "cd pkg")
	if res1.IsError {
		t.Fatalf("cd pkg failed: %s", res1.Text())
	}

	// Turn 2: sed -i on relative f.txt under pkg
	res2 := execShellStateCmd(t, bt, "sed -i 's/old/new/' f.txt")
	if res2.IsError {
		t.Fatalf("sed failed: %s", res2.Text())
	}
	if !strings.Contains(res2.Text(), "f.txt") {
		t.Errorf("expected CheckChangedFiles note for f.txt in %q", res2.Text())
	}
	if !tracker.StateTracker().HasBeenRead(fPath) {
		t.Errorf("expected tracker.StateTracker().HasBeenRead(%q) == true after sed -i under cd", fPath)
	}
	select {
	case gotEdited := <-editedCh:
		if gotEdited != fPath {
			t.Errorf("checks.OnEdited received %q, want %q", gotEdited, fPath)
		}
	case <-time.After(3 * time.Second):
		t.Errorf("timed out waiting for checks.OnEdited(%q)", fPath)
	}

	// Turn 3: cat relative other.txt under pkg
	res3 := execShellStateCmd(t, bt, "cat other.txt")
	if res3.IsError {
		t.Fatalf("cat failed: %s", res3.Text())
	}
	if !tracker.StateTracker().HasBeenRead(otherPath) {
		t.Errorf("expected tracker.StateTracker().HasBeenRead(%q) == true after cat under cd", otherPath)
	}
}

type recordingTestChecker struct {
	edited chan<- string
}

func (c *recordingTestChecker) Name() string             { return "recording" }
func (c *recordingTestChecker) Matches(path string) bool { return strings.HasSuffix(path, ".txt") }
func (c *recordingTestChecker) Unit(path string) *checks.CheckUnit {
	select {
	case c.edited <- path:
	default:
	}
	return &checks.CheckUnit{Key: path, Checker: c, File: path}
}
func (c *recordingTestChecker) Run(context.Context, *checks.CheckUnit) ([]checks.Diagnostic, error) {
	return nil, nil
}

// TestShellStateSelfKillGuardStillActive guards that bash_self_kill.go still refuses self-kill
// commands when ShellState is enabled.
func TestShellStateSelfKillGuardStillActive(t *testing.T) {
	skipIfWindowsShellState(t)
	root := t.TempDir()
	bt := CreateBashTool(root, &BashToolOptions{ShellState: NewShellState(root)})

	// Use the current test binary basename so selfKillPattern matches /proc/self/cmdline.
	selfArg := filepath.Base(os.Args[0])
	res := execShellStateCmd(t, bt, "pkill -f "+selfArg)
	if !res.IsError || !strings.Contains(strings.ToLower(res.Text()), "refus") && !strings.Contains(res.Text(), selfArg) {
		t.Fatalf("expected self-kill refusal with ShellState != nil, got isError=%v text=%q", res.IsError, res.Text())
	}
}

// TestShellStateStartsEarlyGuards guards that:
// (a) StartsEarly("cd sub && ls") is false when ShellState != nil and true when ShellState == nil;
// (b) StartsEarly("pwd") is true when ShellState != nil;
// (c) an early-started `pwd` replays persisted cwd without mutating ShellState.
func TestShellStateStartsEarlyGuards(t *testing.T) {
	skipIfWindowsShellState(t)
	root := t.TempDir()
	if resolved, err := filepath.EvalSymlinks(root); err == nil {
		root = resolved
	}
	sub := filepath.Join(root, "sub")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatalf("mkdir sub: %v", err)
	}

	stateless := CreateBashTool(root, nil)
	st := NewShellState(root)
	stateful := CreateBashTool(root, &BashToolOptions{ShellState: st})

	cdArgs := json.RawMessage(`{"command":"cd sub && ls"}`)
	pwdArgs := json.RawMessage(`{"command":"pwd"}`)

	if !stateless.StartsEarly(cdArgs) {
		t.Fatal("expected stateless StartsEarly(cd sub && ls) == true")
	}
	if stateful.StartsEarly(cdArgs) {
		t.Fatal("expected stateful StartsEarly(cd sub && ls) == false")
	}
	if !stateful.StartsEarly(pwdArgs) {
		t.Fatal("expected stateful StartsEarly(pwd) == true")
	}

	// Persist cd sub + export EARLY_SEE=yes on a normal foreground call.
	res := execShellStateCmd(t, stateful, "cd sub && export EARLY_SEE=yes")
	if res.IsError {
		t.Fatalf("setup failed: %s", res.Text())
	}

	// Execute a replay-only run (matching StartedEarly behavior: capture=false) and verify it
	// observes sub + EARLY_SEE without mutating ShellState.
	localOps := &LocalShellOperations{
		ShellName:    "bash",
		ResolveShell: func() (ShellConfig, error) { return GetShellConfig("") },
	}
	_, snap := st.Snapshot()
	var out strings.Builder
	execRes, rawDump, err := localOps.execWithState(
		context.Background(),
		`cd .. && export EARLY_MUTATED=1 && pwd && echo "SEE=$EARLY_SEE"`,
		st.EffectiveCWD(root),
		BashOperationsExecOptions{OnData: func(b []byte) { out.Write(b) }},
		shellStateExecConfig{snapshot: snap, capture: false},
	)
	if err != nil || execRes.ExitCode == nil || *execRes.ExitCode != 0 {
		t.Fatalf("replay-only exec failed: err=%v res=%+v out=%q", err, execRes, out.String())
	}
	if rawDump != "" {
		t.Fatalf("expected empty dump in replay-only mode, got %d bytes", len(rawDump))
	}
	if !strings.Contains(out.String(), "SEE=yes") {
		t.Fatalf("replay-only run did not observe persisted env: %q", out.String())
	}
	// ShellState must still point to sub and not have EARLY_MUTATED.
	if gotCWD := st.EffectiveCWD(root); gotCWD != sub {
		t.Fatalf("ShellState cwd mutated by replay-only run: got %q want %q", gotCWD, sub)
	}
	if _, afterSnap := st.Snapshot(); strings.Contains(afterSnap, "EARLY_MUTATED") {
		t.Fatalf("ShellState snapshot mutated by replay-only run")
	}
}

// TestShellStateBackgroundAndDetachedChild guards:
// (a) explicit background:true replays persisted state without mutating ShellState;
// (b) auto-backgrounded command (PI_BASH_BACKGROUND_MS=200) does NOT mutate ShellState on completion;
// (c) detached child (`sleep 15 & echo ok`) finishes in < 3s and persists state via END marker.
func TestShellStateBackgroundAndDetachedChild(t *testing.T) {
	skipIfWindowsShellState(t)
	root := t.TempDir()
	if resolved, err := filepath.EvalSymlinks(root); err == nil {
		root = resolved
	}
	subA := filepath.Join(root, "subA")
	subB := filepath.Join(root, "subB")
	for _, d := range []string{subA, subB} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
	}

	mgr := jobs.NewManager()
	st := NewShellState(root)
	bt := CreateBashTool(root, &BashToolOptions{
		ShellState:     st,
		BackgroundJobs: mgr,
	})

	// Move to subA and export BG_SEEN=hello.
	if res := execShellStateCmd(t, bt, "cd subA && export BG_SEEN=hello"); res.IsError {
		t.Fatalf("setup failed: %s", res.Text())
	}

	// (a) Explicit background:true replays subA + BG_SEEN, attempts cd subB, must NOT mutate ShellState.
	bgMarker := filepath.Join(root, "bg_out.txt")
	bgArgs, _ := json.Marshal(map[string]any{
		"command":    fmt.Sprintf(`printf '%%s|%%s\n' "$PWD" "$BG_SEEN" > %q && cd %q && export BG_LEAK=1`, bgMarker, subB),
		"background": true,
	})
	bgRes, err := bt.Execute(context.Background(), "", bgArgs, nil)
	if err != nil || bgRes.IsError {
		t.Fatalf("background start failed: err=%v res=%q", err, bgRes.Text())
	}
	waitCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, _ = mgr.WaitAndTakeUnreported(waitCtx, 5*time.Second, jobs.ReportedBash)

	data, err := os.ReadFile(bgMarker)
	if err != nil {
		t.Fatalf("read bgMarker: %v", err)
	}
	if strings.TrimSpace(string(data)) != subA+"|hello" {
		t.Fatalf("background job saw %q, want %q", strings.TrimSpace(string(data)), subA+"|hello")
	}
	if got := st.EffectiveCWD(root); got != subA {
		t.Fatalf("explicit background mutated ShellState cwd to %q, want %q", got, subA)
	}

	// (b) Auto-backgrounded mid-flight (PI_BASH_BACKGROUND_MS=200): `cd subB && sleep 0.6` must NOT mutate ShellState.
	t.Setenv("PI_BASH_BACKGROUND_MS", "200")
	autoArgs, _ := json.Marshal(map[string]any{
		"command": fmt.Sprintf(`cd %q && export AUTO_BG_LEAK=1 && sleep 0.6`, subB),
	})
	autoRes, err := bt.Execute(context.Background(), "", autoArgs, nil)
	if err != nil || autoRes.IsError || !strings.Contains(autoRes.Text(), MovedToBackgroundNote) {
		t.Fatalf("expected auto-backgrounding, got err=%v isError=%v text=%q", err, autoRes.IsError, autoRes.Text())
	}
	waitCtx2, cancel2 := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel2()
	_, _ = mgr.WaitAndTakeUnreported(waitCtx2, 5*time.Second, jobs.ReportedBash)

	if got := st.EffectiveCWD(root); got != subA {
		t.Fatalf("auto-backgrounded command mutated ShellState cwd to %q, want %q", got, subA)
	}
	if _, snap := st.Snapshot(); strings.Contains(snap, "AUTO_BG_LEAK") {
		t.Fatalf("auto-backgrounded command mutated ShellState snapshot")
	}

	// (c) Foreground command with detached child (`sleep 15 & echo ok`) finishes in < 3s and persists state.
	t.Setenv("PI_BASH_BACKGROUND_MS", "120000")
	start := time.Now()
	detRes := execShellStateCmd(t, bt, fmt.Sprintf(`cd %q && (sleep 15 >/dev/null 2>&1 &) && echo detached_ok`, subB))
	elapsed := time.Since(start)
	if detRes.IsError || !strings.Contains(detRes.Text(), "detached_ok") {
		t.Fatalf("detached child command failed: %q", detRes.Text())
	}
	if elapsed > 3*time.Second {
		t.Fatalf("detached child command hung on fd 4: took %v (want < 3s)", elapsed)
	}
	if got := st.EffectiveCWD(root); got != subB {
		t.Fatalf("detached child command did not persist cwd: got %q want %q", got, subB)
	}
}

// TestBashBlockUntilMsAlias guards block_until_ms normalization in PrepareArguments and StartsEarly.
func TestBashBlockUntilMsAlias(t *testing.T) {
	bt := &BashTool{CWD: t.TempDir()}

	// block_until_ms: 0 -> background: true (and StartsEarly == false)
	raw0 := json.RawMessage(`{"command":"pwd","block_until_ms":0}`)
	prep0, err := bt.PrepareArguments(raw0)
	if err != nil {
		t.Fatalf("PrepareArguments(0): %v", err)
	}
	var p0 shellParams
	if err := json.Unmarshal(prep0, &p0); err != nil {
		t.Fatalf("unmarshal prep0: %v", err)
	}
	if p0.Background == nil || !*p0.Background || p0.Timeout != nil {
		t.Fatalf("block_until_ms:0 => %+v, want background=true timeout=nil", p0)
	}
	if bt.StartsEarly(raw0) {
		t.Fatal("StartsEarly should return false for block_until_ms: 0")
	}

	// block_until_ms: 500 -> timeout: 0.5
	raw500 := json.RawMessage(`{"command":"pwd","block_until_ms":500}`)
	prep500, err := bt.PrepareArguments(raw500)
	if err != nil {
		t.Fatalf("PrepareArguments(500): %v", err)
	}
	var p500 shellParams
	if err := json.Unmarshal(prep500, &p500); err != nil {
		t.Fatalf("unmarshal prep500: %v", err)
	}
	if p500.Timeout == nil || *p500.Timeout != 0.5 || p500.Background != nil {
		t.Fatalf("block_until_ms:500 => %+v, want timeout=0.5 background=nil", p500)
	}

	// Does not override explicit background or timeout.
	rawExplicitBg := json.RawMessage(`{"command":"pwd","background":false,"block_until_ms":0}`)
	prepBg, _ := bt.PrepareArguments(rawExplicitBg)
	var pBg shellParams
	_ = json.Unmarshal(prepBg, &pBg)
	if pBg.Background == nil || *pBg.Background {
		t.Fatalf("block_until_ms overrode explicit background=false: %+v", pBg)
	}

	rawExplicitTo := json.RawMessage(`{"command":"pwd","timeout":12,"block_until_ms":500}`)
	prepTo, _ := bt.PrepareArguments(rawExplicitTo)
	var pTo shellParams
	_ = json.Unmarshal(prepTo, &pTo)
	if pTo.Timeout == nil || *pTo.Timeout != 12 {
		t.Fatalf("block_until_ms overrode explicit timeout=12: %+v", pTo)
	}
}

// TestShellStateKillSwitch guards PI_PERSISTENT_SHELL=0 and MICROPI_PERSISTENT_SHELL=0.
func TestShellStateKillSwitch(t *testing.T) {
	t.Setenv("PI_PERSISTENT_SHELL", "")
	t.Setenv("MICROPI_PERSISTENT_SHELL", "")
	if !PersistentShellEnabled() {
		t.Fatal("expected PersistentShellEnabled() == true by default")
	}

	t.Setenv("PI_PERSISTENT_SHELL", "0")
	if PersistentShellEnabled() {
		t.Fatal("expected PersistentShellEnabled() == false when PI_PERSISTENT_SHELL=0")
	}

	t.Setenv("PI_PERSISTENT_SHELL", "")
	t.Setenv("MICROPI_PERSISTENT_SHELL", "0")
	if PersistentShellEnabled() {
		t.Fatal("expected PersistentShellEnabled() == false when MICROPI_PERSISTENT_SHELL=0")
	}
}

// TestShellStateAutoBackgroundEvaluation empirically compares a short auto-background threshold
// (scaled 30s -> 300ms) vs a longer threshold (scaled 120s -> 1200ms) on:
// (a) a medium-duration build/test command (scaled 45s -> 450ms): short threshold triggers an extra
//
//	auto-background + wait turn, whereas 120s completes in 1 foreground turn;
//
// (b) a hung command (sleep 5s): short threshold recovers 4x faster to background.
func TestShellStateAutoBackgroundEvaluation(t *testing.T) {
	skipIfWindowsShellState(t)
	root := t.TempDir()

	runScenario := func(thresholdMs string, cmd string) (movedToBg bool, elapsed time.Duration) {
		t.Setenv("PI_BASH_BACKGROUND_MS", thresholdMs)
		mgr := jobs.NewManager()
		bt := CreateBashTool(root, &BashToolOptions{
			ShellState:     NewShellState(root),
			BackgroundJobs: mgr,
		})
		start := time.Now()
		res := execShellStateCmd(t, bt, cmd)
		elapsed = time.Since(start)
		movedToBg = strings.Contains(res.Text(), MovedToBackgroundNote)
		for _, job := range mgr.Running() {
			_ = mgr.Kill(job.ID)
		}
		return movedToBg, elapsed
	}

	// Medium build (~450ms, scaling 45s at 1:100):
	shortBg, shortElapsed := runScenario("300", "sleep 0.45 && echo build_done")
	longBg, longElapsed := runScenario("1200", "sleep 0.45 && echo build_done")
	if !shortBg {
		t.Errorf("expected 300ms threshold to auto-background 450ms command")
	}
	if longBg {
		t.Errorf("expected 1200ms threshold to finish 450ms command in foreground")
	}

	// Hung command (sleep 5):
	hungShortBg, hungShortElapsed := runScenario("300", "sleep 5")
	hungLongBg, hungLongElapsed := runScenario("1200", "sleep 5")
	if !hungShortBg || !hungLongBg {
		t.Errorf("expected both thresholds to auto-background hung command: short=%v long=%v", hungShortBg, hungLongBg)
	}
	if hungShortElapsed >= hungLongElapsed {
		t.Errorf("expected short threshold (%v) to recover faster than long threshold (%v)", hungShortElapsed, hungLongElapsed)
	}

	t.Logf("Auto-bg eval (1:100 scale for 30s vs 120s): 45s-build: 30s->bg=%v (%v, +1 wait turn) vs 120s->bg=%v (%v, 0 extra turns); hung-cmd: 30s->bg=%v (%v) vs 120s->bg=%v (%v)",
		shortBg, shortElapsed.Round(time.Millisecond), longBg, longElapsed.Round(time.Millisecond),
		hungShortBg, hungShortElapsed.Round(time.Millisecond), hungLongBg, hungLongElapsed.Round(time.Millisecond))
}

// TestShellStateLatencyProfile measures median/p95 latency and snapshot byte size over 30 calls.
func TestShellStateLatencyProfile(t *testing.T) {
	skipIfWindowsShellState(t)
	root := t.TempDir()
	const runs = 30

	measure := func(bt *BashTool, cmd string) (median, p95 time.Duration) {
		durations := make([]time.Duration, runs)
		raw, _ := json.Marshal(map[string]any{"command": cmd})
		for i := range runs {
			start := time.Now()
			res, err := bt.Execute(context.Background(), "", raw, nil)
			durations[i] = time.Since(start)
			if err != nil || res.IsError {
				t.Fatalf("run %d failed: err=%v res=%q", i, err, res.Text())
			}
		}
		slices.Sort(durations)
		return durations[runs/2], durations[(runs*95)/100]
	}

	stateless := CreateBashTool(root, nil)
	st := NewShellState(root)
	stateful := CreateBashTool(root, &BashToolOptions{ShellState: st})

	baseMed, baseP95 := measure(stateless, "echo hello")
	stateMed, stateP95 := measure(stateful, "echo hello")
	_, snap := st.Snapshot()

	overhead := stateMed - baseMed
	t.Logf("echo hello (N=%d): stateless median=%v p95=%v | stateful median=%v p95=%v | median overhead=%v | snapshot=%d bytes",
		runs, baseMed.Round(100*time.Microsecond), baseP95.Round(100*time.Microsecond),
		stateMed.Round(100*time.Microsecond), stateP95.Round(100*time.Microsecond),
		overhead.Round(100*time.Microsecond), len(snap))
}

// TestShellStateCDWithNewline guards against CWD corruption when a directory path contains
// literal newline characters, and verifies UpdateFromDump rejects nonexistent directories
// without bricking prior ShellState (µPi: shell-state persistence).
func TestShellStateCDWithNewline(t *testing.T) {
	skipIfWindowsShellState(t)
	root := t.TempDir()
	if resolved, err := filepath.EvalSymlinks(root); err == nil {
		root = resolved
	}
	nlDir := filepath.Join(root, "dir\nwith\nnewline")
	if err := os.MkdirAll(nlDir, 0o755); err != nil {
		t.Fatalf("mkdir newline dir: %v", err)
	}

	st := NewShellState(root)
	bt := CreateBashTool(root, &BashToolOptions{ShellState: st})

	// Call 1: cd into directory whose path contains literal newlines.
	res1 := execShellStateCmd(t, bt, fmt.Sprintf("cd '%s' && echo cd_ok", nlDir))
	if res1.IsError || !strings.Contains(res1.Text(), "cd_ok") {
		t.Fatalf("call 1 failed: isError=%v text=%q", res1.IsError, res1.Text())
	}
	if got := st.EffectiveCWD(root); got != nlDir {
		t.Fatalf("EffectiveCWD = %q, want %q", got, nlDir)
	}

	// Call 2: verify persisted PWD matches the full newline path cleanly.
	res2 := execShellStateCmd(t, bt, `printf 'PWD=[%s]\n' "$PWD"`)
	if res2.IsError {
		t.Fatalf("call 2 failed: %s", res2.Text())
	}
	want := fmt.Sprintf("PWD=[%s]", nlDir)
	if !strings.Contains(res2.Text(), want) {
		t.Fatalf("call 2 output = %q, want %q", res2.Text(), want)
	}

	// Direct UpdateFromDump with a nonexistent directory must be rejected, preserving prior state.
	badDump := shellStateStartMarker + "\n/nonexistent/upi_dir_does_not_exist\nexport BAD=1\n" + shellStateEndMarker + "\n"
	if gotCWD, changed := st.UpdateFromDump(badDump); gotCWD != "" || changed {
		t.Fatalf("UpdateFromDump accepted nonexistent dir: cwd=%q changed=%v", gotCWD, changed)
	}
	if got := st.EffectiveCWD(root); got != nlDir {
		t.Fatalf("rejected dump mutated EffectiveCWD: got %q, want %q", got, nlDir)
	}
}

// TestShellStateSpoofedFD4Markers guards against static fd-4 marker spoofing causing
// SIGPIPE (exit 141) or ShellState hijacking (µPi: per-invocation random nonce markers).
func TestShellStateSpoofedFD4Markers(t *testing.T) {
	skipIfWindowsShellState(t)
	root := t.TempDir()
	if resolved, err := filepath.EvalSymlinks(root); err == nil {
		root = resolved
	}
	sub := filepath.Join(root, "sub")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatalf("mkdir sub: %v", err)
	}

	st := NewShellState(root)
	bt := CreateBashTool(root, &BashToolOptions{ShellState: st})

	if res := execShellStateCmd(t, bt, "cd sub && export KEEP=yes"); res.IsError {
		t.Fatalf("setup failed: %s", res.Text())
	}

	spoofCmd := `printf '__UPI_BASH_STATE_START__\n/nonexistent/spoofed/dir\nexport PWNED=1\n__UPI_BASH_STATE_END__\n' >&4; echo ok`
	res := execShellStateCmd(t, bt, spoofCmd)
	if res.IsError {
		t.Fatalf("spoofed fd-4 write caused error (expected exit 0, no SIGPIPE 141): %s", res.Text())
	}
	if !strings.Contains(res.Text(), "ok") {
		t.Fatalf("expected stdout to contain 'ok', got %q", res.Text())
	}
	if strings.Contains(res.Text(), "/nonexistent/spoofed/dir") {
		t.Fatalf("spoofed cwd leaked into output: %q", res.Text())
	}
	if got := st.EffectiveCWD(root); got != sub {
		t.Fatalf("spoofed fd-4 write hijacked cwd: got %q, want %q", got, sub)
	}

	checkRes := execShellStateCmd(t, bt, `printf 'PWD=[%s] KEEP=[%s] PWNED=[%s]\n' "$PWD" "$KEEP" "${PWNED-UNSET}"`)
	if checkRes.IsError {
		t.Fatalf("follow-up check failed: %s", checkRes.Text())
	}
	want := fmt.Sprintf("PWD=[%s] KEEP=[yes] PWNED=[UNSET]", sub)
	if !strings.Contains(checkRes.Text(), want) {
		t.Fatalf("follow-up check = %q, want %q", checkRes.Text(), want)
	}
}

// TestShellStateMarkerInFunctionAndAlias guards against state dump truncation when a shell
// function body contains a literal __UPI_BASH_STATE_END__ line followed by an alias definition
// (µPi: per-invocation random nonce markers).
func TestShellStateMarkerInFunctionAndAlias(t *testing.T) {
	skipIfWindowsShellState(t)
	root := t.TempDir()
	bt := CreateBashTool(root, &BashToolOptions{ShellState: NewShellState(root)})

	defineCmd := `spoof_fn() {
  local x="before
__UPI_BASH_STATE_END__
after"
  echo "$x"
}
alias after_fn_alias='echo ALIAS_SURVIVED'`
	if res := execShellStateCmd(t, bt, defineCmd); res.IsError {
		t.Fatalf("define failed: %s", res.Text())
	}

	checkRes := execShellStateCmd(t, bt, `after_fn_alias; printf 'FN=[%s]\n' "$(spoof_fn)"`)
	if checkRes.IsError {
		t.Fatalf("check failed: %s", checkRes.Text())
	}
	out := checkRes.Text()
	for _, want := range []string{
		"ALIAS_SURVIVED",
		"FN=[before\n__UPI_BASH_STATE_END__\nafter]",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("output missing %q\ngot:\n%s", want, out)
		}
	}
}

// TestShellStateMissingTrackedCWDFallsBack guards that a bash call whose tracked cwd was
// deleted falls back to the session cwd, resets the tracked cwd, and prefixes its result
// with one note line instead of failing every later call.
func TestShellStateMissingTrackedCWDFallsBack(t *testing.T) {
	skipIfWindowsShellState(t)
	root := t.TempDir()
	if resolved, err := filepath.EvalSymlinks(root); err == nil {
		root = resolved
	}
	gone := filepath.Join(root, "gone")
	if err := os.MkdirAll(gone, 0o755); err != nil {
		t.Fatalf("mkdir gone: %v", err)
	}
	st := NewShellState(root)
	bt := CreateBashTool(root, &BashToolOptions{ShellState: st})

	if res := execShellStateCmd(t, bt, "cd gone"); res.IsError {
		t.Fatalf("cd gone failed: %s", res.Text())
	}
	if err := os.RemoveAll(gone); err != nil {
		t.Fatalf("remove tracked cwd: %v", err)
	}

	res := execShellStateCmd(t, bt, "echo ok")
	if res.IsError {
		t.Fatalf("echo ok after removing tracked cwd failed: %s", res.Text())
	}
	note := "[previous working directory " + gone + " was removed; now in " + root + "]"
	if got := res.Text(); !strings.HasPrefix(got, note+"\n") {
		t.Fatalf("result does not start with note %q: %q", note, got)
	}
	if !strings.Contains(res.Text(), "ok") {
		t.Fatalf("result missing command output: %q", res.Text())
	}
	if got, _ := st.Snapshot(); got != root {
		t.Fatalf("tracked cwd = %q, want reset to %q", got, root)
	}

	// The next call runs in the reset session cwd, with no repeated note.
	res = execShellStateCmd(t, bt, "pwd")
	if res.IsError {
		t.Fatalf("pwd after fallback failed: %s", res.Text())
	}
	if strings.Contains(res.Text(), "[previous working directory") {
		t.Fatalf("fallback note repeated: %q", res.Text())
	}
	if strings.TrimSpace(res.Text()) != root {
		t.Fatalf("next call pwd = %q, want %q", res.Text(), root)
	}
}

// TestShellStateExistingTrackedCWDHasNoNote guards that an existing tracked cwd runs there
// without the removed-cwd fallback note.
func TestShellStateExistingTrackedCWDHasNoNote(t *testing.T) {
	skipIfWindowsShellState(t)
	root := t.TempDir()
	if resolved, err := filepath.EvalSymlinks(root); err == nil {
		root = resolved
	}
	kept := filepath.Join(root, "kept")
	if err := os.MkdirAll(kept, 0o755); err != nil {
		t.Fatalf("mkdir kept: %v", err)
	}
	st := NewShellState(root)
	bt := CreateBashTool(root, &BashToolOptions{ShellState: st})
	if res := execShellStateCmd(t, bt, "cd kept"); res.IsError {
		t.Fatalf("cd kept failed: %s", res.Text())
	}
	res := execShellStateCmd(t, bt, "echo ok")
	if res.IsError {
		t.Fatalf("echo ok failed: %s", res.Text())
	}
	if strings.Contains(res.Text(), "[previous working directory") {
		t.Fatalf("unexpected fallback note: %q", res.Text())
	}
	if !strings.Contains(res.Text(), "ok") {
		t.Fatalf("result missing command output: %q", res.Text())
	}
	if got, _ := st.Snapshot(); got != kept {
		t.Fatalf("tracked cwd = %q, want %q", got, kept)
	}
}

// TestShellStateMissingSessionCWDStillErrors guards that the deleted-cwd fallback never
// accepts a missing session cwd: the call still fails with the existing error.
func TestShellStateMissingSessionCWDStillErrors(t *testing.T) {
	skipIfWindowsShellState(t)
	session := t.TempDir()
	if resolved, err := filepath.EvalSymlinks(session); err == nil {
		session = resolved
	}
	tracked := filepath.Join(session, "tracked")
	if err := os.MkdirAll(tracked, 0o755); err != nil {
		t.Fatalf("mkdir tracked: %v", err)
	}
	st := NewShellState(session)
	bt := CreateBashTool(session, &BashToolOptions{ShellState: st})
	if res := execShellStateCmd(t, bt, "cd tracked"); res.IsError {
		t.Fatalf("cd tracked failed: %s", res.Text())
	}
	if err := os.RemoveAll(session); err != nil {
		t.Fatalf("remove session cwd: %v", err)
	}

	res := execShellStateCmd(t, bt, "echo ok")
	if !res.IsError {
		t.Fatalf("expected error with missing session cwd, got %q", res.Text())
	}
	if !strings.Contains(res.Text(), "Working directory does not exist") {
		t.Fatalf("result = %q, want working-directory error", res.Text())
	}
	if strings.Contains(res.Text(), "[previous working directory") {
		t.Fatalf("unexpected fallback note: %q", res.Text())
	}

	// A plain missing session cwd (no prior cd) still errors too.
	plain := CreateBashTool(session, &BashToolOptions{ShellState: NewShellState(session)})
	res = execShellStateCmd(t, plain, "echo ok")
	if !res.IsError || !strings.Contains(res.Text(), "Working directory does not exist") {
		t.Fatalf("plain missing cwd result = %+v", res)
	}
}

// BenchmarkBashShellState compares stateless vs stateful bash execution on echo and pwd.
func BenchmarkBashShellState(b *testing.B) {
	if runtime.GOOS == "windows" {
		b.Skip("fd-3/4 shell-state persistence is Unix-only")
	}
	root := b.TempDir()
	echoArgs := json.RawMessage(`{"command":"echo hello"}`)
	pwdArgs := json.RawMessage(`{"command":"pwd"}`)

	runBench := func(b *testing.B, bt *BashTool, args json.RawMessage) {
		b.Helper()
		// Warm up once so stateful has a populated snapshot.
		if _, err := bt.Execute(context.Background(), "", args, nil); err != nil {
			b.Fatalf("warmup: %v", err)
		}
		b.ResetTimer()
		for b.Loop() {
			res, err := bt.Execute(context.Background(), "", args, nil)
			if err != nil || res.IsError {
				b.Fatalf("exec failed: err=%v text=%q", err, res.Text())
			}
		}
		if bt.ShellState != nil {
			_, snap := bt.ShellState.Snapshot()
			b.ReportMetric(float64(len(snap)), "snap_bytes")
		}
	}

	b.Run("Stateless_Echo", func(b *testing.B) {
		runBench(b, CreateBashTool(root, nil), echoArgs)
	})
	b.Run("Stateful_Echo", func(b *testing.B) {
		runBench(b, CreateBashTool(root, &BashToolOptions{ShellState: NewShellState(root)}), echoArgs)
	})
	b.Run("Stateless_Pwd", func(b *testing.B) {
		runBench(b, CreateBashTool(root, nil), pwdArgs)
	})
	b.Run("Stateful_Pwd", func(b *testing.B) {
		runBench(b, CreateBashTool(root, &BashToolOptions{ShellState: NewShellState(root)}), pwdArgs)
	})
}
