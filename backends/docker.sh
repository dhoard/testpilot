#!/usr/bin/env bash
# Runs one job in a throwaway Linux container.
# Settings are IMAGE, CPUS (4), MEMORY_MB (8192), which Testpilot works out
# from MEMORY, FIRST_CPU (0), NETWORK (testpilot), DOCKER_ARGS, SHARE, a folder
# that jobs find at /share, and KEEP_FAILED, how many containers with failed
# jobs to keep.
set -euo pipefail
. "$(dirname "$0")/lib.sh"
ends=yes
need IMAGE TESTPILOT_NAME TESTPILOT_SLOT
[ -n "${1:-}" ] || need POOL TESTPILOT_KEY
kept=testpilot/kept:$TESTPILOT_NAME

# Each slot has cores of its own, if there are enough.
cpus=${CPUS:-4}
args=(--network "${NETWORK:-testpilot}" --init --memory "${MEMORY_MB:-8192}m" --pids-limit 8192 --log-driver none)
if mine=$(cores "$cpus" "${1:-}"); then args+=(--cpuset-cpus "$mine"); else args+=(--cpus "$cpus"); fi
[ -z "${SHARE:-}" ] || args+=(-v "$SHARE:/share")

# testpilot open wants a shell in a container that was kept.
if [ "${1:-}" = open ]; then
  # shellcheck disable=SC2086
  exec docker run --rm -it "${args[@]}" ${DOCKER_ARGS:-} --entrypoint bash "$kept"
fi

trap 'ended=$?; trap "" TERM INT; docker rm -f "$TESTPILOT_NAME" >/dev/null 2>&1 || true; owned' EXIT
trap 'exit 143' TERM INT

# testpilot try runs a command in a new container.
if [ "${1:-}" = try ]; then
  own=
  # shellcheck disable=SC2086
  docker run --name "$TESTPILOT_NAME" -i "${args[@]}" ${DOCKER_ARGS:-} --entrypoint sh "$IMAGE" -c "$2" <&0 &
  wait $!
  finish
fi

# With CACHE the container sees the machine's own socket and nothing more
# of the cache, and the line names it, so that the image serves it at port
# 47111 of the container's 127.0.0.1, as a virtual machine has it. An image
# that cannot is refused, so that no job runs without its cache.
if [ -n "${TESTPILOT_CACHE:-}" ]; then
  if [ "$(docker image inspect -f '{{index .Config.Labels "testpilot.cache"}}' "$IMAGE" 2>/dev/null)" != socket ]; then
    echo "CACHE needs an image built from images/linux/service.Dockerfile of this version of Testpilot, which serves the cache in the container" >&2
    exit 1
  fi
  args+=(-v "$TESTPILOT_CACHE:/run/testpilot/cache.sock")
  TESTPILOT_KEY="$TESTPILOT_KEY cache=unix:/run/testpilot/cache.sock"
fi

echo "::testpilot:: IMAGE_ID=$(docker image inspect -f '{{.Id}}' "$IMAGE" 2>/dev/null)"

# A runner stopped by force leaves its container behind, which could still
# take a job. So a pool's container bears the pool's name and the mark of the
# backend that made it, and when the pool starts, those of this pool whose
# backend is gone are removed. One of testpilot try or open has no mark.
if [ -n "${TESTPILOT_SWEEP:-}" ]; then
  docker ps -a --filter "label=testpilot.pool=$POOL" --format '{{.Names}} {{.Label "testpilot.made"}}' |
    while read -r old made; do
      ! left "$made" || ! docker rm -f "$old" >/dev/null || echo "removed the container $old, which an earlier run of this pool left behind"
    done
fi

# The container reads what the pool writes after the key, as a virtual
# machine does, such as how a job ended where its runner cannot say.
# shellcheck disable=SC2086
docker run --name "$TESTPILOT_NAME" --label "testpilot.pool=$POOL" --label "testpilot.made=$(mark)" -i "${args[@]}" -e TESTPILOT_KEY ${DOCKER_ARGS:-} "$IMAGE" <&0 | passing &
rc=0
wait $! || rc=$?
[ "$rc" = 99 ] || finish "$rc"

# The job failed. Keep its container as an image, without the key or the
# mark, and drop the oldest.
if [ "${KEEP_FAILED:-0}" -gt 0 ]; then
  docker commit --change "LABEL testpilot.pool=$POOL" --change 'LABEL testpilot.made=' --change 'ENV TESTPILOT_KEY=' "$TESTPILOT_NAME" "$kept" >/dev/null
  echo "::testpilot:: KEPT=yes"
  docker images --filter "label=testpilot.pool=$POOL" --format '{{.Repository}}:{{.Tag}}' testpilot/kept |
    tail -n "+$((KEEP_FAILED + 1))" | while read -r old; do docker rmi "$old" >/dev/null || true; done
fi
finish
