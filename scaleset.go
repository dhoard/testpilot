package main

import (
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

// A scaleSet is a runner scale set, which is GitHub's other way to hand out
// jobs, and the one its own Actions Runner Controller uses. It has a name and
// the pool's labels, and its runners are made through it. The pool keeps one
// session open to it, over which GitHub offers jobs and says which started
// and ended, and on which runners, so that nothing is looked up for a job.
//
// GitHub publishes the protocol as a Go client, at
// https://github.com/actions/scaleset, and this speaks it the same way.
type scaleSet struct {
	gh     *GitHub
	name   string        // which names the host and the pool, so that no other pool has it
	labels []string      // what jobs ask for
	marks  []string      // the host's and the pool's names, which are among them
	file   string        // keeps the session's ID, so that a pool that was killed can close it
	made   string        // says that the pool made the scale set, so that it is deleted once the setting is off
	pause  time.Duration // after a session fails, and twice as long each time in a row

	limit   limit // of the Actions service, which has the scale sets
	auth    sync.Mutex
	address string    // of the Actions service
	token   string    // for it
	expires time.Time // when the token runs out

	mu      sync.Mutex
	id      int               // GitHub's number for the scale set
	runners map[string]*heard // what GitHub said of each runner's job
}

// newScaleSet returns the scale set of a pool.
func newScaleSet(g *GitHub, cfg config) *scaleSet {
	s := &scaleSet{gh: g, name: mark + cfg.Host + "." + cfg.Pool, labels: cfg.Labels, marks: []string{cfg.Host, cfg.Pool}, pause: 10 * time.Second, runners: map[string]*heard{}}
	if cfg.LogDir != "" {
		s.file = filepath.Join(cfg.LogDir, cfg.Pool+".session")
		s.made = filepath.Join(cfg.LogDir, cfg.Pool+".scale-set")
	}
	return s
}

// Tidy deletes the scale set that the pool made while GITHUB_SCALE_SET was
// on, as no remove does that on a Mac or Windows, nor for a pool that is
// still set up. Only one of the pool's exact name and marks goes.
func (g *GitHub) Tidy(ctx context.Context) {
	s := g.left
	if s == nil {
		return
	}
	switch err := s.drop(ctx); {
	case err == nil:
		slog.Info("deleted the runner scale set, as GITHUB_SCALE_SET is off", "scale_set", s.name)
	case errors.Is(err, errOthers):
	default:
		slog.Warn("could not delete the runner scale set, which the next start tries again", "scale_set", s.name, "err", err)
		return
	}
	os.Remove(s.made)
}

// A session is where GitHub sends a scale set's news. A scale set has one,
// and GitHub opens no second while it lasts.
type session struct {
	ID    string `json:"sessionId"`
	URL   string `json:"messageQueueUrl"`
	Token string `json:"messageQueueAccessToken"`
	last  int    // the last message that was dealt with
}

// A message is the news of some jobs, which come as JSON in its body.
type message struct {
	ID   int    `json:"messageId"`
	Type string `json:"messageType"`
	Body string `json:"body"`
}

// A jobMessage says that a job is on offer, or that it started on a runner
// or ended there.
type jobMessage struct {
	Type             string    `json:"messageType"`
	RunnerRequestID  int64     `json:"runnerRequestId"`
	RunnerName       string    `json:"runnerName"`
	Result           string    `json:"result"`
	OwnerName        string    `json:"ownerName"`
	RepositoryName   string    `json:"repositoryName"`
	JobDisplayName   string    `json:"jobDisplayName"`
	WorkflowRunID    int64     `json:"workflowRunId"`
	EventName        string    `json:"eventName"`
	QueueTime        time.Time `json:"queueTime"`
	RunnerAssignTime time.Time `json:"runnerAssignTime"`
}

// A heard is the last thing GitHub said of the job a runner took.
type heard struct {
	jobMessage
	over chan struct{} // closed when the job has ended
	kept bool          // whether GitHub would not remove the runner
}

// site is GitHub's web address, which is the API's without its api part.
func (g *GitHub) site() string {
	u, err := url.Parse(g.API)
	if err != nil {
		return g.API
	}
	if host, ok := strings.CutPrefix(u.Host, "api."); ok && u.Path == "" {
		u.Host = host
	}
	u.Path = ""
	return u.String()
}

// signIn returns the address of the Actions service and a token for it. The
// token comes in exchange for one that could register a runner, and says for
// itself when it runs out.
func (s *scaleSet) signIn(ctx context.Context) (address, token string, err error) {
	s.auth.Lock()
	defer s.auth.Unlock()
	if time.Until(s.expires) > time.Minute {
		return s.address, s.token, nil
	}
	g := s.gh
	var reg struct {
		Token string `json:"token"`
	}
	if _, err := g.call(ctx, "POST", g.runnersPath()+"/registration-token", nil, &reg); err != nil {
		return "", "", err
	}
	var out struct {
		URL   string `json:"url"`
		Token string `json:"token"`
	}
	body := map[string]string{"url": g.site() + "/" + g.Target, "runner_event": "register"}
	// GitHub can take a moment to know a token it has just made.
	for try := 1; ; try++ {
		status, err := g.do(ctx, "POST", "/actions/runner-registration", "RemoteAuth "+reg.Token, body, &out)
		if err == nil {
			break
		}
		if status != http.StatusUnauthorized && status != http.StatusForbidden || try == 4 || errors.As(err, &resting{}) {
			return "", "", err
		}
		select {
		case <-ctx.Done():
			return "", "", err
		case <-time.After(time.Second):
		}
	}
	expires, err := expiry(out.Token)
	if err != nil || out.URL == "" {
		return "", "", errors.New("GitHub gave no address or token for its Actions service")
	}
	s.address, s.token, s.expires = out.URL, out.Token, expires
	return s.address, s.token, nil
}

// expiry reads when a token runs out, from the claims in its middle part.
func expiry(token string) (time.Time, error) {
	var claims struct {
		Exp float64 `json:"exp"`
	}
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return time.Time{}, errors.New("not a signed token")
	}
	b, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err == nil {
		err = json.Unmarshal(b, &claims)
	}
	if err == nil && claims.Exp == 0 {
		err = errors.New("the token does not say when it runs out")
	}
	return time.Unix(int64(claims.Exp), 0), err
}

