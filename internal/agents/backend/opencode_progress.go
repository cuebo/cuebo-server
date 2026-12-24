package backend

import (
	"encoding/json"
	"fmt"
	"strings"
)

type ocProgress struct {
	names     map[string]string
	outputs   map[string]string
	reasoning map[string]string
}

func (p *ocProgress) handle(event ocEvent, sink Sink) (bool, error) {
	if p.names == nil {
		p.names = map[string]string{}
		p.outputs = map[string]string{}
		p.reasoning = map[string]string{}
	}
	data := event.Data
	reasoningID := fmt.Sprintf("%s:%d", data.AssistantMessageID, data.Ordinal)
	switch event.Type {
	case "session.reasoning.started":
		return true, emitProgress(sink, Progress{Kind: "reasoning_start", ID: reasoningID})
	case "session.reasoning.delta":
		p.reasoning[reasoningID] += data.Delta
		return true, emitProgress(sink, Progress{Kind: "reasoning_delta", ID: reasoningID, Text: data.Delta, Append: true})
	case "session.reasoning.ended":
		if strings.HasPrefix(data.Text, p.reasoning[reasoningID]) && len(data.Text) > len(p.reasoning[reasoningID]) {
			if err := emitProgress(sink, Progress{Kind: "reasoning_delta", ID: reasoningID, Text: strings.TrimPrefix(data.Text, p.reasoning[reasoningID]), Append: true}); err != nil {
				return true, err
			}
		}
		return true, emitProgress(sink, Progress{Kind: "reasoning_end", ID: reasoningID, Output: data.Text})
	case "session.tool.input.started":
		p.names[data.ID] = data.Name
		return true, nil
	case "session.tool.called":
		name := p.names[data.ID]
		if name == "" {
			name = "remote_tool"
		}
		if _, ok := data.Input["command"]; ok {
			name = "execute"
		}
		raw, _ := json.Marshal(data.Input)
		p.names[data.ID] = name
		return true, emitProgress(sink, Progress{Kind: "tool_start", ID: data.ID, Name: name, Input: string(raw)})
	case "session.tool.progress":
		output := ""
		for _, key := range []string{"output", "text", "stdout", "stderr"} {
			if value, ok := data.Metadata[key].(string); ok {
				if output != "" {
					output += "\n"
				}
				output += value
			}
		}
		if output == "" || output == p.outputs[data.ID] {
			return true, nil
		}
		previous := p.outputs[data.ID]
		p.outputs[data.ID] = output
		appendText := strings.HasPrefix(output, previous)
		if appendText {
			output = strings.TrimPrefix(output, previous)
		}
		return true, emitProgress(sink, Progress{Kind: "tool_output", ID: data.ID, Name: p.names[data.ID], Output: output, Append: appendText})
	case "session.tool.success", "session.tool.failed":
		var parts []string
		for _, content := range data.Content {
			if content.Type == "text" && content.Text != "" {
				parts = append(parts, content.Text)
			}
		}
		output := strings.Join(parts, "\n")
		if output == "" {
			output = p.outputs[data.ID]
		}
		if event.Type == "session.tool.failed" && len(data.Error) > 0 {
			output += "\n" + string(data.Error)
		}
		return true, emitProgress(sink, Progress{Kind: "tool_end", ID: data.ID, Name: p.names[data.ID], Output: output, Failed: event.Type == "session.tool.failed"})
	}
	return false, nil
}
