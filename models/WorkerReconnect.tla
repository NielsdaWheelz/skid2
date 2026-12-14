--------------------------- MODULE WorkerReconnect ---------------------------
EXTENDS Naturals, Sequences, FiniteSets
CONSTANT Weak
Sessions == {"parent", "child"}
OpenPhases == {"starting", "active"}
Running == OpenPhases \cup {"closing"}
Terminal == {"ended", "failed"}
Parent == <<"parent", 0>>
Orphan == <<"orphan", 0>>
Child(n) == <<"child", n>>
Runs == {Parent, Orphan} \cup {Child(n) : n \in 0..2}

\* One host, two worker boots. Assume the child has a native id for each wake.
\* Its three incarnations rename zero and successive session_exited seqs in order.
\* runs and draining partition unfinished runs by cancellation. Only the child
\* can wait to open. stops records possible late acks and never blocks a start.
VARIABLES childOfParent, spawnChecked, phase, incarnation, link, boot, streamBoot,
          queue, delayed, runs, draining, writers, stops, latest, wait, stale
tree == <<childOfParent, spawnChecked>>
ledger == <<phase, incarnation>>
host == <<link, boot, streamBoot>>
worker == <<runs, draining, writers, stops, latest, wait>>
vars == <<tree, ledger, host, queue, delayed, worker, stale>>

Current(s) == <<s, incarnation[s]>>
Finish(ids, result) ==
    /\ phase' = [s \in Sessions |-> IF s \in ids THEN result ELSE phase[s]]
    /\ incarnation' = [s \in Sessions |-> IF s \in ids THEN incarnation[s] + 1 ELSE incarnation[s]]

\* The orphan represents an earlier writer of the same native thread as child.
Init ==
    /\ childOfParent \in BOOLEAN /\ spawnChecked = FALSE
    /\ \E p \in OpenPhases : phase = [s \in Sessions |-> IF s = "parent" THEN p ELSE "absent"]
    /\ incarnation = [s \in Sessions |-> 0]
    /\ link = "down" /\ boot = 1 /\ streamBoot = 1
    /\ queue = <<>> /\ delayed = <<>>
    /\ runs = {Parent, Orphan} /\ writers = runs /\ draining = {}
    /\ stops = {} /\ latest = Child(0) /\ wait = {} /\ stale = FALSE

