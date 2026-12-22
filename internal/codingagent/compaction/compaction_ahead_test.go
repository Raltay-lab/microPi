package compaction

import (
	"context"
	"strings"
	"testing"

	"github.com/MichaelKinsy/PiG/agent"
	"github.com/MichaelKinsy/PiG/ai"
	"github.com/MichaelKinsy/PiG/internal/codingagent"
)

// µPi (8f722e90, a72998f3): the bounds and the fit of compaction-ahead.ts.

func aheadSession(t *testing.T, turns int) (*codingagent.Session, []string) {
	t.Helper()
	session := codingagent.NewSession("ahead", t.TempDir())
	var ids []string
	for n := range turns {
		for _, message := range []agent.AgentMessage{
			{User: &agent.UserMessage{Role: "user", Content: ai.UserContentBlocks{ai.TextContent{Text: strings.Repeat("q", 4000)}}, Timestamp: int64(2 * n)}},
			{Assistant: &agent.AssistantMessage{Role: "assistant", Content: []ai.AssistantContentBlock{ai.TextContent{Text: "a"}}, StopReason: ai.StopReasonStop, Timestamp: int64(2*n + 1)}},
		} {
			id, err := session.AppendMessage(message)
			if err != nil {
				t.Fatal(err)
			}
			ids = append(ids, id)
		}
	}
	return session, ids
}

func TestCompactionAheadStartsNearTheThreshold(t *testing.T) {
	session, _ := aheadSession(t, 4)
	settings := CompactionSettings{Enabled: true, ReserveTokens: 1000, KeepRecentTokens: 1}
	started := 0
	summarize := func(CompactionPreparation) func(context.Context) (CompactionResult, error) {
		started++
		return func(context.Context) (CompactionResult, error) { return CompactionResult{Summary: "ahead"}, nil }
	}
	var ahead CompactionAhead
	update := func(tokens int, settings CompactionSettings) bool {
		return ahead.Update(AheadUpdate{ContextTokens: tokens, ContextWindow: 100_000, Session: session, Branch: func() []codingagent.SessionEntry { return session.GetBranch() }, Settings: settings, Summarize: summarize})
	}
	// Threshold 99,000: the summary starts above 84,150, and the threshold is the limit.
	if update(84_150, settings) || started != 0 {
		t.Fatalf("started %d at 84,150", started)
	}
	// A context so small that the kept part alone would be near the threshold again makes none.
	if update(90_000, CompactionSettings{Enabled: true, ReserveTokens: 1000, KeepRecentTokens: 45_000}) || started != 0 {
		t.Fatalf("started %d with keepRecentTokens 45,000", started)
	}
	if !update(90_000, settings) || started != 1 {
		t.Fatalf("started %d at 90,000, want 1 that the compaction waits for", started)
	}
	ahead.Wait(t.Context())
	// Made: the compaction no longer waits, and takes it.
	if update(95_000, settings) || started != 1 {
		t.Fatalf("started %d, or waits for a summary already made", started)
	}
	if result := ahead.Take(t.Context(), session, session.GetBranch(), settings); result == nil || result.Summary != "ahead" {
		t.Fatalf("taken %+v", result)
	}
	if ahead.Pending() {
		t.Fatal("taken twice")
	}
}

