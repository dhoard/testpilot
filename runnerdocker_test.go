package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// cannotSentence is what a job's log says where its machine cannot run
// containers, the same for GitHub, GitLab and Forgejo, in place of each
// runner's own words or none.
const cannotSentence = "This job asks for containers, by its image, its container, its services or a docker command, and this machine of a Testpilot pool cannot run them. Send it to a pool whose image has a Podman of its own, in rootless Podman or a Docker that remaps users, or to a pool of virtual machines whose image has Docker, as testpilot help setup shows."

// startRunner runs images/guest/start-runner where the only programs are
// the tools it needs and the fakes given, so that no Docker, Podman or sudo
// of this computer is touched. The runner is a fake that asks docker for its
// version, as GitHub's does first, and then waits a little. It returns what
// was printed and what the fakes were called with.
func startRunner(t *testing.T, fakes map[string]string) (out, calls string) {
	if runtime.GOOS != "linux" {
		t.Skip("a job's containers are for Linux")
	}
	bin := t.TempDir()
	for _, tool := range []string{"bash", "sh", "cat", "sleep", "mktemp", "mkdir", "rm", "chmod", "uname", "ln", "env", "python3"} {
		real, err := exec.LookPath(tool)
		if err != nil {
			t.Skip("this computer has no " + tool)
		}
		os.Symlink(real, filepath.Join(bin, tool))
	}
	log := filepath.Join(bin, "calls")
	for name, does := range fakes {
		os.WriteFile(filepath.Join(bin, name), []byte("#!/bin/sh\necho \"${0##*/} $*\" >> "+log+"\n"+does+"\n"), 0o755)
	}
	os.WriteFile(filepath.Join(bin, "run.sh"), []byte(`#!/bin/sh
docker version; echo "docker ended with $?"
docker create --name job -e A=1 -v "$PWD/work/_actions":"/__w/_actions" -v "$PWD/work/_temp:/__w/_temp:ro" --entrypoint tail image -f /dev/null >/dev/null 2>&1
[ ! -d work/_actions ] || [ ! -d work/_temp ] || echo "the folders to mount were made"
sleep 3
`), 0o755)
	here, _ := filepath.Abs("images/guest")
	cmd := exec.Command(filepath.Join(bin, "bash"), filepath.Join(here, "start-runner"))
	cmd.Env = []string{"PATH=" + bin, "HOME=" + bin, "TMPDIR=" + bin, "RUNNER_DIR=" + bin, "TESTPILOT_KEY=jit", "TESTPILOT_JOB_FILE=" + filepath.Join(bin, "job")}
	b, _ := cmd.CombinedOutput()
	c, _ := os.ReadFile(log)
	return string(b), string(c)
}

// A machine with no Docker and no Podman says in the job's own log why a
// job's containers cannot run there, and so does one whose Podman cannot
// start a container, as in a pool without the four words or a Docker pool,
// and one that may not put Podman's socket where GitHub's runner mounts it.
func TestRunnerSaysWhyNoContainers(t *testing.T) {
	works := "case $1 in run) exit 0 ;; esac"
	for name, fakes := range map[string]map[string]string{
		"nothing":                {},
		"a Podman that cannot":   {"podman": "case $1 in run) echo 'Error: cannot set up namespace' >&2; exit 125 ;; esac", "sudo": ""},
		"a socket it cannot put": {"podman": works, "sudo": "exit 1"},
	} {
		if _, err := os.Stat("/dev/fuse"); err != nil && name == "a socket it cannot put" {
			continue
		}
		out, calls := startRunner(t, fakes)
		if !strings.Contains(out, cannotSentence+"\ndocker ended with 1\n") || strings.Contains(calls, "system service") {
			t.Errorf("with %s the job's log has %q, after\n%s", name, out, calls)
		}
	}
	help, _ := os.ReadFile("help/setup.txt")
	if !strings.Contains(strings.Join(strings.Fields(string(help)), " "), "says that the job asks for containers and that this machine cannot run them") {
		t.Error("the help does not name the sentence that a job's log shows")
	}
}

