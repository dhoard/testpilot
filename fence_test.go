package main

import (
	"cmp"
	"html"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"testing"
	"time"
)

// fenceTools puts in a folder what a Mac has and the fence asks, as programs
// that answer by the environment. newgrp gives the group or not, as NEWGRP
// says, to the shell it starts, which reads its one line. sandbox-exec
// keeps the rules it was given and runs the rest. nc says what the sandbox
// and pf would. It returns the folder.
func fenceTools(t *testing.T) string {
	t.Helper()
	bin := t.TempDir()
	for name, body := range map[string]string{
		"uname": `case $1 in -m) echo x86_64 ;; -r) echo 25 ;; *) echo "${OS:-Darwin}" ;; esac`,
		"dscl":  `echo "PrimaryGroupID: 309"`,
		"scutil": `echo "resolver #1"; echo "  nameserver[0] : ${RESOLVER:-192.168.1.1}"
echo "resolver #2"; echo "  domain   : local"; echo "  options  : mdns"`,
		"dseditgroup": `[ "${MEMBER:-yes}" = yes ]`,
		"id":          `case $1 in -un) echo me ;; -g) cat "$BIN/group" 2>/dev/null || echo 20 ;; esac`,
		"newgrp": `echo "newgrp $*" >> "$BIN/ran"
case ${NEWGRP:-gives} in
  gives) echo 309 > "$BIN/group" ;;
  refuses) read -r password; echo "Password:Sorry" ;;
  talks) echo 309 > "$BIN/group"; echo "a word from the shell's own file" ;;
esac
exec sh`,
		"sandbox-exec": `[ "$1" = -p ] || exit 64; printf '%s\n' "$2" > "$BIN/rules"; shift 2; exec "$@"`,
		"nc": `case $* in
  *" 127.0.0.1 "*) echo "nc: connectx to 127.0.0.1 port 9 (tcp) failed: ${LOOPBACK:-Operation not permitted}" ;;
  *"::ffff:127.0.0.1 "*) echo "nc: connectx to ::ffff:127.0.0.1 port 9 (tcp) failed: ${MAPPED:-Operation not permitted}" ;;
  *" 169.254.169.254 "*) echo "${METADATA:-nc: connectx to 169.254.169.254 port 80 (tcp) failed: Connection refused}" ;;
esac >&2; exit 1`,
	} {
		os.WriteFile(filepath.Join(bin, name), []byte("#!/bin/sh\n"+body+"\n"), 0o755)
	}
	return bin
}

