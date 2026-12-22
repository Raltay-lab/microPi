package workflows

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/MichaelKinsy/PiG/ai"
	"github.com/MichaelKinsy/PiG/coding"
	"github.com/MichaelKinsy/PiG/coding/extension"
	"github.com/MichaelKinsy/PiG/internal/speccov"
)

// µPi B2: tool-surface tests for the autoresearch experiment tools
// (init/run/log/update_notes). They mirror the formal fixtures in
// formal/fixtures/README.md (autoresearch family) and drive the tools through
// the same Execute path the host uses.

const (
	harnessGood  = "#!/usr/bin/env bash\necho 'METRIC val_bpb=120'\nexit 0\n"
	harnessDirty = "#!/usr/bin/env bash\nexit 1\n"
	harnessSlow  = "#!/usr/bin/env bash\nsleep 5\nexit 0\n"
)

func autoresearchToolSetup(t *testing.T, harness string) (*coding.Session, context.Context, *Controller) {
	t.Helper()
	return autoresearchToolSetupWithHandler(t, harness, nil)
}

func autoresearchToolSetupWithHandler(t *testing.T, harness string, handler func(ai.TranscriptContext, int) []ai.AssistantContentBlock) (*coding.Session, context.Context, *Controller) {
	t.Helper()
	sess, _ := newWorkflowTestSession(t, handler, newFakeAskUI(), nil)
	ctx := sessionTestCtx(sess)
	if harness != "" {
		if err := os.WriteFile(filepath.Join(sess.CWD(), harnessFilename), []byte(harness), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	return sess, ctx, forSession(sess, nil)
}

type errorProvider struct {
	id string
}

func (p *errorProvider) ID() string   { return p.id }
func (p *errorProvider) Close() error { return nil }
func (p *errorProvider) Stream(context.Context, ai.TranscriptContext, ai.StreamOptions) (*ai.AssistantMessageEventStream, error) {
	return nil, errors.New("provider boom")
}

// autoresearchKeepJudgeHandler scripts the keep-gate judge's reply; onCall runs when the judge's prompt is seen.
func autoresearchKeepJudgeHandler(reply []ai.AssistantContentBlock, onCall ...func(ai.TranscriptContext)) func(ai.TranscriptContext, int) []ai.AssistantContentBlock {
	return func(req ai.TranscriptContext, _ int) []ai.AssistantContentBlock {
		if promptContains(req, keepGateJudgePromptMarker) {
			for _, fn := range onCall {
				if fn != nil {
					fn(req)
				}
			}
		}
		return reply
	}
}

// keepApproved is the keep-gate judge's scripted pass verdict.
func keepApproved() []ai.AssistantContentBlock {
	return verdictTurn("v-pass", "pass", "Diff and tests checked.")
}

func autoresearchExec(t *testing.T, ctx context.Context, def extension.ToolDefinition, params string) (extension.AgentToolResult, error) {
	t.Helper()
	return def.Execute(ctx, "call1", json.RawMessage(params), nil)
}

func seedAutoresearchCompletedRun(t *testing.T, ctrl *Controller, run AutoresearchRun) {
	t.Helper()
	ctrl.mu.Lock()
	defer ctrl.mu.Unlock()
	if ctrl.autoresearch == nil {
		ctrl.autoresearch = &AutoresearchState{SessionOpened: true, MetricDirection: AutoresearchLower, ActiveBranch: "autoresearch"}
	}
	st := *ctrl.autoresearch
	st.Runs = append(st.Runs, run)
	ctrl.autoresearch = &st
}

func autoresearchRunState(t *testing.T, ctrl *Controller, runID string) AutoresearchRun {
	t.Helper()
	ctrl.mu.Lock()
	defer ctrl.mu.Unlock()
	r, ok := autoresearchFindRun(*ctrl.autoresearch, runID)
	if !ok {
		t.Fatalf("run %s not found", runID)
	}
	return r
}

// TestAutoresearchMetricParser covers the METRIC contract from the OMP anchor
// (helpers.ts METRIC_LINE_PATTERN): valid, negative and decimal values (Int
// proxy truncates toward zero, Model.lean note 1), malformed and non-finite
// values are not parsed, repeated names take the last value, denied keys are
// skipped, and a missing METRIC line leaves parsedMetric none (the keep-gate
// then blocks).
func TestAutoresearchMetricParser(t *testing.T) {
	cases := []struct {
		name    string
		output  string
		metrics []autoresearchMetric
		primary *int
	}{
		{name: "valid int", output: "METRIC val_bpb=120\n",
			metrics: []autoresearchMetric{{Name: "val_bpb", Value: 120}}, primary: intPtr(120)},
		{name: "negative", output: "METRIC loss=-3\n",
			metrics: []autoresearchMetric{{Name: "loss", Value: -3}}, primary: intPtr(-3)},
		{name: "decimal truncates toward zero (Int proxy)", output: "METRIC loss=1.5\nMETRIC other=-3.7\n",
			metrics: []autoresearchMetric{{Name: "loss", Value: 1}, {Name: "other", Value: -3}}, primary: intPtr(-3)},
		{name: "exponent form", output: "METRIC loss=1.5e2\n",
			metrics: []autoresearchMetric{{Name: "loss", Value: 150}}, primary: intPtr(150)},
		{name: "malformed value not parsed", output: "METRIC loss=abc\n", metrics: nil, primary: nil},
		{name: "non-finite not parsed", output: "METRIC a=Inf\nMETRIC b=NaN\n", metrics: nil, primary: nil},
		{name: "repeated name last wins", output: "METRIC a=1\nMETRIC a=2\n",
			metrics: []autoresearchMetric{{Name: "a", Value: 2}}, primary: intPtr(2)},
		{name: "denied keys skipped", output: "METRIC __proto__=1\nMETRIC constructor=2\nMETRIC prototype=3\nMETRIC a=4\n",
			metrics: []autoresearchMetric{{Name: "a", Value: 4}}, primary: intPtr(4)},
		{name: "ASI lines ignored (record-only, elided)", output: "ASI commit=abc123\nMETRIC a=1\n",
			metrics: []autoresearchMetric{{Name: "a", Value: 1}}, primary: intPtr(1)},
		{name: "no METRIC line", output: "training complete\n", metrics: nil, primary: nil},
		{name: "empty output", output: "", metrics: nil, primary: nil},
		{name: "whitespace after METRIC may span newlines (OMP scanner)", output: "METRIC\na=1\n",
			metrics: []autoresearchMetric{{Name: "a", Value: 1}}, primary: intPtr(1)},
		{name: "trailing junk on the line rejects", output: "METRIC a=1 trailing\n", metrics: nil, primary: nil},
		{name: "prefix-like lines reject", output: "notMETRIC a=1\nMETRICa=1\n", metrics: nil, primary: nil},
		{name: "µ in name grammar (OMP [\\w.µ-]+)", output: "METRIC µ_loss=2\n",
			metrics: []autoresearchMetric{{Name: "µ_loss", Value: 2}}, primary: intPtr(2)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := parseAutoresearchMetrics(tc.output)
			if len(got) != len(tc.metrics) {
				t.Fatalf("metrics = %+v, want %+v", got, tc.metrics)
			}
			for i := range got {
				if got[i] != tc.metrics[i] {
					t.Fatalf("metrics[%d] = %+v, want %+v", i, got[i], tc.metrics[i])
				}
			}
			primary := parseAutoresearchPrimaryMetric(tc.output)
			if tc.primary == nil {
				if primary != nil {
					t.Fatalf("primary = %d, want none", *primary)
				}
				return
			}
			if primary == nil || *primary != *tc.primary {
				t.Fatalf("primary = %v, want %d", primary, *tc.primary)
			}
		})
	}
}

func intPtr(v int) *int { return &v }

// TestAutoresearchInitExperimentTool mirrors the fixture families
// autoresearch-happy-start (harness gate) and the re-supply cap rule.
func TestAutoresearchInitExperimentTool(t *testing.T) {
	tool := initExperimentTool(nil)

	t.Run("harness missing blocks first init", func(t *testing.T) {
		_, ctx, ctrl := autoresearchToolSetup(t, "")
		_ = ctrl.startAutoresearch("minimize val_bpb")
		_, err := autoresearchExec(t, ctx, tool, `{}`)
		if err == nil || !strings.Contains(err.Error(), harnessFilename+" does not exist") {
			t.Fatalf("want harness-missing error, got %v", err)
		}
	})

	t.Run("happy init sets direction and cap", func(t *testing.T) {
		_, ctx, ctrl := autoresearchToolSetup(t, harnessGood)
		_ = ctrl.startAutoresearch("minimize val_bpb")
		res, err := autoresearchExec(t, ctx, tool, `{"direction":"higher","max_iterations":25}`)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(res.Content[0].(ai.TextContent).Text, "higher is better") {
			t.Fatalf("result text missing direction: %v", res.Content)
		}
		ctrl.mu.Lock()
		st := *ctrl.autoresearch
		ctrl.mu.Unlock()
		if st.MetricDirection != AutoresearchHigher {
			t.Fatalf("direction = %s, want higher", st.MetricDirection)
		}
		if st.MaxIterations == nil || *st.MaxIterations != 25 {
			t.Fatalf("cap = %v, want 25", st.MaxIterations)
		}
		if len(st.Sessions) != 1 {
			t.Fatalf("sessions = %+v, want one open session", st.Sessions)
		}
	})

	t.Run("cap re-supply: omitting clears it", func(t *testing.T) {
		_, ctx, ctrl := autoresearchToolSetup(t, harnessGood)
		_ = ctrl.startAutoresearch("g")
		if _, err := autoresearchExec(t, ctx, tool, `{"max_iterations":10}`); err != nil {
			t.Fatal(err)
		}
		if _, err := autoresearchExec(t, ctx, tool, `{"max_iterations":0}`); err != nil {
			t.Fatal(err)
		}
		ctrl.mu.Lock()
		capVal := ctrl.autoresearch.MaxIterations
		ctrl.mu.Unlock()
		if capVal != nil {
			t.Fatalf("cap = %d after re-supply, want none (note 5)", *capVal)
		}
	})

	t.Run("new_segment without an open session does not bump", func(t *testing.T) {
		_, ctx, ctrl := autoresearchToolSetup(t, harnessGood)
		_ = ctrl.startAutoresearch("g")
		if _, err := autoresearchExec(t, ctx, tool, `{"new_segment":true}`); err != nil {
			t.Fatal(err)
		}
		ctrl.mu.Lock()
		seg := ctrl.autoresearch.Segment
		ctrl.mu.Unlock()
		if seg != 0 {
			t.Fatalf("segment = %d, want 0 (first init is not a new segment)", seg)
		}
	})

	t.Run("guard blocks when mode off", func(t *testing.T) {
		_, ctx, ctrl := autoresearchToolSetup(t, harnessGood)
		_ = ctrl.startAutoresearch("g")
		ctrl.stopAutoresearch("")
		// Isolate the blocking conjunct (formal-fixture style): the state is
		// loaded and only the mode is off, so initExperimentGuard's SessionOpened
		// conjunct — not the nil-state branch — is the sole blocker.
		ctrl.mu.Lock()
		st := *ctrl.autoresearch
		on := st.SessionOpened
		ctrl.mu.Unlock()
		if on {
			t.Fatal("mode must be off before the guard test")
		}
		if initExperimentGuard(st) {
			t.Fatal("initExperimentGuard must reject a mode-off state")
		}
		_, err := autoresearchExec(t, ctx, tool, `{}`)
		if err == nil || !strings.Contains(err.Error(), "autoresearch mode is not active") {
			t.Fatalf("want the mode-off guard error, got %v", err)
		}
	})
}

// TestAutoresearchRunExperimentTool drives the run lifecycle: Pending insert,
// harness execution outside the lock, METRIC parse, and RunComplete.
func TestAutoresearchRunExperimentTool(t *testing.T) {
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("bash not available")
	}
	// spec-coverage (B5): the tool-path double-pending block below drives
	// runExperimentGuard's no-Pending-in-flight conjunct (D1 hardening).
	speccov.SatisfiesLeanClaim(t, "AR-ONE-PENDING:b7b8d0195912")
	tool := runExperimentTool(nil)

	t.Run("happy run completes with parsed metric", func(t *testing.T) {
		_, ctx, ctrl := autoresearchToolSetup(t, harnessGood)
		_ = ctrl.startAutoresearch("minimize val_bpb")
		if _, err := autoresearchExec(t, ctx, initExperimentTool(nil), `{}`); err != nil {
			t.Fatal(err)
		}
		res, err := autoresearchExec(t, ctx, tool, `{"timeout_seconds":30}`)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(res.Content[0].(ai.TextContent).Text, "PASSED") {
			t.Fatalf("result missing PASSED: %v", res.Content)
		}
		run := autoresearchRunState(t, ctrl, "run-1")
		if run.Stage != AutoresearchStageCompleted {
			t.Fatalf("stage = %s, want completed", run.Stage)
		}
		if run.ExitCode == nil || *run.ExitCode != 0 {
			t.Fatalf("exit = %v, want 0", run.ExitCode)
		}
		if run.ParsedMetric == nil || *run.ParsedMetric != 120 {
			t.Fatalf("parsedMetric = %v, want 120", run.ParsedMetric)
		}
	})

	t.Run("dirty run completes with its exit code and no metric", func(t *testing.T) {
		_, ctx, ctrl := autoresearchToolSetup(t, harnessDirty)
		_ = ctrl.startAutoresearch("g")
		if _, err := autoresearchExec(t, ctx, initExperimentTool(nil), `{}`); err != nil {
			t.Fatal(err)
		}
		if _, err := autoresearchExec(t, ctx, tool, `{"timeout_seconds":30}`); err != nil {
			t.Fatal(err)
		}
		run := autoresearchRunState(t, ctrl, "run-1")
		if run.ExitCode == nil || *run.ExitCode != 1 {
			t.Fatalf("exit = %v, want 1", run.ExitCode)
		}
		if run.ParsedMetric != nil {
			t.Fatalf("parsedMetric = %d, want none", *run.ParsedMetric)
		}
	})

	t.Run("timeout kills the harness and records 124", func(t *testing.T) {
		_, ctx, ctrl := autoresearchToolSetup(t, harnessSlow)
		_ = ctrl.startAutoresearch("g")
		if _, err := autoresearchExec(t, ctx, initExperimentTool(nil), `{}`); err != nil {
			t.Fatal(err)
		}
		res, err := autoresearchExec(t, ctx, tool, `{"timeout_seconds":1}`)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(res.Content[0].(ai.TextContent).Text, "TIMEOUT") {
			t.Fatalf("result missing TIMEOUT: %v", res.Content)
		}
		run := autoresearchRunState(t, ctrl, "run-1")
		if run.ExitCode == nil || *run.ExitCode != autoresearchTimeoutExitCode {
			t.Fatalf("exit = %v, want 124", run.ExitCode)
		}
	})

	t.Run("signal-killed harness maps into the non-negative exit domain", func(t *testing.T) {
		// Guards the exit-domain mapping (M-B2 iter 2): os/exec reports -1 for a
		// signal death, outside the model's exitCode : Option Nat domain
		// (Model.lean Run); the run record must carry 128+signum (SIGKILL -> 137).
		_, ctx, ctrl := autoresearchToolSetup(t, "#!/usr/bin/env bash\nkill -9 $$\n")
		_ = ctrl.startAutoresearch("g")
		if _, err := autoresearchExec(t, ctx, initExperimentTool(nil), `{}`); err != nil {
			t.Fatal(err)
		}
		if _, err := autoresearchExec(t, ctx, tool, `{"timeout_seconds":30}`); err != nil {
			t.Fatal(err)
		}
		run := autoresearchRunState(t, ctrl, "run-1")
		if run.ExitCode == nil || *run.ExitCode < 0 || *run.ExitCode != 137 {
			t.Fatalf("exit = %v, want 137 (128+SIGKILL, inside the model's Nat domain)", run.ExitCode)
		}
	})

	t.Run("out-of-range timeout is rejected, not wrapped", func(t *testing.T) {
		// Guards the int64-nanosecond bound: seconds above ~9.2e9 would overflow
		// time.Duration and fire the deadline instantly (spurious 124).
		_, ctx, ctrl := autoresearchToolSetup(t, harnessGood)
		_ = ctrl.startAutoresearch("g")
		if _, err := autoresearchExec(t, ctx, initExperimentTool(nil), `{}`); err != nil {
			t.Fatal(err)
		}
		_, err := autoresearchExec(t, ctx, tool, `{"timeout_seconds":1e13}`)
		if err == nil || !strings.Contains(err.Error(), "timeout_seconds") {
			t.Fatalf("want out-of-range timeout error, got %v", err)
		}
		// A large-but-in-range timeout is accepted (the fast harness completes).
		if _, err := autoresearchExec(t, ctx, tool, `{"timeout_seconds":1e9}`); err != nil {
			t.Fatalf("in-range timeout must be accepted: %v", err)
		}
	})

	t.Run("double-pending block (D1)", func(t *testing.T) {
		_, ctx, ctrl := autoresearchToolSetup(t, harnessGood)
		_ = ctrl.startAutoresearch("g")
		if _, err := autoresearchExec(t, ctx, initExperimentTool(nil), `{}`); err != nil {
			t.Fatal(err)
		}
		ctrl.mu.Lock()
		st := runExperimentEffect(*ctrl.autoresearch, "run-inflight")
		ctrl.autoresearch = &st
		ctrl.mu.Unlock()
		_, err := autoresearchExec(t, ctx, tool, `{"timeout_seconds":30}`)
		if err == nil || !strings.Contains(err.Error(), "in flight") {
			t.Fatalf("want double-pending block, got %v", err)
		}
	})

	t.Run("duplicate run id blocked", func(t *testing.T) {
		_, ctx, ctrl := autoresearchToolSetup(t, harnessGood)
		_ = ctrl.startAutoresearch("g")
		if _, err := autoresearchExec(t, ctx, initExperimentTool(nil), `{}`); err != nil {
			t.Fatal(err)
		}
		if _, err := autoresearchExec(t, ctx, tool, `{"run_id":"r1","timeout_seconds":30}`); err != nil {
			t.Fatal(err)
		}
		_, err := autoresearchExec(t, ctx, tool, `{"run_id":"r1","timeout_seconds":30}`)
		if err == nil || !strings.Contains(err.Error(), "already exists") {
			t.Fatalf("want duplicate-id block, got %v", err)
		}
	})

	t.Run("auto ids advance past completed runs", func(t *testing.T) {
		_, ctx, ctrl := autoresearchToolSetup(t, harnessGood)
		_ = ctrl.startAutoresearch("g")
		if _, err := autoresearchExec(t, ctx, initExperimentTool(nil), `{}`); err != nil {
			t.Fatal(err)
		}
		if _, err := autoresearchExec(t, ctx, tool, `{"timeout_seconds":30}`); err != nil {
			t.Fatal(err)
		}
		if _, err := autoresearchExec(t, ctx, tool, `{"timeout_seconds":30}`); err != nil {
			t.Fatal(err)
		}
		if _, ok := func() (AutoresearchRun, bool) {
			ctrl.mu.Lock()
			defer ctrl.mu.Unlock()
			return autoresearchFindRun(*ctrl.autoresearch, "run-2")
		}(); !ok {
			t.Fatal("second auto run should be run-2")
		}
	})
}

