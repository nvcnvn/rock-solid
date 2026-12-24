RUNNING

Review of cloud/base-ctl11 (#461). First finding, BLOCKING: a cut that comes back within 8.5 s keeps a dead disk up without end
(`TestADeadDiskGoesDownInEveryStateThatLasts`, `TestWritesOfADeadPrimaryGoOnThoughTheLeaderStandsStillNowAndThen`, both failing).
