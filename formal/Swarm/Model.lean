/-
Model of the µPi /swarm protocol (Slice 5 / T5): flat bounded-concurrency
Fan-Out/Fan-In worker pool, built ON TOP of the verified Teamwork model
(formal/Teamwork/Model/{State,Transition}.lean, gate 3/3 PASS @ 148705ab4).

Ground truth (read in full before modeling; every guard/effect below cites
verified swarm.go line anchors):
- coding/workflows/swarm.go
    L33   swarmInvokeRetryBackoff = time.Second (auto-retry backoff; TIME — elided)
    L44   SwarmUnit.Status enum: "pending" | "running" | "done" | "failed"
    L50   SwarmUnit.Retries
    L60-61 SwarmBoard.MaxConcurrent / MaxRetries
    L79   maxSwarmSettleNudges = 3
    L84-128 onSwarmBeforeSettle (early-stop nudge hardening)
    L160  countSwarmUnits
    L227-258 startSwarm  (L228 deactivateOtherModes("swarm"); L230 stopSwarm("")
          replaces a previous run; L232-233 MaxConcurrent default; L239-246 board init)
    L283-315 stopSwarm   (L293 board.Active = false; L297 activeMode = "";
          L285-307 kill running workers)
    L317-377 ensureSwarmSchedulerRunning (150ms ticker; allDrained exit re-check)
    L384-612 swarmTick:
          L402-405 early return when not active
          L425-446 failOrRetryUnit (L426-435 auto-retry: retries < maxRetries ->
                Pending, Retries++, WorkerID cleared, backoff; L436-445 else Failed)
          L447-504 reconcile running units (L451-458 worker vanished -> Failed;
                L462-495 done path incl. L481 status done + L493 mgr.Kill;
                L496-502 failed/timedout/killed -> failOrRetryUnit)
          L506-560 dispatch pass (L510 `runningCount >= maxConcurrent` cap;
                L514 pending-only; L550 status running; L543-548 B3 stillActive
                orphan-kill)
          L563-597 merge-by-unit-id; L591 allDrained
    L641-780 swarmDispatchTool (L696 requires active session; L710-733 duplicate-id
          rejection incl. intra-batch; L762-764 append + notified/settleNudges reset)
    L810-970 swarmCollectTool:
          L854-864 finalize gates (L856 0 units; L859 pending/running; L861-863
                µPi hardening: unresolved failed units block finalization)
          L896-931 independent adversarial auditor (L896 AuditorEnabled;
                L915 InvokeAndWait; L926-929 !ares.Verdict.Passed() -> REJECTED)
          L932-951 finalize (L944 board.Active = false; L948 activeMode = "")
    L1030-1100 retrySwarmUnits (L1040 failed-only match; L1045-1052 needDeactivate
          -> deactivateOtherModes("swarm"); L1064-1077 IN-PLACE requeue of the SAME
          unit id: Pending, Retries = 0, WorkerID/Error cleared; L1079-1083
          reactivate board + activeMode)
- coding/workflows/state.go L337-356 deactivateOtherModes (mode exclusivity:
  switching modes tears down the previous one)
- coding/subagents/verdict.go verdict tool: a judge launched with InvokeSpec.Verdict records "pass"/"fail" by calling it (InvokeResult.Verdict); prose is never read as a verdict
- coding/workflows/config.go L22 DefaultSwarmMaxConcurrent = 6, L24
  DefaultSwarmMaxRetries = 1, L78-84 AuditorEnabled (default true)

Design notes / deliberate deviations (all flagged here AND on the board so the
gate can audit them):
1. STATUS SET: the task design proposed {Pending, Running, Done, Failed, Retired};
   Go has exactly four statuses (swarm.go L44). Retired would be a dead
   constructor no transition can produce (the N10 "invariant theater" failure
   mode), so it is NOT modeled.
2. RETRY: the task design proposed "fresh unit id; old unit terminal". The Go
   implementation requeues the SAME unit in place (retrySwarmUnits L1064-1077:
   Status = "pending", Retries = 0, WorkerID = ""; no new unit is ever created,
   and swarm_dispatch L710-733 actively REJECTS duplicate ids). The model is
   Go-faithful: `RetryUnit` requeues in place; `SwarmRetryNoDuplicate` in
   Proofs.lean states the real no-duplication property: the unit id list is
   unchanged (no new/duplicate id) and the requeued unit was Failed before the
   requeue. The requeued unit is then an ordinary Pending unit: any subsequent
   dispatch is subject to `dispatchUnitGuard`'s fresh-worker conjunct like any
   other dispatch — the retry theorem itself says nothing about worker ids.
3. AUDITOR VERDICT is RUN-LEVEL, not per-unit: the synthesis audit (L896-931)
   runs one independent auditor over the whole board, so `auditorPassed`
   is a field of Swarm.State, not of SwarmUnit. N29 INVALIDATION: every
   unit-mutating effect (DispatchUnits, DispatchUnit, UnitFinish Done /
   auto-retry / fail / vanished, RetryUnit) clears `auditorPassed := none`, so
   synthesis requires a verdict recorded AFTER the last unit mutation. This
   mirrors Go, which re-runs the auditor INLINE on every swarm_collect
   synthesis (L896): a verdict computed before a unit change can never exist
   in Go, so the model forbids it too.
4. MODE EXCLUSIVITY: Go's startSwarm CALLS deactivateOtherModes("swarm")
   (L228) — it tears teamwork down rather than refusing. The model HARDENS to
   a blocking guard (`startSwarmGuard` requires both flags false), mirroring
   T2's `startTeamworkGuard = !teamworkActive` pattern (Transition.lean). Same
   class as the documented merge-unanimity / victory-coverage hardenings: a
   spec requirement for the model, not a Go code guarantee. Likewise
   `RetryUnit` requires ¬teamworkActive instead of Go's
   deactivateOtherModes-at-L1052 teardown.
