#!/bin/sh
dir=$(dirname "$0")
call="$(basename "$0") $*"
printf '%s\n' "$call" >>"$dir/.calls"
code=0
delay=0
output=
best=0
if [ -f "$dir/.answers" ]; then
    while IFS='	' read -r c d key out; do
        case "$call" in
        "$key" | "$key "*)
            if [ "${#key}" -ge "$best" ]; then
                best=${#key}
                code=$c
                delay=$d
                output=$out
            fi
            ;;
        esac
    done <"$dir/.answers"
fi
[ "$delay" = 0 ] || sleep "$delay"
[ -z "$output" ] || printf '%s\n' "$output"
exit "$code"
