package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
)

// A fakeForgejo lists a repository's tasks as Codeberg does, newest first,
// 50 to a page, and notes each page that is read. read gives the pages
// read since it was last called.
func fakeForgejo(t *testing.T, tasks []map[string]any) (url string, read func() string) {
	var mu sync.Mutex
	var pages []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "token s3cret" {
			http.Error(w, "bad token", http.StatusUnauthorized)
			return
		}
		if r.URL.Path != "/api/v1/repos/acme/api/actions/tasks" || r.FormValue("limit") != "50" {
			http.NotFound(w, r)
			return
		}
		mu.Lock()
		pages = append(pages, r.FormValue("page"))
		mu.Unlock()
		var page int
		fmt.Sscan(r.FormValue("page"), &page)
		from, to := min((page-1)*50, len(tasks)), min(page*50, len(tasks))
		json.NewEncoder(w).Encode(map[string]any{"total_count": len(tasks), "workflow_runs": tasks[from:to]})
	}))
	t.Cleanup(srv.Close)
	return srv.URL, func() string {
		mu.Lock()
		defer mu.Unlock()
		read := strings.Join(pages, " ")
		pages = nil
		return read
	}
}

// forgejo.sh told says what Forgejo says of a task, reading no more pages
// than it must, and only of a repository in its scope.
func TestForgejoTold(t *testing.T) {
	var tasks []map[string]any
	for id := 300; id > 100; id-- {
		task := map[string]any{"id": id, "name": "other", "status": "success", "event": "push", "head_branch": "main", "head_sha": "aaa"}
		switch id {
		case 240:
			task = map[string]any{"id": id, "name": "test (linux)\nx", "status": "failure", "event": "pull_request", "head_branch": "fix", "head_sha": "bbb"}
		case 290:
			task = map[string]any{"id": id, "name": "build", "status": "running", "event": "schedule", "head_branch": "main", "head_sha": "ccc"}
		}
		tasks = append(tasks, task)
	}
	url, read := fakeForgejo(t, tasks)
	s := &script{path: serviceScript(t, "forgejo"), env: []string{"SERVICE_URL=" + url, "SERVICE_TOKEN=s3cret", "SERVICE_SCOPE=orgs/Acme"}}
	ctx := t.Context()
	if !s.Tells(ctx) || read() != "" {
		t.Errorf("forgejo.sh does not say it tells, or asked Forgejo to say so")
	}
	for _, c := range []struct {
		id, want, pages string
	}{
		{"240", "EVENT_NAME=pull_request JOB=test (linux) x REF=fix RESULT=Failed SHA=bbb TRUSTED=no", "1 2"},
		{"290", "EVENT_NAME=schedule JOB=build REF=main SHA=ccc TRUSTED=yes", "1"},
	} {
		got, err := s.Told(ctx, "acme/api", c.id)
		if pages := read(); err != nil || told(got) != c.want || pages != c.pages {
			t.Errorf("task %s gave %q, %v, reading pages %s, want %q from pages %s", c.id, told(got), err, pages, c.want, c.pages)
		}
	}
	// One that is gone from the list is not looked for past it.
	if _, err := s.Told(ctx, "acme/api", "50"); err == nil || read() != "1 2 3 4" {
		t.Errorf("a task past the list gave %v, or read other pages than 1 to 4", err)
	}
	if _, err := s.Told(ctx, "acme/api", "301"); err == nil || read() != "1" {
		t.Errorf("a task newer than all gave %v, or read more than page 1", err)
	}
	// Another owner's repository is not asked about, nor a strange name.
	for _, repo := range []string{"other/api", "acme/../x/api", "acme/api?x"} {
		if _, err := s.Told(ctx, repo, "240"); err == nil || read() != "" {
			t.Errorf("%s gave %v, or asked Forgejo", repo, err)
		}
	}
}

