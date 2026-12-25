package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/rocry/smolllm-server/internal/alert"
	"github.com/rocry/smolllm-server/internal/apierr"
	"github.com/rocry/smolllm-server/internal/config"
	"github.com/rocry/smolllm-server/internal/ledger"
	"github.com/rocry/smolllm-server/internal/llm"
)

const (
	// maxGenerationRequestBytes caps a generations body: an image prompt is text.
	maxGenerationRequestBytes = 1 << 20
	// maxEditRequestBytes is smolayer's own inbound bound. An edit body carries up
	// to 40 MiB of decoded reference bytes as base64 data URLs.
	maxEditRequestBytes = 64 << 20
	// maxImageReplyBytes is smolayer's own bound on an image reply. A larger one
	// is refused, never relayed truncated.
	maxImageReplyBytes = 64 << 20
)

// imageOperation is one smolayer images route the front door relays: its name
// under /v1/images/ and the inbound body bound.
type imageOperation struct {
	name         string
	maxBodyBytes int64
}

var (
	imageGenerations = imageOperation{name: "generations", maxBodyBytes: maxGenerationRequestBytes}
	imageEdits       = imageOperation{name: "edits", maxBodyBytes: maxEditRequestBytes}
)

// images forwards one image request along the ordered smolayer legs of its
// alias. Only `model` is rewritten; smolayer owns validation of every other
// field. A leg is never retried, and the next leg is tried only on a narrow
// allowlist of pre-execution rejections (never on unknown results, timeouts,
// shared capacity exhaustion, or non-JSON bodies). Bodies are JSON on both
// routes; edits carry references as `images` data URLs.
func (h *handlers) images(op imageOperation) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) { h.relayImages(w, r, op) }
}

func (h *handlers) relayImages(w http.ResponseWriter, r *http.Request, op imageOperation) {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, op.maxBodyBytes))
	if err != nil {
		if _, tooLarge := errors.AsType[*http.MaxBytesError](err); tooLarge {
			apierr.Write(w, http.StatusRequestEntityTooLarge, "request_too_large", "invalid_request_error",
				fmt.Sprintf("request body exceeds %d bytes", op.maxBodyBytes))
			return
		}
		badRequest(w, fmt.Sprintf("invalid request body: %v", err))
		return
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(body, &fields); err != nil {
		badRequest(w, fmt.Sprintf("invalid request body: %v", err))
		return
	}
	var alias string
	if raw, ok := fields["model"]; ok {
		if err := json.Unmarshal(raw, &alias); err != nil {
			badRequest(w, "model must be a string")
			return
		}
	}
	if strings.TrimSpace(alias) == "" {
		badRequest(w, "model is required")
		return
	}
	specs, ok := h.cfg().ImageModels(alias)
	if !ok {
		badRequest(w, fmt.Sprintf("%q is not an image alias; /v1/images/%s takes only the names under image_aliases", alias, op.name))
		return
	}

	note := noteFor(r)
	note.alias, note.model = alias, specs[0]

	baseURL, apiKey := os.Getenv(envSmolayerBaseURL), os.Getenv(envSmolayerAPIKey)
	if strings.TrimSpace(baseURL) == "" || strings.TrimSpace(apiKey) == "" {
		apierr.Write(w, http.StatusInternalServerError, "internal_error", "server_error",
			fmt.Sprintf("%s and %s must be set to serve images", envSmolayerBaseURL, envSmolayerAPIKey))
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), h.cfg().Server.ImageTimeout)
	defer cancel()
	endpoint := imagesEndpoint(baseURL, op)
	authHeader := "Bearer " + strings.TrimSpace(apiKey)
	requestID := r.Header.Get("X-Request-ID")

	var failed []alert.Fallback
	for i, spec := range specs {
		note.model = spec
		model := strings.TrimPrefix(spec, config.ImageProvider+"/")
		start := time.Now()
		reply, status, contentType, err := h.callImageLeg(ctx, endpoint, authHeader, requestID, fields, model)
		h.countImage(note, model, err != nil || status < 200 || status > 299)
		h.logImage(note, spec, start, status, err)
		if err != nil {
			if r.Context().Err() == nil {
				var op *net.OpError
				if errors.As(err, &op) && op.Op == "dial" {
					h.alerts.Unreachable(alert.DialFailure{
						At: time.Now(), Key: note.key, Alias: alias, Provider: config.ImageProvider, Message: err.Error(),
					})
				} else {
					failStatus := http.StatusBadGateway
					if errors.Is(err, context.DeadlineExceeded) {
						failStatus = http.StatusGatewayTimeout
					}
					h.alerts.Fail(alert.Failure{
						At: time.Now(), Key: note.key, Alias: alias, Status: failStatus, Message: err.Error(),
					})
				}
			}
			h.writeImageTransportFailure(w, r, err)
			return
		}

		if status >= 200 && status <= 299 {
			now := time.Now()
			h.alerts.Answered(spec, now)
			h.fellBack(failed, spec, config.ImageProvider, now)
			writeImageReply(w, status, contentType, reply, h.logger)
			return
		}

		apiErr, parsed := parseImageError(reply)
		if i+1 < len(specs) && parsed && canFallbackImage(status, apiErr) && ctx.Err() == nil {
			msg := fmt.Sprintf("HTTP %d (%s): %s", status, apiErr.Type, apiErr.Message)
			failed = append(failed, alert.Fallback{Key: note.key, Alias: alias, From: spec, Message: msg})
			h.logger.Warn("image leg failed safely, trying next leg",
				"alias", alias, "from", spec, "to", specs[i+1],
				"status", status, "error_type", apiErr.Type, "error_code", apiErr.Code, "error", apiErr.Message)
			continue
		}

		if status >= http.StatusInternalServerError {
			msg := string(reply)
			if parsed && apiErr.Message != "" {
				msg = apiErr.Message
			}
			h.alerts.Fail(alert.Failure{
				At: time.Now(), Key: note.key, Alias: alias, Status: status, Message: msg,
			})
		}
		writeImageReply(w, status, contentType, reply, h.logger)
		return
	}
}

