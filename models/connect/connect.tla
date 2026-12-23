------------------------------- MODULE connect -------------------------------
\* What one loop sends another keeps its order across the connections it opens. TCP orders the bytes
\* of one connection only: when a connection breaks and its sender dials again, the first one's
\* bytes can still wait in the receiver's kernel, or in the network, and be read after the second's.
\* A protocol above that took a message of the first for a new one would do an old thing again: a
\* lock let go of would be held, a file closed twice (docs/design/modularity.md, Runtime in Go).
\*
\* Two rules keep the order. A sender writes nothing on a connection it opened but its hello until
\* it hears the peer's, so a connection the peer has not named yet carries no message; and a
\* connection the peer names ends the one before it, whose bytes left unread are dropped.
\*
\* The sender's process may die and another start under its name: to the receiver that is one more
\* dial, so a dial here is either. Left out: a dial from both sides at once, where one of the two
\* connections is closed before it carries a message; and what the receiver sends back, which its
\* sender reads from the one connection it has.
EXTENDS Integers, Sequences

CONSTANTS
    Dials,          \* the most connections the sender opens
    Msgs            \* the most messages it sends, numbered in the order sent

CONSTANTS
    WaitsForHello,  \* a message waits until the peer's hello is heard on the connection
    EndsOlder       \* the connection the peer names ends the one before it

VARIABLES
    dial,           \* the sender's connection, 0 before the first
    heard,          \* the peer's hello was heard on it
    sent,           \* the last message sent
    wire,           \* per connection, what was written and not yet read
    end,            \* per connection, the receiver's end: "new", "named" or "closed"
    last,           \* the newest message received
    late            \* a message was received after one sent later

vars == <<dial, heard, sent, wire, end, last, late>>

Conns == 1 .. Dials
Hello == 0

TypeOK ==
    /\ dial \in 0 .. Dials
    /\ heard \in BOOLEAN
    /\ sent \in 0 .. Msgs
    /\ wire \in [Conns -> Seq(0 .. Msgs)]
    /\ end \in [Conns -> {"new", "named", "closed"}]
    /\ last \in 0 .. Msgs
    /\ late \in BOOLEAN

Init ==
    /\ dial = 0
    /\ heard = FALSE
    /\ sent = 0
    /\ wire = [c \in Conns |-> <<>>]
    /\ end = [c \in Conns |-> "new"]
    /\ last = 0
    /\ late = FALSE

\* The connection before, if any, is given up: what was written on it stays on its way.
Dial ==
    /\ dial < Dials
    /\ dial' = dial + 1
    /\ heard' = FALSE
    /\ wire' = [wire EXCEPT ![dial + 1] = <<Hello>>]
    /\ UNCHANGED <<sent, end, last, late>>

Send ==
    /\ dial > 0
    /\ WaitsForHello => heard
    /\ sent < Msgs
    /\ sent' = sent + 1
    /\ wire' = [wire EXCEPT ![dial] = Append(@, sent + 1)]
    /\ UNCHANGED <<dial, heard, end, last, late>>

\* The receiver names c by its hello and answers with its own.
Name(c) ==
    /\ end[c] = "new"
    /\ wire[c] # <<>>
    /\ wire' = [wire EXCEPT ![c] = Tail(@)]
    /\ end' = [d \in Conns |-> IF d = c THEN "named"
                               ELSE IF EndsOlder /\ end[d] = "named" THEN "closed" ELSE end[d]]
    /\ UNCHANGED <<dial, heard, sent, last, late>>

\* The answer reaches the sender only on the connection it still has.
Hear ==
    /\ dial > 0
    /\ ~heard
    /\ end[dial] = "named"
    /\ heard' = TRUE
    /\ UNCHANGED <<dial, sent, wire, end, last, late>>

Receive(c) ==
    /\ end[c] = "named"
    /\ wire[c] # <<>>
    /\ late' = (late \/ Head(wire[c]) < last)
    /\ last' = IF Head(wire[c]) > last THEN Head(wire[c]) ELSE last
    /\ wire' = [wire EXCEPT ![c] = Tail(@)]
    /\ UNCHANGED <<dial, heard, sent, end>>

\* c fails at the receiver, with what it had not read.
Fail(c) ==
    /\ end[c] # "closed"
    /\ c <= dial
    /\ end' = [end EXCEPT ![c] = "closed"]
    /\ wire' = [wire EXCEPT ![c] = <<>>]
    /\ UNCHANGED <<dial, heard, sent, last, late>>

Next ==
    \/ Dial
    \/ Send
    \/ Hear
    \/ \E c \in Conns : Name(c) \/ Receive(c) \/ Fail(c)

Spec == Init /\ [][Next]_vars

\* No message is received after one sent later.
InOrder == ~late
=============================================================================
