//go:build linux

package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func countOpenFDs(t *testing.T) int {
	t.Helper()
	entries, err := os.ReadDir("/proc/self/fd")
	if err != nil {
		t.Fatalf("read /proc/self/fd: %v", err)
	}
	return len(entries)
}

// µPi: guards that PTY mode allocates a real controlling terminal (isatty == true vs pipe mode false),
// supports multi-step write_stdin interaction, and cleans up cleanly on exit.
func TestPTYInteractiveREPLAndWriteStdin(t *testing.T) {
	mgr := NewPTYManager()
	t.Cleanup(mgr.CloseAll)

	bt := &BashTool{CWD: t.TempDir(), PTY: mgr}
	ws := CreateWriteStdinTool(mgr)

	// 1. Verify pipe mode has isatty == false while PTY mode has isatty == true.
	pipeArgs, _ := json.Marshal(map[string]any{"command": "test -t 0 && echo IS_TTY || echo NOT_TTY"})
	pipeRes, err := bt.Execute(context.Background(), "p1", pipeArgs, nil)
	if err != nil || pipeRes.IsError {
		t.Fatalf("pipe mode err=%v res=%+v", err, pipeRes)
	}
	if !strings.Contains(pipeRes.Text(), "NOT_TTY") {
		t.Fatalf("pipe mode text = %q, want NOT_TTY", pipeRes.Text())
	}

	ttyArgs, _ := json.Marshal(map[string]any{"command": "test -t 0 && echo IS_TTY || echo NOT_TTY", "tty": true})
	ttyRes, err := bt.Execute(context.Background(), "p2", ttyArgs, nil)
	if err != nil || ttyRes.IsError {
		t.Fatalf("tty mode err=%v res=%+v", err, ttyRes)
	}
	if !strings.Contains(ttyRes.Text(), "IS_TTY") {
		t.Fatalf("tty mode text = %q, want IS_TTY", ttyRes.Text())
	}

	// 2. Drive a 3-step interactive REPL via write_stdin.
	usePython := false
	if _, err := exec.LookPath("python3"); err == nil {
		usePython = true
	}

	cmd := "sh -i"
	step1, step2, step3 := "x=$((6*7))\n", "echo RESULT=$x\n", "exit 0\n"
	wantResult := "RESULT=42"
	if usePython {
		cmd = "PYTHON_BASIC_REPL=1 python3 -i"
		step1, step2, step3 = "x = 6 * 7\n", "print('RESULT=' + str(x))\n", "exit()\n"
	}

	startArgs, _ := json.Marshal(map[string]any{"command": cmd, "tty": true, "timeout": 1.0})
	startRes, err := bt.Execute(context.Background(), "s0", startArgs, nil)
	if err != nil || startRes.IsError {
		t.Fatalf("start REPL err=%v res=%+v", err, startRes)
	}
	details, ok := startRes.Details.(map[string]any)
	if !ok {
		t.Fatalf("start REPL details = %#v", startRes.Details)
	}
	sessionID, _ := details["session_id"].(string)
	if sessionID == "" {
		t.Fatalf("missing session_id in %+v (text=%q)", details, startRes.Text())
	}

	var latencies []time.Duration
	for idx, chars := range []string{step1, step2, step3} {
		t0 := time.Now()
		wArgs, _ := json.Marshal(map[string]any{"session_id": sessionID, "chars": chars, "yield_time_ms": 1000})
		wRes, wErr := ws.Execute(context.Background(), "w", wArgs, nil)
		latencies = append(latencies, time.Since(t0))
		if wErr != nil || wRes.IsError {
			t.Fatalf("step %d write_stdin err=%v res=%+v", idx+1, wErr, wRes)
		}
		if idx == 1 && !strings.Contains(wRes.Text(), wantResult) {
			t.Fatalf("step 2 text = %q, want %q", wRes.Text(), wantResult)
		}
		if idx == 2 && !strings.Contains(wRes.Text(), "exited with code 0") {
			t.Fatalf("step 3 text = %q, want clean exit 0", wRes.Text())
		}
	}
	t.Logf("EMPIRICAL_PTY_REPL: cmd=%q step_latencies=%v active_after=%d", cmd, latencies, mgr.ActiveCount())
	if mgr.ActiveCount() != 0 {
		t.Fatalf("active sessions after exit = %d, want 0", mgr.ActiveCount())
	}
}

