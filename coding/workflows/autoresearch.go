package workflows

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/MichaelKinsy/PiG/coding/extension"
)

// µPi: clean-room /autoresearch workflow — Karpathy-style autonomous optimize
// loop (harness -> run -> measure -> keep/discard -> repeat). State, guards and
// effects mirror formal/Autoresearch/Model.lean 1:1 (the HARDENED semantics of
// Correspondence.md §10.2, not OMP's defects D1/D2/D3); the OMP contract of
// record is the A0 anchor table (tools/init|run|log-experiment.ts, index.ts,
// git.ts, storage.ts). This file owns B1: AutoresearchState, the /autoresearch
// command, the git branch gate, artifact persistence and the pure guard/effect
// primitives reused by B2 (tools), B3 (settle loop) and B4 (oracle differential).

const (
	// maxAutoresearchNudges mirrors Model.lean maxAutoresearchNudges (note 10),
	// the µPi settle-nudge cap analog of maxSwarmSettleNudges (swarm.go).
	maxAutoresearchNudges = 8
	// autoresearchBranchPrefix is the branch convention from Karpathy's
	// autoresearch/program.md (A0 anchor table header).
	autoresearchBranchPrefix = "autoresearch/"
	// plateauThreshold mirrors Model.lean plateauThreshold (µPi addition,
	// documented deviation — Karpathy defines none; Model.lean note 16): a
	// state with plateauStreak at or above this value is "at plateau" for the
	// escalate guard.
	plateauThreshold = 3
)

// AutoresearchDirection is the direction of the primary metric
// (Model.lean MetricDirection; OMP takes it from init_experiment,
// tools/init-experiment.ts:16-28).
type AutoresearchDirection string

const (
	AutoresearchLower  AutoresearchDirection = "lower"
	AutoresearchHigher AutoresearchDirection = "higher"
)

// AutoresearchRunStage is the run lifecycle stage (Model.lean RunStage):
// Pending -> Completed -> Logged; Logged is terminal (AR-LOG-ONCE).
type AutoresearchRunStage string

const (
	AutoresearchStagePending   AutoresearchRunStage = "pending"
	AutoresearchStageCompleted AutoresearchRunStage = "completed"
	AutoresearchStageLogged    AutoresearchRunStage = "logged"
)

// AutoresearchLogStatus is the agent-chosen log status (Model.lean LogStatus;
// OMP tool-details.ts:7: keep|discard|crash|checks_failed).
type AutoresearchLogStatus string

const (
	AutoresearchKeep         AutoresearchLogStatus = "keep"
	AutoresearchDiscard      AutoresearchLogStatus = "discard"
	AutoresearchCrash        AutoresearchLogStatus = "crash"
	AutoresearchChecksFailed AutoresearchLogStatus = "checks_failed"
)

// AutoresearchRun is one experiment run (Model.lean Run). ExitCode and
// ParsedMetric are nil until the run completes (Option Nat / Option Int in
// Lean); ParsedMetric is the Int proxy for the parsed primary metric
// (Model.lean note 1: parsing elides to parsed-or-not; Int carries a decidable
// linear order for AR-KEEP-CLEAN / AR-BEST-METRIC).
type AutoresearchRun struct {
	ID           string                `json:"id"`
	Segment      int                   `json:"segment"`
	Stage        AutoresearchRunStage  `json:"stage"`
	ExitCode     *int                  `json:"exitCode,omitempty"`
	ParsedMetric *int                  `json:"parsedMetric,omitempty"`
	LogStatus    AutoresearchLogStatus `json:"logStatus,omitempty"`
}

// AutoresearchEscalation is a surveyed escalation record (Model.lean
// Escalation; µPi addition, note 16 — Karpathy defines none): the agent's
// terminal report when it runs out of ideas — a map, not a question (tenet 4).
// Summary describes the stuck mechanism; Directions lists candidate next
// moves. The escalate guard requires Directions non-empty at plateau, so a
// recorded escalation at plateau is always surveyed.
type AutoresearchEscalation struct {
	Summary    string   `json:"summary"`
	Directions []string `json:"directions"`
}

// AutoresearchSession is a per-branch session record (Model.lean Session).
// µPi keeps one open session per branch tag; Closed marks a session ended by
// ClearAutoresearch (the D2 branch-scoping fix, AR-BRANCH-SCOPED-CLEAR).
type AutoresearchSession struct {
	Branch string `json:"branch"`
	Closed bool   `json:"closed"`
}

// AutoresearchState mirrors Model.lean State for the autoresearch-specific
// fields. The Teamwork mode flags come from the Controller (activeMode /
// teamwork / swarm snapshots); TeamworkActive and SwarmActive are
// environment-set mirrors of those flags so the guard primitives stay pure
// functions of one state value. They are not persisted (json:"-").
//
// Environment-set fields per Model.lean note 7: no modeled event writes
// ActiveBranch or PendingInput; the Controller refreshes ActiveBranch from git
// at command time, and PendingInput is reset on cold reload (it describes
// transient user typing, not durable session state).
type AutoresearchState struct {
	SessionOpened   bool                  `json:"sessionOpened"`
	Goal            string                `json:"goal,omitempty"`
	MetricDirection AutoresearchDirection `json:"metricDirection"`
	MaxIterations   *int                  `json:"maxIterations,omitempty"` // nil = no cap (Option Nat); rewritten on every InitExperiment (re-supply rule, note 5)
	Segment         int                   `json:"segment"`
	Runs            []AutoresearchRun     `json:"runs"`
	Baseline        string                `json:"baseline,omitempty"` // "" = none; single writer: NewSegment only (note 8, AR-BASELINE-STABLE)
	Notes           string                `json:"notes,omitempty"`
	ArmedResume     bool                  `json:"armedResume"`
	PendingInput    bool                  `json:"-"` // environment-set (note 7); not persisted
	NudgeCount      int                   `json:"nudgeCount"`
	BudgetStop      bool                  `json:"budgetStop"` // Model.lean budgetExhausted: one-way opaque stop (note 12)
	Sessions        []AutoresearchSession `json:"sessions"`
	ActiveBranch    string                `json:"activeBranch,omitempty"`
	// Escalations holds the surveyed escalation records appended by the
	// Escalate event (Model.lean note 16). Declared last so existing field
	// order (persistence + oracle encode order) is untouched.
	Escalations []AutoresearchEscalation `json:"escalations"`

	TeamworkActive bool `json:"-"` // environment mirror of the teamwork mode flag
	SwarmActive    bool `json:"-"` // environment mirror of the swarm mode flag
}

// ─── Structural helpers (Model.lean "Helpers" section) ──────────────────────

// autoresearchFindRun mirrors Model.lean findRun.
func autoresearchFindRun(s AutoresearchState, id string) (AutoresearchRun, bool) {
	for _, r := range s.Runs {
		if r.ID == id {
			return r, true
		}
	}
	return AutoresearchRun{}, false
}

