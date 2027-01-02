package agents

import (
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/a2aproject/a2a-go/v2/a2aclient/agentcard"
	"github.com/cuebo/cuebo-server/internal/agents/backend"
	"github.com/cuebo/cuebo-server/internal/config"
)

func TestClaudeAuthenticationEndpoint(t *testing.T) {
	workspace := t.TempDir()
	command := filepath.Join(t.TempDir(), "claude")
	script := `#!/bin/sh
test "$*" = 'auth status --json' && test -f status.json || exit 2
echo private-diagnostic >&2
cat status.json
exit "$FIXTURE_EXIT"
`
	if err := os.WriteFile(command, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	_, server, client := newTestHost(t, &backend.Claude{Config: config.Agent{Command: command, Workspace: workspace}})
	card, err := agentcard.NewResolver(client).Resolve(t.Context(), server.URL+"/agents/test/.well-known/agent-card.json")
	if err != nil {
		t.Fatal(err)
	}
	endpoint := server.URL + "/agents/test/auth"
	found := false
	for _, ext := range card.Capabilities.Extensions {
		if ext.URI == "https://github.com/cuebo/cuebo-server/extensions/claude-auth/v1" {
			found = ext.Params["authUrl"] == endpoint
		}
	}
	if !found {
		t.Fatal("missing Claude authentication extension")
	}
	resp, err := server.Client().Get(endpoint)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauthenticated request returned %d", resp.StatusCode)
	}

	for _, tc := range []struct {
		name, output, exit, apiKey, state, method string
	}{
		{"signed out", `{"loggedIn":false,"authMethod":"none"}`, "1", "", "login_required", ""},
		{"subscription", `{"loggedIn":true,"authMethod":"claude.ai","email":"private","token":"private"}`, "0", "", "logged_in", "subscription"},
		{"print mode uses API key", `{"loggedIn":true,"authMethod":"oauth_token"}`, "0", "private", "logged_in", "api_key"},
		{"console", `{"loggedIn":true,"authMethod":"console"}`, "0", "", "logged_in", "console"},
		{"cloud", `{"loggedIn":true,"authMethod":"third_party","apiProvider":"bedrock"}`, "0", "private", "logged_in", "cloud"},
		{"oauth", `{"loggedIn":true,"authMethod":"oauth_token"}`, "0", "", "logged_in", "oauth"},
		{"unknown", `{"loggedIn":true,"authMethod":"private"}`, "0", "", "logged_in", "unknown"},
		{"failure", `{"loggedIn":false}`, "2", "", "unavailable", ""},
		{"bad status", `{"token":"private"}`, "0", "", "unavailable", ""},
		{"invalid JSON", "private", "1", "", "unavailable", ""},
		{"oversized output", strings.Repeat(" ", 64<<10) + `{"loggedIn":true}`, "0", "", "unavailable", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("FIXTURE_EXIT", tc.exit)
			t.Setenv("ANTHROPIC_API_KEY", tc.apiKey)
			t.Setenv("ANTHROPIC_AUTH_TOKEN", "")
			if err := os.WriteFile(filepath.Join(workspace, "status.json"), []byte(tc.output), 0600); err != nil {
				t.Fatal(err)
			}
			res, err := client.Get(endpoint)
			if err != nil {
				t.Fatal(err)
			}
			defer res.Body.Close()
			if res.StatusCode != http.StatusOK || res.Header.Get("Cache-Control") != "no-store" {
				t.Fatalf("status %d, cache %q", res.StatusCode, res.Header.Get("Cache-Control"))
			}
			var body map[string]string
			if err := json.NewDecoder(res.Body).Decode(&body); err != nil {
				t.Fatal(err)
			}
			want := map[string]string{"state": tc.state}
			if tc.method != "" {
				want["method"] = tc.method
			}
			if len(body) != len(want) || body["state"] != tc.state || body["method"] != tc.method {
				t.Fatalf("unexpected authentication response: %v", body)
			}
		})
	}
}

func TestOtherAgentsDoNotAdvertiseClaudeAuthentication(t *testing.T) {
	_, server, client := newTestHost(t, &backend.DSH{})
	res, err := client.Get(server.URL + "/agents/test/.well-known/agent-card.json")
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	data, err := io.ReadAll(res.Body)
	if err != nil || strings.Contains(string(data), "claude-auth") {
		t.Fatalf("unexpected Claude extension: %v", err)
	}
}
