#!/bin/bash
setsid python3 /home/user/lab/warm.py $1 >/dev/null 2>&1 </dev/null & echo $! >/home/user/lab/run/warm.$(basename $1)
