package main

import (
	"cmp"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"math/big"
	"net"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

// A cache keeps what the jobs of a pool's machines cache in the folder
// CACHE, with one project's apart from another's. A job is a stranger's
// code, so no machine sees the folder. Each reaches the pool by a socket of
// its own, which its backend forwards into it, and the pool reads and writes
// only the folder of the project that the machine named before its job's
// own code ran. GitLab's runner reaches it as S3, and Forgejo's as a cache
// server of Forgejo's runner.
type cache struct {
	dir     string // CACHE
	most    int64  // CACHE_SIZE, for each project
	sockets string // the folder of the machines' sockets, only ours
	mu      sync.Mutex
	locks   map[string]*sync.Mutex // one for each project, while it is used
}

// What the cache holds is bounded. A project has at most cacheEntries
// files of each kind, and the least used go first past CACHE_SIZE. Files
// unused for cacheUnused go when a pool starts. A request waits at most
// cacheWait for its machine's project to be known.
var (
	cacheEntries = 1000
	cacheUnused  = 7 * 24 * time.Hour
	cacheWait    = 30 * time.Second
)

// cachePort is where a machine finds its cache, on its own 127.0.0.1.
const cachePort = 47111

// cacheService is the file in CACHE that says which service filled it, as
// two services may have projects of the same name.
const cacheService = ".service"

// openCache makes the cache of a pool, or nil without CACHE. service names
// the service, and a folder that another filled is refused.
func openCache(dir string, most int64, service string) (*cache, error) {
	if dir == "" {
		return nil, nil
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("CACHE cannot be made (%v)", err)
	}
	mark := filepath.Join(dir, cacheService)
	if was, err := os.ReadFile(mark); err == nil && strings.TrimSpace(string(was)) != service {
		return nil, fmt.Errorf("CACHE holds the caches of %s. Give each service a folder of its own", strings.TrimSpace(string(was)))
	} else if errors.Is(err, os.ErrNotExist) {
		if err := os.WriteFile(mark, []byte(service+"\n"), 0o600); err != nil {
			return nil, fmt.Errorf("CACHE cannot be written (%v)", err)
		}
	}
	sockets, err := os.MkdirTemp("", "testpilot-cache-")
	if err != nil {
		return nil, err
	}
	// A socket's path may be about a hundred characters. In a longer
	// temporary folder no machine would get its cache, and its job would
	// run without, so the pool says so before it starts.
	if !cacheTCP {
		l, err := net.Listen("unix", filepath.Join(sockets, "9999-abcdef.sock"))
		if err != nil {
			os.RemoveAll(sockets)
			return nil, fmt.Errorf("CACHE needs a socket for each machine in %s, whose path is too long for one. Give the pool a shorter TMPDIR", filepath.Dir(sockets))
		}
		l.Close()
	}
	c := &cache{dir: dir, most: most, sockets: sockets, locks: map[string]*sync.Mutex{}}
	go c.sweep(time.Now().Add(-cacheUnused))
	return c, nil
}

// close takes the machines' sockets away.
func (c *cache) close() {
	if c != nil {
		os.RemoveAll(c.sockets)
	}
}

// sweep removes the files that no job has used since before.
func (c *cache) sweep(before time.Time) {
	filepath.WalkDir(c.dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || !slices.Contains([]string{"gitlab", "forgejo"}, filepath.Base(filepath.Dir(p))) {
			return nil
		}
		if fi, err := d.Info(); err == nil && fi.ModTime().Before(before) {
			os.Remove(p)
		}
		return nil
	})
}

// A cacheMachine is what one machine may reach, which is nothing until its
// project is known.
type cacheMachine struct {
	c       *cache
	socket  string // the socket, or none
	addr    string // what the backend forwards
	srv     *http.Server
	known   chan struct{} // closed once bind has been called
	once    sync.Once
	project string // the project's folder, or empty for none
	trusted bool   // the job is of the project's own branches
}

// cacheTCP gives each machine a port of this host's 127.0.0.1 in place of
// a socket, as Windows' own ssh forwards no socket. Only this host reaches
// that address, and no machine of Hyper-V does.
var cacheTCP = runtime.GOOS == "windows"

