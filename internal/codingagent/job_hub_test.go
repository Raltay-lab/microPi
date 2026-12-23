package codingagent

import (
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MichaelKinsy/PiG/internal/codingagent/jobs"
	"github.com/MichaelKinsy/PiG/tui"
	"github.com/MichaelKinsy/PiG/tui/widthx"
)

// jobHubFixture is a job hub over a real manager with two jobs: bg1 ended with exit 2, bg2 still running.
type jobHubFixture struct {
	mgr     *jobs.Manager
	hub     *JobHubComponent
	running *jobs.JobHandle
	killed  atomic.Int32
	closed  atomic.Int32
	renders atomic.Int32
}

func newJobHubFixture(t *testing.T) *jobHubFixture {
	t.Helper()
	restoreStartupTheme(t)
	restoreTUIKeybindings(t)
	tui.SetThemeByName("dark")
	_ = DefaultKeybindingsManager()

	f := &jobHubFixture{mgr: jobs.NewManager()}
	start := time.Now().Add(-90 * time.Second)
	ended := f.mgr.Add(jobs.JobSpec{Command: "make   test", CWD: "/work", StartedAt: start, Output: func() string { return "" }}, start.Add(time.Second))
	code := 2
	ended.End(jobs.StatusFailed, &code, "compiling\nFAIL pkg\n")
	f.running = f.mgr.Add(jobs.JobSpec{
		Command:    "npm run dev",
		CWD:        "/work/web",
		PID:        4242,
		StartedAt:  start,
		OutputFile: "/tmp/bg2.log",
		Output:     func() string { return "line 1\nline 2\nserver ready\n" },
		Kill:       func() { f.killed.Add(1) },
	}, start.Add(2*time.Second))
	f.hub = NewJobHubComponent(f.mgr, JobHubOptions{
		Rows:          func() int { return 24 },
		RequestRender: func() { f.renders.Add(1) },
		OnClose:       func() { f.closed.Add(1) },
	})
	t.Cleanup(f.hub.Dispose)
	return f
}

func (f *jobHubFixture) plain(width int) []string {
	lines := f.hub.Render(width)
	out := make([]string, len(lines))
	for i, line := range lines {
		out[i] = widthx.StripAnsi(line)
	}
	return out
}

func jobHubHasLine(lines []string, part string) bool {
	for _, line := range lines {
		if strings.Contains(line, part) {
			return true
		}
	}
	return false
}

func TestJobHubRendersJobsNewestFirstWithDetailsAndOutput(t *testing.T) {
	f := newJobHubFixture(t)
	lines := f.plain(80)
	if len(lines) > 24 {
		t.Fatalf("rendered %d lines, want at most the 24 rows", len(lines))
	}
	for i, line := range lines {
		if line != "" && widthx.VisibleWidth(line) != 80 {
			t.Errorf("line %d is %d columns wide: %q", i, widthx.VisibleWidth(line), line)
		}
	}
	if !strings.Contains(lines[1], "Jobs  1 running · 1 ended") {
		t.Errorf("header = %q", lines[1])
	}
	if !strings.HasPrefix(lines[3], "› ● bg2") || !strings.Contains(lines[3], "running") || !strings.Contains(lines[3], "npm run dev") {
		t.Errorf("first row = %q, want the running bg2 selected", lines[3])
	}
	if !strings.HasPrefix(lines[4], "  ✗ bg1") || !strings.Contains(lines[4], "exit 2") || !strings.Contains(lines[4], "1m 30s") || !strings.Contains(lines[4], "make test") {
		t.Errorf("second row = %q, want the ended bg1 with its exit code, duration and one-line command", lines[4])
	}
	for _, want := range []string{"command npm run dev", "cwd /work/web  pid 4242", "background since", "output /tmp/bg2.log", "server ready", "x stop", "escape/ctrl+c close"} {
		if !jobHubHasLine(lines, want) {
			t.Errorf("render has no %q:\n%s", want, strings.Join(lines, "\n"))
		}
	}
}

func TestJobHubRendersHintWithoutJobs(t *testing.T) {
	restoreStartupTheme(t)
	restoreTUIKeybindings(t)
	_ = DefaultKeybindingsManager()
	hub := NewJobHubComponent(jobs.NewManager(), JobHubOptions{Rows: func() int { return 12 }})
	defer hub.Dispose()
	lines := hub.Render(100)
	text := widthx.StripAnsi(strings.Join(lines, "\n"))
	for _, want := range []string{"0 running · 0 ended", "No background jobs or subagents in this session. A bash command still running after 2 minutes,", "background: true", "invoked subagent"} {
		if !strings.Contains(text, want) {
			t.Errorf("render has no %q:\n%s", want, text)
		}
	}
	if strings.Contains(text, "stop") {
		t.Errorf("stop hint shown without a running job:\n%s", text)
	}
}

