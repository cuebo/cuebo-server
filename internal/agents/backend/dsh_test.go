package backend

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/cuebo/cuebo-server/internal/apptools"
	"github.com/cuebo/cuebo-server/internal/config"
)

func dshFixture(t *testing.T) *DSH {
	t.Helper()
	workspace := t.TempDir()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("CUEBO_DSH_TEST_BINARY", exe)
	cmd := filepath.Join(workspace, "dsh")
	if err := os.WriteFile(cmd, []byte("#!/bin/sh\nexec \"$CUEBO_DSH_TEST_BINARY\" -test.run '^TestDSHNativePeer$' -- \"$@\"\n"), 0700); err != nil {
		t.Fatal(err)
	}
	return &DSH{Config: config.Agent{Workspace: workspace, Command: cmd}}
}

func TestDSHNativePeer(t *testing.T) {
	if os.Getenv("CUEBO_DSH_TEST_BINARY") == "" {
		return
	}
	if len(os.Args) < 4 {
		t.Fatal("missing fixture command arguments")
	}
	args := os.Args[4:]
	if len(args) < 2 || args[0] != "--profile" || args[1] != "sdk" {
		os.Exit(2)
	}
	if len(args) > 2 {
		if len(args) != 4 || args[2] != "--patch" {
			os.Exit(2)
		}
		info, err := os.Stat(args[3])
		if err != nil || info.Mode().Perm() != 0600 {
			os.Exit(2)
		}
		data, err := os.ReadFile(args[3])
		if err != nil || !bytes.Contains(data, []byte("cuebo_app")) || !bytes.Contains(data, []byte("Bearer ")) {
			os.Exit(2)
		}
		if os.WriteFile("patch-path", []byte(args[3]), 0600) != nil {
			os.Exit(2)
		}
	}
	in, out := json.NewDecoder(os.Stdin), json.NewEncoder(os.Stdout)
	read := func() rpcFrame {
		var f struct {
			rpcFrame
			Version string `json:"jsonrpc"`
		}
		if in.Decode(&f) != nil || f.Version != "2.0" {
			os.Exit(2)
		}
		return f.rpcFrame
	}
	send := func(frame map[string]any) {
		frame["jsonrpc"] = "2.0"
		if out.Encode(frame) != nil {
			os.Exit(2)
		}
	}
	reply := func(id json.RawMessage, result any) { send(map[string]any{"id": id, "result": result}) }
	var session string
	event := func(kind string, data any) {
		send(map[string]any{"method": "session.event", "params": map[string]any{"sessionId": session, "event": map[string]any{"type": kind, "data": data}}})
	}
	var resumed, pending bool
	var failureCode string
	for {
		frame := read()
		var params struct {
			SessionID, Provider, Model, Cwd, PermissionMode string
			ApprovalRequests                                bool
			Capabilities                                    map[string]bool
			ContentBlocks                                   []dshBlock
		}
		if json.Unmarshal(frame.Params, &params) != nil {
			os.Exit(2)
		}
		switch frame.Method {
		case "initialize":
			if os.Getenv("DSH_PERMISSION_MODE") != "workspace-write" {
				os.Exit(2)
			}
			if params.Cwd == "" || params.Provider != "deepseek-official" || !params.ApprovalRequests || !params.Capabilities["userQuestions"] {
				os.Exit(2)
			}
			if os.WriteFile("model", []byte(params.Model), 0600) != nil {
				os.Exit(2)
			}
			reply(frame.ID, map[string]any{"serverInfo": map[string]string{"name": "deepseek-harness-sdk-runtime"}})
		case "session/resume":
			for i := 0; i < 300; i++ {
				event("request/header", map[string]string{"reason": "replay"})
			}
			id, err := os.ReadFile("session")
			if err != nil || string(id) != params.SessionID || params.PermissionMode != "workspace-write" {
				os.Exit(2)
			}
			resumed = true
			reply(frame.ID, map[string]any{})
		case "session/prompt":
			session = params.SessionID
			if session == "" || len(params.ContentBlocks) == 0 {
				os.Exit(2)
			}
			if _, err := os.Stat("session"); err == nil && !resumed {
				os.Exit(2)
			}
			if os.WriteFile("session", []byte(session), 0600) != nil {
				os.Exit(2)
			}
			switch params.ContentBlocks[0].Text {
			case "wait":
				pending = true
			case "failure":
				failureCode = os.Getenv("CUEBO_DSH_FAILURE_CODE")
			case "error":
				send(map[string]any{"id": frame.ID, "error": map[string]any{"code": -32603, "message": "credential-value"}})
				continue
			case "question":
				if os.WriteFile("question", []byte("yes"), 0600) != nil {
					os.Exit(2)
				}
			case "resume":
				if !resumed {
					os.Exit(2)
				}
			default:
				if !strings.Contains(params.ContentBlocks[0].Text, "<cuebo_agent_context>\napp") || len(params.ContentBlocks) != 2 || params.ContentBlocks[1].Data != "aW1hZ2U=" {
					os.Exit(2)
				}
			}
			event("assistant/message", map[string]any{"message": map[string]any{"content": []dshBlock{{Type: "text", Text: "old"}}}})
			event("agent/inbox/spliced", map[string]any{"inserted": []any{map[string]string{"id": "fresh"}}})
			event("request/header", map[string]string{"reason": "initial"})
			reply(frame.ID, map[string]string{"messageId": "fresh"})
		case "session/wait":
			if params.SessionID != session {
				os.Exit(2)
			}
			if pending {
				_ = read()
				os.Exit(2)
			}
			if failureCode != "" {
				event("turn/end", map[string]any{"reason": map[string]any{
					"kind": "error", "error": map[string]string{"code": failureCode, "message": "credential-value"},
				}})
				reply(frame.ID, map[string]any{})
				continue
			}
			if _, err := os.Stat("question"); err == nil {
				send(map[string]any{"id": "approve-1", "method": "approval/request", "params": map[string]string{"sessionId": session, "toolName": "write", "reason": "save report"}})
				r := read()
				if !bytes.Contains(r.Result, []byte("allowed-once")) {
					os.Exit(2)
				}
				send(map[string]any{"id": "ask-1", "method": "user-question/ask", "params": map[string]any{"sessionId": session, "requestId": "request", "questions": []any{map[string]any{"id": "choice", "question": "Pick one", "options": []any{map[string]any{"label": "yes"}}}}}})
				r = read()
				if !bytes.Contains(r.Result, []byte(`"selected":["yes"]`)) {
					os.Exit(2)
				}
			}
			send(map[string]any{"method": "session.event", "params": map[string]any{"sessionId": "different", "event": map[string]any{"type": "assistant/message", "data": map[string]any{"message": map[string]any{"content": []dshBlock{{Type: "text", Text: "other"}}}}}}})
			event("assistant/message", map[string]any{"message": map[string]any{"id": "first", "content": []dshBlock{{Type: "reasoning", Text: "Plan"}, {Type: "text", Text: "Draft"}}}})
			event("tool/call", map[string]any{"callId": "tool", "name": "read", "arguments": "{}"})
			event("tool/result", map[string]any{"message": map[string]any{"toolCallId": "tool", "content": []dshBlock{{Type: "text", Text: "file"}}}})
			answer := "first answer"
			if resumed {
				answer = "next answer"
			}
			event("assistant/message", map[string]any{"message": map[string]any{"id": "last", "content": []dshBlock{{Type: "text", Text: answer}}}})
			event("turn/end", map[string]any{"reason": map[string]string{"kind": "completed"}})
			reply(frame.ID, map[string]any{})
		case "shutdown":
			reply(frame.ID, map[string]any{})
			os.Exit(0)
		default:
			os.Exit(2)
		}
	}
}

