package main

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// build-tart.sh builds a Linux image by the same command as a macOS one,
// with BASE naming a Linux image. The guest's folder goes to the guest's own
// home, which is /home/admin on Linux, setup-unix.sh gets the key, and every
// script that follows the image runs there in turn. The pretend tart runs
// what it is to run in the guest right here, as admin whose home is the
// test's, and says which image it cloned.
func TestBuildTartLinux(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("build-tart.sh is a bash script")
	}
	dir, bin, home, vms := t.TempDir(), t.TempDir(), t.TempDir(), t.TempDir()
	for _, f := range []string{"images/build-tart.sh", "backends/lib.sh"} {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		os.MkdirAll(filepath.Join(dir, filepath.Dir(f)), 0o755)
		os.WriteFile(filepath.Join(dir, f), b, 0o755)
	}
	guest := filepath.Join(dir, "images/guest")
	os.MkdirAll(guest, 0o755)
	os.WriteFile(filepath.Join(guest, "setup-unix.sh"), []byte("#!/bin/sh\necho \"unix $1 in $HOME\" >> \"$HOME/../said\"\n"), 0o755)
	os.WriteFile(filepath.Join(dir, "one.sh"), []byte("#!/bin/sh\necho \"one in $(pwd -P) beside $(ls \"$HOME/guest\" | tr '\\n' ' ')\" >> \"$HOME/../said\"\n"), 0o755)
	os.WriteFile(filepath.Join(dir, "two.sh"), []byte("#!/bin/sh\necho two >> \"$HOME/../said\"\n"), 0o755)
	os.WriteFile(filepath.Join(bin, "tart"), []byte(`#!/usr/bin/env bash
set -euo pipefail
cd "$VMS"
case $1 in
  clone) echo "cloned $2" >> "$GUEST_HOME/../said"; mkdir "$3" ;;
  run) echo $$ > "${*: -1}/runs"; exec sleep 30 ;;
  exec) shift 3; [ "$1 $2" = "sudo -Hiu" ] || exit 9; shift 3; cd "$GUEST_HOME"; HOME=$GUEST_HOME exec "$@" ;;
  stop) [ ! -e "$2/runs" ] || kill "$(cat "$2/runs")" 2>/dev/null || true; rm -f "$2/runs" ;;
  delete) rm -rf "$2" ;;
  rename) mv "$2" "$3" ;;
  *) exit 64 ;;
esac
`), 0o755)
	os.WriteFile(filepath.Join(bin, "sudo"), []byte("#!/bin/sh\nexec \"$@\"\n"), 0o755)
	if err := os.WriteFile(filepath.Join(dir, "key.pub"), []byte("ssh-ed25519 AAAA test\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(dir, "key"), []byte("x\n"), 0o600)
	ghome := filepath.Join(home, "admin")
	os.MkdirAll(ghome, 0o755)
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, "bash", filepath.Join(dir, "images/build-tart.sh"), filepath.Join(dir, "key"), "testpilot-linux", filepath.Join(dir, "one.sh"), filepath.Join(dir, "two.sh"))
	cmd.Env = append(os.Environ(), "PATH="+bin+":"+os.Getenv("PATH"), "VMS="+vms, "GUEST_HOME="+ghome, "BASE=ghcr.io/cirruslabs/ubuntu:latest")
	out, err := cmd.CombinedOutput()
	if err != nil || !strings.Contains(string(out), "Built testpilot-linux.") {
		t.Fatalf("build-tart.sh failed, %v, %s", err, out)
	}
	said, _ := os.ReadFile(filepath.Join(home, "said"))
	real, _ := filepath.EvalSymlinks(ghome)
	want := "cloned ghcr.io/cirruslabs/ubuntu:latest\nunix ssh-ed25519 AAAA test in " + ghome + "\none in " + real + " beside setup-unix.sh tools \ntwo\n"
	if string(said) != want {
		t.Errorf("the build did\n%s\nnot\n%s", said, want)
	}
	if _, err := os.Stat(filepath.Join(vms, "testpilot-linux")); err != nil {
		t.Error("no image testpilot-linux", err)
	}
	if _, err := os.Stat(filepath.Join(ghome, "guest")); err == nil {
		t.Error("the guest folder was left in the image")
	}
	// A pool for it comes with the release, as macos.env does.
	vars, err := readFiles([]string{"deploy/pools/linux-tart.env"})
	if err != nil || vars["IMAGE"] != "testpilot-linux" || vars["GUEST_USER"] != "admin" || !strings.HasSuffix(vars["BACKEND"], "/tart.sh") {
		t.Errorf("deploy/pools/linux-tart.env is %v, %v", vars, err)
	}
	help, _ := os.ReadFile("help/images.txt")
	if !strings.Contains(string(help), "\n    BASE=ghcr.io/cirruslabs/ubuntu:latest images/build-tart.sh ") {
		t.Error("the help does not say how to build a Linux image on a Mac")
	}
}
