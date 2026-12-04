package server

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// OpenAI's current clients send the Output budget as max_completion_tokens;
// before smolllm-server#11 the server dropped it and the call ran uncapped.
func TestChatCompletions_OutputBudgetFields(t *testing.T) {
	tests := []struct {
		name       string
		fields     string
		wantStatus int
		wantError  string
	}{
		{name: "newer field alone", fields: `"max_completion_tokens":128`, wantStatus: http.StatusOK},
		{name: "both fields agreeing", fields: `"max_tokens":128,"max_completion_tokens":128`, wantStatus: http.StatusOK},
		{
			name: "both fields disagreeing", fields: `"max_tokens":64,"max_completion_tokens":128`,
			wantStatus: http.StatusBadRequest, wantError: "max_tokens (64) and max_completion_tokens (128) disagree",
		},
		{
			name: "newer field not positive", fields: `"max_completion_tokens":0`,
			wantStatus: http.StatusBadRequest, wantError: "max_completion_tokens must be positive",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var captured map[string]any
			ts, _ := newTestRig(t, false, func(body map[string]any) { captured = body })
			body := `{"model":"fast",` + tt.fields + `,"messages":[{"role":"user","content":"hi"}]}`
			req, err := http.NewRequest(http.MethodPost, ts.URL+"/v1/chat/completions", strings.NewReader(body))
			require.NoError(t, err)
			req.Header.Set("Authorization", "Bearer rocry")

			resp, err := http.DefaultClient.Do(req)
			require.NoError(t, err)
			defer resp.Body.Close()
			require.Equal(t, tt.wantStatus, resp.StatusCode)
			if tt.wantStatus != http.StatusOK {
				var env struct {
					Error struct{ Message string } `json:"error"`
				}
				require.NoError(t, json.NewDecoder(resp.Body).Decode(&env))
				require.Contains(t, env.Error.Message, tt.wantError)
				return
			}
			// The mock provider is not openai, so the budget reaches it as max_tokens.
			require.InDelta(t, 128, captured["max_tokens"], 1e-9)
		})
	}
}