// On a Mac, qemu.sh starts no machine unfenced once testpilot-fence.sh has
// set the fence up, and before that it says the machine is not fenced.
// Elsewhere it says nothing. It asks a probe, which goes through newgrp and
// the sandbox as QEMU will, and takes only its word that this Mac is
// refused by the sandbox and the metadata address by pf. A person who is
// not in the group, a newgrp that gives no group, and a shell that says
// something of its own are each met. The sandbox opens port 53 of the Mac
// only where the Mac's resolver is on the Mac.
func TestFenceCheck(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the backends need bash")
	}
	bin, dir := fenceTools(t), t.TempDir()
	daemon, note := filepath.Join(dir, "fence.plist"), filepath.Join(dir, "note")
	check := func(env ...string) (string, error) {
		os.Remove(filepath.Join(bin, "rules"))
		os.Remove(filepath.Join(bin, "group"))
		cmd := exec.Command("bash", "-c", `. backends/lib.sh; fence_daemon=`+daemon+` fence_note=`+note+` fence_newgrp=`+bin+`/newgrp fence_sandbox=`+bin+`/sandbox-exec
fence_check qemu-system-aarch64 || exit; echo "fenced=$fenced"`)
		cmd.Env = append(append(os.Environ(), "PATH="+bin+":"+os.Getenv("PATH"), "BIN="+bin), env...)
		out, err := cmd.CombinedOutput()
		return string(out), err
	}
	rules := func() string {
		b, _ := os.ReadFile(filepath.Join(bin, "rules"))
		return string(b)
	}
	if out, err := check("OS=Linux"); err != nil || out != "fenced=\n" {
		t.Errorf("on Linux it said %q, %v", out, err)
	}
	if out, err := check(); err != nil || !strings.Contains(out, "can reach this Mac and your local network") || !strings.HasSuffix(out, "fenced=\n") {
		t.Errorf("before the fence it said %q, %v", out, err)
	}
	os.WriteFile(daemon, nil, 0o644)
	os.WriteFile(note, nil, 0o644)
	if out, err := check(); err != nil || out != "fenced=fenced\n" {
		t.Errorf("fenced it said %q, %v", out, err)
	}
	if r := rules(); !strings.Contains(r, `(deny network-outbound (remote ip "localhost:*"))`) || !strings.Contains(r, "(deny network* (socket-domain AF_INET6))") ||
		!strings.Contains(r, "(deny network* (socket-protocol IPPROTO_ICMP))") || strings.Contains(r, "localhost:53") {
		t.Errorf("the sandbox got the rules %q", r)
	}
	if out, err := check("NEWGRP=talks"); err != nil || out != "fenced=fenced\n" {
		t.Errorf("with a shell that talks it said %q, %v", out, err)
	}
	for resolver, open := range map[string]bool{"127.0.0.1": true, "127.0.2.2": true, "::1": true, "10.127.0.1": false, "2001:db8::1": false} {
		if out, err := check("RESOLVER=" + resolver); err != nil || out != "fenced=fenced\n" || strings.Contains(rules(), `(allow network-outbound (remote ip "localhost:53"))`) != open {
			t.Errorf("with the resolver %s it said %q, %v, and the sandbox got %q", resolver, out, err, rules())
		}
	}
	for _, c := range []struct{ env, want string }{
		{"MEMBER=no", "You are not in the group _testpilot"},
		{"LOOPBACK=Connection refused", "as the sandbox does not refuse this Mac"},
		{"MAPPED=Connection refused", "as the sandbox does not refuse IPv6"},
		{"METADATA=Connection to 169.254.169.254 port 80 [tcp/http] succeeded!", "as pf does not refuse the local network"},
		{"METADATA=nc: connectx to 169.254.169.254 port 80 (tcp) failed: Operation timed out", "as pf does not refuse the local network"},
		{"NEWGRP=refuses", "as the group _testpilot could not be taken"},
		{"NEWGRP=keeps the old group", "as the group _testpilot could not be taken"},
	} {
		if out, err := check(c.env); err == nil || !strings.Contains(out, c.want) || !strings.Contains(out, "so no machine starts") || strings.Contains(out, "fenced=") {
			t.Errorf("with %s it said %q, %v", c.env, out, err)
		}
	}
	old := time.Now().Add(-4 * time.Minute)
	os.Chtimes(note, old, old)
	if out, err := check(); err == nil || !strings.Contains(out, "has not loaded the fence") {
		t.Errorf("with pf not loading it said %q, %v", out, err)
	}
}

