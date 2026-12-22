package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MichaelKinsy/PiG/internal/codingagent/jobs"
)

// waitForExecute runs one WaitTool call in a goroutine and fails if it parks longer than the
// grace window; empty-scope waits must return immediately ('Hardened wait' P1).
func waitForExecute(t *testing.T, wt *WaitTool, params json.RawMessage, grace time.Duration) string {
	t.Helper()
	type resPair struct {
		text string
		err  error
	}
	ch := make(chan resPair, 1)
	go func() {
		res, err := wt.Execute(context.Background(), "w", params, nil)
		ch <- resPair{text: res.Text(), err: err}
	}()
	select {
	case rp := <-ch:
		if rp.err != nil {
			t.Fatalf("WaitTool err: %v", rp.err)
		}
		return rp.text
	case <-time.After(grace):
		t.Fatal("WaitTool parked on an empty wait scope; P1 requires an immediate honest return")
		return ""
	}
}

// µPi: 'Hardened wait' incident regression (the sub7/bg2/sub8 case). sub7 owns bg2 and is idle;
// sub8 waits on bg2 via on and must be woken by its end and claim the report itself. The root
// JobReporter must not steal the completion while sub8's scoped waiter is parked.
func TestWaitScopeIncidentSub8WaitsOnSub7Job(t *testing.T) {
	mgr := jobs.NewManager()
	var stolen atomic.Int32
	rep := jobs.NewJobReporter(mgr, func(ended []jobs.Job) {
		stolen.Add(int32(len(ended)))
	})
	defer rep.Dispose()

	bg2 := mgr.Add(jobs.JobSpec{Command: "build", ParentID: "sub7"}, time.Now())
	wt8 := CreateWaitTool(&WaitToolOptions{BackgroundJobs: mgr, AgentID: "sub8"})
	params := json.RawMessage(fmt.Sprintf(`{"on":[%q]}`, bg2.Job.ID))

	type resPair struct {
		text string
		err  error
	}
	ch := make(chan resPair, 1)
	go func() {
		res, err := wt8.Execute(context.Background(), "w", params, nil)
		ch <- resPair{text: res.Text(), err: err}
	}()
	for !mgr.HasWaiters() {
		runtime.Gosched()
	}
	code := 0
	bg2.End(jobs.StatusDone, &code, "built ok")
	select {
	case rp := <-ch:
		if rp.err != nil {
			t.Fatalf("WaitTool err: %v", rp.err)
		}
		if !strings.Contains(rp.text, bg2.Job.ID) {
			t.Fatalf("WaitTool result = %q, want the report of %s", rp.text, bg2.Job.ID)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("sub8's scoped wait was not woken by the watched job's end")
	}
	if got, ok := mgr.Get(bg2.Job.ID); !ok || got.ReportedBy != jobs.ReportedWait {
		t.Fatalf("job %s ReportedBy = %+v, want claimed by sub8's wait", bg2.Job.ID, got)
	}
	if s := stolen.Load(); s != 0 {
		t.Fatalf("root JobReporter stole %d completions from sub8's scoped wait", s)
	}
}

// µPi: 'Hardened wait' P1. A subagent whose wait scope holds no live event returns immediately
// with an honest message; it must never park on an empty scope, not even for one ladder rung.
func TestWaitScopeEmptyReturnsImmediately(t *testing.T) {
	origLadder := WaitLadder
	t.Cleanup(func() { WaitLadder = origLadder })
	WaitLadder = [3]time.Duration{time.Hour, 2 * time.Hour, 3 * time.Hour}

	mgr := jobs.NewManager()
	// An unrelated job of a sibling session is running; it is not sub8's event.
	mgr.Add(jobs.JobSpec{Command: "sibling-build", ParentID: "sub7"}, time.Now())
	wt8 := CreateWaitTool(&WaitToolOptions{BackgroundJobs: mgr, AgentID: "sub8"})

	text := waitForExecute(t, wt8, json.RawMessage(`{}`), 2*time.Second)
	if !strings.Contains(text, "Nothing to wait for") {
		t.Fatalf("empty-scope wait text = %q, want an honest nothing-to-wait-for message", text)
	}
	if mgr.HasWaiters() {
		t.Fatal("empty-scope wait parked a waiter in the hub")
	}
}

// µPi: 'Hardened wait' D7. After a genuine scoped timeout, unrelated sibling activity must not
// hold or advance the WaitLadder: the next wait over an emptied scope returns immediately and
// leaves no ladder state behind.
func TestWaitScopeUnrelatedActivityDoesNotAdvanceLadder(t *testing.T) {
	origLadder := WaitLadder
	t.Cleanup(func() { WaitLadder = origLadder })
	WaitLadder = [3]time.Duration{30 * time.Millisecond, 50 * time.Millisecond, 70 * time.Millisecond}

	mgr := jobs.NewManager()
	own := mgr.Add(jobs.JobSpec{Command: "mine", ParentID: "sub8"}, time.Now())
	wt8 := CreateWaitTool(&WaitToolOptions{BackgroundJobs: mgr, AgentID: "sub8"})

	res, err := wt8.Execute(context.Background(), "w-0", json.RawMessage(`{}`), nil)
	if err != nil {
		t.Fatalf("first wait err: %v", err)
	}
	if !strings.Contains(res.Text(), "No background job ended within") || !strings.Contains(res.Text(), "Running: "+own.Job.ID) {
		t.Fatalf("first wait text = %q, want a genuine scoped timeout", res.Text())
	}

	// The scoped job finishes and is claimed elsewhere; a sibling's job starts running.
	code := 0
	own.End(jobs.StatusDone, &code, "done")
	mgr.TakeUnreported(jobs.ReportedWait)
	sibling := mgr.Add(jobs.JobSpec{Command: "sibling-build", ParentID: "sub7"}, time.Now())

	text := waitForExecute(t, wt8, json.RawMessage(`{}`), 2*time.Second)
	if !strings.Contains(text, "Nothing to wait for") {
		t.Fatalf("post-timeout text = %q, want an immediate honest return", text)
	}
	if strings.Contains(text, sibling.Job.ID) {
		t.Fatalf("unrelated sibling job %s leaked into the wait message: %q", sibling.Job.ID, text)
	}
	wt8.mu.Lock()
	idle := wt8.idle
	wt8.mu.Unlock()
	if idle != nil {
		t.Fatalf("WaitLadder state = %+v after unrelated activity, want nil (ladder not advanced)", idle)
	}
}

// µPi: 'Hardened wait' D3. An on target that names no known hub job fails the call instead of
// parking or silently widening the scope.
func TestWaitScopeUnknownIDIsError(t *testing.T) {
	mgr := jobs.NewManager()
	mgr.Add(jobs.JobSpec{Command: "known", ParentID: "sub7"}, time.Now())
	wt8 := CreateWaitTool(&WaitToolOptions{BackgroundJobs: mgr, AgentID: "sub8"})

	res, err := wt8.Execute(context.Background(), "w", json.RawMessage(`{"on":["nope"]}`), nil)
	if err != nil {
		t.Fatalf("WaitTool err: %v", err)
	}
	if !res.IsError || !strings.Contains(res.Text(), "nope") {
		t.Fatalf("unknown on target result = (isError: %v, %q), want a tool error naming nope", res.IsError, res.Text())
	}
}

// µPi: 'Hardened wait' D3. Watching a subagent transitively covers the subagent's own jobs:
// sub7 watches sub8's session job, and sub8's own background job ending wakes and claims for
// sub7 without sub7 owning it.
func TestWaitScopeWatchedSubagentCoversOwnJobs(t *testing.T) {
	mgr := jobs.NewManager()
	sub8 := mgr.Add(jobs.JobSpec{Kind: jobs.KindSubagent, Role: "worker", Command: "sub8 session"}, time.Now())
	bgX := mgr.Add(jobs.JobSpec{Command: "sub8 build", ParentID: sub8.Job.ID}, time.Now())
	wt7 := CreateWaitTool(&WaitToolOptions{BackgroundJobs: mgr, AgentID: "sub7"})
	params := json.RawMessage(fmt.Sprintf(`{"on":[%q]}`, sub8.Job.ID))

	type resPair struct {
		text string
		err  error
	}
	ch := make(chan resPair, 1)
	go func() {
		res, err := wt7.Execute(context.Background(), "w", params, nil)
		ch <- resPair{text: res.Text(), err: err}
	}()
	for !mgr.HasWaiters() {
		runtime.Gosched()
	}
	code := 0
	bgX.End(jobs.StatusDone, &code, "built ok")
	select {
	case rp := <-ch:
		if rp.err != nil {
			t.Fatalf("WaitTool err: %v", rp.err)
		}
		if !strings.Contains(rp.text, bgX.Job.ID) {
			t.Fatalf("WaitTool result = %q, want the report of watched subagent's job %s", rp.text, bgX.Job.ID)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("watching sub7's wait was not woken by the watched subagent's own job ending")
	}
}

// µPi: 'Hardened wait' D6. A hub message addressed to a subagent wakes its parked scoped wait
// and the same call claims the addressed entry; the message body surfaces in the wait result.
func TestWaitScopeAddressedMessageWakesSubagentWait(t *testing.T) {
	mgr := jobs.NewManager()
	bg2 := mgr.Add(jobs.JobSpec{Command: "build", ParentID: "sub7"}, time.Now())
	sub8 := mgr.Add(jobs.JobSpec{Kind: jobs.KindSubagent, Role: "worker", Command: "sub8 session", Deliver: func(jobs.HubMessage) error { return nil }}, time.Now())
	wt8 := CreateWaitTool(&WaitToolOptions{BackgroundJobs: mgr, AgentID: sub8.Job.ID})
	params := json.RawMessage(fmt.Sprintf(`{"on":[%q]}`, bg2.Job.ID))

	type resPair struct {
		text string
		err  error
	}
	ch := make(chan resPair, 1)
	go func() {
		res, err := wt8.Execute(context.Background(), "w", params, nil)
		ch <- resPair{text: res.Text(), err: err}
	}()
	for !mgr.HasWaiters() {
		runtime.Gosched()
	}
	if _, err := mgr.SendMessage(jobs.RootAgentID, sub8.Job.ID, "check the race conditions too"); err != nil {
		t.Fatalf("SendMessage(root->sub8): %v", err)
	}
	select {
	case rp := <-ch:
		if rp.err != nil {
			t.Fatalf("WaitTool err: %v", rp.err)
		}
		if !strings.Contains(rp.text, "check the race conditions too") {
			t.Fatalf("WaitTool result = %q, want the addressed message body", rp.text)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("addressed message did not wake sub8's parked scoped wait")
	}
	if snap, ok := mgr.Get(sub8.Job.ID); !ok || len(snap.PendingAddressed) != 0 {
		t.Fatalf("addressed entry not claimed by the wait: %+v", snap)
	}
}

// µPi: 'Hardened wait' N4. Root's own join filters by EffectiveKind: a root-launched subagent
// job (ParentID "") is not one of root's background jobs, so root's bare wait over an empty
// own scope returns immediately instead of parking on the subagent's session job.
func TestWaitScopeRootOwnJoinExcludesSubagentKind(t *testing.T) {
	origLadder := WaitLadder
	t.Cleanup(func() { WaitLadder = origLadder })
	WaitLadder = [3]time.Duration{time.Hour, 2 * time.Hour, 3 * time.Hour}

	mgr := jobs.NewManager()
	mgr.Add(jobs.JobSpec{Kind: jobs.KindSubagent, Role: "worker", Command: "sub1 session"}, time.Now())
	wt := CreateWaitTool(&WaitToolOptions{BackgroundJobs: mgr})

	text := waitForExecute(t, wt, json.RawMessage(`{}`), 2*time.Second)
	if !strings.Contains(text, "Nothing to wait for") {
		t.Fatalf("root bare-wait text = %q, want an honest nothing-to-wait-for message", text)
	}
	if mgr.HasWaiters() {
		t.Fatal("root bare wait parked a waiter on a subagent-kind job")
	}
}

// µPi: 'Hardened wait' D7. The timeout message names the scope waited on and splits scoped jobs
// still running from scoped jobs that already reported.
func TestWaitScopeTimeoutNamesScopeAndSplitsReported(t *testing.T) {
	origLadder := WaitLadder
	t.Cleanup(func() { WaitLadder = origLadder })
	WaitLadder = [3]time.Duration{30 * time.Millisecond, 50 * time.Millisecond, 70 * time.Millisecond}

	mgr := jobs.NewManager()
	done := mgr.Add(jobs.JobSpec{Command: "early"}, time.Now())
	code := 0
	done.End(jobs.StatusDone, &code, "ok")
	mgr.TakeUnreported(jobs.ReportedWait)
	slow := mgr.Add(jobs.JobSpec{Command: "slow"}, time.Now())

	wt := CreateWaitTool(&WaitToolOptions{BackgroundJobs: mgr})
	params := json.RawMessage(fmt.Sprintf(`{"on":[%q]}`, done.Job.ID))
	res, err := wt.Execute(context.Background(), "w", params, nil)
	if err != nil {
		t.Fatalf("WaitTool err: %v", err)
	}
	text := res.Text()
	for _, want := range []string{
		"No background job ended within",
		"Waited on: " + done.Job.ID + ", " + slow.Job.ID,
		"Running: " + slow.Job.ID,
		"Already reported: " + done.Job.ID,
	} {
		if !strings.Contains(text, want) {
			t.Fatalf("timeout text = %q, want it to contain %q", text, want)
		}
	}
}

// µPi: 'Hardened wait' M3 MAJOR-1. In the D6 parent scenario the child's turn report is an
// addressed message on the parent's own hub job while the parent's session job carries an
// unclaimable pending report: the parent's woken scoped wait must render only the addressed
// message, never the unclaimed report body, and root must later claim the report with its
// body intact.
func TestWaitScopeAddressedClaimDoesNotLeakUnclaimedReport(t *testing.T) {
	mgr := jobs.NewManager()
	parent := mgr.Add(jobs.JobSpec{Kind: jobs.KindSubagent, Role: "Orchestrator", Command: "orch session", Deliver: func(jobs.HubMessage) error { return nil }}, time.Now())
	child := mgr.Add(jobs.JobSpec{Kind: jobs.KindSubagent, Role: "Researcher", Command: "child session", ParentID: parent.Job.ID}, time.Now())
	// The parent's session job carries a pending report routed to root: the parent (owner =
	// its own hub job ID) cannot claim it, so an addressed claim on the job is addressed-only.
	parent.Update(func(j *jobs.Job) { j.PendingReport = "root-bound report body" })

	wt := CreateWaitTool(&WaitToolOptions{BackgroundJobs: mgr, AgentID: parent.Job.ID})
	params := json.RawMessage(fmt.Sprintf(`{"on":[%q]}`, child.Job.ID))

	type resPair struct {
		text string
		err  error
	}
	ch := make(chan resPair, 1)
	go func() {
		res, err := wt.Execute(context.Background(), "w", params, nil)
		ch <- resPair{text: res.Text(), err: err}
	}()
	for !mgr.HasWaiters() {
		runtime.Gosched()
	}
	if _, err := mgr.SendMessage(child.Job.ID, parent.Job.ID, "child turn report body"); err != nil {
		t.Fatalf("SendMessage(child->parent): %v", err)
	}
	select {
	case rp := <-ch:
		if rp.err != nil {
			t.Fatalf("WaitTool err: %v", rp.err)
		}
		if !strings.Contains(rp.text, "child turn report body") {
			t.Fatalf("WaitTool result = %q, want the addressed message body", rp.text)
		}
		if strings.Contains(rp.text, "root-bound report body") {
			t.Fatalf("WaitTool result leaked the unclaimed report body: %q", rp.text)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("addressed message did not wake the parent's scoped wait")
	}
	// Root claims the still-pending report later, with its body intact.
	ended := mgr.TakeUnreported(jobs.ReportedWait)
	var found bool
	for _, j := range ended {
		if j.ID == parent.Job.ID && j.PendingReport == "root-bound report body" {
			found = true
		}
	}
	if !found {
		t.Fatalf("root take = %+v, want the parent job's pending report with its body", ended)
	}
}

// µPi: 'Hardened wait' D7, M3 MINOR-5. The ladder scope-filter hold branch: once a rung has
// aged past waitLadderReset, a later wait only re-holds it when its scope still overlaps the
// jobs the rung waited on. A non-overlapping scope must drop the rung (idle state cleared,
// rung not advanced); an overlapping scope must hold it (next rung).
func TestWaitScopeLadderHoldNeedsScopedOverlap(t *testing.T) {
	origLadder := WaitLadder
	origReset := waitLadderReset
	t.Cleanup(func() { WaitLadder = origLadder; waitLadderReset = origReset })
	WaitLadder = [3]time.Duration{20 * time.Millisecond, 40 * time.Millisecond, 80 * time.Millisecond}
	// Age every rung immediately so the hold can only come from the scope-overlap loop.
	waitLadderReset = 0

	mgr := jobs.NewManager()
	x := mgr.Add(jobs.JobSpec{Command: "x", ParentID: "sub7"}, time.Now())
	mgr.Add(jobs.JobSpec{Command: "y", ParentID: "sub7"}, time.Now())
	dead := mgr.Add(jobs.JobSpec{Command: "dead", ParentID: "sub7"}, time.Now())
	code := 0
	dead.End(jobs.StatusDone, &code, "done")
	mgr.TakeUnreported(jobs.ReportedWait)

	wt8 := CreateWaitTool(&WaitToolOptions{BackgroundJobs: mgr, AgentID: "sub8"})
	onX := json.RawMessage(fmt.Sprintf(`{"on":[%q]}`, x.Job.ID))
	onDead := json.RawMessage(fmt.Sprintf(`{"on":[%q]}`, dead.Job.ID))

	// Rung 0: a genuine timeout on x records the ladder state for [x].
	if res, err := wt8.Execute(context.Background(), "w1", onX, nil); err != nil {
		t.Fatalf("wait 1 err: %v", err)
	} else if !strings.Contains(res.Text(), "No background job ended within") {
		t.Fatalf("wait 1 text = %q, want a genuine scoped timeout", res.Text())
	}

	// Negative: a wait whose scope holds no live event returns immediately; the aged rung is
	// not held (no overlap) and no ladder state survives.
	if res, err := wt8.Execute(context.Background(), "w2", onDead, nil); err != nil {
		t.Fatalf("wait 2 err: %v", err)
	} else if !strings.Contains(res.Text(), "Nothing to wait for") {
		t.Fatalf("wait 2 text = %q, want an immediate honest return", res.Text())
	}
	wt8.mu.Lock()
	idle := wt8.idle
	wt8.mu.Unlock()
	if idle != nil {
		t.Fatalf("WaitLadder state = %+v after a non-overlapping immediate wait, want nil (rung not held)", idle)
	}

	// Re-arm the rung on x, then wait on x again: the overlap holds the aged rung and the
	// next wait runs on rung 1 (the back-to-back-waits notice is rung >= 1).
	if res, err := wt8.Execute(context.Background(), "w3", onX, nil); err != nil {
		t.Fatalf("wait 3 err: %v", err)
	} else if !strings.Contains(res.Text(), "No background job ended within") {
		t.Fatalf("wait 3 text = %q, want a genuine scoped timeout", res.Text())
	}
	res4, err := wt8.Execute(context.Background(), "w4", onX, nil)
	if err != nil {
		t.Fatalf("wait 4 err: %v", err)
	}
	if !strings.Contains(res4.Text(), "back-to-back waits") {
		t.Fatalf("wait 4 text = %q, want the rung-1 back-to-back notice (overlap must hold the aged rung)", res4.Text())
	}
	wt8.mu.Lock()
	idle = wt8.idle
	wt8.mu.Unlock()
	if idle == nil || idle.rung != 1 {
		t.Fatalf("WaitLadder state = %+v, want rung 1 held by the scope overlap", idle)
	}
}

// µPi: 'Hardened wait' M3 NIT-8. Two parallel scoped waiters of one session woken by an
// addressed hub message: one claims the message, the other returns the woken text, which must
// not misattribute the wake to the user alone.
func TestWaitScopeParallelWokenAttribution(t *testing.T) {
	mgr := jobs.NewManager()
	bg := mgr.Add(jobs.JobSpec{Command: "build", ParentID: "sub7"}, time.Now())
	sub := mgr.Add(jobs.JobSpec{Kind: jobs.KindSubagent, Role: "worker", Command: "sub session", Deliver: func(jobs.HubMessage) error { return nil }}, time.Now())
	wtA := CreateWaitTool(&WaitToolOptions{BackgroundJobs: mgr, AgentID: sub.Job.ID})
	wtB := CreateWaitTool(&WaitToolOptions{BackgroundJobs: mgr, AgentID: sub.Job.ID})
	params := json.RawMessage(fmt.Sprintf(`{"on":[%q]}`, bg.Job.ID))

	type resPair struct {
		text string
		err  error
	}
	chA := make(chan resPair, 1)
	chB := make(chan resPair, 1)
	go func() {
		res, err := wtA.Execute(context.Background(), "w-a", params, nil)
		chA <- resPair{text: res.Text(), err: err}
	}()
	for !mgr.HasWaiters() {
		runtime.Gosched()
	}
	go func() {
		res, err := wtB.Execute(context.Background(), "w-b", params, nil)
		chB <- resPair{text: res.Text(), err: err}
	}()
	// Both waiters must be parked before the message: an addressed entry claimed before
	// wtB registers would leave it parked on the still-running job instead of woken.
	for mgr.WaiterCount() < 2 {
		runtime.Gosched()
	}
	if _, err := mgr.SendMessage(jobs.RootAgentID, sub.Job.ID, "parallel attribution probe"); err != nil {
		t.Fatalf("SendMessage(root->sub): %v", err)
	}

	var texts []string
	for i, ch := range []chan resPair{chA, chB} {
		select {
		case rp := <-ch:
			if rp.err != nil {
				t.Fatalf("waiter %d err: %v", i, rp.err)
			}
			texts = append(texts, rp.text)
		case <-time.After(5 * time.Second):
			t.Fatalf("waiter %d never returned after the addressed wake", i)
		}
	}
	var sawMessage, sawWoken bool
	for _, text := range texts {
		if strings.Contains(text, "parallel attribution probe") {
			sawMessage = true
		}
		if strings.Contains(text, "Wait ended for an incoming message (user input or an agent message).") {
			sawWoken = true
		}
		if strings.Contains(text, "message from the user") {
			t.Fatalf("wait result misattributes the hub wake to the user: %q", text)
		}
	}
	if !sawMessage || !sawWoken {
		t.Fatalf("wait results = %q, want one with the claimed message and one woken attribution", texts)
	}
}
