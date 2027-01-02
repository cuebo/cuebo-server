package backend

import (
	"context"
	"encoding/json"
	"fmt"
)

type dshQuestion struct {
	ID, Question, Header, Detail string
	MultiSelect                  bool
	Options                      []struct{ Label, Description string }
}

func (t *dshTurn) answer(ctx context.Context, rpc *rpcClient, frame rpcFrame) error {
	var request struct {
		SessionID, ToolName, Reason, RequestID string
		Questions                              []dshQuestion
	}
	if err := json.Unmarshal(frame.Params, &request); err != nil {
		return nativeInputError(rpc, frame.ID, "Invalid DeepSeek Harness input")
	}
	if request.SessionID != t.session && !t.children[request.SessionID] {
		return rpc.reject(frame.ID)
	}
	switch frame.Method {
	case "approval/request":
		outcome := "rejected"
		if request.ToolName != "" && t.approvalPolicy != "never" {
			prompt := request.ToolName
			if request.Reason != "" {
				prompt += "\n" + request.Reason
			}
			answer, err := t.sink.Ask(ctx, Question{Prompt: prompt, Approval: true})
			if err != nil {
				outcome = "cancelled"
			} else if answer == "approve" || answer == "approve-session" {
				// The protocol has no session grant. Never extend an approval beyond this call.
				outcome = "allowed-once"
			}
		}
		return rpc.reply(frame.ID, map[string]string{"outcome": outcome})
	case "user-question/ask":
		if request.RequestID == "" || len(request.Questions) == 0 {
			return nativeInputError(rpc, frame.ID, "Invalid DeepSeek Harness questions")
		}
		seen := map[string]bool{}
		for _, q := range request.Questions {
			if q.ID == "" || seen[q.ID] || q.Question == "" {
				return nativeInputError(rpc, frame.ID, "Invalid DeepSeek Harness question")
			}
			seen[q.ID] = true
		}
		answers := make([]map[string]any, 0, len(request.Questions))
		for i, q := range request.Questions {
			answer, err := q.ask(ctx, t.sink, fmt.Sprintf("dsh:%s:%d", request.RequestID, i))
			if err != nil {
				return rpc.reply(frame.ID, map[string]bool{"cancelled": true})
			}
			answers = append(answers, answer)
		}
		return rpc.reply(frame.ID, map[string]any{"answers": answers})
	default:
		return rpc.reject(frame.ID)
	}
}

func (q dshQuestion) ask(ctx context.Context, sink Sink, id string) (map[string]any, error) {
	title := q.Header
	if title == "" {
		title = q.Question
	}
	prompt := q.Question
	if q.Detail != "" {
		prompt += "\n" + q.Detail
	}
	property := map[string]any{"type": "string", "minLength": 1, "maxLength": 16000, "title": q.Question}
	if len(q.Options) > 0 {
		choices := make([]any, 0, len(q.Options))
		for _, option := range q.Options {
			choices = append(choices, map[string]any{"const": option.Label, "title": option.Label, "description": option.Description})
		}
		property["oneOf"] = choices
		if q.MultiSelect {
			property = map[string]any{"type": "array", "title": q.Question, "minItems": 1, "uniqueItems": true,
				"items": map[string]any{"type": "string", "oneOf": choices}}
		}
	}
	answer, err := askCodexObject(ctx, sink, Question{Prompt: prompt, InputID: id, Schema: inputSchema(title, property)})
	if err != nil {
		return nil, err
	}
	result := map[string]any{"id": q.ID, "selected": []string{}}
	switch value := answer["answer"].(type) {
	case string:
		if len(q.Options) == 0 {
			result["custom"] = value
		} else {
			result["selected"] = []string{value}
		}
	case []any:
		result["selected"] = value
	}
	return result, nil
}