5. ELIDED (temporal/plumbing, no state-invariant content): the 150ms ticker,
   the retry backoff map (nextRetryAt, L33/L432), transcript/summary capture,
   artifact paths, BoardNotes, `notified` drain notification flag (L591-597),
   title/prompt field validation (L712-719), sanitized-filename id collision
   checks (L719-727 — the model keeps raw-id uniqueness only), and the B3
   stillActive dispatch race (L543-548: a dispatch racing stopSwarm kills the
   orphaned worker; modeled only via the StopSwarm kill effect).
6. Teamwork delegation: worker agents live in the inherited
   Teamwork.Model.State.agents list; dispatch spawns them with
   `Teamwork.Model.spawnAgent` (role Worker, parent none — Go uses
   SilentParent: true, L535) and completion/stop kill them with
   `Teamwork.Model.killAgent`. Hub membership itself (jobs.Manager) is outside
   the modeled state: a "worker vanished from hub" (L451-458) leaves the agent
   record untouched, exactly as the hub deletion leaves no board trace.
7. AUDITOR ENABLED: Go runs the auditor only when config AuditorEnabled is
   true (config.go L78-84, default true; swarm.go L896 guards on it), so with
   AuditorEnabled=false a collect finalizes WITHOUT any audit verdict. The
   model HARDENS: `synthesizeGuard` unconditionally requires
   `auditorPassed = some .Pass` regardless of any enable flag (the flag is not
   modeled). Same class as deviations 1/4: a spec requirement for the model,
   not a Go code guarantee.
8. DISPATCH INVOKE FAILURE (deliberate UNDER-approximation): the Go dispatch
   pass routes an `mgr.Invoke` error through `failOrRetryUnit` (swarm.go
   L537-540) — the unit is retried or failed WITHOUT ever becoming Running.
   The model's `DispatchUnit`/`SchedulerTick` events model only the success
   branch (pending -> Running); the dispatch-time Invoke-failure branch is
   omitted entirely. This makes the model's transition relation strictly
   SMALLER than Go's: any counterexample found in the model is a genuine Go
   behavior. Scope of the omission, stated precisely: `UnitFinish .WorkerError`
   covers failures AFTER a worker started, so it does NOT cover the omitted
   branch (the unit never reaches Running there); the omission only ever
   REMOVES edges, so it cannot fabricate invariant violations (safety theorems
   constrain the modeled surface only), but liveness-shaped defects on the
   omitted path (compare the Teamwork watchdog cap-bypass, BugLedger (e)/
   (g-2b)) are outside the model's scope.
   The Go `failOrRetryUnit` behavior is modeled instead at the RUNNING stage
   via `UnitFinish .WorkerError` (Go: the reconcile pass reads a completed
   worker's error — swarm.go L462-475 error-prefixed StateDetail,
   L496-502 failed/timed-out/killed — and calls `failOrRetryUnit`; the
   dispatch-time stillActive guard is L543-548) — a different, later point in
   the lifecycle.
-/
import Teamwork.Model.State
import Teamwork.Model.Transition

namespace Swarm

/-! ## Units, outcomes, verdicts -/

/-- Unit lifecycle. Go ground truth: SwarmUnit.Status (swarm.go L44) is exactly
"pending" | "running" | "done" | "failed". The design proposal's fifth status
`Retired` is NOT modeled: no Go transition produces it and no guard consumes
it (dead constructor = invariant theater). -/
inductive UnitStatus where
  | Pending
  | Running
  | Done
  | Failed
  deriving DecidableEq, Repr

/-- Display helper for `#eval` board summaries (not part of the model). -/
instance : ToString UnitStatus where
  toString
    | .Pending => "pending"
    | .Running => "running"
    | .Done => "done"
    | .Failed => "failed"

/-- Reconcile outcomes for a running unit (swarmTick step 1, swarm.go L447-504).
`workerError` covers a turn error surfaced through an Idle/Done job with an
"error:" StateDetail (swarm.go L462-475, µPi B1) and the Failed/TimedOut/Killed job
statuses (swarm.go L496-502) — both route through failOrRetryUnit (L425-446).
`workerVanished` covers the hub lookup miss: the unit is marked
failed DIRECTLY at swarm.go L451-458, bypassing failOrRetryUnit (no retry). -/
inductive UnitOutcome where
  | Done
  | WorkerError
  | WorkerVanished
  deriving DecidableEq, Repr

/-- Independent-auditor verdict for a synthesis attempt. Go ground truth:
the verdict tool call (coding/subagents/verdict.go): decision "pass" or "fail" recorded by
the call, none when the turn ends without it. The auditor runs inside swarmCollectTool (swarm.go L896-931,
AuditorEnabled default true, config.go L78-84); the model splits it into the
predecessor event `RecordAuditorVerdict` so the ordering "audit before
finalization" is an explicit guard — the swarm.go L895 anchor —
`synthesizeGuard` requires `auditorPassed = some .Pass`). -/
inductive AuditorVerdict where
  | Pass
  | Fail
  deriving DecidableEq, Repr

/-- One work unit. Fields beyond the four invariants-relevant ones (status,
workerId, retries, id) are elided per the header note 5: Title/Prompt/TypeName/
Workspace/Model/ResultPath/Summary/Error/timestamps carry no protocol-invariant
content. `workerId` is the `spawnedBy` link: the mgr.Invoke result id
(swarm.go L551 `u.WorkerID = res.ID`), cleared on (auto-)retry (L429), on
hard-fail (L438), and on manual retry (L1071); it is RETAINED on done for the
ledger trail, as in Go. -/
structure SwarmUnit where
  id : String
  status : UnitStatus
  workerId : Option String
  retries : Nat
  deriving DecidableEq, Repr