// autoresearchPendingRunCount mirrors Model.lean pendingRunCount — the D1
// race predicate (note 3).
func autoresearchPendingRunCount(s AutoresearchState) int {
	n := 0
	for _, r := range s.Runs {
		if r.Stage == AutoresearchStagePending {
			n++
		}
	}
	return n
}

// autoresearchSegmentLoggedCount mirrors Model.lean segmentLoggedCount: the
// number of LOGGED runs in the CURRENT segment — the counter the per-segment
// iteration cap reads (tools/log-experiment.ts:213-224; AR-CAP-BOUNDED). Runs
// from older segments stay in the ledger as history but do not count.
func autoresearchSegmentLoggedCount(s AutoresearchState) int {
	n := 0
	for _, r := range s.Runs {
		if r.Stage == AutoresearchStageLogged && r.Segment == s.Segment {
			n++
		}
	}
	return n
}

// autoresearchHasOpenSessionOn mirrors Model.lean hasOpenSessionOn — the D2
// scoping predicate (note 6).
func autoresearchHasOpenSessionOn(s AutoresearchState, branch string) bool {
	for _, sess := range s.Sessions {
		if sess.Branch == branch && !sess.Closed {
			return true
		}
	}
	return false
}

// plateauStreak mirrors Model.lean plateauStreak (note 16; derived signal,
// no state field): the number of TRAILING logged runs of the CURRENT segment
// whose status is not keep. Folded from the LEDGER TAIL, stopping at the
// first keep — a trailing streak must not count runs on the far side of a
// keep. Runs outside the current segment or not Logged are skipped (the Lean
// model filters first, exactly as segmentLoggedCount reads the ledger). A
// Logged run with no status (only constructible by direct construction) counts
// as != keep.
func plateauStreak(s AutoresearchState) int {
	streak := 0
	for i := len(s.Runs) - 1; i >= 0; i-- {
		r := s.Runs[i]
		if r.Segment != s.Segment || r.Stage != AutoresearchStageLogged {
			continue
		}
		if r.LogStatus == AutoresearchKeep {
			break
		}
		streak++
	}
	return streak
}

// autoresearchBestMetric mirrors Model.lean bestMetric (AR-BEST-METRIC): the
// direction-aware fold over the KEPT runs' parsed metrics (Lower folds with
// min, Higher with max — OMP's findBestKeptMetric, state.ts:56-70).
// DERIVED, not stored: no state field. ok is false when no kept run has a
// parsed metric (Lean: none). Runs without a metric are skipped (unreachable
// for keep-logged runs under AR-KEEP-CLEAN, but the fold must stay total).
func autoresearchBestMetric(s AutoresearchState) (best int, ok bool) {
	ok = false
	for _, r := range s.Runs {
		if r.Stage != AutoresearchStageLogged || r.LogStatus != AutoresearchKeep || r.ParsedMetric == nil {
			continue
		}
		m := *r.ParsedMetric
		switch {
		case !ok:
			best, ok = m, true
		case s.MetricDirection == AutoresearchLower && m < best:
			best = m
		case s.MetricDirection == AutoresearchHigher && best < m:
			best = m
		}
	}
	return best, ok
}

// autoresearchMetricImproves mirrors Model.lean metricImproves: the
// direction-aware STRICT improvement test (Lower needs m < best, Higher needs
// best < m). An equal metric is NOT an improvement — a keep at the current
// best must carry a justification (note 17, T2 finding M1).
func autoresearchMetricImproves(dir AutoresearchDirection, best, m int) bool {
	if dir == AutoresearchLower {
		return m < best
	}
	return best < m
}

// autoresearchKeepJustificationOK mirrors Model.lean keepJustificationOK
// (note 17): a keep needs no justification when there is no prior kept run
// with a parsed metric (the first keep — nothing to improve on); otherwise it
// must either STRICTLY improve the direction-aware best or carry a
// justification. "Prior" = every kept run of the ledger: the run being logged
// is Completed (guard), so it is not among the kept runs yet. The
// justification is event-local: the effect does not persist it. A nil
// justification is Lean's none; "" is some "" and counts as present, exactly
// as in Lean.
func autoresearchKeepJustificationOK(s AutoresearchState, r AutoresearchRun, justification *string) bool {
	best, hasBest := autoresearchBestMetric(s)
	if !hasBest {
		return true
	}
	if r.ParsedMetric == nil {
		return justification != nil
	}
	return autoresearchMetricImproves(s.MetricDirection, best, *r.ParsedMetric) || justification != nil
}

// autoresearchSetRun mirrors Model.lean setRun: rewrite ALL runs with the
// matching id. Run ids are unique because runExperimentGuard rejects
// duplicates, so "all" is the one.
func autoresearchSetRun(s AutoresearchState, id string, f func(AutoresearchRun) AutoresearchRun) AutoresearchState {
	runs := make([]AutoresearchRun, len(s.Runs))
	for i, r := range s.Runs {
		if r.ID == id {
			runs[i] = f(r)
		} else {
			runs[i] = r
		}
	}
	out := s
	out.Runs = runs
	return out
}

// ─── Guard predicates (pure; 1:1 with Model.lean guards :412-472) ───────────
// Shared by production (B2 tools, B3 settle loop) and the B4 oracle
// differential, mirroring the teamwork_guards.go one-predicate-per-Lean-guard
// rule (formal/ORACLE_DESIGN.md §3.3).

// startAutoresearchGuard mirrors Model.lean startAutoresearchGuard
// (AR-MODE-EXCLUSIVITY, note 11): the autoresearch mode is not on and no
// other workflow mode (teamwork/swarm) is active. HARDENING vs OMP, which
// would tear the previous mode down via deactivateOtherModes.
func startAutoresearchGuard(s AutoresearchState) bool {
	return !s.SessionOpened && !s.TeamworkActive && !s.SwarmActive
}

// initExperimentGuard mirrors Model.lean initExperimentGuard: all tools except
// RunComplete require the mode on (OMP refuses without an active session,
// storage.ts:575-587 NO_ACTIVE_SESSION_ERROR).
func initExperimentGuard(s AutoresearchState) bool { return s.SessionOpened }

// newSegmentGuard mirrors Model.lean newSegmentGuard (mode on).
func newSegmentGuard(s AutoresearchState) bool { return s.SessionOpened }

// runExperimentGuard mirrors Model.lean runExperimentGuard (AR-ONE-PENDING,
// AR-BRANCH ledger hardening). D1 fix (note 3): no run may be in flight —
// OMP's abandonPendingRuns + insertRun are separate statements with no
// constraint or transaction (run-experiment.ts:76-82, storage.ts:425-441), so
// two overlapping run_experiment calls can leave two pending rows. Run-id
// uniqueness (iter-2 hardening): the id must be new — autoresearchSetRun
// rewrites ALL rows matching an id, so a duplicate id would let one
// LogExperiment finalize several runs at once, falsifying AR-CAP-BOUNDED and
// AR-KEEP-CLEAN.
func runExperimentGuard(s AutoresearchState, runID string) bool {
	if !s.SessionOpened || autoresearchPendingRunCount(s) > 0 {
		return false
	}
	_, found := autoresearchFindRun(s, runID)
	return !found
}

