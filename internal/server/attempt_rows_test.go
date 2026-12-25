package server

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/rocry/smolllm-server/internal/config"
	"github.com/rocry/smolllm-server/internal/ledger"
	"github.com/stretchr/testify/require"
)

// Each try of each leg is one row, a failed stream's included, with no prompt,
// reply or key in it.
func TestLedger_KeepsOneRowPerLegAttempt(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/images/generations") {
			fmt.Fprint(w, `{"data":[]}`)
			return
		}
		var body struct{ Model string }
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Error(err)
			return
		}
		switch body.Model {
		case "limited":
			http.Error(w, "slow down", http.StatusTooManyRequests)
		case "cut":
			failsAfter(`{"content":"secret reply"}`)(w, r)
		default:
			fmt.Fprint(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"secret reply\"},\"finish_reason\":\"stop\"}],"+
				"\"usage\":{\"prompt_tokens\":3,\"completion_tokens\":2,\"total_tokens\":5}}\n\ndata: [DONE]\n\n")
		}
	}))
	t.Cleanup(upstream.Close)
	for _, provider := range []string{"MOCK", "SMOLAYER"} {
		t.Setenv(provider+"_BASE_URL", upstream.URL)
		t.Setenv(provider+"_API_KEY", "secret-provider-key")
	}

	path := filepath.Join(t.TempDir(), "stats.db")
	usage, err := ledger.Open(path, nil, nil)
	require.NoError(t, err)
	cfg := &config.Config{
		Server: config.ServerConfig{
			AccessKeys:   map[string]string{"tester": "secret-access-key"},
			ImageTimeout: time.Minute,
		},
		Aliases:      map[string]string{"fast": "mock/limited,mock/good", "cut": "mock/cut,mock/good"},
		ImageAliases: map[string]string{"cover": "smolayer/painter"},
	}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	ts := httptest.NewServer(New(config.NewStore("", cfg), logger, usage).HTTP.Handler)
	t.Cleanup(ts.Close)

	for _, call := range []struct{ id, path, body string }{
		{"call-1", "/v1/chat/completions", `{"model":"fast","messages":[{"role":"user","content":"secret prompt"}]}`},
		{"", "/v1/chat/completions", `{"model":"cut","stream":true,"messages":[{"role":"user","content":"secret prompt"}]}`},
		{"call-3", "/v1/images/generations", `{"model":"cover","prompt":"secret prompt"}`},
	} {
		req, err := http.NewRequest(http.MethodPost, ts.URL+call.path, strings.NewReader(call.body))
		require.NoError(t, err)
		req.Header.Set("Authorization", "Bearer secret-access-key")
		if call.id != "" {
			req.Header.Set("X-Request-ID", call.id)
		}
		resp, err := http.DefaultClient.Do(req)
		require.NoError(t, err)
		_, err = io.Copy(io.Discard, resp.Body)
		require.NoError(t, err)
		require.NoError(t, resp.Body.Close())
		require.Equal(t, http.StatusOK, resp.StatusCode)
	}
	require.NoError(t, usage.Close())

	db, err := sql.Open("sqlite", path)
	require.NoError(t, err)
	defer db.Close()
	rows, err := db.Query(`
		SELECT request_id, concat_ws(' ', key, alias, leg, outcome, ifnull(status, '-'),
			iif(first_output_ms IS NULL, 'silent', 'spoke'), output_tokens)
		FROM attempt ORDER BY rowid`)
	require.NoError(t, err)
	defer rows.Close()
	var ids, got []string
	for rows.Next() {
		var id, row string
		require.NoError(t, rows.Scan(&id, &row))
		ids, got = append(ids, id), append(got, row)
	}
	require.NoError(t, rows.Err())
	require.Len(t, got, 4, "%v", got)
	require.Equal(t, "tester fast mock/limited http 429 silent 0", got[0])
	require.Equal(t, "tester fast mock/good ok - spoke 2", got[1])
	require.Regexp(t, `^tester cut mock/cut error - spoke \d+$`, got[2])
	require.Equal(t, "tester cover smolayer/painter ok 200 silent 0", got[3])
	require.Equal(t, []string{"call-1", "call-1"}, ids[:2])
	require.NotEmpty(t, ids[2], "a call with no X-Request-ID still gets one")
	require.Equal(t, "call-3", ids[3])

	var whole string
	require.NoError(t, db.QueryRow(`SELECT group_concat(concat_ws(' ', at, request_id, key, alias, leg, outcome))
		FROM attempt`).Scan(&whole))
	require.NotContains(t, whole, "secret")
}
