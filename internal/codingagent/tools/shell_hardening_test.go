package tools

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/MichaelKinsy/PiG/internal/codingagent/jobs"
)

type noOnSpawnOps struct {
	release     chan struct{}
	errToReturn error
}

func (o *noOnSpawnOps) Exec(_ context.Context, _ string, _ string, _ BashOperationsExecOptions) (BashOperationsResult, error) {
	<-o.release
	if o.errToReturn != nil {
		return BashOperationsResult{}, o.errToReturn
	}
	code := 0
	return BashOperationsResult{ExitCode: &code}, nil
}

// µPi (M1.3): invalid timeouts must be rejected before backgroundAfter even with auto-backgrounding active.
func TestBashInvalidTimeoutRejectedBeforeBackgrounding(t *testing.T) {
	mgr := jobs.NewManager()
	t.Cleanup(mgr.KillAll)

	ops := &noOnSpawnOps{release: make(chan struct{})}
	defer close(ops.release)

	tool := CreateBashTool(t.TempDir(), &BashToolOptions{
		Operations:     ops,
		BackgroundJobs: mgr,
	})

	for _, raw := range []string{
		`{"command":"echo hi","timeout":0}`,
		`{"command":"echo hi","timeout":-5}`,
		`{"command":"echo hi","timeout":9999999}`,
	} {
		res, err := tool.Execute(context.Background(), "t-bad", json.RawMessage(raw), nil)
		if err != nil {
			t.Fatalf("%s returned error: %v", raw, err)
		}
		if !res.IsError || !strings.Contains(res.Text(), "Invalid timeout") {
			t.Fatalf("%s got isError=%v text=%q, want Invalid timeout", raw, res.IsError, res.Text())
		}
	}

	// NaN / +Inf via internal executeShellTool check (JSON cannot encode NaN/Inf).
	for _, bad := range []float64{math.NaN(), math.Inf(1)} {
		if _, _, err := resolveTimeoutMs(&bad); err == nil || !strings.Contains(err.Error(), "Invalid timeout") {
			t.Fatalf("resolveTimeoutMs(%v) err=%v, want Invalid timeout", bad, err)
		}
	}
}

// µPi (H8): custom/subprocess BashOperations that omit opts.OnSpawn must still auto-background
// and never hang indefinitely (for both timeout auto-background and explicit background: true).
func TestBashAutoBackgroundWithoutOnSpawnDoesNotHang(t *testing.T) {
	t.Run("timeout auto-background", func(t *testing.T) {
		mgr := jobs.NewManager()
		t.Cleanup(mgr.KillAll)

		ops := &noOnSpawnOps{release: make(chan struct{})}
		defer close(ops.release)

		tool := CreateBashTool(t.TempDir(), &BashToolOptions{
			Operations:     ops,
			BackgroundJobs: mgr,
		})
		raw, _ := json.Marshal(map[string]any{"command": "custom-op", "timeout": 0.1})

		done := make(chan string, 1)
		go func() {
			res, err := tool.Execute(context.Background(), "no-spawn-to", raw, nil)
			if err != nil {
				done <- "ERR:" + err.Error()
				return
			}
			done <- res.Text()
		}()

		select {
		case text := <-done:
			if !strings.Contains(text, MovedToBackgroundNote) {
				t.Fatalf("expected moved to background note, got %q", text)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("command without OnSpawn hung instead of auto-backgrounding")
		}
	})

	t.Run("explicit background", func(t *testing.T) {
		mgr := jobs.NewManager()
		t.Cleanup(mgr.KillAll)

		ops := &noOnSpawnOps{release: make(chan struct{})}
		defer close(ops.release)

		tool := CreateBashTool(t.TempDir(), &BashToolOptions{
			Operations:     ops,
			BackgroundJobs: mgr,
		})
		raw, _ := json.Marshal(map[string]any{"command": "custom-bg", "background": true})

		done := make(chan string, 1)
		go func() {
			res, err := tool.Execute(context.Background(), "no-spawn-bg", raw, nil)
			if err != nil {
				done <- "ERR:" + err.Error()
				return
			}
			done <- res.Text()
		}()

		select {
		case text := <-done:
			if !strings.Contains(text, "Started in the background as job") {
				t.Fatalf("expected background start note, got %q", text)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("background:true command without OnSpawn hung indefinitely")
		}
	})
}

// µPi (H9): non-timeout errors returned after moveToBackground must be preserved on jobs.Job.Error
// and rendered by jobs.FormatJobReport.
func TestBashMoveToBackgroundPreservesNonTimeoutError(t *testing.T) {
	mgr := jobs.NewManager()
	t.Cleanup(mgr.KillAll)

	release := make(chan struct{})
	ops := &noOnSpawnOps{
		release:     release,
		errToReturn: errors.New("boom: transport reset"),
	}
	tool := CreateBashTool(t.TempDir(), &BashToolOptions{
		Operations:     ops,
		BackgroundJobs: mgr,
	})
	raw, _ := json.Marshal(map[string]any{"command": "custom-fail", "timeout": 0.05})
	if _, err := tool.Execute(context.Background(), "bg-err", raw, nil); err != nil {
		t.Fatal(err)
	}
	close(release)

	var ended []jobs.Job
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if j, ok := mgr.Get("bg1"); ok && j.Status.IsTerminal() {
			ended = []jobs.Job{j}
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if len(ended) != 1 {
		t.Fatal("background job did not terminate")
	}
	if ended[0].Error != "boom: transport reset" {
		t.Fatalf("job.Error = %q, want %q", ended[0].Error, "boom: transport reset")
	}
	report := jobs.FormatJobReport(ended)
	if !strings.Contains(report, "boom: transport reset") {
		t.Fatalf("report did not render Error: %q", report)
	}
}