// prepare makes a call to the Actions service ready. One made with no token
// carries the one from signIn.
func (s *scaleSet) prepare(ctx context.Context, method, path string, query url.Values, token string, body any) (*http.Request, error) {
	address, admin, err := s.signIn(ctx)
	if err != nil {
		return nil, err
	}
	u, err := url.Parse(address)
	if err != nil {
		return nil, err
	}
	q := url.Values{"api-version": {"6.0-preview"}}
	maps.Copy(q, query)
	u = u.JoinPath("_apis", path)
	u.RawQuery = q.Encode()
	return request(ctx, method, u.String(), "Bearer "+cmp.Or(token, admin), body)
}

// ask calls the Actions service.
func (s *scaleSet) ask(ctx context.Context, method, path string, query url.Values, body, out any) (int, error) {
	req, err := s.prepare(ctx, method, path, query, "", body)
	if err != nil {
		return 0, err
	}
	status, err := send(s.gh.HTTP, &s.limit, req, out)
	if status == http.StatusUnauthorized {
		// The token is no good before its time, so the next call signs in.
		s.auth.Lock()
		s.expires = time.Time{}
		s.auth.Unlock()
	}
	return status, err
}

const scaleSets = "runtime/runnerscalesets"

// A label of a scale set, as GitHub writes it.
type label struct {
	Name string `json:"name"`
	Type string `json:"type"`
}

// errOthers is in the fault of a scale set that another program made.
var errOthers = errors.New("made by another program")

