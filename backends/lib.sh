# Shared by the backends. A guest image must run sshd,
# accept SSH_KEY for GUEST_USER, and provide GUEST_CMD, which reads the
# runner configuration on standard input. See images/guest. GUEST_SSH_ARGS is
# at guest_run.
SSH_KEY="${SSH_KEY:-$HOME/.ssh/testpilot}"
GUEST_USER="${GUEST_USER:-runner}"
# The path is whole, as a command given to ssh on macOS finds nothing in
# /usr/local/bin by its name alone.
GUEST_CMD="${GUEST_CMD:-/usr/local/bin/start-runner}"

# testpilot try and open pass on what a backend exits with, as the status of
# what ran in the machine. A backend that fails before anything ran there
# exits with 125, as docker run does, so that nobody takes its failure for a
# failed test. It empties own once the status is the machine's to give.
# An EXIT trap of its own begins with ended=$? and ends with owned, which
# exits with that status. Next after ended=$? it ignores TERM and INT, so
# that a stop that comes while it cleans up cannot end that halfway and
# leave a machine behind, nor what it starts. Where a trap must be heard, a
# statement has one $(...) at most, as bash 5.2 lost a signal that came
# during one with several.
#
# macOS's bash 3.2 ends a script that meets an unset variable under set -e,
# while an EXIT trap is set, with 0, and tells the trap 0 as well. So a
# script that sets ends=yes ends with finish wherever it means to, which
# keeps its status in finished. If it ends with 0 and finished was never set,
# it ends with 1 instead, as it stopped before its end.
own= ended=0 ends= finished=
case ${1:-} in try | open) own=125 ;; esac
finish() {
  finished=${1:-$?}
  exit "$finished"
}
owned() {
  [ -z "$own" ] || exit "$own"
  [ -z "$finished" ] || exit "$finished"
  if [ "$ended" = 0 ] && [ -n "$ends" ]; then
    echo "the backend stopped before its end" >&2
    exit 1
  fi
  exit "$ended"
}
trap 'ended=$?; owned' EXIT

# need fails at once, naming the first of some settings that was not given.
# A backend checks those it needs before it uses them, as macOS's bash 3.2
# ends a script that meets an unset variable inside an if, while an EXIT trap
# is set, with 0, so that a job that never began would look like one that
# passed.
need() {
  local v
  for v; do [ -n "${!v:-}" ] || { echo "$v is not set" >&2; exit 1; }; done
}

# Each guest is a fresh clone of our own image on a private address, so
# there is no host key worth remembering. It runs untried code, so nothing
# in your own ssh settings, such as a forwarded agent, may reach it.
ssh_opts=(-F /dev/null -i "$SSH_KEY" -o IdentitiesOnly=yes -o StrictHostKeyChecking=no
  -o UserKnownHostsFile=/dev/null -o LogLevel=ERROR -o ConnectTimeout=60
  -o ServerAliveInterval=30 -o BatchMode=yes)
# On Linux the firewall lets the pool's user reach a guest's sshd only from
# 127.0.0.2. QEMU's user network runs as that user too, and the kernel gives
# what it sends to this host the source 127.0.0.1, whatever a guest asks, so
# a job cannot reach the sshd of another machine, nor a service of this host.
[ "$(uname)" != Linux ] || ssh_opts=(-o BindAddress=127.0.0.2 "${ssh_opts[@]}")

# port_taken fails unless something listens on the TCP port $1 of this host.
# On Linux the firewall would refuse a try from here, so the kernel's table
# of sockets is read.
port_taken() {
  if [ -r /proc/net/tcp ]; then
    awk -v p="$(printf ':%04X' "$1")" '$4 == "0A" && substr($2, length($2) - 4) == p { found = 1 } END { exit !found }' /proc/net/tcp /proc/net/tcp6 2>/dev/null
  else
    (: < "/dev/tcp/127.0.0.1/$1") 2>/dev/null
  fi
}

# key_check fails at once if SSH_KEY cannot be read. Without it the only sign
# is a guest that never answers.
key_check() { [ -r "$SSH_KEY" ] || { echo "SSH_KEY is $SSH_KEY, which cannot be read" >&2; return 1; }; }

