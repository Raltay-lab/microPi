/-
Lifecycle model for `/teamwork` pause, stop, and resume: Sentinel-silence and
single-orchestrator invariants.

Ground truth (read from repository source):
- `coding/workflows/teamwork.go`:
    * `killTeamworkSubagentsSilent(mgr, orchID, trackedIDs, preserveWorktrees)` —
      terminates `orchID`, tracked teamwork orchestrator IDs, and their descendants
      (never unrelated user subagents) via `KillPreservingWorktreesSilent` (when
      `preserveWorktrees = true`) or `KillSilent` (`preserveWorktrees = false`).
    * `stopTeamwork` — stops watchdog, clears `Active`/`Paused`/`activeMode`, calls
      `killTeamworkSubagentsSilent(mgr, orchID, trackedIDs, false)`, calls `syncActiveWorkflowTools`.
    * `pauseTeamwork` — requires `Active`, stops watchdog, sets `Active = false`,
      `Paused = true`, `OrchestratorID = ""`, resets `in_progress` tasks to `pending`,
      clears `activeMode`, calls `killTeamworkSubagentsSilent(mgr, orchID, trackedIDs, true)`,
      calls `syncActiveWorkflowTools`.
    * `resumeTeamwork` — requires saved/paused board with non-empty objective, `!Active`,
      and `!victoryConfirmed`; calls `killTeamworkSubagentsSilent(mgr, orchID, trackedIDs, true)`
      (preserving paused worker worktrees) before spawning one fresh orchestrator via
      `mgr.Invoke`; sets `Active = true`, `Paused = false`, `activeMode = "teamwork"`,
      calls `syncActiveWorkflowTools`.
      On `Invoke` failure, rolls back to `Paused = true`, `Active = false`, `activeMode = ""`.
- `coding/subagents/manager.go`:
    * `KillSilent` — terminates subagent + descendants without emitting parent wakeup.
    * `KillPreservingWorktreesSilent` — same, preserving worker git worktrees.
- `coding/workflows/state.go`:
    * `syncActiveWorkflowTools` — enables team tools iff `activeMode == "teamwork"`.

Lean 4 core only: no mathlib, no `sorry`, no `native_decide`, no custom axioms.
Note: theorem names intentionally avoid the `_preservation` suffix reserved by
`formal/SpecManifest.lean` for `Spec.lean`-registered `Teamwork.Model` invariants.
-/

namespace Teamwork.Lifecycle

/-! ## Lifecycle phases, kill modes, and Sentinel wakeup events -/

/-- Lifecycle phase of a `/teamwork` session. -/
inductive LifecyclePhase where
  | Idle
  | Active
  | Paused
  | Stopped
  deriving DecidableEq, Repr

/-- Subagent termination variants. Only non-silent `Kill` emits a `ChildExited`
wakeup event to the parent/Sentinel. -/
inductive KillMode where
  | Kill
  | KillSilent
  | KillPreservingWorktreesSilent
  deriving DecidableEq, Repr

/-- Parent/Sentinel notification event emitted on non-silent child exit. -/
inductive SentinelEvent where
  | ChildExited (agentId : String)
  deriving DecidableEq, Repr

/-- Whether a `KillMode` emits a `ChildExited` Sentinel wakeup event. -/
def emitsChildExited : KillMode → Bool
  | .Kill => true
  | .KillSilent => false
  | .KillPreservingWorktreesSilent => false

/-- Concrete Sentinel wakeup event list emitted for terminating a single agent. -/
def emittedEvents (mode : KillMode) (agentId : String) : List SentinelEvent :=
  if emitsChildExited mode then [.ChildExited agentId] else []

/-- Number of `ChildExited` Sentinel wakeup events emitted when killing `count`
orchestrator/teamwork subagents with `mode`. -/
def wakeupsForKill (mode : KillMode) (count : Nat) : Nat :=
  if emitsChildExited mode then count else 0

/-! ## Lifecycle state and transitions -/

/-- Abstract lifecycle state for `/teamwork` pause/stop/resume.
`sentinelWakeups` counts all `ChildExited` wakeup events emitted by lifecycle
transitions so far. `teamToolsEnabled` mirrors `activeMode == "teamwork"` in
`syncActiveWorkflowTools`. -/
structure LifecycleState where
  phase : LifecyclePhase
  activeOrchestrators : Nat
  sentinelWakeups : Nat
  teamToolsEnabled : Bool
  worktreesPreserved : Bool
  victoryConfirmed : Bool
  hasBoard : Bool
  inProgressTasks : Nat
  deriving DecidableEq, Repr

