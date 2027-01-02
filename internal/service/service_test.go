package service

import (
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/cuebo/cuebo-server/internal/config"
	"github.com/cuebo/cuebo-server/internal/host"
)

func fakeCommand(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "codex")
	if err := os.WriteFile(path, []byte("#!/bin/sh\nexit 0\n"), 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
	return path
}
func TestConfigureCreatesPrivateManagedConfiguration(t *testing.T) {
	command := fakeCommand(t)
	root := t.TempDir()
	workspace := t.TempDir()
	if err := Configure(root, "codex", workspace, 7340); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(filepath.Join(root, "config.json"))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Agents[0].Command != command || cfg.Agents[0].Workspace != workspace {
		t.Fatal(cfg)
	}
	st, _ := os.Stat(filepath.Join(root, "config.json"))
	if st.Mode().Perm() != 0600 {
		t.Fatal("configuration is not private")
	}
	if err = Configure(root, "invalid", workspace, 7340); err == nil {
		t.Fatal("unsupported backend was accepted")
	}
}

func TestConfigureNativeHarnessesOnOneHost(t *testing.T) {
	root, workspace, bin := t.TempDir(), t.TempDir(), t.TempDir()
	t.Setenv("PATH", bin)
	for _, name := range []string{"claude", "dsh"} {
		if err := os.WriteFile(filepath.Join(bin, name), []byte("#!/bin/sh\nexit 0\n"), 0755); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range []string{"claude", "dsh", "deepseek", "claude"} {
		if err := Configure(root, name, workspace, 7340); err != nil {
			t.Fatal(err)
		}
	}
	cfg, err := config.Load(filepath.Join(root, "config.json"))
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.Agents) != 3 {
		t.Fatal(cfg.Agents)
	}
	want := map[string]string{"claude": "claude", "dsh": "dsh", "deepseek": "dsh"}
	for _, agent := range cfg.Agents {
		if agent.Backend != agent.ID || agent.Command != filepath.Join(bin, want[agent.ID]) || agent.Workspace != workspace {
			t.Fatal(agent)
		}
	}
}

func TestServiceBindSurvivesReconfigure(t *testing.T) {
	fakeCommand(t)
	root, workspace := t.TempDir(), t.TempDir()
	args := []string{"configure", "--root", root, "--backend", "codex", "--workspace", workspace, "--port", "7340"}
	check := func(want string, flags ...string) {
		t.Helper()
		if err := Run(append(args, flags...), io.Discard); err != nil {
			t.Fatal(err)
		}
		cfg, err := config.Load(filepath.Join(root, "config.json"))
		if err != nil || cfg.Listen != want {
			t.Fatalf("listen = %q, want %q, err = %v", cfg.Listen, want, err)
		}
	}
	check("127.0.0.1:7340")
	check("0.0.0.0:7340", "--bind", "0.0.0.0")
	check("0.0.0.0:7340")
	if err := Configure(root, "codex", workspace, 7341); err == nil {
		t.Fatal("accepted a conflicting port")
	}
	check("[::]:7340", "--bind", "::")
	check("127.0.0.1:7340", "--bind", "127.0.0.1")
}

func TestConfigurePreservesProcessIdentityChecksWithActiveCount(t *testing.T) {
	command := fakeCommand(t)
	root := t.TempDir()
	workspace := t.TempDir()
	data := filepath.Join(root, "data")
	_ = os.MkdirAll(data, 0700)
	_ = os.WriteFile(filepath.Join(data, "token"), []byte("private-token"), 0600)
	_ = os.WriteFile(filepath.Join(data, "host-id"), []byte("host-id"), 0600)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer private-token" {
			w.WriteHeader(401)
			return
		}
		_ = json.NewEncoder(w).Encode(Status{HostID: "host-id", Version: host.Version, PID: os.Getpid(), Active: 1})
	}))
	defer server.Close()
	address := strings.TrimPrefix(server.URL, "http://")
	_, portString, _ := net.SplitHostPort(address)
	port, _ := strconv.Atoi(portString)
	cfg := config.Config{Listen: address, DataDir: data, Agents: []config.Agent{{ID: "codex", Backend: "codex", Command: command, Workspace: workspace, ApprovalPolicy: "on-request"}}}
	path := filepath.Join(root, "config.json")
	if err := writeJSON(path, cfg); err != nil {
		t.Fatal(err)
	}
	if err := writeJSON(filepath.Join(root, "service.json"), State{Binary: command, Mode: "detached"}); err != nil {
		t.Fatal(err)
	}
	if _, err := Install(root); err == nil || !strings.Contains(err.Error(), "invalid server process") {
		t.Fatalf("installer must reach process identity validation even when active count is nonzero: %v", err)
	}
	before, _ := os.ReadFile(path)
	if err := configure(root, "codex", workspace, port, "0.0.0.0"); err == nil || !strings.Contains(err.Error(), "invalid server process") {
		t.Fatalf("a bind-only change must stop the previous listener: %v", err)
	}
	if err := Configure(root, "codex", t.TempDir(), port); err == nil || !strings.Contains(err.Error(), "invalid server process") {
		t.Fatalf("expected process identity rejection, not an active-work guard: %v", err)
	}
	after, _ := os.ReadFile(path)
	if string(before) != string(after) {
		t.Fatal("configuration changed despite invalid server PID")
	}
}

