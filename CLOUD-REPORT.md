RUNNING: neither recording is a bug of the product; the check is fixed and takes both. The last runs are under way.

- `recall-mixed-26-2`: no program reads what it should not. The dead client's bytes were zeroed before the commit; the bytes shown are of a client that died after it answered the settle, which the design allows.
- `recall-truncate-25-2` (your note of 18:20): no program reads cut bytes. The check had let a truncate cut the file that its client was refused; by the owner's record the file never had that size.

Commits: the two below this one. The same two on `cloud/base-wait14`, conflicts resolved: `cloud/growpast-wait14-b`.
