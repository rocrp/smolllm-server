// Package ledger aggregates per-attempt LLM usage into persistent UTC day buckets.
package ledger

import (
	"database/sql"
	"fmt"
	"os"
	"time"

	"github.com/rocry/smolllm-go/smolllm"
	_ "modernc.org/sqlite"
)

// Bucket aggregates attempts sharing a UTC day, access key name, requested
// alias, and served provider/model. Input excludes cache reads. Output includes
// the reasoning tokens reported beside it.
type Bucket struct {
	Day               string `json:"day"`
	Key               string `json:"key"`
	Alias             string `json:"alias"`
	Provider          string `json:"provider"`
	Model             string `json:"model"`
	Requests          int    `json:"requests"`
	Failures          int    `json:"failures"`
	InputTokens       int    `json:"input_tokens"`
	CacheReadTokens   int    `json:"cache_read_tokens"`
	OutputTokens      int    `json:"output_tokens"`
	ReasoningTokens   int    `json:"reasoning_tokens"`
	EstimatedRequests int    `json:"estimated_requests"`
}

type Ledger struct {
	db *sql.DB
}

func Open(path string) (*Ledger, error) {
	// The directory containing config.yaml may be shared with other users.
	if path != ":memory:" {
		f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
		if err != nil {
			return nil, fmt.Errorf("open usage ledger: %w", err)
		}
		if err := f.Close(); err != nil {
			return nil, err
		}
	}
	db, err := sql.Open("sqlite", path)
	if err != nil {
		return nil, err
	}
	// Serialize short writes on one connection. A snapshot releases it before
	// rendering HTML or writing a response to a potentially slow client.
	db.SetMaxOpenConns(1)
	_, err = db.Exec(`
		PRAGMA busy_timeout = 3000;
		PRAGMA journal_mode = WAL;
		CREATE TABLE IF NOT EXISTS bucket (
			day TEXT NOT NULL, key TEXT NOT NULL, alias TEXT NOT NULL,
			provider TEXT NOT NULL, model TEXT NOT NULL,
			requests INTEGER NOT NULL, failures INTEGER NOT NULL,
			input_tokens INTEGER NOT NULL, cache_read_tokens INTEGER NOT NULL,
			output_tokens INTEGER NOT NULL, reasoning_tokens INTEGER NOT NULL,
			estimated_requests INTEGER NOT NULL,
			PRIMARY KEY (day, key, alias, provider, model)
		) WITHOUT ROWID`)
	if err != nil {
		db.Close()
		return nil, fmt.Errorf("initialize usage ledger %q: %w", path, err)
	}
	return &Ledger{db: db}, nil
}

func (l *Ledger) Close() error { return l.db.Close() }

// Record runs at attempt completion, including retries and failed legs.
func (l *Ledger) Record(at time.Time, key, alias string, a smolllm.Attempt) error {
	return l.add(at, key, alias, a.Provider, a.ModelName, a.Failed(), a.Usage)
}

// Count records one request that carries no token usage: an image request,
// billed per image rather than per token.
func (l *Ledger) Count(at time.Time, key, alias, provider, model string, failed bool) error {
	return l.add(at, key, alias, provider, model, failed, smolllm.Usage{})
}

func (l *Ledger) add(at time.Time, key, alias, provider, model string, failed bool, u smolllm.Usage) error {
	_, err := l.db.Exec(`
		INSERT INTO bucket (day, key, alias, provider, model, requests, failures,
			input_tokens, cache_read_tokens, output_tokens, reasoning_tokens, estimated_requests)
		VALUES (?, ?, ?, ?, ?, 1, ?, ?, ?, ?, ?, ?)
		ON CONFLICT (day, key, alias, provider, model) DO UPDATE SET
			requests = requests + 1,
			failures = failures + excluded.failures,
			input_tokens = input_tokens + excluded.input_tokens,
			cache_read_tokens = cache_read_tokens + excluded.cache_read_tokens,
			output_tokens = output_tokens + excluded.output_tokens,
			reasoning_tokens = reasoning_tokens + excluded.reasoning_tokens,
			estimated_requests = estimated_requests + excluded.estimated_requests`,
		at.UTC().Format(time.DateOnly), key, alias, provider, model,
		failed, u.Input, u.CacheRead, u.Output, u.Reasoning, u.Estimated)
	return err
}

// Snapshot includes both endpoints. An empty first day selects all history.
func (l *Ledger) Snapshot(first, last string) ([]Bucket, error) {
	rows, err := l.db.Query(`
		SELECT day, key, alias, provider, model, requests, failures, input_tokens,
			cache_read_tokens, output_tokens, reasoning_tokens, estimated_requests
		FROM bucket WHERE day BETWEEN ? AND ?
		ORDER BY day, key, alias, provider, model`, first, last)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	buckets := []Bucket{}
	for rows.Next() {
		var b Bucket
		if err := rows.Scan(&b.Day, &b.Key, &b.Alias, &b.Provider, &b.Model, &b.Requests,
			&b.Failures, &b.InputTokens, &b.CacheReadTokens, &b.OutputTokens,
			&b.ReasoningTokens, &b.EstimatedRequests); err != nil {
			return nil, err
		}
		buckets = append(buckets, b)
	}
	return buckets, rows.Err()
}
