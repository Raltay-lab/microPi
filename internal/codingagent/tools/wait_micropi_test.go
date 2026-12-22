package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"os/exec"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MichaelKinsy/PiG/internal/codingagent/jobs"
)

// µPi: guards that WaitTool uses WaitAndTakeUnreported atomically so JobReporter never steals job completions.
func TestWaitToolAtomicAgainstJobReporterRace(t *testing.T) {
	t.Run("single_job_stress", func(t *testing.T) {
		mgr := jobs.NewManager()
		var stolen atomic.Int32
		rep := jobs.NewJobReporter(mgr, func(ended []jobs.Job) {
			stolen.Add(int32(len(ended)))
		})
		defer rep.Dispose()

		wt := CreateWaitTool(&WaitToolOptions{BackgroundJobs: mgr})
		code := 0
		for i := 0; i < 60; i++ {
			h := mgr.Add(jobs.JobSpec{Command: "fast"}, time.Now())
			done := make(chan struct{})
			var resText string
			var resErr error
			go func() {
				res, err := wt.Execute(context.Background(), "w", json.RawMessage(`{}`), nil)
				resErr = err
				resText = res.Text()
				close(done)
			}()
			for !mgr.HasWaiters() {
				runtime.Gosched()
			}
			h.End(jobs.StatusDone, &code, "ok")
			<-done
			if resErr != nil {
				t.Fatalf("iter %d: WaitTool err: %v", i, resErr)
			}
			if !strings.Contains(resText, h.Job.ID) {
				t.Fatalf("iter %d: WaitTool result = %q, want job %s", i, resText, h.Job.ID)
			}
			got, ok := mgr.Get(h.Job.ID)
			if !ok || got.ReportedBy != jobs.ReportedWait {
				t.Fatalf("iter %d: job %s ReportedBy = %q, want %q", i, h.Job.ID, got.ReportedBy, jobs.ReportedWait)
			}
		}
		if s := stolen.Load(); s != 0 {
			t.Fatalf("JobReporter stole %d completions from WaitTool", s)
		}
	})

	t.Run("two_job_settle_batch", func(t *testing.T) {
		mgr := jobs.NewManager()
		var stolen atomic.Int32
		rep := jobs.NewJobReporter(mgr, func(ended []jobs.Job) {
			stolen.Add(int32(len(ended)))
		})
		defer rep.Dispose()

		wt := CreateWaitTool(&WaitToolOptions{BackgroundJobs: mgr})
		j1 := mgr.Add(jobs.JobSpec{Command: "first"}, time.Now())
		j2 := mgr.Add(jobs.JobSpec{Command: "second"}, time.Now())

		done := make(chan string, 1)
		go func() {
			res, err := wt.Execute(context.Background(), "w", json.RawMessage(`{}`), nil)
			if err != nil {
				done <- "ERR:" + err.Error()
				return
			}
			done <- res.Text()
		}()
		for !mgr.HasWaiters() {
			runtime.Gosched()
		}
		code := 0
		j1.End(jobs.StatusDone, &code, "one")
		time.Sleep(25 * time.Millisecond)
		j2.End(jobs.StatusDone, &code, "two")

		text := <-done
		if !strings.Contains(text, j1.Job.ID) || !strings.Contains(text, j2.Job.ID) {
			t.Fatalf("WaitTool batch text = %q, want both %s and %s", text, j1.Job.ID, j2.Job.ID)
		}
		if s := stolen.Load(); s != 0 {
			t.Fatalf("JobReporter stole %d completions during settle window", s)
		}
	})
}

