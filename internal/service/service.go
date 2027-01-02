// Package service installs and supervises the per-user server. It does not depend on A2A.
package service

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/cuebo/cuebo-server/internal/config"
	"github.com/cuebo/cuebo-server/internal/host"
)

type State struct {
	Binary string `json:"binary"`
	Mode   string `json:"mode"`
}
type Status struct {
	Running bool   `json:"running"`
	HostID  string `json:"hostId,omitempty"`
	Version string `json:"version,omitempty"`
	PID     int    `json:"pid,omitempty"`
	Active  int    `json:"activeOperations"`
	Mode    string `json:"serviceMode,omitempty"`
}
type Connection struct {
	Status
	CardURL   string `json:"cardURL"`
	Token     string `json:"token,omitempty"`
	Backend   string `json:"backend"`
	Workspace string `json:"workspace"`
}

func DefaultRoot() (string, error) {
	home, err := os.UserHomeDir()
	return filepath.Join(home, ".local", "share", "cuebo-server"), err
}
func Run(args []string, out io.Writer) error {
	if len(args) == 0 {
		return fmt.Errorf("use service configure|install|start|status|connection")
	}
	root, err := DefaultRoot()
	if err != nil {
		return err
	}
	f := flag.NewFlagSet("service "+args[0], flag.ContinueOnError)
	f.StringVar(&root, "root", root, "per-user installation directory")
	backend := f.String("backend", "codex", "codex, opencode, claude or dsh (deepseek)")
	workspace := f.String("workspace", "", "absolute workspace directory")
	port := f.Int("port", 7340, "server port")
	var bind string
	if args[0] == "configure" || args[0] == "install" {
		f.StringVar(&bind, "bind", "", "listen IP (defaults to existing setting or 127.0.0.1)")
	}
	credentials := f.Bool("credentials", false, "include the connection token (private connection setup only)")
	if err = f.Parse(args[1:]); err != nil {
		return err
	}
	root, err = filepath.Abs(root)
	if err != nil {
		return err
	}
	if args[0] != "status" {
		unlock, e := host.Lock(filepath.Join(root, "provision"))
		if e != nil {
			return e
		}
		defer unlock()
	}
	var result any
	switch args[0] {
	case "configure":
		err = configure(root, *backend, *workspace, *port, bind)
		result = map[string]any{"configured": err == nil, "backend": *backend}
	case "install":
		if err = configure(root, *backend, *workspace, *port, bind); err != nil {
			return err
		}
		var status Status
		status, err = Install(root)
		result = status
	case "start":
		var status Status
		status, err = Start(root)
		result = status
	case "status":
		var status Status
		status, err = Inspect(root)
		result = status
	case "connection":
		var connection Connection
		connection, err = Connect(root, *backend, *credentials)
		result = connection
	default:
		return fmt.Errorf("unknown service action %q", args[0])
	}
	if err != nil {
		return err
	}
	return json.NewEncoder(out).Encode(result)
}