// A container with a Podman of its own that can start one gives GitHub's
// runner a docker that is Podman, Podman's socket where the runner mounts
// Docker's, and runs the health check of each service that is starting, as
// Podman leaves that to systemd.
func TestRunnerDockerIsPodman(t *testing.T) {
	if _, err := os.Stat("/dev/fuse"); err != nil {
		t.Skip("this computer has no /dev/fuse")
	}
	out, calls := startRunner(t, map[string]string{
		"podman": `case "$1 $2" in "version "*) echo "Podman answers" ;; "ps -q") echo c1 ;;
			"system service") while read -r line; do echo "told $line"; done < "$CONTAINERS_CONF_OVERRIDE" >> "${0%/*}/calls"
				python3 -c 'import os, socket, sys, time; os.chdir(os.path.dirname(sys.argv[1][7:])); socket.socket(socket.AF_UNIX).bind("podman.sock"); time.sleep(30)' "$4" ;; esac`,
		"sudo": "",
	})
	if !strings.Contains(out, "Podman answers\ndocker ended with 0\n") {
		t.Errorf("the runner's docker is not Podman, as it said %q", out)
	}
	for _, want := range []string{
		"podman run --rm -v /usr:/usr:ro --rootfs ",
		"/podman.sock /var/run/docker.sock\n",
		"podman system service --time=0 unix://",
		// The job's own Podman is told its containers' network, which is
		// slirp4netns's own where the image has no testpilot-podman-net.
		"told network_cmd_options = [\"cidr=10.0.2.0/24\"]\n",
		"podman ps -q --filter health=starting\npodman healthcheck run c1\n",
	} {
		if !strings.Contains(calls, want) {
			t.Errorf("the start script did not call %q, in\n%s", want, calls)
		}
	}
	if !strings.Contains(calls, "sudo -n ln -sfn ") {
		t.Errorf("the socket was not put in place as root, in\n%s", calls)
	}
	// Docker makes a folder that is to be mounted and is not there, which
	// GitHub's runner counts on for a job with no action, and Podman
	// refuses one. So the docker that is Podman makes it first.
	if !strings.Contains(out, "the folders to mount were made\n") || !strings.Contains(calls, "podman create --name job -e A=1 -v ") {
		t.Errorf("a folder to mount that was not there was not made, after %q and\n%s", out, calls)
	}
}

// A start script that ends before its runner ran, as where the runner's
// folder is gone, takes what it started with it. Its watcher of the job's
// file held the output open for ever otherwise.
func TestRunnerEndsWhatItStarted(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("a job's containers are for Linux")
	}
	bin := t.TempDir()
	here, _ := filepath.Abs("images/guest")
	cmd := exec.Command("bash", filepath.Join(here, "start-runner"))
	cmd.Env = append(os.Environ(), "PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"), "TMPDIR="+bin, "RUNNER_DIR="+filepath.Join(bin, "gone"),
		"TESTPILOT_KEY=jit", "TESTPILOT_JOB_FILE="+filepath.Join(bin, "job"))
	// A docker of the test's own keeps the script from this computer's.
	os.WriteFile(filepath.Join(bin, "docker"), []byte("#!/bin/sh\n"), 0o755)
	done := make(chan struct{})
	go func() { cmd.CombinedOutput(); close(done) }()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		cmd.Process.Kill()
		t.Error("the start script ended and left its watcher running, which holds its output open")
	}
}