func TestDSHTurnErrorsGiveSafeRecoveryHints(t *testing.T) {
	for _, tc := range []struct{ code, hint string }{
		{"MISSING_CREDENTIAL", "DEEPSEEK_API_KEY"},
		{"INVALID_CREDENTIAL", "API Key"},
		{"AUTH", "API Key"},
		{"QUOTA", "额度"},
		{"RATE_LIMIT", "频率"},
		{"CONTEXT_WINDOW_EXCEEDED", "上下文"},
		{"unknown-credential-value", "DeepSeek Harness"},
	} {
		t.Run(tc.code, func(t *testing.T) {
			t.Setenv("CUEBO_DSH_FAILURE_CODE", tc.code)
			d := dshFixture(t)
			err := d.Run(t.Context(), Request{Text: "failure"}, &captureSink{})
			if err == nil || !strings.Contains(err.Error(), tc.hint) || strings.Contains(err.Error(), "credential-value") {
				t.Fatalf("expected safe hint %q, got %v", tc.hint, err)
			}
		})
	}
}

func TestDSHStartupGivesInstallationHint(t *testing.T) {
	d := dshFixture(t)
	d.Config.Command = filepath.Join(d.Config.Workspace, "missing")
	if err := d.Run(t.Context(), Request{Text: "hello"}, &captureSink{}); err == nil || !strings.Contains(err.Error(), "dsh") {
		t.Fatalf("missing CLI: %v", err)
	}
	d.Config.Command = filepath.Join(d.Config.Workspace, "broken")
	if err := os.WriteFile(d.Config.Command, []byte("#!/bin/sh\nexit 1\n"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := d.Run(t.Context(), Request{Text: "hello"}, &captureSink{}); err == nil || !strings.Contains(err.Error(), "dsh --profile sdk") {
		t.Fatalf("broken SDK: %v", err)
	}
}

func TestDSHPinnedNodeOverridesServicePath(t *testing.T) {
	d := dshFixture(t)
	t.Setenv("PATH", t.TempDir())
	d.Config.DSHNode = filepath.Join(t.TempDir(), "node")
	// The launcher must receive the CLI script first and expose its own Node to child processes.
	launcher := `#!/bin/sh
test "$(command -v node)" = "$0" || exit 1
exec "$@"
`
	if err := os.WriteFile(d.Config.DSHNode, []byte(launcher), 0700); err != nil {
		t.Fatal(err)
	}
	sink := &dshQuestionSink{}
	if err := d.Run(t.Context(), Request{Text: "question"}, sink); err != nil || sink.text != "first answer" {
		t.Fatal(err, sink.text)
	}
}

func TestDSHNativeTurnAndResume(t *testing.T) {
	t.Setenv("DSH_PERMISSION_MODE", "danger-full-access")
	d := dshFixture(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	catalog, err := d.Models(ctx)
	if err != nil || catalog.DefaultModel != "deepseek-flash" || len(catalog.Models) != 2 {
		t.Fatal(err, catalog)
	}
	file := filepath.Join(d.Config.Workspace, "attachment.png")
	if err := os.WriteFile(file, []byte("image"), 0600); err != nil {
		t.Fatal(err)
	}
	sink := &progressCapture{}
	err = d.Run(ctx, Request{Text: "hello", Instruction: "app", Files: []File{{Path: file, MediaType: "image/png"}}}, sink)
	if err != nil || sink.text != "first answer" || !ValidSessionID(sink.session) {
		t.Fatal(err, sink.text, sink.session)
	}
	if len(sink.events) != 5 || sink.events[1].Text != "Plan" || sink.events[3].Name != "read" || sink.events[4].Output != "file" {
		t.Fatal(sink.events)
	}
	next := &captureSink{}
	err = d.Run(ctx, Request{Text: "resume", SessionID: sink.session, Model: "deepseek-v4-pro"}, next)
	if err != nil || next.session != sink.session || next.text != "next answer" {
		t.Fatal(err, next.text, next.session)
	}
	if model, err := os.ReadFile(filepath.Join(d.Config.Workspace, "model")); err != nil || string(model) != "deepseek-v4-pro" {
		t.Fatal(err, string(model))
	}
}

type dshQuestionSink struct{ captureSink }

func (s *dshQuestionSink) Ask(ctx context.Context, q Question) (string, error) {
	if q.Approval {
		return "approve", nil
	}
	if q.InputID != "dsh:request:0" || q.Schema == nil {
		return "", fmt.Errorf("missing form")
	}
	return `{"answer":"yes"}`, nil
}

func TestDSHInteractiveInput(t *testing.T) {
	d := dshFixture(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := d.Run(ctx, Request{Text: "question"}, &dshQuestionSink{}); err != nil {
		t.Fatal(err)
	}
}

func TestDSHScopedMCPAndFailure(t *testing.T) {
	d := dshFixture(t)
	b, err := apptools.New(t.TempDir(), "http://127.0.0.1:7340")
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest("POST", "/v1/app-tools/sessions", strings.NewReader(`{"scope":"app","tools":[{"name":"test","description":"Test","inputSchema":{"type":"object"}}]}`))
	out := httptest.NewRecorder()
	for _, r := range b.Routes() {
		if r.Pattern == "POST /v1/app-tools/sessions" {
			r.Handler.ServeHTTP(out, req)
		}
	}
	var registration struct{ ID string }
	if json.Unmarshal(out.Body.Bytes(), &registration) != nil || registration.ID == "" {
		t.Fatal("cannot create App tool session")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	err = d.Run(ctx, Request{Text: "error", AppToolSession: registration.ID, AppTools: b}, &captureSink{})
	if err == nil || strings.Contains(err.Error(), "credential-value") {
		t.Fatal(err)
	}
	patch, err := os.ReadFile(filepath.Join(d.Config.Workspace, "patch-path"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err = os.Stat(string(patch)); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("patch was not removed", err)
	}
}

type dshCancelSink struct {
	captureSink
	cancel context.CancelFunc
}

func (s *dshCancelSink) Session(id string) error {
	s.cancel()
	return nil
}

func TestDSHCancellation(t *testing.T) {
	d := dshFixture(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	err := d.Run(ctx, Request{Text: "wait"}, &dshCancelSink{cancel: cancel})
	if !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
}
