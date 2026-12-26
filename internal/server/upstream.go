package server

import (
	"encoding/json"
	"maps"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/rocry/smolllm-server/internal/config"
	"github.com/rocry/smolllm-server/internal/ledger"
	"github.com/rocry/smolllm-server/internal/modelspec"
)

const (
	// A leg is failing once this many attempts in a row failed over at least
	// failingSpan: a rate limit that lasts ten seconds is not an outage, and the
	// retries of one call are not three failures.
	failingRun  = 3
	failingSpan = 5 * time.Minute
	// staleAfter is how long a failing leg may go untried before nobody can say
	// whether it still fails.
	staleAfter = 24 * time.Hour
)

// The states of an Upstream. Unknown is no news, never a recovery.
const (
	upstreamOK       = "ok"
	upstreamDegraded = "degraded"
	upstreamUnknown  = "unknown"
)

// upstreamHealth names no alias, leg or error text: the route takes no key.
type upstreamHealth struct {
	Status   string `json:"status"`
	Upstream string `json:"upstream"`
	// The rest describes the longest run of failures behind a degraded status.
	Failures   int    `json:"failures,omitempty"`
	Since      string `json:"since,omitempty"`
	Outcome    string `json:"outcome,omitempty"`
	LastStatus int    `json:"last_status,omitempty"`
}

// upstreamOf names whose service a leg uses: the provider, or behind smolayer
// the Provider it adapts. The `gemini-*` providers are several keys to one API.
func upstreamOf(leg string) string {
	provider, model, _ := strings.Cut(leg, "/")
	if provider == config.ImageProvider {
		provider, _, _ = strings.Cut(model, "/")
	}
	if strings.HasPrefix(provider, "gemini-") {
		return "gemini"
	}
	return provider
}

// upstreamLegs lists the legs of every alias that use upstream. A leg no alias
// names any more says nothing about today.
func upstreamLegs(cfg *config.Config, upstream string) []string {
	legs := map[string]bool{}
	for _, aliases := range []map[string]string{cfg.Aliases, cfg.ImageAliases} {
		for _, spec := range aliases {
			chain, err := modelspec.Parse(spec)
			if err != nil {
				continue // Validate refused it at load
			}
			for _, leg := range chain.Legs {
				if upstreamOf(leg.Spec) == upstream {
					legs[leg.Spec] = true
				}
			}
		}
	}
	return slices.Sorted(maps.Keys(legs))
}

// judge reads the legs' last real attempts. One failing leg degrades the
// Upstream, since its other models can answer while that one is out.
func judge(upstream string, runs []ledger.Run, now time.Time) upstreamHealth {
	health := upstreamHealth{Status: upstreamUnknown, Upstream: upstream}
	var answered time.Time
	for _, run := range runs {
		if run.LastOK.After(answered) {
			answered = run.LastOK
		}
	}
	if !answered.IsZero() {
		health.Status = upstreamOK
	}
	for _, run := range runs {
		if run.Failures < failingRun || run.Last.Sub(run.First) < failingSpan {
			continue
		}
		if now.Sub(run.Last) >= staleAfter {
			if health.Status == upstreamOK && !answered.After(run.Last) {
				health.Status = upstreamUnknown
			}
			continue
		}
		if health.Status != upstreamDegraded || run.Failures > health.Failures {
			health = upstreamHealth{
				Status: upstreamDegraded, Upstream: upstream, Failures: run.Failures,
				Since: run.First.Format(time.RFC3339), Outcome: run.Outcome, LastStatus: run.Status,
			}
		}
	}
	return health
}

// upstreamHealthz serves GET /healthz/{upstream}: 200 ok or unknown, 503
// degraded, 404 for a name no alias uses.
func (h *handlers) upstreamHealthz(w http.ResponseWriter, r *http.Request) {
	upstream := r.PathValue("upstream")
	legs := upstreamLegs(h.cfg(), upstream)
	if len(legs) == 0 {
		http.Error(w, "no alias uses this upstream", http.StatusNotFound)
		return
	}
	runs := make([]ledger.Run, 0, len(legs))
	for _, leg := range legs {
		run, err := h.ledger.Run(leg)
		if err != nil {
			h.logger.Error("upstream health unavailable", "leg", leg, "error", err)
			http.Error(w, "upstream health unavailable", http.StatusInternalServerError)
			return
		}
		runs = append(runs, run)
	}
	health := judge(upstream, runs, time.Now())
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	if health.Status == upstreamDegraded {
		w.WriteHeader(http.StatusServiceUnavailable)
	}
	_ = json.NewEncoder(w).Encode(health)
}
