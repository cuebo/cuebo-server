package backend

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"

	"github.com/google/jsonschema-go/jsonschema"
)

type codexInputQuestion struct {
	ID       string `json:"id"`
	Header   string `json:"header"`
	Question string `json:"question"`
	Other    bool   `json:"isOther"`
	Secret   bool   `json:"isSecret"`
	Options  []struct {
		Label       string `json:"label"`
		Description string `json:"description"`
	} `json:"options"`
}

func inputSchema(title string, property map[string]any) map[string]any {
	return map[string]any{"type": "object", "title": title, "properties": map[string]any{"answer": property}, "required": []string{"answer"}, "additionalProperties": false}
}

func nativeInputError(rpc *rpcClient, id json.RawMessage, message string) error {
	return rpc.write(map[string]any{"id": id, "error": rpcError{Code: -32602, Message: message}})
}

// Keep each native question separate so free-text and "Other" work in clients
// that support a single free-text field, while replying once to the native RPC.
func (c *Codex) answerUserInput(ctx context.Context, rpc *rpcClient, f rpcFrame, sink Sink) error {
	var p struct {
		Questions []codexInputQuestion `json:"questions"`
	}
	if json.Unmarshal(f.Params, &p) != nil || len(p.Questions) == 0 {
		return nativeInputError(rpc, f.ID, "Invalid user input questions")
	}
	seen := map[string]bool{}
	for _, q := range p.Questions {
		if q.ID == "" || seen[q.ID] || q.Secret {
			return nativeInputError(rpc, f.ID, "Question IDs must be unique and nonempty; secret input requires a secure client and is not supported")
		}
		seen[q.ID] = true
	}
	answers := map[string]any{}
	for index, q := range p.Questions {
		title := q.Header
		if title == "" {
			title = q.Question
		}
		prompt := q.Question
		choices := []any{}
		other := "__cuebo_other__"
		for {
			collision := false
			for _, o := range q.Options {
				if o.Label == other {
					collision = true
				}
			}
			if !collision {
				break
			}
			other += "_"
		}
		for _, o := range q.Options {
			choices = append(choices, map[string]any{"const": o.Label, "title": o.Label, "description": o.Description})
			if o.Description != "" {
				prompt += "\n" + o.Label + ": " + o.Description
			}
		}
		property := map[string]any{"type": "string", "title": q.Question, "minLength": 1, "maxLength": 16000}
		if len(choices) > 0 {
			if q.Other {
				choices = append(choices, map[string]any{"const": other, "title": "Other / 自定义"})
			}
			property["oneOf"] = choices
		}
		id := fmt.Sprintf("codex:%s:%d", f.ID, index)
		value, err := askCodexObject(ctx, sink, Question{Prompt: prompt, InputID: id, Schema: inputSchema(title, property)})
		if err != nil {
			return err
		}
		answer := value["answer"].(string)
		if len(choices) > 0 && q.Other && answer == other {
			value, err = askCodexObject(ctx, sink, Question{Prompt: q.Question, InputID: id + ":other", Schema: inputSchema(title, map[string]any{"type": "string", "title": q.Question, "minLength": 1, "maxLength": 16000})})
			if err != nil {
				return err
			}
			answer = value["answer"].(string)
		}
		answers[q.ID] = map[string]any{"answers": []string{answer}}
	}
	return rpc.reply(f.ID, map[string]any{"answers": answers})
}

func askCodexObject(ctx context.Context, sink Sink, question Question) (map[string]any, error) {
	raw, err := json.Marshal(question.Schema)
	if err != nil {
		return nil, err
	}
	var schema jsonschema.Schema
	if err = json.Unmarshal(raw, &schema); err != nil {
		return nil, fmt.Errorf("invalid native input schema: %w", err)
	}
	resolved, err := schema.Resolve(nil)
	if err != nil {
		return nil, fmt.Errorf("unsupported native input schema: %w", err)
	}
	prompt := question.Prompt
	for {
		answer, err := sink.Ask(ctx, question)
		if err != nil {
			return nil, err
		}
		var value map[string]any
		if json.Unmarshal([]byte(answer), &value) == nil && value != nil && resolved.Validate(value) == nil {
			return value, nil
		}
		question.Prompt = prompt + "\nThe answer does not match the requested form. Please check the fields and reply again."
	}
}

func hasSecretField(value any) bool {
	switch v := value.(type) {
	case map[string]any:
		if v["format"] == "password" || v["writeOnly"] == true {
			return true
		}
		for _, item := range v {
			if hasSecretField(item) {
				return true
			}
		}
	case []any:
		for _, item := range v {
			if hasSecretField(item) {
				return true
			}
		}
	}
	return false
}

func (c *Codex) answerElicitation(ctx context.Context, rpc *rpcClient, f rpcFrame, sink Sink) error {
	var p struct {
		Mode    string         `json:"mode"`
		Message string         `json:"message"`
		URL     string         `json:"url"`
		Schema  map[string]any `json:"requestedSchema"`
	}
	if json.Unmarshal(f.Params, &p) != nil {
		return nativeInputError(rpc, f.ID, "Invalid MCP elicitation")
	}
	if p.Mode != "form" && p.Mode != "openai/form" && p.Mode != "openaiForm" && p.Mode != "url" {
		return nativeInputError(rpc, f.ID, "Unsupported MCP elicitation mode")
	}
	if p.Mode != "url" && (p.Schema == nil || p.Schema["type"] != "object" || hasSecretField(p.Schema)) {
		return nativeInputError(rpc, f.ID, "MCP elicitation requires a non-secret object schema")
	}
	if p.Mode == "url" {
		u, err := url.Parse(p.URL)
		if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil {
			return nativeInputError(rpc, f.ID, "MCP authorization requires an HTTPS URL without embedded credentials")
		}
	} else {
		p.URL = ""
	}
	// Explicit actions let a user decline a form without filling its fields.
	choices := []any{map[string]any{"const": "accept", "title": "Continue / 继续"}, map[string]any{"const": "decline", "title": "Decline / 拒绝"}, map[string]any{"const": "cancel", "title": "Cancel request / 取消询问"}}
	id := "codex:mcp:" + string(f.ID)
	value, err := askCodexObject(ctx, sink, Question{Prompt: p.Message, InputID: id + ":action", AuthorizationURL: p.URL, Schema: inputSchema("MCP input", map[string]any{"type": "string", "oneOf": choices})})
	if err != nil {
		return err
	}
	action := value["answer"].(string)
	var content any
	if action == "accept" && p.Mode != "url" {
		content, err = askCodexObject(ctx, sink, Question{Prompt: p.Message, InputID: id + ":form", Schema: p.Schema})
		if err != nil {
			return err
		}
	}
	return rpc.reply(f.ID, map[string]any{"action": action, "content": content})
}
