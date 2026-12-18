package main

import (
	"bufio"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
)

// These are what testpilot help setup has people make on a Mac and on
// Windows. remove deletes them and no other path, and only the tests change
// them.
var (
	macEtc    = "/usr/local/etc/testpilot"
	macOpt    = "/usr/local/opt/testpilot"
	macVar    = "/usr/local/var/testpilot"
	macBin    = "/usr/local/bin/testpilot"
	macAgents = func() string { home, _ := os.UserHomeDir(); return filepath.Join(home, "Library", "LaunchAgents") }
	macImage  = "testpilot-macos"
	macFence  = "/Library/LaunchDaemons/testpilot.fence.plist"
	winDir    = `C:\testpilot`
	isAdmin   = func() bool { return exec.Command("net", "session").Run() == nil }
)

// removeElsewhere takes Testpilot off a Mac or a Windows PC, as remove does
// a Linux host.
func removeElsewhere(args []string, in io.Reader, out io.Writer) error {
	if len(args) > 0 {
		return errors.New("testpilot remove takes no arguments")
	}
	switch runtime.GOOS {
	case "darwin":
		if isRoot() {
			return errors.New("on a Mac, run testpilot remove as yourself, as your pools are yours. It asks for your password where it needs it")
		}
		return carryOut(surveyMac(), "Tart, softnet and QEMU stay, and so do machines that are not Testpilot's. Sleep stays as setup left it, and sudo pmset -c sleep 1 disablesleep 0 gives it back.", in, out)
	case "windows":
		if !isAdmin() {
			return errors.New("testpilot remove must be run in PowerShell as administrator")
		}
		return carryOut(surveyWindows(), "Hyper-V stays, and so do images that are not Testpilot's.", in, out)
	}
	return errors.New("testpilot remove is for Linux, macOS and Windows")
}

// carryOut lists what a survey found, asks, and removes it, as remove does.
func carryOut(r *removal, stays string, in io.Reader, out io.Writer) error {
	if r.steps == nil {
		fmt.Fprintln(out, "There is nothing of Testpilot's to remove from this computer.")
		return nil
	}
	fmt.Fprint(out, "This takes Testpilot off this computer. It removes\n\n")
	for _, s := range r.steps {
		if s.what != "" {
			fmt.Fprintln(out, "    "+s.what)
		}
	}
	fmt.Fprintln(out, "\n"+stays)
	if r.busy > 0 {
		jobs, them := fmt.Sprint(r.busy, " jobs are"), "them"
		if r.busy == 1 {
			jobs, them = "1 job is", "it"
		}
		fmt.Fprintf(out, "%s running and will be cut off. To let %s finish, run testpilot drain first.\n", jobs, them)
	}
	fmt.Fprint(out, "\nRemove all of this? [y/N] ")
	answer, _ := bufio.NewReader(in).ReadString('\n')
	if answer = strings.ToLower(strings.TrimSpace(answer)); answer != "y" && answer != "yes" {
		fmt.Fprintln(out, "Nothing was removed.")
		return nil
	}
	var errs []error
	for _, s := range r.steps {
		if s.what != "" {
			fmt.Fprintf(out, "Removing %s.\n", s.what)
		}
		err := s.do()
		errs = append(errs, err)
		if err != nil && s.must {
			break
		}
	}
	if r.left != "" {
		fmt.Fprintf(out, "\n%s\n", r.left)
	}
	if r.page != "" {
		fmt.Fprintf(out, "\nGitHub still lists the App, which only a person can delete. Open\n  %s\nand press Delete GitHub App.\n", r.page)
	}
	if err := errors.Join(errs...); err != nil {
		return fmt.Errorf("some of Testpilot is still here\n%w", err)
	}
	fmt.Fprintln(out, "Testpilot is removed.")
	return nil
}

