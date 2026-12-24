RUNNING. Recording 1 is a bug of the product, on main today: an fsync answered 0 for writes that were lost with a deleted file. `6847328d` (#504), already in this base, fixes it; main lacks it.

- `recall-truncate-493540121-2`: the check is right. The file's last name was removed, the session was fenced and the owner freed the file; the client's FSYNC found it gone and answered 0 with writes no commit carried.
  The failing test and the fix are in this base: `TestASyncOfAFreedFileReportsTheWritesLostWithIt` (`internal/fsclient/gonefile_test.go`).
- `recall-mixed-493540098-3`: the record is wrong. A commit of the mount's own, sent again after a lost answer, failed its check because its first copy had landed, and was recorded as "changed nothing".

The proofs and the correction of the second are under way.
