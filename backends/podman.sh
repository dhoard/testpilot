#!/usr/bin/env bash
# Runs one job in a throwaway Linux container of rootless Podman. It takes
# the settings of docker.sh, and runs docker.sh with podman for docker.
# NETWORK is pasta, a network of each job's own. FIREWALL=own says that
# something other than deploy/testpilot.nft keeps jobs off the local network.
set -euo pipefail

# Called as docker, it is podman, with the words that Podman takes otherwise.
# Podman takes no image's name beside a filter, so docker.sh's list of the
# machines it kept names them by a filter. A commit is quiet, as Docker's is.
if [ "${0##*/}" = docker ]; then
  case "${1:-} $#" in
    "images 6") set -- images "$2" "$3" --filter "reference=$6" "$4" "$5" ;;
    commit*) set -- commit -q "${@:2}" ;;
    # A container's root is none of this host's users, and the runtime needs
    # a folder for its mounts that he can pass through. A pool's own TMPDIR
    # is in its user's home, which he cannot.
    run*) export TMPDIR=/tmp ;;
  esac
  exec podman "$@"
fi

. "$(dirname "$0")/lib.sh"
need IMAGE TESTPILOT_NAME TESTPILOT_SLOT
[ -n "${1:-}" ] || need POOL TESTPILOT_KEY
export NETWORK=${NETWORK:-pasta}
# A pool that systemd starts has no login of its own, so Podman is shown the
# user's own systemd, which lingering keeps running.
export XDG_RUNTIME_DIR=${XDG_RUNTIME_DIR:-/run/user/$(id -u)}

# Without lingering the user has no runtime folder, and without the pool's
# drop-in systemd hides it from the pool.
if [ ! -d "$XDG_RUNTIME_DIR" ]; then
  echo "podman.sh cannot see $XDG_RUNTIME_DIR. It needs lingering for $(id -un), and deploy/podman.conf for this pool's service, as testpilot help setup shows" >&2
  exit 1
fi

# A limit that cannot be kept must stop the job, not go unkept. Podman keeps
# them with cgroup v2, through the user's own systemd.
cgroups=$(podman info --format '{{.Host.CgroupsVersion}} {{.Host.CgroupManager}} {{.Host.CgroupControllers}}' 2>/dev/null) || cgroups=
for c in v2 systemd cpu cpuset memory pids; do
  case " ${cgroups//[][]/} " in *" $c "*) ;; *)
    echo "podman.sh needs cgroup v2, lingering for $(id -un), and the cpu, cpuset, memory and pids controllers given to its systemd, as testpilot help setup shows" >&2
    exit 1 ;;
  esac
done

# The rules of deploy/testpilot.nft drop what the user testpilot sends to an
# address of this host or of a local network. A sender is told at once of a
# packet that is dropped as it leaves, and is told nothing of one that left.
# So a packet to this host that is not refused shows that the rules are not
# loaded for the user who runs the pool, and one to the address where clouds
# keep their metadata shows the same of the local network, unless this host
# has no route there. Another firewall that only keeps its own host shut
# refuses the first and not the second. Each machine of a pool looks, as rules
# can be flushed while it runs. testpilot try and open run a person's own
# commands.
refused() {
  local said
  said=$(LC_ALL=C timeout 1 bash -c 'echo >"/dev/udp/$1/9"' _ "$1" 2>&1 </dev/null) || true
  case $said in *"not permitted"*) ;; *) return 1 ;; esac
}
guarded() {
  local here lan=169.254.169.254
  here=$(ip -o addr show scope global 2>/dev/null | sed -n 's/.* inet6\{0,1\} \([^ /]*\).*/\1/p' | head -n 1) || true
  refused "${here:-127.0.0.1}" || return
  refused "$lan" || ! ip -o route get "$lan" >/dev/null 2>&1
}
if [ -z "${1:-}" ] && [ "${FIREWALL:-}" != own ]; then
  if ! guarded; then
    echo "the firewall of deploy/testpilot.nft is not loaded for $(id -un), so jobs could reach this host or the local network. It loads when systemctl starts the pool, and sudo nft -f /opt/testpilot/testpilot.nft loads it now. Set FIREWALL=own if you guard the network otherwise" >&2
    exit 1
  fi
  # Rules that are flushed while a job runs would leave it unguarded to its
  # end. So this looks again every five seconds for as long as docker.sh
  # runs, which takes this process's number, and removes the job's container
  # when the rules are gone. tail ends when that process does. Standard
  # input is the pool's word to the machine, and is not for this to hold.
  ( while timeout 5 tail --pid=$$ -s 0.2 -f /dev/null; [ $? = 124 ]; do
      guarded && continue
      echo "the firewall of deploy/testpilot.nft was unloaded while this job ran, so the job is stopped. sudo nft -f /opt/testpilot/testpilot.nft loads it again" >&2
      podman rm -f "$TESTPILOT_NAME" >/dev/null 2>&1
      break
    done ) </dev/null >/dev/null &
fi

# A job's root is the pool's own user on this host, who holds the pool's keys
# and Podman's storage, unless its container has users of its own. With
# nomap its root is the first of the user's subordinate ids, who owns
# nothing here. Podman copies an image once for it, which takes some seconds
# for each new image. A person's own --userns in DOCKER_ARGS comes later and
# wins.
export DOCKER_ARGS="--userns=nomap ${DOCKER_ARGS:-}"

# docker.sh finds this script as docker, by a link in the user's runtime
# folder, which lasts while the user's systemd runs.
self=$(cd "$(dirname "$0")" && pwd)/podman.sh
link=$XDG_RUNTIME_DIR/testpilot/docker
if [ "$(readlink "$link")" != "$self" ]; then
  mkdir -p "${link%/*}"
  ln -s "$self" "$link.$$" && mv -fT "$link.$$" "$link"
fi
PATH=${link%/*}:$PATH exec bash "$(dirname "$0")/docker.sh" "$@"