func TestCompactionAheadFitsUntilWhatItCoversChanges(t *testing.T) {
	settings := CompactionSettings{Enabled: true, ReserveTokens: 1000, KeepRecentTokens: 1}
	start := func(t *testing.T) (*CompactionAhead, *codingagent.Session, []string) {
		session, ids := aheadSession(t, 4)
		ahead := &CompactionAhead{}
		ahead.Update(AheadUpdate{ContextTokens: 90_000, ContextWindow: 100_000, Session: session, Branch: func() []codingagent.SessionEntry { return session.GetBranch() }, Settings: settings,
			Summarize: func(CompactionPreparation) func(context.Context) (CompactionResult, error) {
				return func(context.Context) (CompactionResult, error) { return CompactionResult{Summary: "ahead"}, nil }
			}})
		ahead.Wait(t.Context())
		return ahead, session, ids
	}
	t.Run("an edit of a kept entry", func(t *testing.T) {
		ahead, session, ids := start(t)
		if _, err := session.AppendContextEdit(ids[len(ids)-1], nil); err != nil {
			t.Fatal(err)
		}
		if ahead.Take(t.Context(), session, session.GetBranch(), settings) == nil {
			t.Fatal("an edit of the kept part dropped the summary")
		}
	})
	t.Run("an edit of a summarized entry", func(t *testing.T) {
		ahead, session, ids := start(t)
		if _, err := session.AppendContextEdit(ids[0], nil); err != nil {
			t.Fatal(err)
		}
		if ahead.Take(t.Context(), session, session.GetBranch(), settings) != nil {
			t.Fatal("an edit of a summarized entry kept the summary")
		}
	})
	t.Run("another keepRecentTokens", func(t *testing.T) {
		ahead, session, _ := start(t)
		if ahead.Take(t.Context(), session, session.GetBranch(), CompactionSettings{Enabled: true, ReserveTokens: 1000, KeepRecentTokens: 2}) != nil {
			t.Fatal("a summary for another kept part was taken")
		}
	})
	t.Run("another session", func(t *testing.T) {
		ahead, _, _ := start(t)
		other, _ := aheadSession(t, 4)
		if ahead.Take(t.Context(), other, other.GetBranch(), settings) != nil {
			t.Fatal("a summary of another session was taken")
		}
	})
	t.Run("another maxContextTokens", func(t *testing.T) {
		for _, nextCap := range []int{80_000, 0} {
			session, _ := aheadSession(t, 4)
			capped := CompactionSettings{Enabled: true, ReserveTokens: 1000, KeepRecentTokens: 1, MaxContextTokens: 50_000}
			var ahead CompactionAhead
			ahead.Update(AheadUpdate{
				ContextTokens: 45_000,
				ContextWindow: 100_000,
				Session:       session,
				Branch:        func() []codingagent.SessionEntry { return session.GetBranch() },
				Settings:      capped,
				Summarize: func(CompactionPreparation) func(context.Context) (CompactionResult, error) {
					return func(context.Context) (CompactionResult, error) { return CompactionResult{Summary: "ahead"}, nil }
				},
			})
			ahead.Wait(t.Context())
			changed := capped
			changed.MaxContextTokens = nextCap
			if ahead.Take(t.Context(), session, session.GetBranch(), changed) != nil {
				t.Fatalf("a summary for maxContextTokens=50000 was taken with maxContextTokens=%d", nextCap)
			}
		}
	})
	t.Run("another reserveTokens", func(t *testing.T) {
		ahead, session, _ := start(t)
		changed := settings
		changed.ReserveTokens = 2000
		if ahead.Take(t.Context(), session, session.GetBranch(), changed) != nil {
			t.Fatal("a summary for another reserveTokens was taken")
		}
	})
	t.Run("another summaryMaxTokens", func(t *testing.T) {
		ahead, session, _ := start(t)
		changed := settings
		changed.SummaryMaxTokens = 12_000
		if ahead.Take(t.Context(), session, session.GetBranch(), changed) != nil {
			t.Fatal("a summary for another summaryMaxTokens was taken")
		}
	})
	t.Run("another scaleSummaryWithContextWindow", func(t *testing.T) {
		ahead, session, _ := start(t)
		changed := settings
		changed.ScaleSummaryWithContextWindow = true
		if ahead.Take(t.Context(), session, session.GetBranch(), changed) != nil {
			t.Fatal("a summary for another scaleSummaryWithContextWindow was taken")
		}
	})
	t.Run("disabled compaction", func(t *testing.T) {
		ahead, session, _ := start(t)
		changed := settings
		changed.Enabled = false
		if ahead.Take(t.Context(), session, session.GetBranch(), changed) != nil {
			t.Fatal("a summary was taken after compaction was disabled")
		}
	})
}