// told puts what a teller said in one line, in order.
func told(got map[string]string) string {
	var lines []string
	for _, name := range []string{"EVENT_NAME", "JOB", "REF", "RESULT", "SHA", "TRUSTED"} {
		if v, ok := got[name]; ok {
			lines = append(lines, name+"="+v)
		}
	}
	return strings.Join(lines, " ")
}

// A script's told is read strictly. Names it does not know, results that
// are not results, and more lines than toldMost are left out.
func TestToldRead(t *testing.T) {
	s := &script{path: writeScript(t, `[ -z "$TESTPILOT_RUN_ID" ] && exit 0
		echo "JOB=build"; echo "KEPT=yes"; echo "RESULT=Exploded"; echo "TRUSTED=maybe"; echo "SHA= abc "
		for i in $(seq 30); do echo "OTHER=$i"; done; echo "REF=late"`,
		`if (-not $env:TESTPILOT_RUN_ID) { exit 0 }
		'JOB=build'; 'KEPT=yes'; 'RESULT=Exploded'; 'TRUSTED=maybe'; 'SHA= abc '
		1..30 | % { "OTHER=$_" }; 'REF=late'`)}
	got, err := s.Told(t.Context(), "acme/api", "7")
	if err != nil || told(got) != "JOB=build SHA=abc" {
		t.Errorf("told gave %q, %v", told(got), err)
	}
}

// A tellingService is told by a test how its jobs ended, and says so when
// asked.
type tellingService struct {
	mu     sync.Mutex
	result string
	asked  []string
	fails  bool // every answer is an error
}

func (s *tellingService) Start(ctx context.Context, name string, labels []string) (runner, error) {
	return runner{name: name, key: "key"}, nil
}
func (s *tellingService) Stop(ctx context.Context, r runner) error  { return nil }
func (s *tellingService) Check(ctx context.Context) (string, error) { return "ok", nil }
func (s *tellingService) Tells(ctx context.Context) bool            { return true }
func (s *tellingService) said() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return strings.Join(s.asked, " ")
}
func (s *tellingService) Told(ctx context.Context, repo, id string) (map[string]string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.asked = append(s.asked, repo+"#"+id)
	if s.fails {
		return nil, errors.New("403 Forbidden")
	}
	got := map[string]string{"JOB": "build", "TRUSTED": "yes"}
	if s.result != "" {
		got["RESULT"] = s.result
	}
	return got, nil
}

// A machine that cannot see how its job ended asks, and the pool asks the
// service and answers on the machine's standard input, so that the record
// has the result and the backend can keep a failed machine. A machine with
// no standard input has its record filled all the same.
func TestPoolTellsTheMachine(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the stand-in machine is a shell script")
	}
	defer func(p time.Duration) { toldPause = p }(toldPause)
	toldPause = 10 * time.Millisecond
	for _, c := range []struct {
		name, backend, wantRead string
	}{
		{"asks", `echo "::testpilot:: REPOSITORY=acme/api"; echo "::testpilot:: RUN_ID=240"; echo "Running job: acme/api"
			echo "::testpilot:: ENDED"; read -r result; echo "$result" > "$OUT"; echo "Job completed with result: $result"`, "Failed"},
		{"cannot ask", `echo "::testpilot:: REPOSITORY=acme/api"; echo "::testpilot:: RUN_ID=240"; echo "Running job: acme/api"`, ""},
	} {
		dir := t.TempDir()
		out := filepath.Join(dir, "read")
		svc := &tellingService{result: "Failed"}
		cfg := testConfig(writeScript(t, `OUT=`+out+`; `+c.backend, ""))
		cfg.LogDir = dir
		if err := once(t, newPoolTelling(cfg, svc), "srv-a.linux-0-abc", 0); err != nil {
			t.Fatal(err)
		}
		read, _ := os.ReadFile(out)
		runs, _ := recentRuns(dir, 1)
		if len(runs) != 1 || runs[0].Result != "Failed" || runs[0].Job != "build" || strings.TrimSpace(string(read)) != c.wantRead {
			t.Errorf("%s: the machine read %q, and the record is %+v", c.name, read, runs)
		}
		if said := svc.said(); !strings.HasPrefix(said, "acme/api#240") {
			t.Errorf("%s: the service was asked %q", c.name, said)
		}
	}
}

