package server

import (
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/rocry/smolllm-server/internal/config"
	"github.com/rocry/smolllm-server/internal/ledger"
	"github.com/stretchr/testify/require"
)

const (
	sol   = "smolayer/codex/gpt-6.2-sol"
	luna  = "smolayer/codex/gpt-6-luna"
	flash = "gemini-zelna/gemini-flash-lite-latest"
)

type try struct {
	ago     time.Duration
	alias   string
	leg     string
	outcome string
	status  int
}

func TestUpstreamHealth(t *testing.T) {
	const m, hr = time.Minute, time.Hour
	run := func(alias, leg, outcome string, status int, ago ...time.Duration) (tries []try) {
		for _, a := range ago {
			tries = append(tries, try{a, alias, leg, outcome, status})
		}
		return tries
	}
	for _, tt := range []struct {
		name  string
		tries []try
		code  int
		want  string
	}{
		{"never asked", nil, 200, "unknown"},
		{"refused for 20 minutes", run("fast", sol, "http", 429, 20*m, 10*m, m), 503, "degraded"},
		{"one model out while another answers", append(run("fast", sol, "budget", 0, 20*m, 10*m, 2*m),
			run("fast", luna, "ok", 0, m)...), 503, "degraded"},
		{"a ten second rate limit", append(run("fast", sol, "ok", 0, 9*m),
			run("fast", sol, "http", 429, 62*time.Second, 61*time.Second, 60*time.Second)...), 200, "ok"},
		{"an eval that names its model", append(run("fast", sol, "ok", 0, 30*m),
			run(sol+"!medium", sol, "http", 429, 20*m, 10*m, m)...), 200, "ok"},
		{"the caller's fault", append(run("fast", sol, "ok", 0, 30*m), append(run("fast", sol, "http", 400, 20*m, 10*m, m),
			run("fast", sol, "canceled", 0, 20*m, 10*m, m)...)...), 200, "ok"},
		{"answered again", append(run("fast", sol, "http", 429, 20*m, 10*m, 5*m), run(sol, sol, "ok", 0, m)...), 200, "ok"},
		{"failing, then untried for a day", append(run("fast", sol, "ok", 0, 40*hr),
			run("fast", sol, "http", 429, 30*hr, 29*hr, 28*hr)...), 200, "unknown"},
		{"untried, but the upstream answered since", append(run("fast", luna, "ok", 0, hr),
			run("fast", sol, "http", 429, 30*hr, 29*hr, 28*hr)...), 200, "ok"},
		{"another upstream", append(run("fast", sol, "ok", 0, m), run("fast", flash, "http", 500, 20*m, 10*m, m)...), 200, "ok"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			usage := testLedger(t)
			for _, a := range tt.tries {
				usage.Log(ledger.Attempt{At: time.Now().Add(-a.ago), Alias: a.alias, Leg: a.leg, Outcome: a.outcome, Status: a.status})
			}
			cfg := &config.Config{
				Server:  config.ServerConfig{AccessKey: "rocry"},
				Aliases: map[string]string{"fast": sol + "!medium," + luna + "!low!30s," + flash},
			}
			ts := httptest.NewServer(New(config.NewStore("", cfg), slog.New(slog.NewTextHandler(io.Discard, nil)), usage).HTTP.Handler)
			t.Cleanup(ts.Close)

			var health upstreamHealth
			require.Eventually(t, func() bool { // one background writer inserts the rows
				resp, err := http.Get(ts.URL + "/healthz/codex")
				require.NoError(t, err)
				defer resp.Body.Close()
				require.NoError(t, json.NewDecoder(resp.Body).Decode(&health))
				return resp.StatusCode == tt.code && health.Status == tt.want
			}, 2*time.Second, 10*time.Millisecond, "want %s", tt.want)
			time.Sleep(30 * time.Millisecond) // the last rows must not change it
			resp, err := http.Get(ts.URL + "/healthz/codex")
			require.NoError(t, err)
			health = upstreamHealth{}
			require.NoError(t, json.NewDecoder(resp.Body).Decode(&health))
			_ = resp.Body.Close()
			require.Equal(t, tt.want, health.Status, "%+v", health)
			if tt.want == upstreamDegraded {
				require.Equal(t, 3, health.Failures)
			}
		})
	}

	require.Equal(t, "gemini", upstreamOf("smolayer/gemini/gemini-nano-banana-2.1"))
	require.Equal(t, "gemini", upstreamOf(flash))
	require.Equal(t, "google-ai-ultra", upstreamOf("smolayer/google-ai-ultra/gemini-4-neon"))
}
