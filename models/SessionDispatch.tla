-------------------------- MODULE SessionDispatch --------------------------
EXTENDS Naturals
CONSTANT Weak
Clients == {"a", "b"}
Options == {"allow_once", "allow_always", "reject_once", "reject_always"}
Decision(opt) == IF opt \in {"allow_once", "allow_always"} THEN "accepted" ELSE "declined"

\* One parent starts with an interaction and a deferred report. Clients can
\* observe the same pending row before either provider command completes.
VARIABLES phase, online, blocking, report, sends, sentEarly, pending,
          candidates, accepted, choice, disposition, receipt
vars == <<phase, online, blocking, report, sends, sentEarly, pending,
          candidates, accepted, choice, disposition, receipt>>
Ready == phase = "active" /\ online /\ ~(pending /\ blocking)

Init ==
    /\ phase = "starting" /\ online \in BOOLEAN /\ blocking \in BOOLEAN
    /\ report = TRUE /\ sends = 0 /\ sentEarly = FALSE
    /\ pending = TRUE /\ candidates = {} /\ accepted = {} /\ choice = "none"
    /\ disposition = "pending" /\ receipt = "none"

Start ==
    /\ phase = "starting" /\ phase' = "active"
    /\ UNCHANGED <<online, blocking, report, sends, sentEarly, pending,
                   candidates, accepted, choice, disposition, receipt>>
ToggleHost ==
    /\ online' = ~online
    /\ UNCHANGED <<phase, blocking, report, sends, sentEarly, pending,
                   candidates, accepted, choice, disposition, receipt>>

\* Pop and publish once. A lost delivery has no durable replay state.
Drain ==
    /\ (Ready \/ Weak = "early-drain") /\ report /\ sends < 2
    /\ report' = (Weak = "keep-report") /\ sends' = sends + 1 /\ sentEarly' = ~Ready
    /\ UNCHANGED <<phase, online, blocking, pending, candidates, accepted, choice, disposition, receipt>>

Request(c) ==
    /\ online /\ pending /\ phase # "exited" /\ c \notin candidates
    /\ candidates' = candidates \cup {c}
    /\ UNCHANGED <<phase, online, blocking, report, sends, sentEarly, pending,
                   accepted, choice, disposition, receipt>>
ProviderAccept(c,opt) ==
    /\ c \in candidates /\ pending /\ c \notin accepted
    /\ (accepted = {} \/ Weak = "double-answer")
    /\ accepted' = accepted \cup {c} /\ choice' = opt /\ receipt' = "ok"
    /\ UNCHANGED <<phase, online, blocking, report, sends, sentEarly, pending,
                   candidates, disposition>>
Settle ==
    /\ pending /\ receipt = "ok" /\ disposition = "pending"
    /\ pending' = (Weak = "keep-interaction")
    /\ disposition' = IF Weak = "misclassify-always" /\ choice = "allow_always"
                      THEN "declined" ELSE Decision(choice)
    /\ UNCHANGED <<phase, online, blocking, report, sends, sentEarly,
                   candidates, accepted, choice, receipt>>
\* The provider accepted the answer, but the hub never received its receipt.
LoseReceipt ==
    /\ receipt = "ok" /\ pending /\ receipt' = "lost" /\ candidates' = {}
    /\ UNCHANGED <<phase, online, blocking, report, sends, sentEarly, pending,
                   accepted, choice, disposition>>

\* A retry after a new preflight receives INTERACTION_NOT_PENDING. The provider
\* does not return the earlier disposition. Deleting the row makes Drain eligible.
RetryStale(c) ==
    /\ online /\ pending /\ receipt = "lost" /\ c \in candidates
    /\ receipt' = "refused" /\ pending' = (Weak = "ignore-stale")
    /\ disposition' = IF pending' THEN disposition ELSE "unknown"
    /\ UNCHANGED <<phase, online, blocking, report, sends, sentEarly,
                   candidates, accepted, choice>>
Cancel ==
    /\ pending /\ accepted = {} /\ disposition = "pending"
    /\ disposition' = "cancelled" /\ pending' = (Weak = "keep-interaction")
    /\ UNCHANGED <<phase, online, blocking, report, sends, sentEarly,
                   candidates, accepted, choice, receipt>>
Exit ==
    /\ phase # "exited" /\ phase' = "exited" /\ pending' = FALSE /\ report' = FALSE
    /\ disposition' = IF pending THEN "expired" ELSE disposition
    /\ UNCHANGED <<online, blocking, sends, sentEarly, candidates, accepted, choice, receipt>>

Next == Start \/ ToggleHost \/ Drain \/ LoseReceipt \/ Settle \/ Cancel \/ Exit
        \/ \E c \in Clients : Request(c) \/ RetryStale(c) \/ (\E opt \in Options : ProviderAccept(c,opt))
Spec == Init /\ [][Next]_vars /\ WF_vars(Drain)

RetryClearsStaleRow == receipt = "refused" => ~pending
AtMostOnceAnswer == accepted # Clients
ResolutionDeletes == (disposition = "pending") = pending
AllowAlwaysRecordedAccepted == choice = "allow_always" => disposition # "declined"
AtMostOnceReport == sends <= 1
DrainedWhenReady == ~sentEarly
ReadyReportDrains == (<>[]Ready) => <>~report
=============================================================================
