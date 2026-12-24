package agents

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/cuebo/cuebo-server/internal/agents/backend"
)

func TestStandardFileRoundTripAndModelMetadata(t *testing.T) {
	for _, binding := range []a2a.TransportProtocol{a2a.TransportProtocolJSONRPC, a2a.TransportProtocolHTTPJSON} {
		t.Run(string(binding), func(t *testing.T) {
			payload := bytes.Repeat([]byte("pdf-data"), 180000) // exceeds the previous 1 MiB HTTP limit
			workspace := t.TempDir()
			service, host, client := newTestHost(t, testBackend{fn: func(ctx context.Context, req backend.Request, sink backend.Sink) error {
				if req.Model != "provider/chosen-model" || len(req.Files) != 2 {
					t.Errorf("lost model/files: %q/%d", req.Model, len(req.Files))
				}
				for i, file := range req.Files {
					data, err := os.ReadFile(file.Path)
					if err != nil {
						return err
					}
					expected := payload
					if i == 1 {
						expected = []byte("png")
					}
					if !bytes.Equal(data, expected) {
						t.Error("attachment bytes changed")
					}
					if !strings.HasPrefix(file.Path, workspace+string(os.PathSeparator)) {
						t.Error("attachment escaped workspace")
					}
					if info, _ := os.Stat(file.Path); info.Mode().Perm() != 0600 {
						t.Error("attachment permissions are not private")
					}
				}
				if err := os.WriteFile(filepath.Join(req.OutputDir, "result.csv"), []byte("a,b\n1,2\n"), 0600); err != nil {
					return err
				}
				if err := os.WriteFile(filepath.Join(req.OutputDir, "empty.txt"), []byte{}, 0600); err != nil {
					return err
				}
				if err := os.Symlink(filepath.Join(workspace, "unrelated.txt"), filepath.Join(req.OutputDir, "leak.txt")); err != nil {
					return err
				}
				return sink.Text("Files ready")
			}})
			service.workspace = workspace
			_ = os.WriteFile(filepath.Join(workspace, "unrelated.txt"), []byte("private"), 0600)
			c := sdkClient(t, host.URL, client, binding)
			pdf := a2a.NewRawPart(payload)
			pdf.Filename = "../../report.pdf"
			pdf.MediaType = "application/pdf"
			image := a2a.NewRawPart([]byte("png"))
			image.Filename = "photo.png"
			image.MediaType = "image/png"
			message := a2a.NewMessage(a2a.MessageRoleUser, a2a.NewTextPart("Analyze attachments and return files"), pdf, image)
			message.Metadata = map[string]any{modelSelectionURI: map[string]any{"model": "provider/chosen-model"}}
			result, err := c.SendMessage(t.Context(), &a2a.SendMessageRequest{Message: message})
			if err != nil {
				t.Fatal(err)
			}
			task, ok := result.(*a2a.Task)
			if !ok {
				t.Fatalf("expected task: %T", result)
			}
			deadline := time.Now().Add(5 * time.Second)
			for !task.Status.State.Terminal() && time.Now().Before(deadline) {
				time.Sleep(10 * time.Millisecond)
				task, err = c.GetTask(t.Context(), &a2a.GetTaskRequest{ID: task.ID})
				if err != nil {
					t.Fatal(err)
				}
			}
			if task.Status.State != a2a.TaskStateCompleted {
				t.Fatalf("task failed: %+v", task.Status)
			}
			found := map[string][]byte{}
			for _, artifact := range task.Artifacts {
				for _, part := range artifact.Parts {
					if _, ok := part.Content.(a2a.Raw); ok {
						found[part.Filename] = part.Raw()
					}
				}
			}
			if string(found["result.csv"]) != "a,b\n1,2\n" || len(found) != 2 {
				t.Fatalf("wrong output files: %v", found)
			}
		})
	}
}

func TestFileInputValidation(t *testing.T) {
	cases := []struct {
		name string
		part *a2a.Part
	}{
		{"oversize", a2a.NewRawPart(make([]byte, maxInputBytes+1))},
		{"url", a2a.NewFileURLPart("http://127.0.0.1/private", "application/pdf")},
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			m := a2a.NewMessage(a2a.MessageRoleUser, tt.part)
			if _, _, err := messageInput(m); err == nil {
				t.Fatal("invalid file input was accepted")
			}
		})
	}
}
func TestFileOutputDoesNotEscapeWorkspace(t *testing.T) {
	workspace := t.TempDir()
	outside := t.TempDir()
	if err := os.Symlink(outside, filepath.Join(workspace, ".cuebo")); err != nil {
		t.Fatal(err)
	}
	service := &Service{workspace: workspace}
	var req backend.Request
	if err := service.prepareFiles(a2a.TaskID("task"), &req, nil); err == nil {
		t.Fatal("output directory escaped workspace")
	}
}
