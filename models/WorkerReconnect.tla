--------------------------- MODULE WorkerReconnect ---------------------------
EXTENDS Naturals
CONSTANT Weak
Sessions == {"parent", "child"}
Processes == Sessions \cup {"orphan"}
Boots == {1, 2}
OpenPhases == {"starting", "active"}
Terminal == {"ended", "failed"}

VARIABLES link, boot, streamBoot, ownerBoot, phase, live, tombstones,
          everStopped, cleanup, startInFlight, spawnChecked, treeClosed
vars == <<link, boot, streamBoot, ownerBoot, phase, live, tombstones,
          everStopped, cleanup, startInFlight, spawnChecked, treeClosed>>
AllLive == live[1] \cup live[2]
Closing == {s \in Sessions : phase[s] = "closing"}

\* One host. Boot 1 holds parent + unreserved orphan (same native thread as child).
\* Boot 2 starts with empty live[2] and cannot see boot 1 survivors unless reaped.
Init ==
    /\ link = "down" /\ boot = 1 /\ streamBoot = 1
    /\ ownerBoot = [s \in Sessions |-> IF s = "parent" THEN 1 ELSE 0]
    /\ phase = [s \in Sessions |-> IF s = "parent" THEN "active" ELSE "absent"]
    /\ live = [b \in Boots |-> IF b = 1 THEN {"parent", "orphan"} ELSE {}]
    /\ tombstones = {} /\ everStopped = {} /\ cleanup = {}
    /\ startInFlight = FALSE /\ spawnChecked = FALSE /\ treeClosed = FALSE

\* Fresh worker boot reaps prior worker pgid via host lockfile BEFORE connecting.
Connect(b) ==
    /\ (link = "down" \/ b # streamBoot)
    /\ (b >= boot \/ Weak = "stale-boot")
    /\ boot' = IF b > boot THEN b ELSE boot
    /\ streamBoot' = b /\ link' = "inventory"
    /\ startInFlight' = FALSE /\ cleanup' = {}
    /\ live' = IF b > boot /\ Weak # "skip-reap" THEN [k \in Boots |-> IF k < b THEN {} ELSE live[k]] ELSE live
    /\ tombstones' = IF b > boot THEN {} ELSE tombstones
    /\ UNCHANGED <<ownerBoot, phase, everStopped, spawnChecked, treeClosed>>

Drop ==
    /\ link # "down" /\ link' = "down" /\ startInFlight' = FALSE /\ cleanup' = {}
    /\ UNCHANGED <<boot, streamBoot, ownerBoot, phase, live, tombstones, everStopped, spawnChecked, treeClosed>>

\* Reconcile only sees the currently connected worker's own process table (live[streamBoot]).
Reconcile ==
    /\ link = "inventory" /\ link' = "ready"
    /\ LET inv == live[streamBoot] IN
       /\ cleanup' = inv \cap ({"orphan"} \cup Closing \cup {s \in Sessions : phase[s] \in Terminal})
       /\ phase' = [s \in Sessions |->
             IF s \in inv THEN phase[s]
             ELSE CASE phase[s] = "closing" -> "ended"
                    [] phase[s] \in OpenPhases -> "failed"
                    [] OTHER -> phase[s]]
    /\ UNCHANGED <<boot, streamBoot, ownerBoot, live, tombstones, everStopped, startInFlight, spawnChecked, treeClosed>>

Stop(s) ==
    /\ link = "ready" /\ s \in cleanup \cup Closing /\ s \notin tombstones
    /\ tombstones' = tombstones \cup {s} /\ everStopped' = everStopped \cup {s}
    /\ live' = [live EXCEPT ![streamBoot] = @ \ {s}]
    /\ cleanup' = cleanup \ {s}
    /\ UNCHANGED <<link, boot, streamBoot, ownerBoot, phase, startInFlight, spawnChecked, treeClosed>>

ConfirmStop(s) ==
    /\ link # "down" /\ s \in tombstones /\ phase[s] = "closing"
    /\ phase' = [phase EXCEPT ![s] = "ended"]
    /\ UNCHANGED <<link, boot, streamBoot, ownerBoot, live, tombstones, everStopped, cleanup, startInFlight, spawnChecked, treeClosed>>

