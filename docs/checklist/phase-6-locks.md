# Phase 6: locks

Continues [Phase 6: file frontend](phase-6.md#phase-6-file-frontend), whose items these need.

**Locks**

- [x] **flock and whole-file locks** (component, `internal/fsclient`, `internal/meta`)
- [x] **A lock key leaked by an interrupted resend** (component, `internal/fsclient`)
- [ ] **A dead daemon's late lock Put** (component, `internal/fsclient`, `models/sessions`). Needs **A lock key leaked by an interrupted resend**. A dead daemon's lock `Txn` that puts a key and commits after its successor's settling read the file's keys leaves a key no owner holds until the session ends, holding out every other node; the seeded lock run drops such a `Txn` rather than land it late. The settling could end in a `Txn` that checks the keys it read, which the group's log orders after any `Txn` the predecessor's connection delivered before the successor's replaced it, so a Put committed first fails that check and the settling reads again. That rests on Raft's log order and on `internal/driver/tcp` replacing a peer's connection, and the sessions model has no late Put to check it against. Tests must show: the seeded lock run landing a dead daemon's Puts late with no key left once healed, and the sessions model's late Put.
- [ ] **Two mounts of one volume under one session** (component, `internal/fsclient`, `internal/node`, `cmd/rock-solid`). Needs **flock and whole-file locks**. A node's mounts share its session, so two mounts of one volume on one node, as two static PVs naming it or two `rock-solid mount`s give (the CSI stages a volume once per node), write the same lock key: neither sees the other's owners, both can take a file exclusive, and the first to release deletes the key the other still holds. The node mounts a volume once and answers a second mount of it with a bind mount of the first. Tests must show: two mounts of one volume on one node excluding each other's locks (`TestTwoMountsOfOneVolumeShareTheirLocks`), and on a box mount `flock -n` refused through the second.
- [x] **flock and `fcntl` locks kept apart** (component, `internal/fsclient`, `internal/meta`, `models/sessions`)
- [x] **OFD locks freed at their open file's last close** (component, `internal/fsclient`, `internal/frontend/fuse`)
- [x] **The seeded lock run takes flocks** (component, `internal/fsclient`)
- [x] **A flock conversion drops its old lock first** (component, `internal/fsclient`)
- [x] **A lock waiting across a session change leaves no key** (component, `internal/fsclient`)
- [x] **A lock held out by an owner across a session change is answered** (component, `internal/fsclient`)
- [x] **SQLite writers starting together on two nodes get through** (component, `internal/fsclient`)
- [x] **A mount adopted without cluster locks says so** (component, `internal/fsclient`, `cmd/rock-solid`)
- [x] **A process relying on a lock its fence lost changes nothing** (component, `internal/fsclient`, `internal/frontend/fuse`, `internal/ops`, `models/sessions`)
- [ ] **A late SETATTR answer after a lock's grant** (component, `internal/frontend/fuse`, `models/appendpage`, issue #736). The kernel takes the answer of a `chmod`, `chown`, `truncate` or `link` unchecked, so one answered before another node changed the file, whose thread wakes after the grant here, brings the old size back ([What it leaves open](../design/lock-page-drop.md#what-it-leaves-open)). Tests must show: a kernel test that stops such a thread between its answer and its wake, and the lock's holder reading the whole file and losing no record; no hang with a write, a truncate or a killed daemon in the wait.
- [ ] **A reader asleep through a whole grant** (component, `internal/frontend/fuse`, `models/appendpage`, issue #741). A thread of a process without the lock that stored the file's size before the other node let go of the lock, and runs again only once this node's holder has appended, zeroes the record before its `WRITE` is sent ([What it leaves open](../design/lock-page-drop.md#what-it-leaves-open); `neg-sleeps`). Tests must show: a kernel test that stops such a thread there, and the record stored as written.
