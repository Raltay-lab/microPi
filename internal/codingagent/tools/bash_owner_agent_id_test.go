//go:build !windows

package tools

// µPi: 'Hardened wait' D1 — a backgrounded bash job records the hub agent ID of the agent that spawned it
// (JobSpec.ParentID), so wait (S3) can scope jobs per agent. The root session keeps ParentID == "".

import (
	"strings"
	"testing"

	"github.com/MichaelKinsy/PiG/internal/codingagent/jobs"
)

func TestBashBackgroundJobRecordsOwnerAgentIDAsParentID(t *testing.T) {
	mgr := jobs.NewManager()
	defer mgr.KillAll()
	bt := &BashTool{CWD: t.TempDir(), BackgroundJobs: mgr, OwnerAgentID: "sub-7"}
	text, _ := runBash(t, bt, map[string]any{"command": "sleep 30", "background": true})
	if strings.Contains(text, "An automatic message will report") {
		t.Fatalf("subagent moveToBackground falsely promised auto-report: %s", text)
	}
	if want := "This job belongs to your subagent session. Call wait(on: [bg1]) before finishing your turn if you need its result."; !strings.Contains(text, want) {
		t.Fatalf("subagent moveToBackground text = %q, want substring %q", text, want)
	}
	job, ok := mgr.Get("bg1")
	if !ok {
		t.Fatal("no background job recorded")
	}
	if job.ParentID != "sub-7" {
		t.Fatalf("ParentID = %q, want %q", job.ParentID, "sub-7")
	}
}

func TestBashBackgroundJobRootSessionKeepsEmptyParentID(t *testing.T) {
	mgr := jobs.NewManager()
	defer mgr.KillAll()
	bt := &BashTool{CWD: t.TempDir(), BackgroundJobs: mgr}
	runBash(t, bt, map[string]any{"command": "sleep 30", "background": true})
	job, ok := mgr.Get("bg1")
	if !ok {
		t.Fatal("no background job recorded")
	}
	if job.ParentID != "" {
		t.Fatalf("ParentID = %q, want empty for the root session", job.ParentID)
	}
}

// ToolsOptions.HubAgentID reaches the bash and wait tools through both creation paths, and stays "" for the root session.
func TestHubAgentIDReachesBashAndWaitTools(t *testing.T) {
	for _, hubAgentID := range []string{"sub-9", ""} {
		mgr := jobs.NewManager()
		opts := &ToolsOptions{BackgroundJobs: mgr, HubAgentID: hubAgentID}

		bashTool, err := CreateTool("bash", t.TempDir(), opts)
		if err != nil {
			t.Fatal(err)
		}
		bt, ok := bashTool.(*BashTool)
		if !ok {
			t.Fatalf("bash tool is %T, want *BashTool", bashTool)
		}
		if bt.OwnerAgentID != hubAgentID {
			t.Fatalf("CreateTool bash OwnerAgentID = %q, want %q", bt.OwnerAgentID, hubAgentID)
		}

		waitTool, err := CreateTool("wait", t.TempDir(), opts)
		if err != nil {
			t.Fatal(err)
		}
		wt, ok := waitTool.(*WaitTool)
		if !ok {
			t.Fatalf("wait tool is %T, want *WaitTool", waitTool)
		}
		if wt.AgentID != hubAgentID {
			t.Fatalf("CreateTool wait AgentID = %q, want %q", wt.AgentID, hubAgentID)
		}

		var codingBash, codingWait bool
		for _, tool := range CreateCodingTools(t.TempDir(), opts) {
			switch tool.Name() {
			case "bash":
				codingBash = tool.(*BashTool).OwnerAgentID == hubAgentID
			case "wait":
				codingWait = tool.(*WaitTool).AgentID == hubAgentID
			}
		}
		if !codingBash {
			t.Fatalf("CreateCodingTools bash OwnerAgentID != %q", hubAgentID)
		}
		if !codingWait {
			t.Fatalf("CreateCodingTools wait AgentID != %q", hubAgentID)
		}
		mgr.KillAll()
	}
}
