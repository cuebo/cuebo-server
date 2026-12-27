package backend

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/cuebo/cuebo-server/internal/config"
)

// OpenCode targets the native v2 HTTP API. The OpenCode server owns execution.
type OpenCode struct {
	toolInstances map[string]*OpenCode
	toolInstance  bool
	toolClosed    bool
	toolMu        sync.Mutex
	Config        config.Agent
	Client        *http.Client
	managedMu     sync.Mutex
	managed       *exec.Cmd
	managedDone   chan error
	managedClosed bool
	connection    atomic.Pointer[ocConnection]
}

func (o *OpenCode) client() *http.Client {
	if o.Client != nil {
		return o.Client
	}
	return http.DefaultClient
}
func (o *OpenCode) request(ctx context.Context, method, path string, body any) (*http.Response, error) {
	var r io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		r = bytes.NewReader(b)
	}
	endpoint, password := o.Config.Endpoint, ""
	if connection := o.connection.Load(); connection != nil {
		endpoint, password = connection.endpoint, connection.password
	}
	req, err := http.NewRequestWithContext(ctx, method, strings.TrimRight(endpoint, "/")+path, r)
	if err != nil {
		return nil, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if password != "" {
		req.SetBasicAuth("opencode", password)
	} else if o.Config.PasswordEnv != "" {
		password, ok := os.LookupEnv(o.Config.PasswordEnv)
		if !ok || password == "" {
			return nil, fmt.Errorf("OpenCode password environment variable %s is unset", o.Config.PasswordEnv)
		}
		req.SetBasicAuth("opencode", password)
	}
	resp, err := o.client().Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		defer resp.Body.Close()
		return nil, &ocHTTPError{method: method, path: path, status: resp.StatusCode}
	}
	return resp, nil
}
func (o *OpenCode) call(ctx context.Context, method, path string, in, out any) error {
	x, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	resp, err := o.request(x, method, path, in)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if out == nil {
		_, err = io.Copy(io.Discard, resp.Body)
		return err
	}
	return json.NewDecoder(io.LimitReader(resp.Body, 16<<20)).Decode(out)
}

type ocEvent struct {
	Type string `json:"type"`
	Data struct {
		SessionID          string         `json:"sessionID"`
		AssistantMessageID string         `json:"assistantMessageID"`
		Ordinal            int            `json:"ordinal"`
		Name               string         `json:"name"`
		Text               string         `json:"text"`
		Input              map[string]any `json:"input"`
		Metadata           map[string]any `json:"metadata"`
		Content            []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
		ID        string          `json:"id"`
		Delta     string          `json:"delta"`
		Action    string          `json:"action"`
		Resources []string        `json:"resources"`
		Error     json.RawMessage `json:"error"`
		Form      *ocForm         `json:"form"`
	} `json:"data"`
}
type ocPacket struct {
	event ocEvent
	err   error
}

func readSSE(ctx context.Context, body io.ReadCloser, out chan<- ocPacket) {
	defer body.Close()
	defer close(out)
	scan := bufio.NewScanner(body)
	scan.Buffer(make([]byte, 4096), 16<<20)
	var data []string
	send := func() bool {
		if len(data) == 0 {
			return true
		}
		var ev ocEvent
		err := json.Unmarshal([]byte(strings.Join(data, "\n")), &ev)
		data = nil
		select {
		case out <- ocPacket{ev, err}:
			return true
		case <-ctx.Done():
			return false
		}
	}
	for scan.Scan() {
		line := scan.Text()
		if line == "" {
			if !send() {
				return
			}
		} else if strings.HasPrefix(line, "data:") {
			data = append(data, strings.TrimPrefix(strings.TrimPrefix(line, "data:"), " "))
		}
	}
	if !send() {
		return
	}
	if err := scan.Err(); err != nil {
		select {
		case out <- ocPacket{err: err}:
		case <-ctx.Done():
		}
	}
}

