package backend

import (
	"context"
	"encoding/json"
	"io"
	"os"
	"time"
)

type ClaudeAuthStatus struct {
	State  string `json:"state"`
	Method string `json:"method,omitempty"`
}

func (c *Claude) AuthStatus(ctx context.Context) ClaudeAuthStatus {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	cmd := c.command(ctx, "auth", "status", "--json")
	unavailable := ClaudeAuthStatus{State: "unavailable"}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return unavailable
	}
	cmd.Cancel = func() error {
		_ = stdout.Close()
		return cmd.Process.Kill()
	}
	if cmd.Start() != nil {
		return unavailable
	}
	const maxStatusBytes = 64 << 10
	data, readErr := io.ReadAll(io.LimitReader(stdout, maxStatusBytes+1))
	_ = stdout.Close()
	err = cmd.Wait()
	// Claude exits with 1 for a signed-out account and still emits valid JSON.
	if readErr != nil || len(data) > maxStatusBytes || ctx.Err() != nil || (err != nil && cmd.ProcessState.ExitCode() != 1) {
		return unavailable
	}
	var native struct {
		LoggedIn   *bool  `json:"loggedIn"`
		AuthMethod string `json:"authMethod"`
	}
	if json.Unmarshal(data, &native) != nil || native.LoggedIn == nil {
		return unavailable
	}
	if !*native.LoggedIn {
		return ClaudeAuthStatus{State: "login_required"}
	}
	if err != nil {
		return unavailable
	}

	method := "unknown"
	switch native.AuthMethod {
	case "third_party":
		method = "cloud"
	case "claude.ai":
		method = "subscription"
	case "api_key", "api_key_helper":
		method = "api_key"
	case "console", "claude_console":
		method = "console"
	case "oauth_token":
		method = "oauth"
	}
	// In print mode an environment API key takes precedence over saved login.
	if method != "cloud" && os.Getenv("ANTHROPIC_AUTH_TOKEN") == "" && os.Getenv("ANTHROPIC_API_KEY") != "" {
		method = "api_key"
	}
	return ClaudeAuthStatus{State: "logged_in", Method: method}
}