// A machine whose image was built before 1.1 names no run and never asks,
// as was seen on December 18, 2026, with a GitLab pool that was updated and
// its image left as it was. Its record had no result. What such a machine
// says of its job stands, as it did before 1.1, and the backend is given it
// to keep a failed machine by. The service is not asked, as there is no run
// to ask about. A machine of 1.1, which named its run, is not believed.
func TestMachineOfAnOlderImage(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the stand-in machine is a shell script")
	}
	defer func(p time.Duration) { toldPause = p }(toldPause)
	toldPause = 10 * time.Millisecond
	for _, c := range []struct {
		name, backend, record, file, asked string
	}{
		{"an older image", `echo "::testpilot:: REPOSITORY=acme/api"; echo "::testpilot:: JOB=build"; echo "Running job: build"
			echo "Job completed with result: Failed"; sleep 0.2`, "Failed", "Failed\n", ""},
		{"an image of 1.1 whose job prints a result", `echo "::testpilot:: REPOSITORY=acme/api"; echo "::testpilot:: RUN_ID=240"; echo "Running job: acme/api"
			echo "Job completed with result: Failed"; sleep 0.2`, "Succeeded", "", "acme/api#240"},
	} {
		dir := t.TempDir()
		seen := filepath.Join(dir, "seen")
		svc := &tellingService{result: "Succeeded"}
		cfg := testConfig(writeScript(t, c.backend+`; cat "$TESTPILOT_RESULT" > `+seen, ""))
		cfg.LogDir = dir
		if err := once(t, newPoolTelling(cfg, svc), "srv-a.linux-0-abc", 0); err != nil {
			t.Fatal(err)
		}
		file, _ := os.ReadFile(seen)
		runs, _ := recentRuns(dir, 1)
		if len(runs) != 1 || runs[0].Result != c.record || string(file) != c.file || !strings.HasPrefix(svc.said(), c.asked) || (c.asked == "") != (svc.said() == "") {
			t.Errorf("%s: the backend read %q, the service was asked %q, and the record is %+v", c.name, file, svc.said(), runs)
		}
	}
}

// A job is root on its machine, so it can print any result and write any
// answer to the machine's own input, and hold that input open. The record
// and TESTPILOT_RESULT, which decides whether a failed machine is kept, go
// by the service's word alone, and a machine that does not end soon after
// the pool's last word to it is stopped.
func TestPoolTrustsNoMachineWithTheResult(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the stand-in machine is a shell script")
	}
	defer func(p, g time.Duration) { toldPause, heldGrace = p, g }(toldPause, heldGrace)
	toldPause, heldGrace = 10*time.Millisecond, time.Second
	dir := t.TempDir()
	out := filepath.Join(dir, "kept")
	cfg := testConfig(writeScript(t, `echo "::testpilot:: REPOSITORY=acme/api"; echo "::testpilot:: RUN_ID=240"; echo "Running job: acme/api"
		echo "Job completed with result: Succeeded"
		echo "::testpilot:: ENDED"; read -r answer; echo "Job completed with result: Succeeded"
		cp "$TESTPILOT_RESULT" `+out+`
		sleep 30`, ""))
	cfg.LogDir = dir
	began := time.Now()
	if err := once(t, newPoolTelling(cfg, &tellingService{result: "Failed"}), "srv-a.linux-0-abc", 0); err != errHeld {
		t.Errorf("a machine that held on gave %v", err)
	}
	kept, _ := os.ReadFile(out)
	runs, _ := recentRuns(dir, 1)
	if len(runs) != 1 || runs[0].Result != "Failed" || string(kept) != "Failed\n" {
		t.Errorf("the backend was told %q, and the record is %+v", kept, runs)
	}
	if took := time.Since(began); took > 15*time.Second {
		t.Errorf("a machine that held its input kept the slot for %v", took)
	}
}

