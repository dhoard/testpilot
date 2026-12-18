package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"testing"
	"time"
)

// start-gitlab without a word writes what it wrote in 1.0.1, to the byte,
// so a pool that stands runs every job on the machine as before. With the
// word docker it asks Docker first and has GitLab's Docker executor run the
// job, in ruby:3.1 where the job names no image, or in the image that the
// next word names. Where there is no Docker but a Podman, it starts Podman's
// service at a socket of its own and gives the executor that, with a network
// for each job and nothing privileged. The runner's token stays in a file of
// its user alone.
func TestGitLabDockerWord(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the guest scripts need bash")
	}
	here, _ := filepath.Abs("images/guest")
	const before = `[[runners]]
  name = "testpilot"
  url = "https://gitlab.example.com"
  token = "tok"
  executor = "shell"
  shell = "bash"
`
	// In a container that cannot run one, a job that names an image ends
	// before its sources are fetched, with the sentence that every service's
	// job gets there. GitLab's shell executor would run it with the wrong
	// tools and say nothing. GitLab shows the script's first line in every
	// job's log, so that line says whose it is.
	const refuses = `  pre_get_sources_script = '''
# Testpilot looks whether this job asks for containers
if [ -n "${CI_JOB_IMAGE:-}" ]; then
  echo "` + cannotSentence + `"
  exit 1
fi
'''
`
	script := strings.TrimSuffix(strings.SplitN(refuses, "'''\n", 2)[1], "'''\n")
	for image, want := range map[string]int{"": 0, "postgres:17": 1} {
		cmd := exec.Command("sh", "-c", script)
		cmd.Env = append(os.Environ(), "CI_JOB_IMAGE="+image)
		out, _ := cmd.CombinedOutput()
		if cmd.ProcessState.ExitCode() != want || (want == 1) != (string(out) == cannotSentence+"\n") {
			t.Errorf("a job with the image %q ended with %d before its sources and said %q", image, cmd.ProcessState.ExitCode(), out)
		}
	}
	docker := func(image string) string {
		return strings.Replace(before, `"shell"`, `"docker"`, 1) + "  [runners.docker]\n    image = \"" + image + "\"\n    privileged = true\n    volumes = [\"/certs/client\", \"/cache\"]\n"
	}
	podman := func(image string) string {
		return strings.Replace(before, `"shell"`, `"docker"`, 1) + "  environment = [\"FF_NETWORK_PER_BUILD=true\"]\n  [runners.docker]\n    host = \"unix://{DIR}/podman.sock\"\n    image = \"" + image + "\"\n"
	}
	// The script finds only the tools it needs and the stand-ins, so that a
	// Docker or Podman of this computer is not taken for the image's.
	tools := t.TempDir()
	for _, name := range []string{"bash", "sh", "cat", "cut", "ls", "pwd", "python3", "sed", "seq", "sleep"} {
		if path, err := exec.LookPath(name); err == nil {
			os.Symlink(path, filepath.Join(tools, name))
		} else if name == "python3" {
			t.Skip("the stand-in for Podman needs python3")
		}
	}
	onLinux(tools)
	// The machine's folder is found in TMPDIR, where macOS's mktemp puts
	// nothing that is not named in full.
	mktemp, err := exec.LookPath("mktemp")
	if err != nil {
		t.Skip("there is no mktemp")
	}
	os.WriteFile(filepath.Join(tools, "mktemp"), []byte("#!/bin/sh\nexec "+mktemp+" -d \"$TMPDIR/tmp.XXXXXXXX\"\n"), 0o755)
	for _, c := range []struct {
		name   string
		words  []string
		has    string
		config string
		asked  string
		says   string
		// A virtual machine reads its key on standard input, and a
		// container has it in TESTPILOT_KEY.
		machine bool
	}{
		{name: "no word in a virtual machine", has: "docker podman", config: before, machine: true},
		{name: "no word in a container", has: "docker podman", config: before + refuses},
		{name: "docker", words: []string{"docker"}, has: "docker podman", config: docker("ruby:3.1"), asked: "docker version\n"},
		{name: "an image", words: []string{"docker", "registry.example.com/ci/base:1"}, has: "docker", config: docker("registry.example.com/ci/base:1"), asked: "docker version\n"},
		{name: "Docker that does not answer", words: []string{"docker"}, has: "docker broken",
			asked: "docker version\n", says: "start-gitlab docker needs Docker in the image, which images/guest/setup-docker.sh installs\n"},
		{name: "neither", words: []string{"docker"}, says: "start-gitlab docker needs Docker in the image, which images/guest/setup-docker.sh installs\n"},
		{name: "Podman alone", words: []string{"docker"}, has: "podman", config: podman("ruby:3.1"), asked: "podman system service --time=0 unix://{DIR}/podman.sock\n"},
		{name: "Podman and an image", words: []string{"docker", "alpine:3.22"}, has: "docker broken podman", config: podman("alpine:3.22"),
			asked: "docker version\npodman system service --time=0 unix://{DIR}/podman.sock\n"},
		{name: "Podman whose service does not start", words: []string{"docker"}, has: "podman mute",
			asked: "podman system service --time=0 unix://{DIR}/podman.sock\n", says: "start-gitlab docker could not start Podman's service\n"},
		{name: "another word", words: []string{"podman"}, has: "docker podman", says: "start-gitlab takes the word docker or none, not podman\n"},
	} {
		bin := t.TempDir()
		os.WriteFile(filepath.Join(bin, "gitlab-runner"), []byte("#!/bin/sh\npwd > \"$BIN/work\"; cat config.toml > \"$BIN/config\"; ls -l config.toml | cut -c1-10 > \"$BIN/mode\"\n"), 0o755)
		for _, has := range strings.Fields(c.has) {
			switch has {
			case "docker":
				os.WriteFile(filepath.Join(bin, "docker"), []byte("#!/bin/sh\necho \"docker $*\" >> \"$BIN/asked\"; [ ! -e \"$BIN/broken\" ]\n"), 0o755)
			case "podman":
				// Podman's service makes its socket, unless it is mute.
				os.WriteFile(filepath.Join(bin, "podman"), []byte("#!/bin/sh\necho \"podman $*\" >> \"$BIN/asked\"\n[ -e \"$BIN/mute\" ] || python3 -c 'import os, socket, sys; os.chdir(os.path.dirname(sys.argv[1][7:])); socket.socket(socket.AF_UNIX).bind(\"podman.sock\")' \"$4\"\n"), 0o755)
			default:
				os.WriteFile(filepath.Join(bin, has), nil, 0o600)
			}
		}
		cmd := exec.Command("bash", append([]string{filepath.Join(here, "start-gitlab")}, c.words...)...)
		cmd.Env = []string{"PATH=" + bin + string(os.PathListSeparator) + tools, "HOME=" + bin, "TMPDIR=" + bin, "BIN=" + bin, "TESTPILOT_KEY=7 tok https://gitlab.example.com"}
		if c.machine {
			cmd.Env, cmd.Stdin = cmd.Env[:len(cmd.Env)-1], strings.NewReader("7 tok https://gitlab.example.com\n")
		}
		out, err := cmd.CombinedOutput()
		work, _ := os.ReadFile(filepath.Join(bin, "work"))
		there := func(s string) string {
			if len(work) == 0 {
				found, _ := filepath.Glob(filepath.Join(bin, "tmp.*"))
				work = []byte(strings.Join(found, ""))
			}
			return strings.ReplaceAll(s, "{DIR}", strings.TrimSpace(string(work)))
		}
		config, _ := os.ReadFile(filepath.Join(bin, "config"))
		asked, _ := os.ReadFile(filepath.Join(bin, "asked"))
		if string(config) != there(c.config) || string(asked) != there(c.asked) || (err == nil) != (c.says == "") || string(out) != c.says {
			t.Errorf("%s: it gave %v and said %q, asked %q, and the runner read\n%s", c.name, err, out, asked, config)
		}
		if mode, _ := os.ReadFile(filepath.Join(bin, "mode")); c.config != "" && string(mode) != "-rw-------\n" {
			t.Errorf("%s: the runner's token is in a file of mode %s", c.name, mode)
		}
	}
}

