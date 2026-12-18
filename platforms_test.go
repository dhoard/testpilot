package main

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"
)

// This test program plays another, such as a runner, when it is started with
// TESTPILOT_PRETEND, as a PowerShell script cannot start a shell script.
func init() {
	if play, ok := os.LookupEnv("TESTPILOT_PRETEND"); ok {
		os.Exit(pretend(play))
	}
}

// pretend notes its words in NOTES/started, and what a file of options it is
// given holds in NOTES/options, and then prints each line of play. A line
// that starts with + does something instead. +clone makes the clone that
// Bitbucket's runner makes, +config keeps the config.toml beside it, +sleep
// waits that many milliseconds, and +exit ends with that status.
func pretend(play string) int {
	notes, work := os.Getenv("NOTES"), ""
	var args strings.Builder
	for _, a := range os.Args[1:] {
		args.WriteString(a + "\n")
		if file, ok := strings.CutPrefix(a, "@"); ok {
			b, _ := os.ReadFile(file)
			os.WriteFile(filepath.Join(notes, "options"), b, 0o600)
		}
		if _, w, ok := strings.Cut(a, "directory.working="); ok {
			work = w
		}
	}
	os.WriteFile(filepath.Join(notes, "started"), []byte(args.String()), 0o600)
	for line := range strings.Lines(play) {
		line = strings.TrimRight(line, "\r\n")
		word, rest, _ := strings.Cut(line, " ")
		n, _ := strconv.Atoi(rest)
		switch word {
		case "+clone":
			clone := filepath.Join(work, "u-1", "build", ".git")
			os.MkdirAll(clone, 0o700)
			os.WriteFile(filepath.Join(clone, "config"), []byte("[remote \"origin\"]\n\turl = https://bitbucket.org/acme/api.git\n"), 0o600)
		case "+config":
			b, _ := os.ReadFile("config.toml")
			os.WriteFile(filepath.Join(notes, "config.toml"), b, 0o600)
		case "+sleep":
			time.Sleep(time.Duration(n) * time.Millisecond)
		case "+exit":
			return n
		default:
			fmt.Println(line)
			time.Sleep(20 * time.Millisecond)
		}
	}
	return 0
}

// pretender puts this test program in dir as the program named name, which
// does as TESTPILOT_PRETEND says when that is set. It runs on every system,
// where a shell script would not run on Windows.
func pretender(t *testing.T, dir, name string) {
	self, _ := os.Executable()
	b, err := os.ReadFile(self)
	if err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	if err := os.WriteFile(filepath.Join(dir, name), b, 0o755); err != nil {
		t.Fatal(err)
	}
}

// windowsGuest makes a folder with this test program as the runner named
// program, and a command that runs script from images/guest in Windows
// PowerShell there, as a pool's GUEST_CMD does.
func windowsGuest(t *testing.T, script, program, play string) (*exec.Cmd, func(string) string) {
	if runtime.GOOS != "windows" {
		t.Skip("the Windows guest's scripts need Windows")
	}
	bin := t.TempDir()
	pretender(t, bin, program)
	here, _ := filepath.Abs(filepath.Join("images", "guest", script))
	cmd := exec.CommandContext(t.Context(), "powershell.exe", "-NoProfile", "-NonInteractive", "-ExecutionPolicy", "Bypass", "-File", here)
	cmd.Env = append(os.Environ(), "PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"), "RUNNER_DIR="+bin, "NOTES="+bin, "TESTPILOT_PRETEND="+play)
	return cmd, func(name string) string {
		b, err := os.ReadFile(filepath.Join(bin, name))
		if err != nil {
			return "missing"
		}
		return strings.TrimSpace(strings.ReplaceAll(string(b), "\r", ""))
	}
}

// onLinux puts a uname in dir that says Linux, for a test that runs a guest
// script as a Linux machine would. On a Mac the script would take the host's
// word for it and act as a macOS machine.
func onLinux(dir string) {
	os.WriteFile(filepath.Join(dir, "uname"), []byte("#!/bin/sh\necho Linux\n"), 0o755)
}

// inOrder reports the first of want that is not in out after the one before.
func inOrder(out string, want ...string) string {
	for _, w := range want {
		i := strings.Index(out, w)
		if i < 0 {
			return w
		}
		out = out[i+len(w):]
	}
	return ""
}

