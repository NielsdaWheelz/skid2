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
ParentWake == <<"parent", 1>>
Runs == {Parent, ParentWake, Orphan} \cup {Child(n) : n \in 0..2}

\* One host, two boots. Explore the tree (one wake each) separately from
\* the same-profile writer chain (orphan and two child wakes). The second
\* child wake can overtake a cancelled run while its predecessor still writes.
\* runs and draining partition unfinished runs by cancellation. A published
\* handle can still owe events after the OS writer has gone.
VARIABLES spawnChecked, phase, incarnation, lastBound, link, boot, streamBoot,
          queue, delayed, runs, draining, writers, published, stops, latest, wait, stale, earlyStop, badChildSpawn, badStart
tree == <<spawnChecked, badChildSpawn>>
ledger == <<phase, incarnation, lastBound>>
host == <<link, boot, streamBoot>>
worker == <<runs, draining, writers, published, stops, latest, wait>>
flags == <<stale, earlyStop, badStart>>
vars == <<tree, ledger, host, queue, delayed, worker, flags>>

childOfParent == phase["parent"] # "absent"
Current(s) == <<s, incarnation[s]>>
Finish(ids, result) ==
    /\ phase' = [s \in Sessions |-> IF s \notin ids THEN phase[s]
                    ELSE IF phase[s] = "closing" /\ lastBound[s] = 0 /\ Weak # "fail-unbound-stop"
                         THEN "ended" ELSE result]
    /\ incarnation' = [s \in Sessions |-> IF s \in ids THEN incarnation[s] + 1 ELSE incarnation[s]]

\* Parent has its own profile. Orphan shares a native thread with child wakes only.
Init ==
    /\ spawnChecked = FALSE
    /\ \E p \in OpenPhases \cup {"absent"} : phase = [s \in Sessions |-> IF s = "parent" THEN p ELSE "absent"]
    /\ incarnation = [s \in Sessions |-> 0]
    /\ lastBound = [s \in Sessions |-> IF phase[s] = "active" THEN 1 ELSE 0]
    /\ badChildSpawn = FALSE /\ badStart = FALSE
    /\ link = "down" /\ boot = 1 /\ streamBoot = 1
    /\ queue = <<>> /\ delayed = <<>>
    /\ runs = (IF childOfParent THEN {Parent} ELSE {Orphan}) /\ writers = runs /\ draining = {}
    /\ published \in (IF phase["parent"] = "active" THEN {runs} ELSE SUBSET runs)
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
                  IN IF rs = {} THEN <<>> ELSE <<<<"stop", CHOOSE r \in rs : \A t \in rs : t[2] <= r[2]>>>>
    IN cmd("orphan") \o cmd("parent") \o cmd("child")

