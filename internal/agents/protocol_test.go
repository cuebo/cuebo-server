package agents

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/a2aproject/a2a-go/v2/a2aclient"
	"github.com/a2aproject/a2a-go/v2/a2aclient/agentcard"
	"github.com/cuebo/cuebo-server/internal/agents/backend"
	"github.com/cuebo/cuebo-server/internal/agents/store"
	"github.com/cuebo/cuebo-server/internal/host"
)

type testBackend struct {
	fn func(context.Context, backend.Request, backend.Sink) error
}

func (b testBackend) Run(ctx context.Context, r backend.Request, s backend.Sink) error {
	return b.fn(ctx, r, s)
}
func (testBackend) Close() error { return nil }

type bearerTransport struct {
	token string
	next  http.RoundTripper
}

func (t bearerTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header = r.Header.Clone()
	r.Header.Set("Authorization", "Bearer "+t.token)
	return t.next.RoundTrip(r)
}

func newTestHost(t *testing.T, b backend.Backend) (*Service, *httptest.Server, *http.Client) {
	t.Helper()
	dir := t.TempDir()
	db, err := store.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	s, err := New(context.Background(), "test", b, db)
	if err != nil {
		t.Fatal(err)
	}
	m := &Module{}
	m.add("test", "fixture", s)
	h, err := host.New(dir, m)
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(h)
	token, err := os.ReadFile(filepath.Join(dir, "token"))
	if err != nil {
		t.Fatal(err)
	}
	client := &http.Client{Transport: bearerTransport{strings.TrimSpace(string(token)), http.DefaultTransport}}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = s.Close(ctx)
		server.Close()
		db.Close()
	})
	return s, server, client
}
func sdkClient(t *testing.T, origin string, hc *http.Client, protocol a2a.TransportProtocol) *a2aclient.Client {
	t.Helper()
	card, err := agentcard.NewResolver(hc).Resolve(t.Context(), origin+"/agents/test/.well-known/agent-card.json")
	if err != nil {
		t.Fatal(err)
	}
	for _, i := range card.SupportedInterfaces {
		if i.ProtocolBinding == protocol {
			card.SupportedInterfaces = []*a2a.AgentInterface{i}
			break
		}
	}
	c, err := a2aclient.NewFromCard(t.Context(), card, a2aclient.WithJSONRPCTransport(hc), a2aclient.WithRESTTransport(hc))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Destroy() })
	return c
}
func textOf(t *a2a.Task) string {
	var text string
	for _, a := range t.Artifacts {
		for _, p := range a.Parts {
			text += p.Text()
		}
	}
	return text
}
func awaitTask(t *testing.T, c *a2aclient.Client, id a2a.TaskID, expected a2a.TaskState) *a2a.Task {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
	defer cancel()
	for {
		task, err := c.GetTask(ctx, &a2a.GetTaskRequest{ID: id})
		if err != nil {
			t.Fatal(err)
		}
		if task.Status.State == expected {
			return task
		}
		if task.Status.State.Terminal() {
			t.Fatalf("unexpected terminal state: %+v", task.Status)
		}
		select {
		case <-ctx.Done():
			t.Fatalf("task did not reach %s", expected)
		case <-time.After(5 * time.Millisecond):
		}
	}
}

