package agents

import (
	"context"
	"github.com/cuebo/cuebo-server/internal/agents/backend"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

type sessionFixture struct{ deletingBackend }

func (s *sessionFixture) Sessions(context.Context, string) (backend.SessionPage, error) {
	return backend.SessionPage{Sessions: []backend.SessionSummary{{ID: "original", Title: "hello"}}}, nil
}
func (s *sessionFixture) Transcript(context.Context, string) (backend.Transcript, error) {
	return backend.Transcript{Revision: strings.Repeat("a", 64)}, nil
}
func (s *sessionFixture) Usage(context.Context, string) (backend.Usage, error) {
	return backend.Usage{}, nil
}
func TestRemoteSessionAuthAndReset(t *testing.T) {
	fixture := &sessionFixture{}
	s, server, client := newTestHost(t, fixture)
	endpoint := server.URL + "/agents/test/sessions"
	request := func(c *http.Client, body string, status int) string {
		res, e := c.Post(endpoint, "application/json", strings.NewReader(body))
		if e != nil {
			t.Fatal(e)
		}
		defer res.Body.Close()
		b, _ := io.ReadAll(res.Body)
		if res.StatusCode != status {
			t.Fatal(res.StatusCode, string(b))
		}
		return string(b)
	}
	request(http.DefaultClient, `{"action":"list"}`, 401)
	request(client, `{"action":"read","sessionId":"../../bad"}`, 400)
	if !strings.Contains(request(client, `{"action":"list"}`, 200), "original") {
		t.Fatal("missing session")
	}
	c, e := s.syncContext(t.Context(), contextRequest{Scope: "phone:conversation"})
	if e != nil {
		t.Fatal(e)
	}
	id := c.ContextID
	if e = s.store.SaveUsage(s.id, id, 123, 1000); e != nil {
		t.Fatal(e)
	}
	if !strings.Contains(request(client, `{"action":"usage","contextId":"`+id+`"}`, 200), "123") {
		t.Fatal("no usage")
	}
	q := contextMessage(id, 0, "continue")
	q.Message.Metadata[sessionsURI] = map[string]any{"forkFrom": "original", "revision": strings.Repeat("b", 64)}
	task, e := s.Submit(q)
	if e != nil {
		t.Fatal(e)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		result, err := s.store.Get(s.id, task.ID)
		if err != nil {
			t.Fatal(err)
		}
		if result.Status.State.Terminal() {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("timeout")
		}
		time.Sleep(time.Millisecond * 5)
	}
	if fixture.calls.Load() != 0 {
		t.Fatal("dispatched stale import")
	}
	if _, e = s.syncContext(t.Context(), contextRequest{Scope: "phone:conversation", Generation: 1, Reset: true, ContextID: id}); e != nil {
		t.Fatal(e)
	}
	if n, _ := s.store.Usage(s.id, id); n != 0 || fixture.deletes.Load() != 0 {
		t.Fatal("incorrect reset")
	}
}