// runCompleteGuard mirrors Model.lean runCompleteGuard: the named run exists
// and is in flight (Pending). Not mode-gated — RunComplete is a hub callback,
// so a run started before `off` still completes (note 13).
func runCompleteGuard(s AutoresearchState, runID string) bool {
	r, found := autoresearchFindRun(s, runID)
	return found && r.Stage == AutoresearchStagePending
}

// logExperimentGuard mirrors Model.lean logExperimentGuard (AR-KEEP-CLEAN,
// AR-CAP-BOUNDED log-gate form, AR-LOG-ONCE). In guard order: mode on; the
// named run exists and is Completed (only a finished run can be finalized —
// OMP's pending-row requirement, log-experiment.ts:49-53, maps to the plan
// lifecycle's Completed stage); the run belongs to the CURRENT segment
// (iter-2 hardening: the cap counts the current segment's logged runs, so
// logging an old-segment run would bypass that segment's cap); keep-gate — D3
// fix (note 4): `keep` requires exit 0 AND a parsed primary metric (OMP only
// warns, log-experiment.ts:96, :154-158); keep-justification gate (note 17):
// a `keep` must additionally have no prior kept run to improve on, STRICTLY
// improve the direction-aware best, or carry a justification
// (autoresearchKeepJustificationOK); keep-judge gate (note 18): `keep`
// requires judgeApproved (blocking keeps on judge rejection; discard/crash/
// checks_failed do not); cap (note 5): when a cap is set, the segment's
// logged count must be strictly below it. Both justification (nil = Lean
// none; a missing event argument decodes to none) and judgeApproved (default
// true when omitted in oracle events) are event-local and the effect does not
// persist them.
func logExperimentGuard(s AutoresearchState, runID string, status AutoresearchLogStatus, justification *string, judgeApproved bool) bool {
	if !s.SessionOpened {
		return false
	}
	r, found := autoresearchFindRun(s, runID)
	if !found || r.Stage != AutoresearchStageCompleted || r.Segment != s.Segment {
		return false
	}
	if status == AutoresearchKeep && (r.ExitCode == nil || *r.ExitCode != 0 || r.ParsedMetric == nil ||
		!autoresearchKeepJustificationOK(s, r, justification) || !judgeApproved) {
		return false
	}
	if s.MaxIterations != nil && autoresearchSegmentLoggedCount(s) >= *s.MaxIterations {
		return false
	}
	return true
}

// updateNotesGuard mirrors Model.lean updateNotesGuard (mode on).
func updateNotesGuard(s AutoresearchState) bool { return s.SessionOpened }

// continueLoopGuard mirrors Model.lean continueLoopGuard (AR-RESUME-ARMED,
// AR-NUDGE-BOUNDED, note 9): mode on, armed, no pending user input (Stop 1 —
// pauses without leaving the mode, index.ts:254-257), no budget stop, and the
// nudge budget remaining (note 10).
func continueLoopGuard(s AutoresearchState) bool {
	return s.SessionOpened && s.ArmedResume && !s.PendingInput && !s.BudgetStop &&
		s.NudgeCount < maxAutoresearchNudges
}

// continueLoopGuardWithCap applies an optional runtime nudge cap (0 or negative
// means unbounded in the live loop; the Lean model's continueLoopGuard stays
// fixed at maxAutoresearchNudges for AR-NUDGE-BOUNDED).
func continueLoopGuardWithCap(s AutoresearchState, maxNudges int) bool {
	if !s.SessionOpened || !s.ArmedResume || s.PendingInput || s.BudgetStop {
		return false
	}
	if maxNudges > 0 && s.NudgeCount >= maxNudges {
		return false
	}
	return true
}

// stopAutoresearchGuard mirrors Model.lean stopAutoresearchGuard (mode on).
func stopAutoresearchGuard(s AutoresearchState) bool { return s.SessionOpened }

// escalateGuard mirrors Model.lean escalateGuard (note 16): mode on, and — at
// plateau (plateauStreak >= plateauThreshold) — the escalation must carry
// directions (a map, not a bare question); below the threshold any escalation
// passes. The directions are event payload, so the guard takes them (as
// runExperimentGuard takes the run id).
func escalateGuard(s AutoresearchState, directions []string) bool {
	return s.SessionOpened && (plateauStreak(s) < plateauThreshold || len(directions) > 0)
}

// clearAutoresearchGuard mirrors Model.lean clearAutoresearchGuard
// (AR-BRANCH-SCOPED-CLEAR, note 6): an open session exists on the target
// branch. The mode need not be on — `off` then `clear` is a legal route.
func clearAutoresearchGuard(s AutoresearchState, branch string) bool {
	return autoresearchHasOpenSessionOn(s, branch)
}

// budgetExhaustedGuard mirrors Model.lean budgetExhaustedGuard (mode on).
func budgetExhaustedGuard(s AutoresearchState) bool { return s.SessionOpened }

// ─── Effect functions (pure; 1:1 with Model.lean effects :480-564) ─────────
// Every effect builds fresh slices so the input state is never mutated.

// startAutoresearchEffect mirrors Model.lean startAutoresearchEffect: mode on,
// goal recorded. Loop state (runs/segment/sessions/notes) is deliberately NOT
// reset (note 11): cap-induced re-entry must preserve the run count. The Lean
// effect also forces the orchestrator flags off; the Go guard already refuses
// while a mode is active, and the Controller's single activeMode field is set
// by the caller.
func startAutoresearchEffect(s AutoresearchState, goal string) AutoresearchState {
	out := s
	out.SessionOpened = true
	out.Goal = goal
	out.ArmedResume = true
	return out
}

// initExperimentEffect mirrors Model.lean initExperimentEffect (notes 5, 9,
// 15): direction + cap rewritten on EVERY call (the cap re-supply rule — an
// omitted cap clears it, tools/init-experiment.ts:52-56,105-112), resume
// armed, nudge budget refreshed, Pending runs abandoned
// (tools/init-experiment.ts:118), and a Session record appended when the
// current branch has no open session (one open per branch, note 6).
func initExperimentEffect(s AutoresearchState, direction AutoresearchDirection, cap *int) AutoresearchState {
	runs := make([]AutoresearchRun, 0, len(s.Runs))
	for _, r := range s.Runs {
		if r.Stage != AutoresearchStagePending {
			runs = append(runs, r)
		}
	}
	out := s
	out.Runs = runs
	out.MetricDirection = direction
	out.MaxIterations = cap
	out.ArmedResume = true
	out.NudgeCount = 0
	if !autoresearchHasOpenSessionOn(out, out.ActiveBranch) {
		out.Sessions = append(append([]AutoresearchSession(nil), s.Sessions...),
			AutoresearchSession{Branch: out.ActiveBranch, Closed: false})
	}
	return out
}