func readState(root string) (State, error) {
	var s State
	b, err := os.ReadFile(filepath.Join(root, "service.json"))
	if err != nil {
		return s, err
	}
	err = json.Unmarshal(b, &s)
	return s, err
}
func writeJSON(path string, v any) error {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err = os.WriteFile(tmp, b, 0600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}
func backendCommand(name string) (string, error) {
	if p, err := exec.LookPath(name); err == nil {
		return filepath.Abs(p)
	}
	home, _ := os.UserHomeDir()
	for _, dir := range []string{filepath.Join(home, ".local", "bin"), filepath.Join(home, ".opencode", "bin"), filepath.Join(home, ".npm-global", "bin"), "/opt/homebrew/bin", "/usr/local/bin", "/usr/bin"} {
		p := filepath.Join(dir, name)
		if st, err := os.Stat(p); err == nil && !st.IsDir() && st.Mode()&0111 != 0 {
			return p, nil
		}
	}
	return "", fmt.Errorf("%s is not installed on this host; install and sign in to the native agent first", name)
}

func Configure(root, backend, workspace string, port int) error {
	return configure(root, backend, workspace, port, "")
}

// npm's dsh uses /usr/bin/env node. A login service has a different PATH
// from the shell that configured it. Pin the interpreter with the CLI.
func dshNode(command string) (string, error) {
	f, err := os.Open(command)
	if err != nil {
		return "", err
	}
	defer f.Close()
	header, err := io.ReadAll(io.LimitReader(f, 128))
	if err != nil {
		return "", err
	}
	line, _, _ := strings.Cut(string(header), "\n")
	if strings.TrimSpace(line) != "#!/usr/bin/env node" {
		return "", nil
	}
	node, err := exec.LookPath("node")
	if err != nil {
		return "", fmt.Errorf("npm dsh requires Node.js on the configuration PATH: %w", err)
	}
	return filepath.Abs(node)
}

func configure(root, backend, workspace string, port int, bind string) error {
	ip := net.ParseIP(bind)
	if bind != "" && ip == nil {
		return fmt.Errorf("bind must be an IP address")
	}
	name := config.CommandForBackend(backend)
	if name == "" {
		return fmt.Errorf("backend must be codex, opencode, claude or dsh")
	}
	if port < 1 || port > 65535 || !filepath.IsAbs(workspace) {
		return fmt.Errorf("an absolute workspace and valid port are required")
	}
	st, err := os.Stat(workspace)
	if err != nil || !st.IsDir() {
		return fmt.Errorf("workspace must be an existing directory")
	}
	command, err := backendCommand(name)
	if err != nil {
		return err
	}
	var node string
	if name == "dsh" {
		node, err = dshNode(command)
		if err != nil {
			return err
		}
	}
	if backend == "opencode" {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		v, e := exec.CommandContext(ctx, command, "--version").Output()
		if e != nil || !(strings.HasPrefix(strings.TrimSpace(string(v)), "2.") || strings.HasPrefix(strings.TrimSpace(string(v)), "opencode v2.")) {
			return fmt.Errorf("OpenCode v2 is required")
		}
	}
	if err = os.MkdirAll(root, 0700); err != nil {
		return err
	}
	path := filepath.Join(root, "config.json")
	portString := strconv.Itoa(port)
	cfg := config.Config{Listen: net.JoinHostPort("127.0.0.1", portString), DataDir: filepath.Join(root, "data")}
	if existing, e := config.Load(path); e == nil {
		cfg = existing
		if _, existingPort, _ := net.SplitHostPort(cfg.Listen); existingPort != portString {
			return fmt.Errorf("existing server uses a different port")
		}
	} else if !errors.Is(e, os.ErrNotExist) {
		return e
	}
	previousListen := cfg.Listen
	if ip != nil {
		cfg.Listen = net.JoinHostPort(ip.String(), portString)
	}
	next := config.Agent{ID: backend, Backend: backend, Workspace: workspace, Command: command, DSHNode: node, ApprovalPolicy: "on-request"}
	found := false
	changed := cfg.Listen != previousListen
	for i, a := range cfg.Agents {
		if a.ID == backend {
			found = true
			if a.Backend != backend {
				return fmt.Errorf("existing agent ID uses a different backend")
			}
			next = a
			next.Workspace = workspace
			next.Command = command
			next.DSHNode = node
			changed = changed || !reflect.DeepEqual(a, next)
			cfg.Agents[i] = next
		}
	}
	if !found {
		cfg.Agents = append(cfg.Agents, next)
		changed = true
	}
	if status, e := Inspect(root); e != nil {
		return e
	} else if status.Running && changed {
		if err = stop(root, status); err != nil {
			return err
		}
	}
	if err = writeJSON(path, cfg); err != nil {
		return err
	}
	binary, err := os.Executable()
	if err != nil {
		return err
	}
	binary, err = filepath.EvalSymlinks(binary)
	if err != nil {
		return err
	}
	state, _ := readState(root)
	state.Binary = binary
	return writeJSON(filepath.Join(root, "service.json"), state)
}

func Inspect(root string) (Status, error) {
	var status Status
	state, _ := readState(root)
	status.Mode = state.Mode
	cfg, err := config.Load(filepath.Join(root, "config.json"))
	if errors.Is(err, os.ErrNotExist) {
		return status, nil
	}
	if err != nil {
		return status, err
	}
	token, err := os.ReadFile(filepath.Join(cfg.DataDir, "token"))
	if errors.Is(err, os.ErrNotExist) {
		return status, nil
	}
	if err != nil {
		return status, err
	}
	hostID, err := os.ReadFile(filepath.Join(cfg.DataDir, "host-id"))
	if err != nil {
		return status, err
	}
	address := config.LocalAddress(cfg.Listen)
	req, err := http.NewRequest("GET", "http://"+address+"/v1/status", nil)
	if err != nil {
		return status, err
	}
	req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(string(token)))
	// Status probes carry the host token. Dial the local interface directly,
	// never through an environment proxy or to a non-local bind address.
	dialer := net.Dialer{LocalAddr: &net.TCPAddr{IP: net.ParseIP(req.URL.Hostname())}}
	client := &http.Client{
		Transport:     &http.Transport{DialContext: dialer.DialContext, DisableKeepAlives: true},
		Timeout:       2 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	resp, err := client.Do(req)
	if err != nil {
		return status, nil
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return status, fmt.Errorf("server port is occupied by a different or incompatible service")
	}
	if err = json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&status); err != nil {
		return status, err
	}
	if status.HostID != strings.TrimSpace(string(hostID)) {
		return status, fmt.Errorf("server identity does not match this installation")
	}
	status.Running = true
	status.Mode = state.Mode
	return status, nil
}

