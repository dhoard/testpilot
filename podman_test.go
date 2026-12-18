package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// fakePodman puts a podman on the path that writes down how it was called.
// info answers with FAKE_INFO, and run prints FAKE_SAYS. The host's address
// is 10.0.0.2. A packet to an address in FAKE_REFUSED is refused as the
// firewall refuses it, one to an address in FAKE_UNROUTED has no route, and
// any other leaves. FAKE_SLOW keeps a send from ending in time. Once the
// file FAKE_FLUSHED is there, nothing is refused any more. A run lasts
// FAKE_RUNS seconds. The wait between two looks is the real one.
func fakePodman(t *testing.T) (bin, calls string) {
	bin = t.TempDir()
	calls = filepath.Join(bin, "calls")
	os.WriteFile(filepath.Join(bin, "podman"), []byte(`#!/usr/bin/env bash
echo "$*" >> "`+calls+`"
case $1 in
  info) if [ $# = 1 ]; then echo "    rootless: true"; else echo "$FAKE_INFO"; fi ;;
  image) echo sha256:0123 ;;
  run) echo "with TMPDIR=$TMPDIR" >> "`+calls+`"; printf '%s\n' "${FAKE_SAYS:-}"; sleep "${FAKE_RUNS:-0}" ;;
esac
`), 0o755)
	os.WriteFile(filepath.Join(bin, "ip"), []byte(`#!/bin/sh
case "$* " in
  *" addr "*) echo "2: eth0    inet 10.0.0.2/24 brd 10.0.0.255 scope global eth0\\       valid_lft forever preferred_lft forever" ;;
  *" route get "*) for to; do :; done
    case " $FAKE_UNROUTED " in *" $to "*) echo "RTNETLINK answers: Network is unreachable" >&2; exit 2 ;; esac
    echo "$to via 10.0.0.1 dev eth0 src 10.0.0.2 uid 1" ;;
esac
`), 0o755)
	os.WriteFile(filepath.Join(bin, "timeout"), []byte(`#!/bin/sh
for to; do :; done
[ -z "$FAKE_SLOW" ] || exit 124
case $1 in 5) exec /usr/bin/timeout "$@" ;; esac
[ ! -e "$FAKE_FLUSHED" ] || FAKE_REFUSED=
case " $FAKE_REFUSED " in *" $to "*) echo "_: line 1: echo: write error: Operation not permitted" >&2; exit 1 ;; esac
case " $FAKE_UNROUTED " in *" $to "*) echo "_: connect: Network is unreachable" >&2; exit 1 ;; esac
`), 0o755)
	return bin, calls
}

