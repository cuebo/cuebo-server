package host

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

type exampleModule struct{}

func (exampleModule) Capability() Capability {
	return Capability{ID: "example", Version: "1", Endpoints: []string{"/v1/example"}}
}
func (exampleModule) Routes() []Route {
	return []Route{{Pattern: "GET /v1/example", Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(204) })}}
}
func (exampleModule) Close(context.Context) error { return nil }

func TestIndependentModuleSharesAuthenticationAndIdentity(t *testing.T) {
	dir := t.TempDir()
	h, err := New(dir, exampleModule{})
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(h)
	defer server.Close()
	token, err := os.ReadFile(filepath.Join(dir, "token"))
	if err != nil {
		t.Fatal(err)
	}
	response, err := http.Get(server.URL + "/v1/example")
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	if response.StatusCode != 401 {
		t.Fatal(response.StatusCode)
	}
	request, _ := http.NewRequest("GET", server.URL+"/v1/capabilities", nil)
	request.Header.Set("Authorization", "Bearer "+strings.TrimSpace(string(token)))
	response, err = http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	var body struct {
		HostID  string       `json:"hostId"`
		Modules []Capability `json:"modules"`
	}
	if err = json.NewDecoder(response.Body).Decode(&body); err != nil {
		t.Fatal(err)
	}
	if body.HostID == "" || len(body.Modules) != 1 || body.Modules[0].ID != "example" {
		t.Fatal(body)
	}
	if _, err = New(dir, exampleModule{}); err != nil {
		t.Fatal(err)
	}
	sameToken, _ := os.ReadFile(filepath.Join(dir, "token"))
	sameID, _ := os.ReadFile(filepath.Join(dir, "host-id"))
	if string(sameToken) != string(token) || strings.TrimSpace(string(sameID)) != body.HostID {
		t.Fatal("restart changed host identity or credentials")
	}
	request, _ = http.NewRequest("GET", server.URL+"/v1/example", nil)
	request.Header.Set("Authorization", "Bearer "+strings.TrimSpace(string(token)))
	response, err = http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	if response.StatusCode != 204 {
		t.Fatal(response.StatusCode)
	}
}

func TestDataDirectoryHasOneOwner(t *testing.T) {
	dir := t.TempDir()
	release, err := Lock(dir)
	if err != nil {
		t.Fatal(err)
	}
	if second, err := Lock(dir); err == nil {
		second()
		t.Fatal("second server acquired an owned directory")
	}
	release()
	release, err = Lock(dir)
	if err != nil {
		t.Fatal(err)
	}
	release()
}
