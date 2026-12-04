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

func at(t *testing.T, clock string) time.Time {
	t.Helper()
	parsed, err := time.ParseInLocation(time.DateTime, clock, time.Local)
	require.NoError(t, err)
	return parsed
}

// The 2026-12-04 smolayer outage (smolllm-server#11), one entry per call that
// met a Dial failure, as the log recorded them: the provider Notice lands on
// the third call, before any client had seen a 502 (first one 08:33:28).
func TestProviderOutageNotifiesOnTheThirdCall(t *testing.T) {
	t.Parallel()
	w, got := record(t)
	calls := []string{"08:31:47", "08:32:03", "08:33:09", "08:33:28", "08:37:42", "08:42:46", "08:45:08"}
	for i, clock := range calls {
		w.Unreachable(DialFailure{At: at(t, "2026-12-04 "+clock), Alias: "complex", Provider: "smolayer", Message: "connect: connection refused"})
		if i == 1 {
			require.Empty(t, *got)
		}
	}
	require.Len(t, *got, 1)
	require.Equal(t, "smolllm: smolayer is unreachable", (*got)[0].Title)
	require.Contains(t, (*got)[0].Body, "08:33")
}

// The outage's steadiest caller alone came every ~5 minutes: three calls span
// 10 min 10 s, which a 10-minute window never holds at once.
func TestFiveMinuteCallerAloneStillNotifies(t *testing.T) {
	t.Parallel()
	w, got := record(t)
	for _, clock := range []string{"08:37:42", "08:42:46", "08:47:52"} {
		w.Unreachable(DialFailure{At: at(t, "2026-12-04 "+clock), Alias: "complex", Provider: "smolayer"})
	}
	require.Len(t, *got, 1)
}

// 2026-10-19 10:12: smolayer restarted and was serving again within seconds;
// two calls met it down. A restart blip is not an outage.
func TestRestartBlipDoesNotNotify(t *testing.T) {
	t.Parallel()
	w, got := record(t)
	for _, clock := range []string{"10:12:24", "10:12:32"} {
		w.Unreachable(DialFailure{At: at(t, "2026-10-19 "+clock), Alias: "summary", Provider: "smolayer"})
	}
	require.Empty(t, *got)
}

// An alias and a provider of the same name are different Episodes.
func TestProvidersAndAliasesAreCountedApart(t *testing.T) {
	t.Parallel()
	w, got := record(t)
	now := time.Date(2026, 12, 4, 8, 0, 0, 0, time.UTC)
	for range 2 {
		w.Fail(Failure{At: now, Alias: "smolayer", Status: 502})
		w.Unreachable(DialFailure{At: now, Provider: "smolayer"})
	}
	require.Empty(t, *got)
}
