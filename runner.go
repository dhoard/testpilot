package main

import (
	"bufio"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
)

// Why a runner went without taking a job.
var (
	errExpired = errors.New("expired")
	errDrained = errors.New("drained")
	errNoJob   = errors.New("the runner stopped without taking a job")
	errTimeout = errors.New("the job ran longer than JOB_TIMEOUT")
	errBoot    = errors.New("no runner connected within BOOT_TIMEOUT. The image may be broken, or older than Testpilot and in need of a rebuild")
	errHeld    = errors.New("the machine did not end within 2 minutes of the pool's last word to it, so it was stopped")
)

// heldGrace is how long a machine has to end once the pool has said its
// last word to it. A job is root on its machine, and can hold the machine's
// input open, so the pool does not wait for that. Only the tests change it.
var heldGrace = 2 * time.Minute

// maxPrinted is how much of a runner's output is printed, so that a job cannot
// fill the disk with it. One line may pass it, and only the tests change it.
var maxPrinted int64 = 10 << 20

// keepAlive keeps one slot filled with a runner until ctx is cancelled or the
// pool drains. The pause after a failure doubles each time, up to ten
// minutes, so that a broken image does not register runners all day.
func (p *pool) keepAlive(ctx context.Context, n int) {
	cfg, failures := p.cfg, 0
	for ctx.Err() == nil && p.draining.Err() == nil {
		name := runnerName(cfg, n)
		err := p.once(ctx, name, n)
		// A job that ran too long says nothing about the backend.
		if err == nil || err == errTimeout || err == errHeld || ctx.Err() != nil {
			failures = 0
			continue
		}
		var pause time.Duration
		if r, ok := errors.AsType[resting](err); ok {
			// Nor does a service that has had too many calls. The slot
			// leaves it alone for as long as it asked.
			pause = time.Until(r.until)
			p.set(n, slot{State: "waiting", Since: time.Now()})
		} else {
			failures++
			pause = min(cfg.Retry<<min(failures-1, 10), max(cfg.Retry, 10*time.Minute))
			slog.Error("runner failed", "runner", name, "err", err, "retry_in", pause)
			if failures == 5 {
				slog.Error("five runners in a row have failed. Check the backend and its image with testpilot check --boot.", "pool", cfg.Pool, "slot", n)
			}
			p.set(n, slot{State: "failed", Since: time.Now(), Runner: name})
		}
		select {
		case <-ctx.Done():
		case <-p.draining.Done():
		case <-time.After(pause):
		}
	}
	p.set(n, slot{State: "stopped", Since: time.Now()})
}

// runnerName names a runner for a slot. A service can tell a slot's runners
// by all of the name but the characters of chance that end it. Neither a
// host's name nor a pool's has a dot, so no two of them make the same start.
func runnerName(cfg config, slot int) string {
	return fmt.Sprintf("%s.%s-%d-%s", cfg.Host, cfg.Pool, slot, strings.ToLower(rand.Text()[:6]))
}

