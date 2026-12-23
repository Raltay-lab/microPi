/-
Formal regression invariants capturing audit bug classes fixed across the µPi harness.

Sections:
1. Atomic Silent Job End (`EndSilent`)
2. Swarm Retry Deactivation Termination
3. `goal_update` Inactive-Goal Independence
4. Unbounded Host Capacity & Reporting Consistency
5. Print-Mode Budget Stop Error-Text Suppression
6. Radiance Auto-Discovery Secret Isolation
7. Case-Insensitive Read-Only Key-Folding Guard

Lean 4 core only: no mathlib, no `sorry`, no `admit`, no `native_decide`, no custom axioms.
-/

namespace HarnessInvariants

/-! ## 1. Atomic Silent Job End (`EndSilent`) -/

/-- Execution status of a background job. -/
inductive JobStatus where
  | Running
  | Ended
  deriving DecidableEq, Repr

/-- Source responsible for reporting job termination. -/
inductive ReportedBy where
  | Unreported
  | ReportedMessage
  | ReportedWait
  | ReportedListener
  deriving DecidableEq, Repr

/-- Abstract state of a background job for atomic silent completion. -/
structure JobState where
  status : JobStatus
  reportedBy : ReportedBy
  pendingReport : Bool
  endChClosed : Bool
  wakeListenerEvents : Nat
  silentEndEvents : Nat := 0
  waiterWakeups : Nat
  silent : Bool := false
  deriving DecidableEq, Repr

/-- Model of ending a job either silently (`EndSilent`) or with notifications.
When `silent = true` or `s.silent = true`, atomically marks the job ended, records
`ReportedMessage`, clears `pendingReport`, closes `endCh`, sets `silent = true`,
emits one non-wake `"silent_end"` UI-refresh event, and emits zero `"end"` wake
listener events and zero waiter wakeups. -/
def endJob (s : JobState) (silent : Bool) : JobState :=
  if silent || s.silent then
    { status := .Ended
      reportedBy := .ReportedMessage
      pendingReport := false
      endChClosed := true
      wakeListenerEvents := s.wakeListenerEvents
      silentEndEvents := s.silentEndEvents + 1
      waiterWakeups := s.waiterWakeups
      silent := true }
  else
    { status := .Ended
      reportedBy := .ReportedListener
      pendingReport := false
      endChClosed := true
      wakeListenerEvents := s.wakeListenerEvents + 1
      silentEndEvents := s.silentEndEvents
      waiterWakeups := s.waiterWakeups + 1
      silent := false }

/-- `endJob` with `silent = true` atomically sets `status = .Ended`,
`reportedBy = .ReportedMessage`, `pendingReport = false`, and `endChClosed = true`,
emits one `"silent_end"` UI-refresh event, and emits no new wake listener events or
waiter wakeups. -/
theorem endJob_silent_atomic (s : JobState) :
    let s' := endJob s true
    s'.status = .Ended ∧
    s'.reportedBy = .ReportedMessage ∧
    s'.pendingReport = false ∧
    s'.endChClosed = true ∧
    s'.wakeListenerEvents = s.wakeListenerEvents ∧
    s'.silentEndEvents = s.silentEndEvents + 1 ∧
    s'.waiterWakeups = s.waiterWakeups := by
  simp [endJob]

/-- Starting from zero accumulated wake notifications, `endJob s true` ends with
`reportedBy = .ReportedMessage`, `pendingReport = false`, `endChClosed = true`,
`wakeListenerEvents = 0`, and `waiterWakeups = 0`. -/
theorem endJob_silent_zero_notifications (s : JobState)
    (hl : s.wakeListenerEvents = 0) (hw : s.waiterWakeups = 0) :
    let s' := endJob s true
    s'.status = .Ended ∧
    s'.reportedBy = .ReportedMessage ∧
    s'.pendingReport = false ∧
    s'.endChClosed = true ∧
    s'.wakeListenerEvents = 0 ∧
    s'.waiterWakeups = 0 := by
  simp [endJob, hl, hw]

/-- Non-silent `endJob` on a non-silent job emits both a wake listener event and a waiter
wakeup, contrasting with silent termination. -/
theorem endJob_non_silent_notifies (s : JobState) (hs : s.silent = false) :
    (endJob s false).wakeListenerEvents = s.wakeListenerEvents + 1 ∧
    (endJob s false).waiterWakeups = s.waiterWakeups + 1 := by
  simp [endJob, hs]

