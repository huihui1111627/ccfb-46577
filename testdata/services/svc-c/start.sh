#!/bin/sh
# 加载环境变量后直接启动，没有 exec
export APP_ENV=prod
./server
