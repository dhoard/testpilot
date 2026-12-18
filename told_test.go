package main

import (
	"context"
	"encoding/json"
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
	if runtime.GOOS == "windows" {
		t.Skip("the scripts need bash")
	}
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
	s := &script{path: "services/forgejo.sh", env: []string{"SERVICE_URL=" + url, "SERVICE_TOKEN=s3cret", "SERVICE_SCOPE=orgs/Acme"}}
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

// gitlab.sh told says how a GitLab job ended, and that it is of the
// project's own branches only when its branch or tag is protected.
func TestGitLabTold(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the scripts need bash")
	}
	answers := map[string]string{
		"/api/v4/projects/acme%2Fteam%2Fapi/jobs/9":                      `{"name": "build", "status": "failed", "ref": "main", "tag": false, "commit": {"id": "abc"}, "pipeline": {"source": "push"}}`,
		"/api/v4/projects/acme%2Fteam%2Fapi/repository/branches/main":    `{"name": "main", "protected": true}`,
		"/api/v4/projects/acme%2Fteam%2Fapi/jobs/10":                     `{"name": "test", "status": "running", "ref": "fix/x", "tag": false, "pipeline": {"source": "merge_request_event"}}`,
		"/api/v4/projects/acme%2Fteam%2Fapi/repository/branches/fix%2Fx": `{"name": "fix/x", "protected": false}`,
		"/api/v4/projects/acme%2Fteam%2Fapi/jobs/11":                     `{"name": "release", "status": "success", "ref": "v1", "tag": true}`,
		"/api/v4/projects/acme%2Fteam%2Fapi/jobs/12":                     `{"name": "release", "status": "success", "ref": "v2", "tag": true}`,
		"/api/v4/projects/acme%2Fteam%2Fapi/protected_tags/v2":           `{"name": "v2"}`,
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if a, ok := answers[r.URL.EscapedPath()]; ok && r.Header.Get("PRIVATE-TOKEN") == "s3cret" {
			io.WriteString(w, a)
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()
	s := &script{path: "services/gitlab.sh", env: []string{"SERVICE_URL=" + srv.URL, "SERVICE_TOKEN=s3cret", "SERVICE_SCOPE=groups/7"}}
	for id, want := range map[string]string{
		"9":  "EVENT_NAME=push JOB=build REF=main RESULT=Failed SHA=abc TRUSTED=yes",
		"10": "EVENT_NAME=merge_request_event JOB=test REF=fix/x TRUSTED=no",
		"11": "JOB=release REF=v1 RESULT=Succeeded TRUSTED=no",
		"12": "JOB=release REF=v2 RESULT=Succeeded TRUSTED=yes",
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
