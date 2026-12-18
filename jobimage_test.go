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

// start-gitlab without a word writes what it wrote in 1.0.1, to the byte,
// so a pool that stands runs every job on the machine as before. With the
// word docker it asks Docker first and has GitLab's Docker executor run the
// job, in ruby:3.1 where the job names no image, or in the image that the
// next word names. The runner's token stays in a file of its user alone.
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
	docker := func(image string) string {
		return strings.Replace(before, `"shell"`, `"docker"`, 1) + "  [runners.docker]\n    image = \"" + image + "\"\n    privileged = true\n    volumes = [\"/certs/client\", \"/cache\"]\n"
	}
	for _, c := range []struct {
		name   string
		words  []string
		broken bool
		config string
		asked  string
		says   string
	}{
		{name: "no word", config: before},
		{name: "docker", words: []string{"docker"}, config: docker("ruby:3.1"), asked: "version\n"},
		{name: "an image", words: []string{"docker", "registry.example.com/ci/base:1"}, config: docker("registry.example.com/ci/base:1"), asked: "version\n"},
		{name: "no Docker", words: []string{"docker"}, broken: true, asked: "version\n",
			says: "start-gitlab docker needs Docker in the image, which images/guest/setup-docker.sh installs\n"},
		{name: "another word", words: []string{"podman"}, says: "start-gitlab takes the word docker or none, not podman\n"},
	} {
		bin := t.TempDir()
		os.WriteFile(filepath.Join(bin, "gitlab-runner"), []byte("#!/bin/sh\ncat config.toml > \"$BIN/config\"; ls -l config.toml | cut -c1-10 > \"$BIN/mode\"\n"), 0o755)
		os.WriteFile(filepath.Join(bin, "docker"), []byte("#!/bin/sh\necho \"$*\" >> \"$BIN/asked\"; [ ! -e \"$BIN/broken\" ]\n"), 0o755)
		if c.broken {
			os.WriteFile(filepath.Join(bin, "broken"), nil, 0o600)
		}
		cmd := exec.Command("bash", append([]string{filepath.Join(here, "start-gitlab")}, c.words...)...)
		cmd.Env = append(os.Environ(), "PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"), "TMPDIR="+bin, "BIN="+bin, "TESTPILOT_KEY=7 tok https://gitlab.example.com")
		out, err := cmd.CombinedOutput()
		config, _ := os.ReadFile(filepath.Join(bin, "config"))
		asked, _ := os.ReadFile(filepath.Join(bin, "asked"))
		if string(config) != c.config || string(asked) != c.asked || (err == nil) != (c.says == "") || string(out) != c.says {
			t.Errorf("%s: it gave %v and said %q, asked Docker %q, and the runner read\n%s", c.name, err, out, asked, config)
		}
		if mode, _ := os.ReadFile(filepath.Join(bin, "mode")); c.config != "" && string(mode) != "-rw-------\n" {
			t.Errorf("%s: the runner's token is in a file of mode %s", c.name, mode)
		}
	}
}

// guestDocker stands in for the docker command in a guest. It notes what it
// is asked, without the secret's file, runs the pretend runner as a
// container's process, and pauses, resumes and signals it as Docker does a
// container. Like Docker, it signals no container that is paused.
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
echo "$note" >>"$NOTES/asked"
pid=$(cat "$NOTES/pid")
case $1 in
  pause) kill -STOP "$pid" && touch "$NOTES/paused" ;;
  unpause) [ -e "$NOTES/paused" ] || { echo "the container is not paused" >&2; exit 1; }
    rm "$NOTES/paused"; kill -CONT "$pid" ;;
  kill) [ ! -e "$NOTES/paused" ] || { echo "the container is paused" >&2; exit 1; }
    kill "-$3" "$pid" ;;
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
	os.WriteFile(filepath.Join(home, "java"), []byte(fakeJava), 0o700)
	os.WriteFile(filepath.Join(home, "docker"), []byte(guestDocker), 0o700)
	if play == "broken" {
		os.WriteFile(filepath.Join(home, "broken"), nil, 0o600)
	}
	cmd := exec.CommandContext(t.Context(), "bash", append([]string{"images/guest/start-bitbucket"}, words...)...)
	cmd.Env = []string{"HOME=" + home, "SHELL=" + os.Getenv("SHELL"), "TMPDIR=" + home, "PATH=" + home + string(os.PathListSeparator) + os.Getenv("PATH"), "NOTES=" + home, "PLAY=" + play, "TESTPILOT_KEY=" + key}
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
		"docker-public.packages.atlassian.com/sox/atlassian/bitbucket-pipelines-runner:8.0.0"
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
	want := "version\n" + run + "\npause testpilot-runner\nunpause testpilot-runner\nkill -s TERM testpilot-runner\nunpause testpilot-runner"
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
	if out, err, noted := dockerGuest(t, "skipped", key, "docker"); err != nil || !strings.HasSuffix(noted("asked"), "\nkill -s TERM testpilot-runner") || strings.Contains(noted("asked"), "\npause ") {
		t.Errorf("a step that was skipped gave %v, and Docker was asked\n%s\n%s", err, noted("asked"), out)
	}
	// A runner that does not stop is ended with its container.
	out, err, noted = dockerGuest(t, "deaf", key, "docker")
	if err == nil || !strings.HasSuffix(out, "start-bitbucket ended the runner. It took a second step.\n") || noted("second") != "missing" || !strings.HasSuffix(noted("asked"), "\nkill -s KILL testpilot-runner") {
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