// The words that let a job run containers of its own give its root
// CAP_SYS_ADMIN. In a Docker whose containers' root is the host's, that is
// the host, so docker.sh starts no job with them there. It does where Docker
// says that it remaps users, and where the docker is a rootless Podman. A
// pool without the words is not asked anything.
func TestDockerWordsNeedAnotherRoot(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the backends need bash")
	}
	run := func(info string, env ...string) (string, string, int) {
		bin := t.TempDir()
		calls := filepath.Join(bin, "calls")
		os.WriteFile(filepath.Join(bin, "docker"), []byte("#!/bin/sh\necho \"$*\" >> "+calls+"\ncase $1 in info) printf '%s\\n' \"$FAKE_INFO\" ;; image) echo sha256:0123 ;; run) echo 'Job test completed with result: Succeeded' ;; esac\n"), 0o755)
		cmd := exec.Command("bash", "backends/docker.sh")
		cmd.Env = append(append(os.Environ(), "PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"), "IMAGE=testpilot/runner-linux-podman", "POOL=linux",
			"TESTPILOT_NAME=srv-a.linux-0-abc", "TESTPILOT_SLOT=0", "TESTPILOT_KEY=k", "CPUS=1", "MEMORY_MB=512", "FAKE_INFO="+info), env...)
		out, _ := cmd.CombinedOutput()
		got, _ := os.ReadFile(calls)
		return string(out), string(got), cmd.ProcessState.ExitCode()
	}
	words := "DOCKER_ARGS=--cap-add SYS_ADMIN --device /dev/fuse --device /dev/net/tun --security-opt systempaths=unconfined"
	plain := " Security Options:\n  apparmor\n  seccomp\n   Profile: builtin\n  cgroupns\n Kernel Version: 6.12"
	if out, calls, rc := run(plain, words); rc == 0 || !strings.Contains(out, "a job's root is the host's root in this Docker, so no job starts") || strings.Contains(calls, "run ") {
		t.Errorf("with the words in a Docker whose root is the host's, a job ended with %d and said %q, after\n%s", rc, out, calls)
	}
	remapped := strings.Replace(plain, "  cgroupns", "  userns\n  cgroupns", 1)
	// Every word that is the host is treated alike, and the refusal names
	// the setting by which a person keeps such a pool knowingly, and what a
	// job can then do.
	for _, strong := range []string{"--privileged", "--cap-add ALL", "--cap-add=ALL", "--cap-add=SYS_ADMIN", "--pid host", "--pid=host",
		"-v /var/run/docker.sock:/var/run/docker.sock", "-e A=1 --privileged -e B=2"} {
		out, calls, rc := run(plain, "DOCKER_ARGS="+strong)
		if rc == 0 || strings.Contains(calls, "run ") || !strings.Contains(out, "set GIVE_JOBS_THE_HOST=yes, with which any job can read and change everything on this host") {
			t.Errorf("with %q in a Docker whose root is the host's, a job ended with %d and said %q, after\n%s", strong, rc, out, calls)
		}
		// With the setting the pool is as it was, and Docker is asked nothing.
		if out, calls, rc := run(plain, "DOCKER_ARGS="+strong, "GIVE_JOBS_THE_HOST=yes"); rc != 0 || strings.Contains(calls, "info") || !strings.Contains(calls, " "+strong+" testpilot/runner-linux-podman\n") {
			t.Errorf("with %q and the setting, a job ended with %d and said %q, after\n%s", strong, rc, out, calls)
		}
	}
	// A word that takes a container out of Docker's remapping makes its
	// root the host's again. In a rootless Podman it does not.
	if out, calls, rc := run(remapped, words+" --userns=host"); rc == 0 || strings.Contains(calls, "run ") {
		t.Errorf("out of the remapping, a job ended with %d and said %q, after\n%s", rc, out, calls)
	}
	if out, _, rc := run("host:\n  security:\n    rootless: true\n", words+" --userns=host"); rc != 0 {
		t.Errorf("in a rootless Podman with users of the pool's own, a job ended with %d and said %q", rc, out)
	}
	// Words that are not the host are not asked about.
	if out, calls, rc := run(plain, "DOCKER_ARGS=--cap-add NET_ADMIN -e PID=host -v /srv/cache:/cache"); rc != 0 || strings.Contains(calls, "info") {
		t.Errorf("with words that are not the host, a job ended with %d and said %q, after\n%s", rc, out, calls)
	}
	// Rootless Docker is not taken for it, as its jobs are not fenced from each other on this host.
	if out, calls, rc := run(strings.Replace(plain, "  cgroupns", "  rootless\n  cgroupns", 1), words); rc == 0 || strings.Contains(calls, "run ") {
		t.Errorf("with the words in a rootless Docker, a job ended with %d and said %q, after\n%s", rc, out, calls)
	}
	for _, info := range []string{remapped, "host:\n  security:\n    rootless: true\n"} {
		if out, calls, rc := run(info, words); rc != 0 || !strings.Contains(calls, " --cap-add SYS_ADMIN --device /dev/fuse ") {
			t.Errorf("where a job's root is another user (%q), a job ended with %d and said %q, after\n%s", info, rc, out, calls)
		}
	}
	if out, calls, rc := run(plain); rc != 0 || strings.Contains(calls, "info") {
		t.Errorf("a pool without the words ended with %d and said %q, after\n%s", rc, out, calls)
	}
}

