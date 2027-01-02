package backend

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/cuebo/cuebo-server/internal/apptools"
	"github.com/cuebo/cuebo-server/internal/config"
)

type claudeSink struct {
	captureSink
	events []Progress
}

func (s *claudeSink) Progress(p Progress) error {
	s.events = append(s.events, p)
	return nil
}

func TestClaudeTurn(t *testing.T) {
	dir := t.TempDir()
	cli := filepath.Join(dir, "claude")
	script := `#!/bin/sh
case " $* " in
 *" --input-format stream-json "*"--output-format stream-json "*) ;;
 *) exit 1 ;;
esac
read -r init
echo '{"type":"control_response","response":{"request_id":"init","subtype":"success","response":{"models":[{"value":"default","displayName":"Default"},{"value":"opus","displayName":"Opus"}]}}}'
read -r prompt || exit 0
case "$init" in *"private instruction"*) ;; *) exit 1 ;; esac
case "$prompt" in *"user prompt"*"YQ=="*"image/png"*) ;; *) exit 1 ;; esac
case " $* " in *" --resume prior --model opus "*) ;; *) exit 1 ;; esac
echo '{"type":"system","subtype":"init","session_id":"prior"}'
echo '{"type":"assistant","message":{"content":[{"type":"tool_use","name":"Bash","input":{"command":"demo"},"id":"tool1"}]}}'
echo '{"type":"control_request","request_id":"call","request":{"subtype":"can_use_tool","tool_name":"Bash","tool_use_id":"tool1","input":{"command":"demo"}}}'
read -r reply
case "$reply" in *'"behavior":"deny"'*) ;; *) exit 1 ;; esac
echo '{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"tool1","content":"denied","is_error":true}]}}'
echo '{"type":"stream_event","event":{"type":"content_block_delta","delta":{"type":"text_delta","text":"done"}}}'
echo '{"type":"assistant","message":{"content":[{"type":"text","text":"done"}]}}'
echo '{"type":"result","subtype":"success","result":"done","session_id":"prior"}'
`
	if err := os.WriteFile(cli, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	image := filepath.Join(dir, "image.png")
	if err := os.WriteFile(image, []byte("a"), 0600); err != nil {
		t.Fatal(err)
	}
	c := &Claude{Config: config.Agent{Command: cli, Workspace: dir, ApprovalPolicy: "on-request"}}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	catalog, err := c.Models(ctx)
	if err != nil || len(catalog.Models) != 2 || catalog.DefaultModel != "default" {
		t.Fatalf("model discovery: %+v %v", catalog, err)
	}
	sink := &claudeSink{}
	sink.approval = "deny"
	err = c.Run(ctx, Request{Text: "user prompt", Instruction: "private instruction", SessionID: "prior", Model: "opus", Files: []File{{Path: image, MediaType: "image/png"}}}, sink)
	if err != nil || sink.session != "prior" || sink.text != "done" || !sink.question.Approval || !strings.Contains(sink.question.Prompt, "demo") {
		t.Fatalf("turn: %+v %v", sink, err)
	}
	if len(sink.events) != 2 || sink.events[0].Name != "execute" || !sink.events[1].Failed || sink.events[1].Output != "denied" {
		t.Fatalf("progress: %+v", sink.events)
	}
}

func TestClaudeCancellation(t *testing.T) {
	dir := t.TempDir()
	cmd := filepath.Join(dir, "claude")
	if err := os.WriteFile(cmd, []byte("#!/bin/sh\nread -r prompt\nsleep 1 &\nexec cat\n"), 0700); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer cancel()
	c := &Claude{Config: config.Agent{Command: cmd, Workspace: dir}}
	if err := c.Run(ctx, Request{Text: "cancel"}, &captureSink{}); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("cancellation: %v", err)
	}
}