// open starts the socket of one machine of a slot.
func (c *cache) open(slot int) (*cacheMachine, error) {
	m := &cacheMachine{c: c, known: make(chan struct{})}
	var l net.Listener
	var err error
	if cacheTCP {
		if l, err = net.Listen("tcp", "127.0.0.1:0"); err != nil {
			return nil, err
		}
		m.addr = l.Addr().String()
	} else {
		m.socket = filepath.Join(c.sockets, fmt.Sprintf("%d-%s.sock", slot, strings.ToLower(rand.Text()[:6])))
		if l, err = net.Listen("unix", m.socket); err != nil {
			return nil, err
		}
		// The folder is ours alone. The socket is for anyone that has it,
		// as a container's user is not ours, and rootless Podman's is
		// another of the host's.
		if err = os.Chmod(m.socket, 0o666); err != nil {
			l.Close()
			return nil, err
		}
		m.addr = m.socket
	}
	m.srv = &http.Server{Handler: m, ReadHeaderTimeout: 10 * time.Second}
	go m.srv.Serve(l)
	return m, nil
}

// close ends the machine's socket, and what it was doing.
func (m *cacheMachine) close() {
	if m != nil {
		m.srv.Close()
		if m.socket != "" {
			os.Remove(m.socket)
		}
		m.bind("", false)
	}
}

// cacheProject is a repository's name as GitLab and Forgejo give it.
var cacheProject = regexp.MustCompile(`^[A-Za-z0-9_.-]+(/[A-Za-z0-9_.-]+){1,20}$`)

// bind gives the machine its project, once. A name that is no project's
// gives it none.
func (m *cacheMachine) bind(repository string, trusted bool) {
	if m == nil {
		return
	}
	m.once.Do(func() {
		repository = strings.ToLower(repository)
		ok := cacheProject.MatchString(repository) && !slices.ContainsFunc(strings.Split(repository, "/"), func(s string) bool { return s == "." || s == ".." })
		if ok {
			m.project, m.trusted = filepath.Join(m.c.dir, filepath.FromSlash(repository)), trusted
		}
		close(m.known)
	})
}

func (m *cacheMachine) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	select {
	case <-m.known:
	case <-time.After(cacheWait):
	case <-r.Context().Done():
		return
	}
	select {
	case <-m.known:
	default:
		m.bind("", false)
	}
	if m.project == "" {
		http.Error(w, "this machine's job has no project, so it has no cache", http.StatusForbidden)
		return
	}
	lock := m.c.lock(m.project)
	switch {
	case strings.HasPrefix(r.URL.Path, "/testpilot/"):
		m.object(w, r, lock)
	case strings.HasPrefix(r.URL.Path, "/_apis/artifactcache/"):
		m.artifact(w, r, lock)
	default:
		http.NotFound(w, r)
	}
}

// lock returns the lock of a project's folder.
func (c *cache) lock(project string) *sync.Mutex {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.locks[project] == nil {
		c.locks[project] = &sync.Mutex{}
	}
	return c.locks[project]
}

