package jobs

import (
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestManagerKillOriginSignalAndErrorAttribution(t *testing.T) {
	t.Run("Kill uses manual_kill origin and renders signal", func(t *testing.T) {
		mgr := NewManager()
		var h *JobHandle
		h = mgr.Add(JobSpec{
			Command: "sleep 60",
			Kill: func() {
				code := 143
				h.End(StatusFailed, &code, "")
			},
		}, time.Now())
		if !mgr.Kill(h.Job.ID) {
			t.Fatal("Kill returned false")
		}
		j, ok := mgr.Get(h.Job.ID)
		if !ok {
			t.Fatal("job not found")
		}
		if j.Status != StatusKilled || j.KillOrigin != KillOriginManualKill || j.Signal != "SIGTERM" {
			t.Fatalf("got status=%q origin=%q signal=%q", j.Status, j.KillOrigin, j.Signal)
		}
		report := FormatJobReport([]Job{j})
		if !strings.Contains(report, "origin: manual_kill") || !strings.Contains(report, "SIGTERM") {
			t.Fatalf("unexpected report: %q", report)
		}
	})

	t.Run("KillAll uses session_dispose and waits for async cleanup", func(t *testing.T) {
		mgr := NewManager()
		var finished atomic.Bool
		var h *JobHandle
		h = mgr.Add(JobSpec{
			Command: "async-stop",
			Kill: func() {
				go func() {
					time.Sleep(40 * time.Millisecond)
					finished.Store(true)
					code := 137
					h.End(StatusFailed, &code, "")
				}()
			},
		}, time.Now())

		mgr.KillAll()
		if !finished.Load() {
			t.Fatal("KillAll returned before async Kill cleanup completed")
		}
		j, ok := mgr.Get(h.Job.ID)
		if !ok {
			t.Fatal("job not found")
		}
		if j.Status != StatusKilled || j.KillOrigin != KillOriginSessionDispose || j.Signal != "SIGKILL" {
			t.Fatalf("got status=%q origin=%q signal=%q", j.Status, j.KillOrigin, j.Signal)
		}
	})

	t.Run("EndWithDetails preserves error without exit code", func(t *testing.T) {
		mgr := NewManager()
		h := mgr.Add(JobSpec{Command: "broken"}, time.Now())
		h.EndWithDetails(StatusFailed, nil, "", EndDetails{Error: "exec: no such file"})
		j, _ := mgr.Get(h.Job.ID)
		if j.Error != "exec: no such file" {
			t.Fatalf("Error = %q", j.Error)
		}
		report := FormatJobReport([]Job{j})
		if !strings.Contains(report, "failed (exec: no such file)") {
			t.Fatalf("unexpected report: %q", report)
		}
	})

	t.Run("KillWithOrigin returns false without mutating killing map when Kill is nil", func(t *testing.T) {
		mgr := NewManager()
		h := mgr.Add(JobSpec{Command: "unkillable"}, time.Now())
		if mgr.KillWithOrigin(h.Job.ID, KillOriginManualKill) {
			t.Fatal("expected KillWithOrigin to return false when spec.Kill is nil")
		}
		mgr.mu.Lock()
		_, hasKilling := mgr.killing[h.Job.ID]
		mgr.mu.Unlock()
		if hasKilling {
			t.Fatal("m.killing should not be mutated when spec.Kill is nil")
		}
		code := 0
		h.End(StatusDone, &code, "ok")
		j, _ := mgr.Get(h.Job.ID)
		if j.Status != StatusDone || j.KillOrigin != "" {
			t.Fatalf("job should finish normally as done, got status=%q origin=%q", j.Status, j.KillOrigin)
		}
	})

	t.Run("EndSilent marks reported atomically without listener events or waiter wakeups", func(t *testing.T) {
		mgr := NewManager()
		h := mgr.Add(JobSpec{Command: "silent"}, time.Now())
		var events atomic.Int32
		unsub := mgr.Subscribe(func(ev Event) {
			if ev.Type == "end" {
				events.Add(1)
			}
		})
		defer unsub()

		waitDone := make(chan WaitOutcome, 1)
		go func() {
			waitDone <- mgr.WaitForEnd(nil, 150*time.Millisecond)
		}()
		time.Sleep(20 * time.Millisecond)

		h.EndSilent(StatusKilled, nil, "suppressed")

		j, ok := mgr.Get(h.Job.ID)
		if !ok {
			t.Fatal("job not found")
		}
		if j.Status != StatusKilled || j.ReportedBy != ReportedMessage || j.PendingReport != "" || j.Tail != "suppressed" {
			t.Fatalf("unexpected silent job state: %+v", j)
		}
		if mgr.HasUnreported() {
			t.Fatal("expected HasUnreported()==false after EndSilent")
		}
		if got := <-waitDone; got != OutcomeTimeout {
			t.Fatalf("expected waiter to time out instead of waking on EndSilent, got %q", got)
		}
		if got := events.Load(); got != 0 {
			t.Fatalf("expected 0 end events on EndSilent, got %d", got)
		}
	})

	t.Run("SetSilent suppresses NotifyParent, SendMessage, and End", func(t *testing.T) {
		mgr := NewManager()
		var delivered atomic.Int32
		peer := mgr.Add(JobSpec{
			Kind:    KindSubagent,
			Role:    "peer",
			Deliver: func(HubMessage) error { delivered.Add(1); return nil },
		}, time.Now())
		h := mgr.Add(JobSpec{
			Kind: KindSubagent,
			Role: "worker",
		}, time.Now())

		h.NotifyParent("pre-silence pending report")
		if !mgr.HasUnreported() {
			t.Fatal("expected HasUnreported()==true before SetSilent")
		}

		h.SetSilent()
		j, _ := mgr.Get(h.Job.ID)
		if !j.silent || j.ReportedBy != ReportedMessage || j.PendingReport != "" {
			t.Fatalf("unexpected job state after SetSilent: %+v", j)
		}
		if mgr.HasUnreported() {
			t.Fatal("expected HasUnreported()==false immediately after SetSilent")
		}

		var wakeEvents atomic.Int32
		var silentEndEvents atomic.Int32
		unsub := mgr.Subscribe(func(ev Event) {
			if ev.Type == "silent_end" {
				silentEndEvents.Add(1)
			} else {
				wakeEvents.Add(1)
			}
		})
		defer unsub()

		waitDone := make(chan WaitOutcome, 1)
		go func() {
			waitDone <- mgr.WaitForEnd(nil, 150*time.Millisecond)
		}()
		time.Sleep(20 * time.Millisecond)

		h.NotifyParent("late summary")
		if _, err := mgr.SendMessage(h.Job.ID, RootAgentID, "late root msg"); err != nil {
			t.Fatalf("SendMessage to root returned unexpected error: %v", err)
		}
		if _, err := mgr.SendMessage(h.Job.ID, peer.Job.ID, "late peer msg"); err != nil {
			t.Fatalf("SendMessage to peer returned unexpected error: %v", err)
		}
		h.End(StatusDone, nil, "late end")

		j, _ = mgr.Get(h.Job.ID)
		if j.ReportedBy != ReportedMessage || j.PendingReport != "" {
			t.Fatalf("silenced job mutated after NotifyParent/SendMessage/End: %+v", j)
		}
		pj, _ := mgr.Get(peer.Job.ID)
		if len(pj.PendingAddressed) != 0 {
			t.Fatalf("expected no PendingAddressed on peer from silenced sender, got %+v", pj.PendingAddressed)
		}
		if msgs := mgr.Messages(h.Job.ID); len(msgs) != 0 {
			t.Fatalf("expected 0 recorded messages from silenced sender, got %+v", msgs)
		}
		if got := delivered.Load(); got != 0 {
			t.Fatalf("expected 0 peer deliveries from silenced sender, got %d", got)
		}
		if mgr.HasUnreported() {
			t.Fatal("expected HasUnreported()==false after SetSilent + late notifications")
		}
		if got := <-waitDone; got != OutcomeTimeout {
			t.Fatalf("expected waiter to time out after SetSilent, got %q", got)
		}
		if got := wakeEvents.Load(); got != 0 {
			t.Fatalf("expected 0 wake listener events after SetSilent, got %d", got)
		}
		if got := silentEndEvents.Load(); got != 1 {
			t.Fatalf("expected 1 silent_end UI-refresh event after SetSilent+End, got %d", got)
		}
	})
}