// µPi: guards WaitTool outcome branches (abort, wake, timeout ladder progression, already-ended, and no-running).
func TestWaitToolOutcomesAndLadder(t *testing.T) {
	origLadder := WaitLadder
	t.Cleanup(func() { WaitLadder = origLadder })
	WaitLadder = [3]time.Duration{40 * time.Millisecond, 60 * time.Millisecond, 80 * time.Millisecond}

	t.Run("aborted", func(t *testing.T) {
		mgr := jobs.NewManager()
		_ = mgr.Add(jobs.JobSpec{Command: "long"}, time.Now())
		wt := CreateWaitTool(&WaitToolOptions{BackgroundJobs: mgr})

		ctx, cancel := context.WithCancel(context.Background())
		errCh := make(chan error, 1)
		go func() {
			_, err := wt.Execute(ctx, "w", json.RawMessage(`{}`), nil)
			errCh <- err
		}()
		for !mgr.HasWaiters() {
			runtime.Gosched()
		}
		cancel()
		if err := <-errCh; err == nil || err.Error() != "Wait aborted" {
			t.Fatalf("abort err = %v, want Wait aborted", err)
		}
	})

	t.Run("woken", func(t *testing.T) {
		mgr := jobs.NewManager()
		_ = mgr.Add(jobs.JobSpec{Command: "long"}, time.Now())
		wt := CreateWaitTool(&WaitToolOptions{BackgroundJobs: mgr})

		resCh := make(chan string, 1)
		go func() {
			res, err := wt.Execute(context.Background(), "w", json.RawMessage(`{}`), nil)
			if err != nil {
				resCh <- "ERR:" + err.Error()
				return
			}
			resCh <- res.Text()
		}()
		for !mgr.HasWaiters() {
			runtime.Gosched()
		}
		mgr.Wake()
		if got := <-resCh; got != "Wait ended for an incoming message (user input or an agent message)." {
			t.Fatalf("woken text = %q", got)
		}
	})

	t.Run("timeout_advances_ladder", func(t *testing.T) {
		mgr := jobs.NewManager()
		_ = mgr.Add(jobs.JobSpec{Command: "long"}, time.Now())
		wt := CreateWaitTool(&WaitToolOptions{BackgroundJobs: mgr})

		res1, err := wt.Execute(context.Background(), "w1", json.RawMessage(`{}`), nil)
		if err != nil {
			t.Fatalf("rung 0 err: %v", err)
		}
		if !strings.Contains(res1.Text(), "No background job ended within") || strings.Contains(res1.Text(), "back-to-back waits") {
			t.Fatalf("rung 0 text = %q", res1.Text())
		}

		res2, err := wt.Execute(context.Background(), "w2", json.RawMessage(`{}`), nil)
		if err != nil {
			t.Fatalf("rung 1 err: %v", err)
		}
		if !strings.Contains(res2.Text(), "back-to-back waits") {
			t.Fatalf("rung 1 text = %q, want back-to-back advice", res2.Text())
		}
	})

	t.Run("already_ended_and_no_running", func(t *testing.T) {
		mgr := jobs.NewManager()
		wt := CreateWaitTool(&WaitToolOptions{BackgroundJobs: mgr})

		resEmpty, err := wt.Execute(context.Background(), "w0", json.RawMessage(`{}`), nil)
		if err != nil || !strings.Contains(resEmpty.Text(), "Nothing to wait for") {
			t.Fatalf("empty wait = (%q, %v)", resEmpty.Text(), err)
		}

		h := mgr.Add(jobs.JobSpec{Command: "done"}, time.Now())
		code := 0
		h.End(jobs.StatusDone, &code, "finished")

		res, err := wt.Execute(context.Background(), "w1", json.RawMessage(`{}`), nil)
		if err != nil || !strings.Contains(res.Text(), h.Job.ID) {
			t.Fatalf("pre-ended wait = (%q, %v)", res.Text(), err)
		}
	})
}

// µPi: guards that sleepUntilJobEnds uses WaitAndTakeUnreported atomically against JobReporter.
func TestSleepUntilJobEndsAtomicAgainstJobReporterRace(t *testing.T) {
	mgr := jobs.NewManager()
	var stolen atomic.Int32
	rep := jobs.NewJobReporter(mgr, func(ended []jobs.Job) {
		stolen.Add(int32(len(ended)))
	})
	defer rep.Dispose()

	code := 0
	for i := 0; i < 60; i++ {
		h := mgr.Add(jobs.JobSpec{Command: "fast-bg"}, time.Now())
		var wg sync.WaitGroup
		var note string
		var err error
		wg.Add(1)
		go func() {
			defer wg.Done()
			note, err = sleepUntilJobEnds(context.Background(), mgr, "", 5)
		}()
		for !mgr.HasWaiters() {
			runtime.Gosched()
		}
		h.End(jobs.StatusDone, &code, "done")
		wg.Wait()
		if err != nil {
			t.Fatalf("iter %d: sleepUntilJobEnds err: %v", i, err)
		}
		if !strings.Contains(note, h.Job.ID) {
			t.Fatalf("iter %d: note = %q, want job %s", i, note, h.Job.ID)
		}
		got, ok := mgr.Get(h.Job.ID)
		if !ok || got.ReportedBy != jobs.ReportedBash {
			t.Fatalf("iter %d: job %s ReportedBy = %q, want %q", i, h.Job.ID, got.ReportedBy, jobs.ReportedBash)
		}
	}
	if s := stolen.Load(); s != 0 {
		t.Fatalf("JobReporter stole %d completions from sleepUntilJobEnds", s)
	}

	// Timeout returns empty note, nil error.
	_ = mgr.Add(jobs.JobSpec{Command: "slow"}, time.Now())
	note, err := sleepUntilJobEnds(context.Background(), mgr, "", 0.04)
	if err != nil || note != "" {
		t.Fatalf("timeout sleepUntilJobEnds = (%q, %v), want (\"\", nil)", note, err)
	}

	// Aborted returns "Command aborted".
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := sleepUntilJobEnds(ctx, mgr, "", 5); err == nil || err.Error() != "Command aborted" {
		t.Fatalf("aborted sleepUntilJobEnds err = %v, want Command aborted", err)
	}
}