Connect(b) ==
    /\ (link = "down" \/ b # streamBoot) /\ (b >= boot \/ Weak = "stale-boot")
    /\ boot' = IF b > boot THEN b ELSE boot
    /\ streamBoot' = b /\ link' = "inventory"
    /\ queue' = <<>> /\ delayed' = <<>>
    \* A fresh worker reaps journaled process groups before connecting.
    /\ IF b > boot THEN
          /\ runs' = {} /\ draining' = {} /\ stops' = {} /\ latest' = Child(0) /\ wait' = {}
          /\ writers' = IF Weak = "skip-reap" THEN writers ELSE {}
       ELSE UNCHANGED worker
    /\ UNCHANGED <<tree, ledger, stale>>

Drop ==
    /\ link # "down" /\ link' = "down" /\ queue' = <<>> /\ delayed' = <<>>
    /\ UNCHANGED <<tree, ledger, boot, streamBoot, worker, stale>>

StopBatch(tags) ==
    LET cmd(s) == LET rs == {r \in tags : r[1] = s}
                  IN IF rs = {} THEN <<>>
                     ELSE <<<<"stop", CHOOSE r \in rs : \A t \in rs : t[2] <= r[2]>>>>
    IN cmd("orphan") \o cmd("parent") \o cmd("child")

Reconcile ==
    /\ link = "inventory" /\ link' = "ready"
    \* An opening provider can own a writer before publishing a handle.
    /\ \E inv \in SUBSET (runs \cap writers) :
       LET failed == {s \in Sessions : phase[s] \in Running /\
                         (Current(s) \notin inv \/ (phase[s] = "starting" /\ Weak # "revive-start"))}
           keep == {Current(s) : s \in {t \in Sessions : phase[t] = "active"}}
           cancel == IF Weak = "forget-opening" THEN {} ELSE runs \ inv
       IN /\ Finish(failed, "failed")
          /\ queue' = StopBatch(inv \ keep)
          /\ runs' = runs \ cancel /\ draining' = draining \cup cancel
    /\ UNCHANGED <<tree, boot, streamBoot, delayed, writers, stops, latest, wait, stale>>

CheckSpawn ==
    /\ (~childOfParent \/ phase["parent"] = "active")
    /\ phase["child"] = "absent" /\ ~spawnChecked /\ spawnChecked' = TRUE
    /\ UNCHANGED <<childOfParent, ledger, host, queue, delayed, worker, stale>>

\* Commit and enqueue on the same ordered stream, before any close can pass.
StartRun ==
    /\ link = "ready"
    /\ phase' = [phase EXCEPT !["child"] = "starting"] /\ spawnChecked' = FALSE
    /\ LET cmd == <<"start", Current("child")>>
       IN IF Weak = "split-start" THEN delayed' = cmd /\ queue' = queue
          ELSE queue' = Append(queue, cmd) /\ delayed' = <<>>
    /\ UNCHANGED <<childOfParent, incarnation, host, worker, stale>>

Spawn ==
    /\ spawnChecked /\ phase["child"] = "absent"
    /\ (~childOfParent \/ phase["parent"] = "active" \/ Weak = "split-close")
    /\ StartRun

Reopen ==
    /\ phase["child"] \in Terminal /\ incarnation["child"] <= 2
    /\ (~childOfParent \/ phase["parent"] # "closing" \/ Weak = "wake-under-close")
    /\ StartRun

LateDispatch ==
    /\ delayed # <<>> /\ queue' = Append(queue, delayed) /\ delayed' = <<>>
    /\ UNCHANGED <<tree, ledger, host, worker, stale>>

Close(s) ==
    /\ phase[s] \in OpenPhases /\ (Weak # "active-only-close" \/ phase[s] = "active")
    /\ LET ids == {t \in Sessions : phase[t] \in OpenPhases /\ (t = s \/ (s = "parent" /\ childOfParent))}
       IN /\ phase' = [t \in Sessions |-> IF t \in ids THEN "closing" ELSE phase[t]]
          /\ queue' = IF link = "ready" THEN queue \o StopBatch({Current(t) : t \in ids}) ELSE queue
    /\ UNCHANGED <<tree, incarnation, host, delayed, worker, stale>>

Stop(tag) ==
    LET cancel == {r \in runs : r[1] = tag[1] /\ r[2] <= tag[2]}
    IN /\ runs' = runs \ cancel /\ draining' = draining \cup cancel
       /\ stops' = stops \cup ({tag} \ {Orphan}) /\ UNCHANGED <<latest, wait>>

Receive ==
    /\ queue # <<>> /\ queue' = Tail(queue)
    /\ LET cmd == Head(queue) tag == cmd[2]
       IN IF cmd[1] = "stop" THEN Stop(tag)
          ELSE /\ runs' = runs \cup {tag} /\ latest' = tag
               /\ wait' = IF Weak = "last-only"
                          THEN {r \in draining : r[1] # "child" \/ r = latest}
                          ELSE draining
               /\ UNCHANGED <<draining, stops>>
    /\ UNCHANGED <<tree, ledger, host, delayed, writers, stale>>

\* Receiving a start registers the run. Opening the provider separately lets
\* B be cancelled and finish while A is still draining and C waits to open.
Open(r) ==
    /\ r \in runs \ writers
    /\ (wait = {} \/ Weak = "skip-stop-wait")
    /\ writers' = writers \cup {r}
    /\ UNCHANGED <<tree, ledger, host, queue, delayed, runs, draining, stops, latest, wait, stale>>

Done(r) ==
    /\ r \in draining /\ draining' = draining \ {r} /\ writers' = writers \ {r}
    /\ wait' = wait \ {r}
    /\ UNCHANGED <<tree, ledger, host, queue, delayed, runs, stops, latest, stale>>

\* A receipt, exit, or stop acknowledgement can lag behind a later wake.
Report(r) ==
    /\ link = "ready" /\ r \in writers /\ phase[r[1]] = "starting"
    /\ (r = Current(r[1]) \/ Weak = "stale-receipt")
    /\ stale' = (r # Current(r[1]))
    /\ phase' = [phase EXCEPT ![r[1]] = "active"]
    /\ UNCHANGED <<tree, incarnation, host, queue, delayed, worker>>

Exit(r) ==
    /\ link = "ready" /\ r \in writers /\ phase[r[1]] \in Running
    /\ (r = Current(r[1]) \/ Weak = "stale-exit")
    /\ stale' = (r # Current(r[1])) /\ Finish({r[1]}, "ended")
    /\ runs' = runs \ {r} /\ draining' = draining \cup {r}
    /\ UNCHANGED <<tree, host, queue, delayed, writers, stops, latest, wait>>

ConfirmStop(r) ==
    /\ link = "ready" /\ r \in stops \ draining /\ phase[r[1]] = "closing"
    /\ (r = Current(r[1]) \/ Weak = "stale-ack")
    /\ stale' = (r # Current(r[1])) /\ Finish({r[1]}, "ended")
    /\ UNCHANGED <<tree, host, queue, delayed, worker>>

Next ==
    \/ Drop \/ Reconcile \/ CheckSpawn \/ Spawn \/ Reopen \/ LateDispatch \/ Receive
    \/ \E b \in {1, 2} : Connect(b)
    \/ \E s \in Sessions : Close(s)
    \/ \E r \in Runs : Open(r) \/ Done(r)
    \/ \E r \in Runs \ {Orphan} : Report(r) \/ Exit(r) \/ ConfirmStop(r)

Spec == Init /\ [][Next]_vars /\ WF_vars(Reconcile) /\ WF_vars(Receive)
        /\ (\A r \in Runs : WF_vars(Done(r)))
        /\ (\A r \in Runs \ {Orphan} : WF_vars(ConfirmStop(r)))

StartingCanClose == link # "down" => \A s \in Sessions : phase[s] = "starting" => ENABLED Close(s)
ReconciledStartFailed == link = "ready" => phase["parent"] # "starting"
CurrentWorkerOnly == link # "down" => streamBoot = boot
NoDualNativeWriter == Cardinality(writers \ {Parent}) <= 1
NoZombieAfterStop == stops \cap runs = {}
NoChildSpawnUnderClosingParent == childOfParent /\ phase["parent"] = "closing" => phase["child"] \notin OpenPhases
CurrentRunOnly == ~stale
ExitAdvancesFence == [][\A s \in Sessions :
    /\ (phase[s] = "closing" => phase'[s] \in Terminal \cup {"closing"})
    /\ incarnation'[s] = IF phase[s] \in Running /\ phase'[s] \in Terminal
                          THEN incarnation[s] + 1 ELSE incarnation[s]]_vars
\* A later wake may be live. Only the incarnation being closed must disappear.
SubtreeEventuallyStopped == (<>[](link # "down")) =>
    <>[](\A s \in Sessions :
        /\ phase[s] # "closing"
        /\ \A r \in writers \cup runs \cup draining : r[1] = s => r[2] = incarnation[s])
=============================================================================
