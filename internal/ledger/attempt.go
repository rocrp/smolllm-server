package ledger

import (
	"database/sql"
	"errors"
	"time"
)

// DefaultRetention is how long an attempt row is kept when nothing else says.
const DefaultRetention = 90 * 24 * time.Hour

const (
	// attemptQueue bounds the rows waiting for the writer; past it they are
	// dropped and logged rather than holding a request.
	attemptQueue = 1024
	// expireEvery is how often expired rows are removed, after once at Open.
	expireEvery = time.Hour
	// timeLayout is fixed width, so times compare and sort as text, and matches
	// SQLite's strftime('%Y-%m-%dT%H:%M:%fZ').
	timeLayout = "2006-01-02T15:04:05.000Z"
)

const attemptSchema = `
	CREATE TABLE IF NOT EXISTS attempt (
		at TEXT NOT NULL, request_id TEXT NOT NULL, key TEXT NOT NULL,
		alias TEXT NOT NULL, leg TEXT NOT NULL, outcome TEXT NOT NULL,
		status INTEGER, first_output_ms INTEGER, duration_ms INTEGER NOT NULL,
		input_tokens INTEGER NOT NULL, cache_read_tokens INTEGER NOT NULL,
		output_tokens INTEGER NOT NULL, reasoning_tokens INTEGER NOT NULL,
		estimated INTEGER NOT NULL
	);
	CREATE INDEX IF NOT EXISTS attempt_at ON attempt (at);
	CREATE INDEX IF NOT EXISTS attempt_leg ON attempt (leg, at)`

// Attempt is one try of one leg, kept as one row until it expires. It carries no
// prompt, reply, key or error text.
type Attempt struct {
	At        time.Time // when the attempt ended
	RequestID string
	Key       string // the access key's name
	Alias     string
	Leg       string // provider/model
	Outcome   string
	// Status is the HTTP status the leg answered with, 0 when none is known.
	Status int
	// FirstOutput is zero or less when no output arrived, or for a call that
	// does not stream; Duration covers the whole attempt.
	FirstOutput, Duration                                       time.Duration
	InputTokens, CacheReadTokens, OutputTokens, ReasoningTokens int
	Estimated                                                   bool
}

// Log queues one attempt row and returns at once. A row that cannot be written
// is logged and lost.
func (l *Ledger) Log(a Attempt) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.closed {
		l.logWriteError(a, errors.New("ledger is closed"))
		return
	}
	select {
	case l.queue <- a:
	default:
		l.logWriteError(a, errors.New("writer queue is full"))
	}
}

// writeAttempts is the one goroutine that inserts and expires rows. It returns
// once Close has closed the queue and the rows already in it are written.
func (l *Ledger) writeAttempts() {
	defer close(l.done)
	l.expire()
	ticker := time.NewTicker(expireEvery)
	defer ticker.Stop()
	for {
		select {
		case a, open := <-l.queue:
			if !open {
				return
			}
			if err := l.insert(a); err != nil {
				l.logWriteError(a, err)
			}
		case <-ticker.C:
			l.expire()
		}
	}
}

func (l *Ledger) insert(a Attempt) error {
	_, err := l.db.Exec(`
		INSERT INTO attempt (at, request_id, key, alias, leg, outcome, status,
			first_output_ms, duration_ms, input_tokens, cache_read_tokens,
			output_tokens, reasoning_tokens, estimated)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		a.At.UTC().Format(timeLayout), a.RequestID, a.Key, a.Alias, a.Leg, a.Outcome,
		sql.Null[int]{V: a.Status, Valid: a.Status > 0},
		sql.Null[int64]{V: a.FirstOutput.Milliseconds(), Valid: a.FirstOutput > 0},
		a.Duration.Milliseconds(), a.InputTokens, a.CacheReadTokens,
		a.OutputTokens, a.ReasoningTokens, a.Estimated)
	return err
}

func (l *Ledger) expire() {
	keep := l.retention()
	if keep <= 0 {
		keep = DefaultRetention
	}
	cutoff := time.Now().Add(-keep).UTC().Format(timeLayout)
	if _, err := l.db.Exec(`DELETE FROM attempt WHERE at < ?`, cutoff); err != nil {
		l.logger.Error("expire attempt rows failed", "error", err)
	}
}

func (l *Ledger) logWriteError(a Attempt, err error) {
	l.logger.Error("record attempt failed", "key", a.Key, "alias", a.Alias, "leg", a.Leg, "error", err)
}