// find returns GitHub's number for the scale set and the labels it has, or 0
// if the runner group has none of its name. A set of its name is the pool's
// only if it has the host's and the pool's names as labels, as the pool
// gives its own, so that one that another program made, such as the Actions
// Runner Controller with only its name as a label, is never changed or
// deleted. GitHub's own mark cannot tell them apart. It lists every set as
// ephemeral, as was seen on GitHub on December 13, 2026, on sets made with
// disableUpdate alone.
func (s *scaleSet) find(ctx context.Context) (int, []label, error) {
	id, has, err := s.lookup(ctx, s.name)
	if err != nil || id == 0 {
		return 0, nil, err
	}
	for _, m := range s.marks {
		if !slices.Contains(names(has), strings.ToLower(m)) {
			return 0, nil, fmt.Errorf("the runner scale set %s was %w, so this pool leaves it alone. Give the pool another name", s.name, errOthers)
		}
	}
	return id, has, nil
}

// lookup returns GitHub's number for the scale set of a name and the labels
// it has, or 0 if the runner group has none. GitHub may give others whose
// names are like it, which are passed over.
func (s *scaleSet) lookup(ctx context.Context, name string) (int, []label, error) {
	var out struct {
		Value []struct {
			ID     int     `json:"id"`
			Name   string  `json:"name"`
			Labels []label `json:"labels"`
		} `json:"value"`
	}
	q := url.Values{"runnerGroupId": {strconv.Itoa(s.gh.GroupID)}, "name": {name}}
	if _, err := s.ask(ctx, "GET", scaleSets, q, nil, &out); err != nil {
		return 0, nil, err
	}
	for _, v := range out.Value {
		if v.Name == name {
			return v.ID, v.Labels, nil
		}
	}
	return 0, nil, nil
}

// names returns the names of some labels in order, whatever their case.
func names(labels []label) []string {
	var found []string
	for _, l := range labels {
		found = append(found, strings.ToLower(l.Name))
	}
	slices.Sort(found)
	return found
}

// ensure finds the scale set, or makes it. One whose labels are not the
// pool's is made anew, as GitHub goes by the labels a scale set was made
// with. The listener and the slots all ask, and only again makes it look
// once more.
func (s *scaleSet) ensure(ctx context.Context, again bool) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.id != 0 && !again {
		return s.id, nil
	}
	id, has, err := s.find(ctx)
	if err != nil {
		return 0, err
	}
	if id != 0 && !slices.Equal(names(has), names(labelsOf(slices.Concat(s.labels, []string{s.name})))) {
		slog.Info("making the runner scale set anew, for the pool's labels", "scale_set", s.name, "had", names(has))
		if err := s.deleteSet(ctx, id); err != nil {
			return 0, err
		}
		id = 0
	}
	if id == 0 {
		if id, err = s.makeSet(ctx, s.name, s.labels...); err != nil {
			return 0, err
		}
		slog.Info("the runner scale set on GitHub is ready", "scale_set", s.name, "runner_group", s.gh.GroupID)
	}
	if s.made != "" && s.id != id {
		if err := os.WriteFile(s.made, []byte(s.name+"\n"), 0o600); err != nil {
			slog.Warn("cannot note the scale set, so it stays on GitHub if the setting is turned off", "err", err)
		}
	}
	s.id = id
	return id, nil
}

// labelsOf gives labels as GitHub writes them.
func labelsOf(names []string) []label {
	var ls []label
	for _, l := range names {
		ls = append(ls, label{l, "System"})
	}
	return ls
}

