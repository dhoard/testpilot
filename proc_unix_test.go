//go:build !windows

package main

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// A backend that lost the signal that told it to stop, as bash can, is told
// again, and stops within seconds, where it would have waited out WaitDelay.
func TestOwnGroupAsksAgain(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(t.Context())
	// The first TERM is passed over, as if it were lost, and the next is heard.
	cmd := exec.CommandContext(ctx, "bash", "-c", `heard=0; trap 'heard=$((heard + 1))' TERM; echo up; while [ "$heard" -lt 2 ]; do sleep 0.05; done`)
	ownGroup(cmd)
	cmd.WaitDelay = time.Minute
	out, _ := cmd.StdoutPipe()
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	out.Read(make([]byte, 3))
	began := time.Now()
	cancel()
	cmd.Wait()
	if took := time.Since(began); took > 10*time.Second {
		t.Errorf("it stopped %s after it was told", took)
	}
}

// A stop that comes again while tart.sh cleans up, as one does when it is
// asked twice, does not end that halfway: the VM is still deleted.
func TestTartCleansUpThroughAStop(t *testing.T) {
	bin, home := t.TempDir(), t.TempDir()
	os.WriteFile(filepath.Join(bin, "tart"), []byte(`#!/usr/bin/env bash
mkdir -p "$TART_HOME/vms"
cd "$TART_HOME/vms"
case $1 in
  clone) mkdir "$3" ;;
  run) vm=${*: -1}; echo $$ > "$vm/runs"; exec sleep 30 ;;
  ip) [ -e "$2/runs" ] || exit 1; echo 127.0.0.1 ;;
  stop) touch "$TART_HOME/stopping"; sleep 1; rm -f "$2/runs" ;;
  delete) rm -rf "$2" ;;
esac
`), 0o755)
	os.WriteFile(filepath.Join(bin, "ssh"), []byte(`#!/bin/sh
case $* in *'exit 0'|*sync) ;; *) head -1 >/dev/null; touch "$TART_HOME/job"; exec sleep 30 ;; esac
`), 0o755)
	key := filepath.Join(bin, "key")
	os.WriteFile(key, nil, 0o600)
	cmd := exec.Command("bash", "backends/tart.sh")
	cmd.Env = append(os.Environ(), "PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"), "HOME="+home, "TART_HOME="+home,
		"IMAGE=image", "SSH_KEY="+key, "POOL=macos", "TESTPILOT_NAME=tp-1", "TESTPILOT_KEY=the key")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	until := func(what, file string) {
		for end := time.Now().Add(20 * time.Second); ; time.Sleep(10 * time.Millisecond) {
			if _, err := os.Stat(filepath.Join(home, file)); err == nil {
				return
			}
			if time.Now().After(end) {
				syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
				t.Fatal("it never came that", what)
			}
		}
	}
	until("the job began", "job")
	syscall.Kill(-cmd.Process.Pid, syscall.SIGTERM)
	until("the VM was being stopped", "stopping")
	syscall.Kill(-cmd.Process.Pid, syscall.SIGTERM)
	cmd.Wait()
	if _, err := os.Stat(filepath.Join(home, "vms", "tp-1")); err == nil {
		t.Error("the VM was left, as the second stop ended the clean up")
	}
}

// Every backend that stops on TERM ignores TERM and INT first at its end,
// so that a stop cannot end its clean up halfway.
func TestBackendsIgnoreStopsAtTheEnd(t *testing.T) {
	scripts, _ := filepath.Glob("backends/*.sh")
	for _, f := range scripts {
		b, _ := os.ReadFile(f)
		s := string(b)
		if !strings.Contains(s, "trap 'exit 143' TERM INT") {
			continue
		}
		if !strings.Contains(s, `trap 'ended=$?; trap "" TERM INT; `) {
			t.Errorf("%s does not ignore TERM and INT first in its EXIT trap", f)
		}
	}
}

// peakMemory is the most memory a program that ended had at once.
func peakMemory(s *os.ProcessState) int64 { return s.SysUsage().(*syscall.Rusage).Maxrss }