CheckSpawn ==
    /\ ~treeClosed /\ phase["parent"] \in {"active", "failed"} /\ phase["child"] = "absent" /\ ~spawnChecked
    /\ spawnChecked' = TRUE
    /\ UNCHANGED <<link, boot, streamBoot, ownerBoot, phase, live, tombstones, everStopped, cleanup, startInFlight, treeClosed>>

\* Hub enforces reconcile-before-start (cleanup = {}) BEFORE sending StartRunCommand.
Spawn ==
    /\ spawnChecked /\ phase["child"] = "absent"
    /\ (~treeClosed \/ Weak = "split-close")
    /\ link # "down" /\ ((link = "ready" /\ cleanup = {}) \/ Weak = "skip-reconcile")
    /\ phase' = [phase EXCEPT !["child"] = "starting"]
    /\ ownerBoot' = [ownerBoot EXCEPT !["child"] = streamBoot]
    /\ startInFlight' = TRUE /\ spawnChecked' = FALSE
    /\ UNCHANGED <<link, boot, streamBoot, live, tombstones, everStopped, cleanup, treeClosed>>

ReceiveStart ==
    /\ startInFlight /\ startInFlight' = FALSE
    /\ live' = IF "child" \notin tombstones \/ Weak = "forget-tombstone"
               THEN [live EXCEPT ![streamBoot] = @ \cup {"child"}] ELSE live
    /\ UNCHANGED <<link, boot, streamBoot, ownerBoot, phase, tombstones, everStopped, cleanup, spawnChecked, treeClosed>>

CloseTree ==
    /\ phase["parent"] = "active" /\ treeClosed' = TRUE
    /\ phase' = [s \in Sessions |-> IF phase[s] \in OpenPhases THEN "closing" ELSE phase[s]]
    /\ UNCHANGED <<link, boot, streamBoot, ownerBoot, live, tombstones, everStopped, cleanup, startInFlight, spawnChecked>>

Report(b, s) ==
    /\ link # "down" /\ (b = boot \/ (Weak = "stale-boot" /\ b < boot))
    /\ s \in live[b] \cup tombstones
    /\ phase' = IF phase[s] = "starting" THEN [phase EXCEPT ![s] = "active"] ELSE phase
    /\ UNCHANGED <<link, boot, streamBoot, ownerBoot, live, tombstones, everStopped, cleanup, startInFlight, spawnChecked, treeClosed>>

Exit(b, s) ==
    /\ s \in live[b] /\ live' = [live EXCEPT ![b] = @ \ {s}]
    /\ UNCHANGED <<link, boot, streamBoot, ownerBoot, phase, tombstones, everStopped, cleanup, startInFlight, spawnChecked, treeClosed>>

Next ==
    \/ Drop \/ Reconcile \/ CheckSpawn \/ Spawn \/ ReceiveStart \/ CloseTree
    \/ \E b \in Boots : Connect(b) \/ (\E s \in Sessions : Report(b, s)) \/ (\E p \in Processes : Exit(b, p))
    \/ \E p \in Processes : Stop(p)
    \/ \E s \in Sessions : ConfirmStop(s)

Spec == Init /\ [][Next]_vars /\ WF_vars(Reconcile)
        /\ (\A p \in Processes : WF_vars(Stop(p)))
        /\ (\A s \in Sessions : WF_vars(ConfirmStop(s)))

CurrentWorkerOnly == link # "down" => streamBoot = boot
NoDualNativeWriter == ~({"orphan", "child"} \subseteq AllLive)
NoZombieAfterStop == everStopped \cap AllLive = {}
NoChildSpawnUnderClosingParent == treeClosed => phase["child"] \notin OpenPhases
MonotonicTerminalPhase == [][\A s \in Sessions :
    /\ (phase[s] \in Terminal => phase'[s] = phase[s])
    /\ (phase[s] = "closing" => phase'[s] \in Terminal \cup {"closing"})]_vars
SubtreeEventuallyStopped == (<>[](link # "down")) =>
    (treeClosed ~> ((AllLive \cap Sessions = {}) /\ (\A s \in Sessions : phase[s] \notin OpenPhases \cup {"closing"})))
=============================================================================