// µPi: guards that concurrent WaitTool waiters (and WaitTool racing sleepUntilJobEnds) never report a spurious
// timeout or advance WaitLadder when another waiter claims the ended job first.
func TestWaitToolConcurrentWaitersNoSpuriousTimeout(t *testing.T) {
	origLadder := WaitLadder
	t.Cleanup(func() { WaitLadder = origLadder })
	WaitLadder = [3]time.Duration{5 * time.Second, 10 * time.Second, 15 * time.Second}

	t.Run("two_waiters_single_job", func(t *testing.T) {
		mgr := jobs.NewManager()
		h := mgr.Add(jobs.JobSpec{Command: "single"}, time.Now())
		wt := CreateWaitTool(&WaitToolOptions{BackgroundJobs: mgr})

		type resPair struct {
			text string
			err  error
		}
		ch := make(chan resPair, 2)
		start := time.Now()
		for i := 0; i < 2; i++ {
			go func() {
				res, err := wt.Execute(context.Background(), "w", json.RawMessage(`{}`), nil)
				ch <- resPair{text: res.Text(), err: err}
			}()
		}
		for !mgr.HasWaiters() {
			runtime.Gosched()
		}
		time.Sleep(30 * time.Millisecond)
		code := 0
		h.End(jobs.StatusDone, &code, "done")

		r1, r2 := <-ch, <-ch
		elapsed := time.Since(start)
		if elapsed > 2*time.Second {
			t.Fatalf("concurrent WaitTool calls took %v, want prompt return (<2s)", elapsed)
		}
		if r1.err != nil || r2.err != nil {
			t.Fatalf("unexpected errors: r1=%v r2=%v", r1.err, r2.err)
		}
		gotReport := 0
		gotNothing := 0
		for _, r := range []resPair{r1, r2} {
			if strings.Contains(r.text, "No background job ended within") {
				t.Fatalf("loser reported spurious timeout: %q", r.text)
			}
			if strings.Contains(r.text, h.Job.ID) {
				gotReport++
			}
			if strings.Contains(r.text, "Nothing to wait for: none of your background jobs is running.") {
				gotNothing++
			}
		}
		if gotReport != 1 || gotNothing != 1 {
			t.Fatalf("expected 1 job report and 1 no-running result, got r1=%q r2=%q", r1.text, r2.text)
		}
		wt.mu.Lock()
		idle := wt.idle
		wt.mu.Unlock()
		if idle != nil {
			t.Fatalf("WaitTool advanced WaitLadder (t.idle=%+v) after concurrent waiter claimed job", idle)
		}
	})

	t.Run("two_waiters_two_staggered_jobs", func(t *testing.T) {
		mgr := jobs.NewManager()
		j1 := mgr.Add(jobs.JobSpec{Command: "first"}, time.Now())
		j2 := mgr.Add(jobs.JobSpec{Command: "second"}, time.Now())
		wt := CreateWaitTool(&WaitToolOptions{BackgroundJobs: mgr})

		type resPair struct {
			text string
			err  error
		}
		ch := make(chan resPair, 2)
		for i := 0; i < 2; i++ {
			go func() {
				res, err := wt.Execute(context.Background(), "w", json.RawMessage(`{}`), nil)
				ch <- resPair{text: res.Text(), err: err}
			}()
		}
		for !mgr.HasWaiters() {
			runtime.Gosched()
		}
		time.Sleep(30 * time.Millisecond)
		code := 0
		j1.End(jobs.StatusDone, &code, "one")
		// Wait past settle window so waiter 1 finishes with j1 while waiter 2 re-enters waiting for j2.
		time.Sleep(250 * time.Millisecond)
		j2.End(jobs.StatusDone, &code, "two")

		r1, r2 := <-ch, <-ch
		if r1.err != nil || r2.err != nil {
			t.Fatalf("unexpected errors: r1=%v r2=%v", r1.err, r2.err)
		}
		combined := r1.text + "\n" + r2.text
		if !strings.Contains(combined, j1.Job.ID) || !strings.Contains(combined, j2.Job.ID) {
			t.Fatalf("expected both %s and %s reported across waiters, got r1=%q r2=%q", j1.Job.ID, j2.Job.ID, r1.text, r2.text)
		}
		if strings.Contains(combined, "No background job ended within") {
			t.Fatalf("spurious timeout in two-job wait: r1=%q r2=%q", r1.text, r2.text)
		}
		wt.mu.Lock()
		idle := wt.idle
		wt.mu.Unlock()
		if idle != nil {
			t.Fatalf("WaitTool advanced WaitLadder (t.idle=%+v) while jobs completed", idle)
		}
	})

	t.Run("wait_tool_vs_sleep_until_job_ends", func(t *testing.T) {
		mgr := jobs.NewManager()
		h := mgr.Add(jobs.JobSpec{Command: "raced"}, time.Now())
		wt := CreateWaitTool(&WaitToolOptions{BackgroundJobs: mgr})

		waitCh := make(chan string, 1)
		sleepCh := make(chan string, 1)
		go func() {
			res, err := wt.Execute(context.Background(), "w", json.RawMessage(`{}`), nil)
			if err != nil {
				waitCh <- "ERR:" + err.Error()
				return
			}
			waitCh <- res.Text()
		}()
		go func() {
			note, err := sleepUntilJobEnds(context.Background(), mgr, "", 5)
			if err != nil {
				sleepCh <- "ERR:" + err.Error()
				return
			}
			sleepCh <- note
		}()
		for !mgr.HasWaiters() {
			runtime.Gosched()
		}
		time.Sleep(30 * time.Millisecond)
		code := 0
		h.End(jobs.StatusDone, &code, "done")

		wText, sText := <-waitCh, <-sleepCh
		if strings.Contains(wText, "No background job ended within") {
			t.Fatalf("WaitTool reported spurious timeout when racing sleepUntilJobEnds: %q", wText)
		}
		if !strings.Contains(wText, h.Job.ID) && !strings.Contains(sText, h.Job.ID) {
			t.Fatalf("neither waiter claimed %s: wait=%q sleep=%q", h.Job.ID, wText, sText)
		}
		wt.mu.Lock()
		idle := wt.idle
		wt.mu.Unlock()
		if idle != nil {
			t.Fatalf("WaitTool advanced WaitLadder (t.idle=%+v)", idle)
		}
	})
}

