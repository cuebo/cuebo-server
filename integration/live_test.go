// Package integration contains opt-in real-agent tests. CI never calls a model.
package integration

import (
	"context"
	"encoding/json"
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

type liveAgent struct {
	base string
	hc   *http.Client
}

func agentEndpoint(t *testing.T, agent string) liveAgent {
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
	return liveAgent{strings.TrimRight(origin, "/") + "/agents/" + agent, hc}
}

func (a liveAgent) client(t *testing.T, binding a2a.TransportProtocol) *a2aclient.Client {
	t.Helper()
	card, err := agentcard.NewResolver(a.hc).Resolve(t.Context(), a.base+"/.well-known/agent-card.json")
	if err != nil {
		t.Fatal(err)
	}
	for _, i := range card.SupportedInterfaces {
		if i.ProtocolBinding == binding {
			card.SupportedInterfaces = []*a2a.AgentInterface{i}
			break
		}
	}
	c, err := a2aclient.NewFromCard(t.Context(), card, a2aclient.WithJSONRPCTransport(a.hc), a2aclient.WithRESTTransport(a.hc))
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func (a liveAgent) newContext(t *testing.T) string {
	t.Helper()
	// Only retire this test's locally generated ID, even if SendMessage fails
	// after acceptance or the server replies with a different context.
	id := a2a.NewContextID()
	scope := "cuebo-integration:" + id
	t.Cleanup(func() {
		// t.Context() is canceled before cleanup starts.
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		body := fmt.Sprintf(`{"scope":%q,"contextId":%q,"generation":1,"reset":true}`, scope, id)
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, a.base+"/contexts/sync", strings.NewReader(body))
		if err != nil {
			t.Errorf("create context cleanup request: %v", err)
			return
		}
		req.Header.Set("Content-Type", "application/json")
		resp, err := a.hc.Do(req)
		if err != nil {
			t.Errorf("clean up test context %s: %v", id, err)
			return
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Errorf("clean up test context %s: %s", id, resp.Status)
			return
		}
		var out struct {
			Scope, ContextID string
			Generation       int64
			Resetting        bool
		}
		if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
			t.Errorf("decode context cleanup response: %v", err)
		} else if out.Scope != scope || out.Generation != 1 || out.Resetting || out.ContextID == "" || out.ContextID == id {
			t.Errorf("server did not confirm reset of test context %s", id)
		}
	})
	return id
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
			agent := agentEndpoint(t, row.agent)
			c := agent.client(t, row.binding)
			id := agent.newContext(t)
			msg := a2a.NewMessage(a2a.MessageRoleUser, a2a.NewTextPart("Remember the marker BLUE_PINE_42 for this conversation. Reply exactly CONTEXT_READY. Do not use any tools."))
			msg.ContextID = id
			res, err := c.SendMessage(t.Context(), &a2a.SendMessageRequest{Message: msg, Config: &a2a.SendMessageConfig{ReturnImmediately: true}})
			c.Destroy()
			if err != nil {
				t.Fatal(err)
			}
			task := res.(*a2a.Task)
			// A fresh client observes the accepted task after the original client is gone.
			c = agent.client(t, row.binding)
			defer c.Destroy()
			task = wait(t, c, task.ID)
			if !strings.Contains(text(task), "CONTEXT_READY") {
				t.Fatalf("bad initial result: %q", text(task))
			}
			if task.ContextID != id {
				t.Fatal("server changed the test context ID")
			}
			msg = a2a.NewMessage(a2a.MessageRoleUser, a2a.NewTextPart("What marker did I ask you to remember? Reply with only the marker. Do not use any tools."))
			msg.ContextID = id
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
			endpoint := agentEndpoint(t, agent)
			c := endpoint.client(t, a2a.TransportProtocolJSONRPC)
			defer c.Destroy()
			msg := a2a.NewMessage(a2a.MessageRoleUser, a2a.NewTextPart("Use your shell tool to run sleep 30, then reply FINISHED. Do not run any other commands."))
			msg.ContextID = endpoint.newContext(t)
			res, err := c.SendMessage(t.Context(), &a2a.SendMessageRequest{Message: msg, Config: &a2a.SendMessageConfig{ReturnImmediately: true}})
			if err != nil {
				t.Fatal(err)
			}
			submitted := res.(*a2a.Task)
			if submitted.ContextID != msg.ContextID {
				t.Fatal("server changed the test context ID")
			}
			id := submitted.ID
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
