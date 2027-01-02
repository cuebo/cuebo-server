package backend

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

type dshTurn struct {
	session, receipt, approvalPolicy string
	sink                             Sink
	received                         bool
	finish                           dshTerminalReason
	visible                          string
	tools                            map[string]Progress
	children                         map[string]bool
}

type dshTerminalReason struct {
	Kind  string
	Error struct{ Code string }
}

type dshNotification struct {
	SessionID       string
	ParentSessionID string
	ChildSessionID  string
	Status          string
	Event           struct {
		Type string
		Data json.RawMessage
	}
}

func (t *dshTurn) run(ctx context.Context, rpc *rpcClient) error {
	receive := func(frame rpcFrame) error { return t.handle(ctx, rpc, frame) }
	err := rpc.callWithEvents(ctx, "session/wait", map[string]string{"sessionId": t.session}, nil, receive)
	if err != nil {
		return dshRPCError(ctx, "session/wait", err)
	}
	// The reader queues all events preceding the wait response. Drain those
	// still buffered before checking the terminal event.
	for {
		select {
		case frame, ok := <-rpc.frames:
			if !ok {
				return t.result()
			}
			if err := receive(frame); err != nil {
				return err
			}
		default:
			return t.result()
		}
	}
}

func (t *dshTurn) result() error {
	if !t.received || t.finish.Kind == "" {
		return errors.New("DeepSeek Harness did not complete the submitted turn")
	}
	switch t.finish.Kind {
	case "completed":
		return nil
	case "aborted":
		return context.Canceled
	case "error":
		// The SDK's message can contain private request details. Only expose known codes.
		switch t.finish.Error.Code {
		case "MISSING_CREDENTIAL":
			return errors.New("DeepSeek Harness 缺少 API Key。请在服务端的 dsh web 模型设置中保存密钥，或为服务进程设置 DEEPSEEK_API_KEY")
		case "INVALID_CREDENTIAL", "AUTH":
			return errors.New("DeepSeek Harness 认证失败。请检查 API Key 是否有效并确认模型访问权限")
		case "QUOTA":
			return errors.New("DeepSeek 额度不足。请检查账户余额和用量限制")
		case "RATE_LIMIT":
			return errors.New("DeepSeek 请求频率过高。请稍后重试")
		case "CONTEXT_WINDOW_EXCEEDED":
			return errors.New("DeepSeek 上下文已超出模型限制。请缩短输入或新建会话")
		}
	}
	return errors.New("DeepSeek Harness 未能完成本次请求。请检查服务端的模型配置和连接")
}

func (t *dshTurn) handle(ctx context.Context, rpc *rpcClient, frame rpcFrame) error {
	if len(frame.ID) != 0 {
		return t.answer(ctx, rpc, frame)
	}
	var notice dshNotification
	if err := json.Unmarshal(frame.Params, &notice); err != nil {
		return fmt.Errorf("invalid DeepSeek Harness notification: %w", err)
	}
	switch frame.Method {
	case "subagent.started":
		if t.received && (notice.ParentSessionID == t.session || t.children[notice.ParentSessionID]) && notice.ChildSessionID != "" {
			t.children[notice.ChildSessionID] = true
			return emitProgress(t.sink, Progress{Kind: "tool_start", ID: notice.ChildSessionID, Name: "delegate_to_agent"})
		}
	case "subagent.finished":
		if t.children[notice.ChildSessionID] {
			delete(t.children, notice.ChildSessionID)
			return emitProgress(t.sink, Progress{Kind: "tool_end", ID: notice.ChildSessionID, Name: "delegate_to_agent", Failed: notice.Status != "ok"})
		}
	case "session.event":
		if notice.SessionID != t.session {
			return nil
		}
		event := notice.Event
		if !t.received {
			// The enqueue receipt may arrive after the event. Ignore replay and
			// background work before this exact message reaches the inbox.
			if event.Type == "agent/inbox/spliced" {
				var data struct{ Inserted []struct{ ID string } }
				if err := json.Unmarshal(event.Data, &data); err != nil {
					return err
				}
				for _, entry := range data.Inserted {
					if entry.ID == t.receipt {
						t.received = true
					}
				}
			}
			return nil
		}
		switch event.Type {
		case "assistant/message":
			var data struct {
				Message struct {
					ID      string
					Content []dshBlock
				}
				Usage struct{ TotalTokens int64 }
			}
			if err := json.Unmarshal(event.Data, &data); err != nil {
				return err
			}
			if meter, ok := t.sink.(interface{ ContextUsage(int64, int64) }); ok && data.Usage.TotalTokens > 0 {
				meter.ContextUsage(data.Usage.TotalTokens, 0)
			}
			return t.assistant(data.Message.ID, data.Message.Content)
		case "tool/call":
			var data struct{ CallID, Name, Arguments string }
			if err := json.Unmarshal(event.Data, &data); err != nil {
				return err
			}
			id := data.CallID
			if id == "" {
				return errors.New("DeepSeek Harness tool call lacks an ID")
			}
			step := Progress{Kind: "tool_start", ID: id, Name: data.Name, Input: data.Arguments}
			t.tools[id] = step
			return emitProgress(t.sink, step)
		case "tool/result":
			var data struct {
				Message struct {
					ToolCallID string
					Content    []dshBlock
					IsError    bool
				}
				Error json.RawMessage
			}
			if err := json.Unmarshal(event.Data, &data); err != nil {
				return err
			}
			id := data.Message.ToolCallID
			step, ok := t.tools[id]
			if !ok {
				return nil
			}
			delete(t.tools, id)
			step.Kind = "tool_end"
			step.Failed = data.Message.IsError || data.Error != nil && string(data.Error) != "null"
			for _, block := range data.Message.Content {
				if block.Type == "text" {
					step.Output += block.Text
				}
			}
			return emitProgress(t.sink, step)
		case "turn/end":
			var data struct{ Reason dshTerminalReason }
			if err := json.Unmarshal(event.Data, &data); err != nil {
				return err
			}
			t.finish = data.Reason
		}
	}
	return nil
}

func (t *dshTurn) assistant(id string, content []dshBlock) error {
	var text strings.Builder
	for i, block := range content {
		switch block.Type {
		case "text":
			text.WriteString(block.Text)
		case "reasoning":
			if block.Text == "" {
				continue
			}
			key := fmt.Sprintf("%s:%d", id, i)
			if err := emitProgress(t.sink, Progress{Kind: "reasoning_start", ID: key}); err != nil {
				return err
			}
			if err := emitProgress(t.sink, Progress{Kind: "reasoning_delta", ID: key, Text: block.Text, Append: true}); err != nil {
				return err
			}
			if err := emitProgress(t.sink, Progress{Kind: "reasoning_end", ID: key, Output: block.Text}); err != nil {
				return err
			}
		}
	}
	answer := text.String()
	if answer == "" || answer == t.visible {
		return nil
	}
	// The SDK's final answer is the last assistant message, not the sum of
	// intermediate tool-call messages. Preserve streaming without duplication.
	var err error
	if strings.HasPrefix(answer, t.visible) {
		err = t.sink.Text(strings.TrimPrefix(answer, t.visible))
	} else {
		err = t.sink.ReplaceText(answer)
	}
	t.visible = answer
	return err
}
