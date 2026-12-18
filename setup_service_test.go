package main

import (
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
)

// A fakeForge answers the few calls that setup and left make of GitLab or
// Forgejo, each by its method and path, and notes what it was asked.
type fakeForge struct {
	mu      sync.Mutex
	answers map[string]string // "GET /path" to "status body"
	asked   []string
}

func newForge(t *testing.T, answers map[string]string) (*fakeForge, string) {
	f := &fakeForge{answers: answers}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		call := r.Method + " " + r.URL.EscapedPath()
		if r.URL.RawQuery != "" {
			call += "?" + r.URL.RawQuery
		}
		f.mu.Lock()
		f.asked = append(f.asked, call)
		f.mu.Unlock()
		if a := r.Header.Get("PRIVATE-TOKEN") + r.Header.Get("Authorization"); a != "s3cret" && a != "token s3cret" {
			http.Error(w, `{"message": "401 Unauthorized"}`, http.StatusUnauthorized)
			return
		}
		answer, ok := answers[call]
		if !ok {
			http.Error(w, `{"message": "404 Not Found"}`, http.StatusNotFound)
			return
		}
		status, body, _ := strings.Cut(answer, " ")
		var code int
		for _, c := range status {
			code = code*10 + int(c-'0')
		}
		w.WriteHeader(code)
		io.WriteString(w, body)
	}))
	t.Cleanup(srv.Close)
	return f, srv.URL
}

// calls gives what the forge was asked, in order.
func (f *fakeForge) calls() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.asked)
}

// setupScript runs a script's setup as testpilot setup does, and returns
// what it printed for host.env and what it said to the person.
func setupScript(t *testing.T, path, target string, env ...string) (lines []string, said string, err error) {
	cmd := command(t.Context(), path, "setup", target)
	cmd.Env = append(os.Environ(), env...)
	var stderr strings.Builder
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	return strings.Fields(string(out)), stderr.String(), err
}

