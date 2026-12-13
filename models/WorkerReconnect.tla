--------------------------- MODULE WorkerReconnect ---------------------------
EXTENDS Naturals
CONSTANT Weak
Sessions == {"parent", "child"}
Processes == Sessions \cup {"orphan"}
Boots == {1, 2}
OpenPhases == {"starting", "active"}
Terminal == {"ended", "failed"}

VARIABLES childOfParent, link, boot, streamBoot, phase, live, tombstones,
          everStopped, cleanup, startInFlight, spawnChecked, treeClosed
vars == <<childOfParent, link, boot, streamBoot, phase, live, tombstones,
          everStopped, cleanup, startInFlight, spawnChecked, treeClosed>>
AllLive == live[1] \cup live[2]
Closing == {s \in Sessions : phase[s] = "closing"}

\* One host. Boot 1 holds parent + unreserved orphan (same native thread as child).
\* Boot 2 starts with empty live[2] and cannot see boot 1 survivors unless reaped.
Init ==
    /\ childOfParent \in BOOLEAN
    /\ link = "down" /\ boot = 1 /\ streamBoot = 1
    /\ \E p \in OpenPhases : phase = [s \in Sessions |-> IF s = "parent" THEN p ELSE "absent"]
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
    /\ UNCHANGED <<childOfParent, phase, everStopped, spawnChecked, treeClosed>>

Drop ==
    /\ link # "down" /\ link' = "down" /\ startInFlight' = FALSE /\ cleanup' = {}
    /\ UNCHANGED <<childOfParent, boot, streamBoot, phase, live, tombstones, everStopped, spawnChecked, treeClosed>>

\* Reconcile only sees the currently connected worker's own process table (live[streamBoot]).
Reconcile ==
    /\ link = "inventory" /\ link' = "ready"
    \* A provider still inside Start or Resume owns a potential writer but has
    \* no live process to advertise yet. The worker cancels omitted opens.
    /\ \E inv \in {live[streamBoot], live[streamBoot] \ {"orphan"}} :
       /\ cleanup' = (inv \cap ({"orphan"} \cup Closing \cup {s \in Sessions : phase[s] \in Terminal \cup {"starting"}}))
                    \cup (IF Weak = "forget-opening" THEN {} ELSE live[streamBoot] \ inv)
       /\ phase' = [s \in Sessions |-> IF (s \notin inv /\ phase[s] \in OpenPhases \cup {"closing"})
                                          \/ (phase[s] = "starting" /\ Weak # "revive-start")
                                      THEN "failed" ELSE phase[s]]
    /\ UNCHANGED <<childOfParent, boot, streamBoot, live, tombstones, everStopped, startInFlight, spawnChecked, treeClosed>>

Stop(s) ==
    /\ link = "ready" /\ s \in cleanup \cup Closing /\ s \notin tombstones
    /\ tombstones' = tombstones \cup {s} /\ everStopped' = everStopped \cup {s}
    /\ live' = [live EXCEPT ![streamBoot] = @ \ {s}]
    /\ cleanup' = cleanup \ {s}
    /\ UNCHANGED <<childOfParent, link, boot, streamBoot, phase, startInFlight, spawnChecked, treeClosed>>

ConfirmStop(s) ==
    /\ link # "down" /\ s \in tombstones /\ phase[s] = "closing"
    /\ phase' = [phase EXCEPT ![s] = "ended"]
    /\ UNCHANGED <<childOfParent, link, boot, streamBoot, live, tombstones, everStopped, cleanup, startInFlight, spawnChecked, treeClosed>>

CheckSpawn ==
    /\ (~childOfParent \/ phase["parent"] = "active")
    /\ phase["child"] = "absent" /\ ~spawnChecked
    /\ spawnChecked' = TRUE
    /\ UNCHANGED <<childOfParent, link, boot, streamBoot, phase, live, tombstones, everStopped, cleanup, startInFlight, treeClosed>>

