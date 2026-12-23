#!/bin/bash
# waits on fifo; each line: crash; answers on fifo2
rm -f /root/h/c1 /root/h/c2; mkfifo /root/h/c1 /root/h/c2
while true; do read x </root/h/c1; RS=/root/h/rs.cur /root/h/cluster.sh crash >/dev/null; echo done >/root/h/c2; done