func TestJobHubKeysSelectShowOutputStopAndClose(t *testing.T) {
	f := newJobHubFixture(t)

	// x stops the selected running job.
	f.hub.HandleInput("x")
	if got := f.killed.Load(); got != 1 {
		t.Fatalf("x killed %d times, want 1", got)
	}
	code := -1
	f.running.End(jobs.StatusFailed, &code, "stopped\n")
	if job, _ := f.mgr.Get("bg2"); job.Status != jobs.StatusKilled {
		t.Fatalf("bg2 status = %q, want killed", job.Status)
	}
	if jobHubHasLine(f.plain(80), "x stop") {
		t.Error("stop hint still shown for an ended job")
	}
	f.hub.HandleInput("x")
	if got := f.killed.Load(); got != 1 {
		t.Errorf("x on an ended job killed again (%d)", got)
	}

	// j and down move the selection, and stop at the last job; k moves it back.
	f.hub.HandleInput("j")
	if lines := f.plain(80); !strings.HasPrefix(lines[4], "› ✗ bg1") {
		t.Fatalf("after j the second row = %q, want bg1 selected", lines[4])
	}
	f.hub.HandleInput("\x1b[B")
	if lines := f.plain(80); !strings.HasPrefix(lines[4], "› ✗ bg1") {
		t.Fatalf("down past the end moved the selection: %q", lines[4])
	}
	f.hub.HandleInput("k")
	if lines := f.plain(80); !strings.HasPrefix(lines[3], "› ■ bg2") {
		t.Fatalf("after k the first row = %q, want bg2 selected", lines[3])
	}
	f.hub.HandleInput("\x1b[B")

	// Enter shows bg1's whole output; escape goes back to the list, not out of the hub.
	f.hub.HandleInput("\r")
	lines := f.plain(80)
	if len(lines) != 24 || !strings.HasPrefix(lines[1], "bg1  make test") || lines[2] != jobHubTestPad("compiling", 80) || lines[3] != jobHubTestPad("FAIL pkg", 80) {
		t.Fatalf("output view:\n%s", strings.Join(lines, "\n"))
	}
	if !strings.Contains(lines[len(lines)-1], "escape/ctrl+c back") {
		t.Errorf("output view hints = %q", lines[len(lines)-1])
	}
	f.hub.HandleInput("\x1b")
	if f.closed.Load() != 0 {
		t.Fatal("escape in the output view closed the hub")
	}
	if lines := f.plain(80); !strings.Contains(lines[1], "Jobs") {
		t.Fatalf("escape did not return to the list: %q", lines[1])
	}

	// An unbound key does nothing and asks for no frame; escape in the list closes.
	before := f.renders.Load()
	f.hub.HandleInput("q")
	if f.renders.Load() != before {
		t.Error("an unbound key requested a render")
	}
	f.hub.HandleInput("\x1b")
	if got := f.closed.Load(); got != 1 {
		t.Fatalf("escape closed %d times, want 1", got)
	}
}

func TestJobHubOutputViewScrolls(t *testing.T) {
	restoreStartupTheme(t)
	restoreTUIKeybindings(t)
	_ = DefaultKeybindingsManager()
	mgr := jobs.NewManager()
	var out strings.Builder
	for i := 1; i <= 30; i++ {
		out.WriteString("row " + strings.Repeat("x", i%3) + "\n")
	}
	output := out.String()
	mgr.Add(jobs.JobSpec{Command: "seq", Output: func() string { return output }}, time.Time{})
	hub := NewJobHubComponent(mgr, JobHubOptions{Rows: func() int { return 10 }})
	defer hub.Dispose()
	hub.HandleInput("\r")
	last := func() string { lines := hub.Render(40); return widthx.StripAnsi(lines[len(lines)-1]) }
	if strings.Contains(last(), "above the end") {
		t.Fatalf("output view starts scrolled: %q", last())
	}
	hub.HandleInput("\x1b[A")
	if !strings.Contains(last(), "1 lines above the end") {
		t.Fatalf("up did not scroll: %q", last())
	}
	for range 100 {
		hub.HandleInput("\x1b[5~")
	}
	if !strings.Contains(last(), "24 lines above the end") {
		t.Fatalf("page up is not clamped to the start: %q", last())
	}
}

