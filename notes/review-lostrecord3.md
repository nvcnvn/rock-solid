From the coordinator, 19:35: a seed for your change, from a random round. It fails on main, on stack 4 and **still with the change you review** (cloud/base-lostrecord3's tip, stack5 087aceb0e):
```
go test ./internal/chunkstore -run '^TestRotAmongFaultsIsRepairedOrTrulyLost$' -seed 883440314 -seeds.first=883440000
```
"no acknowledged version is ever dropped": write 96 is acknowledged as 4.1 with disks 1 to 4 logging it. In the next interval disk 4 reports "3.20 whole, log 3.20" and says nothing of a loss, so the primary's decision keeps 3.20, though disks 1, 2 and 3 hold 4.1 whole. It looks like the silent loss this change is to end.
Please: (1) say how disk 4 comes to report 3.20 without a word: a record rot destroyed and a start that passed over it, `Store.unbroken` as in your draft, or something else; (2) whether the fix you propose cures it, or it is a cause of its own; (3) it passes on cloud/base-delete7-c (stack 7) and later: by a cure there, or by other events? A scripted test of it, by the seed-bug skill, if you have the time; else the steps in words. Put it in your report under a heading of its own.