// µPi: guards CompactionAhead.Update cancelling stale in-flight summaries when compaction is disabled,
// when maxContextTokens is raised so ContextTokens drops below start (without calling Branch), or when ContextWindow changes.
func TestCompactionAheadInvalidatesOnSettingsOrWindowChange(t *testing.T) {
	t.Run("raising maxContextTokens below start cancels in-flight without calling Branch", func(t *testing.T) {
		session, _ := aheadSession(t, 4)
		initial := CompactionSettings{Enabled: true, ReserveTokens: 1000, KeepRecentTokens: 1, MaxContextTokens: 50_000}
		cancelled := make(chan struct{}, 1)
		var ahead CompactionAhead
		branchCalls := 0
		branchFn := func() []codingagent.SessionEntry {
			branchCalls++
			return session.GetBranch()
		}
		if !ahead.Update(AheadUpdate{
			ContextTokens: 45_000,
			ContextWindow: 200_000,
			Session:       session,
			Branch:        branchFn,
			Settings:      initial,
			Summarize: func(CompactionPreparation) func(context.Context) (CompactionResult, error) {
				return func(ctx context.Context) (CompactionResult, error) {
					<-ctx.Done()
					cancelled <- struct{}{}
					return CompactionResult{}, ctx.Err()
				}
			},
		}) {
			t.Fatal("expected initial Update to start in-flight summary")
		}
		if branchCalls != 1 {
			t.Fatalf("branchCalls = %d, want 1", branchCalls)
		}

		// Raise maxContextTokens so 45,000 is now below start: must cancel stale summary and not call Branch.
		raised := initial
		raised.MaxContextTokens = 128_000
		if ahead.Update(AheadUpdate{
			ContextTokens: 45_000,
			ContextWindow: 200_000,
			Session:       session,
			Branch:        branchFn,
			Settings:      raised,
			Summarize: func(CompactionPreparation) func(context.Context) (CompactionResult, error) {
				t.Fatal("Summarize should not be called when below start")
				return nil
			},
		}) {
			t.Fatal("expected Update below raised threshold to return false")
		}
		<-cancelled
		if ahead.Pending() {
			t.Fatal("expected Pending() == false after cancelling stale summary")
		}
		if branchCalls != 1 {
			t.Fatalf("branchCalls = %d, want 1 (Branch must not be called on early return)", branchCalls)
		}
	})

	t.Run("disabling compaction cancels in-flight summary", func(t *testing.T) {
		session, _ := aheadSession(t, 4)
		initial := CompactionSettings{Enabled: true, ReserveTokens: 1000, KeepRecentTokens: 1, MaxContextTokens: 50_000}
		cancelled := make(chan struct{}, 1)
		var ahead CompactionAhead
		if !ahead.Update(AheadUpdate{
			ContextTokens: 45_000,
			ContextWindow: 200_000,
			Session:       session,
			Branch:        func() []codingagent.SessionEntry { return session.GetBranch() },
			Settings:      initial,
			Summarize: func(CompactionPreparation) func(context.Context) (CompactionResult, error) {
				return func(ctx context.Context) (CompactionResult, error) {
					<-ctx.Done()
					cancelled <- struct{}{}
					return CompactionResult{}, ctx.Err()
				}
			},
		}) {
			t.Fatal("expected initial Update to start in-flight summary")
		}
		disabled := initial
		disabled.Enabled = false
		if ahead.Update(AheadUpdate{
			ContextTokens: 45_000,
			ContextWindow: 200_000,
			Session:       session,
			Branch: func() []codingagent.SessionEntry {
				t.Fatal("Branch must not be called when disabled")
				return nil
			},
			Settings: disabled,
		}) {
			t.Fatal("expected Update with Enabled=false to return false")
		}
		<-cancelled
		if ahead.Pending() {
			t.Fatal("expected Pending() == false after disabling compaction")
		}
	})

	t.Run("transient token dip with unchanged settings keeps pending summary", func(t *testing.T) {
		session, _ := aheadSession(t, 4)
		initial := CompactionSettings{Enabled: true, ReserveTokens: 1000, KeepRecentTokens: 1, MaxContextTokens: 50_000}
		var ahead CompactionAhead
		branchCalls := 0
		branchFn := func() []codingagent.SessionEntry {
			branchCalls++
			return session.GetBranch()
		}
		ahead.Update(AheadUpdate{
			ContextTokens: 45_000,
			ContextWindow: 200_000,
			Session:       session,
			Branch:        branchFn,
			Settings:      initial,
			Summarize: func(CompactionPreparation) func(context.Context) (CompactionResult, error) {
				return func(context.Context) (CompactionResult, error) { return CompactionResult{Summary: "kept"}, nil }
			},
		})
		ahead.Wait(t.Context())

		if ahead.Update(AheadUpdate{
			ContextTokens: 30_000,
			ContextWindow: 200_000,
			Session:       session,
			Branch:        branchFn,
			Settings:      initial,
		}) {
			t.Fatal("expected Update below start to return false")
		}
		if !ahead.Pending() {
			t.Fatal("expected unchanged settings dip below start to keep Pending() == true")
		}
		if branchCalls != 1 {
			t.Fatalf("branchCalls = %d, want 1", branchCalls)
		}
		if got := ahead.Take(t.Context(), session, session.GetBranch(), initial); got == nil || got.Summary != "kept" {
			t.Fatalf("Take after transient dip = %+v, want kept summary", got)
		}
	})

	t.Run("changing ContextWindow while above start replaces stale summary", func(t *testing.T) {
		session, _ := aheadSession(t, 4)
		settings := CompactionSettings{Enabled: true, ReserveTokens: 1000, KeepRecentTokens: 1, MaxContextTokens: 50_000}
		started := 0
		var ahead CompactionAhead
		summarize := func(CompactionPreparation) func(context.Context) (CompactionResult, error) {
			started++
			n := started
			return func(context.Context) (CompactionResult, error) {
				if n == 1 {
					return CompactionResult{Summary: "window-100k"}, nil
				}
				return CompactionResult{Summary: "window-200k"}, nil
			}
		}

		ahead.Update(AheadUpdate{
			ContextTokens: 45_000,
			ContextWindow: 100_000,
			Session:       session,
			Branch:        func() []codingagent.SessionEntry { return session.GetBranch() },
			Settings:      settings,
			Summarize:     summarize,
		})
		ahead.Wait(t.Context())
		if started != 1 {
			t.Fatalf("started = %d, want 1", started)
		}

		ahead.Update(AheadUpdate{
			ContextTokens: 45_000,
			ContextWindow: 200_000,
			Session:       session,
			Branch:        func() []codingagent.SessionEntry { return session.GetBranch() },
			Settings:      settings,
			Summarize:     summarize,
		})
		ahead.Wait(t.Context())
		if started != 2 {
			t.Fatalf("started = %d, want 2 after ContextWindow change", started)
		}
		if got := ahead.Take(t.Context(), session, session.GetBranch(), settings); got == nil || got.Summary != "window-200k" {
			t.Fatalf("Take = %+v, want window-200k", got)
		}
	})
}