// guestDocker stands in for the docker command in a guest. It notes what it
// is asked, without the secret's file, runs the pretend runner as a
// container's process, and pauses, resumes and signals it as Docker does a
// container. Like Docker, it runs nothing in a container that is paused.
const guestDocker = `#!/usr/bin/env bash
note=$*
case $1 in
  version) echo "$note" >>"$NOTES/asked"; [ ! -e "$NOTES/broken" ]; exit ;;
  run)
    args=("$@")
    for ((i = 0; i < ${#args[@]}; i++)); do
      [ "${args[i]}" != --env-file ] || { cat "${args[i + 1]}" >"$NOTES/envfile"; note=${note/${args[i + 1]}/FILE}; }
    done
    echo "$note" >>"$NOTES/asked"
    echo $$ >"$NOTES/pid"
    exec java from-docker "-Dbitbucket.pipelines.runner.directory.working=$NOTES/work" ;;
esac
[ "$1" != exec ] || note="exec $2 ${!#}"
[ "$1" != inspect ] || note="inspect ${!#}"
echo "$note" >>"$NOTES/asked"
pid=$(cat "$NOTES/pid")
case $1 in
  inspect) echo "$pid" ;;
  pause) kill -STOP "$pid" && touch "$NOTES/paused" ;;
  unpause) [ -e "$NOTES/paused" ] || { echo "the container is not paused" >&2; exit 1; }
    rm "$NOTES/paused"; kill -CONT "$pid" ;;
  kill) kill -KILL "$pid" ;;
  exec) [ ! -e "$NOTES/paused" ] || { echo "the container is paused" >&2; exit 1; }
    # On a busy machine docker exec takes a while.
    [ ! -e "$NOTES/slow" ] || sleep 2
    kill "-${!#}" "$pid" ;;
esac
`