// newSegmentEffect mirrors Model.lean newSegmentEffect (note 8): the ONLY
// writer of Baseline (AR-BASELINE-STABLE). The per-segment counters are
// segment-tagged on the runs, so no counter needs a reset.
func newSegmentEffect(s AutoresearchState, baseline string) AutoresearchState {
	out := s
	out.Segment++
	out.Baseline = baseline
	return out
}

// runExperimentEffect mirrors Model.lean runExperimentEffect (note 3): append
// the Pending run tagged with the current segment, arm resume, refresh the
// nudge budget.
func runExperimentEffect(s AutoresearchState, runID string) AutoresearchState {
	out := s
	out.Runs = append(append([]AutoresearchRun(nil), s.Runs...), AutoresearchRun{
		ID:      runID,
		Segment: s.Segment,
		Stage:   AutoresearchStagePending,
	})
	out.ArmedResume = true
	out.NudgeCount = 0
	return out
}

// runCompleteEffect mirrors Model.lean runCompleteEffect: Pending -> Completed
// with the harness outcome; arms the completed-but-unlogged resume
// (index.ts:260-266). The nudge budget is NOT refreshed (note 10).
func runCompleteEffect(s AutoresearchState, runID string, exitCode int, parsedMetric *int) AutoresearchState {
	out := autoresearchSetRun(s, runID, func(r AutoresearchRun) AutoresearchRun {
		r.Stage = AutoresearchStageCompleted
		r.ExitCode = &exitCode
		r.ParsedMetric = parsedMetric
		return r
	})
	out.ArmedResume = true
	return out
}

// logExperimentEffect mirrors Model.lean logExperimentEffect: Completed ->
// Logged(status) (terminal, AR-LOG-ONCE), arm resume, refresh the nudge
// budget, and — faithful to tools/log-experiment.ts:215-224 — flip the mode
// off when this log reaches the segment cap (the session record and run ledger
// survive; note 5).
func logExperimentEffect(s AutoresearchState, runID string, status AutoresearchLogStatus) AutoresearchState {
	logged := autoresearchSetRun(s, runID, func(r AutoresearchRun) AutoresearchRun {
		r.Stage = AutoresearchStageLogged
		r.LogStatus = status
		return r
	})
	capReached := logged.MaxIterations != nil && *logged.MaxIterations <= autoresearchSegmentLoggedCount(logged)
	out := logged
	out.ArmedResume = true
	out.NudgeCount = 0
	if capReached {
		out.SessionOpened = false
	}
	return out
}

// updateNotesEffect mirrors Model.lean updateNotesEffect: replace the notes
// body (tools/update-notes.ts:10-90; the append_idea variant is plumbing,
// note 15).
func updateNotesEffect(s AutoresearchState, body string) AutoresearchState {
	out := s
	out.Notes = body
	out.ArmedResume = true
	return out
}

// continueLoopEffect mirrors Model.lean continueLoopEffect: consume the arm
// (one resume per arming, note 9) and bump the nudge counter (note 10).
func continueLoopEffect(s AutoresearchState) AutoresearchState {
	out := s
	out.ArmedResume = false
	out.NudgeCount++
	return out
}

// stopAutoresearchEffect mirrors Model.lean stopAutoresearchEffect: leave the
// mode, disarm. Session records and the run ledger stay — re-entry preserves
// the run count (A0 anchor table §5).
func stopAutoresearchEffect(s AutoresearchState) AutoresearchState {
	out := s
	out.SessionOpened = false
	out.ArmedResume = false
	return out
}

// escalateEffect mirrors Model.lean escalateEffect (note 16): terminal like
// `off` — mode off and resume disarmed (an escalation ends the session, it is
// not a pause; mirrors stopAutoresearchEffect's disarm) — and appends the
// surveyed record to escalations. The session records and the run ledger stay
// for re-entry: the ledger is the raw evidence the escalation's directions map
// over.
func escalateEffect(s AutoresearchState, summary string, directions []string) AutoresearchState {
	out := s
	out.SessionOpened = false
	out.ArmedResume = false
	out.Escalations = append(append([]AutoresearchEscalation(nil), s.Escalations...),
		AutoresearchEscalation{Summary: summary, Directions: slices.Clone(directions)})
	return out
}

// clearAutoresearchEffect mirrors Model.lean clearAutoresearchEffect (note 6,
// D2 fix): close every session tagged with the target branch; stop the mode
// and disarm only when that branch is the active one. Runs/baseline/segment
// survive as the results record (tree-reset mechanics elided, note 15).
func clearAutoresearchEffect(s AutoresearchState, branch string) AutoresearchState {
	sessions := make([]AutoresearchSession, len(s.Sessions))
	for i, sess := range s.Sessions {
		if sess.Branch == branch {
			sess.Closed = true
		}
		sessions[i] = sess
	}
	out := s
	out.Sessions = sessions
	if branch == s.ActiveBranch {
		out.SessionOpened = false
		out.ArmedResume = false
	}
	return out
}

// budgetExhaustedEffect mirrors Model.lean budgetExhaustedEffect (note 12):
// ends the mode like `off` and records the flag permanently — no modeled
// event clears it, so no later resume can fire (opaque external stop, plan
// Decision 4).
func budgetExhaustedEffect(s AutoresearchState) AutoresearchState {
	out := s
	out.BudgetStop = true
	out.SessionOpened = false
	return out
}

// ─── Git branch gate (OMP git.ts:37-95, 187-207 mirror) ─────────────────────

// detectAutoresearchVCS walks up from cwd looking for a .git (directory or
// worktree file) or .jj marker. It stops at the first level carrying either
// marker, so a colocated repo reports both and a pure-jj repo reports only
// jj.
func detectAutoresearchVCS(cwd string) (hasGit, hasJJ bool) {
	dir := cwd
	for {
		if dir == "" {
			return false, false
		}
		if _, err := os.Stat(filepath.Join(dir, ".git")); err == nil {
			return true, false
		}
		if fi, err := os.Stat(filepath.Join(dir, ".jj")); err == nil && fi.IsDir() {
			return false, true
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return false, false
		}
		dir = parent
	}
}

// autoresearchSlug derives the branch tag from the goal (Karpathy's
// autoresearch/<tag> convention): lowercase, non-alphanumeric runs collapse to
// '-', capped at 40 runes; empty goals fall back to "experiment".
func autoresearchSlug(goal string) string {
	var b strings.Builder
	prevDash := true // suppress a leading dash
	for _, r := range strings.ToLower(goal) {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
			b.WriteRune(r)
			prevDash = false
		case !prevDash:
			b.WriteByte('-')
			prevDash = true
		}
	}
	out := strings.Trim(b.String(), "-")
	if runes := []rune(out); len(runes) > 40 {
		out = string(runes[:40])
	}
	if out == "" {
		out = "experiment"
	}
	return out
}

// allocateAutoresearchBranchName mirrors OMP allocateBranchName
// (git.ts:187-207): the base name, then -2, -3, ... suffixes while the name
// is taken.
func allocateAutoresearchBranchName(base string, exists func(string) bool) string {
	name := base
	for i := 2; exists(name); i++ {
		name = fmt.Sprintf("%s-%d", base, i)
	}
	return name
}

