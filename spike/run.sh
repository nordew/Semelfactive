#!/bin/sh
# usage: spike/run.sh <langgraph|temporal|claude|pydantic> <aimock|kill N [kill_pre|kill_post]|resume|identity|sweep N|offline|count|down>
set -eu
here=$(cd "$(dirname "$0")" && pwd)
if [ "${2:-}" != count ] && [ "${2:-}" != down ]; then
	(cd "$here/.." && CGO_ENABLED=0 GOOS=linux GOARCH="$(go env GOARCH)" go build -o spike/bin/double ./spike/double)
fi
exec python3 "$here/harness.py" "$@"
