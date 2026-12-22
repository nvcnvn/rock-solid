--------------------------- MODULE epoch_return_then ---------------------------
\* epoch_return, with the other member marked in maintenance once the first is
\* back from its own mark: the returned member then serves alone, so a write it
\* missed and has not recovered shows as lost.
EXTENDS epoch_return

ThenOtherPlans == {[MaintReturn(3, "stop2") EXCEPT !.m = Append(@, Mark(2, "maint"))]}
=============================================================================
