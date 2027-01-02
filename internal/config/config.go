package config

import (
	"encoding/json"
	"fmt"
	"net"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
)

type Config struct {
	Listen  string  `json:"listen"`
	DataDir string  `json:"data_dir"`
	Agents  []Agent `json:"agents"`
}

type Agent struct {
	ID             string `json:"id"`
	Backend        string `json:"backend"`
	Workspace      string `json:"workspace"`
	Command        string `json:"command,omitempty"`
	DSHNode        string `json:"dsh_node,omitempty"`
	Model          string `json:"model,omitempty"`
	ApprovalPolicy string `json:"approval_policy,omitempty"`
	Endpoint       string `json:"endpoint,omitempty"`
	PasswordEnv    string `json:"password_env,omitempty"`
}

func CommandForBackend(backend string) string {
	switch backend {
	case "codex", "opencode", "claude":
		return backend
	case "dsh", "deepseek":
		return "dsh"
	default:
		return ""
	}
}

func Load(path string) (Config, error) {
	var c Config
	f, err := os.Open(path)
	if err != nil {
		return c, err
	}
	defer f.Close()
	d := json.NewDecoder(f)
	d.DisallowUnknownFields()
	if err = d.Decode(&c); err != nil {
		return c, err
	}
	if c.Listen == "" {
		c.Listen = "127.0.0.1:7340"
	}
	addr, err := netip.ParseAddrPort(c.Listen)
	if err != nil || addr.Addr().Zone() != "" {
		return c, fmt.Errorf("listen must be an IP address and port")
	}
	c.Listen = netip.AddrPortFrom(addr.Addr().Unmap(), addr.Port()).String()
	if c.DataDir == "" {
		c.DataDir = ".state"
	}
	c.DataDir, err = filepath.Abs(c.DataDir)
	if err != nil {
		return c, err
	}
	seen := map[string]bool{}
	for i := range c.Agents {
		a := &c.Agents[i]
		if !regexp.MustCompile(`^[a-zA-Z0-9_-]+$`).MatchString(a.ID) || seen[a.ID] {
			return c, fmt.Errorf("invalid or duplicate agent ID %q", a.ID)
		}
		seen[a.ID] = true
		command := CommandForBackend(a.Backend)
		if command == "" {
			return c, fmt.Errorf("unsupported backend %q", a.Backend)
		}
		a.Workspace, err = filepath.Abs(a.Workspace)
		if err != nil {
			return c, err
		}
		st, e := os.Stat(a.Workspace)
		if e != nil || !st.IsDir() {
			return c, fmt.Errorf("workspace for %s must be an existing directory", a.ID)
		}
		if a.Command == "" {
			a.Command = command
		}
		if a.DSHNode != "" && (command != "dsh" || !filepath.IsAbs(a.DSHNode)) {
			return c, fmt.Errorf("dsh_node for %s requires the dsh backend and an absolute Node executable path", a.ID)
		}
		if a.ApprovalPolicy == "" {
			a.ApprovalPolicy = "on-request"
		}
		if command != "opencode" && a.ApprovalPolicy != "on-request" && a.ApprovalPolicy != "untrusted" && a.ApprovalPolicy != "never" {
			return c, fmt.Errorf("invalid approval_policy for %s", a.ID)
		}
		if a.Backend == "opencode" && a.Endpoint != "" {
			u, e := url.Parse(a.Endpoint)
			if e != nil || u.Scheme != "http" || net.ParseIP(u.Hostname()) == nil || !net.ParseIP(u.Hostname()).IsLoopback() || u.User != nil || u.RawQuery != "" || u.Fragment != "" || u.Path != "" {
				return c, fmt.Errorf("opencode endpoint must be a loopback HTTP origin")
			}
		}
	}
	if len(c.Agents) == 0 {
		return c, fmt.Errorf("configure at least one agent")
	}
	return c, nil
}

// LocalAddress turns a wildcard bind into a dialable address for same-host
// clients (service management, SSH forwarding and native MCP callbacks).
func LocalAddress(listen string) string {
	host, port, _ := net.SplitHostPort(listen)
	switch host {
	case "0.0.0.0":
		return net.JoinHostPort("127.0.0.1", port)
	case "::":
		return net.JoinHostPort("::1", port)
	default:
		return listen
	}
}
