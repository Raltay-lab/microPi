/-
Proved protocol invariants for the µPi /swarm model (Slice 5 / T5). Every theorem is machine-checked end to end.

Every theorem cites the Go anchor it mirrors (see the Model.lean header for the
full table). The structural work-horses (count lemmas, uniqueness bridge,
setUnit bounds) live in Invariants.lean; this file assembles them into the
six protocol theorems plus the reachable-state invariant that powers
`SwarmBoundedConcurrency`.

Theorem map (each is a `Swarm.step` consequence, not a hand-waving assertion):
- SwarmBoundedConcurrency  — running units ≤ maxConcurrency (swarm.go L510).
- `SwarmNoOrphanedUnits`     — finalize accepted only when every unit terminal
                               (swarm.go L859 pending/running gate).
- `SwarmFailedUnitsBlockCollect` — unresolved failed units block finalize
                               (swarm.go L861-863 µPi hardening).
- `SwarmRetryNoDuplicate`    — retry requeues the SAME id in place; no new/dup
                               id, old unit terminal (swarm.go L1064-1077,
                               L710-733 duplicate rejection).
- `SwarmAuditorBeforeSynthesis` — finalize requires auditor verdict Pass
                               (swarm.go L895/L896-931; verdict tool, coding/subagents/verdict.go).
- `SwarmModeExclusivity`     — no swarm transition can activate teamwork; pairs
                               with T2's `startTeamworkGuard = !teamworkActive`
                               (Teamwork/Model/Transition.lean L308) and Go's
                               deactivateOtherModes (state.go L337-356).
-/
import Swarm.Model
import Swarm.Invariants

namespace Swarm

/-! ## The safety invariant -/

/-- The swarm safety invariant: unit ids stay pairwise distinct and the number
of running units never exceeds `maxConcurrency`. This is exactly the pair of
properties the guards enforce (dispatch duplicate rejection swarm.go L710-733 and the
L510 concurrency cap), and it is preserved by every transition. -/
def SwarmInv (s : State) : Prop :=
  noDupUnitIds s = true ∧ runningUnitCount s ≤ s.maxConcurrency

/-! ## Bool / guard-extraction helpers -/

/-- `!b = true ↔ b = false` (Bool case split). -/
private theorem bool_not_eq_true (b : Bool) : (!b = true) ↔ (b = false) := by
  cases b <;> decide

/-- Peel the concurrency-cap conjunct out of `dispatchUnitGuard`. The guard is
a left-associated `&&` chain; the cap is the third factor (swarm.go L510). -/
private theorem dispatch_cap (s : State) (uid wid : String)
    (h : dispatchUnitGuard s uid wid = true) :
    runningUnitCount s < s.maxConcurrency := by
  simp only [dispatchUnitGuard] at h
  rw [Bool.and_eq_true] at h
  obtain ⟨hleft, _⟩ := h
  rw [Bool.and_eq_true] at hleft
  obtain ⟨_, hcap⟩ := hleft
  -- hcap : decide (runningUnitCount s < s.maxConcurrency) = true
  rw [decide_eq_true_eq] at hcap
  exact hcap

/-! ## setUnit invariant helpers -/

/-- An id-preserving replacement keeps the whole id list (hence uniqueness). -/
private theorem idOf_setUnit_idPreserving (s : State) (uid : String) (f : SwarmUnit → SwarmUnit)
    (hf : ∀ u, (f u).id = u.id) :
    ((setUnit s uid f).units).map SwarmUnit.id = (s.units).map SwarmUnit.id := by
  have hsu : (setUnit s uid f).units = s.units.map (selMap uid f) := by
    simp [setUnit, selMap]
  rw [hsu]
  exact map_id_selMap s.units uid f (fun u _ => hf u)

/-- A replacement that avoids `Running` never raises the running count. -/
private theorem running_setUnit_notTarget (s : State) (uid : String) (f : SwarmUnit → SwarmUnit)
    (hf : ∀ y ∈ s.units, y.id == uid → (f y).status ≠ UnitStatus.Running) :
    runningUnitCount (setUnit s uid f) ≤ runningUnitCount s :=
  countStatus_setUnit_le_of_notTarget UnitStatus.Running s uid f hf

