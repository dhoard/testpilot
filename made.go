package main

import (
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
)

// A pool that is killed, or whose host loses power, leaves its runners at the
// service with no machine behind them. So a pool whose service is a script
// notes each runner it has there in a file beside its logs, with the key that
// stop takes, and the next pool of its name removes those still noted. Only
// what a pool of this host and name made is ever removed, so nothing of a
// person's own is. Without LOG_DIR nothing is noted.
type made struct {
	mu     sync.Mutex
	path   string
	now    map[string]string // the key of each runner of this run
	old    map[string]string // and of each that an earlier run left
	others []string          // lines of another host's pool, kept as they are
}

// openMade reads what an earlier run of the pool noted.
func openMade(cfg config) *made {
	if cfg.LogDir == "" {
		return nil
	}
	m := &made{path: filepath.Join(cfg.LogDir, cfg.Pool+".runners"), now: map[string]string{}, old: map[string]string{}}
	text, _ := os.ReadFile(m.path)
	for line := range strings.Lines(string(text)) {
		line = strings.TrimRight(line, "\r\n")
		name, key, ok := strings.Cut(line, "\t")
		switch {
		case !ok || name == "" || key == "":
		case strings.HasPrefix(name, cfg.Host+"."+cfg.Pool+"-"):
			m.old[name] = key
		default:
			m.others = append(m.others, line)
		}
	}
	return m
}

// left is the runners that an earlier run left, in the order of their names.
func (m *made) left() []runner {
	if m == nil {
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	var left []runner
	for name, key := range m.old {
		left = append(left, runner{name: name, key: key, gone: true})
	}
	slices.SortFunc(left, func(a, b runner) int { return strings.Compare(a.name, b.name) })
	return left
}

// add notes a runner that the service has made.
func (m *made) add(r runner) {
	if m == nil || strings.ContainsAny(r.name+r.key, "\t\r\n") {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.now[r.name] = r.key
	m.save()
}

// drop forgets a runner that the service no longer has.
func (m *made) drop(name string) {
	if m == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.now, name)
	delete(m.old, name)
	m.save()
}

// save writes the file whole and puts it in place at once, so that a pool
// killed in the middle leaves the old one or the new one. The keys are for
// the pool's user alone.
func (m *made) save() {
	lines := slices.Clone(m.others)
	for _, held := range []map[string]string{m.old, m.now} {
		for name, key := range held {
			lines = append(lines, name+"\t"+key)
		}
	}
	if len(lines) == 0 {
		os.Remove(m.path)
		return
	}
	slices.Sort(lines)
	tmp := m.path + ".new"
	err := os.WriteFile(tmp, []byte(strings.Join(lines, "\n")+"\n"), 0o600)
	if err == nil {
		err = os.Rename(tmp, m.path)
	}
	if err != nil {
		os.Remove(tmp)
		slog.Warn("could not note the pool's runners, so a pool that is killed leaves them at the service", "err", err)
	}
}

// sweep removes the runners that an earlier run of the pool left at the
// service. Their machines are gone, or go as the first one starts. One that
// the service keeps stays noted for the next start.
func (p *pool) sweep(ctx context.Context) {
	for _, r := range p.made.left() {
		done, err := p.turn(ctx)
		if err != nil {
			return
		}
		sctx, cancel := context.WithTimeout(ctx, 30*time.Second)
		err = p.svc.Stop(sctx, r)
		cancel()
		done()
		if err != nil {
			slog.Warn("could not delete a runner that an earlier run of this pool left, which the next start tries again", "runner", r.name, "err", err)
			continue
		}
		p.made.drop(r.name)
		slog.Info("deleted a runner that an earlier run of this pool left at the service", "runner", r.name)
	}
}