// dockerGuest runs start-bitbucket docker in an image whose docker and
// runner play a part, as guest does for the runner on the machine.
func dockerGuest(t *testing.T, play, key string, words ...string) (out string, err error, noted func(string) string) {
	if runtime.GOOS == "windows" {
		t.Skip("the scripts need bash")
	}
	home := t.TempDir()
	os.MkdirAll(filepath.Join(home, "bitbucket-runner", "bin"), 0o700)
	// The container's java is named java, as start-bitbucket finds it so.
	java := fakeJava
	if bash, err := exec.LookPath("bash"); err == nil {
		java = strings.Replace(java, "#!/usr/bin/env bash", "#!"+bash, 1)
	}
	os.WriteFile(filepath.Join(home, "java"), []byte(java), 0o700)
	os.WriteFile(filepath.Join(home, "docker"), []byte(guestDocker), 0o700)
	onLinux(home)
	var env []string
	switch play {
	case "broken":
		os.WriteFile(filepath.Join(home, "broken"), nil, 0o600)
	case "eager":
		// A runner that goes on a moment after it is let go, as the real one
		// does, on a machine whose docker exec is slow.
		os.WriteFile(filepath.Join(home, "slow"), nil, 0o600)
		env = append(env, "PAUSES=6")
	}
	cmd := exec.CommandContext(t.Context(), "bash", append([]string{"images/guest/start-bitbucket"}, words...)...)
	cmd.Env = []string{"HOME=" + home, "SHELL=" + os.Getenv("SHELL"), "TMPDIR=" + home, "PATH=" + home + string(os.PathListSeparator) + os.Getenv("PATH"), "NOTES=" + home, "PLAY=" + play, "TESTPILOT_KEY=" + key}
	cmd.Env = append(cmd.Env, env...)
	ownGroup(cmd)
	t.Cleanup(func() {
		killGroup(cmd)
		for end := time.Now().Add(5 * time.Second); os.RemoveAll(home) != nil && time.Now().Before(end); {
			time.Sleep(10 * time.Millisecond)
		}
	})
	b, err := cmd.CombinedOutput()
	return string(b), err, func(name string) string {
		b, err := os.ReadFile(filepath.Join(home, name))
		if err != nil {
			return "missing"
		}
		return strings.TrimSpace(string(b))
	}
}