/-- Once `s.silent = true` (sticky), even calling `endJob s false` terminates silently
with zero new wake notifications. -/
theorem endJob_sticky_silent (s : JobState) (hs : s.silent = true) :
    let s' := endJob s false
    s'.status = .Ended ∧
    s'.reportedBy = .ReportedMessage ∧
    s'.wakeListenerEvents = s.wakeListenerEvents ∧
    s'.waiterWakeups = s.waiterWakeups ∧
    s'.silent = true := by
  simp [endJob, hs]

/-- Model of `SetSilent`: permanently marks `job.silent = true`, sets
`reportedBy = .ReportedMessage`, and clears `pendingReport`. -/
def setSilent (s : JobState) : JobState :=
  { s with
    silent := true
    reportedBy := .ReportedMessage
    pendingReport := false }

/-- Model of `notifyParent`: short-circuits without mutating reports or waking
listeners/waiters once `job.silent = true`. -/
def notifyParent (s : JobState) : JobState :=
  if s.silent then
    s
  else
    { s with
      reportedBy := .Unreported
      pendingReport := true
      wakeListenerEvents := s.wakeListenerEvents + 1
      waiterWakeups := s.waiterWakeups + 1 }

/-- Once `setSilent` marks `job.silent = true`, `notifyParent` leaves
`pendingReport = false`, `wakeListenerEvents = 0`, and `waiterWakeups = 0`
(from zero accumulated wake notifications). -/
theorem notifyParent_silent_noop (s : JobState)
    (hl : s.wakeListenerEvents = 0) (hw : s.waiterWakeups = 0) :
    let s' := notifyParent (setSilent s)
    s'.silent = true ∧
    s'.reportedBy = .ReportedMessage ∧
    s'.pendingReport = false ∧
    s'.wakeListenerEvents = 0 ∧
    s'.waiterWakeups = 0 := by
  simp [setSilent, notifyParent, hl, hw]

/-! ## 2. Swarm Retry Deactivation Termination -/

/-- Outcome of one mode-deactivation check inside the swarm retry loop. -/
structure RetryStepOutcome where
  continueLoop : Bool
  remainingIterations : Nat
  prevDeactivated : Option String
  deriving DecidableEq, Repr

/-- Single step of swarm retry mode deactivation.
If `activeMode` is already clear or `"swarm"`, the loop finishes.
If `deactivateOtherModes` already ran on this mode and failed to change it
(`prevDeactivated == some activeMode`), the loop exits immediately with `0`
further iterations so stuck/unknown modes cannot spin forever. -/
def retrySwarmStep (activeMode : String) (prevDeactivated : Option String) :
    RetryStepOutcome :=
  if activeMode == "" || activeMode == "swarm" then
    { continueLoop := false
      remainingIterations := 0
      prevDeactivated := prevDeactivated }
  else if prevDeactivated == some activeMode then
    { continueLoop := false
      remainingIterations := 0
      prevDeactivated := prevDeactivated }
  else
    { continueLoop := true
      remainingIterations := 1
      prevDeactivated := some activeMode }

/-- Execute the swarm retry deactivation loop using a concrete `deactivate` function
and return the number of deactivation attempts performed (bounded by `fuel`). -/
def retrySwarmAttempts (deactivate : String → String) :
    Nat → String → Option String → Nat
  | 0, _, _ => 0
  | fuel + 1, activeMode, prevDeactivated =>
    let step := retrySwarmStep activeMode prevDeactivated
    if step.continueLoop then
      1 + retrySwarmAttempts deactivate fuel (deactivate activeMode) step.prevDeactivated
    else
      0

/-- When `deactivateOtherModes` fails to change `activeMode`
(`prevDeactivated = some activeMode`), `retrySwarmStep` exits immediately with `0`
further iterations. -/
theorem retrySwarmStep_unchanged_exits_immediately
    (activeMode : String) :
    (retrySwarmStep activeMode (some activeMode)).continueLoop = false ∧
    (retrySwarmStep activeMode (some activeMode)).remainingIterations = 0 := by
  unfold retrySwarmStep
  split
  · simp
  · split
    · simp
    · rename_i hne
      simp at hne

