RUNNING: review of #498 on cloud/base-tests9-c

- Both commits are rebased. The tests' `next()` refuses a recovered report of an interval a member asked to end.
- The spec has one excuse, `LostBy`; `review_r` (checks-j's order) passes, and the order #498 tells breaks `PrimarySource` with the rule out.
