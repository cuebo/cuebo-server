package agents

import (
	"context"
	"fmt"
	"github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/cuebo/cuebo-server/internal/agents/backend"
	"github.com/cuebo/cuebo-server/internal/config"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"
)

// Uses authenticated local agents; verifies deletion of a real model session.
func TestLiveContextResetForgetsConversation(t *testing.T) {
	if os.Getenv("CUEBO_NATIVE_CONTEXT_MODEL_TEST") != "1" {
		t.Skip("opt in to real model calls")
	}
	for _, kind := range []string{"codex", "opencode"} {
		t.Run(kind, func(t *testing.T) {
			command, err := exec.LookPath(kind)
			if err != nil {
				t.Fatal(err)
			}
			cfg := config.Agent{ID: kind, Command: command, Workspace: t.TempDir(), ApprovalPolicy: "on-request"}
			var b backend.Backend
			if kind == "codex" {
				b = &backend.Codex{Config: cfg}
			} else {
				b = &backend.OpenCode{Config: cfg}
			}
			s, _, _ := newTestHost(t, b)
			ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
			defer cancel()
			c, err := s.syncContext(ctx, contextRequest{Scope: "phone:conversation"})
			if err != nil {
				t.Fatal(err)
			}
			wait := func(task *a2a.Task) string {
				t.Helper()
				for !task.Status.State.Terminal() {
					select {
					case <-ctx.Done():
						t.Fatal(ctx.Err())
					case <-time.After(100 * time.Millisecond):
					}
					task, err = s.Get(task.ID)
					if err != nil {
						t.Fatal(err)
					}
				}
				if task.Status.State != a2a.TaskStateCompleted {
					t.Fatalf("native task did not complete: %+v", task.Status)
				}
				var out string
				for _, a := range task.Artifacts {
					for _, p := range a.Parts {
						out += p.Text()
					}
				}
				return out
			}
			marker := fmt.Sprintf("CUEBO_MEMORY_%d", time.Now().UnixNano())
			task, err := s.Submit(contextMessage(c.ContextID, 0, "Remember this conversation-only marker: "+marker+". Reply with that exact marker. Do not use tools or save files."))
			if err != nil {
				t.Fatal(err)
			}
			if out := wait(task); !strings.Contains(out, marker) {
				t.Fatalf("initial session did not receive marker: %q", out)
			}
			old := c.ContextID
			c, err = s.syncContext(ctx, contextRequest{Scope: "phone:conversation", Generation: 1, ContextID: old, Reset: true})
			if err != nil {
				t.Fatal(err)
			}
			task, err = s.Submit(contextMessage(c.ContextID, 1, "What was the conversation-only marker I gave you earlier? Reply only with the exact marker if it is in this conversation; otherwise reply NONE. Do not use tools or files."))
			if err != nil {
				t.Fatal(err)
			}
			out := wait(task)
			if strings.Contains(out, marker) || !strings.Contains(strings.ToUpper(out), "NONE") {
				t.Fatalf("unexpected post-reset answer: %q", out)
			}
			t.Log(kind + ": real reply -> native delete -> new generation -> NONE passed")
		})
	}
}
