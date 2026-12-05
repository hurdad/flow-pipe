#!/bin/sh
# Runs a command and checks its exit code and output (ctest helper; ctest's
# PASS_REGULAR_EXPRESSION alone ignores the exit code).
#
# usage: cli_expect.sh <exit-code> <grep-pattern|-> [--signal <SIG> <delay-s>] -- <cmd> [args...]
#
# With --signal the command runs in the background and is sent <SIG> after
# <delay-s> seconds. A pattern of "-" skips the output check.
set -u
expected=$1
pattern=$2
shift 2
sig=
delay=0
if [ "$1" = "--signal" ]; then
  sig=$2
  delay=$3
  shift 3
fi
[ "$1" = "--" ] && shift

out=$(mktemp)
trap 'rm -f "$out"' EXIT
if [ -n "$sig" ]; then
  "$@" >"$out" 2>&1 &
  pid=$!
  sleep "$delay"
  kill -s "$sig" "$pid"
  wait "$pid"
  rc=$?
else
  "$@" >"$out" 2>&1
  rc=$?
fi
cat "$out"

if [ "$rc" -ne "$expected" ]; then
  echo "cli_expect: exit code $rc, expected $expected" >&2
  exit 1
fi
if [ "$pattern" != "-" ] && ! grep -q -- "$pattern" "$out"; then
  echo "cli_expect: output does not match '$pattern'" >&2
  exit 1
fi
echo "cli_expect: ok (exit code $rc)"