// µPi: guards against the F16-1 WaitTool.Execute TOCTOU hang between len(mgr.Running()) == 0
// and WaitAndTakeUnreported registering its waiter when parallel WaitTool callers race with
// zero sleep before job completion.
func TestWaitToolParallelTOCTOUNoSleepStress(t *testing.T) {
	origLadder := WaitLadder
	t.Cleanup(func() { WaitLadder = origLadder })
	WaitLadder = [3]time.Duration{1 * time.Second, 2 * time.Second, 3 * time.Second}

	for i := 0; i < 100; i++ {
		mgr := jobs.NewManager()
		h := mgr.Add(jobs.JobSpec{Command: fmt.Sprintf("job-%d", i)}, time.Now())
		wt := CreateWaitTool(&WaitToolOptions{BackgroundJobs: mgr})

		type resPair struct {
			text string
			err  error
		}
		results := make([]resPair, 4)
		var wg sync.WaitGroup
		roundStart := time.Now()
		for g := 0; g < 4; g++ {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				res, err := wt.Execute(context.Background(), "w", json.RawMessage(`{}`), nil)
				results[idx] = resPair{text: res.Text(), err: err}
			}(g)
		}
		for !mgr.HasWaiters() {
			runtime.Gosched()
		}
		code := 0
		h.End(jobs.StatusDone, &code, "done")
		wg.Wait()
		elapsed := time.Since(roundStart)

		if elapsed >= 500*time.Millisecond {
			t.Fatalf("round %d took %v (>= 500ms); possible TOCTOU hang", i, elapsed)
		}
		gotReport := 0
		gotNothing := 0
		for idx, r := range results {
			if r.err != nil {
				t.Fatalf("round %d caller %d err: %v", i, idx, r.err)
			}
			if strings.Contains(r.text, "No background job ended within") {
				t.Fatalf("round %d caller %d spurious timeout: %q", i, idx, r.text)
			}
			if strings.Contains(r.text, h.Job.ID) {
				gotReport++
			}
			if strings.Contains(r.text, "Nothing to wait for: none of your background jobs is running.") {
				gotNothing++
			}
		}
		if gotReport != 1 || gotNothing != 3 {
			t.Fatalf("round %d: gotReport=%d gotNothing=%d, want 1 and 3 (results=%+v)", i, gotReport, gotNothing, results)
		}
		wt.mu.Lock()
		idle := wt.idle
		wt.mu.Unlock()
		if idle != nil {
			t.Fatalf("round %d: WaitTool mutated t.idle=%+v after parallel completion", i, idle)
		}
	}
}

// µPi: guards that WaitTool returns formatNoRunning promptly without advancing WaitLadder when
// a concurrent JobReporter / ReportedMessage consumer claims the last job in the TOCTOU window.
func TestWaitToolRaceWithJobReporterTakeUnreportedNoSleep(t *testing.T) {
	origLadder := WaitLadder
	t.Cleanup(func() { WaitLadder = origLadder })
	WaitLadder = [3]time.Duration{1 * time.Second, 2 * time.Second, 3 * time.Second}

	for i := 0; i < 100; i++ {
		mgr := jobs.NewManager()
		h := mgr.Add(jobs.JobSpec{Command: fmt.Sprintf("msg-job-%d", i)}, time.Now())
		wt := CreateWaitTool(&WaitToolOptions{BackgroundJobs: mgr})

		type resPair struct {
			text string
			err  error
		}
		results := make([]resPair, 2)
		var wg sync.WaitGroup
		var reporterClaimed atomic.Bool
		roundStart := time.Now()

		for g := 0; g < 2; g++ {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				res, err := wt.Execute(context.Background(), "w", json.RawMessage(`{}`), nil)
				results[idx] = resPair{text: res.Text(), err: err}
			}(g)
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			code := 0
			h.End(jobs.StatusDone, &code, "done")
			if claimed := mgr.TakeUnreported(jobs.ReportedMessage); len(claimed) > 0 {
				reporterClaimed.Store(true)
			}
		}()
		wg.Wait()
		elapsed := time.Since(roundStart)

		if elapsed >= 500*time.Millisecond {
			t.Fatalf("round %d took %v (>= 500ms); possible TOCTOU hang against ReportedMessage", i, elapsed)
		}
		waitReports := 0
		for idx, r := range results {
			if r.err != nil {
				t.Fatalf("round %d caller %d err: %v", i, idx, r.err)
			}
			if strings.Contains(r.text, "No background job ended within") {
				t.Fatalf("round %d caller %d spurious timeout: %q", i, idx, r.text)
			}
			if strings.Contains(r.text, "Nothing to wait for: none of your background jobs is running.") {
				if reporterClaimed.Load() && !strings.Contains(r.text, "came as its own message just now") {
					t.Fatalf("round %d caller %d missing ReportedMessage notice: %q", i, idx, r.text)
				}
				continue
			}
			if strings.Contains(r.text, h.Job.ID) {
				waitReports++
				continue
			}
			t.Fatalf("round %d caller %d unexpected text: %q", i, idx, r.text)
		}
		totalClaimed := waitReports
		if reporterClaimed.Load() {
			totalClaimed++
		}
		if totalClaimed != 1 {
			t.Fatalf("round %d: totalClaimed=%d (waitReports=%d reporterClaimed=%v), want 1", i, totalClaimed, waitReports, reporterClaimed.Load())
		}
		wt.mu.Lock()
		idle := wt.idle
		wt.mu.Unlock()
		if idle != nil {
			t.Fatalf("round %d: WaitTool mutated t.idle=%+v", i, idle)
		}
	}
}