/-- Initial lifecycle state before `/teamwork` has started. -/
def initLifecycleState : LifecycleState :=
  { phase := .Idle
    activeOrchestrators := 0
    sentinelWakeups := 0
    teamToolsEnabled := false
    worktreesPreserved := false
    victoryConfirmed := false
    hasBoard := false
    inProgressTasks := 0 }

/-- Terminate all active orchestrator/teamwork subagents using `mode`. -/
def killAllOrchestrators (s : LifecycleState) (mode : KillMode) : LifecycleState :=
  { s with
    activeOrchestrators := 0
    sentinelWakeups := s.sentinelWakeups + wakeupsForKill mode s.activeOrchestrators }

/-- Model of `killTeamworkSubagentsSilent(mgr, orchID, preserveWorktrees)`. -/
def killTeamworkSubagentsSilent (s : LifecycleState) (preserveWorktrees : Bool) : LifecycleState :=
  let mode :=
    if preserveWorktrees then KillMode.KillPreservingWorktreesSilent
    else KillMode.KillSilent
  killAllOrchestrators s mode

/-- Model of `pauseTeamwork(reason)`. Requires `phase = .Active`, preserves worker
worktrees via `KillPreservingWorktreesSilent`, resets `in_progress` tasks, disables
team tools, and transitions to `.Paused`. -/
def pauseTransition (s : LifecycleState) : Option LifecycleState :=
  if s.phase == .Active then
    let killed := killTeamworkSubagentsSilent s true
    some { killed with
      phase := .Paused
      teamToolsEnabled := false
      worktreesPreserved := true
      inProgressTasks := 0 }
  else
    none

/-- Model of `stopTeamwork(reason)`. Kills all orchestrator/teamwork subagents via
`KillSilent` (`preserveWorktrees = false`), disables team tools, and transitions
to `.Stopped`. -/
def stopTransition (s : LifecycleState) : LifecycleState :=
  let killed := killTeamworkSubagentsSilent s false
  { killed with
    phase := .Stopped
    teamToolsEnabled := false
    worktreesPreserved := false }

/-- Model of `resumeTeamwork(ctx)` when `mgr.Invoke` succeeds.
Silently kills any stray tracked orchestrators via `KillPreservingWorktreesSilent`
(`preserveWorktrees = true`, matching `resumeTeamwork` in `coding/workflows/teamwork.go`) before
spawning exactly one fresh orchestrator, enabling team tools, clearing `in_progress`
tasks, preserving worker worktrees, and entering `.Active`. -/
def resumeTransition (s : LifecycleState) : Option LifecycleState :=
  if s.hasBoard && s.phase != .Active && !s.victoryConfirmed then
    let killed := killTeamworkSubagentsSilent s true
    some { killed with
      phase := .Active
      activeOrchestrators := killed.activeOrchestrators + 1
      teamToolsEnabled := true
      worktreesPreserved := true
      inProgressTasks := 0 }
  else
    none

/-- Model of `resumeTeamwork(ctx)` rollback when `mgr.Invoke` fails after silent
cleanup via `KillPreservingWorktreesSilent` (`preserveWorktrees = true`, matching
`resumeTeamwork` in `coding/workflows/teamwork.go`). -/
def resumeInvokeFailureTransition (s : LifecycleState) : Option LifecycleState :=
  if s.hasBoard && s.phase != .Active && !s.victoryConfirmed then
    let killed := killTeamworkSubagentsSilent s true
    some { killed with
      phase := .Paused
      teamToolsEnabled := false
      worktreesPreserved := true
      inProgressTasks := 0 }
  else
    none

/-! ## Kill-mode silence theorems -/

theorem killSilent_emits_no_events (id : String) :
    emittedEvents .KillSilent id = [] := rfl

theorem killPreservingWorktreesSilent_emits_no_events (id : String) :
    emittedEvents .KillPreservingWorktreesSilent id = [] := rfl

theorem kill_emits_child_exited (id : String) :
    emittedEvents .Kill id = [.ChildExited id] := rfl

