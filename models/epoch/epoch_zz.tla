---- MODULE epoch_zz ----
EXTENDS epoch
ZA == {[StayStale EXCEPT !.w = <<Partial2[1]>>]}
ZB == StayStalePlans
ZC == {[x EXCEPT !.w = Partial2, !.f = {}] : x \in StayStalePlans}
ZD == {StayStale}
====
