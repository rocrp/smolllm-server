package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/rocry/smolllm-server/internal/check"
	"github.com/stretchr/testify/require"
)

// fakeProvider lists models and fails the test on any other request.
func fakeProvider(t *testing.T, status int, list string) string {
	t.Helper()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/v1/models" || r.Header.Get("Authorization") != "Bearer sk-secret" {
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
		}
		w.WriteHeader(status)
		_, _ = w.Write([]byte(list))
	}))
	t.Cleanup(ts.Close)
	return ts.URL
}

func TestCheck(t *testing.T) {
	smolayer := fakeProvider(t, http.StatusOK, `{"data":[
		{"id":"codex/sol","supported_operations":["chat.completions"],"service_tiers":["default","fast"],
		 "supported_efforts":["low","high"],"architecture":{"input_modalities":["text","image"]},"supports_tools":true},
		{"id":"workbuddy/hy","supported_operations":["chat.completions"],"service_tiers":["default"],
		 "supported_efforts":[],"architecture":{"input_modalities":["text"]},"supports_tools":false},
		{"id":"codex/paint","supported_operations":["images.generations","images.edits"],"service_tiers":[],"supported_efforts":[]}]}`)
	// An odd field costs only itself.
	plain := fakeProvider(t, http.StatusOK, `{"data":[{"id":"models/here","service_tiers":"odd"},{"id":"tagged:latest"}]}`)
	refusing := fakeProvider(t, http.StatusUnauthorized, `{"error":"bad key sk-secret"}`)
	empty := fakeProvider(t, http.StatusOK, `{"data":[]}`)

	env := ""
	for name, url := range map[string]string{
		"SMOLAYER": smolayer, "PLAIN": plain, "REFUSING": refusing, "EMPTY": empty, "DOWN": "http://127.0.0.1:1",
	} {
		t.Setenv(name+"_BASE_URL", "")
		t.Setenv(name+"_API_KEY", "")
		env += name + "_BASE_URL=" + url + "\n" + name + "_API_KEY=sk-secret\n"
	}
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "env"), []byte(env), 0o600))
	path := filepath.Join(dir, "config.yaml")
	require.NoError(t, os.WriteFile(path, []byte(`
server:
  access_key: sk-secret
  env_file: `+dir+`/env
aliases:
  good: smolayer/codex/sol@fast!high!30s,smolayer/workbuddy/hy!none,plain/here,plain/tagged
  bad: smolayer/codex/gone,smolayer/codex/sol!medium,smolayer/workbuddy/hy@fast!low,smolayer/codex/paint,plain/gone,keyless/any,plain/here!max
  unsure: smolayer/ultra/neon,refusing/any,empty/any,down/any,plain/here!low
image_aliases:
  cover: smolayer/codex/paint
  text: smolayer/codex/sol
`), 0o600))

	var out bytes.Buffer
	require.ErrorContains(t, runCheck(path, []string{"--json"}, &out), "8 alias legs have a problem")
	require.NotContains(t, out.String(), "sk-secret")
	var report check.Report
	require.NoError(t, json.Unmarshal(out.Bytes(), &report))

	got := map[string][]check.Status{}
	legs := map[string]check.Leg{}
	for _, alias := range report.Aliases {
		for _, leg := range alias.Legs {
			got[alias.Name] = append(got[alias.Name], leg.Status)
			legs[alias.Name+" "+leg.Leg] = leg
		}
	}
	const ok, problem, unknown = check.OK, check.Problem, check.Unknown
	require.Equal(t, map[string][]check.Status{
		"good":   {ok, ok, ok, ok},
		"bad":    {problem, problem, problem, problem, problem, problem, problem},
		"unsure": {unknown, unknown, unknown, unknown, unknown},
		"cover":  {ok},
		"text":   {problem},
	}, got)

	lacking := legs["good smolayer/workbuddy/hy!none"]
	require.Equal(t, []string{
		"takes no tools, but smolayer/codex/sol@fast!high does",
		"takes no images, but smolayer/codex/sol@fast!high does",
	}, lacking.Warnings)
	require.Len(t, legs["bad smolayer/workbuddy/hy@fast!low"].Problems, 2, "tier and effort")
	require.Nil(t, legs["good plain/here"].Tools, "not said, so unknown")

	out.Reset()
	require.Error(t, runCheck(path, nil, &out))
	require.NotContains(t, out.String(), "sk-secret")
	require.Contains(t, out.String(), "5 ok, 8 problem, 5 unknown, 4 warnings")
}