// once registers a runner, runs the backend for it, and tidies up after it.
func (p *pool) once(ctx context.Context, name string, n int) error {
	cfg, svc := p.cfg, p.svc
	p.set(n, slot{State: "starting", Since: time.Now(), Runner: name})
	// A machine that must not go offline by itself waits for its standard
	// input to end, which is when the pool closes let.
	var in, let *os.File
	if p.keeps || p.tells {
		var err error
		if in, let, err = os.Pipe(); err != nil {
			return err
		}
		defer in.Close()
		defer let.Close()
	}
	done, err := p.turn(ctx)
	if err != nil {
		return err
	}
	// The service may be making the runner just as the pool is told to
	// stop. Cut off there, the runner would stay at the service, and no one
	// would know it. So its making is heard out, and it is taken away again.
	reg, err := svc.Start(context.WithoutCancel(ctx), name, cfg.Labels)
	if err == nil {
		p.made.add(reg)
	}
	if err == nil && ctx.Err() != nil {
		reg.gone = true
		sctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		if err := svc.Stop(sctx, reg); err != nil {
			slog.Warn("could not delete runner", "runner", name, "err", err)
		} else {
			p.made.drop(name)
		}
		cancel()
		err = ctx.Err()
	}
	done()
	if err != nil {
		return err
	}
	ctx, stop := context.WithCancelCause(ctx)
	defer stop(nil)
	go p.retire(ctx, stop, reg, n)

	if p.swept.CompareAndSwap(false, true) {
		cfg.Env = slices.Concat(cfg.Env, []string{"TESTPILOT_SWEEP=yes"})
	}
	// The machine's cache serves the job's project once that is known.
	cm, forward := p.cacheFor(n)
	defer cm.close()
	cfg.Env = slices.Concat(cfg.Env, forward)
	// With a service that tells how a job ended, the record and whether a
	// failed machine is kept go by what the service said, which the pool
	// writes to TESTPILOT_RESULT for the backend, and never by what the
	// machine prints, as the job could print anything.
	result := ""
	if p.tells {
		f, err := os.CreateTemp("", "testpilot-result-")
		if err != nil {
			return err
		}
		f.Close()
		result = f.Name()
		defer os.Remove(result)
		cfg.Env = slices.Concat(cfg.Env, []string{"TESTPILOT_RESULT=" + result})
	}
	r := newRun(cfg, name, n)
	r.told = p.tells
	log := openRunLog(cfg.LogDir, cfg.LogSize, r)
	slog.Info("runner started", "runner", name)

	// What the machine reads after its key is written from more than one
	// place, each line whole.
	var letMu sync.Mutex
	var held *time.Timer
	tell := func(line string, end bool) {
		letMu.Lock()
		defer letMu.Unlock()
		if line != "" {
			let.WriteString(line + "\n")
		}
		if end && held == nil {
			let.Close()
			held = time.AfterFunc(heldGrace, func() { stop(errHeld) })
		}
	}
	// A service that tells more of a job is asked once the job has begun,
	// and again when the machine asks how it ended. asking waits for both.
	var asking sync.WaitGroup
	asked, ended, bound, named, said := false, false, false, false, false
	var limit, wait *time.Timer
	printed, leaving := int64(0), false
	err = backend(ctx, cfg, name, reg.key, n, in, func(s string) {
		r.line(s)
		if limit == nil && r.begun() {
			limit = time.AfterFunc(cfg.Timeout, func() { stop(errTimeout) })
		}
		if p.tells && !asked {
			if _, _, ok := r.asked(); ok {
				asked, bound = true, true
				actx := context.WithoutCancel(ctx)
				asking.Go(func() {
					p.ask(actx, r, 2, false)
					cm.bind(r.repository(), r.isTrusted())
				})
			}
		}
		// A job that its machine knows by its IDs alone is named once.
		if p.names && !named {
			if repo, run, job, ok := r.ids(); ok {
				named = true
				actx := context.WithoutCancel(ctx)
				asking.Go(func() { p.name(actx, r, repo, run, job) })
			}
		}
		// Without the service's word, a job is not taken to be of the
		// project's own branches.
		if !bound && r.begun() {
			bound = true
			cm.bind(r.repository(), false)
		}
		// A machine of an older image never asks, and its own word is all
		// there is, so the backend gets that to keep a failed one by.
		if p.tells && !ended && !said && !asked {
			if res := r.result(); res != "" {
				said = true
				os.WriteFile(result, []byte(res+"\n"), 0o600)
			}
		}
		if p.tells && !ended && strings.Contains(s, endedLine) {
			ended = true
			actx := context.WithoutCancel(ctx)
			asking.Go(func() {
				ctx, cancel := context.WithTimeout(actx, toldWait)
				defer cancel()
				p.ask(ctx, r, toldTries, true)
				os.WriteFile(result, []byte(r.result()+"\n"), 0o600)
				tell(r.result(), !p.keeps)
			})
		}
		p.set(n, r.slot())
		if p.keeps && !leaving && strings.Contains(s, leaveLine) {
			leaving = true
			p.waits(n, func() {
				if done, err := p.turn(ctx); err == nil {
					err = svc.(dropper).Pause(ctx, reg)
					done()
					if err != nil {
						slog.Warn("could not keep new jobs from a runner that is going", "runner", name, "err", err)
					}
				}
				tell("", true)
			})
			// No machine waits longer than another may take to start.
			if cfg.Boot > 0 {
				wait = time.AfterFunc(cfg.Boot, func() { p.free(n) })
			}
		}
		log.line(s)
		// Both count what is written, as a line costs more than its own
		// length and a job may print empty ones without end.
		if printed < maxPrinted {
			wrote, _ := fmt.Printf("[%s] %s\n", name, s)
			if printed += int64(wrote); printed >= maxPrinted {
				fmt.Printf("[%s] this runner has printed %d MB, and the rest is not shown here\n", name, maxPrinted>>20)
			}
		}
	})
	if limit != nil {
		limit.Stop()
	}
	if wait != nil {
		wait.Stop()
	}
	letMu.Lock()
	if held != nil {
		held.Stop()
	}
	letMu.Unlock()
	cause := context.Cause(ctx)
	switch cause {
	case nil:
		// Without this, a runner that stops at once would be replaced at
		// once, over and over.
		if err == nil && !r.begun() {
			err = errNoJob
		}
	case errBoot, errTimeout, errHeld:
		err = cause
	default:
		err = nil
	}
	rec := r.finish(err, cause == errExpired)
	stopped := cause != nil && err == nil && !rec.Expired
	if stopped && rec.Result == "" {
		rec.Result = "stopped"
	}
	// The slot need not wait for this before it starts its next runner.
	ctx = context.WithoutCancel(ctx)
	machineAsked := ended
	p.tidying.Go(func() {
		// A machine that could not ask how its job ended, as one with no
		// standard input, leaves the asking to now.
		asking.Wait()
		if p.tells && !stopped && !machineAsked && r.result() == "" {
			ctx, cancel := context.WithTimeout(ctx, toldWait)
			p.ask(ctx, r, 2, true)
			cancel()
		}
		r.fill(&rec)
		w, heard := svc.(witness)
		heard = heard && !stopped
		ended := cause == nil && !r.jobEnd.IsZero()
		if heard && ended {
			w.Await(ctx, name)
		}
		// It waits half a minute for its turn, and has as long again once
		// the turn comes. Without a turn its calls fail at once.
		ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		if done, err := p.turn(ctx); err == nil {
			defer done()
			ctx, cancel = context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
			defer cancel()
		}
		reg.gone = true
		// A service may know more of the job, and may remove a runner
		// whose job is done by itself. The others leave that to us.
		removed := false
		if heard {
			removed = w.Heard(ctx, &rec, ended)
		}
		if !removed {
			err := svc.Stop(ctx, reg)
			if err != nil {
				slog.Warn("could not delete runner", "runner", name, "err", err)
			}
			removed = err == nil
		}
		if removed {
			p.made.drop(name)
		}
		log.close(&rec)
		slog.Info("runner finished", "runner", name, "result", rec.Result, "repository", rec.Repository,
			"job_ms", rec.JobMS, "total_ms", rec.TotalMS, "expired", rec.Expired, "err", rec.Error)
	})
	return err
}