// µPi: guards that subagent Update(StatusIdle) followed by NotifyParent delivers the turn report
// without premature cancellation, while parallel WaitTool callers racing on NotifyParent still exit promptly.
// µPi: 'Hardened wait' N4: root's own join excludes subagent-kind jobs (root-launched subagents
// carry ParentID ""), so root watches a subagent by passing its job ID via on.
func TestWaitToolSubagentIdleNotifyParent(t *testing.T) {
	origLadder := WaitLadder
	t.Cleanup(func() { WaitLadder = origLadder })
	WaitLadder = [3]time.Duration{1 * time.Second, 2 * time.Second, 3 * time.Second}

	t.Run("single_waiter_receives_notify_parent", func(t *testing.T) {
		mgr := jobs.NewManager()
		h := mgr.Add(jobs.JobSpec{
			Kind:    jobs.KindSubagent,
			Role:    "research",
			Command: "analyze",
		}, time.Now())
		wt := CreateWaitTool(&WaitToolOptions{BackgroundJobs: mgr})
		onParams := json.RawMessage(fmt.Sprintf(`{"on":[%q]}`, h.Job.ID))

		type resPair struct {
			text string
			err  error
		}
		ch := make(chan resPair, 1)
		go func() {
			res, err := wt.Execute(context.Background(), "w", onParams, nil)
			ch <- resPair{text: res.Text(), err: err}
		}()
		for !mgr.HasWaiters() {
			runtime.Gosched()
		}
		// Mirror coding/subagents/manager.go: Update(StatusIdle) runs before NotifyParent.
		h.Update(func(j *jobs.Job) { j.Status = jobs.StatusIdle })
		time.Sleep(15 * time.Millisecond)
		h.NotifyParent("analysis complete")

		got := <-ch
		if got.err != nil {
			t.Fatalf("WaitTool err: %v", got.err)
		}
		if !strings.Contains(got.text, "analysis complete") {
			t.Fatalf("WaitTool text = %q, want subagent NotifyParent report", got.text)
		}
	})

	t.Run("parallel_waiters_subagent_notify_parent_no_sleep", func(t *testing.T) {
		for i := 0; i < 50; i++ {
			mgr := jobs.NewManager()
			h := mgr.Add(jobs.JobSpec{
				Kind:    jobs.KindSubagent,
				Role:    "research",
				Command: fmt.Sprintf("sub-%d", i),
			}, time.Now())
			wt := CreateWaitTool(&WaitToolOptions{BackgroundJobs: mgr})

			type resPair struct {
				text string
				err  error
			}
			results := make([]resPair, 4)
			var wg sync.WaitGroup
			roundStart := time.Now()
			onParams := json.RawMessage(fmt.Sprintf(`{"on":[%q]}`, h.Job.ID))
			for g := 0; g < 4; g++ {
				wg.Add(1)
				go func(idx int) {
					defer wg.Done()
					res, err := wt.Execute(context.Background(), "w", onParams, nil)
					results[idx] = resPair{text: res.Text(), err: err}
				}(g)
			}
			for !mgr.HasWaiters() {
				runtime.Gosched()
			}
			h.Update(func(j *jobs.Job) { j.Status = jobs.StatusIdle })
			h.NotifyParent("turn done")
			wg.Wait()
			elapsed := time.Since(roundStart)

			if elapsed >= 500*time.Millisecond {
				t.Fatalf("round %d took %v (>= 500ms); possible subagent TOCTOU hang", i, elapsed)
			}
			gotReport := 0
			gotNothing := 0
			for idx, r := range results {
				if r.err != nil {
					t.Fatalf("round %d caller %d err: %v", i, idx, r.err)
				}
				if strings.Contains(r.text, "No background job ended within") {
					t.Fatalf("round %d caller %d spurious timeout: %q", i, idx, r.text)
				}
				if strings.Contains(r.text, "turn done") {
					gotReport++
				}
				if strings.Contains(r.text, "Nothing to wait for: none of your background jobs is running.") {
					gotNothing++
				}
			}
			if gotReport != 1 || gotNothing != 3 {
				t.Fatalf("round %d: gotReport=%d gotNothing=%d, want 1 and 3 (results=%+v)", i, gotReport, gotNothing, results)
			}
			wt.mu.Lock()
			idle := wt.idle
			wt.mu.Unlock()
			if idle != nil {
				t.Fatalf("round %d: WaitTool mutated t.idle=%+v", i, idle)
			}
		}
	})
}