/-- Even for an arbitrary stuck or unknown mode where `deactivate m = m`, the swarm
retry deactivation loop performs at most `1` deactivation attempt regardless of fuel. -/
theorem retrySwarmAttempts_stuck_le_one
    (deactivate : String → String) (activeMode : String) (fuel : Nat)
    (hStuck : deactivate activeMode = activeMode) :
    retrySwarmAttempts deactivate fuel activeMode none ≤ 1 := by
  cases fuel with
  | zero => simp [retrySwarmAttempts]
  | succ f =>
    unfold retrySwarmAttempts
    by_cases hcont : (retrySwarmStep activeMode none).continueLoop = true
    · have hprev : (retrySwarmStep activeMode none).prevDeactivated = some activeMode := by
        unfold retrySwarmStep at hcont ⊢
        split at hcont
        · simp at hcont
        · split at hcont
          · simp at hcont
          · simp_all
      rw [ite_eq_left hcont, hStuck, hprev]
      cases f with
      | zero => simp [retrySwarmAttempts]
      | succ f' =>
        have hexit := (retrySwarmStep_unchanged_exits_immediately activeMode).1
        simp [retrySwarmAttempts, hexit]
    · simp [hcont]

/-! ## 3. `goal_update` Inactive-Goal Independence -/

/-- Effective previous constraints enforced during `goal_update`.
When the previous goal is inactive (`goalActive = false`), no previous criteria or
verification commands carry over to constrain the new update. -/
def effectivePrevConstraints (goalActive : Bool)
    (prevCriteria prevVerifyCmds : List String) : List String × List String :=
  if goalActive then (prevCriteria, prevVerifyCmds) else ([], [])

/-- Predicate checking whether updating to `(newCriteria, newVerifyCmds)` preserves
every effective previous constraint. -/
def goalUpdateAllowed (goalActive : Bool)
    (prevCriteria prevVerifyCmds newCriteria newVerifyCmds : List String) : Bool :=
  let (effCriteria, effVerifyCmds) :=
    effectivePrevConstraints goalActive prevCriteria prevVerifyCmds
  effCriteria.all (fun c => newCriteria.contains c) &&
  effVerifyCmds.all (fun v => newVerifyCmds.contains v)

/-- When `goalActive = false`, `effectivePrevConstraints` returns empty lists. -/
theorem effectivePrevConstraints_inactive_empty
    (prevCriteria prevVerifyCmds : List String) :
    effectivePrevConstraints false prevCriteria prevVerifyCmds = ([], []) := rfl

/-- An inactive goal never blocks replacing criteria with any `newCriteria` or
clearing `verify_commands` to `[]`. -/
theorem goalUpdate_inactive_allows_replace_and_clear
    (prevCriteria prevVerifyCmds newCriteria : List String) :
    goalUpdateAllowed false prevCriteria prevVerifyCmds newCriteria [] = true := by
  simp [goalUpdateAllowed, effectivePrevConstraints]

/-- An inactive goal never blocks any update `(newCriteria, newVerifyCmds)`. -/
theorem goalUpdate_inactive_unrestricted
    (prevCriteria prevVerifyCmds newCriteria newVerifyCmds : List String) :
    goalUpdateAllowed false prevCriteria prevVerifyCmds newCriteria newVerifyCmds = true := by
  simp [goalUpdateAllowed, effectivePrevConstraints]

/-! ## 4. Unbounded Host Capacity & Reporting Consistency -/

/-- Scheduling admission predicate treating `maxConcurrent = 0` as unbounded. -/
def hostHasCapacity (active maxConcurrent : Nat) : Bool :=
  maxConcurrent == 0 || active < maxConcurrent

/-- Status reporting predicate treating `maxConcurrent = 0` as unbounded. -/
def hostStatusAvailable (active maxConcurrent : Nat) : Bool :=
  if maxConcurrent == 0 then true else active < maxConcurrent

/-- Admission capacity and status availability agree for all `active` and `maxC`. -/
theorem hostHasCapacity_eq_hostStatusAvailable (active maxC : Nat) :
    hostHasCapacity active maxC = hostStatusAvailable active maxC := by
  unfold hostHasCapacity hostStatusAvailable
  by_cases h : (maxC == 0) = true <;> simp [h]

/-- Unbounded hosts (`maxC = 0`) are always reported as available. -/
theorem hostStatusAvailable_unbounded (active : Nat) :
    hostStatusAvailable active 0 = true := by
  simp [hostStatusAvailable]

