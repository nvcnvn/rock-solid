RUNNING: the six seeds of #502 pass on both branches' traces; the wide seeds and the models are still running.

| Seed | What it was | Commit |
| --- | --- | --- |
| 109, 117 | (c) the owner forgets a mount that closed the file during a drain, also once it is back | models/purge: a drain forgets a node that closed the file |
| 128 on main | (c) a mount answers an old owner's ask before it re-registers | the same |
| 128 on base-stack-e | (b) a truncate up that found the file already as long never ended in the check | a truncate up that finds the file already as long ends |
| 640108627 | (b) an open that a fenced session, not told yet, still sends | an open that a fenced session still sends |
| 640108625 | the check tried every order of ten commits | TLC no longer tries every order |
| 640108618 | on main: explained by base-stack-e's own change of the check; on base-stack-e: 2^17 sets of chunks tried | TLC no longer tries every order |