// µPi: guards that caller context cancellation returns "Wait aborted" cleanly even when the
// internal TOCTOU watcher goroutine is active (both before and after an unrelated job ends).
func TestWaitToolCallerContextCancelWithWatcherActive(t *testing.T) {
	origLadder := WaitLadder
	t.Cleanup(func() { WaitLadder = origLadder })
	WaitLadder = [3]time.Duration{5 * time.Second, 10 * time.Second, 15 * time.Second}

	t.Run("cancel_while_watcher_active", func(t *testing.T) {
		mgr := jobs.NewManager()
		_ = mgr.Add(jobs.JobSpec{Command: "long-job"}, time.Now())
		wt := CreateWaitTool(&WaitToolOptions{BackgroundJobs: mgr})

		ctx, cancel := context.WithCancel(context.Background())
		errCh := make(chan error, 1)
		start := time.Now()
		go func() {
			_, err := wt.Execute(ctx, "w", json.RawMessage(`{}`), nil)
			errCh <- err
		}()
		for !mgr.HasWaiters() {
			runtime.Gosched()
		}
		cancel()
		err := <-errCh
		if err == nil || err.Error() != "Wait aborted" {
			t.Fatalf("err = %v, want Wait aborted", err)
		}
		if time.Since(start) >= 500*time.Millisecond {
			t.Fatalf("cancel took %v, want prompt return", time.Since(start))
		}
		wt.mu.Lock()
		idle := wt.idle
		wt.mu.Unlock()
		if idle != nil {
			t.Fatalf("WaitTool mutated t.idle=%+v on caller abort", idle)
		}
	})

	t.Run("cancel_after_sawEnd_with_second_job_running", func(t *testing.T) {
		mgr := jobs.NewManager()
		j1 := mgr.Add(jobs.JobSpec{Command: "first"}, time.Now())
		_ = mgr.Add(jobs.JobSpec{Command: "second"}, time.Now())
		wt := CreateWaitTool(&WaitToolOptions{BackgroundJobs: mgr})

		ctx, cancel := context.WithCancel(context.Background())
		errCh := make(chan error, 1)
		go func() {
			_, err := wt.Execute(ctx, "w", json.RawMessage(`{}`), nil)
			errCh <- err
		}()
		for !mgr.HasWaiters() {
			runtime.Gosched()
		}
		code := 0
		j1.End(jobs.StatusDone, &code, "one")
		// Claim j1 immediately so only j2 keeps WaitTool waiting with watcher woken once by sawEnd.
		_ = mgr.TakeUnreported(jobs.ReportedMessage)
		time.Sleep(20 * time.Millisecond)

		start := time.Now()
		cancel()
		err := <-errCh
		if err == nil || err.Error() != "Wait aborted" {
			t.Fatalf("err = %v, want Wait aborted", err)
		}
		if time.Since(start) >= 500*time.Millisecond {
			t.Fatalf("cancel took %v, want prompt return", time.Since(start))
		}
	})
}

