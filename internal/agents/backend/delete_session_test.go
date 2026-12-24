package backend

import (
	"context"
	"github.com/cuebo/cuebo-server/internal/config"
	"os"
	"os/exec"
	"testing"
	"time"
)

// Opt-in native protocol verification creates empty disposable sessions only.
func TestNativeConversationDeletion(t *testing.T) {
	if os.Getenv("CUEBO_NATIVE_CONTEXT_TEST") != "1" {
		t.Skip("set CUEBO_NATIVE_CONTEXT_TEST=1 for installed Codex/OpenCode")
	}
	t.Run("codex", func(t *testing.T) {
		command, err := exec.LookPath("codex")
		if err != nil {
			t.Fatal(err)
		}
		dir := t.TempDir()
		ctx, cancel := context.WithTimeout(t.Context(), 40*time.Second)
		defer cancel()
		rpc, err := startRPC(command, dir, "app-server")
		if err != nil {
			t.Fatal(err)
		}
		defer rpc.Close()
		if err = rpc.call(ctx, "initialize", map[string]any{"clientInfo": map[string]any{"name": "cuebo_test", "version": "0.6.0"}, "capabilities": map[string]any{"experimentalApi": true}}, nil); err != nil {
			t.Fatal(err)
		}
		if err = rpc.notify("initialized", map[string]any{}); err != nil {
			t.Fatal(err)
		}
		var out struct {
			Thread struct {
				ID string `json:"id"`
			} `json:"thread"`
		}
		if err = rpc.call(ctx, "thread/start", map[string]any{"cwd": dir, "approvalPolicy": "never", "sandbox": "read-only"}, &out); err != nil {
			t.Fatal(err)
		}
		if out.Thread.ID == "" {
			t.Fatal("empty native session")
		}
		c := Codex{Config: config.Agent{Command: command, Workspace: dir}}
		for i := 0; i < 2; i++ {
			if err = c.DeleteSession(ctx, out.Thread.ID); err != nil {
				t.Fatal(err)
			}
		}
		if err = rpc.call(ctx, "thread/resume", map[string]any{"threadId": out.Thread.ID, "cwd": dir}, nil); err == nil {
			t.Fatal("deleted Codex thread resumed")
		}
	})
	t.Run("opencode", func(t *testing.T) {
		command, err := exec.LookPath("opencode")
		if err != nil {
			t.Fatal(err)
		}
		dir := t.TempDir()
		ctx, cancel := context.WithTimeout(t.Context(), 50*time.Second)
		defer cancel()
		o := OpenCode{Config: config.Agent{Command: command, Workspace: dir}}
		defer o.Close()
		if err = o.ensureManaged(ctx); err != nil {
			t.Fatal(err)
		}
		var out struct {
			Data struct {
				ID string `json:"id"`
			} `json:"data"`
		}
		if err = o.call(ctx, "POST", "/api/session", map[string]any{"location": map[string]string{"directory": dir}, "title": "Cuebo delete verification"}, &out); err != nil {
			t.Fatal(err)
		}
		if out.Data.ID == "" {
			t.Fatal("empty native session")
		}
		for i := 0; i < 2; i++ {
			if err = o.DeleteSession(ctx, out.Data.ID); err != nil {
				t.Fatal(err)
			}
		}
		if err = o.call(ctx, "GET", "/api/session/"+out.Data.ID, nil, nil); err == nil {
			t.Fatal("deleted OpenCode session survived")
		}
	})
}
