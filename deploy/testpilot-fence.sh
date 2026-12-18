#!/bin/bash
# Fences the machines of qemu.sh on a Mac, as testpilot.nft does on Linux.
# Run it once with sudo, as the person whose pools they are.
#   sudo testpilot-fence.sh       make the group _testpilot with you in it,
#                                 and load testpilot.pf at boot and every minute
#   sudo testpilot-fence.sh off   undo all of it
# pf reads the rules as the anchor com.apple/testpilot, which Apple's own
# /etc/pf.conf loads, so that file is not changed. QEMU's own files are not
# changed either, so nothing is to do after QEMU is updated. qemu.sh starts
# QEMU in the group, which pf knows it by, and in Apple's sandbox, which
# keeps it off this Mac.
set -euo pipefail
here=$(cd "$(dirname "$0")" && pwd)
daemon=/Library/LaunchDaemons/testpilot.fence.plist
rules=/usr/local/etc/testpilot/fence.pf
note=/var/run/testpilot-fence
[ "$(uname)" = Darwin ] || { echo "testpilot-fence.sh is for a Mac. On Linux, testpilot.nft fences the machines." >&2; exit 1; }
[ "$(id -u)" = 0 ] || { echo "Run it with sudo." >&2; exit 1; }

if [ "${1:-}" = off ]; then
  launchctl unload -w "$daemon" 2>/dev/null || true
  rm -f "$daemon" "$rules" "$note"
  pfctl -a com.apple/testpilot -F all 2>/dev/null || true
  dscl . -read /Groups/_testpilot >/dev/null 2>&1 && dscl . -delete /Groups/_testpilot
  echo "QEMU's machines are no longer fenced."
  exit 0
fi
[ -z "${1:-}" ] || { echo "usage: testpilot-fence.sh [off]" >&2; exit 2; }
# The group is taken by its members alone, so the pools' person is one.
who=${SUDO_USER:-}
[ -n "$who" ] && [ "$who" != root ] || { echo "Run it with sudo as the person whose pools these are, not as root." >&2; exit 1; }

# A group of the system's own range, below 500, that no other has. One that
# an earlier run left without its ID gets one, which dscl reads with success.
if ! dscl . -read /Groups/_testpilot PrimaryGroupID 2>/dev/null | grep -q '^PrimaryGroupID:'; then
  used=$(dscl . -list /Groups PrimaryGroupID | awk '{print $2}')
  gid=
  for n in $(seq 300 499); do
    grep -qxF "$n" <<<"$used" || { gid=$n; break; }
  done
  [ -n "$gid" ] || { echo "Every group ID from 300 to 499 is taken." >&2; exit 1; }
  dscl . -create /Groups/_testpilot PrimaryGroupID "$gid"
  dscl . -create /Groups/_testpilot RealName "Testpilot's machines"
fi
command -v qemu-system-aarch64 >/dev/null || command -v qemu-system-x86_64 >/dev/null ||
  { echo "QEMU is not installed, so there is nothing to fence." >&2; exit 1; }
dseditgroup -o edit -a "$who" -t user _testpilot

mkdir -p "${rules%/*}"
install -m 644 "$here/testpilot.pf" "$rules"
pfctl -n -a com.apple/testpilot -f "$rules"
# The daemon puts this Mac's resolvers, as scutil has them, in front of
# the rules as the table testpilot_dns, and loads both as one, so that no
# question of a job's meets the rules without the table.
cat > "$daemon" <<END
<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
  <key>Label</key><string>testpilot.fence</string>
  <key>ProgramArguments</key>
  <array>
    <string>/bin/sh</string><string>-c</string>
    <string>{ /usr/sbin/scutil --dns | /usr/bin/awk '/nameserver\\[[0-9]+\\] :/ { sub(/%.*/, "", \$3); if (!seen[\$3]++) list = list " " \$3 } END { print "table &lt;testpilot_dns&gt; const {" list " }" }'; /bin/cat $rules; } | /sbin/pfctl -q -a com.apple/testpilot -f - &amp;&amp; { /sbin/pfctl -q -e 2>/dev/null; /sbin/pfctl -s info | grep -q '^Status: Enabled'; } &amp;&amp; /usr/bin/touch $note</string>
  </array>
  <key>RunAtLoad</key><true/>
  <key>StartInterval</key><integer>60</integer>
</dict>
</plist>
END
launchctl unload "$daemon" 2>/dev/null || true
rm -f "$note"
launchctl load -w "$daemon"
for _ in 1 2 3 4 5 6 7 8 9 10; do [ -f "$note" ] || sleep 0.5; done
[ -f "$note" ] || { echo "pf did not load the rules, so QEMU's machines are not fenced." >&2; exit 1; }
echo "QEMU's machines are fenced, for the pools of $who."
