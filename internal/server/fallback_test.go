package server

import (
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/rocry/smolllm-server/internal/config"
	"github.com/stretchr/testify/require"
)

// A provider's request-size or TPM ceiling does not constrain the next provider.
func TestChatCompletions_PayloadTooLargeFallsBack(t *testing.T) {
	for _, streaming := range []bool{false, true} {
		t.Run(fmt.Sprintf("stream=%t", streaming), func(t *testing.T) {
			var mu sync.Mutex
			var attempted []string
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var body struct {
					Model string `json:"model"`
				}
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
					t.Error(err)
					http.Error(w, "invalid JSON", 400)
					return
				}
				mu.Lock()
				attempted = append(attempted, body.Model)
				mu.Unlock()
				if body.Model == "alpha" {
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusRequestEntityTooLarge)
					fmt.Fprint(w, `{"error":{"message":"Request too large: TPM Limit 8000, Requested 8732","type":"tokens","code":"rate_limit_exceeded"}}`)
					return
				}
				w.Header().Set("Content-Type", "text/event-stream")
				fmt.Fprint(w, "data: {\"id\":\"ok\",\"object\":\"chat.completion.chunk\",\"model\":\"beta\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"fallback answer\"}}]}\n\n")
				fmt.Fprint(w, "data: {\"id\":\"ok\",\"object\":\"chat.completion.chunk\",\"model\":\"beta\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
			}))
			t.Cleanup(upstream.Close)
			t.Setenv("MOCK_BASE_URL", upstream.URL)
			t.Setenv("MOCK_API_KEY", "test-key")
			cfg := &config.Config{Server: config.ServerConfig{AccessKey: "rocry"}, Aliases: map[string]string{"fast": "mock/alpha,mock/beta"}}
			ts := httptest.NewServer(newTestServer(t, config.NewStore("", cfg), slog.New(slog.NewTextHandler(io.Discard, nil))).HTTP.Handler)
			t.Cleanup(ts.Close)
			resp := postChat(t, ts, fmt.Sprintf(`{"model":"fast","stream":%t,"messages":[{"role":"user","content":"hi"}]}`, streaming))
			defer resp.Body.Close()
			data, err := io.ReadAll(resp.Body)
			require.NoError(t, err)
			mu.Lock()
			calls := append([]string(nil), attempted...)
			mu.Unlock()
			require.Equal(t, []string{"alpha", "beta"}, calls)
			require.Equal(t, http.StatusOK, resp.StatusCode)
			require.Contains(t, string(data), "fallback answer")
			require.NotContains(t, string(data), `"error":`)
			require.Contains(t, string(data), `"finish_reason":"stop"`)
			if streaming {
				require.True(t, strings.HasSuffix(string(data), "data: [DONE]\n\n"))
			}
		})
	}
}

// A leg that names its own budget gives up after it, not after the 45 s every
// other leg gets, and the next leg answers.
func TestChatCompletions_LegBudgetSuffixCutsAHungLeg(t *testing.T) {
	ts, _, bodies := newCacheRig(t, hang, "smolayer/alpha!1s,mock/beta")

	started := time.Now()
	resp := postChat(t, ts, `{"model":"fast","messages":[{"role":"user","content":"hi"}]}`)
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, resp.StatusCode, string(data))
	require.Contains(t, string(data), "beta answer")
	require.Less(t, time.Since(started), 10*time.Second)
	require.Len(t, bodies(), 2)
}

// hang never starts a response; it returns once the caller gives up.
func hang(_ http.ResponseWriter, r *http.Request) {
	select {
	case <-r.Context().Done():
	case <-time.After(20 * time.Second):
	}
}
