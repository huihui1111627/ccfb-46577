#!/bin/sh
# 用 exec 让应用替换 shell
ulimit -n 65536
exec ./server
