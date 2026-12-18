package main

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// madePool is a pool whose service is a script that notes how it was asked,
// and refuses to stop the runner with the key busy.
func madePool(t *testing.T, backend, backendPS string) (*pool, string, string) {
	t.Helper()
	dir := t.TempDir()
	calls := filepath.Join(dir, "calls")
	path := writeScript(t, `case $1 in
		start) echo "id-of-$TESTPILOT_NAME secret" ;;
		stop) echo "stop $TESTPILOT_NAME key=$TESTPILOT_KEY gone=$TESTPILOT_GONE" >> `+calls+`; [ "$TESTPILOT_KEY" != busy ] ;;
		*) exit 2 ;;
		esac`, `switch ($args[0]) {
			'start' { "id-of-$env:TESTPILOT_NAME secret" }
			'stop' { [IO.File]::AppendAllText('`+calls+`', "stop $env:TESTPILOT_NAME key=$env:TESTPILOT_KEY gone=$env:TESTPILOT_GONE$([char]10)"); if ($env:TESTPILOT_KEY -eq 'busy') { exit 1 } }
			default { exit 2 }
		}`)
	cfg, svc, err := load(map[string]string{"SERVICE": path, "SERVICE_TOKEN": "s3cret", "POOL": "linux", "LABELS": "linux", "SIZE": "1",
		"LOG_DIR": filepath.Join(dir, "logs"), "BACKEND": writeScript(t, backend, backendPS)})
	if err != nil {
		t.Fatal(err)
	}
	cfg.Host = "srv-a"
	return newPool(cfg, svc), calls, filepath.Join(dir, "logs", "linux.runners")
}

// A pool notes each runner it has at its service, with the key that stop
// takes and for its own user alone, and forgets it once the service has
// removed it. So a pool that ends as it should leaves no note.
func TestPoolNotesItsRunners(t *testing.T) {
	p, calls, note := madePool(t, `cat "$NOTE" > "$NOTE.seen"; stat -c %a "$NOTE" >> "$NOTE.seen" 2>/dev/null || stat -f %Lp "$NOTE" >> "$NOTE.seen"; echo "Running job: test"`,
		`[IO.File]::WriteAllText("$env:NOTE.seen", [IO.File]::ReadAllText($env:NOTE)); "Running job: test"`)
	p.cfg.Env = append(p.cfg.Env, "NOTE="+note)
	p.made = openMade(p.cfg)
	if err := once(t, p, "srv-a.linux-0-abc123", 0); err != nil {
		t.Fatal(err)
	}
	seen, _ := os.ReadFile(note + ".seen")
	want := "srv-a.linux-0-abc123\tid-of-srv-a.linux-0-abc123 secret\n"
	if runtime.GOOS != "windows" { // where a file has no such mode
		want += "600\n"
	}
	if string(seen) != want {
		t.Errorf("while the machine ran the note was %q", seen)
	}
	asked, _ := os.ReadFile(calls)
	if _, err := os.Stat(note); err == nil || !strings.Contains(string(asked), "stop srv-a.linux-0-abc123 key=id-of-srv-a.linux-0-abc123 secret gone=yes") {
		t.Errorf("after the runner was stopped by %q the note was still there: %v", asked, err == nil)
	}
}

// A runner that the service would not remove stays noted for the next start.
func TestPoolKeepsTheNoteOfARunnerItCouldNotStop(t *testing.T) {
	p, _, note := madePool(t, `echo "Running job: test"`, `"Running job: test"`)
	p.made = openMade(p.cfg)
	p.made.add(runner{name: "srv-a.linux-0-zzz999", key: "busy"})
	p.made.drop("srv-a.linux-0-none")
	if left, _ := os.ReadFile(note); string(left) != "srv-a.linux-0-zzz999\tbusy\n" {
		t.Errorf("the note is %q", left)
	}
	if left := openMade(p.cfg).left(); len(left) != 1 || left[0].name != "srv-a.linux-0-zzz999" || left[0].key != "busy" || !left[0].gone {
		t.Errorf("the next pool finds %+v", left)
	}
}

// A pool that starts removes the runners that an earlier run of it noted
// and did not remove, as one that was killed or lost power did not. It asks
// for no runner of another host or pool, and none that is not in its note,
// and what the service keeps is tried again at the next start.
func TestPoolRemovesWhatAnEarlierRunLeft(t *testing.T) {
	p, calls, note := madePool(t, `echo "Listening for Jobs"; sleep 30`, `"Listening for Jobs"; Start-Sleep 30`)
	os.MkdirAll(filepath.Dir(note), 0o700)
	os.WriteFile(note, []byte("srv-a.linux-0-abc123\tid-1 one\nsrv-a.linux-1-def456\tbusy\nsrv-b.linux-0-other1\tid-3\nsrv-a.windows-0-other2\tid-4\nno tab here\n\tno name\n"), 0o600)
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- p.run(ctx) }()
	var asked []byte
	for range 500 {
		if asked, _ = os.ReadFile(calls); strings.Count(string(asked), "\n") >= 2 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if string(asked) != "stop srv-a.linux-0-abc123 key=id-1 one gone=yes\nstop srv-a.linux-1-def456 key=busy gone=yes\n" {
		t.Errorf("the service was asked\n%s", asked)
	}
	var left []byte
	for range 500 {
		if left, _ = os.ReadFile(note); !strings.Contains(string(left), "abc123") && strings.Contains(string(left), "id-of-") {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	for _, want := range []string{"srv-a.linux-1-def456\tbusy\n", "srv-b.linux-0-other1\tid-3\n", "srv-a.windows-0-other2\tid-4\n", "\tid-of-srv-a.linux-0-"} {
		if !strings.Contains(string(left), want) {
			t.Errorf("the note lost %q:\n%s", want, left)
		}
	}
	if strings.Contains(string(left), "abc123") || strings.Contains(string(left), "no tab") {
		t.Errorf("the note kept what it should not:\n%s", left)
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	asked, _ = os.ReadFile(calls)
	left, _ = os.ReadFile(note)
	if strings.Count(string(asked), "\n") != 3 || strings.Contains(string(asked), "other") || strings.Contains(string(left), "id-of-") || !strings.Contains(string(left), "def456") {
		t.Errorf("at the end the service had been asked\n%sand the note was\n%s", asked, left)
	}
}