// The refresh timer and manager events ask for frames; Dispose stops both.
func TestJobHubRequestsRendersUntilDisposed(t *testing.T) {
	mgr := jobs.NewManager()
	var renders atomic.Int32
	hub := NewJobHubComponent(mgr, JobHubOptions{RequestRender: func() { renders.Add(1) }})
	handle := mgr.Add(jobs.JobSpec{Command: "sleep 9"}, time.Time{})
	if renders.Load() == 0 {
		t.Fatal("a job start did not request a render")
	}
	deadline := time.Now().Add(5 * time.Second)
	for start := renders.Load(); renders.Load() == start; {
		if time.Now().After(deadline) {
			t.Fatal("the refresh timer did not request a render while a job runs")
		}
		time.Sleep(20 * time.Millisecond)
	}
	hub.Dispose()
	hub.Dispose()
	after := renders.Load()
	handle.End(jobs.StatusDone, nil, "")
	time.Sleep(2 * jobHubRefresh)
	if renders.Load() != after {
		t.Error("the hub requested renders after Dispose")
	}
}

func TestJobStatusTextCountsRunningJobs(t *testing.T) {
	restoreStartupTheme(t)
	mgr := jobs.NewManager()
	if got := jobStatusText(mgr, "alt+j"); got != "" {
		t.Fatalf("status without jobs = %q", got)
	}
	first := mgr.Add(jobs.JobSpec{Command: "a"}, time.Time{})
	if got := widthx.StripAnsi(jobStatusText(mgr, "alt+j")); got != "● 1 job running (alt+j)" {
		t.Errorf("one job = %q", got)
	}
	mgr.Add(jobs.JobSpec{Command: "b"}, time.Time{})
	if got := widthx.StripAnsi(jobStatusText(mgr, "")); got != "● 2 jobs running" {
		t.Errorf("two jobs without a hub key = %q", got)
	}
	first.End(jobs.StatusDone, nil, "")
	if got := widthx.StripAnsi(jobStatusText(mgr, "alt+j")); got != "● 1 job running (alt+j)" {
		t.Errorf("after one ended = %q", got)
	}
}

// /jobs without arguments opens the hub where one can be shown, and lists the jobs as text otherwise; its subcommands stay text.
func TestJobsCommandOpensHubWithoutArguments(t *testing.T) {
	mgr := jobs.NewManager()
	mgr.Add(jobs.JobSpec{Command: "sleep 9", Output: func() string { return "tick\n" }}, time.Time{})
	var opened int
	var out []string
	sc := &SlashContext{BackgroundJobs: mgr, OpenJobHub: func() { opened++ }, AppendText: func(s string) { out = append(out, s) }}
	if err := jobsHandler(sc); err != nil || opened != 1 || len(out) != 0 {
		t.Fatalf("/jobs: err %v, opened %d, output %q", err, opened, out)
	}
	sc.Args = "tail bg1"
	if err := jobsHandler(sc); err != nil || opened != 1 || len(out) != 1 || out[0] != "Output of bg1:\ntick\n" {
		t.Fatalf("/jobs tail: err %v, opened %d, output %q", err, opened, out)
	}
	sc.Args, sc.OpenJobHub, out = "", nil, nil
	if err := jobsHandler(sc); err != nil || len(out) != 1 || !strings.Contains(out[0], "bg1  [running]  `sleep 9`") {
		t.Fatalf("/jobs without a hub: err %v, output %q", err, out)
	}
}

func TestJobHubKeybindingDefaults(t *testing.T) {
	restoreTUIKeybindings(t)
	km := NewKeybindingsManagerFromBindings(nil, "")
	for action, want := range map[AppKeybinding]string{
		AppJobsHub:     "alt+j",
		AppJobsUp:      "k",
		AppJobsDown:    "j",
		AppJobsStop:    "x",
		AppJobsMessage: "m",
	} {
		if got := km.GetKeys(string(action)); len(got) != 1 || got[0] != want {
			t.Errorf("%s keys = %v, want [%s]", action, got, want)
		}
	}
	if got := classifyKeyWithBindings("\x1bj", km); got != actionJobHub {
		t.Errorf("alt+j classified as %v, want the job hub", got)
	}
	if got := resolveOutcome(actionJobHub, false, true); got != outcomeJobHub {
		t.Errorf("job hub outcome while working = %v", got)
	}
	// The hub's own keys stay text in the editor.
	for _, key := range []string{"j", "k", "x", "m"} {
		if got := classifyKeyWithBindings(key, km); got != actionInsert {
			t.Errorf("%q classified as %v, want insert", key, got)
		}
	}
	remapped := NewKeybindingsManagerFromBindings(map[string][]KeyID{"app.jobs.hub": {"ctrl+u"}}, "")
	if got := classifyKeyWithBindings("\x15", remapped); got != actionJobHub {
		t.Errorf("remapped ctrl+u classified as %v, want the job hub", got)
	}
	if got := classifyKeyWithBindings("\x1bj", remapped); got == actionJobHub {
		t.Error("alt+j still opens the hub after it was remapped")
	}
}