// How long and how often a pool asks a teller how a job ended. A machine
// waits two minutes for the answer. Only the tests change them.
var (
	toldWait  = 100 * time.Second
	toldTries = 6
	toldPause = 5 * time.Second
)

// toldFailures is how many errors of a teller end the asking.
const toldFailures = 2

// ask asks the service what it knows of a run's job, up to tries times,
// until it gives the result if that is wanted, and adds it to the run.
func (p *pool) ask(ctx context.Context, r *run, tries int, result bool) {
	repo, id, ok := r.asked()
	t, tells := p.svc.(teller)
	if !ok || !tells {
		return
	}
	failed := 0
	for try := range tries {
		if try > 0 {
			select {
			case <-ctx.Done():
				return
			case <-time.After(toldPause):
			}
		}
		done, err := p.turn(ctx)
		if err != nil {
			continue
		}
		got, err := t.Told(ctx, repo, id)
		done()
		if err != nil {
			slog.Warn("the service did not say how the job went", "runner", r.Runner, "err", err)
			// What fails twice, as a token that may not read the job, fails
			// on, and a machine waits for the answer.
			if failed++; failed == toldFailures {
				return
			}
			continue
		}
		r.heard(got)
		if !result || got["RESULT"] != "" {
			return
		}
	}
}