// With the word docker the runner is Bitbucket's Linux Docker one, started
// as Atlassian's own command starts it. It is held, told to stop and ended
// as the one on the machine is, through its container, and its secret is in
// no command line.
func TestStartBitbucketDocker(t *testing.T) {
	const key = "u-1 id-1 sec-1 w-w r-r"
	const run = "run --rm --name testpilot-runner -v /tmp:/tmp -v /var/run/docker.sock:/var/run/docker.sock -v /var/lib/docker/containers:/var/lib/docker/containers:ro " +
		"-e ACCOUNT_UUID={w-w} -e REPOSITORY_UUID={r-r} -e RUNNER_UUID={u-1} -e OAUTH_CLIENT_ID=id-1 -e RUNTIME_PREREQUISITES_ENABLED=true -e WORKING_DIRECTORY=/tmp " +
		"-e JAVA_TOOL_OPTIONS=-Dbitbucket.pipelines.runner.shutdown.timeout.seconds=604800 --env-file FILE " +
		"docker-public.packages.atlassian.com/sox/atlassian/bitbucket-pipelines-runner:8.0.0@sha256:c69c58b2826a2ebbf98a9d470aa39cae47066f0d1465bf8f4ad7fdb14e031dc6"
	out, err, noted := dockerGuest(t, "passed", key, "docker")
	at := 0
	for _, w := range []string{"] Runner version: 8.0.0\nCurrent runner version: '8.0.0'\n", "stepUuid={s-1}}\nListening for Jobs\n::testpilot:: RUN_ID=p-p\n::testpilot:: JOB=s-1\nRunning job: s-1\n",
		"] Updating step progress to PARSING_TEST_RESULTS.\n::testpilot:: LEAVING\n", "\nJob completed with result: Succeeded\n", "] Shutdown completed\n"} {
		i := strings.Index(out[at:], w)
		if i < 0 {
			t.Fatalf("after %d characters there is no %q in\n%s", at, w, out)
		}
		at += i
	}
	// The runner is told from the machine while its container is paused,
	// where the machine shows its processes, and goes on only then.
	told := "inspect testpilot-runner"
	want := "version\n" + run + "\npause testpilot-runner\n" + told + "\nunpause testpilot-runner"
	if _, err := os.Stat("/proc/self/cgroup"); err != nil {
		told = "exec testpilot-runner TERM"
		want = "version\n" + run + "\npause testpilot-runner\ninspect testpilot-runner\nunpause testpilot-runner\n" + told + "\nunpause testpilot-runner"
	}
	if got := noted("asked"); err != nil || got != want {
		t.Errorf("it gave %v, and Docker was asked\n%s\nwant\n%s", err, got, want)
	}
	if told := noted("told"); told != "Updating step progress to PARSING_TEST_RESULTS." || strings.Count(out, "Executing step.") != 1 {
		t.Errorf("the runner was told to stop after %q\n%s", told, out)
	}
	if secret := noted("envfile"); secret != "OAUTH_CLIENT_SECRET=sec-1" || strings.Contains(noted("asked"), "sec-1") {
		t.Errorf("the secret is in Docker's command line, or not in its file, which holds %q", secret)
	}
	if started := noted("started"); !strings.HasPrefix(started, "from-docker\n") {
		t.Errorf("the runner was not the one in the container\n%s", started)
	}

	// A workspace's runner is given no repository.
	if out, err, noted := dockerGuest(t, "passed", "u-1 id-1 sec-1 w-w", "docker"); err != nil || strings.Contains(noted("asked"), "REPOSITORY_UUID") || !strings.Contains(noted("asked"), "-e ACCOUNT_UUID={w-w} -e RUNNER_UUID={u-1} ") {
		t.Errorf("a workspace's runner gave %v, and Docker was asked\n%s\n%s", err, noted("asked"), out)
	}
	// A step that was over before it began is told to stop as it is.
	if out, err, noted := dockerGuest(t, "skipped", key, "docker"); err != nil || !strings.HasSuffix(noted("asked"), "\n"+told) || strings.Contains(noted("asked"), "\npause ") {
		t.Errorf("a step that was skipped gave %v, and Docker was asked\n%s\n%s", err, noted("asked"), out)
	}
	// A runner that goes on at once when it is let go, where docker exec is
	// slow, is told before it is let go, and takes no step of another.
	if _, err := os.Stat("/proc/self/cgroup"); err == nil {
		out, err, noted := dockerGuest(t, "eager", key, "docker")
		if err != nil || strings.Count(out, "Executing step.") != 1 || noted("told") != "Updating step progress to PARSING_TEST_RESULTS." {
			t.Errorf("a runner let go before it was told gave %v, and was told after %q\n%s", err, noted("told"), out)
		}
	}
	// A runner that does not stop is ended with its container.
	out, err, noted = dockerGuest(t, "deaf", key, "docker")
	if err == nil || !strings.HasSuffix(out, "start-bitbucket ended the runner. It took a second step.\n") || noted("second") != "missing" || !strings.HasSuffix(noted("asked"), "\nkill testpilot-runner") {
		t.Errorf("a deaf runner gave %v, and Docker was asked\n%s\n%s", err, noted("asked"), out)
	}
	// Without Docker in the image it says so, and with another word too,
	// and no runner is started.
	for play, c := range map[string]struct{ word, says string }{
		"broken": {"docker", "start-bitbucket docker needs Docker in the image, which images/guest/setup-docker.sh installs\n"},
		"passed": {"podman", "start-bitbucket takes the word docker or none, not podman\n"},
	} {
		if out, err, noted := dockerGuest(t, play, key, c.word); err == nil || out != c.says || noted("started") != "missing" {
			t.Errorf("with the word %s it gave %v and said %q", c.word, err, out)
		}
	}
	// Without the word the runner is on the machine, and Docker is not asked.
	if out, err, noted := dockerGuest(t, "passed", key); err != nil || noted("asked") != "missing" || !strings.Contains(noted("started"), "\n-Dbitbucket.pipelines.runner.runtime=linux-shell\n") {
		t.Errorf("without the word it gave %v, and Docker was asked %q\n%s", err, noted("asked"), out)
	}
}