func jobHubTestPad(text string, width int) string {
	return text + strings.Repeat(" ", width-widthx.VisibleWidth(text))
}

// µPi: the selection follows its job when a newer job starts: stop kills the job the user selected, not the one that moved into its row.
func TestJobHubSelectionFollowsTheJobWhenANewJobStarts(t *testing.T) {
	f := newJobHubFixture(t)
	f.plain(100) // bg2, the newest, is selected
	var newerKilled atomic.Int32
	f.mgr.Add(jobs.JobSpec{Command: "sleep 100", CWD: "/work", Output: func() string { return "" }, Kill: func() { newerKilled.Add(1) }}, time.Now())
	f.hub.HandleInput("x")
	if f.killed.Load() != 1 || newerKilled.Load() != 0 {
		t.Fatalf("stop killed the selected job %d times and the newer one %d times, want 1 and 0", f.killed.Load(), newerKilled.Load())
	}
}

// µPi: Hub renders hierarchical subagent trees (parent -> child), allows messaging idle/running subagents via m, and stops idle subagents via x.
func TestJobHubSubagentTreeAndMessage(t *testing.T) {
	restoreStartupTheme(t)
	restoreTUIKeybindings(t)
	tui.SetThemeByName("dark")
	_ = DefaultKeybindingsManager()

	mgr := jobs.NewManager()
	var delivered []string
	var killed atomic.Int32
	parent := mgr.Add(jobs.JobSpec{
		IDPrefix:       "sa",
		Kind:           jobs.KindSubagent,
		Role:           "orchestrator",
		AgentType:      "orchestrator",
		Model:          "anthropic/claude-sonnet-4-6",
		ThinkingLevel:  "high",
		WorktreeBranch: "upi/subagent/sa1",
		Command:        "Coordinate implementation",
		CWD:            "/work",
		Output:         func() string { return "Orchestrator started\n" },
		Deliver: func(msg jobs.HubMessage) error {
			delivered = append(delivered, msg.From+":"+msg.Body)
			return nil
		},
		Kill: func() { killed.Add(1) },
	}, time.Now())
	parent.Update(func(j *jobs.Job) {
		j.Status = jobs.StatusIdle
		j.StateDetail = "idle"
	})
	_ = mgr.Add(jobs.JobSpec{
		IDPrefix:  "sa",
		Kind:      jobs.KindSubagent,
		ParentID:  parent.Job.ID,
		Role:      "research",
		AgentType: "research",
		Command:   "Inspect router",
		CWD:       "/work",
		Output:    func() string { return "Found routes\n" },
	}, time.Now())

	hub := NewJobHubComponent(mgr, JobHubOptions{Rows: func() int { return 24 }})
	defer hub.Dispose()

	lines := hub.Render(100)
	plain := make([]string, len(lines))
	for i, l := range lines {
		plain[i] = widthx.StripAnsi(l)
	}
	if !strings.Contains(plain[1], "Hub  1 running · 1 idle · 0 ended") {
		t.Fatalf("header = %q, want Hub counts", plain[1])
	}
	if !strings.Contains(plain[3], "sa1") || !strings.Contains(plain[3], "[orchestrator]") {
		t.Fatalf("parent row = %q", plain[3])
	}
	if !strings.Contains(plain[4], "└") || !strings.Contains(plain[4], "sa2") || !strings.Contains(plain[4], "[research]") {
		t.Fatalf("child row = %q, want nested tree indent", plain[4])
	}
	if !jobHubHasLine(plain, "worktree upi/subagent/sa1") {
		t.Fatalf("missing worktree metadata:\n%s", strings.Join(plain, "\n"))
	}
	if !jobHubHasLine(plain, "m message") {
		t.Fatalf("missing message hint:\n%s", strings.Join(plain, "\n"))
	}

	// Send a message to selected idle subagent sa1 via m + text + Enter.
	hub.HandleInput("m")
	hub.HandleInput("focus on tests")
	hub.HandleInput("\r")
	if len(delivered) != 1 || delivered[0] != "root:focus on tests" {
		t.Fatalf("delivered = %v, want [root:focus on tests]", delivered)
	}

	// Stopping an idle subagent via x invokes Kill.
	hub.HandleInput("x")
	if killed.Load() != 1 {
		t.Fatalf("kill count = %d, want 1", killed.Load())
	}
}