// object answers as S3 does for a bucket of one machine, for GitLab's
// runner, which signs the addresses it uses. The socket is the machine's
// alone, so the signature says nothing more and is not read. A key that
// GitLab keeps for protected branches and tags is refused to a job of
// another branch. A file is named by its key's hash, so no key reaches
// outside the project's folder.
func (m *cacheMachine) object(w http.ResponseWriter, r *http.Request, lock *sync.Mutex) {
	key := strings.TrimPrefix(r.URL.Path, "/testpilot/")
	if key == "" || len(key) > 1024 {
		s3Error(w, http.StatusBadRequest, "InvalidArgument")
		return
	}
	if strings.HasSuffix(path.Base(key), "-protected") && !m.trusted {
		s3Error(w, http.StatusForbidden, "AccessDenied")
		return
	}
	sum := sha256.Sum256([]byte(key))
	file := filepath.Join(m.project, "gitlab", hex.EncodeToString(sum[:]))
	switch r.Method {
	case http.MethodGet, http.MethodHead:
		f, err := os.Open(file)
		if err != nil {
			s3Error(w, http.StatusNotFound, "NoSuchKey")
			return
		}
		defer f.Close()
		fi, err := f.Stat()
		if err != nil {
			s3Error(w, http.StatusInternalServerError, "InternalError")
			return
		}
		now := time.Now()
		os.Chtimes(file, now, now) // as used, which keeps it longest
		w.Header().Set("ETag", `"`+strconv.FormatInt(fi.Size(), 16)+"-"+strconv.FormatInt(fi.ModTime().UnixNano(), 16)+`"`)
		http.ServeContent(w, r, "", fi.ModTime(), f)
	case http.MethodPut:
		if !m.write(w, r, file, lock) {
			return
		}
		w.Header().Set("ETag", `"`+strconv.FormatInt(time.Now().UnixNano(), 16)+`"`)
		w.WriteHeader(http.StatusOK)
	default:
		s3Error(w, http.StatusMethodNotAllowed, "MethodNotAllowed")
	}
}

func s3Error(w http.ResponseWriter, status int, code string) {
	w.Header().Set("Content-Type", "application/xml")
	w.WriteHeader(status)
	fmt.Fprintf(w, "<?xml version=\"1.0\" encoding=\"UTF-8\"?>\n<Error><Code>%s</Code></Error>\n", code)
}

// write puts a request's body in a file whole, or not at all, and then
// makes room. It is CACHE_SIZE at most.
func (m *cacheMachine) write(w http.ResponseWriter, r *http.Request, file string, lock *sync.Mutex) bool {
	if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return false
	}
	f, err := os.CreateTemp(filepath.Dir(file), ".new-")
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return false
	}
	defer os.Remove(f.Name())
	n, err := io.Copy(f, io.LimitReader(r.Body, m.c.most+1))
	err = cmp.Or(err, f.Close())
	switch {
	case err != nil:
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return false
	case n > m.c.most:
		http.Error(w, "the cache is larger than CACHE_SIZE", http.StatusRequestEntityTooLarge)
		return false
	}
	lock.Lock()
	defer lock.Unlock()
	if err := os.Rename(f.Name(), file); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return false
	}
	m.c.room(m.project, file)
	return true
}

// room removes a project's least used files until the rest fit CACHE_SIZE,
// and each kind has cacheEntries at most. keep is the file just written.
// Forgejo's are a pair, the data and what it is, which go together.
func (c *cache) room(project, keep string) {
	type entry struct {
		files []string
		size  int64
		used  time.Time
	}
	var all []entry
	count := map[string]int{}
	for kind, pattern := range map[string]string{"gitlab": "*", "forgejo": "*.json"} {
		names, _ := filepath.Glob(filepath.Join(project, kind, pattern))
		for _, name := range names {
			if strings.HasPrefix(filepath.Base(name), ".") || strings.HasSuffix(name, ".new") {
				continue
			}
			e := entry{files: []string{name}}
			if kind == "forgejo" {
				e.files = append(e.files, strings.TrimSuffix(name, ".json")+".data")
			}
			for _, f := range e.files {
				if fi, err := os.Stat(f); err == nil {
					e.size += fi.Size()
					if fi.ModTime().After(e.used) {
						e.used = fi.ModTime()
					}
				}
			}
			all = append(all, e)
			count[kind]++
		}
	}
	slices.SortFunc(all, func(a, b entry) int { return a.used.Compare(b.used) })
	var total int64
	for _, e := range all {
		total += e.size
	}
	for _, e := range all {
		kind := filepath.Base(filepath.Dir(e.files[0]))
		if total <= c.most && count[kind] <= cacheEntries {
			break
		}
		if slices.Contains(e.files, keep) {
			continue
		}
		for _, f := range e.files {
			os.Remove(f)
		}
		total -= e.size
		count[kind]--
	}
}

// An artifact is one entry of Forgejo's runner's cache.
type artifact struct {
	ID       uint64 `json:"id"`
	Key      string `json:"key"`
	Version  string `json:"version"`
	Size     int64  `json:"size"`
	Complete bool   `json:"complete"`
	Created  int64  `json:"created"`
}

