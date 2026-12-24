package agents

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/cuebo/cuebo-server/internal/agents/backend"
	"github.com/cuebo/cuebo-server/internal/config"
)

func TestOpenCodeFormsThroughA2A(t *testing.T) {
	for _, missEvent := range []bool{false, true} {
		t.Run(fmt.Sprint("missed-event=", missEvent), func(t *testing.T) {
			var prompts, replies, switches atomic.Int32
			submitted := make(chan struct{})
			form := map[string]any{"id": "frm_fixture", "sessionID": "ses_fixture", "title": "Choose a plan", "fields": []any{map[string]any{"key": "plan", "title": "Plan", "type": "string", "required": true, "options": []any{map[string]string{"value": "safe", "label": "Safe"}, map[string]string{"value": "fast", "label": "Fast"}}}}}
			mux := http.NewServeMux()
			mux.HandleFunc("GET /api/info", func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, `{"data":{}}`) })
			mux.HandleFunc("POST /api/session/ses_fixture/model", func(w http.ResponseWriter, r *http.Request) {
				var body struct {
					Model struct {
						Provider string `json:"providerID"`
						ID       string `json:"id"`
					} `json:"model"`
				}
				_ = json.NewDecoder(r.Body).Decode(&body)
				if body.Model.Provider != "test" || body.Model.ID != "chosen" {
					t.Error("lost chosen model")
				}
				switches.Add(1)
				w.WriteHeader(204)
			})
			mux.HandleFunc("GET /api/event", func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				fmt.Fprint(w, "data: {\"type\":\"server.connected\"}\n\n")
				w.(http.Flusher).Flush()
				if missEvent {
					return
				}
				select {
				case <-submitted:
				case <-r.Context().Done():
					return
				}
				raw, _ := json.Marshal(map[string]any{"type": "form.created", "data": map[string]any{"form": form}})
				fmt.Fprintf(w, "data: %s\n\n", raw)
				w.(http.Flusher).Flush()
				<-r.Context().Done()
			})
			mux.HandleFunc("POST /api/session/ses_fixture/prompt", func(w http.ResponseWriter, r *http.Request) {
				if prompts.Add(1) != 1 {
					t.Error("duplicate prompt")
				}
				close(submitted)
				fmt.Fprint(w, `{"data":{"id":"msg_fixture"}}`)
			})
			mux.HandleFunc("GET /api/session/ses_fixture", func(w http.ResponseWriter, r *http.Request) {
				state := map[string]any{"time": map[string]int64{"busy": time.Now().Add(-time.Second).UnixMilli(), "idle": 0}}
				if replies.Load() > 0 {
					state["outcome"] = "succeeded"
					state["time"] = map[string]int64{"busy": 0, "idle": time.Now().UnixMilli()}
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"data": state})
			})
			mux.HandleFunc("GET /api/session/ses_fixture/form", func(w http.ResponseWriter, r *http.Request) {
				forms := []any{}
				if replies.Load() == 0 {
					forms = append(forms, form)
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"data": forms})
			})
			mux.HandleFunc("GET /api/session/ses_fixture/permission", func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, `{"data":[]}`) })
			mux.HandleFunc("POST /api/session/ses_fixture/form/frm_fixture/reply", func(w http.ResponseWriter, r *http.Request) {
				var body struct {
					Answer map[string]any `json:"answer"`
				}
				_ = json.NewDecoder(r.Body).Decode(&body)
				if body.Answer["plan"] != "fast" {
					t.Error("answer lost its choice")
				}
				replies.Add(1)
				w.WriteHeader(204)
			})
			mux.HandleFunc("GET /api/session/ses_fixture/message", func(w http.ResponseWriter, r *http.Request) {
				fmt.Fprint(w, `{"data":[{"id":"assistant","type":"assistant","content":[{"type":"text","text":"FORM_OK"}]},{"id":"msg_fixture","type":"user"}],"cursor":{"next":null}}`)
			})
			native := httptest.NewServer(mux)
			defer native.Close()
			b := &backend.OpenCode{Config: config.Agent{Endpoint: native.URL, Workspace: t.TempDir()}}
			service, server, hc := newTestHost(t, b)
			// Resume a known native session, proving model switching preserves it.
			if err := service.store.SaveSession("test", "context", "ses_fixture"); err != nil {
				t.Fatal(err)
			}
			client := sdkClient(t, server.URL, hc, a2a.TransportProtocolJSONRPC)
			msg := a2a.NewMessage(a2a.MessageRoleUser, a2a.NewTextPart("Ask me to choose"))
			msg.ContextID = "context"
			msg.Metadata = map[string]any{modelSelectionURI: map[string]any{"model": "test/chosen"}}
			result, err := client.SendMessage(t.Context(), &a2a.SendMessageRequest{Message: msg})
			if err != nil {
				t.Fatal(err)
			}
			task := result.(*a2a.Task)
			deadline := time.Now().Add(7 * time.Second)
			for task.Status.State != a2a.TaskStateInputRequired && !task.Status.State.Terminal() && time.Now().Before(deadline) {
				time.Sleep(10 * time.Millisecond)
				task, err = client.GetTask(t.Context(), &a2a.GetTaskRequest{ID: task.ID})
				if err != nil {
					t.Fatal(err)
				}
			}
			if task.Status.State != a2a.TaskStateInputRequired {
				t.Fatalf("form did not raise input-required: %+v", task.Status)
			}
			var schemaPart *a2a.Part
			for _, part := range task.Status.Message.Parts {
				if part.Data() != nil {
					schemaPart = part
				}
			}
			if schemaPart == nil {
				t.Fatal("missing structured form schema")
			}
			meta := schemaPart.Metadata[structuredInputURI].(map[string]any)
			if meta["id"] != "frm_fixture" {
				t.Fatal("form identity lost")
			}
			answer := a2a.NewDataPart(map[string]any{"plan": "fast"})
			answer.Metadata = map[string]any{structuredInputURI: map[string]any{"type": "structured_input", "id": "frm_fixture"}}
			reply := a2a.NewMessageForTask(a2a.MessageRoleUser, task, answer)
			_, err = client.SendMessage(t.Context(), &a2a.SendMessageRequest{Message: reply})
			if err != nil {
				t.Fatal(err)
			}
			for !task.Status.State.Terminal() && time.Now().Before(deadline) {
				time.Sleep(10 * time.Millisecond)
				task, err = client.GetTask(t.Context(), &a2a.GetTaskRequest{ID: task.ID})
				if err != nil {
					t.Fatal(err)
				}
			}
			if task.Status.State != a2a.TaskStateCompleted || replies.Load() != 1 || prompts.Load() != 1 || switches.Load() != 1 {
				t.Fatalf("incomplete form/model roundtrip: %+v replies=%d prompts=%d models=%d", task.Status, replies.Load(), prompts.Load(), switches.Load())
			}
		})
	}
}
