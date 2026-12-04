// Package alert pushes one Notice when an alias keeps failing for every leg of
// its chain, or a provider keeps refusing connections, so an outage reaches the
// operator instead of only the log.
//
// 2026-11-18 03:04–07:30 HKT: smolayer refused every codex leg (`unknown
// service tier ultrafast`) and gemini timed out; 23 calls came back 502 from
// three aliases and nobody knew until the morning. A failing leg the
// chain recovers from is not an outage, so only a failed call counts: an
// upstream status (5xx) on the response the client sees.
//
// 2026-12-04 08:27–09:07 HKT (smolllm-server#11): smolayer was down and every
// smolayer leg met a Dial failure, yet no alias reached three failed calls in
// one window: the 502s were spread over four aliases, and aliases with a
// direct openai leg recovered. A per-alias count cannot see one shared
// upstream going away, so each provider counts its Dial failures too.
package alert

import (
	"context"
	"fmt"
	"log/slog"
	"os/exec"
	"sync"
	"time"
)

const (
	// Threshold failed calls for one alias inside Window open a Notice. One
	// failure is a blip a retry absorbs; three in ten minutes is an outage.
	Threshold = 3
	Window    = 10 * time.Minute
	// DialWindow is wider than Window because a provider counts calls, and
	// the 2026-12-04 outage's steadiest caller came every 5 minutes: three of
	// its calls span just over 10. Replayed over the log since 2026-10-21,
	// 3 calls in 15 minutes notifies for the two real smolayer outages only.
	DialWindow = 15 * time.Minute
	// Quiet ends an Episode: an alias with no failed call for this long is
	// healthy again, and its next run of failures is a new problem that
	// notifies. While it keeps failing it stays one Episode and one Notice.
	Quiet = 30 * time.Minute
	// messageLimit keeps the Notice to one lock screen: the upstream message
	// names every failed leg and can run to kilobytes.
	messageLimit = 400
)

// Failure is one call the client saw fail with an upstream status.
type Failure struct {
	At      time.Time
	Key     string
	Alias   string
	Status  int
	Message string
}

// DialFailure is one call that could not open a connection to Provider on at
// least one of its legs. A call counts once per provider however many of its
// legs failed to dial, and whether or not the chain recovered on another.
type DialFailure struct {
	At       time.Time
	Key      string
	Alias    string
	Provider string
	Message  string
}

// Notice is what reaches the phone.
type Notice struct {
	Title string
	Body  string
}

// Watcher counts failed calls per alias and Dial failures per provider, each
// in its own table, and hands one Notice per Episode to notify. Safe for
// concurrent use; notify runs on the caller's goroutine, so it must not block.
type Watcher struct {
	notify func(Notice)

	mu        sync.Mutex
	aliases   map[string]*episode
	providers map[string]*episode
}

type episode struct {
	recent   []time.Time
	last     time.Time
	notified bool
}

func New(notify func(Notice)) *Watcher {
	return &Watcher{notify: notify, aliases: map[string]*episode{}, providers: map[string]*episode{}}
}

// Fail records one failed call and notifies when it completes the threshold
// of a new Episode.
func (w *Watcher) Fail(f Failure) {
	if count, fire := w.count(w.aliases, f.Alias, f.At, Window); fire {
		w.notify(noticeFor(f, count))
	}
}

// Unreachable records one call's Dial failure on a provider and notifies when
// it completes the threshold of a new Episode.
func (w *Watcher) Unreachable(d DialFailure) {
	if count, fire := w.count(w.providers, d.Provider, d.At, DialWindow); fire {
		w.notify(dialNoticeFor(d, count))
	}
}

// count adds one event at `at` to subject's Episode in table and reports the
// events inside window and whether this one opens the Episode's Notice.
func (w *Watcher) count(table map[string]*episode, subject string, at time.Time, window time.Duration) (int, bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	ep := table[subject]
	if ep == nil || at.Sub(ep.last) >= Quiet {
		ep = &episode{}
		table[subject] = ep
	}
	ep.last = at
	kept := ep.recent[:0]
	for _, t := range ep.recent {
		if at.Sub(t) < window {
			kept = append(kept, t)
		}
	}
	ep.recent = append(kept, at)
	fire := !ep.notified && len(ep.recent) >= Threshold
	if fire {
		ep.notified = true
	}
	return len(ep.recent), fire
}

func clip(message string) string {
	if runes := []rune(message); len(runes) > messageLimit {
		return string(runes[:messageLimit]) + "…"
	}
	return message
}

func dialNoticeFor(d DialFailure, count int) Notice {
	return Notice{
		Title: fmt.Sprintf("smolllm: %s is unreachable", d.Provider),
		Body: fmt.Sprintf(
			"**%s** could not be reached on %d calls in %s, last at %s for %s (key %s). "+
				"No further Notice until it has been quiet for %s.\n\n```text\n%s\n```",
			d.Provider, count, DialWindow, d.At.Local().Format("15:04"), d.Alias, d.Key, Quiet, clip(d.Message),
		),
	}
}

func noticeFor(f Failure, count int) Notice {
	message := clip(f.Message)
	return Notice{
		Title: fmt.Sprintf("smolllm: %s is failing", f.Alias),
		Body: fmt.Sprintf(
			"**%s** (key %s) failed %d calls in %s, last with %d at %s. "+
				"No further Notice until it has been quiet for %s.\n\n```text\n%s\n```",
			f.Alias, f.Key, count, Window, f.Status, f.At.Local().Format("15:04"), Quiet, message,
		),
	}
}

// Voii sends a Notice through `voii push`, off the request path. The binary is
// read per Notice so a config hot-reload can turn alerts on or off; an empty
// path drops the Notice with a log line, never silently.
func Voii(binary func() string, logger *slog.Logger) func(Notice) {
	return func(n Notice) {
		path := binary()
		if path == "" {
			logger.Warn("alert not sent: alert.voii is unset", "title", n.Title)
			return
		}
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, path, "push",
				"--title", n.Title, "--level", "active", "--thread", "smolllm-server", "--body", n.Body)
			if out, err := cmd.CombinedOutput(); err != nil {
				logger.Error("alert push failed", "title", n.Title, "error", err, "output", string(out))
				return
			}
			logger.Warn("alert pushed", "title", n.Title)
		}()
	}
}
