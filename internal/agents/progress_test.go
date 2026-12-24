package agents

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/cuebo/cuebo-server/internal/agents/backend"
	"github.com/cuebo/cuebo-server/internal/agents/store"
)

func TestDetachedTaskKeepsCompleteDurableProgress(t *testing.T) {
	var calls atomic.Int32
	started, release := make(chan struct{}), make(chan struct{})
	service, server, hc := newTestHost(t, testBackend{fn: func(ctx context.Context, req backend.Request, sink backend.Sink) error {
		calls.Add(1)
		emitter := sink.(backend.ProgressSink)
		if err := emitter.Progress(backend.Progress{Kind: "reasoning_start", ID: "thought"}); err != nil {
			return err
		}
		close(started)
		select {
		case <-release:
		case <-ctx.Done():
			return ctx.Err()
		}
		for i := 0; i < 200; i++ {
			if err := emitter.Progress(backend.Progress{Kind: "reasoning_delta", ID: "thought", Text: fmt.Sprint(i, ","), Append: true}); err != nil {
				return err
			}
		}
		for _, event := range []backend.Progress{{Kind: "reasoning_end", ID: "thought"}, {Kind: "tool_start", ID: "cmd", Name: "execute", Input: `{"command":"printf done"}`}, {Kind: "tool_output", ID: "cmd", Output: "done", Append: true}, {Kind: "tool_end", ID: "cmd", Output: "done"}} {
			if err := emitter.Progress(event); err != nil {
				return err
			}
		}
		return sink.Text("FINAL_AFTER_DETACH")
	}})
	client := sdkClient(t, server.URL, hc, a2a.TransportProtocolJSONRPC)
	result, err := client.SendMessage(t.Context(), &a2a.SendMessageRequest{Message: a2a.NewMessage(a2a.MessageRoleUser, a2a.NewTextPart("continue remotely")), Config: &a2a.SendMessageConfig{ReturnImmediately: true}})
	if err != nil {
		t.Fatal(err)
	}
	task := result.(*a2a.Task)
	<-started
	// Dispose of every client observer. The native execution belongs to Service.
	_ = client.Destroy()
	close(release)
	deadline := time.Now().Add(8 * time.Second)
	for time.Now().Before(deadline) {
		task, err = service.Get(task.ID)
		if err != nil {
			t.Fatal(err)
		}
		if task.Status.State.Terminal() {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if task.Status.State != a2a.TaskStateCompleted || calls.Load() != 1 {
		t.Fatalf("detached task failed: %+v calls=%d", task.Status, calls.Load())
	}
	after := int64(0)
	count := 0
	for {
		response, err := hc.Get(fmt.Sprintf("%s/agents/test/tasks/%s/events?after=%d", server.URL, task.ID, after))
		if err != nil {
			t.Fatal(err)
		}
		if response.StatusCode != http.StatusOK {
			t.Fatalf("progress API status %d", response.StatusCode)
		}
		var page struct {
			Events []backend.Progress `json:"events"`
			More   bool               `json:"hasMore"`
			After  int64              `json:"after"`
		}
		err = json.NewDecoder(response.Body).Decode(&page)
		response.Body.Close()
		if err != nil {
			t.Fatal(err)
		}
		for _, event := range page.Events {
			if event.Seq <= after {
				t.Fatal("non-monotonic replay")
			}
			after = event.Seq
			count++
		}
		if page.After != after {
			t.Fatal("wrong replay cursor")
		}
		if !page.More {
			break
		}
	}
	if count != 205 {
		t.Fatalf("lost intermediate events: %d", count)
	}
	// Reopen the same SQLite file to prove persistence is not process memory.
	dir := t.TempDir()
	db, err := store.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	seq, err := db.AppendProgress(task.ID, []byte(`{"kind":"tool_end","id":"durable","output":"saved"}`))
	if err != nil {
		t.Fatal(err)
	}
	if err = db.Close(); err != nil {
		t.Fatal(err)
	}
	db, err = store.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	rows, more, err := db.Progress(task.ID, 0, 64)
	if err != nil || more || len(rows) != 1 || rows[0].Seq != seq {
		t.Fatalf("reopen lost progress: %v %v %v", rows, more, err)
	}
}