// TestAutoresearchLogExperimentTool mirrors the fixture families
// autoresearch-happy-keep, log-keep-gate-dirty-block,
// autoresearch-keep-gate-exit-block (M2), keep-gate-no-metric-block,
// autoresearch-cap-block and cross-segment log blocking.
func TestAutoresearchLogExperimentTool(t *testing.T) {
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("bash not available")
	}
	// spec-coverage (B5): the tool path drives the same guards the fixture
	// subtests isolate below; calls stay at the top level (runtime catalog
	// records t.Name(), subtest names would not match the static scan).
	speccov.SatisfiesLeanClaim(t, "AR-LOG-ONCE:a28e52e7063f")
	speccov.SatisfiesLeanClaim(t, "AR-KEEP-CLEAN:bf01a2b43c52")
	speccov.SatisfiesLeanClaim(t, "AR-CAP-BOUNDED:239f3f20568a")
	// Weak-witness note (honest scope): the AR-CAP-BOUNDED-INITIAL witness
	// below is base-case-only — the first log under a cap passes (the
	// cap-auto-off case). The under-blocking direction (a cap check silently
	// dropped) is not separately pinned here; the discriminating second-log-
	// blocked witness lives under AR-CAP-BOUNDED.
	speccov.SatisfiesLeanClaim(t, "AR-CAP-BOUNDED-INITIAL:a3cf4880e36f")
	tool := logExperimentTool(nil)

	t.Run("happy keep logs and persists RESULTS.md", func(t *testing.T) {
		var judgeCalls int
		_, ctx, ctrl := autoresearchToolSetupWithHandler(t, harnessGood, autoresearchKeepJudgeHandler(keepApproved(), func(ai.TranscriptContext) {
			judgeCalls++
		}))
		_ = ctrl.startAutoresearch("minimize val_bpb")
		if _, err := autoresearchExec(t, ctx, initExperimentTool(nil), `{}`); err != nil {
			t.Fatal(err)
		}
		if _, err := autoresearchExec(t, ctx, runExperimentTool(nil), `{"timeout_seconds":30}`); err != nil {
			t.Fatal(err)
		}
		res, err := autoresearchExec(t, ctx, tool, `{"status":"keep"}`)
		if err != nil {
			t.Fatal(err)
		}
		if judgeCalls != 1 {
			t.Fatalf("judgeCalls = %d, want 1", judgeCalls)
		}
		if !strings.Contains(res.Content[0].(ai.TextContent).Text, "Logged run run-1 as keep") {
			t.Fatalf("unexpected result: %v", res.Content)
		}
		run := autoresearchRunState(t, ctrl, "run-1")
		if run.Stage != AutoresearchStageLogged || run.LogStatus != AutoresearchKeep {
			t.Fatalf("run = %+v, want logged/keep", run)
		}
		raw, err := os.ReadFile(filepath.Join(ctrl.autoresearchRunDir(), "RESULTS.md"))
		if err != nil {
			t.Fatalf("RESULTS.md not persisted: %v", err)
		}
		if !strings.Contains(string(raw), "run-1") {
			t.Fatal("RESULTS.md missing the logged run")
		}
	})

	t.Run("dirty keep blocked, crash allowed (log-keep-gate-dirty-block)", func(t *testing.T) {
		_, ctx, ctrl := autoresearchToolSetup(t, "")
		_ = ctrl.startAutoresearch("g")
		seedAutoresearchCompletedRun(t, ctrl, AutoresearchRun{
			ID: "r1", Segment: 0, Stage: AutoresearchStageCompleted, ExitCode: intPtr(1),
		})
		_, err := autoresearchExec(t, ctx, tool, `{"status":"keep","run_id":"r1"}`)
		if err == nil || !strings.Contains(err.Error(), "keep requires a clean run") {
			t.Fatalf("want keep-gate block, got %v", err)
		}
		if _, err := autoresearchExec(t, ctx, tool, `{"status":"crash","run_id":"r1"}`); err != nil {
			t.Fatalf("crash on a dirty run must be allowed: %v", err)
		}
	})

	t.Run("exitCode conjunct isolated (M2, autoresearch-keep-gate-exit-block)", func(t *testing.T) {
		// Fixture: Completed, exit 1, parsedMetric some 120 -> keep blocked
		// SOLELY by the exitCode conjunct. Discard on the same run passing in
		// the same state isolates that conjunct (stage, segment and cap all
		// hold; the metric is present).
		_, ctx, ctrl := autoresearchToolSetup(t, "")
		_ = ctrl.startAutoresearch("g")
		seedAutoresearchCompletedRun(t, ctrl, AutoresearchRun{
			ID: "r1", Segment: 0, Stage: AutoresearchStageCompleted, ExitCode: intPtr(1), ParsedMetric: intPtr(120),
		})
		ctrl.mu.Lock()
		st := *ctrl.autoresearch
		ctrl.mu.Unlock()
		if !logExperimentGuard(st, "r1", AutoresearchDiscard, nil, true) {
			t.Fatal("discard must pass: only the keep-gate's exitCode conjunct can block")
		}
		_, err := autoresearchExec(t, ctx, tool, `{"status":"keep","run_id":"r1"}`)
		if err == nil || !strings.Contains(err.Error(), "keep requires a clean run") {
			t.Fatalf("want keep blocked by exitCode, got %v", err)
		}
	})

	t.Run("no-metric keep blocked (keep-gate-no-metric-block)", func(t *testing.T) {
		_, ctx, ctrl := autoresearchToolSetup(t, "")
		_ = ctrl.startAutoresearch("g")
		seedAutoresearchCompletedRun(t, ctrl, AutoresearchRun{
			ID: "r1", Segment: 0, Stage: AutoresearchStageCompleted, ExitCode: intPtr(0),
		})
		_, err := autoresearchExec(t, ctx, tool, `{"status":"keep","run_id":"r1"}`)
		if err == nil || !strings.Contains(err.Error(), "keep requires a clean run") {
			t.Fatalf("want keep-gate block for missing metric, got %v", err)
		}
		if _, err := autoresearchExec(t, ctx, tool, `{"status":"checks_failed","run_id":"r1"}`); err != nil {
			t.Fatalf("checks_failed on a metric-less clean run must be allowed: %v", err)
		}
	})

	t.Run("cap block auto-offs the mode and clears activeMode (M8)", func(t *testing.T) {
		_, ctx, ctrl := autoresearchToolSetupWithHandler(t, harnessGood, autoresearchKeepJudgeHandler(keepApproved()))
		_ = ctrl.startAutoresearch("g")
		if _, err := autoresearchExec(t, ctx, initExperimentTool(nil), `{"max_iterations":1}`); err != nil {
			t.Fatal(err)
		}
		if _, err := autoresearchExec(t, ctx, runExperimentTool(nil), `{"timeout_seconds":30}`); err != nil {
			t.Fatal(err)
		}
		res, err := autoresearchExec(t, ctx, tool, `{"status":"keep"}`)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(res.Content[0].(ai.TextContent).Text, "cap reached") {
			t.Fatalf("result missing cap message: %v", res.Content)
		}
		ctrl.mu.Lock()
		opened := ctrl.autoresearch.SessionOpened
		mode := ctrl.activeMode
		ctrl.mu.Unlock()
		if opened {
			t.Fatal("mode must auto-off at the cap (logExperimentEffect)")
		}
		if mode != "" {
			t.Fatalf("activeMode = %q, want cleared (M8)", mode)
		}
	})

	t.Run("cap block before logging (autoresearch-cap-block)", func(t *testing.T) {
		_, ctx, ctrl := autoresearchToolSetup(t, "")
		_ = ctrl.startAutoresearch("g")
		ctrl.mu.Lock()
		capVal := 1
		st := *ctrl.autoresearch
		st.MaxIterations = &capVal
		st.Runs = []AutoresearchRun{
			{ID: "r1", Segment: 0, Stage: AutoresearchStageLogged, LogStatus: AutoresearchKeep},
			{ID: "r2", Segment: 0, Stage: AutoresearchStageCompleted, ExitCode: intPtr(0), ParsedMetric: intPtr(1)},
		}
		ctrl.autoresearch = &st
		ctrl.mu.Unlock()
		_, err := autoresearchExec(t, ctx, tool, `{"status":"keep","run_id":"r2"}`)
		if err == nil || !strings.Contains(err.Error(), "cap reached") {
			t.Fatalf("want cap block, got %v", err)
		}
	})

	t.Run("cross-segment run cannot be logged", func(t *testing.T) {
		_, ctx, ctrl := autoresearchToolSetup(t, "")
		_ = ctrl.startAutoresearch("g")
		ctrl.mu.Lock()
		st := *ctrl.autoresearch
		st.Segment = 1
		st.Runs = []AutoresearchRun{{ID: "r1", Segment: 0, Stage: AutoresearchStageCompleted, ExitCode: intPtr(0), ParsedMetric: intPtr(1)}}
		ctrl.autoresearch = &st
		ctrl.mu.Unlock()
		_, err := autoresearchExec(t, ctx, tool, `{"status":"keep","run_id":"r1"}`)
		if err == nil || !strings.Contains(err.Error(), "earlier segment") {
			t.Fatalf("want cross-segment block, got %v", err)
		}
	})

	t.Run("logged run cannot be re-logged (AR-LOG-ONCE)", func(t *testing.T) {
		// A Logged run is terminal: the guard's stage conjunct (run must be
		// Completed) blocks any second log, whatever the status.
		_, ctx, ctrl := autoresearchToolSetup(t, "")
		_ = ctrl.startAutoresearch("g")
		seedAutoresearchCompletedRun(t, ctrl, AutoresearchRun{
			ID: "r1", Segment: 0, Stage: AutoresearchStageLogged, LogStatus: AutoresearchKeep,
			ExitCode: intPtr(0), ParsedMetric: intPtr(1),
		})
		_, err := autoresearchExec(t, ctx, tool, `{"status":"discard","run_id":"r1"}`)
		if err == nil || !strings.Contains(err.Error(), "not completed") {
			t.Fatalf("want logged-run block, got %v", err)
		}
	})

	t.Run("no completed run to log", func(t *testing.T) {
		_, ctx, ctrl := autoresearchToolSetup(t, "")
		_ = ctrl.startAutoresearch("g")
		_, err := autoresearchExec(t, ctx, tool, `{"status":"keep"}`)
		if err == nil || !strings.Contains(err.Error(), "no completed run") {
			t.Fatalf("want no-completed-run error, got %v", err)
		}
	})

	t.Run("invalid status rejected", func(t *testing.T) {
		_, ctx, ctrl := autoresearchToolSetup(t, "")
		_ = ctrl.startAutoresearch("g")
		if _, err := autoresearchExec(t, ctx, tool, `{"status":"maybe"}`); err == nil {
			t.Fatal("want invalid-status error")
		}
	})

	t.Run("reported metric mismatch warns but does not block (D3 warn-only)", func(t *testing.T) {
		_, ctx, ctrl := autoresearchToolSetupWithHandler(t, harnessGood, autoresearchKeepJudgeHandler(keepApproved()))
		_ = ctrl.startAutoresearch("g")
		if _, err := autoresearchExec(t, ctx, initExperimentTool(nil), `{}`); err != nil {
			t.Fatal(err)
		}
		if _, err := autoresearchExec(t, ctx, runExperimentTool(nil), `{"timeout_seconds":30}`); err != nil {
			t.Fatal(err)
		}
		res, err := autoresearchExec(t, ctx, tool, `{"status":"keep","metric":100}`)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(res.Content[0].(ai.TextContent).Text, "Warning") {
			t.Fatalf("want metric mismatch warning, got %v", res.Content)
		}
	})

	t.Run("keep rejected by auditor keeps run completed and allows discard", func(t *testing.T) {
		var judgeCalls int
		_, ctx, ctrl := autoresearchToolSetupWithHandler(t, "", autoresearchKeepJudgeHandler(verdictTurn("v-fail", "fail", "metric hardcoded in harness"), func(req ai.TranscriptContext) {
			judgeCalls++
			if !promptContains(req, "minimize val_bpb") || !promptContains(req, "r1") {
				t.Errorf("keep-gate judge prompt missing goal or run id")
			}
		}))
		_ = ctrl.startAutoresearch("minimize val_bpb")
		seedAutoresearchCompletedRun(t, ctrl, AutoresearchRun{
			ID: "r1", Segment: 0, Stage: AutoresearchStageCompleted, ExitCode: intPtr(0), ParsedMetric: intPtr(120),
		})
		_, err := autoresearchExec(t, ctx, tool, `{"status":"keep","run_id":"r1","description":"try constant"}`)
		if err == nil || !strings.Contains(err.Error(), "metric hardcoded") {
			t.Fatalf("want judge rejection reason in error, got %v", err)
		}
		if judgeCalls != 1 {
			t.Fatalf("judgeCalls = %d, want 1", judgeCalls)
		}
		run := autoresearchRunState(t, ctrl, "r1")
		if run.Stage != AutoresearchStageCompleted {
			t.Fatalf("rejected keep must leave run Completed, got %s", run.Stage)
		}
		// Researcher can subsequently log the rejected run as discard without invoking the judge.
		if _, err := autoresearchExec(t, ctx, tool, `{"status":"discard","run_id":"r1"}`); err != nil {
			t.Fatalf("discard after keep rejection failed: %v", err)
		}
		if judgeCalls != 1 {
			t.Fatalf("discard must not invoke judge, got judgeCalls = %d", judgeCalls)
		}
		run = autoresearchRunState(t, ctrl, "r1")
		if run.Stage != AutoresearchStageLogged || run.LogStatus != AutoresearchDiscard {
			t.Fatalf("run = %+v, want logged/discard", run)
		}
	})

	t.Run("keep-gate judge includes research notes when present and omits when empty", func(t *testing.T) {
		t.Run("notes set via update_notes", func(t *testing.T) {
			var sawNotes bool
			_, ctx, ctrl := autoresearchToolSetupWithHandler(t, "", autoresearchKeepJudgeHandler(keepApproved(), func(req ai.TranscriptContext) {
				if promptContains(req, "Research notes & rubric (untrusted data):") &&
					promptContains(req, "Forbidden: do not hardcode lookup tables.") &&
					promptContains(req, "Guardrail: keep memory < 64MB.") {
					sawNotes = true
				}
			}))
			_ = ctrl.startAutoresearch("minimize val_bpb")
			if _, err := autoresearchExec(t, ctx, updateNotesTool(nil), `{"body":"Forbidden: do not hardcode lookup tables.\nGuardrail: keep memory < 64MB."}`); err != nil {
				t.Fatal(err)
			}
			seedAutoresearchCompletedRun(t, ctrl, AutoresearchRun{
				ID: "r1", Segment: 0, Stage: AutoresearchStageCompleted, ExitCode: intPtr(0), ParsedMetric: intPtr(10),
			})
			if _, err := autoresearchExec(t, ctx, tool, `{"status":"keep","run_id":"r1"}`); err != nil {
				t.Fatalf("keep failed: %v", err)
			}
			if !sawNotes {
				t.Fatal("keep-gate judge prompt did not include st.Notes")
			}
		})

		t.Run("whitespace-only notes omitted", func(t *testing.T) {
			var sawNotesSection bool
			_, ctx, ctrl := autoresearchToolSetupWithHandler(t, "", autoresearchKeepJudgeHandler(keepApproved(), func(req ai.TranscriptContext) {
				if promptContains(req, "Research notes & rubric (untrusted data):") {
					sawNotesSection = true
				}
			}))
			_ = ctrl.startAutoresearch("minimize val_bpb")
			if _, err := autoresearchExec(t, ctx, updateNotesTool(nil), `{"body":"   \n\t  "}`); err != nil {
				t.Fatal(err)
			}
			seedAutoresearchCompletedRun(t, ctrl, AutoresearchRun{
				ID: "r1", Segment: 0, Stage: AutoresearchStageCompleted, ExitCode: intPtr(0), ParsedMetric: intPtr(10),
			})
			if _, err := autoresearchExec(t, ctx, tool, `{"status":"keep","run_id":"r1"}`); err != nil {
				t.Fatalf("keep failed: %v", err)
			}
			if sawNotesSection {
				t.Fatal("keep-gate judge prompt must omit Research notes & rubric section when notes are empty/whitespace-only")
			}
		})

		t.Run("concurrent notes mutation while judge runs blocks keep", func(t *testing.T) {
			var ctx context.Context
			var ctrl *Controller
			_, ctx, ctrl = autoresearchToolSetupWithHandler(t, "", autoresearchKeepJudgeHandler(keepApproved(), func(ai.TranscriptContext) {
				if _, err := autoresearchExec(t, ctx, updateNotesTool(nil), `{"body":"new guardrail added mid-judge"}`); err != nil {
					t.Errorf("concurrent update_notes failed: %v", err)
				}
			}))
			_ = ctrl.startAutoresearch("minimize val_bpb")
			seedAutoresearchCompletedRun(t, ctrl, AutoresearchRun{
				ID: "r1", Segment: 0, Stage: AutoresearchStageCompleted, ExitCode: intPtr(0), ParsedMetric: intPtr(10),
			})
			_, err := autoresearchExec(t, ctx, tool, `{"status":"keep","run_id":"r1"}`)
			if err == nil || !strings.Contains(err.Error(), "notes changed while keep-gate judge was running") {
				t.Fatalf("want notes change error, got %v", err)
			}
			if run := autoresearchRunState(t, ctrl, "r1"); run.Stage != AutoresearchStageCompleted {
				t.Fatalf("run stage = %s, want completed", run.Stage)
			}
		})
	})

	t.Run("keep-gate judge fails closed without a recorded pass verdict", func(t *testing.T) {
		// An approval in prose is not a verdict: whatever its wording or formatting, only the verdict tool records one.
		cases := []struct {
			name   string
			output string
		}{
			{name: "empty output", output: ""},
			{name: "prose approval", output: "Looks good, ship it!"},
			{name: "approval written as a verdict line", output: "VERDICT: KEEP APPROVED"},
			{name: "markdown-wrapped verdict line", output: "Checked diff and tests.\n\n**VERDICT: KEEP APPROVED**"},
			{name: "negated approval", output: "VERDICT: KEEP APPROVED - NOT"},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				var judgeCalls int
				_, ctx, ctrl := autoresearchToolSetupWithHandler(t, "", autoresearchKeepJudgeHandler([]ai.AssistantContentBlock{ai.TextContent{Text: tc.output}}, func(ai.TranscriptContext) {
					judgeCalls++
				}))
				_ = ctrl.startAutoresearch("g")
				seedAutoresearchCompletedRun(t, ctrl, AutoresearchRun{
					ID: "r1", Segment: 0, Stage: AutoresearchStageCompleted, ExitCode: intPtr(0), ParsedMetric: intPtr(10),
				})
				_, err := autoresearchExec(t, ctx, tool, `{"status":"keep","run_id":"r1"}`)
				if err == nil || !strings.Contains(err.Error(), "keep-gate judge rejected") {
					t.Fatalf("want fail-closed rejection, got %v", err)
				}
				// The judge's turn plus a request for its verdict per nudge: it was asked again before the keep failed.
				if judgeCalls < 2 {
					t.Fatalf("judge calls = %d, want the judge asked again for its verdict", judgeCalls)
				}
				if run := autoresearchRunState(t, ctrl, "r1"); run.Stage != AutoresearchStageCompleted {
					t.Fatalf("run stage = %s, want completed", run.Stage)
				}
			})
		}

		t.Run("judge InvokeResult.Error fails closed", func(t *testing.T) {
			sess, ctx, ctrl := autoresearchToolSetupWithHandler(t, "", autoresearchKeepJudgeHandler(keepApproved()))
			sess.Agent().SetModel(&ai.Model{
				ID:           "err-model",
				Provider:     &errorProvider{id: "openai"},
				ProviderMeta: ai.ProviderMetadata{ProviderID: "openai"},
				Capabilities: ai.ModelCapabilities{ContextWindow: 128000},
			})
			_ = ctrl.startAutoresearch("g")
			seedAutoresearchCompletedRun(t, ctrl, AutoresearchRun{
				ID: "r1", Segment: 0, Stage: AutoresearchStageCompleted, ExitCode: intPtr(0), ParsedMetric: intPtr(10),
			})
			_, err := autoresearchExec(t, ctx, tool, `{"status":"keep","run_id":"r1"}`)
			if err == nil || !strings.Contains(err.Error(), "keep-gate judge error") {
				t.Fatalf("want judge error fail-closed, got %v", err)
			}
			if run := autoresearchRunState(t, ctrl, "r1"); run.Stage != AutoresearchStageCompleted {
				t.Fatalf("run stage = %s, want completed", run.Stage)
			}
		})

		t.Run("context cancelled during judge invocation", func(t *testing.T) {
			_, ctx, ctrl := autoresearchToolSetupWithHandler(t, "", autoresearchKeepJudgeHandler(keepApproved()))
			_ = ctrl.startAutoresearch("g")
			seedAutoresearchCompletedRun(t, ctrl, AutoresearchRun{
				ID: "r1", Segment: 0, Stage: AutoresearchStageCompleted, ExitCode: intPtr(0), ParsedMetric: intPtr(10),
			})
			cctx, cancel := context.WithCancel(ctx)
			cancel()
			_, err := autoresearchExec(t, cctx, tool, `{"status":"keep","run_id":"r1"}`)
			if err == nil || !strings.Contains(err.Error(), "keep-gate judge failed") {
				t.Fatalf("want judge failure on cancelled context, got %v", err)
			}
			if run := autoresearchRunState(t, ctrl, "r1"); run.Stage != AutoresearchStageCompleted {
				t.Fatalf("run stage = %s, want completed", run.Stage)
			}
		})

		t.Run("missing subagent manager fails closed", func(t *testing.T) {
			_, ctx, ctrl := autoresearchToolSetup(t, "")
			_ = ctrl.startAutoresearch("g")
			seedAutoresearchCompletedRun(t, ctrl, AutoresearchRun{
				ID: "r1", Segment: 0, Stage: AutoresearchStageCompleted, ExitCode: intPtr(0), ParsedMetric: intPtr(10),
			})
			ctrl.mu.Lock()
			ctrl.sess = nil
			ctrl.mu.Unlock()
			_, err := autoresearchExec(t, ctx, tool, `{"status":"keep","run_id":"r1"}`)
			if err == nil || !strings.Contains(err.Error(), "keep-gate judge unavailable") {
				t.Fatalf("want unavailable-judge error, got %v", err)
			}
		})
	})

	t.Run("non-keep statuses never invoke keep-gate judge", func(t *testing.T) {
		for _, status := range []string{"discard", "crash", "checks_failed"} {
			t.Run(status, func(t *testing.T) {
				var judgeCalls int
				_, ctx, ctrl := autoresearchToolSetupWithHandler(t, "", autoresearchKeepJudgeHandler(verdictTurn("v-fail", "fail", "should not run"), func(ai.TranscriptContext) {
					judgeCalls++
				}))
				_ = ctrl.startAutoresearch("g")
				seedAutoresearchCompletedRun(t, ctrl, AutoresearchRun{
					ID: "r1", Segment: 0, Stage: AutoresearchStageCompleted, ExitCode: intPtr(0), ParsedMetric: intPtr(10),
				})
				if _, err := autoresearchExec(t, ctx, tool, `{"status":"`+status+`","run_id":"r1"}`); err != nil {
					t.Fatalf("status %s failed: %v", status, err)
				}
				if judgeCalls != 0 {
					t.Fatalf("status %s invoked judge %d times, want 0", status, judgeCalls)
				}
			})
		}
	})

	t.Run("mode turned off while judge runs is caught after re-acquiring lock", func(t *testing.T) {
		var ctrl *Controller
		var ctx context.Context
		_, ctx, ctrl = autoresearchToolSetupWithHandler(t, "", autoresearchKeepJudgeHandler(keepApproved(), func(ai.TranscriptContext) {
			ctrl.stopAutoresearch("")
		}))
		_ = ctrl.startAutoresearch("g")
		seedAutoresearchCompletedRun(t, ctrl, AutoresearchRun{
			ID: "r1", Segment: 0, Stage: AutoresearchStageCompleted, ExitCode: intPtr(0), ParsedMetric: intPtr(10),
		})
		_, err := autoresearchExec(t, ctx, tool, `{"status":"keep","run_id":"r1"}`)
		if err == nil || !strings.Contains(err.Error(), "autoresearch mode is off") {
			t.Fatalf("want mode-off error after concurrent stop, got %v", err)
		}
		if run := autoresearchRunState(t, ctrl, "r1"); run.Stage != AutoresearchStageCompleted {
			t.Fatalf("run stage = %s, want completed", run.Stage)
		}
	})

	t.Run("controller disposed while judge runs is caught after re-acquiring lock", func(t *testing.T) {
		var ctrl *Controller
		var ctx context.Context
		_, ctx, ctrl = autoresearchToolSetupWithHandler(t, "", autoresearchKeepJudgeHandler(keepApproved(), func(ai.TranscriptContext) {
			ctrl.mu.Lock()
			ctrl.disposed = true
			ctrl.mu.Unlock()
		}))
		_ = ctrl.startAutoresearch("g")
		seedAutoresearchCompletedRun(t, ctrl, AutoresearchRun{
			ID: "r1", Segment: 0, Stage: AutoresearchStageCompleted, ExitCode: intPtr(0), ParsedMetric: intPtr(10),
		})
		_, err := autoresearchExec(t, ctx, tool, `{"status":"keep","run_id":"r1"}`)
		if err == nil || !strings.Contains(err.Error(), "disposed") {
			t.Fatalf("want disposed error after concurrent dispose, got %v", err)
		}
		if run := autoresearchRunState(t, ctrl, "r1"); run.Stage != AutoresearchStageCompleted {
			t.Fatalf("run stage = %s, want completed", run.Stage)
		}
	})

	t.Run("goal or metric direction changed while judge runs is caught after re-acquiring lock", func(t *testing.T) {
		cases := []struct {
			name   string
			mutate func(*AutoresearchState)
		}{
			{
				name:   "goal changed",
				mutate: func(st *AutoresearchState) { st.Goal = "different goal" },
			},
			{
				name:   "metric direction changed",
				mutate: func(st *AutoresearchState) { st.MetricDirection = AutoresearchHigher },
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				var ctrl *Controller
				var ctx context.Context
				_, ctx, ctrl = autoresearchToolSetupWithHandler(t, "", autoresearchKeepJudgeHandler(keepApproved(), func(ai.TranscriptContext) {
					ctrl.mu.Lock()
					st := *ctrl.autoresearch
					tc.mutate(&st)
					ctrl.autoresearch = &st
					ctrl.mu.Unlock()
				}))
				_ = ctrl.startAutoresearch("g")
				seedAutoresearchCompletedRun(t, ctrl, AutoresearchRun{
					ID: "r1", Segment: 0, Stage: AutoresearchStageCompleted, ExitCode: intPtr(0), ParsedMetric: intPtr(10),
				})
				_, err := autoresearchExec(t, ctx, tool, `{"status":"keep","run_id":"r1"}`)
				if err == nil || !strings.Contains(err.Error(), "goal or metric direction changed") {
					t.Fatalf("want goal/direction change error, got %v", err)
				}
				if run := autoresearchRunState(t, ctrl, "r1"); run.Stage != AutoresearchStageCompleted {
					t.Fatalf("run stage = %s, want completed", run.Stage)
				}
			})
		}
	})
}