// gitCmd builds a git invocation in the session workspace. The binary is
// fixed ("git") and arguments are either literals or names derived inside the
// branch gate, so gosec G204 is a false positive at every call site.
func gitCmd(ctx context.Context, cwd string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, "git", args...) //nolint:gosec // G204: fixed git binary; args are literals or gate-derived branch names
	cmd.Dir = cwd
	return cmd
}

// currentGitBranch reads the current branch (git rev-parse --abbrev-ref HEAD,
// which yields "HEAD" on a detached head).
func currentGitBranch(ctx context.Context, cwd string) (string, error) {
	out, err := gitCmd(ctx, cwd, "rev-parse", "--abbrev-ref", "HEAD").Output()
	if err != nil {
		return "", fmt.Errorf("git rev-parse --abbrev-ref HEAD: %w", err)
	}
	return strings.TrimSpace(string(out)), nil
}

// ensureAutoresearchBranch mirrors OMP ensureAutoresearchBranch
// (git.ts:37-95, A0 anchor table §1): pure-jj refused; no VCS warns and
// continues (branch management elided); on autoresearch/* accepted; dirty
// off-branch refused; otherwise create and check out
// autoresearch/<slug>-<YYYYMMDD> with -2, -3... suffixes (allocateBranchName,
// git.ts:187-207). Returns the branch in effect, whether it was created, and
// an optional warning.
func ensureAutoresearchBranch(ctx context.Context, cwd, goal string) (branch string, created bool, warn string, err error) {
	if cwd == "" {
		return "", false, "no session workspace; continuing without branch management", nil
	}
	hasGit, hasJJ := detectAutoresearchVCS(cwd)
	if hasJJ && !hasGit {
		return "", false, "", errors.New("/autoresearch requires git; jj (Jujutsu) workspaces are not supported")
	}
	if !hasGit {
		return "", false, "no git repository found; continuing without branch management", nil
	}
	branch, err = currentGitBranch(ctx, cwd)
	if err != nil {
		return "", false, "", fmt.Errorf("/autoresearch branch gate: %w", err)
	}
	if strings.HasPrefix(branch, autoresearchBranchPrefix) {
		return branch, false, "", nil
	}
	status, err := gitCmd(ctx, cwd, "status", "--porcelain").Output()
	if err != nil {
		return "", false, "", fmt.Errorf("/autoresearch branch gate: git status: %w", err)
	}
	if strings.TrimSpace(string(status)) != "" {
		return "", false, "", errors.New("/autoresearch requires a clean tree outside autoresearch/* branches; commit or stash first")
	}
	base := fmt.Sprintf("%s%s-%s", autoresearchBranchPrefix, autoresearchSlug(goal), time.Now().Format("20060102"))
	name := allocateAutoresearchBranchName(base, func(candidate string) bool {
		return gitCmd(ctx, cwd, "show-ref", "--verify", "--quiet", "refs/heads/"+candidate).Run() == nil
	})
	if out, err := gitCmd(ctx, cwd, "checkout", "-b", name).CombinedOutput(); err != nil {
		return "", false, "", fmt.Errorf("/autoresearch branch gate: git checkout -b %s: %w: %s", name, err, strings.TrimSpace(string(out)))
	}
	return name, true, "", nil
}

// ─── Persistence (artifact dir; swarm.go/goal.go writeAtomicFile pattern) ───

// autoresearchRunDir is the workflow artifact subdirectory (mirrors
// swarmRunDir, swarm.go).
func (c *Controller) autoresearchRunDir() string {
	dir := c.artifactDir()
	if dir == "" {
		return ""
	}
	return filepath.Join(dir, "autoresearch")
}

// writeAutoresearchArtifacts persists the state as board.json (control-state
// replay, A0 anchor table §1) plus RESULTS.md. The two files are each written
// atomically but not atomically together (M6): board.json is the authoritative
// control state and RESULTS.md a derived view, so the view is written first and
// the board last — a crash between the two writes leaves the VIEW ahead of a
// stale board; readAutoresearchBoard heals any divergence (missing, stale or
// ahead) by re-rendering the view from the authoritative board on the next load.
func writeAutoresearchArtifacts(dir string, st *AutoresearchState) error {
	if dir == "" || st == nil {
		return nil
	}
	raw, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return err
	}
	if err := writeAtomicFile(filepath.Join(dir, "RESULTS.md"), []byte(renderAutoresearchResultsMarkdown(st))); err != nil {
		return err
	}
	return writeAtomicFile(filepath.Join(dir, "board.json"), raw)
}

// readAutoresearchBoard loads a persisted board.json. PendingInput is not
// persisted (transient user state); everything else — including the baseline,
// whose single writer is NewSegment (AR-BASELINE-STABLE) — replays verbatim.
// It also heals the M6 pair: RESULTS.md is derived from the board, so any
// divergent view — missing, stale or ahead of the board (e.g. from a crash
// between the pair's two writes or an external edit) — is re-rendered from
// the authoritative board on read.
func readAutoresearchBoard(dir string) (*AutoresearchState, bool) {
	raw, err := os.ReadFile(filepath.Join(dir, "board.json"))
	if err != nil {
		return nil, false
	}
	var st AutoresearchState
	if json.Unmarshal(raw, &st) != nil {
		return nil, false
	}
	st.PendingInput = false
	want := renderAutoresearchResultsMarkdown(&st)
	if got, readErr := os.ReadFile(filepath.Join(dir, "RESULTS.md")); readErr != nil || string(got) != want {
		_ = writeAtomicFile(filepath.Join(dir, "RESULTS.md"), []byte(want))
	}
	return &st, true
}

func (c *Controller) persistAutoresearchLocked() {
	if c.autoresearch == nil {
		return
	}
	_ = writeAutoresearchArtifacts(c.autoresearchRunDir(), c.autoresearch)
}

