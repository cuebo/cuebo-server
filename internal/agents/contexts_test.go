package agents

import (
	"context"
	"errors"
	"github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/cuebo/cuebo-server/internal/agents/backend"
	"github.com/cuebo/cuebo-server/internal/agents/store"
	"sync/atomic"
	"testing"
	"time"
)

type deletingBackend struct {
	calls   atomic.Int32
	deletes atomic.Int32
	fail    atomic.Bool
}

func (b *deletingBackend) Close() error { return nil }
func (b *deletingBackend) Run(ctx context.Context, r backend.Request, s backend.Sink) error {
	b.calls.Add(1)
	if r.SessionID != "" {
		return errors.New("old native memory reused")
	}
	if err := s.Session("native-test"); err != nil {
		return err
	}
	if r.Text == "wait" {
		<-ctx.Done()
		return ctx.Err()
	}
	return s.Text("fresh")
}
func (b *deletingBackend) DeleteSession(ctx context.Context, id string) error {
	b.deletes.Add(1)
	if b.fail.Load() {
		return errors.New("offline")
	}
	return nil
}
func contextMessage(id string, generation int64, text string) *a2a.SendMessageRequest {
	m := a2a.NewMessage(a2a.MessageRoleUser, a2a.NewTextPart(text))
	m.ContextID = id
	m.Metadata = map[string]any{contextExtension: map[string]any{"scope": "phone:conversation", "generation": generation}}
	return &a2a.SendMessageRequest{Message: m}
}
func TestContextResetCancelsPurgesAndRejectsStaleQueries(t *testing.T) {
	b := &deletingBackend{}
	s, _, _ := newTestHost(t, b)
	c, err := s.syncContext(t.Context(), contextRequest{Scope: "phone:conversation"})
	if err != nil {
		t.Fatal(err)
	}
	old := c.ContextID
	task, err := s.Submit(contextMessage(old, 0, "wait"))
	if err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(time.Second * 3)
	for b.calls.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	// Wait until the durable native session exists, not just Run's first instruction.
	for {
		id, _ := s.store.Session(s.id, old)
		if id != "" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("no native session")
		}
		time.Sleep(time.Millisecond)
	}
	c, err = s.syncContext(t.Context(), contextRequest{Scope: "phone:conversation", Generation: 1, ContextID: old, Reset: true})
	if err != nil {
		t.Fatal(err)
	}
	if c.ContextID == old || c.Resetting || b.deletes.Load() != 1 {
		t.Fatalf("bad reset %+v", c)
	}
	if _, err = s.Get(task.ID); !errors.Is(err, a2a.ErrTaskNotFound) {
		t.Fatalf("task survived: %v", err)
	}
	if id, _ := s.store.Session(s.id, old); id != "" {
		t.Fatal("native mapping survived")
	}
	if _, err = s.Submit(contextMessage(old, 0, "old")); err == nil {
		t.Fatal("stale generation accepted")
	}
	without := contextMessage(c.ContextID, 1, "old")
	without.Message.Metadata = nil
	if _, err = s.Submit(without); err == nil {
		t.Fatal("managed context accepted missing generation")
	}
	if _, err = s.Submit(contextMessage(c.ContextID, 0, "old")); err == nil {
		t.Fatal("mismatched generation accepted")
	}
	again, err := s.syncContext(t.Context(), contextRequest{Scope: "phone:conversation", Generation: 1, Reset: true})
	if err != nil || again.ContextID != c.ContextID || b.deletes.Load() != 1 {
		t.Fatalf("non-idempotent reset: %v", err)
	}
	if _, err = s.Submit(contextMessage(c.ContextID, 1, "new")); err != nil {
		t.Fatal(err)
	}
}
func TestFailedContextResetRemainsBlockedAfterRestart(t *testing.T) {
	dir := t.TempDir()
	db, err := store.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	b := &deletingBackend{}
	s, err := New(context.Background(), "test", b, db)
	if err != nil {
		t.Fatal(err)
	}
	c, err := s.syncContext(t.Context(), contextRequest{Scope: "phone:conversation"})
	if err != nil {
		t.Fatal(err)
	}
	old := c.ContextID
	if err = db.SaveSession("test", old, "native-test"); err != nil {
		t.Fatal(err)
	}
	b.fail.Store(true)
	if _, err = s.syncContext(t.Context(), contextRequest{Scope: "phone:conversation", Generation: 1, Reset: true}); err == nil {
		t.Fatal("failed cleanup acknowledged")
	}
	if err = db.Close(); err != nil {
		t.Fatal(err)
	}
	db, err = store.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	s, err = New(context.Background(), "test", b, db)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.Submit(contextMessage(old, 1, "blocked")); err == nil {
		t.Fatal("reset barrier lost after restart")
	}
	b.fail.Store(false)
	c, err = s.syncContext(t.Context(), contextRequest{Scope: "phone:conversation", Generation: 1, Reset: true})
	if err != nil {
		t.Fatal(err)
	}
	if c.Resetting || c.ContextID == old {
		t.Fatal("retry failed")
	}
	if _, err = s.syncContext(t.Context(), contextRequest{Scope: "phone:conversation", Generation: 0}); err == nil {
		t.Fatal("older client downgraded context")
	}
}
