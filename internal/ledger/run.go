package ledger

import (
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// Run is what the attempt rows say of one leg lately: when it last answered,
// and the failures since.
type Run struct {
	LastOK time.Time // zero when no kept row answered
	// Failures counts the failed attempts after LastOK, First and Last when the
	// first and the last of them ended, Outcome and Status how the last did.
	Failures    int
	First, Last time.Time
	Outcome     string
	Status      int
}

// blamesLeg selects the failures that say something about the leg. Not the
// client's hang-up, nor a request the leg refused for its shape or size. Nor a
// call that named its model itself (only a raw spec has a slash): such callers,
// mostly evals, push a leg to its limits on purpose and handle that themselves.
const blamesLeg = `leg = ? AND at > ? AND outcome NOT IN ('ok', 'canceled')
	AND NOT (outcome = 'http' AND status IN (400, 413, 422)) AND instr(alias, '/') = 0`

// Run reads leg's current run of failures. Any answer ends one, also an answer
// to a call that named its model itself.
func (l *Ledger) Run(leg string) (Run, error) {
	var run Run
	var ok sql.Null[string]
	if err := l.db.QueryRow(`SELECT max(at) FROM attempt WHERE leg = ? AND outcome = 'ok'`, leg).Scan(&ok); err != nil {
		return Run{}, fmt.Errorf("read last answer of %q: %w", leg, err)
	}
	var first, last string
	var status sql.Null[int]
	err := l.db.QueryRow(`
		SELECT count(*) OVER (), min(at) OVER (), at, outcome, status FROM attempt
		WHERE `+blamesLeg+` ORDER BY at DESC LIMIT 1`, leg, ok.V).
		Scan(&run.Failures, &first, &last, &run.Outcome, &status)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return Run{}, fmt.Errorf("read failures of %q: %w", leg, err)
	}
	run.Status = status.V
	for _, field := range []struct {
		text string
		into *time.Time
	}{{ok.V, &run.LastOK}, {first, &run.First}, {last, &run.Last}} {
		if field.text == "" {
			continue
		}
		if *field.into, err = time.Parse(timeLayout, field.text); err != nil {
			return Run{}, fmt.Errorf("read attempt time of %q: %w", leg, err)
		}
	}
	return run, nil
}