// A machine with Docker is left as it is.
func TestRunnerKeepsDocker(t *testing.T) {
	out, calls := startRunner(t, map[string]string{"docker": `echo "Docker answers"`, "podman": "", "sudo": ""})
	if !strings.Contains(out, "Docker answers\ndocker ended with 0\n") || strings.Contains(calls, "podman") || strings.Contains(calls, "sudo") {
		t.Errorf("a machine with Docker said %q, after\n%s", out, calls)
	}
}

// In a container with no Docker and no Podman, Forgejo's runner finds a
// socket that answers what it asks of Docker with the sentence, so that a
// job that names a container fails with it and not with the runner's own
// words for a Docker it cannot find. A virtual machine is given none.
func TestForgejoSaysWhyNoContainers(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("a job's containers are for Linux")
	}
	for _, tool := range []string{"socat", "curl"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skip("this computer has no " + tool)
		}
	}
	here, _ := filepath.Abs("images/guest")
	const key = "7 u-u tok https://forgejo.example.com self-hosted"
	for _, machine := range []bool{false, true} {
		bin := t.TempDir()
		tools := []string{"bash", "sh", "cat", "sleep", "mktemp", "chmod", "uname", "od", "tr", "rm", "socat", "curl", "seq"}
		for _, tool := range tools {
			if real, err := exec.LookPath(tool); err == nil {
				os.Symlink(real, filepath.Join(bin, tool))
			}
		}
		// The runner asks Docker as Forgejo's does for a job with a container.
		os.WriteFile(filepath.Join(bin, "forgejo-runner"), []byte(`#!/bin/sh
sleep 0.5
if [ -z "$DOCKER_HOST" ]; then echo "no Docker was named"; else curl -s -m 5 --unix-socket "${DOCKER_HOST#unix://}" http://docker/v1.40/info; echo; fi
`), 0o755)
		cmd := exec.Command(filepath.Join(bin, "bash"), filepath.Join(here, "start-forgejo"))
		cmd.Env = []string{"PATH=" + bin, "HOME=" + bin, "TMPDIR=" + bin}
		if machine {
			cmd.Stdin = strings.NewReader(key + "\n")
		} else {
			cmd.Env = append(cmd.Env, "TESTPILOT_KEY="+key)
		}
		done := make(chan string)
		go func() { out, _ := cmd.CombinedOutput(); done <- string(out) }()
		var out string
		select {
		case out = <-done:
		case <-time.After(20 * time.Second):
			cmd.Process.Kill()
			out = <-done
		}
		if want := `{"message":"` + cannotSentence + `"}`; machine == strings.Contains(out, want) || machine != strings.Contains(out, "no Docker was named") {
			t.Errorf("in a virtual machine %v, Forgejo's runner was answered %q", machine, out)
		}
	}
}
