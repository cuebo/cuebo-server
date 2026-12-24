package agents

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"reflect"
	"testing"

	"github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/cuebo/cuebo-server/internal/agents/backend"
	"github.com/cuebo/cuebo-server/internal/config"
)

func TestMain(m *testing.M) {
	if os.Getenv("CUEBO_CODEX_INPUT_PEER") == "1" {
		codexInputPeer()
		os.Exit(0)
	}
	os.Exit(m.Run())
}

// A real child process exchanges Codex JSON-RPC with the production backend.
func codexInputPeer() {
	send := func(v any) { _ = json.NewEncoder(os.Stdout).Encode(v) }
	completed := func(status string) {
		send(map[string]any{"method": "turn/completed", "params": map[string]any{"threadId": "thread", "turn": map[string]string{"id": "turn", "status": status}}})
	}
	scan := bufio.NewScanner(os.Stdin)
	for scan.Scan() {
		var f struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Result json.RawMessage `json:"result"`
		}
		if json.Unmarshal(scan.Bytes(), &f) != nil {
			os.Exit(2)
		}
		switch f.Method {
		case "initialize":
			send(map[string]any{"id": f.ID, "result": map[string]any{}})
		case "thread/start", "thread/resume":
			send(map[string]any{"id": f.ID, "result": map[string]any{"thread": map[string]string{"id": "thread"}}})
		case "turn/start":
			send(map[string]any{"id": f.ID, "result": map[string]any{"turn": map[string]string{"id": "turn"}}})
			var params map[string]any
			_ = json.Unmarshal([]byte(os.Getenv("CUEBO_NATIVE_INPUT_PARAMS")), &params)
			params["threadId"] = "thread"
			params["turnId"] = "turn"
			send(map[string]any{"id": "input-1", "method": os.Getenv("CUEBO_NATIVE_INPUT_METHOD"), "params": params})
		case "turn/interrupt":
			send(map[string]any{"id": f.ID, "result": map[string]any{}})
			completed("interrupted")
		case "":
			if string(f.ID) != `"input-1"` {
				continue
			}
			var actual, expected any
			_ = json.Unmarshal(f.Result, &actual)
			_ = json.Unmarshal([]byte(os.Getenv("CUEBO_NATIVE_INPUT_EXPECTED")), &expected)
			if !reflect.DeepEqual(actual, expected) {
				completed("failed")
				continue
			}
			send(map[string]any{"method": "item/agentMessage/delta", "params": map[string]string{"threadId": "thread", "turnId": "turn", "delta": "INPUT_OK"}})
			completed("completed")
		}
	}
}

func TestCodexQuestionsThroughA2A(t *testing.T) {
	for _, protocol := range []a2a.TransportProtocol{a2a.TransportProtocolJSONRPC, a2a.TransportProtocolHTTPJSON} {
		for _, scenario := range []string{"questions", "form", "decline", "cancel", "url"} {
			t.Run(fmt.Sprint(protocol, "/", scenario), func(t *testing.T) {
				params := `{"questions":[{"id":"plan","header":"Plan","question":"Choose a plan","isOther":true,"options":[{"label":"Safe","description":"Preserve data"},{"label":"Fast","description":"Finish quickly"}]},{"id":"name","header":"Name","question":"Project name"}]}`
				method := "item/tool/requestUserInput"
				expected := `{"answers":{"plan":{"answers":["Custom plan"]},"name":{"answers":["Project X"]}}}`
				steps := []map[string]any{{"answer": "__cuebo_other__"}, {"answer": "Custom plan"}, {"answer": "Project X"}}
				if scenario != "questions" {
					method = "mcpServer/elicitation/request"
					params = `{"mode":"form","serverName":"fixture","message":"Choose settings","requestedSchema":{"type":"object","properties":{"plan":{"type":"string","enum":["safe","fast"]},"confirmed":{"type":"boolean"}},"required":["plan","confirmed"],"additionalProperties":false}}`
					switch scenario {
					case "form":
						steps = []map[string]any{{"answer": "accept"}, {"plan": "invalid", "confirmed": true}, {"plan": "fast", "confirmed": true}}
						expected = `{"action":"accept","content":{"plan":"fast","confirmed":true}}`
					case "decline", "cancel":
						steps = []map[string]any{{"answer": scenario}}
						expected = fmt.Sprintf(`{"action":%q,"content":null}`, scenario)
					case "url":
						params = `{"mode":"url","serverName":"fixture","message":"Sign in","url":"https://example.com/auth","elicitationId":"flow"}`
						steps = []map[string]any{{"answer": "accept"}}
						expected = `{"action":"accept","content":null}`
					}
				}
				t.Setenv("CUEBO_CODEX_INPUT_PEER", "1")
				t.Setenv("CUEBO_NATIVE_INPUT_PARAMS", params)
				t.Setenv("CUEBO_NATIVE_INPUT_METHOD", method)
				t.Setenv("CUEBO_NATIVE_INPUT_EXPECTED", expected)
				b := &backend.Codex{Config: config.Agent{Command: os.Args[0], Workspace: t.TempDir()}}
				_, server, hc := newTestHost(t, b)
				client := sdkClient(t, server.URL, hc, protocol)
				msg := a2a.NewMessage(a2a.MessageRoleUser, a2a.NewTextPart("Ask me"))
				result, err := client.SendMessage(t.Context(), &a2a.SendMessageRequest{Message: msg})
				if err != nil {
					t.Fatal(err)
				}
				id := result.(*a2a.Task).ID
				for index, answer := range steps {
					task := awaitTask(t, client, id, a2a.TaskStateInputRequired)
					// Reconnect while the native request is pending; do not resend the task.
					if index == 0 {
						client.Destroy()
						client = sdkClient(t, server.URL, hc, protocol)
						task, err = client.GetTask(t.Context(), &a2a.GetTaskRequest{ID: id})
						if err != nil {
							t.Fatal(err)
						}
					}
					var inputID string
					for _, part := range task.Status.Message.Parts {
						if meta, ok := part.Metadata[structuredInputURI].(map[string]any); ok {
							inputID, _ = meta["id"].(string)
						}
					}
					if inputID == "" {
						t.Fatal("native question lost structured schema/identity")
					}
					part := a2a.NewDataPart(answer)
					part.Metadata = map[string]any{structuredInputURI: map[string]any{"type": "structured_input", "id": inputID}}
					_, err = client.SendMessage(t.Context(), &a2a.SendMessageRequest{Message: a2a.NewMessageForTask(a2a.MessageRoleUser, task, part)})
					if err != nil {
						t.Fatal(err)
					}
				}
				task := awaitTask(t, client, id, a2a.TaskStateCompleted)
				if textOf(task) != "INPUT_OK" {
					t.Fatal("native RPC did not receive exact answers")
				}
			})
		}
	}
}
