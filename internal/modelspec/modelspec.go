// Package modelspec parses the model strings the server hands to smolllm-go.
//
// A chain is a comma-separated list of `provider/model` or bare `model` entries,
// each optionally suffixed with `!effort`, a `!<duration>` time budget, or both.
// Everything after the first `/` and before the first `!` is an opaque wire model
// name.
//
// The suffixes are SERVER config syntax, not smolllm-go's: the library dropped
// `!effort` in v0.3 so a wire model name could contain any punctuation. The
// server keeps them because a fallback chain wants a different reasoning effort
// and a different wait per leg, and translates them into one
// WithLegReasoningEffort or WithLegBudgetFor option per suffixed leg.
package modelspec

import (
	"fmt"
	"strings"
	"time"
)

// EffortSeparator introduces each of a leg's suffixes: its own reasoning effort
// and its own time budget. A suffix starting with a digit or a sign is a budget;
// no effort does.
const EffortSeparator = "!"

// A leg budget outside this range is a typo: under a second no leg answers, and
// ten minutes is past any client that is still waiting.
const (
	MinBudget = time.Second
	MaxBudget = 10 * time.Minute
)

// Leg is one entry of a fallback chain.
type Leg struct {
	// Spec is the model spec smolllm-go routes on, with no effort suffix.
	Spec string
	// Effort is the leg's own reasoning effort, empty when it named none. The
	// value is lowercased here; which values a provider accepts is smolllm-go's
	// business, and it rejects an unusable one per leg at request time.
	Effort string
	// Budget is how long this leg may wait for its response to start, zero when
	// it named none.
	Budget time.Duration
}

// Chain is a parsed fallback chain, in the order the legs are tried.
type Chain struct {
	Legs []Leg
}

// Model renders the chain for WithModel: every spec, comma-joined, with the
// suffixes taken off.
func (c Chain) Model() string {
	specs := make([]string, 0, len(c.Legs))
	for _, leg := range c.Legs {
		specs = append(specs, leg.Spec)
	}
	return strings.Join(specs, ",")
}

// Parse splits a chain into its legs and their per-leg efforts and budgets.
func Parse(chain string) (Chain, error) {
	if strings.TrimSpace(chain) == "" {
		return Chain{}, fmt.Errorf("model must not be empty")
	}

	entries := strings.Split(chain, ",")
	parsed := Chain{Legs: make([]Leg, 0, len(entries))}
	seenLegs := make(map[string]Leg, len(entries))

	for _, entry := range entries {
		leg, err := parseLeg(strings.TrimSpace(entry), chain)
		if err != nil {
			return Chain{}, err
		}
		// smolllm-go keys per-leg overrides by spec, so one spec cannot run two
		// ways in the same chain. Rejecting beats keeping the last one and quietly
		// changing what the other leg does.
		if previous, seen := seenLegs[leg.Spec]; seen {
			if previous.Effort != leg.Effort {
				return Chain{}, fmt.Errorf(
					"model %q gives %q two different efforts (%q and %q); "+
						"a spec repeated in one chain must carry the same effort on every leg",
					chain, leg.Spec, previous.Effort, leg.Effort)
			}
			if previous.Budget != leg.Budget {
				return Chain{}, fmt.Errorf(
					"model %q gives %q two different budgets; "+
						"a spec repeated in one chain must carry the same budget on every leg",
					chain, leg.Spec)
			}
		}
		seenLegs[leg.Spec] = leg
		parsed.Legs = append(parsed.Legs, leg)
	}
	return parsed, nil
}

func parseLeg(entry, chain string) (Leg, error) {
	if entry == "" {
		return Leg{}, fmt.Errorf("model %q has an empty entry in its fallback chain", chain)
	}

	parts := strings.Split(entry, EffortSeparator)
	leg := Leg{Spec: strings.TrimSpace(parts[0])}
	if leg.Spec == "" {
		return Leg{}, fmt.Errorf("model entry %q has no model before its %q suffix", entry, EffortSeparator)
	}

	for _, suffix := range parts[1:] {
		suffix = strings.ToLower(strings.TrimSpace(suffix))
		switch {
		case suffix == "":
			return Leg{}, fmt.Errorf(
				"model entry %q has a %q with no effort after it", entry, EffortSeparator)
		case strings.ContainsRune("0123456789+-.", rune(suffix[0])):
			if leg.Budget != 0 {
				return Leg{}, fmt.Errorf("model entry %q names more than one budget", entry)
			}
			budget, err := time.ParseDuration(suffix)
			if err != nil || budget < MinBudget || budget > MaxBudget {
				return Leg{}, fmt.Errorf(
					"model entry %q: budget %q must be a duration from %s to %s, such as 30s",
					entry, suffix, MinBudget, MaxBudget)
			}
			leg.Budget = budget
		default:
			if leg.Effort != "" {
				return Leg{}, fmt.Errorf("model entry %q names more than one effort", entry)
			}
			leg.Effort = suffix
		}
	}
	return leg, nil
}

// Validate reports a malformed chain without keeping the parse.
func Validate(chain string) error {
	_, err := Parse(chain)
	return err
}
