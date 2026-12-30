package backend

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/cuebo/cuebo-server/internal/config"
)

type captureSink struct {
	mu            sync.Mutex
	text, session string
	questions     int
	question      Question
	approval      string
}

func (s *captureSink) Session(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.session = id
	return nil
}
func (s *captureSink) Text(d string) error { s.mu.Lock(); defer s.mu.Unlock(); s.text += d; return nil }
func (s *captureSink) ReplaceText(d string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.text = d
	return nil
}
func (*captureSink) Status(string) error { return nil }
func (s *captureSink) Ask(ctx context.Context, q Question) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.questions++
	s.question = q
	return s.approval, nil
}

// The test binary becomes a native JSON-RPC peer in a child process.
func TestMain(m *testing.M) {
	if os.Getenv("CUEBO_OPENCODE_FIXTURE") == "1" {
		managedOpenCodePeer()
		os.Exit(0)
	}
	if os.Getenv("CUEBO_CODEX_FIXTURE") == "1" {
		codexPeer()
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func managedOpenCodePeer() {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		os.Exit(2)
	}
	fmt.Println("server listening on http://" + listener.Addr().String())
	// Like configured OpenCode, this peer never prints its supplied password.
	_ = http.Serve(listener, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		user, password, ok := r.BasicAuth()
		if !ok || user != "opencode" || password != os.Getenv("OPENCODE_SERVER_PASSWORD") {
			w.WriteHeader(401)
			return
		}
		fmt.Fprint(w, `{"data":{}}`)
	}))
}

func TestManagedOpenCodeStartsWithoutLoggingPassword(t *testing.T) {
	t.Setenv("CUEBO_OPENCODE_FIXTURE", "1")
	b := &OpenCode{Config: config.Agent{Command: os.Args[0], Workspace: t.TempDir()}}
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	if err := b.ensureManaged(ctx); err != nil {
		t.Fatal(err)
	}
	pid := b.managed.Process.Pid
	var info map[string]any
	if err := b.call(ctx, "GET", "/api/info", nil, &info); err != nil {
		t.Fatal(err)
	}
	if err := b.ensureManaged(ctx); err != nil || b.managed.Process.Pid != pid {
		t.Fatal("managed service was not reused", err)
	}
	if err := b.Close(); err != nil {
		t.Fatal(err)
	}
	if err := b.ensureManaged(ctx); err == nil {
		t.Fatal("closed backend restarted")
	}
}
func codexPeer() {
	if marker := os.Getenv("CUEBO_CODEX_START_MARKER"); marker != "" {
		file, err := os.OpenFile(marker, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0600)
		if err != nil {
			os.Exit(10)
		}
		fmt.Fprintln(file, os.Getpid())
		file.Close()
	}
	enc := json.NewEncoder(os.Stdout)
	scan := bufio.NewScanner(os.Stdin)
	send := func(v any) { _ = enc.Encode(v) }
	turn := "turn-1"
	thread := "thread-1"
	turns := 0
	completed := func(status string) {
		send(map[string]any{"method": "turn/completed", "params": map[string]any{"threadId": thread, "turn": map[string]any{"id": turn, "status": status}}})
	}
	for scan.Scan() {
		var f rpcFrame
		if json.Unmarshal(scan.Bytes(), &f) != nil {
			os.Exit(2)
		}
		switch f.Method {
		case "initialize":
			send(map[string]any{"id": f.ID, "result": map[string]any{}})
		case "initialized":
		case "model/list":
			send(map[string]any{"id": f.ID, "result": map[string]any{"data": []any{map[string]any{"id": "fixture-id", "model": "fixture-model", "displayName": "Fixture Model", "isDefault": true}}}})
		case "thread/list":
			send(map[string]any{"id": f.ID, "result": json.RawMessage(`{"data":[{"id":"existing","preview":"Remote title","updatedAt":10}],"nextCursor":"second"}`)})
		case "thread/read":
			send(map[string]any{"id": f.ID, "result": json.RawMessage(`{"thread":{"id":"existing","name":"Remote title","updatedAt":10}}`)})
		case "thread/turns/list":
			send(map[string]any{"id": f.ID, "result": json.RawMessage(`{"data":[{"startedAt":9,"items":[{"type":"userMessage","content":[{"type":"text","text":"hello"}]},{"type":"reasoning","text":"hidden"},{"type":"agentMessage","text":"**answer**"}]}]}`)})
		case "account/rateLimits/read":
			send(map[string]any{"id": f.ID, "result": json.RawMessage(`{"rateLimits":{"primary":{"usedPercent":25,"windowDurationMins":300,"resetsAt":55}}}`)})
		case "thread/fork":
			if !strings.Contains(string(f.Params), "existing") {
				os.Exit(5)
			}
			thread = "copy"
			send(map[string]any{"id": f.ID, "result": map[string]any{"thread": map[string]string{"id": thread}}})
		case "thread/start", "thread/resume":
			var params struct {
				ThreadID string `json:"threadId"`
			}
			_ = json.Unmarshal(f.Params, &params)
			if params.ThreadID != "" {
				thread = params.ThreadID
			}
			send(map[string]any{"id": f.ID, "result": map[string]any{"thread": map[string]string{"id": thread}}})
		case "turn/start":
			turns++
			turn = fmt.Sprintf("turn-%d", turns)
			if expected := os.Getenv("CUEBO_EXPECT_MODEL"); expected != "" {
				var params struct {
					Model string `json:"model"`
					Input []struct {
						Type string `json:"type"`
						Path string `json:"path"`
					} `json:"input"`
				}
				if json.Unmarshal(f.Params, &params) != nil || params.Model != expected || len(params.Input) != 2 || params.Input[1].Type != "localImage" || params.Input[1].Path != os.Getenv("CUEBO_EXPECT_IMAGE") {
					os.Exit(9)
				}
			}
			send(map[string]any{"id": f.ID, "result": map[string]any{"turn": map[string]string{"id": turn}}})
			if thread == "copy" {
				send(map[string]any{"method": "thread/tokenUsage/updated", "params": json.RawMessage(`{"threadId":"copy","tokenUsage":{"last":{"totalTokens":123},"modelContextWindow":1000}}`)})
			}
			if strings.Contains(string(f.Params), "block") {
				continue
			}
			send(map[string]any{"id": 1000, "method": "item/commandExecution/requestApproval", "params": map[string]string{"threadId": thread, "turnId": turn, "command": "echo fixture", "cwd": "/workspace"}})
		case "turn/interrupt":
			_ = os.WriteFile(os.Getenv("CUEBO_CANCEL_MARKER"), []byte("interrupted"), 0600)
			send(map[string]any{"id": f.ID, "result": map[string]any{}})
			completed("interrupted")
		default:
			if string(f.ID) == "1000" {
				var r struct {
					Decision string `json:"decision"`
				}
				_ = json.Unmarshal(f.Result, &r)
				if r.Decision != "accept" {
					os.Exit(3)
				}
				send(map[string]any{"method": "item/agentMessage/delta", "params": map[string]string{"threadId": thread, "turnId": turn, "delta": "native answer"}})
				completed("completed")
			}
		}
	}
}

