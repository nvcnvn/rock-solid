---------------------------- MODULE lockwriters ----------------------------
\* recall in which only the lock's holder writes: a state constraint for configurations about what a
\* holder leaves behind.
EXTENDS recall

OnlyHoldersWrite == \A w \in hist.acked : lk = w.n \/ fenced[w.n]

=============================================================================