\* The hub queues orphan stops before starts, but can accept a spawn during cleanup.
Spawn ==
    /\ spawnChecked /\ phase["child"] = "absent"
    /\ (~childOfParent \/ phase["parent"] = "active" \/ Weak = "split-close")
    /\ link = "ready"
    /\ phase' = [phase EXCEPT !["child"] = "starting"]
    /\ startInFlight' = TRUE /\ spawnChecked' = FALSE
    /\ UNCHANGED <<childOfParent, link, boot, streamBoot, live, tombstones, everStopped, cleanup, treeClosed>>

\* The worker waits for each earlier stop to finish before opening the provider.
ReceiveStart ==
    /\ (cleanup = {} \/ Weak = "skip-stop-wait")
    /\ startInFlight /\ startInFlight' = FALSE
    /\ live' = IF "child" \notin tombstones \/ Weak = "forget-tombstone"
               THEN [live EXCEPT ![streamBoot] = @ \cup {"child"}] ELSE live
    /\ UNCHANGED <<childOfParent, link, boot, streamBoot, phase, tombstones, everStopped, cleanup, spawnChecked, treeClosed>>

CloseTree ==
    /\ phase["parent"] \in OpenPhases /\ (Weak # "active-only-close" \/ phase["parent"] = "active")
    /\ treeClosed' = TRUE
    /\ phase' = [s \in Sessions |-> IF phase[s] \in OpenPhases /\ (s = "parent" \/ childOfParent) THEN "closing" ELSE phase[s]]
    /\ UNCHANGED <<childOfParent, link, boot, streamBoot, live, tombstones, everStopped, cleanup, startInFlight, spawnChecked>>

Report(b, s) ==
    /\ link # "down" /\ (b = boot \/ (Weak = "stale-boot" /\ b < boot))
    /\ s \in live[b] \cup tombstones
    /\ phase' = IF phase[s] = "starting" THEN [phase EXCEPT ![s] = "active"] ELSE phase
    /\ UNCHANGED <<childOfParent, link, boot, streamBoot, live, tombstones, everStopped, cleanup, startInFlight, spawnChecked, treeClosed>>

Exit(b, s) ==
    /\ s \in live[b] /\ live' = [live EXCEPT ![b] = @ \ {s}]
    /\ UNCHANGED <<childOfParent, link, boot, streamBoot, phase, tombstones, everStopped, cleanup, startInFlight, spawnChecked, treeClosed>>

Next ==
    \/ Drop \/ Reconcile \/ CheckSpawn \/ Spawn \/ ReceiveStart \/ CloseTree
    \/ \E b \in Boots : Connect(b) \/ (\E s \in Sessions : Report(b, s)) \/ (\E p \in Processes : Exit(b, p))
    \/ \E p \in Processes : Stop(p)
    \/ \E s \in Sessions : ConfirmStop(s)

Spec == Init /\ [][Next]_vars /\ WF_vars(Reconcile)
        /\ (\A p \in Processes : WF_vars(Stop(p)))
        /\ (\A s \in Sessions : WF_vars(ConfirmStop(s)))

StartingCanClose == link # "down" /\ phase["parent"] = "starting" => ENABLED CloseTree
ReconciledStartFailed == link = "ready" => phase["parent"] # "starting"
CurrentWorkerOnly == link # "down" => streamBoot = boot
NoDualNativeWriter == ~({"orphan", "child"} \subseteq AllLive)
NoZombieAfterStop == everStopped \cap AllLive = {}
NoChildSpawnUnderClosingParent == treeClosed /\ childOfParent => phase["child"] \notin OpenPhases
MonotonicTerminalPhase == [][\A s \in Sessions :
    /\ (phase[s] \in Terminal => phase'[s] = phase[s])
    /\ (phase[s] = "closing" => phase'[s] \in Terminal \cup {"closing"})]_vars
SubtreeEventuallyStopped == (<>[](link # "down")) =>
    (treeClosed ~> (\A s \in Sessions : (s = "parent" \/ childOfParent) => (s \notin AllLive /\ phase[s] \notin OpenPhases \cup {"closing"})))
=============================================================================
