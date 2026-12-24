package backend

import (
	"encoding/json"
	"testing"
)

type progressCapture struct {
	captureSink
	events []Progress
}

func (s *progressCapture) Progress(event Progress) error {
	s.events = append(s.events, event)
	return nil
}
func TestCodexNativeProgressMapping(t *testing.T) {
	sink := &progressCapture{}
	collector := &codexProgress{}
	frames := []struct{ method, body string }{
		{"item/started", `{"item":{"id":"r","type":"reasoning"}}`},
		{"item/reasoning/summaryTextDelta", `{"itemId":"r","delta":"Reviewing"}`},
		{"item/completed", `{"item":{"id":"r","type":"reasoning","summary":["Reviewing code"]}}`},
		{"item/started", `{"item":{"id":"c","type":"commandExecution","command":"pwd","cwd":"/project"}}`},
		{"item/commandExecution/outputDelta", `{"itemId":"c","delta":"/project"}`},
		{"item/completed", `{"item":{"id":"c","type":"commandExecution","command":"pwd","aggregatedOutput":"/project","exitCode":1,"status":"completed"}}`},
	}
	for _, frame := range frames {
		handled, err := collector.handle(frame.method, json.RawMessage(frame.body), sink)
		if err != nil || !handled {
			t.Fatal(frame.method, err)
		}
	}
	if len(sink.events) != 7 || sink.events[2].Text != " code" || sink.events[4].Name != "execute" || !sink.events[6].Failed {
		t.Fatalf("lost native progress: %+v", sink.events)
	}
}
func TestOpenCodeNativeProgressMapping(t *testing.T) {
	sink := &progressCapture{}
	collector := &ocProgress{}
	frames := []string{
		`{"type":"session.reasoning.started","data":{"assistantMessageID":"a","ordinal":0}}`,
		`{"type":"session.reasoning.delta","data":{"assistantMessageID":"a","ordinal":0,"delta":"Plan"}}`,
		`{"type":"session.reasoning.ended","data":{"assistantMessageID":"a","ordinal":0,"text":"Plan done"}}`,
		`{"type":"session.tool.input.started","data":{"id":"c","name":"bash"}}`,
		`{"type":"session.tool.called","data":{"id":"c","input":{"command":"pwd"}}}`,
		`{"type":"session.tool.progress","data":{"id":"c","metadata":{"output":"a"}}}`,
		`{"type":"session.tool.progress","data":{"id":"c","metadata":{"output":"ab"}}}`,
		`{"type":"session.tool.success","data":{"id":"c","content":[{"type":"text","text":"abc"}]}}`,
	}
	for _, raw := range frames {
		var event ocEvent
		_ = json.Unmarshal([]byte(raw), &event)
		handled, err := collector.handle(event, sink)
		if err != nil || !handled {
			t.Fatal(event.Type, err)
		}
	}
	if len(sink.events) != 8 || sink.events[4].Name != "execute" || sink.events[6].Output != "b" || sink.events[7].Output != "abc" {
		t.Fatalf("lost native progress: %+v", sink.events)
	}
}