// makeSet makes a scale set with some labels, and its name as one more. A
// job then reaches it by either, as GitHub gives a set the jobs whose labels
// are all among those it was made with. Its runners keep the version their
// image has. GitHub Enterprise Server keeps only the name, unless a feature
// flag is on, and a set without the others is deleted at once, as the pool
// would take it for another program's.
func (s *scaleSet) makeSet(ctx context.Context, name string, labels ...string) (int, error) {
	labels = slices.Concat(labels, []string{name})
	var out struct {
		ID     int     `json:"id"`
		Labels []label `json:"labels"`
	}
	body := map[string]any{
		"name":          name,
		"runnerGroupId": s.gh.GroupID,
		"labels":        labelsOf(labels),
		"RunnerSetting": map[string]bool{"disableUpdate": true},
	}
	if _, err := s.ask(ctx, "POST", scaleSets, nil, body, &out); err != nil {
		return 0, err
	}
	if out.ID == 0 {
		return 0, errors.New("GitHub gave the scale set no number")
	}
	if !slices.Equal(names(out.Labels), names(labelsOf(labels))) {
		err := fmt.Errorf("GitHub kept only the labels %s of the runner scale set %s, so it is deleted. GitHub Enterprise Server keeps the others only with the feature flag DistributedTask.AllowRunnerScaleSetCustomLabels",
			strings.Join(names(out.Labels), ", "), name)
		gone, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		return 0, errors.Join(err, s.deleteSet(gone, out.ID))
	}
	return out.ID, nil
}

// deleteSet deletes a scale set by its number. One that is gone already is not
// an error.
func (s *scaleSet) deleteSet(ctx context.Context, id int) error {
	status, err := s.ask(ctx, "DELETE", fmt.Sprintf("%s/%d", scaleSets, id), nil, nil, nil)
	if status == http.StatusNotFound {
		return nil
	}
	return err
}

// drop deletes the scale set, if a pool made it, and a trial that a check
// left. Jobs that wait for it no longer have anywhere to go, so a pool never
// does this to its own.
func (s *scaleSet) drop(ctx context.Context) error {
	id, _, err := s.find(ctx)
	if err == nil && id != 0 {
		err = s.deleteSet(ctx, id)
	}
	if err == nil {
		err = s.dropTrial(ctx)
	}
	return err
}

// trial names the scale set that check makes and deletes, and a label beside
// its name that no job asks for. GitHub must keep that, as it must keep the
// pool's labels.
func (s *scaleSet) trial() (name, extra string) {
	return s.name + ".check", s.name + ".check.label"
}

// dropTrial deletes a trial that a check left, as when it was cut off. One of
// the trial's name with any other label is another program's, and stays.
func (s *scaleSet) dropTrial(ctx context.Context) error {
	name, extra := s.trial()
	id, has, err := s.lookup(ctx, name)
	if err != nil || id == 0 {
		return err
	}
	for _, l := range names(has) {
		if l != strings.ToLower(name) && l != strings.ToLower(extra) {
			return nil
		}
	}
	return s.deleteSet(ctx, id)
}

// Check says what GitHub's own check does, proves that this host may make
// and delete a scale set, and says what jobs must ask for.
func (s *scaleSet) Check(ctx context.Context) (string, error) {
	found, err := s.gh.Check(ctx)
	if err != nil {
		return "", err
	}
	id, has, err := s.find(ctx)
	if errors.Is(err, errOthers) {
		return "", err
	}
	if err != nil {
		return "", fmt.Errorf("GitHub did not show its runner scale sets\n%w", err)
	}
	// One that no job asks for is made and deleted, after one that an
	// earlier check left. It is deleted even if the check is cut off.
	trial, extra := s.trial()
	err = s.dropTrial(ctx)
	if err == nil {
		var tid int
		if tid, err = s.makeSet(ctx, trial, extra); err == nil {
			gone, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
			err = s.deleteSet(gone, tid)
			cancel()
		}
	}
	if err != nil {
		return "", fmt.Errorf("this host could not make and delete the runner scale set %s, so the pool cannot get its jobs through one\n%w", trial, err)
	}
	state := "is in"
	if id == 0 {
		state, has = "will be made when the pool starts, in", labelsOf(slices.Concat(s.labels, []string{s.name}))
	}
	return fmt.Sprintf("%s\nGitHub let this host make and delete a runner scale set.\nThe pool gets its jobs through the runner scale set %s, which %s runner group %d, with the labels %s. Jobs reach it by the pool's labels as before, or by its name, as in\n  runs-on: %s",
		found, s.name, state, s.gh.GroupID, strings.Join(names(has), ", "), s.name), nil
}

