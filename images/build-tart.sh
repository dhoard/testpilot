#!/usr/bin/env bash
# Builds a macOS or Linux image for backends/tart.sh, on a Mac with Apple
# silicon. Each script that follows the image runs in the guest in turn, to
# install whatever jobs need.
#
#   images/build-tart.sh key image [script...]
#
# The only setting is BASE, the Cirrus Labs image to start from, macOS unless
# it says otherwise, such as ghcr.io/cirruslabs/ubuntu:latest for Linux.
set -euo pipefail
usage="usage: build-tart.sh key image [script...]"
key=${1:?$usage} image=${2:?$usage}
shift 2
here=$(cd "$(dirname "$0")" && pwd)
. "$here/../backends/lib.sh"
ends=yes
for script; do [ -f "$script" ] || { echo "there is no script $script" >&2; exit 1; }; done
[ -f "$key" ] || ssh-keygen -q -t ed25519 -N '' -f "$key"

# The new image replaces the old one only when it is finished.
new=$image-new
trap 'ended=$?; tart stop "$new" >/dev/null 2>&1 || true; tart delete "$new" >/dev/null 2>&1 || true; owned' EXIT
tart delete "$new" >/dev/null 2>&1 || true
tart clone "${BASE:-ghcr.io/cirruslabs/macos-tahoe-xcode:latest}" "$new"
tart run --no-graphics "$new" >/dev/null 2>&1 &

# Cirrus Labs images carry an agent that runs commands without a password.
guest() { tart exec -i "$new" sudo -Hiu admin "$@"; }
echo "Waiting for the guest to boot."
for _ in $(seq 100); do
  guest true </dev/null >/dev/null 2>&1 && break
  sleep 3
done
# The guest's home is /Users/admin on macOS and /home/admin on Linux. A Linux
# guest finishes its first boot before anything is put in it.
home=$(guest sh -c 'echo "$HOME"' </dev/null)
guest sh -c 'command -v cloud-init >/dev/null || exit 0; cloud-init status --wait >/dev/null || true' </dev/null
tar -C "$here" -c guest | guest tar -x -C "$home"
guest "$home/guest/setup-unix.sh" "$(cat "$key.pub")" </dev/null
# Each script runs beside the guest folder's, so that it may use what they do.
for script; do
  guest tee "$home/guest/tools" < "$script" >/dev/null
  guest chmod +x "$home/guest/tools" </dev/null
  guest "$home/guest/tools" </dev/null
done
guest rm -r "$home/guest" </dev/null
guest sync </dev/null
tart stop "$new"
tart delete "$image" >/dev/null 2>&1 || true
tart rename "$new" "$image"
echo "Built $image."
finish
