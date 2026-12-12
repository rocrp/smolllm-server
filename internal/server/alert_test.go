package server

import (
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/rocry/smolllm-server/internal/config"
	"github.com/stretchr/testify/require"
)

// Three calls whose whole chain fails reach `voii push` once, naming the alias,
// through the same response path a client sees.
func TestExhaustedChainPushesOneNotice(t *testing.T) {
	dir := t.TempDir()
	pushes := filepath.Join(dir, "pushes")
	voii := filepath.Join(dir, "voii")
	require.NoError(t, os.WriteFile(voii, []byte("#!/bin/sh\nprintf '%s\\n' \"$*\" >> "+pushes+"\n"), 0o755))

	// A 401 advances past every leg without the 5xx retry backoff: the chain is
	// exhausted and the client sees 502, as in the outage.
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, `{"error":{"message":"provider key revoked"}}`, http.StatusUnauthorized)
	}))
	t.Cleanup(upstream.Close)
	t.Setenv("MOCK_BASE_URL", upstream.URL)
	t.Setenv("MOCK_API_KEY", "secret-mock-key")

	cfg := &config.Config{
		Server:  config.ServerConfig{Bind: "127.0.0.1:0", AccessKey: "rocry", LogLevel: "error"},
		Aliases: map[string]string{"triage": "mock/marvin-7b"},
		Alert:   config.AlertConfig{Voii: voii},
	}
	ts := httptest.NewServer(newTestServer(t, config.NewStore("", cfg), slog.New(slog.NewTextHandler(io.Discard, nil))).HTTP.Handler)
	t.Cleanup(ts.Close)

	call := func() int {
		req, err := http.NewRequest(http.MethodPost, ts.URL+"/v1/chat/completions",
			strings.NewReader(`{"model":"triage","messages":[{"role":"user","content":"hi"}]}`))
		require.NoError(t, err)
		req.Header.Set("Authorization", "Bearer rocry")
		resp, err := http.DefaultClient.Do(req)
		require.NoError(t, err)
		_ = resp.Body.Close()
		return resp.StatusCode
	}
	for range 4 {
		require.Equal(t, http.StatusBadGateway, call())
	}

	var got string
	require.Eventually(t, func() bool {
		data, _ := os.ReadFile(pushes)
		got = string(data)
		return got != ""
	}, 5*time.Second, 20*time.Millisecond)
	time.Sleep(200 * time.Millisecond) // a second push would land by now
	data, err := os.ReadFile(pushes)
	require.NoError(t, err)
	require.Equal(t, 1, strings.Count(string(data), "push --title"), "one Notice per Episode")
	require.Contains(t, got, "push --title smolllm: triage is failing")
	require.Contains(t, got, "provider key revoked")
}

// smolllm-server#11: a provider whose port refuses connections, behind a leg
// the chain recovers on. Every call succeeds, so no alias ever fails, yet the
// third call that met the dead provider pushes one Notice. Two dead legs in one
// call count once, as on 2026-10-19 when one call failed three smolayer legs.
func TestRefusedProviderPushesOneNoticeAlthoughCallsRecover(t *testing.T) {
	dir := t.TempDir()
	pushes := filepath.Join(dir, "pushes")
	voii := filepath.Join(dir, "voii")
	require.NoError(t, os.WriteFile(voii, []byte("#!/bin/sh\nprintf '%s\\n' \"$*\" >> "+pushes+"\n"), 0o755))

	// A port that was just listening and is now closed refuses connections.
	closed, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	deadURL := "http://" + closed.Addr().String()
	require.NoError(t, closed.Close())

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprint(w, `data: {"id":"x","object":"chat.completion.chunk","model":"m","choices":[{"index":0,"delta":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]}`+"\n\ndata: [DONE]\n\n")
	}))
	t.Cleanup(upstream.Close)
	t.Setenv("DEAD_BASE_URL", deadURL)
	t.Setenv("DEAD_API_KEY", "k")
	t.Setenv("MOCK_BASE_URL", upstream.URL)
	t.Setenv("MOCK_API_KEY", "k")

	cfg := &config.Config{
		Server:  config.ServerConfig{Bind: "127.0.0.1:0", AccessKey: "rocry", LogLevel: "error"},
		Aliases: map[string]string{"complex": "dead/astra, dead/sol, mock/terra"},
		Alert:   config.AlertConfig{Voii: voii},
	}
	ts := httptest.NewServer(newTestServer(t, config.NewStore("", cfg), slog.New(slog.NewTextHandler(io.Discard, nil))).HTTP.Handler)
	t.Cleanup(ts.Close)

	call := func() {
		req, err := http.NewRequest(http.MethodPost, ts.URL+"/v1/chat/completions",
			strings.NewReader(`{"model":"complex","messages":[{"role":"user","content":"hi"}]}`))
		require.NoError(t, err)
		req.Header.Set("Authorization", "Bearer rocry")
		resp, err := http.DefaultClient.Do(req)
		require.NoError(t, err)
		_ = resp.Body.Close()
		require.Equal(t, http.StatusOK, resp.StatusCode, "the chain recovers on mock")
	}
	for range 2 {
		call()
	}
	time.Sleep(200 * time.Millisecond) // a push from the first two calls would land by now
	_, err = os.Stat(pushes)
	require.ErrorIs(t, err, os.ErrNotExist, "two calls are not an outage, however many legs failed")

	call()
	call()
	var got string
	require.Eventually(t, func() bool {
		data, _ := os.ReadFile(pushes)
		got = string(data)
		return got != ""
	}, 5*time.Second, 20*time.Millisecond)
	time.Sleep(200 * time.Millisecond)
	data, err := os.ReadFile(pushes)
	require.NoError(t, err)
	require.Equal(t, 1, strings.Count(string(data), "push --title"), "one Notice per Episode")
	require.Contains(t, got, "push --title smolllm: dead is unreachable")
	require.Contains(t, got, "connection refused")
}