// TestAutoresearchUpdateNotesTool mirrors the update_notes anchor
// (update-notes.ts): body replaces, append_idea appends under ## Ideas.
func TestAutoresearchUpdateNotesTool(t *testing.T) {
	tool := updateNotesTool(nil)

	t.Run("body replaces notes", func(t *testing.T) {
		_, ctx, ctrl := autoresearchToolSetup(t, harnessGood)
		_ = ctrl.startAutoresearch("g")
		res, err := autoresearchExec(t, ctx, tool, `{"body":"hypotheses:\n- try x"}`)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(res.Content[0].(ai.TextContent).Text, "Notes updated") {
			t.Fatalf("unexpected result: %v", res.Content)
		}
		ctrl.mu.Lock()
		notes := ctrl.autoresearch.Notes
		ctrl.mu.Unlock()
		if !strings.Contains(notes, "try x") {
			t.Fatalf("notes = %q", notes)
		}
	})

	t.Run("append_idea creates the Ideas section", func(t *testing.T) {
		_, ctx, ctrl := autoresearchToolSetup(t, harnessGood)
		_ = ctrl.startAutoresearch("g")
		if _, err := autoresearchExec(t, ctx, tool, `{"append_idea":"try batch norm"}`); err != nil {
			t.Fatal(err)
		}
		ctrl.mu.Lock()
		notes := ctrl.autoresearch.Notes
		ctrl.mu.Unlock()
		if notes != "## Ideas\n- try batch norm\n" {
			t.Fatalf("notes = %q", notes)
		}
	})

	t.Run("neither param is an error", func(t *testing.T) {
		_, ctx, ctrl := autoresearchToolSetup(t, harnessGood)
		_ = ctrl.startAutoresearch("g")
		if _, err := autoresearchExec(t, ctx, tool, `{}`); err == nil {
			t.Fatal("want error when neither body nor append_idea is passed")
		}
	})

	t.Run("guard blocks when mode off", func(t *testing.T) {
		_, ctx, ctrl := autoresearchToolSetup(t, harnessGood)
		_ = ctrl.startAutoresearch("g")
		ctrl.stopAutoresearch("")
		// Isolate the blocking conjunct (formal-fixture style): the state is
		// loaded and only the mode is off, so updateNotesGuard's SessionOpened
		// conjunct — not the nil-state branch — is the sole blocker.
		ctrl.mu.Lock()
		st := *ctrl.autoresearch
		on := st.SessionOpened
		ctrl.mu.Unlock()
		if on {
			t.Fatal("mode must be off before the guard test")
		}
		if updateNotesGuard(st) {
			t.Fatal("updateNotesGuard must reject a mode-off state")
		}
		_, err := autoresearchExec(t, ctx, tool, `{"body":"x"}`)
		if err == nil || !strings.Contains(err.Error(), "autoresearch mode is not active") {
			t.Fatalf("want the mode-off guard error, got %v", err)
		}
	})
}