var artifactPath = regexp.MustCompile(`^/_apis/artifactcache/(cache|caches|clean|caches/([0-9]{1,16})|artifacts/([0-9]{1,16}))$`)

// artifact answers the calls of Forgejo's runner's cache proxy, as
// Forgejo's own cache server does, in act/artifactcache. A job of a pull
// request, or one whose service did not say, reads the project's cache and
// writes none of its own, so that a fork's code cannot change what the
// project's own branches restore.
func (m *cacheMachine) artifact(w http.ResponseWriter, r *http.Request, lock *sync.Mutex) {
	match := artifactPath.FindStringSubmatch(r.URL.Path)
	if match == nil {
		http.NotFound(w, r)
		return
	}
	dir := filepath.Join(m.project, "forgejo")
	id, _ := strconv.ParseUint(cmp.Or(match[2], match[3]), 10, 64)
	write := r.Method != http.MethodGet && match[1] != "clean"
	if write && !m.trusted {
		jsonAnswer(w, http.StatusForbidden, map[string]string{"error": "a job of a pull request writes no cache"})
		return
	}
	switch {
	case r.Method == http.MethodGet && match[1] == "cache":
		keys := strings.Split(strings.ToLower(r.URL.Query().Get("keys")), ",")
		found := m.find(dir, keys[:min(len(keys), 10)], r.URL.Query().Get("version"))
		if found == nil {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		at := fmt.Sprintf("%s/%s/_apis/artifactcache/artifacts/%d", r.Header.Get("Forgejo-Cache-Host"), r.Header.Get("Forgejo-Cache-RunId"), found.ID)
		jsonAnswer(w, http.StatusOK, map[string]any{"result": "hit", "archiveLocation": at, "cacheKey": found.Key})
	case r.Method == http.MethodPost && match[1] == "caches":
		var asked struct {
			Key     string `json:"key"`
			Version string `json:"version"`
			Size    int64  `json:"cacheSize"`
		}
		if err := json.NewDecoder(io.LimitReader(r.Body, 64<<10)).Decode(&asked); err != nil || asked.Key == "" || len(asked.Key) > 512 || len(asked.Version) > 512 {
			jsonAnswer(w, http.StatusBadRequest, map[string]string{"error": "a cache needs a key"})
			return
		}
		if asked.Size > m.c.most {
			jsonAnswer(w, http.StatusBadRequest, map[string]string{"error": "the cache is larger than CACHE_SIZE"})
			return
		}
		n, _ := rand.Int(rand.Reader, big.NewInt(1<<53-1))
		a := artifact{ID: n.Uint64() + 1, Key: strings.ToLower(asked.Key), Version: asked.Version, Size: asked.Size, Created: time.Now().UnixNano()}
		lock.Lock()
		err := saveArtifact(dir, a)
		if err == nil {
			m.c.room(m.project, filepath.Join(dir, strconv.FormatUint(a.ID, 10)+".json"))
		}
		lock.Unlock()
		if err != nil {
			jsonAnswer(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
			return
		}
		jsonAnswer(w, http.StatusOK, map[string]any{"cacheId": a.ID})
	case r.Method == http.MethodPatch && match[2] != "":
		a, ok := loadArtifact(dir, id)
		start, err := rangeStart(r.Header.Get("Content-Range"))
		if !ok || a.Complete || err != nil || start >= m.c.most {
			jsonAnswer(w, http.StatusBadRequest, map[string]string{"error": "no such cache is being written there"})
			return
		}
		f, err := os.OpenFile(filepath.Join(dir, strconv.FormatUint(id, 10)+".data"), os.O_WRONLY|os.O_CREATE, 0o600)
		if err == nil {
			_, err = f.Seek(start, io.SeekStart)
			if err == nil {
				var n int64
				n, err = io.Copy(f, io.LimitReader(r.Body, m.c.most-start+1))
				if err == nil && start+n > m.c.most {
					err = errors.New("the cache is larger than CACHE_SIZE")
				}
			}
			err = cmp.Or(err, f.Close())
		}
		if err != nil {
			jsonAnswer(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		jsonAnswer(w, http.StatusOK, nil)
	case r.Method == http.MethodPost && match[2] != "":
		lock.Lock()
		defer lock.Unlock()
		a, ok := loadArtifact(dir, id)
		data := filepath.Join(dir, strconv.FormatUint(id, 10)+".data")
		fi, err := os.Stat(data)
		if !ok || a.Complete || err != nil {
			jsonAnswer(w, http.StatusBadRequest, map[string]string{"error": "no such cache is being written there"})
			return
		}
		a.Complete, a.Size = true, fi.Size()
		if err := saveArtifact(dir, a); err != nil {
			jsonAnswer(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
			return
		}
		m.c.room(m.project, data)
		jsonAnswer(w, http.StatusOK, nil)
	case r.Method == http.MethodGet && match[3] != "":
		a, ok := loadArtifact(dir, id)
		data := filepath.Join(dir, strconv.FormatUint(id, 10)+".data")
		f, err := os.Open(data)
		if !ok || !a.Complete || err != nil {
			jsonAnswer(w, http.StatusNotFound, map[string]string{"error": "no such cache"})
			return
		}
		defer f.Close()
		now := time.Now()
		os.Chtimes(data, now, now)
		http.ServeContent(w, r, "", time.Time{}, f)
	case r.Method == http.MethodPost && match[1] == "clean":
		jsonAnswer(w, http.StatusOK, nil)
	default:
		http.Error(w, "not here", http.StatusMethodNotAllowed)
	}
}

// find returns the newest whole entry of the first key that has one, the
// same key first and then one that begins with it, as Forgejo's does.
func (m *cacheMachine) find(dir string, keys []string, version string) *artifact {
	names, _ := filepath.Glob(filepath.Join(dir, "*.json"))
	var all []artifact
	for _, name := range names[:min(len(names), 2*cacheEntries)] {
		id, err := strconv.ParseUint(strings.TrimSuffix(filepath.Base(name), ".json"), 10, 64)
		if a, ok := loadArtifact(dir, id); err == nil && ok && a.Complete && a.Version == version {
			all = append(all, a)
		}
	}
	slices.SortFunc(all, func(a, b artifact) int { return cmp.Compare(b.Created, a.Created) })
	for _, key := range keys {
		for _, same := range []bool{true, false} {
			for _, a := range all {
				if same && a.Key == key || !same && key != "" && strings.HasPrefix(a.Key, key) {
					return &a
				}
			}
		}
	}
	return nil
}

func loadArtifact(dir string, id uint64) (artifact, bool) {
	var a artifact
	b, err := os.ReadFile(filepath.Join(dir, strconv.FormatUint(id, 10)+".json"))
	if err != nil || len(b) > 4<<10 || json.Unmarshal(b, &a) != nil || a.ID != id {
		return a, false
	}
	return a, true
}

func saveArtifact(dir string, a artifact) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	b, _ := json.Marshal(a)
	name := filepath.Join(dir, strconv.FormatUint(a.ID, 10)+".json")
	if err := os.WriteFile(name+".new", b, 0o600); err != nil {
		return err
	}
	return os.Rename(name+".new", name)
}

// rangeStart reads where a piece begins, from bytes START-END/*.
func rangeStart(s string) (int64, error) {
	var start, end int64
	if _, err := fmt.Sscanf(s, "bytes %d-%d/", &start, &end); err != nil || start < 0 || end < start {
		return 0, fmt.Errorf("%q is not a range", s)
	}
	return start, nil
}

func jsonAnswer(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	if v != nil {
		json.NewEncoder(w).Encode(v)
	}
}

// cacheFor gives a machine its cache, and returns what the backend needs to
// forward it, which is nothing without a cache.
func (p *pool) cacheFor(slot int) (*cacheMachine, []string) {
	if p.cache == nil {
		return nil, nil
	}
	m, err := p.cache.open(slot)
	if err != nil {
		slog.Warn("this machine gets no cache", "err", err)
		return nil, nil
	}
	return m, []string{"TESTPILOT_CACHE=" + m.addr}
}