func TestConnectionDoesNotExposeTokenByDefault(t *testing.T) {
	command := fakeCommand(t)
	root := t.TempDir()
	data := filepath.Join(root, "data")
	_ = os.MkdirAll(data, 0700)
	_ = os.WriteFile(filepath.Join(data, "token"), []byte("private-token"), 0600)
	_ = os.WriteFile(filepath.Join(data, "host-id"), []byte("host-id"), 0600)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(Status{HostID: "host-id", Version: host.Version, PID: os.Getpid()})
	}))
	defer server.Close()
	cfg := config.Config{Listen: strings.TrimPrefix(server.URL, "http://"), DataDir: data, Agents: []config.Agent{{ID: "codex", Backend: "codex", Command: command, Workspace: t.TempDir(), ApprovalPolicy: "on-request"}}}
	_ = writeJSON(filepath.Join(root, "config.json"), cfg)
	c, err := Connect(root, "codex", false)
	if err != nil {
		t.Fatal(err)
	}
	if c.Token != "" {
		t.Fatal("connection leaked token")
	}
	c, err = Connect(root, "codex", true)
	if err != nil || c.Token != "private-token" {
		t.Fatal("private setup could not read token", err)
	}
	_, port, _ := net.SplitHostPort(cfg.Listen)
	cfg.Listen = net.JoinHostPort("0.0.0.0", port)
	if err := writeJSON(filepath.Join(root, "config.json"), cfg); err != nil {
		t.Fatal(err)
	}
	c, err = Connect(root, "codex", false)
	if err != nil || !c.Running || c.CardURL != server.URL+"/agents/codex/.well-known/agent-card.json" || c.Token != "" {
		t.Fatalf("wildcard connection must advertise a local URL without credentials: %q, %v", c.CardURL, err)
	}
}

func TestConfigureUpgradePreservesNativeSettings(t *testing.T) {
	command := fakeCommand(t)
	root := t.TempDir()
	workspace := t.TempDir()
	cfg := config.Config{Listen: "127.0.0.1:7340", DataDir: filepath.Join(root, "data"), Agents: []config.Agent{{ID: "codex", Backend: "codex", Command: command, Workspace: workspace, Model: "chosen-native-model", ApprovalPolicy: "untrusted"}}}
	if err := writeJSON(filepath.Join(root, "config.json"), cfg); err != nil {
		t.Fatal(err)
	}
	if err := Configure(root, "codex", workspace, 7340); err != nil {
		t.Fatal(err)
	}
	saved, err := config.Load(filepath.Join(root, "config.json"))
	if err != nil {
		t.Fatal(err)
	}
	if saved.Agents[0].Model != "chosen-native-model" || saved.Agents[0].ApprovalPolicy != "untrusted" {
		t.Fatalf("upgrade changed native settings: %+v", saved.Agents[0])
	}
}

func TestInstallWaitsForManagedServiceInsteadOfSpawningDetachedCopy(t *testing.T) {
	fake := t.TempDir()
	if err := os.WriteFile(filepath.Join(fake, "codex"), []byte("#!/bin/sh\nexit 0\n"), 0755); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(t.TempDir(), "bootstrapped")
	manager, mode, start := "launchctl", "launchd", "bootstrap"
	switch runtime.GOOS {
	case "linux":
		manager, mode, start = "systemctl", "systemd-user", "--user enable --now cuebo-server.service"
	case "darwin":
	default:
		t.Skip("no supported user service manager")
	}
	logPath := filepath.Join(t.TempDir(), "manager.log")
	script := fmt.Sprintf(`#!/bin/sh
echo "$@" >> %q
case "$*" in
  %q*) touch %q ;;
esac
`, logPath, start, marker)
	if err := os.WriteFile(filepath.Join(fake, manager), []byte(script), 0755); err != nil {
		t.Fatal(err)
	}
	home := t.TempDir()
	root := t.TempDir()
	workspace := t.TempDir()
	probe, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := probe.Addr().(*net.TCPAddr).Port
	_ = probe.Close()
	t.Setenv("HOME", home)
	t.Setenv("PATH", fake+":"+os.Getenv("PATH"))
	if err = Configure(root, "codex", workspace, port); err != nil {
		t.Fatal(err)
	}
	data := filepath.Join(root, "data")
	_ = os.MkdirAll(data, 0700)
	_ = os.WriteFile(filepath.Join(data, "token"), []byte("private-token"), 0600)
	_ = os.WriteFile(filepath.Join(data, "host-id"), []byte("host-id"), 0600)

	// Simulate the service manager starting its own instance after the install command.
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/status", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(Status{HostID: "host-id", Version: host.Version, PID: 424242, Running: true, Mode: mode})
	})
	srv := &http.Server{Handler: mux}
	defer srv.Close()
	done := make(chan struct{})
	defer close(done)
	go func() {
		for {
			select {
			case <-done:
				return
			case <-time.After(10 * time.Millisecond):
			}
			if _, statErr := os.Stat(marker); statErr == nil {
				break
			}
		}
		time.Sleep(300 * time.Millisecond)
		ln, listenErr := net.Listen("tcp", "127.0.0.1:"+strconv.Itoa(port))
		if listenErr != nil {
			return
		}
		_ = srv.Serve(ln)
	}()
	oldTimeout := serviceReadyTimeout
	serviceReadyTimeout = 3 * time.Second
	t.Cleanup(func() { serviceReadyTimeout = oldTimeout })

	status, err := Install(root)
	if err != nil {
		t.Fatalf("install failed: %v", err)
	}
	if !status.Running || status.Mode != mode || status.Version != host.Version {
		t.Fatalf("unexpected status: %+v", status)
	}
	if _, statErr := os.Stat(filepath.Join(root, "service.log")); !os.IsNotExist(statErr) {
		t.Fatal("installer spawned a detached copy while the service manager was launching the server")
	}
	called, _ := os.ReadFile(logPath)
	if !strings.Contains(string(called), start) {
		t.Fatalf("%s was not asked to start the service: %s", manager, called)
	}
}