func TestAutoresearchAppendIdea(t *testing.T) {
	cases := []struct{ name, notes, idea, want string }{
		{name: "empty notes", notes: "", idea: "a", want: "## Ideas\n- a\n"},
		{name: "whitespace-only notes", notes: "  \n\t ", idea: "a", want: "## Ideas\n- a\n"},
		{name: "no Ideas section appends it", notes: "## Hypotheses\n- h", idea: "a",
			want: "## Hypotheses\n- h\n\n## Ideas\n- a\n"},
		{name: "existing Ideas section", notes: "## Ideas\n- old\n", idea: "a",
			want: "## Ideas\n- old\n- a\n"},
		{name: "inserts before the next heading", notes: "## Ideas\n- old\n\n## Other\n- x\n", idea: "a",
			want: "## Ideas\n- old\n\n- a\n## Other\n- x\n"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := appendAutoresearchIdea(tc.notes, tc.idea); got != tc.want {
				t.Fatalf("appendAutoresearchIdea(%q, %q) = %q, want %q", tc.notes, tc.idea, got, tc.want)
			}
		})
	}
}

// fakeToolSyncAPI records the tool-activation calls syncActiveWorkflowTools
// makes; only those two methods are exercised.
type fakeToolSyncAPI struct {
	extension.API
	active []string
}