# A pool that is stopped by force leaves machines behind, and one of them
# could still take a job. So a backend marks each machine a pool has it make,
# and when Testpilot sets TESTPILOT_SWEEP, which it does for the first machine
# after a pool starts, the backend removes those of its pool that were left.
# mark prints who made a machine, which is this host, a process's number, by
# default our own, and when that process began. The number alone could be some
# other process's by now. runs is true for a mark whose process still runs
# here, and left for one whose process is gone. Neither is true for a mark of
# another host, or for what is no mark of ours. born prints when a process
# began, and nothing for one that is gone. On Linux that is the boot's id and
# the tick of the boot it began at, from /proc, which never move while the
# host is up, where the time ps gives can move a second when the clock is set.
# The boot's id tells it from a process of an earlier boot that had the same
# number and began at the same tick. A command's name may hold spaces and
# brackets, so the fields are counted after the last bracket. Elsewhere it is
# the time ps gives, with one space between its words, which is why that is
# not quoted.
# shellcheck disable=SC2005,SC2046
born() {
  local stat fields
  if [ -e /proc/self/stat ]; then
    stat=$(cat "/proc/$1/stat" 2>/dev/null) || return 0
    read -ra fields <<<"${stat##*)}"
    echo "$(cat /proc/sys/kernel/random/boot_id) ${fields[19]}"
  else
    echo $(LC_ALL=C ps -o lstart= -p "$1" 2>/dev/null)
  fi
}
this_host() { hostname | cut -d. -f1 | tr '[:upper:]' '[:lower:]'; }
mark() {
  local host when
  host=$(this_host)
  when=$(born "${1:-$$}")
  echo "$host ${1:-$$} $when"
}
marked() { read -r mark_host mark_pid mark_born <<<"$1"; [ -n "$mark_born" ] && [ "$mark_host" = "$(this_host)" ]; }
runs() { marked "$1" && [ "$(born "$mark_pid")" = "$mark_born" ]; }
left() { marked "$1" && [ "$(born "$mark_pid")" != "$mark_born" ]; }

