package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
)

// A bitbucket is a fake Bitbucket Cloud for one workspace or repository. It
// refuses what the real one was seen to refuse on 2026-12-11, in the same
// words, so that a script that sends the wrong thing fails here too.
type bitbucket struct {
	fakeService // what every fake service has, for the tests they share
	t           *testing.T
	scope       string

	mu      sync.Mutex
	runners []*bbRunner
	made    int
	calls   []string // each request, such as "GET /pipelines-config/runners"
	odd     bbAnswer // for requests that start with odd.call, if that is set
}

type bbAnswer struct {
	call   string
	status int
	body   string
}

type bbRunner struct {
	id, name string
	labels   []string
}

func newBitbucket(t *testing.T, scope string) *bitbucket {
	b := &bitbucket{t: t, scope: scope}
	srv := httptest.NewServer(b)
	t.Cleanup(srv.Close)
	b.url = srv.URL
	return b
}

// add puts runners there as an earlier pool would have left them.
func (b *bitbucket) add(names ...string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, name := range names {
		b.made++
		b.runners = append(b.runners, &bbRunner{id: fmt.Sprint("u-", b.made), name: name, labels: []string{"self.hosted", "linux.shell"}})
	}
}

func (b *bitbucket) names() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	var names []string
	for _, r := range b.runners {
		names = append(names, r.name)
	}
	return strings.Join(names, " ")
}

// labels returns the labels of the runner that was made first.
func (b *bitbucket) labels() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return strings.Join(b.runners[0].labels, " ")
}

// oddly makes requests that start with call get an answer out of the
// ordinary, until call is empty.
func (b *bitbucket) oddly(call string, status int, body string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.odd = bbAnswer{call, status, body}
}

// said returns the requests so far, and forgets them.
func (b *bitbucket) said() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	calls := strings.Join(b.calls, ", ")
	b.calls = nil
	return calls
}

var (
	bbLabel    = regexp.MustCompile(`^[a-z0-9]+(\.[a-z0-9]+)*$`)
	bbReserved = regexp.MustCompile(`^(linux|macos|windows|bitbucket|atlassian)`)
	bbRunnerID = regexp.MustCompile(`^/pipelines-config/runners/%7B([^/%]+)%7D$`)
	bbPlatform = []string{"linux", "linux.shell", "linux.arm64", "macos", "windows"}
)

// bbLabels returns the labels a runner gets for the ones it was sent, or why
// Bitbucket refuses them.
func bbLabels(sent []string) (labels []string, refusal string) {
	labels = []string{"self.hosted"}
	platforms, custom := 0, 0
	for _, l := range sent {
		switch {
		case slices.Contains(labels, l):
			continue
		case slices.Contains(bbPlatform, l):
			platforms++
		case l == "":
			return nil, "Every custom label cannot be empty."
		case len(l) > 50:
			return nil, "Every custom label cannot be more than 50 characters."
		case !bbLabel.MatchString(l):
			return nil, "Every custom label must be named in the allowed pattern (lowercase alphanumeric characters and dots only)."
		case bbReserved.MatchString(l):
			return nil, "There are disallowed system labels."
		default:
			custom++
		}
		labels = append(labels, l)
	}
	switch {
	case platforms > 1:
		return nil, "Only one platform label must be provided."
	case custom > 10:
		return nil, "The number of custom labels cannot be more than 10."
	case platforms == 0:
		labels = append(labels, "linux")
	}
	return labels, ""
}

