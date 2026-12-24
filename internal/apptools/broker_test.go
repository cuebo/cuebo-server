package apptools

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestDurableScopedCallsAndMCPAuthentication(t *testing.T) {
	dir := t.TempDir()
	b, err := New(dir, "http://127.0.0.1:7340")
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	for _, r := range b.Routes() {
		mux.Handle(r.Pattern, r.Handler)
	}
	server := httptest.NewServer(mux)
	defer server.Close()
	post := func(path string, in any) map[string]any {
		t.Helper()
		data, _ := json.Marshal(in)
		res, err := http.Post(server.URL+path, "application/json", bytes.NewReader(data))
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		if res.StatusCode != 200 {
			t.Fatal(res.Status)
		}
		var out map[string]any
		if json.NewDecoder(res.Body).Decode(&out) != nil {
			t.Fatal("invalid response")
		}
		return out
	}
	in := map[string]any{"scope": "phone-agent-conversation", "tools": []Tool{{Name: "native_read", Description: "Read", InputSchema: map[string]any{"type": "object"}}}}
	registered := post("/v1/app-tools/sessions", in)
	id := registered["id"].(string)
	if post("/v1/app-tools/sessions", in)["id"] != id {
		t.Fatal("scope lost")
	}
	if b.Bind(id, "codex:context") != nil || b.Bind(id, "opencode:other") == nil {
		t.Fatal("owner isolation failed")
	}
	_, secret, _ := b.MCP(id)
	req, _ := http.NewRequest("POST", server.URL+"/v1/app-tools/mcp/"+id, bytes.NewBufferString(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18"}}`))
	req.Header.Set("Content-Type", "application/json")
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != 401 {
		t.Fatal("scoped bearer bypassed")
	}
	req, _ = http.NewRequest("POST", server.URL+"/v1/app-tools/mcp/"+id, bytes.NewBufferString(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18"}}`))
	req.Header.Set("Authorization", "Bearer "+secret)
	req.Header.Set("Content-Type", "application/json")
	res, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	io.Copy(io.Discard, res.Body)
	res.Body.Close()
	if res.StatusCode != 200 || res.Header.Get("Mcp-Session-Id") == "" {
		t.Fatal("initialize failed")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		v, err := b.Call(ctx, id, "stable-call", "native_read", map[string]any{"value": 1})
		if v["ok"] != true {
			t.Errorf("wrong result %v", v)
		}
		done <- err
	}()
	deadline := time.Now().Add(time.Second)
	for {
		b.mu.Lock()
		n := len(b.sessions[id].Calls)
		b.mu.Unlock()
		if n > 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("not persisted")
		}
		time.Sleep(time.Millisecond)
	}
	post("/v1/app-tools/sessions/"+id+"/calls/stable-call", map[string]any{"ok": true})
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	restarted, err := New(dir, "http://127.0.0.1:7340")
	if err != nil {
		t.Fatal(err)
	}
	v, err := restarted.Call(ctx, id, "stable-call", "native_read", map[string]any{"value": 1})
	if err != nil || v["ok"] != true {
		t.Fatal(v, err)
	}
	if _, err = restarted.Call(ctx, id, "stable-call", "native_read", map[string]any{"value": 2}); err == nil {
		t.Fatal("ID collision accepted")
	}
	if _, err = restarted.Call(ctx, id, "disabled", "not_enabled", nil); err == nil {
		t.Fatal("disabled tool accepted")
	}
}

func TestCanceledNativeCallsAreNotLeftForAnOfflinePhone(t *testing.T) {
	b, err := New(t.TempDir(), "http://127.0.0.1:7340")
	if err != nil {
		t.Fatal(err)
	}
	s := &Session{ID: randomID(), Tools: []Tool{{Name: "write", InputSchema: map[string]any{"type": "object"}}}}
	b.sessions[s.ID] = s
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	if _, err = b.Call(ctx, s.ID, "cancelled-call", "write", nil); err == nil {
		t.Fatal("expected cancellation")
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if len(s.Calls) != 1 || !s.Calls[0].Done || s.Calls[0].Result["isError"] != true {
		t.Fatal("offline phone could still execute canceled request")
	}
}