/-- Unbounded hosts (`maxC = 0`) always have scheduling capacity. -/
theorem hostHasCapacity_unbounded (active : Nat) :
    hostHasCapacity active 0 = true := by
  rw [hostHasCapacity_eq_hostStatusAvailable, hostStatusAvailable_unbounded]

/-- For bounded hosts (`maxC > 0`), capacity holds iff `active < maxC`. -/
theorem hostHasCapacity_bounded_iff (active maxC : Nat) (h : maxC > 0) :
    hostHasCapacity active maxC = true ↔ active < maxC := by
  have hne : maxC ≠ 0 := Nat.ne_of_gt h
  simp [hostHasCapacity, hne]

/-! ## 5. Print-Mode Budget Stop Error-Text Suppression -/

/-- Stop reasons returned when a model turn terminates. -/
inductive StopReason where
  | Stop
  | Length
  | ToolUse
  | Error
  | Aborted
  deriving DecidableEq, Repr

/-- Whether `writePrintModeBudgetStopResult` emits the last assistant message's
`TextContent` blocks to `stdout` for `reason`. Suppressed on `Error` and `Aborted`
so partial error/abort text is not written to `stdout` (while the budget-stop
notice is still written to `stderr`). -/
def emitBudgetStopText (reason : StopReason) : Bool :=
  match reason with
  | .Error => false
  | .Aborted => false
  | .Stop => true
  | .Length => true
  | .ToolUse => true

/-- Assistant `stdout` text output is suppressed whenever `reason` is `Error` or `Aborted`. -/
theorem emitBudgetStopText_error_or_aborted_false (reason : StopReason)
    (h : reason = .Error ∨ reason = .Aborted) :
    emitBudgetStopText reason = false := by
  cases h with
  | inl he => rw [he]; rfl
  | inr ha => rw [ha]; rfl

theorem emitBudgetStopText_error : emitBudgetStopText .Error = false := rfl

theorem emitBudgetStopText_aborted : emitBudgetStopText .Aborted = false := rfl

/-! ## 6. Radiance Auto-Discovery Secret Isolation
7. Case-Insensitive Read-Only Key-Folding Guard -/

/-- Provenance of a provider authentication setting. -/
inductive AuthSource where
  | Env
  | Credential
  | AutoDiscovered
  deriving DecidableEq, Repr

/-- Resolve the API key to send to an endpoint given its auth source.
Auto-discovered local endpoints always receive `"local"` and never inherit `envKey`. -/
def resolveAuthKey (source : AuthSource) (envKey : String) : String :=
  match source with
  | .Env => envKey
  | .Credential => envKey
  | .AutoDiscovered => "local"

/-- Result of attempting an offline publish step. -/
structure PublishResult where
  networkProbes : Nat
  deriving DecidableEq, Repr

/-- Publish step gated by `allowNetwork`. When `false`, performs zero network probes. -/
def publishOffline (allowNetwork : Bool) : PublishResult :=
  if allowNetwork then
    { networkProbes := 1 }
  else
    { networkProbes := 0 }

/-- Auto-discovered endpoints always resolve their auth key to `"local"`. -/
theorem resolveAuthKey_autoDiscovered_local (envKey : String) :
    resolveAuthKey .AutoDiscovered envKey = "local" := rfl

/-- Auto-discovered endpoints never leak a non-`"local"` environment secret. -/
theorem resolveAuthKey_autoDiscovered_no_leak (envKey : String)
    (h : envKey ≠ "local") :
    resolveAuthKey .AutoDiscovered envKey ≠ envKey := by
  intro heq
  apply h
  exact heq.symm

/-- Offline publishing (`allowNetwork = false`) performs zero network probes. -/
theorem publishOffline_false_zero_probes :
    (publishOffline false).networkProbes = 0 := rfl

/-! ## 7. Case-Insensitive Read-Only Key-Folding Guard -/

/-- Entry in a decoded JSON object map before Go `json.Unmarshal` case-folds keys. -/
structure KeyValEntry where
  rawKey : String
  val : String
  deriving DecidableEq, Repr

/-- Whether `k` folds to `target` under the supplied key-folding function
(abstracting `strings.EqualFold(strings.TrimSpace(k), target)`). -/
def isTargetKey (foldKey : String → String) (target : String) (k : String) : Bool :=
  foldKey k == target