// µPi: guards that WaitTool keeps waiting when another job is still running or starts right as
// an earlier job ends and is claimed elsewhere, including across WaitAndTakeUnreported loop re-entry.
func TestWaitToolNewJobStartingDuringWait(t *testing.T) {
	origLadder := WaitLadder
	t.Cleanup(func() { WaitLadder = origLadder })
	WaitLadder = [3]time.Duration{5 * time.Second, 10 * time.Second, 15 * time.Second}

	t.Run("job1_claimed_while_job2_continues_past_settle", func(t *testing.T) {
		mgr := jobs.NewManager()
		j1 := mgr.Add(jobs.JobSpec{Command: "first"}, time.Now())
		j2 := mgr.Add(jobs.JobSpec{Command: "second"}, time.Now())
		wt := CreateWaitTool(&WaitToolOptions{BackgroundJobs: mgr})

		type resPair struct {
			text string
			err  error
		}
		doneCh := make(chan resPair, 1)
		go func() {
			res, err := wt.Execute(context.Background(), "w", json.RawMessage(`{}`), nil)
			doneCh <- resPair{text: res.Text(), err: err}
		}()
		for !mgr.HasWaiters() {
			runtime.Gosched()
		}
		code := 0
		j1.End(jobs.StatusDone, &code, "one")
		_ = mgr.TakeUnreported(jobs.ReportedMessage)

		// Wait past JobSettleWindow (1.5s) so WaitTool must re-enter its wait loop for j2
		// and must NOT spuriously exit with "Nothing to wait for".
		select {
		case got := <-doneCh:
			t.Fatalf("WaitTool exited prematurely while %s was still running: (%q, %v)", j2.Job.ID, got.text, got.err)
		case <-time.After(jobs.JobSettleWindow + 150*time.Millisecond):
		}

		j2EndAt := time.Now()
		j2.End(jobs.StatusDone, &code, "two")
		got := <-doneCh
		if got.err != nil {
			t.Fatalf("WaitTool err: %v", got.err)
		}
		if time.Since(j2EndAt) >= 500*time.Millisecond {
			t.Fatalf("WaitTool returned %v after j2 ended, want prompt return", time.Since(j2EndAt))
		}
		if !strings.Contains(got.text, j2.Job.ID) {
			t.Fatalf("WaitTool text = %q, want report for %s", got.text, j2.Job.ID)
		}
		wt.mu.Lock()
		idle := wt.idle
		wt.mu.Unlock()
		if idle != nil {
			t.Fatalf("WaitTool mutated t.idle=%+v after reporting %s", idle, j2.Job.ID)
		}
	})

	t.Run("job2_starts_right_as_job1_ends_stress", func(t *testing.T) {
		for i := 0; i < 40; i++ {
			mgr := jobs.NewManager()
			j1 := mgr.Add(jobs.JobSpec{Command: fmt.Sprintf("first-%d", i)}, time.Now())
			wt := CreateWaitTool(&WaitToolOptions{BackgroundJobs: mgr})

			type resPair struct {
				text string
				err  error
			}
			doneCh := make(chan resPair, 1)
			go func() {
				res, err := wt.Execute(context.Background(), "w", json.RawMessage(`{}`), nil)
				doneCh <- resPair{text: res.Text(), err: err}
			}()
			for !mgr.HasWaiters() {
				runtime.Gosched()
			}
			// Start j2 concurrently with ending and claiming j1 so WaitTool never observes
			// a spurious no-running state while j2 is active.
			j2 := mgr.Add(jobs.JobSpec{Command: fmt.Sprintf("second-%d", i)}, time.Now())
			code := 0
			j1.End(jobs.StatusDone, &code, "one")
			_ = mgr.TakeUnreported(jobs.ReportedMessage)

			select {
			case got := <-doneCh:
				t.Fatalf("round %d: WaitTool exited prematurely while %s was still running: (%q, %v)", i, j2.Job.ID, got.text, got.err)
			case <-time.After(15 * time.Millisecond):
			}

			j2.End(jobs.StatusDone, &code, "two")
			got := <-doneCh
			if got.err != nil {
				t.Fatalf("round %d: WaitTool err: %v", i, got.err)
			}
			if strings.Contains(got.text, "No background job ended within") || strings.Contains(got.text, "Nothing to wait for") {
				t.Fatalf("round %d: unexpected result while j2 finished: %q", i, got.text)
			}
			if !strings.Contains(got.text, j2.Job.ID) {
				t.Fatalf("round %d: result = %q, want %s", i, got.text, j2.Job.ID)
			}
			wt.mu.Lock()
			idle := wt.idle
			wt.mu.Unlock()
			if idle != nil {
				t.Fatalf("round %d: WaitTool mutated t.idle=%+v", i, idle)
			}
		}
	})
}

// µPi: guards genuine WaitLadder timeout progression across all 3 rungs when a job stays running,
// non-empty Running description, and t.idle reset once the job completes.
func TestWaitToolWaitLadderProgressionOnGenuineTimeout(t *testing.T) {
	origLadder := WaitLadder
	t.Cleanup(func() { WaitLadder = origLadder })
	WaitLadder = [3]time.Duration{30 * time.Millisecond, 50 * time.Millisecond, 70 * time.Millisecond}

	mgr := jobs.NewManager()
	j := mgr.Add(jobs.JobSpec{Command: "compile-all"}, time.Now())
	wt := CreateWaitTool(&WaitToolOptions{BackgroundJobs: mgr})

	for wantRung := 0; wantRung < 3; wantRung++ {
		res, err := wt.Execute(context.Background(), fmt.Sprintf("w-%d", wantRung), json.RawMessage(`{}`), nil)
		if err != nil {
			t.Fatalf("rung %d err: %v", wantRung, err)
		}
		text := res.Text()
		if !strings.Contains(text, "No background job ended within") {
			t.Fatalf("rung %d text = %q, want timeout message", wantRung, text)
		}
		if strings.Contains(text, "Running: .") || !strings.Contains(text, "Running: "+j.Job.ID) {
			t.Fatalf("rung %d text = %q, want non-empty Running entry for %s", wantRung, text, j.Job.ID)
		}
		if wantRung == 0 && strings.Contains(text, "back-to-back waits") {
			t.Fatalf("rung 0 should not include back-to-back advice: %q", text)
		}
		if wantRung >= 1 && !strings.Contains(text, "back-to-back waits") {
			t.Fatalf("rung %d text = %q, want back-to-back advice", wantRung, text)
		}
		wt.mu.Lock()
		idle := wt.idle
		wt.mu.Unlock()
		if idle == nil || idle.rung != wantRung {
			t.Fatalf("rung %d: t.idle = %+v, want rung %d", wantRung, idle, wantRung)
		}
	}

	code := 0
	j.End(jobs.StatusDone, &code, "built")
	res, err := wt.Execute(context.Background(), "w-done", json.RawMessage(`{}`), nil)
	if err != nil {
		t.Fatalf("post-timeout completion err: %v", err)
	}
	if !strings.Contains(res.Text(), j.Job.ID) {
		t.Fatalf("post-timeout completion text = %q, want %s", res.Text(), j.Job.ID)
	}
	wt.mu.Lock()
	idle := wt.idle
	wt.mu.Unlock()
	if idle != nil {
		t.Fatalf("t.idle = %+v after job completion, want nil", idle)
	}
}

