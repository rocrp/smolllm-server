package server

import (
	"encoding/json"
	"log/slog"
	"net/http"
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
	// alerts turns repeated failed calls of one alias into one Notice.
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

// callHook observes each leg of one call as it ends: the Ledger records it, and
// the call's first Dial failure on each provider counts toward that provider's
// Episode, whether or not the chain recovers. Legs of one call run one after
// another, so the per-call set needs no lock.
func (h *handlers) callHook(key, alias string) func(smolllm.Attempt) {
	dialed := map[string]bool{}
	return func(attempt smolllm.Attempt) {
		if err := h.ledger.Record(time.Now(), key, alias, attempt); err != nil {
			h.logger.Error("record usage failed", "key", key, "alias", alias, "error", err)
		}
		if dialed[attempt.Provider] || !llm.IsDialFailure(attempt.Err) {
			return
		}
		dialed[attempt.Provider] = true
		h.alerts.Unreachable(alert.DialFailure{
			At: time.Now(), Key: key, Alias: alias, Provider: attempt.Provider, Message: attempt.Err.Error(),
		})
	}
}

// upstreamError writes an OpenAI-style 502 for a call that still reports failure
// as a Go error, which since v0.3 means embeddings only.
func upstreamError(w http.ResponseWriter, err error) {
	apierr.Write(w, http.StatusBadGateway, "upstream_error", "api_error", err.Error())
}