// A pool whose machines run their steps in Docker makes its runners with
// Bitbucket's label for that kind, and any other pool as before.
func TestBitbucketDockerLabel(t *testing.T) {
	for cmd, want := range map[string]string{
		"/usr/local/bin/start-bitbucket docker":                         "self.hosted linux my.label",
		"sudo mkdir -p /share && /usr/local/bin/start-bitbucket docker": "self.hosted linux my.label",
		"/usr/local/bin/start-bitbucket":                                "self.hosted linux.shell my.label",
		"":                                                              "self.hosted linux.shell my.label",
	} {
		b := newBitbucket(t, "repositories/acme/api")
		s := bbScript(t, b)
		s.env = append(s.env, "GUEST_CMD="+cmd)
		if _, err := s.Start(t.Context(), "srv-a-linux-0-abc123", []string{"my-label"}); err != nil || b.labels() != want {
			t.Errorf("with GUEST_CMD=%q the runner has the labels %s, %v, want %s", cmd, b.labels(), err, want)
		}
	}
}

// build-qemu.sh runs each script it is given in the guest, in the order
// given, and one script or none as before.
func TestBuildQemuScripts(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("build-qemu.sh is for a Linux host")
	}
	here, _ := filepath.Abs("images/build-qemu.sh")
	for _, c := range []struct {
		name    string
		scripts []string
		ran     string
		says    string
	}{
		{name: "none"},
		{name: "one", scripts: []string{"a"}, ran: "a\n"},
		{name: "several", scripts: []string{"b", "a", "c"}, ran: "b\na\nc\n"},
		{name: "an empty word", scripts: []string{"", "a"}, ran: "a\n"},
		{name: "one missing", scripts: []string{"a", "gone"}, says: "there is no script gone\n"},
	} {
		dir := t.TempDir()
		for _, name := range []string{"a", "b", "c"} {
			os.WriteFile(filepath.Join(dir, name), []byte(name+"\n"), 0o600)
		}
		os.WriteFile(filepath.Join(dir, "key"), nil, 0o600)
		os.WriteFile(filepath.Join(dir, "key.pub"), []byte("ssh-ed25519 AAAA\n"), 0o600)
		// The machine runs until it is told to power off. Each script that
		// the guest is sent is noted, as tools is its name there.
		for name, does := range map[string]string{
			"qemu":     `while [ ! -e "$DIR/off" ]; do sleep 0.05; done`,
			"qemu-img": `:`,
			"ssh": `for a; do last=$a; done
case $last in
  *guest/tools*) cat >>"$DIR/ran" ;;
  *poweroff*) touch "$DIR/off" ;;
  *) cat >/dev/null ;;
esac`,
		} {
			os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\n"+does+"\n"), 0o755)
		}
		args := []string{"-c", `fetch() { : >"$1"; }; export -f fetch; cd "$DIR" && exec bash "$0" key image.qcow2 "$@"`, here}
		cmd := exec.Command("bash", append(args, c.scripts...)...)
		cmd.Env = append(os.Environ(), "PATH="+dir+string(os.PathListSeparator)+os.Getenv("PATH"), "DIR="+dir, "ARCH=x64", "QEMU_BIN="+filepath.Join(dir, "qemu"))
		out, err := cmd.CombinedOutput()
		ran, _ := os.ReadFile(filepath.Join(dir, "ran"))
		_, built := os.Stat(filepath.Join(dir, "image.qcow2"))
		if c.says != "" {
			if err == nil || string(out) != c.says || built == nil || len(ran) != 0 {
				t.Errorf("%s: it gave %v and said %q, and ran %q", c.name, err, out, ran)
			}
			continue
		}
		if err != nil || string(ran) != c.ran || built != nil {
			t.Errorf("%s: it gave %v, ran %q and built %v\n%s", c.name, err, ran, built == nil, out)
		}
	}
}