// A namingService names a job that its machine knows by its IDs alone.
type namingService struct {
	tellingService
	named []string
}

func (s *namingService) Names(ctx context.Context) bool { return true }
func (s *namingService) Name(ctx context.Context, repo, run, job string) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.named = append(s.named, repo+" "+run+" "+job)
	return "Build and test", nil
}

// A job that its machine knows by its IDs alone is named by its service
// once, for status, why and the history.
func TestPoolNamesTheJob(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the stand-in machine is a shell script")
	}
	dir := t.TempDir()
	svc := &namingService{}
	cfg := testConfig(writeScript(t, `echo "::testpilot:: RUN_ID=p-p"; echo "::testpilot:: JOB=s-1"; echo "Running job: s-1"
		echo "::testpilot:: REPOSITORY=acme/api"; for i in 1 2 3 4 5; do echo "step output $i"; done
		echo "Job completed with result: Succeeded"`, ""))
	cfg.LogDir = dir
	p := newPool(cfg, svc)
	p.names = true
	if err := once(t, p, "srv-a.bitbucket-0-abc", 0); err != nil {
		t.Fatal(err)
	}
	runs, _ := recentRuns(dir, 1)
	if len(runs) != 1 || runs[0].Job != "Build and test" || runs[0].RunID != "p-p" || strings.Join(svc.named, ",") != "acme/api p-p s-1" {
		t.Errorf("the service was asked %q, and the record is %+v", svc.named, runs)
	}
}

// A service that cannot say how a job went, as with a token that may not
// read it, is asked twice each time and no more, so that a machine that
// waits for the answer is not held for long.
func TestPoolAsksLittleOfAServiceThatFails(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the stand-in machine is a shell script")
	}
	defer func(p time.Duration) { toldPause = p }(toldPause)
	toldPause = 10 * time.Millisecond
	svc := &tellingService{fails: true}
	cfg := testConfig(writeScript(t, `echo "::testpilot:: REPOSITORY=acme/api"; echo "::testpilot:: RUN_ID=240"; echo "Running job: acme/api"
		echo "::testpilot:: ENDED"; read -r result; echo "Job completed with result: ${result:-Failed}"`, ""))
	if err := once(t, newPoolTelling(cfg, svc), "srv-a.linux-0-abc", 0); err != nil {
		t.Fatal(err)
	}
	if asked := strings.Fields(svc.said()); len(asked) != 4 {
		t.Errorf("the service was asked %d times, not twice when the job began and twice when it ended", len(asked))
	}
}

// A GitLab token without read_api may not read the job, so the service
// tells nothing. The machine prints what its runner said, Failed for a
// canceled job too, and that is not believed. So the record has no result,
// and the backend reads no Failed in TESTPILOT_RESULT, so KEEP_FAILED keeps
// no machine, on every backend, as each reads that file.
func TestPoolWithAServiceThatMayNotTell(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the stand-in machine is a shell script")
	}
	defer func(p time.Duration) { toldPause = p }(toldPause)
	toldPause = 10 * time.Millisecond
	for _, said := range []string{"Failed", "Succeeded"} {
		dir := t.TempDir()
		seen := filepath.Join(dir, "seen")
		svc := &tellingService{fails: true}
		cfg := testConfig(writeScript(t, `echo "::testpilot:: REPOSITORY=acme/api"; echo "::testpilot:: RUN_ID=240"; echo "Running job: acme/api"
			echo "::testpilot:: ENDED"; read -r result; echo "Job completed with result: ${result:-`+said+`}"; sleep 0.2; cat "$TESTPILOT_RESULT" > `+seen, ""))
		cfg.LogDir = dir
		if err := once(t, newPoolTelling(cfg, svc), "srv-a.linux-0-abc", 0); err != nil {
			t.Fatal(err)
		}
		file, _ := os.ReadFile(seen)
		runs, _ := recentRuns(dir, 1)
		if len(runs) != 1 || runs[0].Result != "" || strings.TrimSpace(string(file)) != "" {
			t.Errorf("a job whose runner said %s: the backend read %q, and the record is %+v", said, file, runs)
		}
	}
}

