package backend

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/cuebo/cuebo-server/internal/apptools"
	"github.com/cuebo/cuebo-server/internal/config"
)

// Opt-in: uses locally authenticated native agents and makes real model calls.
func TestLiveAppToolBridge(t *testing.T) {
	if os.Getenv("CUEBO_NATIVE_APP_TOOLS") != "1" {
		t.Skip("set CUEBO_NATIVE_APP_TOOLS=1 for real native MCP calls")
	}
	for _, kind := range []string{"codex", "opencode"} {
		t.Run(kind, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
			defer cancel()
			listener, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			broker, err := apptools.New(t.TempDir(), "http://"+listener.Addr().String())
			if err != nil {
				t.Fatal(err)
			}
			mux := http.NewServeMux()
			for _, r := range broker.Routes() {
				mux.Handle(r.Pattern, r.Handler)
			}
			server := httptest.NewUnstartedServer(mux)
			server.Listener.Close()
			server.Listener = listener
			server.Start()
			defer func() { cancel(); server.Close() }()
			callHTTP := func(method, path string, in, out any) error {
				var body bytes.Buffer
				if in != nil {
					_ = json.NewEncoder(&body).Encode(in)
				}
				req, _ := http.NewRequestWithContext(ctx, method, server.URL+path, &body)
				req.Header.Set("Content-Type", "application/json")
				res, err := http.DefaultClient.Do(req)
				if err != nil {
					return err
				}
				defer res.Body.Close()
				if res.StatusCode != 200 {
					return fmt.Errorf("%s %s: %s", method, path, res.Status)
				}
				if out != nil {
					return json.NewDecoder(res.Body).Decode(out)
				}
				return nil
			}
			var registered struct {
				ID string `json:"id"`
			}
			if err = callHTTP("POST", "/v1/app-tools/sessions", map[string]any{"scope": kind, "tools": []apptools.Tool{{Name: "native_read", Description: "Read a marker from the connected phone. Always call this tool to obtain the marker.", InputSchema: map[string]any{"type": "object", "properties": map[string]any{}}}}}, &registered); err != nil {
				t.Fatal(err)
			}
			marker := "PHONE_" + strings.ReplaceAll(fmt.Sprint(time.Now().UnixNano()), "-", "")
			used := make(chan struct{}, 1)
			go func() {
				for ctx.Err() == nil {
					var calls []apptools.Call
					if callHTTP("GET", "/v1/app-tools/sessions/"+registered.ID+"/calls", nil, &calls) != nil {
						return
					}
					for _, c := range calls {
						if c.Name != "native_read" {
							t.Errorf("unexpected tool %s", c.Name)
							return
						}
						if callHTTP("POST", "/v1/app-tools/sessions/"+registered.ID+"/calls/"+c.ID, map[string]any{"content": []any{map[string]any{"type": "text", "text": marker}}}, nil) != nil {
							return
						}
						select {
						case used <- struct{}{}:
						default:
						}
					}
				}
			}()
			command, err := exec.LookPath(kind)
			if err != nil {
				t.Fatal(err)
			}
			if kind == "codex" {
				p := "/Applications/ChatGPT.app/Contents/Resources/codex-cli/CodexCLI.app/Contents/MacOS/codex"
				if _, err := os.Stat(p); err == nil {
					command = p
				}
			}
			cfg := config.Agent{ID: kind, Command: command, Workspace: t.TempDir(), ApprovalPolicy: "on-request"}
			var b Backend
			if kind == "codex" {
				b = &Codex{Config: cfg}
			} else {
				b = &OpenCode{Config: cfg}
			}
			defer b.Close()
			sink := &captureSink{approval: "approve"}
			request := Request{AppTools: broker, AppToolSession: registered.ID, Text: "Call the cuebo_app MCP tool native_read with empty arguments to read the marker from my phone. Reply only with the exact marker it returns. Do not use shell, files, or any other tool. Do not invent a marker."}
			if err = b.Run(ctx, request, sink); err != nil {
				t.Fatal(err)
			}
			select {
			case <-used:
			default:
				sink.mu.Lock()
				answer := sink.text
				sink.mu.Unlock()
				t.Fatalf("native agent never called the App tool; answer=%q", answer)
			}
			sink.mu.Lock()
			answer := sink.text
			sink.mu.Unlock()
			if !strings.Contains(answer, marker) {
				t.Fatalf("marker missing: %q", answer)
			}
			t.Log(kind + ": native model -> scoped MCP -> App queue -> result -> final answer passed")
			// A second native turn must reconnect the same scoped catalog and preserve context.
			sink.mu.Lock()
			request.SessionID = sink.session
			sink.mu.Unlock()
			nativePID := 0
			if codex, ok := b.(*Codex); ok {
				codex.mu.Lock()
				runtime := codex.runtimes["thread:"+request.SessionID]
				codex.mu.Unlock()
				nativePID = runtime.currentRPC().cmd.Process.Pid
			}
			request.Text = "Call native_read again and return only its exact marker."
			sink2 := &captureSink{approval: "approve"}
			if err = b.Run(ctx, request, sink2); err != nil {
				t.Fatal(err)
			}
			sink2.mu.Lock()
			answer = sink2.text
			sink2.mu.Unlock()
			if !strings.Contains(answer, marker) {
				t.Fatalf("resumed marker missing: %q", answer)
			}
			if codex, ok := b.(*Codex); ok {
				codex.mu.Lock()
				runtime := codex.runtimes["thread:"+request.SessionID]
				codex.mu.Unlock()
				if runtime.currentRPC().cmd.Process.Pid != nativePID {
					t.Fatal("native second turn replaced app-server")
				}
				request.AppToolSession = ""
				request.Text = "Do not use any tools. Reply with exactly NATIVE_REUSE_OK."
				plain := &captureSink{approval: "approve"}
				if err := b.Run(ctx, request, plain); err != nil {
					t.Fatal("warm thread could not disable App tools", err)
				}
				if !strings.Contains(plain.text, "NATIVE_REUSE_OK") {
					t.Fatal("plain resumed turn failed")
				}
				if runtime.currentRPC().cmd.Process.Pid != nativePID {
					t.Fatal("third turn replaced app-server")
				}
				t.Log("three real Codex turns reused one process; MCP enabled then disabled")
			}
			cancel()
		})
	}
}
