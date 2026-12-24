--------------------------- MODULE WorkerReconnect ---------------------------
EXTENDS Naturals, FiniteSets
CONSTANT Weak
\* Sessions 1 (root) and 2 (child) share one profile and can receive
\* the same vendor id. A cold child may already have resume history.
\* An exit advances the run token. Two tokens per session suffice to
\* deliver old stops and old reports after the successor has registered.
S == {1,2}
VARIABLES life, generation, phase, known, reserved, refused, waits, online,
          boot, crashed, fault, orphaned, delivered
vars == <<life,generation,phase,known,reserved,refused,waits,online,boot,crashed,fault,orphaned,delivered>>
Peer(i) == 3-i
Live(i) == life[i] # "ended"
Physical(i) == phase[i] \in {"local","authorized","writing","fenced"}
Tracked(i) == phase[i] \notin {"absent","queued"}
Writers == {i \in S : phase[i] = "writing"}
Unbound(i) == Live(i) /\ i \notin reserved /\ phase[i] \notin {"draining","absent"}

Init ==
    /\ life = [i \in S |-> "ended"] /\ generation = [i \in S |-> 0]
    /\ phase = [i \in S |-> "absent"] /\ known \in {{},{2}}
    /\ reserved = {} /\ refused = {} /\ waits = {}
    /\ orphaned = {} /\ delivered = <<1,1,0,0>>
    /\ online = TRUE /\ boot = 1 /\ crashed = FALSE /\ fault = ""

\* A wake reserves the native key in the admission transaction. Fresh
\* births must bind before their first write. The command is never replayed.
Start(i) ==
    /\ online /\ ~Live(i) /\ generation[i] < 2
    /\ i = 1 \/ IF generation[i] = 0 /\ i \notin known
                 THEN life[1] = "active"
                 ELSE life[1] # "closing" \/ Weak = "wake-under-close"
    /\ i \notin known \/ reserved = {} \/ Weak = "no-index"
    /\ life' = [life EXCEPT ![i] = "active"]
    /\ phase' = [phase EXCEPT ![i] = "queued"]
    /\ reserved' = IF i \in known THEN reserved \cup {i} ELSE reserved
    /\ refused' = refused \ {i}
    /\ fault' = IF i = 2 /\ life[1] = "closing" THEN "ancestor" ELSE fault
    /\ UNCHANGED <<generation,known,waits,online,boot,crashed>>

Register(i) ==
    /\ online /\ phase[i] = "queued"
    /\ phase' = [phase EXCEPT ![i] = "opening"]
    /\ waits' = IF i \in known /\ Unbound(Peer(i)) /\ Tracked(Peer(i))
                THEN waits \cup {i} ELSE waits
    /\ UNCHANGED <<life,generation,known,reserved,refused,online,boot,crashed,fault>>

OnBind(i) ==
    LET peer == Peer(i)
        collision == Physical(peer)
        blocked == i \in waits
    IN /\ phase[i] = "opening" /\ ~crashed
       /\ ~blocked \/ Weak = "skip-barrier"
       /\ phase' = [phase EXCEPT ![i] = IF collision /\ Weak # "no-local"
                                         THEN "draining" ELSE "local"]
       /\ fault' = IF blocked THEN "barrier" ELSE fault
       /\ waits' = waits \ {i}
       /\ UNCHANGED <<life,generation,known,reserved,refused,online,boot,crashed>>

\* Report may commit a refusal or binding, then lose the response. Only
\* a received positive ack can release a writer to mutate the provider.
Bind(i,received) ==
    LET conflict == Peer(i) \in reserved
        reject == conflict \/ (i \in refused /\ Weak # "forget-refusal")
    IN /\ online /\ phase[i] = "local"
       /\ refused' = IF reject THEN refused \cup {i} ELSE refused
       /\ reserved' = IF reject THEN reserved ELSE reserved \cup {i}
       /\ phase' = [phase EXCEPT ![i] = IF ~received THEN "local"
                     ELSE IF reject THEN "fenced" ELSE "authorized"]
       /\ waits' = IF (received /\ ~reject) \/ Weak = "early-barrier"
                    THEN waits \ {Peer(i)} ELSE waits
       \* A rejected birth is still a physical peer until teardown.
       /\ fault' = IF waits' # waits /\ phase'[i] # "authorized" THEN "barrier" ELSE fault
       /\ UNCHANGED <<life,generation,known,online,boot,crashed>>

Write(i) ==
    /\ phase[i] = "authorized" \/ (Weak = "write-before-bind" /\ phase[i] = "local")
    /\ ~crashed /\ phase' = [phase EXCEPT ![i] = "writing"]
    /\ known' = known \cup {i}
    /\ UNCHANGED <<life,generation,reserved,refused,waits,online,boot,crashed,fault>>

Close(i,tree) ==
    LET targets == IF tree /\ i = 1 THEN S ELSE {i}
    IN /\ tree \/ i = 2 \/ ~Live(1) \/ ~Live(2)
       /\ life' = [s \in S |-> IF Live(s) /\ s \in targets /\
                     (s = i \/ Weak # "split-tree") THEN "closing" ELSE life[s]]
       /\ UNCHANGED <<generation,phase,known,reserved,refused,waits,online,boot,crashed,fault>>