// Listen keeps a session open to the scale set until ctx is done. Over it
// GitHub offers jobs, and the scale set takes them while the pool takes
// more. room tells that, and how many jobs the pool can have at once, which
// GitHub is told with each wait. That is all a pool of a fixed size needs of
// a scale set, so the counts that GitHub sends along for growing and
// shrinking go unread.
//
// A session that fails is tried again after a pause, which doubles up to
// five minutes for as long as it fails.
func (s *scaleSet) Listen(ctx context.Context, room func() (jobs int, more bool)) {
	var sess session
	pause, said := s.pause, ""
	for ctx.Err() == nil {
		err := errNoSlot
		if jobs, _ := room(); jobs > 0 || !s.quiet() {
			err = s.hear(ctx, &sess, room)
		}
		if errors.Is(err, errNoSlot) {
			// A job offered now would be lost, as an offer that is not
			// taken is not made again in the same session. So the session
			// is given up until a slot is back, and the next is offered
			// what waits. A slot is looked for again in a second.
			if err := s.close(ctx, &sess); err != nil && said != err.Error() {
				said = err.Error()
				slog.Warn("could not close the session with GitHub, and will try again", "err", err)
			}
			select {
			case <-ctx.Done():
			case <-time.After(min(s.pause, time.Second)):
			}
			continue
		}
		if err == nil {
			pause, said = s.pause, ""
			continue
		}
		if ctx.Err() != nil {
			break
		}
		wait := pause
		if r, ok := errors.AsType[resting](err); ok {
			wait = time.Until(r.until)
		} else {
			pause = min(2*pause, mostPause)
		}
		// A fault that lasts is not said over and over.
		if said != err.Error() {
			said = err.Error()
			slog.Warn("GitHub is sending no news of jobs, and will be asked again", "scale_set", s.name, "err", err)
		}
		select {
		case <-ctx.Done():
		case <-time.After(wait):
		}
	}
	closing, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	if err := s.close(closing, &sess); err != nil {
		slog.Warn("could not close the session with GitHub, so the next start closes it", "err", err)
	}
}

// errNoSlot says that no slot of the pool is live to take a job.
var errNoSlot = errors.New("no slot is live")

// quiet reports whether no runner of the pool is live, or awaits news of
// its job.
func (s *scaleSet) quiet() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.runners) == 0
}

// mostPause is the longest pause after a session fails. Only the tests change
// it.
var mostPause = 5 * time.Minute

// hear opens a session if there is none, waits for one message and deals
// with it.
func (s *scaleSet) hear(ctx context.Context, sess *session, room func() (jobs int, more bool)) error {
	if sess.ID == "" {
		if err := s.open(ctx, sess); err != nil {
			return err
		}
	}
	jobs, _ := room()
	var msg *message
	status, err := s.with(ctx, sess, func() (status int, err error) {
		msg, status, err = s.receive(ctx, sess, jobs)
		return status, err
	})
	// A message that cannot be read would come again in this session for
	// good.
	ended := over(status, err) || err != nil && status >= 200 && status < 300
	if err == nil && msg != nil {
		if ended, err = s.take(ctx, sess, msg, room); err == nil {
			sess.last = msg.ID
		}
	}
	// The next try opens another session, as GitHub's own listener is
	// started again when it fails.
	if ended && ctx.Err() == nil {
		s.close(ctx, sess)
	}
	return err
}

// over reports whether a call failed in a way that its session does not get
// over, which is any answer of 4xx but one that asks to be left alone.
func over(status int, err error) bool {
	return status >= 400 && status < 500 && !errors.As(err, &resting{})
}

