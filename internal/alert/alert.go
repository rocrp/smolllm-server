// Package alert pushes one Notice when an alias keeps failing for every leg of
// its chain, a provider keeps refusing connections, or a leg keeps failing
// over to a later one, so an outage reaches the operator instead of only the
// log.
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
//
// 2026-12-18 (smolllm-server#13): Ultra gemini-4-hydrogen sent no frame for
// 45 s per call and the paid Gemini API leg behind it answered every one.
// No call failed and nothing was refused, so neither rule saw it, while each
// call cost money and 45 s. A leg the chain keeps falling back from counts on
// its own, with a recovery line once it answers again.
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
	// FallbackWindow matches DialWindow: a leg counts calls too, and the same
	// 5-minute callers must reach three.
	FallbackWindow = 15 * time.Minute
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

// Fallback is one call that a later leg answered after leg From failed on it:
// the call succeeded, but not where its chain wanted it to. From and To are
// `provider/model`. A call counts once per failed leg however many times that
// leg was retried.
type Fallback struct {
	At      time.Time
	Key     string
	Alias   string
	From    string
	To      string
	Paid    bool // To is a leg under alert.paid
	Message string
}

// Notice is what reaches the phone. A Passive one (a recovery) does not light
// the screen.
type Notice struct {
	Title   string
	Body    string
	Passive bool
}

// Watcher counts failed calls per alias, Dial failures per provider and
// fallbacks per leg, each in its own table, and hands one Notice per Episode to notify. Safe for
// concurrent use; notify runs on the caller's goroutine, so it must not block.
type Watcher struct {
	notify func(Notice)

	mu        sync.Mutex
	aliases   map[string]*episode
	providers map[string]*episode
	legs      map[string]*episode
}

type episode struct {
	recent   []time.Time
	last     time.Time
	total    int
	notified bool
}

func New(notify func(Notice)) *Watcher {
	return &Watcher{
		notify:  notify,
		aliases: map[string]*episode{}, providers: map[string]*episode{}, legs: map[string]*episode{},
	}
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

// FellBack records one call that left leg From for a later leg and notifies
// when it completes the threshold of a new Episode.
func (w *Watcher) FellBack(f Fallback) {
	if count, fire := w.count(w.legs, f.From, f.At, FallbackWindow); fire {
		w.notify(fallbackNoticeFor(f, count))
	}
}

// Answered records that leg answered a call. It ends the leg's notified
// fallback Episode, with a recovery Notice, once no call has fallen back from
// it for Quiet: a leg that answers between failures is still flapping.
func (w *Watcher) Answered(leg string, at time.Time) {
	w.mu.Lock()
	ep := w.legs[leg]
	if ep == nil || at.Sub(ep.last) < Quiet {
		w.mu.Unlock()
		return
	}
	delete(w.legs, leg)
	w.mu.Unlock()
	if ep.notified {
		w.notify(recoveryNoticeFor(leg, at, ep))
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
	ep.total++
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

func fallbackNoticeFor(f Fallback, count int) Notice {
	to := f.To
	if f.Paid {
		to += " (paid)"
	}
	return Notice{
		Title: fmt.Sprintf("smolllm: %s is falling back to %s", f.From, to),
		Body: fmt.Sprintf(
			"**%s** failed and **%s** answered instead on %d calls in %s, last at %s for %s (key %s). "+
				"No further Notice until it has gone %s without a fallback; a recovery line follows "+
				"when it answers after that.\n\n```text\n%s\n```",
			f.From, to, count, FallbackWindow, f.At.Local().Format("15:04"), f.Alias, f.Key, Quiet, clip(f.Message),
		),
	}
}

func recoveryNoticeFor(leg string, at time.Time, ep *episode) Notice {
	return Notice{
		Title: fmt.Sprintf("smolllm: %s recovered", leg),
		Body: fmt.Sprintf(
			"**%s** answered at %s. The last of %d calls that fell back from it was at %s.",
			leg, at.Local().Format("15:04"), ep.total, ep.last.Local().Format("15:04"),
		),
		Passive: true,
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
			level := "active"
			if n.Passive {
				level = "passive"
			}
			cmd := exec.CommandContext(ctx, path, "push",
				"--title", n.Title, "--level", level, "--thread", "smolllm-server", "--body", n.Body)
			if out, err := cmd.CombinedOutput(); err != nil {
				logger.Error("alert push failed", "title", n.Title, "error", err, "output", string(out))
				return
			}
			logger.Warn("alert pushed", "title", n.Title)
		}()
	}
}