// newPoolTelling makes a pool that has asked its service whether it tells,
// as run does when a pool starts.
func newPoolTelling(cfg config, svc service) *pool {
	p := newPool(cfg, svc)
	p.tells = true
	return p
}

// start-forgejo prints the task its runner took, asks how it ended, and
// prints the answer as GitHub's runner does, so that a failed job's machine
// is kept. The runner gets none of what the pool says, and a word that is
// no result is not printed.
func TestStartForgejoAsks(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the guest scripts need bash")
	}
	here, _ := filepath.Abs("images/guest")
	bin := t.TempDir()
	os.WriteFile(filepath.Join(bin, "forgejo-runner"), []byte(`#!/bin/sh
echo 'level=info msg="task 240 repo is acme/api https://data.forgejo.org https://f.example.com"'
if read -r x; then echo "the runner read $x"; fi
`), 0o755)
	for answer, want := range map[string]string{"Failed\n": "Job completed with result: Failed", "Exploded\n": "", "": ""} {
		cmd := exec.Command("bash", filepath.Join(here, "start-forgejo"))
		cmd.Env = append(os.Environ(), "PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"), "TMPDIR="+bin)
		cmd.Stdin = strings.NewReader("7 u-u tok https://f.example.com self-hosted\n" + answer)
		out, _ := cmd.CombinedOutput()
		lines := strings.Split(strings.TrimSpace(string(out)), "\n")
		if !strings.Contains(string(out), "::testpilot:: RUN_ID=240\n") || strings.Contains(string(out), "the runner read") ||
			!strings.Contains(string(out), "::testpilot:: ENDED") || want != "" && lines[len(lines)-1] != want ||
			want == "" && strings.Contains(string(out), "completed with result") {
			t.Errorf("answered %q, it printed\n%s", answer, out)
		}
	}
}

// GitLab's runner says that a job failed when it was canceled, so
// start-gitlab asks how its job ended and prints the answer, and what the
// runner said when there is none. The runner gets none of what the pool says.
func TestStartGitLabAsks(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the guest scripts need bash")
	}
	here, _ := filepath.Abs("images/guest")
	bin := t.TempDir()
	os.WriteFile(filepath.Join(bin, "gitlab-runner"), []byte(`#!/bin/sh
echo 'time="x" level=info msg="Checking for jobs... received" job=9 repo_url="https://g.example.com/acme/api.git" job_name="slow" runner=tok'
if read -r x; then echo "the runner read $x"; fi
echo 'time="x" level=error msg="Job failed: canceled" duration_s=27 job=9 project=1 runner=tok'
`), 0o755)
	for answer, want := range map[string]string{"Canceled\n": "Canceled", "Exploded\n": "Failed", "": "Failed"} {
		cmd := exec.Command("bash", filepath.Join(here, "start-gitlab"))
		cmd.Env = append(os.Environ(), "PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"), "TMPDIR="+bin)
		cmd.Stdin = strings.NewReader("7 tok https://g.example.com\n" + answer)
		out, err := cmd.CombinedOutput()
		lines := strings.Split(strings.TrimSpace(string(out)), "\n")
		if err != nil || !strings.Contains(string(out), "::testpilot:: RUN_ID=9\n") || strings.Contains(string(out), "the runner read") ||
			inOrder(string(out), "Job failed: canceled", "::testpilot:: ENDED\n") != "" || lines[len(lines)-1] != "Job completed with result: "+want ||
			strings.Count(string(out), "completed with result") != 1 {
			t.Errorf("answered %q, it gave %v and printed\n%s", answer, err, out)
		}
	}
}

