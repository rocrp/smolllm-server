package server

import (
	"io"
	"log/slog"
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
	ts := httptest.NewServer(New(config.NewStore("", cfg), slog.New(slog.NewTextHandler(io.Discard, nil))).HTTP.Handler)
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
