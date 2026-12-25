package server

import (
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/rocry/smolllm-go/smolllm"
	"github.com/rocry/smolllm-server/internal/config"
	"github.com/rocry/smolllm-server/internal/ledger"
	"github.com/stretchr/testify/require"
)

func TestStats_AggregatesChatAndEmbeddingAttempts(t *testing.T) {
	ts, _ := newTestRig(t, false, nil)

	requests := []struct {
		path string
		body string
	}{
		{path: "/v1/chat/completions", body: `{"model":"fast","messages":[{"role":"user","content":"hi"}]}`},
		{path: "/v1/chat/completions", body: `{"model":"fast","stream":true,"messages":[{"role":"user","content":"hi"}]}`},
		{path: "/v1/chat/completions", body: `{"model":"mock/marvin-7b","messages":[{"role":"user","content":"hi"}]}`},
		{path: "/v1/embeddings", body: `{"model":"fast","input":"hi"}`},
	}
	for _, request := range requests {
		req, err := http.NewRequest(http.MethodPost, ts.URL+request.path, strings.NewReader(request.body))
		require.NoError(t, err)
		req.Header.Set("Authorization", "Bearer rocry")
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		require.NoError(t, err)
		defer resp.Body.Close()
		require.Equal(t, http.StatusOK, resp.StatusCode)
		_, err = io.Copy(io.Discard, resp.Body)
		require.NoError(t, err)
	}

	unauthorized, err := http.Get(ts.URL + "/stats")
	require.NoError(t, err)
	defer unauthorized.Body.Close()
	require.Equal(t, http.StatusUnauthorized, unauthorized.StatusCode)

	req, err := http.NewRequest(http.MethodGet, ts.URL+"/stats", nil)
	require.NoError(t, err)
	req.Header.Set("Authorization", "Bearer rocry")
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode)

	var out struct {
		Buckets []ledger.Bucket `json:"buckets"`
	}
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&out))
	require.Len(t, out.Buckets, 2)
	day := out.Buckets[0].Day
	require.Equal(t, []ledger.Bucket{
		{
			Day:          day,
			Key:          "default",
			Alias:        "fast",
			Provider:     "mock",
			Model:        "marvin-7b",
			Requests:     3,
			InputTokens:  8,
			OutputTokens: 2,
		},
		{
			Day:          day,
			Key:          "default",
			Alias:        "mock/marvin-7b",
			Provider:     "mock",
			Model:        "marvin-7b",
			Requests:     1,
			InputTokens:  3,
			OutputTokens: 1,
		},
	}, out.Buckets)
}

func TestStats_RecordsFailedAttempt(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "denied", http.StatusUnauthorized)
	}))
	t.Cleanup(upstream.Close)
	t.Setenv("MOCK_BASE_URL", upstream.URL)
	t.Setenv("MOCK_API_KEY", "secret-mock-key")

	cfg := &config.Config{
		Server:  config.ServerConfig{Bind: "127.0.0.1:0", AccessKey: "rocry", LogLevel: "warn"},
		Aliases: map[string]string{"fast": "mock/marvin-7b"},
	}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	srv := newTestServer(t, config.NewStore("", cfg), logger)
	ts := httptest.NewServer(srv.HTTP.Handler)
	t.Cleanup(ts.Close)

	requests := []struct {
		path string
		body string
	}{
		{path: "/v1/chat/completions", body: `{"model":"fast","messages":[{"role":"user","content":"hi"}]}`},
		{path: "/v1/embeddings", body: `{"model":"fast","input":"hi"}`},
	}
	for _, request := range requests {
		failedReq, err := http.NewRequest(http.MethodPost, ts.URL+request.path, strings.NewReader(request.body))
		require.NoError(t, err)
		failedReq.Header.Set("Authorization", "Bearer rocry")
		failedReq.Header.Set("Content-Type", "application/json")
		failedResp, err := http.DefaultClient.Do(failedReq)
		require.NoError(t, err)
		defer failedResp.Body.Close()
		require.Equal(t, http.StatusBadGateway, failedResp.StatusCode)
	}

	statsReq, err := http.NewRequest(http.MethodGet, ts.URL+"/stats", nil)
	require.NoError(t, err)
	statsReq.Header.Set("Authorization", "Bearer rocry")
	statsResp, err := http.DefaultClient.Do(statsReq)
	require.NoError(t, err)
	defer statsResp.Body.Close()
	require.Equal(t, http.StatusOK, statsResp.StatusCode)

	var out struct {
		Buckets []ledger.Bucket `json:"buckets"`
	}
	require.NoError(t, json.NewDecoder(statsResp.Body).Decode(&out))
	require.Len(t, out.Buckets, 1)
	require.Equal(t, "fast", out.Buckets[0].Alias)
	require.Equal(t, "mock", out.Buckets[0].Provider)
	require.Equal(t, "marvin-7b", out.Buckets[0].Model)
	require.Equal(t, 2, out.Buckets[0].Requests)
	require.Equal(t, 2, out.Buckets[0].Failures)
	require.Equal(t, 2, out.Buckets[0].EstimatedRequests)
}

