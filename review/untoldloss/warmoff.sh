#!/bin/bash
kill -9 $(cat /home/user/lab/run/warm.$(basename $1))
