/-
Nondeterministic transition relation `step : State → Event → State → Prop` for the µPi
/teamwork protocol (Slice 2 / T2).

Every event-specific guard is a Bool function plus a deterministic effect function, so each
transition is either a proved equation (`s' = effect s ...`) or an explicit nondeterministic
disjunction. Guards mirror the Go implementation cited in each doc comment.

KNOWN GO RACES modeled as explicit interleavings (faithful supersets):
1. Spawn-vs-TTL race — manager.go runLoop ~L1455-1489;
`Event.SpawnVsTtlRace`. 2. Kill→Invoke non-atomicity — `WatchdogTick .Restart` outcomes + `Event.Kill` outcomes
                              (teamwork.go watchdogTick Kill/Invoke; manager.go Kill L1050)
3. Message-at-boundary drain — Event.DrainBoundaryMessage (manager.go runLoop L1464-1474)
Each race is reachable by the concrete `#eval`/`example` traces at the bottom of this file.

SCOPING NOTE FOR T3 (NoOrphans): the no-orphan invariants (NoOrphans, UniqueOrchestrator)
are stated for the GUARDED transition set — `step` restricted to the events EXCLUDING the
explicit race events (`SpawnVsTtlRace`, `DrainBoundaryMessage`) and the race-outcome
branches of `Kill`/`WatchdogTick .Restart` (named-agent-only kill; un-reaped descendants on
restart; restart-then-deactivate).

TRANSITION-AGNOSTIC ORPHAN INVARIANT (do NOT enumerate). Earlier iterations claimed a
closed list of orphan sources ("exactly two"); each such claim was falsified by yet
another guarded transition (StopTeamwork's killSubtree; SpawnVsTtlRace against a
pending-inbox parent; a .Nudge-filled orchestrator inbox killed by a restart branch).
The durable formulation is the mechanical characterization:
  orphanedMessages ≠ []  ⟺  some transition in the trace terminalized an agent whose
  inbox was non-empty (or appended a message during terminalization — `DrainBoundaryMessage`).
Two guards enforce this from the other side: `sendMessageGuard` refuses Terminal
recipients, and `idleExpiryGuard` requires an empty inbox.

KNOWN orphan sources — EXAMPLES FOUND SO FAR, NOT AN EXHAUSTIVE ENUMERATION. Each is
Go-faithful (Go discards queued channel messages on kill) and filed to the BugLedger
(not as invariant counterexamples):
- `Kill` (killAgent / killSubtree branch) — killGuard has no inbox condition;
- `StopTeamwork` (killSubtree of the orchestrator tree) — see the stop-orphan #eval trace;
- `WatchdogTick .Restart` branches (restartSuccess/restartFailure/restartDeactivated
  kill the old orchestrator, whose inbox `.Nudge` may have filled);
- `SpawnVsTtlRace` (the parent; spawnVsTtlGuard has NO inbox condition);
- `DrainBoundaryMessage` (by construction).
The complete sweep of every Terminal-setting effect — including the one effect that
cannot orphan (`IdleTtlExpiry`, excluded by its empty-inbox conjunct) — is tabulated in
the `orphanedMessages` doc in State.lean.
T3 MUST state NoOrphans over the guarded transition set using the terminalization
characterization, WITHOUT any exhaustiveness claim: do NOT write "these are the only
sources"; each source above is a witness, not a taxonomy. The merge-unanimity and
victory-coverage guards are likewise SPEC HARDENINGS beyond Go's code-level guarantees
(see `mergeGuard`/`victoryGuard` doc comments).
-/
import Teamwork.Model.State

namespace Teamwork.Model

/-! ## Events -/

/-- Watchdog sub-outcomes (teamwork.go watchdogTick / nudgeTeamworkOrchestrator). -/
inductive WatchdogOutcome where
  | Nudge
  | Restart
  | Stop
  deriving DecidableEq, Repr

/-- Tool names as classified by Go's sentinel guard. The blocked set is exactly
teamwork.go L92-105: `edit`/`write`/`powershell`/`write_stdin` (L92-93), `bash` with
tty:true (L94-96), `bash` failing IsSafeReadOnlyBash (L99-100), `bash_chain` with
mutating steps (L102-105 — 0.4.16). Non-mutating entries are modeled for contrast:
read-only bash is explicitly allowed (fallthrough to `return false` at L107);
SendMessage and board-only task updates are the sanctioned Sentinel channels (sentinelPrompt L17-23). -/
inductive Action where
  | Edit
  | Write
  | PowerShell
  | WriteStdin
  | BashTty
  | MutatingBash
  | BashReadOnly
  | SendMessage
  | TaskListBoard
  | TaskUpdateBoard
  deriving DecidableEq, Repr

/-- Protocol events. Ground-truth anchors:
- Spawn / Kill / SendMessage / idle exit: coding/subagents/manager.go (Invoke L379, Kill L1050,
  runLoop L1313).
- TaskCreate / TaskUpdate: teamwork.go makeTeamTaskCreateTool / makeTeamTaskUpdateTool.
- GateRecord: teamwork_gates.go makeTeamGateRecordTool.
- MergeWorktree: teamwork.go makeTeamMergeWorktreeTool (+ the unanimous-gate protocol rule
  from buildOrchestratorPrompt Phase 2, which the model promotes to a hard guard).
- VictoryAudit: teamwork_gates.go makeTeamVictoryAuditTool.
- WatchdogTick: teamwork.go watchdogTick.
- StartTeamwork / StopTeamwork: teamwork.go startTeamwork / stopTeamwork.
- SpawnVsTtlRace / DrainBoundaryMessage: explicit race events (see their doc comments).