// Each service script connects a host as testpilot setup does for GitHub. It
// proves the token by making and deleting a runner, prints the settings for
// host.env, and says in one sentence what is wrong when something is.
func TestServiceSetup(t *testing.T) {
	gitlab := map[string]string{
		"GET /api/v4/personal_access_tokens/self": `200 {"scopes": ["create_runner", "manage_runner", "read_api"]}`,
		"GET /api/v4/groups/7":                    `200 {"id": 7}`,
		"POST /api/v4/user/runners":               `201 {"id": 5, "token": "glrt-x"}`,
		"DELETE /api/v4/runners/5":                `204 `,
	}
	g, gurl := newForge(t, gitlab)
	lines, said, err := setupScript(t, serviceScript(t, "gitlab"), "groups/7", "SERVICE_URL="+gurl, "SERVICE_TOKEN=s3cret")
	want := []string{"SERVICE_URL=" + gurl, "SERVICE_TOKEN=s3cret", "SERVICE_SCOPE=groups/7"}
	if err != nil || strings.Join(lines, " ") != strings.Join(want, " ") || !strings.Contains(said, "manage runners for groups/7") || !strings.Contains(strings.Join(g.calls(), ","), "DELETE /api/v4/runners/5") {
		t.Errorf("GitLab's setup printed %v and said %q, %v, after %v", lines, said, err, g.calls())
	}
	// A token that may not read jobs is taken, with a word of what it costs.
	g, gurl = newForge(t, map[string]string{
		"GET /api/v4/personal_access_tokens/self": `200 {"scopes": ["create_runner", "manage_runner"]}`,
		"GET /api/v4/groups/7":                    `200 {"id": 7}`,
		"POST /api/v4/user/runners":               `201 {"id": 5, "token": "glrt-x"}`,
		"DELETE /api/v4/runners/5":                `204 `,
	})
	if _, said, err := setupScript(t, serviceScript(t, "gitlab"), "groups/7", "SERVICE_URL="+gurl, "SERVICE_TOKEN=s3cret"); err != nil ||
		!strings.Contains(said, "Without the scope read_api, a job shows no result, KEEP_FAILED keeps no machine, and every job counts as one of an unprotected branch for its cache.") {
		t.Errorf("GitLab's setup with no read_api said %q, %v, after %v", said, err, g.calls())
	}
	for _, c := range []struct{ change, target, token, says string }{
		{"", "groups/7", "wrong", "refused the token"},
		{"GET /api/v4/personal_access_tokens/self=200 {\"scopes\": [\"read_api\"]}", "groups/7", "s3cret", "needs the scope create_runner"},
		{"", "groups/8", "s3cret", "shows this token no groups/8"},
		{"POST /api/v4/user/runners=403 {\"message\": \"403 Forbidden\"}", "groups/7", "s3cret", "must be an owner of groups/7"},
	} {
		answers := map[string]string{}
		for k, v := range gitlab {
			answers[k] = v
		}
		if k, v, ok := strings.Cut(c.change, "="); ok {
			answers[k] = v
		}
		_, url := newForge(t, answers)
		lines, said, err := setupScript(t, serviceScript(t, "gitlab"), c.target, "SERVICE_URL="+url, "SERVICE_TOKEN="+c.token)
		if err == nil || len(lines) != 0 || !strings.Contains(said, c.says) || strings.Count(strings.TrimSpace(said), "\n") != 0 {
			t.Errorf("GitLab with %q printed %v and said %q, %v, want one line with %q", c.change, lines, said, err, c.says)
		}
	}

	forgejo := map[string]string{
		"GET /api/v1/user":                           `200 {"login": "me"}`,
		"GET /api/v1/orgs/acme/actions/runners":      `200 []`,
		"POST /api/v1/orgs/acme/actions/runners":     `201 {"id": 3, "uuid": "u", "token": "t"}`,
		"DELETE /api/v1/orgs/acme/actions/runners/3": `204 `,
	}
	f, furl := newForge(t, forgejo)
	lines, said, err = setupScript(t, serviceScript(t, "forgejo"), "orgs/acme", "SERVICE_URL="+furl, "SERVICE_TOKEN=s3cret")
	want = []string{"SERVICE_URL=" + furl, "SERVICE_TOKEN=s3cret", "SERVICE_SCOPE=orgs/acme"}
	if err != nil || strings.Join(lines, " ") != strings.Join(want, " ") || !strings.Contains(said, "read:repository") || !strings.Contains(strings.Join(f.calls(), ","), "DELETE /api/v1/orgs/acme/actions/runners/3") {
		t.Errorf("Forgejo's setup printed %v and said %q, %v, after %v", lines, said, err, f.calls())
	}
	for target, says := range map[string]string{"orgs/other": "no runners for orgs/other", "people/x": "takes orgs/NAME"} {
		if _, said, err := setupScript(t, serviceScript(t, "forgejo"), target, "SERVICE_URL="+furl, "SERVICE_TOKEN=s3cret"); err == nil || !strings.Contains(said, says) {
			t.Errorf("Forgejo's setup of %s said %q, %v", target, said, err)
		}
	}
	if _, said, err := setupScript(t, serviceScript(t, "forgejo"), "orgs/acme", "SERVICE_URL="+furl, "SERVICE_TOKEN=wrong"); err == nil || !strings.Contains(said, "refused the token") {
		t.Errorf("Forgejo's setup with a wrong token said %q, %v", said, err)
	}

	b := newBitbucket(t, "workspaces/acme")
	lines, said, err = setupScript(t, serviceScript(t, "bitbucket"), "workspaces/acme", "SERVICE_URL="+b.url+"/", "SERVICE_TOKEN=s3cret", "TMPDIR="+t.TempDir())
	if err != nil || strings.Join(lines, " ") != "SERVICE_TOKEN=s3cret SERVICE_SCOPE=workspaces/acme" || b.names() != "" {
		t.Errorf("Bitbucket's setup printed %v and said %q, %v, leaving runners %q", lines, said, err, b.names())
	}
	if _, said, err := setupScript(t, serviceScript(t, "bitbucket"), "workspaces/acme", "SERVICE_URL="+b.url+"/", "SERVICE_TOKEN=wrong"); err == nil || !strings.Contains(said, "refused the token") {
		t.Errorf("Bitbucket's setup with a wrong token said %q, %v", said, err)
	}
}