/-- `setUnit` with an id-preserving, non-Running replacement preserves `SwarmInv`. -/
private theorem inv_setUnit (s s' : State) (uid : String) (f : SwarmUnit → SwarmUnit)
    (hunits : s'.units = (setUnit s uid f).units)
    (hmc : s'.maxConcurrency = s.maxConcurrency)
    (hf_id : ∀ u, (f u).id = u.id)
    (hf_nt : ∀ y ∈ s.units, y.id == uid → (f y).status ≠ UnitStatus.Running)
    (hinv : SwarmInv s) : SwarmInv s' := by
  constructor
  · show noDupIds (s'.units.map SwarmUnit.id) = true
    rw [hunits, idOf_setUnit_idPreserving s uid f hf_id]
    exact hinv.1
  · show countStatus UnitStatus.Running s'.units ≤ s'.maxConcurrency
    rw [hunits, hmc]
    show runningUnitCount (setUnit s uid f) ≤ s.maxConcurrency
    have h1 := running_setUnit_notTarget s uid f hf_nt
    have h2 := hinv.2
    omega

/-- `dispatchUnitEffect` preserves `SwarmInv`: the id list is unchanged
(id-preserving setUnit) and the running count grows by at most one, which the
swarm.go L510 cap bound absorbs. -/
private theorem inv_dispatch (s s' : State) (uid wid : String)
    (hguard : dispatchUnitGuard s uid wid = true)
    (hunits : s'.units = (setUnit s uid
      (fun u => { u with status := UnitStatus.Running, workerId := some wid })).units)
    (hmc : s'.maxConcurrency = s.maxConcurrency)
    (hinv : SwarmInv s) : SwarmInv s' := by
  constructor
  · show noDupIds (s'.units.map SwarmUnit.id) = true
    rw [hunits, idOf_setUnit_idPreserving s uid
      (fun u => { u with status := UnitStatus.Running, workerId := some wid }) (fun u => rfl)]
    exact hinv.1
  · show countStatus UnitStatus.Running s'.units ≤ s'.maxConcurrency
    rw [hunits, hmc]
    have hcap := dispatch_cap s uid wid hguard
    have hfilter : (s.units.filter (fun u => u.id == uid)).length ≤ 1 :=
      filter_length_le_one_of_noDupIds s.units uid hinv.1
    have hset : countStatus UnitStatus.Running
        ((setUnit s uid (fun u => { u with status := UnitStatus.Running, workerId := some wid })).units)
        ≤ countStatus UnitStatus.Running s.units + 1 :=
      countStatus_setUnit_le UnitStatus.Running s uid
        (fun u => { u with status := UnitStatus.Running, workerId := some wid }) hfilter
    have hcap' : countStatus UnitStatus.Running s.units < s.maxConcurrency := hcap
    omega

/-- Transitions that leave `units` and `maxConcurrency` untouched preserve `SwarmInv`. -/
private theorem inv_of_units_eq (s s' : State)
    (hunits : s'.units = s.units) (hmc : s'.maxConcurrency = s.maxConcurrency)
    (hinv : SwarmInv s) : SwarmInv s' := by
  constructor
  · show noDupIds (s'.units.map SwarmUnit.id) = true
    rw [hunits]; exact hinv.1
  · show countStatus UnitStatus.Running s'.units ≤ s'.maxConcurrency
    rw [hunits, hmc]; exact hinv.2

/-! ## retryUnitEffect units / cap preservation -/

private theorem retryUnits (s : State) (uid : String) :
    (retryUnitEffect s uid).units =
      (setUnit s uid (fun u =>
        { u with status := UnitStatus.Pending, workerId := none, retries := 0 })).units := by
  simp only [retryUnitEffect]
  split <;> rfl

private theorem retryMc (s : State) (uid : String) :
    (retryUnitEffect s uid).maxConcurrency = s.maxConcurrency := by
  simp only [retryUnitEffect]
  split <;> rfl

/-! ## Teamwork-orchestrator preservation (mode exclusivity) -/

private theorem ta_spawnAgent (st : Teamwork.Model.State) (id : String)
    (role : Teamwork.Model.Role) (parent : Option String) :
    (Teamwork.Model.spawnAgent st id role parent).orchestrator.teamworkActive
      = st.orchestrator.teamworkActive := rfl

private theorem ta_killAgent (st : Teamwork.Model.State) (id : String) :
    (Teamwork.Model.killAgent st id).orchestrator.teamworkActive
      = st.orchestrator.teamworkActive := rfl

private theorem ta_setUnit (s : State) (id : String) (f : SwarmUnit → SwarmUnit) :
    (setUnit s id f).orchestrator.teamworkActive = s.orchestrator.teamworkActive := rfl

private theorem ta_setSwarmActive (s : State) (b : Bool) :
    (setSwarmActive s b).orchestrator.teamworkActive = s.orchestrator.teamworkActive := rfl

/-- Each killAgent step preserves the orchestrator (killAgent only rewrites `agents`). -/
private theorem killStep_orch (st : Teamwork.Model.State) (u : SwarmUnit) :
    (match u.workerId with
     | some w => Teamwork.Model.killAgent st w
     | none => st).orchestrator = st.orchestrator := by
  generalize hw : u.workerId = o
  cases o with
  | none => rfl
  | some w => rfl

/-- Any fold whose step preserves the orchestrator preserves the orchestrator. -/
private theorem foldl_orch {α : Type} (l : List α)
    (f : Teamwork.Model.State → α → Teamwork.Model.State)
    (hf : ∀ st a, (f st a).orchestrator = st.orchestrator)
    (base : Teamwork.Model.State) :
    (l.foldl f base).orchestrator = base.orchestrator := by
  induction l generalizing base with
  | nil => rfl
  | cons a as ih =>
    simp only [List.foldl_cons]
    exact (ih (f base a)).trans (hf base a)

/-- The stopSwarm worker-kill fold never touches `orchestrator` (killAgent only
rewrites `agents`), so the orchestrator flag survives the fold. -/
private theorem foldl_kill_orch (L : List SwarmUnit) (base : Teamwork.Model.State) :
    (L.foldl (fun st u =>
        match u.workerId with
        | some w => Teamwork.Model.killAgent st w
        | none => st) base).orchestrator = base.orchestrator :=
  foldl_orch L _ killStep_orch base

/-- stopSwarm only flips `swarmActive`; `teamworkActive` is untouched. -/
private theorem stopSwarm_orch_ta (s : State) :
    (stopSwarmEffect s).orchestrator.teamworkActive = s.orchestrator.teamworkActive := by
  have hfold := foldl_kill_orch
    (s.units.filter (fun u => u.status == UnitStatus.Running)) s.toState
  simp only [stopSwarmEffect]
  exact congrArg (fun o => o.teamworkActive) hfold

/-- Mapping a list of ids to fresh Pending units and back to ids is the identity. -/
private theorem mapIds_of_mk (ids : List String) :
    List.map SwarmUnit.id
      (ids.map (fun id => ({ id := id, status := UnitStatus.Pending, workerId := none, retries := 0 } : SwarmUnit)))
      = ids := by
  induction ids with
  | nil => rfl
  | cons x xs ih =>
    simp [List.map_cons, ih]

/-! ## Preservation of the invariant across every event -/

theorem SwarmInv_preserved (s s' : State) (e : Event)
    (h : Swarm.step s e s') (hinv : SwarmInv s) : SwarmInv s' := by
  cases e with
  | StartSwarm objective mc mr =>
    simp only [Swarm.step, Swarm.stepCase] at h
    obtain ⟨_, hs'⟩ := h
    subst hs'
    constructor
    · show noDupIds ((startSwarmEffect s objective mc mr).units.map SwarmUnit.id) = true
      simp [startSwarmEffect, noDupIds]
    · show countStatus UnitStatus.Running (startSwarmEffect s objective mc mr).units
        ≤ (startSwarmEffect s objective mc mr).maxConcurrency
      simp [startSwarmEffect, countStatus]
  | DispatchUnits ids =>
    simp only [Swarm.step, Swarm.stepCase] at h
    obtain ⟨hg, hs'⟩ := h
    -- peel the guard to noDupIds ids and the all-fresh conjunct
    have hguard : dispatchUnitsGuard s ids = true := hg
    simp only [dispatchUnitsGuard] at hguard
    rw [Bool.and_eq_true] at hguard
    obtain ⟨hleft, hfall⟩ := hguard
    rw [Bool.and_eq_true] at hleft
    obtain ⟨_, hnd_ids⟩ := hleft
    subst hs'
    constructor
    · show noDupIds ((dispatchUnitsEffect s ids).units.map SwarmUnit.id) = true
      have hunits : (dispatchUnitsEffect s ids).units =
          s.units ++ ids.map (fun id =>
            ({ id := id, status := UnitStatus.Pending, workerId := none, retries := 0 } : SwarmUnit)) := by
        simp [dispatchUnitsEffect, appendUnits]
      rw [hunits, List.map_append, mapIds_of_mk]
      have hnA : (s.units.map SwarmUnit.id).Nodup := (noDupIds_eq_nodup _).mp hinv.1
      have hnB : ids.Nodup := (noDupIds_eq_nodup _).mp hnd_ids
      have hdisj : ∀ a ∈ s.units.map SwarmUnit.id, ∀ b ∈ ids, a ≠ b := by
        intro a ha b hb heq
        rcases List.mem_map.mp ha with ⟨u, hu, huaid⟩
        have hfresh : !s.units.any (fun u => u.id == b) = true :=
          List.all_eq_true.mp hfall b hb
        have hf : s.units.any (fun u => u.id == b) = false :=
          (bool_not_eq_true _).mp hfresh
        have huidb : u.id = b := huaid.trans heq
        have hbeq : (u.id == b) = true := by rw [huidb]; simp
        have hany : s.units.any (fun u => u.id == b) = true :=
          List.any_eq_true.mpr ⟨u, hu, hbeq⟩
        rw [hf] at hany
        exact Bool.noConfusion hany
      exact (noDupIds_eq_nodup _).mpr (List.nodup_append.mpr ⟨hnA, hnB, hdisj⟩)
    · show countStatus UnitStatus.Running (dispatchUnitsEffect s ids).units
        ≤ (dispatchUnitsEffect s ids).maxConcurrency
      have hunits : (dispatchUnitsEffect s ids).units =
          s.units ++ ids.map (fun id =>
            ({ id := id, status := UnitStatus.Pending, workerId := none, retries := 0 } : SwarmUnit)) := by
        simp [dispatchUnitsEffect, appendUnits]
      have hmc : (dispatchUnitsEffect s ids).maxConcurrency = s.maxConcurrency := by
        simp [dispatchUnitsEffect, appendUnits]
      rw [hunits, hmc, countStatus_append_add]
      have hzero : countStatus UnitStatus.Running (ids.map (fun id =>
            ({ id := id, status := UnitStatus.Pending, workerId := none, retries := 0 } : SwarmUnit))) = 0 := by
        apply countStatus_eq_zero_of_notTarget UnitStatus.Running
        intro p hp
        rcases List.mem_map.mp hp with ⟨_, _, rfl⟩
        show UnitStatus.Pending ≠ UnitStatus.Running
        decide
      rw [hzero, Nat.add_zero]
      exact hinv.2
  | SchedulerTick =>
    simp only [Swarm.step, Swarm.stepCase] at h
    obtain ⟨_, hcase⟩ := h
    cases hcase with
    | inl hnoop =>
      subst hnoop
      exact hinv
    | inr hdisp =>
      obtain ⟨uid, wid, hguard, hs'⟩ := hdisp
      subst hs'
      have hunits : (dispatchUnitEffect s uid wid).units =
          (setUnit s uid (fun u =>
            { u with status := UnitStatus.Running, workerId := some wid })).units := by
        simp [dispatchUnitEffect, mapTeamwork]
      have hmc : (dispatchUnitEffect s uid wid).maxConcurrency = s.maxConcurrency := by
        simp [dispatchUnitEffect, mapTeamwork]
        rfl
      exact inv_dispatch s (dispatchUnitEffect s uid wid) uid wid hguard hunits hmc hinv
  | DispatchUnit unitId workerId =>
    simp only [Swarm.step, Swarm.stepCase] at h
    obtain ⟨hg, hs'⟩ := h
    subst hs'
    have hunits : (dispatchUnitEffect s unitId workerId).units =
        (setUnit s unitId (fun u =>
          { u with status := UnitStatus.Running, workerId := some workerId })).units := by
      simp [dispatchUnitEffect, mapTeamwork]
    have hmc : (dispatchUnitEffect s unitId workerId).maxConcurrency = s.maxConcurrency := by
      simp [dispatchUnitEffect, mapTeamwork]
      rfl
    exact inv_dispatch s (dispatchUnitEffect s unitId workerId) unitId workerId hg hunits hmc hinv
  | UnitFinish unitId workerId outcome =>
    simp only [Swarm.step, Swarm.stepCase] at h
    obtain ⟨_, hcase⟩ := h
    cases outcome with
    | Done =>
      have hunits : s'.units = (setUnit s unitId (fun u => { u with status := UnitStatus.Done })).units := by
        rw [hcase]; simp [unitDoneEffect, mapTeamwork]
      have hmc : s'.maxConcurrency = s.maxConcurrency := by
        rw [hcase]; simp [unitDoneEffect, mapTeamwork]
        rfl
      exact inv_setUnit s s' unitId (fun u => { u with status := UnitStatus.Done })
        hunits hmc (fun u => rfl)
        (fun _ _ _ => by show UnitStatus.Done ≠ UnitStatus.Running; decide) hinv
    | WorkerError =>
      rcases hcase with ⟨_, hs'⟩ | ⟨_, hs'⟩
      · -- auto-retry branch: requeue Pending
        have hunits : s'.units = (setUnit s unitId (fun u =>
            { u with status := UnitStatus.Pending, workerId := none, retries := u.retries + 1 })).units := by
          rw [hs']; simp [unitAutoRetryEffect, mapTeamwork]
        have hmc : s'.maxConcurrency = s.maxConcurrency := by
          rw [hs']; simp [unitAutoRetryEffect, mapTeamwork]
          rfl
        exact inv_setUnit s s' unitId (fun u =>
            { u with status := UnitStatus.Pending, workerId := none, retries := u.retries + 1 })
          hunits hmc (fun u => rfl)
          (fun _ _ _ => by show UnitStatus.Pending ≠ UnitStatus.Running; decide) hinv
      · -- exhausted branch: Failed
        have hunits : s'.units = (setUnit s unitId (fun u =>
            { u with status := UnitStatus.Failed, workerId := none })).units := by
          rw [hs']; simp [unitFailEffect, mapTeamwork]
        have hmc : s'.maxConcurrency = s.maxConcurrency := by
          rw [hs']; simp [unitFailEffect, mapTeamwork]
          rfl
        exact inv_setUnit s s' unitId (fun u =>
            { u with status := UnitStatus.Failed, workerId := none })
          hunits hmc (fun u => rfl)
          (fun _ _ _ => by show UnitStatus.Failed ≠ UnitStatus.Running; decide) hinv
    | WorkerVanished =>
      have hunits : s'.units = (setUnit s unitId (fun u => { u with status := UnitStatus.Failed })).units := by
        rw [hcase]; simp [unitVanishEffect]
      have hmc : s'.maxConcurrency = s.maxConcurrency := by
        rw [hcase]; simp [unitVanishEffect, setUnit]
      exact inv_setUnit s s' unitId (fun u => { u with status := UnitStatus.Failed })
        hunits hmc (fun u => rfl)
        (fun _ _ _ => by show UnitStatus.Failed ≠ UnitStatus.Running; decide) hinv
  | CollectUnits =>
    simp only [Swarm.step, Swarm.stepCase] at h
    obtain ⟨_, hs'⟩ := h
    subst hs'
    exact hinv
  | RetryUnit unitId =>
    simp only [Swarm.step, Swarm.stepCase] at h
    obtain ⟨_, hs'⟩ := h
    have hunits : s'.units = (setUnit s unitId (fun u =>
        { u with status := UnitStatus.Pending, workerId := none, retries := 0 })).units := by
      rw [hs']; exact retryUnits s unitId
    have hmc : s'.maxConcurrency = s.maxConcurrency := by
      rw [hs']; exact retryMc s unitId
    exact inv_setUnit s s' unitId (fun u =>
        { u with status := UnitStatus.Pending, workerId := none, retries := 0 })
      hunits hmc (fun u => rfl)
      (fun _ _ _ => by show UnitStatus.Pending ≠ UnitStatus.Running; decide) hinv
  | SettleNudge =>
    simp only [Swarm.step, Swarm.stepCase] at h
    obtain ⟨_, hs'⟩ := h
    have hunits : s'.units = s.units := by rw [hs']; rfl
    have hmc : s'.maxConcurrency = s.maxConcurrency := by rw [hs']; rfl
    exact inv_of_units_eq s s' hunits hmc hinv
  | RecordAuditorVerdict v =>
    simp only [Swarm.step, Swarm.stepCase] at h
    obtain ⟨_, hs'⟩ := h
    have hunits : s'.units = s.units := by rw [hs']; rfl
    have hmc : s'.maxConcurrency = s.maxConcurrency := by rw [hs']; rfl
    exact inv_of_units_eq s s' hunits hmc hinv
  | SynthesizeSwarm =>
    simp only [Swarm.step, Swarm.stepCase] at h
    obtain ⟨_, hs'⟩ := h
    have hunits : s'.units = s.units := by
      rw [hs']; simp [synthesizeEffect, setSwarmActive]
    have hmc : s'.maxConcurrency = s.maxConcurrency := by
      rw [hs']; simp [synthesizeEffect, setSwarmActive]
    exact inv_of_units_eq s s' hunits hmc hinv
  | StopSwarm =>
    simp only [Swarm.step, Swarm.stepCase] at h
    obtain ⟨_, hs'⟩ := h
    have hunits : s'.units = s.units := by rw [hs']; rfl
    have hmc : s'.maxConcurrency = s.maxConcurrency := by rw [hs']; rfl
    exact inv_of_units_eq s s' hunits hmc hinv

/-! ## Reachability -/

theorem SwarmInv_initial : SwarmInv swarmInitialState := by
  constructor
  · show noDupIds (swarmInitialState.units.map SwarmUnit.id) = true
    simp [swarmInitialState, noDupIds]
  · show countStatus UnitStatus.Running swarmInitialState.units ≤ swarmInitialState.maxConcurrency
    simp [swarmInitialState, countStatus]

/-- The invariant holds at every state reachable from a state that satisfies it. -/
theorem SwarmInv_reachable : ∀ {a b : State}, StepStar a b → SwarmInv a → SwarmInv b := by
  intro a b hab
  induction hab with
  | refl _ => exact fun hinv => hinv
  | tail h₁ h₂ ih => exact fun hinv => ih (SwarmInv_preserved _ _ _ h₁ hinv)

/-! ## The six protocol theorems -/

/-- **SwarmBoundedConcurrency.** From the initial board, every reachable state
satisfies `runningUnitCount ≤ maxConcurrency`. This is the cap
guard (`runningCount >= maxConcurrent` blocks dispatch at swarm.go L510), lifted
from the guard to all reachable states by the invariant. -/
theorem SwarmBoundedConcurrency (s : State) (h : StepStar swarmInitialState s) :
    runningUnitCount s ≤ s.maxConcurrency :=
  (SwarmInv_reachable h SwarmInv_initial).2

/-- **SwarmNoOrphanedUnits.** The finalize path (`swarm_collect` with
synthesis) is accepted only when the board is drained: no pending and no
running units remain, i.e. every unit is terminal (Done/Failed). Extracted from
auditorGateReached (swarm.go L859 pending/running gate, µPi L861-863). -/
theorem SwarmNoOrphanedUnits (s s' : State) (h : Swarm.step s .SynthesizeSwarm s') :
    pendingUnitCount s = 0 ∧ runningUnitCount s = 0 := by
  simp only [Swarm.step, Swarm.stepCase] at h
  obtain ⟨hg, _⟩ := h
  -- hg : synthesizeGuard s = true
  simp only [synthesizeGuard] at hg
  rw [Bool.and_eq_true] at hg
  obtain ⟨hg1, _⟩ := hg
  rw [Bool.and_eq_true] at hg1
  obtain ⟨_, hg2⟩ := hg1
  -- hg2 : auditorGateReached s = true
  simp only [auditorGateReached] at hg2
  rw [Bool.and_eq_true] at hg2
  obtain ⟨hg3, _⟩ := hg2
  rw [Bool.and_eq_true] at hg3
  obtain ⟨hgA, hrun0⟩ := hg3
  rw [Bool.and_eq_true] at hgA
  obtain ⟨_, hpending0⟩ := hgA
  exact ⟨LawfulBEq.eq_of_beq hpending0, LawfulBEq.eq_of_beq hrun0⟩

/-- **SwarmFailedUnitsBlockCollect.** If any unit is Failed-unresolved, the
finalize path is blocked: no `SynthesizeSwarm` step exists. This is the µPi
hardening at swarm.go L861-863 (the !anyFailed conjunct of auditorGateReached). -/
theorem SwarmFailedUnitsBlockCollect (s s' : State) (hfail : anyFailed s = true) :
    ¬ Swarm.step s .SynthesizeSwarm s' := by
  intro hstep
  simp only [Swarm.step, Swarm.stepCase] at hstep
  obtain ⟨hg, _⟩ := hstep
  simp only [synthesizeGuard] at hg
  rw [Bool.and_eq_true] at hg
  obtain ⟨hg1, _⟩ := hg
  rw [Bool.and_eq_true] at hg1
  obtain ⟨_, hg2⟩ := hg1
  -- hg2 : auditorGateReached s = true
  simp only [auditorGateReached] at hg2
  rw [Bool.and_eq_true] at hg2
  obtain ⟨_, hna⟩ := hg2
  -- hna : !anyFailed s = true
  have haf : anyFailed s = false := (bool_not_eq_true _).mp hna
  rw [haf] at hfail
  exact Bool.noConfusion hfail

/-- **SwarmRetryNoDuplicate.** `/swarm retry-failed` requeues the SAME unit id
in place (Go-faithful; swarm.go L1064-1077 mints no new id). After a guarded
`RetryUnit`: the id list is unchanged (no new/duplicate id) and the old unit was
Failed (terminal). This mirrors the dispatch duplicate rejection (swarm.go
L710-733) — retry never introduces a duplicate id. (The requeued unit is reset
to Pending by `retryUnitEffect`; the safety property captured here is
id-stability together with the old unit being terminal.) -/
theorem SwarmRetryNoDuplicate (s s' : State) (uid : String)
    (h : Swarm.step s (.RetryUnit uid) s') :
    s'.units.map SwarmUnit.id = s.units.map SwarmUnit.id ∧
    (findUnit s uid).map SwarmUnit.status = some UnitStatus.Failed := by
  simp only [Swarm.step, Swarm.stepCase] at h
  obtain ⟨hg, hs'⟩ := h
  -- peel retryUnitGuard: the unit exists and is Failed
  have hguard : retryUnitGuard s uid = true := hg
  simp only [retryUnitGuard] at hguard
  rw [Bool.and_eq_true] at hguard
  obtain ⟨_, hmatch⟩ := hguard
  have hfailed : ∃ u, findUnit s uid = some u ∧ u.status = UnitStatus.Failed := by
    cases hfu : findUnit s uid with
    | none =>
      simp [hfu] at hmatch
    | some u =>
      simp [hfu] at hmatch
      exact ⟨u, rfl, hmatch⟩
  obtain ⟨u, hfu, hstatus⟩ := hfailed
  constructor
  · -- id list unchanged (id-preserving setUnit)
    have hsu : s'.units = (setUnit s uid (fun u =>
        { u with status := UnitStatus.Pending, workerId := none, retries := 0 })).units := by
      rw [hs']; exact retryUnits s uid
    rw [hsu]
    exact idOf_setUnit_idPreserving s uid (fun u =>
      { u with status := UnitStatus.Pending, workerId := none, retries := 0 }) (fun u => rfl)
  · -- old unit was Failed
    rw [hfu]
    simp [hstatus]

/-- **SwarmAuditorBeforeSynthesis.** The finalize path requires the auditor
verdict Pass to have been recorded (swarm.go L895 gate; the auditor runs at
L896-931; verdict recorded via the verdict tool, coding/subagents/verdict.go). Extracted from synthesizeGuard. -/
theorem SwarmAuditorBeforeSynthesis (s s' : State) (h : Swarm.step s .SynthesizeSwarm s') :
    s.auditorPassed = some AuditorVerdict.Pass := by
  simp only [Swarm.step, Swarm.stepCase] at h
  obtain ⟨hg, _⟩ := h
  simp only [synthesizeGuard] at hg
  rw [Bool.and_eq_true] at hg
  obtain ⟨_, hpass⟩ := hg
  -- hpass : (s.auditorPassed == some AuditorVerdict.Pass) = true
  exact LawfulBEq.eq_of_beq hpass

/-- **SwarmModeExclusivity.** No swarm transition can activate teamwork: if
`teamworkActive` is false before a guarded swarm step, it is false after. This
is the swarm-side mirror of T2's `startTeamworkGuard = !teamworkActive`
(Teamwork/Model/Transition.lean:308) and of Go's `deactivateOtherModes`
(state.go L337-356): the two mode flags are never simultaneously active. -/
theorem SwarmModeExclusivity (s s' : State) (e : Event)
    (h : Swarm.step s e s') (hmutual : s.orchestrator.teamworkActive = false) :
    s'.orchestrator.teamworkActive = false := by
  cases e with
  | StartSwarm objective mc mr =>
    simp only [Swarm.step, Swarm.stepCase] at h
    obtain ⟨_, hs'⟩ := h
    subst hs'
    -- startSwarmEffect forces teamworkActive := false
    simp [startSwarmEffect]
  | DispatchUnits ids =>
    simp only [Swarm.step, Swarm.stepCase] at h
    obtain ⟨_, hs'⟩ := h
    subst hs'
    -- appendUnits preserves the orchestrator
    have : (dispatchUnitsEffect s ids).orchestrator.teamworkActive
        = s.orchestrator.teamworkActive := by
      simp [dispatchUnitsEffect, appendUnits]
    rw [this]; exact hmutual
  | SchedulerTick =>
    simp only [Swarm.step, Swarm.stepCase] at h
    obtain ⟨_, hcase⟩ := h
    cases hcase with
    | inl hnoop =>
      subst hnoop
      exact hmutual
    | inr hdisp =>
      obtain ⟨uid, wid, _, hs'⟩ := hdisp
      subst hs'
      have : (dispatchUnitEffect s uid wid).orchestrator.teamworkActive
          = s.orchestrator.teamworkActive := by
        simp only [dispatchUnitEffect, mapTeamwork]
        rw [ta_spawnAgent]
        -- (setUnit s uid f).toState = s.toState
        have hto : (setUnit s uid (fun u =>
            { u with status := UnitStatus.Running, workerId := some wid })).toState = s.toState := rfl
        rw [hto]
      rw [this]; exact hmutual
  | DispatchUnit unitId workerId =>
    simp only [Swarm.step, Swarm.stepCase] at h
    obtain ⟨_, hs'⟩ := h
    subst hs'
    have : (dispatchUnitEffect s unitId workerId).orchestrator.teamworkActive
        = s.orchestrator.teamworkActive := by
      simp only [dispatchUnitEffect, mapTeamwork]
      rw [ta_spawnAgent]
      have hto : (setUnit s unitId (fun u =>
          { u with status := UnitStatus.Running, workerId := some workerId })).toState = s.toState := rfl
      rw [hto]
    rw [this]; exact hmutual
  | UnitFinish unitId workerId outcome =>
    simp only [Swarm.step, Swarm.stepCase] at h
    obtain ⟨_, hcase⟩ := h
    cases outcome with
    | Done =>
      have : s'.orchestrator.teamworkActive = s.orchestrator.teamworkActive := by
        rw [hcase]
        simp only [unitDoneEffect, mapTeamwork]
        rw [ta_killAgent]
        have hto : (setUnit s unitId (fun u => { u with status := UnitStatus.Done })).toState = s.toState := rfl
        rw [hto]
      rw [this]; exact hmutual
    | WorkerError =>
      rcases hcase with ⟨_, hs'⟩ | ⟨_, hs'⟩
      · have : s'.orchestrator.teamworkActive = s.orchestrator.teamworkActive := by
          rw [hs']
          simp only [unitAutoRetryEffect, mapTeamwork]
          rw [ta_killAgent]
          have hto : (setUnit s unitId (fun u =>
              { u with status := UnitStatus.Pending, workerId := none, retries := u.retries + 1 })).toState
              = s.toState := rfl
          rw [hto]
        rw [this]; exact hmutual
      · have : s'.orchestrator.teamworkActive = s.orchestrator.teamworkActive := by
          rw [hs']
          simp only [unitFailEffect, mapTeamwork]
          rw [ta_killAgent]
          have hto : (setUnit s unitId (fun u =>
              { u with status := UnitStatus.Failed, workerId := none })).toState = s.toState := rfl
          rw [hto]
        rw [this]; exact hmutual
    | WorkerVanished =>
      have : s'.orchestrator.teamworkActive = s.orchestrator.teamworkActive := by
        rw [hcase]
        -- unitVanishEffect = setUnit, preserves orchestrator
        have hto : (unitVanishEffect s unitId).toState = s.toState := by
          simp [unitVanishEffect]
          rfl
        have : (unitVanishEffect s unitId).orchestrator.teamworkActive
            = (unitVanishEffect s unitId).toState.orchestrator.teamworkActive := rfl
        rw [this, hto]
      rw [this]; exact hmutual
  | CollectUnits =>
    simp only [Swarm.step, Swarm.stepCase] at h
    obtain ⟨_, hs'⟩ := h
    subst hs'
    exact hmutual
  | RetryUnit unitId =>
    simp only [Swarm.step, Swarm.stepCase] at h
    obtain ⟨_, hs'⟩ := h
    have : s'.orchestrator.teamworkActive = s.orchestrator.teamworkActive := by
      rw [hs']
      simp only [retryUnitEffect]
      split <;> rfl
    rw [this]; exact hmutual
  | SettleNudge =>
    simp only [Swarm.step, Swarm.stepCase] at h
    obtain ⟨_, hs'⟩ := h
    have : s'.orchestrator.teamworkActive = s.orchestrator.teamworkActive := by
      rw [hs']; rfl
    rw [this]; exact hmutual
  | RecordAuditorVerdict v =>
    simp only [Swarm.step, Swarm.stepCase] at h
    obtain ⟨_, hs'⟩ := h
    have : s'.orchestrator.teamworkActive = s.orchestrator.teamworkActive := by
      rw [hs']; rfl
    rw [this]; exact hmutual
  | SynthesizeSwarm =>
    simp only [Swarm.step, Swarm.stepCase] at h
    obtain ⟨_, hs'⟩ := h
    have : s'.orchestrator.teamworkActive = s.orchestrator.teamworkActive := by
      rw [hs']
      -- synthesizeEffect = setSwarmActive { s with synthesized := true } false
      have h1 : synthesizeEffect s =
          setSwarmActive { s with synthesized := true } false := rfl
      rw [h1, ta_setSwarmActive]
    rw [this]; exact hmutual
  | StopSwarm =>
    simp only [Swarm.step, Swarm.stepCase] at h
    obtain ⟨_, hs'⟩ := h
    rw [hs', stopSwarm_orch_ta s]
    exact hmutual

end Swarm