func (b *bitbucket) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	b.mu.Lock()
	defer b.mu.Unlock()
	answer := func(status int, body string, args ...any) {
		w.WriteHeader(status)
		fmt.Fprintf(w, body, args...)
	}
	refuse := func(why string) {
		answer(400, `{"key": "agent-service.request.bad-request", "message": %q, "arguments": {}}`, why)
	}
	// The path is taken as it was sent. A runner's ID must come in braces,
	// and the braces percent encoded.
	path, found := strings.CutPrefix(r.RequestURI, "/2.0/"+b.scope)
	path, query, _ := strings.Cut(path, "?")
	call := r.Method + " " + path
	b.calls = append(b.calls, call)
	b.asked.Add(1)
	if r.Header.Get("Authorization") != "Bearer s3cret" {
		answer(401, `{"type": "error", "error": {"message": "Token is invalid, expired, or not supported for this endpoint."}}`)
		return
	}
	// What a 429 from Bitbucket holds was not seen.
	if status := b.refuse.Swap(0); status != 0 {
		if b.after != "" {
			w.Header().Set("Retry-After", b.after)
		}
		answer(int(status), "")
		return
	}
	if b.odd.call != "" && strings.HasPrefix(call, b.odd.call) {
		answer(b.odd.status, "%s", b.odd.body)
		return
	}
	if (r.Method == "POST" || r.Method == "PUT") && r.Header.Get("Content-Type") != "application/json" {
		answer(415, `{"code": 415, "message": "HTTP 415 Unsupported Media Type"}`)
		return
	}
	var sent struct {
		Name   string
		Labels []string
	}
	json.NewDecoder(r.Body).Decode(&sent)
	show := func(r *bbRunner, more string) string {
		state := `"status": "ONLINE", "updated_on": "2026-12-11T17:23:00.994859Z", "cordoned": false`
		if b.busy.Load() {
			state += `, "step": {"uuid": "{s-s}", "type": "PIPELINE_STEP"}`
		}
		labels, _ := json.Marshal(r.labels)
		return fmt.Sprintf(`{"uuid": "{%s}", "name": %q, "labels": %s, "state": {%s}%s}`, r.id, r.name, labels, state, more)
	}
	id := bbRunnerID.FindStringSubmatch(path)
	at := -1
	if id != nil {
		at = slices.IndexFunc(b.runners, func(r *bbRunner) bool { return r.id == id[1] })
	}
	switch {
	case !found:
		answer(404, `{"type": "error", "error": {"message": "Resource not found"}}`)
	case call == "GET ":
		if _, repo, ok := strings.Cut(b.scope, "repositories/"); ok {
			answer(200, `{"uuid": "{r-r}", "full_name": %q, "workspace": {"uuid": "{w-w}"}}`, repo)
		} else {
			answer(200, `{"uuid": "{w-w}", "slug": "acme"}`)
		}
	case call == "GET /pipelines-config/runners":
		// Ten to a page unless more are asked for, and never more than 100.
		q := r.URL.Query()
		size, _ := strconv.Atoi(q.Get("pagelen"))
		if size < 1 {
			size = 10
		}
		page, _ := strconv.Atoi(q.Get("page"))
		from := min(max(page-1, 0)*min(size, 100), len(b.runners))
		var values []string
		for _, r := range b.runners[from:min(from+min(size, 100), len(b.runners))] {
			values = append(values, show(r, ""))
		}
		answer(200, `{"page": %d, "values": [%s], "size": %d, "pagelen": %d}`, max(page, 1), strings.Join(values, ", "), len(b.runners), len(values))
	case call == "POST /pipelines-config/runners":
		labels, refusal := bbLabels(sent.Labels)
		switch {
		case sent.Name == "":
			refuse("The name cannot be empty.")
		case len(sent.Name) > 50:
			refuse("The name cannot be more than 50 characters.")
		case refusal != "":
			refuse(refusal)
		default:
			b.made++
			n := fmt.Sprint(b.made)
			b.runners = append(b.runners, &bbRunner{id: "u-" + n, name: sent.Name, labels: labels})
			answer(200, "%s", show(b.runners[len(b.runners)-1], `, "oauth_client": {"id": "id-`+n+`", "secret": "sec-`+n+`"}`))
		}
	case id == nil || query != "":
		answer(404, `{"type": "error", "error": {"message": "Resource not found"}}`)
	case at < 0:
		answer(404, `{"key": "agent-service.runner.not-found", "message": "Runner with the uuid {%s} not found."}`, id[1])
	case r.Method == "GET":
		answer(200, "%s", show(b.runners[at], ""))
	case r.Method == "PUT":
		// The answer shows the runner as it was, or as it is. Both were seen.
		was := show(b.runners[at], "")
		if labels, refusal := bbLabels(sent.Labels); sent.Name == "" {
			refuse("Cannot build RepositoryRunner, some of required attributes are not set [name]")
		} else if refusal != "" {
			refuse(refusal)
		} else {
			b.runners[at].name, b.runners[at].labels = sent.Name, labels
			answer(200, "%s", was)
		}
	case r.Method == "DELETE":
		// Bitbucket deletes a runner in the middle of a step too.
		b.runners = slices.Delete(b.runners, at, at+1)
		w.WriteHeader(204)
	default:
		answer(405, "")
	}
}

// bbScript is bitbucket.sh for a scope of the fake, as a pool would run it.
func bbScript(t *testing.T, b *bitbucket) *script {
	if runtime.GOOS == "windows" {
		t.Skip("the scripts need bash")
	}
	return &script{path: "services/bitbucket.sh", env: []string{"SERVICE_URL=" + b.url, "SERVICE_TOKEN=s3cret", "SERVICE_SCOPE=" + b.scope, "TMPDIR=" + t.TempDir()}}
}