Note: `MergeWorktree` and `WatchdogTick .Restart` carry the nondeterministic outcome data
(milestone/iteration; replacement id) in the event, since the protocol leaves them open;
`Restart none` encodes "Invoke failed" (teamwork.go: `if err != nil { return false }`). -/
inductive Event where
  | Spawn (id : String) (role : Role) (parent : Option String)
  | TurnFinish (agentId : String)
  | IdleTtlExpiry (agentId : String)
  | Kill (agentId : String)
  | SendMessage (msg : Message)
  | TaskCreate (task : Task)
  | TaskUpdate (taskId : String) (status : Option TaskStatus) (assignee : Option String)
  | GateRecord (milestone : String) (iteration : Nat) (role : GateRole) (verdict : Verdict)
  | MergeWorktree (subagentId : String) (milestone : String) (iteration : Nat) (taskId : Option String)
  | VictoryAudit
  | WatchdogTick (outcome : WatchdogOutcome) (newOrchId : Option String)
  | StartTeamwork (objective : Objective) (orchId : String)
  | StopTeamwork
  /-- A tool call by `agentId`, modeled at Go's tool-guard decision point
  (checkTeamworkSentinelToolCall). The Sentinel block fires here; allowed tool calls leave
  the protocol state unchanged (file/bash side effects are outside the modeled state; hub
  delivery is modeled by the dedicated `SendMessage` event). -/
  | ToolCall (agentId : String) (tool : Action)
  /-- Inbox consumption / idle wake: `case msg := <-inst.inbox` in runLoop (manager.go
  L1476-1488) consumes the oldest message, runs the prompt (agent Running) and re-arms the
  idle timer; an idle agent woken this way never reaches the TTL exit with a pending
  message. Consumes the inbox head, sets phase Running. -/
  | InboxDrain (agentId : String)
  /-- Explicit requirement-coverage recording: add `req` to objective.covered so the
  victory-coverage precondition becomes reachable (SPEC hardening — see `victoryGuard`). -/
  | RequirementCovered (req : String)
  /-- RACE 1 (Spawn-vs-TTL): a Spawn interleaves between the parent's HasActiveDescendants
  check and the parent's terminalization, orphaning the new child. See case below. -/
  | SpawnVsTtlRace (parentId : String) (childId : String) (childRole : Role)
  /-- RACE 3 (message-at-boundary drain): a message arrives between the one-shot inbox
  drain and the actor's exit, orphaned from the Done parent. See case below. -/
  | DrainBoundaryMessage (agentId : String) (msg : Message)
  deriving DecidableEq, Repr

/-! ## Sentinel tool guard (checkTeamworkSentinelToolCall, teamwork.go L87-108) -/

/-- Mirrors the block-set of checkTeamworkSentinelToolCall: exactly the six mutating
tool names Go rejects; everything else (read-only bash, hub messaging, board tools)
falls through to `false`. -/
def isMutatingAction : Action → Bool
  | .Edit | .Write | .PowerShell | .WriteStdin | .BashTty | .MutatingBash => true
  | .BashReadOnly | .SendMessage | .TaskListBoard | .TaskUpdateBoard => false

/-- Mirrors checkTeamworkSentinelToolCall (teamwork.go L87-108), including its
`isTeamworkActive()` precondition (L81-85: the guard is inert unless a teamwork session
is active). The block fires on `ToolCall` events attributed to a Sentinel-role agent whose
`Action` is in Go's blocked set — an actually-reachable event class, not a heuristic actor
attribution. Protocol events (Spawn/Kill/TaskCreate/...) are NOT blocked for the Sentinel:
Go's guard does not block them either (delegation is prompt-level only, sentinelPrompt),
and `Kill`/watchdog actions are attributed to the system, not to the Sentinel. -/
def sentinelBlocked (s : State) (e : Event) : Bool :=
  match e with
  | .ToolCall id tool =>
    s.orchestrator.teamworkActive &&
      (s.agents.any fun a => a.id == id && a.role == .Sentinel) &&
      isMutatingAction tool
  | _ => false

/-! ## Guard predicates (Bool, kernel-reducible) -/

def spawnGuard (s : State) (id : String) (_role : Role) (parent : Option String) : Bool :=
  !s.agents.any (fun a => a.id == id) &&
    match parent with
    | none => true
    | some p => (findAgent s p).isSome
-- Go anchor: Invoke (manager.go L379) assigns fresh ids and checks depth/concurrency;
-- depth limits are omitted from the model (not needed for the encoded races/guards).

def turnFinishGuard (s : State) (id : String) : Bool :=
  (findAgent s id).isSome && !isTerminal s id

/-- manager.go runLoop L1455-1475: idle actor expires to Done only when
`HasActiveDescendants` is false (µPi orphan-prevention hardening) AND the one-shot inbox
drain found nothing (`select { case msg := <-inst.inbox: ... default: return }`,
L1464-1474). The empty-inbox conjunct is faithful: a pending message makes the TTL branch
run the prompt and re-arm instead of exiting. Consequently the guarded TTL exit can NEVER
orphan — the empty-inbox conjunct is precisely what excludes `IdleTtlExpiry` from the
terminalization-with-non-empty-inbox characterization in `orphanedMessages`. -/
def idleExpiryGuard (s : State) (id : String) : Bool :=
  match findAgent s id with
  | none => false
  | some a =>
    a.phase == .Idle && a.inbox.isEmpty && !hasNonTerminalDescendants s id

def killGuard (s : State) (id : String) : Bool :=
  (findAgent s id).isSome && !isTerminal s id

/-- Hub delivery, faithful to internal/codingagent/jobs/hub.go SendMessage (L181-191): unknown recipients are
rejected (`unknown recipient %q`), and terminal recipients are rejected (`recipient %q
cannot receive messages (status: %s)`). Guard = exists ∧ phase ≠ Terminal. A message can
never newly arrive at a Terminal inbox via `SendMessage`; a Terminal inbox becomes or
stays non-empty only via transitions that terminalize with a pending inbox (kill, restart
kills, `SpawnVsTtlRace`, `DrainBoundaryMessage` — see the transition-agnostic
characterization in `orphanedMessages`; that list is examples, not an enumeration). -/
def sendMessageGuard (s : State) (m : Message) : Bool :=
  (findAgent s m.recipient).isSome && !isTerminal s m.recipient