// µPi: guards that the minimized bottom Hub dock stays hidden (0 lines) when empty, appears
// as soon as any job or subagent exists (running or ended), and hides while the hub is expanded.
func TestJobHubDockHiddenWhenEmptyAndShownWhenAnyJobExists(t *testing.T) {
	mgr := jobs.NewManager()
	expanded := false
	dock := NewJobHubDockComponent(mgr, func() string { return "alt+j" }, func() bool { return expanded })

	if lines := dock.Render(100); len(lines) != 0 {
		t.Fatalf("empty dock rendered %d lines, want 0", len(lines))
	}

	h := mgr.Add(jobs.JobSpec{
		IDPrefix:  "sa",
		Kind:      jobs.KindSubagent,
		Role:      "Researcher",
		AgentType: "research",
		Command:   "Inspect hub",
	}, time.Now())

	lines := dock.Render(100)
	if len(lines) != 1 {
		t.Fatalf("dock with active subagent rendered %d lines, want 1", len(lines))
	}
	plain := widthx.StripAnsi(lines[0])
	if !strings.Contains(plain, "▲ HUB") || !strings.Contains(plain, "sa1") || !strings.Contains(plain, "Researcher") || !strings.Contains(plain, "(alt+j expand)") {
		t.Fatalf("unexpected dock line: %q", plain)
	}

	// Still shown once ended (any job/subagent exists in the session).
	code := 0
	h.End(jobs.StatusDone, &code, "")
	if lines := dock.Render(100); len(lines) != 1 {
		t.Fatalf("dock with ended subagent rendered %d lines, want 1", len(lines))
	}

	// Hidden while the hub drawer is expanded.
	expanded = true
	if lines := dock.Render(100); len(lines) != 0 {
		t.Fatalf("dock while expanded rendered %d lines, want 0", len(lines))
	}
}

// µPi: guards direct inline chat typing inside an open subagent chat view (including j/k/x/m letters)
// and Alt+J toggle minimizing the hub via OnClose.
func TestJobHubDirectSubagentChatAndAltJToggle(t *testing.T) {
	restoreStartupTheme(t)
	restoreTUIKeybindings(t)
	tui.SetThemeByName("dark")
	_ = DefaultKeybindingsManager()

	mgr := jobs.NewManager()
	var delivered []string
	mgr.Add(jobs.JobSpec{
		IDPrefix:  "sa",
		Kind:      jobs.KindSubagent,
		Role:      "Researcher",
		AgentType: "research",
		Command:   "Check tests",
		Output:    func() string { return "line 1\nline 2\n" },
		Deliver: func(msg jobs.HubMessage) error {
			delivered = append(delivered, msg.From+":"+msg.Body)
			return nil
		},
	}, time.Now())

	closed := 0
	hub := NewJobHubComponent(mgr, JobHubOptions{
		Rows:    func() int { return 16 },
		OnClose: func() { closed++ },
	})
	defer hub.Dispose()

	// Enter opens the subagent's direct chat view.
	hub.HandleInput("\r")
	lines := hub.Render(100)
	plain := make([]string, len(lines))
	for i, l := range lines {
		plain[i] = widthx.StripAnsi(l)
	}
	if !jobHubHasLine(plain, "sa1 ❯ ") {
		t.Fatalf("expected inline chat prompt 'sa1 ❯ ' in subagent view:\n%s", strings.Join(plain, "\n"))
	}

	// Type directly without pressing 'm' first (includes j/k/x/m characters).
	hub.HandleInput("fix ")
	hub.HandleInput("jmxk")
	hub.HandleInput("\r")
	if len(delivered) != 1 || delivered[0] != "root:fix jmxk" {
		t.Fatalf("delivered = %v, want [root:fix jmxk]", delivered)
	}

	// Alt+J minimizes the hub directly from inside the chat view.
	hub.HandleInput("\x1bj")
	if closed != 1 {
		t.Fatalf("Alt+J closed=%d, want 1", closed)
	}
}

