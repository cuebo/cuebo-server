// Package apptools routes scoped native-agent tool calls to an authenticated App.
// It is a host module independent of A2A. Native tasks survive client disconnects.
package apptools

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/cuebo/cuebo-server/internal/host"
)

const Extension = "https://cuebo.app/extensions/app-tools/v1"

type Tool struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	InputSchema map[string]any `json:"inputSchema"`
}
type Call struct {
	ID        string         `json:"id"`
	Name      string         `json:"name"`
	Arguments map[string]any `json:"arguments"`
	Result    map[string]any `json:"result,omitempty"`
	Done      bool           `json:"done"`
}
type Session struct {
	ID      string          `json:"id"`
	Scope   string          `json:"scope"`
	Secret  string          `json:"secret"`
	Tools   []Tool          `json:"tools"`
	Calls   []*Call         `json:"calls"`
	Updated time.Time       `json:"updated"`
	Owner   string          `json:"owner,omitempty"`
	Clients map[string]bool `json:"clients,omitempty"`
}
type Broker struct {
	mu          sync.Mutex
	dir, origin string
	sessions    map[string]*Session
}

func New(dir, origin string) (*Broker, error) {
	dir = filepath.Join(dir, "app-tools")
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, err
	}
	b := &Broker{dir: dir, origin: origin, sessions: map[string]*Session{}}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	for _, entry := range entries {
		if filepath.Ext(entry.Name()) != ".json" {
			continue
		}
		data, err := os.ReadFile(filepath.Join(dir, entry.Name()))
		if err != nil {
			return nil, err
		}
		var s Session
		if err = json.Unmarshal(data, &s); err != nil {
			return nil, err
		}
		if filepath.Base(s.ID) != s.ID || s.ID == "" {
			return nil, errors.New("invalid app tool session")
		}
		// Server shutdown interrupts native runs. Never execute their orphaned
		// calls after restart; an already-started side effect may have completed.
		for _, c := range s.Calls {
			if !c.Done {
				c.Done = true
				c.Result = map[string]any{"isError": true, "content": []any{map[string]any{"type": "text", "text": "server restarted; prior App tool outcome is unknown"}}}
			}
		}
		s.Clients = nil
		if err = b.save(&s); err != nil {
			return nil, err
		}
		b.sessions[s.ID] = &s
	}
	return b, nil
}
func randomID() string {
	var p [24]byte
	if _, err := rand.Read(p[:]); err != nil {
		panic(err)
	}
	return hex.EncodeToString(p[:])
}
func (b *Broker) save(s *Session) error {
	data, err := json.Marshal(s)
	if err != nil {
		return err
	}
	p := filepath.Join(b.dir, s.ID+".json")
	f, err := os.CreateTemp(b.dir, ".session-")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if err = f.Chmod(0600); err == nil {
		_, err = f.Write(data)
	}
	if err == nil {
		err = f.Sync()
	}
	closeErr := f.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	return os.Rename(f.Name(), p)
}
func (b *Broker) Capability() host.Capability {
	return host.Capability{ID: "app-tools", Version: "1", Endpoints: []string{"/v1/app-tools/sessions"}}
}
func (b *Broker) Close(context.Context) error { return nil }
func (b *Broker) Routes() []host.Route {
	return []host.Route{
		{Pattern: "POST /v1/app-tools/sessions", Handler: http.HandlerFunc(b.upsert)},
		{Pattern: "GET /v1/app-tools/sessions/{id}/calls", Handler: http.HandlerFunc(b.poll)},
		{Pattern: "POST /v1/app-tools/sessions/{id}/calls/{call}", Handler: http.HandlerFunc(b.complete)},
		{Pattern: "/v1/app-tools/mcp/{id}", Public: true, Handler: http.HandlerFunc(b.mcp)},
	}
}
func reply(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}
func (b *Broker) upsert(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Scope string `json:"scope"`
		Tools []Tool `json:"tools"`
	}
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil || in.Scope == "" || len(in.Scope) > 256 || len(in.Tools) > 2048 {
		http.Error(w, "invalid tool catalog", 400)
		return
	}
	seen := map[string]bool{}
	for _, t := range in.Tools {
		if t.Name == "" || len(t.Name) > 128 || seen[t.Name] || t.InputSchema == nil {
			http.Error(w, "invalid tool", 400)
			return
		}
		seen[t.Name] = true
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	var s *Session
	for _, v := range b.sessions {
		if v.Scope == in.Scope {
			s = v
			break
		}
	}
	if s == nil {
		if len(b.sessions) >= 1024 {
			http.Error(w, "session limit", 429)
			return
		}
		s = &Session{ID: randomID(), Scope: in.Scope, Secret: randomID(), Calls: []*Call{}}
	}
	s.Tools = in.Tools
	s.Updated = time.Now()
	if err := b.save(s); err != nil {
		http.Error(w, "cannot save catalog", 500)
		return
	}
	b.sessions[s.ID] = s
	reply(w, map[string]any{"id": s.ID})
}
func (b *Broker) poll(w http.ResponseWriter, r *http.Request) {
	timer := time.NewTimer(20 * time.Second)
	defer timer.Stop()
	tick := time.NewTicker(150 * time.Millisecond)
	defer tick.Stop()
	for {
		b.mu.Lock()
		s := b.sessions[r.PathValue("id")]
		if s == nil {
			b.mu.Unlock()
			http.NotFound(w, r)
			return
		}
		var pending []*Call
		for _, c := range s.Calls {
			if !c.Done {
				copy := *c
				pending = append(pending, &copy)
			}
		}
		b.mu.Unlock()
		if len(pending) > 0 {
			reply(w, pending)
			return
		}
		select {
		case <-r.Context().Done():
			return
		case <-timer.C:
			reply(w, []*Call{})
			return
		case <-tick.C:
		}
	}
}
func (b *Broker) complete(w http.ResponseWriter, r *http.Request) {
	var result map[string]any
	if err := json.NewDecoder(r.Body).Decode(&result); err != nil {
		http.Error(w, "invalid result", 400)
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	s := b.sessions[r.PathValue("id")]
	if s == nil {
		http.NotFound(w, r)
		return
	}
	for _, c := range s.Calls {
		if c.ID == r.PathValue("call") {
			if !c.Done {
				c.Result = result
				c.Done = true
				if err := b.save(s); err != nil {
					c.Done = false
					c.Result = nil
					http.Error(w, "cannot save result", 500)
					return
				}
			}
			reply(w, map[string]any{"ok": true})
			return
		}
	}
	http.NotFound(w, r)
}

// Bind ensures the opaque session cannot be shared across native agent contexts.
func (b *Broker) Bind(id, owner string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	s := b.sessions[id]
	if s == nil {
		return errors.New("App tool session not found")
	}
	if s.Owner != "" && s.Owner != owner {
		return errors.New("App tool session belongs to another agent context")
	}
	s.Owner = owner
	return b.save(s)
}
func (b *Broker) Tools(id string) ([]Tool, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	s := b.sessions[id]
	if s == nil {
		return nil, errors.New("App tool session not found")
	}
	return append([]Tool(nil), s.Tools...), nil
}
func (b *Broker) MCP(id string) (string, string, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	s := b.sessions[id]
	if s == nil {
		return "", "", errors.New("App tool session not found")
	}
	return b.origin + "/v1/app-tools/mcp/" + id, s.Secret, nil
}
func (b *Broker) Call(ctx context.Context, id, callID, name string, args map[string]any) (map[string]any, error) {
	b.mu.Lock()
	s := b.sessions[id]
	if s == nil {
		b.mu.Unlock()
		return nil, errors.New("App tool session not found")
	}
	allowed := false
	for _, t := range s.Tools {
		if t.Name == name {
			allowed = true
			break
		}
	}
	if !allowed {
		b.mu.Unlock()
		return nil, errors.New("App tool is not enabled")
	}
	var c *Call
	for _, v := range s.Calls {
		if v.ID == callID {
			c = v
			break
		}
	}
	if c != nil {
		a, _ := json.Marshal(args)
		old, _ := json.Marshal(c.Arguments)
		if c.Name != name || string(a) != string(old) {
			b.mu.Unlock()
			return nil, errors.New("tool call ID reused with different arguments")
		}
	} else {
		if len(s.Calls) >= 4096 {
			b.mu.Unlock()
			return nil, errors.New("tool call limit")
		}
		c = &Call{ID: callID, Name: name, Arguments: args}
		s.Calls = append(s.Calls, c)
		if err := b.save(s); err != nil {
			s.Calls = s.Calls[:len(s.Calls)-1]
			b.mu.Unlock()
			return nil, err
		}
	}
	b.mu.Unlock()
	tick := time.NewTicker(150 * time.Millisecond)
	defer tick.Stop()
	for {
		b.mu.Lock()
		done, result := c.Done, c.Result
		b.mu.Unlock()
		if done {
			return result, nil
		}
		select {
		case <-ctx.Done():
			b.mu.Lock()
			if !c.Done {
				c.Done = true
				c.Result = map[string]any{"isError": true, "content": []any{map[string]any{"type": "text", "text": "native tool request canceled; any prior App side effect must be checked before retrying"}}}
				_ = b.save(s)
			}
			b.mu.Unlock()
			return nil, ctx.Err()
		case <-tick.C:
		}
	}
}

// MCP streamable HTTP with durable request IDs. Each native runtime gets a private session token;
// the global host bearer is never disclosed to a child process.
func (b *Broker) mcp(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	b.mu.Lock()
	s := b.sessions[id]
	valid := s != nil && subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), []byte("Bearer "+s.Secret)) == 1
	b.mu.Unlock()
	if !valid {
		http.Error(w, "unauthorized", 401)
		return
	}
	if r.Method == "GET" {
		http.Error(w, "SSE not required", 405)
		return
	}
	if r.Method == "DELETE" {
		b.mu.Lock()
		delete(s.Clients, r.Header.Get("Mcp-Session-Id"))
		err := b.save(s)
		b.mu.Unlock()
		if err != nil {
			http.Error(w, "cannot close MCP session", 500)
			return
		}
		w.WriteHeader(204)
		return
	}
	if r.Method != "POST" {
		w.WriteHeader(405)
		return
	}
	var req struct {
		JSONRPC string          `json:"jsonrpc"`
		ID      json.RawMessage `json:"id"`
		Method  string          `json:"method"`
		Params  struct {
			Name            string         `json:"name"`
			Arguments       map[string]any `json:"arguments"`
			ProtocolVersion string         `json:"protocolVersion"`
		} `json:"params"`
	}
	if json.NewDecoder(r.Body).Decode(&req) != nil {
		http.Error(w, "invalid RPC", 400)
		return
	}
	if len(req.ID) == 0 {
		w.WriteHeader(202)
		return
	}
	clientID := r.Header.Get("Mcp-Session-Id")
	b.mu.Lock()
	if req.Method == "initialize" {
		if len(s.Clients) >= 4096 {
			b.mu.Unlock()
			http.Error(w, "MCP client limit", 429)
			return
		}
		clientID = randomID()
		if s.Clients == nil {
			s.Clients = map[string]bool{}
		}
		s.Clients[clientID] = true
		if err := b.save(s); err != nil {
			b.mu.Unlock()
			http.Error(w, "cannot save MCP session", 500)
			return
		}
		w.Header().Set("Mcp-Session-Id", clientID)
	} else if !s.Clients[clientID] {
		b.mu.Unlock()
		http.Error(w, "MCP session not found", 404)
		return
	}
	b.mu.Unlock()
	var result any
	var err error
	switch req.Method {
	case "initialize":
		version := req.Params.ProtocolVersion
		switch version {
		case "2024-11-05", "2025-03-26", "2025-06-18", "2025-11-25":
		default:
			version = "2025-06-18"
		}
		result = map[string]any{"protocolVersion": version, "capabilities": map[string]any{"tools": map[string]any{}}, "serverInfo": map[string]any{"name": "cuebo-app", "version": "1"}}
	case "ping":
		result = map[string]any{}
	case "tools/list":
		var tools []Tool
		tools, err = b.Tools(id)
		result = map[string]any{"tools": tools}
	case "tools/call":
		hash := sha256.Sum256(append([]byte(clientID+":"), req.ID...))
		result, err = b.Call(r.Context(), id, "mcp-"+hex.EncodeToString(hash[:]), req.Params.Name, req.Params.Arguments)
	default:
		reply(w, map[string]any{"jsonrpc": "2.0", "id": req.ID, "error": map[string]any{"code": -32601, "message": "method not found"}})
		return
	}
	if err != nil {
		result = map[string]any{"isError": true, "content": []any{map[string]any{"type": "text", "text": fmt.Sprint(err)}}}
	}
	reply(w, map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": result})
}

// DeleteOwner revokes scoped MCP credentials as part of conversation deletion.
func (b *Broker) DeleteOwner(owner string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	for id, s := range b.sessions {
		if s.Owner == owner {
			if err := os.Remove(filepath.Join(b.dir, id+".json")); err != nil && !errors.Is(err, os.ErrNotExist) {
				return err
			}
			for _, call := range s.Calls {
				if !call.Done {
					call.Done = true
					call.Result = map[string]any{"isError": true, "content": []any{map[string]any{"type": "text", "text": "conversation deleted"}}}
				}
			}
			delete(b.sessions, id)
		}
	}
	return nil
}

func (b *Broker) OwnerSessions(owner string) []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	var ids []string
	for id, s := range b.sessions {
		if s.Owner == owner {
			ids = append(ids, id)
		}
	}
	return ids
}