func TestCodexNativeApprovalAndResume(t *testing.T) {
	t.Setenv("CUEBO_CODEX_FIXTURE", "1")
	b := &Codex{Config: config.Agent{Command: os.Args[0], Workspace: t.TempDir(), ApprovalPolicy: "on-request"}}
	s := &captureSink{approval: "approve"}
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	if err := b.Run(ctx, Request{SessionID: "thread-1", MessageID: "message-1", Text: "hello"}, s); err != nil {
		t.Fatal(err)
	}
	if s.text != "native answer" || s.session != "thread-1" || s.questions != 1 || !s.question.Approval {
		t.Fatalf("bad native translation: %+v", s)
	}
}

func TestCodexCancelInterruptsNativeTurn(t *testing.T) {
	t.Setenv("CUEBO_CODEX_FIXTURE", "1")
	marker := filepath.Join(t.TempDir(), "interrupt")
	t.Setenv("CUEBO_CANCEL_MARKER", marker)
	b := &Codex{Config: config.Agent{Command: os.Args[0], Workspace: t.TempDir(), ApprovalPolicy: "on-request"}}
	ctx, cancel := context.WithCancel(t.Context())
	s := &captureSink{}
	done := make(chan error, 1)
	go func() { done <- b.Run(ctx, Request{Text: "block"}, s) }()
	deadline := time.Now().Add(2 * time.Second)
	for {
		s.mu.Lock()
		ready := s.session != ""
		s.mu.Unlock()
		if ready {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("native setup timed out")
		}
		time.Sleep(time.Millisecond)
	}
	// Session is saved before turn/start; allow the native peer to acknowledge it.
	time.Sleep(20 * time.Millisecond)
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("native cancellation timed out")
	}
	if _, err := os.Stat(marker); err != nil {
		t.Fatal("turn/interrupt did not reach the native peer")
	}
}