// µPi: guards #65 — after a session rebind replaces BackgroundJobs, the Hub dock and
// InteractiveMode must follow the new jobs.Manager so /teamwork subagents stay visible.
func TestJobHubRebindBackgroundJobsUpdatesDock(t *testing.T) {
	restoreStartupTheme(t)
	tui.SetThemeByName("dark")

	oldMgr := jobs.NewManager()
	newMgr := jobs.NewManager()
	m := &InteractiveMode{
		opts: InteractiveModeOptions{
			BackgroundJobs: oldMgr,
		},
	}
	dock := m.jobHubDockComponent()
	if lines := dock.Render(100); len(lines) != 0 {
		t.Fatalf("empty old dock rendered %d lines, want 0", len(lines))
	}

	m.rebindBackgroundJobs(newMgr)
	if m.opts.BackgroundJobs != newMgr {
		t.Fatal("m.opts.BackgroundJobs was not updated to newMgr")
	}

	newMgr.Add(jobs.JobSpec{
		IDPrefix:  "sub",
		Kind:      jobs.KindSubagent,
		Role:      "Team Orchestrator",
		AgentType: "orchestrator",
		Command:   "Coordinate teamwork",
	}, time.Now())

	lines := dock.Render(100)
	if len(lines) != 1 {
		t.Fatalf("dock after rebind rendered %d lines, want 1", len(lines))
	}
	plain := widthx.StripAnsi(lines[0])
	if !strings.Contains(plain, "sub1") || !strings.Contains(plain, "Team Orchestrator") {
		t.Fatalf("dock missing teamwork subagent after rebind: %q", plain)
	}
}

func TestJobHubGridFooterVisibilityAndGating(t *testing.T) {
	restoreStartupTheme(t)
	restoreTUIKeybindings(t)
	tui.SetThemeByName("dark")
	_ = DefaultKeybindingsManager()

	mgr := jobs.NewManager()
	doneSub := mgr.Add(jobs.JobSpec{
		IDPrefix:  "sa",
		Kind:      jobs.KindSubagent,
		Role:      "Reviewer",
		AgentType: "review",
		Command:   "Review diff",
		Output:    func() string { return "[assistant] Done reviewing\n" },
	}, time.Now().Add(-10*time.Second))
	code := 0
	doneSub.End(jobs.StatusDone, &code, "[assistant] Done reviewing\n")

	mgr.Add(jobs.JobSpec{
		IDPrefix:  "sa",
		Kind:      jobs.KindSubagent,
		Role:      "Coder",
		AgentType: "coder",
		Command:   "Implement fix",
		Output:    func() string { return "[assistant] Working on it\n" },
	}, time.Now())

	hub := NewJobHubComponent(mgr, JobHubOptions{Rows: func() int { return 20 }})
	defer hub.Dispose()
	hub.HandleInput("g") // switch to Grid

	lines := hub.Render(120)
	if len(lines) != 20 {
		t.Fatalf("grid rendered %d lines, want 20", len(lines))
	}
	last := widthx.StripAnsi(lines[len(lines)-1])
	if !strings.Contains(last, "list view") || !strings.Contains(last, "close") {
		t.Fatalf("grid footer clipped or missing hints: %q", last)
	}
	if !strings.Contains(last, "m message") || !strings.Contains(last, "x stop") {
		t.Fatalf("running subagent grid footer missing message/stop hints: %q", last)
	}
	// Check penultimate line is the horizontal rule.
	if !strings.Contains(widthx.StripAnsi(lines[len(lines)-2]), "────") {
		t.Fatalf("penultimate grid line is not bottom rule: %q", widthx.StripAnsi(lines[len(lines)-2]))
	}

	// Move to ended subagent (sa1); message and stop hints must be gated off.
	hub.HandleInput("\t")
	lines = hub.Render(120)
	last = widthx.StripAnsi(lines[len(lines)-1])
	if strings.Contains(last, "m message") || strings.Contains(last, "x stop") {
		t.Fatalf("ended subagent grid footer should not show message/stop hints: %q", last)
	}
	if !strings.Contains(last, "chat/output") {
		t.Fatalf("ended subagent grid footer missing chat/output hint: %q", last)
	}
}

func TestJobHubNarrowEmptyStatesFit60Cols(t *testing.T) {
	restoreStartupTheme(t)
	restoreTUIKeybindings(t)
	tui.SetThemeByName("dark")
	_ = DefaultKeybindingsManager()

	hub := NewJobHubComponent(nil, JobHubOptions{Rows: func() int { return 12 }})
	defer hub.Dispose()

	checkWidth := func(modeName string, lines []string) {
		t.Helper()
		for i, l := range lines {
			if w := widthx.VisibleWidth(l); w > 60 {
				t.Errorf("%s line %d overflowed 60 cols (got %d): %q", modeName, i, w, widthx.StripAnsi(l))
			}
		}
	}

	// List empty state
	checkWidth("list-empty", hub.Render(60))

	// Grid empty state
	hub.HandleInput("g")
	checkWidth("grid-empty", hub.Render(60))

	// Feed empty state
	hub.HandleInput("f")
	checkWidth("feed-empty", hub.Render(60))
}

