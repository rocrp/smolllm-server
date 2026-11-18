package alert

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func record(t *testing.T) (*Watcher, *[]Notice) {
	t.Helper()
	var got []Notice
	return New(func(n Notice) { got = append(got, n) }), &got
}

// The 2026-11-18 outage, as the log recorded it: an alias failing every few
// minutes for hours is one Episode and one Notice, sent on the third failure.
func TestSustainedOutageNotifiesOnceOnTheThirdFailure(t *testing.T) {
	t.Parallel()
	w, got := record(t)
	start := time.Date(2026, 11, 18, 5, 0, 0, 0, time.UTC)
	for i := range 40 {
		w.Fail(Failure{At: start.Add(time.Duration(i) * 4 * time.Minute), Key: "default", Alias: "rcsecond-read-high", Status: 502})
		if i == 1 {
			require.Empty(t, *got, "two failures are a blip")
		}
		if i == 2 {
			require.Len(t, *got, 1)
		}
	}
	require.Len(t, *got, 1)
	require.Equal(t, "smolllm: rcsecond-read-high is failing", (*got)[0].Title)
}

// Failures spaced wider than the window never add up to three at once.
func TestScatteredFailuresNeverNotify(t *testing.T) {
	t.Parallel()
	w, got := record(t)
	start := time.Date(2026, 11, 18, 0, 0, 0, 0, time.UTC)
	for i := range 20 {
		w.Fail(Failure{At: start.Add(time.Duration(i) * 6 * time.Minute), Alias: "fast", Status: 502})
	}
	require.Empty(t, *got)
}

// After half an hour without a failure the alias was healthy, so the next run
// of failures is a new problem and notifies again.
func TestQuietEndsTheEpisode(t *testing.T) {
	t.Parallel()
	w, got := record(t)
	start := time.Date(2026, 11, 18, 3, 0, 0, 0, time.UTC)
	burst := func(from time.Time) {
		for i := range 3 {
			w.Fail(Failure{At: from.Add(time.Duration(i) * time.Minute), Alias: "complex", Status: 502})
		}
	}
	burst(start)
	burst(start.Add(2*time.Minute + 29*time.Minute)) // 29 min quiet: same Episode
	require.Len(t, *got, 1)
	burst(start.Add(33*time.Minute + 31*time.Minute)) // 31 min quiet: new Episode
	require.Len(t, *got, 2)
}

// Each alias is its own Episode: one outage must not mute another alias.
func TestAliasesAreCountedApart(t *testing.T) {
	t.Parallel()
	w, got := record(t)
	at := time.Date(2026, 11, 18, 6, 0, 0, 0, time.UTC)
	for _, alias := range []string{"a", "b", "a", "b"} {
		w.Fail(Failure{At: at, Alias: alias, Status: 502})
	}
	require.Empty(t, *got)
	w.Fail(Failure{At: at, Alias: "a", Status: 502})
	require.Len(t, *got, 1)
}