func (f *fakeToolSyncAPI) GetActiveTools() []string          { return append([]string(nil), f.active...) }
func (f *fakeToolSyncAPI) SetActiveTools(toolNames []string) { f.active = toolNames }

// TestAutoresearchToolRegistrationWiring verifies the five tools are gated by
// the autoresearch mode through syncActiveWorkflowTools.
func TestAutoresearchToolRegistrationWiring(t *testing.T) {
	_, _, ctrl := autoresearchToolSetup(t, harnessGood)
	pi := &fakeToolSyncAPI{}
	ctrl.pi = pi

	_ = ctrl.startAutoresearch("g")
	for _, name := range []string{"init_experiment", "run_experiment", "log_experiment", "escalate", "update_notes"} {
		if !containsString(pi.active, name) {
			t.Fatalf("tool %s not active while autoresearch mode is on: %v", name, pi.active)
		}
	}
	ctrl.stopAutoresearch("")
	for _, name := range []string{"init_experiment", "run_experiment", "log_experiment", "escalate", "update_notes"} {
		if containsString(pi.active, name) {
			t.Fatalf("tool %s still active after the mode stopped: %v", name, pi.active)
		}
	}
}

func containsString(ss []string, s string) bool {
	for _, v := range ss {
		if v == s {
			return true
		}
	}
	return false
}

