package ledger

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/rocry/smolllm-go/smolllm"
	"github.com/stretchr/testify/require"
)

func TestLedgerSurvivesRestartAndAccumulatesRetries(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "stats.db")
	l, err := Open(path)
	require.NoError(t, err)
	at := time.Date(2026, 10, 2, 7, 0, 0, 0, time.FixedZone("SGT", 8*3600))
	failed := smolllm.Attempt{
		Provider: "mock", ModelName: "alpha", Err: &smolllm.LegError{StatusCode: 429},
		Usage: smolllm.Usage{Input: 5, Estimated: true},
	}
	require.NoError(t, l.Record(at, "default", "fast", failed))
	require.NoError(t, l.Close())

	l, err = Open(path)
	require.NoError(t, err)
	defer l.Close()
	retry := smolllm.Attempt{
		Provider: "mock", ModelName: "alpha", Retry: 1,
		Usage: smolllm.Usage{Input: 11, CacheRead: 4, Output: 7, Reasoning: 3},
	}
	require.NoError(t, l.Record(at.Add(time.Second), "default", "fast", retry))
	require.NoError(t, l.Record(at.Add(45*24*time.Hour), "default", "fast", retry))

	buckets, err := l.Snapshot("", "2026-10-01")
	require.NoError(t, err)
	require.Equal(t, []Bucket{{
		Day: "2026-10-01", Key: "default", Alias: "fast", Provider: "mock", Model: "alpha",
		Requests: 2, Failures: 1, InputTokens: 16, CacheReadTokens: 4,
		OutputTokens: 7, ReasoningTokens: 3, EstimatedRequests: 1,
	}}, buckets)
	recent, err := l.Snapshot("2026-11-15", "2026-11-15")
	require.NoError(t, err)
	require.Len(t, recent, 1)
	require.Equal(t, 1, recent[0].Requests)
}

func TestLedgerSeparatesKeyAliasAndServedModel(t *testing.T) {
	t.Parallel()
	l, err := Open(":memory:")
	require.NoError(t, err)
	defer l.Close()
	for _, event := range []struct {
		key, alias, provider, model string
	}{
		{"default", "fast", "mock", "alpha"},
		{"default", "mock/alpha", "mock", "alpha"},
		{"default", "fast", "mock", "beta"},
		{"default", "fast", "other", "beta"},
		{"rctlsr", "fast", "mock", "alpha"},
	} {
		require.NoError(t, l.Record(time.Unix(0, 0), event.key, event.alias,
			smolllm.Attempt{Provider: event.provider, ModelName: event.model}))
	}
	buckets, err := l.Snapshot("", "1970-01-01")
	require.NoError(t, err)
	require.Len(t, buckets, 5)
	require.Equal(t, "rctlsr", buckets[4].Key, "sorted by day, then key")
}
