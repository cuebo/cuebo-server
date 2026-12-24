package backend

import (
	"bytes"
	"encoding/json"
	"testing"
)

type inputReplyBuffer struct{ bytes.Buffer }

func (*inputReplyBuffer) Close() error { return nil }

func TestCodexInputRejectsUnsupportedRequestsWithoutHanging(t *testing.T) {
	for _, tt := range []struct{ name, method, params string }{
		{"secret", "item/tool/requestUserInput", `{"questions":[{"id":"password","question":"Password","isSecret":true}]}`},
		{"duplicate", "item/tool/requestUserInput", `{"questions":[{"id":"x"},{"id":"x"}]}`},
		{"insecure-url", "mcpServer/elicitation/request", `{"mode":"url","url":"http://example.com"}`},
		{"password-form", "mcpServer/elicitation/request", `{"mode":"form","requestedSchema":{"type":"object","properties":{"key":{"type":"string","format":"password"}}}}`},
		{"unknown-mode", "mcpServer/elicitation/request", `{"mode":"unknown"}`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			writer := &inputReplyBuffer{}
			rpc := &rpcClient{stdin: writer}
			sink := &captureSink{}
			err := (&Codex{}).answer(t.Context(), rpc, rpcFrame{ID: json.RawMessage(`123`), Method: tt.method, Params: json.RawMessage(tt.params)}, sink)
			if err != nil {
				t.Fatal(err)
			}
			var response rpcFrame
			if json.Unmarshal(writer.Bytes(), &response) != nil || response.Error == nil || response.Error.Code != -32602 || sink.questions != 0 {
				t.Fatal("request neither rejected nor safely completed")
			}
		})
	}
}