func stop(root string, status Status) error {
	if status.PID <= 1 || status.PID == os.Getpid() {
		return fmt.Errorf("invalid server process")
	}
	p, err := os.FindProcess(status.PID)
	if err != nil {
		return err
	}
	if err = p.Signal(syscall.SIGTERM); err != nil {
		return err
	}
	deadline := time.Now().Add(25 * time.Second)
	for time.Now().Before(deadline) {
		s, e := Inspect(root)
		if e == nil && !s.Running {
			return nil
		}
		time.Sleep(100 * time.Millisecond)
	}
	return fmt.Errorf("previous server did not stop")
}

func Start(root string) (Status, error) {
	status, err := Inspect(root)
	if err != nil {
		return status, err
	}
	if status.Running && status.Version == host.Version {
		return status, nil
	}
	state, stateErr := readState(root)
	if stateErr == nil && managedService(state.Mode) {
		if status.Running {
			if err = restartManagedService(state.Mode); err != nil {
				return status, err
			}
			return waitRunning(root, serviceReadyTimeout+10*time.Second)
		}
		if err = startManagedService(state.Mode); err != nil {
			return status, err
		}
		return waitRunning(root, serviceReadyTimeout)
	}
	if status.Running {
		if err = stop(root, status); err != nil {
			return status, err
		}
	}
	if stateErr != nil {
		return status, stateErr
	}
	log, err := os.OpenFile(filepath.Join(root, "service.log"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0600)
	if err != nil {
		return status, err
	}
	defer log.Close()
	cmd := exec.Command(state.Binary, "-config", filepath.Join(root, "config.json"))
	cmd.Dir = root
	cmd.Stdout = log
	cmd.Stderr = log
	cmd.Env = serviceEnvironment()
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err = cmd.Start(); err != nil {
		return status, err
	}
	go func() { _ = cmd.Wait() }()
	if state.Mode == "" {
		state.Mode = "detached"
		if err = writeJSON(filepath.Join(root, "service.json"), state); err != nil {
			return status, err
		}
	}
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		status, err = Inspect(root)
		if err == nil && status.Running {
			return status, nil
		}
		time.Sleep(150 * time.Millisecond)
	}
	return status, fmt.Errorf("server did not become ready; inspect the private service.log")
}

