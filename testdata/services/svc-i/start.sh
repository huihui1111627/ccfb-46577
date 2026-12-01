#!/bin/sh
# 后台启动 + trap 转发信号
./server &
pid=$!
trap 'kill -TERM $pid' TERM INT
wait $pid