// slotOf reads what a machine printed as testpilot status does.
func slotOf(out string) (r *run, rec record) {
	r = newRun(testConfig(""), "x", 0)
	for line := range strings.Lines(out) {
		r.line(strings.TrimSpace(line))
	}
	b, _ := json.Marshal(r.slot())
	json.Unmarshal(b, &rec)
	return r, rec
}

// A GitLab job on Windows runs in pwsh by GitLab's shell executor, and the
// machine says what start-gitlab says on Linux, so that status and the logs
// name it.
func TestStartGitLabOnWindows(t *testing.T) {
	cmd, noted := windowsGuest(t, "start-gitlab.ps1", "gitlab-runner", `+config
time="2026-12-17T10:00:00Z" level=info msg="Starting runner for https://gitlab.example.com with token tok ..." builds=0 max_builds=1
time="2026-12-17T10:00:02Z" level=info msg="Checking for jobs... received" job=7 repo_url="https://gitlab.example.com/acme/team/api.git" job_name="build all" runner=tok
time="2026-12-17T10:00:09Z" level=info msg="Job succeeded" duration_s=7 job=7 project=1 runner=tok
+exit 3
`)
	cmd.Stdin = strings.NewReader("7 tok https://gitlab.example.com later=x\n")
	b, err := cmd.CombinedOutput()
	out := strings.ReplaceAll(string(b), "\r", "")
	if exit, ok := err.(*exec.ExitError); !ok || exit.ExitCode() != 3 {
		t.Errorf("it ended with %v, and the runner with 3", err)
	}
	if missing := inOrder(out, "Starting runner for", "\nListening for Jobs\n", "::testpilot:: REPOSITORY=acme/team/api\n::testpilot:: JOB=build all\n::testpilot:: RUN_ID=7\nRunning job: build all\n",
		`msg="Job succeeded"`, "\n::testpilot:: ENDED\nJob completed with result: Succeeded\n"); missing != "" {
		t.Errorf("it did not say %q\n%s", missing, out)
	}
	if r, rec := slotOf(out); r.job.IsZero() || rec.Repository != "acme/team/api" || rec.Job != "build all" {
		t.Errorf("status has %+v\n%s", rec, out)
	}
	config := noted("config.toml")
	for _, want := range []string{`url = "https://gitlab.example.com"`, `token = "tok"`, `executor = "shell"`, `shell = "pwsh"`} {
		if !strings.Contains(config, want) {
			t.Errorf("the runner's config.toml has no %s\n%s", want, config)
		}
	}
	if strings.Contains(config, "runners.cache") {
		t.Errorf("without CACHE the runner has a cache\n%s", config)
	}
	if got := noted("started"); got != "--log-format\ntext\nrun-single\n--config\nconfig.toml\n--runner\ntestpilot\n--max-builds\n1" {
		t.Errorf("the runner was started with\n%s", got)
	}

	// A pool with CACHE names the guest's end of it, and nothing else.
	for line, want := range map[string]string{
		"7 tok https://gitlab.example.com cache=http://127.0.0.1:47111\n":     `ServerAddress = "127.0.0.1:47111"`,
		"7 tok https://gitlab.example.com cache=http://evil.example.com:80\n": "",
	} {
		cmd, noted = windowsGuest(t, "start-gitlab.ps1", "gitlab-runner", "+config\n")
		cmd.Stdin = strings.NewReader(line)
		cmd.Run()
		if config := noted("config.toml"); want != "" && !strings.Contains(config, want) || want == "" && strings.Contains(config, "runners.cache") {
			t.Errorf("for %q the runner's config.toml is\n%s", line, config)
		}
	}

	// GitLab's runner says that a canceled job failed, so the machine takes
	// the answer it is given.
	cmd, _ = windowsGuest(t, "start-gitlab.ps1", "gitlab-runner", `time="2026-12-17T10:00:02Z" level=info msg="Checking for jobs... received" job=9 repo_url="https://gitlab.example.com/acme/api.git" job_name=slow runner=tok
time="2026-12-17T10:00:09Z" level=error msg="Job failed: canceled" duration_s=7 job=9 project=1 runner=tok
`)
	cmd.Stdin = strings.NewReader("7 tok https://gitlab.example.com\nCanceled\n")
	b, err = cmd.CombinedOutput()
	out = strings.ReplaceAll(string(b), "\r", "")
	if missing := inOrder(out, "::testpilot:: RUN_ID=9\n", "::testpilot:: ENDED\nJob completed with result: Canceled\n"); err != nil || missing != "" || strings.Contains(out, "result: Failed") {
		t.Errorf("a canceled job gave %v, and did not say %q\n%s", err, missing, out)
	}
}