// with makes a call that carries the session's token. The token runs out now
// and then, so a call that GitHub turns away for it is made once more with
// another, and no more than once.
func (s *scaleSet) with(ctx context.Context, sess *session, call func() (int, error)) (int, error) {
	status, err := call()
	if status != http.StatusUnauthorized {
		return status, err
	}
	var fresh session
	if status, err := s.ask(ctx, "PATCH", s.sessionPath(sess.ID), nil, nil, &fresh); err != nil {
		return status, fmt.Errorf("GitHub did not renew the session\n%w", err)
	}
	// One renewed without them is no good, and another is opened.
	if fresh.URL == "" || fresh.Token == "" {
		return http.StatusUnauthorized, errors.New("GitHub renewed the session without an address or token")
	}
	sess.URL, sess.Token = fresh.URL, fresh.Token
	return call()
}

// number is GitHub's for the scale set.
func (s *scaleSet) number() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.id
}

func (s *scaleSet) sessionPath(id string) string {
	return fmt.Sprintf("%s/%d/sessions/%s", scaleSets, s.number(), url.PathEscape(id))
}

// open opens a session to the scale set, which it finds or makes first.
func (s *scaleSet) open(ctx context.Context, sess *session) error {
	// It is looked for again, as it may have been deleted since.
	id, err := s.ensure(ctx, true)
	if err != nil {
		return err
	}
	// A pool that was killed left its session open, and GitHub keeps
	// everyone else out for as long as it is.
	if old, _ := os.ReadFile(s.file); len(old) > 0 {
		if err := s.close(ctx, &session{ID: strings.TrimSpace(string(old))}); err != nil {
			return fmt.Errorf("GitHub did not close the session of a pool that was killed\n%w", err)
		}
	}
	host, _ := os.Hostname()
	var opened session
	// A pool that stops just now still has to learn of the session, to
	// close it.
	status, err := s.ask(context.WithoutCancel(ctx), "POST", fmt.Sprintf("%s/%d/sessions", scaleSets, id), nil, map[string]string{"ownerName": cmp.Or(host, "testpilot")}, &opened)
	if status == http.StatusConflict {
		return fmt.Errorf("another program is listening for the scale set %s, or this pool was killed and GitHub has yet to drop its session\n%w", s.name, err)
	}
	if err == nil && (opened.ID == "" || opened.URL == "") {
		err = errors.New("GitHub opened a session without an address")
	}
	if err != nil {
		return err
	}
	*sess = opened
	if s.file != "" {
		if err := os.WriteFile(s.file, []byte(sess.ID+"\n"), 0o600); err != nil {
			slog.Warn("the session cannot be remembered, so a pool that is killed waits for GitHub to drop it", "err", err)
		}
	}
	slog.Info("listening for jobs", "scale_set", s.name)
	return nil
}

// close ends a session, and forgets it once GitHub has. One that GitHub no
// longer knows is closed already.
func (s *scaleSet) close(ctx context.Context, sess *session) error {
	if sess.ID == "" {
		return nil
	}
	if status, err := s.ask(ctx, "DELETE", s.sessionPath(sess.ID), nil, nil, nil); err != nil && status != http.StatusNotFound {
		return err
	}
	*sess = session{}
	if s.file != "" {
		os.Remove(s.file)
	}
	return nil
}

// receive waits for the session's next message. GitHub answers when it has
// one, or after about a minute with nothing. It gives the scale set no more
// jobs at once than capacity.
func (s *scaleSet) receive(ctx context.Context, sess *session, capacity int) (*message, int, error) {
	u, err := url.Parse(sess.URL)
	if err != nil {
		return nil, 0, err
	}
	if sess.last > 0 {
		q := u.Query()
		q.Set("lastMessageId", strconv.Itoa(sess.last))
		u.RawQuery = q.Encode()
	}
	req, err := request(ctx, "GET", u.String(), "Bearer "+sess.Token, nil)
	if err != nil {
		return nil, 0, err
	}
	req.Header.Set("Accept", "application/json; api-version=6.0-preview")
	req.Header.Set("X-ScaleSetMaxCapacity", strconv.Itoa(capacity))
	patient := *s.gh.HTTP
	patient.Timeout = 2 * time.Minute
	var msg message
	status, err := send(&patient, &s.limit, req, &msg)
	if err != nil || status == http.StatusAccepted {
		return nil, status, err
	}
	return &msg, status, nil
}

