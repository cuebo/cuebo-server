package backend

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/cuebo/cuebo-server/internal/config"
)

func pooledCodexFixture(t *testing.T) (*Codex, string) {
	t.Helper()
	t.Setenv("CUEBO_CODEX_FIXTURE", "1")
	marker := filepath.Join(t.TempDir(), "starts")
	t.Setenv("CUEBO_CODEX_START_MARKER", marker)
	c := &Codex{Config: config.Agent{Command: os.Args[0], Workspace: t.TempDir(), ApprovalPolicy: "on-request"}}
	t.Cleanup(func() { _ = c.Close() })
	return c, marker
}

func runtimeStarts(t *testing.T, marker string) int {
	t.Helper()
	data, err := os.ReadFile(marker)
	if err != nil {
		t.Fatal(err)
	}
	return len(strings.Fields(string(data)))
}

func TestCodexReusesControlAndConversationProcesses(t *testing.T) {
	c, marker := pooledCodexFixture(t)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	for range 3 {
		if _, err := c.Models(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := c.Sessions(ctx, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Transcript(ctx, "existing"); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Usage(ctx, ""); err != nil {
		t.Fatal(err)
	}
	if n := runtimeStarts(t, marker); n != 1 {
		t.Fatalf("catalog/history queries spawned %d processes", n)
	}
	for range 3 {
		sink := &captureSink{approval: "approve"}
		if err := c.Run(ctx, Request{SessionID: "thread-1", Text: "hello"}, sink); err != nil {
			t.Fatal(err)
		}
		if sink.text != "native answer" || sink.questions != 1 {
			t.Fatalf("wrong turn output %+v", sink)
		}
	}
	if n := runtimeStarts(t, marker); n != 2 {
		t.Fatalf("expected 1 control + 1 conversation process, got %d", n)
	}
	t.Log("6 control operations: 1 process; 3 conversation turns: 1 process; approvals remain per turn")
}

func TestCodexParallelThreadsAndCancellationAreIsolated(t *testing.T) {
	c, marker := pooledCodexFixture(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	blocked := &captureSink{}
	done := make(chan error, 1)
	go func() { done <- c.Run(ctx, Request{SessionID: "blocked", Text: "block"}, blocked) }()
	deadline := time.Now().Add(3 * time.Second)
	for {
		blocked.mu.Lock()
		ready := blocked.session != ""
		blocked.mu.Unlock()
		if ready {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("blocking thread did not start")
		}
		time.Sleep(time.Millisecond)
	}
	for range 2 {
		sink := &captureSink{approval: "approve"}
		if err := c.Run(t.Context(), Request{SessionID: "other", Text: "hello"}, sink); err != nil {
			t.Fatal(err)
		}
		if sink.session != "other" || sink.text != "native answer" {
			t.Fatal("cross-thread output", sink)
		}
	}
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("cancel did not settle")
	}
	if n := runtimeStarts(t, marker); n != 2 {
		t.Fatalf("parallel threads created %d processes", n)
	}
	if err := c.Run(t.Context(), Request{SessionID: "other", Text: "still alive"}, &captureSink{approval: "approve"}); err != nil {
		t.Fatal("other thread was interrupted", err)
	}
}

func TestCodexProcessDeathRestartsWithoutReplayingTurn(t *testing.T) {
	c, marker := pooledCodexFixture(t)
	if err := c.Run(t.Context(), Request{SessionID: "same", Text: "hello"}, &captureSink{approval: "approve"}); err != nil {
		t.Fatal(err)
	}
	c.mu.Lock()
	runtime := c.runtimes["thread:same"]
	c.mu.Unlock()
	rpc := runtime.currentRPC()
	_ = rpc.cmd.Process.Kill()
	select {
	case <-rpc.done:
	case <-time.After(3 * time.Second):
		t.Fatal("native process did not exit")
	}
	if err := c.Run(t.Context(), Request{SessionID: "same", Text: "continue"}, &captureSink{approval: "approve"}); err != nil {
		t.Fatal(err)
	}
	if n := runtimeStarts(t, marker); n != 2 {
		t.Fatal("unexpected restart count", n)
	}
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Models(t.Context()); err == nil {
		t.Fatal("closed backend restarted")
	}
}

func TestCodexConcurrentCatalogRequestsAndClose(t *testing.T) {
	c, marker := pooledCodexFixture(t)
	var wg sync.WaitGroup
	for range 10 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := c.Models(t.Context()); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	if n := runtimeStarts(t, marker); n != 1 {
		t.Fatal("concurrent catalog requests spawned extra processes", n)
	}
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
}
