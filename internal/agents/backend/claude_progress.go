package backend

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

type claudeTurn struct {
	sink        Sink
	session     string
	tools       map[string]string
	hasText     bool
	partial     string
	messageID   string
	reasoning   string
	reasoningID string
	model       string
	tokens      int64
}

func (t *claudeTurn) handle(f claudeFrame) error {
	if f.Type == "stream_event" {
		event := f.Event
		switch event.Type {
		case "message_start":
			t.messageID = event.Message.ID
			t.partial = ""
			t.reasoning = ""
			t.reasoningID = ""
		case "content_block_start":
			if event.Block.Type == "thinking" {
				t.reasoningID = fmt.Sprintf("%s:%d", t.messageID, event.Index)
				t.reasoning = ""
				return emitProgress(t.sink, Progress{Kind: "reasoning_start", ID: t.reasoningID})
			}
		case "content_block_delta":
			switch event.Delta.Type {
			case "text_delta":
				t.partial += event.Delta.Text
				t.hasText = t.hasText || event.Delta.Text != ""
				return t.sink.Text(event.Delta.Text)
			case "thinking_delta":
				if t.reasoningID != "" {
					t.reasoning += event.Delta.Thinking
					return emitProgress(t.sink, Progress{Kind: "reasoning_delta", ID: t.reasoningID, Text: event.Delta.Thinking, Append: true})
				}
			}
		case "content_block_stop":
			if t.reasoningID != "" {
				id := t.reasoningID
				t.reasoningID = ""
				return emitProgress(t.sink, Progress{Kind: "reasoning_end", ID: id, Output: t.reasoning})
			}
		}
		return nil
	}
	var blocks []claudeBlock
	if json.Unmarshal(f.Message.Content, &blocks) != nil {
		return errors.New("invalid Claude Code content")
	}
	if f.Type == "assistant" {
		u := f.Message.Usage
		if n := u.Input + u.Output + u.CacheRead + u.CacheCreation; n > 0 {
			t.tokens = n
			t.model = f.Message.Model
		}
	}
	for _, b := range blocks {
		var err error
		switch b.Type {
		case "text":
			if f.Type != "assistant" {
				continue
			}
			if strings.HasPrefix(t.partial, b.Text) {
				t.partial = strings.TrimPrefix(t.partial, b.Text)
				continue
			}
			if t.partial != "" && strings.HasPrefix(b.Text, t.partial) {
				b.Text = strings.TrimPrefix(b.Text, t.partial)
			}
			t.partial = ""
			t.hasText = t.hasText || b.Text != ""
			err = t.sink.Text(b.Text)
		case "tool_use":
			name := b.Name
			if name == "Bash" {
				name = "execute"
			}
			t.tools[b.ID] = name
			err = emitProgress(t.sink, Progress{Kind: "tool_start", ID: b.ID, Name: name, Input: string(b.Input)})
		case "tool_result":
			name, ok := t.tools[b.ToolUseID]
			if !ok {
				continue
			}
			delete(t.tools, b.ToolUseID)
			var output string
			if json.Unmarshal(b.Content, &output) != nil {
				var parts []claudeBlock
				if json.Unmarshal(b.Content, &parts) == nil {
					for _, p := range parts {
						if p.Type == "text" {
							output += p.Text
						}
					}
				}
			}
			err = emitProgress(t.sink, Progress{Kind: "tool_end", ID: b.ToolUseID, Name: name, Output: output, Failed: b.IsError})
		}
		if err != nil {
			return err
		}
	}
	return nil
}
