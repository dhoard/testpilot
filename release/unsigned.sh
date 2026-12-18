#!/usr/bin/env bash
# Reads a release's notes on standard input, and writes
# dist/windows-unsigned.txt if a line of them is the one below, with the
# release's own tag. The release workflow then publishes the Windows
# programs as they were built, with no Authenticode signature, and
# checksums.txt covers that file, so its signature says the release was
# meant so.
#
#   release/unsigned.sh v1.1.0 < notes
#
# The line names the tag, so that notes copied from such a release do not
# leave the next one unsigned.
set -euo pipefail
tag=${1:?usage: unsigned.sh tag}
cd "$(dirname "$0")/.."
line="The Windows programs of $tag have no Authenticode signature."
notes=$(tr -d '\r')
if grep -qxF "$line" <<<"$notes"; then
  printf '%s\n' "$line" "checksums.txt lists their zips, and its signature covers this file too." > dist/windows-unsigned.txt
fi