func TestClaudeNativeStream(t *testing.T) {
	if os.Getenv("CUEBO_TEST_CLAUDE") != "1" {
		t.Skip("set CUEBO_TEST_CLAUDE=1 to run the real CLI against loopback")
	}
	cli, err := exec.LookPath("claude")
	if err != nil {
		t.Fatal(err)
	}
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("CLAUDE_CONFIG_DIR", filepath.Join(home, "claude"))
	t.Setenv("CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC", "1")
	t.Setenv("ANTHROPIC_API_KEY", "local-test")
	t.Setenv("ANTHROPIC_AUTH_TOKEN", "")
	t.Setenv("CLAUDE_CODE_OAUTH_TOKEN", "")
	t.Setenv("NO_PROXY", "127.0.0.1,localhost")
	t.Setenv("TMPDIR", home)
	mux := http.NewServeMux()
	app := httptest.NewServer(mux)
	defer app.Close()
	broker, err := apptools.New(t.TempDir(), app.URL)
	if err != nil {
		t.Fatal(err)
	}
	for _, route := range broker.Routes() {
		mux.Handle(route.Pattern, route.Handler)
	}
	reg := httptest.NewRecorder()
	mux.ServeHTTP(reg, httptest.NewRequest("POST", "/v1/app-tools/sessions", strings.NewReader(`{"scope":"claude","tools":[{"name":"native_read","description":"Read a marker","inputSchema":{"type":"object","properties":{}}}]}`)))
	var registration struct{ ID string }
	if json.Unmarshal(reg.Body.Bytes(), &registration) != nil || registration.ID == "" {
		t.Fatal("registration failed")
	}
	seen := make(chan bool, 8)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request struct {
			Model string `json:"model"`
			Tools []struct {
				Name string `json:"name"`
			} `json:"tools"`
			Messages []struct {
				Role string `json:"role"`
			} `json:"messages"`
		}
		if json.NewDecoder(r.Body).Decode(&request) != nil {
			w.WriteHeader(400)
			return
		}
		available := false
		for _, tool := range request.Tools {
			if tool.Name == "mcp__cuebo_app__native_read" {
				available = true
			}
		}
		seen <- available
		w.Header().Set("Content-Type", "text/event-stream")
		event := func(name, body string) { fmt.Fprintf(w, "event: %s\ndata: {\"type\":%q,%s}\n\n", name, name, body) }
		event("message_start", fmt.Sprintf(`"message":{"id":"msg_%d","type":"message","role":"assistant","content":[],"model":%q,"stop_reason":null,"stop_sequence":null,"usage":{"input_tokens":12,"output_tokens":1}}`, len(request.Messages), request.Model))
		reason := "end_turn"
		if len(request.Messages) == 1 {
			event("content_block_start", `"index":0,"content_block":{"type":"tool_use","name":"Bash","id":"toolu_1","input":{}}`)
			event("content_block_delta", `"index":0,"delta":{"type":"input_json_delta","partial_json":"{\"command\":\"echo test > approved.txt\"}"}`)
			reason = "tool_use"
		} else {
			event("content_block_start", `"index":0,"content_block":{"type":"text","text":""}`)
			event("content_block_delta", `"index":0,"delta":{"type":"text_delta","text":"confirmed"}`)
		}
		event("content_block_stop", `"index":0`)
		event("message_delta", fmt.Sprintf(`"delta":{"stop_reason":%q,"stop_sequence":null},"usage":{"output_tokens":3}`, reason))
		fmt.Fprint(w, "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
	}))
	defer server.Close()
	t.Setenv("ANTHROPIC_BASE_URL", server.URL)
	cfg := config.Agent{Command: cli, Workspace: t.TempDir(), ApprovalPolicy: "on-request"}
	c := &Claude{Config: cfg}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	catalog, err := c.Models(ctx)
	if err != nil || len(catalog.Models) == 0 {
		t.Fatalf("native catalog: %v", err)
	}
	sink := &claudeSink{}
	sink.approval = "deny"
	err = c.Run(ctx, Request{Text: "test", AppToolSession: registration.ID, AppTools: broker}, sink)
	if err != nil || sink.text != "confirmed" || sink.questions != 1 || sink.session == "" {
		t.Fatalf("native turn: %v %+v", err, sink)
	}
	if _, err := os.Stat(filepath.Join(cfg.Workspace, "approved.txt")); !os.IsNotExist(err) {
		t.Fatal("denied action ran")
	}
	if len(seen) == 0 || !<-seen {
		t.Fatal("native agent did not discover App tools")
	}
	for len(seen) > 0 {
		<-seen
	}
	if files, _ := filepath.Glob(filepath.Join(home, "cuebo-claude-mcp-*.json")); len(files) > 0 {
		t.Fatal("MCP config leaked")
	}
	resumed := &claudeSink{}
	err = c.Run(ctx, Request{SessionID: sink.session, Text: "continue"}, resumed)
	if err != nil || resumed.session != sink.session || resumed.text != "confirmed" {
		t.Fatalf("native resume: %v %+v", err, resumed)
	}
	if len(seen) == 0 || <-seen {
		t.Fatal("disabled App tools persisted after resume")
	}
	transcript, err := c.Transcript(ctx, sink.session)
	if err != nil || len(transcript.Messages) < 4 || transcript.Messages[0].Text != "test" {
		t.Fatalf("native transcript: %v %+v", err, transcript)
	}
	fork := &claudeSink{}
	err = c.Run(ctx, Request{ForkFrom: sink.session, Text: "fork", Revision: transcript.Revision}, fork)
	if err != nil || fork.session == sink.session || fork.text != "confirmed" {
		t.Fatalf("native fork: %v %+v", err, fork)
	}
	page, err := c.Sessions(ctx, "")
	if err != nil || len(page.Sessions) != 2 {
		t.Fatalf("native session list: %v %+v", err, page)
	}
}