// A runner is made where the scope says, with labels Bitbucket takes, and its
// key carries the IDs its machine needs. The IDs are asked for once.
func TestBitbucketStart(t *testing.T) {
	b := newBitbucket(t, "repositories/acme/api")
	s, ctx := bbScript(t, b), t.Context()

	r, err := s.Start(ctx, "srv-a-linux-0-abc123", []string{"self-hosted", "Srv_A", "linux", "x64", "macos-15", "-my label-", "srv-a", "linux-big"})
	if err != nil || r.key != "u-1 id-1 sec-1 w-w r-r" {
		t.Errorf("start gave %q, %v", r.key, err)
	}
	if got, want := b.said(), "GET , GET /pipelines-config/runners, POST /pipelines-config/runners"; got != want {
		t.Errorf("the first start asked\n%s\nwant\n%s", got, want)
	}
	if got, want := b.labels(), "self.hosted linux.shell my.label srv.a x64"; b.names() != "srv-a-linux-0-abc123" || got != want {
		t.Errorf("the runner %s has the labels %s, want %s", b.names(), got, want)
	}
	if r, err := s.Start(ctx, "srv-a-linux-0-def456", nil); err != nil || r.key != "u-2 id-2 sec-2 w-w r-r" || b.said() != "POST /pipelines-config/runners" {
		t.Errorf("the next start gave %q, %v", r.key, err)
	}

	w := newBitbucket(t, "workspaces/acme")
	s = bbScript(t, w)
	if r, err := s.Start(ctx, "srv-a-linux-0-abc123", nil); err != nil || r.key != "u-1 id-1 sec-1 w-w" {
		t.Errorf("a workspace's start gave %q, %v", r.key, err)
	}
}

// What Bitbucket would refuse, or answer badly, fails with its reason, and
// never with a key that is not one.
func TestBitbucketStartFails(t *testing.T) {
	b := newBitbucket(t, "workspaces/acme")
	s, ctx := bbScript(t, b), t.Context()
	fails := func(what, want string, name string, labels ...string) {
		t.Helper()
		if r, err := s.Start(ctx, name, labels); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s gave %q, %v, want an error with %q", what, r.key, err, want)
		}
	}
	fails("eleven labels", "ten labels of your own", "srv-a-linux-0-abc123", "1", "2", "3", "4", "5", "6", "7", "8", "9", "10", "11")
	fails("a long name", "Bitbucket answered 400. The name cannot be more than 50 characters.", strings.Repeat("n", 44)+"-abc123")
	fails("a long label", "Every custom label cannot be more than 50 characters.", "srv-a-linux-0-abc123", strings.Repeat("l", 51))
	if b.names() != "" {
		t.Errorf("runners were made all the same, %s", b.names())
	}

	b.oddly("POST", 200, `{"type": "pipeline_runner"}`)
	fails("an answer without a key", "exit status", "srv-a-linux-1-abc123")
	for _, body := range []string{`<html>Sign in</html>`, `{}`} {
		b.oddly("GET", 200, body)
		fails("a scope without an ID", "exit status", "srv-a-linux-2-abc123")
	}
	b.oddly("GET", 403, `{"type": "error", "error": {"message": "Your credentials lack one or more required privilege scopes.", "detail": {"required": ["read:workspace:bitbucket"], "granted": []}}}`)
	fails("a token without a scope", "Bitbucket answered 403. Your credentials lack one or more required privilege scopes. The token needs read:workspace:bitbucket.", "srv-a-linux-3-abc123")

	for _, scope := range []string{"workspaces/", "workspaces/a/b", "repositories/acme", "repositories/a/b/c", "teams/acme", "workspaces/a b"} {
		s.env[2] = "SERVICE_SCOPE=" + scope
		b.said()
		if _, err := s.Check(ctx); err == nil || !strings.Contains(err.Error(), "SERVICE_SCOPE must be") || b.said() != "" {
			t.Errorf("the scope %q gave %v", scope, err)
		}
	}
}