func renderAutoresearchResultsMarkdown(st *AutoresearchState) string {
	capStr := "-"
	if st.MaxIterations != nil {
		capStr = strconv.Itoa(*st.MaxIterations)
	}
	baseline := st.Baseline
	if baseline == "" {
		baseline = "-"
	}
	branch := st.ActiveBranch
	if branch == "" {
		branch = "-"
	}
	mode := "off"
	if st.SessionOpened {
		mode = "on"
	}
	var b strings.Builder
	fmt.Fprintf(&b, "# Autoresearch Results\n\n")
	fmt.Fprintf(&b, "Goal: %s\nMode: %s\nMetric direction: %s\nMax iterations (per segment): %s\nSegment: %d\nBaseline: %s\nBranch: %s\nBudget stop: %v\n\n",
		st.Goal, mode, st.MetricDirection, capStr, st.Segment, baseline, branch, st.BudgetStop)
	b.WriteString("## Notes\n\n")
	if strings.TrimSpace(st.Notes) == "" {
		b.WriteString("_No notes yet._\n")
	} else {
		b.WriteString(st.Notes + "\n")
	}
	b.WriteString("\n## Runs\n\n")
	if len(st.Runs) == 0 {
		b.WriteString("_No runs recorded._\n")
	} else {
		b.WriteString("| id | segment | stage | exit | metric | log |\n|---|---|---|---|---|---|\n")
		for _, r := range st.Runs {
			exitStr := "-"
			if r.ExitCode != nil {
				exitStr = strconv.Itoa(*r.ExitCode)
			}
			metricStr := "-"
			if r.ParsedMetric != nil {
				metricStr = strconv.Itoa(*r.ParsedMetric)
			}
			logStr := "-"
			if r.LogStatus != "" {
				logStr = string(r.LogStatus)
			}
			fmt.Fprintf(&b, "| %s | %d | %s | %s | %s | %s |\n", r.ID, r.Segment, r.Stage, exitStr, metricStr, logStr)
		}
	}
	if len(st.Sessions) > 0 {
		b.WriteString("\n## Sessions\n\n")
		for _, sess := range st.Sessions {
			state := "open"
			if sess.Closed {
				state = "closed"
			}
			fmt.Fprintf(&b, "- %s (%s)\n", sess.Branch, state)
		}
	}
	return b.String()
}

// ─── Controller lifecycle (command-driven effects) ──────────────────────────

// autoresearchAskQuestionBlockReason is the redirect returned when
// ask_question is blocked while /autoresearch is active. It must carry the
// doctrine: findings go to notes, directions go through escalate, interactivity
// returns via /autoresearch off, and NEVER STOP applies to unattended runs
// (Karpathy program.md; tenet 4: escalation is a surveyed artifact, not a
// question).
const autoresearchAskQuestionBlockReason = "ask_question is blocked while /autoresearch is active: NEVER STOP applies to unattended runs. Write findings to notes (update_notes), record directions via the escalate tool, or stop the mode with /autoresearch off to ask interactively."

// checkAutoresearchAskQuestionToolCall blocks ask_question while the
// autoresearch mode is on. A blocking question stalls an unattended loop, so
// the unattended-run semantics are enforced at the tool layer instead of hoped
// for; the redirect sends findings to notes, directions to escalate, and
// interactivity to /autoresearch off. Mode off leaves ask_question untouched.
func (c *Controller) checkAutoresearchAskQuestionToolCall(toolName string) (bool, string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.activeMode != "autoresearch" {
		return false, ""
	}
	if strings.EqualFold(strings.TrimSpace(toolName), "ask_question") {
		return true, autoresearchAskQuestionBlockReason
	}
	return false, ""
}

// autoresearchStateLocked snapshots the live state with the environment-set
// mode-flag mirrors populated, so the pure guards see the orchestrator state.
func (c *Controller) autoresearchStateLocked() AutoresearchState {
	var st AutoresearchState
	if c.autoresearch != nil {
		st = *c.autoresearch
	}
	st.TeamworkActive = c.activeMode == "teamwork" || (c.teamwork != nil && c.teamwork.snap.Active)
	st.SwarmActive = c.activeMode == "swarm" || (c.swarm != nil && c.swarm.board.Active)
	return st
}

// startAutoresearch implements the StartAutoresearch event for
// `/autoresearch <goal>`: mode-exclusivity guard (AR-MODE-EXCLUSIVITY), the
// git branch gate (OMP git.ts:37-95 mirror), then startAutoresearchEffect.
// Restart while already on is blocked (note 11); loop state is not reset.
func (c *Controller) startAutoresearch(goal string) error {
	trimmedGoal := strings.TrimSpace(goal)
	if trimmedGoal == "" {
		return errors.New("/autoresearch requires a goal: /autoresearch <goal>")
	}
	cwd := ""
	if c.sess != nil {
		cwd = c.sess.CWD()
	}

	// Phase 1: refuse before touching the repository (no branch side effects
	// on a refused start).
	c.mu.Lock()
	if c.disposed {
		c.mu.Unlock()
		return errors.New("workflow controller disposed")
	}
	prevMode := c.activeMode
	st := c.autoresearchStateLocked()
	c.mu.Unlock()
	if prevMode != "" && prevMode != "autoresearch" {
		return fmt.Errorf("/autoresearch cannot start while /%s is active — stop it first (mode exclusivity, AR-MODE-EXCLUSIVITY)", prevMode)
	}
	if st.SessionOpened {
		return errors.New("/autoresearch is already active; use /autoresearch off before restarting (note 11: restart is blocked)")
	}
	if st.TeamworkActive || st.SwarmActive {
		return errors.New("/autoresearch cannot start while /teamwork or /swarm is active (mode exclusivity, AR-MODE-EXCLUSIVITY)")
	}

	// µPi M9: the branch gate's git calls run under a bounded context; the
	// command path has no deadline of its own and a hung git must not hang it.
	gitCtx, gitCancel := autoresearchGitContext(context.Background())
	branch, created, warn, err := ensureAutoresearchBranch(gitCtx, cwd, trimmedGoal)
	gitCancel()
	if err != nil {
		return err
	}

	// Phase 2: apply startAutoresearchEffect (re-check under the lock).
	c.mu.Lock()
	if c.disposed {
		c.mu.Unlock()
		return errors.New("workflow controller disposed")
	}
	recheck := c.autoresearchStateLocked()
	if (c.activeMode != "" && c.activeMode != "autoresearch") || recheck.SessionOpened || recheck.TeamworkActive || recheck.SwarmActive {
		c.mu.Unlock()
		return errors.New("/autoresearch start re-check failed: another workflow mode took over")
	}
	if c.autoresearch == nil {
		c.autoresearch = &AutoresearchState{}
	}
	next := startAutoresearchEffect(*c.autoresearch, trimmedGoal)
	next.ActiveBranch = branch
	*c.autoresearch = next
	c.activeMode = "autoresearch"
	c.autoresearchPlanning = false
	c.autoresearchPlanGoal = ""
	c.persistAutoresearchLocked()
	ui := c.lastUI
	c.mu.Unlock()

	c.syncActiveWorkflowTools()
	c.notify()
	if ui != nil {
		if warn != "" {
			ui.Notify(warn, "warning")
		}
		if created {
			ui.Notify(fmt.Sprintf("Created and checked out autoresearch branch %s.", branch), "info")
		}
	}
	return nil
}

// stopAutoresearch implements the StopAutoresearch event for
// `/autoresearch off` (Stop 3, terminal until re-enabled): mode off, disarm;
// session records and the run ledger stay for re-entry
// (stopAutoresearchEffect; anchor table §5).
func (c *Controller) stopAutoresearch(reason string) {
	c.mu.Lock()
	// µPi M5: a disposed controller (session teardown) must not run the stop's
	// side effects — tool sync and notify race shutdown — so bail before them.
	if c.disposed || c.autoresearch == nil || !stopAutoresearchGuard(*c.autoresearch) {
		c.mu.Unlock()
		return
	}
	*c.autoresearch = stopAutoresearchEffect(*c.autoresearch)
	if c.activeMode == "autoresearch" {
		c.activeMode = ""
	}
	c.autoresearchPlanning = false
	c.autoresearchPlanGoal = ""
	c.persistAutoresearchLocked()
	ui := c.lastUI
	c.mu.Unlock()

	c.syncActiveWorkflowTools()
	c.notify()
	if ui != nil && reason != "" {
		ui.Notify("Autoresearch stopped: "+reason, "info")
	}
}

