--------------------------- MODULE SessionDispatch ---------------------------
EXTENDS Naturals, FiniteSets
CONSTANT Weak
\* One opening event, two concurrent callers, one retry after receipt loss.
\* Command numbers stand for fresh UUIDs. The opening event survives abort.
VARIABLES life, run, pending, provider, sent, waiting, accepted, lost, replies,
          receipt, resolved, wrong, stale, aborted
vars == <<life,run,pending,provider,sent,waiting,accepted,lost,replies,
          receipt,resolved,wrong,stale,aborted>>
Ids == 1..2
Origin == "turn A"
Active == IF aborted THEN "turn B" ELSE Origin
Choice(i) == IF i = 1 THEN "allow always" ELSE "reject"
Disposition(i) == IF Choice(i) = "allow always" THEN "accepted" ELSE "declined"

Init == /\ life = "active" /\ run = 0 /\ pending = TRUE /\ provider = TRUE
        /\ sent = 0 /\ waiting = {} /\ accepted = {} /\ lost = {}
        /\ replies = {} /\ receipt = 0 /\ resolved = {}
        /\ wrong = FALSE /\ stale = FALSE /\ aborted = FALSE

Answer == /\ life = "active" /\ pending /\ sent < 2
          /\ waiting = {} \/ Weak = "parallel"
          /\ sent' = sent + 1 /\ waiting' = waiting \cup {sent'}
          /\ UNCHANGED <<life,run,pending,provider,accepted,lost,replies,
                         receipt,resolved,wrong,stale,aborted>>

\* Acceptance is a provider fact even if the transport dies before Reply.
Execute(i) ==
    /\ i \in waiting \ replies /\ run = 0 /\ receipt # i
    /\ replies' = replies \cup {i}
    /\ accepted' = IF provider \/ Weak = "answer-twice"
                    THEN accepted \cup {i} ELSE accepted
    /\ provider' = FALSE
    /\ UNCHANGED <<life,run,pending,sent,waiting,lost,receipt,resolved,wrong,stale,aborted>>

Lose(i) ==
    /\ i \in waiting /\ receipt = 0
    /\ waiting' = waiting \ {i} /\ lost' = lost \cup {i}
    /\ pending' = IF Weak = "lose-clears" THEN FALSE ELSE pending
    /\ UNCHANGED <<life,run,provider,sent,accepted,replies,receipt,resolved,wrong,stale,aborted>>

\* Late receipts may land while a different command owns the same opening.
Reply(i) ==
    /\ i \in replies /\ waiting # {} /\ receipt = 0
    /\ i \in waiting \/ Weak = "reuse-command"
    /\ receipt' = i
    /\ replies' = replies \ {i}
    /\ UNCHANGED <<life,run,pending,provider,sent,waiting,accepted,lost,resolved,wrong,stale,aborted>>

BadEndClear ==
    /\ ~aborted /\ run = 0 /\ pending
    /\ aborted' = TRUE /\ pending' = FALSE /\ provider' = FALSE
    /\ UNCHANGED <<life,run,sent,waiting,accepted,lost,replies,receipt,resolved,wrong,stale>>

Settle(i) ==
    LET ok == receipt \in accepted
        write == ok /\ (run = 0 \/ Weak = "ignore-run")
                    /\ (pending \/ Weak # "require-pending")
        turn == IF Weak = "active-turn" THEN Active ELSE Origin
        result == IF Weak = "always-decline" THEN "declined" ELSE Disposition(i)
    IN /\ i \in waiting /\ receipt # 0
       /\ waiting' = waiting \ {i} /\ receipt' = 0
       /\ stale' = ~ok
       /\ pending' = (pending /\ IF ok THEN Weak = "keep-answered" ELSE Weak = "keep-stale")
       /\ resolved' = IF write THEN resolved \cup {<<i,turn,result>>} ELSE resolved
       /\ wrong' = (wrong \/ (receipt # i) \/ (ok /\ run = 0 /\ ~write) \/ (write /\ run # 0))
       /\ UNCHANGED <<life,run,provider,sent,accepted,lost,replies,aborted>>

Close == /\ life = "active" /\ life' = "closing"
         /\ UNCHANGED <<run,pending,provider,sent,waiting,accepted,lost,replies,
                        receipt,resolved,wrong,stale,aborted>>
Exit == /\ run = 0 /\ life' = "ended" /\ run' = 1
        /\ pending' = FALSE /\ provider' = FALSE
        /\ UNCHANGED <<sent,waiting,accepted,lost,replies,receipt,resolved,wrong,stale,aborted>>
Wake == /\ life = "ended" /\ life' = "active"
        /\ UNCHANGED <<run,pending,provider,sent,waiting,accepted,lost,replies,
                       receipt,resolved,wrong,stale,aborted>>

Step == Answer \/ BadEndClear \/ Close \/ Exit \/ Wake
        \/ \E i \in Ids : Execute(i) \/ Lose(i) \/ Reply(i) \/ Settle(i)
Finish == \E i \in Ids : Lose(i) \/ Settle(i)
Spec == Init /\ [][Step \/ UNCHANGED vars]_vars /\ WF_vars(Finish)
OneWaiter == Cardinality(waiting) <= 1
AtMostOnceAnswer == Cardinality(accepted) <= 1
ReceiptFence == ~wrong
RecordedAnswer == \A r \in resolved : r[1] \in accepted /\ r[2] = Origin /\ r[3] = Disposition(r[1])
StaleClears == stale => ~pending
ResolutionDeletes == resolved # {} => ~pending
LossPreserves == (lost # {} /\ ~aborted /\ run = 0 /\ resolved = {} /\ ~stale) => pending
WaitersDrain == waiting # {} ~> waiting = {}
=============================================================================