func (o *OpenCode) Run(ctx context.Context, req Request, sink Sink) error {
	if req.AppToolSession != "" && !o.toolInstance {
		o.toolMu.Lock()
		if o.toolClosed {
			o.toolMu.Unlock()
			return fmt.Errorf("OpenCode service is closed")
		}
		if o.toolInstances == nil {
			o.toolInstances = map[string]*OpenCode{}
		}
		child := o.toolInstances[req.AppToolSession]
		if child == nil {
			if len(o.toolInstances) >= 32 {
				o.toolMu.Unlock()
				return fmt.Errorf("App tool runtime limit reached")
			}
			cfg := o.Config
			cfg.Endpoint = ""
			cfg.PasswordEnv = ""
			child = &OpenCode{Config: cfg, toolInstance: true}
			o.toolInstances[req.AppToolSession] = child
		}
		o.toolMu.Unlock()
		return child.Run(ctx, req, sink)
	}

	if err := o.ensureManaged(ctx); err != nil {
		return err
	}
	if req.AppToolSession != "" {
		endpoint, token, err := req.AppTools.MCP(req.AppToolSession)
		if err != nil {
			return err
		}
		body := map[string]any{"config": map[string]any{"type": "remote", "url": endpoint, "headers": map[string]string{"Authorization": "Bearer " + token}, "oauth": false, "protocol": "legacy", "timeout": map[string]int{"execution": 86400000}}}
		location := "?location[directory]=" + url.QueryEscape(o.Config.Workspace)
		if err := o.call(ctx, "PUT", "/api/experimental/mcp/cuebo_app"+location, body, nil); err != nil {
			return fmt.Errorf("connect App tools (OpenCode v2.6.4+ required): %w", err)
		}
		ready, stop := context.WithTimeout(ctx, 35*time.Second)
		err = o.waitAppTools(ready, location)
		stop()
		if err != nil {
			return err
		}
	}
	var info map[string]any
	if err := o.call(ctx, "GET", "/api/info", nil, &info); err != nil {
		return fmt.Errorf("OpenCode v2 server is required: %w", err)
	}
	model := req.Model
	if model == "" {
		model = o.Config.Model
	}
	sessionID := req.SessionID
	if sessionID == "" && req.ForkFrom != "" {
		if !ValidSessionID(req.ForkFrom) {
			return fmt.Errorf("invalid OpenCode session")
		}
		var fork struct{ Data struct{ ID string } }
		if err := o.call(ctx, "POST", "/api/session/"+req.ForkFrom+"/fork", map[string]any{}, &fork); err != nil {
			return err
		}
		if !ValidSessionID(fork.Data.ID) || fork.Data.ID == req.ForkFrom {
			return fmt.Errorf("invalid OpenCode fork")
		}
		sessionID = fork.Data.ID
		if err := sink.Session(sessionID); err != nil {
			return err
		}
	}
	if sessionID == "" {
		body := map[string]any{"location": map[string]string{"directory": o.Config.Workspace}}
		if name := openCodePromptTitle(req.Text); name != "" {
			body["title"] = name
		} else if len(req.Files) > 0 {
			body["title"] = "[Attachment]"
		}
		if model != "" {
			ref, e := splitOpenCodeModel(model)
			if e != nil {
				return e
			}
			body["model"] = ref
		}
		var res struct {
			Data struct {
				ID string `json:"id"`
			} `json:"data"`
		}
		if err := o.call(ctx, "POST", "/api/session", body, &res); err != nil {
			return err
		}
		sessionID = res.Data.ID
		if sessionID == "" {
			return fmt.Errorf("OpenCode returned no session ID")
		}
		if err := sink.Session(sessionID); err != nil {
			return err
		}
	}
	base := "/api/session/" + url.PathEscape(sessionID)
	if (req.SessionID != "" || req.ForkFrom != "") && model != "" {
		ref, e := splitOpenCodeModel(model)
		if e != nil {
			return e
		}
		if err := o.call(ctx, "POST", base+"/model", map[string]any{"model": ref}, nil); err != nil {
			return err
		}
	}

	streamCtx, stopStream := context.WithCancel(ctx)
	defer stopStream()
	resp, err := o.request(streamCtx, "GET", "/api/event", nil)
	if err != nil {
		return err
	}
	packets := make(chan ocPacket, 128)
	go readSSE(streamCtx, resp.Body, packets)
	started := time.Now().UnixMilli()
	var submitted struct {
		Data struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	text := req.Text
	if req.Instruction != "" {
		text = "<cuebo_agent_context>\n" + req.Instruction + "\n</cuebo_agent_context>\n\n" + text
	}
	body := map[string]any{"text": text}
	if len(req.Files) > 0 {
		files := make([]map[string]string, 0, len(req.Files))
		for _, file := range req.Files {
			files = append(files, map[string]string{"uri": (&url.URL{Scheme: "file", Path: file.Path}).String(), "name": file.Name})
		}
		body["files"] = files
	}
	if err = o.call(ctx, "POST", base+"/prompt", body, &submitted); err != nil {
		return err
	}
	messageID := submitted.Data.ID
	if messageID == "" {
		return fmt.Errorf("OpenCode accepted a prompt without returning its message ID; delivery is unconfirmed")
	}
	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()
	var asks sync.Mutex
	seenPermissions := map[string]bool{}
	askPermission := func(ev ocEvent) {
		if ev.Data.ID == "" || seenPermissions[ev.Data.ID] {
			return
		}
		seenPermissions[ev.Data.ID] = true
		go func() {
			asks.Lock()
			defer asks.Unlock()
			answer, err := sink.Ask(ctx, Question{Prompt: ev.Data.Action + "\n" + strings.Join(ev.Data.Resources, "\n"), Approval: true})
			decision := "reject"
			if err == nil && answer == "approve" {
				decision = "once"
			} else if err == nil && answer == "approve-session" {
				decision = "always"
			}
			_ = o.call(ctx, "POST", base+"/permission/"+url.PathEscape(ev.Data.ID)+"/reply", map[string]string{"decision": decision}, nil)
		}()
	}
	interactionErrors := make(chan error, 1)
	seenForms := map[string]bool{}
	askForm := func(form ocForm) {
		if form.ID == "" || form.SessionID != sessionID || seenForms[form.ID] {
			return
		}
		seenForms[form.ID] = true
		go func() {
			asks.Lock()
			defer asks.Unlock()
			if err := o.answerForm(ctx, base, form, sink); err != nil && ctx.Err() == nil {
				select {
				case interactionErrors <- err:
				default:
				}
			}
		}()
	}
	finish := func(outcome string) error {
		if outcome == "interrupted" {
			return context.Canceled
		}
		if outcome != "succeeded" {
			return fmt.Errorf("OpenCode execution %s", outcome)
		}
		text, err := o.finalText(ctx, base, messageID)
		if err != nil {
			return err
		}
		return sink.ReplaceText(text)
	}
	progress := &ocProgress{}
	for {
		select {
		case <-ctx.Done():
			x, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			var result struct {
				Interrupted bool `json:"interrupted"`
			}
			if err := o.call(x, "POST", base+"/interrupt", nil, &result); err != nil {
				return fmt.Errorf("OpenCode cancellation outcome is unconfirmed: %w", err)
			}
			if result.Interrupted {
				return context.Canceled
			}
			return fmt.Errorf("OpenCode did not confirm interrupting this execution")
		case interactionErr := <-interactionErrors:
			return interactionErr
		case packet, ok := <-packets:
			if !ok {
				packets = nil
				continue
			}
			if packet.err != nil {
				packets = nil
				continue
			} // keep querying native state; never resend
			ev := packet.event
			if ev.Type == "form.created" && ev.Data.Form != nil {
				askForm(*ev.Data.Form)
				continue
			}
			if ev.Data.SessionID != sessionID {
				continue
			}
			if handled, progressErr := progress.handle(ev, sink); handled || progressErr != nil {
				if progressErr != nil {
					return progressErr
				}
				continue
			}
			switch ev.Type {
			case "session.execution.started":
				if err = sink.Status("OpenCode execution started"); err != nil {
					return err
				}
			case "session.tool.called":
				if err = sink.Status("Running tool: " + ev.Data.ID); err != nil {
					return err
				}
			case "session.text.delta":
				if err = sink.Text(ev.Data.Delta); err != nil {
					return err
				}
			case "session.execution.succeeded":
				return finish("succeeded")
			case "session.execution.failed":
				return fmt.Errorf("OpenCode execution failed: %s", ev.Data.Error)
			case "session.execution.interrupted":
				return context.Canceled
			case "permission.asked":
				askPermission(ev)
			}
		case <-ticker.C:
			var state struct {
				Data struct {
					Outcome string `json:"outcome"`
					Time    struct {
						Busy int64 `json:"busy"`
						Idle int64 `json:"idle"`
					} `json:"time"`
				} `json:"data"`
			}
			if err = o.call(ctx, "GET", base, nil, &state); err != nil {
				return err
			}
			if state.Data.Time.Idle >= started && state.Data.Time.Idle >= state.Data.Time.Busy && state.Data.Outcome != "" {
				return finish(state.Data.Outcome)
			}
			var forms struct {
				Data []ocForm `json:"data"`
			}
			if o.call(ctx, "GET", base+"/form", nil, &forms) == nil {
				for _, form := range forms.Data {
					askForm(form)
				}
			}
			// Pending permissions are durable even if their transient SSE event was missed.
			var pending struct {
				Data []json.RawMessage `json:"data"`
			}
			if o.call(ctx, "GET", base+"/permission", nil, &pending) == nil {
				for _, raw := range pending.Data {
					var ev ocEvent
					if json.Unmarshal(raw, &ev.Data) == nil {
						askPermission(ev)
					}
				}
			}
		}
	}
}

// Read the durable native transcript to reconcile deltas missed by the event stream.
func (o *OpenCode) finalText(ctx context.Context, base, messageID string) (string, error) {
	path := base + "/message?order=desc&limit=100"
	var text []string
	for {
		var page struct {
			Data []struct {
				ID      string `json:"id"`
				Type    string `json:"type"`
				Content []struct {
					Type string `json:"type"`
					Text string `json:"text"`
				} `json:"content"`
			} `json:"data"`
			Cursor struct {
				Next *string `json:"next"`
			} `json:"cursor"`
		}
		if err := o.call(ctx, "GET", path, nil, &page); err != nil {
			return "", err
		}
		for _, m := range page.Data {
			if m.ID == messageID {
				for i, j := 0, len(text)-1; i < j; i, j = i+1, j-1 {
					text[i], text[j] = text[j], text[i]
				}
				return strings.Join(text, "\n"), nil
			}
			if m.Type == "assistant" {
				var parts []string
				for _, p := range m.Content {
					if p.Type == "text" {
						parts = append(parts, p.Text)
					}
				}
				if len(parts) > 0 {
					text = append(text, strings.Join(parts, ""))
				}
			}
		}
		if page.Cursor.Next == nil || *page.Cursor.Next == "" {
			return "", fmt.Errorf("OpenCode transcript did not contain the submitted message")
		}
		path = base + "/message?cursor=" + url.QueryEscape(*page.Cursor.Next)
	}
}

func (o *OpenCode) waitAppTools(ctx context.Context, location string) error {
	for {
		var catalog struct {
			Data []struct {
				Name   string `json:"name"`
				Status struct {
					Status string `json:"status"`
				} `json:"status"`
			} `json:"data"`
		}
		if err := o.call(ctx, "GET", "/api/mcp"+location, nil, &catalog); err != nil {
			return err
		}
		found := false
		for _, s := range catalog.Data {
			if s.Name != "cuebo_app" {
				continue
			}
			found = true
			switch s.Status.Status {
			case "connected":
				return nil
			case "pending":
			default:
				return fmt.Errorf("OpenCode App MCP connection is %s", s.Status.Status)
			}
		}
		if !found {
			return fmt.Errorf("OpenCode App MCP catalog missing")
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("OpenCode App MCP connection timed out: %w", ctx.Err())
		case <-time.After(150 * time.Millisecond):
		}
	}
}

type ocHTTPError struct {
	method, path string
	status       int
}

func (e *ocHTTPError) Error() string {
	return fmt.Sprintf("OpenCode %s %s returned HTTP %d", e.method, e.path, e.status)
}