func TestCachedPrefixInstructionAndKeptQuote(t *testing.T) {
	if got := cachedPrefixInstruction("", false, false, false, ""); !strings.HasPrefix(got, "The conversation above is being compacted to free context: your summary replaces all of it.\n\nDo not call any tool.") || strings.Contains(got, "<kept>") {
		t.Fatalf("instruction without a kept message: %q", got)
	}
	nonTextKept := cachedPrefixInstruction("", true, false, false, "")
	if !strings.Contains(nonTextKept, "no text to quote") || strings.Contains(nonTextKept, "<kept>") {
		t.Fatalf("instruction for non-text kept message: %q", nonTextKept)
	}
	got := cachedPrefixInstruction("[User]: go on", true, true, true, "keep the plan")
	for _, part := range []string{
		"moving completed items from \"In Progress\" to \"Done\"",
		"removing resolved blockers",
		"newer messages supersede contradictory earlier facts",
		"Do NOT copy synthetic XML checkpoint blocks",
		"That message is in the middle of a turn: include what that turn was doing up to it.",
		"First message kept:\n<kept>\n[User]: go on\n</kept>",
		cachedPrefixUpdatePrompt + "\n\nAdditional focus: keep the plan",
	} {
		if !strings.Contains(got, part) {
			t.Fatalf("instruction %q lacks %q", got, part)
		}
	}
	if strings.Contains(got, "<previous-summary>") {
		t.Fatalf("cached-prefix update instruction should not reference <previous-summary> tags: %q", got)
	}
	long := agent.AgentMessage{User: &agent.UserMessage{Role: "user", Content: ai.UserContentBlocks{ai.TextContent{Text: strings.Repeat("x", 400)}}}}
	if quote := DescribeKeptMessage(long); quote != "[User]: "+strings.Repeat("x", 300-len("[User]: "))+"..." {
		t.Fatalf("quote %q", quote)
	}
}