// name asks the service once for the name of a job that its machine knows
// by its IDs alone.
func (p *pool) name(ctx context.Context, r *run, repo, run, job string) {
	n, ok := p.svc.(namer)
	if !ok {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	done, err := p.turn(ctx)
	if err != nil {
		return
	}
	name, err := n.Name(ctx, repo, run, job)
	done()
	if err != nil {
		slog.Warn("the service did not name the job", "runner", r.Runner, "err", err)
		return
	}
	r.named(name)
}

// retire stops a runner without a job once it has idled longer than
// IDLE_TIMEOUT, taken longer than BOOT_TIMEOUT to connect, or its pool drains.
// A service refuses to stop a runner that has just taken a job, so asking it
// first means a job is never cut short.
func (p *pool) retire(ctx context.Context, stop context.CancelCauseFunc, reg runner, n int) {
	state := func() string { return p.get()[n].State }
	var cause error
	expire, boot := after(p.cfg.Idle), after(p.cfg.Boot)
	for cause == nil {
		select {
		case <-ctx.Done():
			return
		case <-p.draining.Done():
			cause = errDrained
		case <-expire:
			cause = errExpired
		case <-boot:
			if state() == "starting" {
				cause = errBoot
			}
		}
	}
	for ctx.Err() == nil && state() != "busy" {
		// An idle runner that is the last one online is not replaced.
		if cause != errExpired || p.spare(n) {
			if done, err := p.turn(ctx); err == nil {
				err = p.svc.Stop(ctx, reg)
				done()
				if err == nil {
					stop(cause)
					return
				}
			}
			p.stays(n)
		}
		select {
		case <-ctx.Done():
		case <-time.After(10 * time.Second):
		}
	}
}

// after is time.After, except that zero means never.
func after(d time.Duration) <-chan time.Time {
	if d == 0 {
		return nil
	}
	return time.After(d)
}

// backend runs the backend script, passing each line it prints to onLine. Once
// ctx is cancelled it stops everything the script started, not just the script.
// in is its standard input, if it is to have one.
func backend(ctx context.Context, cfg config, name, key string, slot int, in *os.File, onLine func(string)) error {
	pr, pw, err := os.Pipe()
	if err != nil {
		return err
	}
	defer pr.Close()

	cmd := command(ctx, cfg.Run)
	cmd.Env = backendEnv(cfg, name, key, slot)
	cmd.Stdout, cmd.Stderr = pw, pw
	if in != nil {
		cmd.Stdin = in
	}
	ownGroup(cmd)
	cmd.WaitDelay = 2 * time.Minute

	done := make(chan struct{})
	go func() {
		defer close(done)
		// A line longer than this arrives in pieces.
		br := bufio.NewReaderSize(pr, 1<<20)
		for {
			line, _, err := br.ReadLine()
			if err != nil {
				return
			}
			onLine(printable(string(line)))
		}
	}()

	err = cmd.Run()
	killGroup(cmd)
	pw.Close()
	// A process that left the group can hold the output open for good.
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		pr.Close()
		<-done
	}
	return err
}

// backendEnv is what a backend may see. The service's credentials stay with
// Testpilot.
func backendEnv(cfg config, name, key string, slot int) []string {
	env := slices.DeleteFunc(os.Environ(), func(kv string) bool { k, _, _ := strings.Cut(kv, "="); return secret(k) })
	env = append(env, cfg.Env...)
	// With SERVICE_CA the line ends with the authority, which the machine's
	// command reads. It is public, as every certificate is.
	if key != "" {
		key += cfg.Trusts
	}
	return append(env, "TESTPILOT_NAME="+name, "TESTPILOT_KEY="+key, "TESTPILOT_SLOT="+strconv.Itoa(slot))
}

// colors matches the codes that color text in a terminal.
var colors = regexp.MustCompile(`\x1b\[[0-9;]*[A-Za-z]`)

// printable makes a line safe to show. It comes from a job, so nothing in it
// may reach a terminal as a command.
func printable(s string) string {
	return strings.Map(func(c rune) rune {
		if c == '\t' || unicode.IsPrint(c) {
			return c
		}
		return -1
	}, colors.ReplaceAllString(s, ""))
}
