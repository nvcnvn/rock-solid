READY PART 1: #522's fix stands by itself on cloud/base-batch1225v, without the pages: two commits, the model and the fix. Issue #522 names one way to the loss; a likelier one, which restarts nothing, is fixed with it.

# #522: a missing list that waited is logged behind the PG's writes

A member that lacks the table a list names keeps the list for up to 8 s. The PG goes on, and the member logs the list behind the writes. Its next replay settles the chunk below them, and its veto drops an acknowledged write on every disk.

| Way there | Needs | Test, failing on the base |
| --- | --- | --- |
| A copy of the same list, sent again after a second under a newer table | An acknowledgment that takes over a second, and a table one member gets late. **Nothing restarts, every link in order** | `TestACopyOfAListThatWaitedForATableIsNotLoggedBehindAWrite` |
| The list of an earlier peering of the interval, as in #522 | The primary restarts on a table older than the one it ran on. The control plane's leader sends none since 9503b77be (epochs.md, Restarts), so it takes a voter of an older release (read) | `TestAListOfAnEarlierDecisionIsNotLoggedBehindAWrite` |

**The rule:** a member takes a list only of the newest peering it heard an ask of, and only acknowledges a copy of the last one it logged (`replica_heard.go`). The review's fix, dropping a lost peer's waiting lists, leaves the first way open, where no connection breaks (read).

**The model:** peerpages has a write after activation and the invariant `BeforeWrites`. Without either rule TLC finds the loss: `neg-list-twice`, `neg-older-list`.

## For landing

- The model commit is that of the pages. Its negatives whose Go rules come with the pages are "open" in model-rules.tsv, against a new item in docs/checklist/later.md, which the pages commit removes: before, lint refused this commit by itself.
- `TestPlantedReadAfterFailBreaksTheLockRead` found its bug by a scan of seeds and no longer does, as messages move. The pages had a script in its place; it moved here.

## Checks, on this branch's code

| Check | Result | Time |
| --- | --- | --- |
| lint, base at cloud/base-batch1225v | pass; no vulnerability check, its host is not reachable here | about 7 min |
| internal/chunkstore whole | 1,249 pass; the one failure was the scan above, whose script passes | about 60 min beside other runs |
| `scripts/models.sh ci peerpages`, same spec | pass, ten negatives break what they name | 55 s |
| 13 seeded chunkstore runs with restarts, splits or lost records, 150 fresh seeds each from 6041100 | 1,950 seeds pass | 805 s |
| Epoch conformance: scripted, resend seeds 10 from 6041200 | pass | 566 s |
| The same: primary changes and replacements, seeds 0 to 39 | pass | 775 s |
| internal/fsclient whole, internal/node whole | 909 and 227 tests pass | about 11 min |

Not run on this branch alone: internal/meta, cmd/rock-solid. They pass with the pages, on cloud/pagesfix6-d.
