package backend

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

type claudeControlRequest struct {
	Subtype   string          `json:"subtype"`
	ToolName  string          `json:"tool_name"`
	ToolUseID string          `json:"tool_use_id"`
	Input     json.RawMessage `json:"input"`
}

func (p *claudeProcess) answer(ctx context.Context, frame claudeFrame, sink Sink, policy string) error {
	req := frame.Request
	if frame.RequestID == "" || req.Subtype != "can_use_tool" || req.ToolName == "" {
		return errors.New("unsupported Claude Code control request")
	}
	reply := map[string]any{"behavior": "deny", "message": "Permission denied"}
	if req.ToolUseID != "" {
		reply["toolUseID"] = req.ToolUseID
	}
	input := req.Input
	allow := false
	switch {
	case req.ToolName == "AskUserQuestion":
		answer, err := claudeAnswers(ctx, req, sink)
		if err != nil {
			return err
		}
		input = answer
		allow = true
	case p.configPath != "" && strings.HasPrefix(req.ToolName, "mcp__cuebo_app__"):
		// The scoped broker performs its own user authorization.
		allow = true
	case policy != "never":
		answer, err := sink.Ask(ctx, Question{Prompt: fmt.Sprintf("Claude Code requests %s\n%s", req.ToolName, input), Approval: true})
		if err != nil {
			return err
		}
		allow = answer == "approve" || answer == "approve-session"
	}
	if allow {
		reply["behavior"] = "allow"
		reply["updatedInput"] = input
		delete(reply, "message")
	}
	return p.send(map[string]any{"type": "control_response", "response": map[string]any{
		"subtype": "success", "request_id": frame.RequestID, "response": reply,
	}})
}

func claudeAnswers(ctx context.Context, req claudeControlRequest, sink Sink) (json.RawMessage, error) {
	var input struct {
		Questions []struct {
			Question    string `json:"question"`
			Header      string `json:"header"`
			MultiSelect bool   `json:"multiSelect"`
			Options     []struct {
				Label       string `json:"label"`
				Description string `json:"description"`
			} `json:"options"`
		} `json:"questions"`
	}
	if json.Unmarshal(req.Input, &input) != nil || len(input.Questions) == 0 || len(input.Questions) > 4 {
		return nil, errors.New("invalid Claude Code questions")
	}
	answers := map[string]string{}
	for index, q := range input.Questions {
		if q.Question == "" || answers[q.Question] != "" {
			return nil, errors.New("invalid Claude Code question")
		}
		property := map[string]any{"type": "string", "title": q.Question, "minLength": 1}
		if len(q.Options) > 0 {
			choices := make([]any, 0, len(q.Options))
			for _, o := range q.Options {
				choices = append(choices, map[string]any{"const": o.Label, "title": o.Label, "description": o.Description})
			}
			property["oneOf"] = choices
			if q.MultiSelect {
				property = map[string]any{"type": "array", "title": q.Question, "items": property, "minItems": 1, "uniqueItems": true}
			}
		}
		value, err := askCodexObject(ctx, sink, Question{Prompt: q.Question, InputID: fmt.Sprintf("claude:%s:%d", req.ToolUseID, index), Schema: inputSchema(q.Header, property)})
		if err != nil {
			return nil, err
		}
		if q.MultiSelect && len(q.Options) > 0 {
			var choices []string
			for _, choice := range value["answer"].([]any) {
				choices = append(choices, choice.(string))
			}
			answers[q.Question] = strings.Join(choices, ", ")
		} else {
			answers[q.Question] = value["answer"].(string)
		}
	}
	var updated map[string]any
	if err := json.Unmarshal(req.Input, &updated); err != nil {
		return nil, err
	}
	updated["answers"] = answers
	return json.Marshal(updated)
}