// bitbucketPlay is what Bitbucket's runner 8.0.0 prints for one step that
// passes, and the second it would take if it were let.
const bitbucketPlay = `[2026-12-11 12:23:00,117] Runner version: VERSION
[2026-12-11 12:23:00,200] Updating runner state to "ONLINE".
[2026-12-11 12:23:30,200] Updating runner state to "ONLINE".
[2026-12-11 12:23:31,000] Executing step. StepId{accountUuid={w-w}, repositoryUuid={r-r}, pipelineUuid={p-p}, stepUuid={s-1}}
+clone
[2026-12-11 12:23:32,000] Updating step progress to BUILDING.
[2026-12-11 12:23:40,000] Updating step progress to PARSING_TEST_RESULTS.
+sleep 200
[2026-12-11 12:23:41,000] Completing step with result Result{status=PASSED, error=None}.
[2026-12-11 12:23:41,100] Setting runner state to not executing step.
+sleep 3000
[2026-12-11 12:23:44,000] Executing step. StepId{accountUuid={w-w}, repositoryUuid={r-r}, pipelineUuid={p-p}, stepUuid={s-2}}
`

// A Bitbucket step on Windows runs in Bitbucket's Windows runner, which is
// held where the step's own work is over until standard input ends, and is
// ended once the step is reported, before it takes another.
func TestStartBitbucketOnWindows(t *testing.T) {
	cmd, noted := windowsGuest(t, "start-bitbucket.ps1", "java", strings.Replace(bitbucketPlay, "VERSION", "8.0.0", 1))
	in, _ := cmd.StdinPipe()
	out, _ := os.CreateTemp(t.TempDir(), "out")
	defer out.Close()
	cmd.Stdout, cmd.Stderr = out, out
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	io.WriteString(in, "u-1 id-1 sec-1 w-w r-r later=x\n")
	said := func() string { b, _ := os.ReadFile(out.Name()); return strings.ReplaceAll(string(b), "\r", "") }
	for start := time.Now(); !strings.Contains(said(), "::testpilot:: LEAVING\n"); time.Sleep(50 * time.Millisecond) {
		if time.Since(start) > 30*time.Second {
			t.Fatalf("it never said that it is leaving\n%s", said())
		}
	}
	time.Sleep(time.Second)
	if got := said(); !strings.HasSuffix(got, "] Updating step progress to PARSING_TEST_RESULTS.\n::testpilot:: LEAVING\n") {
		t.Errorf("the runner went on while standard input was open\n%s", got)
	}
	in.Close()
	err := cmd.Wait()
	got := said()
	if missing := inOrder(got, "] Runner version: 8.0.0\nCurrent runner version: '8.0.0'\n", "ONLINE\".\nListening for Jobs\n", "stepUuid={s-1}}\n::testpilot:: RUN_ID=p-p\n::testpilot:: JOB=s-1\nRunning job: s-1\n",
		"] Updating step progress to BUILDING.\n::testpilot:: REPOSITORY=acme/api\n", "\nJob completed with result: Succeeded\n"); err != nil || missing != "" || strings.Contains(got, "s-2") {
		t.Errorf("it gave %v, and did not say %q, or took a second step\n%s", err, missing, got)
	}
	started := "\n" + noted("started") + "\n"
	for _, option := range []string{"account.uuid={w-w}", "repository.uuid={r-r}", "uuid={u-1}", "oauth.client.id=id-1", "runtime=windows-powershell", "shutdown.timeout.seconds=604800"} {
		if !strings.Contains(started, "\n-Dbitbucket.pipelines.runner."+option+"\n") {
			t.Errorf("java was started without %s\n%s", option, started)
		}
	}
	if !strings.Contains(started, "\n-XX:-UsePerfData\n-XX:+DisableAttachMechanism\n") || strings.Contains(started, "sec-1") {
		t.Errorf("java was started with\n%s", started)
	}
	if options := noted("options"); options != `"-Dbitbucket.pipelines.runner.oauth.client.secret=sec-1"` {
		t.Errorf("java's options were %q", options)
	}
	if r, rec := slotOf(got); r.job.IsZero() || rec.Repository != "acme/api" || rec.Job != "s-1" {
		t.Errorf("status has %+v", rec)
	}
}