/-! ## Swarm state -/

/-- Full /swarm protocol state: extends the verified Teamwork state so the
mode flags (`orchestrator.teamworkActive` / `orchestrator.swarmActive`,
mutually exclusive via deactivateOtherModes, state.go L337-356) and the agent
list (which hosts swarm worker agents) are inherited unchanged.
`swarmActive` mirrors `activeMode == "swarm" && board.Active`: in Go,
activeMode and board.Active are two flags but every swarm transition moves them
together — startSwarm sets both, stopSwarm clears both, retrySwarmUnits
sets both (swarm.go L239-243 / L293-297 / L1079-1083), so the model unifies
them into the inherited `swarmActive` field. -/
structure State extends Teamwork.Model.State where
  units : List SwarmUnit
  swarmObjective : String
  maxConcurrency : Nat
  maxRetries : Nat
  settleNudges : Nat
  auditorPassed : Option AuditorVerdict
  synthesized : Bool
  deriving DecidableEq, Repr

/-- config.go L22: `DefaultSwarmMaxConcurrent = 6`. -/
def defaultSwarmMaxConcurrent : Nat := 6

/-- config.go L24: `DefaultSwarmMaxRetries = 1` (EffectiveMaxRetries, config.go
L67-76). -/
def defaultSwarmMaxRetries : Nat := 1

/-- swarm.go L79: `const maxSwarmSettleNudges = 8`. -/
def maxSwarmSettleNudges : Nat := 8

/-- Initial state: no swarm session, sentinel-only agent list (inherited from
the Teamwork initial state), default pool limits (only read when StartSwarm
fires; the event carries explicit limits). -/
def swarmInitialState : State :=
  { toState := Teamwork.Model.initialState
  , units := []
  , swarmObjective := ""
  , maxConcurrency := defaultSwarmMaxConcurrent
  , maxRetries := defaultSwarmMaxRetries
  , settleNudges := 0
  , auditorPassed := none
  , synthesized := false }

/-! ## Unit helpers (structural, kernel-reducible) -/

def findUnit (s : State) (id : String) : Option SwarmUnit :=
  s.units.find? (fun u => u.id == id)

def unitStatusOf (s : State) (id : String) : Option UnitStatus :=
  (findUnit s id).map SwarmUnit.status

def swarmActive (s : State) : Bool := s.orchestrator.swarmActive

/-- Replace the FIRST unit with the given id via `f` (List.map + if, matching
Go's in-place mutation of the matched element; ids are unique — see
`noDupIds` in Invariants.lean — so first = only). -/
def setUnit (s : State) (id : String) (f : SwarmUnit → SwarmUnit) : State :=
  { s with units := s.units.map (fun u => if u.id == id then f u else u) }

def appendUnits (s : State) (us : List SwarmUnit) : State :=
  { s with units := s.units ++ us }

def setSwarmActive (s : State) (b : Bool) : State :=
  { s with orchestrator := { s.orchestrator with swarmActive := b } }

/-- Apply a Teamwork-level state function (spawnAgent/killAgent/...) while
preserving every swarm-only field. This is the delegation point: swarm workers
are ordinary Teamwork agents, so worker lifecycle reuses the verified
Teamwork effect functions instead of duplicating them. -/
def mapTeamwork (s : State) (f : Teamwork.Model.State → Teamwork.Model.State) : State :=
  { toState := f s.toState
  , units := s.units
  , swarmObjective := s.swarmObjective
  , maxConcurrency := s.maxConcurrency
  , maxRetries := s.maxRetries
  , settleNudges := s.settleNudges
  , auditorPassed := s.auditorPassed
  , synthesized := s.synthesized }

/-! ## Events -/

