#!/usr/bin/env bash
# Stands in for Claude Code and Codex in voice.test.mjs: arecord and aplay
# open the default ALSA device the way those do. voice.test.mjs runs it with a
# copy of bash that is called claude or codex.
# Usage: voice-agent.sh claude|codex <directory for the recording> <file to play>
#
# Both: an input between two rules, in which text stays until Enter.
# claude: a held space bar dictates for as long as it is held, or from one
#   press to the next when the settings say "tap", "d" until the next key, "c"
#   is a call (microphone and speaker), "x" records from a program that is not
#   Claude, "?" asks a question that Enter answers, ctrl+s puts the input
#   aside, "/voice call" calls and ctrl+x h hangs up.
# codex: F8 starts a call and ends it, unless there is a file "locked".
kind=$1 out=$2 tone=$3 reg=$HOME/.claude/sessions
stty -ixon
input='' aside='' said='' asks='' pids=() last=
draw() {
  printf '\e[H\e[J%s\n\n' "$said"
  if [[ $asks ]]; then
    printf ' Do you want to proceed?\n ❯ 1. Yes\n   2. No\n'
    return
  fi
  [[ $kind == claude && $aside ]] && printf 'draft stashed\n'
  printf '──────────────────────────────\n%s %s\n──────────────────────────────\n' "$([[ $kind == claude ]] && echo ❯ || echo ›)" "$input"
}
register() { # pid
  [[ $kind == claude ]] || return
  local start
  start=$(sed 's/.*) //' "/proc/$1/stat" | cut -d' ' -f20)
  printf '{"pid":%d,"sessionId":"voice-test-%d","status":"idle","kind":"interactive","procStart":"%s"}' "$1" "$1" "$start" >"$reg/$1.json"
}
stop() { [[ ${#pids[@]} -gt 0 ]] && kill "${pids[@]}" 2>/dev/null; wait 2>/dev/null; pids=(); }
trap stop EXIT
# Codex's helper has a name of its own.
helper=$out/codex/voice/codex-voice-host
record() {
  if [[ $kind == codex ]]; then (exec -a arecord "$helper" -q -D default -f S16_LE -r 48000 -c 1 -t raw "$out/codex.raw") &
  else arecord -q -D default -f S16_LE -r 16000 -c 1 -t raw "$out/mic.raw" & fi
  pids+=($!)
}
play() {
  if [[ $kind == codex ]]; then (exec -a aplay "$helper" -q -D default "$tone") &
  else aplay -q -D default "$tone" & fi
  pids+=($!)
}
tapped() { grep -q '"mode":"tap"' "$HOME/.claude/settings.json" 2>/dev/null; }
call() { record; register $!; play; register $!; }
# The agent itself, so that the session is Claude's before it records.
[[ $kind == claude ]] && mkdir -p "$reg"
register $$
draw
while true; do
  IFS= read -rsn1 -t 0.3 key
  code=$?
  if ((code > 128)); then # nothing typed: a held space bar was let go
    [[ $last == " " ]] && ! tapped && { stop; last=; }
    continue
  fi
  ((code == 0)) || break
  if [[ $asks ]]; then
    [[ -z $key ]] && { asks=; said='answered'; draw; }
    [[ $key == n ]] && { asks=; draw; }
    continue
  fi
  case $key in
    $'\e')
      read -rsn4 -t 0.2 rest
      if [[ $kind == codex && $rest == '[19~' ]]; then
        if [[ ${#pids[@]} -gt 0 ]]; then stop; said='• Voice conversation ended'
        elif [[ -e $out/locked ]]; then said+=$'\n■ Voice stopped because your session locked.'
        else call; said='• Voice conversation started.'; fi
        draw
      fi
      continue ;;
    $'\x13') t=$input input=$aside aside=$t; draw; continue ;;
    $'\x18') read -rsn1 -t 0.2 rest; [[ $rest == h ]] && { stop; last=; }; continue ;;
    '')
      said="❯ $input"
      [[ $kind == claude && $input == '/voice call' ]] && { call; said+=$'\n  ⎿  Started a call with Claude.'; }
      input=$aside aside=
      draw
      continue ;;
  esac
  if [[ $kind == codex || $input || $key == [/h] ]]; then input+=$key; draw; continue; fi
  # A held key repeats: more of the same is not a new command.
  if [[ $key == "$last" ]]; then
    [[ $key == " " ]] && tapped && { stop; last=; }
    continue
  fi
  stop
  last=$key
  case $key in
    " " | d) record; register $! ;;
    c) call ;;
    x) record ;;
    '?') asks=1 last=; draw ;;
  esac
done
