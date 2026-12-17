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
\* runs and draining partition unfinished runs by cancellation. A published
\* handle can still owe events after the OS writer has gone.
VARIABLES childOfParent, spawnChecked, phase, incarnation, link, boot, streamBoot,
          queue, delayed, runs, draining, writers, published, stops, latest, wait, stale, earlyStop
tree == <<childOfParent, spawnChecked>>
ledger == <<phase, incarnation>>
host == <<link, boot, streamBoot>>
worker == <<runs, draining, writers, published, stops, latest, wait>>
flags == <<stale, earlyStop>>
vars == <<tree, ledger, host, queue, delayed, worker, flags>>

Current(s) == <<s, incarnation[s]>>
Finish(ids, result) ==
    /\ phase' = [s \in Sessions |-> IF s \in ids THEN result ELSE phase[s]]
    /\ incarnation' = [s \in Sessions |-> IF s \in ids THEN incarnation[s] + 1 ELSE incarnation[s]]

\* Parent has its own profile. Orphan shares a native thread with child wakes only.
Init ==
    /\ childOfParent \in BOOLEAN /\ spawnChecked = FALSE
    /\ \E p \in OpenPhases : phase = [s \in Sessions |-> IF s = "parent" THEN p ELSE "absent"]
    /\ incarnation = [s \in Sessions |-> 0]
    /\ link = "down" /\ boot = 1 /\ streamBoot = 1
    /\ queue = <<>> /\ delayed = <<>>
    /\ runs = {Parent, Orphan} /\ writers = runs /\ draining = {}
    /\ published \in SUBSET runs
    /\ stops = {} /\ latest = Child(0) /\ wait = {} /\ stale = FALSE /\ earlyStop = FALSE