/-- Protocol events. Each constructor cites its Go anchor; see the file header
for the full anchor table. -/
inductive Event where
  /-- `/swarm <objective>` (registerSwarmCommand default route
  swarm.go L1019-1020 -> startSwarm L227). Config limits are event payload:
  Go reads them from config at start (L232-236). HARDENING: guard requires both mode flags false, while Go's
  startSwarm tears the previous mode down via deactivateOtherModes (swarm.go L228) and
  replaces a previous swarm via stopSwarm("") (swarm.go L230) — restart is therefore
  also blocked here (documented deviation 4). -/
  | StartSwarm (objective : String) (maxConcurrency : Nat) (maxRetries : Nat)
  /-- `swarm_dispatch` unit registration: append Pending units.
  swarm.go L641-780; L696 requires an active session; L710-733 reject duplicate ids (raw-id
  uniqueness incl. intra-batch; the sanitized-filename collision check is
  elided). -/
  | DispatchUnits (ids : List String)
  /-- One scheduler tick's dispatch pass (swarmTick step 2, swarm.go L506-560),
  nondeterministic: either nothing eligible fires (no pending unit / cap
  reached / retry backoff window — the TIME-based backoff swarm.go L33/L432 is elided)
  or one eligible pending unit is dispatched to a fresh worker. The reconcile
  pass (step 1) is modeled by the discrete `UnitFinish` event. -/
  | SchedulerTick
  /-- Deterministic single-unit dispatch (the core of tick step 2): pending
  unit -> Running with a fresh worker agent. Cap guard swarm.go L510:
  `runningCount >= maxConcurrent` blocks. Fresh-worker requirement models
  mgr.Invoke assigning fresh ids (manager.go L379; the model checks the id is
  unused in agents). -/
  | DispatchUnit (unitId : String) (workerId : String)
  /-- Reconcile a running unit against the hub (tick step 1, swarm.go L447-504). -/
  | UnitFinish (unitId : String) (workerId : String) (outcome : UnitOutcome)
  /-- `swarm_collect` WITHOUT synthesis: read-only inspection (swarm.go L810-970);
  requires an active session, mutates nothing. The finalize path
  (swarm_collect with synthesis) is `SynthesizeSwarm`. -/
  | CollectUnits
  /-- `/swarm retry-failed` (swarm.go L1010-1011 -> retrySwarmUnits L1030): requeue the
  SAME failed unit IN PLACE (swarm.go L1064-1077: Pending, Retries = 0, WorkerID/Error
  cleared) and reactivate an inactive board (swarm.go L1079-1083). Go-faithful: no new
  unit id is ever minted (deviation 2). HARDENING: requires ¬teamworkActive
  instead of Go's deactivateOtherModes teardown (swarm.go L1045-1052). -/
  | RetryUnit (unitId : String)
  /-- Early-stop continuation nudge (onSwarmBeforeSettle swarm.go L84-128): while the
  board is drained but the run is not finalized, the coordinator is nudged;
  capped at maxSwarmSettleNudges = 3 (swarm.go L79/L95). Modeled as the counter bump
  (the injected custom message itself is plumbing). -/
  | SettleNudge
  /-- Independent auditor verdict for a synthesis attempt (swarm.go L896-931). Go runs
  the auditor INLINE inside swarm_collect after the finalize gates (swarm.go L854-864);
  the model makes it a predecessor event, so the guard here mirrors the Go
  control flow: the auditor only runs once units ≠ [] ∧ no pending/running ∧
  no failed (the audit is unreachable otherwise). A Fail verdict leaves the
  board active for the coordinator to address findings and retry. -/
  | RecordAuditorVerdict (verdict : AuditorVerdict)
  /-- `swarm_collect(synthesis: ...)` finalize path — the gates +
  swarm.go L854-864 + L896-931 auditor + L932-951 finalize). Requires the auditor verdict
  Pass to have been recorded (L895 anchor; verdict tool, coding/subagents/verdict.go).
  Effect: synthesized := true, board/activeMode cleared (swarm.go L944/L948). -/
  | SynthesizeSwarm
  /-- `/swarm stop` (swarm.go L986-987 -> stopSwarm L283-315): deactivate
  (board.Active = false at swarm.go L293, activeMode = "" L297) and kill running workers
  (swarm.go L285-307). FAITHFUL QUIRK: unit statuses are NOT changed — running units
  stay "running" on an inactive board (Go never rewrites them). -/
  | StopSwarm
  deriving DecidableEq, Repr

/-! ## Counting predicates (Bool/Nat, kernel-reducible; needed by the guards) -/

/-- `if b then 1 else 0` shorthand for per-unit contributions. -/
def ite1 (b : Bool) : Nat := if b then 1 else 0

/-- Number of units with the given status. Fold-based (not `List.filter`) so
the count lemmas in Invariants.lean go through by plain list induction. -/
def countStatus (st : UnitStatus) (units : List SwarmUnit) : Nat :=
  units.foldl (fun acc u => acc + ite1 (u.status == st)) 0

def runningUnitCount (s : State) : Nat := countStatus .Running s.units
def pendingUnitCount (s : State) : Nat := countStatus .Pending s.units
def doneUnitCount (s : State) : Nat := countStatus .Done s.units
def failedUnitCount (s : State) : Nat := countStatus .Failed s.units

/-- Any unit Failed (the swarm.go L861-863 µPi hardening predicate). -/
def anyFailed (s : State) : Bool := s.units.any (fun u => u.status == .Failed)

/-- Unit-id uniqueness. `dispatchUnitsGuard` enforces duplicate rejection
(swarm.go L710-733); the empty initial board keeps the id list duplicate-free; this invariant is
preserved by every transition (ProvedNoDupUnits in Proofs.lean) and is what
makes `setUnit`'s first-match replacement unambiguous. -/
def noDupIds (ids : List String) : Bool :=
  match ids with
  | [] => true
  | x :: xs => !xs.contains x && noDupIds xs

/-! ## Guard predicates (Bool, kernel-reducible) -/

def startSwarmGuard (s : State) : Bool :=
  !s.orchestrator.teamworkActive && !swarmActive s

def dispatchUnitsGuard (s : State) (ids : List String) : Bool :=
  swarmActive s && !ids.isEmpty &&
    noDupIds ids &&
    ids.all (fun id => !s.units.any (fun u => u.id == id))

def dispatchUnitGuard (s : State) (unitId : String) (workerId : String) : Bool :=
  swarmActive s &&
    (match findUnit s unitId with
     | none => false
     | some u => u.status == .Pending) &&
    runningUnitCount s < s.maxConcurrency &&
    !s.agents.any (fun a => a.id == workerId)

def unitFinishGuard (s : State) (unitId : String) (workerId : String) : Bool :=
  swarmActive s &&
    (match findUnit s unitId with
     | none => false
     | some u => u.status == .Running && u.workerId == some workerId)

/-- Auto-retry budget check (failOrRetryUnit, swarm.go L426: `u.Retries < maxRetries`). -/
def unitRetriesUnderCap (s : State) (unitId : String) : Bool :=
  match findUnit s unitId with
  | none => false
  | some u => u.retries < s.maxRetries

def unitRetriesAtCap (s : State) (unitId : String) : Bool :=
  !unitRetriesUnderCap s unitId

/-- Manual retry (retrySwarmUnits swarm.go L1036-1043 match): the unit must exist and
be Failed. HARDENING conjunct ¬teamworkActive (Go deactivates instead,
swarm.go L1045-1052; deviation 4). -/
def retryUnitGuard (s : State) (unitId : String) : Bool :=
  !s.orchestrator.teamworkActive &&
    (match findUnit s unitId with
     | none => false
     | some u => u.status == .Failed)

/-- Settle-nudge guard (onSwarmBeforeSettle swarm.go L95): active swarm, board drained
(no pending/running — including 0 units before first dispatch), nudge budget remaining. -/
def settleNudgeGuard (s : State) : Bool :=
  swarmActive s &&
    pendingUnitCount s == 0 && runningUnitCount s == 0 &&
    s.settleNudges < maxSwarmSettleNudges