/-- Case-insensitive key-folding read-only guard:
rejects (returns `false`) if duplicate case-variant keys fold to `target` or if any
matching entry fails `isSafeCmd`. Returns `true` iff at most one matching entry exists
and every matching entry is safe. -/
def checkCaseInsensitiveReadOnly
    (foldKey : String → String)
    (isSafeCmd : String → Bool)
    (target : String)
    (entries : List KeyValEntry) : Bool :=
  let matched := entries.filter (fun e => isTargetKey foldKey target e.rawKey)
  matched.length ≤ 1 && matched.all (fun e => isSafeCmd e.val)

/-- Any payload containing an unsafe command under any key variant that folds to `target`
is blocked (`checkCaseInsensitiveReadOnly ... = false`), even when another safe variant
exists in the same payload. -/
theorem checkCaseInsensitiveReadOnly_blocks_variant
    (foldKey : String → String)
    (isSafeCmd : String → Bool)
    (target : String)
    (entries : List KeyValEntry)
    (e : KeyValEntry)
    (hmem : e ∈ entries)
    (hkey : foldKey e.rawKey = target)
    (hunsafe : isSafeCmd e.val = false) :
    checkCaseInsensitiveReadOnly foldKey isSafeCmd target entries = false := by
  unfold checkCaseInsensitiveReadOnly
  have hfm : e ∈ entries.filter (fun x => isTargetKey foldKey target x.rawKey) := by
    rw [List.mem_filter]
    exact ⟨hmem, by simp [isTargetKey, hkey]⟩
  have hall : (entries.filter (fun x => isTargetKey foldKey target x.rawKey)).all
      (fun x => isSafeCmd x.val) = false := by
    cases h : (entries.filter (fun x => isTargetKey foldKey target x.rawKey)).all
        (fun x => isSafeCmd x.val) with
    | false => rfl
    | true =>
      have := List.all_eq_true.mp h e hfm
      simp [hunsafe] at this
  simp [hall]

/-- Duplicate case-variant keys folding to `target` are always rejected fail-closed,
even when every matched command is individually safe. -/
theorem checkCaseInsensitiveReadOnly_blocks_duplicates
    (foldKey : String → String)
    (isSafeCmd : String → Bool)
    (target : String)
    (entries : List KeyValEntry)
    (hdup : (entries.filter (fun x => isTargetKey foldKey target x.rawKey)).length > 1) :
    checkCaseInsensitiveReadOnly foldKey isSafeCmd target entries = false := by
  unfold checkCaseInsensitiveReadOnly
  have hle : ¬ ((entries.filter (fun x => isTargetKey foldKey target x.rawKey)).length ≤ 1) :=
    Nat.not_le_of_gt hdup
  simp [hle]

-- =========================================================================
-- 8. Nested Modal Abort Stack Unwinding (upi_deck.go / session_selectors.go)
-- =========================================================================

structure ModalStackState where
  depth : Nat
  unwinding : Bool
  pendingTab : Option String
  deriving DecidableEq, Repr

def beginModal (s : ModalStackState) : ModalStackState :=
  { s with depth := s.depth + 1 }

/-- Requesting a tab while modals are open (or unwinding) never fires re-entrantly;
it marks unwinding and records the latest target tab. -/
def requestTab (s : ModalStackState) (tab : String) : ModalStackState × Option String :=
  if s.depth > 0 || s.unwinding then
    ({ s with unwinding := true, pendingTab := some tab }, none)
  else
    (s, some tab)

/-- Exiting a modal pops one frame; pendingTab is dispatched iff depth reaches 0. -/
def endModal (s : ModalStackState) : ModalStackState × Option String :=
  let newDepth := s.depth - 1
  if newDepth == 0 then
    ({ depth := 0, unwinding := false, pendingTab := none }, s.pendingTab)
  else
    ({ s with depth := newDepth }, none)

theorem requestTab_nested_never_fires_reentrantly (s : ModalStackState) (tab : String)
    (h : s.depth > 0) :
    (requestTab s tab).2 = none ∧ (requestTab s tab).1.unwinding = true ∧
    (requestTab s tab).1.pendingTab = some tab := by
  unfold requestTab
  have hcond : (s.depth > 0 || s.unwinding) = true := by simp [h]
  simp [hcond]