// clearAutoresearch implements the ClearAutoresearch branch event
// (AR-BRANCH-SCOPED-CLEAR, D2 fix): the target branch is read fresh from git
// (activeBranch is environment-set, note 7), only that branch's sessions are
// closed, and the mode stops only when it is the active one.
func (c *Controller) clearAutoresearch() error {
	cwd := ""
	if c.sess != nil {
		cwd = c.sess.CWD()
	}
	if cwd == "" {
		return errors.New("/autoresearch clear requires a session workspace to resolve the current branch")
	}
	// µPi M9: bounded git context, same rationale as startAutoresearch.
	gitCtx, gitCancel := autoresearchGitContext(context.Background())
	branch, err := currentGitBranch(gitCtx, cwd)
	gitCancel()
	if err != nil {
		return fmt.Errorf("/autoresearch clear: %w", err)
	}

	c.mu.Lock()
	if c.disposed || c.autoresearch == nil {
		c.mu.Unlock()
		return errors.New("no /autoresearch state")
	}
	st := *c.autoresearch
	st.ActiveBranch = branch // environment refresh before the effect's active-branch comparison
	if !clearAutoresearchGuard(st, branch) {
		c.mu.Unlock()
		return fmt.Errorf("no open /autoresearch session on branch %s", branch)
	}
	*c.autoresearch = clearAutoresearchEffect(st, branch)
	if !c.autoresearch.SessionOpened && c.activeMode == "autoresearch" {
		c.activeMode = ""
	}
	c.persistAutoresearchLocked()
	ui := c.lastUI
	c.mu.Unlock()

	c.syncActiveWorkflowTools()
	c.notify()
	if ui != nil {
		ui.Notify(fmt.Sprintf("Cleared /autoresearch sessions on branch %s (run ledger kept).", branch), "info")
	}
	return nil
}

// autoresearchStatusMessage renders the `/autoresearch status` summary.
func (c *Controller) autoresearchStatusMessage() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.autoresearch == nil {
		return "No /autoresearch session. Start one with: /autoresearch <goal>"
	}
	st := *c.autoresearch
	capStr := "none"
	if st.MaxIterations != nil {
		capStr = strconv.Itoa(*st.MaxIterations)
	}
	mode := "off"
	if st.SessionOpened {
		mode = "on"
	}
	baseline := st.Baseline
	if baseline == "" {
		baseline = "-"
	}
	return fmt.Sprintf("/autoresearch (%s): goal=%q direction=%s cap=%s segment=%d logged=%d pending=%d baseline=%s branch=%s nudges=%d/%d budgetStop=%v sessions=%d",
		mode, st.Goal, st.MetricDirection, capStr, st.Segment,
		autoresearchSegmentLoggedCount(st), autoresearchPendingRunCount(st), baseline, st.ActiveBranch,
		st.NudgeCount, maxAutoresearchNudges, st.BudgetStop, len(st.Sessions))
}

// ─── Command routing ─────────────────────────────────────────────────────────

// parseAutoresearchCommandClass classifies the /autoresearch argument (A0
// anchor table §1: `<goal>` | empty (off if on, else resume-or-fresh) | `off`
// | `status` | `clear [--keep-tree|--reset-tree]`). The clear tree flags are
// accepted but elided (tree mechanics, Model.lean note 15).
func parseAutoresearchCommandClass(args string) string {
	trimmed := strings.TrimSpace(args)
	lower := strings.ToLower(trimmed)
	switch {
	case lower == "off", lower == "stop":
		return "stop"
	case lower == "status":
		return "status"
	case lower == "clear", strings.HasPrefix(lower, "clear "):
		return "clear"
	case lower == "plan", strings.HasPrefix(lower, "plan "), strings.HasPrefix(lower, "plan\t"), strings.HasPrefix(lower, "plan\n"), strings.HasPrefix(lower, "plan\r"):
		return "plan"
	case trimmed == "":
		return "empty"
	default:
		return "start"
	}
}

// autoresearchResearcherClause is the researcher half of the Karpathy loop
// (G3 doctrine prompts): the start message and the continuation nudge carry
// it verbatim. Prompt content is elided from the Lean model (Model.lean note
// 15), so the doctrine lives Go/doc-side only — it never touches the state or
// the guards. Clause markers pinned by
// TestAutoresearchResearcherDoctrine: "NEVER STOP", "plateau", "escalate".
const autoresearchResearcherClause = "Researcher doctrine (Karpathy): freeze the PROTOCOL, not the object — " +
	"the harness command, eval set and metric are fixed, but the artifact is an open hypothesis space; " +
	"mechanism edits are first-class candidates and flow through the same run->log->keep/discard cycle. " +
	"NEVER STOP and do not pause to ask the human whether to continue. " +
	"A plateau is a stimulus, not a terminal: before escalating, work the plateau repertoire — " +
	"re-read the in-scope files for new angles, read the papers and docs they reference, combine " +
	"previous near-misses from the notes, try more radical architectural changes, or decompose the " +
	"goal into sub-metrics. " +
	"Simplicity criterion: equal-or-better with less code is a keep; a tiny gain bought with a hack is not. " +
	"Integrity rule (NO escape hatches): honor the spirit of the objective — never weaken, edit, skip, or bypass the eval harness, tests, constraints, or metric definition; never hardcode or fake measurements; never rationalize a hack as a justified keep. An honest discard or surveyed escalation always beats a gamed keep. " +
	"The only sanctioned stop is a surveyed escalation via the escalate tool: a summary of the stuck " +
	"mechanism plus directions — a map, not a question."

// autoresearchStartMessage renders the /autoresearch start user message: the
// goal plus the researcher doctrine clause (G3).
func autoresearchStartMessage(goal string) string {
	return fmt.Sprintf("Start /autoresearch for: %s\n\n%s", goal, autoresearchResearcherClause)
}

