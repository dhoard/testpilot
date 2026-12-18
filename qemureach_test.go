package main

import (
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// QEMU's user network runs as the pool's user, and what a guest sends to
// 10.0.2.2 reaches this host's 127.0.0.1 from 127.0.0.1. The firewall let
// that user reach ports 2200 to 2999 of loopback for the pool's ssh, so a job
// reached every machine's sshd and any service of the host there. Now only
// what comes from 127.0.0.2, where the pool's ssh binds, passes.
func TestFirewallGuestSSH(t *testing.T) {
	job := nftChain(t, "job")
	ssh := place(t, job, "ip saddr 127.0.0.2 ip daddr 127.0.0.0/8 tcp dport 2200-2999 accept")
	if ssh > place(t, job, "fib daddr type local drop") {
		t.Error("the pool's ssh meets the rule that drops this host's addresses first")
	}
	for _, rule := range job {
		if strings.Contains(rule, "127.0.0.0/8") && strings.HasSuffix(rule, "accept") && !strings.Contains(rule, "saddr 127.0.0.2") {
			t.Errorf("the chain job has %q, which QEMU's network meets too", rule)
		}
	}
	if runtime.GOOS != "linux" {
		return
	}
	out, err := exec.Command("bash", "-c", `SSH_KEY=k; . backends/lib.sh; echo "${ssh_opts[*]}"`).CombinedOutput()
	if err != nil || !strings.Contains(string(out), "-o BindAddress=127.0.0.2 ") {
		t.Errorf("the pool's ssh does not bind 127.0.0.2, %v: %s", err, out)
	}
}

// qemu.sh asks whether a machine's port is taken. A try by connecting comes
// from 127.0.0.1, which the firewall refuses to the pool's user, so on Linux
// the kernel's table of sockets is read.
func TestPortTaken(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the backends need bash")
	}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := l.Addr().(*net.TCPAddr).Port
	taken := func() bool {
		return exec.Command("bash", "-c", `SSH_KEY=k; . backends/lib.sh; port_taken "$1"`, "bash", fmt.Sprint(port)).Run() == nil
	}
	if !taken() {
		t.Errorf("port %d is listened on and not seen as taken", port)
	}
	l.Close()
	if taken() {
		t.Errorf("port %d is free and seen as taken", port)
	}
	if runtime.GOOS == "linux" {
		b, _ := os.ReadFile("backends/qemu.sh")
		if strings.Contains(string(b), "/dev/tcp/") || !strings.Contains(string(b), `port_taken "$port"`) {
			t.Error("qemu.sh does not ask port_taken whether its port is taken")
		}
	}
}

// A person who copies the new program and firewall but not the backends would
// have a pool that never reaches its machines. Such a pool does not start, and
// says which step was left out.
func TestOlderBackends(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("the firewall is Linux's")
	}
	dir := t.TempDir()
	run := filepath.Join(dir, "qemu.sh")
	os.WriteFile(run, []byte("#!/bin/sh\n"), 0o755)
	vars := map[string]string{"SERVICE": "none", "POOL": "p", "LOG_DIR": "off", "BACKEND": run}
	os.WriteFile(filepath.Join(dir, "lib.sh"), []byte("ssh_opts=(-F /dev/null)\n"), 0o644)
	if _, _, err := load(vars); err == nil || !strings.Contains(err.Error(), "The backends in "+dir+" are older than this Testpilot") {
		t.Errorf("backends of 1.0 were taken, %v", err)
	}
	os.WriteFile(filepath.Join(dir, "lib.sh"), []byte("ssh_opts=(-o BindAddress=127.0.0.2)\n"), 0o644)
	if _, _, err := load(vars); err != nil && strings.Contains(err.Error(), "older") {
		t.Errorf("the backends of this version were refused, %v", err)
	}
	os.Remove(filepath.Join(dir, "lib.sh"))
	if _, _, err := load(vars); err != nil && strings.Contains(err.Error(), "older") {
		t.Errorf("a qemu.sh of someone's own was refused, %v", err)
	}
	if _, old := olderBackends("backends/qemu.sh"); old {
		t.Error("this branch's own backends are taken for older ones")
	}
}

// A service of this host reaches a qemu.sh pool's jobs by ssh's -R, which
// the firewall lets through only with a line, and the help shows both.
func TestHelpGuestForward(t *testing.T) {
	help, _ := os.ReadFile("help/services.txt")
	for _, line := range []string{`    GUEST_SSH_ARGS="-R 8080:localhost:18080"`, "    ip daddr 127.0.0.1 tcp dport 18080 accept"} {
		if !strings.Contains(string(help), "\n"+line+"\n") {
			t.Errorf("the help does not show %q", line)
		}
	}
}