/-- Auditor gate precondition: the Go control flow reaches the auditor
(swarm.go L896) only after the finalize gates (L854-864) passed: units ≠ [],
no pending/running, no failed-unresolved (µPi swarm.go L861-863 hardening). -/
def auditorGateReached (s : State) : Bool :=
  !s.units.isEmpty && pendingUnitCount s == 0 && runningUnitCount s == 0 &&
    !anyFailed s

/-- RecordAuditorVerdict guard: active session + auditor reachable. A Fail
verdict may be re-recorded (Go re-runs the auditor on every collect call). -/
def recordAuditorVerdictGuard (s : State) : Bool :=
  swarmActive s && auditorGateReached s

/-- Synthesize guard: finalize gates (swarm.go L854-864) + auditor verdict Pass present
(swarm.go L896-931; the verdict is recorded by the predecessor event — Go runs the
audit inline on every collect). N29: every unit-mutating effect clears
`auditorPassed`, so this guard can only be satisfied by a verdict recorded
AFTER the last unit mutation — no stale verdict can authorize synthesis. -/
def synthesizeGuard (s : State) : Bool :=
  swarmActive s && auditorGateReached s && s.auditorPassed == some .Pass

def collectUnitsGuard (s : State) : Bool := swarmActive s

def stopSwarmGuard (s : State) : Bool := swarmActive s

/-! ## Effect functions (deterministic state updates) -/