// Forgejo forgets the runner of a job that someone stopped, and the runner
// then runs the job on, reporting to no one. The guest ends it, says that the
// job was stopped, and leaves as after any job.
func TestForgejoStoppedJob(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the guest scripts need bash")
	}
	here, _ := filepath.Abs("images/guest")
	bin := t.TempDir()
	// The runner takes a job and, as Forgejo stops it, says so once a moment
	// for as long as it lives, as v13.3.0 did on 2026-12-17.
	runner := `echo $$ > "$BIN/pid"
echo 'level=info msg="runner: r, with version: v13.3.0, with labels: [self-hosted], ephemeral: true, declared successfully"'
echo 'level=info msg="task 7 repo is acme/api https://data.forgejo.org https://f.example.com"'
for n in $(seq 200); do
  echo 'level=warning msg="ReportLog error: unauthenticated: unregistered runner" task_id=7'
  echo 'level=warning msg="ReportState error: unauthenticated: unregistered runner" task_id=7'
  sleep 0.05
done
touch "$BIN/outlived"`
	os.WriteFile(filepath.Join(bin, "forgejo-runner"), []byte("#!/bin/sh\n"+runner+"\n"), 0o755)
	os.WriteFile(filepath.Join(bin, "pkill"), []byte("#!/bin/sh\necho \"$*\" >> \"$BIN/ended\"; kill \"$(cat \"$BIN/pid\")\"\n"), 0o755)
	cmd := exec.Command("bash", filepath.Join(here, "start-forgejo"))
	cmd.Env = append(os.Environ(), "PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"), "TMPDIR="+bin, "BIN="+bin, "TESTPILOT_KEY=7 u-u tok https://f.example.com self-hosted")
	start := time.Now()
	out, err := cmd.CombinedOutput()
	asked, _ := os.ReadFile(filepath.Join(bin, "ended"))
	_, outlived := os.Stat(filepath.Join(bin, "outlived"))
	if err != nil || time.Since(start) > 5*time.Second || outlived == nil || !strings.HasPrefix(string(asked), "-9 -x forgejo-runner\n") ||
		strings.Count(string(out), "Job completed with result: Canceled\n") != 1 || !strings.Contains(string(out), "Running job: acme/api\n") {
		t.Errorf("it gave %v after %s, ended the runner with %q, and said\n%s", err, time.Since(start), asked, out)
	}
}

// A Bitbucket step that someone stopped is recorded as Canceled, and not by
// the runner's own words for it.
func TestBitbucketStoppedStepRecord(t *testing.T) {
	out, err, _ := guest(t, "stopped", "u-1 id-1 sec-1 w-w r-r", "")
	r := newRun(testConfig(""), "x", 0)
	for line := range strings.Lines(out) {
		r.line(strings.TrimSpace(line))
	}
	if err != nil || r.Result != "Canceled" {
		t.Errorf("it gave %v and the record says %q\n%s", err, r.Result, out)
	}
}

// The image of Bitbucket's runner that a machine image holds is the one the
// start script starts, by the same sum.
func TestBitbucketRunnerImagePinned(t *testing.T) {
	sum := regexp.MustCompile(`bitbucket-pipelines-runner:(\$version|8\.0\.0)@(sha256:[0-9a-f]{64})`)
	var sums []string
	for _, name := range []string{"images/guest/start-bitbucket", "images/guest/setup-bitbucket.sh"} {
		b, _ := os.ReadFile(name)
		m := sum.FindSubmatch(b)
		if m == nil {
			t.Fatalf("%s names the runner's image by no sum", name)
		}
		sums = append(sums, string(m[2]))
	}
	if sums[0] != sums[1] {
		t.Errorf("the start script has %s and the setup script %s", sums[0], sums[1])
	}
}
