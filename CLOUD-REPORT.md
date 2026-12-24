RUNNING

# Review of the synced writes (#452), base-wait14..base-sync15 at 027c63617

Found so far: FIX first. A synced io_uring write that reports a loss through a direct handle opened without O_DIRECT is followed by Linux's own truncate, which the daemon takes for a program's: it cuts what another node wrote and fsynced (scripted and on a real mount). And TestPlantedMountBugsFailTheMountsRun fails.