theorem endModal_nonempty_never_fires_pending (s : ModalStackState) (h : s.depth ≥ 2) :
    (endModal s).2 = none ∧ (endModal s).1.depth = s.depth - 1 := by
  unfold endModal
  have hne : (s.depth - 1 == 0) = false := by
    simp
    omega
  simp [hne]

theorem endModal_last_frame_clears_and_dispatches (s : ModalStackState) (h : s.depth = 1) :
    (endModal s).1 = { depth := 0, unwinding := false, pendingTab := none } ∧
    (endModal s).2 = s.pendingTab := by
  unfold endModal
  simp [h]

-- =========================================================================
-- 9. Hydra Workflow Mode Lifecycle & Tool/Critic Guards (hydra.go / state.go)
-- =========================================================================

inductive WorkflowMode where
  | idle | grill | plan | goal | teamwork | swarm | hydra | autoresearch
  deriving DecidableEq, Repr

def modeDisablesUpdateSteps : WorkflowMode → Bool
  | .plan | .goal | .teamwork | .swarm | .autoresearch => true
  | .idle | .grill | .hydra => false

def isDeepCriticExemptMode : WorkflowMode → Bool
  | .goal | .swarm | .teamwork | .autoresearch | .hydra => true
  | .idle | .grill | .plan => false

structure HydraControllerState where
  activeMode : WorkflowMode
  hydraPeers : Nat
  autoresearchPlanning : Bool
  deriving DecidableEq, Repr

def deactivateOtherModes (s : HydraControllerState) (keep : WorkflowMode) : HydraControllerState :=
  let s1 := if keep != .autoresearch then { s with autoresearchPlanning := false } else s
  if s1.activeMode == .idle || s1.activeMode == keep then
    s1
  else if s1.activeMode == .hydra then
    { s1 with activeMode := .idle, hydraPeers := 0 }
  else
    { s1 with activeMode := .idle }

theorem hydra_keeps_update_steps :
    modeDisablesUpdateSteps .hydra = false := rfl

theorem hydra_exempt_from_deep_critic :
    isDeepCriticExemptMode .hydra = true := rfl

theorem deactivateOtherModes_clears_hydra_on_switch (s : HydraControllerState)
    (keep : WorkflowMode) (hact : s.activeMode = .hydra) (hne : keep ≠ .hydra) :
    (deactivateOtherModes s keep).activeMode = .idle ∧
    (deactivateOtherModes s keep).hydraPeers = 0 := by
  unfold deactivateOtherModes
  cases keep <;> simp_all

theorem deactivateOtherModes_clears_autoresearch_planning (s : HydraControllerState)
    (keep : WorkflowMode) (hne : keep ≠ .autoresearch) :
    (deactivateOtherModes s keep).autoresearchPlanning = false := by
  unfold deactivateOtherModes
  have h1 : (keep != WorkflowMode.autoresearch) = true := by
    simp [bne_iff_ne, hne]
  simp only [h1, ↓reduceIte]
  split
  · rfl
  · split <;> rfl

-- =========================================================================
-- 10. Hub Grid Pagination & Height Bounds (job_hub_grid.go)
-- =========================================================================

def gridPageStart (selected capacity : Nat) : Nat :=
  if capacity == 0 then 0 else (selected / capacity) * capacity

def gridBodyHeight (rows : Nat) : Nat :=
  max 1 (rows - 5)

theorem gridPageStart_contains_selected (selected capacity : Nat) (hcap : capacity > 0) :
    gridPageStart selected capacity ≤ selected ∧
    selected < gridPageStart selected capacity + capacity := by
  unfold gridPageStart
  have hne : (capacity == 0) = false := by simp; omega
  simp only [hne, Bool.false_eq_true, ↓reduceIte]
  constructor
  · exact Nat.div_mul_le_self selected capacity
  · have hmod := Nat.mod_lt selected hcap
    have hdiv := Nat.div_add_mod selected capacity
    rw [Nat.mul_comm] at hdiv
    omega

theorem gridBodyHeight_fits_chrome (rows : Nat) (h : rows ≥ 6) :
    gridBodyHeight rows + 5 = rows := by
  unfold gridBodyHeight
  omega

-- =========================================================================
-- 11. Deep Before-Settle Post-Turn Cleanup (coding/workflows/deep.go)
-- =========================================================================