// µPi: guards that Ctrl-C (\x03) interrupts a blocking command inside a PTY session.
func TestPTYCtrlCInterruptsRunningCommand(t *testing.T) {
	mgr := NewPTYManager()
	t.Cleanup(mgr.CloseAll)

	bt := &BashTool{CWD: t.TempDir(), PTY: mgr}
	ws := CreateWriteStdinTool(mgr)

	startArgs, _ := json.Marshal(map[string]any{
		"command": "sh -c 'trap \"echo CAUGHT_INT; exit 0\" INT; echo READY; sleep 60'",
		"tty":     true,
		"timeout": 1.0,
	})
	startRes, err := bt.Execute(context.Background(), "c0", startArgs, nil)
	if err != nil || startRes.IsError {
		t.Fatalf("start err=%v res=%+v", err, startRes)
	}
	details, _ := startRes.Details.(map[string]any)
	sessionID, _ := details["session_id"].(string)
	if sessionID == "" {
		t.Fatalf("expected running PTY session, got %+v (%q)", details, startRes.Text())
	}
	if !strings.Contains(startRes.Text(), "READY") {
		t.Fatalf("initial output = %q, want READY", startRes.Text())
	}

	wArgs, _ := json.Marshal(map[string]any{"session_id": sessionID, "chars": "\x03", "yield_time_ms": 1500})
	wRes, err := ws.Execute(context.Background(), "c1", wArgs, nil)
	if err != nil {
		t.Fatalf("ctrl-c err: %v", err)
	}
	if !strings.Contains(wRes.Text(), "CAUGHT_INT") && !strings.Contains(wRes.Text(), "exited") {
		t.Fatalf("ctrl-c output = %q, want interrupt/exit", wRes.Text())
	}
}

// µPi: guards that spawning and closing multiple PTY sessions leaks zero file descriptors.
func TestPTYNoFileDescriptorLeak(t *testing.T) {
	mgr := NewPTYManager()
	beforeFDs := countOpenFDs(t)
	bt := &BashTool{CWD: t.TempDir(), PTY: mgr}

	for i := 0; i < 5; i++ {
		args, _ := json.Marshal(map[string]any{"command": "echo ok", "tty": true})
		res, err := bt.Execute(context.Background(), "fd", args, nil)
		if err != nil || res.IsError {
			t.Fatalf("iter %d err=%v res=%+v", i, err, res)
		}
	}
	// Also spawn a long-running PTY and close via CloseAll.
	args, _ := json.Marshal(map[string]any{"command": "sleep 60", "tty": true, "timeout": 0.2})
	if _, err := bt.Execute(context.Background(), "fd-long", args, nil); err != nil {
		t.Fatal(err)
	}
	mgr.CloseAll()

	afterFDs := countOpenFDs(t)
	t.Logf("EMPIRICAL_PTY_FDS: before=%d after=%d delta=%d", beforeFDs, afterFDs, afterFDs-beforeFDs)
	if afterFDs > beforeFDs {
		t.Fatalf("leaked file descriptors: before=%d after=%d", beforeFDs, afterFDs)
	}
}

// µPi: guards PiG parity: bare &BashTool{} and CreateAllTools(dir, nil) do not expose tty or write_stdin,
// while &BashTool{PTY: mgr} exposes tty in both Schema() and ArgumentSchema().
func TestPTYSchemaParity(t *testing.T) {
	bareBash, err := (&BashTool{}).Schema().ParametersJSON()
	if err != nil {
		t.Fatal(err)
	}
	barePS, err := (&PowerShellTool{}).Schema().ParametersJSON()
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(bareBash), `"tty"`) {
		t.Fatalf("bare BashTool.Schema() unexpectedly contains tty: %s", bareBash)
	}
	if strings.Contains(string(barePS), `"tty"`) || strings.Contains(string(barePS), `"background"`) {
		t.Fatalf("PowerShellTool.Schema() unexpectedly contains tty or background: %s", barePS)
	}
	if !bytes.Contains(barePS, []byte("Seconds to wait before terminating the command")) {
		t.Fatalf("PowerShellTool.Schema() timeout description unclear: %s", barePS)
	}
	if strings.Contains(string((&BashTool{}).ArgumentSchema()), `"tty"`) {
		t.Fatalf("bare BashTool.ArgumentSchema() unexpectedly contains tty: %s", (&BashTool{}).ArgumentSchema())
	}

	ptyBash := &BashTool{PTY: NewPTYManager()}
	ptySchema, err := ptyBash.Schema().ParametersJSON()
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(ptySchema), `"tty"`) {
		t.Fatalf("PTY-enabled BashTool.Schema() missing tty: %s", ptySchema)
	}
	if !strings.Contains(string(ptyBash.ArgumentSchema()), `"tty"`) {
		t.Fatalf("PTY-enabled BashTool.ArgumentSchema() missing tty: %s", ptyBash.ArgumentSchema())
	}

	for _, tool := range CreateAllTools(t.TempDir(), nil) {
		if tool.Name() == "write_stdin" {
			t.Fatal("CreateAllTools(dir, nil) must not include write_stdin")
		}
	}
}

