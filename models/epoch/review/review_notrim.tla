---- MODULE review_notrim ----
\* review: the plans of the trimming configurations with no Trim step, unsplit: what a removed configuration held.
EXTENDS epoch_split
NoTrimTrimmed == \A d \in Disk : wm[d] = {}
SpecNoTrim == Init /\ [][Next /\ \A d \in Disk : wm'[d] = {}]_vars
\* the plans of ci-resend-recovered-late, which e96e9196d removed, as they were
OldLatePlans == {Plan(<<Mark(2, "down"), Mark(2, "up"), Rot(1)>>, <<Resend[1]>>, {"lose", "late"})}
TrimRecovered == {x \in TrimPlans : x.m # <<>>}
SecondOf(x) == [x EXCEPT !.w = <<Partial2[2]>>]
TwoSecond == WithFlags({SecondOf(RefillSecond)}, {"past", "late"})
====