// A step that was stopped is Canceled, which the machine says before the
// runner's own words, as those would be taken for the result.
func TestStartBitbucketOnWindowsStopped(t *testing.T) {
	play := strings.Replace(bitbucketPlay, "VERSION", "8.0.0", 1)
	play = strings.Replace(play, "Completing step with result Result{status=PASSED, error=None}.", "Step was completed with result: Result{status=COMPLETED, error=None}.", 1)
	cmd, _ := windowsGuest(t, "start-bitbucket.ps1", "java", play)
	cmd.Stdin = strings.NewReader("u-1 id-1 sec-1 w-w r-r\n")
	b, err := cmd.CombinedOutput()
	out := strings.ReplaceAll(string(b), "\r", "")
	// Status shows no result, so the run's own record is read.
	if r, _ := slotOf(out); err != nil || r.Result != "Canceled" || !strings.Contains(out, "Job completed with result: Canceled\n[2026-12-11 12:23:41,000] Step was completed") {
		t.Errorf("a stopped step gave %v, and the result %q\n%s", err, r.Result, out)
	}
}

// A runner of another version is ended before it takes a step, and a
// workspace's runner has no repository.
func TestStartBitbucketOnWindowsFailsClosed(t *testing.T) {
	cmd, _ := windowsGuest(t, "start-bitbucket.ps1", "java", strings.Replace(bitbucketPlay, "VERSION", "9.1.0", 1))
	cmd.Stdin = strings.NewReader("u-1 id-1 sec-1 w-w r-r\n")
	b, err := cmd.CombinedOutput()
	out := strings.ReplaceAll(string(b), "\r", "")
	if err == nil || !strings.HasSuffix(out, "start-bitbucket ended the runner. It is version 9.1.0, and only 8.0.0 is known to stop after one step.\n") || strings.Contains(out, "Executing step") {
		t.Errorf("a newer runner gave %v\n%s", err, out)
	}
	cmd, noted := windowsGuest(t, "start-bitbucket.ps1", "java", "+exit 0\n")
	cmd.Stdin = strings.NewReader("u-1 id-1 sec-1 w-w\n")
	if out, err := cmd.CombinedOutput(); err != nil || !strings.Contains(noted("started"), "\n-Dbitbucket.pipelines.runner.repository.uuid=\n") {
		t.Errorf("a workspace's runner gave %v\n%s\n%s", err, out, noted("started"))
	}
}

