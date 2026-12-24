--------------------------- MODULE InputDispatch -----------------------------
EXTENDS Naturals, FiniteSets
CONSTANT Weak
\* Two distinct submissions. Slot one is the initial input. The second is
\* either a follow-up, or the first prompt on a successor run. A worker
\* losing an ack cannot infer how many bytes the provider received.
VARIABLES life, run, bound, current, issued, writes, wire, requests, active,
          taken, refused, transcript, evidence, ending, errors, success,
          cancelled, violation, dispatches, late, notified, exitLog
vars == <<life,run,bound,current,issued,writes,wire,requests,active,taken,
          refused,transcript,evidence,ending,errors,success,cancelled,
          violation,dispatches,late,notified,exitLog>>
Ids == 1..2
Unconfirmed == issued \ (taken \cup refused)
Idle == active = 0 /\ requests = {}
CanAdmit == life = "active" /\ bound /\ Idle /\ current \notin Unconfirmed
Init ==
    /\ life = "active" /\ run = 0 /\ bound = FALSE /\ current = 1
    /\ late = {} /\ notified = {} /\ exitLog = {}
    /\ issued = {1} /\ dispatches = 1 /\ writes = {} /\ wire = "queued"
    /\ requests = {} /\ active = 0 /\ taken = {} /\ refused = {}
    /\ transcript = {} /\ evidence = {} /\ ending = {} /\ errors = {}
    /\ success = {} /\ cancelled = {} /\ violation = FALSE

Bind == /\ ~bound /\ life # "ended" /\ bound' = TRUE
        /\ UNCHANGED <<life,run,current,issued,writes,wire,requests,active,taken,
             refused,transcript,evidence,ending,errors,success,cancelled,violation,dispatches>>

Submit ==
    LET wake == life = "ended"
    IN /\ current = 1
       /\ wake \/ (life = "active" /\ (bound \/ Weak = "unbound")
               /\ (Idle \/ Weak = "busy")
               /\ (current \notin Unconfirmed \/ Weak = "overlap"))
       /\ violation' = (violation \/ (~wake /\ ~CanAdmit))
       /\ life' = "active" /\ bound' = ~wake /\ wire' = "queued"
       /\ current' = 2 /\ issued' = Ids /\ dispatches' = dispatches + 1
       /\ transcript' = IF Weak = "log-submit" THEN transcript \cup {2} ELSE transcript
       /\ UNCHANGED <<run,writes,requests,active,taken,refused,evidence,ending,errors,success,cancelled>>

\* RPC retry and hub restart both preserve the sticky admission.
Recover == /\ current \in Unconfirmed
           /\ dispatches' = IF Weak = "auto-replay" THEN dispatches + 1 ELSE dispatches
           /\ UNCHANGED <<life,run,bound,current,issued,writes,wire,requests,active,taken,
                          refused,transcript,evidence,ending,errors,success,cancelled,violation>>

Write(result) ==
    /\ wire = "queued" /\ life # "ended"
    /\ result = "refusal" \/ bound \/ Weak = "prebind-write"
    /\ wire' = result
    /\ writes' = IF result = "full" THEN writes \cup {current} ELSE writes
    /\ violation' = (violation \/ (result # "refusal" /\ ~bound))
    /\ UNCHANGED <<life,run,bound,current,issued,requests,active,taken,refused,transcript,
                    evidence,ending,errors,success,cancelled,dispatches>>

\* A complete frame is necessary but not sufficient. Metadata and a partial
\* write cannot initiate a turn. A matching non-natural reply proves refusal.
Frame(kind) ==
    LET fresh == kind \in {"start","approval","end_turn"}
        opens == (fresh \/ Weak = "metadata") /\ (wire = "full" \/ Weak = "partial")
    IN /\ wire \in {"full","partial"} /\ life # "ended" /\ current \notin evidence
       /\ active' = IF opens THEN current ELSE active
       /\ requests' = IF opens /\ kind = "approval" THEN {current} ELSE requests
       /\ evidence' = IF fresh /\ wire = "full" THEN evidence \cup {current} ELSE evidence
       /\ wire' = IF opens THEN "receipt" ELSE IF kind = "reject" /\ wire = "full" THEN "refusal" ELSE wire
       /\ UNCHANGED <<life,run,bound,current,issued,writes,taken,refused,transcript,ending,
                       errors,success,cancelled,violation,dispatches>>

\* A late codex start receipt can follow a completed turn.
Take == /\ wire = "receipt" /\ life # "ended"
        /\ taken' = taken \cup {current} /\ wire' = "settled"
        /\ transcript' = transcript \cup {current}
        /\ success' = IF current \in ending \ errors THEN success \cup {current} ELSE success
        /\ UNCHANGED <<life,run,bound,current,issued,writes,requests,active,refused,evidence,
                        ending,errors,cancelled,violation,dispatches>>

Refuse == /\ wire = "refusal"
          /\ refused' = refused \cup {current} /\ wire' = "settled"
          /\ UNCHANGED <<life,run,bound,current,issued,writes,requests,active,taken,transcript,
                          evidence,ending,errors,success,cancelled,violation,dispatches>>