Connect(b) ==
    /\ (link = "down" \/ b # streamBoot) /\ (b >= boot \/ Weak = "stale-boot")
    /\ boot' = IF b > boot THEN b ELSE boot
    /\ streamBoot' = b /\ link' = "inventory"
    /\ queue' = <<>> /\ delayed' = <<>>
    \* A fresh worker reaps journaled process groups before connecting.
    /\ IF b > boot THEN
          /\ runs' = {} /\ draining' = {} /\ published' = {} /\ stops' = {} /\ latest' = Child(0) /\ wait' = {}
          /\ writers' = IF Weak = "skip-reap" THEN writers ELSE {}
       ELSE UNCHANGED worker
    /\ UNCHANGED <<tree, ledger, flags>>

Drop ==
    /\ link # "down" /\ link' = "down" /\ queue' = <<>> /\ delayed' = <<>>
    /\ UNCHANGED <<tree, ledger, boot, streamBoot, worker, flags>>

StopBatch(tags) ==
    LET cmd(s) == LET rs == {r \in tags : r[1] = s}
                  IN IF rs = {} THEN <<>> ELSE <<<<"stop", CHOOSE r \in rs : TRUE>>>>
    IN cmd("orphan") \o cmd("parent") \o cmd("child")

Reconcile ==
    /\ link = "inventory" /\ link' = "ready"
    /\ LET inv == {r \in published : r[1] # "child" \/ r = latest}
           failed == {s \in Sessions : phase[s] \in Running /\
                         (Current(s) \notin inv \/ (phase[s] = "starting" /\ Weak # "revive-start"))}
           keep == {Current(s) : s \in {t \in Sessions : phase[t] = "active"}}
           cancel == IF Weak = "forget-opening" THEN {} ELSE runs \ inv
       IN /\ Finish(failed, "failed")
          /\ queue' = StopBatch(inv \ keep)
          /\ runs' = runs \ cancel /\ draining' = draining \cup cancel
    /\ UNCHANGED <<tree, boot, streamBoot, delayed, writers, published, stops, latest, wait, flags>>

CheckSpawn ==
    /\ (~childOfParent \/ phase["parent"] = "active")
    /\ phase["child"] = "absent" /\ ~spawnChecked /\ spawnChecked' = TRUE
    /\ UNCHANGED <<childOfParent, ledger, host, queue, delayed, worker, flags>>

\* Commit and enqueue on the same ordered stream, before any close can pass.
StartRun ==
    /\ link = "ready"
    /\ phase' = [phase EXCEPT !["child"] = "starting"] /\ spawnChecked' = FALSE
    /\ LET cmd == <<"start", Current("child")>>
       IN IF Weak = "split-start" THEN delayed' = cmd /\ queue' = queue
          ELSE queue' = Append(queue, cmd) /\ delayed' = <<>>
    /\ UNCHANGED <<childOfParent, incarnation, host, worker, flags>>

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
    /\ UNCHANGED <<tree, ledger, host, worker, flags>>

Close(s) ==
    /\ phase[s] \in OpenPhases /\ (Weak # "active-only-close" \/ phase[s] = "active")
    /\ LET ids == {t \in Sessions : phase[t] \in OpenPhases /\ (t = s \/ (s = "parent" /\ childOfParent))}
       IN /\ phase' = [t \in Sessions |-> IF t \in ids THEN "closing" ELSE phase[t]]
          /\ queue' = IF link = "ready" THEN queue \o StopBatch({Current(t) : t \in ids}) ELSE queue
    /\ UNCHANGED <<tree, incarnation, host, delayed, worker, flags>>

Stop(tag) ==
    LET cancel == {r \in runs : r[1] = tag[1] /\ r[2] <= tag[2]}
    IN /\ runs' = runs \ cancel /\ draining' = draining \cup cancel
       /\ stops' = stops \cup ({tag} \ {Orphan}) /\ UNCHANGED <<latest, wait>>

Receive ==
    /\ queue # <<>> /\ queue' = Tail(queue)
    /\ LET cmd == Head(queue) tag == cmd[2]
       IN IF cmd[1] = "stop" THEN Stop(tag)
          ELSE /\ runs' = runs \cup {tag} /\ latest' = tag
               /\ wait' = {r \in draining \cap writers :
                           /\ IF tag = Child(0) \/ Weak = "skip-profile-wait"
                              THEN r[1] = "child" ELSE r[1] # "parent"
                           /\ Weak # "last-only" \/ r[1] # "child" \/ r = latest}
               /\ UNCHANGED <<draining, stops>>
    /\ UNCHANGED <<tree, ledger, host, delayed, writers, published, flags>>

\* Receiving a start registers the run. Opening the provider separately lets
\* B be cancelled and finish while A is still draining and C waits to open.
Open(r) ==
    /\ r \in runs \ writers
    \* Isolate missing same-session exclusion from skip-profile-wait.
    /\ (wait = {} \/ (Weak = "skip-stop-wait" /\ Orphan \notin wait))
    /\ writers' = writers \cup {r}
    \* An opening provider can own a writer before publishing a handle.
    /\ published' \in {published, published \cup {r}}
    /\ UNCHANGED <<tree, ledger, host, queue, delayed, runs, draining, stops, latest, wait, flags>>

WriterDone(r) ==
    /\ r \in draining \cap writers
    /\ writers' = writers \ {r} /\ wait' = wait \ {r}
    /\ UNCHANGED <<tree, ledger, host, queue, delayed, runs, draining, published, stops, latest, flags>>

EventsDone(r) ==
    /\ r \in draining \ writers
    /\ draining' = draining \ {r} /\ published' = published \ {r}
    /\ UNCHANGED <<tree, ledger, host, queue, delayed, runs, writers, stops, latest, wait, flags>>

\* A receipt, exit, or stop acknowledgement can lag behind a later wake.
Report(r) ==
    /\ link = "ready" /\ r \in published /\ phase[r[1]] = "starting"
    /\ (r = Current(r[1]) \/ Weak = "stale-receipt")
    /\ stale' = (r # Current(r[1]))
    /\ phase' = [phase EXCEPT ![r[1]] = "active"]
    /\ UNCHANGED <<tree, incarnation, host, queue, delayed, worker, earlyStop>>

Exit(r) ==
    /\ link = "ready" /\ r \in published /\ phase[r[1]] \in Running
    /\ (r = Current(r[1]) \/ Weak = "stale-exit")
    /\ stale' = (r # Current(r[1])) /\ Finish({r[1]}, "ended")
    /\ runs' = runs \ {r} /\ draining' = draining \cup {r}
    /\ UNCHANGED <<tree, host, queue, delayed, writers, published, stops, latest, wait, earlyStop>>

ConfirmStop(r) ==
    /\ link = "ready" /\ r \in stops /\ phase[r[1]] = "closing"
    /\ LET done == \A d \in draining : d[1] = r[1] => d[2] > r[2]
       IN /\ done \/ (Weak = "early-stop-ack" /\ r \notin draining)
          /\ earlyStop' = ~done
    /\ (r = Current(r[1]) \/ Weak = "stale-ack")
    /\ stale' = (r # Current(r[1])) /\ Finish({r[1]}, "ended")
    /\ UNCHANGED <<tree, host, queue, delayed, worker>>

Next ==
    \/ Drop \/ Reconcile \/ CheckSpawn \/ Spawn \/ Reopen \/ LateDispatch \/ Receive
    \/ \E b \in {1, 2} : Connect(b)
    \/ \E s \in Sessions : Close(s)
    \/ \E r \in Runs : Open(r) \/ WriterDone(r) \/ EventsDone(r)
    \/ \E r \in Runs \ {Orphan} : Report(r) \/ Exit(r) \/ ConfirmStop(r)

Spec == Init /\ [][Next]_vars /\ WF_vars(Reconcile) /\ WF_vars(Receive)
        /\ (\A r \in Runs : WF_vars(WriterDone(r)) /\ WF_vars(EventsDone(r)))
        /\ (\A r \in Runs \ {Orphan} : WF_vars(ConfirmStop(r)))

StartingCanClose == link # "down" => \A s \in Sessions : phase[s] = "starting" => ENABLED Close(s)
ReconciledStartFailed == link = "ready" => phase["parent"] # "starting"
CurrentWorkerOnly == link # "down" => streamBoot = boot
NoDualNativeWriter ==
    /\ Cardinality(writers \cap {Orphan, Child(1), Child(2)}) <= 1
    /\ Cardinality({r \in writers : r[1] = "child"}) <= 1
NoUnrelatedProfileWait == Parent \notin wait
NoEarlyStopAck == ~earlyStop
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
