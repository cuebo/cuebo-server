package backend

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"time"
)

type ocConnection struct{ endpoint, password string }

// With no endpoint configured, the agent module owns the native OpenCode service.
func (o *OpenCode) ensureManaged(ctx context.Context) error {
	if o.Config.Endpoint != "" {
		return nil
	}
	o.managedMu.Lock()
	defer o.managedMu.Unlock()
	if o.managedClosed {
		return fmt.Errorf("OpenCode service is closed")
	}
	if o.managed != nil {
		select {
		case <-o.managedDone:
			o.managed = nil
		default:
			return nil
		}
	}
	var secret [32]byte
	if _, err := rand.Read(secret[:]); err != nil {
		return err
	}
	password := hex.EncodeToString(secret[:])
	command := o.Config.Command
	if command == "" {
		command = "opencode"
	}
	cmd := exec.Command(command, "serve", "--hostname", "127.0.0.1", "--port", "0")
	cmd.Dir = o.Config.Workspace
	for _, item := range os.Environ() {
		if !strings.HasPrefix(item, "OPENCODE_SERVER_PASSWORD=") {
			cmd.Env = append(cmd.Env, item)
		}
	}
	cmd.Env = append(cmd.Env, "OPENCODE_SERVER_PASSWORD="+password)
	cmd.Stderr = io.Discard
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	if err = cmd.Start(); err != nil {
		return err
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	ready := make(chan ocConnection, 1)
	go func() {
		scan := bufio.NewScanner(stdout)
		scan.Buffer(make([]byte, 4096), 1<<20)
		endpoint := ""
		announcedPassword := ""
		for scan.Scan() {
			line := strings.TrimSpace(scan.Text())
			if strings.HasPrefix(line, "server listening on ") {
				endpoint = strings.TrimSpace(strings.TrimPrefix(line, "server listening on "))
			}
			if strings.HasPrefix(line, "server password ") {
				announcedPassword = strings.TrimSpace(strings.TrimPrefix(line, "server password "))
			}
			if endpoint != "" {
				if announcedPassword == "" {
					announcedPassword = password
				}
				u, e := url.Parse(endpoint)
				if e == nil && u.Scheme == "http" && u.Hostname() == "127.0.0.1" && u.Port() != "" {
					select {
					case ready <- ocConnection{endpoint, announcedPassword}:
					default:
					}
				}
			}
		}
	}()
	timer := time.NewTimer(20 * time.Second)
	defer timer.Stop()
	select {
	case connection := <-ready:
		o.connection.Store(&connection)
		o.managed = cmd
		o.managedDone = done
		return nil
	case err := <-done:
		return fmt.Errorf("OpenCode service exited before becoming ready: %v", err)
	case <-ctx.Done():
		_ = cmd.Process.Kill()
		<-done
		return ctx.Err()
	case <-timer.C:
		_ = cmd.Process.Kill()
		<-done
		return fmt.Errorf("OpenCode v2 service did not announce its loopback endpoint and authentication")
	}
}

func (o *OpenCode) Close() error {
	o.toolMu.Lock()
	o.toolClosed = true
	children := o.toolInstances
	o.toolInstances = nil
	o.toolMu.Unlock()
	for _, child := range children {
		_ = child.Close()
	}

	o.managedMu.Lock()
	defer o.managedMu.Unlock()
	o.managedClosed = true
	if o.managed == nil {
		return nil
	}
	select {
	case <-o.managedDone:
		return nil
	default:
	}
	_ = o.managed.Process.Signal(syscall.SIGTERM)
	select {
	case <-o.managedDone:
		return nil
	case <-time.After(5 * time.Second):
		_ = o.managed.Process.Kill()
		<-o.managedDone
		return nil
	}
}