Cancel == /\ life = "active" /\ (active # 0 \/ current \in Unconfirmed)
          /\ active # 0 \/ Weak # "wait-for-take"
          /\ cancelled' = cancelled \cup {IF active # 0 THEN active ELSE current}
          /\ UNCHANGED <<life,run,bound,current,issued,writes,wire,requests,active,taken,refused,
                          transcript,evidence,ending,errors,success,violation,dispatches>>

Resolve == /\ requests # {} /\ requests' = {}
           /\ UNCHANGED <<life,run,bound,current,issued,writes,wire,active,taken,refused,
                           transcript,evidence,ending,errors,success,cancelled,violation,dispatches>>

Complete(natural,failed) ==
    /\ active = current /\ active' = 0
    /\ ending' = IF natural THEN ending \cup {current} ELSE ending
    /\ errors' = IF failed THEN errors \cup {current} ELSE errors
    /\ requests' = IF natural THEN requests ELSE {}
    /\ success' = IF natural /\ (~failed \/ Weak = "ignore-error") /\ current \in taken
                   THEN success \cup {current} ELSE success
    /\ UNCHANGED <<life,run,bound,current,issued,writes,wire,taken,refused,transcript,
                    evidence,cancelled,violation,dispatches>>

Close == /\ life = "active" /\ life' = "closing"
         /\ UNCHANGED <<run,bound,current,issued,writes,wire,requests,active,taken,refused,
                         transcript,evidence,ending,errors,success,cancelled,violation,dispatches>>
\* A worker reports the initial refusal before its exit, even on status 0.
\* Reconciliation of a missing run has no such evidence. A later Report
\* can refine the old row after a wake without touching the new command.
Exit(worker,clean) ==
    LET batch == IF worker /\ wire = "refusal" /\ Weak # "drop-refusal"
                 THEN {current} ELSE {}
        scope == IF run = 0 THEN issued ELSE {current}
        initialRefused == (refused \cup batch) \cap scope # {} /\ taken \cap scope = {}
        closing == life = "closing"
        effective == IF closing /\ (worker \/ Weak = "disconnect-ok") /\ Weak # "raw-close"
                     THEN TRUE ELSE worker /\ clean /\ (~initialRefused \/ Weak = "raw-refusal")
        attention == ~effective \/ ~closing
    IN /\ life # "ended" /\ wire # "receipt"
       /\ life' = "ended" /\ active' = 0 /\ requests' = {} /\ run' = run + 1
       /\ wire' = "exited" /\ refused' = refused \cup batch
       /\ late' = IF ~worker /\ wire = "refusal" THEN late \cup {current} ELSE late
       /\ violation' = (violation \/ (worker /\ wire = "refusal" /\ current \notin refused'))
       /\ success' = IF Weak = "exit-success" THEN success \cup {current} ELSE success
       /\ exitLog' = {<<worker,closing,initialRefused,clean,effective,attention>>}
       /\ UNCHANGED <<bound,current,issued,writes,taken,transcript,evidence,ending,errors,cancelled,dispatches,notified>>

LateReport(i) ==
    /\ i \in late
    /\ refused' = IF Weak = "ignore-late" THEN refused
                   ELSE refused \cup {IF Weak = "wrong-run" THEN current ELSE i}
    /\ notified' = IF Weak = "silent-refusal" THEN notified ELSE notified \cup {i}
    /\ late' = late \ {i}
    /\ violation' = (violation \/ (refused' \ refused # {i}))
    /\ UNCHANGED <<life,run,bound,current,issued,writes,wire,requests,active,taken,
                    transcript,evidence,ending,errors,success,cancelled,dispatches,exitLog>>

Local == (life = "ended" /\ UNCHANGED vars) \/ Bind \/ Submit \/ Recover \/ Take \/ Refuse \/ Cancel \/ Resolve \/ Close
        \/ (\E v \in {"full","partial","refusal"} : Write(v))
        \/ (\E k \in {"metadata","start","approval","end_turn","reject"} : Frame(k))
        \/ (\E n,f \in BOOLEAN : Complete(n,f))
ExitStep == \E w,c \in BOOLEAN : Exit(w,c)
Next == (Local /\ UNCHANGED <<late,notified,exitLog>>) \/ ExitStep \/ (\E i \in Ids : LateReport(i))
Spec == Init /\ [][Next]_vars /\ WF_vars(Take /\ UNCHANGED <<late,notified,exitLog>>) /\ WF_vars(ExitStep)
        /\ \A i \in Ids : WF_vars(LateReport(i))
LateSettles == \A i \in Ids : i \in late ~> (i \in refused /\ i \in notified)
ExitTruth == \A e \in exitLog :
    /\ (~e[1] => (~e[5] /\ e[6]))
    /\ (e[1] /\ e[2] => (e[5] /\ ~e[6]))
    /\ (e[1] /\ ~e[2] => (e[5] = (e[4] /\ ~e[3]) /\ e[6]))
OneDispatch == dispatches = Cardinality(issued)
TranscriptIsTaken == transcript = taken
EvidenceOnly == taken \subseteq evidence /\ evidence \subseteq writes /\ taken \cap refused = {}
OrderedAdmission == ~violation
CompletionProof == success = (taken \cap ending) \ errors
CancelUnblocked == (life = "active" /\ current \in Unconfirmed /\ current \notin cancelled) => ENABLED Cancel
ClosingDrains == life = "closing" ~> life = "ended"
=============================================================================