// podman.sh runs docker.sh with Podman, and refuses to run a job whose
// limits Podman cannot keep, or one that the firewall does not guard.
func TestPodmanBackend(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("podman.sh is for Linux")
	}
	all := "v2 systemd [cpuset cpu io memory pids]"
	run := func(guarded bool, env []string, args ...string) (string, string, int) {
		bin, calls := fakePodman(t)
		refused := map[bool]string{true: "10.0.0.2 169.254.169.254"}[guarded]
		cmd := exec.Command("bash", append([]string{"backends/podman.sh"}, args...)...)
		cmd.Env = append(append(os.Environ(), "PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"), "XDG_RUNTIME_DIR="+t.TempDir(),
			"IMAGE=testpilot/runner-linux", "POOL=linux", "TESTPILOT_NAME=srv-a.linux-0-abc", "TESTPILOT_SLOT=0", "TESTPILOT_KEY=k",
			"CPUS=1", "MEMORY_MB=512", "FAKE_INFO="+all, "FAKE_SAYS=Job test completed with result: Succeeded",
			"FAKE_REFUSED="+refused, "FAKE_UNROUTED=", "FAKE_SLOW=", "FAKE_FLUSHED=", "FAKE_RUNS="), env...)
		out, _ := cmd.CombinedOutput()
		got, _ := os.ReadFile(calls)
		return string(out), string(got), cmd.ProcessState.ExitCode()
	}

	// A job gets a network of its own, and the limits.
	out, calls, rc := run(true, nil)
	if rc != 0 || !strings.Contains(calls, "run --name srv-a.linux-0-abc --label testpilot.pool=linux") ||
		!strings.Contains(calls, " --network pasta --init --memory 512m --pids-limit 8192 --log-driver none --cpuset-cpus ") {
		t.Errorf("a job ended with %d and said %q, after\n%s", rc, out, calls)
	}
	if _, calls, _ := run(true, []string{"NETWORK=testpilot"}); !strings.Contains(calls, " --network testpilot ") {
		t.Errorf("NETWORK was not kept, in\n%s", calls)
	}

	// A job's root is none of this host's own users, unless a person says
	// otherwise, whose word comes last.
	if !strings.Contains(calls, " -e TESTPILOT_KEY --userns=nomap testpilot/runner-linux\n") {
		t.Errorf("a job has no users of its own, in\n%s", calls)
	}
	if _, calls, _ := run(true, []string{"DOCKER_ARGS=--userns=keep-id --cap-add SYS_ADMIN"}); !strings.Contains(calls, " --userns=nomap --userns=keep-id --cap-add SYS_ADMIN testpilot/runner-linux\n") {
		t.Errorf("a person's own DOCKER_ARGS do not come last, in\n%s", calls)
	}
	if _, calls, _ := run(true, nil, "try", "true"); !strings.Contains(calls, " --userns=nomap --entrypoint sh testpilot/runner-linux -c true\n") {
		t.Errorf("testpilot try has no users of its own, in\n%s", calls)
	}
	// Such a root cannot pass through the pool user's home, where a pool's
	// TMPDIR is, so the container is started with one that he can.
	if _, calls, _ := run(true, []string{"TMPDIR=" + t.TempDir()}); !strings.Contains(calls, "\nwith TMPDIR=/tmp\n") {
		t.Errorf("the container was started with the pool's own TMPDIR, in\n%s", calls)
	}

	// A failed job is kept as docker.sh keeps it, in the words Podman takes.
	_, calls, rc = run(true, []string{"FAKE_SAYS=Job test completed with result: Failed", "KEEP_FAILED=1"})
	if rc != 0 || !strings.Contains(calls, "\ncommit -q --change LABEL testpilot.pool=linux") ||
		!strings.Contains(calls, "\nimages --filter label=testpilot.pool=linux --filter reference=testpilot/kept --format {{.Repository}}:{{.Tag}}\n") {
		t.Errorf("a failed job ended with %d, after\n%s", rc, calls)
	}

	// Limits that Podman cannot keep stop the job before it starts, and
	// testpilot try takes that for a machine that never ran.
	says := "podman.sh needs cgroup v2, lingering for "
	for _, info := range []string{"v2 systemd [cpu io memory pids]", "v2 systemd [cpuset cpu io pids]", "v2 cgroupfs [cpuset cpu io memory pids]", "v1 systemd [cpuset cpu io memory pids]", ""} {
		for _, args := range [][]string{nil, {"try", "true"}} {
			out, calls, rc := run(true, []string{"FAKE_INFO=" + info}, args...)
			if want := map[bool]int{true: 1, false: 125}[args == nil]; rc != want || !strings.Contains(out, says) || strings.Contains(calls, "run ") {
				t.Errorf("with %q, %v ended with %d and said %q, after\n%s", info, args, rc, out, calls)
			}
		}
	}

	// A pool that cannot see the user's runtime folder says so, and not
	// that the limits are at fault.
	if out, calls, rc := run(true, []string{"XDG_RUNTIME_DIR=" + filepath.Join(t.TempDir(), "hidden")}); rc != 1 ||
		!strings.Contains(out, "hidden. It needs lingering for ") || strings.Contains(out, says) || calls != "" {
		t.Errorf("with no runtime folder a job ended with %d and said %q, after\n%s", rc, out, calls)
	}

	// Nor does a job start where the firewall is not loaded, unless the
	// host guards its network otherwise. testpilot try runs a person's own
	// command, and does not look.
	says = "the firewall of deploy/testpilot.nft is not loaded for "
	out, calls, rc = run(false, nil)
	if rc != 1 || !strings.Contains(out, says) || strings.Contains(calls, "run ") {
		t.Errorf("without the firewall a job ended with %d and said %q, after\n%s", rc, out, calls)
	}
	if out, _, rc := run(false, []string{"FIREWALL=own"}); rc != 0 {
		t.Errorf("with FIREWALL=own a job ended with %d and said %q", rc, out)
	}
	if out, _, rc := run(false, nil, "try", "true"); rc != 0 {
		t.Errorf("testpilot try ended with %d and said %q", rc, out)
	}

	// Another firewall that keeps this host shut and the local network
	// open is not ours, and a send that did not end in time shows nothing.
	for _, env := range [][]string{{"FAKE_REFUSED=10.0.0.2"}, {"FAKE_REFUSED=169.254.169.254"}, {"FAKE_SLOW=yes"}} {
		if out, calls, rc := run(true, env); rc != 1 || !strings.Contains(out, says) || strings.Contains(calls, "run ") {
			t.Errorf("with %v a job ended with %d and said %q, after\n%s", env, rc, out, calls)
		}
	}
	// Rules that are flushed while a job runs end the job, and a job whose
	// rules stay is left alone.
	flushed := filepath.Join(t.TempDir(), "flushed")
	time.AfterFunc(time.Second, func() { os.WriteFile(flushed, nil, 0o644) })
	out, calls, _ = run(true, []string{"FAKE_FLUSHED=" + flushed, "FAKE_RUNS=8"})
	if !strings.Contains(out, "was unloaded while this job ran") || !strings.Contains(calls, "\nrm -f srv-a.linux-0-abc\n") {
		t.Errorf("with its rules flushed a job said %q, after\n%s", out, calls)
	}
	if out, calls, rc := run(true, []string{"FAKE_RUNS=6"}); rc != 0 || strings.Contains(out, "unloaded") || strings.Count(calls, "rm -f") != 1 {
		t.Errorf("a guarded job ended with %d and said %q, after\n%s", rc, out, calls)
	}

	// A host with no route out is guarded if it refuses its own address,
	// as nothing it sends can reach the local network.
	if out, _, rc := run(true, []string{"FAKE_REFUSED=10.0.0.2", "FAKE_UNROUTED=169.254.169.254"}); rc != 0 {
		t.Errorf("with no route a job ended with %d and said %q", rc, out)
	}
}

