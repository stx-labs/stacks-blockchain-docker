#!/usr/bin/env bash
# Fail when a tracked file downloads code and runs it: a download piped into a shell or interpreter,
# a shell fed from a download, base64 decoded into a shell. A pull request could hide one in a
# script, a Dockerfile, a workflow or AGENTS.md (instructions for coding agents), so every tracked
# text file is checked, this one and AGENTS.md included. Download to a file and run that instead.
#
# The patterns spell the tool names with brackets (cur[l]) so this file doesn't match itself.
#
#   .github/ci/no-remote-exec.sh [dir]     dir defaults to the repo; exit 1 on a match
set -euo pipefail

DIR="${1:-$(cd -- "$(dirname "${0}")/../.." >/dev/null 2>&1 ; pwd -P)}"

sp='[[:space:]]'
get='(cur[l]|wge[t])'
run="(sudo${sp}+(-[A-Za-z]+${sp}+)*)?(env${sp}+)?((ba|z|da|k)?s[h]|python[0-9.]*|per[l]|rub[y]|nod[e])([[:space:];&|)]|$)"
patterns=(
	"${get}([^|#]|\\|\\|)*\\|${sp}*${run}"                         # a download piped into a shell
	"(ba|z)?s[h]${sp}+(-[a-z]+${sp}+)*<\\(${sp}*${get}"                # a shell reading a download
	"(sourc[e]|\\.)${sp}+<\\(${sp}*${get}"                           # sourcing a download
	"(eva[l]|(ba|z)?s[h]${sp}+-c)${sp}+[\"']?\\\$\\(${sp}*${get}"   # eval or sh -c of a download
	"base6[4]${sp}+(-d|--decode)([^|]|\\|\\|)*\\|${sp}*${run}"      # decoded text piped into a shell
)

found=0
for p in "${patterns[@]}"; do
	if git -C "${DIR}" grep -nIiE -e "${p}" -- . ; then
		found=1
	fi
done
if [ "${found}" = 1 ]; then
	echo "no-remote-exec: the lines above download code and run it. Download to a file, check it, run that." >&2
	exit 1
fi
echo "no-remote-exec: ok"
