-------------------------- MODULE SessionDispatch --------------------------
CONSTANT Weak
VARIABLES pending, accepted, disposition, receipt

Options == {"allow_always", "reject"}
Init == pending = TRUE /\ accepted = "none" /\ disposition = "pending" /\ receipt = "none"

ProviderAccept(opt) ==
    /\ pending /\ (accepted = "none" \/ Weak = "double-answer")
    /\ (Weak = "drop-reject-answer" => opt = "allow_always")
    /\ accepted' = (IF accepted = "none" THEN opt ELSE "double")
    /\ receipt' = opt /\ UNCHANGED <<pending, disposition>>

Settle ==
    /\ (Weak = "settle-requires-pending" => pending) /\ receipt \in Options
    /\ pending' = (pending /\ Weak = "keep-interaction") /\ receipt' = "none"
    /\ disposition' = (CASE receipt = "allow_always" -> (IF Weak = "misclassify-always" THEN "declined" ELSE "accepted")
                         [] OTHER -> (IF Weak = "misclassify-reject" THEN "accepted" ELSE "declined"))
    /\ UNCHANGED accepted

LoseReceipt ==
    /\ (Weak = "no-post-clear-loss" => pending) /\ receipt \in Options
    /\ Weak # "drop-lose-receipt"
    /\ pending' = (pending /\ Weak # "lose-clears-pending") /\ receipt' = "lost"
    /\ disposition' = (IF pending THEN "pending" ELSE "unknown")
    /\ accepted' = (IF pending /\ Weak # "loss-forgets-acceptance" THEN "allow_always" ELSE "none")

RetryStale ==
    /\ pending /\ receipt = "lost" /\ Weak # "drop-stale-retry"
    /\ pending' = (Weak = "ignore-stale") /\ disposition' = "unknown"
    /\ accepted' = "none" /\ UNCHANGED receipt

BadEndClear ==
    /\ pending /\ receipt \in Options /\ pending' = FALSE
    /\ receipt' = (CASE Weak = "bad-end-drops-answer" -> "none"
                     [] Weak = "bad-end-swaps-answer" -> "reject"
                     [] Weak = "bad-end-loses-answer" -> "lost"
                     [] OTHER -> receipt)
    /\ UNCHANGED <<accepted, disposition>>

Exit ==
    /\ disposition = "pending" /\ (Weak = "no-post-clear-exit" => pending)
    /\ (Weak = "no-lost-receipt-exit" => receipt # "lost")
    /\ pending' = FALSE /\ disposition' = "aborted"
    /\ receipt' = (IF Weak = "exit-keeps-receipt" THEN receipt ELSE "none")
    /\ accepted' = (IF Weak = "cancel-always" THEN accepted ELSE "none")

Done == disposition # "pending" /\ UNCHANGED <<pending, accepted, disposition, receipt>>
Next == (\E opt \in Options : ProviderAccept(opt)) \/ Settle \/ LoseReceipt \/ RetryStale
        \/ BadEndClear \/ Exit \/ Done

RetryClearsStaleRow ==
    (pending /\ receipt = "lost") => ENABLED (Next /\ ~pending' /\ disposition' = "unknown")
AtMostOnceAnswer ==
    accepted # "double" /\ ((pending /\ receipt = "lost") => accepted \in Options)
ResolutionDeletes == (disposition # "pending") => ~pending
AllowAlwaysRecordedAccepted ==
    /\ ((pending /\ accepted = "none") => \A opt \in Options :
          ENABLED (Next /\ pending' /\ accepted' = opt /\ receipt' = opt /\ disposition' = "pending"))
    /\ ((accepted \in Options /\ disposition # "pending") =>
          ((accepted = "allow_always" /\ disposition = "accepted")
           \/ (accepted = "reject" /\ disposition = "declined")))
AcceptedPreserved ==
    /\ ((disposition = "pending") =>
          ENABLED (Next /\ ~pending' /\ disposition' = "aborted" /\ receipt' = "none"))
    /\ ((accepted \in Options /\ disposition = "pending" /\ receipt # "lost") =>
          (receipt = accepted /\ ENABLED (Next /\ disposition' \in {"accepted", "declined"})
           /\ ENABLED (Next /\ pending' = pending /\ receipt' = "lost"
                       /\ disposition' = (IF pending THEN "pending" ELSE "unknown"))
           /\ (pending => ENABLED (Next /\ ~pending' /\ receipt' = accepted /\ disposition' = "pending"))))
=============================================================================
