// cuebo-client is a standard A2A smoke client, using the same official Go SDK as the app.
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"strings"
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
	if r.URL.Scheme != a.origin.Scheme || r.URL.Host != a.origin.Host {
		return nil, fmt.Errorf("refusing to send the gateway token to a different origin")
	}
	r = r.Clone(r.Context())
	r.Header = r.Header.Clone()
	r.Header.Set("Authorization", "Bearer "+a.token)
	return http.DefaultTransport.RoundTrip(r)
}

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
func run() error {
	cardURL := flag.String("card", "", "Agent Card URL")
	tokenFile := flag.String("token-file", ".state/token", "Bearer token file")
	prompt := flag.String("prompt", "Reply with CUEBO_OK", "message text")
	contextID := flag.String("context", "", "existing A2A context ID")
	taskID := flag.String("task", "", "existing task ID")
	action := flag.String("action", "stream", "stream, send, get, subscribe, cancel, or list")
	binding := flag.String("binding", "JSONRPC", "JSONRPC or HTTP+JSON")
	timeout := flag.Duration("timeout", 3*time.Minute, "client observation timeout (does not cancel the task)")
	flag.Parse()
	if *cardURL == "" {
		return fmt.Errorf("-card is required")
	}
	b, err := os.ReadFile(*tokenFile)
	if err != nil {
		return err
	}
	origin, err := url.Parse(*cardURL)
	if err != nil {
		return err
	}
	hc := &http.Client{Transport: auth{token: strings.TrimSpace(string(b)), origin: origin}, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	ctx, cancel := context.WithTimeout(context.Background(), *timeout)
	defer cancel()
	card, err := agentcard.NewResolver(hc).Resolve(ctx, *cardURL)
	if err != nil {
		return err
	}
	for _, i := range card.SupportedInterfaces {
		if string(i.ProtocolBinding) == *binding {
			card.SupportedInterfaces = []*a2a.AgentInterface{i}
			break
		}
	}
	client, err := a2aclient.NewFromCard(ctx, card, a2aclient.WithJSONRPCTransport(hc), a2aclient.WithRESTTransport(hc))
	if err != nil {
		return err
	}
	defer client.Destroy()
	enc := json.NewEncoder(os.Stdout)
	msg := a2a.NewMessage(a2a.MessageRoleUser, a2a.NewTextPart(*prompt))
	msg.ContextID = *contextID
	msg.TaskID = a2a.TaskID(*taskID)
	switch *action {
	case "stream":
		for event, err := range client.SendStreamingMessage(ctx, &a2a.SendMessageRequest{Message: msg}) {
			if err != nil {
				return err
			}
			if err = enc.Encode(a2a.StreamResponse{Event: event}); err != nil {
				return err
			}
			if err = failed(event); err != nil {
				return err
			}
		}
	case "subscribe":
		for event, err := range client.SubscribeToTask(ctx, &a2a.SubscribeToTaskRequest{ID: msg.TaskID}) {
			if err != nil {
				return err
			}
			if err = enc.Encode(a2a.StreamResponse{Event: event}); err != nil {
				return err
			}
			if err = failed(event); err != nil {
				return err
			}
		}
	case "send":
		r, err := client.SendMessage(ctx, &a2a.SendMessageRequest{Message: msg, Config: &a2a.SendMessageConfig{ReturnImmediately: true}})
		if err != nil {
			return err
		}
		return enc.Encode(r)
	case "get":
		r, err := client.GetTask(ctx, &a2a.GetTaskRequest{ID: msg.TaskID})
		if err != nil {
			return err
		}
		return enc.Encode(r)
	case "cancel":
		r, err := client.CancelTask(ctx, &a2a.CancelTaskRequest{ID: msg.TaskID})
		if err != nil {
			return err
		}
		return enc.Encode(r)
	case "list":
		r, err := client.ListTasks(ctx, &a2a.ListTasksRequest{ContextID: *contextID, IncludeArtifacts: true})
		if err != nil {
			return err
		}
		return enc.Encode(r)
	default:
		return fmt.Errorf("unknown action %q", *action)
	}
	return nil
}

func failed(ev a2a.Event) error {
	var status a2a.TaskStatus
	switch v := ev.(type) {
	case *a2a.Task:
		status = v.Status
	case *a2a.TaskStatusUpdateEvent:
		status = v.Status
	default:
		return nil
	}
	if status.State != a2a.TaskStateFailed {
		return nil
	}
	message := "remote task failed"
	if status.Message != nil {
		for _, p := range status.Message.Parts {
			if p.Text() != "" {
				message = p.Text()
				break
			}
		}
	}
	return fmt.Errorf("%s", message)
}