// A slot's first start since its pool began deletes the runners of its own
// name, wherever they are in the list, and no others.
func TestBitbucketSweeps(t *testing.T) {
	b := newBitbucket(t, "workspaces/acme")
	s, ctx := bbScript(t, b), t.Context()
	for n := range 100 {
		b.add(fmt.Sprint("other-", n))
	}
	// The pool linux-0 has a slot 1, whose runners start like this slot's.
	b.add("srv-a-linux-0-old111", "srv-a-linux-1-abc123", "srv-a-linux-00-abc123", "srv-a-linux-0-old222", "srv-b-linux-0-abc123", "srv-a-linux-0", "srv-a-linux-0-1-abc123")
	if _, err := s.Start(ctx, "srv-a-linux-0-new333", nil); err != nil {
		t.Fatal(err)
	}
	if got, want := strings.Join(strings.Fields(b.names())[100:], " "), "srv-a-linux-1-abc123 srv-a-linux-00-abc123 srv-b-linux-0-abc123 srv-a-linux-0 srv-a-linux-0-1-abc123 srv-a-linux-0-new333"; got != want {
		t.Errorf("after the first start there are\n%s\nwant\n%s", got, want)
	}

	// A leftover that cannot be deleted is no reason to make one more.
	b.add("srv-a-linux-2-old111")
	b.oddly("DELETE", 500, "")
	if r, err := s.Start(ctx, "srv-a-linux-2-new333", nil); err == nil || strings.Contains(b.names(), "srv-a-linux-2-new333") {
		t.Errorf("start gave %q, %v with a leftover it could not delete", r.key, err)
	}
	b.oddly("", 0, "")
	if _, err := s.Start(ctx, "srv-a-linux-2-new444", nil); err != nil || strings.Contains(b.names(), "old111") {
		t.Errorf("the next start gave %v and left %s", err, b.names())
	}

	// It reads ten pages at most, so a leftover past 1,000 runners stays.
	b = newBitbucket(t, "workspaces/acme")
	s = bbScript(t, b)
	for n := range 1200 {
		b.add(fmt.Sprint("other-", n))
	}
	b.add("srv-a-linux-0-old111")
	if _, err := s.Start(ctx, "srv-a-linux-0-new333", nil); err != nil || !strings.Contains(b.names(), "old111") {
		t.Errorf("start gave %v with 1,200 runners", err)
	}
	if got := strings.Count(b.said(), "GET /pipelines-config/runners"); got != 10 {
		t.Errorf("start read %d pages of runners, want 10", got)
	}
}

// Stop holds steps off before it asks, deletes only a runner that says it is
// idle, and takes one that is gone as stopped.
func TestBitbucketStop(t *testing.T) {
	b := newBitbucket(t, "workspaces/acme")
	s, ctx := bbScript(t, b), t.Context()
	start := func() runner {
		t.Helper()
		r, err := s.Start(ctx, "srv-a-linux-0-abc123", []string{"x64"})
		if err != nil {
			t.Fatal(err)
		}
		b.said()
		return r
	}
	const one = "/pipelines-config/runners/%7Bu-"

	r := start()
	if err := s.Stop(ctx, r); err != nil || b.names() != "" {
		t.Errorf("stopping an idle runner gave %v and left %q", err, b.names())
	}
	if got, want := b.said(), "PUT "+one+"1%7D, GET "+one+"1%7D, DELETE "+one+"1%7D"; got != want {
		t.Errorf("stop asked\n%s\nwant\n%s", got, want)
	}
	if err := s.Stop(ctx, r); err != nil {
		t.Errorf("stopping a runner that is gone gave %v", err)
	}

	r = start()
	b.busy.Store(true)
	if err := s.Stop(ctx, r); err == nil || !strings.Contains(err.Error(), "the runner is busy") || b.names() == "" {
		t.Errorf("stopping a busy runner gave %v and left %q", err, b.names())
	}
	if got := b.labels(); got != "self.hosted linux.shell" {
		t.Errorf("steps were not held off, as the runner has the labels %s", got)
	}
	b.busy.Store(false)
	for _, body := range []string{`<html>Sign in</html>`, `{}`, `{"state": {}}`, `{"state": {"status": "ONLINE", "step": null}}`} {
		b.oddly("GET", 200, body)
		if err := s.Stop(ctx, r); err == nil || b.names() == "" {
			t.Errorf("stop gave %v and left %q when Bitbucket said %s", err, b.names(), body)
		}
	}
	b.oddly("DELETE", 500, "")
	if err := s.Stop(ctx, r); err == nil {
		t.Error("stop took a delete that failed as done")
	}
	b.oddly("", 0, "")

	// Its machine is gone, so there is nothing to ask.
	b.busy.Store(true)
	r.gone = true
	b.said()
	if err := s.Stop(ctx, r); err != nil || b.names() != "" || b.said() != "DELETE "+one+"2%7D" {
		t.Errorf("stopping a runner whose machine is gone gave %v and left %q", err, b.names())
	}
	if err := s.Stop(ctx, r); err != nil {
		t.Errorf("stopping it again gave %v", err)
	}
}

// Check proves that runners can be made and deleted, and leaves none.
func TestBitbucketCheck(t *testing.T) {
	b := newBitbucket(t, "repositories/acme/api")
	s, ctx := bbScript(t, b), t.Context()
	if found, err := s.Check(ctx); err != nil || found != "Bitbucket lets us manage runners for repositories/acme/api." || b.names() != "" {
		t.Errorf("check gave %q, %v and left %q", found, err, b.names())
	}
	if got, want := b.said(), "GET , POST /pipelines-config/runners, DELETE /pipelines-config/runners/%7Bu-1%7D"; got != want {
		t.Errorf("check asked\n%s\nwant\n%s", got, want)
	}
	b.oddly("DELETE", 500, "")
	if _, err := s.Check(ctx); err == nil {
		t.Error("check passed though its runner could not be deleted")
	}
}