/-- Inbox consumption (manager.go runLoop L1476-1488): the agent must exist, be non-Terminal
(a deleted instance's channel is never read), and hold at least one message. -/
def inboxDrainGuard (s : State) (id : String) : Bool :=
  match findAgent s id with
  | none => false
  | some a => a.phase != .Terminal && !a.inbox.isEmpty

def taskCreateGuard (s : State) (task : Task) : Bool :=
  s.orchestrator.teamworkActive && !s.tasks.any (fun t => t.id == task.id)

/-- team_task_update (teamwork.go ~L655-670): Done is rejected while any *existing*
dependency is not Done. Non-Done statuses and assignee-only updates are unguarded. -/
def taskUpdateGuard (s : State) (taskId : String) (status : Option TaskStatus) : Bool :=
  s.orchestrator.teamworkActive &&
    match findTask s taskId with
    | none => false
    | some t =>
      match status with
      | some .Done => depsSatisfied s.tasks t
      | _ => true

/-- teamwork_gates.go L246-250: CLEAN verdict is only valid for the auditor role. -/
def gateRecordGuard (s : State) (_ms : String) (_iter : Nat) (role : GateRole) (verdict : Verdict) : Bool :=
  s.orchestrator.teamworkActive && (verdict != .Clean || role == .Auditor)

/-- team_merge_worktree (teamwork.go L722) requires an active, unmerged worktree; the
unanimous 3-role gate PASS for the milestone is the Phase-2 protocol rule
(buildOrchestratorPrompt: "Only integrate via team_merge_worktree after unanimous 3-role
gate PASS") promoted to a hard guard here.

SPEC HARDENING — NOT A GO GUARANTEE: Go's merge tool enforces NO ledger check in code;
the unanimous-gate rule is prompt-level only, and `skip_verify: true` (teamwork.go L734-762)
further lets the orchestrator bypass the verifier subagent entirely. The guard below is a
spec requirement T3/T4 may assume for the MODEL, but T6's correspondence matrix must not
transcribe "merge implies unanimous gate" as a property of the Go implementation. -/
def mergeGuard (s : State) (subagentId : String) (ms : String) (iter : Nat) : Bool :=
  s.orchestrator.teamworkActive &&
    (match findWorktree s subagentId with
     | none => false
     | some w => !w.merged) &&
    gateIterationPassed s.gateLedger ms iter

/-- team_victory_audit (teamwork_gates.go L333+): early-reject while open tasks remain
(`open_tasks` guard) and the task-spec requirement: confirm only when all requirements are
covered by the objective coverage set (accumulated by `RequirementCovered`).

SPEC HARDENING — NOT A GO GUARANTEE: Go enforces coverage only in the auditor's LLM prompt
(teamwork_gates.go Phase A victory-audit instructions); there is no code-level coverage
check, and `victoryConfirmed` can be set by whatever the auditor LLM concludes. The
conjunct below is a spec requirement for the MODEL; T6 must not transcribe "victory implies
coverage" as a Go code guarantee. -/
def victoryGuard (s : State) : Bool :=
  s.orchestrator.teamworkActive && !hasOpenTasks s && objectiveCovered s.objective

/-- Coverage recording effect: add `req` (deduplicated by the guard) to objective.covered. -/
def requirementCovered (s : State) (req : String) : State :=
  { s with objective := { s.objective with covered := s.objective.covered ++ [req] } }

/-- RequirementCovered guard: an active session, `req` is one of the recorded requirements,
and it is not already covered (no duplicate entries). -/
def requirementCoveredGuard (s : State) (req : String) : Bool :=
  s.orchestrator.teamworkActive &&
    s.objective.requirements.contains req &&
    !s.objective.covered.contains req

/-- Go nudge branch (teamwork.go watchdogTick): a live IDLE orchestrator gets a gentle
one-time wake-up inside the heartbeat window instead of a restart. Modeled guard: session
active ∧ live orchestrator ∧ phase Idle (the heartbeat/stall time windows and the
one-time-per-progress `idleNudgedAt` latch are elided as temporal bookkeeping). -/
def watchdogNudgeGuard (s : State) : Bool :=
  s.orchestrator.teamworkActive && orchestratorAlive s &&
    (match s.orchestrator.agent with
     | some id => phaseOf s id = some .Idle
     | none => false)

/-- Go stall precondition (teamwork.go watchdogTick): a restart is only considered once the
orchestrator is dead/absent, or idle past StallSec. Two progress signals SUPPRESS restart
before the stall check: hasBlockedTasks and `HasRunningDescendants` (manager.go L285) on
a live orchestrator cause an early return. The model approximates the StallSec time window
as "phase = Idle" and models the suppression signals directly, so `hasRunningDescendants`
and `hasBlockedTasks` are live parts of the guard, not dead code. -/
def orchStalled (s : State) : Bool :=
  match s.orchestrator.agent with
  | none => true
  | some id =>
    isTerminal s id ||
      (phaseOf s id = some .Idle && !hasBlockedTasks s && !hasRunningDescendants s id)

def watchdogRestartGuard (s : State) : Bool := s.orchestrator.teamworkActive && orchStalled s

def restartUnderCap (s : State) : Bool := s.watchdog.restartCount < maxTeamworkRestarts

def restartCapReached (s : State) : Bool := !restartUnderCap s

/-- Watchdog loop terminates cleanly (victory confirmed; teamwork.go watchdogTick
L352-361 `if victoryConfirmed { ... return true }`).
ASYMMETRY vs Go (documented, deliberate): Go's tick ALSO returns true (clean stop) when
the session is already INACTIVE (teamwork.go L313-316: `if c.disposed || activeMode !=
"teamwork" || teamwork == nil || !snap.Active { return true }`), while this guard REQUIRES
teamworkActive ∨ victoryConfirmed and thus BLOCKS .Stop on an inactive, non-victory
session. In Go that path is unreachable in practice — the watchdog goroutine is not running
once the session is inactive — so the stricter guard is a harmless spec choice, not a
behavioral mismatch; T4 reachability claims should note it. -/
def watchdogStopGuard (s : State) : Bool := s.orchestrator.teamworkActive || s.victoryConfirmed

/-- RACE 3 guard: actor is Idle (about to drain and exit) and the message targets it.
Note `sendMessageGuard` refuses terminal recipients, so guarded sends never orphan; this
event appends to the inbox of the agent it terminalizes — one instance of the general
"orphan ⟺ terminalization with non-empty inbox" characterization (see
`orphanedMessages`; not an exhaustive source list). -/
def drainBoundaryGuard (s : State) (agentId : String) (m : Message) : Bool :=
  phaseOf s agentId = some .Idle && m.recipient == agentId

def startTeamworkGuard (s : State) : Bool := !s.orchestrator.teamworkActive

def stopTeamworkGuard (s : State) : Bool := s.orchestrator.teamworkActive

/-- RACE 1 guard: the parent is Idle with its TTL fired. Note the deliberate difference from
`idleExpiryGuard`: NO descendant check — the whole point is that the HasActiveDescendants
check ran before the racing child was registered. There is deliberately NO inbox condition
either: SendMessage to an Idle agent is allowed and nothing forces Idle ⇒ empty, so this
event can terminalize a parent with a non-empty inbox and orphan its pending messages
(see the sweep table in `orphanedMessages`). -/
def spawnVsTtlGuard (s : State) (parentId : String) : Bool :=
  phaseOf s parentId = some .Idle

/-! ## Effect functions (deterministic state updates) -/

def replaceAgent (agents : List Agent) (id : String) (f : Agent → Agent) : List Agent :=
  agents.map (fun a => if a.id == id then f a else a)

def spawnAgent (s : State) (id : String) (role : Role) (parent : Option String) : State :=
  { s with agents := s.agents ++
      [{ id := id, role := role, phase := .Running, parent := parent, inbox := [], worktree := none }] }

def setPhase (s : State) (id : String) (p : Phase) : State :=
  { s with agents := replaceAgent s.agents id (fun a => { a with phase := p }) }

def killAgent (s : State) (id : String) : State := setPhase s id .Terminal

/-- Kill cascades to descendants (manager.go Kill L1050 via collectDescendants L1019). -/
def killSubtree (s : State) (id : String) : State :=
  let dead := id :: descendants s.agents id
  { s with agents := s.agents.map (fun a =>
      if dead.contains a.id then { a with phase := .Terminal } else a) }

def appendMessage (s : State) (to : String) (m : Message) : State :=
  { s with agents := replaceAgent s.agents to (fun a => { a with inbox := a.inbox ++ [m] }) }

/-- InboxDrain effect (manager.go runLoop L1476-1488): consume the oldest inbox message
(`case msg := <-inst.inbox`), mark the agent Running (the woken prompt runs), and leave the
idle timer re-armed (timer bookkeeping is elided). -/
def inboxDrainEffect (s : State) (id : String) : State :=
  { s with agents := replaceAgent s.agents id
            (fun a => { a with inbox := a.inbox.drop 1, phase := .Running }) }

def taskCreate (s : State) (task : Task) : State :=
  { s with tasks := s.tasks ++ [task] }

/-- team_task_update effect. Go's caller-id auto-assign on in_progress is omitted (needs the
tool caller, protocol-irrelevant for state invariants). -/
def taskUpdate (s : State) (taskId : String) (status : Option TaskStatus) (assignee : Option String) : State :=
  { s with tasks := s.tasks.map (fun t =>
      if t.id == taskId then
      { t with status := match status with | some x => x | none => t.status
                     , assignee := match assignee with | some x => x | none => t.assignee }
      else t) }

def gateRecord (s : State) (ms : String) (iter : Nat) (role : GateRole) (verdict : Verdict) : State :=
  { s with gateLedger := s.gateLedger ++
      [{ milestone := ms, iteration := iter, role := role, verdict := verdict }] }

/-- Clean squash-merge: mark the worktree merged and the optional task done via
updateTaskStatus (teamwork.go ~L846-867), which — faithfully — applies NO dependency guard.
Go's ClearWorktree removes the record; the model keeps it with `merged := true` for the
ledger/audit trail. -/
def mergeWorktree (s : State) (subagentId : String) (taskId : Option String) : State :=
  let s1 := { s with worktrees := s.worktrees.map (fun w =>
      if w.subagentId == subagentId then { w with merged := true } else w) }
  match taskId with
  | none => s1
  | some tid => { s1 with tasks := s1.tasks.map (fun t => if t.id == tid then { t with status := .Done } else t) }

/-- Victory confirmed (teamwork_gates.go ~L464-485): stop the watchdog, clear Active and
activeMode. -/
def victoryConfirm (s : State) : State :=
  { s with victoryConfirmed := true,
           orchestrator := { s.orchestrator with teamworkActive := false } }

/-- nudgeTeamworkOrchestrator (teamwork.go L234-267): one wake-up message to the orchestrator
inbox; no-op when no orchestrator is registered. -/
def nudgeEffect (s : State) : State :=
  match s.orchestrator.agent with
  | none => s
  | some id => appendMessage s id { sender := "sentinel", recipient := id, body := "nudge" }

/-- Watchdog restart, Invoke SUCCEEDED (teamwork.go watchdogTick L~426-446): kill the old
orchestrator, spawn the replacement, bump restartCount.
RACE 2a encoding: the old orchestrator's descendants are deliberately NOT reaped here. Go's
`Kill` cascades (manager.go L1050), but Kill→Invoke is non-atomic: any child
registered in the window (or surviving the cascade) is left running under a Terminal parent.
The faithful superset keeps descendants alive on this path; the explicit `Kill` event models
the reap-window choice nondeterministically. -/
def restartSuccess (s : State) (newId : String) : State :=
  let s1 := match s.orchestrator.agent with
            | none => s
            | some old => killAgent s old
  { s1 with agents := s1.agents ++
      [{ id := newId, role := .Orchestrator, phase := .Running, parent := none, inbox := [], worktree := none }]
          , orchestrator := { s1.orchestrator with agent := some newId }
          , watchdog := { s1.watchdog with restartCount := s1.watchdog.restartCount + 1 } }

/-- Watchdog restart, Invoke FAILED (teamwork.go watchdogTick: `mgr.Kill(orchID)` then
`if err != nil { return false }`).
RACE 2b encoding: the old orchestrator is already killed but OrchestratorID is not updated
and teamworkActive is untouched — the session has ZERO live orchestrators while still active. -/
def restartFailure (s : State) : State :=
  match s.orchestrator.agent with
  | none => s
  | some old => killAgent s old

/-- Watchdog restart, Invoke SUCCEEDED but the session went inactive in the window
(teamwork.go watchdogTick: `stillActive := !c.disposed && activeMode == "teamwork" && ...`
L456; the kill branch `if !stillActive { mgr.Kill(res.ID); return true }` L466-468). GO FAITHFULNESS: the
`OrchestratorID` and `Restarts++` assignments are INSIDE `if stillActive` (L457-464), so
this path updates NEITHER — the slot keeps the old orchestrator id (already killed
pre-Invoke, as in `restartFailure`) and restartCount is unchanged. The replacement is
spawned by the successful Invoke, immediately killed, and the session is deactivated.
T4 must not count restarts across a deactivate/reactivate cycle from this effect. -/
def restartDeactivated (s : State) (newId : String) : State :=
  let s1 := restartFailure s  -- old orchestrator killed pre-Invoke; slot & restartCount untouched
  let s2 := spawnAgent s1 newId .Orchestrator none  -- Invoke succeeded
  killAgent { s2 with orchestrator := { s2.orchestrator with teamworkActive := false } } newId

/-- Restart cap exceeded (teamwork.go L419-438): `restarts >= maxTeamworkRestarts` deactivates
the session instead of restarting. -/
def capExceeded (s : State) : State :=
  { s with orchestrator := { s.orchestrator with teamworkActive := false } }

/-- startTeamwork success (teamwork.go L137-203): activate, seed objective, launch the
orchestrator, reset the watchdog budget. -/
def startSuccess (s : State) (obj : Objective) (orchId : String) : State :=
  let s1 := spawnAgent s orchId .Orchestrator none
  { s1 with objective := obj
          , orchestrator := { agent := some orchId, teamworkActive := true, swarmActive := false }
          , watchdog := { restartCount := 0 } }

/-- stopTeamwork (teamwork.go L499-524): deactivate and kill the orchestrator tree. -/
def stopTeamworkEffect (s : State) : State :=
  let s1 := match s.orchestrator.agent with
            | none => s
            | some old => killSubtree s old
  { s1 with orchestrator := { s1.orchestrator with teamworkActive := false } }

/-! ## The transition relation -/

/-- Per-event guards and effects. -/
def stepCase (s : State) (e : Event) (s' : State) : Prop :=
  match e with
  | .Spawn id role parent =>
      (spawnGuard s id role parent = true) ∧ s' = spawnAgent s id role parent
  | .TurnFinish id =>
      (turnFinishGuard s id = true) ∧ s' = setPhase s id .Idle
  | .IdleTtlExpiry id =>
      (idleExpiryGuard s id = true) ∧ s' = setPhase s id .Terminal
  | .Kill id =>
      -- RACE 2 window: Go's Kill cascades via collectDescendants (manager.go L1050), but the
      -- cascade is not atomic w.r.t. concurrent Invoke/Spawn. The faithful superset offers
      -- both outcomes: full reap (`killSubtree`) or named-agent-only (`killAgent`, leaving
      -- descendants alive under a Terminal parent).
      (killGuard s id = true) ∧ (s' = killSubtree s id ∨ s' = killAgent s id)
  | .SendMessage m =>
      (sendMessageGuard s m = true) ∧ s' = appendMessage s m.recipient m
  | .TaskCreate task =>
      (taskCreateGuard s task = true) ∧ s' = taskCreate s task
  | .TaskUpdate taskId status assignee =>
      (taskUpdateGuard s taskId status = true) ∧ s' = taskUpdate s taskId status assignee
  | .GateRecord ms iter role verdict =>
      (gateRecordGuard s ms iter role verdict = true) ∧
        s' = gateRecord s ms iter role verdict
  | .MergeWorktree subId ms iter taskId =>
      (mergeGuard s subId ms iter = true) ∧ s' = mergeWorktree s subId taskId
  | .VictoryAudit =>
      (victoryGuard s = true) ∧ s' = victoryConfirm s
  | .WatchdogTick .Nudge _ =>
      (watchdogNudgeGuard s = true) ∧ s' = nudgeEffect s
  | .WatchdogTick .Stop _ =>
      (watchdogStopGuard s = true) ∧ s' = s
  | .WatchdogTick .Restart newId =>
      -- RACE 2 (Kill→Invoke non-atomicity, teamwork.go watchdogTick):
      --   `newId = none`    : Invoke failed after the kill -> restartFailure (zero
      --                       orchestrators while teamworkActive = true, race 2b)
      --   `newId = some id` : Invoke succeeded -> restartSuccess (descendants not reaped,
      --                       race 2a) OR !stillActive -> restartDeactivated (the
      --                       replacement is killed and the session deactivated)
      --   restartCount >= maxTeamworkRestarts : Go's cap path deactivates the session.
      (watchdogRestartGuard s = true) ∧
        ((restartUnderCap s = true ∧
            ((newId = none ∧ s' = restartFailure s) ∨
             (∃ id, newId = some id ∧
               (s' = restartSuccess s id ∨ s' = restartDeactivated s id)))) ∨
         (restartCapReached s = true ∧ s' = capExceeded s))
  | .StartTeamwork obj orchId =>
      -- Invoke may fail (teamwork.go startTeamwork: `if err != nil { c.stopTeamwork(...) }`);
      -- with nothing active yet, the failed outcome leaves the state unchanged.
      (startTeamworkGuard s = true) ∧ (s' = startSuccess s obj orchId ∨ s' = s)
  | .StopTeamwork =>
      (stopTeamworkGuard s = true) ∧ s' = stopTeamworkEffect s
  | .ToolCall _id _tool =>
      -- The guard decision is `sentinelBlocked` (applied in `step`). An ALLOWED tool call
      -- leaves protocol state unchanged: file/bash side effects are outside the modeled
      -- state, and hub delivery / board mutations have dedicated events (SendMessage,
      -- TaskUpdate, ...) whose guards model the tool implementations.
      s' = s
  | .InboxDrain id =>
      -- coding/subagents/manager.go runLoop L1476-1488: consume the oldest message,
      -- run the prompt (phase Running), re-arm the idle timer. The TTL-branch drain (L1464-1474)
      -- does the same consume and re-arms without exiting; the model conservatively marks the agent Running.
      (inboxDrainGuard s id = true) ∧ s' = inboxDrainEffect s id
  | .RequirementCovered req =>
      (requirementCoveredGuard s req = true) ∧ s' = requirementCovered s req
  | .SpawnVsTtlRace parentId childId childRole =>
      -- RACE 1 (Spawn-vs-TTL), anchor manager.go runLoop ~L1455-1489:
      --   `case <-idleTimer.C:` runs `HasActiveDescendants(inst.id)` (L1460), then the
      --   one-shot inbox-drain `select { ... default: return }` (L1464-1474). A concurrent
      --   `mgr.Invoke` (Spawn) that registers a new child between that check and the deferred
      --   close (instance deleted at L1354) is invisible to the check: the parent terminalizes
      --   and the child is orphaned — Running under a Terminal parent. This event collapses
      --   that interleaving [check(no descendants) -> Spawn -> exit] into one transition
      --   (faithful superset; the ordinary Spawn + IdleTtlExpiry sequence remains available).
      (spawnVsTtlGuard s parentId = true) ∧
        s' = spawnAgent (setPhase s parentId .Terminal) childId childRole (some parentId)
  | .DrainBoundaryMessage agentId m =>
      -- RACE 3 (message-at-boundary drain), anchor manager.go runLoop L1464-1474:
      --   the TTL branch drains the inbox exactly ONCE (`select { case msg := <-inst.inbox:
      --   ... default: return }`). A message arriving between the drain's empty observation
      --   and the runLoop's deferred exit lands in an inbox that is never read again: the
      --   instance is deleted (L1354) and the message is orphaned from the Done parent.
      --   This event collapses [drain-empty -> message arrives -> exit] into one transition.
      (drainBoundaryGuard s agentId m = true) ∧
        s' = appendMessage (setPhase s agentId .Terminal) agentId m

/-- Guarded nondeterministic transition relation. The global conjunct enforces the Sentinel
tool-call block (checkTeamworkSentinelToolCall) on the mutating event set. -/
def step (s : State) (e : Event) (s' : State) : Prop :=
  sentinelBlocked s e = false ∧ stepCase s e s'

/-! ## Sanity traces (#eval) and race demonstrations -/

def sanityObjective : Objective := { requirements := ["R1"], covered := [] }
def sanityTask : Task := { id := "T1", status := .Pending, dependsOn := [], assignee := none }

/-- Happy path: start teamwork; spawn 2 workers; one finishes its turn; one task created and
completed; one gate verdict recorded. -/
def sanityS1 : State := startSuccess initialState sanityObjective "orch"
def sanityS2 : State := spawnAgent sanityS1 "w1" .Worker (some "orch")
def sanityS3 : State := spawnAgent sanityS2 "w2" .Worker (some "orch")
def sanityS4 : State := setPhase sanityS3 "w1" .Idle
def sanityS5 : State := taskCreate sanityS4 sanityTask
def sanityS6 : State := taskUpdate sanityS5 "T1" (some .Done) (some "w1")
def sanityS7 : State := gateRecord sanityS6 "M1" 1 .Reviewer .Approve

/-- Display helpers for #eval output. -/
def optStr (o : Option String) : String :=
  match o with
  | some x => x
  | none => "-"

def phaseStr (s : State) (id : String) : String :=
  match phaseOf s id with
  | none => "-"
  | some .Running => "Running"
  | some .Idle => "Idle"
  | some .Terminal => "Terminal"

def inboxLen (s : State) (id : String) : Nat :=
  match findAgent s id with
  | none => 0
  | some a => a.inbox.length

/-- RACE 1 witness: child is Running while its parent is Terminal (orphaned). -/
def orphanedRunningChild (s : State) (childId : String) : Bool :=
  match findAgent s childId with
  | none => false
  | some a => a.phase == .Running &&
      match a.parent with
      | some p => isTerminal s p
      | none => false

def stateSummary (s : State) : String :=
  s!"active={s.orchestrator.teamworkActive} orch={optStr s.orchestrator.agent} " ++
  s!"agents={s.agents.length} tasksDone={allTasksDone s} gates={s.gateLedger.length} " ++
  s!"restarts={s.watchdog.restartCount}/{maxTeamworkRestarts} victory={s.victoryConfirmed}"

#eval s!"sanity after start+2 spawns+turn+task+gate: {stateSummary sanityS7}"

-- Each sanity transition satisfies `step` (guards reduce by `decide`):
example : step initialState (.StartTeamwork sanityObjective "orch") sanityS1 :=
  ⟨by decide, by decide, Or.inl rfl⟩
example : step sanityS1 (.Spawn "w1" .Worker (some "orch")) sanityS2 :=
  ⟨by decide, by decide, rfl⟩
example : step sanityS2 (.Spawn "w2" .Worker (some "orch")) sanityS3 :=
  ⟨by decide, by decide, rfl⟩
example : step sanityS3 (.TurnFinish "w1") sanityS4 :=
  ⟨by decide, by decide, rfl⟩
example : step sanityS4 (.TaskCreate sanityTask) sanityS5 :=
  ⟨by decide, by decide, rfl⟩
example : step sanityS5 (.TaskUpdate "T1" (some .Done) (some "w1")) sanityS6 :=
  ⟨by decide, by decide, rfl⟩
example : step sanityS6 (.GateRecord "M1" 1 .Reviewer .Approve) sanityS7 :=
  ⟨by decide, by decide, rfl⟩

/-- RACE 1 demo: orchestrator idles with no descendants; a child Spawn interleaves with the
TTL exit, leaving the child Running under a Terminal parent (orphaned). -/
def race1S0 : State := startSuccess initialState sanityObjective "orch"
def race1S1 : State := setPhase race1S0 "orch" .Idle
def race1S2 : State := spawnAgent (setPhase race1S1 "orch" .Terminal) "wLate" .Worker (some "orch")

example : step race1S1 (.SpawnVsTtlRace "orch" "wLate" .Worker) race1S2 :=
  ⟨by decide, by decide, rfl⟩

#eval s!"race1: orch phase={phaseStr race1S2 "orch"} wLate parent={optStr ((findAgent race1S2 "wLate").bind Agent.parent)} orphaned-running-under-terminal={orphanedRunningChild race1S2 "wLate"}"

-- Contrast: the *guarded* TTL exit is blocked while a descendant is alive (µPi hardening,
-- manager.go L1460); only the race event slips a child past the check.
def race1Blocked : State := spawnAgent race1S1 "wEarly" .Worker (some "orch")
#eval s!"race1: IdleTtlExpiry guard with live descendant = {idleExpiryGuard race1Blocked "orch"} (false = blocked)"

/-- RACE 2 demo: the orchestrator is stalled (Idle, no running descendants, no blocked
 tasks), the watchdog restarts it, and Invoke FAILS after the kill — old orchestrator
 Terminal, slot unchanged, still active, zero live orchestrators (race 2b). The stall
 precondition (teamwork.go watchdogTick: dead orch or idle past StallSec, with the
 HasRunningDescendants/blocked-task progress suppression) must hold for Restart to fire. -/
def race2S0 : State := startSuccess initialState sanityObjective "orch"
def race2S1 : State := spawnAgent race2S0 "w1" .Worker (some "orch")
def race2S2 : State := setPhase race2S1 "w1" .Idle
def race2S3 : State := setPhase race2S2 "orch" .Idle
def race2S4 : State := restartFailure race2S3

example : step race2S3 (.WatchdogTick .Restart none) race2S4 :=
  ⟨by decide, by decide, Or.inl ⟨by decide, Or.inl ⟨rfl, rfl⟩⟩⟩

#eval s!"race2: after failed restart: orch={optStr race2S4.orchestrator.agent} orchPhase={phaseStr race2S4 "orch"} alive={orchestratorAlive race2S4} active={race2S4.orchestrator.teamworkActive} restarts={race2S4.watchdog.restartCount} (zero orchestrators while active)"

-- Stall precondition: a RUNNING orchestrator with a RUNNING worker is not restartable
-- (Go's progress suppression: HasRunningDescendants early-return, teamwork.go watchdogTick).
#eval s!"restart guard on live running orch = {watchdogRestartGuard race2S1} (false = blocked)"

-- RACE 2a contrast: a successful restart leaves the old orchestrator's descendants un-reaped.
def race2S5 : State := restartSuccess race2S3 "orch2"
example : step race2S3 (.WatchdogTick .Restart (some "orch2")) race2S5 :=
  ⟨by decide, by decide, Or.inl ⟨by decide, Or.inr ⟨"orch2", rfl, Or.inl rfl⟩⟩⟩
#eval s!"race2a: w1 parent-phase={phaseStr race2S5 "orch"} w1 phase={phaseStr race2S5 "w1"} restarts={race2S5.watchdog.restartCount}"

-- RACE 2c: Invoke succeeded but the session went inactive in the window — the replacement
-- is killed immediately and the session deactivated (Go's `if !stillActive { mgr.Kill(res.ID) }`).
def race2S6 : State := restartDeactivated race2S3 "orch3"
example : step race2S3 (.WatchdogTick .Restart (some "orch3")) race2S6 :=
  ⟨by decide, by decide, Or.inl ⟨by decide, Or.inr ⟨"orch3", rfl, Or.inr rfl⟩⟩⟩
#eval s!"race2c: after deactivate-restart: active={race2S6.orchestrator.teamworkActive} orch3Phase={phaseStr race2S6 "orch3"} slot={optStr race2S6.orchestrator.agent} restarts={race2S6.watchdog.restartCount} (Go updates neither slot nor restartCount on the !stillActive path; replacement killed post-Invoke)"

/-- RACE 3 demo: a report message arrives at the TTL boundary of an idle agent; it lands in
the inbox of a Terminal agent and is never drained. -/
def race3S0 : State := startSuccess initialState sanityObjective "orch"
def race3S1 : State := setPhase race3S0 "orch" .Idle
def race3Msg : Message := { sender := "w1", recipient := "orch", body := "turn report" }
def race3S2 : State := appendMessage (setPhase race3S1 "orch" .Terminal) "orch" race3Msg

example : step race3S1 (.DrainBoundaryMessage "orch" race3Msg) race3S2 :=
  ⟨by decide, by decide, rfl⟩

#eval s!"race3: orphaned messages in terminal inboxes = {(orphanedMessages race3S2).map (fun m => m.sender ++ "->" ++ m.recipient ++ ": " ++ m.body)}"

/-- Kill-with-pending-inbox orphan trace (one of the KNOWN orphan sources, Go-faithful;
see the transition-agnostic sweep table in `orphanedMessages`):
SendMessage to a live agent, then Kill it — both fully guarded NON-race transitions. The
kill leaves the inbox in place (killAgent/killSubtree only set the phase), mirroring Go,
where killing an instance discards its queued channel messages. T3/T4 cite this trace when
scoping NoOrphans. -/
def killOrphanS0 : State := startSuccess initialState sanityObjective "orch"
def killOrphanS1 : State := spawnAgent killOrphanS0 "w1" .Worker (some "orch")
def killOrphanMsg : Message := { sender := "orch", recipient := "w1", body := "work item" }
def killOrphanS2 : State := appendMessage killOrphanS1 "w1" killOrphanMsg
example : step killOrphanS1 (.SendMessage killOrphanMsg) killOrphanS2 :=
  ⟨by decide, by decide, rfl⟩
def killOrphanS3 : State := killAgent killOrphanS2 "w1"
example : step killOrphanS2 (.Kill "w1") killOrphanS3 :=
  ⟨by decide, by decide, Or.inl rfl⟩
#eval s!"kill-orphan: orphaned after Kill-with-pending-inbox (no race event) = {(orphanedMessages killOrphanS3).map (fun m => m.sender ++ "->" ++ m.recipient ++ ": " ++ m.body)} (Go discards the queue on kill)"

/-- Stop-with-pending-inbox orphan trace (the N17 counter-trace to the falsified "exactly
two orphan sources" enumeration): Spawn w1 → SendMessage to w1 → StopTeamwork, all
fully-guarded NON-race transitions. `stopTeamworkEffect` killSubtrees the orchestrator, so
w1 (a child of the tree) goes Terminal with its pending inbox left in place — no Kill
event and no race event anywhere. Step-proved with `decide` like the kill-orphan trace
above; T3/T4 cite this trace beside it when scoping NoOrphans. -/
def stopOrphanS0 : State := startSuccess initialState sanityObjective "orch"
example : step initialState (.StartTeamwork sanityObjective "orch") stopOrphanS0 :=
  ⟨by decide, by decide, Or.inl rfl⟩
def stopOrphanS1 : State := spawnAgent stopOrphanS0 "w1" .Worker (some "orch")
example : step stopOrphanS0 (.Spawn "w1" .Worker (some "orch")) stopOrphanS1 :=
  ⟨by decide, by decide, rfl⟩
def stopOrphanMsg : Message := { sender := "orch", recipient := "w1", body := "work item" }
def stopOrphanS2 : State := appendMessage stopOrphanS1 "w1" stopOrphanMsg
example : step stopOrphanS1 (.SendMessage stopOrphanMsg) stopOrphanS2 :=
  ⟨by decide, by decide, rfl⟩
def stopOrphanS3 : State := stopTeamworkEffect stopOrphanS2
example : step stopOrphanS2 .StopTeamwork stopOrphanS3 :=
  ⟨by decide, by decide, rfl⟩
#eval s!"stop-orphan: w1 phase={phaseStr stopOrphanS3 "w1"} orphaned after StopTeamwork killSubtree (no Kill/race event) = {(orphanedMessages stopOrphanS3).map (fun m => m.sender ++ "->" ++ m.recipient ++ ": " ++ m.body)}"

/-! ## Guard-behavior demos (blocked transitions stay blocked) -/

/-! ### Finding 1: Sentinel tool guard fires on reachable ToolCall events -/

-- The six mutating tool names the model blocks (Go's blocked set: teamwork.go L92-105;
-- bash_chain covered by .MutatingBash) all fire for a Sentinel-role agent while active:
#eval s!"sentinel blocks: {[sentinelBlocked sanityS3 (.ToolCall "sentinel" .Edit), sentinelBlocked sanityS3 (.ToolCall "sentinel" .Write), sentinelBlocked sanityS3 (.ToolCall "sentinel" .PowerShell), sentinelBlocked sanityS3 (.ToolCall "sentinel" .WriteStdin), sentinelBlocked sanityS3 (.ToolCall "sentinel" .BashTty), sentinelBlocked sanityS3 (.ToolCall "sentinel" .MutatingBash)]} (all true = blocked)"
example : ¬ step sanityS3 (.ToolCall "sentinel" .Edit) sanityS3 :=
  fun h => absurd h.1 (by decide)
example : ¬ step sanityS3 (.ToolCall "sentinel" .BashTty) sanityS3 :=
  fun h => absurd h.1 (by decide)
example : ¬ step sanityS3 (.ToolCall "sentinel" .MutatingBash) sanityS3 :=
  fun h => absurd h.1 (by decide)
-- Non-mutating tools are NOT blocked (read-only bash, hub messaging, board tools):
example : step sanityS3 (.ToolCall "sentinel" .BashReadOnly) sanityS3 := ⟨by decide, rfl⟩
example : step sanityS3 (.ToolCall "sentinel" .SendMessage) sanityS3 := ⟨by decide, rfl⟩
example : step sanityS3 (.ToolCall "sentinel" .TaskUpdateBoard) sanityS3 := ⟨by decide, rfl⟩
-- The guard is actor-sensitive and mode-sensitive:
example : step sanityS3 (.ToolCall "w1" .Edit) sanityS3 := ⟨by decide, rfl⟩  -- worker may edit
example : step initialState (.ToolCall "sentinel" .Edit) initialState := ⟨by decide, rfl⟩  -- isTeamworkActive() precondition: guard inert when no session
-- Go's guard does NOT block Invoke/Spawn or Kill; the model matches (delegation is
-- prompt-level, sentinelPrompt — NOT a code guard, so no spec hardening either):
example : step sanityS3 (.Spawn "w3" .Worker (some "sentinel")) (spawnAgent sanityS3 "w3" .Worker (some "sentinel")) :=
  ⟨by decide, by decide, rfl⟩
-- ...and the Sentinel MAY send messages (send_message relay is the sanctioned channel):
example : step sanityS3 (.SendMessage { sender := "sentinel", recipient := "orch", body := "dispatch wave 2" })
    (appendMessage sanityS3 "orch" { sender := "sentinel", recipient := "orch", body := "dispatch wave 2" }) :=
  ⟨by decide, by decide, rfl⟩

/-! ### Finding 2: inbox consumption — drain consumes, wakes idle→Running, and TTL exit
requires an empty inbox (orphaning confined to the race-3 window) -/

def inboxMsg : Message := { sender := "w1", recipient := "orch", body := "turn report" }
def inboxS0 : State := appendMessage sanityS1 "orch" inboxMsg
def inboxS1 : State := setPhase inboxS0 "orch" .Idle   -- idle WITH a pending message
def inboxS2 : State := inboxDrainEffect inboxS1 "orch"
example : step inboxS1 (.InboxDrain "orch") inboxS2 := ⟨by decide, by decide, rfl⟩
#eval s!"inbox drain: pending before={inboxLen inboxS1 "orch"} after={inboxLen inboxS2 "orch"} phase {phaseStr inboxS1 "orch"}->{phaseStr inboxS2 "orch"}"
-- While a message is pending, the idle-TTL exit is blocked (Go drains and re-arms instead,
-- manager.go L1464-1474). TRANSITION-AGNOSTIC (board N18/N20): inbox messages are orphaned
-- exactly when some transition terminalizes an agent with a non-empty inbox (or appends to it
-- during terminalization). This is NOT an exhaustive source enumeration — T4's explorer must
-- BFS over `orphansIntroducedBetween` rather than trust a fixed list of orphan-causing events.
#eval s!"idleExpiry guard with pending inbox = {idleExpiryGuard inboxS1 "orch"} (false = blocked)"
-- A Terminal agent's inbox is never drained (instance deleted, manager.go L1354):
def inboxS3 : State := killAgent inboxS2 "orch"
example : ¬ step inboxS3 (.InboxDrain "orch") inboxS3 :=
  fun h => absurd h.2.1 (by decide)

/-! ### Finding 3: SendMessage refuses terminal recipients (hub.go L188-191) -/

def termS : State := killAgent sanityS1 "orch"
#eval s!"sendMessage to Terminal recipient = {sendMessageGuard termS inboxMsg} (false = blocked); unknown recipient = {sendMessageGuard termS { sender := "w1", recipient := "ghost", body := "x" }}"
example : ¬ step termS (.SendMessage inboxMsg) (appendMessage termS "orch" inboxMsg) :=
  fun h => absurd h.2.1 (by decide)
-- Delivery to a live recipient still works:
example : step sanityS1 (.SendMessage inboxMsg) (appendMessage sanityS1 "orch" inboxMsg) :=
  ⟨by decide, by decide, rfl⟩

/-! ### Finding 4: objective.covered is updated by real transitions (RequirementCovered) -/

def covS0 : State := { sanityS6 with objective := { requirements := ["R1", "R2"], covered := [] } }
#eval s!"coverage before: covered={covS0.objective.covered} objectiveCovered={objectiveCovered covS0.objective} victoryGuard={victoryGuard covS0}"
def covS1 : State := requirementCovered covS0 "R1"
example : step covS0 (.RequirementCovered "R1") covS1 := ⟨by decide, by decide, rfl⟩
def covS2 : State := requirementCovered covS1 "R2"
example : step covS1 (.RequirementCovered "R2") covS2 := ⟨by decide, by decide, rfl⟩
#eval s!"coverage after R1+R2: covered={covS2.objective.covered} objectiveCovered={objectiveCovered covS2.objective} victoryGuard={victoryGuard covS2}"
-- Duplicates and unknown requirement ids are rejected:
example : ¬ step covS2 (.RequirementCovered "R1") covS2 :=
  fun h => absurd h.2.1 (by decide)
example : ¬ step covS2 (.RequirementCovered "R3") covS2 :=
  fun h => absurd h.2.1 (by decide)
-- Victory becomes reachable exactly when coverage accumulates (all tasks done in sanityS6):
def covS3 : State := victoryConfirm covS2
example : step covS2 .VictoryAudit covS3 := ⟨by decide, by decide, rfl⟩
#eval s!"victory after coverage: victory={covS3.victoryConfirmed} active={covS3.orchestrator.teamworkActive}"

/-- TaskUpdate→Done blocked while a dependency is unfinished; allowed once the dep is Done. -/
def depBoard : List Task :=
  [{ id := "T1", status := .Pending, dependsOn := [], assignee := none }
  , { id := "T2", status := .Pending, dependsOn := ["T1"], assignee := none }]
def depS : State := { sanityS5 with tasks := depBoard }
#eval s!"dep guard T2->Done while T1 pending = {taskUpdateGuard depS "T2" (some .Done)} (false = blocked)"
example : ¬ step depS (.TaskUpdate "T2" (some .Done) none) (taskUpdate depS "T2" (some .Done) none) :=
  fun h => absurd h.2.1 (by decide)
def depS2 : State := taskUpdate depS "T1" (some .Done) none
#eval s!"dep guard T2->Done after T1 done = {taskUpdateGuard depS2 "T2" (some .Done)} (true = allowed)"
example : step depS2 (.TaskUpdate "T2" (some .Done) none) (taskUpdate depS2 "T2" (some .Done) none) :=
  ⟨by decide, by decide, rfl⟩

/-- MergeWorktree requires the unanimous gate; blocked without it, allowed after a full
reviewer+challenger+auditor PASS. -/
def wtS0 : State := { sanityS6 with worktrees := [{ branch := "wt/w1", subagentId := "w1", merged := false }] }
#eval s!"merge guard without gate = {mergeGuard wtS0 "w1" "M1" 1} (false = blocked)"
def wtS1 : State := gateRecord (gateRecord (gateRecord wtS0 "M1" 1 .Reviewer .Approve) "M1" 1 .Challenger .Approve) "M1" 1 .Auditor .Clean
#eval s!"merge guard with unanimous gate = {mergeGuard wtS1 "w1" "M1" 1} (true = allowed)"
def wtS2 : State := mergeWorktree wtS1 "w1" (some "T1")
example : step wtS1 (.MergeWorktree "w1" "M1" 1 (some "T1")) wtS2 :=
  ⟨by decide, by decide, rfl⟩

/-- VictoryAudit confirm only when all requirements are covered. -/
def coveredObjective : Objective := { requirements := ["R1", "R2"], covered := ["R1", "R2"] }
def uncoveredS : State := { sanityS6 with objective := { requirements := ["R1", "R2"], covered := ["R1"] } }
#eval s!"victory guard with R2 uncovered = {victoryGuard uncoveredS} (false = blocked)"
def coveredS : State := { sanityS6 with objective := coveredObjective }
#eval s!"victory guard fully covered = {victoryGuard coveredS} (true = allowed)"

/-- Watchdog restart cap: after maxTeamworkRestarts (3) restarts, Restart deactivates the
session instead of spawning (teamwork.go L419-438 cap path). The orchestrator is stalled first
(Idle, no running descendants) so the stall precondition holds. -/
def capS0 : State := startSuccess initialState sanityObjective "orch"
def capS1 : State := spawnAgent capS0 "w1" .Worker (some "orch")
def capS2 : State := setPhase (setPhase capS1 "w1" .Idle) "orch" .Idle
def capS3 : State := { capS2 with watchdog := { restartCount := maxTeamworkRestarts } }
def capS4 : State := capExceeded capS3
example : step capS3 (.WatchdogTick .Restart none) capS4 :=
  ⟨by decide, by decide, Or.inr ⟨by decide, rfl⟩⟩
#eval s!"cap path: active after cap restart = {capS4.orchestrator.teamworkActive} (false = deactivated)"

end Teamwork.Model