// take deals with a message, and then deletes it, as GitHub sends one again
// until that is done. It reports whether the session is over. News that
// cannot be read is not acted on in part, and is not deleted.
func (s *scaleSet) take(ctx context.Context, sess *session, msg *message, room func() (jobs int, more bool)) (bool, error) {
	var jobs []jobMessage
	if msg.Type != "RunnerScaleSetJobMessages" {
		return true, fmt.Errorf("GitHub sent a message of a kind that is not known, %q", msg.Type)
	}
	if msg.Body != "" {
		if err := json.Unmarshal([]byte(msg.Body), &jobs); err != nil {
			return true, fmt.Errorf("GitHub sent news of jobs that cannot be read\n%w", err)
		}
	}
	var offered []int64
	for _, j := range jobs {
		switch j.Type {
		case "JobAvailable":
			offered = append(offered, j.RunnerRequestID)
		case "JobStarted", "JobCompleted":
			s.note(j)
		}
	}
	// A job on offer goes to no runner until the scale set asks for it,
	// which a pool that takes no more does not. The pool is asked now, as
	// the wait for this message may have been long. One with no live slot
	// leaves the message, and its session.
	free, more := room()
	if len(offered) > 0 && free == 0 {
		return true, errNoSlot
	}
	if len(offered) > 0 && more {
		status, err := s.with(ctx, sess, func() (int, error) {
			req, err := s.prepare(ctx, "POST", fmt.Sprintf("%s/%d/acquirejobs", scaleSets, s.number()), nil, sess.Token, offered)
			if err != nil {
				return 0, err
			}
			return send(s.gh.HTTP, &s.limit, req, nil)
		})
		if err != nil {
			return over(status, err), err
		}
	}
	// A message that is dealt with is deleted even if the pool is stopping.
	status, err := s.with(ctx, sess, func() (int, error) {
		u, err := url.Parse(sess.URL)
		if err != nil {
			return 0, err
		}
		req, err := request(context.WithoutCancel(ctx), "DELETE", u.JoinPath(strconv.Itoa(msg.ID)).String(), "Bearer "+sess.Token, nil)
		if err != nil {
			return 0, err
		}
		return send(s.gh.HTTP, &s.limit, req, nil)
	})
	return over(status, err), err
}

// note keeps what GitHub said of a job, if one of the pool's runners has it.
func (s *scaleSet) note(j jobMessage) {
	s.mu.Lock()
	defer s.mu.Unlock()
	h := s.runners[j.RunnerName]
	if h == nil {
		return
	}
	select {
	case <-h.over:
		return // a message can come twice
	default:
	}
	h.jobMessage = j
	if j.Type == "JobCompleted" {
		close(h.over)
		if h.kept {
			s.forget(j.RunnerName, h)
		}
	}
}

// forgetAfter is how long a runner that GitHub would not remove is kept
// once its job has ended, for its slot to hear of it. Only the tests change
// it.
var forgetAfter = time.Minute

// forget forgets a runner that GitHub would not remove a while after its job
// ended, as no slot may ask after it. It needs s.mu.
func (s *scaleSet) forget(name string, h *heard) {
	time.AfterFunc(forgetAfter, func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.runners[name] == h {
			delete(s.runners, name)
		}
	})
}