func TestJobHubGridComposePrompt(t *testing.T) {
	restoreStartupTheme(t)
	restoreTUIKeybindings(t)
	tui.SetThemeByName("dark")
	_ = DefaultKeybindingsManager()

	mgr := jobs.NewManager()
	var delivered []string
	mgr.Add(jobs.JobSpec{
		IDPrefix:  "sa",
		Kind:      jobs.KindSubagent,
		Role:      "Worker",
		AgentType: "worker",
		Command:   "Run task",
		Deliver: func(msg jobs.HubMessage) error {
			delivered = append(delivered, msg.Body)
			return nil
		},
	}, time.Now())

	hub := NewJobHubComponent(mgr, JobHubOptions{Rows: func() int { return 16 }})
	defer hub.Dispose()
	hub.HandleInput("g") // Grid mode
	hub.HandleInput("m") // start composing
	hub.HandleInput("ping grid")

	lines := hub.Render(90)
	last := widthx.StripAnsi(lines[len(lines)-1])
	if !strings.Contains(last, "message sa1: ping grid█") {
		t.Fatalf("grid compose prompt = %q, want 'message sa1: ping grid█'", last)
	}

	hub.HandleInput("\r")
	if len(delivered) != 1 || delivered[0] != "ping grid" {
		t.Fatalf("delivered = %v, want [ping grid]", delivered)
	}
}

func TestJobHubGridPaginationAnd2DNavigation(t *testing.T) {
	restoreStartupTheme(t)
	restoreTUIKeybindings(t)
	tui.SetThemeByName("dark")
	_ = DefaultKeybindingsManager()

	mgr := jobs.NewManager()
	// Add 6 subagents (newest-first in list: sa6, sa5, sa4, sa3, sa2, sa1).
	for i := 1; i <= 6; i++ {
		mgr.Add(jobs.JobSpec{
			IDPrefix:  "sa",
			Kind:      jobs.KindSubagent,
			Role:      "Agent",
			AgentType: "worker",
			Command:   "work",
		}, time.Now().Add(time.Duration(i)*time.Second))
	}

	// Width 80 (< gridBoardMinW so no board), height 18 -> bodyH=13 -> maxCols=2, maxRows=2 -> capacity=4 (2x2 grid).
	hub := NewJobHubComponent(mgr, JobHubOptions{Rows: func() int { return 18 }})
	defer hub.Dispose()
	hub.HandleInput("g")

	lines := hub.Render(80)
	if hub.lastGridCols != 2 {
		t.Fatalf("lastGridCols = %d, want 2", hub.lastGridCols)
	}
	text := widthx.StripAnsi(strings.Join(lines, "\n"))
	if !strings.Contains(text, "sa6") || !strings.Contains(text, "sa3") || strings.Contains(text, "sa2") {
		t.Fatalf("page 0 should show sa6..sa3 and not sa2:\n%s", text)
	}

	// Down moves by +lastGridCols (+2): index 0 (sa6) -> index 2 (sa4).
	hub.HandleInput("\x1b[B")
	if hub.selected != 2 || hub.selectedID != "sa4" {
		t.Fatalf("after down: selected=%d (%s), want 2 (sa4)", hub.selected, hub.selectedID)
	}

	// Right moves by +1: index 2 (sa4) -> index 3 (sa3).
	hub.HandleInput("\x1b[C")
	if hub.selected != 3 || hub.selectedID != "sa3" {
		t.Fatalf("after right: selected=%d (%s), want 3 (sa3)", hub.selected, hub.selectedID)
	}

	// Down moves by +2: index 3 -> index 5 (sa1), advancing to page 1 (sa2, sa1).
	hub.HandleInput("\x1b[B")
	if hub.selected != 5 || hub.selectedID != "sa1" {
		t.Fatalf("after second down: selected=%d (%s), want 5 (sa1)", hub.selected, hub.selectedID)
	}
	lines = hub.Render(80)
	text = widthx.StripAnsi(strings.Join(lines, "\n"))
	if !strings.Contains(text, "sa2") || !strings.Contains(text, "sa1") || strings.Contains(text, "sa6") {
		t.Fatalf("page 1 should show sa2..sa1 and not sa6:\n%s", text)
	}

	// Left moves by -1: index 5 -> index 4 (sa2).
	hub.HandleInput("\x1b[D")
	if hub.selected != 4 || hub.selectedID != "sa2" {
		t.Fatalf("after left: selected=%d (%s), want 4 (sa2)", hub.selected, hub.selectedID)
	}

	// Up moves by -2: index 4 -> index 2 (sa4).
	hub.HandleInput("\x1b[A")
	if hub.selected != 2 || hub.selectedID != "sa4" {
		t.Fatalf("after up: selected=%d (%s), want 2 (sa4)", hub.selected, hub.selectedID)
	}

	// Verify pure Go-Prove-It helpers.
	if got := gridMaxDivisionsU32(80, 28); got != 2 {
		t.Errorf("gridMaxDivisionsU32(80, 28) = %d, want 2", got)
	}
	if got := gridMaxDivisionsU32(10, 0); got != 1 {
		t.Errorf("gridMaxDivisionsU32(10, 0) = %d, want 1", got)
	}
	if got := gridPageStartU32(5, 4); got != 4 {
		t.Errorf("gridPageStartU32(5, 4) = %d, want 4", got)
	}
	if got := gridPageStartU32(5, 0); got != 0 {
		t.Errorf("gridPageStartU32(5, 0) = %d, want 0", got)
	}
	if got := shareSpan(-5, 3); len(got) != 3 || got[0] != 0 || got[1] != 0 || got[2] != 0 {
		t.Errorf("shareSpan(-5, 3) = %v, want [0 0 0]", got)
	}
}

