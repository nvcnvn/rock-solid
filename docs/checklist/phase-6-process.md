# Phase 6: process wiring

Continues [Phase 6: file system test runs](phase-6-testing.md#phase-6-file-system-test-runs), whose runs reach only what runs as a sans-IO machine; these items move a process's wiring into one.

**Process wiring**

- [x] **Process wiring as a sans-IO machine** (component, `internal/node`, `cmd/rock-solid`)
- [x] **A stopped client process resumes with its locks left** (test, `internal/node`)
- [ ] **The adoption run drives `node.Process`** (test, `internal/fsclient`, `internal/node`). Part of **Process wiring as a sans-IO machine**. The fsclient adoption run's daemon has no `node.Node`: it scripts its sessions (a counter, a fence, `renew`), so `renew` still copies the pass's resume order by hand. Either `node.Process` takes its node behind an interface (grants, sessions, session, settled, event, fence, table fetch, grants due) and the run's daemon becomes that node, or the run moves onto the nodes run's control plane; `internal/fsclient`'s tests cannot import `internal/node`, which imports fsclient, so the run lives where it can drive both. Tests must show: `TestTheMountsAdoptionRunKeepsItsInvariants` driving `node.Process` with `renew`'s copy deleted, and failing with 622581ce's leading session handoff planted.
- [ ] **Device mail and merge and cleaner jobs in one machine** (component, `internal/node`, `cmd/rock-solid`). Part of **Process wiring as a sans-IO machine**. A device loop's mail and the merge and cleaner jobs it runs off the loop and mails back are decided twice, in `cmd/rock-solid`'s `deviceMachine` and the nodes run's `devMachine`. `node.DeviceLoop` decides them and outputs the jobs to run, as `node.Process` does a mount's steps, and both drivers run its steps. Tests must show: `TestADeviceLoopsJobsAreMailedBackToIt`, a seeded run of a device loop's merge and cleaner jobs ending in seeded orders with mail in flight, each job's end taken on its own device loop and none after the loop stopped.
- [x] **A plant for the stopped storage process** (test, `internal/node`)
- [x] **A restarted holder is handed the mount again** (component, `internal/node`, `cmd/rock-solid`)