// Start registers a runner in the scale set. It has the scale set's labels,
// whatever labels are asked for.
func (s *scaleSet) Start(ctx context.Context, name string, _ []string) (runner, error) {
	id, err := s.ensure(ctx, false)
	if err != nil {
		return runner{}, err
	}
	// GitHub may speak of the runner before it is known here.
	s.mu.Lock()
	s.runners[mark+name] = &heard{over: make(chan struct{})}
	s.mu.Unlock()
	var out struct {
		Runner struct {
			ID int64 `json:"id"`
		} `json:"runner"`
		JIT string `json:"encodedJITConfig"`
	}
	body := map[string]string{"name": mark + name, "workFolder": "_work"}
	_, err = s.ask(ctx, "POST", fmt.Sprintf("%s/%d/generatejitconfig", scaleSets, id), nil, body, &out)
	if err == nil && out.JIT == "" {
		err = errors.New("GitHub returned an empty runner configuration")
	}
	if err != nil {
		s.mu.Lock()
		delete(s.runners, mark+name)
		s.mu.Unlock()
		return runner{}, err
	}
	return runner{name: name, id: out.Runner.ID, key: out.JIT}, nil
}

// Stop removes a runner, and forgets it once GitHub has. GitHub refuses if
// it is running a job, and then the runner is heard of as any other.
func (s *scaleSet) Stop(ctx context.Context, r runner) error {
	status, err := s.ask(ctx, "DELETE", fmt.Sprintf("distributedtask/pools/0/agents/%d", r.id), nil, nil, nil)
	if status == http.StatusNotFound || err != nil && strings.Contains(err.Error(), "AgentNotFoundException") {
		err = nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if h := s.runners[mark+r.name]; err == nil {
		delete(s.runners, mark+r.name)
	} else if h != nil && !h.kept {
		h.kept = true
		select {
		case <-h.over:
			s.forget(mark+r.name, h)
		default:
		}
	}
	return err
}

// Idle returns GitHub without the scale set. A runner made there gets a job
// only if one asks for its labels.
func (s *scaleSet) Idle() service { return s.gh }

// newsWait is how long GitHub has to say that a job ended, once its machine
// is gone. Only the tests change it.
var newsWait = 10 * time.Second

// Await waits for GitHub to say that a runner's job ended, as the news can
// come a moment after the machine is gone.
func (s *scaleSet) Await(ctx context.Context, runner string) {
	s.mu.Lock()
	h := s.runners[mark+runner]
	s.mu.Unlock()
	if h == nil {
		return
	}
	select {
	case <-h.over:
	case <-ctx.Done():
	case <-time.After(newsWait):
	}
}

// Heard adds what GitHub said of a runner's job to its record, and forgets
// the runner. What the machine said of its job stands, and GitHub fills in
// the rest. GitHub removes a runner by itself once its job is done.
func (s *scaleSet) Heard(ctx context.Context, rec *record, done bool) bool {
	s.mu.Lock()
	h := s.runners[mark+rec.Runner]
	s.mu.Unlock()
	if h == nil {
		return done
	}
	s.mu.Lock()
	j := h.jobMessage
	delete(s.runners, mark+rec.Runner)
	s.mu.Unlock()
	if rec.Repository == "" && j.RepositoryName != "" {
		rec.Repository = j.OwnerName + "/" + j.RepositoryName
	}
	if rec.RunID == "" && j.WorkflowRunID != 0 {
		rec.RunID = strconv.FormatInt(j.WorkflowRunID, 10)
	}
	if rec.RunURL == "" && rec.Repository != "" && rec.RunID != "" {
		rec.RunURL = s.gh.site() + "/" + rec.Repository + "/actions/runs/" + rec.RunID
	}
	rec.Job, rec.Event, rec.Result = cmp.Or(rec.Job, j.JobDisplayName), cmp.Or(rec.Event, j.EventName), cmp.Or(rec.Result, j.Result)
	if !j.QueueTime.IsZero() && !j.RunnerAssignTime.IsZero() {
		ms := max(0, j.RunnerAssignTime.Sub(j.QueueTime).Milliseconds())
		rec.QueueMS = &ms
	}
	if rec.RunID != "" {
		s.gh.warnOld(ctx, rec.Version)
	}
	return done || j.Type == "JobCompleted"
}