// µPi: guards that WaitTool's per-iteration watcher goroutines never leak across parallel
// completions, caller aborts, wakes, and timeouts.
func TestWaitToolNoGoroutineLeakAcrossStressRounds(t *testing.T) {
	origLadder := WaitLadder
	t.Cleanup(func() { WaitLadder = origLadder })
	WaitLadder = [3]time.Duration{15 * time.Millisecond, 25 * time.Millisecond, 35 * time.Millisecond}

	runRound := func(i int) {
		mgr := jobs.NewManager()
		h := mgr.Add(jobs.JobSpec{Command: fmt.Sprintf("leak-check-%d", i)}, time.Now())
		wt := CreateWaitTool(&WaitToolOptions{BackgroundJobs: mgr})

		switch i % 4 {
		case 0:
			var wg sync.WaitGroup
			for g := 0; g < 4; g++ {
				wg.Add(1)
				go func() {
					defer wg.Done()
					_, _ = wt.Execute(context.Background(), "w", json.RawMessage(`{}`), nil)
				}()
			}
			for !mgr.HasWaiters() {
				runtime.Gosched()
			}
			code := 0
			h.End(jobs.StatusDone, &code, "ok")
			wg.Wait()
		case 1:
			ctx, cancel := context.WithCancel(context.Background())
			done := make(chan struct{})
			go func() {
				_, _ = wt.Execute(ctx, "w", json.RawMessage(`{}`), nil)
				close(done)
			}()
			for !mgr.HasWaiters() {
				runtime.Gosched()
			}
			cancel()
			<-done
		case 2:
			done := make(chan struct{})
			go func() {
				_, _ = wt.Execute(context.Background(), "w", json.RawMessage(`{}`), nil)
				close(done)
			}()
			for !mgr.HasWaiters() {
				runtime.Gosched()
			}
			mgr.Wake()
			<-done
		case 3:
			_, _ = wt.Execute(context.Background(), "w", json.RawMessage(`{}`), nil)
		}
	}

	// Warm up before taking baseline goroutine count.
	for i := 0; i < 4; i++ {
		runRound(i)
	}
	runtime.GC()
	time.Sleep(20 * time.Millisecond)
	before := runtime.NumGoroutine()

	for i := 0; i < 60; i++ {
		runRound(i)
	}

	deadline := time.Now().Add(500 * time.Millisecond)
	var after int
	for {
		runtime.GC()
		after = runtime.NumGoroutine()
		if after <= before+2 || time.Now().After(deadline) {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if after > before+2 {
		t.Fatalf("goroutine leak detected: before=%d after=%d (delta=%d)", before, after, after-before)
	}
}

// µPi: guards Item 12b WaitTool timeout reporting with live process-tree CPU/idle liveness annotations on Linux.
func TestWaitToolTimeoutIncludesProcessTreeLiveness(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("Linux /proc liveness probe only")
	}
	origLadder := WaitLadder
	t.Cleanup(func() { WaitLadder = origLadder })
	WaitLadder = [3]time.Duration{250 * time.Millisecond, 250 * time.Millisecond, 250 * time.Millisecond}

	start := func(script string) *exec.Cmd {
		cmd := exec.Command("/bin/sh", "-c", script)
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
		})
		return cmd
	}

	cpuCmd := start(`i=0; while [ $i -lt 5000000 ]; do i=$((i+1)); done`)
	idleCmd := start(`sleep 30`)
	time.Sleep(50 * time.Millisecond)

	mgr := jobs.NewManager()
	mgr.Add(jobs.JobSpec{Command: "cpu-loop", PID: cpuCmd.Process.Pid}, time.Now())
	mgr.Add(jobs.JobSpec{Command: "sleep-30", PID: idleCmd.Process.Pid}, time.Now())

	wt := CreateWaitTool(&WaitToolOptions{BackgroundJobs: mgr})
	res, err := wt.Execute(context.Background(), "w-live", json.RawMessage(`{}`), nil)
	if err != nil {
		t.Fatalf("WaitTool err: %v", err)
	}
	text := res.Text()
	t.Logf("EMPIRICAL_WAIT_LIVENESS: %q", text)
	if !strings.Contains(text, "active: CPU +") {
		t.Fatalf("WaitTool timeout text missing active CPU liveness: %q", text)
	}
	if !strings.Contains(text, "idle: 0 CPU, 0 writes") {
		t.Fatalf("WaitTool timeout text missing idle liveness: %q", text)
	}
}