// On macOS, Bitbucket's runner is told it runs there, and the runners of
// GitLab and Bitbucket give a job's git no credential helper, as over ssh the
// keychain is shut. macOS's sed reads neither \n nor \t, so the step's IDs
// and its repository are found without them, which a sed that refuses them
// shows here.
func TestGuestOnAMac(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the guest scripts need bash")
	}
	sed, err := exec.LookPath("sed")
	if err != nil {
		t.Skip("there is no sed")
	}
	here, _ := filepath.Abs("images/guest")
	for _, system := range []string{"Darwin", "Linux"} {
		bin := t.TempDir()
		for name, does := range map[string]string{
			"uname":         "echo " + system,
			"login":         `exec sh -c "$2"`,
			"sed":           `for a; do case $a in *'\n'*|*'\t'*) echo "sed: this sed reads no \\n or \\t" >&2; exit 1 ;; esac; done; exec ` + sed + ` "$@"`,
			"gitlab-runner": `echo "git=$GIT_CONFIG_COUNT,$GIT_CONFIG_KEY_0,$GIT_CONFIG_VALUE_0"`,
			"java": `for a; do case $a in *directory.working=*) clone=${a#*=}/u-1/build/.git ;; *runtime=*) echo "$a" ;; esac; done
				echo "git=$GIT_CONFIG_COUNT,$GIT_CONFIG_KEY_0,$GIT_CONFIG_VALUE_0"
				mkdir -p "$clone"; printf '[remote "origin"]\n\turl = https://bitbucket.org/acme/api.git\n' > "$clone/config"
				echo '[2026-12-11 12:23:00,117] Runner version: 8.0.0'
				echo '[2026-12-11 12:23:10,637] Executing step. StepId{accountUuid={w-w}, repositoryUuid={r-r}, pipelineUuid={p-p}, stepUuid={s-1}}'
				echo '[2026-12-11 12:23:12,347] Updating step progress to BUILDING.'`,
		} {
			os.WriteFile(filepath.Join(bin, name), []byte("#!/bin/sh\n"+does+"\n"), 0o755)
		}
		git := map[string]string{"Darwin": "git=1,credential.helper,", "Linux": "git=,,"}[system]
		for script, want := range map[string][]string{
			"start-gitlab": {git},
			"start-bitbucket": {map[string]string{"Darwin": "runtime=macos-bash", "Linux": "runtime=linux-shell"}[system], git,
				"::testpilot:: RUN_ID=p-p\n::testpilot:: JOB=s-1\nRunning job: s-1\n", "::testpilot:: REPOSITORY=acme/api\n"},
		} {
			cmd := exec.Command("bash", filepath.Join(here, script))
			cmd.Env = append(os.Environ(), "PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"), "TMPDIR="+bin, "RUNNER_DIR="+bin,
				"SHELL="+filepath.Join(bin, "login"), "TESTPILOT_KEY=7 tok https://gitlab.example.com r-r")
			if script == "start-bitbucket" {
				cmd.Env = append(cmd.Env, "TESTPILOT_KEY=u-1 id-1 sec-1 w-w r-r")
			}
			b, _ := cmd.CombinedOutput()
			if missing := inOrder(string(b), want...); missing != "" || strings.Contains(string(b), "this sed") {
				t.Errorf("on %s %s did not say %q\n%s", system, script, missing, b)
			}
		}
	}
	// A Mac's machine has no Docker for a job's image, and says so.
	bin := t.TempDir()
	os.WriteFile(filepath.Join(bin, "uname"), []byte("#!/bin/sh\necho Darwin\n"), 0o755)
	os.WriteFile(filepath.Join(bin, "login"), []byte("#!/bin/sh\nexec sh -c \"$2\"\n"), 0o755)
	for script, says := range map[string]string{
		"start-gitlab":    "start-gitlab docker needs a Linux machine, as a macOS machine cannot run Docker\n",
		"start-bitbucket": "start-bitbucket docker needs a Linux machine, as Bitbucket's runner for macOS has no Docker\n",
	} {
		cmd := exec.Command("bash", filepath.Join(here, script), "docker")
		cmd.Env = append(os.Environ(), "PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"), "TMPDIR="+bin, "RUNNER_DIR="+bin,
			"SHELL="+filepath.Join(bin, "login"), "TESTPILOT_KEY=u-1 id-1 sec-1 w-w r-r")
		if b, err := cmd.CombinedOutput(); err == nil || string(b) != says {
			t.Errorf("on a Mac %s docker gave %v and said %q", script, err, b)
		}
	}
}

// serviceScript is the script of a service in services, as a pool runs it
// on this system, the one for Windows PowerShell on Windows and the one for
// bash elsewhere. Elsewhere, TESTPILOT_PWSH may name a PowerShell, and then
// the one for Windows is run in it, as on Windows.
func serviceScript(t *testing.T, name string) string {
	here, _ := filepath.Abs(filepath.Join("services", name))
	pwsh := os.Getenv("TESTPILOT_PWSH")
	switch {
	case runtime.GOOS == "windows":
		return here + ".ps1"
	case pwsh == "":
		return here + ".sh"
	}
	run := filepath.Join(t.TempDir(), name+".ps1")
	os.WriteFile(run, []byte("#!/bin/sh\nexec "+pwsh+" -NoProfile -NonInteractive -File "+here+".ps1 \"$@\"\n"), 0o755)
	return run
}