// Without SERVICE_TOKEN, setup asks for the token on the terminal.
func TestServiceSetupAsks(t *testing.T) {
	_, url := newForge(t, map[string]string{
		"GET /api/v1/user":                                `200 {"login": "me"}`,
		"GET /api/v1/repos/acme/api/actions/runners":      `200 []`,
		"POST /api/v1/repos/acme/api/actions/runners":     `201 {"id": 3}`,
		"DELETE /api/v1/repos/acme/api/actions/runners/3": `204 `,
	})
	cmd := command(t.Context(), serviceScript(t, "forgejo"), "setup", "repos/acme/api")
	cmd.Env = append(os.Environ(), "SERVICE_URL="+url, "SERVICE_TOKEN=")
	cmd.Stdin = strings.NewReader("s3cret\n")
	var stderr strings.Builder
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil || !strings.Contains(string(out), "SERVICE_TOKEN=s3cret\n") || !strings.Contains(stderr.String(), "Paste a Forgejo access token") {
		t.Errorf("it printed %q and said %q, %v", out, stderr.String(), err)
	}
}

// left names the runners that this host's pools left at GitLab and Forgejo,
// twenty at most, and none of another host's.
func TestServiceLeft(t *testing.T) {
	var runners, forgejo []string
	for i := range 23 {
		runners = append(runners, `{"id": 1, "description": "srv-a.linux-`+string(rune('0'+i%10))+`-abc`+string(rune('a'+i))+`"}`)
		forgejo = append(forgejo, `{"id": 1, "name": "srv-a.linux-0-abc`+string(rune('a'+i))+`"}`)
	}
	others := `{"id": 2, "description": "srv-b.linux-0-abc"}, {"id": 3, "description": "srv-a.mine"}, {"id": 4}`
	_, gurl := newForge(t, map[string]string{
		"GET /api/v4/groups/7/runners?type=group_type&per_page=100&page=1": `200 [` + strings.Join(runners, ",") + `,` + others + `]`,
	})
	s := &script{path: serviceScript(t, "gitlab"), env: []string{"SERVICE_URL=" + gurl, "SERVICE_TOKEN=s3cret", "SERVICE_SCOPE=groups/7"}}
	said := s.left(t.Context(), "srv-a")
	if !strings.Contains(said, "GitLab still lists") || !strings.Contains(said, "srv-a.linux-0-abca\n") || !strings.HasSuffix(said, "and 3 more") || strings.Contains(said, "srv-b") || strings.Contains(said, "srv-a.mine") {
		t.Errorf("GitLab's left said\n%s", said)
	}
	_, furl := newForge(t, map[string]string{
		"GET /api/v1/orgs/acme/actions/runners?limit=50&page=1": `200 [` + strings.Join(forgejo, ",") + `, {"name": "srv-b.linux-0-x"}]`,
	})
	s = &script{path: serviceScript(t, "forgejo"), env: []string{"SERVICE_URL=" + furl, "SERVICE_TOKEN=s3cret", "SERVICE_SCOPE=orgs/acme"}}
	said = s.left(t.Context(), "srv-a")
	if !strings.Contains(said, "Forgejo still lists") || !strings.HasSuffix(said, "and 3 more") || strings.Contains(said, "srv-b") {
		t.Errorf("Forgejo's left said\n%s", said)
	}
	s.env[1] = "SERVICE_TOKEN=wrong"
	if said := s.left(t.Context(), "srv-a"); said != "" {
		t.Errorf("with a wrong token left said %q", said)
	}
}