func TestOfficialClientsJSONRPCAndREST(t *testing.T) {
	for _, protocol := range []a2a.TransportProtocol{a2a.TransportProtocolJSONRPC, a2a.TransportProtocolHTTPJSON} {
		t.Run(string(protocol), func(t *testing.T) {
			var calls atomic.Int32
			_, server, hc := newTestHost(t, testBackend{func(ctx context.Context, r backend.Request, s backend.Sink) error {
				calls.Add(1)
				if err := s.Session("native-session"); err != nil {
					return err
				}
				return s.Text("hello " + r.Text)
			}})
			c := sdkClient(t, server.URL, hc, protocol)
			msg := a2a.NewMessage(a2a.MessageRoleUser, a2a.NewTextPart("A2A"))
			res, err := c.SendMessage(t.Context(), &a2a.SendMessageRequest{Message: msg})
			if err != nil {
				t.Fatal(err)
			}
			task := res.(*a2a.Task)
			if task.Status.State != a2a.TaskStateCompleted || textOf(task) != "hello A2A" {
				t.Fatalf("bad response: %+v", task)
			}
			if _, err = c.SendMessage(t.Context(), &a2a.SendMessageRequest{Message: msg}); err != nil {
				t.Fatal(err)
			}
			if calls.Load() != 1 {
				t.Fatal("duplicate native dispatch")
			}
			zero := 0
			withoutHistory, err := c.SendMessage(t.Context(), &a2a.SendMessageRequest{Message: msg, Config: &a2a.SendMessageConfig{HistoryLength: &zero}})
			if err != nil {
				t.Fatal(err)
			}
			if len(withoutHistory.(*a2a.Task).History) != 0 {
				t.Fatal("historyLength=0 was ignored")
			}
			copy := *msg
			copy.Parts = []*a2a.Part{a2a.NewTextPart("changed")}
			if _, err = c.SendMessage(t.Context(), &a2a.SendMessageRequest{Message: &copy}); !errors.Is(err, a2a.ErrInvalidParams) {
				t.Fatalf("expected ID conflict, got %v", err)
			}
			list, err := c.ListTasks(t.Context(), &a2a.ListTasksRequest{ContextID: task.ContextID, IncludeArtifacts: true})
			if err != nil {
				t.Fatal(err)
			}
			if len(list.Tasks) != 1 || textOf(list.Tasks[0]) != "hello A2A" {
				t.Fatalf("bad list: %+v", list)
			}
			var native string
			s, err := hc.Get(server.URL + "/healthz")
			if err != nil {
				t.Fatal(err)
			}
			s.Body.Close()
			_ = native
		})
	}
}

func TestStreamDisconnectDoesNotCancelAndSubscribeReconciles(t *testing.T) {
	finish := make(chan struct{})
	started := make(chan struct{})
	_, server, hc := newTestHost(t, testBackend{func(ctx context.Context, r backend.Request, s backend.Sink) error {
		if err := s.Text("first"); err != nil {
			return err
		}
		close(started)
		select {
		case <-finish:
			return s.Text(" second")
		case <-ctx.Done():
			return ctx.Err()
		}
	}})
	c := sdkClient(t, server.URL, hc, a2a.TransportProtocolJSONRPC)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var id a2a.TaskID
	for ev, err := range c.SendStreamingMessage(ctx, &a2a.SendMessageRequest{Message: a2a.NewMessage(a2a.MessageRoleUser, a2a.NewTextPart("stream"))}) {
		if err != nil {
			t.Fatal(err)
		}
		id = ev.TaskInfo().TaskID
		cancel()
		break
	}
	<-started
	task, err := c.GetTask(t.Context(), &a2a.GetTaskRequest{ID: id})
	if err != nil {
		t.Fatal(err)
	}
	if task.Status.State.Terminal() {
		t.Fatal("disconnect canceled execution")
	}
	var received string
	for ev, err := range c.SubscribeToTask(t.Context(), &a2a.SubscribeToTaskRequest{ID: id}) {
		if err != nil {
			t.Fatal(err)
		}
		if initial, ok := ev.(*a2a.Task); ok {
			received = textOf(initial)
			close(finish)
		}
		if delta, ok := ev.(*a2a.TaskArtifactUpdateEvent); ok {
			received = delta.Artifact.Parts[0].Text()
		}
	}
	if received != "first second" {
		t.Fatalf("bad stream snapshot: %q", received)
	}
	awaitTask(t, c, id, a2a.TaskStateCompleted)
}