func testLedger(t *testing.T) *ledger.Ledger {
	t.Helper()
	l, err := ledger.Open(":memory:", nil, nil)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, l.Close()) })
	return l
}

func newTestServer(t *testing.T, store *config.Store, logger *slog.Logger) *Server {
	t.Helper()
	return New(store, logger, testLedger(t))
}

// One failed routed attempt and two answers, one via the gateway and one
// direct. The model rollup spans routes, while each provider owns its usage.
func TestUsageGroups(t *testing.T) {
	t.Parallel()
	view := summarize([]ledger.Bucket{
		{Provider: "smolayer", Model: "openai/gpt-6.1-terra", Requests: 1, Failures: 1, EstimatedRequests: 1},
		{Provider: "smolayer", Model: "codex/gpt-6.1-terra@fast", Requests: 1,
			InputTokens: 20, CacheReadTokens: 50, OutputTokens: 10, ReasoningTokens: 8},
		{Provider: "openai", Model: "gpt-6.1-terra", Requests: 1, InputTokens: 15, OutputTokens: 5},
		{Provider: "groq", Model: "openai/gpt-oss-120b", Requests: 1, InputTokens: 25},
	})
	models, providers := view.Tables[0].Rows, view.Tables[1].Rows
	require.Len(t, models, 2)
	require.Equal(t, "gpt-6.1-terra", models[0].Name)
	require.Equal(t, 100, models[0].Tokens())
	require.Equal(t, "33.3%", models[0].FailureRate())
	require.Equal(t, "openai/gpt-oss-120b", models[1].Name)
	require.Equal(t, 80.0, models[0].Share)
	require.Len(t, providers, 4)
	require.Equal(t, "smolayer/codex", providers[0].Name)
	require.Equal(t, "openai", providers[2].Name)
	require.Equal(t, "smolayer/openai", providers[3].Name)
	require.Equal(t, "25.0%", view.Total.FailureRate())
}

func TestStatsPage(t *testing.T) {
	t.Parallel()
	cfg := &config.Config{Server: config.ServerConfig{AccessKey: "test-secret"}}
	l := testLedger(t)
	handler := New(config.NewStore("", cfg), slog.Default(), l).HTTP.Handler
	load := func(window, key string) *httptest.ResponseRecorder {
		req := httptest.NewRequest("GET", "/stats/?range="+window, nil)
		if key != "" {
			req.SetBasicAuth("stats", key)
		}
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		return rec
	}
	challenge := load("7d", "")
	require.Equal(t, http.StatusUnauthorized, challenge.Code)
	require.Contains(t, challenge.Header().Get("WWW-Authenticate"), "Basic")
	require.Equal(t, http.StatusUnauthorized, load("7d", "wrong").Code)

	require.NoError(t, l.Record(time.Unix(0, 0), "private-key-name", "private-alias",
		smolllm.Attempt{Provider: "mock", ModelName: "<old>"}))
	recent := load("30d", "test-secret")
	require.Contains(t, recent.Body.String(), "No chat or embedding attempts")
	all := load("all", "test-secret")
	require.Equal(t, http.StatusOK, all.Code)
	require.Contains(t, all.Body.String(), "&lt;old&gt;")
	require.NotContains(t, all.Body.String(), "private-")
}
