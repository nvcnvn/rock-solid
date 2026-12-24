RUNNING

# The runs our models refused: rebased on base-stack-h and reviewed

So far: no wrong run among those the commits now allow. Checks are under way. Two things the coordinator should know now:

- **The base fails a test of `internal/fsclient`**: `TestTheAdversaryCatchesAReadPastAWrite` finds no seed from 957 to 1057, nor from 1058 to
  1158. `origin/main` passes it, at seed 1036. So a commit of base-stack-h hides that plant, and its gate will be red. Not from these commits.
- **Open in the code, older than these commits**: a disk the group left that restarts under a later write in flight serves neither write, so
  an acknowledged write can stay unfound though a disk holds it whole.