// Once the fence is set up, qemu.sh starts QEMU by newgrp and in the
// sandbox, with IPv4 alone, and QEMU is still the process that qemu.sh
// waits for and stops. Before that it starts QEMU itself, as it did. The
// backends are copied so that the fence's files are the test's own.
func TestQemuFenced(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the backends need bash")
	}
	bin, dir := fenceTools(t), t.TempDir()
	for name, text := range map[string]string{
		"qemu-img":           `: > "$9"`,
		"qemu-system-x86_64": `echo "$$ $(cat "$BIN/group" 2>/dev/null) $*" > "$BIN/qemu"; exec sleep 30`,
		"ssh":                `case $* in *'exit 0') [ -e "$BIN/qemu" ] ;; *) echo "Job test completed with result: Succeeded" ;; esac`,
	} {
		os.WriteFile(filepath.Join(bin, name), []byte("#!/bin/sh\n"+text+"\n"), 0o755)
	}
	daemon, note := filepath.Join(dir, "fence.plist"), filepath.Join(dir, "note")
	os.MkdirAll(filepath.Join(dir, "backends"), 0o755)
	for _, name := range []string{"lib.sh", "qemu.sh"} {
		b, err := os.ReadFile(filepath.Join("backends", name))
		if err != nil {
			t.Fatal(err)
		}
		text := strings.Replace(string(b), "fence_daemon=/Library/LaunchDaemons/testpilot.fence.plist fence_note=/var/run/testpilot-fence", "fence_daemon="+daemon+" fence_note="+note, 1)
		text = strings.Replace(text, "fence_newgrp=/usr/bin/newgrp fence_sandbox=/usr/bin/sandbox-exec", "fence_newgrp="+bin+"/newgrp fence_sandbox="+bin+"/sandbox-exec", 1)
		if name == "lib.sh" && (!strings.Contains(text, "fence_daemon="+daemon) || !strings.Contains(text, "fence_newgrp="+bin)) {
			t.Fatal("lib.sh names the fence's files in another way")
		}
		os.WriteFile(filepath.Join(dir, "backends", name), []byte(text), 0o755)
	}
	key := filepath.Join(bin, "key")
	os.WriteFile(key, nil, 0o600)
	run := func() (string, string) {
		free, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		_, port, _ := net.SplitHostPort(free.Addr().String())
		free.Close()
		for _, name := range []string{"qemu", "rules", "ran", "group"} {
			os.Remove(filepath.Join(bin, name))
		}
		cmd := exec.Command("bash", filepath.Join(dir, "backends", "qemu.sh"))
		cmd.Env = append(os.Environ(), "PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"), "BIN="+bin, "TMPDIR="+t.TempDir(), "LOG_DIR=off",
			"IMAGE="+key, "SSH_KEY="+key, "ARCH=x64", "POOL=linux", "BASE_PORT="+port, "TESTPILOT_SLOT=0", "TESTPILOT_KEY=k", "TESTPILOT_NAME=srv-a-linux-0-new001")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Errorf("qemu.sh gave %v\n%s", err, out)
		}
		qemu, _ := os.ReadFile(filepath.Join(bin, "qemu"))
		return string(out), string(qemu)
	}
	out, qemu := run()
	if !strings.Contains(out, "can reach this Mac and your local network") || !strings.Contains(qemu, "hostfwd=tcp:127.0.0.1:") || strings.Contains(qemu, "ipv6=off") {
		t.Errorf("before the fence qemu.sh said\n%s\nand QEMU was started with %q", out, qemu)
	}
	if _, err := os.Stat(filepath.Join(bin, "ran")); err == nil {
		t.Error("before the fence QEMU was started by newgrp")
	}
	os.WriteFile(daemon, nil, 0o644)
	os.WriteFile(note, nil, 0o644)
	out, qemu = run()
	f := strings.Fields(qemu)
	if strings.Contains(out, "local network") || len(f) < 3 || f[1] != "309" || !strings.Contains(qemu, ",ipv6=off ") {
		t.Errorf("fenced, qemu.sh said\n%s\nand QEMU was started as %q", out, qemu)
	}
	if b, _ := os.ReadFile(filepath.Join(bin, "rules")); !strings.Contains(string(b), `(deny network-outbound (remote ip "localhost:*"))`) {
		t.Errorf("fenced, QEMU's sandbox had the rules %q", b)
	}
	if b, _ := os.ReadFile(filepath.Join(bin, "ran")); strings.Count(string(b), "newgrp _testpilot") != 2 {
		t.Errorf("fenced, newgrp ran as %q, not once for the probe and once for QEMU", b)
	}
	if exec.Command("kill", "-0", f[0]).Run() == nil {
		t.Errorf("fenced, QEMU, process %s, still runs after qemu.sh ended", f[0])
	}
}

// Every rule of the fence is for QEMU's group alone, and a connection to a
// local address is cut only as it begins. Port 53 passes to the resolvers
// in the table that the daemon fills, and to no address besides. The help
// shows the line that lets a service through.
func TestFenceRules(t *testing.T) {
	b, err := os.ReadFile("deploy/testpilot.pf")
	if err != nil {
		t.Fatal(err)
	}
	for line := range strings.Lines(string(b)) {
		if f := strings.Fields(line); len(f) > 0 && (f[0] == "pass" || f[0] == "block") {
			if !strings.Contains(line, " group _testpilot") || f[0] == "block" && strings.Contains(line, "proto tcp") && !strings.Contains(line, "flags S/SA") ||
				f[0] == "pass" && strings.Contains(line, "port 53") && !strings.Contains(line, " to <testpilot_dns> port 53 ") {
				t.Errorf("the rule %q", strings.TrimSpace(line))
			}
		}
	}
	if out, err := exec.Command("bash", "deploy/testpilot-fence.sh").CombinedOutput(); runtime.GOOS != "darwin" && (err == nil || !strings.Contains(string(out), "is for a Mac")) {
		t.Errorf("off a Mac it said %q, %v", out, err)
	}
	// A person lets a service on the local network through by a line that
	// the help shows, which is for QEMU's group alone, as every rule is. An
	// update on a Mac brings the fence's two files, as setup does.
	help, _ := os.ReadFile("help/services.txt")
	if !strings.Contains(string(help), "\n    pass out quick proto tcp from any to 192.168.1.5 port 443 group _testpilot\n") {
		t.Error("the help does not show how a service on the local network is let through on a Mac")
	}
	help, _ = os.ReadFile("help/setup.txt")
	if strings.Count(string(help), "\n    cp deploy/testpilot.pf deploy/testpilot-fence.sh /usr/local/opt/testpilot/\n") != 2 {
		t.Error("the help does not have setup and update on a Mac both copy the fence's files")
	}
}