// gitlab.sh told says how a GitLab job ended, and that it has the cache of
// protected branches when its branch or tag is protected, or when a
// Maintainer or Owner started it, on a branch or a tag, as GitLab names
// that job's cache so. The test runs gitlab.ps1 on Windows.
func TestGitLabTold(t *testing.T) {
	answers := map[string]string{
		"/api/v4/projects/acme%2Fteam%2Fapi/jobs/9":                      `{"name": "build", "status": "failed", "ref": "main", "tag": false, "commit": {"id": "abc"}, "pipeline": {"source": "push"}}`,
		"/api/v4/projects/acme%2Fteam%2Fapi/repository/branches/main":    `{"name": "main", "protected": true}`,
		"/api/v4/projects/acme%2Fteam%2Fapi/jobs/10":                     `{"name": "test", "status": "running", "ref": "fix/x", "tag": false, "pipeline": {"source": "merge_request_event"}, "user": {"id": 6}}`,
		"/api/v4/projects/acme%2Fteam%2Fapi/jobs/14":                     `{"name": "test", "status": "success", "ref": "fix/x", "tag": false, "pipeline": {"source": "push"}, "user": {"id": 5}}`,
		"/api/v4/projects/acme%2Fteam%2Fapi/members/all/5":               `{"id": 5, "access_level": 40}`,
		"/api/v4/projects/acme%2Fteam%2Fapi/members/all/6":               `{"id": 6, "access_level": 30}`,
		"/api/v4/projects/acme%2Fteam%2Fapi/repository/branches/fix%2Fx": `{"name": "fix/x", "protected": false}`,
		"/api/v4/projects/acme%2Fteam%2Fapi/jobs/11":                     `{"name": "release", "status": "success", "ref": "v1", "tag": true, "user": {"id": 5}}`,
		"/api/v4/projects/acme%2Fteam%2Fapi/jobs/12":                     `{"name": "release", "status": "success", "ref": "v2", "tag": true}`,
		"/api/v4/projects/acme%2Fteam%2Fapi/protected_tags/v2":           `{"name": "v2"}`,
		"/api/v4/projects/acme%2Fteam%2Fapi/jobs/13":                     `{"name": "slow", "status": "canceling", "ref": "v1", "tag": true}`,
		"/api/v4/projects/acme%2Fteam%2Fapi/jobs/15":                     `{"name": "test", "status": "success", "ref": "fix/x", "tag": false, "user": {"id": 6}}`,
		"/api/v4/projects/acme%2Fteam%2Fapi/jobs/16":                     `{"name": "test", "status": "success", "ref": "fix/x", "tag": false, "user": {"id": 7}}`,
		"/api/v4/projects/acme%2Fteam%2Fapi/jobs/17":                     `{"name": "test", "status": "success", "ref": "fix/x", "tag": false, "user": {"id": "../../users"}}`,
		"/api/v4/projects/acme%2Fteam%2Fapi/jobs/18":                     `{"name": "test", "status": "success", "ref": "fix/x", "tag": false, "user": {"id": 8}}`,
		"/api/v4/projects/acme%2Fteam%2Fapi/members/all/8":               `{"id": 8, "access_level": "owner"}`,
		"/api/v4/projects/acme%2Fteam%2Fapi/jobs/19":                     `{"name": "test", "status": "success", "ref": "fix/x", "tag": false, "user": {"id": 9}}`,
		"/api/v4/projects/acme%2Fteam%2Fapi/members/all/9":               `{"id": 9, "access_level": 40.5}`,
		"/api/v4/projects/acme%2Fteam%2Fapi/jobs/20":                     `{"name": "test", "status": "success", "ref": "fix/x", "tag": false, "user": {"id": 50}}`,
		"/api/v4/projects/acme%2Fteam%2Fapi/members/all/50":              `{"id": 50, "access_level": 50}`,
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if a, ok := answers[r.URL.EscapedPath()]; ok && r.Header.Get("PRIVATE-TOKEN") == "s3cret" {
			io.WriteString(w, a)
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()
	s := &script{path: serviceScript(t, "gitlab"), env: []string{"SERVICE_URL=" + srv.URL, "SERVICE_TOKEN=s3cret", "SERVICE_SCOPE=groups/7"}}
	for id, want := range map[string]string{
		"9":  "EVENT_NAME=push JOB=build REF=main RESULT=Failed SHA=abc TRUSTED=yes",
		"10": "EVENT_NAME=merge_request_event JOB=test REF=fix/x TRUSTED=no",
		// A Maintainer's tag that is not protected has it too, as GitLab's
		// own cache_suffix_for asks uses_protected_cache? before the ref.
		"11": "JOB=release REF=v1 RESULT=Succeeded TRUSTED=yes",
		"12": "JOB=release REF=v2 RESULT=Succeeded TRUSTED=yes",
		"13": "JOB=slow REF=v1 RESULT=Canceled TRUSTED=no",
		"14": "EVENT_NAME=push JOB=test REF=fix/x RESULT=Succeeded TRUSTED=yes",
		"15": "JOB=test REF=fix/x RESULT=Succeeded TRUSTED=no",
		"16": "JOB=test REF=fix/x RESULT=Succeeded TRUSTED=no",
		"17": "JOB=test REF=fix/x RESULT=Succeeded TRUSTED=no",
		"18": "JOB=test REF=fix/x RESULT=Succeeded TRUSTED=no",
		"19": "JOB=test REF=fix/x RESULT=Succeeded TRUSTED=no",
		"20": "JOB=test REF=fix/x RESULT=Succeeded TRUSTED=yes",
	} {
		got, err := s.Told(t.Context(), "acme/team/api", id)
		if err != nil || told(got) != want {
			t.Errorf("job %s gave %q, %v, want %q", id, told(got), err, want)
		}
	}
	if _, err := s.Told(t.Context(), "acme/team/api", "404"); err == nil {
		t.Error("a job GitLab does not know gave no error")
	}
	if !s.Tells(t.Context()) {
		t.Error("gitlab.sh does not say it tells")
	}
}

// A machine that asked how its job ended may be gone before the pool has
// the service's word, as when a job wrote an answer of its own to the
// machine's input. The backend then waits for the pool's word, so that a
// failed job's machine is kept all the same. One that never asked is not
// waited for.
func TestPassingWaitsForTheWord(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the backends need bash")
	}
	for _, c := range []struct {
		name, printed, word string
		want                int
		least, most         time.Duration
	}{
		{"asked, and the word is Failed", "::testpilot:: ENDED\nJob completed with result: Succeeded\n", "Failed", 99, 900 * time.Millisecond, 20 * time.Second},
		{"asked, and the word is Succeeded", "::testpilot:: ENDED\nJob completed with result: Failed\n", "Succeeded", 0, 900 * time.Millisecond, 20 * time.Second},
		{"asked, and the service did not say", "::testpilot:: ENDED\n", "", 0, 900 * time.Millisecond, 20 * time.Second},
		{"never asked", "Job completed with result: Failed\n", "none", 0, 0, 900 * time.Millisecond},
	} {
		result := filepath.Join(t.TempDir(), "result")
		os.WriteFile(result, nil, 0o600)
		// The pool writes its word a second after the machine is gone.
		if c.word != "none" {
			go func() {
				time.Sleep(time.Second)
				os.WriteFile(result, []byte(c.word+"\n"), 0o600)
			}()
		}
		cmd := exec.Command("bash", "-c", ". backends/lib.sh; passing")
		cmd.Env = append(os.Environ(), "TESTPILOT_RESULT="+result)
		cmd.Stdin = strings.NewReader(c.printed)
		start := time.Now()
		cmd.Run()
		if took := time.Since(start); cmd.ProcessState.ExitCode() != c.want || took < c.least || took > c.most {
			t.Errorf("%s: it gave %d after %s, want %d", c.name, cmd.ProcessState.ExitCode(), took, c.want)
		}
	}
}
