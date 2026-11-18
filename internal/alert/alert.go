// Package alert pushes one Notice when an alias keeps failing for every leg of
// its chain, so an outage reaches the operator instead of only the log.
//
// 2026-11-18 03:04–07:30 HKT: smolayer refused every codex leg (`unknown
// service tier ultrafast`) and gemini timed out; 23 calls came back 502 from
// three aliases and nobody knew until the morning. A failing leg the
// chain recovers from is not an outage, so only a failed call counts: an
// upstream status (5xx) on the response the client sees.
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

// Notice is what reaches the phone.
type Notice struct {
	Title string
	Body  string
}

// Watcher counts failed calls per alias and hands one Notice per Episode to
// notify. Safe for concurrent use; notify runs on the caller's goroutine, so
// it must not block.
type Watcher struct {
	notify func(Notice)

	mu       sync.Mutex
	episodes map[string]*episode
}

type episode struct {
	recent   []time.Time
	last     time.Time
	notified bool
}

func New(notify func(Notice)) *Watcher {
	return &Watcher{notify: notify, episodes: map[string]*episode{}}
}

// Fail records one failed call and notifies when it completes the threshold
// of a new Episode.
func (w *Watcher) Fail(f Failure) {
	w.mu.Lock()
	ep := w.episodes[f.Alias]
	if ep == nil || f.At.Sub(ep.last) >= Quiet {
		ep = &episode{}
		w.episodes[f.Alias] = ep
	}
	ep.last = f.At
	kept := ep.recent[:0]
	for _, at := range ep.recent {
		if f.At.Sub(at) < Window {
			kept = append(kept, at)
		}
	}
	ep.recent = append(kept, f.At)
	fire := !ep.notified && len(ep.recent) >= Threshold
	if fire {
		ep.notified = true
	}
	count := len(ep.recent)
	w.mu.Unlock()

	if fire {
		w.notify(noticeFor(f, count))
	}
}

func noticeFor(f Failure, count int) Notice {
	message := f.Message
	if runes := []rune(message); len(runes) > messageLimit {
		message = string(runes[:messageLimit]) + "…"
	}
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
