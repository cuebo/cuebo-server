// Package integration contains opt-in real-agent tests. CI never calls a model.
package integration

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/a2aproject/a2a-go/v2/a2aclient"
	"github.com/a2aproject/a2a-go/v2/a2aclient/agentcard"
)

type auth struct {
	token  string
	origin *url.URL
}

func (a auth) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.URL.Host != a.origin.Host || r.URL.Scheme != a.origin.Scheme {
		return nil, fmt.Errorf("unexpected credential origin")
	}
	r = r.Clone(r.Context())
	r.Header = r.Header.Clone()
	r.Header.Set("Authorization", "Bearer "+a.token)
	return http.DefaultTransport.RoundTrip(r)
}

func client(t *testing.T, agent string, binding a2a.TransportProtocol) *a2aclient.Client {
	t.Helper()
	origin := os.Getenv("CUEBO_LIVE_URL")
	if origin == "" {
		t.Skip("set CUEBO_LIVE_URL and CUEBO_LIVE_TOKEN_FILE for real model calls")
	}
	token, err := os.ReadFile(os.Getenv("CUEBO_LIVE_TOKEN_FILE"))
	if err != nil {
		t.Fatal(err)
	}
	u, err := url.Parse(origin)
	if err != nil {
		t.Fatal(err)
	}
	hc := &http.Client{Transport: auth{strings.TrimSpace(string(token)), u}, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	card, err := agentcard.NewResolver(hc).Resolve(t.Context(), origin+"/agents/"+agent+"/.well-known/agent-card.json")
	if err != nil {
		t.Fatal(err)
	}
	for _, i := range card.SupportedInterfaces {
		if i.ProtocolBinding == binding {
			card.SupportedInterfaces = []*a2a.AgentInterface{i}
			break
		}
	}
	c, err := a2aclient.NewFromCard(t.Context(), card, a2aclient.WithJSONRPCTransport(hc), a2aclient.WithRESTTransport(hc))
	if err != nil {
		t.Fatal(err)
	}
	return c
}
func text(t *a2a.Task) string {
	var parts []string
	for _, a := range t.Artifacts {
		for _, p := range a.Parts {
			parts = append(parts, p.Text())
		}
	}
	return strings.Join(parts, "\n")
}
func wait(t *testing.T, c *a2aclient.Client, id a2a.TaskID) *a2a.Task {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	for {
		task, err := c.GetTask(ctx, &a2a.GetTaskRequest{ID: id})
		if err != nil {
			t.Fatal(err)
		}
		if task.Status.State == a2a.TaskStateCompleted {
			return task
		}
		if task.Status.State.Terminal() || task.Status.State == a2a.TaskStateInputRequired {
			t.Fatalf("unexpected task state: %+v", task.Status)
		}
		select {
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-time.After(200 * time.Millisecond):
		}
	}
}

func TestLiveContextAndDisconnect(t *testing.T) {
	for _, row := range []struct {
		agent   string
		binding a2a.TransportProtocol
	}{{"codex", a2a.TransportProtocolJSONRPC}, {"opencode", a2a.TransportProtocolHTTPJSON}} {
		t.Run(row.agent, func(t *testing.T) {
			c := client(t, row.agent, row.binding)
			msg := a2a.NewMessage(a2a.MessageRoleUser, a2a.NewTextPart("Remember the marker BLUE_PINE_42 for this conversation. Reply exactly CONTEXT_READY. Do not use any tools."))
			res, err := c.SendMessage(t.Context(), &a2a.SendMessageRequest{Message: msg, Config: &a2a.SendMessageConfig{ReturnImmediately: true}})
			if err != nil {
				t.Fatal(err)
			}
			task := res.(*a2a.Task)
			c.Destroy()
			// A fresh client observes the accepted task after the original client is gone.
			c = client(t, row.agent, row.binding)
			defer c.Destroy()
			task = wait(t, c, task.ID)
			if !strings.Contains(text(task), "CONTEXT_READY") {
				t.Fatalf("bad initial result: %q", text(task))
			}
			msg = a2a.NewMessage(a2a.MessageRoleUser, a2a.NewTextPart("What marker did I ask you to remember? Reply with only the marker. Do not use any tools."))
			msg.ContextID = task.ContextID
			res, err = c.SendMessage(t.Context(), &a2a.SendMessageRequest{Message: msg, Config: &a2a.SendMessageConfig{ReturnImmediately: true}})
			if err != nil {
				t.Fatal(err)
			}
			next := wait(t, c, res.(*a2a.Task).ID)
			if !strings.Contains(text(next), "BLUE_PINE_42") {
				t.Fatalf("native context was not preserved: %q", text(next))
			}
			t.Logf("%s: standard %s, client disconnect, two native turns, context preserved", row.agent, row.binding)
		})
	}
}

func TestLiveCancel(t *testing.T) {
	if os.Getenv("CUEBO_LIVE_CANCEL") != "1" {
		t.Skip("set CUEBO_LIVE_CANCEL=1 to run native shell cancellation tests")
	}
	for _, agent := range []string{"codex", "opencode"} {
		t.Run(agent, func(t *testing.T) {
			c := client(t, agent, a2a.TransportProtocolJSONRPC)
			defer c.Destroy()
			msg := a2a.NewMessage(a2a.MessageRoleUser, a2a.NewTextPart("Use your shell tool to run sleep 30, then reply FINISHED. Do not run any other commands."))
			res, err := c.SendMessage(t.Context(), &a2a.SendMessageRequest{Message: msg, Config: &a2a.SendMessageConfig{ReturnImmediately: true}})
			if err != nil {
				t.Fatal(err)
			}
			id := res.(*a2a.Task).ID
			ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
			defer cancel()
			for {
				task, err := c.GetTask(ctx, &a2a.GetTaskRequest{ID: id})
				if err != nil {
					t.Fatal(err)
				}
				ready := task.Status.State == a2a.TaskStateInputRequired
				if task.Status.Message != nil {
					for _, p := range task.Status.Message.Parts {
						if strings.HasPrefix(p.Text(), "Running command:") || strings.HasPrefix(p.Text(), "Running tool:") || p.Text() == "OpenCode execution started" {
							ready = true
						}
					}
				}
				if ready {
					break
				}
				if task.Status.State.Terminal() {
					t.Fatalf("task ended before cancellation: %+v", task.Status)
				}
				select {
				case <-ctx.Done():
					t.Fatal(ctx.Err())
				case <-time.After(100 * time.Millisecond):
				}
			}
			cancelCtx, stop := context.WithTimeout(t.Context(), 20*time.Second)
			defer stop()
			task, err := c.CancelTask(cancelCtx, &a2a.CancelTaskRequest{ID: id})
			if err != nil {
				t.Fatal(err)
			}
			if task.Status.State != a2a.TaskStateCanceled {
				t.Fatalf("native cancellation was not confirmed: %+v", task.Status)
			}
		})
	}
}
