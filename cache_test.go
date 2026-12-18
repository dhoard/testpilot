package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// cacheClient talks to one machine's cache, as the machine does through its
// forwarded port.
func cacheClient(m *cacheMachine) *http.Client {
	return &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "unix", m.socket)
		},
	}}
}

// call makes a request of a machine's cache and returns its status and body.
func cacheCall(t *testing.T, m *cacheMachine, method, path, body string, header ...string) (int, string) {
	t.Helper()
	req, _ := http.NewRequest(method, "http://127.0.0.1:47111"+path, strings.NewReader(body))
	for i := 0; i+1 < len(header); i += 2 {
		req.Header.Set(header[i], header[i+1])
	}
	resp, err := cacheClient(m).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

func testCache(t *testing.T, most int64) *cache {
	if runtime.GOOS == "windows" {
		t.Skip("the machines' sockets are Unix sockets")
	}
	c, err := openCache(t.TempDir(), most, "https://gitlab.example.com")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(c.close)
	return c
}

func machine(t *testing.T, c *cache, slot int, repo string, trusted bool) *cacheMachine {
	m, err := c.open(slot)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(m.close)
	if repo != "-" {
		m.bind(repo, trusted)
	}
	return m
}

// GitLab's runner keeps a job's cache as S3 objects. A machine reaches its
// own project's alone, a job of an unprotected branch none that GitLab keeps
// for protected ones, and a machine whose project is not known nothing.
func TestCacheProjectsApart(t *testing.T) {
	c := testCache(t, 1<<20)
	defer func(w time.Duration) { cacheWait = w }(cacheWait)
	cacheWait = 50 * time.Millisecond
	api := machine(t, c, 0, "Acme/API", true)
	other := machine(t, c, 1, "other/app", true)
	branch := machine(t, c, 2, "acme/api", false)
	nobody := machine(t, c, 3, "-", false)
	odd := machine(t, c, 4, "acme/../etc", true)

	key := "/testpilot/project/7/default-protected"
	if status, _ := cacheCall(t, api, "PUT", key, "zipped"); status != 200 {
		t.Fatalf("a put gave %d", status)
	}
	if status, body := cacheCall(t, api, "GET", key, ""); status != 200 || body != "zipped" {
		t.Errorf("the same project read %d %q", status, body)
	}
	if status, _ := cacheCall(t, other, "GET", key, ""); status != 404 {
		t.Errorf("another project read %d", status)
	}
	for _, method := range []string{"GET", "PUT"} {
		if status, _ := cacheCall(t, branch, method, key, "poison"); status != 403 {
			t.Errorf("an unprotected branch could %s a protected key, %d", method, status)
		}
	}
	if status, _ := cacheCall(t, branch, "PUT", "/testpilot/project/7/default-non_protected", "x"); status != 200 {
		t.Errorf("an unprotected branch could not keep its own cache, %d", status)
	}
	for _, m := range []*cacheMachine{nobody, odd} {
		if status, _ := cacheCall(t, m, "GET", key, ""); status != 403 {
			t.Errorf("a machine with no project read %d", status)
		}
	}
	// The project's folder has the files under names of their own, and the
	// keys reach nowhere else.
	if status, _ := cacheCall(t, api, "PUT", "/testpilot/../../../escape", "x"); status == 200 {
		files, _ := filepath.Glob(filepath.Join(c.dir, "acme", "api", "gitlab", "*"))
		if len(files) != 3 {
			t.Errorf("the project's folder holds %v", files)
		}
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(c.dir), "escape")); err == nil {
		t.Error("a key wrote outside CACHE")
	}
}