func managedService(mode string) bool {
	return mode == "launchd" || mode == "systemd-user"
}

var serviceReadyTimeout = 15 * time.Second

func waitRunning(root string, timeout time.Duration) (Status, error) {
	deadline := time.Now().Add(timeout)
	for {
		status, err := Inspect(root)
		if err == nil && status.Running {
			return status, nil
		}
		if time.Now().After(deadline) {
			if err != nil {
				return status, err
			}
			return status, fmt.Errorf("server did not become ready under the service manager; inspect the private service.log")
		}
		time.Sleep(150 * time.Millisecond)
	}
}

func startManagedService(mode string) error {
	switch mode {
	case "launchd":
		domain := "gui/" + strconv.Itoa(os.Getuid())
		if err := exec.Command("launchctl", "kickstart", domain+"/org.cuebo.server").Run(); err == nil {
			return nil
		}
		home, err := os.UserHomeDir()
		if err != nil {
			return err
		}
		path := filepath.Join(home, "Library", "LaunchAgents", "org.cuebo.server.plist")
		if err := exec.Command("launchctl", "bootstrap", domain, path).Run(); err != nil {
			return fmt.Errorf("launchd did not start the service: %w", err)
		}
		return nil
	case "systemd-user":
		if err := exec.Command("systemctl", "--user", "start", "cuebo-server.service").Run(); err != nil {
			return fmt.Errorf("systemd did not start the service: %w", err)
		}
		return nil
	}
	return fmt.Errorf("unsupported service mode %q", mode)
}

func restartManagedService(mode string) error {
	switch mode {
	case "launchd":
		domain := "gui/" + strconv.Itoa(os.Getuid())
		if err := exec.Command("launchctl", "kickstart", "-k", domain+"/org.cuebo.server").Run(); err != nil {
			return fmt.Errorf("launchd did not restart the service: %w", err)
		}
		return nil
	case "systemd-user":
		if err := exec.Command("systemctl", "--user", "restart", "cuebo-server.service").Run(); err != nil {
			return fmt.Errorf("systemd did not restart the service: %w", err)
		}
		return nil
	}
	return fmt.Errorf("unsupported service mode %q", mode)
}

func Connect(root, backend string, credentials bool) (Connection, error) {
	status, err := Start(root)
	if err != nil {
		return Connection{}, err
	}
	cfg, err := config.Load(filepath.Join(root, "config.json"))
	if err != nil {
		return Connection{}, err
	}
	for _, a := range cfg.Agents {
		if a.ID == backend {
			c := Connection{Status: status, CardURL: "http://" + config.LocalAddress(cfg.Listen) + "/agents/" + a.ID + "/.well-known/agent-card.json", Backend: a.Backend, Workspace: a.Workspace}
			if credentials {
				b, e := os.ReadFile(filepath.Join(cfg.DataDir, "token"))
				if e != nil {
					return c, e
				}
				c.Token = strings.TrimSpace(string(b))
			}
			return c, nil
		}
	}
	return Connection{}, fmt.Errorf("agent %s is not configured", backend)
}

func serviceEnvironment() []string {
	home, _ := os.UserHomeDir()
	path := strings.Join([]string{filepath.Join(home, ".local", "bin"), filepath.Join(home, ".opencode", "bin"), "/opt/homebrew/bin", "/usr/local/bin", "/usr/bin", "/bin", os.Getenv("PATH")}, ":")
	var env []string
	for _, v := range os.Environ() {
		if !strings.HasPrefix(v, "PATH=") {
			env = append(env, v)
		}
	}
	return append(env, "PATH="+path)
}