// The pool's drop-in opens the user's own runtime folder and no more, so
// that /home, /root and the host's /tmp stay hidden. The help fills in the
// user's number, without which systemd cannot start the pool.
func TestPodmanDropIn(t *testing.T) {
	conf, _ := os.ReadFile("deploy/podman.conf")
	for _, want := range []string{"\nAfter=user@UID.service\n", "\nNoNewPrivileges=no\n", "\nProtectHome=tmpfs\n", "\nBindPaths=/run/user/UID\n"} {
		if !strings.Contains(string(conf), want) {
			t.Errorf("deploy/podman.conf lacks %q", want)
		}
	}
	for _, not := range []string{"ProtectHome=no", "PrivateTmp"} {
		if strings.Contains(string(conf), not) {
			t.Errorf("deploy/podman.conf has %s", not)
		}
	}
	help, _ := os.ReadFile("help/setup.txt")
	if !strings.Contains(string(help), `sed "s/UID/$id/" deploy/podman.conf | sudo tee /etc/systemd/system/testpilot@podman.service.d/podman.conf`) {
		t.Error("the help does not fill in the user's number")
	}
}

// With a real Podman, set TESTPILOT_PODMAN=yes to try podman.sh. The user
// needs what testpilot help setup asks for, but the firewall, as the test
// sets FIREWALL=own. It builds a small image from busybox.
func TestPodmanReal(t *testing.T) {
	if os.Getenv("TESTPILOT_PODMAN") == "" {
		t.Skip("set TESTPILOT_PODMAN=yes to try a real Podman")
	}
	// Not in /tmp, which may not be the folder that Podman sees there.
	dir, err := os.MkdirTemp(".", "podman-test-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	os.WriteFile(filepath.Join(dir, "Containerfile"), []byte("FROM docker.io/library/busybox\nENTRYPOINT [\"echo\", \"Job test completed with result: Failed\"]\n"), 0o644)
	image := fmt.Sprintf("testpilot-test/podman-%d", time.Now().UnixNano())
	if out, err := exec.Command("podman", "build", "-q", "-t", image, dir).CombinedOutput(); err != nil {
		t.Fatalf("podman build gave %s, %v", out, err)
	}
	name := strings.ReplaceAll(image[len("testpilot-test/"):], "-", ".")
	kept := "testpilot/kept:" + name
	defer exec.Command("podman", "rmi", "-f", image, kept).Run()
	backend := func(args ...string) (string, int) {
		cmd := exec.Command("bash", append([]string{"backends/podman.sh"}, args...)...)
		cmd.Env = append(os.Environ(), "IMAGE="+image, "POOL=podman-test", "TESTPILOT_NAME="+name, "TESTPILOT_SLOT=0", "TESTPILOT_KEY=k",
			"CPUS=1", "MEMORY_MB=256", "FIREWALL=own", "KEEP_FAILED=1")
		out, _ := cmd.CombinedOutput()
		return string(out), cmd.ProcessState.ExitCode()
	}

	out, rc := backend("try", "cat /sys/fs/cgroup/memory.max /sys/fs/cgroup/pids.max; nproc; exit 7")
	if rc != 7 || !strings.Contains(out, "268435456\n8192\n1\n") {
		t.Errorf("testpilot try ended with %d and said %q", rc, out)
	}
	out, rc = backend()
	if rc != 0 || !strings.Contains(out, "::testpilot:: KEPT=yes") {
		t.Errorf("a failed job ended with %d and said %q", rc, out)
	}
	if err := exec.Command("podman", "image", "exists", kept).Run(); err != nil {
		t.Errorf("the failed job was not kept, %v", err)
	}
	if left, _ := exec.Command("podman", "ps", "-a", "-q", "--filter", "name="+name).Output(); len(left) > 0 {
		t.Errorf("containers were left, %s", left)
	}
}
