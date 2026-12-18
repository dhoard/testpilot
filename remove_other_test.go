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
	defer func(etc, opt, v, b string, a func() string) {
		macEtc, macOpt, macVar, macBin, macAgents = etc, opt, v, b, a
	}(macEtc, macOpt, macVar, macBin, macAgents)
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

// On Windows, remove takes only the tasks that run our program.
func TestRemoveWindowsTasks(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the stand-in commands are shell scripts")
	}
	dir := t.TempDir()
	said := filepath.Join(dir, "said")
	os.WriteFile(filepath.Join(dir, "powershell"), []byte(`#!/bin/sh
case "$*" in
  *Get-ScheduledTask*) printf 'testpilot-linux\t"C:\\testpilot\\testpilot.exe"\r\ntestpilot-x\tC:\\else\\x.exe\r\n' ;;
  *Get-VM*) printf '`+hostName()+`.linux-0-abc123\r\nmine\r\n' ;;
  *) echo "powershell $*" >> `+said+` ;;
esac
`), 0o755)
	os.WriteFile(filepath.Join(dir, "schtasks"), []byte("#!/bin/sh\necho \"schtasks $*\" >> "+said+"\n"), 0o755)
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	defer func(w string) { winDir = w }(winDir)
	winDir = `C:\testpilot`
	r := surveyWindows()
	var what []string
	for _, s := range r.steps {
		what = append(what, s.what)
	}
	got := strings.Join(what, "|")
	if !strings.Contains(got, "the pool linux, the task testpilot-linux") || strings.Contains(got, "testpilot-x") || !strings.Contains(got, "Hyper-V's machines "+hostName()+".linux-0-abc123") {
		t.Errorf("remove found %q", got)
	}
}
