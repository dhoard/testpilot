package main

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// On a Mac, remove takes off what testpilot help setup has a person make,
// the pools first, and no machine, agent or file that is not Testpilot's.
func TestRemoveMac(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the stand-in commands are shell scripts")
	}
	dir := t.TempDir()
	bin := filepath.Join(dir, "bin")
	os.MkdirAll(bin, 0o755)
	said := filepath.Join(dir, "said")
	for name, body := range map[string]string{
		"launchctl": `echo "launchctl $*" >> ` + said,
		"sudo":      `echo "sudo $*" >> ` + said + `; "$@"`,
		"tart": `case $1 in list) echo '[{"Name": "testpilot-macos", "Source": "local"}, {"Name": "` + hostName() + `.mac-0-abc123", "Source": "local"},
			{"Name": "kept-` + hostName() + `.mac-1-def456", "Source": "local"}, {"Name": "mine", "Source": "local"},
			{"Name": "other.mac-0-abc123", "Source": "local"}, {"Name": "testpilot-macos", "Source": "OCI"}]' ;; *) echo "tart $*" >> ` + said + ` ;; esac`,
	} {
		os.WriteFile(filepath.Join(bin, name), []byte("#!/bin/sh\n"+body+"\n"), 0o755)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("TMPDIR", dir)

	agents := filepath.Join(dir, "LaunchAgents")
	os.MkdirAll(agents, 0o755)
	defer func(etc, opt, v, b, f string, a func() string) {
		macEtc, macOpt, macVar, macBin, macFence, macAgents = etc, opt, v, b, f, a
	}(macEtc, macOpt, macVar, macBin, macFence, macAgents)
	macFence = filepath.Join(dir, "fence.plist")
	os.WriteFile(macFence, nil, 0o644)
	macEtc, macOpt, macVar, macBin = filepath.Join(dir, "etc"), filepath.Join(dir, "opt"), filepath.Join(dir, "var"), filepath.Join(dir, "testpilot")
	macAgents = func() string { return agents }
	for _, d := range []string{macEtc, macOpt, macVar} {
		os.MkdirAll(d, 0o755)
	}
	os.WriteFile(macBin, nil, 0o755)
	ours := "<plist><array><string>" + macBin + "</string><string>run</string></array></plist>"
	os.WriteFile(filepath.Join(agents, "testpilot.mac.plist"), []byte(ours), 0o644)
	os.WriteFile(filepath.Join(agents, "testpilot.other.plist"), []byte("<string>/opt/else/run</string>"), 0o644)
	os.WriteFile(filepath.Join(agents, "com.example.plist"), []byte(ours), 0o644)
	os.MkdirAll(filepath.Join(dir, "testpilot-qemu"), 0o755)
	os.WriteFile(filepath.Join(macOpt, "testpilot-fence.sh"), []byte("#!/bin/sh\nrm "+macFence+"\n"), 0o755)

	r := surveyMac()
	var out strings.Builder
	if err := carryOut(r, "Tart stays.", strings.NewReader("y\n"), &out); err != nil {
		t.Fatalf("%v\n%s", err, out.String())
	}
	b, _ := os.ReadFile(said)
	want := []string{
		"launchctl unload -w " + filepath.Join(agents, "testpilot.mac.plist"),
		"tart delete testpilot-macos",
		"tart delete " + hostName() + ".mac-0-abc123",
		"tart delete kept-" + hostName() + ".mac-1-def456",
		"sudo " + filepath.Join(dir, "opt", "testpilot-fence.sh") + " off",
		"sudo rm -rf " + macEtc, "sudo rm -rf " + macOpt, "sudo rm -rf " + macVar, "sudo rm -rf " + macBin,
	}
	if strings.TrimSpace(string(b)) != strings.Join(want, "\n") {
		t.Errorf("remove ran\n%s\nwant\n%s", b, strings.Join(want, "\n"))
	}
	for _, path := range []string{"testpilot.mac.plist", "../etc", "../testpilot-qemu"} {
		if _, err := os.Stat(filepath.Join(agents, path)); err == nil {
			t.Errorf("%s is still there", path)
		}
	}
	for _, path := range []string{"testpilot.other.plist", "com.example.plist"} {
		if _, err := os.Stat(filepath.Join(agents, path)); err != nil {
			t.Errorf("%s was removed", path)
		}
	}
	if !strings.Contains(out.String(), "Testpilot is removed.") {
		t.Errorf("remove said\n%s", out.String())
	}

	// Then there is nothing of ours left, and nothing is asked.
	os.WriteFile(filepath.Join(bin, "tart"), []byte("#!/bin/sh\necho '[]'\n"), 0o755)
	out.Reset()
	if err := carryOut(surveyMac(), "", strings.NewReader(""), &out); err != nil || !strings.Contains(out.String(), "nothing of Testpilot's") {
		t.Errorf("a second remove said %q, %v", out.String(), err)
	}
}