// atService adds what is at the service, as remove does on Linux. The
// runners that a killed pool noted in its LOG_DIR, or in logs, are deleted,
// a script is asked about any others while it and its settings are still
// here, and the App's installation comes off GitHub.
func atService(r *removal, etc, logs string) {
	hostEnv := filepath.Join(etc, "host.env")
	// A pool's scale set goes as on Linux, before the App that deletes it.
	pools, _ := filepath.Glob(filepath.Join(etc, "pools", "*.env"))
	for _, pool := range pools {
		vars, _ := readFiles([]string{hostEnv, pool})
		if cmp.Or(vars["SERVICE"], "github") != "github" || vars["GITHUB_SCALE_SET"] != "on" {
			continue
		}
		e := env{vars: vars}
		set := newScaleSet(e.github(), config{Host: hostName(), Pool: vars["POOL"]})
		r.steps = append(r.steps, step{what: "the runner scale set " + set.name + " on GitHub", must: true, do: func() error {
			err := errors.Join(e.errs...)
			if err == nil {
				err = set.drop(context.Background())
			}
			if err != nil {
				err = fmt.Errorf("the runner scale set %s was not deleted, so the rest stays, and testpilot remove can be run again. To leave the scale set on GitHub, turn GITHUB_SCALE_SET off in %s first.\n%w", set.name, pool, err)
			}
			return err
		}})
	}
	vars, err := readFiles([]string{hostEnv})
	if err != nil {
		return
	}
	e := env{vars: vars}
	svc := e.service(config{Host: hostName()})
	if s, ok := svc.(*script); ok && e.errs == nil {
		r.add("", func() error {
			dropNoted(s, hostEnv, pools, logs)
			r.left = s.left(context.Background(), hostName())
			return nil
		})
	}
	g, _ := svc.(*GitHub)
	if s, ok := svc.(*scaleSet); ok {
		g = s.gh
	}
	if g != nil && g.InstallID != "" {
		r.add("the App's installation on GitHub, for "+g.Target, func() (err error) {
			if e.errs != nil {
				return errors.Join(e.errs...)
			}
			if r.page, err = g.uninstall(context.Background()); err != nil {
				err = fmt.Errorf("GitHub did not remove the App's installation\n%w", err)
			}
			return err
		})
	}
}

// busyIn counts the jobs that the pools of a log folder are running.
func busyIn(logs string) int {
	slots, _ := running(logs)
	n := 0
	for _, s := range slots {
		if s.State == "busy" {
			n++
		}
	}
	return n
}

// ourMachine is the name of a machine of this host's pools, or of one that
// was kept or opened from one.
func ourMachine() *regexp.Regexp {
	return regexp.MustCompile(`^((open-)?kept-)?` + regexp.QuoteMeta(hostName()) + `\.[A-Za-z0-9_-]{1,32}-[0-9]+-[a-z0-9]{6}$`)
}

// surveyMac finds what testpilot help setup has a person make on a Mac.
// The pools are the person's own, so it runs as them, and asks sudo only
// for what is root's.
func surveyMac() *removal {
	r := &removal{busy: busyIn(filepath.Join(macVar, "logs"))}
	// A pool is a launch agent of ours, which runs this program.
	agents, _ := filepath.Glob(filepath.Join(macAgents(), "testpilot.*.plist"))
	for _, agent := range agents {
		if b, err := os.ReadFile(agent); err != nil || !strings.Contains(string(b), "<string>"+macBin+"</string>") {
			continue
		}
		r.add("the pool "+strings.TrimSuffix(strings.TrimPrefix(filepath.Base(agent), "testpilot."), ".plist")+", "+agent, func() error {
			return errors.Join(unloaded(agent), os.Remove(agent))
		})
	}
	atService(r, macEtc, filepath.Join(macVar, "logs"))

	// Tart's machines of ours are the image that setup builds, and those
	// of this host's pools that a crash or KEEP_FAILED left.
	out, _ := exec.Command("tart", "list", "--format", "json").Output()
	var vms []struct {
		Name   string `json:"Name"`
		Source string `json:"Source"`
	}
	json.Unmarshal(out, &vms)
	ours := ourMachine()
	var names []string
	for _, vm := range vms[:min(len(vms), 1000)] {
		if vm.Source == "local" && (vm.Name == macImage || ours.MatchString(vm.Name)) {
			names = append(names, vm.Name)
		}
	}
	if names != nil {
		r.add("Tart's machines "+strings.Join(names, ", "), func() error {
			var errs []error
			for _, name := range names {
				errs = append(errs, change("tart", "delete", name))
			}
			return errors.Join(errs...)
		})
	}

	// QEMU's pools keep their machines' folders here while they run, in the
	// person's own TMPDIR.
	if qemu := filepath.Join(os.TempDir(), "testpilot-qemu"); exists(qemu) {
		r.add(qemu, func() error { return os.RemoveAll(qemu) })
	}
	// setup gave Homebrew's softnet to root, so that Tart's machines are kept
	// off the network, and it goes back to the person. A softnet elsewhere is
	// not the one setup had installed, and may be another program's, so it
	// stays as it is.
	if softnet, err := exec.LookPath("softnet"); err == nil {
		if real, err := filepath.EvalSymlinks(softnet); err == nil && strings.Contains(filepath.ToSlash(real), "/Cellar/softnet/") {
			if fi, err := os.Stat(real); err == nil && fi.Mode()&os.ModeSetuid != 0 {
				r.add("softnet's setuid bit, "+real, func() error {
					return errors.Join(change("sudo", "chmod", "u-s", real), change("sudo", "chown", fmt.Sprint(os.Getuid()), real))
				})
			}
		}
	}
	// The fence of QEMU's machines goes with the script that made it.
	if exists(macFence) {
		fence := filepath.Join(macOpt, "testpilot-fence.sh")
		r.add("the fence of QEMU's machines, "+macFence, func() error { return change("sudo", fence, "off") })
	}
	for _, path := range []string{macEtc, macOpt, macVar, macBin} {
		if _, err := os.Lstat(path); err == nil {
			what := strings.Join(slices.Concat([]string{path}, words("du", "-sh", path)), ", ")
			r.add(what, func() error { return change("sudo", "rm", "-rf", path) })
		}
	}
	return r
}

