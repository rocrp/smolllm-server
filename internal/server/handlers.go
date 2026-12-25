package server

import (
	"encoding/json"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/rocry/smolllm-go/smolllm"
	"github.com/rocry/smolllm-server/internal/alert"
	"github.com/rocry/smolllm-server/internal/apierr"
	"github.com/rocry/smolllm-server/internal/config"
	"github.com/rocry/smolllm-server/internal/ledger"
	"github.com/rocry/smolllm-server/internal/llm"
)

type handlers struct {
	store  *config.Store
	logger *slog.Logger
	ledger *ledger.Ledger
	// client is built once and shared: it owns the key/endpoint balancer, so a
	// per-request client would restart key rotation on every call.
	client *smolllm.Client
	// alerts turns a run of failed calls, Dial failures or fallbacks into one Notice.
	alerts *alert.Watcher
}

// cfg returns the current config snapshot. Always call this — never cache
// the result across request boundaries — so SIGHUP reloads take effect.
func (h *handlers) cfg() *config.Config { return h.store.Get() }

func (h *handlers) health(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	_ = json.NewEncoder(w).Encode(map[string]string{"status": "ok"})
}

// badRequest writes an OpenAI-style 400.
func badRequest(w http.ResponseWriter, message string) {
	apierr.Write(w, http.StatusBadRequest, "invalid_request", "invalid_request_error", message)
}

// writeFailure reports a turn that produced no answer. smolllm-go classifies
// each failed leg, so the status says whether the caller or the provider has to
// change something.
func (h *handlers) writeFailure(w http.ResponseWriter, note *requestNote, msg *smolllm.AssistantMessage) {
	failure := llm.FailureFor(msg)
	h.observeFailure(note, failure)
	apierr.Write(w, failure.Status, failure.Code, failure.Kind, failure.Message)
}

// observeFailure hands a failed call to the alert Watcher when the upstream is
// to blame: a 5xx. A 4xx is the caller's request and a 499 the caller hanging up.
func (h *handlers) observeFailure(note *requestNote, failure llm.Failure) {
	if failure.Status < http.StatusInternalServerError {
		return
	}
	h.alerts.Fail(alert.Failure{
		At: time.Now(), Key: note.key, Alias: note.alias, Status: failure.Status, Message: failure.Message,
	})
}

// callHook observes each leg of one call as it ends: the Ledger counts it and
// keeps it as a row, and the call's first Dial failure on each provider counts
// toward that provider's Episode, whether or not the chain recovers. When a leg
// answers, every other leg that failed earlier in the call counts one fallback
// toward its own Episode (Dial failures excepted: their provider already counts
// them), and the answering leg may close its own. Legs of one call run one after
// another, so the per-call state needs no lock.
func (h *handlers) callHook(note *requestNote, alias string) func(smolllm.Attempt) {
	// Copied now: the hook runs on the chain's goroutine.
	id, key := note.id, note.key
	dialed := map[string]bool{}
	var failed []alert.Fallback
	return func(attempt smolllm.Attempt) {
		now := time.Now()
		if err := h.ledger.Record(now, key, alias, attempt); err != nil {
			h.logger.Error("record usage failed", "key", key, "alias", alias, "error", err)
		}
		h.ledger.Log(attemptRow(now, id, key, alias, attempt))
		leg := attempt.Model // provider/model, as the `leg failed` log line names it
		if !attempt.Failed() {
			h.alerts.Answered(leg, now)
			h.fellBack(failed, leg, attempt.Provider, now)
			return
		}
		if attempt.Err.Disposition == smolllm.DispositionAbort {
			return
		}
		if !llm.IsDialFailure(attempt.Err) {
			i := slices.IndexFunc(failed, func(f alert.Fallback) bool { return f.From == leg })
			if i < 0 {
				i = len(failed)
				failed = append(failed, alert.Fallback{Key: key, Alias: alias, From: leg})
			}
			failed[i].Message = attempt.Err.Error()
			return
		}
		if dialed[attempt.Provider] {
			return
		}
		dialed[attempt.Provider] = true
		h.alerts.Unreachable(alert.DialFailure{
			At: now, Key: key, Alias: alias, Provider: attempt.Provider, Message: attempt.Err.Error(),
		})
	}
}

// attemptRow is the Ledger row of one finished chat or embedding attempt.
func attemptRow(at time.Time, id, key, alias string, a smolllm.Attempt) ledger.Attempt {
	row := ledger.Attempt{
		At: at, RequestID: id, Key: key, Alias: alias, Leg: a.Model,
		Outcome: llm.OutcomeOK, Status: 0, FirstOutput: a.TTFT, Duration: a.Duration,
		InputTokens: a.Usage.Input, CacheReadTokens: a.Usage.CacheRead,
		OutputTokens: a.Usage.Output, ReasoningTokens: a.Usage.Reasoning,
		Estimated: a.Usage.Estimated,
	}
	if !a.Failed() {
		return row
	}
	row.Status = a.Err.StatusCode
	switch {
	case a.Provider == "":
		// Never sent: only the error knows which leg it was.
		row.Leg, row.Outcome = a.Err.Model, llm.OutcomeSetup
	case row.Status > 0:
		row.Outcome = llm.OutcomeHTTP
	default:
		row.Outcome = llm.OutcomeOf(a.Err)
	}
	return row
}

// fellBack counts each leg that failed before leg `to` answered the call. With
// alert.paid set only a call that landed on a paid provider (or
// smolayer/<channel>) counts; empty, every fallback does.
func (h *handlers) fellBack(failed []alert.Fallback, to, provider string, at time.Time) {
	paidList := h.cfg().Alert.Paid
	paid := isPaidLeg(paidList, provider, to)
	if len(paidList) > 0 && !paid {
		return
	}
	for _, f := range failed {
		if f.From == to {
			continue // the same leg answered on a retry: not a fallback
		}
		f.At, f.To, f.Paid = at, to, paid
		h.alerts.FellBack(f)
	}
}

func isPaidLeg(paidList []string, provider, leg string) bool {
	if slices.Contains(paidList, provider) {
		return true
	}
	if provider == config.ImageProvider {
		model := strings.TrimPrefix(leg, config.ImageProvider+"/")
		if channel, _, ok := strings.Cut(model, "/"); ok {
			return slices.Contains(paidList, config.ImageProvider+"/"+channel)
		}
	}
	return false
}

// upstreamError writes an OpenAI-style 502 for a call that still reports failure
// as a Go error, which since v0.3 means embeddings only.
func upstreamError(w http.ResponseWriter, err error) {
	apierr.Write(w, http.StatusBadGateway, "upstream_error", "api_error", err.Error())
}
