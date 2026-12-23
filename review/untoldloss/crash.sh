#!/bin/bash
# crash.sh V: kill -9 of the client daemon, then its successor
cd /home/user/lab; p=$(cat run/$1.pid); kill -9 $p; while kill -0 $p 2>/dev/null; do sleep .02; done; exec ./start.sh $1 $2
