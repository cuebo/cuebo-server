package backend

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"

	"github.com/cuebo/cuebo-server/internal/config"
)

func TestOpenCodeModelCatalogWhitelistsFields(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/model", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"data":[{"id":"visible","providerID":"provider","name":"Visible","enabled":true,"headers":{"Authorization":"private"}},{"id":"disabled","providerID":"provider","enabled":false}]}`)
	})
	mux.HandleFunc("GET /api/model/default", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"data":{"id":"visible","providerID":"provider"}}`)
	})
	server := httptest.NewServer(mux)
	defer server.Close()
	backend := &OpenCode{Config: config.Agent{Endpoint: server.URL}}
	catalogue, err := backend.Models(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(catalogue.Models) != 1 || catalogue.DefaultModel != "provider/visible" || !catalogue.Models[0].IsDefault {
		t.Fatalf("wrong catalogue: %+v", catalogue)
	}
	data, _ := json.Marshal(catalogue)
	if string(data) == "" {
		t.Fatal("empty catalogue")
	}
}

func TestCodexModelAndImageUseNativeTurnInput(t *testing.T) {
	t.Setenv("CUEBO_CODEX_FIXTURE", "1")
	t.Setenv("CUEBO_EXPECT_MODEL", "selected-model")
	t.Setenv("CUEBO_EXPECT_IMAGE", "/workspace/photo.png")
	b := &Codex{Config: config.Agent{Command: os.Args[0], Workspace: t.TempDir(), ApprovalPolicy: "on-request"}}
	catalogue, err := b.Models(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if len(catalogue.Models) != 1 || catalogue.Models[0].ID != "fixture-model" {
		t.Fatalf("wrong native models %+v", catalogue)
	}
	sink := &captureSink{approval: "approve"}
	err = b.Run(t.Context(), Request{Text: "Use attachment", Model: "selected-model", Files: []File{{Path: "/workspace/photo.png", MediaType: "image/png"}}}, sink)
	if err != nil || sink.text != "native answer" {
		t.Fatalf("native model/image turn failed: %v %q", err, sink.text)
	}
}