// The fence's daemon loads the rules with this Mac's resolvers in front of
// them, as the table that port 53 passes to, each once and without the
// interface that scutil names with some, in one load. With no resolver the
// table is empty and the rules load all the same. The daemon's command is
// read out of testpilot-fence.sh as launchd would get it, and its programs
// are the test's own.
func TestFenceResolvers(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the fence is a bash script")
	}
	b, err := os.ReadFile("deploy/testpilot-fence.sh")
	if err != nil {
		t.Fatal(err)
	}
	_, plist, ok := strings.Cut(string(b), "cat > \"$daemon\" <<END\n")
	plist, _, ok2 := strings.Cut(plist, "\nEND\n")
	if !ok || !ok2 {
		t.Fatal("testpilot-fence.sh writes its daemon in another way")
	}
	bin := t.TempDir()
	rules, note := filepath.Join(bin, "fence.pf"), filepath.Join(bin, "note")
	os.WriteFile(rules, []byte("the rules\n"), 0o644)
	out, err := exec.Command("bash", "-c", "rules=$1 note=$2; cat <<END\n"+plist+"\nEND", "bash", rules, note).Output()
	if err != nil {
		t.Fatal(err)
	}
	m := regexp.MustCompile(`(?s)<string>-c</string>\s*<string>(.*?)</string>`).FindSubmatch(out)
	if m == nil {
		t.Fatalf("the daemon has no command in\n%s", out)
	}
	command := html.UnescapeString(string(m[1]))
	for _, name := range []string{"/usr/sbin/scutil", "/sbin/pfctl", "/usr/bin/awk", "/bin/cat", "/usr/bin/touch"} {
		if !strings.Contains(command, name+" ") {
			t.Fatalf("the daemon does not run %s in\n%s", name, command)
		}
		command = strings.ReplaceAll(command, name+" ", filepath.Join(bin, filepath.Base(name))+" ")
	}
	for _, name := range []string{"awk", "cat", "touch"} {
		path, err := exec.LookPath(name)
		if err != nil {
			t.Skip(err)
		}
		os.Symlink(path, filepath.Join(bin, name))
	}
	for name, body := range map[string]string{
		"scutil": `[ "$1" = --dns ] && cat "$BIN/dns"`,
		"pfctl": `case " $* " in
  *" -f - "*) cat > "$BIN/loaded"; echo "$*" > "$BIN/how" ;;
  *" -s info "*) echo "Status: Enabled for 0 days 00:00:01" ;;
esac`,
	} {
		os.WriteFile(filepath.Join(bin, name), []byte("#!/bin/sh\n"+body+"\n"), 0o755)
	}
	for dns, table := range map[string]string{
		"resolver #1\n  nameserver[0] : 192.168.1.1\n  nameserver[1] : fe80::1%en0\n  if_index : 14 (en0)\nresolver #2\n  domain   : local\n  options  : mdns\nresolver #3\n  nameserver[0] : 192.168.1.1\n  nameserver[1] : 127.0.2.2\n": "table <testpilot_dns> const { 192.168.1.1 fe80::1 127.0.2.2 }",
		"No DNS configuration available\n": "table <testpilot_dns> const { }",
	} {
		os.WriteFile(filepath.Join(bin, "dns"), []byte(dns), 0o644)
		os.Remove(note)
		cmd := exec.Command("sh", "-c", command)
		cmd.Env = append(os.Environ(), "BIN="+bin)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("the daemon's command gave %v\n%s", err, out)
		}
		loaded, _ := os.ReadFile(filepath.Join(bin, "loaded"))
		how, _ := os.ReadFile(filepath.Join(bin, "how"))
		if string(loaded) != table+"\nthe rules\n" || !strings.Contains(string(how), "-a com.apple/testpilot") {
			t.Errorf("pf was given, by %q,\n%s", how, loaded)
		}
		if _, err := os.Stat(note); err != nil {
			t.Error("the daemon left no note that the fence is loaded")
		}
	}
}