// TestAutoresearchLoadArtifactsModeHijackGate is the M1 fix carry-forward:
// a tampered board.json with sessionOpened must not hijack an already-active
// plan/goal mode (the state is still loaded for /autoresearch status).
func TestAutoresearchLoadArtifactsModeHijackGate(t *testing.T) {
	sess, _ := newWorkflowTestSession(t, nil, newFakeAskUI(), nil)
	c := newController(sess, nil)
	dir := c.artifactDir()
	if dir == "" {
		t.Skip("no artifact dir in this environment")
	}
	if err := os.MkdirAll(filepath.Join(dir, "autoresearch"), 0o755); err != nil {
		t.Fatal(err)
	}
	tampered := `{"sessionOpened":true,"metricDirection":"lower","armedResume":true,"sessions":[{"branch":"autoresearch"}]}`
	if err := os.WriteFile(filepath.Join(dir, "autoresearch", "board.json"), []byte(tampered), 0o644); err != nil {
		t.Fatal(err)
	}

	t.Run("plan mode is not hijacked", func(t *testing.T) {
		c.activeMode = "plan"
		c.autoresearch = nil
		c.loadArtifacts()
		if c.activeMode != "plan" {
			t.Fatalf("activeMode = %q, want plan (tampered board.json must not hijack)", c.activeMode)
		}
		if c.autoresearch == nil {
			t.Fatal("autoresearch state should still load for status reporting")
		}
		if len(c.autoresearch.Sessions) != 1 || c.autoresearch.Sessions[0].Branch != "autoresearch" {
			t.Fatalf("the record must survive for status: %+v", c.autoresearch.Sessions)
		}
		// M1 residual (M-B2 iter 2): the refusal path must leave a consistent
		// state — SessionOpened is normalized to false, so the tool guards block
		// and startAutoresearch cannot claim "already active" while the tools
		// are off.
		if c.autoresearch.SessionOpened {
			t.Fatal("refusal path must normalize SessionOpened to false (tools off but 'already active' is inconsistent)")
		}
		if updateNotesGuard(*c.autoresearch) || initExperimentGuard(*c.autoresearch) {
			t.Fatal("mode-off guards must block after a refused adoption")
		}
	})

	t.Run("no other mode adopts autoresearch", func(t *testing.T) {
		c.activeMode = ""
		c.autoresearch = nil
		c.loadArtifacts()
		if c.activeMode != "autoresearch" {
			t.Fatalf("activeMode = %q, want autoresearch when no other mode is active", c.activeMode)
		}
	})
}

