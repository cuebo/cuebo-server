package service

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"

	"github.com/cuebo/cuebo-server/internal/host"
)

// Install attempts a user-level login service; hosts without a user service manager
// fall back to a detached process and report that mode explicitly.
func Install(root string) (Status, error) {
	status, err := Inspect(root)
	if err != nil {
		return status, err
	}
	if status.Running && status.Active > 0 {
		if status.Version == host.Version {
			return status, nil
		}
		return status, fmt.Errorf("server has active work; update was deferred")
	}
	state, err := readState(root)
	if err != nil {
		return status, err
	}
	if status.Running {
		if err = stop(root, status); err != nil {
			return status, err
		}
	}
	mode, err := installLoginService(root, state.Binary)
	if err == nil {
		state.Mode = mode
	} else {
		state.Mode = "detached"
	}
	if err = writeJSON(filepath.Join(root, "service.json"), state); err != nil {
		return status, err
	}
	return Start(root)
}

func installLoginService(root, binary string) (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	switch runtime.GOOS {
	case "darwin":
		path := filepath.Join(home, "Library", "LaunchAgents", "org.cuebo.server.plist")
		if err = os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			return "", err
		}
		xmlEscape := func(s string) string {
			r := strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;", "\"", "&quot;")
			return r.Replace(s)
		}
		var pathEnv string
		for _, v := range serviceEnvironment() {
			if strings.HasPrefix(v, "PATH=") {
				pathEnv = strings.TrimPrefix(v, "PATH=")
			}
		}
		body := fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?><!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd"><plist version="1.0"><dict><key>Label</key><string>org.cuebo.server</string><key>ProgramArguments</key><array><string>%s</string><string>-config</string><string>%s</string></array><key>WorkingDirectory</key><string>%s</string><key>EnvironmentVariables</key><dict><key>HOME</key><string>%s</string><key>PATH</key><string>%s</string></dict><key>RunAtLoad</key><true/><key>KeepAlive</key><true/><key>StandardOutPath</key><string>%s</string><key>StandardErrorPath</key><string>%s</string></dict></plist>`, xmlEscape(binary), xmlEscape(filepath.Join(root, "config.json")), xmlEscape(root), xmlEscape(home), xmlEscape(pathEnv), xmlEscape(filepath.Join(root, "service.log")), xmlEscape(filepath.Join(root, "service.log")))
		if err = os.WriteFile(path, []byte(body), 0600); err != nil {
			return "", err
		}
		domain := "gui/" + strconv.Itoa(os.Getuid())
		_ = exec.Command("launchctl", "bootout", domain+"/org.cuebo.server").Run()
		if err = exec.Command("launchctl", "bootstrap", domain, path).Run(); err != nil {
			return "", err
		}
		return "launchd", nil
	case "linux":
		if _, err = exec.LookPath("systemctl"); err != nil {
			return "", err
		}
		path := filepath.Join(home, ".config", "systemd", "user", "cuebo-server.service")
		if err = os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			return "", err
		}
		quote := func(s string) string { return strconv.Quote(strings.ReplaceAll(s, "%", "%%")) }
		var body bytes.Buffer
		fmt.Fprintf(&body, "[Unit]\nDescription=Cuebo Server\n[Service]\nExecStart=%s -config %s\nWorkingDirectory=%s\nRestart=on-failure\n[Install]\nWantedBy=default.target\n", quote(binary), quote(filepath.Join(root, "config.json")), quote(root))
		if err = os.WriteFile(path, body.Bytes(), 0600); err != nil {
			return "", err
		}
		if err = exec.Command("systemctl", "--user", "daemon-reload").Run(); err != nil {
			return "", err
		}
		if err = exec.Command("systemctl", "--user", "enable", "--now", "cuebo-server.service").Run(); err != nil {
			return "", err
		}
		return "systemd-user", nil
	}
	return "", fmt.Errorf("no supported user service manager")
}
