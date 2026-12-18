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
			if m.socket == "" {
				return (&net.Dialer{}).DialContext(ctx, "tcp", m.addr)
			}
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
	// A backend that gives a machine no cache is refused, so that no job
	// runs without it.
	own := writeScript(t, "exit 0", "")
	for backend, refused := range map[string]bool{own: true, "backends/docker.sh": false, "backends/qemu.sh": false} {
		_, _, err := load(map[string]string{"CACHE": dir, "POOL": "linux", "SERVICE": "services/gitlab.sh", "BACKEND": backend})
		if got := err != nil && strings.Contains(err.Error(), "CACHE works with the backends"); got != refused {
			t.Errorf("CACHE with %s gave %v", backend, err)
		}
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

// A machine's socket is in a folder of the pool's alone, and anyone that
// has the socket may use it, as a container's user is not the pool's. On
// Windows it is a port of 127.0.0.1, which Windows' own ssh forwards.
func TestCacheAddress(t *testing.T) {
	defer func(was bool) { cacheTCP = was }(cacheTCP)
	for _, tcp := range []bool{false, true} {
		if !tcp && runtime.GOOS == "windows" {
			continue
		}
		cacheTCP = tcp
		c := testCache(t, 1<<20)
		m := machine(t, c, 0, "acme/api", true)
		if tcp {
			if host, _, err := net.SplitHostPort(m.addr); err != nil || host != "127.0.0.1" || m.socket != "" {
				t.Errorf("on Windows the machine's cache is at %q", m.addr)
			}
		} else {
			dir, _ := os.Stat(c.sockets)
			sock, _ := os.Stat(m.socket)
			if m.addr != m.socket || dir.Mode().Perm() != 0o700 || sock.Mode().Perm() != 0o666 {
				t.Errorf("the socket %s is %v in a folder of %v", m.addr, sock.Mode(), dir.Mode())
			}
		}
		if status, _ := cacheCall(t, m, "PUT", "/testpilot/project/7/k", "kept"); status != 200 {
			t.Errorf("with tcp %v a put gave %d", tcp, status)
		}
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
		"/run/x/0.sock": {"k cache=http://127.0.0.1:47111", " -o ExitOnForwardFailure=yes -R 127.0.0.1:47111:/run/x/0.sock "},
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
	// Only the socat that serves the cache is noted. A machine without Docker
	// also starts one that answers for Docker, as start-forgejo says.
	os.WriteFile(filepath.Join(bin, "socat"), []byte("#!/bin/sh\ncase $1 in TCP-LISTEN:*) echo \"$@\" > \"$BIN/socat-$$\" ;; esac\n"), 0o755)
	for _, c := range []struct{ script, key, want, not string }{
		{"start-gitlab", "7 tok https://g.example.com cache=unix:/run/testpilot/cache.sock", `ServerAddress = "127.0.0.1:47111"`, "unix:"},
		{"start-forgejo", "7 u-u tok https://f.example.com self-hosted cache=unix:/run/testpilot/cache.sock", `external_server: "http://127.0.0.1:47111/"`, "unix:"},
		{"start-gitlab", "7 tok https://g.example.com cache=http://127.0.0.1:47111", `ServerAddress = "127.0.0.1:47111"`, ""},
		{"start-gitlab", "7 tok https://g.example.com cache=http://evil.example.com:80", "", "runners.cache"},
		{"start-gitlab", "7 tok https://g.example.com", "", "runners.cache"},
		{"start-forgejo", "7 u-u tok https://f.example.com self-hosted cache=http://127.0.0.1:47111", `external_server: "http://127.0.0.1:47111/"`, "cache=http"},
		{"start-forgejo", "7 u-u tok https://f.example.com self-hosted", "", "--config"},
	} {
		cmd := exec.Command("bash", filepath.Join(here, c.script))
		cmd.Env = append(os.Environ(), "PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"), "TMPDIR="+bin, "BIN="+bin, "TESTPILOT_KEY="+c.key)
		out, _ := cmd.CombinedOutput()
		if c.want != "" && !strings.Contains(string(out), c.want) || c.not != "" && strings.Contains(string(out), c.not) {
			t.Errorf("for %q the runner was given\n%s", c.key, out)
		}
		// socat serves the container's socket, at the machine's address.
		var said []byte
		for i := 0; i < 100 && strings.Contains(c.key, "unix:") && !strings.HasSuffix(string(said), "\n"); i++ {
			if served, _ := filepath.Glob(filepath.Join(bin, "socat-*")); len(served) == 1 {
				said, _ = os.ReadFile(served[0])
			}
			time.Sleep(10 * time.Millisecond)
		}
		served, _ := filepath.Glob(filepath.Join(bin, "socat-*"))
		for _, f := range served {
			os.Remove(f)
		}
		if strings.Contains(c.key, "unix:") != (string(said) == "TCP-LISTEN:47111,bind=127.0.0.1,reuseaddr,fork UNIX-CONNECT:/run/testpilot/cache.sock\n") {
			t.Errorf("for %q socat was given %q", c.key, said)
		}
	}
}

// With the word docker, GitLab's Docker executor keeps the cache from the
// job's containers, which reach the machine's own address on Docker's
// bridge, so that address is passed on to the cache. Where there is no
// bridge, the machine takes no job, which would run without,
// and says so, also where it has no ip to look with.
func TestGuestCacheDocker(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the guest scripts need bash")
	}
	here, _ := filepath.Abs("images/guest")
	for _, c := range []struct {
		name, bridge string
		want         []string
		asked        string
	}{
		{"docker", "4: docker0    inet 172.17.0.1/16 brd 172.17.255.255 scope global docker0", []string{`executor = "docker"`, "[runners.docker]", "privileged = true", "[runners.cache]", `ServerAddress = "172.17.0.1:47111"`},
			"sysctl -qw net.ipv4.conf.docker0.route_localnet=1\niptables -t nat -I PREROUTING -i docker0 -d 172.17.0.1 -p tcp --dport 47111 -j DNAT --to-destination 127.0.0.1:47111\n"},
		{"no bridge", "", []string{"With CACHE, start-gitlab docker needs Docker's bridge docker0"}, ""},
		// The image of images/linux/podman.Dockerfile has no ip, and the
		// machine ended there with 127 and no word.
		{"no ip", "'; exit 127; echo '", []string{"With CACHE, start-gitlab docker needs Docker's bridge docker0"}, ""},
	} {
		bin := t.TempDir()
		for name, text := range map[string]string{
			"gitlab-runner": "cat config.toml",
			"docker":        "exit 0",
			"ip":            "echo '" + c.bridge + "'",
			"sudo":          `echo "$*" >> "$BIN/asked"`,
		} {
			os.WriteFile(filepath.Join(bin, name), []byte("#!/bin/sh\n"+text+"\n"), 0o755)
		}
		onLinux(bin)
		cmd := exec.Command("bash", filepath.Join(here, "start-gitlab"), "docker")
		cmd.Env = append(os.Environ(), "PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"), "TMPDIR="+bin, "BIN="+bin,
			"TESTPILOT_KEY=7 tok https://g.example.com cache=http://127.0.0.1:47111")
		out, _ := cmd.CombinedOutput()
		asked, _ := os.ReadFile(filepath.Join(bin, "asked"))
		if inOrder(string(out), c.want...) != "" || string(asked) != c.asked || c.asked == "" && strings.Contains(string(out), "[[runners]]") {
			t.Errorf("%s: sudo was asked %q, and the runner was given\n%s", c.name, asked, out)
		}
	}
}

// A temporary folder whose path is too long for a socket would leave every
// machine without its cache, so a pool with CACHE does not start there, and
// says what to change. It leaves no folder behind.
func TestCacheSocketPath(t *testing.T) {
	if cacheTCP {
		t.Skip("a machine's cache is a port here")
	}
	long := filepath.Join(t.TempDir(), strings.Repeat("a", 60), strings.Repeat("b", 60))
	if err := os.MkdirAll(long, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TMPDIR", long)
	c, err := openCache(t.TempDir(), 1<<20, "https://gitlab.com")
	if err == nil || !strings.Contains(err.Error(), "Give the pool a shorter TMPDIR") || !strings.Contains(err.Error(), long) {
		c.close()
		t.Fatalf("a long temporary folder gave %v", err)
	}
	if left, _ := os.ReadDir(long); len(left) != 0 {
		t.Errorf("it left %v behind", left)
	}
	t.Setenv("TMPDIR", "")
	c, err = openCache(t.TempDir(), 1<<20, "https://gitlab.com")
	if err != nil {
		t.Fatalf("a short temporary folder gave %v", err)
	}
	if m, err := c.open(0); err != nil {
		t.Errorf("a machine's socket gave %v", err)
	} else {
		m.close()
	}
	c.close()
}