func TestJobHubGridMultiLineDeliveredMessageDedup(t *testing.T) {
	restoreStartupTheme(t)
	tui.SetThemeByName("dark")
	th := tui.ActiveTheme()
	raw := strings.Join([]string{
		"[message] from sa2: first line",
		"[user] [Message from agent sa2, delivered by µPi]:",
		"first line duplicate",
		"second line duplicate",
		"third line duplicate",
		"[assistant] Got your message!",
	}, "\n")
	roleByID := map[string]string{"sa1": "Coder", "sa2": "Reviewer"}
	chatLines := formatPaneChatLines(th, raw, "sa1", roleByID, 60, "", tui.ColorModeTrueColor)
	joined := widthx.StripAnsi(strings.Join(chatLines, "\n"))
	for _, dup := range []string{"first line duplicate", "second line duplicate", "third line duplicate"} {
		if strings.Contains(joined, dup) {
			t.Errorf("multi-line delivered duplicate %q was not deduplicated:\n%s", dup, joined)
		}
	}
	if !strings.Contains(joined, "first line") || !strings.Contains(joined, "Got your message!") {
		t.Errorf("expected original message and assistant reply to remain:\n%s", joined)
	}
}

func TestJobHubListViewNarrowHeightKeepsFooter(t *testing.T) {
	restoreStartupTheme(t)
	restoreTUIKeybindings(t)
	tui.SetThemeByName("dark")
	_ = DefaultKeybindingsManager()

	mgr := jobs.NewManager()
	for i := 0; i < 4; i++ {
		mgr.Add(jobs.JobSpec{
			IDPrefix:  "sa",
			Kind:      jobs.KindSubagent,
			Role:      "Worker",
			AgentType: "worker",
			Command:   "do work",
		}, time.Now())
	}

	for rows := 8; rows <= 13; rows++ {
		r := rows
		hub := NewJobHubComponent(mgr, JobHubOptions{Rows: func() int { return r }})
		lines := hub.Render(100)
		if len(lines) > rows {
			hub.Dispose()
			t.Fatalf("rows=%d: rendered %d lines", rows, len(lines))
		}
		last := widthx.StripAnsi(lines[len(lines)-1])
		if !strings.Contains(last, "↑↓ select") || !strings.Contains(last, "close") {
			hub.Dispose()
			t.Errorf("rows=%d: footer clipped: %q", rows, last)
			continue
		}
		hub.HandleInput("m")
		hub.HandleInput("hi")
		composeLines := hub.Render(100)
		hub.Dispose()
		composeLast := widthx.StripAnsi(composeLines[len(composeLines)-1])
		if !strings.Contains(composeLast, "message ") || !strings.Contains(composeLast, "hi█") {
			t.Errorf("rows=%d: compose prompt clipped: %q", rows, composeLast)
		}
	}
}
