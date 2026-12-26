package backend

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/cuebo/cuebo-server/internal/config"
)

type Codex struct{ Config config.Agent }

func (c *Codex) Close() error { return nil }

func (c *Codex) Run(ctx context.Context, req Request, sink Sink) error {
	rpc, err := startRPC(c.Config.Command, c.Config.Workspace, "app-server")
	if err != nil {
		return err
	}
	defer rpc.Close()
	setup, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	if err = rpc.call(setup, "initialize", map[string]any{"clientInfo": map[string]any{"name": "cuebo_server", "version": "0.6.0"}, "capabilities": map[string]any{"experimentalApi": true}}, nil); err != nil {
		return err
	}
	if err = rpc.notify("initialized", map[string]any{}); err != nil {
		return err
	}
	params := map[string]any{"cwd": c.Config.Workspace, "approvalPolicy": c.Config.ApprovalPolicy, "sandbox": "workspace-write"}
	method := "thread/start"
	if req.ForkFrom != "" {
		method = "thread/fork"
		params["threadId"] = req.ForkFrom
		params["excludeTurns"] = true
	}
	if req.SessionID != "" {
		method = "thread/resume"
		params["threadId"] = req.SessionID
	}
	model := req.Model
	if model == "" {
		model = c.Config.Model
	}
	if model != "" {
		params["model"] = model
	}
	if req.Instruction != "" {
		params["developerInstructions"] = req.Instruction
	}
	if req.AppToolSession != "" {
		endpoint, token, err := req.AppTools.MCP(req.AppToolSession)
		if err != nil {
			return err
		}
		// Only this scoped bridge delegates tool approval to the App. Native
		// commands retain the configured Codex approval policy.
		params["config"] = map[string]any{"mcp_servers": map[string]any{"cuebo_app": map[string]any{"url": endpoint, "http_headers": map[string]string{"Authorization": "Bearer " + token}, "tool_timeout_sec": 86400, "default_tools_approval_mode": "approve"}}}
	}

	var thread struct {
		Thread struct {
			ID string `json:"id"`
		} `json:"thread"`
	}
	if err = rpc.call(setup, method, params, &thread); err != nil {
		return err
	}
	if thread.Thread.ID == "" || thread.Thread.ID == req.ForkFrom {
		return fmt.Errorf("Codex returned no thread ID")
	}
	threadID := thread.Thread.ID
	if err = sink.Session(threadID); err != nil {
		return err
	}
	var turn struct {
		Turn struct {
			ID string `json:"id"`
		} `json:"turn"`
	}
	input := []any{map[string]any{"type": "text", "text": req.Text}}
	for _, file := range req.Files {
		switch file.MediaType {
		case "image/png", "image/jpeg", "image/webp", "image/gif":
			input = append(input, map[string]any{"type": "localImage", "path": file.Path})
		}
	}
	turnParams := map[string]any{"threadId": threadID, "input": input}
	if model != "" {
		turnParams["model"] = model
	}
	if err = rpc.call(setup, "turn/start", turnParams, &turn); err != nil {
		return err
	}
	if turn.Turn.ID == "" {
		return fmt.Errorf("Codex returned no turn ID")
	}
	var askMu sync.Mutex
	askCtx, stopQuestions := context.WithCancel(ctx)
	defer stopQuestions()
	questionErrors := make(chan error, 1)
	progress := &codexProgress{}
	ctxDone := ctx.Done()
	var cancelDeadline <-chan time.Time
	var timer *time.Timer
	defer func() {
		if timer != nil {
			timer.Stop()
		}
	}()
	for {
		select {
		case <-ctxDone:
			ctxDone = nil
			timer = time.NewTimer(12 * time.Second)
			cancelDeadline = timer.C
			go func() {
				x, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				_ = rpc.call(x, "turn/interrupt", map[string]any{"threadId": threadID, "turnId": turn.Turn.ID}, nil)
			}()
		case questionErr := <-questionErrors:
			return fmt.Errorf("Codex input request failed: %w", questionErr)
		case <-cancelDeadline:
			return fmt.Errorf("Codex cancellation outcome is unconfirmed")
		case f, ok := <-rpc.frames:
			if !ok {
				return fmt.Errorf("Codex exited before turn completion")
			}
			var p struct {
				ThreadID string `json:"threadId"`
				TurnID   string `json:"turnId"`
				Delta    string `json:"delta"`
				Turn     struct {
					ID     string `json:"id"`
					Status string `json:"status"`
					Error  *struct {
						Message string `json:"message"`
					} `json:"error"`
				} `json:"turn"`
				Item struct {
					Type    string `json:"type"`
					Command string `json:"command"`
				} `json:"item"`
			}
			if err = json.Unmarshal(f.Params, &p); err != nil {
				return err
			}
			if p.ThreadID != "" && p.ThreadID != threadID {
				continue
			}
			if p.TurnID != "" && p.TurnID != turn.Turn.ID {
				continue
			}
			if len(f.ID) > 0 {
				go func(f rpcFrame) {
					askMu.Lock()
					defer askMu.Unlock()
					if askCtx.Err() != nil {
						return
					}
					if err := c.answer(askCtx, rpc, f, sink); err != nil && askCtx.Err() == nil {
						select {
						case questionErrors <- err:
						default:
						}
					}
				}(f)
				continue
			}
			if handled, progressErr := progress.handle(f.Method, f.Params, sink); handled || progressErr != nil {
				if progressErr != nil {
					return progressErr
				}
				continue
			}
			switch f.Method {
			case "thread/tokenUsage/updated":
				if meter, ok := sink.(interface{ ContextUsage(int64, int64) }); ok {
					var event struct {
						TokenUsage struct {
							Last               struct{ TotalTokens int64 }
							ModelContextWindow int64
						}
					}
					if json.Unmarshal(f.Params, &event) == nil {
						meter.ContextUsage(event.TokenUsage.Last.TotalTokens, event.TokenUsage.ModelContextWindow)
					}
				}
			case "item/agentMessage/delta":
				if err = sink.Text(p.Delta); err != nil {
					return err
				}
			case "item/started":
				if p.Item.Type == "commandExecution" {
					if err = sink.Status("Running command: " + p.Item.Command); err != nil {
						return err
					}
				}
			case "turn/completed":
				if p.Turn.ID != turn.Turn.ID {
					continue
				}
				switch p.Turn.Status {
				case "completed":
					return nil
				case "interrupted":
					return context.Canceled
				default:
					if p.Turn.Error != nil {
						return fmt.Errorf("Codex turn failed: %s", p.Turn.Error.Message)
					}
					return fmt.Errorf("Codex turn ended with status %s", p.Turn.Status)
				}
			}
		}
	}
}

func (c *Codex) answer(ctx context.Context, rpc *rpcClient, f rpcFrame, sink Sink) error {
	switch f.Method {
	case "item/commandExecution/requestApproval", "item/fileChange/requestApproval":
		var p struct {
			Command string `json:"command"`
			Reason  string `json:"reason"`
			Cwd     string `json:"cwd"`
		}
		_ = json.Unmarshal(f.Params, &p)
		a, err := sink.Ask(ctx, Question{Prompt: strings.Join([]string{f.Method, p.Command, p.Cwd, p.Reason}, "\n"), Approval: true})
		decision := "decline"
		if err != nil {
			decision = "cancel"
		} else if a == "approve" {
			decision = "accept"
		} else if a == "approve-session" {
			decision = "acceptForSession"
		}
		return rpc.reply(f.ID, map[string]any{"decision": decision})
	case "item/tool/requestUserInput", "tool/requestUserInput":
		return c.answerUserInput(ctx, rpc, f, sink)
	case "mcpServer/elicitation/request":
		return c.answerElicitation(ctx, rpc, f, sink)
	default:
		return rpc.reject(f.ID)
	}
}