func TestOpenCodeRecoversFromEventDisconnectWithoutResending(t *testing.T) {
	var prompts int
	var message string
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/info", func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, `{"data":{}}`) })
	mux.HandleFunc("POST /api/session", func(w http.ResponseWriter, r *http.Request) {
		var in struct{ Title string }
		if err := json.NewDecoder(r.Body).Decode(&in); err != nil || in.Title != "hello" {
			t.Errorf("unexpected session title %q: %v", in.Title, err)
		}
		fmt.Fprint(w, `{"data":{"id":"ses_fixture"}}`)
	})
	mux.HandleFunc("GET /api/event", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"type\":\"server.connected\"}\n\n")
		w.(http.Flusher).Flush()
	})
	mux.HandleFunc("POST /api/session/ses_fixture/prompt", func(w http.ResponseWriter, r *http.Request) {
		var p struct {
			ID string `json:"id"`
		}
		_ = json.NewDecoder(r.Body).Decode(&p)
		message = "msg_fixture"
		prompts++
		fmt.Fprint(w, `{"data":{"id":"msg_fixture"}}`)
	})
	mux.HandleFunc("GET /api/session/ses_fixture", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"outcome": "succeeded", "time": map[string]int64{"busy": time.Now().Add(-time.Second).UnixMilli(), "idle": time.Now().UnixMilli()}}})
	})
	mux.HandleFunc("GET /api/session/ses_fixture/message", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"data": []any{map[string]any{"id": "assistant", "type": "assistant", "content": []any{map[string]string{"type": "text", "text": "durable answer"}}}, map[string]string{"id": message, "type": "user"}}, "cursor": map[string]any{"next": nil}})
	})
	server := httptest.NewServer(mux)
	defer server.Close()
	b := &OpenCode{Config: config.Agent{Endpoint: server.URL, Workspace: t.TempDir()}}
	s := &captureSink{}
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
	defer cancel()
	if err := b.Run(ctx, Request{MessageID: "unique-message", Text: "hello\n\nFiles to return to the user must be written to hidden", Instruction: "private"}, s); err != nil {
		t.Fatal(err)
	}
	if prompts != 1 || s.text != "durable answer" || s.session != "ses_fixture" {
		t.Fatalf("bad recovery: prompts=%d sink=%+v", prompts, s)
	}
}

func TestOpenCodePermissionRoundTrip(t *testing.T) {
	replied := make(chan struct{})
	var decision string
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/info", func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, `{"data":{}}`) })
	mux.HandleFunc("POST /api/session/ses_fixture/prompt", func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, `{"data":{"id":"msg_fixture"}}`) })
	mux.HandleFunc("GET /api/event", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"type\":\"permission.asked\",\"data\":{\"sessionID\":\"ses_fixture\",\"id\":\"permission1\",\"action\":\"shell\",\"resources\":[\"echo hi\"]}}\n\n")
		w.(http.Flusher).Flush()
		select {
		case <-replied:
			fmt.Fprint(w, "data: {\"type\":\"session.execution.succeeded\",\"data\":{\"sessionID\":\"ses_fixture\"}}\n\n")
		case <-r.Context().Done():
		}
	})
	mux.HandleFunc("POST /api/session/ses_fixture/permission/permission1/reply", func(w http.ResponseWriter, r *http.Request) {
		var p struct {
			Decision string `json:"decision"`
		}
		_ = json.NewDecoder(r.Body).Decode(&p)
		decision = p.Decision
		close(replied)
		w.WriteHeader(204)
	})
	h := "msg_fixture"
	mux.HandleFunc("GET /api/session/ses_fixture/message", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"data": []any{map[string]any{"type": "assistant", "content": []any{map[string]string{"type": "text", "text": "approved answer"}}}, map[string]string{"id": h, "type": "user"}}, "cursor": map[string]any{}})
	})
	server := httptest.NewServer(mux)
	defer server.Close()
	s := &captureSink{approval: "approve-session"}
	b := &OpenCode{Config: config.Agent{Endpoint: server.URL}}
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	if err := b.Run(ctx, Request{SessionID: "ses_fixture", MessageID: "message", Text: "hello"}, s); err != nil {
		t.Fatal(err)
	}
	if decision != "always" || s.questions != 1 || s.text != "approved answer" {
		t.Fatalf("bad permission round trip: %s %+v", decision, s)
	}
}