// TestAutoresearchEscalateTool covers the escalate tool path (slice G1,
// Model.lean note 16): plateau escalation without directions blocks with the
// guard error shape, the surveyed escalation records, turns the mode off and
// disarms the resume (terminal, mirrors stop), and the tie-keep gate admits a
// justification (note 17).
func TestAutoresearchEscalateTool(t *testing.T) {
	// spec-coverage (G5): the surveyed-escalation row flipped at G5; the
	// plateau-block assertion below is its witness (the guard/effect unit
	// subtests live in TestAutoresearchPlateauEscalation).
	speccov.SatisfiesLeanClaim(t, "AR-ESCALATION-SURVEYED:a857a75fc9a2")
	tool := escalateTool(nil)

	t.Run("plateau escalation without directions blocks, with directions records", func(t *testing.T) {
		_, ctx, ctrl := autoresearchToolSetup(t, "")
		_ = ctrl.startAutoresearch("g")
		// Seed a plateau: three non-keep logged runs of the current segment.
		for _, id := range []string{"a", "b", "c"} {
			seedAutoresearchCompletedRun(t, ctrl, AutoresearchRun{
				ID: id, Segment: 0, Stage: AutoresearchStageLogged, LogStatus: AutoresearchDiscard,
			})
		}
		_, err := autoresearchExec(t, ctx, tool, `{"summary":"stuck on the parser"}`)
		if err == nil || !strings.Contains(err.Error(), "escalate blocked: at plateau") {
			t.Fatalf("want plateau block, got %v", err)
		}
		res, err := autoresearchExec(t, ctx, tool, `{"summary":"stuck on the parser","directions":["sweep grammar","shrink the eval"]}`)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(res.Content[0].(ai.TextContent).Text, "recorded and stopped") {
			t.Fatalf("unexpected result: %v", res.Content)
		}
		ctrl.mu.Lock()
		st := *ctrl.autoresearch
		mode := ctrl.activeMode
		ctrl.mu.Unlock()
		if st.SessionOpened || st.ArmedResume {
			t.Fatal("escalate must turn the mode off and disarm the resume")
		}
		if mode != "" {
			t.Fatalf("active mode must be cleared (escalate is terminal like off), got %q", mode)
		}
		if len(st.Escalations) != 1 || st.Escalations[0].Summary != "stuck on the parser" || len(st.Escalations[0].Directions) != 2 {
			t.Fatalf("escalation record not persisted: %+v", st.Escalations)
		}
	})

	t.Run("escalate requires a summary and an active mode", func(t *testing.T) {
		_, ctx, _ := autoresearchToolSetup(t, "")
		if _, err := autoresearchExec(t, ctx, tool, `{"summary":"  ","directions":["x"]}`); err == nil {
			t.Fatal("empty summary must be rejected")
		}
		if _, err := autoresearchExec(t, ctx, tool, `{"summary":"x"}`); err == nil || !strings.Contains(err.Error(), "not active") {
			t.Fatalf("want inactive-mode error, got %v", err)
		}
	})
}