// The help runs a guest's setup with -ExecutionPolicy Bypass. Then
// Set-ExecutionPolicy sets the machine's policy and fails all the same, as
// the process's own Bypass overrides it, and a script that stops on errors
// would end there, before it puts the start script in place.
func TestGuestSetupSetsPolicyUnderBypass(t *testing.T) {
	scripts, _ := filepath.Glob(filepath.Join("images", "guest", "*.ps1"))
	for _, script := range scripts {
		b, err := os.ReadFile(script)
		if err != nil {
			t.Fatal(err)
		}
		lines := strings.Split(string(b), "\n")
		for i, line := range lines {
			if !strings.Contains(line, "Set-ExecutionPolicy") || strings.HasPrefix(strings.TrimSpace(line), "#") {
				continue
			}
			if !strings.HasPrefix(strings.TrimSpace(line), "try {") || i+1 >= len(lines) || !strings.Contains(lines[i+1], "'ExecutionPolicyOverride*'") {
				t.Errorf("%s:%d sets the policy where an override stops the script\n%s", script, i+1, line)
			}
		}
	}
}

// PowerShell 7.7 comes for Windows as a zip and a bundle for the Store, with
// no installer, so setup-gitlab.ps1 must find a file that its releases have.
// Windows PowerShell reads nothing of its input that comes after the first
// line, as .NET Framework's reader of a pipe waits on, once the line was
// read. So start-bitbucket.ps1 would wait for the pool's word after its step
// forever, and Bitbucket would never hear that the step ended. It waits for
// the end of its input with Windows' own ReadFile.
// start-gitlab.ps1 reads the pool's answer, after its first line, which
// .NET's reader would never give under Windows PowerShell, and a canceled job
// would stand as failed. And the reader would keep an answer that came with
// the first line. So all of its input is read with Windows' own ReadFile.
func TestStartGitLabHearsTheAnswer(t *testing.T) {
	b, err := os.ReadFile("images/guest/start-gitlab.ps1")
	if err != nil {
		t.Fatal(err)
	}
	if regexp.MustCompile(`\[Console\]::In\.`).Match(b) {
		t.Error("start-gitlab.ps1 reads its input with .NET's reader")
	}
	if !regexp.MustCompile(`ReadFile\(GetStdHandle\(-10\), `).Match(b) || !regexp.MustCompile(`\$read = \[TestpilotInput\]::ReadLineLater\(\)`).Match(b) {
		t.Error("start-gitlab.ps1 does not read the answer with ReadFile")
	}
}

func TestStartBitbucketHearsItsInputEnd(t *testing.T) {
	b, err := os.ReadFile("images/guest/start-bitbucket.ps1")
	if err != nil {
		t.Fatal(err)
	}
	if regexp.MustCompile(`\[Console\]::In\.ReadToEnd\(\)`).Match(b) {
		t.Error("start-bitbucket.ps1 waits for the end of its input with .NET's reader")
	}
	if !regexp.MustCompile(`ReadFile\(\$in, `).Match(b) || !regexp.MustCompile(`\$in = \[Testpilot\.Input\]::GetStdHandle\(-10\)`).Match(b) {
		t.Error("start-bitbucket.ps1 does not read its input with ReadFile")
	}
}

func TestSetupGitLabFindsPowerShell(t *testing.T) {
	b, err := os.ReadFile("images/guest/setup-gitlab.ps1")
	if err != nil {
		t.Fatal(err)
	}
	m := regexp.MustCompile(`gitHubAsset PowerShell/PowerShell "([^"]+)"`).FindSubmatch(b)
	if m == nil {
		t.Fatal("setup-gitlab.ps1 asks PowerShell's releases for no file")
	}
	for _, arch := range []string{"x64", "arm64"} {
		pattern := strings.Replace(string(m[1]), `$(if ($arm) { 'arm64' } else { 'x64' })`, arch, 1)
		re, err := regexp.Compile("(?i)" + pattern)
		if err != nil {
			t.Fatal(err)
		}
		if name := "PowerShell-7.7.1-win-" + arch + ".zip"; !re.MatchString(name) {
			t.Errorf("setup-gitlab.ps1 looks for %s, and 7.7.1 has %s", pattern, name)
		}
	}
}