// Forgejo's runner keeps a job's cache through its own cache server's
// calls. A pull request's job reads what the project's branches keep and
// writes nothing, and another project finds none of it.
func TestCacheForgejo(t *testing.T) {
	c := testCache(t, 1<<20)
	main := machine(t, c, 0, "acme/api", true)
	pull := machine(t, c, 1, "acme/api", false)
	other := machine(t, c, 2, "other/app", true)
	host := []string{"Forgejo-Cache-Host", "http://10.0.2.15:4000", "Forgejo-Cache-RunId", "run1"}

	status, body := cacheCall(t, main, "POST", "/_apis/artifactcache/caches", `{"key": "Go-Linux-abc", "version": "v1", "cacheSize": 10}`)
	var reserved struct{ CacheID uint64 }
	json.Unmarshal([]byte(body), &reserved)
	if status != 200 || reserved.CacheID == 0 {
		t.Fatalf("reserving gave %d %s", status, body)
	}
	id := fmt.Sprint(reserved.CacheID)
	for _, piece := range [][2]string{{"bytes 5-9/*", "world"}, {"bytes 0-4/*", "hello"}} {
		if status, body := cacheCall(t, main, "PATCH", "/_apis/artifactcache/caches/"+id, piece[1], "Content-Range", piece[0]); status != 200 {
			t.Fatalf("a piece gave %d %s", status, body)
		}
	}
	if status, _ := cacheCall(t, main, "GET", "/_apis/artifactcache/cache?keys=go-linux-abc&version=v1", ""); status != 204 {
		t.Errorf("a cache not yet committed was found, %d", status)
	}
	if status, body := cacheCall(t, main, "POST", "/_apis/artifactcache/caches/"+id, `{"size": 10}`); status != 200 {
		t.Fatalf("committing gave %d %s", status, body)
	}
	for _, m := range []*cacheMachine{main, pull} {
		for _, keys := range []string{"go-linux-abc", "nothing,Go-Linux-"} {
			status, body := cacheCall(t, m, "GET", "/_apis/artifactcache/cache?keys="+keys+"&version=v1", "", host...)
			want := `"archiveLocation":"http://10.0.2.15:4000/run1/_apis/artifactcache/artifacts/` + id + `"`
			if status != 200 || !strings.Contains(body, want) || !strings.Contains(body, `"cacheKey":"go-linux-abc"`) {
				t.Errorf("finding %s gave %d %s", keys, status, body)
			}
		}
		if status, body := cacheCall(t, m, "GET", "/_apis/artifactcache/artifacts/"+id, ""); status != 200 || body != "helloworld" {
			t.Errorf("reading the cache gave %d %q", status, body)
		}
	}
	if status, _ := cacheCall(t, main, "GET", "/_apis/artifactcache/cache?keys=go-linux-abc&version=v2", ""); status != 204 {
		t.Errorf("another version was found, %d", status)
	}
	if status, _ := cacheCall(t, pull, "POST", "/_apis/artifactcache/caches", `{"key": "go-linux-abc", "version": "v1"}`); status != 403 {
		t.Errorf("a pull request's job could reserve a cache, %d", status)
	}
	if status, _ := cacheCall(t, pull, "PATCH", "/_apis/artifactcache/caches/"+id, "poison", "Content-Range", "bytes 0-5/*"); status != 403 {
		t.Errorf("a pull request's job could write a cache, %d", status)
	}
	if status, _ := cacheCall(t, other, "GET", "/_apis/artifactcache/cache?keys=go-linux-abc&version=v1", ""); status != 204 {
		t.Errorf("another project found the cache, %d", status)
	}
	if status, _ := cacheCall(t, other, "GET", "/_apis/artifactcache/artifacts/"+id, ""); status != 404 {
		t.Errorf("another project read the cache by its ID, %d", status)
	}
}

// A project's cache holds CACHE_SIZE at most, the least used going first,
// and nothing larger is kept at all.
func TestCacheRoom(t *testing.T) {
	c := testCache(t, 100)
	m := machine(t, c, 0, "acme/api", true)
	for _, key := range []string{"a", "b", "c"} {
		if status, _ := cacheCall(t, m, "PUT", "/testpilot/"+key, strings.Repeat(key, 40)); status != 200 {
			t.Fatalf("putting %s gave %d", key, status)
		}
		// Reading a keeps it, so b is the least used when c comes.
		time.Sleep(20 * time.Millisecond)
		cacheCall(t, m, "GET", "/testpilot/a", "")
		time.Sleep(20 * time.Millisecond)
	}
	for key, want := range map[string]int{"a": 200, "b": 404, "c": 200} {
		if status, _ := cacheCall(t, m, "GET", "/testpilot/"+key, ""); status != want {
			t.Errorf("%s gave %d, want %d", key, status, want)
		}
	}
	if status, _ := cacheCall(t, m, "PUT", "/testpilot/d", strings.Repeat("d", 101)); status != 413 {
		t.Errorf("a cache larger than CACHE_SIZE gave %d", status)
	}
	if status, _ := cacheCall(t, m, "GET", "/testpilot/d", ""); status != 404 {
		t.Errorf("a cache larger than CACHE_SIZE was kept, %d", status)
	}
}

// A folder of one service's caches is not used for another's, as their
// projects may have the same names, and GitHub keeps a cache of its own.
func TestCacheService(t *testing.T) {
	dir := t.TempDir()
	c, err := openCache(dir, 1<<20, "https://codeberg.org")
	if err != nil {
		t.Fatal(err)
	}
	c.close()
	if _, err := openCache(dir, 1<<20, "https://gitlab.com"); err == nil || !strings.Contains(err.Error(), "https://codeberg.org") {
		t.Errorf("another service's folder gave %v", err)
	}
	if _, _, err := load(map[string]string{"CACHE": dir, "POOL": "linux"}); err == nil || !strings.Contains(err.Error(), "GitHub keeps its own cache") {
		t.Errorf("a GitHub pool with CACHE gave %v", err)
	}
}

