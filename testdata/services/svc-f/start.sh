#!/bin/sh
# 应用放后台，顺便起个定时任务，没 trap 没 wait
./server &
./metrics-agent &
wait