Reconcile ==
    /\ link = "inventory" /\ link' = "ready"
    /\ LET inv == {r \in published : r[1] # "child" \/ r = latest}
           missing == {s \in Sessions : phase[s] \in Running /\ Current(s) \notin inv
                     /\ (phase[s] # "starting" \/ Weak # "revive-start")}
           keep == {Current(s) : s \in {t \in Sessions : phase[t] \in OpenPhases}}
           cancel == IF Weak = "forget-opening" THEN {} ELSE runs \ inv
       IN /\ Finish(missing, "failed")
          /\ queue' = StopBatch(inv \ (IF Weak = "kill-start" THEN {r \in keep : phase[r[1]] = "active"} ELSE keep))
          /\ badStart' = \E s \in Sessions :
               \/ /\ phase[s] = "starting"
                  /\ IF Current(s) \in inv THEN phase'[s] # "starting" \/ <<"stop", Current(s)>> \in {queue'[k] : k \in 1..Len(queue')}
                     ELSE phase'[s] # "failed"
               \/ phase[s] = "closing" /\ lastBound[s] = 0 /\ Current(s) \notin inv /\ phase'[s] # "ended"
          /\ runs' = runs \ cancel /\ draining' = draining \cup cancel
    /\ UNCHANGED <<tree, boot, streamBoot, delayed, writers, published, stops, latest, wait, lastBound, stale, earlyStop>>

CheckSpawn ==
    /\ (~childOfParent \/ phase["parent"] = "active")
    /\ phase["child"] = "absent" /\ ~spawnChecked /\ spawnChecked' = TRUE
    /\ UNCHANGED <<badChildSpawn, ledger, host, queue, delayed, worker, flags>>

\* Commit and enqueue on the same ordered stream, before any close can pass.
StartRun(s) ==
    /\ link = "ready"
    /\ phase' = [phase EXCEPT ![s] = "starting"] /\ spawnChecked' = (s = "parent" /\ spawnChecked)
    /\ badChildSpawn' = (s = "child" /\ phase["parent"] = "closing")
    /\ LET cmd == <<"start", Current(s)>>
       IN IF Weak = "split-start" THEN delayed' = cmd /\ queue' = queue
          ELSE queue' = Append(queue, cmd) /\ delayed' = <<>>
    /\ UNCHANGED <<incarnation, lastBound, host, worker, flags>>

Spawn ==
    /\ spawnChecked /\ phase["child"] = "absent"
    /\ (~childOfParent \/ phase["parent"] = "active" \/ Weak = "split-close")
    /\ StartRun("child")

Reopen(s) ==
    /\ phase[s] \in Terminal /\ lastBound[s] > 0
    /\ incarnation[s] <= (IF childOfParent THEN 1 ELSE 2)
    /\ (s = "parent" \/ phase["parent"] # "closing" \/ Weak = "wake-under-close")
    /\ StartRun(s)

LateDispatch ==
    /\ delayed # <<>> /\ queue' = Append(queue, delayed) /\ delayed' = <<>>
    /\ UNCHANGED <<tree, ledger, host, worker, flags>>

CloseRuns(s, subtree) ==
    /\ phase[s] \in OpenPhases /\ (Weak # "active-only-close" \/ phase[s] = "active")
    /\ LET ids == {t \in Sessions : phase[t] \in OpenPhases /\ (t = s \/ (subtree /\ s = "parent"))}
       IN /\ phase' = [t \in Sessions |-> IF t \in ids THEN "closing" ELSE phase[t]]
          /\ queue' = IF link = "ready" THEN queue \o StopBatch({Current(t) : t \in ids}) ELSE queue
    /\ UNCHANGED <<tree, incarnation, lastBound, host, delayed, worker, earlyStop, badStart>>

Close(s) == CloseRuns(s, TRUE) /\ UNCHANGED stale
CancelStarting(s, observed) ==
    /\ phase[s] = "starting" /\ (observed = incarnation[s] \/ Weak = "stale-cancel")
    /\ stale' = (observed # incarnation[s])
    /\ IF link = "down" THEN
          /\ lastBound[s] = 0 /\ Finish({s}, "ended")
          /\ UNCHANGED <<tree, lastBound, host, queue, delayed, worker, earlyStop, badStart>>
       ELSE CloseRuns(s, Weak = "cancel-subtree")

Stop(tag) ==
    LET cancel == {r \in runs : r[1] = tag[1] /\ r[2] <= tag[2]}
    IN /\ runs' = runs \ cancel /\ draining' = draining \cup cancel
       /\ stops' = stops \cup ({tag} \ {Orphan}) /\ UNCHANGED <<latest, wait>>

Receive ==
    /\ queue # <<>> /\ queue' = Tail(queue)
    /\ LET cmd == Head(queue) tag == cmd[2]
       IN IF cmd[1] = "stop" THEN Stop(tag)
          ELSE IF tag = ParentWake THEN
               /\ runs' = runs \cup {tag} /\ UNCHANGED <<latest, wait, draining, stops>>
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
    /\ IF r = ParentWake THEN Parent \notin writers
       ELSE wait = {} \/ (Weak = "skip-stop-wait" /\ Orphan \notin wait)
    /\ writers' = writers \cup {r}
    /\ UNCHANGED <<tree, ledger, host, queue, delayed, runs, draining, published, stops, latest, wait, flags>>

Publish(r) ==
    /\ r \in (runs \cap writers) \ published
    /\ published' = published \cup {r}
    /\ UNCHANGED <<tree, ledger, host, queue, delayed, runs, draining, writers, stops, latest, wait, flags>>

\* Only an unpublished open can fail by command receipt.
StartFailure(r) ==
    /\ link = "ready" /\ r \in runs \ published
    /\ phase[r[1]] = "starting" /\ r = Current(r[1])
    /\ Finish({r[1]}, "failed")
    /\ runs' = runs \ {r} /\ draining' = draining \cup {r}
    /\ UNCHANGED <<tree, lastBound, host, queue, delayed, writers, published, stops, latest, wait, flags>>

WriterDone(r) ==
    /\ r \in draining \cap writers
    /\ writers' = writers \ {r} /\ wait' = wait \ {r}
    /\ UNCHANGED <<tree, ledger, host, queue, delayed, runs, draining, published, stops, latest, flags>>

EventsDone(r) ==
    /\ r \in draining \ writers
    /\ draining' = draining \ {r} /\ published' = published \ {r}
    /\ UNCHANGED <<tree, ledger, host, queue, delayed, runs, writers, stops, latest, wait, flags>>

\* A receipt, exit, or stop acknowledgement can lag behind a later wake.
\* A published start owes binding first. lastBound stores incarnation + 1,
\* so a previous binding can permit wake but cannot activate the new run.
NativeIdBound(r) ==
    /\ link = "ready" /\ r \in published /\ phase[r[1]] = "starting"
    /\ (r = Current(r[1]) \/ Weak = "stale-receipt")
    /\ stale' = (r # Current(r[1]))
    /\ phase' = [phase EXCEPT ![r[1]] = "active"]
    /\ lastBound' = [lastBound EXCEPT ![r[1]] = r[2] + 1]
    /\ UNCHANGED <<tree, incarnation, host, queue, delayed, worker, earlyStop, badStart>>

Exit(r) ==
    /\ link = "ready" /\ r \in published /\ phase[r[1]] \in {"active", "closing"}
    /\ (r = Current(r[1]) \/ Weak = "stale-exit")
    /\ stale' = (r # Current(r[1])) /\ Finish({r[1]}, "ended")
    /\ runs' = runs \ {r} /\ draining' = draining \cup {r}
    /\ UNCHANGED <<tree, host, queue, delayed, writers, published, stops, latest, wait, lastBound, earlyStop, badStart>>

ConfirmStop(r) ==
    /\ link = "ready" /\ r \in stops /\ phase[r[1]] = "closing"
    /\ LET done == \A d \in draining : d[1] = r[1] => d[2] > r[2]
       IN /\ done \/ (Weak = "early-stop-ack" /\ r \notin draining)
          /\ earlyStop' = ~done
    /\ (r = Current(r[1]) \/ Weak = "stale-ack")
    /\ stale' = (r # Current(r[1])) /\ Finish({r[1]}, "ended")
    /\ UNCHANGED <<tree, host, queue, delayed, worker, badStart, lastBound>>

Next ==
    \/ Drop \/ Reconcile \/ CheckSpawn \/ Spawn \/ LateDispatch \/ Receive
    \/ \E b \in {1, 2} : Connect(b)
    \/ \E s \in Sessions : Close(s) \/ Reopen(s) \/ \E observed \in 0..incarnation[s] : CancelStarting(s, observed)
    \/ \E r \in Runs : Open(r) \/ Publish(r) \/ WriterDone(r) \/ EventsDone(r)
    \/ \E r \in Runs \ {Orphan} : NativeIdBound(r) \/ StartFailure(r) \/ Exit(r) \/ ConfirmStop(r)

Spec == Init /\ [][Next]_vars /\ WF_vars(Reconcile) /\ WF_vars(Receive)
        /\ (\A r \in Runs : WF_vars(Open(r)) /\ WF_vars(Publish(r)) /\ WF_vars(WriterDone(r)) /\ WF_vars(EventsDone(r)))
        /\ (\A r \in Runs \ {Orphan} : WF_vars(NativeIdBound(r)) /\ WF_vars(ConfirmStop(r)))

StartingCanClose == link # "down" => \A s \in Sessions : phase[s] = "starting" => ENABLED Close(s)
TargetedCancel ==
    \A s \in Sessions : phase[s] = "starting" =>
        IF link = "down" /\ lastBound[s] > 0 THEN ~ENABLED CancelStarting(s, incarnation[s])
        ELSE ENABLED (CancelStarting(s, incarnation[s])
                      /\ phase' = [phase EXCEPT ![s] = IF link = "down" THEN "ended" ELSE "closing"])
ReconciledStarts == ~badStart
CurrentBinding == \A s \in Sessions : phase[s] = "active" => lastBound[s] = incarnation[s]+1
StartsEventuallySettle == (<>[](link # "down")) => <>[](\A s \in Sessions : phase[s] # "starting")
CurrentWorkerOnly == link # "down" => streamBoot = boot
NoDualNativeWriter ==
    /\ Cardinality(writers \cap {Orphan, Child(1), Child(2)}) <= 1
    /\ \A s \in Sessions : Cardinality({r \in writers : r[1] = s}) <= 1
NoUnrelatedProfileWait == \A r \in wait : r[1] # "parent"
NoEarlyStopAck == ~earlyStop
NoZombieAfterStop == stops \cap runs = {}
NoChildSpawnUnderClosingParent == ~badChildSpawn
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
