RUNNING. So far: DO NOT LAND: a resent truncate or `O_TRUNC` open can end the claim of a write acknowledged after the cut, and an fsync of it returns 0 without it.

`TestAWriteMadeBetweenTheReadsAfterAResentCutStaysThoughTheModeChanges` (`internal/fsclient/reviewresend3_test.go`) shows it, and passes with the rule off. The long checks still run.