// testpilot-fence.sh makes a group whose ID no other group has, from the
// system's own range, though the IDs that are taken do not sort as words. A
// group that an earlier run left without an ID gets one, though dscl reads
// such a group with success. The person who ran sudo becomes a member, as
// newgrp gives the group to members alone, and QEMU's own files are left as
// Homebrew made them. Run as root with nobody behind it, it makes nothing.
func TestFenceGroup(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the fence is a bash script")
	}
	bin := t.TempDir()
	for _, name := range []string{"bash", "awk", "comm", "grep", "head", "seq", "sort", "uniq", "realpath", "cat", "dirname"} {
		if path, err := exec.LookPath(name); err == nil {
			os.Symlink(path, filepath.Join(bin, name))
		}
	}
	for name, body := range map[string]string{
		"uname": "echo Darwin",
		"id":    "echo 0",
		"dscl": `case "$2 $3" in
  "-list /Groups") printf 'staff 20\neveryone 12\ndaemon 1\nadmin 80\n_aonsensed 300\n_modelmanagerd 301\n_oahd 441\n' ;;
  "-read /Groups/_testpilot") [ -e "$BIN/gid" ] || exit 56; [ -z "$4" ] || if [ -s "$BIN/gid" ]; then echo "PrimaryGroupID: $(cat "$BIN/gid")"; else echo "No such key: $4"; fi ;;
  "-create /Groups/_testpilot") touch "$BIN/gid"
    if [ "$4" = PrimaryGroupID ]; then case $5 in 1|12|20|80|300|301|441) echo "eDSRecordAlreadyExists" >&2; exit 55 ;; esac; echo "$5" > "$BIN/gid"; fi ;;
esac`,
		"dseditgroup": `echo "dseditgroup $*" >> "$BIN/did"`,
		"chgrp":       `echo "chgrp $*" >> "$BIN/did"`,
		"chmod":       `echo "chmod $*" >> "$BIN/did"`,
	} {
		os.WriteFile(filepath.Join(bin, name), []byte("#!/bin/sh\n"+body+"\n"), 0o755)
	}
	here, _ := filepath.Abs("deploy/testpilot-fence.sh")
	fence := func(who string) (out, gid, did string) {
		cmd := exec.Command(filepath.Join(bin, "bash"), here)
		cmd.Env = []string{"PATH=" + bin, "BIN=" + bin, "SUDO_USER=" + who}
		b, _ := cmd.CombinedOutput()
		g, _ := os.ReadFile(filepath.Join(bin, "gid"))
		d, _ := os.ReadFile(filepath.Join(bin, "did"))
		return string(b), string(g), string(d)
	}
	for _, who := range []string{"", "root"} {
		if out, gid, _ := fence(who); gid != "" || !strings.Contains(out, "as the person whose pools these are") {
			t.Errorf("run by %q, the group got the ID %q, and the script said\n%s", who, gid, out)
		}
	}
	for _, before := range []string{"", "half made"} {
		os.WriteFile(filepath.Join(bin, "gid"), nil, 0o644)
		if before == "" {
			os.Remove(filepath.Join(bin, "gid"))
		}
		if out, gid, did := fence("me"); gid != "302\n" || !strings.Contains(out, "QEMU is not installed") || did != "" {
			t.Errorf("%s: the group got the ID %q, the script said\n%s\nand did %q", cmp.Or(before, "new"), gid, out, did)
		}
	}
	// With QEMU there, the script goes on until a program that the test has not.
	os.WriteFile(filepath.Join(bin, "qemu-system-aarch64"), []byte("#!/bin/sh\n"), 0o755)
	if out, _, did := fence("me"); did != "dseditgroup -o edit -a me -t user _testpilot\n" {
		t.Errorf("with QEMU installed the script did %q, and said\n%s", did, out)
	}
}