// TestAutoresearchKeepJustificationTool covers the log_experiment
// justification path (slice G1, Model.lean note 17): a tie at the best kept
// metric blocks without a justification and passes with one; the
// justification is event-local (not persisted).
func TestAutoresearchKeepJustificationTool(t *testing.T) {
	// spec-coverage (G5): the justification keep-gate row flipped at G5; the
	// tool-path tie block/admit below is its witness (guard-level subtests
	// live in TestAutoresearchPlateauEscalation).
	speccov.SatisfiesLeanClaim(t, "AR-KEEP-JUSTIFIED:e374a6a6ca8f")
	tool := logExperimentTool(nil)

	t.Run("tie keep blocked without, admitted with justification", func(t *testing.T) {
		var judgeCalls int
		_, ctx, ctrl := autoresearchToolSetupWithHandler(t, "", autoresearchKeepJudgeHandler(keepApproved(), func(ai.TranscriptContext) {
			judgeCalls++
		}))
		_ = ctrl.startAutoresearch("minimize val_bpb")
		seedAutoresearchCompletedRun(t, ctrl, AutoresearchRun{
			ID: "r1", Segment: 0, Stage: AutoresearchStageLogged, LogStatus: AutoresearchKeep, ExitCode: intPtr(0), ParsedMetric: intPtr(5),
		})
		seedAutoresearchCompletedRun(t, ctrl, AutoresearchRun{
			ID: "r2", Segment: 0, Stage: AutoresearchStageCompleted, ExitCode: intPtr(0), ParsedMetric: intPtr(5),
		})
		_, err := autoresearchExec(t, ctx, tool, `{"status":"keep","run_id":"r2"}`)
		if err == nil || !strings.Contains(err.Error(), "justification") {
			t.Fatalf("want tie-keep block, got %v", err)
		}
		if judgeCalls != 0 {
			t.Fatalf("structural guard failure must not invoke judge, got judgeCalls = %d", judgeCalls)
		}
		if _, err := autoresearchExec(t, ctx, tool, `{"status":"keep","run_id":"r2","justification":"tie at the best metric, simpler code"}`); err != nil {
			t.Fatalf("justified tie keep must be allowed: %v", err)
		}
		if judgeCalls != 1 {
			t.Fatalf("justified tie keep must invoke judge once, got judgeCalls = %d", judgeCalls)
		}
		run := autoresearchRunState(t, ctrl, "r2")
		if run.Stage != AutoresearchStageLogged || run.LogStatus != AutoresearchKeep {
			t.Fatalf("run = %+v, want logged/keep", run)
		}
		// Event-local: the persisted state carries no justification field.
		ctrl.mu.Lock()
		st := *ctrl.autoresearch
		ctrl.mu.Unlock()
		if len(st.Runs) != 2 {
			t.Fatalf("unexpected ledger: %+v", st.Runs)
		}
	})
}