// A token that may make a runner and not delete it leaves none at GitLab
// after check or setup, as the runner is then deleted by its own token, and
// the person is told what the token lacks. A runner that cannot be deleted
// either way, at GitLab or Bitbucket, is named, with where to delete it.
func TestCheckLeavesNoRunner(t *testing.T) {
	gitlab := map[string]string{
		"GET /api/v4/personal_access_tokens/self": `200 {"scopes": ["create_runner", "manage_runner", "read_api"]}`,
		"GET /api/v4/groups/7":                    `200 {"id": 7}`,
		"POST /api/v4/user/runners":               `201 {"id": 5, "token": "glrt-x"}`,
		"DELETE /api/v4/runners/5":                `403 {"message": "403 Forbidden"}`,
		"DELETE /api/v4/runners":                  `204 `,
	}
	g, url := newForge(t, gitlab)
	s := &script{path: serviceScript(t, "gitlab"), env: []string{"SERVICE_URL=" + url, "SERVICE_TOKEN=s3cret", "SERVICE_SCOPE=groups/7"}}
	if _, err := s.Check(t.Context()); err == nil || !strings.Contains(err.Error(), "needs the scope manage_runner") || !slices.Contains(g.calls(), "DELETE /api/v4/runners") {
		t.Errorf("check gave %v, after %v", err, g.calls())
	}
	if lines, said, err := setupScript(t, s.path, "groups/7", "SERVICE_URL="+url, "SERVICE_TOKEN=s3cret"); err == nil || len(lines) != 0 || !strings.Contains(said, "needs the scope manage_runner") || strings.Count(strings.TrimSpace(said), "\n") != 0 {
		t.Errorf("setup printed %v and said %q, %v", lines, said, err)
	}
	delete(gitlab, "DELETE /api/v4/runners")
	_, url = newForge(t, gitlab)
	s.env[0] = "SERVICE_URL=" + url
	if _, err := s.Check(t.Context()); err == nil || !strings.Contains(err.Error(), "delete the runner 5 that it made") {
		t.Errorf("check of a runner that stays gave %v", err)
	}

	b := newBitbucket(t, "workspaces/acme")
	b.oddly("DELETE", 403, `{"type": "error", "error": {"message": "Forbidden"}}`)
	s = bbScript(t, b)
	if _, err := s.Check(t.Context()); err == nil || !strings.Contains(err.Error(), "delete it under Runners, in the Pipelines settings of workspaces/acme") {
		t.Errorf("Bitbucket's check gave %v", err)
	}
}

// A GitLab under a path of its host takes the scope manage_runner for
// nothing, as a real one of GitLab 19.7 answered 403 to a runner deleted by
// it. So setup asks for the scope api there, before it makes a runner that
// it could not delete, and passes with it.
func TestGitLabUnderAPathNeedsApi(t *testing.T) {
	answers := map[string]string{
		"GET /gitlab/api/v4/personal_access_tokens/self": `200 {"scopes": ["create_runner", "manage_runner", "read_api"]}`,
		"GET /gitlab/api/v4/groups/7":                    `200 {"id": 7}`,
		"POST /gitlab/api/v4/user/runners":               `201 {"id": 5, "token": "glrt-x"}`,
		"DELETE /gitlab/api/v4/runners/5":                `204 `,
	}
	g, url := newForge(t, answers)
	lines, said, err := setupScript(t, serviceScript(t, "gitlab"), "groups/7", "SERVICE_URL="+url+"/gitlab/", "SERVICE_TOKEN=s3cret")
	if want := "A GitLab under a path of its host, as " + url + "/gitlab is, takes the scope manage_runner for nothing, so the token needs the scope api there, and has create_runner manage_runner read_api."; err == nil || len(lines) != 0 || strings.TrimSpace(said) != want {
		t.Errorf("without api it printed %v and said %q, %v", lines, said, err)
	}
	if asked := strings.Join(g.calls(), ","); strings.Contains(asked, "POST") {
		t.Errorf("a runner was made that could not be deleted: %s", asked)
	}
	with := maps.Clone(answers)
	with["GET /gitlab/api/v4/personal_access_tokens/self"] = `200 {"scopes": ["api"]}`
	g, url = newForge(t, with)
	lines, said, err = setupScript(t, serviceScript(t, "gitlab"), "groups/7", "SERVICE_URL="+url+"/gitlab", "SERVICE_TOKEN=s3cret")
	if err != nil || strings.Join(lines, " ") != "SERVICE_URL="+url+"/gitlab SERVICE_TOKEN=s3cret SERVICE_SCOPE=groups/7" || !strings.Contains(strings.Join(g.calls(), ","), "DELETE /gitlab/api/v4/runners/5") {
		t.Errorf("with api it printed %v and said %q, %v", lines, said, err)
	}
}
