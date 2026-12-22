package subprocess

import (
	"context"
	"os/exec"
	"sync/atomic"
	"testing"
	"time"
)

type stubChildSession struct {
	ChildSession
	disposed atomic.Bool
	closed   atomic.Bool
}

func (s *stubChildSession) Dispose() { s.disposed.Store(true) }
func (s *stubChildSession) Close()   { s.closed.Store(true) }

// µPi (H13): TerminateHostProcesses must kill lingering and retiring generations and dispose childSessions.
func TestTerminateProcessesIncludesLingeringRetiringAndChildSessions(t *testing.T) {
	h := NewHost(t.TempDir())
	defer h.removeSockRuntimeDir()

	startSleep := func() (*managedExt, <-chan struct{}) {
		cmd := exec.Command("sleep", "60")
		if err := cmd.Start(); err != nil {
			t.Fatalf("start sleep: %v", err)
		}
		exited := make(chan struct{})
		go func() {
			_ = cmd.Wait()
			close(exited)
		}()
		me := &managedExt{
			proc:     cmd.Process,
			exitedCh: exited,
		}
		return me, exited
	}

	lingering, lingeringExited := startSleep()
	retiring, retiringExited := startSleep()
	child := &stubChildSession{}

	h.mu.Lock()
	h.lingering = map[*managedExt]struct{}{lingering: {}}
	h.retiring = map[*managedExt]struct{}{retiring: {}}
	h.mu.Unlock()

	conn := &Conn{}
	h.childSessions.mu.Lock()
	h.childSessions.conns = map[*Conn]*connChildSessions{
		conn: {sessions: map[string]*childSessionEntry{
			"c1": {
				conn:        conn,
				session:     child,
				unsubscribe: func() {},
			},
		}},
	}
	h.childSessions.mu.Unlock()

	h.TerminateProcesses()

	select {
	case <-lingeringExited:
	case <-time.After(3 * time.Second):
		t.Fatal("lingering process survived TerminateProcesses")
	}
	select {
	case <-retiringExited:
	case <-time.After(3 * time.Second):
		t.Fatal("retiring process survived TerminateProcesses")
	}
	if !child.disposed.Load() || !child.closed.Load() {
		t.Fatalf("child session disposed=%v closed=%v, want true/true", child.disposed.Load(), child.closed.Load())
	}
}

// µPi (M2.4): awaitClosedProcess must wake promptly on recoveryContext cancellation
// and kill the process group via killProcess() instead of stalling for defaultHeartbeatTimeout.
func TestAwaitClosedProcessCancelsOnRecoveryContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	h := &Host{recoveryContext: ctx}

	cmd := exec.Command("sleep", "60")
	if err := cmd.Start(); err != nil {
		t.Fatalf("start sleep: %v", err)
	}
	exited := make(chan struct{})
	go func() {
		_ = cmd.Wait()
		close(exited)
	}()
	me := &managedExt{
		proc:     cmd.Process,
		exitedCh: exited,
	}

	done := make(chan struct{})
	start := time.Now()
	go func() {
		h.awaitClosedProcess(me)
		close(done)
	}()
	time.Sleep(50 * time.Millisecond)
	cancel()

	select {
	case <-done:
		if elapsed := time.Since(start); elapsed > 2*time.Second {
			t.Fatalf("awaitClosedProcess took %v after recovery cancel (expected prompt shutdown)", elapsed)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("awaitClosedProcess stalled despite recoveryContext cancellation")
	}
}
