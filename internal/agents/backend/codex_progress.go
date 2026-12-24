package backend

import (
	"encoding/json"
	"fmt"
	"strings"
)

type codexProgress struct {
	reasoning map[string]string
	started   map[string]bool
}

func (p *codexProgress) handle(method string, raw json.RawMessage, sink Sink) (bool, error) {
	var data struct {
		ItemID       string          `json:"itemId"`
		Delta        string          `json:"delta"`
		SummaryIndex int             `json:"summaryIndex"`
		Item         json.RawMessage `json:"item"`
	}
	if err := json.Unmarshal(raw, &data); err != nil {
		return false, err
	}
	if p.reasoning == nil {
		p.reasoning = map[string]string{}
		p.started = map[string]bool{}
	}
	switch method {
	case "item/reasoning/summaryTextDelta":
		id := data.ItemID
		if !p.started[id] {
			if err := emitProgress(sink, Progress{Kind: "reasoning_start", ID: id}); err != nil {
				return true, err
			}
			p.started[id] = true
		}
		p.reasoning[id] += data.Delta
		return true, emitProgress(sink, Progress{Kind: "reasoning_delta", ID: id, Text: data.Delta, Append: true})
	case "item/commandExecution/outputDelta":
		return true, emitProgress(sink, Progress{Kind: "tool_output", ID: data.ItemID, Name: "execute", Output: data.Delta, Append: true})
	case "item/started", "item/completed":
		var item struct {
			ID       string   `json:"id"`
			Type     string   `json:"type"`
			Command  string   `json:"command"`
			Cwd      string   `json:"cwd"`
			Status   string   `json:"status"`
			ExitCode *int     `json:"exitCode"`
			Output   string   `json:"aggregatedOutput"`
			Summary  []string `json:"summary"`
		}
		if json.Unmarshal(data.Item, &item) != nil {
			return true, fmt.Errorf("invalid Codex progress item")
		}
		if item.Type == "agentMessage" || item.Type == "userMessage" {
			return true, nil
		}
		if item.Type == "reasoning" {
			if method == "item/started" {
				if p.started[item.ID] {
					return true, nil
				}
				p.started[item.ID] = true
				return true, emitProgress(sink, Progress{Kind: "reasoning_start", ID: item.ID})
			}
			full := strings.Join(item.Summary, "\n")
			if strings.HasPrefix(full, p.reasoning[item.ID]) && len(full) > len(p.reasoning[item.ID]) {
				if err := emitProgress(sink, Progress{Kind: "reasoning_delta", ID: item.ID, Text: strings.TrimPrefix(full, p.reasoning[item.ID]), Append: true}); err != nil {
					return true, err
				}
			}
			return true, emitProgress(sink, Progress{Kind: "reasoning_end", ID: item.ID, Output: full})
		}
		name := item.Type
		input := string(data.Item)
		if item.Type == "commandExecution" {
			name = "execute"
			body, _ := json.Marshal(map[string]string{"command": item.Command, "working_directory": item.Cwd})
			input = string(body)
		}
		if method == "item/started" {
			return true, emitProgress(sink, Progress{Kind: "tool_start", ID: item.ID, Name: name, Input: input})
		}
		output := item.Output
		if item.Type != "commandExecution" {
			output = string(data.Item)
		}
		failed := item.Status == "failed" || item.Status == "declined" || (item.ExitCode != nil && *item.ExitCode != 0)
		return true, emitProgress(sink, Progress{Kind: "tool_end", ID: item.ID, Name: name, Input: input, Output: output, Failed: failed})
	}
	return false, nil
}