// autoresearchPlanMessage renders the interactive planning prompt for
// /autoresearch plan [<initial idea>]. Planning runs outside active
// /autoresearch mode so ask_question remains unblocked and update_notes is
// not yet active; the rubric/notes are drafted in the plan and persisted via
// update_notes only after /autoresearch <goal> starts.
func autoresearchPlanMessage(initialIdea string) string {
	header := "Plan an /autoresearch experiment"
	if idea := strings.TrimSpace(initialIdea); idea != "" {
		header += " for: " + idea
	}
	return header + ".\n\n" +
		"Do NOT start /autoresearch yet.\n\n" +
		"Step 1: Interview the user via ask_question to gather and clarify:\n" +
		"- Goal: concrete optimization objective.\n" +
		"- Primary metric: metric name, direction (`lower` or `higher`), and how `METRIC <name>=<value>` will be emitted.\n" +
		"- Optional iteration cap: per-segment `max_iterations` (or unbounded).\n" +
		"- In-scope files: allowed change surface.\n" +
		"- Guardrails, hard constraints, and forbidden techniques (drafted as the rubric/notes).\n\n" +
		"Step 2: Once answered, scaffold the `autoresearch/<slug>` branch (e.g. `autoresearch/<slug>-<YYYYMMDD>` on a clean tree) and the `autoresearch.sh` benchmark harness, and draft the rubric/notes in the plan summary (note that `update_notes` only becomes active after `/autoresearch <goal>` starts, so do NOT call `update_notes` during planning).\n\n" +
		"Step 3: Present the plan and drafted rubric/notes clearly in your final response (do NOT call `ask_question` for final confirmation — the harness will present the approval menu). Once `/autoresearch <goal>` is started, call `update_notes` to persist the agreed rubric/notes before running experiments."
}

// onAutoresearchPlanAgentSettled presents the harness-level approval menu
// after /autoresearch plan finishes a turn, mirroring onPlanAgentSettled.
func (c *Controller) onAutoresearchPlanAgentSettled(ctx context.Context) {
	if c == nil || c.pi == nil {
		return
	}
	c.mu.Lock()
	if c.disposed || !c.autoresearchPlanning {
		c.mu.Unlock()
		return
	}
	goal := strings.TrimSpace(c.autoresearchPlanGoal)
	c.mu.Unlock()

	if goal == "" {
		goal = "Autoresearch experiment"
	}
	ui := c.uiContext(ctx)
	if ui == nil {
		return
	}
	resp, err := askStructured(ctx, ui, extension.AskQuestionsRequest{
		Title: "Autoresearch Plan Ready",
		Questions: []extension.AskQuestionItem{{
			ID:           "autoresearch_plan_approval",
			Question:     "How would you like to proceed with this /autoresearch plan?",
			AllowWriteIn: true,
			Options: []extension.AskQuestionOption{
				{Label: "Start /autoresearch", Description: "Start /autoresearch mode and begin the experiment loop", Recommended: true},
				{Label: "Keep planning", Description: "Stay in planning to refine the goal, harness, or rubric"},
				{Label: "Cancel", Description: "Exit autoresearch planning without starting"},
			},
		}},
	})
	clearPlanning := func() {
		c.mu.Lock()
		c.autoresearchPlanning = false
		c.autoresearchPlanGoal = ""
		c.mu.Unlock()
	}
	if err != nil || resp.Cancelled || len(resp.Answers) == 0 {
		clearPlanning()
		return
	}
	ans := resp.Answers[0]
	if ans.Skipped {
		clearPlanning()
		return
	}
	if ans.WriteIn != "" {
		c.pi.SendUserMessage(fmt.Sprintf("Refine the /autoresearch plan based on user feedback: %s", ans.WriteIn), &extension.SendUserMessageOptions{DeliverAs: extension.DeliverAsFollowUp})
		return
	}
	if len(ans.Selected) == 0 {
		clearPlanning()
		return
	}
	switch ans.Selected[0] {
	case "Start /autoresearch":
		clearPlanning()
		if err := c.startAutoresearch(goal); err != nil {
			ui.Notify(err.Error(), "warning")
			return
		}
		c.pi.SendUserMessage(autoresearchStartMessage(goal), &extension.SendUserMessageOptions{DeliverAs: extension.DeliverAsFollowUp})
	case "Cancel":
		clearPlanning()
	default:
		// Keep planning: leave autoresearchPlanning=true for further refinement.
	}
}

func registerAutoresearchCommand(pi extension.API) {
	pi.RegisterCommand("autoresearch", extension.CommandOptions{
		Description: "Karpathy-style autonomous optimize loop (/autoresearch <goal> | plan [<idea>] | status | off | clear)",
		Group:       "Workflow",
		Handler: func(ctx context.Context, args string) error {
			ctrl, err := controllerFromCtx(ctx, pi)
			if err != nil {
				return err
			}
			ui := ctrl.uiContext(ctx)
			switch parseAutoresearchCommandClass(args) {
			case "stop":
				ctrl.stopAutoresearch("Stopped by user")
				return nil
			case "status":
				if ui != nil {
					ui.Notify(ctrl.autoresearchStatusMessage(), "info")
				}
				return nil
			case "clear":
				if err := ctrl.clearAutoresearch(); err != nil {
					if ui != nil {
						ui.Notify(err.Error(), "warning")
					}
					return err
				}
				return nil
			case "plan":
				trimmed := strings.TrimSpace(args)
				initialIdea := strings.TrimSpace(trimmed[len("plan"):])
				ctrl.mu.Lock()
				otherMode := ""
				if ctrl.activeMode != "" && ctrl.activeMode != "autoresearch" {
					otherMode = ctrl.activeMode
				}
				active := ctrl.activeMode == "autoresearch" || (ctrl.autoresearch != nil && ctrl.autoresearch.SessionOpened)
				if !active && otherMode == "" {
					ctrl.autoresearchPlanning = true
					ctrl.autoresearchPlanGoal = initialIdea
				}
				ctrl.mu.Unlock()
				if otherMode != "" {
					msg := fmt.Sprintf("/autoresearch plan cannot run while /%s is active; stop it first", otherMode)
					if ui != nil {
						ui.Notify(msg, "warning")
					}
					return errors.New(msg)
				}
				if active {
					const msg = "/autoresearch plan cannot run while /autoresearch is active; use /autoresearch off first"
					if ui != nil {
						ui.Notify(msg, "warning")
					}
					return errors.New(msg)
				}
				pi.SendUserMessage(autoresearchPlanMessage(initialIdea), &extension.SendUserMessageOptions{DeliverAs: extension.DeliverAsFollowUp})
				return nil
			case "empty":
				// OMP empty-arg route (index.ts:150-153): off if on, else
				// resume-or-fresh — resume re-enters the saved goal (the model
				// expresses it as Stop then Start, note 11).
				ctrl.mu.Lock()
				on := ctrl.autoresearch != nil && ctrl.autoresearch.SessionOpened
				savedGoal := ""
				if ctrl.autoresearch != nil {
					savedGoal = ctrl.autoresearch.Goal
				}
				ctrl.mu.Unlock()
				if on {
					ctrl.stopAutoresearch("Stopped by user")
					return nil
				}
				if savedGoal != "" {
					return ctrl.startAutoresearch(savedGoal)
				}
				if ui != nil {
					ui.Notify("No active /autoresearch. Usage: /autoresearch <goal>", "info")
				}
				return nil
			default:
				goal := strings.TrimSpace(args)
				if err := ctrl.startAutoresearch(goal); err != nil {
					if ui != nil {
						ui.Notify(err.Error(), "warning")
					}
					return err
				}
				pi.SendUserMessage(autoresearchStartMessage(goal), &extension.SendUserMessageOptions{DeliverAs: extension.DeliverAsFollowUp})
				return nil
			}
		},
	})
}