/-- startSwarm (swarm.go L239-258): fresh board (units cleared — Go replaces the whole
swarmState; a previous run's stopSwarm swarm.go L230 already killed its workers), mode
flags set. teamworkActive := false is forced by the guard; written explicitly
to mirror deactivateOtherModes. -/
def startSwarmEffect (s : State) (objective : String) (mc mr : Nat) : State :=
  { toState := { s.toState with orchestrator := { s.toState.orchestrator with swarmActive := true, teamworkActive := false } }
  , units := []
  , swarmObjective := objective
  , maxConcurrency := mc
  , maxRetries := mr
  , settleNudges := 0
  , auditorPassed := none
  , synthesized := false }

/-- swarm_dispatch registration (swarm.go L762-764): append Pending units; the
settleNudges reset mirrors that spot (`notified` is elided plumbing). N29:
registering new units invalidates any recorded auditor verdict (Go re-runs
the auditor inline on every collect, swarm.go L896). -/
def dispatchUnitsEffect (s : State) (ids : List String) : State :=
  let newUnits := ids.map (fun id =>
    ({ id := id, status := .Pending, workerId := none, retries := 0 } : SwarmUnit))
  { appendUnits s newUnits with settleNudges := 0, auditorPassed := none }

/-- Dispatch one unit (tick step 2, swarm.go L550-560): unit Pending -> Running with
the fresh worker; the worker agent is spawned via the Teamwork effect
(spawnAgent, role Worker, parent none — SilentParent, swarm.go L535). N29: a unit
mutation clears the recorded auditor verdict. -/
def dispatchUnitEffect (s : State) (unitId : String) (workerId : String) : State :=
  let s1 := setUnit s unitId
    (fun u => { u with status := .Running, workerId := some workerId })
  { mapTeamwork s1 (fun st => Teamwork.Model.spawnAgent st workerId Teamwork.Model.Role.Worker none)
    with auditorPassed := none }

/-- Done reconcile (swarm.go L462-495): unit -> Done, worker instance killed (L493).
N29: a unit mutation clears the recorded auditor verdict. -/
def unitDoneEffect (s : State) (unitId : String) (workerId : String) : State :=
  { mapTeamwork (setUnit s unitId (fun u => { u with status := .Done }))
      (fun st => Teamwork.Model.killAgent st workerId)
    with auditorPassed := none }

/-- failOrRetryUnit, retry branch (swarm.go L426-435): unit requeued Pending, Retries++,
WorkerID cleared; worker killed first (error path swarm.go L473; the failed/timedout
path swarm.go L496-502 finds an already-dead job — the kill is a no-op there, modeled
uniformly). The backoff timestamp (swarm.go L432) is elided TIME. N29: a unit mutation
clears the recorded auditor verdict. -/
def unitAutoRetryEffect (s : State) (unitId : String) (workerId : String) : State :=
  { mapTeamwork (setUnit s unitId
      (fun u => { u with status := .Pending, workerId := none, retries := u.retries + 1 }))
      (fun st => Teamwork.Model.killAgent st workerId)
    with auditorPassed := none }

/-- failOrRetryUnit, exhausted branch (swarm.go L436-445): unit -> Failed permanently,
WorkerID cleared, worker killed. N29: a unit mutation clears the recorded
auditor verdict. -/
def unitFailEffect (s : State) (unitId : String) (workerId : String) : State :=
  { mapTeamwork (setUnit s unitId
      (fun u => { u with status := .Failed, workerId := none }))
      (fun st => Teamwork.Model.killAgent st workerId)
    with auditorPassed := none }

/-- Worker vanished from hub (swarm.go L451-458): unit -> Failed DIRECTLY (no retry
path), WorkerID retained for the trail, agent record untouched (the hub
deletion leaves no board trace — deviation note 6). N29: a unit mutation
clears the recorded auditor verdict. -/
def unitVanishEffect (s : State) (unitId : String) : State :=
  { setUnit s unitId (fun u => { u with status := .Failed }) with auditorPassed := none }

/-- retrySwarmUnits requeue (swarm.go L1064-1077): SAME unit id requeued in place
(Pending, Retries = 0, WorkerID/Error cleared); reactivation if the board was
inactive (swarm.go L1079-1083). N29: a unit mutation clears the recorded auditor
verdict. -/
def retryUnitEffect (s : State) (unitId : String) : State :=
  let s1 := setUnit s unitId
    (fun u => { u with status := .Pending, workerId := none, retries := 0 })
  let s2 := if swarmActive s1 then s1 else setSwarmActive s1 true
  { s2 with auditorPassed := none }

/-- Settle-nudge counter bump (swarm.go L101-104; the injected continuation message is
plumbing). -/
def settleNudgeEffect (s : State) : State :=
  { s with settleNudges := s.settleNudges + 1 }

def recordAuditorVerdictEffect (s : State) (v : AuditorVerdict) : State :=
  { s with auditorPassed := some v }

/-- Finalize (swarm.go L932-951): synthesis recorded, board deactivated
(swarm.go L944 board.Active = false, L948 activeMode = ""). Running units: none exist
(guard), so no worker kills are needed. -/
def synthesizeEffect (s : State) : State :=
  setSwarmActive { s with synthesized := true } false

/-- stopSwarm (swarm.go L283-315): kill every running unit's worker (L285-307), clear
the mode flags. FAITHFUL QUIRK: unit statuses unchanged (running units stay
"running" on the inactive board). -/
def stopSwarmEffect (s : State) : State :=
  let killedTw := (s.units.filter (fun u => u.status == .Running)).foldl
      (fun st u => match u.workerId with
                   | some w => Teamwork.Model.killAgent st w
                   | none => st)
      s.toState
  { toState := { killedTw with orchestrator := { killedTw.orchestrator with swarmActive := false } }
  , units := s.units
  , swarmObjective := s.swarmObjective
  , maxConcurrency := s.maxConcurrency
  , maxRetries := s.maxRetries
  , settleNudges := s.settleNudges
  , auditorPassed := s.auditorPassed
  , synthesized := s.synthesized }

/-! ## The transition relation -/

/-- Per-event guards and effects. Shape mirrors T2's `stepCase`: each case is
`(guardBool = true) ∧ s' = effect` with explicit disjunctions where Go is
nondeterministic (tick dispatch/no-op; failOrRetryUnit's cap branch). -/
def stepCase (s : State) (e : Event) (s' : State) : Prop :=
  match e with
  | .StartSwarm objective mc mr =>
      (startSwarmGuard s = true) ∧ s' = startSwarmEffect s objective mc mr
  | .DispatchUnits ids =>
      (dispatchUnitsGuard s ids = true) ∧ s' = dispatchUnitsEffect s ids
  | .SchedulerTick =>
      -- Tick step 2 nondeterminism: nothing eligible (cap reached / no
      -- pending / backoff window — swarm.go L510/L514/L520) => state unchanged; or one
      -- ELIGIBLE pending unit is dispatched (the dispatch branch carries the
      -- full dispatchUnitGuard, so the tick can never bypass the cap or the
      -- pending/fresh-worker requirements).
      (swarmActive s = true) ∧
        (s' = s ∨ ∃ unitId workerId,
            dispatchUnitGuard s unitId workerId = true ∧
              s' = dispatchUnitEffect s unitId workerId)
  | .DispatchUnit unitId workerId =>
      (dispatchUnitGuard s unitId workerId = true) ∧
        s' = dispatchUnitEffect s unitId workerId
  | .UnitFinish unitId workerId outcome =>
      (unitFinishGuard s unitId workerId = true) ∧
        match outcome with
        | .Done => s' = unitDoneEffect s unitId workerId
        | .WorkerError =>
            -- failOrRetryUnit (swarm.go L425-446): the branch is decided by the unit's
            -- retry counter (deterministic given s, encoded as T2-style
            -- guarded disjuncts).
            ((unitRetriesUnderCap s unitId = true ∧
                s' = unitAutoRetryEffect s unitId workerId) ∨
             (unitRetriesAtCap s unitId = true ∧
                s' = unitFailEffect s unitId workerId))
        | .WorkerVanished => s' = unitVanishEffect s unitId
  | .CollectUnits =>
      (collectUnitsGuard s = true) ∧ s' = s
  | .RetryUnit unitId =>
      (retryUnitGuard s unitId = true) ∧ s' = retryUnitEffect s unitId
  | .SettleNudge =>
      (settleNudgeGuard s = true) ∧ s' = settleNudgeEffect s
  | .RecordAuditorVerdict v =>
      (recordAuditorVerdictGuard s = true) ∧
        s' = recordAuditorVerdictEffect s v
  | .SynthesizeSwarm =>
      (synthesizeGuard s = true) ∧ s' = synthesizeEffect s
  | .StopSwarm =>
      (stopSwarmGuard s = true) ∧ s' = stopSwarmEffect s

/-- Guarded transition relation for /swarm. (No global conjunct: the Teamwork
sentinel tool guard does not apply — swarm tools are coordinator-session
tools, not sentinel-mutating tools; the swarm guards below are the whole
protocol surface.) -/
def step (s : State) (e : Event) (s' : State) : Prop := stepCase s e s'

/-! ## Concrete traces and guard demos (#eval / example; all compile-checked) -/

def demoS0 : State := swarmInitialState
def demoS1 : State := startSwarmEffect demoS0 "demo objective" 2 1
example : step demoS0 (.StartSwarm "demo objective" 2 1) demoS1 :=
  ⟨by decide, rfl⟩
def demoS2 : State := dispatchUnitsEffect demoS1 ["u1", "u2"]
example : step demoS1 (.DispatchUnits ["u1", "u2"]) demoS2 :=
  ⟨by decide, rfl⟩
def demoS3 : State := dispatchUnitEffect demoS2 "u1" "w1"
example : step demoS2 (.DispatchUnit "u1" "w1") demoS3 :=
  ⟨by decide, rfl⟩
def demoS4 : State := dispatchUnitEffect demoS3 "u2" "w2"
example : step demoS3 (.DispatchUnit "u2" "w2") demoS4 :=
  ⟨by decide, rfl⟩
def demoS5 : State := unitDoneEffect demoS4 "u1" "w1"
example : step demoS4 (.UnitFinish "u1" "w1" .Done) demoS5 :=
  ⟨by decide, rfl⟩
def demoS6 : State := unitDoneEffect demoS5 "u2" "w2"
example : step demoS5 (.UnitFinish "u2" "w2" .Done) demoS6 :=
  ⟨by decide, rfl⟩
def demoS7 : State := recordAuditorVerdictEffect demoS6 .Pass
example : step demoS6 (.RecordAuditorVerdict .Pass) demoS7 :=
  ⟨by decide, rfl⟩
def demoS8 : State := synthesizeEffect demoS7
example : step demoS7 .SynthesizeSwarm demoS8 :=
  ⟨by decide, rfl⟩

def boardSummary (s : State) : String :=
  s!"active={swarmActive s} mc={s.maxConcurrency} mr={s.maxRetries} " ++
  s!"run={runningUnitCount s} pend={pendingUnitCount s} done={doneUnitCount s} " ++
  s!"failed={failedUnitCount s} nudges={s.settleNudges} " ++
  s!"verdict={match s.auditorPassed with | none => "-" | some .Pass => "pass" | some .Fail => "fail"} " ++
  s!"synth={s.synthesized}"

#eval s!"swarm happy path: {boardSummary demoS4} -> done,done -> {boardSummary demoS8}"

/- Concurrency cap: with 2 units running and maxConcurrency = 2, a third
   dispatch is blocked by the swarm.go L510 cap (and no third unit exists anyway). -/
#eval s!"cap guard at 2/2 running = {dispatchUnitGuard demoS4 "u1" "w3"} (false = blocked: u1 not pending)"
def capS : State := dispatchUnitsEffect demoS1 ["u1", "u2", "u3"]
def capS1 : State := dispatchUnitEffect capS "u1" "w1"
def capS2 : State := dispatchUnitEffect capS1 "u2" "w2"
#eval s!"cap guard with 2/2 running, u3 pending = {dispatchUnitGuard capS2 "u3" "w3"} (false = blocked by runningCount >= maxConcurrent)"
example : ¬ step capS2 (.DispatchUnit "u3" "w3") (dispatchUnitEffect capS2 "u3" "w3") :=
  fun h => absurd h.1 (by decide)

/-- SchedulerTick: nondeterministic — either a no-op tick or the same dispatch
effect as DispatchUnit. -/
example : step demoS2 .SchedulerTick demoS2 := ⟨by decide, Or.inl rfl⟩
example : step demoS2 .SchedulerTick demoS3 := ⟨by decide, Or.inr ⟨"u1", "w1", by decide, rfl⟩⟩

/-- Auto-retry path (failOrRetryUnit swarm.go L426-435): retries 0 < maxRetries 1, so a
WorkerError requeues the SAME unit Pending with retries = 1 and kills the
worker; a second WorkerError exhausts the budget (swarm.go L436-445) and fails it
permanently. -/
def retryS1 : State := dispatchUnitEffect demoS2 "u1" "w1"
def retryS2 : State := unitAutoRetryEffect retryS1 "u1" "w1"
example : step retryS1 (.UnitFinish "u1" "w1" .WorkerError) retryS2 :=
  ⟨by decide, Or.inl ⟨by decide, rfl⟩⟩
def retryS3 : State := dispatchUnitEffect retryS2 "u1" "w9"
def retryS4 : State := unitFailEffect retryS3 "u1" "w9"
example : step retryS3 (.UnitFinish "u1" "w9" .WorkerError) retryS4 :=
  ⟨by decide, Or.inr ⟨by decide, rfl⟩⟩
#eval s!"auto-retry: after error#1 {unitStatusOf retryS2 "u1"} retries={match findUnit retryS2 "u1" with | some u => u.retries | none => 9}; after error#2 {unitStatusOf retryS4 "u1"}"

/-- Vanished worker (swarm.go L451-458; requeue anchor L1064-1077): direct Failed, no retry.
Then the manual `/swarm retry-failed` requeues the SAME id in place. -/
def vanishBase : State := dispatchUnitEffect demoS2 "u1" "w1"
def vanishS1 : State := unitVanishEffect vanishBase "u1"
example : step vanishBase (.UnitFinish "u1" "w1" .WorkerVanished) vanishS1 :=
  ⟨by decide, rfl⟩
def vanishS2 : State := retryUnitEffect vanishS1 "u1"
example : step vanishS1 (.RetryUnit "u1") vanishS2 :=
  ⟨by decide, rfl⟩
#eval s!"manual retry: {unitStatusOf vanishS1 "u1"} -> {unitStatusOf vanishS2 "u1"} (same id, retries reset, no duplicate)"

/-- Settle-nudge budget (swarm.go L79/L95): nudges fire only while drained and are
capped at maxSwarmSettleNudges (8). -/
def nudgeS1 : State := unitDoneEffect demoS4 "u1" "w1"
def nudgeS2 : State := unitDoneEffect nudgeS1 "u2" "w2"
def nudgeS3 : State := settleNudgeEffect nudgeS2
example : step nudgeS2 .SettleNudge nudgeS3 := ⟨by decide, rfl⟩
def nudgeS4 : State := settleNudgeEffect nudgeS3
def nudgeS5 : State := settleNudgeEffect nudgeS4
example : step nudgeS4 .SettleNudge nudgeS5 := ⟨by decide, rfl⟩
def nudgeAtCap : State := { nudgeS2 with settleNudges := maxSwarmSettleNudges }
#eval s!"settle nudge cap: budget at cap = {decide (nudgeAtCap.settleNudges < maxSwarmSettleNudges)} (false = next blocked); guard={settleNudgeGuard nudgeAtCap}"
example : ¬ step nudgeAtCap .SettleNudge (settleNudgeEffect nudgeAtCap) :=
  fun h => absurd h.1 (by decide)

/-- Auditor gate: a Fail verdict blocks synthesis (swarm.go L926-929 rejection keeps
the board active); only a recorded Pass finalizes. -/
def audS1 : State := recordAuditorVerdictEffect demoS6 .Fail
example : step demoS6 (.RecordAuditorVerdict .Fail) audS1 :=
  ⟨by decide, rfl⟩
example : ¬ step audS1 .SynthesizeSwarm (synthesizeEffect audS1) :=
  fun h => absurd h.1 (by decide)
def audS2 : State := recordAuditorVerdictEffect audS1 .Pass
example : step audS1 (.RecordAuditorVerdict .Pass) audS2 :=
  ⟨by decide, rfl⟩
example : step audS2 .SynthesizeSwarm (synthesizeEffect audS2) :=
  ⟨by decide, rfl⟩
#eval s!"auditor gate: fail verdict blocks synth (guard={synthesizeGuard audS1}); pass unlocks it (guard={synthesizeGuard audS2}, active after={swarmActive (synthesizeEffect audS2)})"

/-- N29 counter-trace (now BLOCKED): a Pass verdict recorded on a drained
board, then a NEW unit dispatched in, dispatched and completed. The verdict
was computed before the new unit existed and is stale: every unit-mutating
effect clears `auditorPassed`, so once the board is re-drained the synthesis
guard is false until a FRESH verdict is recorded (Go re-runs the auditor
inline on every collect, swarm.go L896). -/
def staleS1 : State := recordAuditorVerdictEffect demoS6 .Pass
def staleS2 : State := dispatchUnitsEffect staleS1 ["u3"]
example : step staleS1 (.DispatchUnits ["u3"]) staleS2 := ⟨by decide, rfl⟩
def staleS3 : State := dispatchUnitEffect staleS2 "u3" "w3"
example : step staleS2 (.DispatchUnit "u3" "w3") staleS3 := ⟨by decide, rfl⟩
def staleS4 : State := unitDoneEffect staleS3 "u3" "w3"
example : step staleS3 (.UnitFinish "u3" "w3" .Done) staleS4 := ⟨by decide, rfl⟩
#eval s!"stale-verdict counter-trace: verdict after dispatching new unit = {match staleS2.auditorPassed with | none => "cleared" | _ => "STALE-PASS (bug)"}; board re-drained, synth guard = {synthesizeGuard staleS4} (false = stale verdict does NOT authorize synthesis)"
example : ¬ step staleS4 .SynthesizeSwarm (synthesizeEffect staleS4) :=
  fun h => absurd h.1 (by decide)
/-- A fresh verdict on the re-drained board unlocks synthesis again. -/
def staleS5 : State := recordAuditorVerdictEffect staleS4 .Pass
example : step staleS4 (.RecordAuditorVerdict .Pass) staleS5 := ⟨by decide, rfl⟩
example : step staleS5 .SynthesizeSwarm (synthesizeEffect staleS5) := ⟨by decide, rfl⟩
#eval s!"fresh verdict after mutation: synth guard = {synthesizeGuard staleS5} (true = accepted after re-audit); stale-guard check = {synthesizeGuard staleS4}"

/-- Failed-unresolved block (µPi swarm.go L861-863 hardening): synthesis is rejected
while a unit is Failed even when nothing is pending/running. -/
def failS1 : State := unitFailEffect demoS3 "u1" "w1"
#eval s!"finalize with 1 failed unit: guard={synthesizeGuard failS1} pending={pendingUnitCount failS1} running={runningUnitCount failS1} failed={failedUnitCount failS1} (false = blocked by L861-863)"
example : ¬ step failS1 .SynthesizeSwarm (synthesizeEffect failS1) :=
  fun h => absurd h.1 (by decide)

/-- Mode exclusivity (deactivateOtherModes, state.go L337-356): with an active
teamwork session, StartSwarm is blocked (HARDENING — Go would tear teamwork
down instead; deviation 4). -/
def twActive : State :=
  let tw := Teamwork.Model.startSuccess Teamwork.Model.initialState
    { requirements := ["R1"], covered := [] } "orch"
  { toState := tw
  , units := []
  , swarmObjective := ""
  , maxConcurrency := defaultSwarmMaxConcurrent
  , maxRetries := defaultSwarmMaxRetries
  , settleNudges := 0
  , auditorPassed := none
  , synthesized := false }
#eval s!"start swarm while teamwork active: guard={startSwarmGuard twActive} (false = blocked)"
example : ¬ step twActive (.StartSwarm "obj" 2 1) (startSwarmEffect twActive "obj" 2 1) :=
  fun h => absurd h.1 (by decide)

/-- StopSwarm: deactivate + kill running workers; FAITHFUL QUIRK — the running
units stay "running" on the inactive board (swarm.go L283-315 never rewrites unit
status). -/
def stopS1 : State := stopSwarmEffect demoS4
example : step demoS4 .StopSwarm stopS1 := ⟨by decide, rfl⟩
#eval s!"after stop: active={swarmActive stopS1} u1={unitStatusOf stopS1 "u1"} workerPhase={match Teamwork.Model.phaseOf stopS1.toState "w1" with | some .Terminal => "Terminal" | _ => "not-terminal"} (unit stays running; worker killed)"

/-- Read-only collect requires an active session and mutates nothing. -/
example : step demoS2 .CollectUnits demoS2 := ⟨by decide, rfl⟩
example : ¬ step demoS8 .CollectUnits demoS8 :=
  fun h => absurd h.1 (by decide)

end Swarm