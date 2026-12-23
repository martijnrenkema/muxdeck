#!/usr/bin/env bash
# Stands in for Claude Code in voice.test.mjs: arecord and aplay open the
# default ALSA device the way Claude does. Keys: a held space bar dictates for
# as long as it is held, "d" until the next key, "c" is a call (microphone and
# speaker), "x" records from a program that is not Claude, any other key stops.
# Usage: voice-agent.sh <directory for the recording> <file to play>
out=$1 tone=$2 reg=$HOME/.claude/sessions
mkdir -p "$reg"
register() { # pid
  local start
  start=$(sed 's/.*) //' "/proc/$1/stat" | cut -d' ' -f20)
  printf '{"pid":%d,"sessionId":"voice-test-%d","status":"idle","kind":"interactive","procStart":"%s"}' "$1" "$1" "$start" >"$reg/$1.json"
}
# The agent itself, so that the session is Claude's before it records.
register $$
echo ready
pids=()
stop() { [[ ${#pids[@]} -gt 0 ]] && kill "${pids[@]}" 2>/dev/null; wait 2>/dev/null; pids=(); }
trap stop EXIT
record() { arecord -q -D default -f S16_LE -r 16000 -c 1 -t raw "$out/mic.raw" & pids+=($!); }
last=
while true; do
  IFS= read -rsn1 -t 0.3 key
  code=$?
  if ((code > 128)); then # nothing typed: a held space bar was let go
    [[ $last == " " ]] && { stop; last=; echo "let go"; }
    continue
  fi
  ((code == 0)) || break
  # A held key repeats: more of the same is not a new command.
  [[ $key == "$last" ]] && continue
  stop
  last=$key
  case $key in
    " " | d) record; register $! ;;
    c) record; register $!; aplay -q -D default "$tone" & pids+=($!); register $! ;;
    x) record ;;
  esac
  echo "key $key"
done
