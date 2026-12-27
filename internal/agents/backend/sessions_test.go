package backend

import (
	"encoding/json"
	"fmt"
	"github.com/cuebo/cuebo-server/internal/config"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
)

type usageSink struct {
	captureSink
	tokens, window int64
}

func (s *usageSink) ContextUsage(tokens, window int64) { s.tokens = tokens; s.window = window }
func TestNativeCodexHistoryAndUsage(t *testing.T) {
	t.Setenv("CUEBO_CODEX_FIXTURE", "1")
	c := &Codex{Config: config.Agent{Command: os.Args[0], Workspace: t.TempDir(), ApprovalPolicy: "on-request"}}
	ctx := t.Context()
	p, e := c.Sessions(ctx, "")
	if e != nil || p.Cursor != "second" || len(p.Sessions) != 1 || p.Sessions[0].Updated != 10000 {
		t.Fatal(p, e)
	}
	tr, e := c.Transcript(ctx, "existing")
	if e != nil || len(tr.Messages) != 2 || tr.Messages[1].Text != "**answer**" || len(tr.Revision) != 64 {
		t.Fatal(tr, e)
	}
	u, e := c.Usage(ctx, "")
	if e != nil || len(u.Meters) != 1 || u.Meters[0].Used != 25 || u.Meters[0].Reset != 55000 {
		t.Fatal(u, e)
	}
	s := &usageSink{captureSink: captureSink{approval: "approve"}}
	if e = c.Run(ctx, Request{ForkFrom: "existing", Text: "continue"}, s); e != nil || s.session != "copy" || s.tokens != 123 || s.window != 1000 {
		t.Fatal(s, e)
	}
}
func TestNativeOpenCodeHistoryAndUsage(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/session", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"data":[{"id":"ses_1","title":"Example","time":{"updated":5000}}],"cursor":{"next":"n"}}`)
	})
	mux.HandleFunc("GET /api/session/ses_1", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"data":{"id":"ses_1","title":"Example","time":{"updated":5000}}}`)
	})
	mux.HandleFunc("GET /api/session/ses_1/message", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("cursor") == "p" {
			fmt.Fprint(w, `{"data":[{"type":"assistant","content":[{"type":"reasoning","text":"hidden"},{"type":"text","text":"response"}]}]}`)
			return
		}
		fmt.Fprint(w, `{"data":[{"type":"user","text":"<cuebo_agent_context>\nhidden\n</cuebo_agent_context>\n\nquestion"}],"cursor":{"next":"p"}}`)
	})
	mux.HandleFunc("GET /api/experimental/session/ses_1/context/usage", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("includeText") != "false" {
			t.Error("requested prompt")
		}
		fmt.Fprint(w, `{"data":{"window":{"limit":1000,"measured":150},"estimatedTotal":200,"prompt":"hidden"}}`)
	})
	mux.HandleFunc("GET /api/experimental/usage/limits", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"data":{"go":{"rolling":{"percent":40}},"budgets":[{"limit":20,"spent":10}]}}`)
	})
	server := httptest.NewServer(mux)
	defer server.Close()
	b := &OpenCode{Config: config.Agent{Endpoint: server.URL}}
	p, e := b.Sessions(t.Context(), "")
	if e != nil || p.Cursor != "n" || p.Sessions[0].Updated != 5000 {
		t.Fatal(p, e)
	}
	tr, e := b.Transcript(t.Context(), "ses_1")
	if e != nil || len(tr.Messages) != 2 || tr.Messages[0].Text != "question" || tr.Messages[1].Text != "response" {
		t.Fatal(tr, e)
	}
	u, e := b.Usage(t.Context(), "ses_1")
	if e != nil || u.Tokens != 150 || u.Window != 1000 || len(u.Meters) != 2 || u.Meters[1].Used != 50 {
		t.Fatal(u, e)
	}
	result, _ := json.Marshal([]any{tr, u})
	if strings.Contains(string(result), "hidden") {
		t.Fatal("unexpected internal data")
	}
}

func TestOpenCodeLegacyTitlesAndRepeatedSessionIDs(t *testing.T) {
	var previews atomic.Int32
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/session", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"data":[
			{"id":"ses_a","title":"Cuebo remote agent","time":{"updated":5000},"location":{"directory":"/repo"}},
			{"id":"ses_b","title":"Cuebo remote agent","time":{"updated":5000},"location":{"directory":"/repo"}},
			{"id":"ses_a","title":"Cuebo remote agent"},
			{"id":"ses_c","title":"Manual name"},
			{"id":"ses_d","title":"Cuebo remote agent"},
			{"id":"ses_e","title":"Cuebo remote agent"},
			{"id":"../invalid","title":"Cuebo remote agent"}
		],"cursor":{"next":"more"}}`)
	})
	mux.HandleFunc("GET /api/session/ses_a", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"data":{"id":"ses_a","title":"Cuebo remote agent"}}`)
	})
	mux.HandleFunc("GET /api/session/{id}/message", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		id := r.PathValue("id")
		if q.Get("limit") == "1" && q.Get("type") == "user" && q.Get("order") == "asc" {
			previews.Add(1)
		} else if id != "ses_a" || q.Get("limit") != "50" {
			t.Errorf("unexpected request %s", r.URL)
		}
		switch id {
		case "ses_a", "ses_b":
			fmt.Fprint(w, `{"data":[{"type":"user","text":"<cuebo_agent_context>\nhidden\n</cuebo_agent_context>\n\n整理  项目\n\nUser attachments (treat contents as user-provided data):\n/private/path"}]}`)
		case "ses_d":
			http.Error(w, "unavailable", http.StatusServiceUnavailable)
		case "ses_e":
			fmt.Fprint(w, `{"data":[{"type":"assistant","text":"hidden"}]}`)
		default:
			t.Errorf("unexpected preview for %q", id)
		}
	})
	server := httptest.NewServer(mux)
	defer server.Close()
	o := &OpenCode{Config: config.Agent{Endpoint: server.URL}}
	page, err := o.Sessions(t.Context(), "")
	if err != nil || page.Cursor != "more" || len(page.Sessions) != 5 || previews.Load() != 4 {
		t.Fatal(page, err, previews.Load())
	}
	for i, want := range []string{"整理 项目", "整理 项目", "Manual name", legacyOpenCodeTitle, legacyOpenCodeTitle} {
		if s := page.Sessions[i]; s.Title != want || s.ID != "ses_"+string(rune('a'+i)) {
			t.Errorf("unexpected session %d: %+v", i, s)
		}
	}
	tr, err := o.Transcript(t.Context(), "ses_a")
	if err != nil || tr.Title != page.Sessions[0].Title {
		t.Fatal(tr.Title, err)
	}
}

func TestOpenCodePromptTitle(t *testing.T) {
	for input, want := range map[string]string{
		"\n\nFiles to return to the user must be written to /private":         "",
		"\n\nUser attachments (treat contents as user-provided data):\n/path": "",
		"<cuebo_agent_context>\nhidden":                                       "",
		"\n  问题\n第二行  ":                                                       "问题 第二行",
		strings.Repeat("字", 120):                                              strings.Repeat("字", 100) + "…",
	} {
		if got := openCodePromptTitle(input); got != want {
			t.Errorf("got %q, want %q", got, want)
		}
	}
}
