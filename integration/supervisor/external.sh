#!/bin/sh
set -eu
umask 077
scripts=$(dirname "$0")
root=$PWD
test -x "$root/suite"
mkdir tasks
cd tasks
bd version | grep -F 'bd version 1.4.2 '
bd metrics off
bd init --external --server --server-host 127.0.0.1 --server-port "$1" --server-user fixture --database review -p review --skip-hooks --skip-agents --non-interactive
. "$scripts/claims.sh"
