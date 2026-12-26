# disklog, fix round: handoff
Branch wip/disklog on 05fb4e19f.

## A. The commit the landing waits for: 9c08864dba00cae89b1a1182aa810b8e4f9bc7b2
One commit on 05fb4e19f, amended from 8abb982d7; message corrected (what stays open is not always loud).
- Blocker 1: `h.dead < h.lo` is gone from strayDead. It was there for a place whose record cannot be the named one, "outside its range". Below the
  range it adds nothing: the lane went on in front of the place, the named LSN is missing, so the same start loses it anyway.
  Walk, run: all 16 layouts, depth 1 and 2, two and three bad headers, no or one rotted record (chunk or Raft): 63,087 starts, 0 silent, 0 refused
  without rot. The same with the rot in one of the bad records: 50,402 starts, 0. The review's 12 shapes with a second start that fails otherwise:
  0 silent, refusals as before (d4b, d4raft 22+26, d1ccc 1+1).
- Blocker 2: `landed` is a set filled as the lanes are scanned. 4,096 bad blocks, 16,000 records: starts 2 and 3 took 0.69 to 0.72 s (05fb4e19f 0.64 to 0.66 s
  on the same machine, single runs up to 0.76 s); 21 s before.
- Tests: stray_headers_test.go. Finding 6 (cubic fillHole): not touched.
- recovery.go is on the size allowlist, so `window` moved to recovery_held.go and the allowance went down to 1035.
- Checks on exactly that commit, all run, all pass: lint (MODEL_GATE_BASE=05fb4e19f), vet, sizes; internal/disklog whole; 100 fresh seeds from 6292340870 of each of
  10 seeded tests of internal/disklog and 10 of internal/chunkstore (sticky-bad and rot runs on both disk kinds, lost-record restarts, give-ups, crash oracle,
  rebuild, cleaner crashes). READY TO LAND. Not run: TLC and conformance traces (no spec and no traced step changed), internal/node.
