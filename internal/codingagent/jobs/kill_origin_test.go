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
}