// A pool with CACHE gives each machine its cache through the backend, for
// the project its machine named before the job began, and trusts it as its
// service says.
func TestPoolCache(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the stand-in machine is a shell script")
	}
	if _, err := exec.LookPath("curl"); err != nil {
		t.Skip("the stand-in machine needs curl")
	}
	defer func(p time.Duration) { toldPause = p }(toldPause)
	toldPause = 10 * time.Millisecond
	dir := t.TempDir()
	c := testCache(t, 1<<20)
	backend := writeScript(t, `echo "::testpilot:: REPOSITORY=acme/api"; echo "::testpilot:: RUN_ID=240"; echo "Running job: x"
		curl -sS --unix-socket "$TESTPILOT_CACHE" -o /dev/null -w '%{http_code}\n' -X PUT --data-binary kept http://x/testpilot/project/7/k-protected > `+dir+`/status`, "")
	p := newPoolTelling(testConfig(backend), &tellingService{})
	p.cache = c
	if err := once(t, p, "srv-a.linux-0-abc", 0); err != nil {
		t.Fatal(err)
	}
	status, _ := os.ReadFile(filepath.Join(dir, "status"))
	files, _ := filepath.Glob(filepath.Join(c.dir, "acme", "api", "gitlab", "*"))
	if strings.TrimSpace(string(status)) != "200" || len(files) != 1 {
		t.Errorf("the machine's put gave %q, and the project has %v", status, files)
	}
}

// guest_run forwards the machine's cache, and names it at the end of the
// line it gives the guest, only with CACHE.
func TestGuestRunCache(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the backends need bash")
	}
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "ssh"), []byte("#!/bin/sh\nhead -n 1 >> "+dir+"/said\necho \"ssh $*\" >> "+dir+"/said\n"), 0o755)
	for socket, want := range map[string][]string{
		"/run/x/0.sock": {"k cache=http://127.0.0.1:47111", " -R 127.0.0.1:47111:/run/x/0.sock "},
		"":              {"k", " BatchMode=yes -p 22 "},
	} {
		os.Remove(dir + "/said")
		cmd := exec.Command("bash", "-c", `set -euo pipefail; . backends/lib.sh; host=10.0.0.2 port=22; guest_run </dev/null`)
		cmd.Env = append(os.Environ(), "PATH="+dir+":"+os.Getenv("PATH"), "TESTPILOT_KEY=k", "TESTPILOT_CACHE="+socket)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%v: %s", err, out)
		}
		b, _ := os.ReadFile(dir + "/said")
		said := strings.Split(strings.TrimSpace(string(b)), "\n")
		if len(said) != 2 || said[0] != want[0] || !strings.Contains(said[1], want[1]) {
			t.Errorf("with %q the guest got %q", socket, said)
		}
	}
}

// The guests' start scripts point their runner at the cache that the line
// names, and at nothing without it.
func TestGuestCacheConfig(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the guest scripts need bash")
	}
	here, _ := filepath.Abs("images/guest")
	bin := t.TempDir()
	os.WriteFile(filepath.Join(bin, "gitlab-runner"), []byte("#!/bin/sh\ncat config.toml\n"), 0o755)
	os.WriteFile(filepath.Join(bin, "forgejo-runner"), []byte("#!/bin/sh\necho \"$@\"; cat config.yml 2>/dev/null\n"), 0o755)
	for _, c := range []struct{ script, key, want, not string }{
		{"start-gitlab", "7 tok https://g.example.com cache=http://127.0.0.1:47111", `ServerAddress = "127.0.0.1:47111"`, ""},
		{"start-gitlab", "7 tok https://g.example.com cache=http://evil.example.com:80", "", "runners.cache"},
		{"start-gitlab", "7 tok https://g.example.com", "", "runners.cache"},
		{"start-forgejo", "7 u-u tok https://f.example.com self-hosted cache=http://127.0.0.1:47111", `external_server: "http://127.0.0.1:47111/"`, "cache=http"},
		{"start-forgejo", "7 u-u tok https://f.example.com self-hosted", "", "--config"},
	} {
		cmd := exec.Command("bash", filepath.Join(here, c.script))
		cmd.Env = append(os.Environ(), "PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"), "TMPDIR="+bin, "TESTPILOT_KEY="+c.key)
		out, _ := cmd.CombinedOutput()
		if c.want != "" && !strings.Contains(string(out), c.want) || c.not != "" && strings.Contains(string(out), c.not) {
			t.Errorf("for %q the runner was given\n%s", c.key, out)
		}
	}
}
