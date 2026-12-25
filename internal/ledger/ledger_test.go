package ledger

import (
	"database/sql"
	"log/slog"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/rocry/smolllm-go/smolllm"
	"github.com/stretchr/testify/require"
)

func TestLedgerSurvivesRestartAndAccumulatesRetries(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "stats.db")
	l, err := Open(path, nil, nil)
	require.NoError(t, err)
	at := time.Date(2026, 10, 2, 7, 0, 0, 0, time.FixedZone("SGT", 8*3600))
	failed := smolllm.Attempt{
		Provider: "mock", ModelName: "alpha", Err: &smolllm.LegError{StatusCode: 429},
		Usage: smolllm.Usage{Input: 5, Estimated: true},
	}
	require.NoError(t, l.Record(at, "default", "fast", failed))
	require.NoError(t, l.Close())

	l, err = Open(path, nil, nil)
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
	l, err := Open(":memory:", nil, nil)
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

// A stats.db from before attempt rows opens with its totals intact, and rows
// older than the retention are gone at the next start.
func TestOldDatabaseKeepsItsDataAndAttemptRowsExpire(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "stats.db")
	old, err := sql.Open("sqlite", path)
	require.NoError(t, err)
	_, err = old.Exec(`
		CREATE TABLE bucket (
			day TEXT NOT NULL, key TEXT NOT NULL, alias TEXT NOT NULL,
			provider TEXT NOT NULL, model TEXT NOT NULL,
			requests INTEGER NOT NULL, failures INTEGER NOT NULL,
			input_tokens INTEGER NOT NULL, cache_read_tokens INTEGER NOT NULL,
			output_tokens INTEGER NOT NULL, reasoning_tokens INTEGER NOT NULL,
			estimated_requests INTEGER NOT NULL,
			PRIMARY KEY (day, key, alias, provider, model)
		) WITHOUT ROWID;
		INSERT INTO bucket VALUES ('2026-10-01', 'default', 'fast', 'mock', 'alpha', 3, 1, 5, 0, 7, 0, 0)`)
	require.NoError(t, err)
	require.NoError(t, old.Close())

	week := func() time.Duration { return 7 * 24 * time.Hour }
	l, err := Open(path, week, nil)
	require.NoError(t, err)
	l.Log(Attempt{At: time.Now().Add(-8 * 24 * time.Hour), RequestID: "old"})
	l.Log(Attempt{At: time.Now().Add(-6 * 24 * time.Hour), RequestID: "kept"})
	require.NoError(t, l.Close())
	l, err = Open(path, week, nil)
	require.NoError(t, err)
	buckets, err := l.Snapshot("", "2026-10-01")
	require.NoError(t, err)
	require.Len(t, buckets, 1)
	require.Equal(t, 3, buckets[0].Requests)
	require.NoError(t, l.Close())

	db, err := sql.Open("sqlite", path)
	require.NoError(t, err)
	defer db.Close()
	var ids string
	require.NoError(t, db.QueryRow(`SELECT group_concat(request_id) FROM attempt`).Scan(&ids))
	require.Equal(t, "kept", ids)
}

// A row that cannot be written is logged; Log itself never fails or blocks.
func TestFailedAttemptWriteIsLogged(t *testing.T) {
	t.Parallel()
	var logs strings.Builder
	l, err := Open(filepath.Join(t.TempDir(), "stats.db"), nil, slog.New(slog.NewTextHandler(&logs, nil)))
	require.NoError(t, err)
	_, err = l.db.Exec(`DROP TABLE attempt`)
	require.NoError(t, err)
	l.Log(Attempt{At: time.Now(), Leg: "mock/alpha"})
	require.NoError(t, l.Close())
	l.Log(Attempt{At: time.Now(), Leg: "mock/late"})
	require.Contains(t, logs.String(), `msg="record attempt failed"`)
	require.Contains(t, logs.String(), "no such table")
	require.Contains(t, logs.String(), "ledger is closed")
}