# cores prints a slot's own share of the cores, so that a job sees the right
# count in nproc and slots do not crowd each other. They come in order from
# the cores Testpilot may run on, starting at FIRST_CPU, and may have gaps in
# their numbers. Slots share when there are too few for all of them, and it
# fails if there are too few for one.
cores() {
  local range cpu i allowed=() mine=()
  for range in $(taskset -cp $$ | sed 's/.*: //; s/,/ /g'); do
    for cpu in $(seq "${range%-*}" "${range#*-}"); do
      if (( cpu >= ${FIRST_CPU:-0} )); then allowed+=("$cpu"); fi
    done
  done
  (( ${#allowed[@]} >= $1 )) || return
  # testpilot try has no slot of its own. Each takes a share at random from
  # those past the pool's slots, if there are any, so that many spread out.
  local slot=$TESTPILOT_SLOT shares=$(( ${#allowed[@]} / $1 ))
  if [ "${2:-}" = try ]; then slot=$(( shares > slot ? slot + RANDOM % (shares - slot) : RANDOM % shares )); fi
  for (( i = 0; i < $1; i++ )); do mine+=("${allowed[(slot * $1 + i) % ${#allowed[@]}]}"); done
  (IFS=,; echo "${mine[*]}")
}

# qemu_machine sets machine to the start of a QEMU command for a guest of
# ARCH, x64 or arm64. One unlike the host is emulated, which is slow.
qemu_machine() {
  local host cpu=(-accel tcg,thread=multi -cpu max) firmware f
  host=$(uname -m | sed 's/aarch64/arm64/; s/x86_64/x64/')
  ARCH=${ARCH:-$host}
  if [ "$ARCH" = "$host" ]; then
    case "$(uname -s)" in Darwin) cpu=(-accel hvf -cpu host) ;; *) cpu=(-accel kvm -cpu host) ;; esac
  fi
  case "$ARCH" in
    x64) machine=("${QEMU_BIN:-qemu-system-x86_64}" -machine q35) ;;
    arm64)
      for f in /usr/share/qemu-efi-aarch64/QEMU_EFI.fd /usr/share/edk2/aarch64/QEMU_EFI.fd /opt/homebrew/share/qemu/edk2-aarch64-code.fd; do
        if [ -f "$f" ]; then firmware=$f; fi
      done
      # Emulated pointer authentication is slow unless it is simplified.
      cpu=("${cpu[@]/%max/max,pauth-impdef=on}")
      : "${firmware:?arm64 guests need the package qemu-efi-aarch64}"
      machine=("${QEMU_BIN:-qemu-system-aarch64}" -machine virt -bios "$firmware") ;;
    *) echo "ARCH must be x64 or arm64, not $ARCH" >&2; return 1 ;;
  esac
  machine+=("${cpu[@]}")
}

# On a Mac a QEMU machine is fenced by two things, once testpilot-fence.sh
# has set them up. pf, by testpilot.pf, keeps what leaves the Mac off the
# local network, and knows QEMU by its group, _testpilot. pf is told to
# pass over what stays on the Mac, so Apple's sandbox keeps QEMU off the Mac
# itself, as fence_rules has it. Its localhost is every address the Mac
# has, loopback or not. It takes an IPv6 socket to an IPv4 address for
# neither, so QEMU gets no IPv6 socket at all. A machine has no need of
# either, as the ssh to it is a connection to QEMU and not from it. pf
# knows no group for a ping, which would find who is on the local network,
# so QEMU gets no socket for that either.
fence_daemon=/Library/LaunchDaemons/testpilot.fence.plist fence_note=/var/run/testpilot-fence
fence_rules='(version 1)(allow default)(deny network-outbound (remote ip "localhost:*"))(deny network* (socket-domain AF_INET6))(deny network* (socket-protocol IPPROTO_ICMP))'
# Port 53 of the Mac stays open to a machine only where the Mac's own
# resolver is on the Mac, as with a filter of DNS that listens on 127.0.0.1.
fence_resolver='(allow network-outbound (remote ip "localhost:53"))'

# fenced runs a command in this process's place, in the group and in the
# sandbox. The sandbox starts no program that takes a group by its own
# mark, so the group comes first, from newgrp, which a member needs no
# password for. newgrp starts the person's own shell, whichever that is,
# so it gets one line that every shell reads alike, and bash does the rest.
# One who is not a member gets the shell all the same, in the old group,
# so the group is looked at before anything runs.
fence_newgrp=/usr/bin/newgrp fence_sandbox=/usr/bin/sandbox-exec
fenced() {
  local gid dns rules=$fence_rules
  gid=$(dscl . -read /Groups/_testpilot PrimaryGroupID | awk '{print $2}')
  # Read whole first, as a grep that has found its line ends before scutil.
  dns=$(scutil --dns)
  ! grep -Eq 'nameserver\[[0-9]+\] : (127\.|::1$)' <<<"$dns" || rules+=$fence_resolver
  TESTPILOT_FENCED="[ \"\$(id -g)\" = ${gid:-none} ] || exit 125; exec $fence_sandbox -p $(printf '%q ' "$rules" "$@")" \
    exec "$fence_newgrp" _testpilot <<<"exec /bin/bash -c 'eval \"\$TESTPILOT_FENCED\"'"
}

# fence_check stops a QEMU machine on a Mac from starting unfenced, once
# testpilot-fence.sh has fenced QEMU, and sets fenced to the word that
# starts a program fenced. Before that it only says so. It does not take
# the fence's word. A probe goes the way QEMU will, and must be refused
# this Mac by the sandbox, with an IPv4 and an IPv6 socket, and the
# metadata address by pf, where a cloud answers and nothing else refuses.
# Its last line counts, as a shell may say something of its own first.
fenced=
fence_check() {
  local probe
  [ "$(uname -s)" = Darwin ] || return 0
  if [ ! -f "$fence_daemon" ]; then
    echo "This machine can reach this Mac and your local network, which sudo testpilot-fence.sh prevents." >&2
    return 0
  fi
  [ -n "$(find "$fence_note" -mmin -3 2>/dev/null)" ] ||
    { echo "pf has not loaded the fence for 3 minutes, so no machine starts. sudo testpilot-fence.sh loads it again." >&2; return 1; }
  dseditgroup -o checkmember -m "$(id -un)" _testpilot >/dev/null 2>&1 ||
    { echo "You are not in the group _testpilot, so no machine starts. Run sudo testpilot-fence.sh as yourself." >&2; return 1; }
  # shellcheck disable=SC2016
  probe=$(fenced /bin/bash -c 'try() { LC_ALL=C nc -vz -G 2 -w 2 "$1" "$2" 2>&1; }
    case $(try 127.0.0.1 9) in *"not permitted"*) ;; *) echo "the sandbox does not refuse this Mac"; exit ;; esac
    case $(try ::ffff:127.0.0.1 9) in *"not permitted"*) ;; *) echo "the sandbox does not refuse IPv6"; exit ;; esac
    case $(try 169.254.169.254 80) in *refused*) ;; *) echo "pf does not refuse the local network"; exit ;; esac
    echo fenced' 2>/dev/null | tail -n 1) || true
  case $probe in
    fenced) fenced=fenced ;;
    "the sandbox does not refuse"* | "pf does not refuse"*)
      echo "The fence does not hold, as $probe, so no machine starts. sudo testpilot-fence.sh sets it up again." >&2; return 1 ;;
    *) echo "The fence does not hold, as the group _testpilot could not be taken, so no machine starts. sudo testpilot-fence.sh sets it up again." >&2; return 1 ;;
  esac
}