theorem wakeupsForKill_silent (count : Nat) :
    wakeupsForKill .KillSilent count = 0 := rfl

theorem wakeupsForKill_preserving_silent (count : Nat) :
    wakeupsForKill .KillPreservingWorktreesSilent count = 0 := rfl

theorem wakeupsForKill_non_silent_pos (count : Nat) (h : count > 0) :
    wakeupsForKill .Kill count > 0 := by
  simpa [wakeupsForKill, emitsChildExited] using h

theorem killTeamworkSubagentsSilent_no_wakeups (s : LifecycleState) (preserve : Bool) :
    (killTeamworkSubagentsSilent s preserve).sentinelWakeups = s.sentinelWakeups ∧
    (killTeamworkSubagentsSilent s preserve).activeOrchestrators = 0 := by
  cases preserve <;> simp [killTeamworkSubagentsSilent, killAllOrchestrators,
    wakeupsForKill, emitsChildExited]

/-! ## (a) Pause and stop silence & zero-orchestrator invariants -/

/-- `pause` emits zero new Sentinel wakeup events, leaves `activeOrchestrators = 0`,
disables team tools, preserves worktrees, and clears `inProgressTasks`. -/
theorem pause_silent_no_orchestrators (s s' : LifecycleState)
    (h : pauseTransition s = some s') :
    s'.phase = .Paused ∧
    s'.activeOrchestrators = 0 ∧
    s'.sentinelWakeups = s.sentinelWakeups ∧
    s'.teamToolsEnabled = false ∧
    s'.worktreesPreserved = true ∧
    s'.inProgressTasks = 0 := by
  unfold pauseTransition at h
  split at h
  · injection h with hs'
    subst hs'
    simp [killTeamworkSubagentsSilent, killAllOrchestrators, wakeupsForKill, emitsChildExited]
  · contradiction

/-- Starting from zero accumulated wakeups, `pause` ends with `sentinelWakeups = 0`
and `activeOrchestrators = 0`. -/
theorem pause_zero_wakeups_zero_orchestrators (s s' : LifecycleState)
    (hw : s.sentinelWakeups = 0)
    (h : pauseTransition s = some s') :
    s'.sentinelWakeups = 0 ∧ s'.activeOrchestrators = 0 := by
  have ⟨_, hOrch, hWake, _, _, _⟩ := pause_silent_no_orchestrators s s' h
  exact ⟨hWake.trans hw, hOrch⟩

/-- `stop` emits zero new Sentinel wakeup events, leaves `activeOrchestrators = 0`,
disables team tools, and does not preserve worktrees. -/
theorem stop_silent_no_orchestrators (s : LifecycleState) :
    (stopTransition s).phase = .Stopped ∧
    (stopTransition s).activeOrchestrators = 0 ∧
    (stopTransition s).sentinelWakeups = s.sentinelWakeups ∧
    (stopTransition s).teamToolsEnabled = false ∧
    (stopTransition s).worktreesPreserved = false := by
  simp [stopTransition, killTeamworkSubagentsSilent, killAllOrchestrators,
    wakeupsForKill, emitsChildExited]

/-- Starting from zero accumulated wakeups, `stop` ends with `sentinelWakeups = 0`
and `activeOrchestrators = 0`. -/
theorem stop_zero_wakeups_zero_orchestrators (s : LifecycleState)
    (hw : s.sentinelWakeups = 0) :
    (stopTransition s).sentinelWakeups = 0 ∧ (stopTransition s).activeOrchestrators = 0 := by
  have ⟨_, hOrch, hWake, _, _⟩ := stop_silent_no_orchestrators s
  exact ⟨hWake.trans hw, hOrch⟩

/-! ## (b) Resume single-orchestrator, silence, and tool-enablement invariants -/

/-- `resume` (silently killing any stray orchestrators before spawning one fresh
orchestrator) always ends with `activeOrchestrators = 1`, no new Sentinel wakeup
events, team tools enabled, and phase `.Active`. -/
theorem resume_single_orchestrator_silent (s s' : LifecycleState)
    (h : resumeTransition s = some s') :
    s'.phase = .Active ∧
    s'.activeOrchestrators = 1 ∧
    s'.sentinelWakeups = s.sentinelWakeups ∧
    s'.teamToolsEnabled = true ∧
    s'.inProgressTasks = 0 := by
  unfold resumeTransition at h
  split at h
  · injection h with hs'
    subst hs'
    simp [killTeamworkSubagentsSilent, killAllOrchestrators, wakeupsForKill, emitsChildExited]
  · contradiction

/-- Starting from zero accumulated wakeups (regardless of how many stray orchestrators
existed before resume), `resume` always ends with `activeOrchestrators = 1`,
`sentinelWakeups = 0`, and `teamToolsEnabled = true`. -/
theorem resume_zero_wakeups_single_orchestrator_tools_enabled (s s' : LifecycleState)
    (hw : s.sentinelWakeups = 0)
    (h : resumeTransition s = some s') :
    s'.activeOrchestrators = 1 ∧
    s'.sentinelWakeups = 0 ∧
    s'.teamToolsEnabled = true := by
  have ⟨_, hOrch, hWake, hTools, _⟩ := resume_single_orchestrator_silent s s' h
  exact ⟨hOrch, hWake.trans hw, hTools⟩

/-- `resume` preserves worker worktrees (`worktreesPreserved = true`) and emits zero
Sentinel wakeup events (starting from `sentinelWakeups = 0`). -/
theorem resume_preserves_worktrees_silent (s s' : LifecycleState)
    (hw : s.sentinelWakeups = 0)
    (h : resumeTransition s = some s') :
    s'.worktreesPreserved = true ∧ s'.sentinelWakeups = 0 := by
  unfold resumeTransition at h
  split at h
  · injection h with hs'
    subst hs'
    simp [killTeamworkSubagentsSilent, killAllOrchestrators, wakeupsForKill, emitsChildExited, hw]
  · contradiction

/-- If `mgr.Invoke` fails during `resume`, the rollback leaves the session `.Paused`
with `activeOrchestrators = 0`, `teamToolsEnabled = false`, and zero new wakeups. -/
theorem resume_invoke_failure_rollback_silent (s s' : LifecycleState)
    (h : resumeInvokeFailureTransition s = some s') :
    s'.phase = .Paused ∧
    s'.activeOrchestrators = 0 ∧
    s'.sentinelWakeups = s.sentinelWakeups ∧
    s'.teamToolsEnabled = false ∧
    s'.inProgressTasks = 0 := by
  unfold resumeInvokeFailureTransition at h
  split at h
  · injection h with hs'
    subst hs'
    simp [killTeamworkSubagentsSilent, killAllOrchestrators, wakeupsForKill, emitsChildExited]
  · contradiction

/-- If `mgr.Invoke` fails during `resume`, the rollback still preserves worker
worktrees (`worktreesPreserved = true`) with zero Sentinel wakeup events. -/
theorem resume_invoke_failure_preserves_worktrees_silent (s s' : LifecycleState)
    (hw : s.sentinelWakeups = 0)
    (h : resumeInvokeFailureTransition s = some s') :
    s'.worktreesPreserved = true ∧ s'.sentinelWakeups = 0 := by
  unfold resumeInvokeFailureTransition at h
  split at h
  · injection h with hs'
    subst hs'
    simp [killTeamworkSubagentsSilent, killAllOrchestrators, wakeupsForKill, emitsChildExited, hw]
  · contradiction

/-! ## Multi-step lifecycle invariant -/

/-- Well-formedness invariant maintained across every lifecycle transition. -/
def LifecycleInvariant (s : LifecycleState) : Prop :=
  s.sentinelWakeups = 0 ∧
  s.activeOrchestrators ≤ 1 ∧
  (s.phase = .Active → s.activeOrchestrators = 1 ∧ s.teamToolsEnabled = true) ∧
  (s.phase ≠ .Active → s.activeOrchestrators = 0 ∧ s.teamToolsEnabled = false)

/-- Single lifecycle transition relation covering `pause`, `stop`, `resume`, and
`resume` invoke-failure rollback. -/
inductive LifecycleStep : LifecycleState → LifecycleState → Prop where
  | pause {s s'} : pauseTransition s = some s' → LifecycleStep s s'
  | stop {s} : LifecycleStep s (stopTransition s)
  | resume {s s'} : resumeTransition s = some s' → LifecycleStep s s'
  | resumeFail {s s'} : resumeInvokeFailureTransition s = some s' → LifecycleStep s s'

/-- Reflexive-transitive closure of `LifecycleStep`. -/
inductive LifecycleStepStar : LifecycleState → LifecycleState → Prop where
  | refl (s) : LifecycleStepStar s s
  | tail {s₁ s₂ s₃} : LifecycleStepStar s₁ s₂ → LifecycleStep s₂ s₃ → LifecycleStepStar s₁ s₃

theorem initLifecycleState_invariant : LifecycleInvariant initLifecycleState := by
  refine ⟨rfl, Nat.zero_le 1, ?_, ?_⟩
  · intro h; cases h
  · intro _; exact ⟨rfl, rfl⟩

theorem lifecycleStep_maintains_invariant {s s' : LifecycleState}
    (hinv : LifecycleInvariant s) (hstep : LifecycleStep s s') :
    LifecycleInvariant s' := by
  rcases hinv with ⟨hw, _, _, _⟩
  cases hstep with
  | pause h =>
    have ⟨hp, ho, hwk, ht, _, _⟩ := pause_silent_no_orchestrators s s' h
    refine ⟨hwk.trans hw, by omega, ?_, ?_⟩
    · intro hact; rw [hp] at hact; cases hact
    · intro _; exact ⟨ho, ht⟩
  | stop =>
    have ⟨hp, ho, hwk, ht, _⟩ := stop_silent_no_orchestrators s
    refine ⟨hwk.trans hw, by omega, ?_, ?_⟩
    · intro hact; rw [hp] at hact; cases hact
    · intro _; exact ⟨ho, ht⟩
  | resume h =>
    have ⟨hp, ho, hwk, ht, _⟩ := resume_single_orchestrator_silent s s' h
    refine ⟨hwk.trans hw, by omega, ?_, ?_⟩
    · intro _; exact ⟨ho, ht⟩
    · intro hne; exact absurd hp hne
  | resumeFail h =>
    have ⟨hp, ho, hwk, ht, _⟩ := resume_invoke_failure_rollback_silent s s' h
    refine ⟨hwk.trans hw, by omega, ?_, ?_⟩
    · intro hact; rw [hp] at hact; cases hact
    · intro _; exact ⟨ho, ht⟩

theorem lifecycleStepStar_invariant {s s' : LifecycleState}
    (hinv : LifecycleInvariant s) (hstar : LifecycleStepStar s s') :
    LifecycleInvariant s' := by
  induction hstar with
  | refl => exact hinv
  | tail _ hstep ih => exact lifecycleStep_maintains_invariant ih hstep

/-! ## Concrete witness: resume clears 3 stray orchestrators silently -/

example :
    let stray : LifecycleState :=
      { phase := .Paused
        activeOrchestrators := 3
        sentinelWakeups := 0
        teamToolsEnabled := false
        worktreesPreserved := true
        victoryConfirmed := false
        hasBoard := true
        inProgressTasks := 2 }
    ∃ s', resumeTransition stray = some s' ∧
      s'.activeOrchestrators = 1 ∧
      s'.sentinelWakeups = 0 ∧
      s'.teamToolsEnabled = true ∧
      s'.inProgressTasks = 0 := by
  refine ⟨{ phase := .Active
            activeOrchestrators := 1
            sentinelWakeups := 0
            teamToolsEnabled := true
            worktreesPreserved := true
            victoryConfirmed := false
            hasBoard := true
            inProgressTasks := 0 }, rfl, rfl, rfl, rfl, rfl⟩

end Teamwork.Lifecycle

#print axioms Teamwork.Lifecycle.killSilent_emits_no_events
#print axioms Teamwork.Lifecycle.killPreservingWorktreesSilent_emits_no_events
#print axioms Teamwork.Lifecycle.pause_silent_no_orchestrators
#print axioms Teamwork.Lifecycle.stop_silent_no_orchestrators
#print axioms Teamwork.Lifecycle.resume_single_orchestrator_silent
#print axioms Teamwork.Lifecycle.resume_zero_wakeups_single_orchestrator_tools_enabled
#print axioms Teamwork.Lifecycle.resume_preserves_worktrees_silent
#print axioms Teamwork.Lifecycle.resume_invoke_failure_rollback_silent
#print axioms Teamwork.Lifecycle.resume_invoke_failure_preserves_worktrees_silent
#print axioms Teamwork.Lifecycle.lifecycleStepStar_invariant