// On Windows, remove takes only the tasks that run our program. The
// stand-in for PowerShell gives every question both answers, and remove
// must take from each only what it asked for.
func TestRemoveWindowsTasks(t *testing.T) {
	dir := t.TempDir()
	pretender(t, dir, "powershell")
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("NOTES", dir)
	t.Setenv("TESTPILOT_PRETEND", "testpilot-linux\t\"C:\\testpilot\\testpilot.exe\"\ntestpilot-x\tC:\\else\\x.exe\n"+hostName()+".linux-0-abc123\nmine\n")
	defer func(w string) { winDir = w }(winDir)
	winDir = `C:\testpilot`
	r := surveyWindows()
	var what []string
	for _, s := range r.steps {
		what = append(what, s.what)
	}
	got := strings.Join(what, "|")
	if !strings.Contains(got, "the pool linux, the task testpilot-linux") || strings.Contains(got, "testpilot-x") || strings.Contains(got, "mine") || !strings.Contains(got, "Hyper-V's machines "+hostName()+".linux-0-abc123") {
		t.Errorf("remove found %q", got)
	}
}

// On Windows too, remove deletes the runners that a killed pool noted, as
// its next start would have, before it asks what else is left.
func TestRemoveWindowsDeletesNotedRunners(t *testing.T) {
	dir := t.TempDir()
	// The stand-in answers powershell, and so no task or machine of this
	// computer is found or removed. The service, a script, still runs in
	// powershell.exe, which on Windows is not powershell.cmd.
	if runtime.GOOS == "windows" {
		os.WriteFile(filepath.Join(dir, "powershell.cmd"), []byte("@exit /b 0\r\n"), 0o755)
	} else {
		os.WriteFile(filepath.Join(dir, "powershell"), []byte("#!/bin/sh\n"), 0o755)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	defer func(w string) { winDir = w }(winDir)
	winDir = filepath.Join(dir, "testpilot")
	os.MkdirAll(filepath.Join(winDir, "pools"), 0o700)
	os.MkdirAll(filepath.Join(winDir, "logs"), 0o700)
	asked := filepath.Join(dir, "asked")
	script := writeScript(t, `case $1 in
		stop) echo "stop $TESTPILOT_NAME key=$TESTPILOT_KEY gone=$TESTPILOT_GONE" >> `+asked+` ;;
		left) n=0; while read -r _; do n=$((n + 1)); done < `+asked+`; echo "asked what is left after $n stops" ;;
		*) exit 2 ;;
		esac`, `$n = [char]10
		switch ($args[0]) {
			'stop' { [IO.File]::AppendAllText('`+asked+`', "stop $env:TESTPILOT_NAME key=$env:TESTPILOT_KEY gone=$env:TESTPILOT_GONE$n") }
			'left' { "asked what is left after $(@(Get-Content '`+asked+`').Count) stops" }
			default { exit 2 }
		}`)
	os.WriteFile(filepath.Join(winDir, "host.env"), []byte("SERVICE="+script+"\nSERVICE_TOKEN=s3cret\n"), 0o600)
	os.WriteFile(filepath.Join(winDir, "pools", "windows.env"), []byte("POOL=windows\n"), 0o600)
	host := hostName()
	os.WriteFile(filepath.Join(winDir, "logs", "windows.runners"), []byte(host+".windows-0-abc123\tid-1\nother.windows-0-zzz999\tid-3\n"), 0o600)
	var out strings.Builder
	err := carryOut(surveyWindows(), "", strings.NewReader("y\n"), &out)
	got, _ := os.ReadFile(asked)
	if err != nil || string(got) != "stop "+host+".windows-0-abc123 key=id-1 gone=yes\n" || !strings.Contains(out.String(), "asked what is left after 1 stops") {
		t.Errorf("got %v, the service was asked\n%sand remove said\n%s", err, got, out.String())
	}
}

// On a Mac, remove gives back only the softnet that the help had Homebrew
// install and the person make root's. One that is root's elsewhere, as a
// program of another's may keep, stays as it is.
func TestRemoveMacSoftnet(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the stand-in commands are shell scripts")
	}
	defer func(etc, opt, v, b, f string, a func() string) {
		macEtc, macOpt, macVar, macBin, macFence, macAgents = etc, opt, v, b, f, a
	}(macEtc, macOpt, macVar, macBin, macFence, macAgents)
	for where, listed := range map[string]bool{
		"Cellar/softnet/0.19.0/bin": true,
		"local/opt/softnet-0.19.0":  false,
	} {
		dir := t.TempDir()
		macEtc, macOpt, macVar, macBin, macFence = filepath.Join(dir, "etc"), filepath.Join(dir, "opt"), filepath.Join(dir, "var"), filepath.Join(dir, "testpilot"), filepath.Join(dir, "fence.plist")
		macAgents = func() string { return filepath.Join(dir, "LaunchAgents") }
		real := filepath.Join(dir, where, "softnet")
		os.MkdirAll(filepath.Dir(real), 0o755)
		os.WriteFile(real, []byte("#!/bin/sh\n"), 0o755)
		os.Chmod(real, 0o755|os.ModeSetuid)
		bin := filepath.Join(dir, "bin")
		os.MkdirAll(bin, 0o755)
		os.Symlink(real, filepath.Join(bin, "softnet"))
		t.Setenv("PATH", bin)
		t.Setenv("TMPDIR", dir)
		if fi, err := os.Stat(real); err != nil || fi.Mode()&os.ModeSetuid == 0 {
			t.Skip("this file system keeps no setuid bit")
		}
		var whats []string
		for _, s := range surveyMac().steps {
			whats = append(whats, s.what)
		}
		if got := strings.Contains(strings.Join(whats, "\n"), "softnet"); got != listed {
			t.Errorf("with softnet in %s, remove would take %q", where, whats)
		}
	}
}