func TestApprovalUsesStandardTaskContinuation(t *testing.T) {
	pendingSink := make(chan backend.Sink, 1)
	_, server, hc := newTestHost(t, testBackend{func(ctx context.Context, r backend.Request, s backend.Sink) error {
		pendingSink <- s
		a, err := s.Ask(ctx, backend.Question{Prompt: "Allow command?", Approval: true})
		if err != nil {
			return err
		}
		return s.Text(a)
	}})
	c := sdkClient(t, server.URL, hc, a2a.TransportProtocolJSONRPC)
	res, err := c.SendMessage(t.Context(), &a2a.SendMessageRequest{Message: a2a.NewMessage(a2a.MessageRoleUser, a2a.NewTextPart("run"))})
	if err != nil {
		t.Fatal(err)
	}
	task := res.(*a2a.Task)
	if task.Status.State != a2a.TaskStateInputRequired {
		t.Fatal(task.Status)
	}
	if err := (<-pendingSink).Status("parallel tool progress"); err != nil {
		t.Fatal(err)
	}
	stillPending, err := c.GetTask(t.Context(), &a2a.GetTaskRequest{ID: task.ID})
	if err != nil {
		t.Fatal(err)
	}
	if stillPending.Status.State != a2a.TaskStateInputRequired {
		t.Fatal("progress overwrote pending approval")
	}
	answer := a2a.NewMessageForTask(a2a.MessageRoleUser, task, a2a.NewTextPart("approve"))
	res, err = c.SendMessage(t.Context(), &a2a.SendMessageRequest{Message: answer})
	if err != nil {
		t.Fatal(err)
	}
	if task = res.(*a2a.Task); task.Status.State != a2a.TaskStateCompleted || textOf(task) != "approve" {
		t.Fatal(task)
	}
}

func TestCancelWaitsForNativeConfirmation(t *testing.T) {
	release := make(chan struct{})
	seen := make(chan struct{})
	s, server, hc := newTestHost(t, testBackend{func(ctx context.Context, r backend.Request, s backend.Sink) error {
		<-ctx.Done()
		close(seen)
		<-release
		return ctx.Err()
	}})
	c := sdkClient(t, server.URL, hc, a2a.TransportProtocolJSONRPC)
	res, err := c.SendMessage(t.Context(), &a2a.SendMessageRequest{Message: a2a.NewMessage(a2a.MessageRoleUser, a2a.NewTextPart("block")), Config: &a2a.SendMessageConfig{ReturnImmediately: true}})
	if err != nil {
		t.Fatal(err)
	}
	id := res.(*a2a.Task).ID
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	if _, err = s.Cancel(ctx, id); err == nil {
		t.Fatal("cancellation was acknowledged before native confirmation")
	}
	<-seen
	task, err := s.Get(id)
	if err != nil {
		t.Fatal(err)
	}
	if task.Status.State == a2a.TaskStateCanceled {
		t.Fatal("premature canceled state")
	}
	close(release)
	awaitTask(t, c, id, a2a.TaskStateCanceled)
}

func TestRestartPersistsTaskAndNeverRedispatches(t *testing.T) {
	dir := t.TempDir()
	db, err := store.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	task := &a2a.Task{ID: a2a.NewTaskID(), ContextID: "context", Status: a2a.TaskStatus{State: a2a.TaskStateWorking}}
	if err = db.Accept("test", "message", "hash", task); err != nil {
		t.Fatal(err)
	}
	db.Close()
	db, err = store.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var calls atomic.Int32
	s, err := New(t.Context(), "test", testBackend{func(context.Context, backend.Request, backend.Sink) error { calls.Add(1); return nil }}, db)
	if err != nil {
		t.Fatal(err)
	}
	got, err := s.Get(task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status.State != a2a.TaskStateFailed || calls.Load() != 0 {
		t.Fatal("restart re-dispatched work or lost its state")
	}
}

func TestCardUsesTunnelAuthorityAndRequiresBearerForTasks(t *testing.T) {
	_, server, _ := newTestHost(t, testBackend{func(context.Context, backend.Request, backend.Sink) error { return nil }})
	u, _ := url.Parse(server.URL)
	proxy := httptest.NewServer(httputil.NewSingleHostReverseProxy(u))
	defer proxy.Close()
	card, err := agentcard.DefaultResolver.Resolve(t.Context(), proxy.URL+"/agents/test/.well-known/agent-card.json")
	if err != nil {
		t.Fatal(err)
	}
	for _, i := range card.SupportedInterfaces {
		if !strings.HasPrefix(i.URL, proxy.URL+"/") {
			t.Fatal("card leaked native port", i.URL)
		}
	}
	r, err := http.Post(proxy.URL+"/agents/test/a2a", "application/json", strings.NewReader(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	defer r.Body.Close()
	if r.StatusCode != 401 {
		t.Fatal(fmt.Sprint("wanted 401, got ", r.StatusCode))
	}
}
