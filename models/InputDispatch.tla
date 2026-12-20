-------------------------- MODULE InputDispatch --------------------------
EXTENDS Integers, Sequences, FiniteSets
CONSTANT Weak

\* Split hub SQLite / per-run FIFO wire / worker+provider model of closed axioms I1–I7.
\* Three symmetry-quotiented inputs {1, 2, 3} (ID = admit_seq; no qOrder/admitSeq/takes),
\* single hPromotable \in 0..5 (matching §3.2 promotableTurn query after driver folds r.promotableTurnID
\* into TurnLifecycle.Failed, deleting hLastTurn/hLastBad),
\* monotonic dispatchSeq (flat latest taken/unknown query vs independent SpecUnresolvedUnknown),
\* FIFO cmdQ, independent per-incarnation FIFO ReportEvents channels evtQ[0..MaxWakeInc]
\* (DeliverBatch(inc, n) allowing successor inc=1 events to arrive before predecessor inc=0
\* finishes delivering, matching worker.go:488-490,587-593, with exact stale-inc bisimulation
\* quotient collapsing undelivered inc < hInc events to a single stale sentinel), unordered durable
\* ReportCommandResult proven-refusal receipts (rcptQ SUBSET [i: Inputs, ended: BOOLEAN]
\* with dead/dying/unauthenticated run refusals deferred behind eventsDone so ReportCommandResult
\* needs zero ErrorCode branch on tryDrain), separate start vs delayed Codex turn/start take
\* (wSlot = -1 on input 1 -> end before take), atomic tryDrain at EVERY eligible live boundary
\* (SubmitQueue, HubActivate, DeliverBatch, same-inc DeliverReceipt -> unconditional state invariant
\* NoStrandedQueue), positive StartRun acceptance witness (HubActivate requires
\* TakeCount(i)=1 \/ wSlot=i for an i in hInc, covering eager/Codex takes and buffered Claude
\* "queued" starts; HubLoseReceipt excludes hPhase="starting" so startup loss routes solely
\* through HubTimeoutOrFence), HubTimeoutOrFence + HubCloseSession with asynchronous worker-observed
\* stop (pendingWakeInc + WorkerDropWake / WorkerExit emitting proven SESSION_ENDED for owned cmds), schema.sql:154 exit
\* incarnation advancement, repeatable coalesced CancelTurn with concurrent successor cancel
\* (cancelTurns SUBSET 1..5) and an explicit in-flight cancelling interval (WorkerCancelFail vs
\* ProviderEndTurn("done"|"bad")), bounded unsolicited Claude continuation turn (turn 5 after
\* turn 2 ends done or bad, including while wSlot > 0, claude.go:301-306 / driver_test.go:411-419,
\* with independent signed specLastEnd & wLog-derived specParked witnesses and hParked explicit-turn parking),
\* single-slot worker staging wSlot \in -1..3 (-1 = delayed Codex turn/start on input 1, 0 = empty,
\* 1..3 = buffered Claude input; ProviderEndTurn("bad") models
\* both cancelled-buffer orderings and preserved-buffer delayed cleanup directly without ghost wCleanup!),
\* pre-open refusal branch inside WorkerExit (SPAWN_FAILED without SessionExited racing HubTimeoutOrFence),
\* non-circular Next-level hub & worker active-steer and promotion/target/queue-fold/absorbing-turn
\* oracles (NaturalPromotionHonored without missedPromote & NoSteerAfterBadEnd), manual-drain &
\* ordinary-wake parked-bypass eligibility witnesses, same-batch-exit refusal persistence,
\* connected-worker dead-inc command refusal across exit/wake, causal wLog transcript oracle,
\* Next-level I5 CancelUnblocked liveness-of-control invariant + independent HubTurnSynced projection
\* (separating provider r.resolved expiry/cancel events from merged user r.Answer live + stale
\* INTERACTION_NOT_PENDING WorkerAnswerBlock arming worker-exit-surviving ansPending cleared on close,
\* with 3-valued hBlock \in {-1, 0, 1} matching schema.sql:126-133,151-158 and positive stale-answer,
\* exit-preservation, standalone WorkerCancelBuffered (enabling <<refused, exit>> and split-batch refused;end,
\* preserving wCancelling & cancelTurns), ProviderEndTurn("bad") block(FALSE)-before-end + preserved-buffer +
\* end-first buffered cancellation witnesses, merged singleton+batch wantBlock witness covering 0->0, 1->1,
\* 1->0 on natural done, and 1->-1 + ~ansPending' on bad end (including with ansPending=TRUE), and HubSettleAnswer
\* witnesses; post-bad-end delayed ACCEPTED disposition, exit invalidation, and post-clear loss are verified in
\* SessionDispatch.tla), positive ManualDrainHonored, exact IFF HubActivate witness (positive post-exit & negative
\* pre-execution), exact collateral-free WithdrawHonored (plus exit/fence/close/all-prefix-crash queued-row
\* preservation, plus CancelUnblocked ist'=ist), full eligible+prohibited queue-admission, unconditional Next
\* existential projection over tagged NextStep, delayed/buffered slot-consumption, answer-vs-cancel
\* non-interference, independent idle verification, idle-boundary hParked = specParked verification, inc-local
\* dispatchSeq quotient reset on exit/fence/close, closing-phase canonicalization (hPromotable/hParked/specParked/
\* seenEnded/ansPending/dispatchSeq + 2-valued specLastEnd), zero badStaleEvent, badFifo, or badBlock ghost vars
\* (pre-state hubVars-preserving IncarnationFenced, FifoQueueOrder, and NoDispatchWhileBlocked -> 33 variables),
\* implication guards eliminating duplicate TLC successor generations, and 103 single-site non-circular mutants.

Inputs == {1, 2, 3}
MaxWakeInc == 1 \* birth run = inc 0, one wake run = inc 1; hInc advances to 2 on inc-1 exit
Outcomes == {"done", "bad"}

VARIABLES
    \* --- Hub SQLite (authoritative store) ---
    hPhase,         \* "starting" | "active" | "closing" | "exited" (matches schema.sql:167; idle/working derived from hTurn)
    hInc,           \* 0..2 (matches schema.sql:154: advances on session_exited, NOT on wake!)
    hTurn,          \* 0..5 (0 = none; 4 = pre-existing active turn; 5 = unsolicited Claude turn; input i uses turn i)
    hPromotable,    \* 0..5 (matches SPEC §3.2 query 1 promotableTurn: 0 = none/bad, t > 0 = natural-DONE turn)
    hParked,        \* BOOLEAN (matches SPEC §3.2 query 2: queue parked; unsolicited DONE cannot unpark!)
    hBlock,         \* -1..1 (-1 = unblocked; 0 = idle/previous-turn unowned blocker; 1 = current-turn blocker)
    ist,            \* [Inputs -> {"none","queued","dispatched","taken","withdrawn","refused","unknown"}]
    iInc,           \* [Inputs -> -1..MaxWakeInc] (-1 when none/queued/withdrawn)
    dispatchSeq,    \* [Inputs -> 0..4] (monotonic dispatch order; 0 = never dispatched)
    transcript,     \* Seq([i: Inputs, t: 1..5]): durable MESSAGE_ROLE_USER log with absorbing turn_id
    cleanExit,      \* BOOLEAN: hInc - 1 cleanly exited via DeliverBatch("exit") (cleared on wake)
    \* --- Wire (hub <-> worker) ---
    cmdQ,           \* Seq([i: Inputs, target: 0..5, orig: 0..5]): FIFO; orig is spec-only declared target
    cancelTurns,    \* SUBSET 1..5 (unblocked control lane; coalesced per turn, concurrent across turns)
    evtQ,           \* [0..MaxWakeInc -> Seq(Event)]: independent per-run FIFO channels (matching worker.go:588-593)
    rcptQ,          \* SUBSET [i: Inputs, ended: BOOLEAN]: unordered durable proven-refusal receipts
    ansPending,     \* BOOLEAN: worker accepted r.Answer (wBlock=FALSE) awaiting hub settleAnswer receipt/retry cleanup
    \* --- Worker / Provider (wInc = -1 represents dead worker, deleting wAlive!) ---
    wInc,           \* -1..MaxWakeInc (-1 = dead; >= 0 = worker's own incarnation, may lag hInc after HubTimeoutOrFence!)
    pendingWakeInc, \* -1..MaxWakeInc (admitted successor waiting on prior writerDone; survives async hub timeout until stop!)
    wTurn,          \* 0..5
    wPromotable,    \* 0..5 (implementation promotableTurnID: set ONLY on natural done)
    wBlock,         \* BOOLEAN
    wCancelling,    \* BOOLEAN (shared stdioProc.cancelling gate; in-flight until WorkerCancelFail or bad end)
    wSlot,          \* -1..3 (-1 = delayed Codex turn/start on input 1; 0 = empty; 1..3 = buffered Claude input)
    \* --- Finite-model exploration bound (at most 1 blocking ask per turn) ---
    blockUsed,      \* BOOLEAN
    \* --- Independent proof oracles / witnesses (zero Weak inside witnesses!) ---
    wLog,           \* Seq([i: Inputs, t: 1..5]): provider ground-truth ordered (input, absorbing_turn) log
    wLastDone,      \* 0..5: independent provider natural-completion history (never reads wPromotable)
    rcptRefused,    \* SUBSET Inputs: inputs proven-refused by worker via durable rcptQ
    evtRefused,     \* SUBSET Inputs: inputs proven-refused by worker via ordered evtQ ("refused")
    seenEnded,      \* BOOLEAN: hub already received a premature SESSION_ENDED receipt in hInc (reset on hInc advance)
    specLastEnd,    \* {-2, 0, 1..5}: independent delivered completion witness (+t=done, -2=bad turn 2, 0=none/other bad; zero Weak!)
    specParked,     \* BOOLEAN: independent spec-level parking witness (never reads Weak, hParked, or hPromotable!)
    badSteer,       \* BOOLEAN (steer accepted after bad/stale end, wrong target, queue-fold, or behind cancelling)
    badDrain        \* BOOLEAN

hubVars == <<hPhase, hInc, hTurn, hPromotable, hParked, hBlock, ist, iInc, dispatchSeq, transcript, cleanExit>>
wireVars == <<cmdQ, cancelTurns, evtQ, rcptQ, ansPending>>
workerVars == <<wInc, pendingWakeInc, wTurn, wPromotable, wBlock, wCancelling, wSlot>>
witnessVars == <<wLog, wLastDone, rcptRefused, evtRefused, seenEnded, specLastEnd, specParked, badSteer, badDrain>>
vars == <<hubVars, wireVars, workerVars, blockUsed, witnessVars>>

IsIdle(phase, turn) == phase = (IF Weak = "obsolete-idle-phase" THEN "idle" ELSE "active") /\ turn = 0
HIdle == IsIdle(hPhase, hTurn)

AnyDispatchedS(st) == \E i \in Inputs : st[i] = "dispatched"
AnyDispatched == AnyDispatchedS(ist)
AnyQueuedS(st) == \E i \in Inputs : st[i] = "queued"
AnyQueued == AnyQueuedS(ist)
IsMinQueuedS(st, i) == st[i] = "queued" /\ \A j \in Inputs : st[j] = "queued" => i <= j
IsMaxQueuedS(st, i) == st[i] = "queued" /\ \A j \in Inputs : st[j] = "queued" => i >= j
SelectAutoHeadS(st, i) ==
    IF Weak = "auto-skip-fifo" THEN IsMaxQueuedS(st, i) ELSE IsMinQueuedS(st, i)
InCmdQ(x) == \E k \in 1..Len(cmdQ) : cmdQ[k].i = x
InRcptQ(x) == \E r \in rcptQ : r.i = x
InEvtRefused(x) ==
    \E k \in 1..Len(evtQ[iInc[x]]) : evtQ[iInc[x]][k].k = "refused" /\ evtQ[iInc[x]][k].i = x
NextAdmit == 1 + Cardinality({i \in Inputs : ist[i] # "none"})
MaxVal(f) == CHOOSE m \in {f[i] : i \in Inputs} : \A i \in Inputs : f[i] <= m
NextDispatch == 1 + MaxVal(dispatchSeq)
TakeCount(i) == Cardinality({k \in 1..Len(wLog) : wLog[k].i = i})

\* Per-run FIFO append & exact stale-incarnation bisimulation quotient (inc < hInc is strictly
\* monotonic and dropped by ApplyOneEvent on strong; only Len(evtQ[inc]) > 0 is observable!).
AppendEvts(seq) ==
    [evtQ EXCEPT ![wInc] = IF wInc < hInc THEN <<[k |-> "exit"]>> ELSE evtQ[wInc] \o seq]
CollapseStale ==
    IF Len(evtQ[hInc]) > 0 THEN [evtQ EXCEPT ![hInc] = <<[k |-> "exit"]>>] ELSE evtQ

\* Implementation flat 1-row query (SPEC §3.2): latest dispatch_seq among taken/unknown in hInc.
SettledInIncS(st) == {i \in Inputs : iInc[i] = hInc /\ st[i] \in {"taken", "unknown"}}
HasUnresolvedUnknownS(st) ==
    IF Weak = "admit-seq-heal" THEN
       \E u \in Inputs : st[u] = "unknown" /\ iInc[u] = hInc
           /\ ~(\E t \in Inputs : st[t] = "taken" /\ iInc[t] = hInc /\ t > u)
    ELSE IF SettledInIncS(st) = {} THEN FALSE
    ELSE LET latest == CHOOSE x \in SettledInIncS(st) :
                           \A y \in SettledInIncS(st) : dispatchSeq[y] <= dispatchSeq[x]
         IN st[latest] = "unknown"

\* Independent spec-level nested-quantifier unknown oracle (covers BOTH live AND lost commands!).
SpecUnresolvedUnknownS(st) ==
    \E u \in Inputs :
        /\ st[u] = "unknown" /\ iInc[u] = hInc
        /\ ~(\E t \in Inputs : st[t] = "taken" /\ iInc[t] = hInc /\ dispatchSeq[t] > dispatchSeq[u])
SpecUnresolvedUnknown == SpecUnresolvedUnknownS(ist)

\* Independent physical live-unknown witness (still in wire / worker / evtQ'; callers bind evtQ' first).
HasLiveUnknownS(st) ==
    \E u \in Inputs :
        /\ st[u] = "unknown" /\ iInc[u] = hInc
        /\ (\/ InCmdQ(u)
            \/ wSlot = u \/ wSlot = -u
            \/ (\E k \in 1..Len(evtQ'[hInc]) :
                 (evtQ'[hInc][k].k = "taken" /\ evtQ'[hInc][k].i = u) \/ (evtQ'[hInc][k].k = "end" /\ evtQ'[hInc][k].t = u)))

UnknownBlocksAutoS(st) ==
    CASE Weak = "stale-unknown-drain" -> FALSE
      [] Weak = "drop-lost-unknown"   -> HasUnresolvedUnknownS(st) /\ HasLiveUnknownS(st)
      [] OTHER                        -> HasUnresolvedUnknownS(st)

CanAutoDispatchS(phase, turn, block, parked, st) ==
    /\ (IsIdle(phase, turn) \/ (Weak = "drain-while-working" /\ phase = "active"))
    /\ (block = -1 \/ Weak = "drain-while-blocked")
    /\ (~parked \/ Weak = "drain-on-stopped")
    /\ (~AnyDispatchedS(st) \/ Weak = "auto-drain-overlap")
    /\ ~UnknownBlocksAutoS(st)

\* Shared atomic post-tx tryDrain (SPEC §5.2/§5.3: SubmitQueue, HubActivate, HubSettleAnswer, DeliverBatch, same-inc DeliverReceipt).
\* Callers bind hPhase', hTurn', hBlock', hParked', specParked', evtQ', and seenEnded' before invoking!
AtomicTryDrain(st, skipThis) ==
    IF ~skipThis /\ AnyQueuedS(st) /\ CanAutoDispatchS(hPhase', hTurn', hBlock', hParked', st) THEN
       LET head == CHOOSE i \in Inputs : SelectAutoHeadS(st, i) IN
       /\ ist' = [st EXCEPT ![head] = "dispatched"]
       /\ iInc' = [iInc EXCEPT ![head] = hInc]
       /\ dispatchSeq' = [dispatchSeq EXCEPT ![head] = NextDispatch]
       /\ cmdQ' = Append(cmdQ, [i |-> head, target |-> 0, orig |-> 0])
       /\ badDrain' = (badDrain \/ hPhase' # "active" \/ hTurn' # 0 \/ seenEnded' \/ specParked'
                       \/ HasLiveUnknownS(st)
                       \/ SpecUnresolvedUnknownS(st))
    ELSE
       /\ ist' = st
       /\ UNCHANGED <<iInc, dispatchSeq, cmdQ, badDrain>>

\* Pure single-event fold for explicit multi-event ReportEvents batches (stale-inc batches rejected once in DeliverBatch;
\* WorkerExit terminates the channel so hInc is constant across every non-exit event and advances once at commit!).
ApplyOneEvent(s, e, dropRefusal) ==
    IF e.k = "exit" THEN
       [s EXCEPT !.phase = "exited", !.turn = 0, !.promotable = 0, !.specLastEnd = 0,
                 !.parked = FALSE, !.specParked = FALSE, !.block = -1,
                 !.ist = [i \in Inputs |-> IF s.ist[i] = "dispatched" THEN "unknown"
                                           ELSE IF s.ist[i] = "queued" /\ Weak = "exit-withdraws-queue" THEN "withdrawn"
                                           ELSE s.ist[i]]]
    ELSE IF e.k = "start" THEN
       \* turn_lifecycle(started) admitted during CLOSING too (schema.sql:74-76, phase stays closing!).
       [s EXCEPT !.turn = IF Weak = "drop-start-turn" THEN s.turn ELSE e.t,
                 !.promotable = 0, !.specLastEnd = 0,
                 !.block = IF Weak = "start-claims-prior-blocker" /\ s.block = 0 THEN 1 ELSE s.block]
    ELSE IF e.k = "taken" THEN
       IF s.phase = "closing" /\ Weak = "close-drops-taken" THEN s
       ELSE IF s.ist[e.i] \in {"dispatched", "unknown"} THEN
          [s EXCEPT !.ist = [s.ist EXCEPT ![e.i] = "taken"],
                    !.transcript = Append(s.transcript, [i |-> e.i, t |-> e.t]),
                    !.turn = IF e.started THEN e.t ELSE s.turn,
                    !.promotable = IF e.started THEN 0 ELSE s.promotable,
                    !.specLastEnd = IF e.started THEN 0 ELSE s.specLastEnd,
                    !.parked = IF e.started \/ s.turn = e.t \/ s.promotable = e.t \/ Weak = "bad-delayed-take-unparks" THEN FALSE ELSE s.parked,
                    !.specParked = IF e.started \/ s.specLastEnd = e.t THEN FALSE ELSE s.specParked,
                    !.drainCand = (s.drainCand \/ Weak # "skip-taken-drain")]
       ELSE s
    ELSE IF e.k = "refused" THEN
       IF ~dropRefusal /\ s.ist[e.i] \in {"dispatched", "unknown"} THEN
          [s EXCEPT !.ist = [s.ist EXCEPT ![e.i] = "refused"],
                    !.drainCand = TRUE]
       ELSE s
    ELSE IF e.k = "end" THEN
       \* Admitted during CLOSING too; hub atomically reconciles pending interactions on bad turn-end!
       \* Explicit/steered takes already cleared parked; unsolicited DONE preserves parked; specParked checks wLog independently!
       [s EXCEPT !.turn = 0,
                 !.promotable = IF e.out = "done" THEN (IF Weak = "forget-last-done-id" THEN 0 ELSE e.t)
                                ELSE (IF Weak = "drop-last-bad" THEN e.t ELSE 0),
                 !.specLastEnd = IF e.out = "bad" THEN (IF e.t = 2 THEN -2 ELSE 0) ELSE e.t,
                 !.parked = IF e.out = "bad" THEN TRUE ELSE IF Weak = "unsolicited-unparks" THEN FALSE ELSE s.parked,
                 !.specParked = IF e.out = "bad" THEN TRUE
                                ELSE IF (\E k \in 1..Len(wLog) : wLog[k].t = e.t /\ s.ist[wLog[k].i] = "taken") THEN FALSE
                                ELSE s.specParked,
                 !.block = IF s.block = 1 \/ (Weak = "bad-clears-prior-blocker" /\ s.block = 0)
                           THEN (IF e.out = "bad" /\ ~(Weak = "bad-keeps-answered-blocker" /\ ansPending) THEN -1
                                 ELSE IF Weak = "done-keeps-owned-blocker" THEN 1 ELSE 0)
                           ELSE s.block,
                 !.drainCand = TRUE]
    ELSE IF s.phase = "closing" THEN s
    ELSE \* e.k = "block"
       [s EXCEPT !.block = IF e.on THEN (IF s.turn > 0 THEN 1 ELSE 0) ELSE -1,
                 !.drainCand = (s.drainCand \/ ~e.on)]

\* Strict zero-copy O(Len(seq)) indexed fold (called strictly on full-channel n = Len(seq) > 1 batches;
\* singleton set comprehension avoids TLC call-by-name re-evaluation inside ENABLED).
RECURSIVE FoldBatch(_, _, _, _)
FoldBatch(s, seq, idx, dropRefusal) ==
    IF idx > Len(seq) THEN s
    ELSE CHOOSE r \in {FoldBatch(p, seq, idx + 1, dropRefusal) :
                       p \in {CASE Weak = "batch-clears-prior-blocker" /\ s.block = 0 ->
                                      ApplyOneEvent([s EXCEPT !.block = 1], seq[idx], dropRefusal)
                                [] Weak = "batch-keeps-owned-blocker" /\ s.block = 1 /\ seq[idx].k = "end" /\ seq[idx].out = "done" ->
                                      [ApplyOneEvent(s, seq[idx], dropRefusal) EXCEPT !.block = 1]
                                [] Weak = "batch-keeps-answered-blocker" /\ ansPending /\ s.block = 1 /\ seq[idx].k = "end" /\ seq[idx].out = "bad" ->
                                      [ApplyOneEvent(s, seq[idx], dropRefusal) EXCEPT !.block = 0]
                                [] OTHER -> ApplyOneEvent(s, seq[idx], dropRefusal)}} : TRUE

RECURSIVE IsSubseq(_, _)
IsSubseq(a, b) ==
    IF Len(a) = 0 THEN TRUE
    ELSE IF Len(b) = 0 THEN FALSE
    ELSE IF Head(a) = Head(b) THEN IsSubseq(Tail(a), Tail(b))
    ELSE IsSubseq(a, Tail(b))

InTranscript(i) == \E k \in 1..Len(transcript) : transcript[k].i = i

Init ==
    /\ \/ /\ hPhase = "active" /\ hTurn \in {0, 4} /\ wTurn = hTurn
          /\ ist = [i \in Inputs |-> "none"] /\ iInc = [i \in Inputs |-> -1]
          /\ dispatchSeq = [i \in Inputs |-> 0] /\ cmdQ = <<>>
       \/ /\ hPhase = "starting" /\ hTurn = 0 /\ wTurn = 0
          /\ ist = [i \in Inputs |-> IF i = 1 THEN "dispatched" ELSE "none"]
          /\ iInc = [i \in Inputs |-> IF i = 1 THEN 0 ELSE -1]
          /\ dispatchSeq = [i \in Inputs |-> IF i = 1 THEN 1 ELSE 0]
          /\ cmdQ = <<[i |-> 1, target |-> 0, orig |-> 0]>>
    /\ hInc = 0 /\ hPromotable = 0 /\ hParked = FALSE /\ hBlock = -1 /\ cleanExit = FALSE
    /\ transcript = <<>>
    /\ cancelTurns = {} /\ evtQ = [inc \in 0..MaxWakeInc |-> <<>>] /\ rcptQ = {} /\ ansPending = FALSE
    /\ wInc = 0 /\ pendingWakeInc = -1 /\ wPromotable = 0 /\ wBlock = FALSE
    /\ wCancelling = FALSE /\ wSlot = 0
    /\ blockUsed = FALSE
    /\ wLog = <<>> /\ wLastDone = 0 /\ rcptRefused = {} /\ evtRefused = {} /\ seenEnded = FALSE /\ specLastEnd = 0 /\ specParked = FALSE
    /\ badSteer = FALSE /\ badDrain = FALSE

\* ---- Hub Actions ----

SubmitQueue ==
    /\ NextAdmit \in Inputs /\ hPhase = "active"
    /\ UNCHANGED <<hPhase, hInc, hTurn, hPromotable, hParked, hBlock, cleanExit, cancelTurns, evtQ, rcptQ, ansPending,
                   workerVars, blockUsed, wLog, wLastDone, rcptRefused, evtRefused, seenEnded, specLastEnd, specParked,
                   badSteer>>
    /\ LET i == NextAdmit
           stQ == [ist EXCEPT ![i] = "queued"]
       IN /\ AtomicTryDrain(stQ, FALSE)
          /\ (Weak = "no-idle-queue" => ist'[i] # "dispatched")
          /\ transcript' = IF Weak = "log-on-submit" THEN Append(transcript, [i |-> i, t |-> i]) ELSE transcript

Withdraw(i) ==
    /\ (ist[i] = "queued" \/ (Weak = "withdraw-dispatched" /\ ist[i] = "dispatched"))
    /\ (Weak = "no-active-withdraw" => hPhase # "active")
    /\ ist' = IF Weak = "withdraw-all-queued" THEN [j \in Inputs |-> IF ist[j] = "queued" THEN "withdrawn" ELSE ist[j]]
              ELSE [ist EXCEPT ![i] = "withdrawn"]
    /\ UNCHANGED <<hPhase, hInc, hTurn, hPromotable, hParked, hBlock, iInc, dispatchSeq, transcript, cleanExit,
                   wireVars, workerVars, blockUsed, witnessVars>>

\* Shared wake activation for ManualDrain and SubmitSteer on EXITED (hub admits wake even while
\* stale predecessor wInc < hInc is still shutting down; pendingWakeInc waits on writerDone).
WakeSession ==
    /\ hPhase = "exited" /\ hInc <= MaxWakeInc
    /\ hPhase' = "starting" /\ cleanExit' = FALSE
    /\ IF wInc = -1 THEN
          /\ wInc' = hInc /\ pendingWakeInc' = -1
       ELSE
          /\ pendingWakeInc' = hInc /\ UNCHANGED wInc
    /\ UNCHANGED <<hInc, hTurn, hPromotable, hParked, hBlock, transcript, cancelTurns, evtQ, rcptQ, ansPending,
                   wTurn, wPromotable, wBlock, wCancelling, wSlot, blockUsed,
                   wLog, wLastDone, rcptRefused, evtRefused, seenEnded, specLastEnd, specParked,
                   badSteer>>

\* ManualDrain on IDLE or wakeable EXITED.
ManualDrain(i) ==
    /\ ist[i] = "queued" /\ ~AnyDispatched
    /\ (hBlock = -1 \/ Weak = "manual-drain-while-blocked")
    /\ (IsMinQueuedS(ist, i) \/ Weak = "manual-skip-fifo")
    /\ ist' = [ist EXCEPT ![i] = "dispatched"]
    /\ iInc' = [iInc EXCEPT ![i] = hInc]
    /\ dispatchSeq' = [dispatchSeq EXCEPT ![i] = NextDispatch]
    /\ cmdQ' = Append(cmdQ, [i |-> i, target |-> IF hPhase = "exited" /\ Weak = "manual-wake-wrong-target" THEN 4 ELSE 0, orig |-> 0])
    /\ \/ /\ ((HIdle /\ Weak # "no-idle-manual-drain") \/ (Weak = "manual-drain-while-working" /\ hPhase = "active"))
          /\ badDrain' = (badDrain \/ hPhase # "active" \/ hTurn # 0)
          /\ UNCHANGED <<hPhase, hInc, hTurn, hPromotable, hParked, hBlock, transcript, cleanExit,
                         cancelTurns, evtQ, rcptQ, ansPending, workerVars, blockUsed,
                         wLog, wLastDone, rcptRefused, evtRefused, seenEnded, specLastEnd, specParked,
                         badSteer>>
       \/ /\ WakeSession
          /\ UNCHANGED badDrain

\* StartRun receipt activates STARTING -> active ONLY after worker positively accepted
\* StartRun (TakeCount(i) = 1 for eager/Codex take — even after WorkerExit before exit delivery! —
\* OR wSlot = i for buffered Claude "queued" start; for a buffered-never-started Claude run,
\* ist[i] = "dispatched" is invariant across the buffered window and evtQ[hInc] = <<exit>>, so
\* AtomicTryDrain is a no-op and WorkerExit;HubActivate strictly commutes with HubActivate;WorkerExit!
\* Never fires after HubCrashRecover, SPAWN_FAILED, or pre-reply Codex!), then atomically runs tryDrain!
HubActivate ==
    /\ hPhase = "starting" /\ (Weak = "no-post-exit-activate" => wInc = hInc)
    /\ \E i \in Inputs : iInc[i] = hInc
          /\ (TakeCount(i) = 1 \/ wSlot = i \/ (Weak = "activate-before-execution" /\ InCmdQ(i)))
    /\ hPhase' = "active"
    /\ UNCHANGED <<hInc, hTurn, hPromotable, hParked, hBlock, transcript, cleanExit,
                   cancelTurns, evtQ, rcptQ, ansPending, workerVars, blockUsed,
                   wLog, wLastDone, rcptRefused, evtRefused, seenEnded, specLastEnd, specParked,
                   badSteer>>
    /\ AtomicTryDrain(ist, Weak = "skip-activate-drain" \/ (Weak = "skip-post-exit-activate-drain" /\ wInc # hInc))

\* Hub AnswerInteraction settlement (successful receipt, delayed post-bad-end receipt, OR
\* stale INTERACTION_NOT_PENDING receipt even after worker exit): clears hBlock & ansPending
\* atomically without disturbing cancelTurns and runs tryDrain!
HubSettleAnswer ==
    /\ ansPending
    /\ hBlock' = -1 /\ ansPending' = FALSE
    /\ cancelTurns' = IF Weak = "settlement-drops-cancel" THEN {} ELSE cancelTurns
    /\ UNCHANGED <<hPhase, hInc, hTurn, hPromotable, hParked, transcript, cleanExit,
                   evtQ, rcptQ, workerVars, blockUsed,
                   wLog, wLastDone, rcptRefused, evtRefused, seenEnded, specLastEnd, specParked,
                   badSteer>>
    /\ AtomicTryDrain(ist, Weak = "skip-answer-drain")

\* StartRun waiter timeout kills ANY STARTING session, or hub fences a dead worker on reconnect
\* (merged transition): advances hInc, demotes dispatched -> unknown, collapses stale evtQ, and
\* preserves cmdQ whenever a live worker (wInc >= 0) or waiting successor (pendingWakeInc >= 0)
\* still owns an unexecuted command (ensuring execution or explicit SESSION_ENDED refusal!).
HubTimeoutOrFence ==
    /\ hPhase = "starting" \/ (wInc = -1 /\ pendingWakeInc = -1 /\ hPhase \in {"active", "closing"})
    /\ hPhase' = "exited" /\ hInc' = hInc + 1 /\ hTurn' = 0 /\ hPromotable' = 0 /\ specLastEnd' = 0 /\ hParked' = FALSE /\ specParked' = FALSE /\ hBlock' = -1 /\ ansPending' = FALSE
    /\ seenEnded' = FALSE
    /\ ist' = [i \in Inputs |-> IF ist[i] = "dispatched" THEN "unknown"
                                ELSE IF ist[i] = "queued" /\ Weak = "fence-withdraws-queue" THEN "withdrawn"
                                ELSE ist[i]]
    /\ dispatchSeq' = [i \in Inputs |-> 0]
    /\ cancelTurns' = {}
    /\ cmdQ' = IF wInc >= 0 \/ pendingWakeInc >= 0 THEN cmdQ ELSE <<>>
    /\ evtQ' = CollapseStale
    /\ UNCHANGED <<iInc, transcript, cleanExit,
                   rcptQ, workerVars, blockUsed,
                   wLog, wLastDone, rcptRefused, evtRefused,
                   badSteer, badDrain>>

SubmitSteer(target) ==
    /\ NextAdmit \in Inputs /\ (~AnyDispatched \/ Weak = "steer-overlap")
    /\ (hBlock = -1 \/ Weak = "hub-steer-while-blocked")
    /\ LET i == NextAdmit IN
       /\ ist' = [ist EXCEPT ![i] = "dispatched"]
       /\ iInc' = [iInc EXCEPT ![i] = hInc]
       /\ dispatchSeq' = [dispatchSeq EXCEPT ![i] = NextDispatch]
       /\ \/ /\ hPhase = "active"
             /\ LET directMatch == (target = hTurn /\ ((hTurn = 0 /\ Weak # "hub-no-idle-start") \/ (hTurn > 0 /\ Weak # "hub-no-active-steer")))
                    hubPromote  == target > 0 /\ (target = hPromotable \/ (Weak = "hub-stale-positive-promote" /\ hPromotable > 0))
                                   /\ Weak # "hub-no-promote"
                                   /\ ~(Weak = "hub-drop-init-promote" /\ target = 4)
                    badHubSteer == IF hTurn > 0 THEN target # hTurn ELSE (target > 0 /\ target # specLastEnd)
                    hubAdmit    == directMatch \/ hubPromote \/ (Weak = "hub-steer-after-stop" /\ HIdle /\ hPromotable = 0)
                    wireTarget  == IF hubPromote /\ Weak = "strip-promote-target" THEN 0 ELSE target
                IN /\ hubAdmit
                   /\ cmdQ' = Append(cmdQ, [i |-> i, target |-> wireTarget, orig |-> target])
                   /\ badSteer' = (badSteer \/ badHubSteer)
                   /\ UNCHANGED <<hPhase, hInc, hTurn, hPromotable, hParked, hBlock, transcript, cleanExit,
                                  cancelTurns, evtQ, rcptQ, ansPending, workerVars, blockUsed,
                                  wLog, wLastDone, rcptRefused, evtRefused, seenEnded, specLastEnd, specParked,
                                  badDrain>>
          \/ /\ target = 0 /\ (~AnyQueued \/ Weak = "wake-bypass-parked")
             /\ cmdQ' = Append(cmdQ, [i |-> i, target |-> 0, orig |-> 0])
             /\ badDrain' = (badDrain \/ AnyQueued)
             /\ WakeSession

HubCancelTurn ==
    /\ (hPhase = "active" \/ (hPhase = "starting" /\ Weak # "no-starting-cancel"))
    /\ hTurn > 0 /\ hTurn \notin cancelTurns
    /\ (Weak = "hub-cancel-blocked-by-delay" => wSlot >= 0)
    /\ cancelTurns' = IF Weak = "hub-cancel-drop" THEN cancelTurns ELSE cancelTurns \cup {hTurn}
    /\ ist' = IF Weak = "cancel-withdraws-queue" THEN [i \in Inputs |-> IF ist[i] = "queued" THEN "withdrawn" ELSE ist[i]] ELSE ist
    /\ UNCHANGED <<hPhase, hInc, hTurn, hPromotable, hParked, hBlock, iInc, dispatchSeq, transcript, cleanExit,
                   cmdQ, evtQ, rcptQ, ansPending, workerVars, blockUsed, witnessVars>>

HubCloseSession ==
    /\ hPhase \in {"starting", "active"}
    /\ hPhase' = "closing" /\ hPromotable' = 0 /\ hParked' = FALSE /\ specParked' = FALSE
    /\ seenEnded' = FALSE /\ ansPending' = FALSE /\ dispatchSeq' = [i \in Inputs |-> 0]
    /\ specLastEnd' = IF specLastEnd \in {2, -2} THEN 2 ELSE 0
    /\ ist' = IF Weak = "close-withdraws-queue" THEN [i \in Inputs |-> IF ist[i] = "queued" THEN "withdrawn" ELSE ist[i]] ELSE ist
    /\ UNCHANGED <<hInc, hTurn, hBlock, iInc, transcript, cleanExit,
                   cmdQ, cancelTurns, evtQ, rcptQ, workerVars, blockUsed,
                   wLog, wLastDone, rcptRefused, evtRefused,
                   badSteer, badDrain>>

\* Lost SendInput receipt on non-starting session (StartRun timeout/loss routes through HubTimeoutOrFence!).
HubLoseReceipt(i) ==
    /\ hPhase # "starting" /\ ist[i] = "dispatched"
    /\ ist' = [ist EXCEPT ![i] = "unknown"]
    /\ UNCHANGED <<hPhase, hInc, hTurn, hPromotable, hParked, hBlock, iInc, dispatchSeq, transcript, cleanExit,
                   wireVars, workerVars, blockUsed, witnessVars>>

\* Hub restart/recovery on active sessions (STARTING fencing is identical to HubTimeoutOrFence):
\* retains any nondeterministic worker-owned FIFO prefix of cmdQ (e.g. already in r.jobs) and
\* drops the hub-side suffix (including after waiter timeout), demoting dispatched -> unknown.
HubCrashRecover ==
    /\ hPhase = "active"
    /\ \E k \in 0..(Len(cmdQ) - 1) : cmdQ' = SubSeq(cmdQ, 1, k)
    /\ ist' = IF Weak = "hub-crash-wedge" THEN ist
              ELSE [i \in Inputs |-> IF ist[i] = "dispatched" THEN "unknown"
                                     ELSE IF ist[i] = "queued" /\ (Weak = "crash-withdraws-queue" \/ (Weak = "prefix-crash-withdraws-queue" /\ Len(cmdQ') > 0)) THEN "withdrawn"
                                     ELSE ist[i]]
    /\ UNCHANGED <<hPhase, hInc, hTurn, hPromotable, hParked, hBlock, iInc, dispatchSeq, transcript, cleanExit,
                   cancelTurns, evtQ, rcptQ, ansPending, workerVars, blockUsed, witnessVars>>

ReplayUnknown(i) ==
    /\ Weak = "replay-unknown" /\ ist[i] = "unknown" /\ iInc[i] = hInc /\ HIdle /\ hBlock = -1
    /\ ~AnyDispatched /\ NextDispatch <= 4
    /\ ist' = [ist EXCEPT ![i] = "dispatched"]
    /\ dispatchSeq' = [dispatchSeq EXCEPT ![i] = NextDispatch]
    /\ cmdQ' = Append(cmdQ, [i |-> i, target |-> 0, orig |-> 0])
    /\ UNCHANGED <<hPhase, hInc, hTurn, hPromotable, hParked, hBlock, iInc, transcript, cleanExit,
                   cancelTurns, evtQ, rcptQ, ansPending, workerVars, blockUsed, witnessVars>>

\* Unordered durable ReportCommandResult proven refusal:
\* - ended = FALSE (live INVALID_ARGUMENT): triggers tryDrain on same incarnation.
\* - ended = TRUE (dead/dying/unauthenticated run refusal): deferred behind eventsDone
\*   (Len(evtQ[iInc[i]]) = 0; ReportCommandResult needs ZERO ErrorCode branch!)
DeliverReceipt(r) ==
    /\ ((r.ended /\ Weak # "early-ended-refusal") => Len(evtQ[iInc[r.i]]) = 0)
    /\ rcptQ' = rcptQ \ {r}
    /\ LET i == r.i
           incOk == (Weak = "post-exit-inc-check" => iInc[i] = hInc)
           stateOk == \/ (ist[i] = "dispatched" /\ Weak # "late-refusal-unknown-only")
                      \/ (ist[i] = "unknown" /\ Weak # "drop-unknown-refusal")
           skipDrain == iInc[i] # hInc \/ Weak = "skip-receipt-drain"
       IN /\ seenEnded' = (hPhase # "closing" /\ (seenEnded \/ (r.ended /\ iInc[i] = hInc)))
          /\ UNCHANGED <<hPhase, hInc, hTurn, hPromotable, hParked, hBlock, transcript, cleanExit,
                         cancelTurns, evtQ, ansPending, workerVars, blockUsed,
                         wLog, wLastDone, rcptRefused, evtRefused, specLastEnd, specParked, badSteer>>
          /\ IF incOk /\ stateOk THEN
                LET st1 == [ist EXCEPT ![i] = "refused"] IN
                AtomicTryDrain(st1, skipDrain)
             ELSE
                UNCHANGED <<ist, iInc, dispatchSeq, cmdQ, badDrain>>

\* ---- Worker / Provider Actions (stamp worker's own wInc, never hub's hInc!) ----

\* Waiting successor spawns once predecessor finished writerDone — EVEN IF hub already timed out
\* pendingWakeInc and enqueued an async stop that has not yet reached the worker!
WorkerSpawnWake ==
    /\ wInc = -1 /\ pendingWakeInc >= 0
    /\ wInc' = pendingWakeInc /\ pendingWakeInc' = -1
    /\ UNCHANGED <<hubVars, wireVars,
                   wTurn, wPromotable, wBlock, wCancelling, wSlot, blockUsed,
                   witnessVars>>

\* Async stop arrives at worker BEFORE predecessor exits (after HubTimeoutOrFence or HubCloseSession:
\* hub.go:323,1076 + worker.go:430-439,548-552), cancelling waiting successor and posting durable
\* proven SESSION_ENDED for its unexecuted worker-owned StartRun input!
WorkerDropWake ==
    /\ pendingWakeInc >= 0 /\ (pendingWakeInc < hInc \/ hPhase = "closing")
    /\ LET last == cmdQ[Len(cmdQ)].i IN
       /\ pendingWakeInc' = -1
       /\ cmdQ' = SubSeq(cmdQ, 1, Len(cmdQ) - 1)
       /\ rcptQ' = rcptQ \cup {[i |-> last, ended |-> TRUE]}
       /\ rcptRefused' = rcptRefused \cup {last}
    /\ UNCHANGED <<hubVars, cancelTurns, evtQ, ansPending,
                   wInc, wTurn, wPromotable, wBlock, wCancelling, wSlot,
                   blockUsed, wLog, wLastDone, evtRefused, seenEnded, specLastEnd, specParked,
                   badSteer, badDrain>>

\* Dead/dying/unauthenticated run rejects SendInput for any dead incarnation (even if hub woke a
\* successor incarnation behind it in FIFO cmdQ!) with SESSION_ENDED/SESSION_CLOSING/UNAUTHENTICATED
\* (worker.go:413-420,506-508,595-609), deferred behind eventsDone.
WorkerRefuseDead ==
    /\ Len(cmdQ) > 0 /\ iInc[Head(cmdQ).i] # wInc /\ iInc[Head(cmdQ).i] # pendingWakeInc
    /\ LET c == Head(cmdQ) IN
       /\ cmdQ' = Tail(cmdQ)
       /\ rcptQ' = rcptQ \cup {[i |-> c.i, ended |-> TRUE]}
       /\ rcptRefused' = rcptRefused \cup {c.i}
    /\ UNCHANGED <<hubVars, cancelTurns, evtQ, ansPending, workerVars, blockUsed, wLog, wLastDone, evtRefused, seenEnded, specLastEnd, specParked,
                   badSteer, badDrain>>

WorkerOpenBlock ==
    /\ wInc = hInc /\ ~blockUsed /\ hBlock = -1
    /\ (wTurn > 0 \/ (hPhase = "active" /\ hTurn = 0 /\ NextAdmit = 1))
    /\ wBlock' = TRUE /\ blockUsed' = TRUE
    /\ evtQ' = AppendEvts(<<[k |-> "block", on |-> TRUE]>>)
    /\ UNCHANGED <<hubVars, cmdQ, cancelTurns, rcptQ, ansPending, wInc, pendingWakeInc, wTurn, wPromotable,
                   wCancelling, wSlot, witnessVars>>

\* Provider-side expiry/cancellation (r.resolved): clears wBlock and emits InteractionResolved on evtQ.
WorkerResolveBlock ==
    /\ wBlock
    /\ wBlock' = FALSE
    /\ evtQ' = IF Weak = "drop-block-resolution" THEN evtQ ELSE AppendEvts(<<[k |-> "block", on |-> FALSE]>>)
    /\ UNCHANGED <<hubVars, cmdQ, cancelTurns, rcptQ, ansPending, wInc, pendingWakeInc, wTurn, wPromotable,
                   wCancelling, wSlot, blockUsed, witnessVars>>

\* User AnswerInteraction (driver.go:579-594 r.Answer): unblocked even when wSlot = -1.
\* - Live arm (wBlock): clears wBlock without emitting to evtQ, arming ansPending for hub settlement
\*   (absence of pending "block" events in FIFO evtQ[wInc] guarantees hBlock and wBlock denote the same ask).
\* - Stale arm (~wBlock): worker returns INTERACTION_NOT_PENDING (r.pending already cleared by provider
\*   expiry or bad turn-end), arming ansPending which survives WorkerExit and settles ahead of evtQ delivery.
WorkerAnswerBlock ==
    /\ hBlock >= 0 /\ hPhase # "closing" /\ wBlock' = FALSE /\ ansPending' = TRUE
    /\ cancelTurns' = IF wBlock /\ Weak = "answer-drops-cancel" THEN {} ELSE cancelTurns
    /\ \/ /\ wBlock
          /\ ~(\E k \in 1..Len(evtQ[wInc]) : evtQ[wInc][k].k = "block")
          /\ (Weak = "answer-blocked-by-delay" => wSlot >= 0)
       \/ /\ ~wBlock /\ wInc = hInc /\ ~ansPending /\ Weak # "drop-stale-answer"
    /\ UNCHANGED <<hubVars, cmdQ, evtQ, rcptQ, wInc, pendingWakeInc, wTurn, wPromotable,
                   wCancelling, wSlot, blockUsed, witnessVars>>

\* Cancel preparation sets wCancelling = TRUE (in-flight interval: blocks concurrent steers until
\* either WorkerCancelFail clears wCancelling — including Claude "spared" on synthetic turn 5,
\* SPEC §2 ceiling #3 — or ProviderEndTurn settles!).
\* Concurrent successor cancellations may arrive in any order; stale targets leave wCancelling unchanged.
WorkerRecvCancel(t) ==
    /\ wInc = hInc
    /\ (Weak = "cancel-blocked-by-delay" => wSlot >= 0)
    /\ cancelTurns' = IF Weak = "drop-sibling-cancel" THEN {} ELSE cancelTurns \ {t}
    /\ wCancelling' = (wCancelling \/ (IF Weak = "wrong-turn-cancel" THEN wTurn > 0 ELSE wTurn = t))
    /\ UNCHANGED <<hubVars, cmdQ, evtQ, rcptQ, ansPending, wInc, pendingWakeInc, wTurn, wPromotable,
                   wBlock, wSlot, blockUsed, witnessVars>>

\* In-flight cancel write/RPC fails or Claude returns "spared" (including synthetic turn 5):
\* driver clears wCancelling = FALSE while wTurn and wSlot stay active.
WorkerCancelFail ==
    /\ wCancelling
    /\ wCancelling' = FALSE
    /\ UNCHANGED <<hubVars, wireVars, wInc, pendingWakeInc, wTurn, wPromotable,
                   wBlock, wSlot, blockUsed, witnessVars>>

WorkerRecvCmd ==
    /\ Len(cmdQ) > 0 /\ iInc[Head(cmdQ).i] = wInc /\ wSlot >= 0
    /\ LET c == Head(cmdQ)
           isSteer    == c.target > 0
           canStart   == ~isSteer /\ wTurn = 0 /\ Weak # "no-idle-start"
           canSteer   == (\/ (isSteer /\ wTurn = c.target /\ Weak # "worker-no-active-steer")
                          \/ (isSteer /\ Weak = "wrong-steer-target" /\ wTurn > 0)
                          \/ (~isSteer /\ Weak = "queue-fold" /\ wTurn > 0))
                         /\ (~wCancelling \/ Weak = "cancel-race-steer")
           canPromote == isSteer /\ Weak # "no-promote"
                         /\ (wPromotable = c.target \/ (Weak = "worker-steer-after-stop" /\ wTurn = 0))
           blocked    == wBlock /\ Weak # "worker-steer-while-blocked"
           \* Independent non-circular oracles (detect queue-fold c.orig=0, wrong target, cancelling, stale promote, wrong absorbing turn):
           badInTurnSteer == c.orig = 0 \/ wTurn # c.orig \/ wCancelling
           badStartSteer  == c.orig > 0 /\ wLastDone # c.orig
           badPreSteer    == IF canSteer THEN badInTurnSteer ELSE badStartSteer
           expectedTurn   == IF wTurn > 0 THEN wTurn ELSE c.i
       IN /\ cmdQ' = Tail(cmdQ)
          /\ IF ~blocked /\ wSlot = 0 /\ (canStart \/ canSteer \/ canPromote) THEN
                /\ wPromotable' = 0 /\ wLastDone' = 0
                /\ \/ \* Eager take (Agy / Claude / normal Codex)
                      LET absorbTurn == IF canSteer /\ Weak # "steer-starts-new-turn" THEN wTurn ELSE c.i
                          eventTurn  == IF Weak = "wrong-turn-stamp" /\ canSteer THEN c.i ELSE absorbTurn
                      IN
                      /\ wTurn' = absorbTurn
                      /\ wLog' = Append(wLog, [i |-> c.i, t |-> absorbTurn])
                      /\ badSteer' = (badSteer \/ badPreSteer \/ wTurn' # expectedTurn \/ wLog'[Len(wLog')].t # expectedTurn)
                      /\ evtQ' = AppendEvts(<<[k |-> "taken", i |-> c.i, t |-> eventTurn, started |-> ~canSteer]>>)
                      /\ UNCHANGED <<hubVars, cancelTurns, rcptQ, ansPending, wInc, pendingWakeInc, wBlock, wCancelling, wSlot,
                                     blockUsed, rcptRefused, evtRefused, seenEnded, specLastEnd, specParked, badDrain>>
                   \/ \* Delayed Codex turn/start (finite bound: input 1 -> wSlot = -1): turn/started now, input_taken_id later!
                      /\ ~canSteer /\ c.i = 1
                      /\ wTurn' = c.i
                      /\ wSlot' = -1
                      /\ badSteer' = (badSteer \/ badPreSteer)
                      /\ evtQ' = AppendEvts(<<[k |-> "start", t |-> c.i]>>)
                      /\ UNCHANGED <<hubVars, cancelTurns, rcptQ, ansPending, wInc, pendingWakeInc, wBlock, wCancelling,
                                     blockUsed, wLog, rcptRefused, evtRefused, seenEnded, specLastEnd, specParked,
                                     badDrain>>
                   \/ \* Buffered Claude input (wSlot = c.i: mid-turn steer OR idle StartRun/SendTurn "queued"!)
                      /\ wSlot' = c.i
                      /\ badSteer' = (badSteer \/ badPreSteer)
                      /\ UNCHANGED <<hubVars, cancelTurns, evtQ, rcptQ, ansPending, wInc, pendingWakeInc, wTurn,
                                     wBlock, wCancelling,
                                     blockUsed, wLog, rcptRefused, evtRefused, seenEnded, specLastEnd, specParked,
                                     badDrain>>
             ELSE
                /\ rcptQ' = rcptQ \cup {[i |-> c.i, ended |-> FALSE]}
                /\ rcptRefused' = rcptRefused \cup {c.i}
                /\ UNCHANGED <<hubVars, cancelTurns, evtQ, ansPending, workerVars, blockUsed,
                               wLog, wLastDone, evtRefused, seenEnded, specLastEnd, specParked, badSteer, badDrain>>

\* Delayed Codex turn/start RPC reply emits input_taken_id (may fire before OR after ProviderEndTurn!).
WorkerEmitDelayedTake ==
    /\ wSlot = -1
    /\ wSlot' = 0
    /\ wLog' = Append(wLog, [i |-> 1, t |-> 1])
    /\ evtQ' = AppendEvts(<<[k |-> "taken", i |-> 1, t |-> 1, started |-> FALSE]>>)
    /\ UNCHANGED <<hubVars, cmdQ, cancelTurns, rcptQ, ansPending, wInc, pendingWakeInc, wTurn, wPromotable,
                   wBlock, wCancelling,
                   blockUsed, wLastDone, rcptRefused, evtRefused, seenEnded, specLastEnd, specParked,
                   badSteer, badDrain>>

\* Already-written buffered input can start even while Cancel is preparing (wCancelling = TRUE)
\* OR while unsolicited turn 5 is active (SPEC §2 ceiling #3: both deferred and folded outcomes verified!).
WorkerTakeBuffered ==
    /\ wSlot > 0 /\ ~wBlock
    /\ LET i == wSlot
           expectedTurn == IF wTurn > 0 THEN wTurn ELSE i
           fold == wTurn > 0 /\ Weak # "buffered-starts-new-turn"
           absorbTurn == IF fold THEN wTurn ELSE i
       IN /\ wSlot' = 0
          /\ wTurn' = IF Weak = "buffered-wturn-overwrite" THEN i ELSE absorbTurn
          /\ wLog' = Append(wLog, [i |-> i, t |-> absorbTurn])
          /\ badSteer' = (badSteer \/ wTurn' # expectedTurn \/ wLog'[Len(wLog')].t # expectedTurn)
          /\ evtQ' = AppendEvts(<<[k |-> "taken", i |-> i, t |-> absorbTurn, started |-> ~fold]>>)
          /\ UNCHANGED <<hubVars, cmdQ, cancelTurns, rcptQ, ansPending, wInc, pendingWakeInc, wPromotable, wBlock, wCancelling,
                         blockUsed, wLastDone, rcptRefused, evtRefused, seenEnded, specLastEnd, specParked,
                         badDrain>>

\* Standalone Claude command_lifecycle:"cancelled" during in-flight cancel (traces/claude_interrupt.jsonl:38-44):
\* may precede ProviderEndTurn("bad"), WorkerExit (<<refused, exit>>), or WorkerCancelFail!
WorkerCancelBuffered ==
    /\ wSlot > 0 /\ wCancelling /\ Weak # "drop-refused-first-cancel"
    /\ wSlot' = 0
    /\ wCancelling' = (Weak # "cancel-buf-clears-latch")
    /\ evtRefused' = evtRefused \cup {wSlot}
    /\ evtQ' = AppendEvts(<<[k |-> "refused", i |-> wSlot]>>)
    /\ UNCHANGED <<hubVars, cmdQ, cancelTurns, rcptQ, ansPending, wInc, pendingWakeInc, wTurn, wPromotable,
                   wBlock, blockUsed, wLog, wLastDone, rcptRefused, seenEnded, specLastEnd, specParked,
                   badSteer, badDrain>>

\* Bounded unsolicited Claude continuation turn (claude.go:301-306, driver_test.go:411-419):
\* starts synthetic turn 5 without consuming submitted input after turn 2 ends EITHER done
\* (wLastDone = 2) OR delivered done/bad (specLastEnd \in {2, -2} /\ evtQ[wInc] = <<>>, including while wSlot > 0!)
\* — at most once per trace across inc 0..1 with zero extra state variables!
WorkerUnsolicitedStart ==
    /\ wInc = hInc /\ ~wBlock
    /\ (wLastDone # 2 => (specLastEnd \in {2, -2} /\ evtQ[wInc] = <<>>))
    /\ wTurn' = 5 /\ wPromotable' = 0 /\ wLastDone' = 0
    /\ evtQ' = AppendEvts(<<[k |-> "start", t |-> 5]>>)
    /\ UNCHANGED <<hubVars, cmdQ, cancelTurns, rcptQ, ansPending, wInc, pendingWakeInc,
                   wBlock, wCancelling, wSlot, blockUsed,
                   wLog, rcptRefused, evtRefused, seenEnded, specLastEnd, specParked,
                   badSteer, badDrain>>

ProviderEndTurn(out) ==
    /\ wTurn > 0
    /\ wTurn' = 0
    /\ wPromotable' = IF out = "done" /\ wSlot <= 0 /\ Weak # "forget-promotable" THEN wTurn ELSE 0
    /\ wLastDone' = IF out = "done" /\ wSlot <= 0 THEN wTurn ELSE 0
    /\ wBlock' = IF out = "done" THEN wBlock ELSE FALSE
    /\ wCancelling' = FALSE
    /\ blockUsed' = FALSE
    /\ LET clearEvt == IF out = "bad" /\ wBlock /\ Weak # "bad-end-skips-block-cancel"
                       THEN <<[k |-> "block", on |-> FALSE]>> ELSE <<>>
           endEvts  == clearEvt \o <<[k |-> "end", t |-> wTurn, out |-> out]>>
       IN
       \/ \* Preserves wSlot (natural done, empty/delayed-Codex bad end, or spontaneous/delayed cleanup keeping buffered input)
          /\ (Weak = "drop-preserved-bad-end" => (out = "done" \/ wSlot <= 0))
          /\ UNCHANGED <<wSlot, evtRefused>>
          /\ evtQ' = AppendEvts(endEvts)
       \/ \* End-first cancelled buffered Claude input (post-bad-end targeted cleanup, SPEC §6.3)
          /\ out = "bad" /\ wSlot > 0 /\ Weak # "drop-end-first-cancel"
          /\ wSlot' = 0
          /\ evtRefused' = evtRefused \cup {wSlot}
          /\ evtQ' = AppendEvts(endEvts \o <<[k |-> "refused", i |-> wSlot]>>)
    /\ UNCHANGED <<hubVars, cmdQ, cancelTurns, rcptQ, ansPending, wInc, pendingWakeInc,
                   wLog, rcptRefused, seenEnded, specLastEnd, specParked, badSteer, badDrain>>

\* Worker exit (normal post-open SessionExited, OR pre-open SPAWN_FAILED without SessionExited
\* racing HubTimeoutOrFence when startup StartRun command is still unconsumed in owned).
WorkerExit ==
    /\ wInc >= 0
    /\ LET owned == {cmdQ[k].i : k \in {j \in 1..Len(cmdQ) : iInc[cmdQ[j].i] = wInc}}
           preOpen == (hPhase = "starting" \/ wInc < hInc) /\ owned # {}
       IN /\ wInc' = -1 /\ wTurn' = 0 /\ wPromotable' = 0 /\ wLastDone' = 0 /\ wBlock' = FALSE
          /\ wCancelling' = FALSE /\ wSlot' = 0 /\ blockUsed' = FALSE
          /\ cmdQ' = SelectSeq(cmdQ, LAMBDA c : iInc[c.i] # wInc)
          /\ rcptQ' = rcptQ \cup {[i |-> x, ended |-> TRUE] : x \in owned}
          /\ rcptRefused' = rcptRefused \cup owned
          /\ cancelTurns' = {}
          /\ ansPending' = IF Weak = "exit-drops-answer" THEN FALSE ELSE ansPending
          /\ \/ evtQ' = AppendEvts(<<[k |-> "exit"]>>)
             \/ (preOpen /\ UNCHANGED evtQ)
    /\ UNCHANGED <<hubVars, pendingWakeInc, wLog, evtRefused, seenEnded, specLastEnd, specParked,
                   badSteer, badDrain>>

\* ---- Hub ReportEvents Per-Run Batch Delivery (independent FIFO per inc, post-batch tryDrain) ----

DeliverBatch(inc, n) ==
    /\ evtQ' = [evtQ EXCEPT ![inc] = SubSeq(evtQ[inc], n + 1, Len(evtQ[inc]))]
    /\ LET dropRef   == Weak = "drop-evt-refusal" \/ (Weak = "drop-exit-batch-refusal" /\ evtQ[inc][n].k = "exit")
           staleDrop == inc # hInc /\ Weak # "stale-inc-event"
           s0        == [phase |-> hPhase, turn |-> hTurn,
                         promotable |-> hPromotable, specLastEnd |-> specLastEnd,
                         parked |-> hParked, specParked |-> specParked, block |-> hBlock,
                         ist |-> ist, transcript |-> transcript, drainCand |-> FALSE]
       IN \E s1 \in {IF staleDrop THEN s0 ELSE ApplyOneEvent(s0, evtQ[inc][1], dropRef)} :
       LET midDrainOk == Weak = "mid-batch-drain" /\ n > 1 /\ s1.drainCand /\ AnyQueuedS(s1.ist)
                         /\ CanAutoDispatchS(s1.phase, s1.turn, s1.block, s1.parked, s1.ist)
           midHead == CHOOSE i \in Inputs : SelectAutoHeadS(s1.ist, i)
           sAfter1 == IF midDrainOk THEN
                         [s1 EXCEPT !.ist = [s1.ist EXCEPT ![midHead] = "dispatched"]]
                      ELSE s1
       IN \E sF \in {IF n = 1 THEN s1 ELSE FoldBatch(sAfter1, evtQ[inc], 2, dropRef)} :
       LET exited   == ~staleDrop /\ evtQ[inc][n].k = "exit"
       IN
       /\ hPhase' = sF.phase /\ hInc' = (IF exited THEN hInc + 1 ELSE hInc) /\ hTurn' = sF.turn
       /\ hPromotable' = IF sF.phase = "closing" THEN 0 ELSE sF.promotable
       /\ specLastEnd' = IF sF.phase = "closing" THEN (IF sF.specLastEnd \in {2, -2} THEN 2 ELSE 0) ELSE sF.specLastEnd
       /\ hParked' = (sF.phase # "closing" /\ sF.parked) /\ specParked' = (sF.phase # "closing" /\ sF.specParked)
       /\ hBlock' = sF.block
       /\ ansPending' = (ansPending /\ (sF.block >= 0 \/ Weak = "bad-end-keeps-ans-pending"))
       /\ transcript' = sF.transcript /\ cleanExit' = (cleanExit \/ exited)
       /\ seenEnded' = (~exited /\ seenEnded)
       /\ cancelTurns' = IF exited THEN {} ELSE cancelTurns
       /\ IF midDrainOk THEN
             /\ ist' = sF.ist
             /\ iInc' = [iInc EXCEPT ![midHead] = hInc]
             /\ dispatchSeq' = [dispatchSeq EXCEPT ![midHead] = NextDispatch]
             /\ cmdQ' = Append(cmdQ, [i |-> midHead, target |-> 0, orig |-> 0])
             /\ UNCHANGED badDrain
          ELSE IF exited THEN
             /\ ist' = sF.ist
             /\ dispatchSeq' = [i \in Inputs |-> 0]
             /\ UNCHANGED <<iInc, cmdQ, badDrain>>
          ELSE
             AtomicTryDrain(sF.ist, ~sF.drainCand \/ Weak = "skip-event-drain")
       /\ UNCHANGED <<rcptQ, workerVars, blockUsed, wLog, wLastDone, rcptRefused, evtRefused, badSteer>>

DoneStutter ==
    /\ hPhase = "exited" /\ wInc = -1 /\ pendingWakeInc = -1 /\ cmdQ = <<>>
    /\ (\A inc \in 0..MaxWakeInc : evtQ[inc] = <<>>) /\ rcptQ = {}
    /\ (hInc > MaxWakeInc \/ (\A i \in Inputs : ist[i] \notin {"none", "queued"}))
    /\ UNCHANGED vars

NextStep(tag) ==
    CASE tag = "steer" -> \E t \in 0..5 : SubmitSteer(t)
      [] tag = "queue" -> (Weak # "drop-submit-queue" /\ SubmitQueue)
      [] OTHER ->
          (\/ HubCancelTurn
           \/ \E t \in cancelTurns : (Weak = "next-cancel-blocked-by-delay" => wSlot >= 0) /\ WorkerRecvCancel(t)
           \/ (~(Len(cmdQ) > 0 /\ Head(cmdQ).target > 0 /\ Head(cmdQ).target = wPromotable /\ Weak = "next-worker-no-promote") /\ WorkerRecvCmd)
           \/ \E i \in Inputs : ManualDrain(i)
           \/ \E i \in Inputs : Withdraw(i)
           \/ (Weak # "drop-delayed-take" /\ WorkerEmitDelayedTake)
           \/ (Weak # "drop-buffered-take" /\ WorkerTakeBuffered)
           \/ WorkerCancelBuffered
           \/ WorkerResolveBlock \/ WorkerAnswerBlock \/ (Weak # "drop-answer-settlement" /\ HubSettleAnswer)
           \/ HubActivate \/ HubTimeoutOrFence \/ HubCloseSession
           \/ HubCrashRecover \/ DoneStutter
           \/ WorkerSpawnWake \/ WorkerDropWake \/ WorkerRefuseDead \/ WorkerOpenBlock
           \/ WorkerCancelFail \/ WorkerUnsolicitedStart \/ WorkerExit
           \/ \E inc \in {j \in 0..MaxWakeInc : Len(evtQ[j]) > 0} : \E n \in {1, Len(evtQ[inc])} : DeliverBatch(inc, n)
           \/ \E r \in rcptQ : DeliverReceipt(r)
           \/ \E out \in Outcomes : ProviderEndTurn(out)
           \/ \E i \in Inputs : HubLoseReceipt(i) \/ ReplayUnknown(i))

Next == \E tag \in {"other", "steer", "queue"} : NextStep(tag)

Spec == Init /\ [][Next]_vars

\* ---- Closed Axiom Invariants (I1–I7, non-circular, zero Weak / IsIdle inside any invariant!) ----
TranscriptIsTaken ==
    /\ \A i \in Inputs : InTranscript(i) <=> (ist[i] = "taken")
    /\ IsSubseq(transcript, wLog)
AtMostOnceTake == \A i \in Inputs : TakeCount(i) <= 1
WithdrawDisjoint ==
    \A i \in Inputs : ist[i] = "withdrawn" =>
        (/\ ~InCmdQ(i) /\ wSlot # i /\ wSlot # -i /\ TakeCount(i) = 0)
WithdrawHonored ==
    /\ \A i \in Inputs : ist[i] = "queued" =>
           ENABLED (Next /\ ist' = [ist EXCEPT ![i] = "withdrawn"] /\ cmdQ' = cmdQ)
    /\ AnyQueued =>
           /\ (hPhase # "exited" /\ Len(evtQ[hInc]) > 0 /\ evtQ[hInc][Len(evtQ[hInc])].k = "exit") =>
                  ENABLED (Next /\ hInc' = hInc + 1 /\ hPhase' = "exited"
                           /\ evtQ' = [evtQ EXCEPT ![hInc] = <<>>]
                           /\ \A i \in Inputs : ist[i] = "queued" => ist'[i] = "queued")
           /\ (hPhase = "starting" \/ (wInc = -1 /\ pendingWakeInc = -1 /\ hPhase # "exited")) =>
                  ENABLED (Next /\ hInc' = hInc + 1 /\ hPhase' = "exited"
                           /\ evtQ' = CollapseStale
                           /\ \A i \in Inputs : ist[i] = "queued" => ist'[i] = "queued")
           /\ hPhase \in {"starting", "active"} =>
                  ENABLED (Next /\ hPhase' = "closing" /\ hInc' = hInc
                           /\ \A i \in Inputs : ist[i] = "queued" => ist'[i] = "queued")
           /\ (hPhase = "active" /\ Len(cmdQ) > 0) =>
                  \A k \in 0..(Len(cmdQ) - 1) :
                      ENABLED (Next /\ hPhase' = "active" /\ cmdQ' = SubSeq(cmdQ, 1, k)
                               /\ wLog' = wLog /\ evtQ' = evtQ /\ rcptQ' = rcptQ /\ wSlot' = wSlot
                               /\ \A i \in Inputs : ist[i] = "queued" => ist'[i] = "queued")
AtMostOneDispatched == Cardinality({i \in Inputs : ist[i] = "dispatched"}) <= 1
NoSteerAfterBadEnd == ~badSteer
NaturalPromotionHonored ==
    /\ (NextAdmit \in Inputs /\ ~AnyDispatched /\ hBlock = -1 /\ hPhase = "active") =>
           \A wanted \in (IF hTurn > 0 THEN {hTurn}
                          ELSE IF specLastEnd > 0 THEN {0, specLastEnd} ELSE {0}) :
               ENABLED (NextStep("steer") /\ ist'[NextAdmit] = "dispatched" /\ Len(cmdQ') = Len(cmdQ) + 1
                        /\ cmdQ'[Len(cmdQ')].orig = wanted /\ cmdQ'[Len(cmdQ')].target = wanted)
    /\ (NextAdmit \in Inputs /\ hPhase = "active") =>
           IF hTurn = 0 /\ hBlock = -1 /\ ~specParked /\ ~AnyDispatched /\ ~SpecUnresolvedUnknown THEN
              ENABLED (NextStep("queue") /\ ist' = [ist EXCEPT ![NextAdmit] = "dispatched"]
                       /\ Len(cmdQ') = Len(cmdQ) + 1 /\ cmdQ'[Len(cmdQ')] = [i |-> NextAdmit, target |-> 0, orig |-> 0])
           ELSE
              ENABLED (NextStep("queue") /\ ist' = [ist EXCEPT ![NextAdmit] = "queued"] /\ cmdQ' = cmdQ)
    /\ (Len(cmdQ) > 0 /\ iInc[Head(cmdQ).i] = wInc /\ wSlot = 0 /\ ~wBlock
        /\ (\/ (wTurn > 0 /\ ~wCancelling /\ Head(cmdQ).orig = wTurn)
            \/ (wTurn = 0 /\ Head(cmdQ).orig \in {0, wLastDone}))) =>
           ENABLED (Next /\ Len(cmdQ') = Len(cmdQ) - 1
                    /\ (\/ wSlot' = Head(cmdQ).i
                        \/ (wTurn > 0 /\ Len(wLog') = Len(wLog) + 1 /\ wLog'[Len(wLog')].t = wTurn /\ wTurn' = wTurn)
                        \/ (wTurn = 0 /\ wTurn' = Head(cmdQ).i)))
    /\ (wSlot = -1 \/ (wSlot > 0 /\ ~wBlock)) =>
           LET si == IF wSlot = -1 THEN 1 ELSE wSlot
               st == IF wTurn > 0 THEN wTurn ELSE si
           IN ENABLED (Next /\ wSlot' = 0 /\ wLog' = Append(wLog, [i |-> si, t |-> st]))
    /\ hPhase = "starting" =>
           ((\E i \in Inputs : iInc[i] = hInc /\ (TakeCount(i) = 1 \/ wSlot = i))
            <=> ENABLED (Next /\ hPhase' = "active" /\ hInc' = hInc))
NoStrandedQueue ==
    (hPhase = "active" /\ hTurn = 0 /\ hBlock = -1 /\ ~specParked
     /\ ~AnyDispatched /\ ~SpecUnresolvedUnknown)
        => ~AnyQueued
ManualDrainHonored ==
    (((hPhase = "active" /\ hTurn = 0 /\ hBlock = -1) \/ (hPhase = "exited" /\ hInc <= MaxWakeInc))
     /\ ~AnyDispatched /\ AnyQueued) =>
        LET head == CHOOSE i \in Inputs : IsMinQueuedS(ist, i) IN
        ENABLED (Next /\ ist'[head] = "dispatched" /\ Len(cmdQ') = Len(cmdQ) + 1
                 /\ cmdQ'[Len(cmdQ')] = [i |-> head, target |-> 0, orig |-> 0]
                 /\ (hPhase = "exited" => hPhase' = "starting"))
NoDispatchWhileBlocked ==
    /\ (hBlock >= 0 \/ (hInc <= MaxWakeInc /\ \E k \in 1..Len(evtQ[hInc]) : evtQ[hInc][k].k = "block" /\ evtQ[hInc][k].on)) =>
           ~ENABLED (Next /\ hBlock' >= 0 /\ Len(cmdQ') > Len(cmdQ))
    /\ (wBlock /\ wSlot = 0) =>
           ~ENABLED (Next /\ (wLog' # wLog \/ wSlot' # 0))
NoDrainAfterBadEnd ==
    /\ ~badDrain
    /\ (hPhase = "active" /\ hTurn = 0) => (hParked = specParked)
FifoQueueOrder ==
    /\ \A i \in Inputs :
           (ist[i] = "queued" /\ \E j \in Inputs : ist[j] = "queued" /\ j < i) =>
               ~ENABLED (Next /\ ist'[i] = "dispatched")
    /\ (NextAdmit \in Inputs /\ AnyQueued) =>
           ~ENABLED (NextStep("queue") /\ ist'[NextAdmit] = "dispatched")
ClosePreservesTaken ==
    cleanExit => \A i \in Inputs : (TakeCount(i) > 0 /\ iInc[i] = hInc - 1) => InTranscript(i)
IncarnationFenced ==
    /\ \A j \in 0..MaxWakeInc :
           (j < hInc /\ evtQ[j] # <<>>) =>
               ~ENABLED (Next /\ evtQ'[j] = <<>> /\ hubVars' # hubVars)
    /\ wInc <= hInc
    /\ hPhase = "exited" => wInc < hInc
ProvenRefusalPersists ==
    /\ \A i \in rcptRefused : (~InRcptQ(i)) => (ist[i] = "refused")
    /\ \A i \in evtRefused : ((iInc[i] = hInc \/ (cleanExit /\ iInc[i] = hInc - 1)) /\ ~InEvtRefused(i)) => (ist[i] = "refused")
NoWedgedDispatch ==
    \A i \in Inputs : ist[i] = "dispatched" =>
        (\/ InCmdQ(i) \/ wSlot = i \/ wSlot = -i \/ InRcptQ(i)
         \/ (\E k \in 1..Len(evtQ[iInc[i]]) :
              evtQ[iInc[i]][k].k = "exit" \/ (evtQ[iInc[i]][k].k \in {"taken", "refused"} /\ evtQ[iInc[i]][k].i = i)))
HubTurnSynced ==
    (wInc = hInc /\ evtQ[hInc] = <<>>) =>
        /\ hTurn = wTurn
        /\ (hPhase \in {"starting", "active"} /\ ~ansPending) => ((hBlock >= 0) = wBlock)
CancelUnblocked ==
    /\ (hPhase \in {"starting", "active"} /\ hTurn > 0 /\ hTurn \notin cancelTurns) =>
           ENABLED (Next /\ cancelTurns' = cancelTurns \cup {hTurn} /\ ist' = ist)
    /\ \A t \in cancelTurns : wInc = hInc =>
           ENABLED (Next /\ cancelTurns' = cancelTurns \ {t}
                    /\ wCancelling' = (wCancelling \/ wTurn = t)
                    /\ hInc' = hInc /\ wInc' = wInc /\ ist' = ist)
    /\ wBlock =>
           ENABLED (Next /\ ~wBlock' /\ wInc' = wInc /\ wTurn' = wTurn /\ wSlot' = wSlot
                    /\ cancelTurns' = cancelTurns /\ wCancelling' = wCancelling
                    /\ (wInc = hInc => evtQ' = [evtQ EXCEPT ![wInc] = Append(evtQ[wInc], [k |-> "block", on |-> FALSE])]))
    /\ (wBlock /\ hBlock >= 0 /\ wInc = hInc /\ hPhase \in {"starting", "active"}
        /\ ~(\E k \in 1..Len(evtQ[wInc]) : evtQ[wInc][k].k = "block")) =>
           ENABLED (Next /\ ~wBlock' /\ ansPending' /\ wInc' = wInc /\ wTurn' = wTurn /\ wSlot' = wSlot
                    /\ evtQ' = evtQ /\ cancelTurns' = cancelTurns /\ wCancelling' = wCancelling)
    /\ ansPending =>
           ENABLED (Next /\ ~ansPending' /\ hBlock' = -1 /\ evtQ' = evtQ
                    /\ cancelTurns' = cancelTurns /\ wCancelling' = wCancelling
                    /\ hPhase' = hPhase /\ hInc' = hInc /\ wInc' = wInc
                    /\ \A i \in Inputs : ist[i] = "queued" => ist'[i] \in {"queued", "dispatched"})
    /\ (~wBlock /\ hBlock >= 0 /\ wInc = hInc /\ hPhase \in {"starting", "active"} /\ ~ansPending) =>
           ENABLED (Next /\ ansPending' /\ ~wBlock' /\ hBlock' = hBlock /\ evtQ' = evtQ
                    /\ cancelTurns' = cancelTurns /\ wCancelling' = wCancelling
                    /\ hPhase' = hPhase /\ hInc' = hInc /\ wInc' = wInc)
    /\ (ansPending /\ wInc >= 0) =>
           ENABLED (Next /\ wInc' = -1 /\ ansPending' /\ hInc' = hInc)
    /\ (wTurn > 0 /\ wInc = hInc) =>
           LET clearEvt == IF wBlock THEN <<[k |-> "block", on |-> FALSE]>> ELSE <<>>
               endEvts  == clearEvt \o <<[k |-> "end", t |-> wTurn, out |-> "bad"]>>
           IN
           /\ (wBlock \/ wSlot > 0) =>
                  ENABLED (Next /\ ~wBlock' /\ wTurn' = 0 /\ wSlot' = wSlot /\ hInc' = hInc
                           /\ evtQ' = [evtQ EXCEPT ![wInc] = evtQ[wInc] \o endEvts])
           /\ (wSlot > 0) =>
                  ENABLED (Next /\ ~wBlock' /\ wTurn' = 0 /\ wSlot' = 0 /\ hInc' = hInc
                           /\ evtQ' = [evtQ EXCEPT ![wInc] = evtQ[wInc] \o endEvts \o <<[k |-> "refused", i |-> wSlot]>>])
    /\ (wSlot > 0 /\ wCancelling /\ wInc = hInc) =>
           ENABLED (Next /\ wSlot' = 0 /\ hInc' = hInc /\ wTurn' = wTurn
                    /\ wCancelling' /\ cancelTurns' = cancelTurns
                    /\ evtQ' = [evtQ EXCEPT ![wInc] = Append(evtQ[wInc], [k |-> "refused", i |-> wSlot])])
    /\ (hBlock >= 0 /\ Len(evtQ[hInc]) > 0) =>
           \A n \in {1, Len(evtQ[hInc])} :
               (\A k \in 1..n : evtQ[hInc][k].k \notin {"exit", "block"}) =>
                   LET firstEndOut == IF \E j \in 1..n : evtQ[hInc][j].k = "end"
                                      THEN evtQ[hInc][CHOOSE j \in 1..n : evtQ[hInc][j].k = "end" /\ \A m \in 1..(j - 1) : evtQ[hInc][m].k # "end"].out
                                      ELSE "none"
                       wantBlock == IF hBlock = 0 THEN 0
                                    ELSE CASE firstEndOut = "bad" -> -1
                                           [] firstEndOut = "done" -> 0
                                           [] OTHER -> 1
                   IN ENABLED (Next /\ evtQ' = [evtQ EXCEPT ![hInc] = SubSeq(evtQ[hInc], n + 1, Len(evtQ[hInc]))]
                               /\ hBlock' = wantBlock
                               /\ ansPending' = (ansPending /\ wantBlock >= 0)
                               /\ hInc' = hInc)
=============================================================================