structure DeepSettleState where
  disposed : Bool
  deepReasoning : Bool
  deepSingleShot : Bool
  deepPhaseActive : Bool
  deepCriticDone : Bool
  deriving DecidableEq, Repr

/-- Post-turn cleanup executed by `onDeepBeforeSettle` on every non-refining exit
(aborted/error turn, exempt workflow, passed critic, or mode-switch during critic). -/
def deepPostTurnCleanup (s : DeepSettleState) : DeepSettleState :=
  if !s.disposed && s.deepReasoning then
    if s.deepSingleShot then
      { s with deepReasoning := false, deepSingleShot := false, deepPhaseActive := false, deepCriticDone := false }
    else
      { s with deepPhaseActive := false, deepCriticDone := false }
  else
    s

/-- Whenever a non-disposed active deep session finishes a non-refining turn,
both `deepPhaseActive` and `deepCriticDone` are always cleared. -/
theorem deepPostTurnCleanup_clears_phase_and_critic (s : DeepSettleState)
    (hnd : s.disposed = false) (ha : s.deepReasoning = true) :
    (deepPostTurnCleanup s).deepPhaseActive = false ∧
    (deepPostTurnCleanup s).deepCriticDone = false := by
  unfold deepPostTurnCleanup
  simp [hnd, ha]
  split <;> simp

/-- Single-shot `/deep` is always disabled after any non-refining turn (including
aborted turns and mode-switches into `/hydra`). -/
theorem deepPostTurnCleanup_clears_singleShot (s : DeepSettleState)
    (hnd : s.disposed = false) (ha : s.deepReasoning = true) (hss : s.deepSingleShot = true) :
    (deepPostTurnCleanup s).deepReasoning = false ∧
    (deepPostTurnCleanup s).deepSingleShot = false := by
  unfold deepPostTurnCleanup
  simp [hnd, ha, hss]

end HarnessInvariants

#print axioms HarnessInvariants.endJob_silent_atomic
#print axioms HarnessInvariants.endJob_silent_zero_notifications
#print axioms HarnessInvariants.endJob_non_silent_notifies
#print axioms HarnessInvariants.notifyParent_silent_noop
#print axioms HarnessInvariants.retrySwarmStep_unchanged_exits_immediately
#print axioms HarnessInvariants.retrySwarmAttempts_stuck_le_one
#print axioms HarnessInvariants.effectivePrevConstraints_inactive_empty
#print axioms HarnessInvariants.goalUpdate_inactive_allows_replace_and_clear
#print axioms HarnessInvariants.goalUpdate_inactive_unrestricted
#print axioms HarnessInvariants.hostHasCapacity_eq_hostStatusAvailable
#print axioms HarnessInvariants.hostStatusAvailable_unbounded
#print axioms HarnessInvariants.hostHasCapacity_unbounded
#print axioms HarnessInvariants.hostHasCapacity_bounded_iff
#print axioms HarnessInvariants.emitBudgetStopText_error_or_aborted_false
#print axioms HarnessInvariants.resolveAuthKey_autoDiscovered_local
#print axioms HarnessInvariants.resolveAuthKey_autoDiscovered_no_leak
#print axioms HarnessInvariants.publishOffline_false_zero_probes
#print axioms HarnessInvariants.checkCaseInsensitiveReadOnly_blocks_variant
#print axioms HarnessInvariants.checkCaseInsensitiveReadOnly_blocks_duplicates
#print axioms HarnessInvariants.requestTab_nested_never_fires_reentrantly
#print axioms HarnessInvariants.endModal_nonempty_never_fires_pending
#print axioms HarnessInvariants.endModal_last_frame_clears_and_dispatches
#print axioms HarnessInvariants.hydra_keeps_update_steps
#print axioms HarnessInvariants.hydra_exempt_from_deep_critic
#print axioms HarnessInvariants.deactivateOtherModes_clears_hydra_on_switch
#print axioms HarnessInvariants.deactivateOtherModes_clears_autoresearch_planning
#print axioms HarnessInvariants.gridPageStart_contains_selected
#print axioms HarnessInvariants.gridBodyHeight_fits_chrome
#print axioms HarnessInvariants.deepPostTurnCleanup_clears_phase_and_critic
#print axioms HarnessInvariants.deepPostTurnCleanup_clears_singleShot