// µPi: guards that concurrent PTYManager.Start() calls strictly enforce maxPTYSessions (16) without TOCTOU races.
func TestPTYMaxSessionsCapConcurrent(t *testing.T) {
	mgr := NewPTYManager()
	t.Cleanup(mgr.CloseAll)

	bt := &BashTool{CWD: t.TempDir(), PTY: mgr}
	const callers = 24
	var okCount atomic.Int32
	var wg sync.WaitGroup
	startCh := make(chan struct{})

	for i := 0; i < callers; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-startCh
			args, _ := json.Marshal(map[string]any{"command": "sleep 60", "tty": true, "timeout": 0.1})
			res, err := bt.Execute(context.Background(), "cap", args, nil)
			if err == nil && !res.IsError {
				okCount.Add(1)
			}
		}(i)
	}
	close(startCh)
	wg.Wait()

	if got := int(okCount.Load()); got > maxPTYSessions {
		t.Fatalf("concurrent PTY starts succeeded = %d, want <= %d", got, maxPTYSessions)
	}
	if active := mgr.ActiveCount(); active > maxPTYSessions {
		t.Fatalf("ActiveCount = %d, want <= %d", active, maxPTYSessions)
	}
	mgr.CloseAll()
	if active := mgr.ActiveCount(); active != 0 {
		t.Fatalf("ActiveCount after CloseAll = %d, want 0", active)
	}
}

// µPi (C5 + H7): guards that when a PTY shell leader exits while a background descendant
// still holds the slave PTY open, CloseAll() kills the process group, wakes readLoop()
// immediately via O_NONBLOCK, untracks the child, and never deadlocks.
func TestPTYCloseAllWithBackgroundChildHoldingSlave(t *testing.T) {
	mgr := NewPTYManager()
	shell, err := defaultShellConfig()
	if err != nil {
		t.Fatalf("defaultShellConfig: %v", err)
	}

	pidFile := t.TempDir() + "/bg.pid"
	cmd := "sh -c 'sleep 60 & echo $! > " + pidFile + "; exit 0'"

	done := make(chan ptyStepResult, 1)
	errCh := make(chan error, 1)
	go func() {
		res, startErr := mgr.Start(context.Background(), shell, cmd, t.TempDir(), nil, 500*time.Millisecond)
		if startErr != nil {
			errCh <- startErr
			return
		}
		done <- res
	}()

	select {
	case startErr := <-errCh:
		t.Fatalf("PTY Start failed: %v", startErr)
	case res := <-done:
		if !res.Exited {
			t.Logf("session still active (id=%s), calling CloseAll", res.SessionID)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("PTY Start deadlocked when background child held slave open")
	}

	closeDone := make(chan struct{})
	go func() {
		mgr.CloseAll()
		close(closeDone)
	}()
	select {
	case <-closeDone:
	case <-time.After(3 * time.Second):
		t.Fatal("PTY CloseAll deadlocked with background child holding slave open")
	}

	// Verify active sessions and detached tracking are clean.
	if active := mgr.ActiveCount(); active != 0 {
		t.Fatalf("ActiveCount after CloseAll = %d, want 0", active)
	}
	// If background child wrote its PID, wait briefly for kernel reap/exit and ensure it was killed.
	if data, rErr := os.ReadFile(pidFile); rErr == nil {
		pidStr := strings.TrimSpace(string(data))
		if pidStr != "" {
			deadline := time.Now().Add(2 * time.Second)
			for time.Now().Before(deadline) {
				if _, sErr := os.Stat("/proc/" + pidStr); os.IsNotExist(sErr) {
					return
				}
				time.Sleep(20 * time.Millisecond)
			}
			// Also check zombie state in /proc/<pid>/stat.
			if stat, sErr := os.ReadFile("/proc/" + pidStr + "/stat"); sErr == nil {
				if strings.Contains(string(stat), ") Z ") {
					return
				}
				t.Fatalf("background PTY descendant pid %s survived CloseAll: %s", pidStr, stat)
			}
		}
	}
}
