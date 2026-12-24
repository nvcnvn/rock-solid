A simpler case of #525, and it fails on main and on your base (d9af85a15): `go test ./internal/node -run '^TestTheSwarmRunKeepsItsInvariants$' -seed 96821304`. Start from this one: you don't need base-delete7-c to replay.

**Main has it** (ded3327aa), with a simpler history. One client alone uses the name `t5`:

    go test ./internal/node -run '^TestTheSwarmRunKeepsItsInvariants$' -seed 96821304

    client 5: rename t5 to s1 from 24458763 to 24493477, answered [0 232 0 0]
    client 5: open t5 from 24493477 to 24500105, answered [2 0 0 0]
    client 5: create t5 from 24637581 to 73552332, answered [17 0 0 0]

The name is free, nobody else touches it, and the create answers EEXIST after 49 s. In that time the daemon of its mount was killed more than once, so a call that outlives two restarts, or a second lapse, is the first thing to look at.