# guest runs a command in the guest at $host and $port, which the backend
# sets. It has $patience seconds to connect, or a minute. The first value ssh
# gets is the one it uses.
guest() { ssh ${patience:+-o ConnectTimeout="$patience"} "${ssh_opts[@]}" -p "$port" "$GUEST_USER@$host" "$@"; }

# guest_wait waits for the guest's sshd, as long as the process $1 lives. If
# that is gone, whatever answered is some other machine. Testpilot stops a
# guest that takes longer than BOOT_TIMEOUT.
guest_wait() {
  local up= patience=${patience:-5}
  while [ -z "$up" ]; do
    if guest exit 0 </dev/null 2>/dev/null; then up=yes; else sleep 0.2; fi
    kill -0 "$1" 2>/dev/null || { echo "the VM exited while booting" >&2; return 1; }
  done
}

# guest_run runs one job. The runner configuration goes over standard input
# so that it never shows up in ps. The backend's own standard input follows
# it, for a guest command that waits for the pool's word, which is its end.
# GUEST_SSH_ARGS are words for this ssh alone. -R 8080:localhost:8080 lets the
# job reach port 8080 of this host as its own, such as a cache there. The job
# is untried code, so give it only what any job may have.
# With CACHE, Testpilot gives each machine a cache of its own at
# TESTPILOT_CACHE, a socket that only this ssh reaches. The guest finds it at
# port 47111 of its 127.0.0.1, which the line names for the guest command.
# A forward that fails ends the job before it starts, as it would run without.
guest_run() {
  # shellcheck disable=SC2206
  ssh_opts+=(${GUEST_SSH_ARGS:-})
  local key=$TESTPILOT_KEY
  if [ -n "${TESTPILOT_CACHE:-}" ]; then
    ssh_opts+=(-o ExitOnForwardFailure=yes -R "127.0.0.1:47111:$TESTPILOT_CACHE")
    key="$key cache=http://127.0.0.1:47111"
  fi
  guest "$GUEST_CMD" < <(printf '%s\n' "$key"; exec cat) | passing
}

# passing copies a job's output, and fails with 99 if the job did. It takes
# long lines in pieces, as a job could make one that fills the memory. With
# TESTPILOT_RESULT the service's word decides, which the pool wrote there,
# as the job could print any line. A machine that asked how its job ended
# may be gone before the pool has that word, as when a job wrote an answer
# of its own to the machine's input. The pool writes the file once it has
# asked, so that is waited for, two minutes at most.
passing() {
  local line rc=0 asked=
  while IFS= read -r -n 4096 line || [ -n "$line" ]; do
    printf '%s\n' "$line"
    case $line in
      *"completed with result: Failed"*) rc=99 ;;
      *"::testpilot:: ENDED"*) asked=yes ;;
    esac
  done
  if [ -n "${TESTPILOT_RESULT:-}" ]; then
    if [ -n "$asked" ]; then
      for _ in $(seq 240); do [ ! -s "$TESTPILOT_RESULT" ] || break; sleep 0.5; done
    fi
    rc=0
    [ "$(head -n 1 "$TESTPILOT_RESULT" 2>/dev/null)" != Failed ] || rc=99
  fi
  return "$rc"
}
