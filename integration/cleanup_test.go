package integration

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
)

func TestContextCleanup(t *testing.T) {
	resets := make(chan string, 2)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/agents/opencode/contexts/sync" ||
			r.Header.Get("Authorization") != "Bearer fake" || r.Header.Get("Content-Type") != "application/json" {
			t.Error("unexpected cleanup endpoint or headers")
			http.Error(w, "invalid request", http.StatusBadRequest)
			return
		}
		var req struct {
			Scope, ContextID string
			Generation       int64
			Reset            bool
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.ContextID == "" ||
			req.Scope != "cuebo-integration:"+req.ContextID || !req.Reset || req.Generation != 1 {
			t.Error("invalid context reset")
			http.Error(w, "invalid request", http.StatusBadRequest)
			return
		}
		resets <- req.ContextID
		_ = json.NewEncoder(w).Encode(map[string]any{"scope": req.Scope, "contextId": "replacement", "generation": 1, "resetting": false})
	}))
	defer srv.Close()
	origin, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	agent := liveAgent{srv.URL + "/agents/opencode", &http.Client{Transport: auth{"fake", origin}}}
	var previous string
	for _, name := range []string{"first", "second"} {
		var id string
		t.Run(name, func(t *testing.T) {
			id = agent.newContext(t)
			if id == "" || id == previous || len(resets) != 0 {
				t.Fatal("expected a fresh context with deferred cleanup")
			}
		})
		if len(resets) != 1 || <-resets != id {
			t.Fatal("cleanup must reset only the locally generated context")
		}
		previous = id
	}
}
