package backend

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os/exec"
	"strconv"
	"sync"
	"sync/atomic"
)

type rpcFrame struct {
	ID     json.RawMessage `json:"id,omitempty"`
	Method string          `json:"method,omitempty"`
	Params json.RawMessage `json:"params,omitempty"`
	Result json.RawMessage `json:"result,omitempty"`
	Error  *rpcError       `json:"error,omitempty"`
}
type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

func (e *rpcError) Error() string { return fmt.Sprintf("native RPC %d: %s", e.Code, e.Message) }

type rpcClient struct {
	version   string
	cmd       *exec.Cmd
	stdin     io.WriteCloser
	writeMu   sync.Mutex
	mu        sync.Mutex
	pending   map[string]chan rpcFrame
	next      atomic.Int64
	frames    chan rpcFrame
	done      chan struct{}
	stop      chan struct{}
	closeOnce sync.Once
	err       error
}

func startRPC(command, dir string, args ...string) (*rpcClient, error) {
	cmd := exec.Command(command, args...)
	cmd.Dir = dir
	return startRPCProcess(cmd, "")
}

func startRPCProcess(cmd *exec.Cmd, version string) (*rpcClient, error) {
	in, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	// stderr is not a protocol channel and may contain account details.
	cmd.Stderr = io.Discard
	if err = cmd.Start(); err != nil {
		return nil, err
	}
	c := &rpcClient{version: version, cmd: cmd, stdin: in, pending: map[string]chan rpcFrame{}, frames: make(chan rpcFrame, 256), done: make(chan struct{}), stop: make(chan struct{})}
	go func() {
		defer close(c.done)
		defer close(c.frames)
		scanner := bufio.NewScanner(out)
		scanner.Buffer(make([]byte, 4096), 16<<20)
		for scanner.Scan() {
			var f rpcFrame
			if err := json.Unmarshal(scanner.Bytes(), &f); err != nil {
				c.err = fmt.Errorf("invalid native RPC frame: %w", err)
				return
			}
			if f.Method == "" && len(f.ID) > 0 {
				c.mu.Lock()
				ch := c.pending[string(f.ID)]
				delete(c.pending, string(f.ID))
				c.mu.Unlock()
				if ch != nil {
					ch <- f
				}
				continue
			}
			select {
			case c.frames <- f:
			case <-c.stop:
				return
			}
		}
		c.err = scanner.Err()
	}()
	return c, nil
}

func (c *rpcClient) write(v map[string]any) error {
	if c.version != "" {
		v["jsonrpc"] = c.version
	}
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	return json.NewEncoder(c.stdin).Encode(v)
}
func (c *rpcClient) notify(method string, params any) error {
	return c.write(map[string]any{"method": method, "params": params})
}
func (c *rpcClient) reply(id json.RawMessage, result any) error {
	return c.write(map[string]any{"id": id, "result": result})
}
func (c *rpcClient) reject(id json.RawMessage) error {
	return c.write(map[string]any{"id": id, "error": rpcError{Code: -32601, Message: "Unsupported client request"}})
}
func (c *rpcClient) call(ctx context.Context, method string, params, out any) error {
	return c.callWithEvents(ctx, method, params, out, nil)
}

func (c *rpcClient) callWithEvents(ctx context.Context, method string, params, out any, receive func(rpcFrame) error) error {
	id := strconv.FormatInt(c.next.Add(1), 10)
	ch := make(chan rpcFrame, 1)
	c.mu.Lock()
	c.pending[id] = ch
	c.mu.Unlock()
	defer func() { c.mu.Lock(); delete(c.pending, id); c.mu.Unlock() }()
	if err := c.write(map[string]any{"id": json.RawMessage(id), "method": method, "params": params}); err != nil {
		return err
	}
	var frames <-chan rpcFrame
	if receive != nil {
		frames = c.frames
	}
	for {
		select {
		case f := <-ch:
			if f.Error != nil {
				return f.Error
			}
			if out != nil {
				return json.Unmarshal(f.Result, out)
			}
			return nil
		case f, ok := <-frames:
			if !ok {
				return fmt.Errorf("native RPC connection ended: %v", c.err)
			}
			if err := receive(f); err != nil {
				return err
			}
		case <-ctx.Done():
			return ctx.Err()
		case <-c.done:
			return fmt.Errorf("native RPC connection ended: %v", c.err)
		}
	}
}
func (c *rpcClient) Close() error {
	var err error
	c.closeOnce.Do(func() { close(c.stop); c.stdin.Close(); _ = c.cmd.Process.Kill(); err = c.cmd.Wait(); <-c.done })
	return err
}