\* The process dies before writerDone, but remains in the Open inventory.
Kill(i) ==
    /\ Tracked(i) /\ ~crashed /\ phase[i] # "draining"
    /\ phase' = [phase EXCEPT ![i] = "draining"]
    /\ waits' = {}
    /\ UNCHANGED <<life,generation,known,reserved,refused,online,boot,crashed,fault>>

Finish(gone) ==
    /\ life' = [s \in S |-> IF s \in gone THEN "ended" ELSE life[s]]
    /\ generation' = [s \in S |-> IF s \in gone THEN generation[s]+1 ELSE generation[s]]
    /\ phase' = [s \in S |-> IF s \in gone THEN "absent" ELSE phase[s]]
    /\ reserved' = reserved \ gone
    /\ waits' = IF gone = {} THEN waits ELSE {}

Exit(i) ==
    /\ online /\ phase[i] = "draining" /\ Finish({i})
    /\ UNCHANGED <<known,refused,online,boot,crashed,fault>>

Disconnect(crash) ==
    /\ online /\ (IF crash THEN boot = 1 ELSE TRUE)
    /\ online' = FALSE /\ crashed' = crash
    /\ UNCHANGED <<life,generation,phase,known,reserved,refused,waits,boot,fault>>

Open ==
    LET inventory == {i \in S : Tracked(i) /\ ~crashed /\
                         (phase[i] # "draining" \/ Weak # "drop-draining")}
        gone == {i \in S : Live(i) /\ i \notin inventory}
    IN /\ ~online /\ Finish(gone)
       /\ boot' = IF crashed THEN boot+1 ELSE boot
       /\ orphaned' = IF crashed /\ Weak = "skip-reap" THEN Writers ELSE {}
       /\ fault' = IF ~crashed /\ (\E i \in gone : Tracked(i)) THEN "inventory" ELSE fault
       /\ online' = TRUE /\ crashed' = FALSE
       /\ UNCHANGED <<known,refused,delivered>>

\* A report and a stop may both outlive the stream. Record the origin and
\* destination tokens of the last delivered command independently of its effect.
Delayed(i,fromBoot,fromRun,stop) ==
    /\ online /\ Live(i) /\ Tracked(i)
    /\ (fromBoot = boot \/ Weak = "stale-boot")
    /\ (fromRun = generation[i] \/ Weak = "stale-run")
    /\ IF stop
       THEN /\ Weak # "drop-stop" /\ phase[i] # "draining"
            /\ life[i] = "closing" \/ fromRun # generation[i]
            /\ phase' = [phase EXCEPT ![i] = "draining"]
            /\ waits' = {}
            /\ UNCHANGED <<life,generation,reserved>>
       ELSE /\ phase[i] = "draining" \/ fromBoot # boot \/ fromRun # generation[i]
            /\ Finish({i})
    /\ delivered' = <<fromBoot,boot,fromRun,generation[i]>>
    /\ UNCHANGED <<known,refused,online,boot,crashed,fault,orphaned>>

LocalStep(i) == Start(i) \/ Register(i) \/ OnBind(i) \/ Write(i) \/ Kill(i) \/ Exit(i)
                \/ (\E b \in BOOLEAN : Bind(i,b) \/ Close(i,b))
Step(i) == (LocalStep(i) /\ UNCHANGED <<delivered,orphaned>>)
           \/ (\E b \in 1..boot, g \in 0..generation[i], stop \in BOOLEAN : Delayed(i,b,g,stop))
Next == Open \/ ((\E b \in BOOLEAN : Disconnect(b)) /\ UNCHANGED <<orphaned,delivered>>)
             \/ (\E i \in S : Step(i))
\* A spontaneous exit is possible but never required. Close queues the
\* exact-run stop and each Open reissues it while closing. Delivery may
\* be enabled only intermittently if the connection keeps dropping.
DeliverStop(i) == Delayed(i,boot,generation[i],TRUE)
FenceTeardown(i) == phase[i] = "fenced" /\ Kill(i) /\ UNCHANGED <<delivered,orphaned>>
Spec == Init /\ [][Next]_vars /\ WF_vars(Open)
        /\ \A i \in S : SF_vars(Register(i) /\ UNCHANGED <<delivered,orphaned>>)
                   /\ SF_vars(DeliverStop(i))
                   /\ WF_vars(FenceTeardown(i))
                   /\ SF_vars(Exit(i) /\ UNCHANGED <<delivered,orphaned>>)
OneClaim == Cardinality(reserved) <= 1
LocalExclusion == Cardinality({i \in S : Physical(i)}) <= 1
WriterFence == Writers \subseteq reserved /\ orphaned = {} /\ Cardinality(Writers) <= 1
DurableRefusal == refused \cap reserved = {}
SubtreeFence == life[1] = "closing" => life[2] # "active"
AncestorFence == fault # "ancestor"
BirthBarrier == fault # "barrier"
InventoryComplete == fault # "inventory"
CurrentWorker == delivered[1] = delivered[2]
CurrentRun == delivered[3] = delivered[4]
ClosingDrains == \A i \in S : life[i] = "closing" ~> life[i] = "ended"
=============================================================================