// unloaded stops the pool of a launch agent. launchctl cannot unload one
// that was copied and never loaded, which is as good as unloaded.
func unloaded(agent string) error {
	err := change("launchctl", "unload", "-w", agent)
	if err != nil && exec.Command("launchctl", "list", strings.TrimSuffix(filepath.Base(agent), ".plist")).Run() != nil {
		return nil
	}
	return err
}

func exists(path string) bool {
	_, err := os.Lstat(path)
	return err == nil
}

// surveyWindows finds what testpilot help setup has a person make on
// Windows, where the pools run as SYSTEM from tasks of their own.
func surveyWindows() *removal {
	r := &removal{busy: busyIn(filepath.Join(winDir, "logs"))}
	program := strings.ToLower(winDir + `\testpilot.exe`)
	// A pool is a task named testpilot-POOL that runs this program.
	for _, line := range powershell(`Get-ScheduledTask -TaskName 'testpilot-*' | ForEach-Object { $_.TaskName + "` + "`t" + `" + $_.Actions[0].Execute }`) {
		name, run, _ := strings.Cut(line, "\t")
		if !strings.HasPrefix(name, "testpilot-") || strings.ToLower(strings.Trim(run, `"`)) != program {
			continue
		}
		r.add("the pool "+strings.TrimPrefix(name, "testpilot-")+", the task "+name, func() error {
			change("schtasks", "/end", "/tn", name) // which fails if it is not running
			return change("schtasks", "/delete", "/tn", name, "/f")
		})
	}
	atService(r, winDir, filepath.Join(winDir, "logs"))

	// Hyper-V's machines of this host's pools that a crash left, and their
	// disks.
	ours := ourMachine()
	var names []string
	for _, name := range powershell(`Get-VM | ForEach-Object { $_.Name }`) {
		if ours.MatchString(name) {
			names = append(names, name)
		}
	}
	if names != nil {
		r.add("Hyper-V's machines "+strings.Join(names, ", "), func() error {
			var errs []error
			for _, name := range names {
				_, err := powershellRun(fmt.Sprintf(`Stop-VM -Name '%s' -TurnOff -Force; Remove-VM -Name '%s' -Force; Remove-Item (Join-Path $env:TEMP '%s.vhdx') -ErrorAction SilentlyContinue`, name, name, name))
				errs = append(errs, err)
			}
			return errors.Join(errs...)
		})
	}
	// A running program cannot be deleted on Windows, and this one may be
	// in the folder. So the folder goes a moment after it ends.
	if _, err := os.Lstat(winDir); err == nil {
		r.add(winDir+", once this program ends", func() error {
			cmd := exec.Command("powershell", "-NoProfile", "-Command", fmt.Sprintf(`Start-Sleep -Seconds 3; Remove-Item -Recurse -Force '%s'`, winDir))
			return cmd.Start()
		})
	}
	return r
}

// powershell runs a short script and returns the lines it printed, or none
// if it failed. 1,000 at most are read.
func powershell(script string) []string {
	out, err := powershellRun(script)
	if err != nil {
		return nil
	}
	lines := strings.Split(strings.TrimSpace(strings.ReplaceAll(out, "\r", "")), "\n")
	if len(lines) == 1 && lines[0] == "" {
		return nil
	}
	return lines[:min(len(lines), 1000)]
}

func powershellRun(script string) (string, error) {
	out, err := exec.Command("powershell", "-NoProfile", "-NonInteractive", "-Command", script).Output()
	return string(out), err
}
