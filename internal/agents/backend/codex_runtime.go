package backend

import (
	"context"
	"fmt"
	"sync"
	"time"
)

// Conversations keep independent app-server processes. The control process is
// shared by read-only catalog/history requests; approvals and cancellation never
// share a conversation's event consumer with another conversation.
type codexRuntime struct {
	gate     chan struct{}
	rpcMu    sync.Mutex
	rpc      *rpcClient
	refs     int
	key      string
	idle     *time.Timer
	eventsMu sync.Mutex
	events   *codexEvents
}

type codexEvents struct {
	frames chan rpcFrame
	done   chan struct{}
	exited chan struct{}
	rpc    *rpcClient
}

func (r *codexRuntime) currentRPC() *rpcClient {
	r.rpcMu.Lock()
	defer r.rpcMu.Unlock()
	return r.rpc
}
func (r *codexRuntime) detachRPC() *rpcClient {
	r.rpcMu.Lock()
	defer r.rpcMu.Unlock()
	rpc := r.rpc
	r.rpc = nil
	return rpc
}

func (r *codexRuntime) subscribe() *codexEvents {
	e := &codexEvents{frames: make(chan rpcFrame, 256), done: make(chan struct{}), exited: make(chan struct{}), rpc: r.currentRPC()}
	r.eventsMu.Lock()
	r.events = e
	r.eventsMu.Unlock()
	return e
}

func (r *codexRuntime) unsubscribe(e *codexEvents) {
	r.eventsMu.Lock()
	if r.events == e {
		r.events = nil
	}
	close(e.done)
	r.eventsMu.Unlock()
}

func (r *codexRuntime) pump(rpc *rpcClient) {
	defer func() {
		r.eventsMu.Lock()
		defer r.eventsMu.Unlock()
		if r.events != nil && r.events.rpc == rpc {
			close(r.events.exited)
		}
	}()
	for f := range rpc.frames {
		r.eventsMu.Lock()
		e := r.events
		r.eventsMu.Unlock()
		if e != nil && e.rpc == rpc {
			select {
			case e.frames <- f:
			case <-e.done:
			}
		} else if len(f.ID) > 0 {
			// A process with no active turn cannot request a user decision.
			_ = rpc.reject(f.ID)
		}
	}
}

func (c *Codex) acquire(ctx context.Context, key string) (*codexRuntime, func(bool), error) {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return nil, nil, fmt.Errorf("Codex backend is closed")
	}
	if c.runtimes == nil {
		c.runtimes = make(map[string]*codexRuntime)
	}
	if key == "" {
		c.next++
		key = fmt.Sprintf("pending:%d", c.next)
	}
	r := c.runtimes[key]
	if r == nil {
		if len(c.runtimes) >= 16 {
			for k, idle := range c.runtimes {
				if idle.refs == 0 {
					delete(c.runtimes, k)
					if idle.idle != nil {
						idle.idle.Stop()
					}
					if rpc := idle.detachRPC(); rpc != nil {
						go rpc.Close()
					}
					break
				}
			}
		}
		r = &codexRuntime{gate: make(chan struct{}, 1), key: key}
		c.runtimes[key] = r
	}
	r.refs++
	if r.idle != nil {
		r.idle.Stop()
	}
	c.mu.Unlock()
	release := func(keep bool) {
		if !keep {
			if rpc := r.detachRPC(); rpc != nil {
				_ = rpc.Close()
			}
		}
		<-r.gate
		c.returnRef(r)
	}
	select {
	case r.gate <- struct{}{}:
	case <-ctx.Done():
		c.returnRef(r)
		return nil, nil, ctx.Err()
	}
	c.mu.Lock()
	closed := c.closed
	c.mu.Unlock()
	if closed {
		release(false)
		return nil, nil, fmt.Errorf("Codex backend is closed")
	}
	rpc := r.currentRPC()
	if rpc != nil {
		select {
		case <-rpc.done:
			_ = rpc.Close()
			r.detachRPC()
			rpc = nil
		default:
		}
	}
	if rpc == nil {
		var err error
		rpc, err = startRPC(c.Config.Command, c.Config.Workspace, "app-server")
		if err != nil {
			release(false)
			return nil, nil, err
		}
		c.mu.Lock()
		if c.closed {
			c.mu.Unlock()
			_ = rpc.Close()
			release(false)
			return nil, nil, fmt.Errorf("Codex backend is closed")
		}
		r.rpcMu.Lock()
		r.rpc = rpc
		r.rpcMu.Unlock()
		c.mu.Unlock()
		go r.pump(rpc)
		if err = rpc.call(ctx, "initialize", map[string]any{"clientInfo": map[string]string{"name": "cuebo_server", "version": "0.8.0"}, "capabilities": map[string]bool{"experimentalApi": true}}, nil); err == nil {
			err = rpc.notify("initialized", map[string]any{})
		}
		if err != nil {
			release(false)
			return nil, nil, err
		}
	}
	return r, release, nil
}

func (c *Codex) bindRuntime(r *codexRuntime, thread string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return
	}
	key := "thread:" + thread
	if existing := c.runtimes[key]; existing != nil && existing != r {
		return
	}
	delete(c.runtimes, r.key)
	r.key = key
	c.runtimes[key] = r
}

func (c *Codex) expire(r *codexRuntime) {
	c.mu.Lock()
	if r.refs != 0 || c.runtimes[r.key] != r {
		c.mu.Unlock()
		return
	}
	delete(c.runtimes, r.key)
	c.mu.Unlock()
	// No leases can reach a detached runtime.
	if rpc := r.detachRPC(); rpc != nil {
		_ = rpc.Close()
	}
}

func (c *Codex) returnRef(r *codexRuntime) {
	c.mu.Lock()
	defer c.mu.Unlock()
	r.refs--
	if !c.closed && r.refs == 0 && c.runtimes[r.key] == r {
		r.idle = time.AfterFunc(5*time.Minute, func() { c.expire(r) })
	}
}

func (c *Codex) dropThread(id string) error {
	c.mu.Lock()
	r := c.runtimes["thread:"+id]
	if r != nil {
		if r.refs > 0 {
			c.mu.Unlock()
			return fmt.Errorf("Codex thread still has an active request")
		}
		delete(c.runtimes, r.key)
		if r.idle != nil {
			r.idle.Stop()
		}
	}
	c.mu.Unlock()
	if r != nil {
		if rpc := r.detachRPC(); rpc != nil {
			_ = rpc.Close()
		}
	}
	return nil
}

func (c *Codex) Close() error {
	c.mu.Lock()
	c.closed = true
	all := c.runtimes
	c.runtimes = nil
	for _, r := range all {
		if r.idle != nil {
			r.idle.Stop()
		}
	}
	c.mu.Unlock()
	// Closing a live RPC wakes active turns and releases their leases.
	for _, r := range all {
		if rpc := r.detachRPC(); rpc != nil {
			_ = rpc.Close()
		}
	}
	return nil
}

func (c *Codex) sessionClient(ctx context.Context) (*rpcClient, func(), error) {
	r, release, err := c.acquire(ctx, "control")
	if err != nil {
		return nil, nil, err
	}
	rpc := r.currentRPC()
	if rpc == nil {
		release(true)
		return nil, nil, fmt.Errorf("Codex backend is closed")
	}
	// RPC responses already route by request ID. Release the startup gate but
	// retain this lease so catalog, history and usage queries can overlap.
	<-r.gate
	return rpc, func() { c.returnRef(r) }, nil
}