func (h *handlers) callImageLeg(
	ctx context.Context, endpoint, authHeader, requestID string, fields map[string]json.RawMessage, model string,
) (reply []byte, status int, contentType string, err error) {
	fields["model"], _ = json.Marshal(model)
	forward, err := json.Marshal(fields)
	if err != nil {
		return nil, 0, "", err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(forward))
	if err != nil {
		return nil, 0, "", err
	}
	req.Header.Set("Authorization", authHeader)
	req.Header.Set("Content-Type", "application/json")
	if requestID != "" {
		req.Header.Set("X-Request-ID", requestID)
	}
	return roundTripBounded(req)
}

func writeImageReply(w http.ResponseWriter, status int, contentType string, reply []byte, logger interface{ Warn(string, ...any) }) {
	if contentType == "" {
		contentType = "application/json"
	}
	w.Header().Set("Content-Type", contentType)
	w.WriteHeader(status)
	if _, err := w.Write(reply); err != nil {
		logger.Warn("write images response failed", "error", err)
	}
}

type imageAPIError struct {
	Type    string `json:"type"`
	Code    string `json:"code"`
	Message string `json:"message"`
}

func parseImageError(body []byte) (imageAPIError, bool) {
	var envelope struct {
		Error *imageAPIError `json:"error"`
	}
	if err := json.Unmarshal(body, &envelope); err != nil || envelope.Error == nil {
		return imageAPIError{}, false
	}
	return *envelope.Error, true
}

// canFallbackImage returns true only for smolayer rejections guaranteed to
// have happened before generation consumed quota on the failed leg.
func canFallbackImage(status int, apiErr imageAPIError) bool {
	if apiErr.Code != "" {
		// Excludes image_capacity_exhausted (shared semaphore across providers),
		// image_result_unknown, image_upstream_contract_error, image_refused,
		// image_timeout, and any unknown future code.
		return false
	}
	switch status {
	case http.StatusTooManyRequests:
		return apiErr.Type == "rate_limit_error"
	case http.StatusUnauthorized:
		return apiErr.Type == "authentication_error"
	case http.StatusForbidden, http.StatusNotFound, http.StatusServiceUnavailable:
		return apiErr.Type == "upstream_error"
	default:
		return false
	}
}

// countImage records one request that reached smolayer in the Ledger, in the
// bucket a chat leg on the same smolayer model would use. A failure is any
// request the client gets no 2xx for, so it may still have been billed. Alerts
// do not see image requests. A failed write is logged and changes no reply.
func (h *handlers) countImage(note *requestNote, model string, failed bool) {
	if err := h.ledger.Count(time.Now(), note.key, note.alias, config.ImageProvider, model, failed); err != nil {
		h.logger.Error("record usage failed", "key", note.key, "alias", note.alias, "error", err)
	}
}

// logImage keeps one image leg attempt as a Ledger row. It has no first output
// and no tokens: the reply arrives whole and is billed per image.
func (h *handlers) logImage(note *requestNote, spec string, start time.Time, status int, err error) {
	outcome := llm.OutcomeOK
	switch {
	case err != nil:
		outcome = llm.OutcomeOf(err)
	case status < 200 || status > 299:
		outcome = llm.OutcomeHTTP
	}
	now := time.Now()
	h.ledger.Log(ledger.Attempt{
		At: now, RequestID: note.id, Key: note.key, Alias: note.alias, Leg: spec,
		Outcome: outcome, Status: status, Duration: now.Sub(start),
	})
}

var errImageReplyTooLarge = fmt.Errorf("smolayer reply exceeds %d MiB", maxImageReplyBytes>>20)

func roundTripBounded(req *http.Request) (reply []byte, status int, contentType string, err error) {
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, 0, "", err
	}
	defer resp.Body.Close()
	reply, err = io.ReadAll(io.LimitReader(resp.Body, maxImageReplyBytes+1))
	if err != nil {
		return nil, 0, "", err
	}
	if len(reply) > maxImageReplyBytes {
		return nil, 0, "", errImageReplyTooLarge
	}
	return reply, resp.StatusCode, resp.Header.Get("Content-Type"), nil
}

// writeImageTransportFailure reports a call that produced no reply from smolayer
// at all; a reply of any status, errors included, is relayed instead.
func (h *handlers) writeImageTransportFailure(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case r.Context().Err() != nil:
		noteFor(r).status = llm.StatusClientClosedRequest
		w.WriteHeader(llm.StatusClientClosedRequest)
	case errors.Is(err, context.DeadlineExceeded):
		apierr.Write(w, http.StatusGatewayTimeout, "image_timeout", "api_error",
			fmt.Sprintf("image request exceeded server.image_timeout (%s)", h.cfg().Server.ImageTimeout))
	default:
		apierr.Write(w, http.StatusBadGateway, "upstream_error", "api_error", err.Error())
	}
}

const (
	envSmolayerBaseURL = "SMOLAYER_BASE_URL"
	envSmolayerAPIKey  = "SMOLAYER_API_KEY"
)

var versionSuffix = regexp.MustCompile(`/v\d+$`)

// imagesEndpoint builds smolayer's URL the way smolllm-go builds its chat one:
// a base ending in a version segment gets the path appended, any other base
// gets /v1 first.
func imagesEndpoint(baseURL string, op imageOperation) string {
	base := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if !versionSuffix.MatchString(base) {
		base += "/v1"
	}
	return base + "/images/" + op.name
}