// A pool's agent that was copied and never loaded, which launchctl cannot
// unload, is removed without a word. One that stays loaded is named.
func TestRemoveMacAgentNotLoaded(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the stand-in commands are shell scripts")
	}
	defer func(etc, opt, v, b, f string, a func() string) {
		macEtc, macOpt, macVar, macBin, macFence, macAgents = etc, opt, v, b, f, a
	}(macEtc, macOpt, macVar, macBin, macFence, macAgents)
	for _, loaded := range []bool{false, true} {
		dir := t.TempDir()
		macEtc, macOpt, macVar, macBin, macFence = filepath.Join(dir, "etc"), filepath.Join(dir, "opt"), filepath.Join(dir, "var"), filepath.Join(dir, "testpilot"), filepath.Join(dir, "fence.plist")
		agents := filepath.Join(dir, "LaunchAgents")
		macAgents = func() string { return agents }
		os.MkdirAll(agents, 0o755)
		os.WriteFile(filepath.Join(agents, "testpilot.mac.plist"), []byte("<string>"+macBin+"</string>"), 0o644)
		bin := filepath.Join(dir, "bin")
		os.MkdirAll(bin, 0o755)
		state := "exit 113"
		if loaded {
			state = "exit 0"
		}
		os.WriteFile(filepath.Join(bin, "launchctl"), []byte("#!/bin/sh\ncase $1 in unload) exit 1 ;; list) [ \"$2\" = testpilot.mac ] && "+state+" ;; esac\nexit 2\n"), 0o755)
		t.Setenv("PATH", bin)
		t.Setenv("TMPDIR", dir)
		var out strings.Builder
		err := carryOut(surveyMac(), "", strings.NewReader("y\n"), &out)
		if (err != nil) != loaded {
			t.Errorf("with the agent loaded %v, remove gave %v\n%s", loaded, err, out.String())
		}
		if _, gone := os.Stat(filepath.Join(agents, "testpilot.mac.plist")); gone == nil {
			t.Errorf("with the agent loaded %v, its file is still there", loaded)
		}
	}
}
