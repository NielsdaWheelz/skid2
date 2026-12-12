-------------------------- MODULE SessionDispatch --------------------------
EXTENDS Naturals
CONSTANT Weak

\* One queued child report and one open permission request on its parent.
\* Idle and working have identical dispatch rules. Two clients race to answer.
Report == "child_report"
Answer == "answer"
Commands == {Report, Answer}
Keys == {"ans:a", "ans:b"}
Options == {"allow_once", "allow_always", "reject_once", "reject_always"}
Decision(opt) == IF opt \in {"allow_once", "allow_always"} THEN "accepted" ELSE "declined"

VARIABLES starting, online, blocking, delivery, answerKey, choice, disposition,
          permits, sends, applied, receipts
env == <<starting, online, blocking>>
claim == <<answerKey, choice, disposition>>
vars == <<env, delivery, claim, permits, sends, applied, receipts>>
Key(c) == IF c = Report THEN "msg:child" ELSE answerKey
Ready == ~starting /\ online /\ ~(blocking /\ disposition = "pending")

Init ==
    /\ starting = TRUE /\ online \in BOOLEAN /\ blocking \in BOOLEAN
    /\ delivery = [c \in Commands |-> IF c = Report THEN "queued" ELSE "none"]
    /\ answerKey = "none" /\ choice = "none" /\ disposition = "pending"
    /\ permits = {} /\ sends = [c \in Commands |-> 0] /\ applied = {}
    /\ receipts = [c \in Commands |-> "none"]

ParentStarted ==
    /\ starting /\ starting' = FALSE
    /\ UNCHANGED <<online, blocking, delivery, claim, permits, sends, applied, receipts>>
ToggleHost ==
    /\ online' = ~online
    /\ UNCHANGED <<starting, blocking, delivery, claim, permits, sends, applied, receipts>>

\* The transaction grants just this invocation a volatile right to send.
MarkDispatched(c) ==
    /\ delivery' = [delivery EXCEPT ![c] = "dispatched"]
    /\ permits' = permits \cup {c}
    /\ UNCHANGED <<env, sends, applied, receipts>>
DispatchReport ==
    /\ (delivery[Report] = "queued" \/ (Weak = "replay-ambiguous" /\ delivery[Report] = "ambiguous"))
    /\ Ready /\ MarkDispatched(Report) /\ UNCHANGED claim
ClaimAnswer(k, opt) ==
    /\ delivery[Answer] = "none" /\ disposition = "pending" /\ online /\ ~starting
    /\ MarkDispatched(Answer) /\ answerKey' = k /\ choice' = opt
    /\ disposition' = IF Weak = "resolve-on-claim" THEN Decision(opt) ELSE "pending"

\* Exact retry reads the existing row, even offline; mutant replays ambiguous answers.
RetryAnswer(k, opt) ==
    /\ k = answerKey /\ opt = choice
    /\ IF Weak = "replay-answer" /\ online /\ delivery[Answer] = "ambiguous"
       THEN MarkDispatched(Answer) /\ UNCHANGED claim
       ELSE UNCHANGED vars

Send(c) ==
    /\ online /\ c \in permits /\ sends[c] < 2
    /\ permits' = permits \ {c}
    /\ sends' = [sends EXCEPT ![c] = @ + 1]
    /\ applied' \in {applied, applied \cup {c}}
    /\ UNCHANGED <<env, delivery, claim, receipts>>

LoseReceipt ==
    /\ "dispatched" \in {delivery[c] : c \in Commands}
    /\ delivery' = [c \in Commands |-> IF delivery[c] = "dispatched"
                                     THEN "ambiguous" ELSE delivery[c]]
    /\ permits' = {}
    /\ UNCHANGED <<env, claim, sends, applied, receipts>>

Observe(c, evidence) ==
    /\ delivery[c] \in {"dispatched", "ambiguous"}
    /\ evidence = Key(c) \/ (Weak = "unkeyed-ack" /\ c = Report /\ evidence = "turn-start")
    /\ delivery' = [delivery EXCEPT ![c] = "acked"]
    /\ permits' = permits \ {c}
    /\ receipts' = [receipts EXCEPT ![c] = evidence]
    /\ disposition' = IF c # Answer THEN disposition
                      ELSE IF Weak = "misclassify-always" /\ choice = "allow_always"
                           THEN "declined" ELSE Decision(choice)
    /\ UNCHANGED <<env, answerKey, choice, sends, applied>>

Next ==
    \/ ParentStarted \/ ToggleHost \/ DispatchReport \/ LoseReceipt
    \/ \E k \in Keys, opt \in Options : ClaimAnswer(k, opt) \/ RetryAnswer(k, opt)
    \/ \E c \in Commands : Send(c) \/
           \E e \in {Key(a) : a \in applied} \cup {"msg:other", "turn-start"} : Observe(c, e)
Spec == Init /\ [][Next]_vars /\ WF_vars(DispatchReport) /\ WF_vars(LoseReceipt)

AtMostOnceAnswer == sends[Answer] <= 1
NoSilentReplay == sends[Report] <= 1
OnlyMatchingResultAcks ==
    \A c \in Commands : delivery[c] = "acked" => (c \in applied /\ receipts[c] = Key(c))
NoStrandedProviderOnCrash ==
    Answer \notin applied /\ Answer \notin permits => disposition = "pending"
AllowAlwaysRecordedAccepted ==
    choice = "allow_always" /\ delivery[Answer] = "acked" => disposition = "accepted"
WriteAhead == [][\A c \in Commands : sends'[c] > sends[c] => delivery[c] = "dispatched"]_vars
ChildReportDeferred == [][delivery[Report] = "queued" /\ ~Ready => delivery'[Report] = "queued"]_vars
ReadyReportDrains == (<>[]Ready) => <>(delivery[Report] # "queued")
DispatchSettles == \A c \in Commands : (delivery[c] = "dispatched") ~> (delivery[c] \in {"acked", "ambiguous"})
=============================================================================
